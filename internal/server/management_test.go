package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/auth"
	"github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo"
	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/reqlog"
	"github.com/CapSOSkw/ghc-proxy-go/internal/upstream"
)

type fakeAuth struct {
	st                  auth.Status
	flowCtx             context.Context
	submitted           string
	imported, loggedOut bool
	err                 error
}

func (a *fakeAuth) Status() auth.Status { return a.st }
func (a *fakeAuth) StartDeviceFlow(ctx context.Context) (auth.DeviceFlowStatus, error) {
	a.flowCtx = ctx
	a.st.DeviceFlow = auth.DeviceFlowStatus{Status: "pending", UserCode: "ABCD", VerificationURI: "https://github.com/login/device"}
	return a.st.DeviceFlow, a.err
}
func (a *fakeAuth) CancelDeviceFlow() auth.DeviceFlowStatus {
	a.st.DeviceFlow = auth.DeviceFlowStatus{Status: "idle"}
	return a.st.DeviceFlow
}
func (a *fakeAuth) Logout() error                                 { a.loggedOut = true; return a.err }
func (a *fakeAuth) SubmitToken(_ context.Context, s string) error { a.submitted = s; return a.err }
func (a *fakeAuth) ImportFromGH(context.Context) error            { a.imported = true; return a.err }

type fakeCatalog struct {
	core.Catalog
	refreshed chan struct{}
}

func (*fakeCatalog) List() []core.Model { return []core.Model{{ID: "fake"}} }
func (*fakeCatalog) LastRefresh() (time.Time, error) {
	return time.Unix(123, 0).UTC(), errors.New("catalog offline")
}
func (c *fakeCatalog) Refresh(context.Context) error { close(c.refreshed); return nil }

func testManagement(a *fakeAuth) http.Handler {
	l := reqlog.New(40) // Larger than the API limit to exercise the response cap.
	mux := http.NewServeMux()
	management{auth: a, catalog: &fakeCatalog{}, requests: l, cfg: config.Default(), lastRejection: func() *upstream.Rejection {
		return &upstream.Rejection{At: time.Unix(124, 0).UTC(), Status: 403, Path: "/responses", Kind: "rate_limited", Recovered: true}
	}}.register(mux)
	mux.HandleFunc("POST /responses", func(w http.ResponseWriter, r *http.Request) {
		core.MetaFrom(r.Context()).SetUsage(20, 30, 5)
		w.WriteHeader(201)
	})
	return noStore(l.Middleware(mux))
}

func request(t *testing.T, h http.Handler, method, path, body string, code int) string {
	t.Helper()
	w := httptest.NewRecorder()
	ctx, cancel := context.WithCancel(t.Context())
	h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body)))
	cancel()
	if w.Code != code || w.Result().Header.Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "private") {
		t.Fatalf("%s %s: %d %v %s", method, path, w.Code, w.Result().Header, w.Body.String())
	}
	return w.Body.String()
}

const authPath = "/api/auth/copilot/github/"

func TestManagementStatusAndLogin(t *testing.T) {
	expires := time.Unix(999, 0).UTC()
	a := &fakeAuth{st: auth.Status{SignedIn: true, TokenExpiresAt: &expires, AccountType: "enterprise", Source: "file", LastError: "offline"}}
	h := testManagement(a)
	post := func(action, body string, code int) string { return request(t, h, "POST", authPath+action, body, code) }
	if got := post("device-login", "", 202); !strings.Contains(got, `"user_code":"ABCD"`) || a.flowCtx.Err() != nil {
		t.Fatal("flow did not survive request", got)
	}
	status := request(t, h, "GET", "/api/providers/status", "", 200)
	for _, want := range []string{`"signed_in":true`, `"account_type":"enterprise"`, `"source":"file"`, `"last_error":"offline"`, `"token_expires_at":"1970-01-01T00:16:39Z"`, `"device_flow":{"status":"pending","user_code":"ABCD"`, `"last_rejection":{"at":"1970-01-01T00:02:04Z","path":"/responses","status":403,"kind":"rate_limited","recovered":true}`, `"models":1`, `"models_last_refresh_at":"1970-01-01T00:02:03Z"`, `"models_last_error":"catalog offline"`, `"listen":"127.0.0.1:8313"`, `"version":"` + buildinfo.Version + `"`} {
		if !strings.Contains(status, want) {
			t.Errorf("missing %s in %s", want, status)
		}
	}
	if strings.Contains(status, "device_code") {
		t.Fatal("private device code exposed")
	}
	health := request(t, h, "GET", "/health", "", 200)
	if !strings.Contains(health, `"signed_in":true`) || strings.Contains(health, "ABCD") {
		t.Fatal(health)
	}
	if got := post("cancel", "", 200); !strings.Contains(got, `"status":"idle"`) || a.st.DeviceFlow.Status != "idle" {
		t.Fatal(got)
	}
	post("token", `{"token":" private "}`, 200)
	post("import-gh", "", 200)
	post("logout", "", 200)
	if a.submitted != "private" || !a.imported || !a.loggedOut {
		t.Fatal("wrong auth calls")
	}
}

func TestManagementErrors(t *testing.T) {
	a := &fakeAuth{err: errors.New("private upstream details")}
	h := testManagement(a)
	for _, body := range []string{`{}`, `null`, `{"token":123}`, `{"token":" "}`, `{"token":"private"}{}`, `{"token":"` + strings.Repeat("a", 16384) + `"}`} {
		request(t, h, "POST", authPath+"token", body, 400)
	}
	if a.submitted != "" {
		t.Fatal("invalid input submitted")
	}
	for path, code := range map[string]int{"token": 400, "device-login": 502, "logout": 500, "import-gh": 502} {
		request(t, h, "POST", authPath+path, `{"token":"private"}`, code)
		request(t, h, "GET", authPath+path, "", 405)
	}
	if a.submitted != "private" {
		t.Fatal("valid input not submitted")
	}
}

func TestManagementRecent(t *testing.T) {
	h := testManagement(&fakeAuth{})
	const path = "/api/requests/recent"
	if got := request(t, h, "GET", path, "", 200); got != "[]" {
		t.Fatal(got)
	}
	for range 35 {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/responses", nil))
	}
	for suffix, n := range map[string]int{"": 30, "?limit=1": 1, "?limit=30": 30, "?limit=999999": 30} {
		body := request(t, h, "GET", path+suffix, "", 200)
		var rows []core.RequestRecord
		if json.Unmarshal([]byte(body), &rows) != nil || len(rows) != n || rows[0].Status != 201 || rows[0].OutputTokens != 30 {
			t.Fatal(body)
		}
	}
	for _, v := range []string{"0", "-1", "abc"} {
		request(t, h, "GET", path+"?limit="+v, "", 400)
	}
}

func TestBusyPort(t *testing.T) {
	cfg := config.Default()
	cfg.Port = 0
	ln, err := listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg.Port = ln.Addr().(*net.TCPAddr).Port
	other, err := listen(cfg)
	if other != nil {
		other.Close()
		t.Fatal("silently changed port")
	}
	if err == nil || !strings.Contains(err.Error(), "--port") {
		t.Fatal(err)
	}
}

func TestStartupRefreshAndWebUIAddress(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var buf bytes.Buffer
	cat := &fakeCatalog{refreshed: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, ln, testManagement(&fakeAuth{}), cat, slog.New(slog.NewTextHandler(&buf, nil)), nil, nil)
	}()
	select {
	case <-cat.refreshed:
	case <-ctx.Done():
		t.Fatal("no startup refresh")
	}
	url := "http://" + ln.Addr().String() + "/"
	req, err := http.NewRequestWithContext(ctx, "GET", url+"health", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	cancel()
	if err := <-done; err != nil || resp.StatusCode != 200 || !strings.Contains(buf.String(), "webui="+url) {
		t.Errorf("err=%v status=%d log=%s", err, resp.StatusCode, buf.String())
	}
}

func TestManagementUpstreamProxy(t *testing.T) {
	cfg := config.Default()
	cfg.Dir = t.TempDir()
	closed := 0
	mux := http.NewServeMux()
	management{auth: &fakeAuth{}, catalog: &fakeCatalog{}, requests: reqlog.New(1), cfg: cfg, proxy: upstream.NewProxy(cfg),
		closeIdle: func() { closed++ }, lastRejection: func() *upstream.Rejection { return nil }}.register(mux)
	h := noStore(mux)
	const path = "/api/upstream-proxy"
	if got := request(t, h, "GET", path, "", 200); !strings.Contains(got, `"enabled":false`) || !strings.Contains(got, `"url":""`) {
		t.Fatal(got)
	}
	got := request(t, h, "PUT", path, `{"enabled":true,"url":" http://127.0.0.1:10808 "}`, 200)
	saved, err := config.Load(cfg.Dir)
	if !strings.Contains(got, `"enabled":true`) || closed != 1 || err != nil || !saved.UpstreamProxyOn() || saved.UpstreamProxy != "http://127.0.0.1:10808" {
		t.Fatalf("got %s closed=%d saved=%+v err=%v", got, closed, saved, err)
	}
	for _, body := range []string{`{}`, `null`, `{"enabled":true}`, `{"enabled":true,"url":""}`, `{"enabled":false,"url":"ftp://proxy"}`} {
		request(t, h, "PUT", path, body, 400)
	}
	if got := request(t, h, "GET", path, "", 200); closed != 1 || !strings.Contains(got, `"url":"http://127.0.0.1:10808"`) {
		t.Fatalf("rejected update changed state: %s closed=%d", got, closed)
	}
	request(t, h, "PUT", path, `{"enabled":false,"url":"http://127.0.0.1:10808"}`, 200)
	if saved, _ := config.Load(cfg.Dir); saved.UpstreamProxyOn() || closed != 2 {
		t.Fatalf("turning off: on=%v closed=%d", saved.UpstreamProxyOn(), closed)
	}
	if err := os.Remove(filepath.Join(cfg.Dir, config.ConfigFileName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(cfg.Dir, config.ConfigFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := request(t, h, "PUT", path, `{"enabled":true,"url":"http://127.0.0.1:10808"}`, 500); strings.Contains(got, cfg.Dir) || closed != 2 {
		t.Fatalf("save failure: %s closed=%d", got, closed)
	}
}
