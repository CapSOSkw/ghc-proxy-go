package codex

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

func TestClientSnippets(t *testing.T) {
	o := ConfigOptions{Port: 43210, Model: "gpt-test", CatalogPath: `C:\Codex files\it’s "mine".json`, APIKey: "test\"\n\x00\x7f"}
	want := `model_provider = "ghc-proxy-go"
model = "gpt-test"
model_catalog_json = "C:\\Codex files\\it’s \"mine\".json"

[model_providers.ghc-proxy-go]
name = "ghc-proxy-go"
base_url = "http://127.0.0.1:43210/v1"
wire_api = "responses"
requires_openai_auth = false
http_headers = { "x-api-key" = "test\"\n\u0000\u007f" }
`
	if got := BuildConfigTOML(o); got != want {
		t.Errorf("unexpected TOML:\n%s", got)
	}
	o.Model = "gpt-x\"\n[extra]"
	if got := BuildConfigTOML(o); !strings.Contains(got, `model = "gpt-x\"\n[extra]"`) {
		t.Error("model not escaped")
	}
	b, err := BuildClaudeSettings(o.Port, o.APIKey)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]string
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]map[string]string{"env": {"ANTHROPIC_BASE_URL": "http://127.0.0.1:43210", "ANTHROPIC_AUTH_TOKEN": o.APIKey}}) {
		t.Error("wrong Claude settings")
	}
}

type fakeCatalog struct {
	core.Catalog
	models []core.Model
	calls  int
}

func (c *fakeCatalog) List() []core.Model {
	c.calls++
	return c.models
}

type fakeKeys struct {
	calls int
	err   error
}

func (k *fakeKeys) APIKey() (string, error) {
	k.calls++
	return "synthetic-key", k.err
}

func request(mux *http.ServeMux, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/client-configs/"+path, nil))
	return w
}

func TestExportAndDownloads(t *testing.T) {
	c := &fakeCatalog{models: []core.Model{{ID: "claude"}, {ID: "o3"}, {ID: "gpt-6.3-astra"}}}
	keys := &fakeKeys{}
	mux := http.NewServeMux()
	Register(mux, core.Deps{Config: &config.Config{Port: 43210, RequireAPIKey: true}, Catalog: c, APIKeys: keys})
	w := request(mux, "export")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || c.calls != 1 || keys.calls != 1 {
		t.Fatalf("unexpected export %d, catalog calls %d, key calls %d", w.Code, c.calls, keys.calls)
	}
	var files map[string]struct {
		Filename, Content string
		TargetPath        string `json:"target_path"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &files); err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 || strings.Contains(files["codex_catalog"].Content, "synthetic-key") ||
		!strings.Contains(files["codex_catalog"].Content, `"slug": "gpt-6.3-astra"`) ||
		!strings.Contains(files["codex_config"].Content, `model = "gpt-6.3-astra"`) ||
		!strings.Contains(files["codex_config"].Content, `model_catalog_json = "codex-model-catalog-43210.json"`) ||
		!strings.Contains(files["codex_config"].Content, "synthetic-key") ||
		!strings.Contains(files["claude_settings"].Content, "synthetic-key") {
		t.Fatal("preview must include all three files with the same selected model, port and correct key placement")
	}
	for _, tc := range []struct{ key, target, filename, dir, mime string }{
		{"codex_catalog", "codex-catalog", "codex-model-catalog-43210.json", "~/.codex/", "application/json"},
		{"codex_config", "codex-config", "config.toml", "~/.codex/", "application/toml"},
		{"claude_settings", "claude-settings", "settings.json", "~/.claude/", "application/json"},
	} {
		f := files[tc.key]
		w := request(mux, "download/"+tc.target)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Disposition") != `attachment; filename="`+tc.filename+`"` ||
			!strings.HasPrefix(w.Header().Get("Content-Type"), tc.mime) || f.Filename != tc.filename || f.TargetPath != tc.dir+tc.filename || w.Body.String() != f.Content {
			t.Errorf("download %s differs from preview or has incorrect headers", tc.target)
		}
	}
}

func TestDownloadKeyIsolation(t *testing.T) {
	keys := &fakeKeys{err: errors.New("sensitive diagnostic")}
	cfg := config.Default()
	mux := http.NewServeMux()
	Register(mux, core.Deps{Config: cfg, Catalog: &fakeCatalog{}, APIKeys: keys})
	for _, tc := range []struct {
		path        string
		code, calls int
	}{
		{"download/no-such-file", 404, 0},
		{"download/codex-catalog", 200, 0},
		{"download/codex-config", 500, 1},
		{"download/claude-settings", 500, 2},
		{"export", 500, 3},
	} {
		w := request(mux, tc.path)
		if w.Code != tc.code || keys.calls != tc.calls || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "sensitive diagnostic") || strings.Contains(w.Body.String(), "synthetic-key") {
			t.Errorf("%s returned %d with %d key calls or leaked diagnostic", tc.path, w.Code, keys.calls)
		}
	}
	cfg.RequireAPIKey = false
	if w := request(mux, "export"); w.Code != 200 || keys.calls != 3 || !strings.Contains(w.Body.String(), "gpt-6.1-sol") {
		t.Fatal("keyless export should not create a key")
	}
}
