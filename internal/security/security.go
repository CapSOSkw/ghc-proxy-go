// Package security implements the local API key, the Host header guard,
// the browser Origin/CSRF guard and the loopback-only policy (Block C2).
package security

import (
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

// Guard implements core.APIKeyProvider and the request guard middleware.
type Guard struct {
	cfg   *config.Config
	key   string
	hosts map[string]bool
}

var _ core.APIKeyProvider = (*Guard)(nil)

// New loads <config>/api-key.txt, creating it (64 lowercase hex chars,
// 0600) when RequireAPIKey is true and the file is missing.
func New(cfg *config.Config, log *slog.Logger) (*Guard, error) {
	key, err := loadKey(cfg.Path(config.APIKeyFileName), cfg.RequireAPIKey)
	if err != nil {
		return nil, err
	}
	hosts := map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}
	if name, err := os.Hostname(); err == nil {
		hosts[strings.ToLower(name)] = true
	} else if log != nil {
		log.Warn("cannot add local hostname to Host allowlist", "error", err)
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil && log != nil {
		log.Warn("cannot add interface addresses to Host allowlist", "error", err)
	}
	for _, addr := range addrs {
		if network, ok := addr.(*net.IPNet); ok {
			hosts[network.IP.String()] = true
		}
	}
	for _, host := range cfg.AllowedHosts {
		hosts[hostName(strings.TrimSpace(host))] = true
	}
	delete(hosts, "")
	return &Guard{cfg: cfg, key: key, hosts: hosts}, nil
}

// CheckStartup refuses a non-loopback listen address when RequireAPIKey is false.
func (g *Guard) CheckStartup() error {
	host := g.cfg.Host
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	ip, _ := netip.ParseAddr(host)
	if !g.cfg.RequireAPIKey && !strings.EqualFold(host, "localhost") && !ip.IsLoopback() {
		return errors.New("non-loopback listen address requires require_api_key=true")
	}
	return nil
}

// APIKey returns the loaded key, or "" if disabled and no key exists.
func (g *Guard) APIKey() (string, error) { return g.key, nil }

// Middleware applies, in order: Host guard, /health bypass, loopback-only
// for non-LLM routes, browser Origin/Sec-Fetch-Site guard, API key check.
func (g *Guard) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.hosts[hostName(r.Host)] {
			httpx.OpenAIError(w, http.StatusForbidden, "permission_error", "host_not_allowed", "Host not allowed")
			return
		}
		path := r.URL.Path
		if path == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		peer, _ := netip.ParseAddrPort(r.RemoteAddr)
		local := peer.Addr().IsLoopback()
		llm := IsLLMPath(path)
		if !local && (!llm || path == "/v1/models/full/refresh") {
			httpx.OpenAIError(w, http.StatusForbidden, "permission_error", "loopback_only", "Local access only")
			return
		}
		sameOrigin, allowed := browserAccess(r, local)
		if !allowed {
			httpx.OpenAIError(w, http.StatusForbidden, "permission_error", "browser_origin_rejected", "Browser origin rejected")
			return
		}
		if llm && g.cfg.RequireAPIKey && !sameOrigin {
			if subtle.ConstantTimeCompare([]byte(requestKey(r.Header)), []byte(g.key)) != 1 {
				unauthorized(w, path)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// hostName strips a port and IPv6 brackets without resolving untrusted names.
func hostName(host string) string {
	if strings.Count(host, ":") > 1 {
		if addr, err := netip.ParseAddrPort(host); err == nil {
			return addr.Addr().String()
		}
		if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
			host = host[1 : len(host)-1]
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			return ip.String()
		}
		return ""
	}
	name, port, hasPort := strings.Cut(host, ":")
	if hasPort {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return ""
		}
	}
	return strings.ToLower(name)
}

// browserAccess distinguishes an exempt local browser from an ordinary SDK.
func browserAccess(r *http.Request, local bool) (sameOrigin, allowed bool) {
	origins := r.Header.Values("Origin")
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(origins) > 1 || len(sites) > 1 {
		return false, false
	}
	if len(origins) == 1 {
		validSite := len(sites) == 0 || sites[0] == "same-origin" || sites[0] == "none"
		ok := local && validSite && strings.EqualFold(origins[0], "http://"+r.Host)
		return ok, ok
	}
	site := strings.ToLower(r.Header.Get("Sec-Fetch-Site"))
	if site == "" || site == "none" {
		return false, true
	}
	ref, err := url.Parse(r.Referer())
	ok := site == "same-origin" && local && len(r.Header.Values("Referer")) == 1 &&
		err == nil && ref.User == nil && ref.Scheme == "http" && strings.EqualFold(ref.Host, r.Host)
	return ok, ok
}

// IsLLMPath reports whether path is a model route that needs the API key.
func IsLLMPath(path string) bool {
	return strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/chat/completions") ||
		strings.HasPrefix(path, "/responses") || strings.HasPrefix(path, "/models")
}
