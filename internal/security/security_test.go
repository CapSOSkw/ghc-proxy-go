package security

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
)

const (
	localHost = "localhost:8318"
	origin    = "http://" + localHost
	remote    = "192.0.2.1:50001"
	refresh   = "/v1/models/full/refresh"
)

func testGuard(t *testing.T, required bool) *Guard {
	t.Helper()
	cfg := config.Default()
	cfg.Dir = t.TempDir()
	cfg.RequireAPIKey = required
	cfg.AllowedHosts = []string{"Proxy.Example", "[2001:db8::1]", ""}
	return newGuard(t, cfg)
}

func request(path string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, nil)
	r.Host = localHost
	r.RemoteAddr = "127.0.0.1:50000"
	return r
}

var next = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
})

func checkResponse(t *testing.T, g *Guard, r *http.Request, status int, code string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	g.Middleware(next).ServeHTTP(w, r)
	if w.Code != status {
		t.Errorf("%s host %q peer %q: got %d, want %d", r.URL.Path, r.Host, r.RemoteAddr, w.Code, status)
	}
	if code != "" {
		var body struct{ Error struct{ Code string } }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error.Code != code {
			t.Errorf("%s: got code %q, want %q (%v)", r.URL.Path, body.Error.Code, code, err)
		}
	}
	return w
}

func TestHostBeforeHealth(t *testing.T) {
	g := testGuard(t, true)
	hosts := []string{"LOCALHOST", "127.0.0.1:80", "[::1]:8318", "[::1]", "::1",
		"proxy.example:99", "[2001:db8::1]:90"}
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	hosts = append(hosts, net.JoinHostPort(name, "8318"))
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range addrs {
		ip, _, err := net.ParseCIDR(addr.String())
		if err != nil {
			t.Fatal(err)
		}
		hosts = append(hosts, net.JoinHostPort(ip.String(), "8318"))
	}
	r := request("/health")
	r.RemoteAddr = remote
	r.Header.Set("Origin", "https://foreign.example")
	for _, host := range hosts {
		r.Host = host
		checkResponse(t, g, r, 204, "")
	}
	for _, host := range []string{"", "localhost.other", "proxy.example.other", "localhost:bad", "foreign.example:80", "[::1]:bad", "[localhost]:80"} {
		r.Host = host
		checkResponse(t, g, r, 403, "host_not_allowed")
	}
}

func TestLoopbackBeforeBrowserAndKey(t *testing.T) {
	g := testGuard(t, true)
	for _, path := range []string{"/", "/api/auth/copilot/github/logout", "/api/client-configs/export", "/health/", refresh} {
		r := request(path)
		r.Header.Set("X-Api-Key", apiKey(t, g))
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		r.Header.Set("Origin", "http://foreign.example")
		for _, peer := range []string{remote, "[2001:db8::1]:80", "invalid"} {
			r.RemoteAddr = peer
			checkResponse(t, g, r, 403, "loopback_only")
		}
		r.Header.Del("Origin")
		r.Header.Del("X-Api-Key")
		for _, peer := range []string{"127.0.0.2:1", "[::1]:2", "[::ffff:127.0.0.1]:3"} {
			r.RemoteAddr = peer
			if path == refresh {
				checkResponse(t, g, r, 401, "local_authentication_error")
			} else {
				checkResponse(t, g, r, 204, "")
			}
		}
		r.Header.Set("Origin", origin)
		checkResponse(t, g, r, 204, "")
	}
	r := request(refresh)
	r.RemoteAddr = remote
	r.Header.Set("X-Api-Key", apiKey(t, g))
	checkResponse(t, g, r, 403, "loopback_only")
	r.URL.Path = "/v1/models/full/"
	checkResponse(t, g, r, 204, "")
}

func TestBrowserBeforeKey(t *testing.T) {
	g := testGuard(t, true)
	for _, tc := range []struct {
		name, origin, site, ref string
		remote                  bool
		status                  int
	}{
		{"local Origin", origin, "", "", false, 204},
		{"local Origin same-origin", origin, "same-origin", "", false, 204},
		{"local Origin none", origin, "none", "", false, 204},
		{"local Referer", "", "same-origin", origin + "/ui?q=1", false, 204},
		{"Referer alone", "", "", origin + "/", false, 401},
		{"direct navigation", "", "none", "", false, 401},
		{"remote Origin", origin, "", "", true, 403},
		{"remote Referer", "", "same-origin", origin + "/", true, 403},
		{"wrong scheme", "https://" + localHost, "", "", false, 403},
		{"wrong port", "http://localhost:8319", "same-origin", origin, false, 403},
		{"null", "null", "", "", false, 403},
		{"cross site", "", "cross-site", "", false, 403},
		{"same site", "", "same-site", "", false, 403},
		{"conflict", origin, "cross-site", "", false, 403},
		{"folded site", origin, "cross-site, same-origin", "", false, 403},
		{"unknown site", origin, "unknown", "", false, 403},
		{"noncanonical site", origin, "SAME-ORIGIN", "", false, 403},
		{"HTTPS Referer", "", "same-origin", "https://" + localHost + "/", false, 403},
		{"missing Referer", "", "same-origin", "", false, 403},
		{"wrong Referer", "", "same-origin", origin + "0/", false, 403},
		{"userinfo", "", "same-origin", origin + "@foreign.example/", false, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := request("/v1/messages")
			if tc.remote {
				r.RemoteAddr = remote
			}
			for name, value := range map[string]string{"Origin": tc.origin, "Sec-Fetch-Site": tc.site, "Referer": tc.ref} {
				if value != "" {
					r.Header.Set(name, value)
				}
			}
			if tc.status == 403 {
				checkResponse(t, g, r, 403, "browser_origin_rejected")
				r.Header.Set("X-Api-Key", apiKey(t, g))
				checkResponse(t, g, r, 403, "browser_origin_rejected")
			} else {
				checkResponse(t, g, r, tc.status, "")
			}
		})
	}
}

func TestAmbiguousBrowserHeaders(t *testing.T) {
	g := testGuard(t, true)
	for name, headers := range map[string]http.Header{
		"duplicate Origin":  {"Origin": {origin, origin}},
		"duplicate Referer": {"Sec-Fetch-Site": {"same-origin"}, "Referer": {origin + "/", origin + "/"}},
		"duplicate site":    {"Origin": {origin}, "Sec-Fetch-Site": {"same-origin", "none"}},
		"empty site":        {"Origin": {origin}, "Sec-Fetch-Site": {""}},
	} {
		t.Run(name, func(t *testing.T) {
			r := request("/v1/messages")
			r.Header = headers
			r.Header.Set("X-Api-Key", apiKey(t, g))
			checkResponse(t, g, r, 403, "browser_origin_rejected")
		})
	}
}

func TestCrossSiteWithKeyDisabled(t *testing.T) {
	g := testGuard(t, false)
	for _, path := range []string{"/models", "/api/auth/copilot/github/logout"} {
		r := request(path)
		checkResponse(t, g, r, 204, "")
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		checkResponse(t, g, r, 403, "browser_origin_rejected")
	}
}

func TestCheckStartup(t *testing.T) {
	g := testGuard(t, false)
	for _, host := range []string{"127.0.0.1", "127.3.4.5", "LOCALHOST", "::1", "[::1]", "::ffff:127.0.0.1"} {
		g.cfg.Host = host
		if err := g.CheckStartup(); err != nil {
			t.Errorf("%q: %v", host, err)
		}
	}
	for _, required := range []bool{false, true} {
		g := testGuard(t, required)
		for _, host := range []string{"", "0.0.0.0", "::", "192.0.2.1", "127.example.org", "proxy.example"} {
			g.cfg.Host = host
			if err := g.CheckStartup(); (err == nil) != required {
				t.Errorf("%q require_api_key=%v: %v", host, required, err)
			}
		}
	}
}

func TestIsLLMPath(t *testing.T) {
	for _, path := range []string{"/v1/", "/v1/messages", refresh, "/chat/completions", "/responses", "/responses/1", "/models", "/models/full/"} {
		if !IsLLMPath(path) {
			t.Errorf("%s needs LLM authentication", path)
		}
	}
	for _, path := range []string{"/", "/health", "/v1", "/v10/models", "/api/models", "/chat"} {
		if IsLLMPath(path) {
			t.Errorf("%s should be local-only", path)
		}
	}
}
