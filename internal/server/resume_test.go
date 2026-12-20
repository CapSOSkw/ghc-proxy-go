package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
)

// The same client sends its old history after explicit re-login. A second
// concurrent stream has already produced output and must remain untouched.
func TestResumeAfterLoginChange(t *testing.T) {
	t.Setenv(config.EnvGitHubToken, "")
	waiting, visible := make(chan struct{}), make(chan struct{})
	finish := make(chan struct{})
	var renewed, repairs, oldCalls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/copilot_internal/v2/token":
			token := "old"
			if auth == "token replacement" {
				token = fmt.Sprintf("fresh-%d", renewed.Add(1))
			}
			fmt.Fprintf(w, `{"token":%q,"refresh_in":3600}`, token)
		case "/models":
			fmt.Fprint(w, `{"data":[{"id":"both","supported_endpoints":["/responses"]}]}`)
		case "/v1/responses":
			b, _ := io.ReadAll(r.Body)
			input := string(b)
			w.Header().Set("Content-Type", "text/event-stream")
			switch auth {
			case "Bearer old":
				if oldCalls.Add(1) > 2 {
					t.Error("replayed old request")
					return
				}
				if strings.Contains(input, "active") {
					fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"visible\"}\n\n")
					w.(http.Flusher).Flush()
					close(visible)
					select {
					case <-finish:
					case <-r.Context().Done():
						return
					}
				} else {
					fmt.Fprint(w, "data: {\"type\":\"response.created\"}\n\n")
					w.(http.Flusher).Flush()
					close(waiting)
					<-r.Context().Done()
					return
				}
			case "Bearer fresh-1":
				if strings.Contains(input, "stale-item") {
					repairs.Add(1)
					w.WriteHeader(400)
					fmt.Fprint(w, `{"error":{"code":"invalid_encrypted_content"}}`)
					return
				}
				if strings.Contains(input, "expire-next") {
					fmt.Fprint(w, "event: error\ndata: {\"type\":\"error\",\"code\":\"token_expired\"}\n\n")
					return
				}
				if !strings.Contains(input, "same-thread") || !strings.Contains(input, "first question") {
					t.Error("missing old session")
				}
			case "Bearer fresh-2":
				if !strings.Contains(input, "expire-next") {
					t.Error("unexpected replay")
				}
			default:
				t.Error("wrong credential")
			}
			fmt.Fprint(w, "data: {\"type\":\"response.completed\"}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	cfg := config.Default()
	cfg.Dir = t.TempDir()
	cfg.GitHubAPIBaseURL, cfg.CopilotAPIBase = fake.URL, fake.URL
	app, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.Handler)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	key, _ := app.Guard.APIKey()
	post := func(path, body string) *http.Response {
		r, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Api-Key", key)
		resp, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			t.Fatal(resp.Status)
		}
		return resp
	}
	read := func(resp *http.Response) string {
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	login := func(value string) { read(post(authPath+"token", `{"token":"`+value+`"}`)) }
	login("initial")
	const session = `{"model":"both","stream":true,"prompt_cache_key":"same-thread","input":[{"role":"user","content":"first question"},{"type":"reasoning","encrypted_content":"stale-item"},{"role":"user","content":"continue"}]}`
	old := post("/v1/responses", session)
	defer old.Body.Close()
	live := post("/v1/responses", `{"model":"both","stream":true,"input":"active"}`)
	defer live.Body.Close()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("no pending turn")
	}
	select {
	case <-visible:
	case <-ctx.Done():
		t.Fatal("no active turn")
	}
	// Observe the first visible delta at the client before changing login.
	buf := make([]byte, 1024)
	n, err := live.Body.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "visible") {
		t.Fatal("missing delta", err)
	}
	login("replacement")
	if got := read(old); !strings.Contains(got, "login_changed") || strings.Contains(got, "response.created") {
		t.Fatal("old turn still pending", got)
	}
	close(finish)
	if got := read(live); !strings.Contains(got, "response.completed") || strings.Contains(got, "error") {
		t.Fatal("active turn interrupted", got)
	}
	for range 2 {
		if got := read(post("/v1/responses", session)); !strings.Contains(got, "response.completed") {
			t.Fatal("did not resume", got)
		}
	}
	if got := read(post("/v1/responses", `{"model":"both","stream":true,"prompt_cache_key":"same-thread","input":"expire-next"}`)); !strings.Contains(got, "response.completed") || strings.Contains(got, "token_expired") {
		t.Fatal("stream expiry not renewed", got)
	}
	if oldCalls.Load() != 2 || renewed.Load() != 2 || repairs.Load() != 2 {
		t.Fatal("unexpected retry count", oldCalls.Load(), renewed.Load(), repairs.Load())
	}
}
