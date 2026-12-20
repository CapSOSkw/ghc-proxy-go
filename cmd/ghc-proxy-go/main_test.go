package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo"
	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
)

func TestCLI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.EnvConfigDir, dir)
	var out bytes.Buffer
	var called string
	var got *config.Config
	var debug bool
	serve := func(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
		called, got, debug = "serve", cfg, log.Enabled(ctx, slog.LevelDebug)
		return nil
	}
	stopped := errors.New("fake device flow cancelled")
	login := func(ctx context.Context, cfg *config.Config, log *slog.Logger, w io.Writer) error {
		called, got = "login", cfg
		fmt.Fprint(w, "ABCD")
		return stopped
	}
	runCLI := func(args ...string) error {
		out.Reset()
		called = ""
		return execute(t.Context(), args, &out, serve, login)
	}
	if err := runCLI(); err != nil || called != "serve" || got.Host != "127.0.0.1" || got.Port != 8313 || got.Dir != dir || debug {
		t.Fatalf("default serve: %v %+v", err, got)
	}
	other := t.TempDir()
	if err := runCLI("serve", "--host", "::1", "--port", "0", "--config-dir", other, "--account-type", "business", "--log-level", "debug", "--upstream-proxy", "socks5://127.0.0.1:1080"); err != nil || called != "serve" || got.Dir != other || got.Port != 0 || got.Host != "::1" || got.AccountType != "business" || got.UpstreamProxy != "socks5://127.0.0.1:1080" || !debug {
		t.Fatalf("serve flags: %v %+v", err, got)
	}
	if err := os.WriteFile(got.Path(config.ConfigFileName), []byte(`{"port":9234}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runCLI("--config-dir", other); err != nil || got.Port != 9234 {
		t.Fatal("config override", err)
	}
	if err := runCLI("login", "--account-type", "enterprise"); !errors.Is(err, stopped) || called != "login" || got.AccountType != "enterprise" || out.String() != "ABCD" {
		t.Fatal("login", err)
	}
	if err := runCLI("version"); err != nil || called != "" || out.String() != "ghc-proxy-go "+buildinfo.Version+" ("+buildinfo.Commit+")\n" {
		t.Fatal("version", out.String(), err)
	}
	for _, s := range []string{"bad", "serve extra", "--port -1", "--port 65536", "--account-type unknown", "--log-level verbose", "--upstream-proxy 127.0.0.1:10808"} {
		if err := runCLI(strings.Fields(s)...); err == nil || called != "" {
			t.Errorf("accepted %s", s)
		}
	}
}
