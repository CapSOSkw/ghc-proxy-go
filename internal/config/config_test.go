package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestResolveDirPrecedence(t *testing.T) {
	t.Setenv(EnvConfigDir, filepath.Join(t.TempDir(), "env"))
	flag := filepath.Join(t.TempDir(), "flag")
	if got, _ := ResolveDir(flag); got != flag {
		t.Fatalf("flag not preferred: %s", got)
	}
	if got, _ := ResolveDir(""); filepath.Base(got) != "env" {
		t.Fatalf("env not used: %s", got)
	}
	t.Setenv(EnvConfigDir, "")
	got, err := ResolveDir("")
	if err != nil || filepath.Base(got) != ".ghc-proxy-go" {
		t.Fatalf("default dir = %q, %v", got, err)
	}
}

func TestLoadDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != DefaultPort || cfg.Host != DefaultHost || !cfg.RequireAPIKey {
		t.Fatalf("defaults wrong: %+v", cfg)
	}
	if cfg.CopilotBaseURL() != "https://api.githubcopilot.com" {
		t.Fatalf("base url = %s", cfg.CopilotBaseURL())
	}
	js := `{"port":9000,"account_type":"Business","sse_keepalive_interval":5,"upstream_read_timeout":"2m"}`
	if err := os.WriteFile(filepath.Join(dir, ConfigFileName), []byte(js), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 9000 || cfg.CopilotBaseURL() != "https://api.business.githubcopilot.com" {
		t.Fatalf("override failed: port=%d base=%s", cfg.Port, cfg.CopilotBaseURL())
	}
	if cfg.SSEKeepaliveInterval.D() != 5*time.Second || cfg.UpstreamReadTimeout.D() != 2*time.Minute {
		t.Fatalf("durations: %v %v", cfg.SSEKeepaliveInterval.D(), cfg.UpstreamReadTimeout.D())
	}
	if cfg.ModelMappings.Exact["opus"] != "claude-opus-5-5" {
		t.Fatal("default mappings lost")
	}
}

func TestRecentRequestLimit(t *testing.T) {
	cfg := Default()
	if cfg.RecentRequests != 30 {
		t.Fatalf("default recent_requests = %d", cfg.RecentRequests)
	}
	for input, want := range map[int]int{-1: 30, 0: 30, 8: 8, 30: 30, 31: 30, 200: 30} {
		cfg.RecentRequests = input
		if err := cfg.Validate(); err != nil || cfg.RecentRequests != want {
			t.Errorf("recent_requests %d: got %d, %v; want %d", input, cfg.RecentRequests, err, want)
		}
	}
}

func TestLoadRejectsBadAccountType(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ConfigFileName), []byte(`{"account_type":"ghe"}`), 0o600)
	if _, err := Load(dir); err == nil {
		t.Fatal("bad account_type accepted")
	}
}

func TestUpstreamProxyValidation(t *testing.T) {
	cfg := Default()
	if cfg.UpstreamProxy != "" || cfg.UpstreamHTTP2 {
		t.Fatalf("defaults: proxy=%q http2=%v", cfg.UpstreamProxy, cfg.UpstreamHTTP2)
	}
	for _, ok := range []string{"", " http://127.0.0.1:10808 ", "socks5h://localhost:1080", "https://user:pass@proxy.example:8443"} {
		cfg.UpstreamProxy = ok
		if err := cfg.Validate(); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"127.0.0.1:10808", "ftp://proxy:21", "http://", "http://user:secret@[::1"} {
		cfg.UpstreamProxy = bad
		err := cfg.Validate()
		if err == nil {
			t.Errorf("%q accepted", bad)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("error leaks credentials: %v", err)
		}
	}
}

func TestUpstreamProxyEnabled(t *testing.T) {
	cfg := Default()
	cfg.UpstreamProxy = "http://127.0.0.1:10808"
	if !cfg.UpstreamProxyOn() {
		t.Fatal("a configured URL without upstream_proxy_enabled must be on")
	}
	off := false
	cfg.UpstreamProxyEnabled = &off
	if cfg.UpstreamProxyOn() || cfg.Validate() != nil {
		t.Fatal("disabled proxy should keep its URL and validate")
	}
	on := true
	cfg.UpstreamProxy, cfg.UpstreamProxyEnabled = "", &on
	if cfg.Validate() == nil {
		t.Fatal("enabled proxy without URL accepted")
	}
}

func TestSaveUpstreamProxy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ConfigFileName)
	if err := os.WriteFile(path, []byte(`{"port": 9000, "custom": {"keep": [1, 2]}, "upstream_proxy_enabled": true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveUpstreamProxy(dir, false, "socks5://127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if cfg.Port != 9000 || cfg.UpstreamProxy != "socks5://127.0.0.1:1080" || cfg.UpstreamProxyOn() || !strings.Contains(string(b), `"keep": [`) {
		t.Fatalf("port=%d proxy=%q on=%v file=%s", cfg.Port, cfg.UpstreamProxy, cfg.UpstreamProxyOn(), b)
	}
	if info, _ := os.Stat(path); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode().Perm())
	}
	empty := t.TempDir()
	if err := SaveUpstreamProxy(empty, true, "http://127.0.0.1:10808"); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(empty); err != nil || !cfg.UpstreamProxyOn() {
		t.Fatalf("new config.json: %v %v", cfg, err)
	}
	_ = os.WriteFile(filepath.Join(empty, ConfigFileName), []byte(`{broken`), 0o600)
	if SaveUpstreamProxy(empty, true, "http://127.0.0.1:10808") == nil {
		t.Fatal("invalid config.json overwritten")
	}
}

func TestWriteSecretFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", GitHubTokenFileName)
	if err := WriteSecretFile(p, []byte("one\n")); err != nil {
		t.Fatal(err)
	}
	if err := WriteSecretFile(p, []byte("two\n")); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSecretFile(p)
	if err != nil || got != "two" {
		t.Fatalf("got %q, %v", got, err)
	}
	if runtime.GOOS != "windows" {
		st, _ := os.Stat(p)
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v", st.Mode().Perm())
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(p))
	if len(entries) != 1 {
		t.Fatalf("temp files left: %v", entries)
	}
	if err := RemoveSecretFile(p); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSecretFile(p); err != nil {
		t.Fatalf("second remove: %v", err)
	}
	if got, _ := ReadSecretFile(p); got != "" {
		t.Fatal("file still readable")
	}
}

func TestIsLoopbackHost(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1": true, "127.1.2.3": true, "localhost": true, "::1": true, "[::1]": true,
		"0:0:0:0:0:0:0:1": true, "::ffff:127.0.0.1": true,
		"127.evil.com": false, "127.0.0.1.nip.io": false, "0.0.0.0": false, "192.168.1.2": false, "": false,
	}
	for host, want := range cases {
		c := &Config{Host: host}
		if got := c.IsLoopbackHost(); got != want {
			t.Errorf("IsLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestDurationNullKeepsDefaultAndRangeChecked(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ConfigFileName), []byte(`{"upstream_read_timeout":null,"sse_keepalive_interval":null}`), 0o600)
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UpstreamReadTimeout.D() != 1800*time.Second || cfg.SSEKeepaliveInterval.D() != 30*time.Second {
		t.Fatalf("null overwrote defaults: %v %v", cfg.UpstreamReadTimeout.D(), cfg.SSEKeepaliveInterval.D())
	}
	for _, js := range []string{`{"upstream_read_timeout":1e20}`, `{"upstream_read_timeout":0}`, `{"upstream_read_timeout":"-1s"}`, `{"sse_keepalive_interval":"9999999h"}`} {
		_ = os.WriteFile(filepath.Join(dir, ConfigFileName), []byte(js), 0o600)
		if _, err := Load(dir); err == nil {
			t.Errorf("Load accepted %s", js)
		}
	}
}

func TestWriteSecretFileConcurrentReaders(t *testing.T) {
	p := filepath.Join(t.TempDir(), APIKeyFileName)
	if err := WriteSecretFile(p, []byte("seed")); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			_, _ = ReadSecretFile(p)
		}
	}()
	for i := 0; i < 100; i++ {
		if err := WriteSecretFile(p, []byte("v")); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	<-done
}
