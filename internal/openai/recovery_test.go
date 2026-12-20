package openai

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

const priorTurn = `{"model":"both","stream":true,"prompt_cache_key":"same-thread","input":[
 {"role":"user","content":"prior question"},
 {"type":"reasoning","encrypted_content":"old-opaque-item","summary":[]},
 {"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}","encrypted_content":"old-opaque-item"},
 {"type":"function_call_output","call_id":"call_1","output":"result"},
 {"role":"assistant","content":"earlier answer"},
 {"role":"user","content":"continue"}]}`
const rejectedItem = `{"code":"invalid_request_body","message":"Failed to decrypt encrypted_content: token expired"}`

func TestResumeHistory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		status int
		failed string
	}{
		{"JSON", false, 400, `{"error":` + rejectedItem + `}`},
		{"HTTP before stream", true, 400, `{"error":{"code":"invalid_encrypted_content"}}`},
		{"SSE failed", true, 200, frame(`{"type":"response.created","response":{"id":"old"}}`) + frame(`{"type":"response.failed","response":{"output":[],"error":`+rejectedItem+`}}`)},
		{"SSE error", true, 200, "event: error\n" + frame(`{"type":"error","code":"invalid_encrypted_content"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			input := strings.Replace(priorTurn, `"stream":true`, fmt.Sprintf(`"stream":%v`, tc.stream), 1)
			success := `{"usage":{"output_tokens":7}}`
			if tc.stream {
				success = frame(`{"type":"response.completed","response":` + success + `}`)
			}
			up := upstreamFunc(func(_ context.Context, r core.UpstreamRequest) (*http.Response, error) {
				calls++
				if calls == 1 {
					if string(r.Body) != input {
						t.Fatal("rewrote history before a rejection")
					}
					return reply(tc.status, tc.failed), nil
				}
				s := string(r.Body)
				if strings.Contains(s, "old-opaque-item") || strings.Count(s, "call_1") != 2 || r.Header.Get("X-Initiator") != "agent" {
					t.Fatal("incorrect recovered request", s)
				}
				for _, want := range []string{"prior question", "earlier answer", "continue", "same-thread", "lookup", "result"} {
					if !strings.Contains(s, want) {
						t.Fatal("lost", want)
					}
				}
				return reply(200, success), nil
			})
			w, m := run(config.Default(), up, responsesPath, input)
			if calls != 2 || w.Body.String() != success || m.Error != "" || m.OutputTokens != 7 {
				t.Fatal(calls, w.Body.String(), m)
			}
		})
	}
}

func TestRecoveryBoundaries(t *testing.T) {
	failure := frame(`{"type":"response.failed","response":{"error":` + rejectedItem + `}}`)
	for _, tc := range []struct {
		name          string
		status        int
		first, second string
		calls         int
	}{
		{"not an opaque item failure", 400, `{"error":{"code":"invalid_request_body","message":"tool input invalid"}}`, "", 1},
		{"permissions", 403, `{"error":` + rejectedItem + `}`, "", 1},
		{"visible text", 200, frame(`{"type":"response.output_text.delta","delta":"visible"}`) + failure, "", 1},
		{"tool action", 200, frame(`{"type":"response.output_item.added","item":{"type":"function_call"}}`) + failure, "", 1},
		{"rejected twice", 400, `{"error":` + rejectedItem + `}`, "bad retry", 2},
		{"rejected twice in stream", 200, failure, failure, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			up := upstreamFunc(func(_ context.Context, r core.UpstreamRequest) (*http.Response, error) {
				calls++
				if calls == 1 {
					return reply(tc.status, tc.first), nil
				}
				return reply(tc.status, tc.second), nil
			})
			w, m := run(config.Default(), up, responsesPath, priorTurn)
			if w.Code != tc.status || calls != tc.calls || w.Body.String() != tc.first || m.Error == "" {
				t.Fatal(w.Code, calls, w.Body.String(), m)
			}
		})
	}
}

func TestUpstreamLoginIsNotLocalUnauthorized(t *testing.T) {
	for _, stream := range []bool{false, true} {
		up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
			return reply(401, "sensitive upstream details"), nil
		})
		w, m := run(config.Default(), up, responsesPath, fmt.Sprintf(`{"model":"both","stream":%v}`, stream))
		if w.Code != 503 || m.UpstreamStatus != 401 || m.Error != "upstream_auth_required" || strings.Contains(w.Body.String(), "sensitive") {
			t.Fatal(w.Code, w.Body.String(), m)
		}
	}
}
