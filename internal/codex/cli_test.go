package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

// Set CODEX_TEST_BIN to the pinned CLI executable to include the offline parser check.
func TestCodexCLI01774(t *testing.T) {
	exe := os.Getenv("CODEX_TEST_BIN")
	if exe == "" {
		t.Skip("set CODEX_TEST_BIN to the Codex 0.177.4 binary")
	}
	home, cwd := t.TempDir(), t.TempDir()
	run := func(args ...string) ([]byte, string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Dir = cwd
		cmd.Env = []string{"CODEX_HOME=" + home, "USERPROFILE=" + home, "HOME=" + home, "TMP=" + home, "TEMP=" + home, "TMPDIR=" + home}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		return out, stderr.String(), err
	}
	version, stderr, err := run("--version")
	if err != nil || strings.TrimSpace(string(version)) != "codex-cli 0.177.4" {
		t.Fatalf("wrong CLI: %q %v %s", version, err, stderr)
	}

	local := httptest.NewServer(http.NotFoundHandler())
	defer local.Close()
	port := local.Listener.Addr().(*net.TCPAddr).Port
	const sentinel = "gpt-c1-probe"
	mux := http.NewServeMux()
	Register(mux, core.Deps{
		Config: &config.Config{Port: port, RequireAPIKey: true}, APIKeys: &fakeKeys{},
		Catalog: &fakeCatalog{models: []core.Model{{ID: "gpt-6.3-astra"}, {ID: sentinel}}},
	})
	save := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	save("config.toml", request(mux, "download/codex-config").Body.Bytes())
	catalog := request(mux, "download/codex-catalog").Body.Bytes()
	save(catalogFilename(port), catalog)
	out, stderr, err := run("debug", "models")
	if err != nil {
		t.Fatalf("codex debug models: %v %s", err, stderr)
	}
	var got struct{ Models []struct{ Slug string } }
	if err := json.Unmarshal(out, &got); err != nil || len(got.Models) != 2 || got.Models[0].Slug != "gpt-6.3-astra" || got.Models[1].Slug != sentinel {
		t.Fatalf("did not parse the downloaded catalog: %v, got %d models, %s", err, len(got.Models), stderr)
	}
	t.Logf("%s parsed %s and %s", strings.TrimSpace(string(version)), got.Models[0].Slug, got.Models[1].Slug)
	// Negative control: reject the same catalog without the required shell_type.
	save(catalogFilename(port), bytes.Replace(catalog, []byte(`"shell_type": "unified_exec",`), nil, 1))
	if _, stderr, err := run("debug", "models"); err == nil || !strings.Contains(stderr, "missing field `shell_type`") {
		t.Fatalf("expected missing shell_type, got %v %s", err, stderr)
	}
	t.Log("negative control rejected: missing field shell_type")
}
