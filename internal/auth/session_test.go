package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

// In-process transport lets synctest control request deadlines and polling.
type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func response(status int, body string) *http.Response {
	w := httptest.NewRecorder()
	w.WriteHeader(status)
	w.WriteString(body)
	return w.Result()
}

func fakeManager(t *testing.T, fn transport) *Manager {
	cfg := testConfig(t)
	t.Setenv(config.EnvGitHubToken, "github-secret")
	return NewManager(cfg, &http.Client{Transport: fn}, nil)
}

func TestExchangeHeaders(t *testing.T) {
	m := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RequestURI() != "/copilot_internal/v2/token" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		for k, want := range map[string]string{
			"Content-Type": "application/json", "Accept": "application/json", "Authorization": "token submitted",
			"Editor-Version": "vscode/2", "Editor-Plugin-Version": "copilot-chat/3", "User-Agent": "GitHubCopilotChat/3",
			"X-GitHub-Api-Version": "4", "X-VSCode-User-Agent-Library-Version": "electron-fetch",
		} {
			if r.Header.Get(k) != want {
				t.Errorf("wrong %s", k)
			}
		}
		fmt.Fprint(w, `{"token":"!visible~"}`)
	})
	m.cfg.VSCodeVersion, m.cfg.CopilotChatVersion, m.cfg.APIVersion = "2", "3", "4"
	if err := m.SubmitToken(t.Context(), "submitted"); err != nil {
		t.Fatal(err)
	}
}

func TestExchangeValidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var body string
		m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
			if d, ok := r.Context().Deadline(); !ok || time.Until(d) != 30*time.Second {
				t.Fatal("wrong exchange deadline")
			}
			return response(200, body), nil
		})
		for _, body = range []string{`{"token":"s"}`, `{"token":"s","refresh_in":-1}`, `{"token":"s","refresh_in":"bad"}`, `{"token":"s","refresh_in":9223372036854775807}`} {
			got, _, err := m.exchange(t.Context(), m.cfg.GitHubAPIBaseURL, "g")
			if err != nil || time.Until(got.ExpiresAt) != 1800*time.Second {
				t.Fatal(body, got, err)
			}
		}
		for _, body = range []string{`{}`, `{"token":""}`, `{"token":"two words"}`, `{"token":"bad\r\n"}`, `{"token":"坏"}`, `{"token":"ok"}junk`} {
			if _, err := m.Token(t.Context()); err == nil || m.Status().NeedsSignIn {
				t.Fatal(body)
			}
		}
	})
}

func TestRefreshAndRejection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		value := "a"
		calls := 0
		m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
			calls++
			return response(200, fmt.Sprintf(`{"token":%q,"refresh_in":120}`, value)), nil
		})
		ctx := t.Context()
		a, err := m.Token(ctx)
		if err != nil || a.Generation == 0 || a.Value != "a" {
			t.Fatal(a, err)
		}
		time.Sleep(time.Minute - time.Nanosecond)
		if got, err := m.Token(ctx); err != nil || got != a || calls != 1 {
			t.Fatal("early", got, err)
		}
		time.Sleep(time.Nanosecond)
		value = "b"
		b, err := m.Token(ctx)
		if err != nil || b.Generation <= a.Generation || b.Value != "b" || calls != 2 {
			t.Fatal("late", b, err)
		}
		time.Sleep(61 * time.Second)
		if got, err := m.RefreshAfterRejection(ctx, a); err != nil || got != b || calls != 2 {
			t.Fatal("did not reuse newer unexpired token", got, err)
		}
		time.Sleep(59 * time.Second)
		value = "c"
		c, err := m.RefreshAfterRejection(ctx, a)
		if err != nil || c.Value != "c" || calls != 3 {
			t.Fatal("reused expired token", c, err)
		}
		if got, err := m.RefreshAfterRejection(ctx, c); err == nil || got.Value != "" || calls != 4 {
			t.Fatal("accepted same token", got, err)
		}
		value = "d"
		if got, err := m.RefreshAfterRejection(ctx, c); err != nil || got.Value != "d" || calls != 5 {
			t.Fatal("did not force refresh", got, err)
		}
	})
}

func TestSingleFlight(t *testing.T) {
	for _, code := range []int{200, 503} {
		synctest.Test(t, func(t *testing.T) {
			var calls atomic.Int32
			m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				time.Sleep(time.Second)
				return response(code, `{"token":"new"}`), nil
			})
			var rejected core.CopilotToken
			for round := 1; round <= 2; round++ {
				results := make(chan core.CopilotToken, 32)
				for range cap(results) {
					go func() {
						var got core.CopilotToken
						var err error
						if round == 1 {
							got, err = m.Token(t.Context())
						} else {
							got, err = m.RefreshAfterRejection(t.Context(), rejected)
						}
						if (err == nil) != (code == 200 && round == 1) {
							t.Errorf("round %d: %v", round, err)
						}
						results <- got
					}()
				}
				first := <-results
				for range cap(results) - 1 {
					if <-results != first {
						t.Fatal("different results")
					}
				}
				rejected = first
				if int(calls.Load()) != round {
					t.Fatalf("round %d got %d exchanges", round, calls.Load())
				}
			}
		})
	}
}

func TestFingerprint(t *testing.T) {
	for _, change := range []string{"account", "copilot", "github", "logout", "replace", "same"} {
		t.Run(change, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(started)
					<-release
					return response(200, `{"token":"stale"}`), nil
				}
				return response(200, `{"token":"fresh"}`), nil
			})
			done := make(chan error, 1)
			go func() { _, err := m.Token(t.Context()); done <- err }()
			<-started
			switch change {
			case "account":
				m.cfg.AccountType = "business"
			case "github":
				m.cfg.GitHubAPIBaseURL += "/new"
			case "copilot":
				m.cfg.CopilotAPIBase = "https://other.invalid"
			case "logout":
				if err := m.Logout(); err != nil {
					t.Fatal(err)
				}
			case "replace":
				if err := m.SubmitToken(t.Context(), "new"); err != nil {
					t.Fatal(err)
				}
			case "same":
				if err := m.SubmitToken(t.Context(), "github-secret"); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			if err := <-done; !errors.Is(err, errChanged) || m.cache.Value == "stale" {
				t.Fatal("stale response published", err)
			}
			got, err := m.Token(t.Context())
			if change == "logout" {
				if !errors.Is(err, core.ErrNotSignedIn) {
					t.Fatal(err)
				}
			} else if err != nil || got.Value != "fresh" {
				t.Fatal(got, err)
			}
		})
	}
}

func TestNeedsSignIn(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(time.Hour)
	reset := fmt.Sprint(future.Unix())
	for _, tc := range []struct {
		code                    int
		retry, remaining, reset string
		want                    bool
	}{
		{401, "", "", "", true},
		{403, "", "", "", true},
		{404, "", "", "", true},
		{401, "", "59", reset, true},
		{403, "", "59", reset, true},
		{404, "", "59", reset, true},
		{401, "", "", reset, true},
		{403, "", "0", reset, false},
		{403, "", "0", "123", true},
		{403, "", "0", "invalid", true},
		{403, "", "0", "9999999999999999999999", true},
		{401, "0", "", "", true},
		{403, "invalid", "", "", true},
		{404, now.Add(-time.Hour).Format(http.TimeFormat), "", "", true},
		{401, future.Format(http.TimeFormat), "59", reset, false},
		{403, "123", "", "", false},
		{404, "0", "0", reset, false},
		{429, "", "", "", false},
		{500, "", "", "", false},
		{0, "", "", "", false},
	} {
		m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
			if tc.code == 0 {
				return nil, errors.New("secret")
			}
			resp := response(tc.code, "secret")
			if tc.retry != "" {
				resp.Header.Set("Retry-After", tc.retry)
			}
			if tc.remaining != "" {
				resp.Header.Set("X-RateLimit-Limit", "60")
				resp.Header.Set("X-RateLimit-Remaining", tc.remaining)
			}
			if tc.reset != "" {
				resp.Header.Set("X-RateLimit-Reset", tc.reset)
			}
			return resp, nil
		})
		_, err := m.Token(context.Background())
		s := m.Status()
		if err == nil || s.NeedsSignIn != tc.want || s.SignedIn == tc.want || s.LastErrorAt == nil || strings.Contains(s.LastError, "secret") {
			t.Errorf("%+v: %+v", tc, s)
		}
	}
}

func TestNeedsSignInUntilSuccess(t *testing.T) {
	code := 401
	m := fakeManager(t, func(*http.Request) (*http.Response, error) {
		return response(code, `{"token":"fresh"}`), nil
	})
	for _, code = range []int{401, 500, 429} {
		_, err := m.Token(t.Context())
		s := m.Status()
		if err == nil || !s.NeedsSignIn || s.SignedIn || !strings.Contains(s.LastError, fmt.Sprint(code)) {
			t.Fatalf("after HTTP %d: %+v", code, s)
		}
	}
	code = 200
	if _, err := m.Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := m.Status(); s.NeedsSignIn || !s.SignedIn || s.LastError != "" || s.LastErrorAt != nil {
		t.Fatalf("after recovery: %+v", s)
	}
}

func TestNoRedirectCredentialReplay(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer target.Close()
	m := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/private-target", http.StatusTemporaryRedirect)
	})
	for _, err := range []error{
		m.SubmitToken(t.Context(), "github-secret"),
		m.post(t.Context(), "/login/oauth/access_token", url.Values{"device_code": {"private-code"}}, nil),
	} {
		if err == nil || !strings.Contains(err.Error(), "307") || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "secret") {
			t.Fatalf("unexpected redirect error: %v", err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("redirect target received %d requests", n)
	}
}

func TestCanceledLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return response(200, `{"token":"fresh"}`), nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			if _, err := m.Token(ctx); !errors.Is(err, context.Canceled) {
				t.Errorf("leader: %v", err)
			}
		}()
		synctest.Wait()
		for range 8 {
			go func() {
				if token, err := m.Token(t.Context()); err != nil || token.Value != "fresh" {
					t.Errorf("waiter: %v", err)
				}
			}()
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatalf("want one replacement, got %d total calls", calls.Load())
		}
	})
}
