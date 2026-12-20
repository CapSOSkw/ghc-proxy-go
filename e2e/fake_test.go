package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	userCode    = "E2E-ONLY"
	deviceCode  = "synthetic-device-code"
	githubToken = "synthetic-github-token"
	copilot     = "synthetic-copilot-token"
	oauthClient = "01ab8ac9400c4e429b23"

	chatModel      = "gpt-e2e-chat"
	responsesModel = "gpt-6.3-astra"
	messagesModel  = "claude-e2e"
	refreshModel   = "gpt-e2e-refresh"
	chatText       = "Hello from fake Chat"
	responsesText  = "Hello from fake Responses"
	messagesText   = "Hello from fake Messages"
)

type upstreamCall struct {
	method, path, body string
	header             http.Header
}

type fakeCopilot struct {
	*httptest.Server
	calls            chan upstreamCall
	approved         atomic.Bool
	modelRefreshes   atomic.Int32
	pendingExchanges atomic.Int32
	responsesLimit   int
}

func newFakeCopilot(t *testing.T) *fakeCopilot {
	t.Helper()
	return newLimitedFakeCopilot(t, 0)
}

func newLimitedFakeCopilot(t *testing.T, responsesLimit int) *fakeCopilot {
	t.Helper()
	f := &fakeCopilot{calls: make(chan upstreamCall, 128), responsesLimit: responsesLimit}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeCopilot) drain() []upstreamCall {
	var out []upstreamCall
	for len(f.calls) > 0 {
		out = append(out, <-f.calls)
	}
	return out
}

func (f *fakeCopilot) serve(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		http.Error(w, "bad fixture request body", http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(strings.NewReader(string(b)))
	if r.URL.Path != "/verify" {
		select {
		case f.calls <- upstreamCall{r.Method, r.URL.Path, string(b), r.Header.Clone()}:
		default:
			http.Error(w, "too many fixture calls", http.StatusBadRequest)
			return
		}
	}
	bad := func() { http.Error(w, "unexpected fixture request", http.StatusBadRequest) }
	switch r.Method + " " + r.URL.Path {
	case "GET /verify":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!DOCTYPE html><title>Fake GitHub device approval</title><link rel="icon" href="data:,"><h1>Fake GitHub device approval</h1>
<form method="post"><label>Device code <input name="code" required></label><button>Authorize</button></form>`)
	case "POST /verify":
		if r.PostFormValue("code") != userCode {
			bad()
			return
		}
		f.approved.Store(true)
		fmt.Fprint(w, "Device approved")
	case "POST /login/device/code":
		if r.PostFormValue("client_id") != oauthClient || r.PostFormValue("scope") != "read:user copilot" {
			bad()
			return
		}
		fixtureJSON(w, map[string]any{
			"device_code": deviceCode, "user_code": userCode, "verification_uri": "http://" + r.Host + "/verify",
			"expires_in": 90, "interval": 1,
		})
	case "POST /login/oauth/access_token":
		if r.PostFormValue("client_id") != oauthClient || r.PostFormValue("device_code") != deviceCode ||
			r.PostFormValue("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
			bad()
			return
		}
		if !f.approved.Load() {
			f.pendingExchanges.Add(1)
			fixtureJSON(w, map[string]string{"error": "authorization_pending"})
			return
		}
		fixtureJSON(w, map[string]string{"access_token": githubToken})
	case "GET /copilot_internal/v2/token":
		if r.Header.Get("Authorization") != "token "+githubToken {
			bad()
			return
		}
		fixtureJSON(w, map[string]any{"token": copilot, "refresh_in": 1800})
	case "GET /models":
		if r.Header.Get("Authorization") != "Bearer "+copilot {
			bad()
			return
		}
		models := []map[string]any{
			fixtureModel(chatModel, "openai", "/chat/completions"),
			fixtureModel(responsesModel, "openai", "/responses"),
			fixtureModel(messagesModel, "anthropic", "/v1/messages"),
		}
		if f.modelRefreshes.Add(1) > 1 {
			models = append(models, fixtureModel(refreshModel, "openai", "/responses"))
		}
		fixtureJSON(w, map[string]any{"object": "list", "data": models})
	case "POST /chat/completions", "POST /v1/responses", "POST /v1/messages":
		var args struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		if r.Header.Get("Authorization") != "Bearer "+copilot || json.Unmarshal(b, &args) != nil {
			bad()
			return
		}
		switch {
		case r.URL.Path == "/chat/completions" && args.Model == chatModel:
			fakeChat(w, args.Stream)
		case r.URL.Path == "/v1/responses" && args.Model == responsesModel:
			if f.responsesLimit > 0 && len(b) > f.responsesLimit {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				fmt.Fprint(w, `{"error":{"code":"request_too_large"}}`)
				return
			}
			fakeResponses(w, args.Stream)
		case r.URL.Path == "/v1/messages" && args.Model == messagesModel:
			fakeMessages(w, args.Stream)
		default:
			bad()
		}
	default:
		http.NotFound(w, r)
	}
}

func fixtureModel(id, vendor, endpoint string) map[string]any {
	return map[string]any{
		"id": id, "name": id, "vendor": vendor, "supported_endpoints": []string{endpoint},
		"capabilities": map[string]any{
			"limits": map[string]int{"max_context_window_tokens": 128000, "max_prompt_tokens": 120000, "max_output_tokens": 8000},
		},
	}
}

func fixtureJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func rawJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, body)
}

func fakeChat(w http.ResponseWriter, stream bool) {
	if !stream {
		rawJSON(w, `{"id":"chatcmpl_fake","object":"chat.completion","model":"`+chatModel+`","choices":[{"index":0,"message":{"role":"assistant","content":"`+chatText+`"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`)
		return
	}
	// Omit [DONE] so the client test also proves the proxy supplies it at EOF.
	writeStream(w, false,
		`{"id":"chatcmpl_fake","object":"chat.completion.chunk","model":"`+chatModel+`","choices":[{"index":0,"delta":{"role":"assistant","content":"`+chatText+`"}}]}`,
		`{"id":"chatcmpl_fake","object":"chat.completion.chunk","model":"`+chatModel+`","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"id":"chatcmpl_fake","object":"chat.completion.chunk","model":"`+chatModel+`","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20,"prompt_tokens_details":{"cached_tokens":3}}}`,
	)
}

func fakeResponses(w http.ResponseWriter, stream bool) {
	if !stream {
		rawJSON(w, `{"id":"resp_fake","object":"response","status":"completed","model":"`+responsesModel+`","output":[{"id":"item_initial","type":"message","role":"assistant","content":[{"type":"output_text","text":"`+responsesText+`"}]}],"usage":{"input_tokens":21,"output_tokens":9,"total_tokens":30}}`)
		return
	}
	writeStream(w, true,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"item_initial","type":"message","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"item_changed_1","delta":"`+responsesText+`"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"item_changed_2","type":"message","role":"assistant","content":[{"type":"output_text","text":"`+responsesText+`"}]}}`,
		`{"type":"response.completed","response":{"id":"resp_fake","output":[{"id":"item_changed_3","type":"message","role":"assistant"}],"usage":{"input_tokens":22,"output_tokens":10,"total_tokens":32,"input_tokens_details":{"cached_tokens":4}}}}`,
	)
}

func fakeMessages(w http.ResponseWriter, stream bool) {
	if !stream {
		rawJSON(w, `{"id":"msg_fake","type":"message","role":"assistant","model":"`+messagesModel+`","content":[{"type":"text","text":"`+messagesText+`"}],"stop_reason":"end_turn","usage":{"input_tokens":31,"output_tokens":11}}`)
		return
	}
	writeStream(w, true,
		`{"type":"message_start","message":{"id":"msg_fake","type":"message","role":"assistant","model":"`+messagesModel+`","content":[],"usage":{"input_tokens":32,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+messagesText+`"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":12}}`,
		`{"type":"message_stop"}`,
	)
}

func writeStream(w http.ResponseWriter, named bool, frames ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, data := range frames {
		if named {
			// Named event fixtures all start with their JSON type.
			event, _, _ := strings.Cut(strings.TrimPrefix(data, `{"type":"`), `"`)
			fmt.Fprintf(w, "event: %s\n", event)
		}
		fmt.Fprintf(w, "data: %s\n\n", data)
		w.(http.Flusher).Flush()
	}
}
