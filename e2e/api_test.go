package e2e

import (
	"encoding/json"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const authRoot = "/api/auth/copilot/github/"

type providerStatus struct {
	SignedIn   bool   `json:"signed_in"`
	NeedsLogin bool   `json:"needs_sign_in"`
	Source     string `json:"source"`
	Models     int    `json:"models"`
	Listen     string `json:"listen"`
	DeviceFlow struct {
		Status  string
		User    string `json:"user_code"`
		Verify  string `json:"verification_uri"`
		Expires string `json:"expires_at"`
	} `json:"device_flow"`
}

type modelList struct {
	Object string
	Data   []struct{ ID, Provider, Object, Type string }
}

type inferenceCase struct {
	name, path, model, input, text string
	stream                         bool
	inputTokens, outputTokens      int
	cachedTokens                   int
}

const userMessage = `[{"role":"user","content":"integration prompt"}]`

var inferenceCases = []inferenceCase{
	{"chat/JSON", "/v1/chat/completions", chatModel, `"messages":` + userMessage, chatText, false, 11, 7, 0},
	{"chat/SSE", "/v1/chat/completions", chatModel, `"messages":` + userMessage, chatText, true, 12, 8, 3},
	{"responses/JSON", "/v1/responses", responsesModel, `"input":"integration prompt"`, responsesText, false, 21, 9, 0},
	{"responses/SSE", "/v1/responses", responsesModel, `"input":[{"role":"assistant","content":"earlier answer"},{"role":"user","content":"integration prompt"}]`, responsesText, true, 22, 10, 4},
	{"messages/JSON", "/v1/messages", messagesModel, `"max_tokens":64,"messages":` + userMessage, messagesText, false, 31, 11, 0},
	{"messages/SSE", "/v1/messages", messagesModel, `"max_tokens":64,"messages":` + userMessage, messagesText, true, 32, 12, 0},
	{"messages/translated-SSE", "/v1/messages", chatModel, `"max_tokens":64,"messages":` + userMessage, chatText, true, 12, 8, 3},
}

func testAPI(t *testing.T, p *proxy, upstream *fakeCopilot) {
	t.Helper()
	status := func(t *testing.T) providerStatus {
		t.Helper()
		b := p.request(t, "GET", "/api/providers/status", "", false, "", 200).body
		assertNoSecrets(t, b, p.key)
		return decode[providerStatus](t, b)
	}
	t.Run("device_login", func(t *testing.T) {
		if got := status(t); got.SignedIn || !got.NeedsLogin || got.Models != 0 || got.Listen != strings.TrimPrefix(p.base, "http://") {
			t.Fatalf("unexpected initial status: %+v", got)
		}
		start := p.request(t, "POST", authRoot+"device-login", "", false, "", 202)
		assertNoSecrets(t, start.body, p.key)
		if got := decode[struct{ Status string }](t, start.body).Status; got != "starting" {
			t.Fatalf("initial OAuth state: %q", got)
		}
		eventually(t, "pending OAuth poll", func() bool {
			got := status(t)
			if got.DeviceFlow.Status != "pending" {
				return false
			}
			if got.SignedIn || got.DeviceFlow.User != userCode || got.DeviceFlow.Verify != upstream.URL+"/verify" || got.DeviceFlow.Expires == "" {
				t.Fatalf("unexpected pending OAuth state: %+v", got)
			}
			return upstream.pendingExchanges.Load() > 0
		})
		confirm, err := p.client.PostForm(upstream.URL+"/verify", url.Values{"code": {userCode}})
		if err != nil {
			t.Fatal(err)
		}
		confirm.Body.Close()
		if confirm.StatusCode != 200 {
			t.Fatalf("fake approval: %s", confirm.Status)
		}
		eventually(t, "OAuth success and automatic model load", func() bool {
			got := status(t)
			return got.SignedIn && !got.NeedsLogin && got.Source == "file" && got.DeviceFlow.Status == "success" && got.Models == 3
		})
		token, err := os.ReadFile(filepath.Join(p.dir, "github_token.txt"))
		if err != nil || strings.TrimSpace(string(token)) != githubToken {
			t.Fatalf("synthetic login was not saved to the test directory: %v", err)
		}
		t.Log("202 → pending with public user code → fake approval → signed in; 3 models loaded")
	})
	if t.Failed() {
		return
	}
	t.Run("model_refresh_and_list", func(t *testing.T) {
		got := p.request(t, "POST", "/v1/models/full/refresh", "", true, "", 200)
		assertModels(t, got.body, false)
		got = p.request(t, "GET", "/v1/models", "", true, "", 200)
		assertModels(t, got.body, true)
		t.Log("refresh added a fourth model; keyed /v1/models returned the updated catalog")
	})
	t.Run("security_and_unsupported_model", func(t *testing.T) {
		before := upstream.drain()
		const chat = `{"model":"` + chatModel + `","messages":` + userMessage + `}`
		const restricted = `{"model":"` + responsesModel + `","messages":` + userMessage + `}`
		for _, tc := range []struct {
			body, host, code string
			key              bool
			status           int
		}{
			{chat, "", "local_authentication_error", false, 401},
			{chat, "foreign.invalid", "host_not_allowed", true, 403},
			{restricted, "", "unsupported_model", true, 400},
		} {
			resp := p.request(t, "POST", "/v1/chat/completions", tc.body, tc.key, tc.host, tc.status)
			got := decode[struct{ Error struct{ Code string } }](t, resp.body)
			if got.Error.Code != tc.code {
				t.Fatalf("HTTP %d: error %q, expected %q", tc.status, got.Error.Code, tc.code)
			}
		}
		if got := upstream.drain(); len(got) != 0 {
			t.Fatalf("rejected requests reached the fake upstream: %d calls", len(got))
		}
		assertUpstream(t, before, p.key)
		t.Log("401 without key, 403 for foreign Host with a valid key, 400 for a Responses-only model on Chat; no upstream calls")
	})

	for _, tc := range inferenceCases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"` + tc.model + `","stream":` + strconv.FormatBool(tc.stream) + "," + tc.input + "}"
			got := p.request(t, "POST", tc.path, body, true, "", 200)
			media, _, err := mime.ParseMediaType(got.header.Get("Content-Type"))
			want := "application/json"
			if tc.stream {
				want = "text/event-stream"
			}
			if err != nil || media != want {
				t.Fatalf("media type %q, want %q: %v", media, want, err)
			}
			assertNoSecrets(t, got.body, p.key)
			if !strings.Contains(got.body, tc.text) {
				t.Fatalf("expected completion text %q: %s", tc.text, got.body)
			}
			if tc.stream {
				assertStream(t, tc, got.body)
			} else {
				r := decode[struct{ ID, Model string }](t, got.body)
				if r.ID == "" || r.Model != tc.model {
					t.Fatalf("missing completion ID or wrong model: %+v", r)
				}
			}
		})
	}
	t.Run("count_tokens_is_local", func(t *testing.T) {
		calls := upstream.drain()
		assertUpstream(t, calls, p.key)
		assertInferenceCalls(t, calls)
		got := p.request(t, "POST", "/v1/messages/count_tokens", `{"model":"`+messagesModel+`","messages":[{"role":"user","content":"abcdefgh猫"}]}`, true, "", 200)
		if decode[map[string]int](t, got.body)["input_tokens"] != 3 || len(upstream.drain()) != 0 {
			t.Fatalf("count_tokens must estimate 3 tokens without calling upstream: %s", got.body)
		}
	})
	t.Run("request_log_usage", func(t *testing.T) {
		assertRecent(t, p)
		t.Log("request log has exact input/output/cached usage for all 7 inference calls and the local count")
	})
	t.Run("export", func(t *testing.T) { assertExport(t, p) })
	t.Run("logout", func(t *testing.T) {
		out := p.request(t, "POST", authRoot+"logout", "", false, "", 200)
		assertNoSecrets(t, out.body, p.key)
		got := status(t)
		if got.SignedIn || !got.NeedsLogin || got.Source != "" || got.Models != 0 || got.DeviceFlow.Status != "idle" {
			t.Fatalf("logout did not clear login and catalog: %+v", got)
		}
		if _, err := os.Stat(filepath.Join(p.dir, "github_token.txt")); !os.IsNotExist(err) {
			t.Fatalf("saved login still present after logout: %v", err)
		}
		if models := decode[modelList](t, p.request(t, "GET", "/v1/models", "", true, "", 200).body); len(models.Data) != 0 || len(upstream.drain()) != 0 {
			t.Fatal("logged out model listing must be empty without contacting upstream")
		}
	})
}

func assertModels(t *testing.T, body string, summary bool) {
	t.Helper()
	catalog := decode[modelList](t, body)
	var ids []string
	for _, m := range catalog.Data {
		ids = append(ids, m.ID)
		if m.Provider != "copilot" || (summary && (m.Object != "model" || m.Type != "model")) {
			t.Errorf("invalid model metadata: %+v", m)
		}
	}
	if catalog.Object != "list" || !slices.Equal(ids, []string{chatModel, responsesModel, messagesModel, refreshModel}) {
		t.Fatalf("expected changed model catalog, got %v", ids)
	}
}

type sseEvent struct {
	name, data string
}

func parseStream(t *testing.T, body string) []sseEvent {
	t.Helper()
	body = strings.ReplaceAll(body, "\r\n", "\n")
	if !strings.HasSuffix(body, "\n\n") {
		t.Fatalf("incomplete SSE frame: %s", body)
	}
	var frames []sseEvent
	for block := range strings.SplitSeq(body, "\n\n") {
		var event sseEvent
		for line := range strings.SplitSeq(block, "\n") {
			field, value, _ := strings.Cut(line, ":")
			switch field {
			case "event":
				event.name = strings.TrimPrefix(value, " ")
			case "data":
				event.data += strings.TrimPrefix(value, " ") + "\n"
			}
		}
		if event.data != "" {
			event.data = strings.TrimSuffix(event.data, "\n")
			frames = append(frames, event)
		}
	}
	return frames
}

func assertStream(t *testing.T, tc inferenceCase, body string) {
	t.Helper()
	frames := parseStream(t, body)
	switch tc.path {
	case "/v1/chat/completions":
		if len(frames) != 4 || frames[3].data != "[DONE]" {
			t.Fatalf("missing Chat frames or synthetic [DONE]: %s", body)
		}
		terminal := decode[struct {
			Choices []json.RawMessage
			Usage   struct {
				Output int `json:"completion_tokens"`
			}
		}](t, frames[2].data)
		if terminal.Choices == nil || len(terminal.Choices) != 0 || terminal.Usage.Output != tc.outputTokens {
			t.Fatalf("lost trailing choices:[] usage frame: %s", frames[2].data)
		}
	case "/v1/responses":
		want := []string{"response.output_item.added", "response.output_text.delta", "response.output_item.done", "response.completed"}
		if len(frames) != len(want) {
			t.Fatalf("missing Responses events: %s", body)
		}
		for i, frame := range frames {
			d := decode[struct {
				Type, Delta string
				ItemID      string `json:"item_id"`
				Item        struct{ ID string }
				Response    struct{ Output []struct{ ID string } }
			}](t, frame.data)
			id := d.Item.ID
			if i == 1 {
				id = d.ItemID
			}
			if i == 3 && len(d.Response.Output) == 1 {
				id = d.Response.Output[0].ID
			}
			if frame.name != want[i] || d.Type != want[i] || id != "item_initial" {
				t.Fatalf("unstable item ID or incorrect event at frame %d: %+v", i, frame)
			}
		}
		t.Log("the added, delta, done, and completed events all use the first item ID")
	case "/v1/messages":
		want := []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}
		var names []string
		for _, frame := range frames {
			names = append(names, frame.name)
		}
		if !slices.Equal(names, want) {
			t.Fatalf("Messages event order %v, want %v", names, want)
		}
		delta := decode[struct {
			Usage struct {
				Output int `json:"output_tokens"`
			}
		}](t, frames[4].data)
		if delta.Usage.Output != tc.outputTokens {
			t.Fatalf("Messages stop delta lost output-token usage: %s", frames[4].data)
		}
	}
}

func assertNoSecrets(t *testing.T, body, key string) {
	t.Helper()
	for _, secret := range []string{deviceCode, githubToken, copilot, key} {
		if secret != "" && strings.Contains(body, secret) {
			t.Error("synthetic credential leaked")
		}
	}
}

func assertUpstream(t *testing.T, calls []upstreamCall, key string) {
	t.Helper()
	seen := make(map[string]bool)
	for _, c := range calls {
		for _, values := range c.header {
			for _, v := range values {
				if strings.Contains(v, key) {
					t.Errorf("%s %s received the local key in a header", c.method, c.path)
				}
			}
		}
		if strings.Contains(c.body, key) {
			t.Errorf("%s %s received the local key in the body", c.method, c.path)
		}
		h := c.header
		switch c.method + " " + c.path {
		case "POST /login/device/code", "POST /login/oauth/access_token":
			if h.Get("Authorization") != "" {
				t.Errorf("%s unexpectedly received an authorization header", c.path)
			}
			continue
		case "GET /copilot_internal/v2/token":
			assertHeaders(t, c, map[string]string{"Authorization": "token " + githubToken, "Accept": "application/json"})
		case "GET /models", "POST /chat/completions", "POST /v1/responses", "POST /v1/messages":
			assertHeaders(t, c, map[string]string{
				"Authorization": "Bearer " + copilot, "Copilot-Integration-Id": "vscode-chat", "OpenAI-Intent": "conversation-panel",
			})
			id := h.Get("X-Request-Id")
			if id == "" || seen[id] {
				t.Errorf("%s has a missing or repeated Copilot request ID", c.path)
			}
			seen[id] = true
		default:
			t.Errorf("unexpected upstream request %s %s", c.method, c.path)
			continue
		}
		assertHeaders(t, c, map[string]string{
			"Content-Type": "application/json", "Editor-Version": "vscode/" + editorVersion, "Editor-Plugin-Version": "copilot-chat/" + pluginVersion,
			"User-Agent": "GitHubCopilotChat/" + pluginVersion, "X-GitHub-Api-Version": apiVersion, "X-VSCode-User-Agent-Library-Version": "electron-fetch",
		})
	}
}

func assertHeaders(t *testing.T, c upstreamCall, expected map[string]string) {
	t.Helper()
	for name, want := range expected {
		if got := c.header.Get(name); got != want {
			t.Errorf("%s %s: missing or incorrect %s header", c.method, c.path, name)
		}
	}
}

func assertInferenceCalls(t *testing.T, calls []upstreamCall) {
	t.Helper()
	var wantPaths []string
	for _, tc := range inferenceCases {
		path := tc.path
		if tc.path == "/v1/chat/completions" || tc.model == chatModel {
			path = "/chat/completions"
		}
		wantPaths = append(wantPaths, path)
	}
	var paths []string
	for i, c := range calls {
		paths = append(paths, c.path)
		if i >= len(inferenceCases) {
			continue
		}
		tc := inferenceCases[i]
		p := decode[struct {
			Model  string
			Stream bool
		}](t, c.body)
		if p.Model != tc.model || p.Stream != tc.stream {
			t.Errorf("upstream request for %s has wrong model or stream flag: %+v", tc.name, p)
		}
		initiator := "user"
		if tc.path == "/v1/responses" && tc.stream {
			initiator = "agent"
		}
		assertHeaders(t, c, map[string]string{"X-Initiator": initiator})
		if c.path == "/v1/messages" {
			assertHeaders(t, c, map[string]string{"Anthropic-Version": "2023-06-01", "Anthropic-Beta": "e2e-beta"})
		}
	}
	if !slices.Equal(paths, wantPaths) {
		t.Errorf("upstream paths %v, want %v", paths, wantPaths)
	}
	t.Log("fake upstream received Copilot headers, correct protocol paths and initiators, and no local key")
}

func assertRecent(t *testing.T, p *proxy) {
	t.Helper()
	type requestKey struct {
		Path, Model string
		Stream      bool
	}
	type usage struct{ input, output, cached, upstream int }
	want := map[requestKey]usage{{"/v1/messages/count_tokens", messagesModel, false}: {input: 3}}
	for _, tc := range inferenceCases {
		want[requestKey{tc.path, tc.model, tc.stream}] = usage{tc.inputTokens, tc.outputTokens, tc.cachedTokens, 200}
	}
	var got map[requestKey]usage
	eventually(t, "completed request usage records", func() bool {
		r := p.request(t, "GET", "/api/requests/recent?limit=20", "", false, "", 200)
		assertNoSecrets(t, r.body, p.key)
		for _, text := range []string{"integration prompt", chatText, responsesText, messagesText} {
			if strings.Contains(r.body, text) {
				t.Fatal("recent requests includes inference content")
			}
		}
		got = make(map[requestKey]usage)
		for _, row := range decode[[]struct {
			requestKey
			Status   int
			Upstream int `json:"upstream_status"`
			Input    int `json:"input_tokens"`
			Output   int `json:"output_tokens"`
			Cached   int `json:"cached_tokens"`
		}](t, r.body) {
			if row.Status == 200 {
				got[row.requestKey] = usage{row.Input, row.Output, row.Cached, row.Upstream}
			}
		}
		return len(got) == len(want)
	})
	for k, expected := range want {
		if v, ok := got[k]; !ok || v != expected {
			t.Errorf("record %+v has (input/output/cached/upstream) %+v, want %+v", k, v, expected)
		}
	}
}

func assertExport(t *testing.T, p *proxy) {
	t.Helper()
	r := p.request(t, "GET", "/api/client-configs/export", "", false, "", 200)
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("client settings containing a local key must not be cacheable")
	}
	assertNoSecrets(t, r.body, "")
	files := decode[map[string]struct{ Filename, Content string }](t, r.body)
	if len(files) != 3 {
		t.Fatalf("expected 3 client export files, got %d", len(files))
	}
	catalog := files["codex_catalog"]
	var slugs []string
	for _, model := range decode[struct{ Models []struct{ Slug string } }](t, catalog.Content).Models {
		slugs = append(slugs, model.Slug)
	}
	if !slices.Equal(slugs, []string{responsesModel, refreshModel}) {
		t.Fatalf("exported Codex catalog has wrong models: %v", slugs)
	}
	config := files["codex_config"].Content
	for _, snippet := range []string{`base_url = "` + p.base + `/v1"`, `model_catalog_json = "` + catalog.Filename + `"`, `"x-api-key" = "` + p.key + `"`} {
		if !strings.Contains(config, snippet) {
			t.Fatal("Codex config export is missing its catalog, live URL, or local key")
		}
	}
	claude := decode[struct{ Env map[string]string }](t, files["claude_settings"].Content).Env
	if claude["ANTHROPIC_BASE_URL"] != p.base || claude["ANTHROPIC_AUTH_TOKEN"] != p.key {
		t.Fatal("Claude settings did not export the live URL and local key")
	}
	t.Log("three no-store exports match the running port, model catalog, and local key")
}
