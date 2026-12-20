package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

// Keep plain credentials compatible with existing installations. When GitHub
// supplies renewable credentials, store the pair in a single atomic write.
type credential struct {
	Access        string         `json:"access_token"`
	Refresh       string         `json:"refresh_token,omitempty"`
	RenewAt       int64          `json:"renew_at,omitempty"`
	RefreshExpiry int64          `json:"refresh_expiry,omitempty"`
	Account       *githubAccount `json:"gh_account,omitempty"`
}

func readCredential(path string) (credential, error) {
	raw, err := config.ReadSecretFile(path)
	if err != nil || !strings.HasPrefix(raw, "{") {
		return credential{Access: raw}, err
	}
	var c credential
	if json.Unmarshal([]byte(raw), &c) != nil || !validToken(c.Access) ||
		(c.Refresh != "" && (!validToken(c.Refresh) || c.Account != nil)) ||
		(c.Account != nil && !c.Account.valid()) {
		return credential{}, errors.New("invalid GitHub credential")
	}
	return c, nil
}

func (c credential) save(path string) error {
	if c.Refresh == "" && c.Account == nil {
		return config.WriteSecretFile(path, []byte(c.Access))
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return config.WriteSecretFile(path, b)
}

type oauthReply struct {
	Token          string `json:"access_token"`
	Expires        int    `json:"expires_in"`
	Refresh        string `json:"refresh_token"`
	RefreshExpires int    `json:"refresh_token_expires_in"`
	Error          string `json:"error"`
	Description    string `json:"error_description"`
}

func (r oauthReply) credential() (credential, error) {
	if !validToken(r.Token) || (r.Refresh != "" && !validToken(r.Refresh)) {
		return credential{}, errors.New("invalid GitHub OAuth response")
	}
	c := credential{Access: r.Token, Refresh: r.Refresh}
	now := time.Now()
	if ttl := seconds(r.Expires); c.Refresh != "" && ttl > 0 {
		c.RenewAt = now.Add(ttl - min(time.Minute, ttl/2)).UnixMilli()
	}
	if ttl := seconds(r.RefreshExpires); ttl > 0 {
		c.RefreshExpiry = now.Add(ttl).UnixMilli()
	}
	return c, nil
}

type githubAccount struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

func (a githubAccount) valid() bool {
	return a.ID > 0 && validToken(a.Login) && !strings.HasPrefix(a.Login, "-")
}

func (m *Manager) ghAccount(ctx context.Context, base, token string) *githubAccount {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/user", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := m.client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var a githubAccount
	if resp.StatusCode != http.StatusOK || readJSON(resp.Body, &a) != nil || !a.valid() {
		return nil
	}
	return &a
}

// exchangeSession runs only in the single-flight leader. Automatic rotation
// preserves the login epoch. Explicit login and logout always invalidate it.
func (m *Manager) exchangeSession(ctx context.Context, key fingerprint, c credential) (core.CopilotToken, bool, error) {
	if c.RenewAt == 0 || time.Now().UnixMilli() < c.RenewAt || c.Refresh == "" {
		token, signIn, err := m.exchange(ctx, key.githubAPI, c.Access)
		var status *exchangeError
		if !signIn || !errors.As(err, &status) || status.code != http.StatusUnauthorized {
			return token, signIn, err
		}
		if c.Account != nil {
			// Never fall back to the active gh account. A matching username
			// alone is insufficient if the original account was renamed.
			next, e := m.ghToken(ctx, c.Account.Login)
			if e != nil || next == c.Access {
				return token, signIn, err
			}
			account := m.ghAccount(ctx, key.githubAPI, next)
			if account == nil || account.ID != c.Account.ID {
				return token, signIn, err
			}
			token, signIn, err = m.exchange(ctx, key.githubAPI, next)
			if err == nil {
				err = m.persistRotation(key, credential{Access: next, Account: account})
			}
			return token, signIn, err
		}
		if c.Refresh == "" {
			return token, signIn, err
		}
	}

	var zero core.CopilotToken
	if c.RefreshExpiry > 0 && time.Now().UnixMilli() >= c.RefreshExpiry {
		return zero, true, errors.New("GitHub refresh token expired. Sign in again")
	}
	var reply oauthReply
	form := url.Values{"client_id": {clientID}, "grant_type": {"refresh_token"}, "refresh_token": {c.Refresh}}
	// A disconnected model client must not discard a one-use refresh token.
	// post has a separate 30s timeout and refuses redirects.
	if err := m.post(context.WithoutCancel(ctx), "/login/oauth/access_token", form, &reply); err != nil {
		return zero, false, err
	}
	if reply.Error != "" {
		permanent := reply.Error == "bad_refresh_token" || reply.Error == "invalid_grant" || reply.Error == "expired_token"
		return zero, permanent, errors.New("GitHub OAuth refresh failed")
	}
	next, err := reply.credential()
	if err != nil || next.Refresh == "" {
		return zero, false, errors.New("invalid GitHub OAuth refresh response")
	}
	// GitHub invalidates both previous tokens at rotation, even if the
	// following Copilot request fails. Commit the new pair before that call.
	if err := m.persistRotation(key, next); err != nil {
		return zero, false, err
	}
	return m.exchange(ctx, key.githubAPI, next.Access)
}

func (m *Manager) persistRotation(key fingerprint, next credential) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if key != m.key() {
		return errChanged
	}
	m.credential = next
	if err := next.save(m.cfg.Path(config.GitHubTokenFileName)); err != nil {
		return errors.New("could not save renewed GitHub credential")
	}
	return nil
}
