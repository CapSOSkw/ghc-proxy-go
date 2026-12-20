package openai

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

func mediaRequest(stream bool) string {
	return fmt.Sprintf(`{"model":"both","stream":%t,"prompt_cache_key":"original","input":[
 {"role":"user","content":[{"type":"input_text","text":"first question"},{"type":"input_image","image_url":"data:image/png;base64,%s"}]},
 {"type":"function_call","call_id":"pair","name":"tool","arguments":"{}"},
 {"type":"function_call_output","call_id":"pair","output":[{"type":"input_text","text":"tool result"},{"type":"input_audio","input_audio":{"format":"wav","data":"%s"}}]},
 {"role":"assistant","content":"first answer"},
 {"role":"user","content":[{"type":"input_text","text":"continue"},{"type":"input_image","image_url":"data:image/png;base64,%s"}]}
 ]}`, stream, strings.Repeat("A", 256), strings.Repeat("B", 2048), strings.Repeat("C", 2048))
}

func TestRecoverOversizedTurn(t *testing.T) {
	for _, tc := range []struct {
		name              string
		stream, committed bool
		status            int
		first             string
	}{
		{"JSON", false, false, 413, "too large"},
		{"before keepalive", true, false, 413, "too large"},
		{"after keepalive", true, true, 413, "too large"},
		{"SSE error", true, true, 200, frame(`{"type":"response.created"}`) + frame(`{"type":"error","code":"request_too_large"}`)},
		{"SSE failure", true, false, 200, frame(`{"type":"response.failed","response":{"error":{"code":"payload_too_large","type":"invalid_request_error"},"output":[]}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			prefix := ""
			if tc.committed {
				cfg.ResponsesPreHeaderGrace = 0
				prefix = ": keepalive\n\n"
			}
			input := mediaRequest(tc.stream)
			success := `{"usage":{"output_tokens":9}}`
			if tc.stream {
				success = frame(`{"type":"response.completed","response":` + success + `}`)
			}
			calls, retrySize := 0, 0
			first := &countedBody{Reader: strings.NewReader(tc.first)}
			up := upstreamFunc(func(ctx context.Context, req core.UpstreamRequest) (*http.Response, error) {
				calls++
				s := string(req.Body)
				if calls == 1 {
					if s != input {
						t.Fatal("rewrote the initial request")
					}
					return &http.Response{StatusCode: tc.status, Body: first}, nil
				}
				if calls > 2 || first.closes != 1 || len(s) >= len(input) || req.Header.Get("Copilot-Vision-Request") != "true" {
					t.Fatal("invalid replay")
				}
				retrySize = len(s)
				for _, key := range []string{"original", "first question", "tool result", "first answer", "continue", strings.Repeat("A", 256), "Earlier audio omitted", strings.Repeat("C", 2048)} {
					if !strings.Contains(s, key) {
						t.Fatal("missing", key)
					}
				}
				if strings.Contains(s, "BBBBBBBB") || strings.Count(s, `"call_id":"pair"`) != 2 {
					t.Fatal("media/tool mismatch")
				}
				return reply(200, success), nil
			})
			w, m := run(cfg, up, responsesPath, input)
			if calls != 2 || w.Code != 200 || w.Body.String() != prefix+success || m.UpstreamStatus != 200 || m.Error != "" || m.OutputTokens != 9 || m.OmittedMedia != 1 || m.RequestBytes != len(input) || m.RetryBytes != retrySize {
				t.Fatalf("calls=%d response=%s meta=%+v", calls, w.Body, m)
			}
		})
	}
}

func TestOversizeRecoveryBoundaries(t *testing.T) {
	failure := frame(`{"type":"response.failed","response":{"error":{"code":"request_too_large"}}}`)
	for _, tc := range []struct {
		name, path, body string
		status           int
		result           string
		calls            int
	}{
		{"only current message", responsesPath, `{"model":"both","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,original"}]}]}`, 413, "rejected", 1},
		{"text only", responsesPath, priorTurn, 413, "rejected", 1},
		{"another error", responsesPath, mediaRequest(true), 429, "rate limited", 1},
		{"accepted original", responsesPath, mediaRequest(true), 200, frame(`{"type":"response.completed"}`), 1},
		{"visible output", responsesPath, mediaRequest(true), 200, frame(`{"type":"response.output_text.delta","delta":"visible"}`) + failure, 1},
		{"tool already started", responsesPath, mediaRequest(true), 200, frame(`{"type":"response.output_item.added","item":{"type":"function_call"}}`) + failure, 1},
		{"still oversized", responsesPath, mediaRequest(true), 413, "rejected", 2},
		{"chat untouched", chatPath, mediaRequest(true), 413, "rejected", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			up := upstreamFunc(func(_ context.Context, r core.UpstreamRequest) (*http.Response, error) {
				calls++
				if calls == 1 && string(r.Body) != tc.body {
					t.Fatal("changed before rejection")
				}
				return reply(tc.status, tc.result), nil
			})
			w, _ := run(config.Default(), up, tc.path, tc.body)
			if calls != tc.calls || w.Code != tc.status || w.Body.String() != tc.result {
				t.Fatal(calls, w.Code, w.Body.String())
			}
		})
	}
}

func TestMediaOrderAndProtectedParts(t *testing.T) {
	img := func(c string) string {
		return `{"type":"input_image","image_url":"data:image/png;base64,` + strings.Repeat(c, 1024) + `"}`
	}
	for _, old := range []string{img("A"), `{"role":"user","content":[` + img("A") + `]}`, `{"role":"user","content":[{"type":"input_file","file_data":"data:audio/wav;base64,` + strings.Repeat("A", 1024) + `"}]}`} {
		body := `{"model":"both","input":[` + old + `,{"role":"user","content":[` + img("B") + `,{"type":"input_image","image_url":"https://example.org/file"},{"type":"input_text","text":"data:image/png;base64,keep"}]},{"role":"assistant","content":"previous"},{"role":"user","content":[` + img("C") + `]},{"type":"function_call","name":"lookup","call_id":"id"},{"type":"function_call_output","call_id":"id","output":[` + img("D") + `]}]}`
		req := core.UpstreamRequest{Body: []byte(body), Header: http.Header{}}
		out, _, ok := optimizeMedia(t.Context(), req, len(body)*7/8, 0, 75)
		if ok || string(req.Body) != body || !strings.Contains(string(out.Body), "AAAAAAAA") {
			t.Fatal("wrong item removed")
		}
		for _, want := range []string{"BBBBBBBB", "CCCCCCCC", "DDDDDDDD", "https://example.org/file", "data:image/png;base64,keep"} {
			if !strings.Contains(string(out.Body), want) {
				t.Fatal("lost", want)
			}
		}
		if _, err := httpx.Decode(out.Body); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, _, ok := optimizeMedia(ctx, req, 0, 0, 75); ok {
			t.Fatal("retried after cancellation")
		}
	}
}

func TestEarlierToolMediaWithinRunningTurn(t *testing.T) {
	input := `{"model":"both","input":[{"role":"user","content":"run"},{"type":"function_call","call_id":"one"},{"type":"function_call_output","call_id":"one","output":[{"type":"input_image","image_url":"data:image/png;base64,` + strings.Repeat("A", 2048) + `"}]},{"type":"custom_tool_call","call_id":"two"},{"type":"custom_tool_call_output","call_id":"two","output":"keep"}]}`
	out, _, ok := optimizeMedia(t.Context(), core.UpstreamRequest{Body: []byte(input)}, len(input)*7/8, 0, 75)
	if !ok || strings.Contains(string(out.Body), "AAAAAAAA") || !strings.Contains(string(out.Body), "keep") || out.Header.Get("Copilot-Vision-Request") != "" {
		t.Fatal("expected only earlier tool media to change")
	}
}

func TestLargeCurrentMessageAfterKeepalive(t *testing.T) {
	cfg := config.Default()
	cfg.ResponsesPreHeaderGrace = 0
	calls := 0
	up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
		calls++
		return reply(413, "private rejection details"), nil
	})
	w, m := run(cfg, up, responsesPath, streaming)
	if calls != 1 || w.Code != 200 || m.UpstreamStatus != 413 || m.Error != "request_too_large" ||
		!strings.Contains(w.Body.String(), `"status":413`) || strings.Contains(w.Body.String(), "private") {
		t.Fatal(calls, w.Body.String(), m)
	}
}
