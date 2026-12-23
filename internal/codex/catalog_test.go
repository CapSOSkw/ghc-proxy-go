package codex

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

func catalogEntries(t *testing.T, models []core.Model, selected string) []map[string]any {
	t.Helper()
	b, err := BuildCatalog(models, selected)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b, []byte("{\n  \"models\": [")) || !bytes.HasSuffix(b, []byte("}\n")) {
		t.Fatal("expected pretty JSON with a trailing newline")
	}
	var catalog struct{ Models []map[string]any }
	if err := json.Unmarshal(b, &catalog); err != nil {
		t.Fatal(err)
	}
	return catalog.Models
}

func TestCatalogCandidates(t *testing.T) {
	models := []core.Model{
		{ID: "gpt-chat", SupportedEndpoints: []string{"/chat/completions", "/messages"}},
		{ID: "gpt-6-luna-decisions", SupportedEndpoints: []string{"/v1/decisions"}},
		{ID: "microsoft-decision-1", SupportedEndpoints: []string{"/v1/systemone"}},
		{ID: "gpt-image-2.5-flare", SupportedEndpoints: []string{"/v1/images/generations", "/v1/images/edits"}},
		{ID: "gpt-chat", Name: "Accepted", SupportedEndpoints: []string{"/responses"}},
		{ID: "GPT-CHAT", Name: "Duplicate"},
		{ID: "O1-preview", SupportedEndpoints: []string{"/chat/completions", "/v1/responses"}},
		{ID: "o3"}, {ID: "O4-mini"}, {ID: "Codex-auto-review"},
		{ID: "gpt"}, {ID: "o2"}, {ID: "random-gpt-5"},
		{ID: "gpt-K"}, {ID: "gpt-K"},
	}
	for _, marker := range []string{"Embedding", "text-embedding", "CLAUDE", "gemini", "mistral", "codestral", "ministral", "grok", "llama", "deepseek", "qwen", "phi-"} {
		models = append(models, core.Model{ID: "gpt-" + marker + "test"})
	}
	entries := catalogEntries(t, models, "gpt-ignored")
	var got []string
	for _, entry := range entries {
		got = append(got, entry["slug"].(string))
	}
	if !slices.Equal(got, []string{"gpt-chat", "O1-preview", "o3", "O4-mini", "Codex-auto-review", "gpt-K", "gpt-K"}) || entries[0]["display_name"] != "Accepted" {
		t.Fatalf("unexpected candidates %q, first label %v", got, entries[0]["display_name"])
	}
}

func TestEmptyCatalog(t *testing.T) {
	for selected, want := range map[string]string{"": "gpt-6.1-sol", "  gpt-6.3-astra ": "gpt-6.3-astra"} {
		entries := catalogEntries(t, []core.Model{{ID: "claude"}}, selected)
		if len(entries) != 1 || entries[0]["slug"] != want || entries[0]["display_name"] != want {
			t.Errorf("expected one fallback %q", want)
		}
	}
}

func TestTemplatePriorityAndPreservation(t *testing.T) {
	var snapshot []map[string]any
	if err := json.Unmarshal(templateJSON, &snapshot); err != nil {
		t.Fatal(err)
	}
	index := map[string]map[string]any{}
	for _, entry := range snapshot {
		index[entry["slug"].(string)] = entry
	}
	// A future pinned snapshot could contain both a base and a suffixed slug.
	const exact = "gpt-6.3-astra-copilot"
	index[exact] = map[string]any{"slug": exact}
	if matchTemplate(index, exact)["slug"] != exact {
		t.Fatal("exact slug must win over the provider-stripped base")
	}
	cases := []struct{ id, template string }{
		{"gpt-6.3-astra", "gpt-6.3-astra"},
		{"GPT-6.3-ASTRA-Copilot", "gpt-6.3-astra"},
		{"gpt-5.6-sol_copilot", "gpt-5.6-sol"},
		{"gpt-8-sol", "gpt-6.1-sol"},
		{"gpt-8-astra-llmapi", "gpt-6-astra"},
		{"gpt-8-terra", "gpt-6.1-terra"},
		{"gpt-8-luna", "gpt-6-luna"},
		{"o3-mini", "gpt-5.5"},
		{"gpt-6.1-sol", "gpt-6.1-sol"},
		{"gpt-5.6-sol", "gpt-5.6-sol"},
	}
	var models []core.Model
	for _, tc := range cases {
		models = append(models, core.Model{ID: tc.id})
	}
	entries := catalogEntries(t, models, "")
	if len(entries) != len(cases) {
		t.Fatalf("got %d entries", len(entries))
	}
	for i, tc := range cases {
		got, original := entries[i], index[tc.template]
		if got["slug"] != tc.id || got["shell_type"] != "unified_exec" || got["supported_in_api"] != true {
			t.Errorf("invalid model %s", tc.id)
		}
		for k, v := range original {
			switch k {
			case "slug", "display_name", "description", "visibility", "supports_reasoning_summaries", "context_window", "max_context_window", "max_output_tokens", "supported_reasoning_levels", "default_reasoning_level":
				continue
			case "upgrade", "availability_nux":
				if tc.id != tc.template {
					v = nil
				}
			}
			if value, ok := got[k]; !ok || !reflect.DeepEqual(value, v) {
				t.Errorf("%s: %s differs from %s", tc.id, k, tc.template)
			}
		}
	}
}

func TestCatalogOverrides(t *testing.T) {
	entries := catalogEntries(t, []core.Model{
		{ID: "gpt-a", Name: " Model ", MaxContextWindowTokens: 800000, MaxPromptTokens: 350000, MaxOutputTokens: 1234},
		{ID: "gpt-b", Name: "model", MaxContextWindowTokens: 200000, MaxPromptTokens: 400000},
		{ID: "gpt-c", MaxPromptTokens: 100000},
		{ID: "gpt-d", MaxContextWindowTokens: 500000},
		{ID: "gpt-e"},
	}, "")
	for i, window := range []float64{350000, 200000, 100000, 500000, 272000} {
		m := entries[i]
		out := float64(128000)
		if i == 0 {
			out = 1234
		}
		if m["context_window"] != window || m["max_context_window"] != window || m["max_output_tokens"] != out || m["visibility"] != "list" || m["supports_reasoning_summaries"] != true {
			t.Errorf("wrong overrides for %v", m["slug"])
		}
	}
	if entries[0]["display_name"] != "Model (gpt-a)" || entries[1]["display_name"] != "model (gpt-b)" || entries[0]["description"] != "Model (gpt-a) (GitHub Copilot, gpt-a)" {
		t.Fatal("colliding display names must include the model ID")
	}
}

func TestAstraModesAndEfforts(t *testing.T) {
	const astra = "gpt-6.3-astra"
	var snapshot []map[string]any
	if err := json.Unmarshal(templateJSON, &snapshot); err != nil {
		t.Fatal(err)
	}
	official := make(map[string]map[string]any)
	for _, template := range snapshot {
		levels := make(map[string]any)
		for _, level := range template["supported_reasoning_levels"].([]any) {
			levels[level.(map[string]any)["effort"].(string)] = level
		}
		official[template["slug"].(string)] = levels
	}
	cases := []struct {
		id             string
		upstream, want []string
		defaultEffort  string
	}{
		{astra, []string{"persistent", "high", "medium", "ultra"}, []string{"high", "medium", "xhigh", "ultra", "persistent"}, "medium"},
		{astra, []string{"high", "xhigh"}, []string{"high", "xhigh", "ultra", "persistent"}, "high"},
		{astra, nil, []string{"low", "medium", "high", "xhigh", "ultra", "persistent"}, "medium"},
		{"gpt-6-astra", []string{"persistent", "low"}, []string{"low", "xhigh", "ultra"}, "low"},
		{"gpt-5.5", []string{"ultra", "persistent"}, []string{"low", "medium", "high"}, "medium"},
		{"gpt-5.5", []string{"custom", "ultra"}, []string{"custom"}, "custom"},
	}
	for _, tc := range cases {
		m := catalogEntries(t, []core.Model{{ID: tc.id, ReasoningEfforts: tc.upstream}}, "")[0]
		var got []string
		for _, item := range m["supported_reasoning_levels"].([]any) {
			level := item.(map[string]any)
			e := level["effort"].(string)
			got = append(got, e)
			if e == "custom" && level["description"] != "custom reasoning" {
				t.Error("wrong fallback description")
			}
			if want := official[tc.id][e]; want != nil && !reflect.DeepEqual(want, level) {
				t.Errorf("lost template details for %s %s", tc.id, e)
			}
		}
		if !slices.Equal(got, tc.want) || m["default_reasoning_level"] != tc.defaultEffort {
			t.Errorf("%s with %v got %v, default %v", tc.id, tc.upstream, got, m["default_reasoning_level"])
		}
		if tc.id == astra {
			msg := m["model_messages"].(map[string]any)
			if m["shell_type"] != "unified_exec" || m["multi_agent_version"] != "v2" || m["multi_agent_reasoning_effort"] != "xhigh" || msg["multi_agent"] == nil || msg["persistent_instructions"] == nil || msg["persistent_turn_budget"] == nil {
				t.Fatal("lost Astra shell, modes or instructions")
			}
		}
	}
}
