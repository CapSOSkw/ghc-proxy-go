package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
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
	editRoute     = "/v1/images/edits"
	msRoute       = "/v1/systemone"
	lunaRoute     = "/v1/decisions"
	msID          = "microsoft-decision-1"
	lunaID        = "gpt-6-luna-decisions"
	nativeCatalog = `{"data":[
		{"id":"gpt-image-2.5-flare","supported_endpoints":["/v1/images/generations","/v1/images/edits"]},
		{"id":"generate-only","supported_endpoints":["/v1/images/generations"]},
		{"id":"microsoft-decision-1","supported_endpoints":["/v1/systemone"]},
		{"id":"microsoft-decision-1-1","supported_endpoints":["/v1/systemone"]},
		{"id":"gpt-6-luna-decisions","supported_endpoints":["/v1/decisions"]},
		{"id":"near","supported_endpoints":["/systemone","/v1/decisions/","/images/edits"]},
		{"id":"plain","supported_endpoints":["/chat/completions"]}
	]}`
	msBody         = `{"model":"microsoft-decision-1","state":"private-state","questions":{"q0":{"type":"noul","instructions":"Is the circle blue?"}}}`
	msObjectBody   = `{"model":"microsoft-decision-1-1","state":{"shape":"circle","color":"blue"},"questions":{"q0":{"type":"noul","instructions":"Is the circle blue?","criteria":{"true":"blue","false":"not blue"}},"q1":{"type":"choice","instructions":"What color?","criteria":{"blue":null,"red":"scarlet"}},"q2":{"type":"score","instructions":"How round?","criteria":["low: flat","high"]}}}`
	lunaBody       = `{"model":"gpt-6-luna-decisions","input":"private-input","questions":[{"type":"predicate","name":"q0","instructions":"Is the circle blue?"}]}`
	lunaObjectBody = `{"model":"gpt-6-luna-decisions","input":[{"role":"user","content":[{"type":"input_json","data":{"shape":"circle","color":"blue"}}]}],"questions":[{"type":"predicate","name":"q0","instructions":"Is the circle blue?\nAnswer yes when: blue\nAnswer no when: not blue"},{"type":"choice","name":"q1","instructions":"What color?","choices":[{"value":"blue"},{"value":"red","description":"scarlet"}]},{"type":"score","name":"q2","instructions":"How round?","levels":[{"label":"low","description":"flat"},{"label":"high"}]}]}`
)

func TestNativeErrors(t *testing.T) {
	for path, body := range map[string]string{editRoute: editJSON(t), msRoute: msBody, lunaRoute: lunaBody} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				status   int
				response string
				want     int
			}{
				{307, "private-redirect", 502}, {308, "private-redirect", 502},
				{403, "private-forbidden", 403}, {429, "private-limit", 429}, {500, "private-server-error", 500},
				{200, `{"error":{"message":"private-prompt private-copilot"}}`, 502},
				{200, "private-bad-json", 502}, {200, "{}", 502}, {200, `{"x":1,"x":2}`, 502},
			} {
				var calls atomic.Int32
				app, logs := imageApp(t, true, nativeCatalog, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.Header().Set("Location", "/v1/images/generations?leak=private-redirect")
					w.Header().Set("Retry-After", "private-delay")
					w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
					if tc.status == 429 {
						w.Header().Set("Retry-After", "30")
					}
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.response)
				})
				w := imageRequest(t, app, logs, "POST", path, body, true, tc.want)
				if calls.Load() != 1 || !strings.Contains(w.Body.String(), `"error":{`) || w.Header().Get("Location") != "" ||
					tc.status == 429 && w.Header().Get("Retry-After") != "30" {
					t.Fatalf("unsafe upstream failure handling for %d", tc.status)
				}
			}
			for _, tc := range []struct {
				signedIn bool
				catalog  string
				want     int
			}{
				{false, nativeCatalog, 401}, {true, `{"data":[]}`, 502}, {true, "private-catalog-error", 502},
			} {
				app, logs := imageApp(t, tc.signedIn, tc.catalog, nil)
				imageRequest(t, app, logs, "POST", path, body, true, tc.want)
			}
		})
	}
}

func TestNativeLogin(t *testing.T) {
	for path, body := range map[string]string{editRoute: editJSON(t), msRoute: msBody, lunaRoute: lunaBody} {
		for _, phase := range []string{"upload", "token", "retry", "EOF", "cancel", "renew"} {
			t.Run(path+"/"+phase, func(t *testing.T) {
				cfg := config.Default()
				tokens := newImageLogin(t)
				switchAccount := sync.OnceFunc(func() { tokens.change("B") })
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var a, b, renewed int
				transport := routingTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					result := nativeCatalog
					status := 200
					hook := func() {}
					if r.URL.Path != "/models" {
						if r.URL.Path != path {
							t.Error("unexpected route")
						}
						switch r.Header.Get("Authorization") {
						case "Bearer A":
							a++
							if phase == "retry" || phase == "renew" {
								status = 401
							}
						case "Bearer B":
							b++
						case "Bearer A2":
							renewed++
						}
						result = `{"answers":["private-answer"]}`
						if path == editRoute {
							result = imageURLResult
						}
						if phase == "EOF" {
							hook = switchAccount
						}
						if phase == "cancel" {
							hook = cancel
						}
					}
					reader := io.MultiReader(strings.NewReader(result), imageUploadTail{strings.NewReader(""), hook})
					return &http.Response{StatusCode: status, Body: io.NopCloser(reader), Header: make(http.Header)}, nil
				})
				up := upstream.New(cfg, tokens, &http.Client{Transport: transport}, nil)
				cat := models.NewCatalog(cfg, up, nil)
				if err := cat.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				var data io.Reader = strings.NewReader(body)
				switch phase {
				case "upload":
					data = io.MultiReader(strings.NewReader(body[:1]), imageUploadTail{strings.NewReader(body[1:]), switchAccount})
				case "token":
					tokens.onToken = switchAccount
				case "retry":
					tokens.onRefresh = switchAccount
				case "renew":
					tokens.onRefresh = func() { tokens.mu.Lock(); defer tokens.mu.Unlock(); tokens.token = "A2" }
				}
				mux := http.NewServeMux()
				openai.Register(mux, core.Deps{Config: cfg, Tokens: tokens, Catalog: cat, Upstream: up})
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "POST", path, data))
				wantA := 1
				if phase == "upload" || phase == "token" {
					wantA = 0
				}
				if b != 0 || a != wantA || phase == "renew" && (renewed != 1 || w.Code != 200) ||
					phase != "renew" && (renewed != 0 || w.Code < 400 || strings.Contains(w.Body.String(), "private-")) {
					t.Fatalf("status %d, A=%d B=%d renewed=%d", w.Code, a, b, renewed)
				}
			})
		}
	}
}

func TestNativeDecisionRoutes(t *testing.T) {
	for _, tc := range []struct{ path, id, body, usage string }{
		{msRoute, msID, msBody, `{"input_tokens":9,"output_tokens":3,"cached_input_tokens":2}`},
		{msRoute, msID + "-1", msObjectBody, `{"inputTokens":9,"cachedInputTokens":2,"outputTokens":3,"reasoningTokens":1}`},
		{msRoute, msID, strings.Replace(msBody, `"private-state"`, `[{"x":1}],"extension":{"value":9007199254740993}`, 1), `{"prompt_tokens":9,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":2}}`},
		{lunaRoute, lunaID, lunaBody, `{"input_tokens":9,"output_tokens":3,"input_tokens_details":{"cached_tokens":2}}`},
		{lunaRoute, lunaID, lunaObjectBody, `{"inputTokens":9,"outputTokens":3,"cachedInputTokens":2}`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			// Synthetic response only. No assumption about provider answers.
			result := `{ "answers":["private-answer"], "usage":` + tc.usage + `,"extension":9007199254740993 }`
			var calls atomic.Int32
			app, logs := imageApp(t, true, nativeCatalog, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				got, _ := io.ReadAll(r.Body)
				if r.URL.Path != tc.path || r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" ||
					r.Header.Get("X-GitHub-Account-Type") != "" || string(got) != tc.body {
					t.Error("native route, body or headers changed")
				}
				io.WriteString(w, result)
			})
			app.Config.ModelMappings.Exact[tc.id] = "plain"
			w := nativeRequest(t, app, logs, "POST", tc.path, tc.body, "application/json; charset=utf-8", true, 200)
			rows := app.Requests.Recent(1)
			if calls.Load() != 1 || w.Body.String() != result || len(rows) != 1 || rows[0].Model != tc.id ||
				rows[0].UpstreamModel != tc.id || rows[0].Path != tc.path || rows[0].InputTokens != 9 ||
				rows[0].CachedTokens != 2 || rows[0].OutputTokens != 3 || rows[0].UpstreamStatus != 200 {
				t.Fatal("native response or usage lost")
			}
		})
	}
}

func TestNativeDecisionRejections(t *testing.T) {
	app, logs := imageApp(t, true, nativeCatalog, nil)
	app.Config.ModelMappings.Exact["alias"] = msID
	for _, id := range []string{msID, msID + "-1", lunaID} {
		for _, stream := range []bool{true, false} {
			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"max_tokens":1,"stream":%t}`, id, stream)
			for _, path := range []string{"/v1/messages", "/v1/chat/completions", "/v1/responses"} {
				imageRequest(t, app, logs, "POST", path, body, true, 400)
			}
		}
	}
	for _, id := range []string{"alias", "plain", "near", "MICROSOFT-DECISION-1", msID + " ", lunaID, flare} {
		imageRequest(t, app, logs, "POST", msRoute, strings.Replace(msBody, msID, id, 1), true, 400)
	}
	for _, id := range []string{msID, msID + "-1", "near", "plain", flare} {
		imageRequest(t, app, logs, "POST", lunaRoute, strings.Replace(lunaBody, lunaID, id, 1), true, 400)
	}
	for _, extra := range []string{`"model":"plain"`, `"Model":"plain"`, `"stream":true`, `"base_url":"https://example.invalid"`,
		`"headers":{"Authorization":"private-override"}`, `"options":{"accountType":"private-account"}`, `"api_key":"private-key"`,
		`"input":"mixed"`, `"accessToken":"private-override"`} {
		imageRequest(t, app, logs, "POST", msRoute, strings.TrimSuffix(msBody, "}")+","+extra+"}", true, 400)
	}
	for _, body := range []string{"{}", msBody + "{}", lunaBody, strings.Replace(msBody, "noul", "boolean", 1),
		strings.Replace(msBody, "private-state", " ", 1), strings.Replace(msBody, "instructions", "wrong", 1),
		strings.Replace(msObjectBody, `"blue":null,`, "", 1), strings.Replace(msObjectBody, `"low: flat","high"`, `"low"`, 1)} {
		imageRequest(t, app, logs, "POST", msRoute, body, true, 400)
	}
	for _, body := range []string{msBody, strings.Replace(lunaObjectBody, `"q2"`, `"q1"`, 1),
		strings.Replace(lunaBody, "predicate", "noul", 1), strings.Replace(lunaBody, "predicate", "choice", 1),
		strings.Replace(lunaObjectBody, "input_json", "input_image", 1)} {
		imageRequest(t, app, logs, "POST", lunaRoute, body, true, 400)
	}
	nativeRequest(t, app, logs, "POST", msRoute, msBody, "text/plain", true, 400)
	for _, path := range []string{msRoute, lunaRoute, editRoute} {
		imageRequest(t, app, logs, "POST", path, "{}", false, 401)
		imageRequest(t, app, logs, "GET", path, "", true, 405)
		imageRequest(t, app, logs, "POST", path, strings.Repeat(" ", 1025), true, 413)
		imageRequest(t, app, logs, "POST", strings.TrimPrefix(path, "/v1"), "{}", true, 404)
	}
	app.Config.MaxBodyBytes = 1 << 20
	imageRequest(t, app, logs, "POST", msRoute, msBody+strings.Repeat(" ", 262145-len(msBody)), true, 413)
}

func editMedia(t *testing.T) ([]byte, []byte) {
	t.Helper()
	var p, j bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 3, 3))
	if png.Encode(&p, img) != nil || jpeg.Encode(&j, img, nil) != nil {
		t.Fatal("cannot encode fixtures")
	}
	return p.Bytes(), j.Bytes()
}

func editForm(t *testing.T, fields [][2]string, files [][2]string) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, field := range fields {
		if err := w.WriteField(field[0], field[1]); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range files {
		p, err := w.CreateFormFile(file[0], "private-filename")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(p, file[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String(), w.FormDataContentType()
}

func TestNativeEditMultipart(t *testing.T) {
	p, j := editMedia(t)
	fields := [][2]string{{"model", flare}, {"prompt", "private-prompt"}, {"n", "1"}, {"input_fidelity", "high"}, {"stream", "false"}}
	for _, files := range [][][2]string{
		{{"image", string(j)}},
		{{"image[]", string(p)}, {"image[]", string(j)}, {"mask", string(p)}},
	} {
		body, ct := editForm(t, fields, files)
		var calls atomic.Int32
		app, logs := imageApp(t, true, nativeCatalog, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.URL.Path != editRoute || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-GitHub-Account-Type") != "" {
				t.Error("invalid edit route or headers")
			}
			type imageRef struct {
				URL string `json:"image_url"`
			}
			var got struct {
				Model, Prompt string
				Images        []imageRef
				Mask          imageRef
				N             int
				Stream        *bool
				Fidelity      string `json:"input_fidelity"`
			}
			raw, _ := io.ReadAll(r.Body)
			if json.Unmarshal(raw, &got) != nil || got.Model != flare || got.Prompt != "private-prompt" || got.N != 1 ||
				got.Stream == nil || *got.Stream || got.Fidelity != "high" || bytes.Contains(raw, []byte("private-filename")) {
				t.Error("invalid JSON conversion or leaked filename")
			}
			count := 0
			for _, item := range files {
				want := "data:" + http.DetectContentType([]byte(item[1])) + ";base64," + base64.StdEncoding.EncodeToString([]byte(item[1]))
				if item[0] == "mask" {
					if got.Mask.URL != want {
						t.Error("mask changed")
					}
				} else {
					if count >= len(got.Images) || got.Images[count].URL != want {
						t.Error("edit image bytes or order changed")
					}
					count++
				}
			}
			if len(got.Images) != count || count == 1 && got.Mask.URL != "" {
				t.Error("unexpected additional image or mask")
			}
			io.WriteString(w, imageURLResult)
		})
		app.Config.MaxBodyBytes = 1 << 20
		w := nativeRequest(t, app, logs, "POST", editRoute, body, ct, true, 200)
		if calls.Load() != 1 || w.Body.String() != imageURLResult {
			t.Fatal("edit result changed")
		}
	}
}

func editJSON(t *testing.T) string {
	p, _ := editMedia(t)
	data := base64.StdEncoding.EncodeToString(p)
	return `{"model":"` + flare + `","prompt":"private-prompt","images":[{"image_url":"data:image/png;base64,` + data + `"}],"mask":{"b64_json":"` + data + `"},"input_fidelity":"high"}`
}

func TestNativeEditJSON(t *testing.T) {
	body := editJSON(t)
	p, _ := editMedia(t)
	encoded := base64.StdEncoding.EncodeToString(p)
	result := `{"data":[{"b64_json":"` + encoded + `"}],"usage":{"input_tokens":11,"output_tokens":4}}`
	app, logs := imageApp(t, true, nativeCatalog, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != editRoute || bytes.Count(raw, []byte("data:image/png;base64,"+encoded)) != 2 ||
			bytes.Contains(raw, []byte("b64_json")) || r.Header.Get("Content-Type") != "application/json" {
			t.Error("inline request changed")
		}
		io.WriteString(w, result)
	})
	w := imageRequest(t, app, logs, "POST", editRoute, body, true, 200)
	rows := app.Requests.Recent(1)
	if w.Body.String() != result || len(rows) != 1 || rows[0].Path != editRoute || rows[0].InputTokens != 11 || rows[0].OutputTokens != 4 ||
		strings.Contains(logs.String()+fmt.Sprint(rows), encoded) {
		t.Fatal("invalid edit response, usage or history")
	}
}

func TestNativeEditLimits(t *testing.T) {
	p, _ := editMedia(t)
	encoded := base64.StdEncoding.EncodeToString(p)
	url := "data:image/png;base64," + encoded
	var calls atomic.Int32
	app, logs := imageApp(t, true, nativeCatalog, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var got struct {
			Images []struct {
				URL string `json:"image_url"`
			}
			Model, Prompt, Quality, Size string
			OutputFormat                 string `json:"output_format"`
			N                            int
			Stream                       *bool
		}
		if json.Unmarshal(raw, &got) != nil || got.Model != flare || got.Prompt != "Make it green." ||
			got.Quality != "low" || got.Size != "1024x1024" || got.OutputFormat != "png" || got.N != 1 || got.Stream == nil || *got.Stream {
			t.Error("native edit properties changed")
		}
		if len(got.Images) != 1 && len(got.Images) != 16 {
			t.Error("wrong number of images")
		}
		for _, image := range got.Images {
			if image.URL != url {
				t.Error("source image changed")
			}
		}
		io.WriteString(w, imageURLResult)
	})
	app.Config.MaxBodyBytes = 1 << 20
	const prefix = `{"model":"gpt-image-2.5-flare","prompt":"Make it green.","n":1,"output_format":"png","stream":false,"size":"1024x1024","quality":"low","images":[`
	var files [][2]string
	var refs []string
	for i := 1; i <= 17; i++ {
		files = append(files, [2]string{"image[]", string(p)})
		refs = append(refs, `{"image_url":"`+url+`"}`)
		if i != 1 && i != 16 && i != 17 {
			continue
		}
		status := 200
		if i == 17 {
			status = 400
		}
		imageRequest(t, app, logs, "POST", editRoute, prefix+strings.Join(refs, ",")+"]}", true, status)
		raw, ct := editForm(t, [][2]string{{"model", flare}, {"prompt", "Make it green."}, {"n", "1"}, {"output_format", "png"}, {"stream", "false"}, {"size", "1024x1024"}, {"quality", "low"}}, files)
		nativeRequest(t, app, logs, "POST", editRoute, raw, ct, true, status)
	}
	if calls.Load() != 4 {
		t.Fatalf("unexpected edit sends=%d", calls.Load())
	}
}

func TestNativeDecisionLimits(t *testing.T) {
	var calls atomic.Int32
	app, logs := imageApp(t, true, nativeCatalog, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"answers":["synthetic"]}`)
	})
	app.Config.MaxBodyBytes = 1 << 20
	questions := make(map[string]any)
	for i := 0; i < 33; i++ {
		questions[fmt.Sprint(i)] = map[string]any{"type": "noul", "instructions": "Is it green?"}
		if i < 31 {
			continue
		}
		body, _ := json.Marshal(map[string]any{"model": msID, "state": "x", "questions": questions})
		want := 200
		if i == 32 {
			want = 400
		}
		imageRequest(t, app, logs, "POST", msRoute, string(body), true, want)
	}
	for _, n := range []int{1, 2, 10, 11} {
		labels := make([]string, n)
		for i := range labels {
			labels[i] = fmt.Sprint(i)
		}
		data, _ := json.Marshal(labels)
		body := strings.Replace(msObjectBody, `["low: flat","high"]`, string(data), 1)
		want := 200
		if n == 1 || n == 11 {
			want = 400
		}
		imageRequest(t, app, logs, "POST", msRoute, body, true, want)
	}
	imageRequest(t, app, logs, "POST", msRoute, msBody+strings.Repeat(" ", 262144-len(msBody)), true, 200)
	for _, depth := range []int{32, 33} {
		body := strings.TrimSuffix(msBody, "}") + `,"extension":` + strings.Repeat("[", depth-1) + "0" + strings.Repeat("]", depth-1) + "}"
		want := 200
		if depth > 32 {
			want = 400
		}
		imageRequest(t, app, logs, "POST", msRoute, body, true, want)
	}
	if calls.Load() != 5 {
		t.Fatalf("unexpected decision sends=%d", calls.Load())
	}
}

func TestNativeEditFileBoundary(t *testing.T) {
	p, j := editMedia(t)
	// An ancillary PNG chunk and a JPEG APP0 thumbnail exercise metadata
	// preservation. The thumbnail's own EOI is not the outer image's EOI.
	text := []byte("Comment\x00" + strings.Repeat("x", 4096))
	chunk := binary.BigEndian.AppendUint32(nil, uint32(len(text)))
	chunk = append(chunk, "tEXt"...)
	chunk = append(chunk, text...)
	chunk = binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(chunk[4:]))
	pngMeta := bytes.Join([][]byte{p[:len(p)-12], chunk, p[len(p)-12:]}, nil)
	thumbnail := append([]byte("JFXX\x00\x10"), j...)
	app0 := binary.BigEndian.AppendUint16([]byte{0xff, 0xe0}, uint16(len(thumbnail)+2))
	jpegMeta := bytes.Join([][]byte{j[:2], app0, thumbnail, j[2:]}, nil)

	for _, media := range []struct {
		kind                 string
		plain, metadata, end []byte
	}{
		{"png", p, pngMeta, p[len(p)-12:]},
		{"jpeg", j, jpegMeta, j[len(j)-2:]},
	} {
		for _, tc := range []struct {
			name       string
			data, tail []byte
		}{
			{"plain", media.plain, nil},
			{"metadata", media.metadata, nil},
			{"one", media.plain, []byte{0}},
			{"seven", media.plain, []byte("GARBAGE")},
			{"8KiB", media.plain, make([]byte, 8192)},
			{"duplicate-end", media.plain, media.end},
			{"concatenated", media.plain, media.plain},
			{"metadata-tail", media.metadata, []byte("GARBAGE")},
		} {
			for _, encoding := range []string{"json", "multipart"} {
				t.Run(media.kind+"/"+encoding+"/"+tc.name, func(t *testing.T) {
					data := bytes.Join([][]byte{tc.data, tc.tail}, nil)
					url := "data:image/" + media.kind + ";base64," + base64.StdEncoding.EncodeToString(data)
					var calls atomic.Int32
					app, logs := imageApp(t, true, nativeCatalog, func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						raw, _ := io.ReadAll(r.Body)
						if r.URL.Path != editRoute || !bytes.Contains(raw, []byte(url)) {
							t.Error("original edit bytes changed")
						}
						io.WriteString(w, imageURLResult)
					})
					app.Config.MaxBodyBytes = 1 << 20
					body := fmt.Sprintf(`{"model":%q,"prompt":"private-prompt","images":[{"image_url":%q}]}`, flare, url)
					ct := "application/json"
					if encoding == "multipart" {
						body, ct = editForm(t, [][2]string{{"model", flare}, {"prompt", "private-prompt"}}, [][2]string{{"image", string(data)}})
					}
					wantStatus, wantCalls := 400, int32(0)
					if tc.tail == nil {
						wantStatus, wantCalls = 200, 1
					}
					defer func() {
						if calls.Load() != wantCalls {
							t.Errorf("edit sends=%d, want %d", calls.Load(), wantCalls)
						}
					}()
					nativeRequest(t, app, logs, "POST", editRoute, body, ct, true, wantStatus)
				})
			}
		}
	}
}

func TestNativeEditRejections(t *testing.T) {
	app, logs := imageApp(t, true, nativeCatalog, nil)
	app.Config.MaxBodyBytes = 1 << 20
	p, j := editMedia(t)
	body := editJSON(t)
	for _, bad := range []string{imageBody, strings.Replace(body, flare, "generate-only", 1), strings.Replace(body, flare, "near", 1),
		strings.Replace(body, "data:image/png;base64,", "https://example.invalid/", 1),
		strings.Replace(body, "image/png", "image/jpeg", 1), strings.Replace(body, "image_url", "file_id", 1),
		strings.Replace(body, "b64_json", "url", 1), strings.Replace(body, "input_fidelity", "account", 1),
		strings.Replace(body, `"images"`, `"image":"x","images"`, 1)} {
		imageRequest(t, app, logs, "POST", editRoute, bad, true, 400)
	}
	fields := [][2]string{{"model", flare}, {"prompt", "private-prompt"}}
	for _, files := range [][][2]string{nil, {{"mask", string(p)}}, {{"image", "private-fake"}}, {{"image", string(p[:len(p)-3])}},
		{{"image", string(p)}, {"mask", string(j)}}, {{"image", string(p)}, {"image[]", string(j)}},
		{{"image", string(p)}, {"mask", string(p)}, {"mask", string(p)}}, {{"image", string(j)}, {"api_key", "private-key"}}} {
		raw, ct := editForm(t, fields, files)
		nativeRequest(t, app, logs, "POST", editRoute, raw, ct, true, 400)
	}
	for _, extra := range [][2]string{{"model", flare}, {"api_key", "private-key"}, {"n", "0"}, {"stream", "true"}} {
		raw, ct := editForm(t, append(fields, extra), [][2]string{{"image", string(p)}})
		nativeRequest(t, app, logs, "POST", editRoute, raw, ct, true, 400)
	}
	nativeRequest(t, app, logs, "POST", editRoute, "bad", "multipart/form-data", true, 400)
}
