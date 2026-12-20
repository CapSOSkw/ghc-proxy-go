package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
	"github.com/CapSOSkw/ghc-proxy-go/internal/sse"
)

const maxPrelude = 256 << 10

type bufferedFailure struct {
	frames []byte
	usage  map[string]any
	kind   string
	action recovery
}

func relayResponses(ctx context.Context, out *sse.Writer, reset func(), up core.Upstream, req core.UpstreamRequest, body io.ReadCloser, release func(), retried bool) {
	failure := relayAttempt(ctx, out, reset, body, nil, release, !retried)
	if failure == nil || ctx.Err() != nil {
		return
	}
	meta := core.MetaFrom(ctx)
	canRetry := true
	switch failure.action {
	case oversizedRequest:
		req, canRetry = reduceMedia(ctx, req)
	case staleHistory:
		req, canRetry = repairHistory(req)
	case expiredSession:
		lease, ok := body.(interface{ RefreshExpiredSession(context.Context) error })
		canRetry = ok && lease.RefreshExpiredSession(ctx) == nil
	}
	if canRetry && ctx.Err() == nil {
		retry, err := up.Do(ctx, req)
		// Only generic/transient retries fall back to their first error.
		// A reduced request may instead hit a different limit or a network
		// error. Such responses must never enter the size rejection cache.
		reduced := failure.action == oversizedRequest
		switch {
		case err != nil:
			if reduced {
				if ctx.Err() == nil {
					meta.SetError("upstream_error")
					streamError(out, 502, "")
				}
				return
			}
		case retry.StatusCode/100 == 2:
			meta.SetUpstreamStatus(retry.StatusCode)
			if reduced {
				failure = nil
			}
			failure = relayAttempt(ctx, out, reset, retry.Body, failure, release, false)
		default:
			retry.Body.Close()
			meta.SetUpstreamStatus(retry.StatusCode)
			if retry.StatusCode == http.StatusRequestEntityTooLarge || reduced {
				release()
				if ctx.Err() != nil || loginError(ctx, nil, out, retry, nil) {
					return
				}
				if retry.StatusCode == http.StatusRequestEntityTooLarge {
					sizeFailed(ctx)
					meta.SetError("request_too_large")
					if writeSizeError(ctx, nil, out) {
						return
					}
				} else {
					meta.SetError("upstream_http_error")
				}
				streamError(out, retry.StatusCode, retry.Header.Get("Retry-After"))
				return
			}
		}
	}
	if failure != nil {
		release()
		if ctx.Err() != nil {
			return
		}
		recordUsage(meta, failure.usage)
		if failure.action == oversizedRequest {
			sizeFailed(ctx)
			meta.SetError("request_too_large")
			if writeStreamSizeError(ctx, out) {
				return
			}
		} else {
			meta.SetError(failure.kind)
		}
		_ = out.Raw(failure.frames)
	}
}

// Buffer only lifecycle events. A keepalive commits the HTTP status, but
// does not commit the client to a particular upstream response ID.
func relayAttempt(ctx context.Context, out *sse.Writer, reset func(), body io.ReadCloser, fallback *bufferedFailure, release func(), mayRetry bool) *bufferedFailure {
	defer body.Close()
	meta := core.MetaFrom(ctx)
	reader := sse.NewReader(body)
	ids := itemIDs{}
	// Each attempt can echo the same large tool list. Keep the original
	// failure separate from this attempt's 256 KiB prelude.
	var pending bytes.Buffer
	committed, terminal, visible := false, false, false
	for ctx.Err() == nil {
		ev, err := reader.Next()
		if err != nil {
			if ctx.Err() != nil || fallback != nil {
				return fallback
			}
			release()
			if ctx.Err() != nil {
				return nil
			}
			if pending.Len() != 0 && out.Raw(pending.Bytes()) != nil {
				return nil
			}
			if !terminal && (err != io.EOF || !mayRetry && currentTurn(ctx) != nil && currentTurn(ctx).info.SizeRejected) {
				meta.SetError("upstream_stream_error")
				streamError(out, 502, "")
			}
			return nil
		}
		if fallback != nil && ev.IsDone() {
			return fallback
		}
		data, _ := httpx.Decode(ev.Data)
		kind, _ := data["type"].(string)
		if kind == "" || ev.Event == "error" {
			kind = ev.Event
		}
		response := object(data["response"])
		if !committed {
			switch kind {
			case "response.created", "response.in_progress", "response.queued":
				frame := encodeEvent(ev)
				if pending.Len()+len(frame) <= maxPrelude && !hasOutput(response) {
					pending.Write(frame)
					continue
				}
			case "response.failed", "error":
				action := recoveryFor(data)
				// Oversized errors can echo the entire request. Bound memory
				// and never send those details to a Codex client.
				if action == oversizedRequest && !hasOutput(response) {
					if mayRetry && ctx.Value(codexClientKey{}) == true {
						return &bufferedFailure{action: action, kind: kind, usage: object(response["usage"])}
					}
					if !mayRetry || pending.Len()+len(ev.Data) > maxPrelude {
						release()
						if ctx.Err() != nil {
							return nil
						}
						finishSizeEvent(ctx, out, meta, ev, response, pending.Bytes())
						return nil
					}
				}
				if fallback != nil && !hasOutput(response) {
					return fallback
				}
				temporary := kind == "response.failed" && response != nil && retryable(data, response)
				if mayRetry && !hasOutput(response) && (action != unchanged || temporary) {
					frame := encodeEvent(ev)
					if pending.Len()+len(frame) <= maxPrelude {
						pending.Write(frame)
						usage := object(response["usage"])
						if usage == nil {
							usage = object(data["usage"])
						}
						return &bufferedFailure{frames: pending.Bytes(), usage: usage, kind: kind, action: action}
					}
				}
			}
			release()
			if ctx.Err() != nil {
				return nil
			}
			committed = true
			fallback = nil
		}
		if !terminal && isTerminal(kind) {
			if !visible && (kind == "error" || kind == "response.failed") && recoveryFor(data) == oversizedRequest && !hasOutput(response) {
				finishSizeEvent(ctx, out, meta, ev, response, pending.Bytes())
				return nil
			}
			terminal = true
			if kind == "response.completed" {
				sizeAccepted(ctx)
			}
			if kind == "response.failed" || kind == "error" {
				meta.SetError(kind)
			}
			usage := object(response["usage"])
			if usage == nil {
				usage = object(data["usage"])
			}
			// Downstream may close the connection on receipt of this very frame.
			recordUsage(meta, usage)
		}
		if pending.Len() != 0 {
			if out.Raw(pending.Bytes()) != nil {
				return nil
			}
			pending = bytes.Buffer{}
		}
		if hasOutput(response) || (kind != "response.created" && kind != "response.queued" && kind != "response.in_progress") {
			visible = true
		}
		if ids.stabilize(kind, data) {
			ev.Data, err = json.Marshal(data)
			if err != nil {
				return nil
			}
		}
		// A provider may leave the socket open after reporting an error.
		failed := kind == "response.failed" || kind == "error" && (data["error"] != nil || data["code"] != nil || data["message"] != nil)
		if out.Raw(encodeEvent(ev)) != nil || ev.IsDone() || failed {
			return nil
		}
		reset()
	}
	return nil
}

// For a final size rejection, preserve the native stream for other
// clients while making the failure terminal for Codex. Never replay here.
func finishSizeEvent(ctx context.Context, out *sse.Writer, meta core.RequestMeta, ev sse.Event, response map[string]any, pending []byte) {
	sizeFailed(ctx)
	meta.SetError("request_too_large")
	recordUsage(meta, object(response["usage"]))
	if writeStreamSizeError(ctx, out) {
		return
	}
	if len(pending) > 0 && out.Raw(pending) != nil {
		return
	}
	_ = out.Raw(encodeEvent(ev))
}

func hasOutput(response map[string]any) bool {
	if response["output"] == nil {
		return false
	}
	output, ok := response["output"].([]any)
	return !ok || len(output) != 0
}

func retryable(data, response map[string]any) bool {
	if hasOutput(response) {
		return false
	}
	for _, e := range []map[string]any{object(response["error"]), object(data["error"]), data} {
		for _, v := range []any{e["type"], e["code"]} {
			if v == "invalid_request_body" || v == "invalid_request_error" {
				return false
			}
		}
	}
	return true
}

func isTerminal(kind string) bool {
	switch kind {
	case "response.completed", "response.incomplete", "response.failed", "error":
		return true
	}
	return false
}

// Copilot can re-encrypt the same item's ID on each event. Only re-encode
// frames whose ID actually changes.
type itemIDs map[int]string

func (ids itemIDs) stabilize(kind string, data map[string]any) bool {
	changed := false
	if i, ok := number(data["output_index"]); ok {
		if kind == "response.output_item.added" || kind == "response.output_item.done" {
			changed = ids.fix(i, object(data["item"]), "id")
		}
		if ids.fix(i, data, "item_id") {
			changed = true
		}
	}
	if isTerminal(kind) {
		for i, item := range array(object(data["response"])["output"]) {
			if ids.fix(i, object(item), "id") {
				changed = true
			}
		}
	}
	return changed
}

func (ids itemIDs) fix(i int, item map[string]any, key string) bool {
	id, ok := item[key].(string)
	if !ok {
		return false
	}
	if ids[i] == "" {
		if id != "" {
			ids[i] = id
		}
		return false
	}
	if id == ids[i] {
		return false
	}
	item[key] = ids[i]
	return true
}
