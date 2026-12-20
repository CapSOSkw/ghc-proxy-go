package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"strings"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

type mediaStats struct {
	Compressed, Deduplicated, Omitted int
}

// Only typed inline payloads count. Never search text, arguments, URLs or
// string-valued tool output for apparent attachments.
func inlineMedia(part map[string]any) (kind, data string) {
	var allowed string
	switch part["type"] {
	case "input_image":
		allowed = "image"
		data, _ = part["image_url"].(string)
	case "input_audio":
		if data, _ = object(part["input_audio"])["data"].(string); data != "" {
			return "audio", data
		}
		allowed = "audio"
		data, _ = part["audio_url"].(string)
	case "input_file":
		data, _ = part["file_data"].(string)
	}
	for _, k := range []string{"image", "audio"} {
		prefix := "data:" + k + "/"
		if (allowed == "" || allowed == k) && len(data) > len(prefix) && strings.EqualFold(data[:len(prefix)], prefix) {
			return k, data
		}
	}
	return "", ""
}

// A standalone input is treated as user supplied. Treat consecutive user
// messages as a single input until the model answers or starts using tools.
// Parallel call outputs after the last model action are all still pending.
func walkMedia(input []any, visit func(i int, field string, j int, part map[string]any, user, history bool)) {
	historyEnd, lastAction := -1, -1
	for i, raw := range input {
		item := object(raw)
		if item["role"] == "user" || item["type"] == "input_image" || item["type"] == "input_audio" || item["type"] == "input_file" {
			historyEnd = lastAction
		}
		if item["role"] == "assistant" || item["type"] == "function_call" || item["type"] == "custom_tool_call" {
			lastAction = i
		}
	}
	for i, raw := range input {
		item := object(raw)
		switch {
		case item["role"] == "user":
			for j, v := range array(item["content"]) {
				visit(i, "content", j, object(v), true, i < historyEnd)
			}
		case item["type"] == "input_image" || item["type"] == "input_audio" || item["type"] == "input_file":
			visit(i, "", 0, item, true, i < historyEnd)
		case item["type"] == "function_call_output" || item["type"] == "custom_tool_call_output":
			for j, v := range array(item["output"]) {
				visit(i, "output", j, object(v), false, i < lastAction)
			}
		}
	}
}

// Count bytes as transmitted (including data URL prefixes). User bytes are a
// subset of the combined image and audio bytes.
func mediaBytes(obj map[string]any) (images, audio, user int) {
	walkMedia(array(obj["input"]), func(_ int, _ string, _ int, part map[string]any, fromUser, _ bool) {
		kind, data := inlineMedia(part)
		switch kind {
		case "image":
			images += len(data)
		case "audio":
			audio += len(data)
		}
		if fromUser {
			user += len(data)
		}
	})
	return
}

type mediaPart struct {
	part                               map[string]any
	kind, data                         string
	user, history, duplicate, lastCopy bool
	start, end                         int
	replacement                        []byte
	removed                            bool
}

// Preserve every byte outside the selected parts, including numeric literals
// and escaped text. Exact spans also avoid serializing a huge body per edit.
func locateMedia(ctx context.Context, body []byte, byPath map[jsontext.Pointer]*mediaPart) bool {
	dec := jsontext.NewDecoder(bytes.NewBuffer(body))
	var starts [6]int
	found := 0
	for ctx.Err() == nil {
		t, err := dec.ReadToken()
		if err != nil {
			return err == io.EOF && found == len(byPath)
		}
		depth := dec.StackDepth()
		switch t.Kind() {
		case '{':
			if depth == 3 || depth == 5 {
				starts[depth] = int(dec.InputOffset()) - 1
			}
		case '}':
			if depth == 2 || depth == 4 {
				if p := byPath[dec.StackPointer()]; p != nil {
					p.start, p.end = starts[depth+1], int(dec.InputOffset())
					found++
				}
			}
		}
	}
	return false
}

// Limit the number of concurrent copies of large requests and decoded images.
var mediaWorkers = make(chan struct{}, 2)

func optimizeMedia(ctx context.Context, req core.UpstreamRequest, target, previewEdge, quality int) (core.UpstreamRequest, mediaStats, bool) {
	if len(req.Body) <= target || ctx.Err() != nil {
		return req, mediaStats{}, false
	}
	select {
	case mediaWorkers <- struct{}{}:
		defer func() { <-mediaWorkers }()
	case <-ctx.Done():
		return req, mediaStats{}, false
	}
	obj, err := httpx.Decode(req.Body)
	if err != nil || ctx.Err() != nil {
		return req, mediaStats{}, false
	}
	var parts []*mediaPart
	byPath := make(map[jsontext.Pointer]*mediaPart)
	walkMedia(array(obj["input"]), func(i int, field string, j int, part map[string]any, user, history bool) {
		kind, data := inlineMedia(part)
		if data == "" {
			return
		}
		p := &mediaPart{part: part, kind: kind, data: data, user: user, history: history}
		path := fmt.Sprintf("/input/%d", i)
		if field != "" {
			path += fmt.Sprintf("/%s/%d", field, j)
		}
		byPath[jsontext.Pointer(path)] = p
		parts = append(parts, p)
	})
	if len(parts) == 0 || !locateMedia(ctx, req.Body, byPath) {
		return req, mediaStats{}, false
	}

	seen := make(map[attachmentKey]*mediaPart)
	for i := len(parts) - 1; i >= 0; i-- {
		p := parts[i]
		if ctx.Err() != nil {
			return req, mediaStats{}, false
		}
		key := p.key()
		if latest := seen[key]; latest != nil {
			p.duplicate, latest.lastCopy = true, true
		} else {
			seen[key] = p
		}
	}

	size := len(req.Body)
	var stats mediaStats
	budget := previewBudget{}
	// Preserve unique user material even if we cannot reach the target.
	// Only a later full user copy can justify a user omission.
	for _, step := range []struct {
		user   bool
		action string
	}{
		{false, "deduplicate"}, {false, "preview"}, {false, "omit"}, {false, "omit last copy"},
		{true, "deduplicate"}, {true, "preview"},
	} {
		for _, p := range parts {
			if size <= target || ctx.Err() != nil {
				break
			}
			if !p.history || p.removed || p.user != step.user {
				continue
			}
			switch step.action {
			case "deduplicate":
				if p.duplicate {
					if saved := p.omit("(duplicate)"); saved > 0 {
						size -= saved
						stats.Deduplicated++
					}
				}
			case "preview":
				if previewEdge > 0 && !(p.user && p.lastCopy) && p.part["type"] == "input_image" {
					if saved := p.compress(ctx, &budget, previewEdge, quality); saved > 0 {
						size -= saved
						stats.Compressed++
					}
				}
			case "omit", "omit last copy":
				if p.lastCopy != (step.action == "omit last copy") {
					continue
				}
				wasPreview := p.replacement != nil
				if saved := p.omit("due to request size"); saved > 0 {
					if wasPreview {
						stats.Compressed--
					}
					size -= saved
					stats.Omitted++
				}
			}
		}
	}
	if size >= len(req.Body) || ctx.Err() != nil {
		return req, mediaStats{}, false
	}
	body := make([]byte, 0, size)
	pos := 0
	for _, p := range parts {
		if p.replacement != nil {
			body = append(body, req.Body[pos:p.start]...)
			body = append(body, p.replacement...)
			pos = p.end
		}
	}
	body = append(body, req.Body[pos:]...)
	if len(body) != size || ctx.Err() != nil {
		return req, mediaStats{}, false
	}
	req.Body, req.Header = body, requestHeaders(obj, true)
	return req, stats, true
}

// Separate user originals from tool copies. Include metadata (format,
// filename, detail, etc.) in deterministic key order without re-encoding
// large payloads. These maps belong only to the optimizer.
type attachmentKey struct {
	user           bool
	data, metadata string
}

func (p *mediaPart) key() attachmentKey {
	parent, field := p.part, "image_url"
	switch p.part["type"] {
	case "input_audio":
		field = "audio_url"
		if nested := object(p.part["input_audio"]); nested["data"] == p.data {
			parent, field = nested, "data"
		}
	case "input_file":
		field = "file_data"
	}
	parent[field] = ""
	meta, _ := json.Marshal(p.part)
	parent[field] = p.data
	return attachmentKey{p.user, p.data, string(meta)}
}

func (p *mediaPart) compress(ctx context.Context, budget *previewBudget, edge, quality int) int {
	data := budget.preview(ctx, p.data, edge, quality)
	if data == "" {
		return 0
	}
	p.part["image_url"] = data
	b, err := json.Marshal(p.part)
	if err != nil || len(b) >= p.end-p.start {
		return 0
	}
	p.replacement = b
	return p.end - p.start - len(b)
}

func (p *mediaPart) omit(reason string) int {
	text := "[Earlier " + p.kind + " omitted " + reason + "]"
	b, _ := json.Marshal(map[string]string{"type": "input_text", "text": text})
	before := p.end - p.start
	if p.replacement != nil {
		before = len(p.replacement)
	}
	if len(b) >= before {
		return 0
	}
	p.replacement, p.removed = b, true
	p.part["type"] = "input_text" // refresh the vision header
	return before - len(b)
}
