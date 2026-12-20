package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

type testLogin struct {
	core.TokenSource
	ctx context.Context
}

func (t *testLogin) LoginContext() context.Context { return t.ctx }

func mediaPost(h http.Handler, thread, body string) (*httptest.ResponseRecorder, *metadata) {
	m := new(metadata)
	r := httptest.NewRequestWithContext(core.WithMeta(context.Background(), m), "POST", responsesPath, strings.NewReader(body))
	r.Header.Set("User-Agent", "codex_cli_rs/0.179.0")
	if thread != "" {
		r.Header.Set("Thread-Id", thread)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w, m
}

func TestThreadMediaMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		login, cancel := context.WithCancel(t.Context())
		defer cancel()
		tokens := &testLogin{ctx: login}
		hits := 0
		up := upstreamFunc(func(_ context.Context, r core.UpstreamRequest) (*http.Response, error) {
			hits++
			if strings.Contains(string(r.Body), "BBBBBBBB") {
				return reply(413, ""), nil
			}
			return reply(200, frame(`{"type":"response.completed"}`)), nil
		})
		cfg := config.Default()
		h := http.NewServeMux()
		Register(h, core.Deps{Config: cfg, Upstream: up, Tokens: tokens, Catalog: catalog{}})
		check := func(thread, body string, preflight bool) {
			t.Helper()
			hits = 0
			w, m := mediaPost(h, thread, body)
			if m.Error != "" || !strings.Contains(w.Body.String(), "response.completed") || m.Preflight != preflight || m.OmittedMedia != 1 || m.RetryBytes >= len(body) || m.RequestBytes != len(body) || m.SizeRecovered == preflight || m.SizeRejected == preflight {
				t.Fatalf("preflight=%v got %+v", preflight, m)
			}
			if preflight && (hits != 1 || m.InitialUpstreamStatus != 200) || !preflight && (hits != 2 || m.InitialUpstreamStatus != 413) {
				t.Fatal(hits, m)
			}
		}
		body := mediaRequest(true)
		check("one", body, false)
		for i := 0; i < 10; i++ {
			check("one", strings.Replace(body, "continue", "continue"+strings.Repeat("!", i), 1), true)
		}
		check("two", body, false)
		check("one", strings.Replace(body, "both", "GPT-only", 1), false)
		check("", body, false)
		check("", body, false)
		check("one", body, true)
		cancel()
		tokens.ctx = t.Context()
		check("one", body, false)
		check("one", body, true)
		time.Sleep(31 * time.Minute)
		check("one", body, false)
	})
}

func TestSizeFailureShortCircuit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		changed := `{"model":"both","stream":true,"input":"edited"}`
		calls := 0
		h := handler(config.Default(), upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
			calls++
			return reply(413, "not returned"), nil
		}))
		for _, tc := range []struct {
			thread, body string
			blocked      bool
		}{
			{"one", streaming, false}, {"one", streaming, true}, {"two", streaming, false}, {"one", changed, false}, {"one", changed, true},
		} {
			before := calls
			w, m := mediaPost(h, tc.thread, tc.body)
			if w.Code != 400 || m.CachedRejection != tc.blocked || (calls == before) != tc.blocked || m.Error != "request_too_large" {
				t.Fatal(calls, w.Body, m)
			}
		}
		time.Sleep(61 * time.Second)
		if _, m := mediaPost(h, "one", changed); m.CachedRejection {
			t.Fatal("expired rejection still in effect")
		}
	})
}

func TestTransientAfterSizeErrorIsNotCached(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"limited", 429, ""}, {"transport", 0, ""}, {"empty", 200, ""}, {"stream", 200, frame(`{"type":"error","code":"server_error"}`)},
		{"incomplete", 200, frame(`{"type":"response.incomplete"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := handler(config.Default(), upstreamFunc(func(_ context.Context, r core.UpstreamRequest) (*http.Response, error) {
				calls++
				if calls == 1 {
					return reply(200, frame(`{"type":"error","code":"request_too_large"}`)), nil
				}
				if calls > 2 {
					return reply(200, frame(`{"type":"response.completed"}`)), nil
				}
				if tc.code == 0 {
					return nil, errors.New("offline")
				}
				return reply(tc.code, tc.body), nil
			}))
			body := mediaRequest(true)
			w, m := mediaPost(h, "one", body)
			if m.SizeRecovered || strings.Contains(w.Body.String(), "invalid_prompt") || m.Error == "request_too_large" {
				t.Fatal(w.Body, m)
			}
			w, m = mediaPost(h, "one", body)
			if calls != 3 || m.CachedRejection || m.Preflight || !strings.Contains(w.Body.String(), "response.completed") {
				t.Fatal(w.Body, m, calls)
			}
		})
	}
}

func TestCodexVisibleOutputPreventsSizeRecovery(t *testing.T) {
	first := frame(`{"type":"response.output_item.added","item":{"type":"function_call"}}`)
	fail := frame(`{"type":"error","code":"request_too_large"}`)
	calls := 0
	h := handler(config.Default(), upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
		calls++
		return reply(200, first+fail), nil
	}))
	for i := 1; i <= 2; i++ {
		w, m := mediaPost(h, "a", mediaRequest(true))
		if w.Body.String() != first+fail || calls != i || m.CachedRejection || m.OmittedMedia > 0 {
			t.Fatal(w.Body, m, calls)
		}
	}
}

func TestConsecutiveUserAttachmentsRemainCurrent(t *testing.T) {
	img := testMediaPNG(t, false)
	body := `{"input":[{"role":"user","content":[{"type":"input_image","image_url":"` + img + `"}]},{"role":"user","content":"please render"},{"type":"function_call","name":"preview","call_id":"x"},{"type":"function_call_output","call_id":"x","output":"OK"}]}`
	if _, _, ok := optimizeMedia(t.Context(), core.UpstreamRequest{Body: []byte(body)}, 1, 320, 75); ok {
		t.Fatal("rewrote current user media")
	}
}
