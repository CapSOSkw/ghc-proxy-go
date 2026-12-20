package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	editorVersion = "1.93.0"
	pluginVersion = "0.24.0"
	apiVersion    = "2025-04-01"
)

func TestE2E(t *testing.T) {
	if os.Getenv("GHC_E2E") != "1" {
		t.Skip("set GHC_E2E=1 to build and run the real proxy")
	}
	bin := buildProxy(t)
	t.Run("API", func(t *testing.T) {
		upstream := newFakeCopilot(t)
		testAPI(t, startProxy(t, bin, upstream), upstream)
	})
	t.Run("VideoSession", func(t *testing.T) {
		upstream := newLimitedFakeCopilot(t, 8<<10)
		testVideoSession(t, startProxy(t, bin, upstream), upstream)
	})
	if os.Getenv("GHC_E2E_EDGE") == "1" {
		t.Run("Edge", func(t *testing.T) {
			upstream := newFakeCopilot(t)
			p := startProxy(t, bin, upstream)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, "node", "edge.mjs", p.base, upstream.URL)
			cmd.Env = append(platformEnv(), "PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1")
			out, err := cmd.CombinedOutput()
			t.Logf("node edge.mjs <proxy> <fake>\n%s", out)
			if err != nil {
				t.Fatalf("Playwright Edge: %v", err)
			}
			assertUpstream(t, upstream.drain(), p.key)
			if !upstream.approved.Load() || upstream.modelRefreshes.Load() < 2 {
				t.Fatal("Edge did not approve the fake login and fetch the changed catalog")
			}
		})
	} else {
		t.Log("Edge was not requested (set GHC_E2E_EDGE=1)")
	}
}

// Build/browser tools need a few platform paths. Keep credential and proxy
// variables out of their environments and start the product with only OS basics.
func platformEnv() []string {
	var env []string
	for _, name := range []string{
		"PATH", "PATHEXT", "SystemRoot", "WINDIR", "COMSPEC", "ProgramFiles", "ProgramFiles(x86)",
		"USERPROFILE", "LOCALAPPDATA", "HOME", "XDG_CACHE_HOME", "TEMP", "TMP", "TMPDIR",
	} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return env
}

func buildProxy(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "ghc-proxy-go")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", bin, "./cmd/ghc-proxy-go")
	cmd.Dir = ".."
	cmd.Env = append(platformEnv(), "CGO_ENABLED=0", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOENV=off", "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("CGO_ENABLED=0 go build ./cmd/ghc-proxy-go: %v\n%s", err, out)
	}
	t.Logf("CGO_ENABLED=0 go build ./cmd/ghc-proxy-go (%s/%s)", runtime.GOOS, runtime.GOARCH)
	return bin
}

type processLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *processLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *processLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type proxy struct {
	dir, base, key string
	client         *http.Client
}

var (
	webUIAddr = regexp.MustCompile(`webui=(http://127\.0\.0\.1:[1-9][0-9]*)/`)
	localKey  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func startProxy(t *testing.T, bin string, upstream *fakeCopilot) *proxy {
	t.Helper()
	dir := t.TempDir()
	config, err := json.Marshal(map[string]any{
		"github_base_url": upstream.URL, "github_api_base_url": upstream.URL, "copilot_api_base_url": upstream.URL,
		"require_api_key": true, "vscode_version": editorVersion, "copilot_chat_version": pluginVersion, "api_version": apiVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), config, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, "--config-dir", dir, "--host", "127.0.0.1", "--port", "0")
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "USERPROFILE=" + dir, "APPDATA=" + dir, "LOCALAPPDATA=" + dir}
	if root, ok := os.LookupEnv("SystemRoot"); ok {
		cmd.Env = append(cmd.Env, "SystemRoot="+root)
	}
	var logs processLog
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		stop()
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- cmd.Wait(); close(stopped) }()
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	p := &proxy{dir: dir, client: &http.Client{
		Timeout: 10 * time.Second, Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		stop()
		<-stopped
		out := logs.String()
		assertNoSecrets(t, out, p.key)
		if t.Failed() {
			t.Logf("proxy output:\n%s", out)
		}
	})
	eventually(t, "proxy health", func() bool {
		select {
		case err := <-stopped:
			t.Fatalf("proxy exited before becoming ready: %v", err)
		default:
		}
		m := webUIAddr.FindStringSubmatch(logs.String())
		if len(m) != 2 {
			return false
		}
		p.base = m[1]
		resp, err := p.client.Get(p.base + "/health")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	key, err := os.ReadFile(filepath.Join(dir, "api-key.txt"))
	if err != nil {
		t.Fatal(err)
	}
	p.key = strings.TrimSpace(string(key))
	if !localKey.MatchString(p.key) {
		t.Fatal("api-key.txt does not hold a 64-digit hex key")
	}
	return p
}

func eventually(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type reply struct {
	header http.Header
	body   string
}

func (p *proxy) request(t *testing.T, method, path, body string, key bool, host string, want int) reply {
	t.Helper()
	return p.threadRequest(t, method, path, body, key, host, want, "")
}

func (p *proxy) threadRequest(t *testing.T, method, path, body string, key bool, host string, want int, thread string) reply {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, p.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Host = host
	if thread != "" {
		req.Header.Set("Thread-Id", thread)
	}
	if key {
		req.Header.Set("Authorization", "Bearer "+p.key)
		req.Header.Set("x-api-key", p.key)
		req.Header.Set("x-goog-api-key", p.key)
		if path == "/v1/messages" {
			req.Header.Set("Anthropic-Beta", "e2e-beta")
		}
	}
	resp, err := p.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	if resp.StatusCode != want {
		t.Fatalf("%s %s: HTTP %d, want %d: %s", method, path, resp.StatusCode, want, b)
	}
	return reply{resp.Header, string(b)}
}

func decode[T any](t *testing.T, body string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal([]byte(body), &value); err != nil {
		t.Fatalf("invalid JSON: %v: %s", err, body)
	}
	return value
}
