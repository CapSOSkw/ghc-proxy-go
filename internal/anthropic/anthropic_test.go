package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

type catalog struct {
	core.Catalog
	entry core.Model
}

func (c catalog) EnsureLoaded(context.Context) bool { return c.entry.ID != "" }
func (c catalog) Get(id string) (core.Model, bool) {
	if id == c.entry.ID {
		return c.entry, true
	}
	return core.Model{}, false
}
func (c catalog) Resolve(id string) string {
	if id == "alias" {
		return c.entry.ID
	}
	return id
}

type upstream func(context.Context, core.UpstreamRequest) (*http.Response, error)

func (f upstream) Do(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
	return f(ctx, r)
}

type record struct{ core.RequestRecord }

func (r *record) SetModel(a, b string)         { r.Model, r.UpstreamModel = a, b }
func (r *record) SetStream(stream bool)        { r.Stream = stream }
func (r *record) SetUpstreamStatus(status int) { r.UpstreamStatus = status }
func (r *record) SetUsage(in, out, cached int) {
	r.InputTokens, r.OutputTokens, r.CachedTokens = in, out, cached
}
func (r *record) SetError(msg string) { r.Error = msg }

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Retry-After": {"62"}}}
}

func deps(up upstream, endpoints ...string) core.Deps {
	cfg := config.Default()
	cfg.SSEKeepaliveInterval = 0
	return core.Deps{Config: cfg, Catalog: catalog{entry: core.Model{ID: "model", SupportedEndpoints: endpoints, ReasoningEfforts: []string{"low", "medium", "high"}}}, Upstream: up}
}

func request(d core.Deps, path, body string, h http.Header) (*httptest.ResponseRecorder, *record) {
	mux := http.NewServeMux()
	Register(mux, d)
	meta := &record{}
	r := httptest.NewRequestWithContext(core.WithMeta(context.Background(), meta), "POST", path, strings.NewReader(body))
	if h != nil {
		r.Header = h
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w, meta
}

func decode(t *testing.T, b []byte) object {
	t.Helper()
	v, err := httpx.Decode(b)
	if err != nil || !json.Valid(b) {
		t.Fatalf("invalid JSON %s: %v", b, err)
	}
	return v
}

func checkJSON(t *testing.T, b []byte, want string) {
	t.Helper()
	if !reflect.DeepEqual(decode(t, b), decode(t, []byte(want))) {
		t.Errorf("got %s, want %s", b, want)
	}
}

func TestRouting(t *testing.T) {
	for _, tc := range []struct{ endpoints, model, path string }{
		{"/responses /v1/messages /chat/completions", "alias", "/v1/messages"},
		{"/v1/responses", "alias", ""},
		{"/responses", "model", ""},
		{"/responses /v1/chat/completions", "model", "/chat/completions"},
		{"/chat/completions", "model", "/chat/completions"},
		{"/v1/images/generations /chat/completions", "alias", "/chat/completions"},
		{"/v1/images/generations /v1/messages", "model", "/v1/messages"},
		{"/v1/images/generations /responses", "model", ""},
		{"/v1/messages", "unknown", "/chat/completions"},
		{"", "offline", "/chat/completions"},
		{"", "alias", "/chat/completions"},
	} {
		t.Run(tc.endpoints+"-"+tc.model, func(t *testing.T) {
			var got core.UpstreamRequest
			d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
				got = r
				return response(200, `{"choices":[{"message":{"content":"ok"}}]}`), nil
			}, strings.Fields(tc.endpoints)...)
			if tc.model == "offline" {
				d.Catalog = catalog{}
			}
			w, m := request(d, messagesPath, fmt.Sprintf(`{"model":%q,"messages":[]}`, tc.model), nil)
			if got.Path != tc.path || m.Model != tc.model || m.UpstreamModel != d.Catalog.Resolve(tc.model) {
				t.Fatalf("request %+v, meta %+v", got, m)
			}
			if tc.path == "" {
				e := obj(decode(t, w.Body.Bytes())["error"])
				if w.Code != 400 || e["type"] != "invalid_request_error" || !strings.Contains(str(e["message"]), "/v1/responses") || m.UpstreamStatus != 0 {
					t.Fatal(w, m)
				}
				if strings.Contains(tc.endpoints, "/images/") && strings.Contains(str(e["message"]), "only supports") {
					t.Error("mixed image and Responses model described as Responses-only")
				}
			} else if got.Method != "POST" || w.Code != 200 || decode(t, got.Body)["model"] != m.UpstreamModel || m.UpstreamStatus != 200 || m.Stream {
				t.Fatal(w, m)
			}
		})
	}
}

func TestImageOnlyMessages(t *testing.T) {
	for _, tc := range []struct{ model, endpoints string }{
		{"canvas-a", "/v1/images/generations"},
		{"alias", "/v1/images/edits"},
		{"canvas-a", "/v1/images/generations /v1/images/edits"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.model, tc.endpoints, stream), func(t *testing.T) {
				var calls int
				d := deps(func(_ context.Context, r core.UpstreamRequest) (*http.Response, error) {
					calls++
					t.Errorf("unexpected dispatch to %s", r.Path)
					return response(500, `{}`), nil
				})
				d.Catalog = catalog{entry: core.Model{ID: "canvas-a", SupportedEndpoints: strings.Fields(tc.endpoints)}}
				body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"max_tokens":1,"stream":%t}`, tc.model, stream)
				w, meta := request(d, messagesPath, body, nil)
				if w.Code != 400 || calls != 0 || meta.UpstreamStatus != 0 || meta.Stream != stream ||
					obj(decode(t, w.Body.Bytes())["error"])["type"] != "invalid_request_error" {
					t.Fatalf("status=%d calls=%d stream=%t", w.Code, calls, meta.Stream)
				}
			})
		}
	}
}

func TestDirectHeadersAndUsage(t *testing.T) {
	const result = `{ "usage": {"input_tokens":19,"output_tokens":3,"cache_read_input_tokens":2} }`
	for _, tc := range []struct {
		body     string
		in, want http.Header
	}{
		{`{ "model":"model", "messages":[{"role":"user","content":"hi"}] }`, http.Header{"Anthropic-Version": {""}, "Authorization": {"synthetic"}}, http.Header{"X-Initiator": {"user"}, "Anthropic-Version": {"2023-06-01"}}},
		{`{"model":"model","messages":[{"role":"assistant","content":"hi"},{"role":"user","content":[{"type":"image"}]}]}`, http.Header{"Anthropic-Version": {"custom"}, "Anthropic-Beta": {"beta-a,beta-b"}, "X-Api-Key": {"synthetic"}}, http.Header{"X-Initiator": {"agent"}, "Copilot-Vision-Request": {"true"}, "Anthropic-Version": {"custom"}, "Anthropic-Beta": {"beta-a,beta-b"}}},
	} {
		d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
			if !reflect.DeepEqual(r.Header, tc.want) || string(r.Body) != tc.body {
				t.Errorf("headers %v body %s", r.Header, r.Body)
			}
			return response(200, result), nil
		}, messagesPath)
		w, m := request(d, messagesPath, tc.body, tc.in)
		if w.Body.String() != result || m.InputTokens != 19 || m.OutputTokens != 3 || m.CachedTokens != 2 {
			t.Fatal(w, m)
		}
	}
}

func TestDirectShims(t *testing.T) {
	const input = `{
  "model":"model","unknown":1,"cache_control":{"type":"ephemeral"},
  "messages":[
   {"role":"assistant","content":[{"type":"thinking","signature":"ghc-api:responses-reasoning:v1:x"}]},
   {"role":"assistant","content":[{"type":"thinking","signature":"ghc-api:responses-reasoning:v1:y"},{"type":"thinking","signature":"native"}]},
   {"role":"user","content":[{"type":"text","text":"ok","cache_control":{"type":"ephemeral","scope":"global","ttl":"5m"}}]}],
  "system":[{"type":"text","text":"x-anthropic-billing-header: 1"},{"type":"text","text":"ok","cache_control":{"type":"ephemeral","scope":"global"}},{"type":"text","text":"x-anthropic-billing-header: 2"}],
  "tools":[{"name":"a","cache_control":{"type":"ephemeral","scope":"org"}},{"name":"b","cache_control":{"type":"other","scope":"keep"}}],
  "thinking":{"type":"enabled","budget_tokens":20000},"output_config":{"effort":null,"other":true},"max_tokens":20000,
  "metadata":{"n":9007199254740993},"stream":false,"temperature":0,"top_k":1,"top_p":1,"stop_sequences":[],"service_tier":"auto","tool_choice":{"type":"any"}
 }`
	const want = `{
  "model":"model",
  "messages":[{"role":"assistant","content":[{"type":"thinking","signature":"native"}]},
   {"role":"user","content":[{"type":"text","text":"ok","cache_control":{"type":"ephemeral","ttl":"5m"}}]}],
  "system":[{"type":"text","text":"ok","cache_control":{"type":"ephemeral"}}],
  "tools":[{"name":"a","cache_control":{"type":"ephemeral"}},{"name":"b","cache_control":{"type":"other","scope":"keep"}}],
  "thinking":{"type":"adaptive"},"output_config":{"effort":"high","other":true},"max_tokens":36384,
  "metadata":{"n":9007199254740993},"stream":false,"temperature":0,"top_k":1,"top_p":1,"stop_sequences":[],"service_tier":"auto","tool_choice":{"type":"any"}
 }`
	d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
		checkJSON(t, r.Body, want)
		return response(200, "{}"), nil
	}, messagesPath)
	if w, _ := request(d, messagesPath, input, nil); w.Code != 200 {
		t.Fatal(w)
	}
}

func TestThinkingBeforeEffortAndFallback(t *testing.T) {
	for _, tc := range []struct {
		budget, maxTokens       int
		effort, supported, want string
		max                     int
	}{
		{0, 10, "", "medium", "medium", 10}, {1, 1, "", "low", "low", 2},
		{4095, 4096, "", "low", "low", 4096}, {4096, 9, "", "medium", "medium", 8192},
		{16383, 1, "", "medium", "medium", 32766}, {16384, 2, "", "high", "high", 32768},
		{5, 1, "high", "high", "high", 10}, {5, 1, "HIGH", "high", "", 10},
		{5, 1, "", "high", "", 10}, {5, 1, "low", "", "", 10},
	} {
		p := decode(t, []byte(fmt.Sprintf(`{"thinking":{"type":"enabled","budget_tokens":%d},"max_tokens":%d,"output_config":{"other":true}}`, tc.budget, tc.maxTokens)))
		if tc.effort != "" {
			obj(p["output_config"])["effort"] = tc.effort
		}
		applyShims(p, strings.Fields(tc.supported))
		b, _ := json.Marshal(p)
		typ := "adaptive"
		if tc.supported == "" {
			typ = "enabled"
		}
		if obj(p["thinking"])["type"] != typ || str(obj(p["output_config"])["effort"]) != tc.want || (tc.want == "" && p["output_config"] != nil) || number(decode(t, b)["max_tokens"]) != tc.max {
			t.Errorf("%+v => %s", tc, b)
		}
	}
}

func TestNotSignedIn(t *testing.T) {
	d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
		return nil, fmt.Errorf("wrapped: %w", core.ErrNotSignedIn)
	}, messagesPath)
	for _, body := range []string{`{"model":"model","messages":[]}`, streamBody} {
		w, m := request(d, messagesPath, body, nil)
		if w.Code != 401 || m.UpstreamStatus != 0 || obj(decode(t, w.Body.Bytes())["error"])["type"] != "authentication_error" {
			t.Fatal(w, m)
		}
	}
}

func TestIntegralDecimalTokens(t *testing.T) {
	p := decode(t, []byte(`{"thinking":{"type":"enabled","budget_tokens":4095.00},"max_tokens":32000.0}`))
	applyShims(p, []string{"low", "medium", "high"})
	if number(p["max_tokens"]) != 32000 || obj(p["output_config"])["effort"] != "low" {
		t.Fatal(p)
	}
	if number(json.Number("9007199254740993.0")) != 9007199254740993 || number(json.Number("1.5")) != 0 {
		t.Fatal("lost integer precision or accepted fractional tokens")
	}
}

func TestCommaSeparatedOrphans(t *testing.T) {
	const input = `{"model":"model","messages":[{"role":"user","content":[
		{"type":"tool_result","tool_use_id":"toolu_1"},{"type":"tool_result","tool_use_id":"toolu_2"},
		{"type":"tool_result","tool_use_id":"toolu_3"},{"type":"tool_result","tool_use_id":"call-4"},
		{"type":"tool_result","tool_use_id":"toolu_keep"}]}]}`
	attempts := 0
	d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
		attempts++
		if attempts == 1 {
			return response(400, "unexpected `tool_use_id` found in `tool_result` blocks: toolu_1, toolu_2,toolu_3, call-4. Other toolu_keep"), nil
		}
		checkJSON(t, r.Body, `{"model":"model","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_keep"}]}]}`)
		return response(200, "{}"), nil
	}, messagesPath)
	w, _ := request(d, messagesPath, input, nil)
	if w.Code != 200 || attempts != 2 {
		t.Fatal(w, attempts)
	}
}

func TestOrphanRetry(t *testing.T) {
	const input = `{"model":"model","messages":[
  {"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1"}]},
  {"role":"assistant","content":[{"type":"tool_result","tool_use_id":"call_1"}]},
  {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_A-1"},{"type":"tool_result","tool_use_id":"toolu_B_2"},{"type":"text","text":"keep"}]}]}`
	attempts := 0
	d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
		attempts++
		switch attempts {
		case 1:
			return response(400, "unexpected `tool_use_id` found in `tool_result` blocks: call_1. Other toolu_A-1"), nil
		case 2:
			if strings.Count(string(r.Body), "call_1") != 1 || !strings.Contains(string(r.Body), "toolu_A-1") {
				t.Fatal(string(r.Body))
			}
			return response(400, "tool_result tool_use_id toolu_A-1 and toolu_B_2"), nil
		case 3:
			checkJSON(t, r.Body, `{"model":"model","messages":[{"role":"assistant","content":[{"type":"tool_result","tool_use_id":"call_1"}]},{"role":"user","content":[{"type":"text","text":"keep"}]}]}`)
		}
		return response(200, "{}"), nil
	}, messagesPath)
	w, m := request(d, messagesPath, input, nil)
	if w.Code != 200 || attempts != 3 || m.UpstreamStatus != 200 {
		t.Fatal(w, m, attempts)
	}
}

func TestRetryLimitAndErrors(t *testing.T) {
	const input = `{"model":"model","messages":[{"role":"user","content":[
  {"type":"tool_result","tool_use_id":"toolu_1"},{"type":"tool_result","tool_use_id":"toolu_2"},
  {"type":"tool_result","tool_use_id":"toolu_3"},{"type":"tool_result","tool_use_id":"toolu_4"}]}]}`
	for _, tc := range []struct {
		status   int
		msg      string
		attempts int
	}{
		{400, "tool_result tool_use_id toolu_%d", 4}, {400, "tool_use_id toolu_%d", 1},
		{400, "tool_result toolu_%d", 1}, {400, "tool_result tool_use_id toolu_other%d", 1},
		{403, "tool_result tool_use_id toolu_%d", 1}, {500, "tool_result tool_use_id toolu_%d", 1},
	} {
		attempts := 0
		var last string
		d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
			attempts++
			last = fmt.Sprintf(`{"error":"`+tc.msg+`"}`, attempts)
			return response(tc.status, last), nil
		}, messagesPath)
		w, m := request(d, messagesPath, input, nil)
		if attempts != tc.attempts || w.Code != tc.status || m.UpstreamStatus != tc.status || w.Body.String() != last || w.Header().Get("Retry-After") != "62" {
			t.Fatal(tc, attempts, w, m)
		}
	}
}

func TestCountTokensLocal(t *testing.T) {
	d := deps(nil)
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"model":"claude-a","system":"abcd","messages":[{"content":"a中😀"}],"tools":[]}`, 4},
		{`{"model":"claude-a","system":[{"type":"text","text":"abcd"}],"messages":[{"content":[{"type":"text","text":"文"},{"type":"tool_result","content":"abcd"},{"type":"tool_result","content":[{"type":"text","text":"字"}]},{"type":"tool_use","input":{"x":10}},{"type":"image","data":"ignored"}]}],"tools":[{}]}`, 353},
		{`{"model":"grok-a","tools":[{}]}`, 496},
		{`{"model":"GroK-a","tools":[{}]}`, 496},
		{`{"model":"CLAUDE-a","tools":[{}]}`, 347},
		{`{"model":"other","system":"12345"}`, 3},
		{`{"model":"claude-a","messages":[]}`, 0},
	} {
		w, m := request(d, "/v1/messages/count_tokens", tc.body, nil)
		if w.Code != 200 || m.InputTokens != tc.want || m.UpstreamStatus != 0 {
			t.Error(w, m)
		}
		checkJSON(t, w.Body.Bytes(), fmt.Sprintf(`{"input_tokens":%d}`, tc.want))
	}
}

func TestBadRequests(t *testing.T) {
	d := deps(nil)
	d.Config.MaxBodyBytes = 256
	for _, body := range []string{"null", "[]", "{}", "{", `{"model":"x","messages":[]}{}`,
		`{"model":"x","messages":[],"stream":"false"}`, `{"model":"x","model":"y","messages":[]}`,
		strings.Repeat("[", 101) + strings.Repeat("]", 101), strings.Repeat(" ", 257) + "{}"} {
		w, _ := request(d, messagesPath, body, nil)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_request_error") {
			t.Fatal(w)
		}
	}
}

// lateCatalog finishes its startup load inside EnsureLoaded.
type lateCatalog struct {
	catalog
	loaded *bool
}

func (c lateCatalog) EnsureLoaded(context.Context) bool { *c.loaded = true; return true }
func (c lateCatalog) Get(id string) (core.Model, bool) {
	if !*c.loaded {
		return core.Model{}, false
	}
	return c.catalog.Get(id)
}

func TestRoutingWaitsForCatalog(t *testing.T) {
	var got core.UpstreamRequest
	d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
		got = r
		return response(200, `{"content":[]}`), nil
	}, "/v1/messages")
	d.Catalog = lateCatalog{catalog: d.Catalog.(catalog), loaded: new(bool)}
	if w, _ := request(d, messagesPath, `{"model":"model","messages":[]}`, nil); w.Code != 200 || got.Path != messagesPath {
		t.Fatalf("status=%d upstream path=%q", w.Code, got.Path)
	}
}
