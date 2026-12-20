// Package auth implements GitHub OAuth device flow login, GitHub token
// storage and the Copilot session token exchange (Block A).
package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/ghcli"
)

// DeviceFlowStatus is the public device flow state. It never contains
// device_code or any token.
type DeviceFlowStatus struct {
	// Status is one of idle, starting, pending, completing, success, error.
	Status          string     `json:"status"`
	UserCode        string     `json:"user_code,omitempty"`
	VerificationURI string     `json:"verification_uri,omitempty"`
	ExpiresIn       int        `json:"expires_in,omitempty"`
	Interval        int        `json:"interval,omitempty"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
	Error           string     `json:"error,omitempty"`
	Message         string     `json:"message,omitempty"`
}

// Status is the public login state for /api/providers/status and /health.
type Status struct {
	SignedIn bool `json:"signed_in"`
	// Source is "environment", "file" or "" when signed out.
	Source string `json:"source,omitempty"`
	// Signed out or a token endpoint 401/403/404 without a rate-limit
	// wait sets NeedsSignIn until a successful token exchange.
	NeedsSignIn    bool             `json:"needs_sign_in"`
	TokenExpiresAt *time.Time       `json:"token_expires_at,omitempty"`
	LastRefreshAt  *time.Time       `json:"last_refresh_at,omitempty"`
	LastError      string           `json:"last_error,omitempty"`
	LastErrorAt    *time.Time       `json:"last_error_at,omitempty"`
	AccountType    string           `json:"account_type"`
	DeviceFlow     DeviceFlowStatus `json:"device_flow"`
}

// Manager owns the GitHub token and the cached Copilot token.
type Manager struct {
	cfg     *config.Config
	client  *http.Client
	command func(context.Context, string, ...string) *exec.Cmd

	mu                 sync.Mutex
	status             Status
	credential         credential
	wake               chan struct{}
	loginCtx           context.Context
	endLogin           context.CancelFunc
	refreshAt, retryAt time.Time
	backoff            time.Duration
	epoch              uint64 // invalidates outstanding exchanges even on re-login with the same token
	cache              core.CopilotToken
	cacheKey           fingerprint
	flight             *refresh
	flowID             uint64
	cancelFlow         context.CancelFunc
	onIn, onOut        []func()
}

var _ core.TokenSource = (*Manager)(nil)

// NewManager loads the GitHub token (GHC_PROXY_GO_GITHUB_TOKEN, then
// <config>/github_token.txt). client is used for all GitHub calls.
func NewManager(cfg *config.Config, client *http.Client, log *slog.Logger) *Manager {
	if client == nil {
		client = http.DefaultClient
	}
	// Never replay a device code or a token to a redirect target.
	hc := *client
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	m := &Manager{cfg: cfg, client: &hc, command: exec.CommandContext, wake: make(chan struct{}, 1)}
	m.loginCtx, m.endLogin = context.WithCancel(context.Background())
	m.status.DeviceFlow.Status = "idle"
	m.credential.Access = strings.TrimSpace(os.Getenv(config.EnvGitHubToken))
	m.status.Source = "environment"
	if m.credential.Access == "" {
		var err error
		m.credential, err = readCredential(cfg.Path(config.GitHubTokenFileName))
		m.status.Source = "file"
		if err != nil {
			m.status.Source = ""
			m.setError("cannot read github_token.txt", false)
			return m
		}
	}
	if m.credential.Access == "" {
		m.status.Source = ""
		m.setError("signed_out", true)
	} else {
		m.status.SignedIn = true
	}
	return m
}

func (m *Manager) setError(message string, needsSignIn bool) {
	now := time.Now()
	m.status.LastError, m.status.LastErrorAt = message, &now
	if needsSignIn {
		m.status.NeedsSignIn, m.status.SignedIn = true, false
	}
}

// Status returns the public login state.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.status
	s.AccountType = m.cfg.AccountType
	return s
}

// LoginContext ends on explicit login or logout, never on routine renewal.
func (m *Manager) LoginContext() context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loginCtx
}

func (m *Manager) changeLoginLocked() {
	m.epoch++
	m.endLogin()
	m.loginCtx, m.endLogin = context.WithCancel(context.Background())
}

// Logout deletes github_token.txt and invalidates pending logins and refreshes.
func (m *Manager) Logout() error {
	m.mu.Lock()
	m.cancelLocked()
	m.changeLoginLocked()
	m.credential = credential{}
	m.notifyLocked()
	m.cache = core.CopilotToken{Generation: m.cache.Generation}
	m.cacheKey = fingerprint{}
	m.flight = nil
	m.status = Status{DeviceFlow: DeviceFlowStatus{Status: "idle"}}
	m.setError("signed_out", true)
	err := config.RemoveSecretFile(m.cfg.Path(config.GitHubTokenFileName))
	hooks := m.onOut
	m.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
	return err
}

// ImportFromGH runs gh auth token for github.com and validates before saving.
func (m *Manager) ImportFromGH(ctx context.Context) error {
	key := m.snapshot()
	token, err := m.ghToken(ctx, "")
	if err != nil {
		return err
	}
	// Only a verified account can be selected for unattended re-import.
	account := m.ghAccount(ctx, key.githubAPI, token)
	return m.login(ctx, key, credential{Access: token, Account: account}, 0)
}

func (m *Manager) ghToken(ctx context.Context, login string) (string, error) {
	run, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{"auth", "token", "--hostname", "github.com"}
	if login != "" {
		args = append(args, "--user", login)
	}
	cmd := m.command(run, ghcli.Path(), args...)
	// gh itself honors these variables. Import only its saved login.
	cmd.Env = append(cmd.Environ(), "GITHUB_TOKEN=", "GH_TOKEN=")
	b, err := cmd.Output()
	if run.Err() != nil {
		return "", run.Err()
	}
	token := strings.TrimSpace(string(b))
	if err != nil || !validToken(token) {
		return "", errors.New("gh auth token failed")
	}
	return token, nil
}

// SubmitToken validates token with a Copilot token exchange and stores it.
// On failure nothing is stored and the previous state is kept.
func (m *Manager) SubmitToken(ctx context.Context, token string) error {
	return m.login(ctx, m.snapshot(), credential{Access: strings.TrimSpace(token)}, 0)
}

func (m *Manager) login(ctx context.Context, key fingerprint, token credential, flow uint64) error {
	session, _, err := m.exchange(ctx, key.githubAPI, token.Access)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if key != m.key() || (flow != 0 && flow != m.flowID) {
		return errChanged
	}
	if err := token.save(m.cfg.Path(config.GitHubTokenFileName)); err != nil {
		return err
	}
	if flow == 0 {
		m.cancelLocked()
	} else {
		m.finishLocked("success", "")
	}
	m.changeLoginLocked()
	m.credential, m.status.Source = token, "file"
	m.flight = nil
	m.store(session, m.key())
	for _, fn := range m.onIn {
		go fn()
	}
	return nil
}

// OnSignedIn registers fn to run in a new goroutine after every successful login.
func (m *Manager) OnSignedIn(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onIn = append(m.onIn, fn)
}

// OnSignedOut registers fn to run after Logout.
func (m *Manager) OnSignedOut(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onOut = append(m.onOut, fn)
}
