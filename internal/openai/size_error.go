package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
	"github.com/CapSOSkw/ghc-proxy-go/internal/sse"
)

type codexClientKey struct{}

// Only use the client identity as a response format hint. Do not propagate
// the original headers or use them to authorize the request.
func withCodexClient(ctx context.Context, r *http.Request) context.Context {
	product, _, _ := strings.Cut(r.UserAgent(), "/")
	for _, client := range []string{product, r.Header.Get("Originator")} {
		name := strings.ToLower(strings.TrimSpace(client))
		if name == "codex" || name == "codex-cli" || strings.HasPrefix(name, "codex_") {
			return context.WithValue(ctx, codexClientKey{}, true)
		}
	}
	// App-server integrators choose their own product and originator.
	if r.Header.Get("X-Codex-Turn-Metadata") != "" &&
		(r.Header.Get("X-Codex-Window-Id") != "" || r.Header.Get("X-Codex-Exclude-Stream-Fields") != "") {
		return context.WithValue(ctx, codexClientKey{}, true)
	}
	return ctx
}

const (
	sizeAdvice          = " Reduce recent attachments or shorten the input and retry."
	upstreamSizeMessage = "Upstream HTTP 413: request too large." + sizeAdvice
)

// Call only after size recovery has been exhausted. The caller records the
// actual upstream status and retains the original response for other clients.
func writeSizeError(ctx context.Context, w http.ResponseWriter, out *sse.Writer) bool {
	return writeCodexSizeError(ctx, w, out, upstreamSizeMessage)
}

func writeLocalSizeError(ctx context.Context, w http.ResponseWriter) bool {
	return writeCodexSizeError(ctx, w, nil, "Request exceeds the local proxy's max_body_bytes limit."+sizeAdvice)
}

func writeStreamSizeError(ctx context.Context, out *sse.Writer) bool {
	return writeCodexSizeError(ctx, nil, out, "Upstream rejected the request as too large."+sizeAdvice)
}

// Codex 0.179 retries HTTP 413 even with x-should-retry: false, and also
// retries generic SSE errors. HTTP 400 or a terminal invalid_prompt failure
// stops the same request from being uploaded repeatedly.
func writeCodexSizeError(ctx context.Context, w http.ResponseWriter, out *sse.Writer, message string) bool {
	if ctx.Value(codexClientKey{}) != true {
		return false
	}
	if w != nil && (out == nil || !out.Started()) {
		w.Header().Set("X-Should-Retry", "false")
		httpx.OpenAIError(w, http.StatusBadRequest, "invalid_request_error", "request_too_large", message)
		return true
	}
	payload, _ := json.Marshal(map[string]any{
		"type": "response.failed",
		"response": map[string]any{
			"status": "failed", "output": []any{},
			"error": map[string]any{
				"code": "invalid_prompt", "type": "invalid_request_error", "message": message,
			},
		},
	})
	_ = out.Event("response.failed", payload)
	return true
}
