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
	active    *refreshCall
	lazyTried bool
	last      time.Time
	err       error
}

type refreshCall struct {
	done      chan struct{}
	lazy      bool
	abandoned bool  // leader disconnected before the fetch completed
	err       error // published by closing done
}

var _ core.Catalog = (*Catalog)(nil)

// NewCatalog returns an empty catalog that fetches from up.
func NewCatalog(cfg *config.Config, up core.Upstream, log *slog.Logger) *Catalog {
	return &Catalog{cfg: cfg, up: up}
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
	out := make([]core.Model, len(c.models))
	for i, m := range c.models {
		out[i] = clone(m)
	}
	return out
}

func (c *Catalog) Get(id string) (core.Model, bool) {
	m, ok := c.lookup(id)
	return clone(m), ok
}

// Published entries are immutable. Resolve can check membership without copying Raw.
func (c *Catalog) lookup(id string) (core.Model, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, m := range c.models {
		if m.ID == id {
			return m, true
		}
	}
	return core.Model{}, false
}

func (c *Catalog) Resolve(requested string) string {
	if _, ok := c.lookup(requested); ok {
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
	return len(c.models) > 0
}

// lazyRetryInterval spaces out lazy loads while the catalog stays empty, so
// requests recover from a failed startup load without a fetch per request.
const lazyRetryInterval = 30 * time.Second

func (c *Catalog) refresh(ctx context.Context, lazy bool) error {
	c.mu.Lock()
	for {
		if lazy && len(c.models) > 0 {
			c.mu.Unlock()
			return nil
		}
		active := c.active
		// An explicit refresh can supersede a lazy load, but shares another explicit refresh.
		if active == nil || (!lazy && active.lazy) {
			break
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-active.done:
			if !lazy && !active.abandoned {
				return active.err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// The leader may have disconnected or been superseded while we waited.
		c.mu.Lock()
	}
	if lazy && c.lazyTried && time.Since(c.last) < lazyRetryInterval {
		c.mu.Unlock()
		return nil
	}
	call := &refreshCall{done: make(chan struct{}), lazy: lazy}
	c.active = call
	c.lazyTried = lazy
	c.mu.Unlock()

	fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	models, err := c.fetch(fetchCtx)

	c.mu.Lock()
	defer c.mu.Unlock()
	defer close(call.done)
	// A logout or a newer explicit refresh invalidates this result.
	if c.active != call {
		call.err = context.Canceled
		return call.err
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
	return err
}

func (c *Catalog) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.models, c.active, c.lazyTried = nil, nil, false
	c.last, c.err = time.Time{}, nil
}

// LastRefresh returns the time and error of the last refresh attempt.
func (c *Catalog) LastRefresh() (time.Time, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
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
