// Package codex builds the Codex model catalog JSON, the Codex
// config.toml snippet and the Claude Code settings snippet, and serves
// the client config export routes (Block C1).
package codex

import (
	"encoding/json"
	"fmt"
	"strings"
)

// DefaultSelectedModel is used when the catalog has no candidate.
const DefaultSelectedModel = "gpt-6.1-sol"

// ConfigOptions are the inputs of BuildConfigTOML.
type ConfigOptions struct {
	Port        int
	Model       string
	CatalogPath string
	APIKey      string
}

// BuildConfigTOML returns the ~/.codex/config.toml snippet.
func BuildConfigTOML(o ConfigOptions) string {
	if strings.TrimSpace(o.Model) == "" {
		o.Model = DefaultSelectedModel
	}
	if strings.TrimSpace(o.CatalogPath) == "" {
		// Codex resolves relative paths beside config.toml.
		o.CatalogPath = catalogFilename(o.Port)
	}
	return fmt.Sprintf(`model_provider = "ghc-proxy-go"
model = %s
model_catalog_json = %s

[model_providers.ghc-proxy-go]
name = "ghc-proxy-go"
base_url = "http://127.0.0.1:%d/v1"
wire_api = "responses"
requires_openai_auth = false
http_headers = { "x-api-key" = %s }
`, tomlString(o.Model), tomlString(o.CatalogPath), o.Port, tomlString(o.APIKey))
}

func catalogFilename(port int) string {
	return fmt.Sprintf("codex-model-catalog-%d.json", port)
}

func tomlString(s string) string {
	// JSON quotes basic strings compatibly with TOML except for literal DEL.
	b, _ := json.Marshal(s)
	return strings.ReplaceAll(string(b), "\x7f", `\u007f`)
}

// BuildClaudeSettings returns the Claude Code settings.json snippet.
func BuildClaudeSettings(port int, apiKey string) ([]byte, error) {
	return prettyJSON(map[string]any{"env": map[string]string{
		"ANTHROPIC_BASE_URL":   fmt.Sprintf("http://127.0.0.1:%d", port),
		"ANTHROPIC_AUTH_TOKEN": apiKey,
	}})
}

func prettyJSON(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
