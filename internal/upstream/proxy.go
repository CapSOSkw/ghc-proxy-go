package upstream

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
)

// ProxySetting is the upstream proxy choice that the dashboard edits.
type ProxySetting struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url"`
}

// Proxy picks the proxy for each outbound request and can change at runtime.
// The proxy URL is part of net/http's connection pool key, so new requests
// switch route at once while running streams finish on their connections.
type Proxy struct {
	mu      sync.Mutex // serializes Update
	setting atomic.Pointer[ProxySetting]
	active  atomic.Pointer[url.URL] // nil uses HTTPS_PROXY/NO_PROXY
}

// NewProxy starts from the validated config.
func NewProxy(cfg *config.Config) *Proxy {
	p := &Proxy{}
	p.apply(ProxySetting{Enabled: cfg.UpstreamProxyOn(), URL: cfg.UpstreamProxy})
	return p
}

// Setting returns the current choice.
func (p *Proxy) Setting() ProxySetting { return *p.setting.Load() }

// Update validates s, persists it with save and then applies it.
func (p *Proxy) Update(s ProxySetting, save func(ProxySetting) error) (ProxySetting, error) {
	s.URL = strings.TrimSpace(s.URL)
	if _, err := config.ParseProxyURL(s.URL); err != nil {
		return ProxySetting{}, &InvalidProxyError{err}
	}
	if s.Enabled && s.URL == "" {
		return ProxySetting{}, &InvalidProxyError{errors.New("enter a proxy URL before turning the proxy on")}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := save(s); err != nil {
		return ProxySetting{}, err
	}
	p.apply(s)
	return s, nil
}

func (p *Proxy) apply(s ProxySetting) {
	var active *url.URL
	if s.Enabled {
		active, _ = config.ParseProxyURL(s.URL) // Validated by Config.Validate or Update.
	}
	p.active.Store(active)
	p.setting.Store(&s)
}

// For implements http.Transport.Proxy.
func (p *Proxy) For(r *http.Request) (*url.URL, error) {
	if u := p.active.Load(); u != nil {
		return u, nil
	}
	return http.ProxyFromEnvironment(r)
}

// InvalidProxyError is a user-facing validation error.
type InvalidProxyError struct{ err error }

func (e *InvalidProxyError) Error() string { return e.err.Error() }
