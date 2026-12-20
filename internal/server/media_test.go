package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/security"
)

func TestManagementMediaOptimization(t *testing.T) {
	cfg := config.Default()
	cfg.Dir = t.TempDir()
	cfg.RequireAPIKey = false
	store := config.NewMediaStore(cfg)
	mux := http.NewServeMux()
	management{cfg: cfg, media: store}.register(mux)
	h := noStore(mux)
	const path = "/api/media-optimization"
	const initial = `{"enabled":true,"target_mib":28,"preview_edge":1280,"jpeg_quality":82}`
	const changed = `{"enabled":false,"target_mib":12,"preview_edge":0,"jpeg_quality":75}`
	if got := request(t, h, "GET", path, "", 200); got != initial {
		t.Fatal(got)
	}
	guard, err := security.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"GET", "PUT"} {
		r := httptest.NewRequest(method, path, strings.NewReader(changed))
		r.Host, r.RemoteAddr = "127.0.0.1", "192.0.2.1:1234"
		w := httptest.NewRecorder()
		guard.Middleware(h).ServeHTTP(w, r)
		if w.Code != 403 || !strings.Contains(w.Body.String(), "loopback_only") {
			t.Fatalf("remote %s: %d %s", method, w.Code, w.Body)
		}
	}
	request(t, h, "POST", path, initial, 405)
	for _, bad := range []string{
		`{}`, `null`, `{"enabled":false}`, changed + `{}`, changed + strings.Repeat(" ", 16<<10),
		strings.Replace(changed, "false", "null", 1),
		strings.Replace(changed, `"preview_edge":0`, `"preview_edge":null`, 1),
		strings.Replace(changed, "12", "0", 1),
		strings.Replace(changed, "75", "96", 1),
	} {
		request(t, h, "PUT", path, bad, 400)
	}
	if store.Current() != cfg.MediaOptimization {
		t.Fatal("rejected update changed state")
	}
	if got := request(t, h, "PUT", path, changed, 200); got != changed {
		t.Fatal(got)
	}
	saved, err := config.Load(cfg.Dir)
	if err != nil || saved.MediaOptimization != store.Current() || request(t, h, "GET", path, "", 200) != changed {
		t.Fatalf("saved: %+v, current: %+v, err: %v", saved, store.Current(), err)
	}
	if err := os.WriteFile(cfg.Path(config.ConfigFileName), []byte("{private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := request(t, h, "PUT", path, initial, 500); strings.Contains(got, cfg.Dir) ||
		request(t, h, "GET", path, "", 200) != changed {
		t.Fatalf("failed save: %s, current: %+v", got, store.Current())
	}
}

func TestMediaSettingsApplyToNewRequests(t *testing.T) {
	t.Setenv(config.EnvGitHubToken, "synthetic")
	audio := "data:audio/wav;base64," + strings.Repeat("A", 4096)
	body := `{"model":"both","input":[
		{"role":"user","content":"private prompt"},
		{"type":"function_call","name":"audio","call_id":"private-id","arguments":"{}"},
		{"type":"function_call_output","call_id":"private-id","output":[{"type":"input_audio","audio_url":"` + audio + `"}]},
		{"role":"assistant","content":"done"},
		{"role":"user","content":"continue"}]}`
	var calls atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/copilot_internal/v2/token":
			io.WriteString(w, `{"token":"synthetic","refresh_in":3600}`)
		case "/models":
			io.WriteString(w, `{"data":[{"id":"both","supported_endpoints":["/responses"]}]}`)
		case "/v1/responses":
			calls.Add(1)
			b, _ := io.ReadAll(r.Body)
			if strings.Contains(string(b), audio) {
				w.WriteHeader(413)
				io.WriteString(w, `{"error":{"code":"request_too_large"}}`)
				return
			}
			io.WriteString(w, `{"usage":{"output_tokens":7}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	cfg := config.Default()
	cfg.Dir, cfg.RequireAPIKey = t.TempDir(), false
	cfg.GitHubAPIBaseURL, cfg.CopilotAPIBase = fake.URL, fake.URL
	app, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	local := func(method, path, data string, status int) string {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(t.Context(), method, "http://127.0.0.1"+path, strings.NewReader(data))
		r.RemoteAddr = "127.0.0.1:1234"
		app.Handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	const path = "/api/media-optimization"
	const off = `{"enabled":false,"target_mib":28,"preview_edge":0,"jpeg_quality":82}`
	local("PUT", path, off, 200)
	local("POST", "/responses", body, 413)
	local("PUT", path, strings.Replace(off, "false", "true", 1), 200)
	local("POST", "/responses", body, 200)
	recent := local("GET", "/api/requests/recent", "", 200)
	var rows []core.RequestRecord
	if json.Unmarshal([]byte(recent), &rows) != nil || len(rows) != 2 || calls.Load() != 3 ||
		strings.Contains(recent, "private") || strings.Contains(recent, "AAAA") {
		t.Fatalf("unexpected media history or request count: %d calls, %d records", calls.Load(), len(rows))
	}
	on, disabled := rows[0], rows[1]
	if disabled.Status != 413 || disabled.UpstreamStatus != 413 || disabled.RetryBytes != 0 ||
		on.Status != 200 || on.InitialUpstreamStatus != 413 || on.UpstreamStatus != 200 || !on.SizeRejected ||
		on.RetryBytes <= 0 || on.RetryBytes >= on.RequestBytes || on.OmittedMedia != 1 || on.AudioBytes != len(audio) || on.OutputTokens != 7 {
		t.Fatal(recent)
	}
}
