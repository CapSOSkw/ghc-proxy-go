package models

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

type fakeUpstream func(context.Context, core.UpstreamRequest) (*http.Response, error)

func (fn fakeUpstream) Do(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
	return fn(ctx, r)
}

func response(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
}

const fixture = `{"data":[null,"text",[],{},{"id":3},{"id":null},
{"id":"gpt-4o","name":"GPT-4o","vendor":"Azure OpenAI","provider":"wrong","extra":9007199254740993,
"supported_endpoints":["/responses",false],
"capabilities":{"limits":{"max_context_window_tokens":300,"max_prompt_tokens":200,"max_output_tokens":100},"supports":{"reasoning_effort":["low",null,"high"]}}},
{"id":"opus"}]}`

func TestCatalogRefresh(t *testing.T) {
	var failure string
	up := fakeUpstream(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
		if r.Method != "GET" || r.Path != "/models" || len(r.Body) != 0 {
			t.Errorf("request=%+v", r)
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 30*time.Second || time.Until(deadline) < 29*time.Second {
			t.Error("missing 30s deadline")
		}
		switch failure {
		case "":
			return response(fixture), nil
		case "transport":
			return nil, errors.New("private upstream detail")
		case "signed out":
			return nil, core.ErrNotSignedIn
		case "non-2xx":
			resp := response("private upstream detail")
			resp.StatusCode = 503
			return resp, nil
		default:
			return response(failure), nil
		}
	})
	c := NewCatalog(config.Default(), up, nil)
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := c.List()
	if len(got) != 2 || got[0].ID != "gpt-4o" || got[1].ID != "opus" {
		t.Fatalf("filtered models=%+v", got)
	}
	m := got[0]
	if m.Name != "GPT-4o" || m.Vendor != "Azure OpenAI" || !reflect.DeepEqual(m.SupportedEndpoints, []string{"/responses"}) || !reflect.DeepEqual(m.ReasoningEfforts, []string{"low", "high"}) || m.MaxContextWindowTokens != 300 || m.MaxPromptTokens != 200 || m.MaxOutputTokens != 100 {
		t.Fatalf("metadata=%+v", m)
	}
	raw, err := httpx.Decode(m.Raw)
	if err != nil || raw["provider"] != "copilot" || raw["extra"] != json.Number("9007199254740993") {
		t.Fatalf("raw=%s", m.Raw)
	}
	m.Raw[0] = '!'
	m.SupportedEndpoints[0] = "changed"
	single, ok := c.Get("gpt-4o")
	if !ok || single.Raw[0] != '{' || single.SupportedEndpoints[0] != "/responses" {
		t.Fatal("List leaked shared slices")
	}
	single.ReasoningEfforts[0] = "changed"
	saved := c.List()
	if saved[0].ReasoningEfforts[0] != "low" {
		t.Fatal("Get leaked shared slices")
	}
	if at, err := c.LastRefresh(); at.IsZero() || err != nil {
		t.Fatalf("refresh=%v %v", at, err)
	}
	for _, failure = range []string{"transport", "signed out", "non-2xx", "{", "{}", `{"data":null}`, `{"data":[]} {}`} {
		err := c.Refresh(t.Context())
		at, lastErr := c.LastRefresh()
		if err == nil || at.IsZero() || lastErr == nil || strings.Contains(lastErr.Error(), "private") || !reflect.DeepEqual(saved, c.List()) {
			t.Fatalf("failure=%q, err=%v, last=%v, models=%v", failure, err, lastErr, c.List())
		}
	}
	c.Clear()
	if at, err := c.LastRefresh(); !at.IsZero() || err != nil || len(c.List()) != 0 {
		t.Fatal("logout retained catalog or status")
	}
}

func TestResolve(t *testing.T) {
	cfg := config.Default()
	cfg.ModelMappings.Prefix["claude-"] = "short"
	cfg.ModelMappings.Exact["claude-opus-5-5-special"] = "exact"
	c := NewCatalog(cfg, fakeUpstream(func(context.Context, core.UpstreamRequest) (*http.Response, error) { return response(fixture), nil }), nil)
	c.EnsureLoaded(t.Context())
	for in, want := range map[string]string{
		"opus": "opus", "sonnet": "claude-sonnet-5-5", "claude-opus-5-5-special": "exact",
		"claude-opus-5-5-date": "claude-opus-5-5", "claude-any": "short", "unknown": "unknown",
	} {
		if got := c.Resolve(in); got != want {
			t.Errorf("Resolve(%q)=%q want %q", in, got, want)
		}
	}
	c.Clear()
	if c.Resolve("opus") != "claude-opus-5-5" {
		t.Error("mapping still shadowed after logout")
	}
}

func TestConcurrentEnsureAndLogout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var calls atomic.Int32
		c := NewCatalog(config.Default(), fakeUpstream(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
			n := calls.Add(1)
			if n == 1 {
				<-release
				return response(fixture), nil
			}
			return response(`{"data":[{"id":"new"}]}`), nil
		}), nil)
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() { c.EnsureLoaded(t.Context()) })
		}
		synctest.Wait()
		if calls.Load() != 1 {
			t.Errorf("lazy fetches=%d", calls.Load())
		}
		c.Clear()
		c.EnsureLoaded(t.Context())
		close(release)
		wg.Wait()
		if got := c.List(); len(got) != 1 || got[0].ID != "new" || calls.Load() != 2 {
			t.Fatalf("stale refresh committed: %v, calls=%d", got, calls.Load())
		}
	})
}

type loginUpstream struct {
	fakeUpstream
	login context.Context
}

func (u *loginUpstream) LoginContext() context.Context { return u.login }

func TestCatalogLoginInFlight(t *testing.T) {
	for _, kind := range []string{"explicit", "lazy", "no replacement"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, endA := context.WithCancel(t.Context())
				defer endA()
				b, endB := context.WithCancel(t.Context())
				defer endB()
				release := make(chan struct{})
				var calls atomic.Int32
				up := &loginUpstream{login: a, fakeUpstream: func(context.Context, core.UpstreamRequest) (*http.Response, error) {
					if calls.Add(1) == 1 {
						<-release // Model an upstream that ignores cancellation.
						return response(fixture), nil
					}
					return response(`{"data":[{"id":"new"}]}`), nil
				}}
				c := NewCatalog(config.Default(), up, nil)
				old := make(chan error, 1)
				go func() { old <- c.Refresh(t.Context()) }()
				synctest.Wait()
				endA()
				up.login = b
				if kind != "no replacement" {
					go func() {
						if kind == "explicit" {
							if err := c.Refresh(t.Context()); err != nil {
								t.Errorf("new refresh: %v", err)
							}
						} else if !c.EnsureLoaded(t.Context()) {
							t.Error("new lazy load failed")
						}
					}()
					synctest.Wait()
					if _, ok := c.GetForLogin("new", b); !ok || calls.Load() != 2 {
						t.Errorf("new login blocked on old fetch, calls=%d", calls.Load())
					}
				}
				close(release)
				if err := <-old; !errors.Is(err, context.Canceled) {
					t.Errorf("obsolete refresh returned %v", err)
				}
				synctest.Wait()
				if kind == "no replacement" {
					if at, err := c.LastRefresh(); !at.IsZero() || err != nil || len(c.List()) != 0 {
						t.Error("obsolete refresh published state")
					}
				}
				if !c.EnsureLoaded(t.Context()) || calls.Load() != 2 {
					t.Errorf("new login failed to recover, calls=%d", calls.Load())
				}
				if _, ok := c.GetForLogin("new", b); !ok || len(c.List()) != 1 {
					t.Error("new catalog missing after old refresh returned")
				}
			})
		})
	}
}

func TestCatalogLoginFailure(t *testing.T) {
	a, endA := context.WithCancel(t.Context())
	defer endA()
	b, endB := context.WithCancel(t.Context())
	defer endB()
	calls := 0
	up := &loginUpstream{login: a, fakeUpstream: func(context.Context, core.UpstreamRequest) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return response(fixture), nil
		case 2, 3:
			return nil, errors.New("offline")
		default:
			return response(`{"data":[{"id":"new"}]}`), nil
		}
	}}
	c := NewCatalog(config.Default(), up, nil)
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.Refresh(t.Context()) == nil || !c.EnsureLoaded(t.Context()) || calls != 2 || len(c.List()) != 2 {
		t.Fatal("failed same-login refresh lost cache")
	}
	endA()
	up.login = b
	if at, err := c.LastRefresh(); !at.IsZero() || err != nil || len(c.List()) != 0 {
		t.Error("old catalog or status visible after login change")
	}
	if c.Refresh(t.Context()) == nil {
		t.Fatal("expected first new refresh to fail")
	}
	if _, ok := c.Get("opus"); ok || len(c.List()) != 0 || c.Resolve("opus") == "opus" {
		t.Error("failed new refresh kept old models")
	}
	if !c.EnsureLoaded(t.Context()) || calls != 4 {
		t.Errorf("lazy load did not recover new login, calls=%d", calls)
	}
	if _, ok := c.GetForLogin("new", b); !ok {
		t.Error("wrong catalog owner after retry")
	}
}

func TestCatalogLoginLazyThrottle(t *testing.T) {
	a, endA := context.WithCancel(t.Context())
	defer endA()
	b, endB := context.WithCancel(t.Context())
	defer endB()
	calls := 0
	up := &loginUpstream{login: a, fakeUpstream: func(context.Context, core.UpstreamRequest) (*http.Response, error) {
		calls++
		return nil, errors.New("offline")
	}}
	c := NewCatalog(config.Default(), up, nil)
	for range 2 {
		c.EnsureLoaded(t.Context())
	}
	if calls != 1 {
		t.Fatal("missing same-login throttle")
	}
	endA()
	up.login = b
	for range 2 {
		c.EnsureLoaded(t.Context())
	}
	if calls != 2 {
		t.Fatalf("expected one attempt per login, calls=%d", calls)
	}
}

func TestModelRoutes(t *testing.T) {
	calls := 0
	c := NewCatalog(config.Default(), fakeUpstream(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return response(fixture), nil
		case 2:
			return response(`{"data":[{"id":"new"}]}`), nil
		default:
			return nil, errors.New("private upstream detail")
		}
	}), nil)
	mux := http.NewServeMux()
	Register(mux, core.Deps{Catalog: c})
	request := func(method, path string, status int) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != status || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("%s %s = %d, %s", method, path, w.Code, w.Body.String())
		}
		if status == 405 || (status == 404 && !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json")) {
			return nil
		}
		obj, err := httpx.Decode(w.Body.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return obj
	}
	want := map[string]any{"id": "gpt-4o", "object": "model", "type": "model", "created": json.Number("0"), "created_at": "1970-01-01T00:00:00Z", "owned_by": "Azure OpenAI", "display_name": "GPT-4o", "provider": "copilot"}
	for _, base := range []string{"/v1/models", "/models"} {
		list := request("GET", base, 200)
		data := list["data"].([]any)
		if list["object"] != "list" || list["has_more"] != false || len(data) != 2 || !reflect.DeepEqual(data[0], want) {
			t.Fatalf("list=%v", list)
		}
		if got := request("GET", base+"/gpt-4o", 200); !reflect.DeepEqual(got, want) {
			t.Errorf("single=%v", got)
		}
		missing := request("GET", base+"/missing", 404)
		if missing["error"].(map[string]any)["code"] != "model_not_found" {
			t.Errorf("404=%v", missing)
		}
		full := request("GET", base+"/full/", 200)
		raw := full["data"].([]any)[0].(map[string]any)
		if full["object"] != "list" || len(full) != 2 || raw["capabilities"] == nil || raw["supported_endpoints"] == nil || raw["provider"] != "copilot" || raw["extra"] != json.Number("9007199254740993") {
			t.Errorf("full=%v", full)
		}
		request("GET", base+"/full/unknown", 404)
	}
	if calls != 1 {
		t.Fatalf("lazy calls=%d", calls)
	}
	request("GET", "/v1/models/full/refresh", 405)
	request("POST", "/models/full/refresh", 404)
	refreshed := request("POST", "/v1/models/full/refresh", 200)
	if calls != 2 || !reflect.DeepEqual(refreshed, request("GET", "/models/full/", 200)) || refreshed["data"].([]any)[0].(map[string]any)["id"] != "new" {
		t.Fatalf("refresh=%v calls=%d", refreshed, calls)
	}
	request("POST", "/v1/models/full/refresh", 502)
	request("GET", "/models/new", 200)
	c.Clear()
	for range 2 {
		if list := request("GET", "/v1/models", 200); !reflect.DeepEqual(list["data"], []any{}) {
			t.Errorf("empty list=%v", list)
		}
	}
	if calls != 4 {
		t.Errorf("unexpected repeated lazy attempts: %d", calls)
	}
}

func TestImageModelDiscovery(t *testing.T) {
	const catalog = `{"data":[
		{"id":"canvas-a","supported_endpoints":["/v1/images/generations"],
		 "capabilities":{"type":"image","supports":{"formats":["png","jpeg"]}}},
		{"id":"canvas-b","supported_endpoints":["/v1/images/edits","/v1/images/generations"],
		 "capabilities":{"limits":{"max_images":2}}},
		{"id":"canvas-c","supported_endpoints":["/v1/images/edits"]},
		{"id":"microsoft-decision-1","supported_endpoints":["/v1/systemone"]},
		{"id":"microsoft-decision-1-1","supported_endpoints":["/v1/systemone"]},
		{"id":"gpt-6-luna-decisions","supported_endpoints":["/v1/decisions"]},
		{"id":"text","supported_endpoints":["/chat/completions"]}
	]}`
	c := NewCatalog(config.Default(), fakeUpstream(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
		return response(catalog), nil
	}), nil)
	mux := http.NewServeMux()
	Register(mux, core.Deps{Catalog: c})
	get := func(path string) []map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		var list struct{ Data []map[string]any }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Data) != 7 {
			t.Fatalf("incomplete catalog at %s", path)
		}
		return list.Data
	}
	summary := get("/v1/models")
	full := get("/v1/models/full/")
	var want struct{ Data []map[string]any }
	if err := json.Unmarshal([]byte(catalog), &want); err != nil {
		t.Fatal(err)
	}
	for i, model := range want.Data {
		if summary[i]["id"] != model["id"] {
			t.Errorf("wrong summary at index %d", i)
		}
		if model["id"] != "text" && !reflect.DeepEqual(summary[i]["supported_endpoints"], model["supported_endpoints"]) {
			t.Errorf("missing native endpoints for %s", model["id"])
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/v1/models/"+model["id"].(string), nil))
		var single map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &single) != nil || !reflect.DeepEqual(single, summary[i]) {
			t.Errorf("inconsistent summary for %s", model["id"])
		}
		model["provider"] = "copilot"
		if !reflect.DeepEqual(full[i], model) {
			t.Errorf("full metadata changed for %s", model["id"])
		}
	}
}

func TestCancelledLazyLoad(t *testing.T) {
	calls := 0
	c := NewCatalog(config.Default(), fakeUpstream(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
		calls++
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return response(fixture), nil
	}), nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c.EnsureLoaded(ctx)
	c.EnsureLoaded(t.Context())
	if calls != 2 || len(c.List()) != 2 {
		t.Fatalf("caller cancellation left catalog empty: %d calls", calls)
	}
}

func TestEnsureWaiterAfterCancellation(t *testing.T) {
	for _, kind := range []string{"lazy", "explicit"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				leader, cancel := context.WithCancel(t.Context())
				defer cancel()
				var calls atomic.Int32
				c := NewCatalog(config.Default(), fakeUpstream(func(ctx context.Context, _ core.UpstreamRequest) (*http.Response, error) {
					if calls.Add(1) == 1 {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					if ctx.Err() != nil {
						t.Error("retried with canceled context")
					}
					return response(fixture), nil
				}), nil)
				load := c.EnsureLoaded
				if kind == "explicit" {
					load = func(ctx context.Context) bool {
						if err := c.Refresh(ctx); ctx.Err() == nil && err != nil {
							t.Errorf("healthy caller got %v", err)
						}
						return true
					}
				}
				go load(leader)
				synctest.Wait()
				count := make(chan int, 1)
				go func() { load(t.Context()); count <- len(c.List()) }()
				synctest.Wait()
				cancel()
				if n := <-count; n != 2 || calls.Load() != 2 {
					t.Fatalf("waiter models=%d, upstream calls=%d", n, calls.Load())
				}
			})
		})
	}
}

func TestEnsureWaiterAfterSupersededLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lazy, explicit := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		c := NewCatalog(config.Default(), fakeUpstream(func(ctx context.Context, _ core.UpstreamRequest) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-lazy
				return response(fixture), nil
			}
			<-explicit
			return response(`{"data":[{"id":"new"}]}`), nil
		}), nil)
		first := make(chan bool, 1)
		go func() { first <- c.EnsureLoaded(t.Context()) }()
		synctest.Wait()
		found := make(chan bool, 1)
		go func() { c.EnsureLoaded(t.Context()); _, ok := c.Get("new"); found <- ok }()
		synctest.Wait()
		result := make(chan error, 1)
		go func() { result <- c.Refresh(t.Context()) }()
		synctest.Wait()
		close(lazy)
		synctest.Wait()
		if len(first) != 0 || len(found) != 0 {
			t.Error("lazy caller returned before replacement completed")
		}
		close(explicit)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if !<-first || !<-found || calls.Load() != 2 {
			t.Fatalf("waiter missed newer refresh, calls=%d", calls.Load())
		}
	})
}

func TestEnsureSupersededLeaderCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		lazy, explicit := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		c := NewCatalog(config.Default(), fakeUpstream(func(ctx context.Context, _ core.UpstreamRequest) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-lazy
			} else {
				<-explicit
			}
			return response(fixture), nil
		}), nil)
		first := make(chan bool, 1)
		go func() { first <- c.EnsureLoaded(ctx) }()
		synctest.Wait()
		updated := make(chan error, 1)
		go func() { updated <- c.Refresh(t.Context()) }()
		synctest.Wait()
		close(lazy)
		synctest.Wait()
		cancel()
		synctest.Wait()
		if len(first) == 0 || <-first {
			t.Error("cancelled leader did not stop waiting for replacement")
		}
		close(explicit)
		if err := <-updated; err != nil || len(c.List()) != 2 {
			t.Error("leader cancellation affected independent refresh")
		}
	})
}

func TestEnsureAbandonedReplacement(t *testing.T) {
	for _, order := range []string{"lazy first", "cancel first", "shared retry", "login changed", "failed retry"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				login, endLogin := context.WithCancel(t.Context())
				defer endLogin()
				explicit, cancel := context.WithCancel(t.Context())
				defer cancel()
				lazy, retry := make(chan struct{}), make(chan struct{})
				var calls atomic.Int32
				up := &loginUpstream{login: login, fakeUpstream: func(ctx context.Context, _ core.UpstreamRequest) (*http.Response, error) {
					switch calls.Add(1) {
					case 1:
						<-lazy
						return response(fixture), nil
					case 2:
						<-ctx.Done()
						return nil, ctx.Err()
					case 3:
						<-retry
						if order == "failed retry" {
							return nil, errors.New("offline")
						}
						return response(`{"data":[{"id":"new"}]}`), nil
					default:
						t.Error("unbounded or duplicate retry")
						return nil, errors.New("extra call")
					}
				}}
				c := NewCatalog(config.Default(), up, nil)
				first, other := make(chan bool, 1), make(chan bool, 1)
				go func() { first <- c.EnsureLoaded(t.Context()) }()
				synctest.Wait()
				done := make(chan error, 1)
				go func() { done <- c.Refresh(explicit) }()
				synctest.Wait()
				if order == "lazy first" || order == "shared retry" {
					close(lazy)
					synctest.Wait()
				}
				if order == "shared retry" {
					go func() { other <- c.EnsureLoaded(t.Context()) }()
					synctest.Wait()
				}
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Errorf("explicit refresh returned %v", err)
				}
				if order == "login changed" {
					endLogin()
					up.login = t.Context()
				}
				if order != "lazy first" && order != "shared retry" {
					close(lazy)
				}
				synctest.Wait()
				if order == "login changed" {
					if <-first || calls.Load() != 2 || len(c.List()) != 0 {
						t.Error("old caller restarted under another login")
					}
					return
				}
				if len(first) != 0 || calls.Load() != 3 {
					t.Errorf("first lazy caller did not wait for recovery, calls=%d", calls.Load())
				}
				close(retry)
				loaded := <-first
				if order == "failed retry" {
					if loaded || c.EnsureLoaded(t.Context()) || calls.Load() != 3 {
						t.Error("failed recovery not throttled")
					}
					return
				}
				if order == "shared retry" && !<-other {
					t.Error("other waiter missed recovery")
				}
				if _, ok := c.GetForLogin("new", login); !loaded || !ok || calls.Load() != 3 {
					t.Errorf("missing replacement, loaded=%t calls=%d", loaded, calls.Load())
				}
			})
		})
	}
}

func TestEnsureAbandonedReplacementBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		steps := []chan struct{}{make(chan struct{}), make(chan struct{})}
		var calls atomic.Int32
		c := NewCatalog(config.Default(), fakeUpstream(func(ctx context.Context, _ core.UpstreamRequest) (*http.Response, error) {
			n := calls.Add(1)
			if n > 4 {
				t.Error("original caller retried more than once")
				return nil, errors.New("extra call")
			}
			if n%2 == 0 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			<-steps[n/2]
			return response(fixture), nil
		}), nil)
		first := make(chan bool, 1)
		go func() { first <- c.EnsureLoaded(t.Context()) }()
		for i, step := range steps {
			synctest.Wait()
			if calls.Load() != int32(2*i+1) {
				t.Fatal("missing lazy fetch")
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- c.Refresh(ctx) }()
			synctest.Wait()
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("explicit refresh returned %v", err)
			}
			close(step)
		}
		if <-first || calls.Load() != 4 || len(c.List()) != 0 {
			t.Error("second abandonment must stop without publishing obsolete models")
		}
	})
}

func TestConcurrentRefreshRoute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var calls atomic.Int32
		c := NewCatalog(config.Default(), fakeUpstream(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
			calls.Add(1)
			<-release
			return response(fixture), nil
		}), nil)
		mux := http.NewServeMux()
		Register(mux, core.Deps{Catalog: c})
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, httptest.NewRequest("POST", "/v1/models/full/refresh", nil))
				if w.Code != 200 || !strings.Contains(w.Body.String(), "gpt-4o") {
					t.Errorf("refresh returned %d %s", w.Code, w.Body.String())
				}
			})
		}
		synctest.Wait()
		close(release)
		wg.Wait()
		if calls.Load() != 1 {
			t.Fatalf("upstream calls=%d, want 1", calls.Load())
		}
	})
}

func TestCatalogBodyLimit(t *testing.T) {
	const limit = 16 << 20
	payload := fixture + strings.Repeat(" ", limit-len(fixture))
	c := NewCatalog(config.Default(), fakeUpstream(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
		return response(payload), nil
	}), nil)
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatalf("exactly 16 MiB: %v", err)
	}
	payload = `{"data":[]}` + strings.Repeat(" ", limit+1-len(`{"data":[]}`))
	if err := c.Refresh(t.Context()); err == nil || len(c.List()) != 2 {
		t.Fatalf("accepted oversized response or lost previous catalog: err=%v, count=%d", err, len(c.List()))
	}
}

func TestLazyLoadRetriesAfterInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		c := NewCatalog(config.Default(), fakeUpstream(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("offline")
			}
			return response(fixture), nil
		}), nil)
		if c.EnsureLoaded(t.Context()) || c.EnsureLoaded(t.Context()) || calls != 1 {
			t.Fatalf("failed load retried immediately: calls=%d", calls)
		}
		time.Sleep(lazyRetryInterval)
		if !c.EnsureLoaded(t.Context()) || calls != 2 {
			t.Fatalf("no retry after interval: calls=%d", calls)
		}
		if !c.EnsureLoaded(t.Context()) || calls != 2 {
			t.Fatalf("loaded catalog refetched: calls=%d", calls)
		}
	})
}
