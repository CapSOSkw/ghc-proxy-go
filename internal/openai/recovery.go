package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

var errLoginChanged = errors.New("GitHub login changed. Retry this turn in the same conversation")

// A keepalive can otherwise hold an old Codex turn open long after a fresh
// login. Stop waiting on the old account, but never resend on a login switch.
func watchLogin(ctx context.Context, tokens core.TokenSource) (context.Context, func(), context.Context) {
	source, ok := tokens.(interface{ LoginContext() context.Context })
	if !ok {
		return ctx, func() {}, context.Background()
	}
	login := source.LoginContext()
	child, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	stop := context.AfterFunc(login, func() {
		cancel(errLoginChanged)
		close(done)
	})
	// Resolve a racing login change before forwarding the first output.
	return child, sync.OnceFunc(func() {
		if !stop() {
			<-done
		}
	}), login
}

type recovery int

const (
	unchanged recovery = iota
	staleHistory
	expiredSession
	oversizedRequest
)

// Inspect only structured provider errors, never echoed inputs, model text,
// unrelated 400s, permission errors or rate limits.
func recoveryFor(data map[string]any) recovery {
	for _, e := range []map[string]any{object(object(data["response"])["error"]), object(data["error"]), data} {
		code, _ := e["code"].(string)
		typ, _ := e["type"].(string)
		msg, _ := e["message"].(string)
		msg = strings.ToLower(msg)
		switch code {
		case "request_too_large", "payload_too_large", "request_entity_too_large":
			return oversizedRequest
		case "invalid_encrypted_content":
			return staleHistory
		case "token_expired", "expired_token", "access_token_expired":
			return expiredSession
		}
		if code == "invalid_request_body" || code == "invalid_request_error" || typ == "invalid_request_error" {
			if strings.Contains(msg, "failed to decrypt") || strings.Contains(msg, "unable to decrypt") ||
				strings.Contains(msg, "could not decrypt") || strings.Contains(msg, "decryption failed") || strings.Contains(msg, "error decrypting") ||
				(strings.Contains(msg, "encrypted") && strings.Contains(msg, "could not be verified")) {
				return staleHistory
			}
		}
		if (code == "" || code == "invalid_token" || code == "authentication_error" || code == "unauthorized") &&
			(msg == "token expired" || msg == "token has expired" || msg == "access token expired" || msg == "copilot token expired") {
			return expiredSession
		}
	}
	return unchanged
}

// Rebuild only the outgoing copy. Keep the visible conversation, tool calls,
// outputs, call IDs and compaction records. Never edit Codex's saved session.
func repairHistory(req core.UpstreamRequest) (core.UpstreamRequest, bool) {
	obj, err := httpx.Decode(req.Body)
	if err != nil {
		return req, false
	}
	items := array(obj["input"])
	kept := items[:0]
	changed := false
	for _, raw := range items {
		item := object(raw)
		kind, _ := item["type"].(string)
		if opaque, _ := item["encrypted_content"].(string); opaque != "" {
			switch {
			case kind == "reasoning":
				changed = true
				continue
			case strings.HasSuffix(kind, "_call") || strings.HasSuffix(kind, "_call_output"):
				delete(item, "encrypted_content")
				changed = true
			}
		}
		kept = append(kept, raw)
	}
	if !changed || len(kept) == 0 {
		return req, false
	}
	obj["input"] = kept
	body, err := json.Marshal(obj)
	if err != nil {
		return req, false
	}
	req.Body = body
	return req, true
}

// HTTP and SSE recovery share one pre-output retry. Return the original
// rejection if there is no safe change to make to the outgoing request.
func doRequest(ctx context.Context, up core.Upstream, req core.UpstreamRequest) (*http.Response, bool, error) {
	resp, err := up.Do(ctx, req)
	if t := currentTurn(ctx); t != nil && err == nil {
		t.info.InitialUpstreamStatus = resp.StatusCode
	}
	if err != nil || req.Path != responsesPath || ctx.Err() != nil {
		return resp, false, err
	}
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		// No model output was accepted. A keepalive may already have gone
		// downstream, but the same client stream can carry a successful retry.
		meta := core.MetaFrom(ctx)
		meta.SetUpstreamStatus(resp.StatusCode)
		smaller, ok := reduceMedia(ctx, req)
		if !ok {
			return resp, false, nil
		}
		resp.Body.Close()
		retry, err := up.Do(ctx, smaller)
		return retry, true, err
	}
	if resp.StatusCode != http.StatusBadRequest ||
		!bytes.Contains(req.Body, []byte("encrypted_content")) {
		return resp, false, err
	}
	const limit = 1 << 20
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	if readErr != nil || len(raw) > limit || ctx.Err() != nil {
		return resp, false, nil
	}
	data, _ := httpx.Decode(raw)
	if recoveryFor(data) != staleHistory {
		return resp, false, nil
	}
	repaired, ok := repairHistory(req)
	if !ok {
		return resp, false, nil
	}
	retry, err := up.Do(ctx, repaired)
	if err != nil {
		return resp, true, nil
	}
	if retry.StatusCode/100 != 2 && retry.StatusCode != http.StatusRequestEntityTooLarge {
		retry.Body.Close()
		return resp, true, nil
	}
	resp.Body.Close()
	return retry, true, nil
}
