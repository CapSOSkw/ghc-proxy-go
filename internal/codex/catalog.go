package codex

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

// templateJSON is `codex debug models --bundled | jq '.models'` from Codex
// CLI 0.177.4, copied byte-for-byte from m365-proxy-rust 330c801
// (sha256 305c733b147ddf6f13768ffdc87fa5f046059c1732641c6a87ed7d992718bcf5).
//
//go:embed codex-0.177.4.json
var templateJSON []byte

// Only top-level fields are replaced. Nested instructions and levels stay immutable.
var templates = sync.OnceValues(func() (map[string]map[string]any, error) {
	var entries []map[string]any
	dec := json.NewDecoder(bytes.NewReader(templateJSON))
	dec.UseNumber()
	if err := dec.Decode(&entries); err != nil {
		return nil, err
	}
	index := make(map[string]map[string]any, len(entries))
	for _, entry := range entries {
		index[entry["slug"].(string)] = entry
	}
	if index["gpt-5.5"] == nil {
		return nil, errors.New("missing fallback Codex template")
	}
	return index, nil
})

// BuildCatalog returns {"models":[...]}\n for the Codex candidates in models.
func BuildCatalog(models []core.Model, selected string) ([]byte, error) {
	return renderCatalog(candidates(models, selected))
}

func candidates(models []core.Model, selected string) []core.Model {
	var result []core.Model
	seen := make(map[string]bool)
	for _, m := range models {
		id := asciiLower(m.ID)
		if seen[id] || !isGPT(id) {
			continue
		}
		ep := m.SupportedEndpoints
		if len(ep) != 0 && !slices.Contains(ep, "/responses") && !slices.Contains(ep, "/v1/responses") {
			continue
		}
		seen[id] = true
		m.Name = strings.TrimSpace(m.Name)
		if m.Name == "" {
			m.Name = m.ID
		}
		result = append(result, m)
	}
	if len(result) == 0 {
		selected = strings.TrimSpace(selected)
		if selected == "" {
			selected = DefaultSelectedModel
		}
		result = append(result, core.Model{ID: selected, Name: selected})
	}
	return result
}

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

func isGPT(id string) bool {
	for _, reject := range []string{"embedding", "claude", "gemini", "mistral", "codestral", "ministral", "grok", "llama", "deepseek", "qwen", "phi-"} {
		if strings.Contains(id, reject) {
			return false
		}
	}
	for _, prefix := range []string{"gpt-", "o1", "o3", "o4", "codex"} {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}

func matchTemplate(index map[string]map[string]any, id string) map[string]any {
	slug := asciiLower(id)
	if t := index[slug]; t != nil {
		return t
	}
	base := slug
	for _, suffix := range []string{"-copilot", "_copilot", "-microsoft-ghe", "-msft-ghe", "-llmapi", "_llmapi", "-loki"} {
		if b, ok := strings.CutSuffix(slug, suffix); ok {
			base = b
			break
		}
	}
	if t := index[base]; t != nil {
		return t
	}
	for suffix, name := range map[string]string{
		"-sol": "gpt-6.1-sol", "-astra": "gpt-6-astra",
		"-luna": "gpt-6-luna", "-terra": "gpt-6.1-terra",
	} {
		if strings.HasSuffix(base, suffix) && index[name] != nil {
			return index[name]
		}
	}
	return index["gpt-5.5"]
}

func renderCatalog(models []core.Model) ([]byte, error) {
	index, err := templates()
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int)
	for _, m := range models {
		counts[asciiLower(m.Name)]++
	}
	entries := make([]map[string]any, 0, len(models))
	for _, m := range models {
		entry := maps.Clone(matchTemplate(index, m.ID))
		if entry["slug"] != m.ID {
			entry["upgrade"], entry["availability_nux"] = nil, nil
		}
		name := m.Name
		if counts[asciiLower(name)] > 1 {
			name += " (" + m.ID + ")"
		}
		entry["slug"] = m.ID
		entry["display_name"] = name
		entry["description"] = name + " (GitHub Copilot, " + m.ID + ")"
		entry["visibility"] = "list"
		entry["supports_reasoning_summaries"] = true

		window := m.MaxContextWindowTokens
		if m.MaxPromptTokens > 0 && (window <= 0 || m.MaxPromptTokens < window) {
			window = m.MaxPromptTokens
		}
		if window <= 0 {
			window = 272000
		}
		if m.MaxOutputTokens <= 0 {
			m.MaxOutputTokens = 128000
		}
		entry["context_window"], entry["max_context_window"] = window, window
		entry["max_output_tokens"] = m.MaxOutputTokens
		mergeLevels(entry, m.ReasoningEfforts)
		entries = append(entries, entry)
	}
	return prettyJSON(map[string]any{"models": entries})
}

func mergeLevels(entry map[string]any, efforts []string) {
	known := make(map[string]any)
	var modes, levels []any
	for _, level := range entry["supported_reasoning_levels"].([]any) {
		e := level.(map[string]any)["effort"].(string)
		known[e] = level
		if e == "ultra" || e == "persistent" {
			modes = append(modes, level)
		}
	}

	// Client modes are enabled only by the template, never by the upstream.
	wire := make([]string, 0, len(efforts))
	for _, e := range efforts {
		if e != "ultra" && e != "persistent" && e != "" {
			wire = append(wire, e)
		}
	}
	if len(wire) == 0 {
		wire = []string{"low", "medium", "high"}
	}
	entry["default_reasoning_level"] = wire[0]
	if slices.Contains(wire, "medium") {
		entry["default_reasoning_level"] = "medium"
	}
	// Codex silently substitutes another effort if ultra's wire level is absent.
	required, _ := entry["multi_agent_reasoning_effort"].(string)
	if known["ultra"] != nil && known[required] != nil && !slices.Contains(wire, required) {
		wire = append(wire, required)
	}
	for _, e := range wire {
		level := known[e]
		if level == nil {
			level = map[string]string{"effort": e, "description": e + " reasoning"}
		}
		levels = append(levels, level)
	}
	entry["supported_reasoning_levels"] = append(levels, modes...)
}
