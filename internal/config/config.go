// Package config resolves the config directory, loads optional settings from
// config.json and writes secret files with owner-only permissions.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// EnvConfigDir overrides the default config directory.
const EnvConfigDir = "GHC_PROXY_GO_CONFIG_DIR"

// EnvGitHubToken supplies a GitHub OAuth token without a file. The generic
// GITHUB_TOKEN variable is deliberately NOT read: it is often a PAT without
// Copilot access and would silently shadow the device-flow login.
const EnvGitHubToken = "GHC_PROXY_GO_GITHUB_TOKEN"

// MaxRecentRequests is both the default and the upper bound for request history.
const MaxRecentRequests = 30

// File names inside the config directory.
const (
	ConfigFileName      = "config.json"
	GitHubTokenFileName = "github_token.txt"
	APIKeyFileName      = "api-key.txt"
)

// Default network settings. 8314/8315 are used by other local tools,
// 8316 is the m365-proxy-rust default and 8317 is the CLIProxyAPI default.
const (
	DefaultHost = "127.0.0.1"
	DefaultPort = 8313
)

// Mappings rewrites requested model names that are not in the catalog.
// A model ID that exists in the catalog is never rewritten.
type Mappings struct {
	Exact  map[string]string `json:"exact"`
	Prefix map[string]string `json:"prefix"`
}

// Config is the runtime configuration. Zero values are never used directly;
// start from Default().
type Config struct {
	// Dir is the resolved config directory. Not read from config.json.
	Dir string `json:"-"`

	Host string `json:"host"`
	Port int    `json:"port"`

	// AccountType selects the Copilot API host: individual, business or enterprise.
	AccountType string `json:"account_type"`
	// CopilotAPIBase overrides the host derived from AccountType (no trailing slash).
	CopilotAPIBase string `json:"copilot_api_base_url"`
	// GitHubBaseURL is used for the OAuth device flow (tests point it at a fake server).
	GitHubBaseURL string `json:"github_base_url"`
	// GitHubAPIBaseURL is used for the Copilot token exchange.
	GitHubAPIBaseURL string `json:"github_api_base_url"`

	VSCodeVersion      string `json:"vscode_version"`
	CopilotChatVersion string `json:"copilot_chat_version"`
	APIVersion         string `json:"api_version"`

	// RequireAPIKey enables the local API key check for LLM routes.
	RequireAPIKey bool `json:"require_api_key"`
	// AllowedHosts are extra Host header values accepted by the DNS-rebinding guard.
	AllowedHosts []string `json:"allowed_hosts"`

	ModelMappings Mappings `json:"model_mappings"`

	// UpstreamProxy is an http, https, socks5 or socks5h URL for outbound
	// GitHub and Copilot traffic. The dashboard can change it at runtime.
	UpstreamProxy string `json:"upstream_proxy"`
	// UpstreamProxyEnabled turns UpstreamProxy on or off while keeping the
	// URL. When absent, a non-empty UpstreamProxy is on. When off, outbound
	// traffic uses HTTPS_PROXY/NO_PROXY from the environment.
	UpstreamProxyEnabled *bool `json:"upstream_proxy_enabled"`
	// UpstreamHTTP2 multiplexes all upstream streams over one connection.
	// HTTP/1.1 (the default) gives each stream its own connection, so packet
	// loss on one does not stall the others.
	UpstreamHTTP2 bool `json:"upstream_http2"`

	UpstreamReadTimeout     Duration `json:"upstream_read_timeout"`
	SSEKeepaliveInterval    Duration `json:"sse_keepalive_interval"`
	ResponsesPreHeaderGrace Duration `json:"responses_pre_header_grace"`

	// MaxBodyBytes limits inbound model request bodies.
	MaxBodyBytes int64 `json:"max_body_bytes"`
	// MediaOptimization controls automatic media reduction for Responses.
	MediaOptimization MediaSettings `json:"media_optimization"`
	// RecentRequests is the size of the in-memory recent request list.
	RecentRequests int `json:"recent_requests"`
}

// Duration is a time.Duration that reads JSON numbers as seconds or Go
// duration strings ("30s").
type Duration time.Duration

// D returns the value as time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// MarshalJSON writes the duration as a Go duration string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// maxDurationSeconds keeps durations far below the int64 overflow point.
const maxDurationSeconds = 100 * 365 * 24 * 3600

// UnmarshalJSON accepts seconds (number) or a Go duration string. JSON null
// keeps the current (default) value.
func (d *Duration) UnmarshalJSON(b []byte) error {
	if string(bytes.TrimSpace(b)) == "null" {
		return nil
	}
	var n float64
	if err := json.Unmarshal(b, &n); err == nil {
		if n < 0 || math.IsNaN(n) || n > maxDurationSeconds {
			return fmt.Errorf("duration %v out of range", n)
		}
		*d = Duration(time.Duration(n * float64(time.Second)))
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be seconds or a string: %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v < 0 || v > maxDurationSeconds*time.Second {
		return fmt.Errorf("duration %q out of range", s)
	}
	*d = Duration(v)
	return nil
}

// Default returns the built-in configuration.
func Default() *Config {
	return &Config{
		Host:                    DefaultHost,
		Port:                    DefaultPort,
		AccountType:             "individual",
		GitHubBaseURL:           "https://github.com",
		GitHubAPIBaseURL:        "https://api.github.com",
		VSCodeVersion:           "1.93.0",
		CopilotChatVersion:      "0.26.7",
		APIVersion:              "2025-04-01",
		RequireAPIKey:           true,
		ModelMappings:           DefaultMappings(),
		UpstreamReadTimeout:     Duration(1800 * time.Second),
		SSEKeepaliveInterval:    Duration(30 * time.Second),
		ResponsesPreHeaderGrace: Duration(500 * time.Millisecond),
		MaxBodyBytes:            256 << 20,
		MediaOptimization:       MediaSettings{Enabled: true, TargetMiB: 28, PreviewEdge: 1280, JPEGQuality: 82},
		RecentRequests:          MaxRecentRequests,
	}
}

// DefaultMappings matches the m365-proxy-rust defaults for Claude Code aliases.
func DefaultMappings() Mappings {
	return Mappings{
		Exact: map[string]string{
			"opus":              "claude-opus-5-5",
			"sonnet":            "claude-sonnet-5-5",
			"haiku":             "claude-haiku-4-5",
			"claude-opus-5.5":   "claude-opus-5-5",
			"claude-sonnet-5.5": "claude-sonnet-5-5",
		},
		Prefix: map[string]string{
			"claude-opus-5-5-":   "claude-opus-5-5",
			"claude-sonnet-5-5-": "claude-sonnet-5-5",
			"claude-haiku-4-5-":  "claude-haiku-4-5",
		},
	}
}

// ResolveDir returns the config directory: flag value, then
// GHC_PROXY_GO_CONFIG_DIR, then ~/.ghc-proxy-go on every platform.
func ResolveDir(flagDir string) (string, error) {
	if d := strings.TrimSpace(flagDir); d != "" {
		return filepath.Abs(d)
	}
	if d := strings.TrimSpace(os.Getenv(EnvConfigDir)); d != "" {
		return filepath.Abs(d)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot find home directory: %w", err)
	}
	return filepath.Join(home, ".ghc-proxy-go"), nil
}

// Load creates dir (0700) if needed and applies dir/config.json over the
// defaults. A missing config.json is not an error.
func Load(dir string) (*Config, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}
	cfg := Default()
	b, err := os.ReadFile(filepath.Join(dir, ConfigFileName))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("read %s: %w", ConfigFileName, err)
	default:
		if err := json.Unmarshal(b, cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", ConfigFileName, err)
		}
	}
	cfg.Dir = dir
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate checks and normalizes the configuration.
func (c *Config) Validate() error {
	c.AccountType = strings.ToLower(strings.TrimSpace(c.AccountType))
	switch c.AccountType {
	case "individual", "business", "enterprise":
	default:
		return fmt.Errorf("account_type must be individual, business or enterprise, got %q", c.AccountType)
	}
	if c.Port < 0 || c.Port > 65535 {
		return fmt.Errorf("port %d out of range", c.Port)
	}
	c.CopilotAPIBase = strings.TrimRight(strings.TrimSpace(c.CopilotAPIBase), "/")
	c.GitHubBaseURL = strings.TrimRight(strings.TrimSpace(c.GitHubBaseURL), "/")
	c.GitHubAPIBaseURL = strings.TrimRight(strings.TrimSpace(c.GitHubAPIBaseURL), "/")
	c.UpstreamProxy = strings.TrimSpace(c.UpstreamProxy)
	if _, err := ParseProxyURL(c.UpstreamProxy); err != nil {
		return err
	}
	if c.UpstreamProxyOn() && c.UpstreamProxy == "" {
		return errors.New("upstream_proxy_enabled needs an upstream_proxy URL")
	}
	if c.UpstreamReadTimeout <= 0 {
		return errors.New("upstream_read_timeout must be positive")
	}
	if c.SSEKeepaliveInterval < 0 || c.ResponsesPreHeaderGrace < 0 {
		return errors.New("sse_keepalive_interval and responses_pre_header_grace must not be negative")
	}
	if c.MaxBodyBytes <= 0 {
		return errors.New("max_body_bytes must be positive")
	}
	if err := c.MediaOptimization.Validate(); err != nil {
		return err
	}
	if c.RecentRequests <= 0 || c.RecentRequests > MaxRecentRequests {
		c.RecentRequests = MaxRecentRequests
	}
	if c.ModelMappings.Exact == nil {
		c.ModelMappings.Exact = map[string]string{}
	}
	if c.ModelMappings.Prefix == nil {
		c.ModelMappings.Prefix = map[string]string{}
	}
	return nil
}

// CopilotBaseURL returns the Copilot API base URL (no trailing slash).
func (c *Config) CopilotBaseURL() string {
	if c.CopilotAPIBase != "" {
		return c.CopilotAPIBase
	}
	switch c.AccountType {
	case "business":
		return "https://api.business.githubcopilot.com"
	case "enterprise":
		return "https://api.enterprise.githubcopilot.com"
	default:
		return "https://api.githubcopilot.com"
	}
}

// UpstreamProxyOn reports whether UpstreamProxy is in use at startup.
func (c *Config) UpstreamProxyOn() bool {
	if c.UpstreamProxyEnabled != nil {
		return *c.UpstreamProxyEnabled
	}
	return c.UpstreamProxy != ""
}

// ParseProxyURL checks an upstream proxy URL. It returns nil for "".
func ParseProxyURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		// Do not echo the value: it may contain proxy credentials.
		return nil, errors.New("upstream_proxy must be a URL such as http://127.0.0.1:10808")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
		return u, nil
	}
	return nil, errors.New("upstream_proxy scheme must be http, https, socks5 or socks5h")
}

// SaveUpstreamProxy writes the upstream proxy keys to config.json in dir and
// keeps the other keys. The file is owner-only because the URL may contain
// proxy credentials.
func SaveUpstreamProxy(dir string, enabled bool, proxyURL string) error {
	return updateConfig(dir, func(doc map[string]json.RawMessage) error {
		doc["upstream_proxy"], _ = json.Marshal(proxyURL)
		doc["upstream_proxy_enabled"], _ = json.Marshal(enabled)
		return nil
	})
}

// Serialize the full read-modify-write cycle across dashboard settings.
var configMu sync.Mutex

func updateConfig(dir string, edit func(map[string]json.RawMessage) error) error {
	configMu.Lock()
	defer configMu.Unlock()
	path := filepath.Join(dir, ConfigFileName)
	var doc map[string]json.RawMessage
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("read %s: %w", ConfigFileName, err)
	case len(bytes.TrimSpace(b)) > 0:
		if err := json.Unmarshal(b, &doc); err != nil {
			return fmt.Errorf("parse %s: %w", ConfigFileName, err)
		}
	}
	if doc == nil {
		doc = map[string]json.RawMessage{}
	}
	if err := edit(doc); err != nil {
		return err
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return WriteSecretFile(path, append(out, '\n'))
}

// Path returns a file path inside the config directory.
func (c *Config) Path(name string) string { return filepath.Join(c.Dir, name) }

// IsLoopbackHost reports whether the listen host only accepts local peers.
func (c *Config) IsLoopbackHost() bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(c.Host)), "[]")
	if h == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.Unmap().IsLoopback()
}
