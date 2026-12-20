package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
	"github.com/CapSOSkw/ghc-proxy-go/internal/sse"
)

func TestCodexSizeErrorScope(t *testing.T) {
	for _, tc := range []struct {
		agent, originator string
		custom, codex     bool
	}{
		{"codex_cli_rs/0.179.0 (Mac OS 15)", "", false, true},
		{"other/1", "codex_vscode", false, true},
		{"local_test/0.179.0", "local_test", true, true},
		{"other/1 (codex_cli_rs/0.179.0)", "other", false, false},
		{"notcodex/1", "", false, false},
		{"", "", false, false},
	} {
		r := httptest.NewRequest("POST", responsesPath, nil)
		r.Header.Set("User-Agent", tc.agent)
		r.Header.Set("Originator", tc.originator)
		r.Header.Set("Session-Id", "example")
		r.Header.Set("Thread-Id", "example")
		r.Header.Set("X-Codex-Turn-Metadata", "{}")
		if tc.custom {
			r.Header.Set("X-Codex-Window-Id", "example")
		}
		w := httptest.NewRecorder()
		ctx := withCodexClient(t.Context(), r)
		if handled := writeSizeError(ctx, w, nil); handled != tc.codex || !handled && w.Body.Len() != 0 {
			t.Errorf("agent=%q originator=%q: handled=%v, body=%s", tc.agent, tc.originator, handled, w.Body)
		}
	}
}

func runCodexSizeRequest(cfg *config.Config, up core.Upstream, path, body string) (*httptest.ResponseRecorder, *metadata) {
	w := httptest.NewRecorder()
	m := new(metadata)
	r := httptest.NewRequestWithContext(core.WithMeta(context.Background(), m), "POST", path, strings.NewReader(body))
	r.Header.Set("User-Agent", "codex_cli_rs/0.179.0")
	handler(cfg, up).ServeHTTP(w, r)
	return w, m
}

func TestCodexHTTPSizeErrors(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		local            bool
		status, upstream int
	}{
		{"JSON", responsesPath, `{"model":"both"}`, false, 400, 413},
		{"early stream", "/responses", streaming, false, 400, 413},
		{"local", responsesPath, streaming, true, 400, 0},
		{"chat unaffected", chatPath, streaming, false, 413, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			if tc.local {
				cfg.MaxBodyBytes = 8
			}
			up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
				if tc.local {
					t.Fatal("sent a locally rejected request")
				}
				return reply(413, "original rejection"), nil
			})
			w, m := runCodexSizeRequest(cfg, up, tc.path, tc.body)
			if w.Code != tc.status || m.UpstreamStatus != tc.upstream {
				t.Fatalf("got %d %s %+v", w.Code, w.Body, m)
			}
			if tc.status == 413 {
				if w.Body.String() != "original rejection" {
					t.Fatal(w.Body)
				}
				return
			}
			data, err := httpx.Decode(w.Body.Bytes())
			detail := object(data["error"])
			msg, _ := detail["message"].(string)
			if err != nil || m.Error != "request_too_large" || detail["code"] != m.Error || detail["type"] != "invalid_request_error" ||
				w.Header().Get("X-Should-Retry") != "false" || strings.Contains(msg, "original rejection") ||
				strings.Contains(msg, "HTTP 413") == tc.local || strings.Contains(msg, "max_body_bytes") != tc.local {
				t.Fatalf("got %s %+v", w.Body, m)
			}
		})
	}
}

func TestCodexTerminalSizeErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"late HTTP", 413, "private upstream detail"},
		{"stream error", 200, frame(`{"type":"error","code":"request_too_large","message":"private upstream detail"}`)},
		{"stream error exceeds buffer", 200, frame(`{"type":"error","code":"request_too_large","message":"private ` + strings.Repeat("x", maxPrelude) + `"}`)},
		{"stream failure", 200, frame(`{"type":"response.failed","response":{"output":[],"error":{"code":"payload_too_large","message":"private upstream detail"}}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
					calls++
					time.Sleep(time.Second)
					return reply(tc.status, tc.body), nil
				})
				w, m := runCodexSizeRequest(config.Default(), up, responsesPath, streaming)
				if calls != 1 || w.Code != 200 || m.UpstreamStatus != tc.status || m.Error != "request_too_large" ||
					!strings.HasPrefix(w.Body.String(), ": keepalive\n\n") || strings.Contains(w.Body.String(), "private") {
					t.Fatalf("calls=%d got %d (%d bytes) %+v", calls, w.Code, w.Body.Len(), m)
				}
				reader := sse.NewReader(strings.NewReader(w.Body.String()))
				ev, err := reader.Next()
				if err != nil || ev.Event != "response.failed" {
					t.Fatal(w.Body, err)
				}
				data, err := httpx.Decode(ev.Data)
				response := object(data["response"])
				detail := object(response["error"])
				msg, _ := detail["message"].(string)
				if err != nil || data["type"] != ev.Event || response["status"] != "failed" || array(response["output"]) == nil ||
					len(array(response["output"])) != 0 || detail["code"] != "invalid_prompt" || detail["type"] != "invalid_request_error" ||
					strings.Contains(msg, "HTTP 413") != (tc.status == 413) || !strings.Contains(msg, "Reduce") {
					t.Fatal(w.Body, err)
				}
				if _, err := reader.Next(); err != io.EOF {
					t.Fatalf("unexpected event after failure: %s", w.Body)
				}
			})
		})
	}
}

func TestCodexOtherFailuresUnchanged(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{429, `{"error":{"code":"rate_limit_exceeded","message":"request too large"}}`},
		{400, `{"error":{"code":"context_length_exceeded","message":"HTTP 413"}}`},
		{200, frame(`{"type":"error","code":"invalid_request_error","message":"request_too_large"}`)},
	} {
		up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
			return reply(tc.status, tc.body), nil
		})
		w, m := runCodexSizeRequest(config.Default(), up, responsesPath, streaming)
		if w.Code != tc.status || w.Body.String() != tc.body || m.UpstreamStatus != tc.status || m.Error == "request_too_large" {
			t.Fatal(w.Code, w.Body, m)
		}
	}
}

func TestCodexSizeErrorAfterRecovery(t *testing.T) {
	for _, success := range []bool{true, false} {
		cfg := config.Default()
		cfg.ResponsesPreHeaderGrace = 0
		const prefix = ": keepalive\n\n"
		complete := frame(`{"type":"response.completed"}`)
		calls := 0
		up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
			calls++
			if calls == 1 {
				return reply(200, frame(`{"type":"error","code":"request_too_large"}`)), nil
			}
			if success {
				return reply(200, complete), nil
			}
			return reply(413, "private upstream detail"), nil
		})
		w, m := runCodexSizeRequest(cfg, up, responsesPath, mediaRequest(true))
		if calls != 2 || w.Code != 200 {
			t.Fatalf("calls=%d got %d %s %+v", calls, w.Code, w.Body, m)
		}
		if success {
			if w.Body.String() != prefix+complete || m.Error != "" || m.UpstreamStatus != 200 {
				t.Fatal(w.Body, m)
			}
		} else if m.UpstreamStatus != 413 || !strings.HasPrefix(w.Body.String(), prefix+"event: response.failed\n") ||
			!strings.Contains(w.Body.String(), "HTTP 413") || strings.Contains(w.Body.String(), "private") {
			t.Fatal(w.Body, m)
		}
	}
}
