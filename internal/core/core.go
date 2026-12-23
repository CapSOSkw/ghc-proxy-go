// Package core holds the contracts shared by all blocks. Blocks implement
// these interfaces in their own packages and depend only on core, never on
// each other's concrete types (server wiring is the only exception).
//
// Changing anything in this package changes the contract for every block:
// do it in a dedicated PR reviewed by the PM.
package core

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
)

// ErrNotSignedIn means no GitHub OAuth token is available.
var ErrNotSignedIn = errors.New("not signed in to GitHub Copilot")

// ErrLoginChanged prevents replay of a pending turn under a later login.
var ErrLoginChanged = errors.New("GitHub login changed. Retry this turn in the same conversation")

type loginKey struct{}

// BindLogin snapshots the login before reading a turn. Carry its lifetime
// separately from request cancellation: visible streams may finish on the
// original connection, but every new send must still check the snapshot.
func (d Deps) BindLogin(ctx context.Context) context.Context {
	type source interface{ LoginContext() context.Context }
	s, ok := d.Tokens.(source)
	if !ok {
		s, ok = d.Upstream.(source)
	}
	if ok {
		if login := s.LoginContext(); login != nil && login.Done() != nil {
			return context.WithValue(ctx, loginKey{}, login)
		}
	}
	return ctx
}

// LoginFrom returns a non-cancelable lifetime for unscoped requests.
func LoginFrom(ctx context.Context) context.Context {
	if login, ok := ctx.Value(loginKey{}).(context.Context); ok {
		return login
	}
	return context.Background()
}

// CopilotToken is a short-lived Copilot session token.
type CopilotToken struct {
	// Value is the bearer token. Never log it or return it to a client.
	Value string
	// ExpiresAt is the upstream expiry time.
	ExpiresAt time.Time
	// Generation increases every time a new token is stored.
	Generation uint64
}

// TokenSource supplies Copilot session tokens.
type TokenSource interface {
	// Token returns a valid token. It refreshes (single-flight) when the
	// cached token expires within 60 seconds. It returns ErrNotSignedIn
	// (possibly wrapped) when there is no GitHub token.
	Token(ctx context.Context) (CopilotToken, error)
	// RefreshAfterRejection is called after upstream rejected `rejected`
	// with an unclassified 401/403. If another caller already stored a
	// newer, different, unexpired token it returns that one; otherwise it
	// forces one refresh. It returns an error when no different token can
	// be obtained.
	RefreshAfterRejection(ctx context.Context, rejected CopilotToken) (CopilotToken, error)
}

// UpstreamRequest is one request to the Copilot API.
type UpstreamRequest struct {
	Method string
	// Path is appended to the Copilot base URL exactly as given:
	// "/models", "/chat/completions", "/embeddings" have no /v1 prefix;
	// "/v1/responses" and "/v1/messages" do.
	Path string
	Body []byte
	// Header holds request-specific headers such as X-Initiator,
	// Copilot-Vision-Request, anthropic-version and anthropic-beta. The
	// upstream client adds the standard Copilot headers and Authorization.
	Header http.Header
}

// Upstream sends requests to the Copilot API.
type Upstream interface {
	// Do sends req with a fresh X-Request-Id and the Copilot headers. On an
	// unclassified 401/403 response header it refreshes the token at most
	// once and resends once (see docs/PLAN-v1.md, contract U1). The caller
	// owns resp.Body. The request is cancelled when ctx is cancelled.
	Do(ctx context.Context, req UpstreamRequest) (*http.Response, error)
}

// Model is one entry of the upstream /models catalog.
type Model struct {
	ID     string
	Name   string
	Vendor string
	// SupportedEndpoints is the upstream supported_endpoints list as given.
	SupportedEndpoints []string
	// ReasoningEfforts is capabilities.supports.reasoning_effort (may be empty).
	ReasoningEfforts []string
	// Limits from capabilities.limits (0 when absent).
	MaxContextWindowTokens int
	MaxPromptTokens        int
	MaxOutputTokens        int
	// Raw is the original upstream object with "provider":"copilot" added.
	Raw json.RawMessage
}

// Supports reports whether the model declares endpoint. The comparison
// ignores a leading "/v1" on both sides, so "/responses" matches
// "/v1/responses". An empty SupportedEndpoints list supports nothing.
func (m Model) Supports(endpoint string) bool {
	want := trimV1(endpoint)
	for _, e := range m.SupportedEndpoints {
		if trimV1(e) == want {
			return true
		}
	}
	return false
}

func trimV1(p string) string {
	p = strings.ToLower(strings.TrimSpace(p))
	p = strings.TrimSuffix(p, "/")
	return strings.TrimPrefix(p, "/v1")
}

// Catalog is the in-memory model catalog.
type Catalog interface {
	// List returns a snapshot of all models in upstream order.
	List() []Model
	// Get finds a model by exact ID.
	Get(id string) (Model, bool)
	// Resolve applies model mappings: an ID present in the catalog is
	// returned unchanged; otherwise exact mapping, then longest prefix
	// mapping, then the input.
	Resolve(requested string) string
	// Refresh fetches /models from upstream and replaces the catalog. On
	// failure the catalog keeps its previous content and the error is
	// returned.
	Refresh(ctx context.Context) error
	// EnsureLoaded waits for an in-flight load, or loads when the catalog is
	// empty (at most once per retry interval after a failure). It reports
	// whether the catalog has models.
	EnsureLoaded(ctx context.Context) bool
	// Clear empties the catalog (used on logout).
	Clear()
}

// APIKeyProvider returns the local API key, creating it if needed.
type APIKeyProvider interface {
	APIKey() (string, error)
}

// Deps are passed to every route registration function.
type Deps struct {
	Media    *config.MediaStore
	Config   *config.Config
	Logger   *slog.Logger
	Tokens   TokenSource
	Upstream Upstream
	Catalog  Catalog
	APIKeys  APIKeyProvider
}
