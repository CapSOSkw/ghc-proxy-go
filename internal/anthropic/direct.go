package anthropic

import (
	"math"
	"regexp"
	"slices"
	"strings"
)

// Keep turns that were already empty. Drop only turns emptied by this filter.
func removeBlocks(p object, role string, remove func(object) bool) bool {
	changed := false
	messages := array(p["messages"])
	kept := slices.DeleteFunc(messages, func(v any) bool {
		m := obj(v)
		if m["role"] != role {
			return false
		}
		blocks := array(m["content"])
		rest := slices.DeleteFunc(blocks, func(part any) bool { return remove(obj(part)) })
		if len(rest) == len(blocks) {
			return false
		}
		changed = true
		m["content"] = rest
		return len(rest) == 0
	})
	if changed {
		p["messages"] = kept
	}
	return changed
}

func stripCarriers(p object) bool {
	return removeBlocks(p, "assistant", func(b object) bool {
		return b["type"] == "thinking" && strings.HasPrefix(str(b["signature"]), "ghc-api:responses-reasoning:v1:")
	})
}

// Step 1 (stripCarriers) is shared with the Chat translator.
func applyShims(p object, efforts []string) bool {
	changed := false
	system := array(p["system"])
	filtered := slices.DeleteFunc(system, func(v any) bool {
		b := obj(v)
		return b["type"] == "text" && strings.HasPrefix(str(b["text"]), "x-anthropic-billing-header:")
	})
	if len(filtered) != len(system) {
		p["system"] = filtered
		changed = true
	}

	thinking := obj(p["thinking"])
	output := obj(p["output_config"])
	if len(efforts) > 0 && thinking["type"] == "enabled" {
		budget := number(thinking["budget_tokens"])
		p["thinking"] = object{"type": "adaptive"}
		if output == nil {
			output = object{}
			p["output_config"] = output
		}
		if output["effort"] == nil {
			effort := "medium"
			if budget > 0 && budget < 4096 {
				effort = "low"
			} else if budget >= 16384 {
				effort = "high"
			}
			output["effort"] = effort
		}
		headroom(p, budget)
		changed = true
	}
	if effort := output["effort"]; effort != nil && !slices.Contains(efforts, str(effort)) {
		delete(p, "output_config")
		changed = true
	}

	for k := range p {
		switch k {
		case "model", "messages", "max_tokens", "system", "metadata", "stop_sequences", "stream",
			"temperature", "top_p", "top_k", "tools", "tool_choice", "thinking", "service_tier", "output_config":
		default:
			delete(p, k)
			changed = true
		}
	}
	stripScope := func(blocks []any) {
		for _, b := range blocks {
			cache := obj(obj(b)["cache_control"])
			if _, exists := cache["scope"]; exists && cache["type"] == "ephemeral" {
				delete(cache, "scope")
				changed = true
			}
		}
	}
	stripScope(array(p["tools"]))
	stripScope(filtered)
	for _, m := range array(p["messages"]) {
		stripScope(array(obj(m)["content"]))
	}
	return headroom(p, number(obj(p["thinking"])["budget_tokens"])) || changed
}

func headroom(p object, budget int) bool {
	if budget <= 0 || number(p["max_tokens"]) > budget {
		return false
	}
	p["max_tokens"] = budget + min(16384, budget, math.MaxInt-budget)
	return true
}

var toolID = regexp.MustCompile("toolu_[A-Za-z0-9_-]+")

func removeOrphans(p object, body string) bool {
	if !strings.Contains(body, "tool_use_id") || !strings.Contains(body, "tool_result") {
		return false
	}
	ids := make(map[string]bool)
	if _, tail, ok := strings.Cut(body, "unexpected `tool_use_id` found in `tool_result` blocks: "); ok {
		for tail != "" {
			end := strings.IndexAny(tail, ". \"\\'\n\r\t,")
			if end < 0 {
				ids[tail] = true
				break
			}
			if end == 0 {
				break
			}
			ids[tail[:end]] = true
			rest, more := strings.CutPrefix(strings.TrimLeft(tail[end:], " \t"), ",")
			if !more {
				break
			}
			tail = strings.TrimLeft(rest, " \t")
		}
	}
	if len(ids) == 0 {
		for _, id := range toolID.FindAllString(body, -1) {
			ids[id] = true
		}
	}
	return removeBlocks(p, "user", func(b object) bool {
		return b["type"] == "tool_result" && ids[str(b["tool_use_id"])]
	})
}
