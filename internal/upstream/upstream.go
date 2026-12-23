// Package upstream sends requests to the Copilot API.
package upstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

// Rejection describes the last upstream 401/403 seen on a model request.
type Rejection struct {
	At     time.Time `json:"at"`
	Path   string    `json:"path"`
	Status int       `json:"status"`
	// Kind is insufficient_scope, sso_required, rate_limited, invalid_token or unclassified.
	Kind string `json:"kind"`
	// Recovered means the resend did not return another 401 or 403.
	Recovered bool `json:"recovered"`
}

// Client implements core.Upstream.
type Client struct {
	cfg            *config.Config
	tokens         core.TokenSource
	http           *http.Client
	maxConnRetries int // V1 leaves connection retries disabled.

	mu   sync.Mutex
	last *Rejection
}

var _ core.Upstream = (*Client)(nil)

// New returns a Copilot API client.
func New(cfg *config.Config, tokens core.TokenSource, client *http.Client, log *slog.Logger) *Client {
	return &Client{cfg: cfg, tokens: tokens, http: client}
}

// LoginContext identifies the account lifetime, including routine renewals.
func (c *Client) LoginContext() context.Context {
	if source, ok := c.tokens.(interface{ LoginContext() context.Context }); ok {
		return source.LoginContext()
	}
	return context.Background()
}

// A Responses stream can report expiry inside an HTTP 200. Bind recovery to
// the exact token used on this attempt, including during concurrent renewals.
type responseBody struct {
	io.ReadCloser
	tokens core.TokenSource
	used   core.CopilotToken
}

func (b *responseBody) RefreshExpiredSession(ctx context.Context) error {
	if core.LoginFrom(ctx).Err() != nil {
		return core.ErrLoginChanged
	}
	_, err := b.tokens.RefreshAfterRejection(ctx, b.used)
	return err
}

// Do implements core.Upstream.
func (c *Client) Do(ctx context.Context, req core.UpstreamRequest) (*http.Response, error) {
	login := core.LoginFrom(ctx)
	if login.Err() != nil {
		return nil, core.ErrLoginChanged
	}
	token, err := c.tokens.Token(ctx)
	// An exchange may report a generic configuration error on a switch.
	// Check the original login before interpreting either exchange result.
	if login.Err() != nil {
		return nil, core.ErrLoginChanged
	}
	if err != nil {
		return nil, err
	}
	first, err := c.send(ctx, req, token)
	if err == nil && req.Path == "/v1/responses" && first.StatusCode/100 == 2 {
		first.Body = &responseBody{first.Body, c.tokens, token}
	}
	if err != nil || (first.StatusCode != 401 && first.StatusCode != 403) {
		return first, err
	}

	rejection := c.recordRejection(req.Path, first)
	switch rejection.Kind {
	case "insufficient_scope", "sso_required", "rate_limited":
		return first, nil
	}
	// Keep the original body unread and available until the resend succeeds.
	if login.Err() != nil {
		first.Body.Close()
		return nil, core.ErrLoginChanged
	}
	next, err := c.tokens.RefreshAfterRejection(ctx, token)
	if login.Err() != nil {
		first.Body.Close()
		return nil, core.ErrLoginChanged
	}
	if err != nil || next.Value == "" || next.Value == token.Value {
		return first, nil
	}
	second, err := c.send(ctx, req, next)
	if errors.Is(err, core.ErrLoginChanged) {
		first.Body.Close()
		return nil, err
	}
	if err != nil {
		return first, nil
	}
	first.Body.Close()
	if second.StatusCode == 401 || second.StatusCode == 403 {
		c.recordRejection(req.Path, second)
	} else {
		c.mu.Lock()
		rejection.Recovered = true
		c.mu.Unlock()
	}
	return second, nil
}

func (c *Client) recordRejection(path string, resp *http.Response) *Rejection {
	now := time.Now()
	path, _, _ = strings.Cut(path, "?")
	r := &Rejection{At: now, Path: path, Status: resp.StatusCode, Kind: classify(resp, now)}
	c.mu.Lock()
	c.last = r
	c.mu.Unlock()
	return r
}

// LastRejection returns the most recent 401/403 record, or nil.
func (c *Client) LastRejection() *Rejection {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == nil {
		return nil
	}
	r := *c.last
	return &r
}

func (c *Client) send(ctx context.Context, req core.UpstreamRequest, token core.CopilotToken) (*http.Response, error) {
	client := c.http
	switch req.Path {
	case "/v1/images/generations", "/v1/images/edits", "/v1/systemone", "/v1/decisions":
		// Check after each token acquisition, including a 401/403 retry.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Even same-origin 307/308 redirects can replay a body to another endpoint.
		isolated := *client
		isolated.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &isolated
	}
	for attempt := 0; ; attempt++ {
		// Token acquisition, renewal and connection backoff can all span a
		// login switch. An asynchronous cancellation watcher can lag it.
		if core.LoginFrom(ctx).Err() != nil {
			return nil, core.ErrLoginChanged
		}
		r, err := http.NewRequestWithContext(ctx, req.Method, c.cfg.CopilotBaseURL()+req.Path, bytes.NewReader(req.Body))
		if err != nil {
			return nil, err
		}
		// Add canonicalizes even mixed-case keys supplied in a map literal.
		for key, values := range req.Header {
			for _, v := range values {
				r.Header.Add(key, v)
			}
		}
		h := r.Header
		httpx.StripClientCredentials(h)
		h.Del("Accept-Encoding")
		h.Set("Authorization", "Bearer "+token.Value)
		h.Set("Content-Type", "application/json")
		h.Set("Copilot-Integration-Id", "vscode-chat")
		h.Set("Editor-Version", "vscode/"+c.cfg.VSCodeVersion)
		h.Set("Editor-Plugin-Version", "copilot-chat/"+c.cfg.CopilotChatVersion)
		h.Set("User-Agent", "GitHubCopilotChat/"+c.cfg.CopilotChatVersion)
		h.Set("OpenAI-Intent", "conversation-panel")
		h.Set("X-GitHub-Api-Version", c.cfg.APIVersion)
		h.Set("X-Request-Id", requestID())
		h.Set("X-VSCode-User-Agent-Library-Version", "electron-fetch")

		if attempt >= c.maxConnRetries {
			return client.Do(r)
		}
		body := &trackedBody{ReadCloser: r.Body}
		if r.Body != http.NoBody {
			r.Body = body
		}
		resp, err := client.Do(r)
		var op *net.OpError
		if err == nil || body.started.Load() || !errors.As(err, &op) || op.Op != "dial" {
			return resp, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second << min(attempt, 3)):
		}
	}
}

type trackedBody struct {
	io.ReadCloser
	started atomic.Bool
}

func (b *trackedBody) Read(p []byte) (int, error) {
	b.started.Store(true)
	return b.ReadCloser.Read(p)
}

func requestID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

var bearerError = regexp.MustCompile(`(?i)(?:^|,\s*)Bearer\s+(?:[^,]*,\s*)*?error\s*=\s*"?([a-z_]+)"?\s*(?:,|$)`)

func classify(resp *http.Response, now time.Time) string {
	h := resp.Header
	kind := "unclassified"
	for _, v := range h.Values("WWW-Authenticate") {
		if match := bearerError.FindStringSubmatch(strings.TrimSpace(v)); match != nil {
			switch strings.ToLower(match[1]) {
			case "insufficient_scope":
				return "insufficient_scope"
			case "invalid_token":
				kind = "invalid_token"
			}
		}
	}
	for _, v := range h.Values("X-GitHub-SSO") {
		mode, _, _ := strings.Cut(v, ";")
		if strings.EqualFold(strings.TrimSpace(mode), "required") {
			return "sso_required"
		}
	}
	if resp.StatusCode == 403 {
		wait := httpx.RetryAfterSeconds(h.Get("Retry-After"), now)
		if wait == 0 && strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0" {
			reset, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64)
			if err == nil && reset > now.Unix() {
				wait = int(reset - now.Unix())
			}
		}
		if wait > 0 {
			h.Set("Retry-After", strconv.Itoa(wait))
			return "rate_limited"
		}
	}
	return kind
}
