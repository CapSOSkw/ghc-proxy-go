package anthropic

import (
	"crypto/rand"
	"encoding/json"
	"strings"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

func toolResultText(content any) string {
	blocks := array(content)
	if blocks == nil {
		return str(content)
	}
	lines := make([]string, len(blocks))
	for i, part := range blocks {
		b := obj(part)
		switch b["type"] {
		case "text":
			lines[i] = str(b["text"])
		case "image":
			lines[i] = "[image]"
		default:
			lines[i] = "[non-text]"
		}
	}
	return strings.Join(lines, "\n")
}

func chatRequest(p object, stream bool) object {
	messages := []any{}
	system := str(p["system"])
	var lines []string
	for _, part := range array(p["system"]) {
		b := obj(part)
		if b["type"] == "text" && !strings.Contains(str(b["text"]), "x-anthropic-billing-header") {
			lines = append(lines, str(b["text"]))
		}
	}
	if len(lines) > 0 {
		system = strings.Join(lines, "\n\n")
	}
	if system != "" {
		messages = append(messages, object{"role": "system", "content": system})
	}
	for _, item := range array(p["messages"]) {
		m := obj(item)
		role := str(m["role"])
		if role != "assistant" && role != "user" {
			continue
		}
		blocks := array(m["content"])
		if blocks == nil {
			messages = append(messages, object{"role": role, "content": m["content"]})
			continue
		}
		var texts []string
		var parts, calls []any
		image := false
		for _, part := range blocks {
			b := obj(part)
			switch b["type"] {
			case "tool_result":
				if role == "user" {
					messages = append(messages, object{"role": "tool", "tool_call_id": b["tool_use_id"], "content": toolResultText(b["content"])})
				}
			case "tool_use":
				if role == "assistant" {
					input := b["input"]
					if input == nil {
						input = object{}
					}
					args, _ := json.Marshal(input)
					calls = append(calls, object{"type": "function", "id": b["id"], "function": object{"name": b["name"], "arguments": string(args)}})
				}
			case "thinking", "text":
				text := str(b[str(b["type"])])
				texts = append(texts, text)
				parts = append(parts, object{"type": "text", "text": text})
			case "image":
				source := obj(b["source"])
				url := str(source["url"])
				if url == "" {
					url = "data:" + str(source["media_type"]) + ";base64," + str(source["data"])
				}
				parts = append(parts, object{"type": "image_url", "image_url": object{"url": url}})
				image = true
			}
		}
		if len(parts) == 0 && len(calls) == 0 {
			continue
		}
		out := object{"role": role, "content": strings.Join(texts, "\n\n")}
		if image {
			out["content"] = parts
		}
		if len(calls) > 0 {
			out["tool_calls"] = calls
			if out["content"] == "" {
				out["content"] = nil
			}
		}
		messages = append(messages, out)
	}
	out := object{"model": p["model"], "messages": messages, "stream": stream}
	if stream {
		out["stream_options"] = object{"include_usage": true}
	}
	for _, k := range []string{"max_tokens", "temperature", "top_p"} {
		if p[k] != nil {
			out[k] = p[k]
		}
	}
	if stop := array(p["stop_sequences"]); len(stop) > 0 {
		out["stop"] = stop
	}
	var tools []any
	for _, v := range array(p["tools"]) {
		t := obj(v)
		schema := t["input_schema"]
		if schema == nil {
			schema = object{}
		}
		fn := object{"name": t["name"], "parameters": schema}
		if t["description"] != nil {
			fn["description"] = t["description"]
		}
		tools = append(tools, object{"type": "function", "function": fn})
	}
	if len(tools) > 0 {
		out["tools"] = tools
	}
	choice := obj(p["tool_choice"])
	switch choice["type"] {
	case "any":
		out["tool_choice"] = "required"
	case "none", "auto":
		out["tool_choice"] = choice["type"]
	case "tool":
		if name := str(choice["name"]); name != "" {
			out["tool_choice"] = object{"type": "function", "function": object{"name": name}}
		}
	}
	return out
}

type usage struct{ input, output, cached int }

// Record upstream counters as reported. Chat prompt_tokens includes cache hits,
// while Anthropic exposes them separately. Direct SSE usage arrives in parts.
func (u *usage) update(meta core.RequestMeta, data object, direct bool) {
	if data == nil {
		return
	}
	in, out, cache := data["input_tokens"], data["output_tokens"], data["cache_read_input_tokens"]
	if !direct {
		in, out, cache = data["prompt_tokens"], data["completion_tokens"], obj(data["prompt_tokens_details"])["cached_tokens"]
	}
	if in != nil {
		u.input = number(in)
	}
	if out != nil {
		u.output = number(out)
	}
	if cache != nil {
		u.cached = number(cache)
	}
	meta.SetUsage(u.input, u.output, u.cached)
}

func (u usage) anthropic() object {
	v := object{"input_tokens": max(0, u.input-u.cached), "output_tokens": u.output}
	if u.cached > 0 {
		v["cache_read_input_tokens"] = u.cached
	}
	return v
}

func stopReason(reason string) any {
	switch reason {
	case "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	case "content_filter":
		return "refusal"
	}
	return nil
}

func message(p object, model string, u usage) object {
	id := str(p["id"])
	if id == "" {
		id = "msg_" + rand.Text()
	}
	if s := str(p["model"]); s != "" {
		model = s
	}
	return object{"type": "message", "id": id, "model": model, "role": "assistant", "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": u.anthropic()}
}

func chatResponse(p object, model string, u usage) object {
	result := message(p, model, u)
	content := []any{}
	for _, v := range array(p["choices"]) {
		choice := obj(v)
		m := obj(choice["message"])
		if text := str(m["content"]); text != "" {
			content = append(content, object{"type": "text", "text": text})
		}
		for _, v := range array(m["tool_calls"]) {
			call := obj(v)
			fn := obj(call["function"])
			input := object{}
			if args := str(fn["arguments"]); args != "" {
				parsed, err := httpx.Decode([]byte(args))
				if err != nil || !json.Valid([]byte(args)) {
					input["_raw_arguments"] = args
				} else {
					input = parsed
				}
			}
			content = append(content, object{"type": "tool_use", "id": call["id"], "name": fn["name"], "input": input})
		}
		if reason := str(choice["finish_reason"]); reason != "" {
			result["stop_reason"] = stopReason(reason)
		}
	}
	result["content"] = content
	return result
}
