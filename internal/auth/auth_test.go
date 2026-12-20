package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/ghcli"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	t.Setenv(config.EnvGitHubToken, "")
	t.Setenv("GITHUB_TOKEN", "generic-ignored")
	t.Setenv("GH_TOKEN", "also-ignored")
	cfg := config.Default()
	cfg.Dir = t.TempDir()
	cfg.GitHubBaseURL, cfg.GitHubAPIBaseURL = "https://oauth.invalid", "https://api.invalid"
	return cfg
}

func testServer(t *testing.T, handler http.HandlerFunc) *Manager {
	t.Helper()
	cfg := testConfig(t)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg.GitHubBaseURL, cfg.GitHubAPIBaseURL = server.URL, server.URL
	return NewManager(cfg, server.Client(), nil)
}

func TestSourcesAndLogout(t *testing.T) {
	cfg := testConfig(t)
	client := &http.Client{}
	if m := NewManager(cfg, client, nil); m.Status().SignedIn || !m.Status().NeedsSignIn || m.Status().LastError != "signed_out" {
		t.Fatal(m.Status())
	}
	path := cfg.Path(config.GitHubTokenFileName)
	if err := config.WriteSecretFile(path, []byte(" file-token\n")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ env, source, token string }{
		{"  ", "file", "file-token"},
		{" env-token ", "environment", "env-token"},
	} {
		t.Setenv(config.EnvGitHubToken, tc.env)
		m := NewManager(cfg, client, nil)
		if s := m.Status(); !s.SignedIn || s.Source != tc.source || m.credential.Access != tc.token || s.NeedsSignIn {
			t.Fatal(s)
		}
	}
	m := NewManager(cfg, client, nil)
	var called bool
	m.OnSignedOut(func() { called = m.Status().NeedsSignIn })
	if err := m.Logout(); err != nil || !called {
		t.Fatalf("logout: %v hook=%v", err, called)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := m.Token(t.Context()); !errors.Is(err, core.ErrNotSignedIn) {
		t.Fatal(err)
	}
}

func TestSubmitAndImport(t *testing.T) {
	m := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "token old", "token imported":
			fmt.Fprint(w, `{"token":"copilot-secret"}`)
		default:
			http.Error(w, "invalid-secret", 401)
		}
	})
	path := m.cfg.Path(config.GitHubTokenFileName)
	hook := make(chan string, 2)
	m.OnSignedIn(func() { hook <- m.Status().Source })
	check := func(want string) {
		t.Helper()
		select {
		case source := <-hook:
			if source != "file" {
				t.Fatal(source)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing login hook")
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatal("wrong token file", err)
		}
		if runtime.GOOS != "windows" {
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("wrong token file permissions", err)
			}
		}
	}
	ctx := t.Context()
	if err := m.SubmitToken(ctx, " old\n"); err != nil {
		t.Fatal(err)
	}
	check("old")
	before, cache := m.Status(), m.cache
	unchanged := func(err error) {
		t.Helper()
		b, readErr := os.ReadFile(path)
		if err == nil || strings.Contains(err.Error(), "secret") || readErr != nil || string(b) != "old" ||
			!reflect.DeepEqual(m.Status(), before) || m.cache != cache || m.credential.Access != "old" {
			t.Fatalf("failed validation changed state or leaked input: %v, %+v", err, m.Status())
		}
	}
	unchanged(m.SubmitToken(ctx, "invalid-secret"))
	unchanged(m.SubmitToken(ctx, "bad\r\nsecret"))
	unchanged(m.SubmitToken(ctx, " "))
	// Re-execute only this test binary, never the installed gh.
	m.command = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		d, ok := ctx.Deadline()
		if name != ghcli.Path() || strings.Join(args, " ") != "auth token --hostname github.com" || !ok || time.Until(d) < 9*time.Second || time.Until(d) > 10*time.Second {
			t.Fatal("wrong gh invocation")
		}
		return exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGHHelper$")
	}
	t.Setenv("AUTH_TEST_GH", "fail")
	unchanged(m.ImportFromGH(ctx))
	t.Setenv("AUTH_TEST_GH", "invalid-secret")
	unchanged(m.ImportFromGH(ctx))
	t.Setenv("AUTH_TEST_GH", "imported")
	if err := m.ImportFromGH(ctx); err != nil {
		t.Fatal(err)
	}
	check("imported")
	if m.cache.Generation <= cache.Generation {
		t.Fatal("generation did not advance")
	}
}

func TestGHHelper(t *testing.T) {
	value := os.Getenv("AUTH_TEST_GH")
	if value == "" {
		return
	}
	if os.Getenv("GITHUB_TOKEN") != "" || os.Getenv("GH_TOKEN") != "" || value == "fail" {
		fmt.Fprintln(os.Stderr, "secret")
		os.Exit(1)
	}
	fmt.Println(value)
	os.Exit(0)
}

func TestWriteFailureKeepsLogin(t *testing.T) {
	m := testServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"token":"session"}`) })
	if err := m.SubmitToken(t.Context(), "old"); err != nil {
		t.Fatal(err)
	}
	before := m.Status()
	m.cfg.Dir = m.cfg.Path(config.GitHubTokenFileName) // a file cannot contain the next file
	if err := m.SubmitToken(t.Context(), "new"); err == nil || !reflect.DeepEqual(before, m.Status()) || m.credential.Access != "old" {
		t.Fatalf("non-atomic login: %v", err)
	}
}
