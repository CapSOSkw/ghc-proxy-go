package anthropic

import (
	"encoding/json"
	"strings"
)

func estimate(p object, model string) int {
	// Accumulate quarter tokens across blocks so splitting a text doesn't inflate it.
	units := 0
	add := func(s string) {
		for _, r := range s {
			if r < 128 {
				units++
			} else {
				units += 4
			}
		}
	}
	addJSON := func(v any) { b, _ := json.Marshal(v); add(string(b)) }
	var content func(any)
	content = func(v any) {
		add(str(v))
		for _, part := range array(v) {
			b := obj(part)
			switch b["type"] {
			case "text":
				add(str(b["text"]))
			case "tool_result":
				content(b["content"])
			case "tool_use":
				if input, ok := b["input"]; ok {
					addJSON(input)
				}
			}
		}
	}
	content(p["system"])
	for _, m := range array(p["messages"]) {
		content(obj(m)["content"])
	}
	tools := array(p["tools"])
	if len(tools) > 0 {
		addJSON(tools)
	}
	n := (units + 3) / 4
	model = strings.ToLower(model)
	if strings.HasPrefix(model, "claude") {
		if len(tools) > 0 {
			n += 346
		}
		return n
	}
	if strings.HasPrefix(model, "grok") {
		if len(tools) > 0 {
			n += 480
		}
		return (n*103 + 99) / 100
	}
	return (n*105 + 99) / 100
}
