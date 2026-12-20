package webui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestEmbeddedDashboard(t *testing.T) {
	w := httptest.NewRecorder()
	Handler().ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	html := w.Body.String()
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "connect-src 'self'") {
		t.Fatal(w.Header())
	}
	for _, forbidden := range []string{"innerhtml", "outerhtml", "insertadjacenthtml", "document.write", " src=", "@import", "<link "} {
		if strings.Contains(strings.ToLower(html), forbidden) {
			t.Errorf("unsafe or external markup: %s", forbidden)
		}
	}
	for _, want := range []string{
		"textContent", "/api/providers/status", "signed_in", "token_expires_at", "last_error", "last_rejection", "r.recovered", "r.kind",
		"/api/auth/copilot/github/", "device-login", "flow.user_code", "flow.verification_uri", "flow.expires_at", "setInterval(countdown", "cancel", "logout", "import-gh",
		"/v1/models/full/", "/v1/models/full/refresh", "supported_endpoints", "max_context_window_tokens",
		"/api/requests/recent?limit=30", "setTimeout(poll", "r.started_at", "r.duration_ms", "r.input_tokens", "r.output_tokens", "r.cached_tokens",
		"/api/client-configs/export", "/api/client-configs/download/", "codex-catalog", "codex-config", "claude-settings", "file?.content", "navigator.clipboard.writeText",
		"/api/upstream-proxy", "'PUT'", "proxyOn", "environment_proxy",
		"/api/media-optimization", "target_mib", "preview_edge", "jpeg_quality",
		"r.initial_upstream_status", "r.upstream_status", "r.preflight", "r.size_rejected", "r.cached_rejection",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing dashboard feature %q", want)
		}
	}
}

// Set GHC_TEST_BROWSER to a Chromium executable to exercise the embedded JS
// without a browser library, a user profile, or live provider calls.
func TestDashboardBrowser(t *testing.T) {
	browser := os.Getenv("GHC_TEST_BROWSER")
	if browser == "" {
		t.Skip("set GHC_TEST_BROWSER to run the browser test")
	}
	test, err := os.ReadFile("testdata/dashboard.js")
	if err != nil {
		t.Fatal(err)
	}
	page := strings.Replace(string(indexHTML), "<script>", "<script>"+string(test)+"</script><script>", 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, page)
	}))
	defer srv.Close()
	for _, size := range []string{"1280,860", "390,860"} {
		t.Run(size, func(t *testing.T) {
			checkDashboard(t, browser, size, srv.URL)
		})
	}
}

func checkDashboard(t *testing.T, browser, size, url string) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, browser, "--headless", "--no-first-run", "--no-default-browser-check", "--disable-background-networking", "--user-data-dir="+t.TempDir(), "--virtual-time-budget=16000", "--window-size="+size, "--dump-dom", url)
	out, err := cmd.Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			t.Logf("browser stderr: %.500s", exit.Stderr)
		}
		t.Fatal(err, ctx.Err())
	}
	if !strings.Contains(string(out), `<title>PASS</title>`) {
		t.Fatalf("browser assertions failed: %.650s", out)
	}
}
