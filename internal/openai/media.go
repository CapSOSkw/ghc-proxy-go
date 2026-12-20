package openai

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

// This is a recovery target, not an assumed provider limit. Try the full
// request first. On 413 leave room for more turns, even on smaller gateways.
const mediaRetryTarget = 28 << 20

// inlineMedia recognizes typed inline payloads only. Never search text,
// tool arguments or string-valued tool output for apparent attachments.
func inlineMedia(part map[string]any) (string, int) {
	var data string
	switch part["type"] {
	case "input_image":
		data, _ = part["image_url"].(string)
	case "input_audio":
		data, _ = object(part["input_audio"])["data"].(string)
		return "audio", len(data)
	case "input_file":
		data, _ = part["file_data"].(string)
	}
	for _, kind := range []string{"image", "audio"} {
		prefix := "data:" + kind + "/"
		if len(data) > len(prefix) && strings.EqualFold(data[:len(prefix)], prefix) {
			return kind, len(data)
		}
	}
	return "", 0
}

// Only rewrite the outgoing copy. Preserve the latest user message and
// tool results still awaiting consumption, even if that leaves too much
// data to fit. A later tool call marks a previous result as history.
func reduceMedia(ctx context.Context, req core.UpstreamRequest) (core.UpstreamRequest, bool) {
	if ctx.Err() != nil {
		return req, false
	}
	obj, err := httpx.Decode(req.Body)
	if err != nil {
		return req, false
	}
	input := array(obj["input"])
	lastUser, lastCall, lastAnswer := -1, -1, -1
	for i, raw := range input {
		item := object(raw)
		if item["role"] == "assistant" {
			lastAnswer = i
		}
		if item["role"] == "user" {
			lastUser = i
		}
		if item["type"] == "function_call" || item["type"] == "custom_tool_call" {
			lastCall = i
		}
	}
	target := min(mediaRetryTarget, len(req.Body)*7/8)
	remaining, omitted := len(req.Body), 0
	for i, raw := range input {
		if remaining <= target || ctx.Err() != nil {
			break
		}
		item := object(raw)
		var parts []any
		switch {
		case i < lastAnswer && (item["type"] == "input_image" || item["type"] == "input_audio" || item["type"] == "input_file"):
			// Standalone inputs have no role. Require a later assistant answer
			// before considering them historical.
			parts = input[i : i+1]
		case i < lastUser && item["role"] == "user":
			parts = array(item["content"])
		case i < max(lastUser, lastCall) && (item["type"] == "function_call_output" || item["type"] == "custom_tool_call_output"):
			parts = array(item["output"])
		}
		for j, v := range parts {
			kind, size := inlineMedia(object(v))
			if size == 0 {
				continue
			}
			// Leave an explicit marker, including in media-only messages. Do not
			// remove the containing tool result, call_id, or any neighboring text.
			parts[j] = map[string]any{"type": "input_text", "text": "[Earlier " + kind + " omitted due to request size]"}
			omitted++
			remaining -= size
			if remaining <= target {
				break
			}
		}
	}
	if omitted == 0 || ctx.Err() != nil {
		return req, false
	}
	body, err := json.Marshal(obj)
	if err != nil || len(body) >= len(req.Body) || ctx.Err() != nil {
		return req, false
	}
	core.MetaFrom(ctx).SetBodySizes(len(req.Body), len(body), omitted)
	req.Body = body
	req.Header = requestHeaders(obj, true)
	return req, true
}
