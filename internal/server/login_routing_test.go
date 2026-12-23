package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/CapSOSkw/ghc-proxy-go/internal/anthropic"
	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/models"
	"github.com/CapSOSkw/ghc-proxy-go/internal/openai"
	"github.com/CapSOSkw/ghc-proxy-go/internal/upstream"
)

type routingTransport func(*http.Request) (*http.Response, error)

func (f routingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Simulate an auth exchange that detects a concurrent login change and
// returns an error instead of handing back the replacement account's token.
type routingTokens struct {
	*imageLogin
	failToken, failRefresh bool
}

func (s *routingTokens) Token(ctx context.Context) (core.CopilotToken, error) {
	token, err := s.imageLogin.Token(ctx)
	if s.failToken {
		return core.CopilotToken{}, errors.New("login or configuration changed")
	}
	return token, err
}

func (s *routingTokens) RefreshAfterRejection(ctx context.Context, rejected core.CopilotToken) (core.CopilotToken, error) {
	token, err := s.imageLogin.RefreshAfterRejection(ctx, rejected)
	if s.failRefresh {
		return core.CopilotToken{}, errors.New("login or configuration changed")
	}
	return token, err
}

// Let the real catalog wake A's waiter, then hold it until B is refreshing.
type routingCatalog struct {
	*models.Catalog
	startedB <-chan struct{}
}

func (c routingCatalog) EnsureLoaded(ctx context.Context) bool {
	ok := c.Catalog.EnsureLoaded(ctx)
	<-c.startedB
	return ok
}

func TestLoginBoundRouting(t *testing.T) {
	for _, route := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		for _, stream := range []bool{false, true} {
			phases := []string{"catalog", "upload", "token", "retry", "renew", "offline", "token error", "retry error"}
			if route == "/v1/responses" && stream {
				phases = append(phases, "expired")
			}
			for _, phase := range phases {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", route, stream, phase), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						testLoginBoundRouting(t, route, stream, phase)
					})
				})
			}
		}
	}
}

func testLoginBoundRouting(t *testing.T, route string, stream bool, phase string) {
	cfg := config.Default()
	cfg.SSEKeepaliveInterval = 0
	tokens := &routingTokens{imageLogin: newImageLogin(t)}
	startedB, release := make(chan struct{}), make(chan struct{})
	var a, b, renewed int
	transport := routingTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		status, result := 200, `{"choices":[{"message":{"content":"ok"}}]}`
		account := r.Header.Get("Authorization")
		if r.URL.Path == "/models" {
			if phase == "catalog" {
				if account == "Bearer B" {
					close(startedB)
				}
				<-release
			}
			if phase == "offline" {
				status = 503
			}
			result = `{"data":[{"id":"both","supported_endpoints":["/chat/completions","/v1/responses","/v1/messages"]}]}`
		} else {
			wantPath := route
			if route == "/v1/chat/completions" || (route == "/v1/messages" && phase == "offline") {
				wantPath = "/chat/completions"
			}
			if r.URL.Path != wantPath {
				t.Errorf("model route=%s, want %s", r.URL.Path, wantPath)
			}
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), "turn-A") {
				t.Error("unexpected model body")
			}
			switch account {
			case "Bearer A":
				a++
				if phase == "retry" || phase == "retry error" || phase == "renew" {
					status = 401
					if stream {
						status = 403
					}
				}
			case "Bearer B":
				b++
			case "Bearer A2":
				renewed++
			default:
				t.Error("unexpected account")
			}
			if stream {
				result = "data: [DONE]\n\n"
				if phase == "expired" && account == "Bearer A" {
					result = "event: error\ndata: {\"type\":\"error\",\"code\":\"token_expired\"}\n\n"
				}
			}
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(result))}, nil
	})
	up := upstream.New(cfg, tokens, &http.Client{Transport: transport}, nil)
	cat := models.NewCatalog(cfg, up, nil)
	d := core.Deps{Config: cfg, Tokens: tokens, Catalog: cat, Upstream: up}
	switchLogin := sync.OnceFunc(func() { tokens.change("B") })
	if phase == "catalog" {
		d.Catalog = routingCatalog{cat, startedB}
		go cat.Refresh(t.Context())
		synctest.Wait()
	} else if err := cat.Refresh(t.Context()); err != nil && phase != "offline" {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	openai.Register(mux, d)
	anthropic.Register(mux, d)
	payload := fmt.Sprintf(`{"model":"both","messages":[{"role":"user","content":"turn-A"}],"max_tokens":1,"stream":%t}`, stream)
	if route == "/v1/responses" {
		payload = fmt.Sprintf(`{"model":"both","input":"turn-A","stream":%t}`, stream)
	}
	var body io.Reader = strings.NewReader(payload)
	switch phase {
	case "upload":
		body = io.MultiReader(strings.NewReader(payload[:1]), imageUploadTail{strings.NewReader(payload[1:]), switchLogin})
	case "token", "token error":
		tokens.failToken = phase == "token error"
		tokens.onToken = switchLogin
	case "retry", "retry error", "expired":
		tokens.failRefresh = phase == "retry error"
		tokens.onRefresh = switchLogin
	case "renew":
		tokens.onRefresh = func() {
			tokens.mu.Lock()
			defer tokens.mu.Unlock()
			tokens.token = "A2"
		}
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), "POST", route, body)
	if phase == "catalog" {
		done := make(chan struct{})
		go func() { mux.ServeHTTP(w, r); close(done) }()
		synctest.Wait()
		switchLogin()
		go cat.Refresh(t.Context())
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Error("old waiter still waiting for B")
		}
		close(release)
		synctest.Wait()
	} else {
		mux.ServeHTTP(w, r)
	}
	wantStatus, wantA, wantRenewed := 503, 0, 0
	switch phase {
	case "renew":
		wantStatus, wantA, wantRenewed = 200, 1, 1
	case "offline":
		wantStatus, wantA = 200, 1
	case "retry", "retry error":
		wantA = 1
	case "expired":
		wantStatus, wantA = 200, 1 // SSE headers already committed.
		if !strings.Contains(w.Body.String(), "login_changed") || strings.Contains(w.Body.String(), "token_expired") {
			t.Error("expected a login change event instead of retrying the expired session")
		}
	}
	if b != 0 || a != wantA || renewed != wantRenewed || w.Code != wantStatus {
		t.Fatalf("HTTP %d, model sends A=%d B=%d renewed=%d", w.Code, a, b, renewed)
	}
	if phase == "token error" || phase == "retry error" {
		want := "login_changed"
		if route == "/v1/messages" {
			want = core.ErrLoginChanged.Error()
		}
		if !strings.Contains(w.Body.String(), want) || strings.Contains(w.Body.String(), "configuration changed") {
			t.Error("missing public login change error or leaked auth detail")
		}
	}
}
