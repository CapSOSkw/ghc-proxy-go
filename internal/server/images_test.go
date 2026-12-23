package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/models"
	"github.com/CapSOSkw/ghc-proxy-go/internal/openai"
	"github.com/CapSOSkw/ghc-proxy-go/internal/upstream"
)

const (
	generate     = "/v1/images/generations"
	flare        = "gpt-image-2.5-flare"
	imageBody    = `{"model":"` + flare + `","prompt":"private-prompt","size":"1024x1024","n":1,"quality":"high","response_format":"b64_json","output_format":"png","background":"auto"}`
	imageCatalog = `{"data":[{"id":"` + flare + `","supported_endpoints":["/v1/images/generations","/v1/images/edits"]}]}`
)

func imageApp(t *testing.T, signedIn bool, catalog string, generation http.HandlerFunc) (*App, *bytes.Buffer) {
	t.Helper()
	t.Setenv(config.EnvGitHubToken, "")
	if signedIn {
		t.Setenv(config.EnvGitHubToken, "private-github")
	}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/copilot_internal/v2/token" {
			if !signedIn || r.Header.Get("Authorization") != "token private-github" {
				t.Error("unexpected token exchange")
			}
			io.WriteString(w, `{"token":"private-copilot","refresh_in":3600}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer private-copilot" || r.Header.Get("X-Api-Key") != "" ||
			r.Header.Get("Cookie") != "" || r.URL.RawQuery != "" {
			t.Error("unexpected Copilot authorization, client headers or query")
		}
		switch r.URL.Path {
		case "/models":
			io.WriteString(w, catalog)
		case generate, "/v1/images/edits", "/v1/systemone", "/v1/decisions":
			if generation != nil {
				generation(w, r)
				return
			}
			fallthrough
		default:
			t.Error("unexpected upstream call")
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(fake.Close)
	cfg := config.Default()
	cfg.Dir, cfg.MaxBodyBytes = t.TempDir(), 1024
	cfg.GitHubBaseURL, cfg.GitHubAPIBaseURL, cfg.CopilotAPIBase = fake.URL, fake.URL, fake.URL
	cfg.ModelMappings.Exact[flare] = "other"
	var logs bytes.Buffer
	app, err := New(cfg, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return app, &logs
}

func imageRequest(t *testing.T, app *App, logs *bytes.Buffer, method, path, body string, auth bool, want int) *httptest.ResponseRecorder {
	t.Helper()
	return nativeRequest(t, app, logs, method, path, body, "application/json", auth, want)
}

func nativeRequest(t *testing.T, app *App, logs *bytes.Buffer, method, path, body, contentType string, auth bool, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, "http://127.0.0.1"+path+"?q=private-query", strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("X-GitHub-Account-Type", "private-override")
	r.Header.Set("Cookie", "private-cookie")
	key, err := app.Guard.APIKey()
	if err != nil || key == "" {
		t.Fatal("missing isolated local key")
	}
	if auth {
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("X-Api-Key", key)
	}
	w := httptest.NewRecorder()
	app.Handler.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("HTTP %d, want %d", w.Code, want)
	}
	history, err := json.Marshal(app.Requests.Recent(30))
	if err != nil {
		t.Fatal(err)
	}
	output := logs.String() + string(history) + fmt.Sprint(w.Header())
	if want >= 400 {
		output += w.Body.String()
	}
	if strings.Contains(output, "private-") || strings.Contains(output, key) {
		t.Fatal("sensitive data in logs, history, headers or error")
	}
	return w
}

func TestImageGeneration(t *testing.T) {
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(pngData.Bytes())
	result := `{"created":123,"data":[{"b64_json":"` + encoded + `","revised_prompt":"private-revision"}],
		"usage":{"input_tokens":7,"input_tokens_details":{"cached_tokens":3},"output_tokens":12,"total_tokens":19}}`
	var calls atomic.Int32
	app, logs := imageApp(t, true, imageCatalog, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var got, want map[string]any
		if r.Method != "POST" || r.Header.Get("X-Initiator") != "user" || r.Header.Get("Content-Type") != "application/json" ||
			json.NewDecoder(r.Body).Decode(&got) != nil || json.Unmarshal([]byte(imageBody), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Error("wrong image generation request")
		}
		io.WriteString(w, result)
	})
	w := imageRequest(t, app, logs, "POST", generate, imageBody, true, 200)
	var response struct {
		Data []struct {
			PNG []byte `json:"b64_json"`
		}
	}
	if calls.Load() != 1 || w.Header().Get("Content-Type") != "application/json" || w.Body.String() != result ||
		json.Unmarshal(w.Body.Bytes(), &response) != nil || len(response.Data) != 1 {
		t.Fatal("unexpected image response")
	}
	img, err := png.Decode(bytes.NewReader(response.Data[0].PNG))
	if err != nil || img.Bounds() != image.Rect(0, 0, 2, 3) {
		t.Fatal("invalid returned PNG")
	}
	rows := app.Requests.Recent(1)
	if len(rows) != 1 || rows[0].Path != generate || rows[0].Model != flare || rows[0].UpstreamModel != flare ||
		rows[0].InputTokens != 7 || rows[0].CachedTokens != 3 || rows[0].OutputTokens != 12 ||
		rows[0].Status != 200 || rows[0].UpstreamStatus != 200 || rows[0].Stream || rows[0].Error != "" {
		t.Fatal("missing image metadata")
	}
	if strings.Contains(logs.String()+fmt.Sprint(rows), encoded) {
		t.Fatal("image payload in logs or history")
	}
}

func TestImageGenerationCatalogRouting(t *testing.T) {
	const catalog = `{"data":[
		{"id":"canvas-a","supported_endpoints":["/v1/images/generations"]},
		{"id":"canvas-b","supported_endpoints":["/v1/images/edits","/v1/images/generations"]},
		{"id":"canvas-c","supported_endpoints":["/v1/images/edits"]},
		{"id":"canvas-d","supported_endpoints":["/images/generations","/v1/images/generations/"]},
		{"id":"canvas-e","supported_endpoints":["/chat/completions","/v1/responses"]},
		{"id":"canvas-f"}
	]}`
	var mu sync.Mutex
	var forwarded []string
	app, logs := imageApp(t, true, catalog, func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Model, Prompt string }
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Prompt != "private-prompt" {
			t.Error("incorrect generation body")
		}
		mu.Lock()
		forwarded = append(forwarded, req.Model)
		mu.Unlock()
		io.WriteString(w, `{"data":[{"url":"https://example.invalid/image?sig=private-signature"}]}`)
	})
	app.Config.ModelMappings.Prefix["canvas-"] = "canvas-a"
	for _, id := range []string{"canvas-a", "canvas-b"} {
		body := `{"model":"` + id + `","prompt":"private-prompt"}`
		imageRequest(t, app, logs, "POST", generate, body, true, 200)
		rows := app.Requests.Recent(1)
		if len(rows) != 1 || rows[0].Model != id || rows[0].UpstreamModel != id {
			t.Fatalf("incorrect request history for %s", id)
		}
		for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
			imageRequest(t, app, logs, "POST", path, body, true, 400)
		}
		for _, stream := range []bool{false, true} {
			messages := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"private-prompt"}],"max_tokens":1,"stream":%t}`, id, stream)
			imageRequest(t, app, logs, "POST", "/v1/messages", messages, true, 400)
		}
	}
	for _, id := range []string{"canvas-c", "canvas-d", "canvas-e", "canvas-f", "canvas-alias", "CANVAS-A", "canvas-a "} {
		body := `{"model":"` + id + `","prompt":"private-prompt"}`
		w := imageRequest(t, app, logs, "POST", generate, body, true, 400)
		if !strings.Contains(w.Body.String(), `"code":"unsupported_model"`) {
			t.Errorf("unexpected rejection for %q", id)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(forwarded, []string{"canvas-a", "canvas-b"}) {
		t.Error("generation did not forward exactly the two advertised models")
	}
}

func TestImageGenerationRejectedLocally(t *testing.T) {
	app, logs := imageApp(t, true, imageCatalog, nil)
	imageRequest(t, app, logs, "POST", generate, imageBody, false, 401)
	imageRequest(t, app, logs, "GET", generate, "", true, 405)
	for _, path := range []string{"/images/generations", "/images/edits"} {
		imageRequest(t, app, logs, "POST", path, imageBody, true, 404)
	}
	for _, body := range []string{
		`{`, `{}`, imageBody + `{}`, `{"model":"private-model","prompt":"private-prompt"}`,
		`{"model":"` + flare + `"}`, `{"model":"` + flare + `","prompt":" "}`,
		`{"model":"` + flare + `","prompt":123}`,
		strings.Replace(imageBody, `"n":1`, `"n":0`, 1),
		strings.Replace(imageBody, `"n":1`, `"n":1.5`, 1),
		strings.Replace(imageBody, `"n":1`, `"stream":true`, 1),
		strings.Replace(imageBody, `"n":1`, `"image":"private-image"`, 1),
		strings.Replace(imageBody, `"b64_json"`, `"private-format"`, 1),
	} {
		imageRequest(t, app, logs, "POST", generate, body, true, 400)
	}
	imageRequest(t, app, logs, "POST", generate, imageBody+strings.Repeat(" ", 1024), true, 413)
	for _, tc := range []struct {
		name, catalog string
		signedIn      bool
		status        int
	}{
		{"signed out", imageCatalog, false, 401},
		{"empty catalog", `{"data":[]}`, true, 502},
		{"unavailable", `private-failure`, true, 502},
		{"edits only", `{"data":[{"id":"` + flare + `","supported_endpoints":["/v1/images/edits"]}]}`, true, 400},
		{"no substitution", strings.Replace(imageCatalog, flare, "other", 1), true, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, logs := imageApp(t, tc.signedIn, tc.catalog, nil)
			imageRequest(t, app, logs, "POST", generate, imageBody, true, tc.status)
		})
	}
}

func TestImageGenerationUpstream(t *testing.T) {
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 3, 2)), nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   int
	}{
		{"denied", 403, `{"error":{"message":"private-prompt private-copilot"}}`, 403},
		{"rate limited", 429, "private-github", 429},
		{"error in success", 200, `{"error":"private-prompt","data":[{"url":"private-url"}]}`, 502},
		{"malformed", 200, "private-prompt", 502},
		{"empty item", 200, `{"data":[{}]}`, 502},
		{"not an image", 200, `{"data":[{"b64_json":"YWJj"}]}`, 502},
		{"truncated PNG", 200, `{"data":[{"b64_json":"iVBORw0KGgo="}]}`, 502},
		{"invalid encoding", 200, `{"data":[{"b64_json":"%%%"}]}`, 502},
		{"not a URL", 200, `{"data":[{"url":"private-not-an-image"}]}`, 502},
		{"HTTP", 200, `{"data":[{"url":"http://example.invalid/a"}]}`, 502},
		{"missing host", 200, `{"data":[{"url":"https:///foo"}]}`, 502},
		{"userinfo", 200, `{"data":[{"url":"https://private-name@example.invalid/a"}]}`, 502},
		{"mixed", 200, `{"data":[{"url":"https://example.invalid/a","b64_json":"YWJj"}]}`, 502},
		{"JPEG", 200, `{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(jpg.Bytes()) + `"}]}`, 200},
		{"WebP", 200, `{"data":[{"b64_json":"UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA"}]}`, 200},
		{"url", 200, `{"created":123,"data":[{"url":"https://example.invalid/image.png"}]}`, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, logs := imageApp(t, true, imageCatalog, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
				w.Header().Set("Retry-After", "private-prompt")
				if tc.status == 429 {
					w.Header().Set("Retry-After", "90")
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			body := strings.Replace(imageBody, "b64_json", "url", 1)
			w := imageRequest(t, app, logs, "POST", generate, body, true, tc.want)
			if tc.want == 200 && w.Body.String() != tc.body || tc.want >= 400 && !strings.Contains(w.Body.String(), `"error":{`) {
				t.Fatal("unexpected success or error envelope")
			}
			if tc.want == 429 && (w.Header().Get("Retry-After") != "90" || w.Header().Get("X-Should-Retry") != "false") {
				t.Fatal("missing retry policy")
			}
		})
	}
}

const imageURLResult = `{"data":[{"url":"https://example.invalid/image.png?sig=123"}]}`

func TestImageGenerationMinimalBearer(t *testing.T) {
	const body = `{"model":"` + flare + `","prompt":"private-prompt","size":"1024x1024"}`
	app, _ := imageApp(t, true, imageCatalog, func(w http.ResponseWriter, r *http.Request) {
		var got, want map[string]string
		if json.NewDecoder(r.Body).Decode(&got) != nil || json.Unmarshal([]byte(body), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Error("minimal request changed")
		}
		io.WriteString(w, imageURLResult)
	})
	key, err := app.Guard.APIKey()
	if err != nil || key == "" {
		t.Fatal("missing isolated local key")
	}
	r := httptest.NewRequest("POST", "http://127.0.0.1"+generate, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	app.Handler.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != imageURLResult {
		t.Fatalf("minimal bearer generation returned %d", w.Code)
	}
}

func TestImageGenerationRedirect(t *testing.T) {
	for _, status := range []int{307, 308} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var edits atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case generate:
					http.Redirect(w, r, "/v1/images/edits", status)
				case "/chat/completions":
					http.Redirect(w, r, "/chat/target", status)
				case "/chat/target":
					io.WriteString(w, "{}")
				case "/v1/images/edits":
					edits.Add(1)
					io.WriteString(w, imageURLResult)
				default:
					t.Error("unexpected path")
				}
			}))
			defer fake.Close()
			cfg := config.Default()
			cfg.CopilotAPIBase = fake.URL
			up := upstream.New(cfg, newImageLogin(t), upstream.NewHTTPClient(cfg, nil), nil)
			post := func(path string) int {
				resp, err := up.Do(t.Context(), core.UpstreamRequest{Method: "POST", Path: path, Body: []byte(imageBody)})
				if err != nil {
					t.Fatal("request failed")
				}
				resp.Body.Close()
				return resp.StatusCode
			}
			if got := post(generate); got != status || edits.Load() != 0 {
				t.Fatalf("status %d, redirected requests %d", got, edits.Load())
			}
			if post("/chat/completions") != 200 || edits.Load() != 0 {
				t.Error("unrelated redirect behavior changed")
			}
		})
	}
}

// Model the manager's synchronous cancellation at login change. Token and
// refresh hooks allow a switch after catalog lookup, before either send.
type imageLogin struct {
	mu                 sync.Mutex
	login              context.Context
	cancel             context.CancelFunc
	token              string
	onToken, onRefresh func()
}

func newImageLogin(t *testing.T) *imageLogin {
	l := &imageLogin{}
	l.change("A")
	t.Cleanup(func() { l.cancel() })
	return l
}

func (l *imageLogin) change(token string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cancel != nil {
		l.cancel()
	}
	l.login, l.cancel = context.WithCancel(context.Background())
	l.token = token
}

func (l *imageLogin) LoginContext() context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.login
}

func (l *imageLogin) Token(context.Context) (core.CopilotToken, error) {
	if l.onToken != nil {
		l.onToken()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return core.CopilotToken{Value: l.token}, nil
}

func (l *imageLogin) RefreshAfterRejection(ctx context.Context, _ core.CopilotToken) (core.CopilotToken, error) {
	if l.onRefresh != nil {
		l.onRefresh()
	}
	return l.Token(ctx)
}

// Run the hook after the handler consumes the first chunk, before EOF.
type imageUploadTail struct {
	io.Reader
	start func()
}

func (tail imageUploadTail) Read(p []byte) (int, error) {
	tail.start()
	return tail.Reader.Read(p)
}

type imageResultUpstream struct {
	*imageLogin
	atEOF func()
	calls int
}

func (u *imageResultUpstream) Do(_ context.Context, r core.UpstreamRequest) (*http.Response, error) {
	var body io.Reader = strings.NewReader(imageCatalog)
	if r.Path == generate {
		u.calls++
		body = io.MultiReader(strings.NewReader(imageURLResult), imageUploadTail{
			Reader: strings.NewReader(""), start: u.atEOF,
		})
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(body)}, nil
}

type imageResultWriter struct {
	*httptest.ResponseRecorder
	beforeHeader func()
}

func (w imageResultWriter) Header() http.Header {
	w.beforeHeader()
	return w.ResponseRecorder.Header()
}

func TestImageGenerationBeforeCommit(t *testing.T) {
	for _, when := range []string{"EOF", "headers"} {
		for _, action := range []string{"cancel", "switch", "renew"} {
			t.Run(when+"/"+action, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				up := &imageResultUpstream{imageLogin: newImageLogin(t), atEOF: func() {}}
				w := imageResultWriter{httptest.NewRecorder(), func() {}}
				hook := sync.OnceFunc(func() {
					switch action {
					case "cancel":
						cancel()
					case "switch":
						up.change("B")
					case "renew":
						up.mu.Lock()
						up.token = "A2"
						up.mu.Unlock()
					}
				})
				if when == "EOF" {
					up.atEOF = hook
				} else {
					w.beforeHeader = hook
				}
				cfg := config.Default()
				mux := http.NewServeMux()
				openai.Register(mux, core.Deps{Config: cfg, Tokens: up, Catalog: models.NewCatalog(cfg, up, nil), Upstream: up})
				mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "POST", generate, strings.NewReader(imageBody)))
				if up.calls != 1 {
					t.Fatalf("generation calls=%d", up.calls)
				}
				if action == "renew" {
					if w.Code != 200 || w.Body.String() != imageURLResult {
						t.Errorf("renewal lost successful response, status=%d", w.Code)
					}
				} else if w.Code < 400 || (action == "switch" && w.Code != 401) || strings.Contains(w.Body.String(), "example.invalid") {
					t.Errorf("invalidated result not withheld, status=%d", w.Code)
				}
			})
		}
	}
}

func TestImageGenerationLogin(t *testing.T) {
	for _, phase := range []string{
		"failed refresh", "recovered refresh", "blocked refresh", "old refresh completes late",
		"switch during upload", "cancel during upload", "renew during upload",
		"first token", "retry token", "same login retry",
	} {
		t.Run(phase, func(t *testing.T) {
			var sendsA, sendsB, renewed, loadsB atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				account := r.Header.Get("Authorization")
				switch r.URL.Path {
				case "/models":
					if (account == "Bearer A" && phase == "old refresh completes late") || (account == "Bearer B" && phase == "blocked refresh") {
						close(started)
						<-release
					}
					if account == "Bearer B" && phase != "switch during upload" {
						loadsB.Add(1)
						if phase == "failed refresh" || (phase == "recovered refresh" && loadsB.Load() == 1) {
							w.WriteHeader(503)
							return
						}
						if phase != "recovered refresh" {
							io.WriteString(w, `{"data":[{"id":"`+flare+`","supported_endpoints":["/v1/images/edits"]}]}`)
							return
						}
					}
					io.WriteString(w, imageCatalog)
				case generate:
					switch account {
					case "Bearer A":
						sendsA.Add(1)
						w.WriteHeader(401)
						return
					case "Bearer B":
						sendsB.Add(1)
					case "Bearer A2":
						renewed.Add(1)
					default:
						t.Error("unexpected account")
					}
					io.WriteString(w, imageURLResult)
				default:
					t.Error("unexpected path")
				}
			}))
			defer fake.Close()
			defer unblock()
			cfg := config.Default()
			cfg.CopilotAPIBase = fake.URL
			tokens := newImageLogin(t)
			up := upstream.New(cfg, tokens, upstream.NewHTTPClient(cfg, nil), nil)
			cat := models.NewCatalog(cfg, up, nil)
			mux := http.NewServeMux()
			openai.Register(mux, core.Deps{Config: cfg, Tokens: tokens, Catalog: cat, Upstream: up})
			done := make(chan error, 1)
			refresh := func() {
				go func() { done <- cat.Refresh(t.Context()) }()
				<-started
			}
			if phase == "old refresh completes late" {
				refresh()
				tokens.change("B")
				unblock()
				if err := <-done; err != context.Canceled {
					t.Fatalf("obsolete refresh returned %v", err)
				}
			} else if err := cat.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			renew := func() {
				tokens.mu.Lock()
				defer tokens.mu.Unlock()
				tokens.token = "A2"
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var duringUpload func()
			switch phase {
			case "failed refresh", "recovered refresh":
				tokens.change("B")
				if cat.Refresh(t.Context()) == nil {
					t.Fatal("expected failed refresh")
				}
			case "blocked refresh":
				tokens.change("B")
				refresh()
				// The request will wait for B's catalog now. Release it during
				// upload, after checking that A is already invisible.
				duringUpload = func() {
					if len(cat.List()) != 0 {
						t.Error("old catalog visible while new refresh is blocked")
					}
					unblock()
				}
			case "switch during upload":
				duringUpload = func() {
					tokens.change("B")
					// B also advertises this exact model and generation path.
					if err := cat.Refresh(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
			case "cancel during upload":
				duringUpload = cancel
			case "renew during upload":
				duringUpload = renew
			case "first token":
				tokens.onToken = func() { tokens.change("B") }
			case "retry token":
				tokens.onRefresh = func() { tokens.change("B") }
			case "same login retry":
				tokens.onRefresh = renew
			}
			var body io.Reader = strings.NewReader(imageBody)
			if duringUpload != nil {
				body = io.MultiReader(strings.NewReader(imageBody[:1]), imageUploadTail{
					Reader: strings.NewReader(imageBody[1:]), start: sync.OnceFunc(duringUpload),
				})
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "POST", generate, body))
			if phase == "blocked refresh" {
				unblock()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			switch phase {
			case "recovered refresh":
				if loadsB.Load() != 2 || w.Code != 200 || w.Body.String() != imageURLResult ||
					sendsB.Load() != 1 || sendsA.Load() != 0 || renewed.Load() != 0 {
					t.Errorf("new login recovery: loads=%d status=%d sends=%d", loadsB.Load(), w.Code, sendsB.Load())
				}
				return
			case "failed refresh":
				if loadsB.Load() != 2 || w.Code != 502 {
					t.Errorf("new login retry: loads=%d status=%d", loadsB.Load(), w.Code)
				}
			case "old refresh completes late", "blocked refresh":
				if loadsB.Load() != 1 || w.Code != 400 {
					t.Errorf("edits-only catalog: loads=%d status=%d", loadsB.Load(), w.Code)
				}
			}
			if sendsB.Load() != 0 {
				t.Fatalf("new account received %d generation requests", sendsB.Load())
			}
			var wantA, wantRenewed int32
			if phase == "same login retry" || phase == "retry token" {
				wantA = 1
			}
			if phase == "same login retry" || phase == "renew during upload" {
				wantRenewed = 1
				if w.Code != 200 {
					t.Errorf("same-login renewal returned %d", w.Code)
				}
			} else if w.Code < 400 {
				t.Errorf("expected rejection, got %d", w.Code)
			}
			if sendsA.Load() != wantA || renewed.Load() != wantRenewed {
				t.Errorf("original and renewed calls = %d, %d, want %d, %d", sendsA.Load(), renewed.Load(), wantA, wantRenewed)
			}
			if phase == "switch during upload" && (w.Code != 401 || !strings.Contains(w.Body.String(), `"code":"not_signed_in"`)) {
				t.Error("login change must reject the old upload as unauthenticated")
			}
		})
	}
}
