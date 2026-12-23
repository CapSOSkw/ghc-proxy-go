// Package reqlog keeps a bounded in-memory history of model request metadata.
package reqlog

import (
	"crypto/rand"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

// Log is a fixed-size ring of core.RequestRecord values.
type Log struct {
	mu          sync.Mutex
	records     []core.RequestRecord
	next, count int
}

// New returns a Log that keeps the newest size records.
func New(size int) *Log {
	return &Log{records: make([]core.RequestRecord, max(0, size))}
}

// Recent returns up to n records, newest first.
func (l *Log) Recent(n int) []core.RequestRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]core.RequestRecord, min(max(0, n), l.count))
	for i := range out {
		out[i] = l.records[(l.next+len(l.records)-1-i)%len(l.records)]
	}
	return out
}

type meta struct {
	mu     sync.Mutex
	record core.RequestRecord
}

func (m *meta) SetModel(requested, upstream string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record.Model, m.record.UpstreamModel = requested, upstream
}
func (m *meta) SetStream(stream bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record.Stream = stream
}
func (m *meta) SetUpstreamStatus(status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record.UpstreamStatus = status
}
func (m *meta) SetMedia(info core.MediaInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record.SetMedia(info)
}

func (m *meta) SetUsage(input, output, cached int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record.InputTokens, m.record.OutputTokens, m.record.CachedTokens = input, output, cached
}
func (m *meta) SetError(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record.Error = msg
}

// Only retain known inference paths. Never collect raw URLs, headers,
// request/response bodies or the dashboard's own polling traffic.
func (l *Log) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &responseWriter{ResponseWriter: w}
		switch r.URL.Path {
		case "/v1/chat/completions", "/chat/completions", "/v1/responses", "/responses", "/v1/messages", "/v1/messages/count_tokens",
			"/v1/images/generations", "/v1/images/edits", "/v1/systemone", "/v1/decisions":
		default:
			next.ServeHTTP(rw, r)
			return
		}
		start := time.Now()
		// The parser can return substrings backed by the whole request line,
		// including query parameters. Retain only the metadata bytes.
		m := &meta{record: core.RequestRecord{
			ID: rand.Text(), StartedAt: start,
			Method: strings.Clone(r.Method), Path: strings.Clone(r.URL.Path),
		}}
		next.ServeHTTP(rw, r.WithContext(core.WithMeta(r.Context(), m)))
		if len(l.records) == 0 {
			return
		}
		m.mu.Lock()
		record := m.record
		m.mu.Unlock()
		record.Status = rw.status
		if record.Status == 0 {
			record.Status = http.StatusOK
		}
		record.DurationMs = time.Since(start).Milliseconds()
		l.mu.Lock()
		defer l.mu.Unlock()
		l.records[l.next] = record
		l.next = (l.next + 1) % len(l.records)
		l.count = min(l.count+1, len(l.records))
	})
}

type responseWriter struct {
	http.ResponseWriter
	status int
}

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.status = status
		httpx.ApplyRetryAfterPolicy(w.Header(), status)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *responseWriter) FlushError() error {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *responseWriter) Flush() { _ = w.FlushError() }
