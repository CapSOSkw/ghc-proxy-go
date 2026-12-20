// Package server wires all blocks into one HTTP server (Block D).
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/anthropic"
	"github.com/CapSOSkw/ghc-proxy-go/internal/auth"
	"github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo"
	"github.com/CapSOSkw/ghc-proxy-go/internal/codex"
	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/models"
	"github.com/CapSOSkw/ghc-proxy-go/internal/openai"
	"github.com/CapSOSkw/ghc-proxy-go/internal/reqlog"
	"github.com/CapSOSkw/ghc-proxy-go/internal/security"
	"github.com/CapSOSkw/ghc-proxy-go/internal/update"
	"github.com/CapSOSkw/ghc-proxy-go/internal/upstream"
	"github.com/CapSOSkw/ghc-proxy-go/internal/webui"
)

// App holds the wired components.
type App struct {
	Config   *config.Config
	Auth     *auth.Manager
	Upstream *upstream.Client
	Catalog  *models.Catalog
	Guard    *security.Guard
	Requests *reqlog.Log
	Handler  http.Handler
	restart  chan func() error
}

// New wires all components. It does not start background work.
func New(cfg *config.Config, log *slog.Logger) (*App, error) {
	px := upstream.NewProxy(cfg)
	hc := upstream.NewHTTPClient(cfg, px)
	am := auth.NewManager(cfg, hc, log)
	up := upstream.New(cfg, am, hc, log)
	cat := models.NewCatalog(cfg, up, log)
	guard, err := security.New(cfg, log)
	if err != nil {
		return nil, err
	}
	if err := guard.CheckStartup(); err != nil {
		return nil, err
	}
	rl := reqlog.New(cfg.RecentRequests)
	media := config.NewMediaStore(cfg)
	d := core.Deps{Media: media, Config: cfg, Logger: log, Tokens: am, Upstream: up, Catalog: cat, APIKeys: guard}

	mux := http.NewServeMux()
	restart := make(chan func() error, 1)
	mux.HandleFunc("POST /api/update", updateHandler(hc, update.Install, restart))
	models.Register(mux, d)
	openai.Register(mux, d)
	anthropic.Register(mux, d)
	codex.Register(mux, d)
	management{media: media, auth: am, catalog: cat, lastRejection: up.LastRejection, requests: rl, cfg: cfg, proxy: px, closeIdle: hc.CloseIdleConnections}.register(mux)
	mux.Handle("GET /{$}", webui.Handler())

	am.OnSignedIn(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = cat.Refresh(ctx)
	})
	am.OnSignedOut(cat.Clear)

	h := noStore(guard.Middleware(rl.Middleware(mux)))
	return &App{Config: cfg, Auth: am, Upstream: up, Catalog: cat, Guard: guard, Requests: rl, Handler: h, restart: restart}, nil
}

func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/health" || r.URL.Path == "/v1/models/full/refresh" {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func listenAddress(cfg *config.Config) string {
	return net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
}

// Run listens on cfg.Host:cfg.Port and serves until ctx is cancelled. A
// busy port is an error; the server never moves to another port.
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	// Publish an ephemeral port to the status and config export handlers
	// before serving, without changing the caller's configuration.
	local := *cfg
	cfg = &local
	app, err := New(cfg, log)
	if err != nil {
		return err
	}
	ln, err := listen(cfg)
	if err != nil {
		return err
	}
	cfg.Port = ln.Addr().(*net.TCPAddr).Port
	return serve(ctx, ln, app.Handler, app.Catalog, log, app.restart, app.Auth.RunAutoRefresh)
}

func listen(cfg *config.Config) (net.Listener, error) {
	addr := listenAddress(cfg)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w (is another instance running? use --port)", addr, err)
	}
	return ln, nil
}

func serve(ctx context.Context, ln net.Listener, handler http.Handler, catalog core.Catalog, log *slog.Logger, ready <-chan func() error, renew func(context.Context)) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No ReadTimeout/WriteTimeout: model streams can run for a long time.
	}
	background, stop := context.WithCancel(ctx)
	defer stop()
	var jobs sync.WaitGroup
	if renew != nil {
		jobs.Go(func() { renew(background) })
	}
	jobs.Go(func() {
		ictx, cancel := context.WithTimeout(background, time.Minute)
		defer cancel()
		_ = catalog.Refresh(ictx)
	})
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	addr := ln.Addr().(*net.TCPAddr)
	host := addr.IP.String()
	if addr.IP.IsUnspecified() {
		host = "127.0.0.1"
	}
	log.Info("listening", "addr", addr.String(), "webui", "http://"+net.JoinHostPort(host, strconv.Itoa(addr.Port))+"/", "version", buildinfo.Version)
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case restart := <-ready:
		log.Info("update installed, waiting for active requests before restart")
		if err := srv.Shutdown(ctx); err != nil {
			return err
		}
		// A one-use OAuth refresh may already have invalidated its old credential.
		// Let it finish saving the replacement before we replace this process.
		stop()
		jobs.Wait()
		return restart()
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}
