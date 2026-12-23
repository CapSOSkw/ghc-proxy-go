package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
	"github.com/CapSOSkw/ghc-proxy-go/internal/sse"
)

// Only the keepalive loop runs concurrently with Do/Next. Join it before
// deciding whether an upstream rejection can still be sent as HTTP.
func keepalive(ctx context.Context, cancel context.CancelFunc, w *sse.Writer, first, interval time.Duration) (reset, stop func()) {
	if interval <= 0 {
		return func() {}, func() {}
	}
	timer := time.NewTimer(first)
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-quit:
				return
			case <-timer.C:
				if w.Comment("keepalive") != nil {
					cancel()
					return
				}
				timer.Reset(interval)
			}
		}
	}()
	return func() { timer.Reset(interval) }, func() { close(quit); <-done }
}

func firstKeepalive(grace, interval time.Duration, largeMedia bool) time.Duration {
	// Give large uploads the full grace window to return an HTTP
	// rejection. Respect immediate keepalives and shorter intervals.
	limit := min(5*time.Second, interval)
	if largeMedia && grace > 0 {
		return limit
	}
	return min(max(grace, 0), limit)
}

func serveStream(ctx context.Context, cancel context.CancelFunc, w http.ResponseWriter, d core.Deps, req core.UpstreamRequest, release func()) {
	out := sse.NewWriter(w)
	interval := d.Config.SSEKeepaliveInterval.D()
	responses := req.Path == responsesPath
	var reset, stop func()
	if responses && interval > 0 {
		grace := firstKeepalive(d.Config.ResponsesPreHeaderGrace.D(), interval, largeMediaRequest(ctx))
		if grace == 0 {
			if out.Comment("keepalive") != nil {
				return
			}
			grace = interval
		}
		reset, stop = keepalive(ctx, cancel, out, grace, interval)
	}
	resp, retried, err := doRequest(ctx, d.Upstream, req)
	if stop != nil {
		switch {
		case err != nil || resp.StatusCode/100 != 2:
			stop()
		case !out.Started():
			// Early 2xx ends grace. Once a comment was sent, keep its deadline.
			reset()
		}
	}
	meta := core.MetaFrom(ctx)
	if responses && (err != nil || resp.StatusCode/100 != 2) && loginError(ctx, w, out, resp, err) {
		if resp != nil {
			resp.Body.Close()
		}
		return
	}
	if err != nil {
		if ctx.Err() == nil {
			if out.Started() {
				meta.SetError("upstream_error")
				streamError(out, 502, "")
			} else {
				sendError(w, meta, err)
			}
		}
		return
	}
	meta.SetUpstreamStatus(resp.StatusCode)
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		if responses && resp.StatusCode == http.StatusRequestEntityTooLarge {
			sizeFailed(ctx)
			meta.SetError("request_too_large")
			if writeSizeError(ctx, w, out) {
				return
			}
		} else {
			meta.SetError("upstream_http_error")
		}
		if out.Started() {
			streamError(out, resp.StatusCode, resp.Header.Get("Retry-After"))
		} else {
			httpx.CopyUpstreamError(w, resp)
		}
		return
	}
	if ctx.Err() != nil || out.Start(resp.StatusCode) != nil {
		if stop != nil {
			stop()
		}
		resp.Body.Close()
		if responses {
			loginError(ctx, w, out, nil, nil)
		}
		return
	}
	if stop == nil {
		reset, stop = keepalive(ctx, cancel, out, interval, interval)
	}
	defer stop()
	if responses {
		relayResponses(ctx, out, reset, d.Upstream, req, resp.Body, release, retried)
		loginError(ctx, w, out, nil, nil)
	} else {
		defer resp.Body.Close()
		relayChat(ctx, out, reset, resp.Body)
	}
}

// GitHub authentication is upstream of the local API key. Do not tell
// Codex that its own credential has expired when a GitHub login changes.
func loginError(ctx context.Context, w http.ResponseWriter, out *sse.Writer, resp *http.Response, err error) bool {
	code, msg := "upstream_auth_required", "Sign in to GitHub Copilot in the dashboard, then retry this turn in the same conversation"
	unauthorized := resp != nil && resp.StatusCode == http.StatusUnauthorized
	if errors.Is(context.Cause(ctx), core.ErrLoginChanged) || errors.Is(err, core.ErrLoginChanged) {
		code, msg = "login_changed", core.ErrLoginChanged.Error()
	} else if ctx.Err() != nil || (!unauthorized && !errors.Is(err, core.ErrNotSignedIn)) {
		return false
	}
	meta := core.MetaFrom(ctx)
	meta.SetError(code)
	if resp != nil {
		meta.SetUpstreamStatus(resp.StatusCode)
	}
	if out != nil && out.Started() {
		payload, _ := json.Marshal(map[string]any{"type": "error", "code": code, "message": msg, "param": nil, "sequence_number": 0, "status": 503})
		_ = out.Event("error", payload)
	} else {
		httpx.OpenAIError(w, 503, "server_error", code, msg)
	}
	return true
}

func streamError(out *sse.Writer, status int, retryAfter string) {
	code, message := "upstream_error", "Upstream request failed"
	if status == http.StatusRequestEntityTooLarge {
		code, message = "request_too_large", upstreamSizeMessage
	}
	payload, _ := json.Marshal(map[string]any{
		"type": "error", "code": code, "message": message,
		"param": nil, "sequence_number": 0, "status": status, "retry_after": retryAfter,
	})
	_ = out.Event("error", payload)
}

func encodeEvent(ev sse.Event) []byte {
	frame := sse.Frame(ev.Event, ev.Data)
	if ev.ID != "" {
		frame = append([]byte("id: "+ev.ID+"\n"), frame...)
	}
	return frame
}

func relayChat(ctx context.Context, out *sse.Writer, reset func(), body io.Reader) {
	reader := sse.NewReader(body)
	meta := core.MetaFrom(ctx)
	indices := toolIndices{}
	for ctx.Err() == nil {
		ev, err := reader.Next()
		if err == io.EOF || ev.IsDone() {
			if ctx.Err() == nil {
				_ = out.Done()
			}
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				meta.SetError("upstream_stream_error")
			}
			return
		}
		if chunk, err := httpx.Decode(ev.Data); err == nil {
			if chunk["error"] != nil {
				meta.SetError("upstream_stream_error")
			}
			recordUsage(meta, object(chunk["usage"]))
			if indices.normalize(chunk) {
				ev.Data, err = json.Marshal(chunk)
				if err != nil {
					return
				}
			}
		}
		if out.Raw(encodeEvent(ev)) != nil {
			return
		}
		reset()
	}
}

// Each choice has its own stream of tool call indices.
type toolIndices map[int]map[int]int

func (indices toolIndices) normalize(chunk map[string]any) bool {
	changed := false
	for _, c := range array(chunk["choices"]) {
		choice := object(c)
		delta := object(choice["delta"])
		calls, ok := delta["tool_calls"].([]any)
		if !ok {
			continue
		}
		if _, ok := delta["content"]; !ok {
			delta["content"] = nil
			changed = true
		}
		choiceIndex, _ := number(choice["index"])
		dense := indices[choiceIndex]
		if dense == nil {
			dense = make(map[int]int)
			indices[choiceIndex] = dense
		}
		for _, v := range calls {
			call := object(v)
			if i, ok := number(call["index"]); ok {
				if _, seen := dense[i]; !seen {
					dense[i] = len(dense)
				}
				if dense[i] != i {
					call["index"] = dense[i]
					changed = true
				}
			}
			fn := object(call["function"])
			if _, named := fn["name"]; named {
				if _, present := fn["arguments"]; !present {
					fn["arguments"] = ""
					changed = true
				}
			}
		}
	}
	return changed
}
