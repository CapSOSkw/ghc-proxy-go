package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

var errChanged = errors.New("login or configuration changed")

type fingerprint struct {
	oauth, source, githubAPI, copilotAPI, account string
	epoch                                         uint64
}

func (m *Manager) key() fingerprint {
	return fingerprint{m.cfg.GitHubBaseURL, m.status.Source, m.cfg.GitHubAPIBaseURL,
		m.cfg.CopilotBaseURL(), m.cfg.AccountType, m.epoch}
}

func (m *Manager) snapshot() fingerprint {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.key()
}

type refresh struct {
	key       fingerprint
	done      chan struct{}
	token     core.CopilotToken
	err       error
	abandoned bool
}

// Token implements core.TokenSource.
func (m *Manager) Token(ctx context.Context) (core.CopilotToken, error) {
	return m.session(ctx, nil)
}

// RefreshAfterRejection implements core.TokenSource.
func (m *Manager) RefreshAfterRejection(ctx context.Context, rejected core.CopilotToken) (core.CopilotToken, error) {
	token, err := m.session(ctx, &rejected)
	if err == nil && token.Value == rejected.Value {
		return core.CopilotToken{}, errors.New("Copilot returned the rejected token")
	}
	return token, err
}

func (m *Manager) session(ctx context.Context, rejected *core.CopilotToken) (core.CopilotToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := m.key()
	if m.credential.Access == "" {
		return core.CopilotToken{}, core.ErrNotSignedIn
	}
	for {
		if err := ctx.Err(); err != nil {
			return core.CopilotToken{}, err
		}
		if key == m.cacheKey {
			t := m.cache
			now := time.Now()
			if rejected == nil && !m.status.NeedsSignIn && now.Before(t.ExpiresAt) && (now.Before(m.refreshAt) || now.Before(m.retryAt)) {
				return t, nil
			}
			if rejected != nil && t.Generation > rejected.Generation && t.Value != rejected.Value && now.Before(t.ExpiresAt) {
				return t, nil
			}
		}
		if rejected != nil && rejected.Value == m.cache.Value {
			// A failed refresh must never resurrect a rejected token.
			m.cacheKey = fingerprint{}
			m.refreshAt = time.Time{}
		}
		f := m.flight
		if f == nil || f.key != key {
			break
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			m.mu.Lock()
			return core.CopilotToken{}, ctx.Err()
		case <-f.done:
			m.mu.Lock()
			if key != m.key() {
				return core.CopilotToken{}, errChanged
			}
			// A disconnected leader must not cancel the other clients.
			if f.abandoned {
				continue
			}
			return f.token, f.err
		}
	}

	f := &refresh{key: key, done: make(chan struct{})}
	m.flight = f
	cred := m.credential
	m.mu.Unlock()
	token, needsSignIn, err := m.exchangeSession(ctx, key, cred)
	m.mu.Lock()
	defer close(f.done)
	if m.flight != f {
		f.err = errChanged
		return f.token, f.err
	}
	m.flight = nil
	switch {
	case key != m.key():
		f.err = errChanged
	case ctx.Err() != nil:
		f.abandoned = true
		f.err = ctx.Err()
	case err != nil:
		m.setError(err.Error(), needsSignIn)
		m.retryLocked(err)
		f.err = err
		if needsSignIn {
			f.err = errors.Join(core.ErrNotSignedIn, err)
		}
		if !m.status.NeedsSignIn && rejected == nil && key == m.cacheKey && time.Now().Before(m.cache.ExpiresAt) {
			// A temporary outage during early renewal should not interrupt
			// requests that can still use the old session.
			f.token, f.err = m.cache, nil
		}
	case (rejected != nil && rejected.Value == token.Value) ||
		(m.cacheKey == (fingerprint{}) && m.cache.Value == token.Value):
		// The background renewal may have started before a model request
		// rejected the old session. A waiter can invalidate it mid-flight.
		f.err = errors.New("Copilot returned the rejected token")
		m.setError(f.err.Error(), false)
		m.retryLocked(f.err)
	default:
		m.store(token, key)
		f.token = m.cache
	}
	return f.token, f.err
}

func (m *Manager) store(token core.CopilotToken, key fingerprint) {
	token.Generation = m.cache.Generation + 1
	now, expiry := time.Now(), token.ExpiresAt
	m.refreshAt = expiry.Add(-min(time.Minute, expiry.Sub(now)/2))
	// A server may keep returning the original token and absolute deadline.
	// Avoid successively halving the remaining delay down to nanoseconds.
	if token.Value == m.cache.Value && !expiry.After(m.cache.ExpiresAt) && expiry.Sub(now) < 2*time.Second {
		m.refreshAt = expiry
	}
	m.cache, m.cacheKey = token, key
	if at := m.credential.RenewAt; at > 0 && time.UnixMilli(at).Before(m.refreshAt) {
		m.refreshAt = time.UnixMilli(at)
	}
	m.backoff, m.retryAt = 0, time.Time{}
	m.notifyLocked()
	m.status.LastRefreshAt, m.status.TokenExpiresAt = &now, &expiry
	m.status.LastError, m.status.LastErrorAt = "", nil
	m.status.SignedIn, m.status.NeedsSignIn = true, false
}

func validToken(s string) bool {
	for i := range len(s) {
		if s[i] < '!' || s[i] > '~' {
			return false
		}
	}
	return s != ""
}

// Decode only complete, bounded JSON. Never propagate raw bodies or transport
// errors, which may contain credentials or a redirect URL.
func readJSON(r io.Reader, v any) error {
	const limit = 1 << 20
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || len(b) > limit || json.Unmarshal(b, v) != nil {
		return errors.New("invalid JSON response from GitHub")
	}
	return nil
}

func seconds(n int) time.Duration {
	if n <= 0 || int64(n) > int64((1<<63-1)/time.Second) {
		return 0
	}
	return time.Duration(n) * time.Second
}

type exchangeError struct {
	code       int
	retryAfter time.Duration
}

func (e *exchangeError) Error() string {
	return fmt.Sprintf("Copilot token request returned HTTP %d", e.code)
}

func rateLimitDelay(h http.Header, now time.Time) time.Duration {
	if wait := httpx.RetryAfterSeconds(h.Get("Retry-After"), now); wait > 0 {
		return seconds(wait)
	}
	// GitHub reports the reset time even when quota remains.
	if strings.TrimSpace(h.Get("X-RateLimit-Remaining")) != "0" {
		return 0
	}
	reset, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64)
	if err != nil || reset <= now.Unix() {
		return 0
	}
	return time.Unix(reset, 0).Sub(now)
}

func (m *Manager) exchange(ctx context.Context, base, github string) (core.CopilotToken, bool, error) {
	var zero core.CopilotToken
	if !validToken(github) {
		return zero, false, errors.New("invalid GitHub token")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/copilot_internal/v2/token", nil)
	if err != nil {
		return zero, false, errors.New("invalid GitHub API URL")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "token "+github)
	req.Header.Set("Editor-Version", "vscode/"+m.cfg.VSCodeVersion)
	req.Header.Set("Editor-Plugin-Version", "copilot-chat/"+m.cfg.CopilotChatVersion)
	req.Header.Set("User-Agent", "GitHubCopilotChat/"+m.cfg.CopilotChatVersion)
	req.Header.Set("X-GitHub-Api-Version", m.cfg.APIVersion)
	req.Header.Set("X-VSCode-User-Agent-Library-Version", "electron-fetch")
	resp, err := m.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return zero, false, ctx.Err()
		}
		return zero, false, errors.New("Copilot token request failed")
	}
	defer resp.Body.Close()
	if code := resp.StatusCode; code < 200 || code >= 300 {
		invalid := code == 401 || code == 403 || code == 404
		wait := rateLimitDelay(resp.Header, time.Now())
		return zero, invalid && wait == 0, &exchangeError{code, wait}
	}
	var data struct {
		Token   string
		Refresh json.RawMessage `json:"refresh_in"`
		Expires json.RawMessage `json:"expires_at"`
	}
	if err := readJSON(resp.Body, &data); err != nil {
		return zero, false, err
	}
	if !validToken(data.Token) {
		return zero, false, errors.New("invalid Copilot token")
	}
	var n int
	if json.Unmarshal(data.Refresh, &n) != nil || seconds(n) == 0 {
		n = 1800
	}
	// Use wall-clock expiry even if the monotonic clock pauses during sleep.
	now := time.Now().Round(0)
	expiry := now.Add(seconds(n))
	// Some responses specify both a refresh interval and an earlier hard
	// expiry (Unix seconds). Never serve a token beyond either limit.
	var unix int64
	if json.Unmarshal(data.Expires, &unix) == nil && unix > 0 && unix <= expiry.Unix() {
		expiry = time.Unix(unix, 0)
		if !expiry.After(now) {
			return zero, false, errors.New("GitHub returned an expired Copilot token")
		}
	}
	return core.CopilotToken{Value: data.Token, ExpiresAt: expiry}, false, nil
}
