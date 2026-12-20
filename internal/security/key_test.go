package security

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
)

func newGuard(t *testing.T, cfg *config.Config) *Guard {
	t.Helper()
	g, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func apiKey(t *testing.T, g *Guard) string {
	t.Helper()
	key, err := g.APIKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestAPIKeyLifecycle(t *testing.T) {
	cfg := config.Default()
	cfg.Dir = t.TempDir()
	path := cfg.Path(config.APIKeyFileName)
	cfg.RequireAPIKey = false
	if got := apiKey(t, newGuard(t, cfg)); got != "" {
		t.Fatal("unexpected key when disabled")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("disabled key file: %v", err)
	}
	cfg.RequireAPIKey = true
	key := apiKey(t, newGuard(t, cfg))
	if !regexp.MustCompile("^[0-9a-f]{64}$").MatchString(key) {
		t.Fatal("expected 32 bytes in lowercase hex")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != key {
		t.Fatalf("generated key not persisted: %v", err)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("key file permissions: %v, %v", info, err)
	}
	if apiKey(t, newGuard(t, cfg)) != key {
		t.Fatal("restart replaced the generated key")
	}
	cfg.Dir = t.TempDir()
	if apiKey(t, newGuard(t, cfg)) == key {
		t.Fatal("two installations generated the same key")
	}
}

func TestExistingKey(t *testing.T) {
	cfg := config.Default()
	cfg.Dir = t.TempDir()
	path := cfg.Path(config.APIKeyFileName)
	for _, contents := range []string{strings.Repeat("ab", 32) + "\r\n", "  \n"} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, required := range []bool{true, false} {
			cfg.RequireAPIKey = required
			g, err := New(cfg, nil)
			want := strings.TrimSpace(contents)
			if required && want == "" {
				if err == nil {
					t.Fatal("empty existing key accepted")
				}
			} else if err != nil || apiKey(t, g) != want {
				t.Fatalf("existing key not loaded: %v", err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != contents {
				t.Fatalf("existing key file changed: %v", err)
			}
		}
	}
}

func TestConcurrentKeyCreation(t *testing.T) {
	cfg := config.Default()
	cfg.Dir = t.TempDir()
	path := cfg.Path(config.APIKeyFileName)
	var wg sync.WaitGroup
	start := make(chan struct{})
	var keys [12]string
	for i := range keys {
		wg.Go(func() {
			<-start
			key, err := loadKey(path, true)
			if err != nil {
				t.Error(err)
			}
			keys[i] = key
		})
	}
	close(start)
	wg.Wait()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if key == "" || key != string(data) {
			t.Fatal("concurrent startup returned a different key")
		}
	}
	if entries, err := os.ReadDir(cfg.Dir); err != nil || len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v, %v", entries, err)
	}
}

func TestKeyPriority(t *testing.T) {
	g := testGuard(t, true)
	key := apiKey(t, g)
	wrong := key[:len(key)-1] + "x"
	for _, tc := range []struct {
		auth, api, goog string
		status          int
	}{
		{"bEaReR   " + key, "wrong", "wrong", 204},
		{"Bearer " + wrong, key, key, 401},
		{"Bearer   ", key, key, 401},
		{"Bearer", key, key, 401},
		{"Basic ignored", key, "wrong", 204},
		{"", "wrong", key, 401},
		{"", "", key, 204},
		{"", "", "", 401},
	} {
		r := request("/responses")
		for name, value := range map[string]string{"Authorization": tc.auth, "X-Api-Key": tc.api, "X-Goog-Api-Key": tc.goog} {
			if value != "" {
				r.Header.Set(name, value)
			}
		}
		checkResponse(t, g, r, tc.status, "")
	}
}

func TestBlankAPIKeyDoesNotFallBack(t *testing.T) {
	g := testGuard(t, true)
	for _, blank := range []string{"", " \t "} {
		r := request("/responses")
		r.Header.Set("X-Api-Key", blank)
		r.Header.Set("X-Goog-Api-Key", apiKey(t, g))
		checkResponse(t, g, r, 401, "local_authentication_error")
	}
}

func TestEmptyBearerOverHTTP(t *testing.T) {
	g := testGuard(t, true)
	s := httptest.NewServer(g.Middleware(next))
	defer s.Close()
	r, err := http.NewRequest(http.MethodGet, s.URL+"/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer   ")
	r.Header.Set("X-Api-Key", apiKey(t, g))
	resp, err := s.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("empty Bearer fell back to X-Api-Key: %v", resp.Status)
	}
}

func TestUnauthorizedEnvelopes(t *testing.T) {
	g := testGuard(t, true)
	for path, wantType := range map[string]string{
		"/v1/messages": "error", "/v1/messages/count_tokens": "error", "/v1/messages-extra": "error",
		"/v1/chat/completions": "", "/responses": "", "/models": "",
	} {
		r := request(path)
		r.Header.Set("Authorization", "Bearer bogus-secret")
		w := checkResponse(t, g, r, 401, "local_authentication_error")
		var body struct {
			Type  string
			Error struct{ Type, Message string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Type != wantType ||
			body.Error.Type != "authentication_error" || body.Error.Message == "" {
			t.Errorf("%s: wrong authentication envelope", path)
		}
		if strings.Contains(w.Body.String(), "bogus-secret") || strings.Contains(w.Body.String(), apiKey(t, g)) {
			t.Error("key disclosed in error")
		}
	}
}
