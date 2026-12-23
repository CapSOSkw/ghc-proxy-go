package upstream

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

type fakeTokens struct {
	next      string
	err       error
	refreshes atomic.Int32
}

func (f *fakeTokens) Token(context.Context) (core.CopilotToken, error) {
	return core.CopilotToken{Value: "first", Generation: 7}, nil
}

func (f *fakeTokens) RefreshAfterRejection(_ context.Context, token core.CopilotToken) (core.CopilotToken, error) {
	f.refreshes.Add(1)
	if token.Value != "first" || token.Generation != 7 {
		return core.CopilotToken{}, errors.New("wrong rejected lease")
	}
	return core.CopilotToken{Value: f.next, Generation: 8}, f.err
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestHeadersAndPaths(t *testing.T) {
	cfg := config.Default()
	cfg.VSCodeVersion, cfg.CopilotChatVersion, cfg.APIVersion = "1.2", "3.4", "test-version"
	paths := []string{"/models", "/chat/completions", "/v1/responses", "/v1/messages", "/responses", "/v1/keep//x%2Fy?a=b"}
	headers := http.Header{
		"authorization": {"client"}, "X-API-Key": {"client"}, "aPI-KEy": {"client"},
		"cOOKIE": {"client"}, "pRoxy-authoriZation": {"client"}, "X-GOOG-api-key": {"client"},
		"accept-encoding": {"br"}, "Content-Type": {"text/plain"}, "x-request-id": {"client"},
		"X-Initiator": {"agent"}, "Copilot-Vision-Request": {"true"}, "anthropic-version": {"2023-06-01"},
		"anthropic-beta": {"one", "two"},
	}
	orig := headers.Clone()
	received := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_, _ = io.WriteString(gz, "decoded")
		gz.Close()
	}))
	defer server.Close()
	cfg.CopilotAPIBase = server.URL + "/base"
	client := New(cfg, &fakeTokens{}, NewHTTPClient(cfg, nil), nil)
	uuid := regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
	seen := map[string]bool{}
	for _, path := range paths {
		resp, err := client.Do(t.Context(), core.UpstreamRequest{Method: "GET", Path: path, Header: headers})
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(body) != "decoded" {
			t.Fatalf("gzip: %q, %v", body, err)
		}
		r := <-received
		if r.RequestURI != "/base"+path {
			t.Errorf("path = %q, want /base%s", r.RequestURI, path)
		}
		for k, want := range map[string]string{
			"Authorization": "Bearer first", "Content-Type": "application/json",
			"Copilot-Integration-Id": "vscode-chat", "Editor-Version": "vscode/1.2",
			"Editor-Plugin-Version": "copilot-chat/3.4", "User-Agent": "GitHubCopilotChat/3.4",
			"OpenAI-Intent": "conversation-panel", "X-GitHub-Api-Version": "test-version",
			"X-VSCode-User-Agent-Library-Version": "electron-fetch",
			"X-Initiator":                         "agent", "Copilot-Vision-Request": "true", "anthropic-version": "2023-06-01",
			"Accept-Encoding": "gzip",
		} {
			if got := r.Header.Values(k); !reflect.DeepEqual(got, []string{want}) {
				t.Errorf("%s = %v, want %s", k, got, want)
			}
		}
		if !reflect.DeepEqual(r.Header.Values("anthropic-beta"), []string{"one", "two"}) {
			t.Error("lost beta headers")
		}
		for _, k := range []string{"X-Api-Key", "Api-Key", "Cookie", "Proxy-Authorization", "X-Goog-Api-Key"} {
			if r.Header.Values(k) != nil {
				t.Errorf("forwarded %s", k)
			}
		}
		id := r.Header.Get("X-Request-Id")
		if !uuid.MatchString(id) || seen[id] {
			t.Errorf("invalid or duplicate UUID %q", id)
		}
		seen[id] = true
	}
	if !reflect.DeepEqual(headers, orig) {
		t.Error("mutated caller headers")
	}
	if client.LastRejection() != nil {
		t.Error("unexpected rejection")
	}
}

func TestRejectionHeaders(t *testing.T) {
	future := time.Now().Add(2 * time.Minute)
	reset := strconv.FormatInt(future.Unix(), 10)
	for _, tc := range []struct {
		name    string
		status  int
		header  map[string]string
		kind    string
		refresh bool
	}{
		{"scope", 401, map[string]string{"WWW-Authenticate": `Bearer error="insufficient_scope"`}, "insufficient_scope", false},
		{"scope after realm", 403, map[string]string{"WWW-Authenticate": `Bearer realm="api", error = "insufficient_scope", scope="read"`}, "insufficient_scope", false},
		{"sso", 403, map[string]string{"X-GitHub-SSO": "required; url=https://example.invalid"}, "sso_required", false},
		{"seconds", 403, map[string]string{"Retry-After": "120"}, "rate_limited", false},
		{"date", 403, map[string]string{"Retry-After": future.UTC().Format(http.TimeFormat)}, "rate_limited", false},
		{"reset", 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, "rate_limited", false},
		{"past", 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1", "Retry-After": "0"}, "unclassified", true},
		{"remaining", 403, map[string]string{"X-RateLimit-Remaining": "1", "X-RateLimit-Reset": reset}, "unclassified", true},
		{"401 wait", 401, map[string]string{"Retry-After": "120"}, "unclassified", true},
		{"invalid", 401, map[string]string{"WWW-Authenticate": `Bearer error="invalid_token"`}, "invalid_token", true},
		{"body ignored", 403, nil, "unclassified", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeTokens{err: errors.New("no replacement")}
			var calls int
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				h := make(http.Header)
				for k, v := range tc.header {
					h.Set(k, v)
				}
				return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader("insufficient_scope"))}, nil
			})
			c := New(config.Default(), f, &http.Client{Transport: rt}, nil)
			resp, err := c.Do(t.Context(), core.UpstreamRequest{Path: "/models?private=value"})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			last := c.LastRejection()
			if last == nil || last.Status != tc.status || last.Path != "/models" || last.Kind != tc.kind || last.Recovered || last.At.IsZero() {
				t.Fatalf("record = %+v", last)
			}
			last.Kind = "changed"
			if c.LastRejection().Kind != tc.kind {
				t.Error("mutable rejection record")
			}
			if resp.StatusCode != tc.status || calls != 1 || (f.refreshes.Load() == 1) != tc.refresh {
				t.Errorf("status %v, calls %d, refreshes %d", resp.StatusCode, calls, f.refreshes.Load())
			}
			if tc.kind == "rate_limited" {
				seconds, err := strconv.Atoi(resp.Header.Get("Retry-After"))
				if err != nil || seconds < 115 || seconds > 120 {
					t.Errorf("bad retry delay %v", resp.Header)
				}
			}
		})
	}
}

func TestRefreshBeforeBody(t *testing.T) {
	var calls atomic.Int32
	ids := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		data, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.Path != "/v1/messages" || string(data) != "payload" || r.Header.Get("X-Initiator") != "user" {
			t.Error("request changed")
		}
		if n > 2 {
			t.Error("too many attempts")
			w.WriteHeader(500)
			return
		}
		ids <- r.Header.Get("X-Request-Id")
		if n == 1 {
			if r.Header.Get("Authorization") != "Bearer first" {
				t.Error("missing initial bearer")
			}
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			w.WriteHeader(401)
			w.(http.Flusher).Flush()
			// Reading even one byte before the resend would deadlock until the deadline.
			<-r.Context().Done()
			return
		}
		if r.Header.Get("Authorization") != "Bearer second" {
			t.Error("missing replacement bearer")
		}
		_, _ = io.WriteString(w, "success")
	}))
	defer server.Close()
	cfg := config.Default()
	cfg.CopilotAPIBase = server.URL
	f := &fakeTokens{next: "second"}
	c := New(cfg, f, NewHTTPClient(cfg, nil), nil)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	resp, err := c.Do(ctx, core.UpstreamRequest{Method: "POST", Path: "/v1/messages", Body: []byte("payload"), Header: http.Header{"X-Initiator": {"user"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 || string(data) != "success" || calls.Load() != 2 || f.refreshes.Load() != 1 || !c.LastRejection().Recovered {
		t.Fatalf("body = %q, %v, record %+v", data, err, c.LastRejection())
	}
	if <-ids == <-ids {
		t.Error("request ID reused")
	}
}

type observedBody struct {
	*strings.Reader
	closed bool
}

func (b *observedBody) Close() error { b.closed = true; return nil }

type exchangeFailure struct {
	login  context.Context
	change func()
	err    error
	retry  bool
}

func (f exchangeFailure) LoginContext() context.Context { return f.login }

func (f exchangeFailure) Token(context.Context) (core.CopilotToken, error) {
	if f.retry {
		return core.CopilotToken{Value: "first"}, nil
	}
	f.change()
	return core.CopilotToken{}, f.err
}

func (f exchangeFailure) RefreshAfterRejection(context.Context, core.CopilotToken) (core.CopilotToken, error) {
	f.change()
	return core.CopilotToken{}, f.err
}

func TestLoginChangeDuringFailedExchange(t *testing.T) {
	for _, tc := range []struct {
		name         string
		retry, ended bool
	}{
		{"initial unchanged", false, false}, {"initial changed", false, true},
		{"renew unchanged", true, false}, {"renew changed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			login, end := context.WithCancel(t.Context())
			defer end()
			f := exchangeFailure{login, func() {}, errors.New("login or configuration changed"), tc.retry}
			if tc.ended {
				f.change = end
			}
			body := &observedBody{Reader: strings.NewReader("first rejection")}
			calls := 0
			rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 401, Body: body}, nil
			})
			client := New(config.Default(), f, &http.Client{Transport: rt}, nil)
			ctx := core.Deps{Tokens: f}.BindLogin(t.Context())
			resp, err := client.Do(ctx, core.UpstreamRequest{Path: "/chat/completions"})
			if resp != nil {
				defer resp.Body.Close()
			}
			if tc.retry && calls != 1 || !tc.retry && calls != 0 {
				t.Errorf("unexpected sends=%d", calls)
			}
			switch {
			case tc.ended:
				if resp != nil || !errors.Is(err, core.ErrLoginChanged) || body.closed != tc.retry {
					t.Errorf("login change not prioritized, response=%t closed=%t", resp != nil, body.closed)
				}
			case tc.retry:
				if err != nil || resp == nil || resp.StatusCode != 401 || resp.Body != body || body.closed || body.Len() != len("first rejection") {
					t.Error("same-login rejection was lost or consumed")
				}
			case resp != nil || err != f.err:
				t.Error("same-login token error changed")
			}
		})
	}
}

func TestFailedRecoveryPreservesFirstResponse(t *testing.T) {
	for _, tc := range []struct {
		name, next string
		calls      int
	}{
		{"same", "first", 1}, {"empty", "", 1}, {"transport", "second", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := &observedBody{Reader: strings.NewReader("original")}
			f := &fakeTokens{next: tc.next}
			calls := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: 401, Header: http.Header{"X-First": {"yes"}}, Body: original}, nil
				}
				return nil, errors.New("unreachable")
			})
			c := New(config.Default(), f, &http.Client{Transport: rt}, nil)
			resp, err := c.Do(t.Context(), core.UpstreamRequest{Path: "/models"})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			if err != nil || original.closed || string(data) != "original" || resp.StatusCode != 401 || resp.Header.Get("X-First") != "yes" {
				t.Fatalf("lost first response: %v", resp)
			}
			if calls != tc.calls || f.refreshes.Load() != 1 || c.LastRejection().Recovered {
				t.Errorf("calls=%d, refreshes=%d, record=%+v", calls, f.refreshes.Load(), c.LastRejection())
			}
		})
	}
}

func TestResendReturnsHTTPResponse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		header http.Header
		kind   string
	}{
		{"orphan tool_result", 400, nil, "invalid_token"},
		{"quota", 429, http.Header{"Retry-After": {"25"}}, "invalid_token"},
		{"unavailable", 503, nil, "invalid_token"},
		{"scope", 401, http.Header{"Www-Authenticate": {`Bearer error="insufficient_scope"`}}, "insufficient_scope"},
		{"sso", 403, http.Header{"X-Github-Sso": {"required"}}, "sso_required"},
		{"rate limit", 403, http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {strconv.FormatInt(time.Now().Unix()+120, 10)}}, "rate_limited"},
		{"unclassified", 403, nil, "unclassified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := &observedBody{Reader: strings.NewReader("expired")}
			second := &observedBody{Reader: strings.NewReader("unexpected tool_use_id in tool_result")}
			f := &fakeTokens{next: "second"}
			calls := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: 401, Header: http.Header{"Www-Authenticate": {`Bearer error="invalid_token"`}}, Body: first}, nil
				}
				return &http.Response{StatusCode: tc.status, Header: tc.header, Body: second}, nil
			})
			c := New(config.Default(), f, &http.Client{Transport: rt}, nil)
			resp, err := c.Do(t.Context(), core.UpstreamRequest{Method: "POST", Path: "/v1/messages"})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status || resp.Body != second || second.closed || !first.closed {
				t.Fatalf("got %d, want second response %d, first closed=%v, second closed=%v", resp.StatusCode, tc.status, first.closed, second.closed)
			}
			wantStatus, recovered := 401, true
			if tc.status == 401 || tc.status == 403 {
				wantStatus, recovered = tc.status, false
			}
			last := c.LastRejection()
			if calls != 2 || f.refreshes.Load() != 1 || last == nil || last.Status != wantStatus || last.Kind != tc.kind || last.Recovered != recovered {
				t.Fatalf("calls=%d, refreshes=%d, last=%+v", calls, f.refreshes.Load(), last)
			}
			wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			if (tc.status == 429 && wait != 25) || (tc.kind == "rate_limited" && (wait < 115 || wait > 120)) {
				t.Errorf("Retry-After=%d", wait)
			}
		})
	}
}

func TestConcurrentRejections(t *testing.T) {
	resending := make(chan struct{})
	release := make(chan struct{})
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/models" {
			h := make(http.Header)
			h.Set("X-GitHub-SSO", "required")
			return &http.Response{StatusCode: 403, Header: h, Body: http.NoBody}, nil
		}
		if r.Header.Get("Authorization") == "Bearer first" {
			return &http.Response{StatusCode: 401, Body: http.NoBody}, nil
		}
		close(resending)
		<-release
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	c := New(config.Default(), &fakeTokens{next: "second"}, &http.Client{Transport: rt}, nil)
	do := func(path string) {
		resp, err := c.Do(t.Context(), core.UpstreamRequest{Path: path})
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		do("/v1/responses")
	}()
	select {
	case <-resending:
	case <-done:
		t.Fatal("first rejection did not resend")
	}
	do("/models")
	close(release)
	<-done
	if last := c.LastRejection(); last == nil || last.Path != "/models" || last.Kind != "sso_required" || last.Recovered {
		t.Fatalf("earlier recovery overwrote newer rejection: %+v", last)
	}
}
