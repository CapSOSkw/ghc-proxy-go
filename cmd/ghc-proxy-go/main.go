// Command ghc-proxy-go is a local GitHub Copilot proxy.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/CapSOSkw/ghc-proxy-go/internal/auth"
	"github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo"
	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/server"
	"github.com/CapSOSkw/ghc-proxy-go/internal/upstream"
)

func main() {
	if err := run(os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return execute(ctx, args, os.Stdout, server.Run, func(ctx context.Context, cfg *config.Config, log *slog.Logger, out io.Writer) error {
		return auth.NewManager(cfg, upstream.NewHTTPClient(cfg, nil), log).LoginCLI(ctx, out)
	})
}

func execute(ctx context.Context, args []string, out io.Writer,
	serve func(context.Context, *config.Config, *slog.Logger) error,
	login func(context.Context, *config.Config, *slog.Logger, io.Writer) error) error {
	cmd := "serve"
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		cmd, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: ghc-proxy-go [serve|login|version] [flags]")
		fs.PrintDefaults()
	}
	configDir := fs.String("config-dir", "", "config directory (default ~/.ghc-proxy-go, or $"+config.EnvConfigDir+")")
	host := fs.String("host", "", "listen address (default 127.0.0.1)")
	port := fs.Int("port", config.DefaultPort, "listen port")
	accountType := fs.String("account-type", "", "individual, business or enterprise")
	upstreamProxy := fs.String("upstream-proxy", "", "http, https or socks5 proxy URL for GitHub and Copilot traffic (default: HTTPS_PROXY/NO_PROXY)")
	var level slog.Level
	fs.TextVar(&level, "log-level", slog.LevelInfo, "debug, info, warn or error")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional argument")
	}
	switch cmd {
	case "version":
		fmt.Fprintf(out, "ghc-proxy-go %s (%s)\n", buildinfo.Version, buildinfo.Commit)
		return nil
	case "serve", "login":
	default:
		return fmt.Errorf("unknown command %q (serve, login, version)", cmd)
	}
	dir, err := config.ResolveDir(*configDir)
	if err != nil {
		return err
	}
	cfg, err := config.Load(dir)
	if err != nil {
		return err
	}
	if *host != "" {
		cfg.Host = *host
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			cfg.Port = *port
		}
	})
	if *accountType != "" {
		cfg.AccountType = *accountType
	}
	if *upstreamProxy != "" {
		on := true
		cfg.UpstreamProxy, cfg.UpstreamProxyEnabled = *upstreamProxy, &on
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if cmd == "login" {
		return login(ctx, cfg, log, out)
	}
	return serve(ctx, cfg, log)
}
