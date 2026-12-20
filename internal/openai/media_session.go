package openai

import (
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

// Each server owns its cache. No raw thread IDs, requests or attachments
// survive a request. Login rotation invalidates both size hints and rejects.
type mediaKey struct {
	login    <-chan struct{}
	scope    [32]byte
	settings config.MediaSettings
}

type sizeHint struct {
	rejected, accepted int
	expires            time.Time
	// A short-lived, exact match is required to suppress a repeated failure.
	failed       [32]byte
	blockedUntil time.Time
}

type mediaMemory struct {
	mu    sync.Mutex
	hints map[mediaKey]sizeHint
}

func (m *mediaMemory) lookup(k mediaKey) sizeHint {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for key, h := range m.hints {
		select {
		case <-key.login:
			delete(m.hints, key)
		default:
			if !now.Before(h.expires) && !now.Before(h.blockedUntil) {
				delete(m.hints, key)
			}
		}
	}
	return m.hints[k]
}

func (m *mediaMemory) remember(k mediaKey, accepted, rejected int, failed [32]byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-k.login:
		return
	default:
	}
	if m.hints == nil {
		m.hints = make(map[mediaKey]sizeHint)
	}
	const maxThreads = 128
	if _, exists := m.hints[k]; !exists && len(m.hints) >= maxThreads {
		var earliest time.Time
		var oldest mediaKey
		for key, h := range m.hints {
			end := h.expires
			if h.blockedUntil.After(end) {
				end = h.blockedUntil
			}
			if earliest.IsZero() || end.Before(earliest) {
				oldest, earliest = key, end
			}
		}
		delete(m.hints, oldest)
	}
	h := m.hints[k]
	if accepted > 0 {
		h = sizeHint{accepted: accepted, rejected: rejected, expires: time.Now().Add(30 * time.Minute)}
	} else {
		h.failed = failed
		h.blockedUntil = time.Now().Add(time.Minute)
	}
	m.hints[k] = h
}

type mediaTurnKey struct{}
type mediaTurn struct {
	memory   *mediaMemory
	key      mediaKey
	scoped   bool
	original []byte // for a possible short-lived rejection digest, never cached
	info     core.MediaInfo
	rejected int
}

func currentTurn(ctx context.Context) *mediaTurn {
	t, _ := ctx.Value(mediaTurnKey{}).(*mediaTurn)
	return t
}

func largeMediaRequest(ctx context.Context) bool {
	t := currentTurn(ctx)
	return t != nil && t.info.ImageBytes+t.info.AudioBytes > 0 && t.info.RequestBytes >= min(8<<20, t.key.settings.TargetMiB<<19)
}

// A thread header is only a performance hint. Without a thread ID, don't
// learn a size budget across requests. An exact body can still be rejected.
func (m *mediaMemory) begin(ctx context.Context, login context.Context, r *http.Request, d core.Deps, obj map[string]any, req core.UpstreamRequest) (*mediaTurn, core.UpstreamRequest) {
	settings := d.Config.MediaOptimization
	if d.Media != nil {
		settings = d.Media.Current()
	}
	thread := strings.TrimSpace(r.Header.Get("Thread-Id"))
	if len(thread) > 256 || len(r.Header.Values("Thread-Id")) != 1 {
		thread = ""
	}
	model, _ := obj["model"].(string)
	key := mediaKey{login.Done(), sha256.Sum256([]byte(d.Config.CopilotBaseURL() + "\x00" + model + "\x00" + thread)), settings}
	t := &mediaTurn{memory: m, key: key, scoped: thread != "", original: req.Body}
	t.info.RequestBytes = len(req.Body)
	t.info.ImageBytes, t.info.AudioBytes, t.info.UserMediaBytes = mediaBytes(obj)
	h := m.lookup(key)
	now := time.Now()
	if now.Before(h.blockedUntil) && sha256.Sum256(req.Body) == h.failed {
		t.info.CachedRejection = true
		return t, req
	}
	if settings.Enabled && t.scoped && now.Before(h.expires) && len(req.Body) > h.accepted &&
		len(req.Body) >= h.rejected*95/100 {
		target := min(settings.TargetMiB<<20, max(h.accepted, h.rejected*7/8))
		if smaller, ok := t.shrink(ctx, req, target); ok {
			t.info.Preflight = true
			return t, smaller
		}
	}
	return t, req
}

func (t *mediaTurn) shrink(ctx context.Context, req core.UpstreamRequest, target int) (core.UpstreamRequest, bool) {
	s := t.key.settings
	if !s.Enabled || t.info.ImageBytes+t.info.AudioBytes == 0 || ctx.Err() != nil {
		return req, false
	}
	source := req
	source.Body = t.original
	smaller, stats, ok := optimizeMedia(ctx, source, target, s.PreviewEdge, s.JPEGQuality)
	if !ok || len(smaller.Body) >= len(req.Body) {
		return req, false
	}
	t.info.CompressedMedia = stats.Compressed
	t.info.DeduplicatedMedia = stats.Deduplicated
	t.info.OmittedMedia = stats.Omitted
	t.info.RetryBytes = len(smaller.Body)
	return smaller, true
}

func reduceMedia(ctx context.Context, req core.UpstreamRequest) (core.UpstreamRequest, bool) {
	t := currentTurn(ctx)
	if t == nil {
		return req, false
	}
	t.info.SizeRejected = true
	t.rejected = len(req.Body)
	target := min(t.key.settings.TargetMiB<<20, len(req.Body)*7/8)
	return t.shrink(ctx, req, target)
}

// Only learn from an accepted JSON response or an actual SSE completion,
// never from an HTTP 200 containing an error, EOF or client cancellation.
func sizeAccepted(ctx context.Context) {
	t := currentTurn(ctx)
	if t == nil || t.rejected <= 0 || t.info.RetryBytes <= 0 || t.info.RetryBytes >= t.rejected || ctx.Err() != nil {
		return
	}
	t.info.SizeRecovered = true
	if t.scoped {
		t.memory.remember(t.key, t.info.RetryBytes, t.rejected, [32]byte{})
	}
}

func sizeFailed(ctx context.Context) {
	t := currentTurn(ctx)
	if t != nil && ctx.Err() == nil && !t.info.CachedRejection {
		t.info.SizeRejected = true
		t.memory.remember(t.key, 0, 0, sha256.Sum256(t.original))
	}
}
