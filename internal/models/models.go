// Package models keeps the Copilot model catalog and serves the /v1/models routes.
package models

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

// Catalog implements core.Catalog.
type Catalog struct {
	cfg *config.Config
	up  core.Upstream

	mu        sync.RWMutex
	models    []core.Model
	login     context.Context // one login owns the cache, in-flight call and retry state
	active    *refreshCall
	lazyTried bool
	last      time.Time
	err       error
}

type refreshCall struct {
	done       chan struct{}
	lazy       bool
	replacedBy *refreshCall // set under mu, even if the replacement finishes first
	abandoned  bool         // leader disconnected before the fetch completed
	err        error        // published by closing done
}

var _ core.Catalog = (*Catalog)(nil)

// NewCatalog returns an empty catalog that fetches from up.
func NewCatalog(cfg *config.Config, up core.Upstream, log *slog.Logger) *Catalog {
	return &Catalog{cfg: cfg, up: up, login: context.Background()}
}

func clone(m core.Model) core.Model {
	m.Raw = bytes.Clone(m.Raw)
	m.SupportedEndpoints = slices.Clone(m.SupportedEndpoints)
	m.ReasoningEfforts = slices.Clone(m.ReasoningEfforts)
	return m
}

func (c *Catalog) List() []core.Model {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.login.Err() != nil {
		return nil
	}
	out := make([]core.Model, len(c.models))
	for i, m := range c.models {
		out[i] = clone(m)
	}
	return out
}

func (c *Catalog) Get(id string) (core.Model, bool) {
	m, ok := c.lookup(id, nil)
	return clone(m), ok
}

// GetForLogin checks the owner and entry under the same read lock.
func (c *Catalog) GetForLogin(id string, login context.Context) (core.Model, bool) {
	if login == nil || login.Done() == nil {
		return core.Model{}, false
	}
	m, ok := c.lookup(id, login)
	return clone(m), ok
}

// Published entries are immutable. Resolve can check membership without copying Raw.
func (c *Catalog) lookup(id string, login context.Context) (core.Model, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.login.Err() != nil || (login != nil && login.Done() != c.login.Done()) {
		return core.Model{}, false
	}
	for _, m := range c.models {
		if m.ID == id {
			return m, true
		}
	}
	return core.Model{}, false
}

func (c *Catalog) Resolve(requested string) string {
	if _, ok := c.lookup(requested, nil); ok {
		return requested
	}
	mappings := c.cfg.ModelMappings
	if id, ok := mappings.Exact[requested]; ok {
		return id
	}
	best, id := -1, requested
	for prefix, target := range mappings.Prefix {
		if len(prefix) > best && strings.HasPrefix(requested, prefix) {
			best, id = len(prefix), target
		}
	}
	return id
}

func (c *Catalog) Refresh(ctx context.Context) error {
	return c.refresh(ctx, false)
}

func (c *Catalog) EnsureLoaded(ctx context.Context) bool {
	_ = c.refresh(ctx, true)
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.login.Err() == nil && len(c.models) > 0
}

// lazyRetryInterval spaces out lazy loads while the catalog stays empty, so
// requests recover from a failed startup load without a fetch per request.
const lazyRetryInterval = 30 * time.Second

func (c *Catalog) refresh(ctx context.Context, lazy bool) error {
	// LoginContext takes the auth manager lock. Snapshot it before locking
	// the catalog, then use only its lifetime signal under the catalog lock.
	login := core.LoginFrom(ctx)
	if source, ok := c.up.(interface{ LoginContext() context.Context }); login.Done() == nil && ok {
		if current := source.LoginContext(); current != nil {
			login = current
		}
	}
	recovering := false
	c.mu.Lock()
	for {
		// A caller delayed before acquiring mu must not reset a newer login.
		if err := login.Err(); err != nil {
			c.mu.Unlock()
			return err
		}
		if c.login.Done() != login.Done() {
			c.resetLocked(login)
		}
		if lazy && len(c.models) > 0 {
			c.mu.Unlock()
			return nil
		}
		active := c.active
		// An explicit refresh can supersede a lazy load, but shares another explicit refresh.
		leader := active == nil || (!lazy && active.lazy)
		if leader {
			if lazy && c.lazyTried && time.Since(c.last) < lazyRetryInterval {
				c.mu.Unlock()
				return nil
			}
			call := &refreshCall{done: make(chan struct{}), lazy: lazy}
			if active != nil {
				active.replacedBy = call
			}
			c.active, c.lazyTried = call, lazy
			c.mu.Unlock()
			c.runRefresh(ctx, login, call)
			if call.replacedBy == nil {
				return call.err
			}
			// Wait for the exact replacement, even if it has already
			// left c.active. The obsolete lazy result is never published.
			active = call.replacedBy
		} else {
			c.mu.Unlock()
		}
		select {
		case <-login.Done():
			return login.Err()
		case <-ctx.Done():
			return ctx.Err()
		case <-active.done:
			if recovering || ((leader || !lazy) && !active.abandoned) {
				return active.err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// A healthy lazy leader can join or start one recovery after its
		// replacement was abandoned. Reuse the same login and retry gate.
		recovering = leader
		c.mu.Lock()
	}
}

func (c *Catalog) runRefresh(ctx, login context.Context, call *refreshCall) {
	fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(login, cancel)
	defer stop()
	models, err := c.fetch(fetchCtx)

	c.mu.Lock()
	defer c.mu.Unlock()
	defer close(call.done)
	// A logout or a newer explicit refresh invalidates this result.
	if c.active != call || login.Err() != nil {
		if c.active == call {
			c.resetLocked(context.Background())
		}
		call.err = context.Canceled
		return
	}
	c.active = nil
	if fetchCtx.Err() != nil {
		// A disconnected first caller must not exhaust the next caller's lazy load.
		call.abandoned = ctx.Err() != nil
		c.lazyTried = false
		err = fetchCtx.Err()
	}
	c.last, c.err = time.Now(), err
	call.err = err
	if err == nil {
		c.models = models
	}
}

func (c *Catalog) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resetLocked(context.Background())
}

func (c *Catalog) resetLocked(login context.Context) {
	c.models, c.login, c.active, c.lazyTried = nil, login, nil, false
	c.last, c.err = time.Time{}, nil
}

// LastRefresh returns the time and error of the last refresh attempt.
func (c *Catalog) LastRefresh() (time.Time, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.login.Err() != nil {
		return time.Time{}, nil
	}
	return c.last, c.err
}

func (c *Catalog) fetch(ctx context.Context) ([]core.Model, error) {
	resp, err := c.up.Do(ctx, core.UpstreamRequest{Method: http.MethodGet, Path: "/models"})
	if err != nil {
		if errors.Is(err, core.ErrNotSignedIn) {
			return nil, core.ErrNotSignedIn
		}
		return nil, errors.New("models: upstream request failed")
	}
	defer resp.Body.Close()
	core.MetaFrom(ctx).SetUpstreamStatus(resp.StatusCode)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("models: upstream HTTP %d", resp.StatusCode)
	}

	var catalog struct {
		Data []any `json:"data"`
	}
	const maxCatalogBytes = 16 << 20
	body := &io.LimitedReader{R: resp.Body, N: maxCatalogBytes + 1}
	dec := json.NewDecoder(body)
	dec.UseNumber()
	if dec.Decode(&catalog) != nil || catalog.Data == nil || dec.Decode(new(any)) != io.EOF || body.N == 0 {
		return nil, errors.New("models: invalid upstream catalog")
	}
	var result []core.Model
	for _, entry := range catalog.Data {
		obj, _ := entry.(map[string]any)
		id, ok := obj["id"].(string)
		if !ok {
			continue
		}
		obj["provider"] = "copilot"
		raw, err := json.Marshal(obj)
		if err != nil {
			return nil, errors.New("models: invalid model metadata")
		}
		name, _ := obj["name"].(string)
		vendor, _ := obj["vendor"].(string)
		caps, _ := obj["capabilities"].(map[string]any)
		supports, _ := caps["supports"].(map[string]any)
		limits, _ := caps["limits"].(map[string]any)
		result = append(result, core.Model{
			ID: id, Name: name, Vendor: vendor, Raw: raw,
			SupportedEndpoints:     stringsOnly(obj["supported_endpoints"]),
			ReasoningEfforts:       stringsOnly(supports["reasoning_effort"]),
			MaxContextWindowTokens: limit(limits["max_context_window_tokens"]),
			MaxPromptTokens:        limit(limits["max_prompt_tokens"]),
			MaxOutputTokens:        limit(limits["max_output_tokens"]),
		})
	}
	return result, nil
}

func stringsOnly(v any) []string {
	values, _ := v.([]any)
	var out []string
	for _, value := range values {
		if s, ok := value.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func limit(v any) int {
	n, _ := v.(json.Number)
	if i, err := n.Int64(); err == nil && i > 0 {
		return int(i)
	}
	return 0
}
