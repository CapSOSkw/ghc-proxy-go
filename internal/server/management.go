package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/auth"
	"github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo"
	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
	"github.com/CapSOSkw/ghc-proxy-go/internal/reqlog"
	"github.com/CapSOSkw/ghc-proxy-go/internal/upstream"
)

type loginManager interface {
	Status() auth.Status
	StartDeviceFlow(context.Context) (auth.DeviceFlowStatus, error)
	CancelDeviceFlow() auth.DeviceFlowStatus
	Logout() error
	SubmitToken(context.Context, string) error
	ImportFromGH(context.Context) error
}

type management struct {
	auth    loginManager
	catalog interface {
		core.Catalog
		LastRefresh() (time.Time, error)
	}
	lastRejection func() *upstream.Rejection
	requests      *reqlog.Log
	cfg           *config.Config
	proxy         *upstream.Proxy
	media         *config.MediaStore
	closeIdle     func()
}

func (m management) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, map[string]any{
			"status": "ok", "version": buildinfo.Version,
			"signed_in": m.auth.Status().SignedIn, "models": len(m.catalog.List()),
		})
	})
	mux.HandleFunc("GET /api/providers/status", m.status)
	mux.HandleFunc("GET /api/requests/recent", m.recent)
	mux.HandleFunc("GET /api/upstream-proxy", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, m.proxyState())
	})
	mux.HandleFunc("PUT /api/upstream-proxy", m.setProxy)
	mux.HandleFunc("GET /api/media-optimization", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, m.media.Current())
	})
	mux.HandleFunc("PUT /api/media-optimization", m.setMedia)
	const login = "POST /api/auth/copilot/github/"
	mux.HandleFunc(login+"device-login", func(w http.ResponseWriter, r *http.Request) {
		// Polling continues after the 202 response closes the HTTP request.
		flow, err := m.auth.StartDeviceFlow(context.Background())
		if err != nil {
			fail(w, 502, "Could not start GitHub device login.")
			return
		}
		httpx.WriteJSON(w, http.StatusAccepted, flow)
	})
	mux.HandleFunc(login+"cancel", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, 200, m.auth.CancelDeviceFlow())
	})
	mux.HandleFunc(login+"logout", func(w http.ResponseWriter, r *http.Request) {
		if err := m.auth.Logout(); err != nil {
			fail(w, 500, "Could not clear the saved login.")
			return
		}
		httpx.WriteJSON(w, 200, m.auth.Status())
	})
	mux.HandleFunc(login+"token", m.token)
	mux.HandleFunc(login+"import-gh", func(w http.ResponseWriter, r *http.Request) {
		if err := m.auth.ImportFromGH(r.Context()); err != nil {
			fail(w, 502, "Import failed. Check gh login and Copilot access.")
			return
		}
		httpx.WriteJSON(w, 200, m.auth.Status())
	})
}

// Keep errors from token exchange, gh and the filesystem out of responses.
func fail(w http.ResponseWriter, status int, message string) {
	httpx.WriteJSON(w, status, map[string]string{"error": message})
}

func (m management) token(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Token string `json:"token"`
	}
	body, err := httpx.ReadJSONBody(r, 16<<10)
	if err != nil || json.Unmarshal(body, &input) != nil || strings.TrimSpace(input.Token) == "" {
		fail(w, 400, "Expected a non-empty GitHub token in a JSON object.")
		return
	}
	if err := m.auth.SubmitToken(r.Context(), strings.TrimSpace(input.Token)); err != nil {
		fail(w, 400, "Token validation failed. Check Copilot access.")
		return
	}
	httpx.WriteJSON(w, 200, m.auth.Status())
}

func (m management) status(w http.ResponseWriter, r *http.Request) {
	st := struct {
		auth.Status
		Version             string              `json:"version"`
		Listen              string              `json:"listen"`
		LastRejection       *upstream.Rejection `json:"last_rejection"`
		Models              int                 `json:"models"`
		ModelsLastRefreshAt *time.Time          `json:"models_last_refresh_at"`
		ModelsLastError     string              `json:"models_last_error"`
	}{
		Status:        m.auth.Status(),
		Version:       buildinfo.Version,
		Listen:        listenAddress(m.cfg),
		LastRejection: m.lastRejection(),
		Models:        len(m.catalog.List()),
	}
	at, err := m.catalog.LastRefresh()
	if !at.IsZero() {
		st.ModelsLastRefreshAt = &at
	}
	if err != nil {
		st.ModelsLastError = err.Error()
	}
	httpx.WriteJSON(w, 200, st)
}

func (m management) recent(w http.ResponseWriter, r *http.Request) {
	limit := config.MaxRecentRequests
	if s := r.URL.Query().Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			fail(w, 400, "limit must be a positive integer.")
			return
		}
		limit = min(n, config.MaxRecentRequests)
	}
	httpx.WriteJSON(w, 200, m.requests.Recent(limit))
}

func (m management) proxyState() map[string]any {
	s := m.proxy.Setting()
	env := ""
	if req, err := http.NewRequest(http.MethodGet, m.cfg.CopilotBaseURL(), nil); err == nil {
		if u, _ := http.ProxyFromEnvironment(req); u != nil {
			env = u.Redacted()
		}
	}
	return map[string]any{"enabled": s.Enabled, "url": s.URL, "environment_proxy": env}
}

// setProxy saves the choice to config.json and applies it to new requests.
func (m management) setProxy(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Enabled *bool   `json:"enabled"`
		URL     *string `json:"url"`
	}
	body, err := httpx.ReadJSONBody(r, 16<<10)
	if err != nil || json.Unmarshal(body, &input) != nil || input.Enabled == nil || input.URL == nil {
		fail(w, 400, "Expected a JSON object with enabled and url.")
		return
	}
	_, err = m.proxy.Update(upstream.ProxySetting{Enabled: *input.Enabled, URL: *input.URL}, func(s upstream.ProxySetting) error {
		return config.SaveUpstreamProxy(m.cfg.Dir, s.Enabled, s.URL)
	})
	var invalid *upstream.InvalidProxyError
	switch {
	case errors.As(err, &invalid):
		fail(w, 400, invalid.Error())
		return
	case err != nil:
		fail(w, 500, "Could not save config.json.")
		return
	}
	m.closeIdle()
	httpx.WriteJSON(w, 200, m.proxyState())
}

func (m management) setMedia(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Enabled     *bool `json:"enabled"`
		TargetMiB   *int  `json:"target_mib"`
		PreviewEdge *int  `json:"preview_edge"`
		JPEGQuality *int  `json:"jpeg_quality"`
	}
	body, err := httpx.ReadJSONBody(r, 16<<10)
	if err != nil || json.Unmarshal(body, &input) != nil || input.Enabled == nil ||
		input.TargetMiB == nil || input.PreviewEdge == nil || input.JPEGQuality == nil {
		fail(w, 400, "Expected a JSON object with enabled, target_mib, preview_edge and jpeg_quality.")
		return
	}
	next := config.MediaSettings{
		Enabled: *input.Enabled, TargetMiB: *input.TargetMiB,
		PreviewEdge: *input.PreviewEdge, JPEGQuality: *input.JPEGQuality,
	}
	if err := next.Validate(); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err := m.media.Update(next); err != nil {
		fail(w, 500, "Could not save config.json.")
		return
	}
	httpx.WriteJSON(w, 200, next)
}
