// Package anthropic serves /v1/messages and /v1/messages/count_tokens.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
	"github.com/CapSOSkw/ghc-proxy-go/internal/sse"
)

type object = map[string]any

func obj(v any) object  { m, _ := v.(object); return m }
func array(v any) []any { a, _ := v.([]any); return a }
func str(v any) string  { s, _ := v.(string); return s }
func number(v any) int {
	n, _ := v.(json.Number)
	// Accept integral decimals without rounding large integers through float64.
	if whole, fraction, ok := strings.Cut(n.String(), "."); ok && strings.Trim(fraction, "0") == "" {
		n = json.Number(whole)
	}
	i, err := n.Int64()
	if err != nil {
		return 0
	}
	return int(i)
}

const messagesPath = "/v1/messages"
const chatPath = "/chat/completions"

// Register adds POST /v1/messages and POST /v1/messages/count_tokens.
func Register(mux *http.ServeMux, d core.Deps) {
	mux.HandleFunc("POST "+messagesPath, func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(d.BindLogin(r.Context()))
		login := core.LoginFrom(r.Context())
		raw, p := readBody(w, r, d.Config.MaxBodyBytes)
		if p == nil {
			return
		}
		requested := str(p["model"])
		stream, ok := p["stream"].(bool)
		if strings.TrimSpace(requested) == "" || array(p["messages"]) == nil || (p["stream"] != nil && !ok) {
			httpx.AnthropicError(w, 400, "invalid_request_error", "Expected a model, a messages array and an optional stream boolean")
			return
		}
		// Wait for the startup load: an empty catalog would route Claude models to /chat/completions.
		if login.Err() == nil {
			d.Catalog.EnsureLoaded(r.Context())
		}
		if login.Err() != nil {
			upstreamError(w, nil, nil, core.ErrLoginChanged)
			return
		}
		model := d.Catalog.Resolve(requested)
		meta := core.MetaFrom(r.Context())
		meta.SetModel(requested, model)
		meta.SetStream(stream)
		entry, _ := d.Catalog.Get(model)
		direct := entry.Supports(messagesPath)
		if !direct && !entry.Supports(chatPath) {
			// Keep the Chat fallback for models with unknown capabilities.
			switch {
			case entry.Supports("/responses"):
				httpx.AnthropicError(w, 400, "invalid_request_error", "This model does not support /v1/messages or /chat/completions. Use /v1/responses instead.")
				return
			case entry.Supports("/v1/images/generations"), entry.Supports("/v1/images/edits"):
				httpx.AnthropicError(w, 400, "invalid_request_error", "This image model does not support /v1/messages or /chat/completions.")
				return
			case entry.Supports("/v1/systemone"), entry.Supports("/v1/decisions"):
				httpx.AnthropicError(w, 400, "invalid_request_error", "This decision model does not support /v1/messages or /chat/completions.")
				return
			}
		}
		p["model"] = model
		path := messagesPath
		changed := stripCarriers(p)
		if direct {
			changed = applyShims(p, entry.ReasoningEfforts) || changed
		} else {
			path = chatPath
			p = chatRequest(p, stream)
			changed = true
		}
		if changed || requested != model {
			raw, _ = json.Marshal(p) // Only validated JSON values and scalar replacements.
		}
		req := core.UpstreamRequest{Method: http.MethodPost, Path: path, Body: raw, Header: headers(r.Header, p, direct)}
		send := func(ctx context.Context) (*http.Response, error) {
			return dispatch(ctx, d.Upstream, req, p)
		}
		if stream {
			serveStream(w, r.Context(), send, direct, model, d.Config.SSEKeepaliveInterval.D())
			return
		}
		resp, err := send(r.Context())
		if err != nil || resp.StatusCode/100 != 2 {
			upstreamError(w, nil, resp, err)
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || !json.Valid(body) {
			httpx.AnthropicError(w, 502, "api_error", "Invalid upstream response")
			return
		}
		result, err := httpx.Decode(body)
		if err != nil {
			httpx.AnthropicError(w, 502, "api_error", "Expected an upstream JSON object")
			return
		}
		var tokens usage
		tokens.update(meta, obj(result["usage"]), direct)
		if direct {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(body)
			return
		}
		if len(array(result["choices"])) == 0 {
			httpx.AnthropicError(w, 502, "api_error", "Missing upstream choices")
			return
		}
		httpx.WriteJSON(w, resp.StatusCode, chatResponse(result, model, tokens))
	})
	mux.HandleFunc("POST "+messagesPath+"/count_tokens", func(w http.ResponseWriter, r *http.Request) {
		_, p := readBody(w, r, d.Config.MaxBodyBytes)
		if p == nil {
			return
		}
		model := str(p["model"])
		if d.Catalog != nil {
			model = d.Catalog.Resolve(model)
		}
		n := estimate(p, model)
		meta := core.MetaFrom(r.Context())
		meta.SetModel(str(p["model"]), model)
		meta.SetStream(false)
		meta.SetUsage(n, 0, 0)
		httpx.WriteJSON(w, 200, object{"input_tokens": n})
	})
}

func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, object) {
	raw, err := httpx.ReadJSONBody(r, limit)
	// Reject ambiguous duplicate keys before forwarding an unchanged body.
	if err == nil && jsontext.Value(raw).IsValid() {
		if p, err := httpx.Decode(raw); err == nil {
			return raw, p
		}
	}
	httpx.AnthropicError(w, 400, "invalid_request_error", "Expected a valid JSON object within request limits")
	return nil, nil
}

func headers(in http.Header, p object, direct bool) http.Header {
	h := make(http.Header)
	if direct {
		h.Set("Anthropic-Version", "2023-06-01")
		for _, key := range []string{"Anthropic-Version", "Anthropic-Beta"} {
			if v := in.Get(key); strings.TrimSpace(v) != "" {
				h.Set(key, v)
			}
		}
	}
	h.Set("X-Initiator", "user")
	for _, item := range array(p["messages"]) {
		m := obj(item)
		if m["role"] == "assistant" || (!direct && m["role"] == "tool") {
			h.Set("X-Initiator", "agent")
		}
		for _, part := range array(m["content"]) {
			kind := obj(part)["type"]
			if (direct && kind == "image") || (!direct && kind == "image_url") {
				h.Set("Copilot-Vision-Request", "true")
			}
		}
	}
	return h
}

func dispatch(ctx context.Context, up core.Upstream, req core.UpstreamRequest, p object) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := up.Do(ctx, req)
		if err != nil {
			return nil, err
		}
		core.MetaFrom(ctx).SetUpstreamStatus(resp.StatusCode)
		if req.Path != messagesPath || resp.StatusCode != 400 || attempt == 3 {
			return resp, nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if !removeOrphans(p, string(body)) {
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return resp, nil
		}
		req.Body, _ = json.Marshal(p)
	}
}

func upstreamError(w http.ResponseWriter, s *sse.Writer, resp *http.Response, err error) {
	status, kind, msg := 502, "api_error", "Upstream request failed"
	if errors.Is(err, core.ErrLoginChanged) {
		status, msg = 503, core.ErrLoginChanged.Error()
	}
	if errors.Is(err, core.ErrNotSignedIn) {
		status, kind, msg = 401, "authentication_error", "Sign in to GitHub Copilot"
	}
	if resp != nil {
		defer resp.Body.Close()
		if s == nil || !s.Started() {
			httpx.CopyUpstreamError(w, resp)
			return
		}
		// A pre-header ping committed HTTP 200. Preserve the error as an SSE event.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if json.Valid(body) {
			if p, e := httpx.Decode(body); e == nil && p["error"] != nil {
				p["type"] = "error"
				data, _ := json.Marshal(p)
				_ = s.Event("error", data)
				return
			}
		}
		msg = "Upstream returned HTTP " + http.StatusText(resp.StatusCode)
	}
	if s != nil && s.Started() {
		data, _ := json.Marshal(object{"type": "error", "error": object{"type": kind, "message": msg}})
		_ = s.Event("error", data)
		return
	}
	httpx.AnthropicError(w, status, kind, msg)
}
