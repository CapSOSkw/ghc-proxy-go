package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

type catalog struct{ core.Catalog }

func (catalog) Resolve(id string) string {
	if id == "alias" {
		return "both"
	}
	return id
}
func (catalog) EnsureLoaded(context.Context) bool { return true }
func (catalog) Get(id string) (core.Model, bool) {
	endpoints, ok := map[string][]string{
		"both":     {"/v1/chat/completions", "/responses"},
		"chat":     {"/chat/completions"},
		"GPT-only": {"/v1/responses"},
		"other":    {"/v1/messages"},
	}[id]
	return core.Model{ID: id, SupportedEndpoints: endpoints}, ok
}

type upstreamFunc func(context.Context, core.UpstreamRequest) (*http.Response, error)

func (f upstreamFunc) Do(ctx context.Context, req core.UpstreamRequest) (*http.Response, error) {
	return f(ctx, req)
}

func localUpstream(t *testing.T, h http.HandlerFunc) core.Upstream {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	return upstreamFunc(func(ctx context.Context, req core.UpstreamRequest) (*http.Response, error) {
		r, err := http.NewRequestWithContext(ctx, req.Method, server.URL+req.Path, bytes.NewReader(req.Body))
		if err != nil {
			return nil, err
		}
		r.Header = req.Header.Clone()
		return server.Client().Do(r)
	})
}

type metadata struct {
	core.RequestRecord
	usages int
}

func (m *metadata) SetModel(a, b string)    { m.Model, m.UpstreamModel = a, b }
func (m *metadata) SetStream(v bool)        { m.Stream = v }
func (m *metadata) SetUpstreamStatus(s int) { m.UpstreamStatus = s }
func (m *metadata) SetUsage(i, o, c int) {
	m.usages++
	m.InputTokens, m.OutputTokens, m.CachedTokens = i, o, c
}
func (m *metadata) SetError(msg string) { m.Error = msg }

func handler(cfg *config.Config, up core.Upstream) http.Handler {
	mux := http.NewServeMux()
	Register(mux, core.Deps{Config: cfg, Catalog: catalog{}, Upstream: up})
	return mux
}

func run(cfg *config.Config, up core.Upstream, path, body string) (*httptest.ResponseRecorder, *metadata) {
	w := httptest.NewRecorder()
	m := new(metadata)
	r := httptest.NewRequestWithContext(core.WithMeta(context.Background(), m), "POST", path, strings.NewReader(body))
	handler(cfg, up).ServeHTTP(w, r)
	return w, m
}

func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestRoutingAndUsage(t *testing.T) {
	for _, tc := range []struct{ route, requested, resolved, path string }{
		{"/v1/chat/completions", "alias", "both", "/chat/completions"},
		{"/chat/completions", "chat", "chat", "/chat/completions"},
		{"/chat/completions", "unknown", "unknown", "/chat/completions"},
		{"/chat/completions", "GPT-only", "", ""},
		{"/chat/completions", "other", "", ""},
		{"/v1/responses", "alias", "both", "/v1/responses"},
		{"/responses", "GPT-only", "GPT-only", "/v1/responses"},
		{"/responses", "chat", "", ""},
		{"/responses", "unknown", "", ""},
	} {
		t.Run(tc.route+"/"+tc.requested, func(t *testing.T) {
			body := `{ "model": "` + tc.requested + `", "seed": 9007199254740993 }`
			result := `{ "usage": {"prompt_tokens":4,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":3}} }`
			if tc.path == "/v1/responses" {
				result = `{ "usage": {"input_tokens":4,"output_tokens":7,"input_tokens_details":{"cached_tokens":3}} }`
			}
			up := upstreamFunc(func(_ context.Context, req core.UpstreamRequest) (*http.Response, error) {
				if req.Path != tc.path || req.Method != "POST" || tc.path == "" || !bytes.Contains(req.Body, []byte("9007199254740993")) || !bytes.Contains(req.Body, []byte(`"`+tc.resolved+`"`)) {
					t.Fatalf("unexpected upstream request: %+v %s", req, req.Body)
				}
				if tc.requested == tc.resolved && string(req.Body) != body {
					t.Fatalf("unnecessary rewrite: %s", req.Body)
				}
				return reply(201, result), nil
			})
			w, m := run(config.Default(), up, tc.route, body)
			if tc.path == "" {
				if w.Code != 400 || m.Error != "unsupported_model" || !strings.Contains(w.Body.String(), `"code":"unsupported_model"`) || (tc.requested == "GPT-only" && !strings.Contains(w.Body.String(), "/v1/responses")) {
					t.Fatalf("rejection: %d %s", w.Code, w.Body)
				}
				return
			}
			if w.Code != 201 || w.Body.String() != result || m.Model != tc.requested || m.UpstreamModel != tc.resolved || m.Stream || m.UpstreamStatus != 201 || m.InputTokens != 4 || m.OutputTokens != 7 || m.CachedTokens != 3 {
				t.Fatalf("got %d %s %+v", w.Code, w.Body, m)
			}
		})
	}
}

func TestNumberInvalid(t *testing.T) {
	for _, v := range []json.Number{"-1", "1.5", "9223372036854775808"} {
		if got, ok := number(v); ok || got != 0 {
			t.Errorf("number(%q) = %d, %t", v, got, ok)
		}
	}
}

func TestNonStreamErrors(t *testing.T) {
	const body = `{"model":"both"}`
	const detail = "synthetic private detail"
	for _, tc := range []struct {
		name             string
		err              error
		status, upstream int
		code             string
	}{
		{"signed out", fmt.Errorf("%s: %w", detail, core.ErrNotSignedIn), 401, 0, "not_signed_in"},
		{"transport", fmt.Errorf("%s", detail), 502, 0, "upstream_error"},
		{"body read", nil, 502, 200, "upstream_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))}, nil
			})
			w, m := run(config.Default(), up, chatPath, body)
			if w.Code != tc.status || m.UpstreamStatus != tc.upstream || m.Error != tc.code ||
				!strings.Contains(w.Body.String(), `"code":"`+tc.code+`"`) || strings.Contains(w.Body.String(), detail) {
				t.Fatalf("got %d %s %+v", w.Code, w.Body, m)
			}
		})
	}
	t.Run("upstream HTTP rejection", func(t *testing.T) {
		up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
			resp := reply(429, detail)
			resp.Header.Set("Retry-After", "90")
			resp.Header.Set("Content-Type", "text/plain")
			return resp, nil
		})
		w, m := run(config.Default(), up, responsesPath, body)
		if w.Code != 429 || m.UpstreamStatus != 429 || m.Error != "upstream_http_error" ||
			w.Body.String() != detail || w.Header().Get("Retry-After") != "90" || w.Header().Get("Content-Type") != "text/plain" {
			t.Fatalf("got %d %s %v %+v", w.Code, w.Body, w.Header(), m)
		}
	})
}

func TestRequestHeaders(t *testing.T) {
	cases := []struct{ path, field, initiator, vision string }{
		{chatPath, `"messages":[{"role":"user","content":"image_url"}]`, "user", ""},
		{chatPath, `"messages":[{"role":"tool"}]`, "agent", ""},
		{chatPath, `"messages":[{"role":"assistant"},{"role":"user","content":[{"type":"image_url"}]}]`, "agent", "true"},
		{responsesPath, `"input":"assistant"`, "user", ""},
		{responsesPath, `"input":[{"type":"input_image"}]`, "user", "true"},
		{responsesPath, `"input":[{"role":"assistant"},{"content":[{"type":"input_image"}]}]`, "agent", "true"},
		{responsesPath, `"input":[{"role":"tool","content":[{"type":"image_url"}]}]`, "user", ""},
	}
	for _, tc := range cases {
		checkHeaders(t, tc.path, tc.field, tc.initiator, tc.vision)
	}
	for _, kind := range []string{"function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "reasoning"} {
		checkHeaders(t, responsesPath, fmt.Sprintf(`"input":[{"type":%q},{"role":"user"}]`, kind), "agent", "")
	}
}

func checkHeaders(t *testing.T, path, field, initiator, vision string) {
	t.Helper()
	up := upstreamFunc(func(_ context.Context, req core.UpstreamRequest) (*http.Response, error) {
		if req.Header.Get("X-Initiator") != initiator || req.Header.Get("Copilot-Vision-Request") != vision {
			t.Errorf("headers for %s: %v", field, req.Header)
		}
		return reply(200, "{}"), nil
	})
	if w, _ := run(config.Default(), up, path, `{"model":"both",`+field+"}"); w.Code != 200 {
		t.Fatal(w.Body)
	}
}

func TestResponsesCleanup(t *testing.T) {
	body := `{"model":"both","input":[{"content":"lineBREAKtwo","tools":[{"type":"namespace","name":"ns","description":" ","tools":[{"name":"f","description":"\t"},{"name":"g"}]}]}],"tools":[{"type":"image_generation"},{"type":"web_search"},{"type":"web_search_preview"},{"name":"h","description":"kept"},{"name":"top","description":""}]}`
	for _, model := range []string{"both", "GPT-only"} {
		up := upstreamFunc(func(_ context.Context, req core.UpstreamRequest) (*http.Response, error) {
			got := string(req.Body)
			for _, s := range []string{`"linetwo"`, `"Tools in the ns namespace."`, `"Tool: f."`, `"Tool: top."`, `{"name":"g"}`, `"web_search_preview"`, `"kept"`} {
				if !strings.Contains(got, s) {
					t.Errorf("missing %s in %s", s, got)
				}
			}
			if strings.Contains(got, "image_generation") || strings.Contains(got, `"web_search"`) != (model == "GPT-only") {
				t.Errorf("wrong filter: %s", got)
			}
			return reply(200, "{}"), nil
		})
		w, _ := run(config.Default(), up, responsesPath, strings.NewReplacer("both", model, "BREAK", "\r\n").Replace(body))
		if w.Code != 200 {
			t.Fatal(w.Body)
		}
	}
}

func TestInputLimits(t *testing.T) {
	for _, tc := range []struct {
		path, body string
		code       int
	}{
		{chatPath, "{\"model\":\"bo\nth\"}", 400},
		{responsesPath, `{"model":"both"}{}`, 400},
		{responsesPath, `{"model":"both","x":` + strings.Repeat("[", 100) + strings.Repeat("]", 100) + "}", 400},
		{responsesPath, `{"model":"both"}` + strings.Repeat(" ", 256), 413},
		{responsesPath, `[]`, 400},
		{chatPath, `{}`, 400},
	} {
		cfg := config.Default()
		cfg.MaxBodyBytes = 256
		w, m := run(cfg, nil, tc.path, tc.body)
		if w.Code != tc.code || m.Error == "" {
			t.Errorf("%s: got %d", tc.body, w.Code)
		}
	}
}

// unloaded is a catalog whose startup load failed.
type unloaded struct{ catalog }

func (unloaded) EnsureLoaded(context.Context) bool { return false }
func (unloaded) Get(string) (core.Model, bool)     { return core.Model{}, false }

func TestUnloadedCatalogDefersToUpstream(t *testing.T) {
	var path string
	up := upstreamFunc(func(_ context.Context, req core.UpstreamRequest) (*http.Response, error) {
		path = req.Path
		return reply(200, `{}`), nil
	})
	mux := http.NewServeMux()
	Register(mux, core.Deps{Config: config.Default(), Catalog: unloaded{}, Upstream: up})
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(core.WithMeta(context.Background(), new(metadata)), "POST", "/v1/responses", strings.NewReader(`{"model":"unknown"}`))
	mux.ServeHTTP(w, r)
	if w.Code != 200 || path != responsesPath {
		t.Fatalf("status=%d upstream path=%q body=%s", w.Code, path, w.Body)
	}
}
