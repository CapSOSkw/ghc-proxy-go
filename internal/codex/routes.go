package codex

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

type exportedFile struct {
	Filename   string `json:"filename"`
	TargetPath string `json:"target_path"`
	Content    string `json:"content"`
}

// Register adds GET /api/client-configs/export and
// GET /api/client-configs/download/{target} (codex-catalog, codex-config,
// claude-settings).
func Register(mux *http.ServeMux, d core.Deps) {
	serve := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		target := r.PathValue("target")
		switch target {
		case "", "codex-catalog", "codex-config", "claude-settings":
		default:
			http.NotFound(w, r)
			return
		}
		files, err := exportFiles(d, target)
		if err != nil {
			httpx.OpenAIError(w, http.StatusInternalServerError, "server_error", "export_failed", "Cannot export client configuration")
			return
		}
		if target == "" {
			httpx.WriteJSON(w, http.StatusOK, files)
			return
		}
		file := files[strings.ReplaceAll(target, "-", "_")]
		contentType := "application/json"
		if target == "codex-config" {
			contentType = "application/toml"
		}
		w.Header().Set("Content-Type", contentType+"; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+file.Filename+`"`)
		_, _ = io.WriteString(w, file.Content)
	}
	mux.HandleFunc("GET /api/client-configs/export", serve)
	mux.HandleFunc("GET /api/client-configs/download/{target}", serve)
}

func exportFiles(d core.Deps, target string) (map[string]exportedFile, error) {
	port := d.Config.Port
	wantCatalog := target == "" || target == "codex-catalog"
	wantConfig := target == "" || target == "codex-config"
	wantClaude := target == "" || target == "claude-settings"
	var key string
	// Fetching the key can create a file. A catalog never needs one.
	if (wantConfig || wantClaude) && d.Config.RequireAPIKey {
		if d.APIKeys == nil {
			return nil, errors.New("missing API key provider")
		}
		var err error
		key, err = d.APIKeys.APIKey()
		if err != nil {
			return nil, err
		}
	}
	files := make(map[string]exportedFile)
	var models []core.Model
	if wantCatalog || wantConfig {
		models = candidates(d.Catalog.List(), "")
	}
	if wantCatalog {
		b, err := renderCatalog(models)
		if err != nil {
			return nil, err
		}
		name := catalogFilename(port)
		files["codex_catalog"] = exportedFile{name, "~/.codex/" + name, string(b)}
	}
	if wantConfig {
		toml := BuildConfigTOML(ConfigOptions{Port: port, Model: preferredModel(models), APIKey: key})
		files["codex_config"] = exportedFile{"config.toml", "~/.codex/config.toml", toml}
	}
	if wantClaude {
		b, err := BuildClaudeSettings(port, key)
		if err != nil {
			return nil, err
		}
		files["claude_settings"] = exportedFile{"settings.json", "~/.claude/settings.json", string(b)}
	}
	return files, nil
}

// Preserve the reference client's preference order within this catalog snapshot.
func preferredModel(models []core.Model) string {
	for _, id := range []string{
		DefaultSelectedModel, "gpt-5.6", "gpt-5.5", "gpt-5.4", "gpt-5.3-codex",
		"gpt-5.2-codex", "gpt-5.1-codex", "gpt-5-codex", "gpt-5.2", "gpt-5",
	} {
		for _, m := range models {
			if m.ID == id {
				return m.ID
			}
		}
	}
	for _, m := range models {
		if strings.HasPrefix(asciiLower(m.ID), "gpt-") {
			return m.ID
		}
	}
	return models[0].ID
}
