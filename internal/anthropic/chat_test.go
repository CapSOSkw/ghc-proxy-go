package anthropic

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/sse"
)

func TestChatToolResultContent(t *testing.T) {
	p := decode(t, []byte(`{"messages":[{"role":"user","content":[
		{"type":"tool_result","tool_use_id":"a","content":[
			{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}},
			{"type":"image","source":{"type":"base64","data":"YWJj"}},
			{"type":"text","text":"world"},{"type":"document"}]},
		{"type":"tool_result","tool_use_id":"b"},
		{"type":"tool_result","tool_use_id":"c","content":"plain"},
		{"type":"tool_result","tool_use_id":"d","content":null}
	]}]}`))
	got := array(chatRequest(p, false)["messages"])
	want := []any{
		object{"role": "tool", "tool_call_id": "a", "content": "hello\n[image]\nworld\n[non-text]"},
		object{"role": "tool", "tool_call_id": "b", "content": ""},
		object{"role": "tool", "tool_call_id": "c", "content": "plain"},
		object{"role": "tool", "tool_call_id": "d", "content": ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected tool messages: %#v", got)
	}
}

func TestChatOptionalFields(t *testing.T) {
	p := decode(t, []byte(`{"tools":[{"name":"ping","input_schema":{"type":"object"}},{"name":"pong","description":null}]}`))
	out := chatRequest(p, false)
	if _, ok := out["max_tokens"]; ok {
		t.Errorf("unexpected max_tokens: %v", out["max_tokens"])
	}
	tools := array(out["tools"])
	if len(tools) != 2 {
		t.Fatal(out)
	}
	for _, tool := range tools {
		if _, ok := obj(obj(tool)["function"])["description"]; ok {
			t.Errorf("unexpected description: %v", tool)
		}
	}
}

func TestChatToolChoice(t *testing.T) {
	for kind, want := range map[string]any{
		"none": "none", "auto": "auto", "tool": object{"type": "function", "function": object{"name": "ping"}},
	} {
		p := object{"tool_choice": object{"type": kind, "name": "ping"}}
		if got := chatRequest(p, false)["tool_choice"]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s translated to %v", kind, got)
		}
	}
}

func TestChatTranslation(t *testing.T) {
	const input = `{"model":"alias","max_tokens":32,"temperature":0.2,"top_p":1,"stop_sequences":["end"],
 "system":[{"type":"text","text":"a"},{"type":"text","text":"prefix x-anthropic-billing-header: skip"},{"type":"text","text":"b"}],
 "messages":[
 {"role":"assistant","content":[{"type":"thinking","thinking":"thought"},{"type":"text","text":"answer"},{"type":"tool_use","name":"f","id":"call","input":{"x":9007199254740993}}]},
 {"role":"user","content":[{"type":"text","text":"again"},{"type":"tool_result","tool_use_id":"call","content":"42"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YWJj"}}]}],
 "tools":[{"name":"f","description":"desc","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}}`
	const want = `{"model":"model","max_tokens":32,"stream":false,"temperature":0.2,"top_p":1,"stop":["end"],
 "messages":[{"role":"system","content":"a\n\nb"},
 {"role":"assistant","content":"thought\n\nanswer","tool_calls":[{"id":"call","type":"function","function":{"name":"f","arguments":"{\"x\":9007199254740993}"}}]},
 {"role":"tool","content":"42","tool_call_id":"call"},
 {"role":"user","content":[{"type":"text","text":"again"},{"type":"image_url","image_url":{"url":"data:image/png;base64,YWJj"}}]}],
 "tools":[{"type":"function","function":{"name":"f","description":"desc","parameters":{"type":"object"}}}],"tool_choice":"required"}`
	d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
		if r.Path != "/chat/completions" || r.Header.Get("X-Initiator") != "agent" || r.Header.Get("Copilot-Vision-Request") != "true" || r.Header.Get("Anthropic-Version") != "" {
			t.Error(r)
		}
		checkJSON(t, r.Body, want)
		return response(200, `{"id":"id","model":"m","choices":[{"message":{"content":"answer","tool_calls":[{"id":"call","function":{"name":"f","arguments":"{\"x\":9007199254740993}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":12,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":8}}}`), nil
	}, chatPath)
	w, m := request(d, messagesPath, input, nil)
	if w.Code != 200 || m.Model != "alias" || m.UpstreamModel != "model" || m.InputTokens != 12 || m.OutputTokens != 9 || m.CachedTokens != 8 {
		t.Fatal(w, m)
	}
	checkJSON(t, w.Body.Bytes(), `{"type":"message","role":"assistant","model":"m","id":"id","stop_sequence":null,"stop_reason":"tool_use",
 "content":[{"type":"text","text":"answer"},{"type":"tool_use","id":"call","name":"f","input":{"x":9007199254740993}}],
 "usage":{"input_tokens":4,"output_tokens":9,"cache_read_input_tokens":8}}`)
	for reason, want := range map[string]string{"stop": "end_turn", "length": "max_tokens", "tool_calls": "tool_use", "content_filter": "refusal"} {
		if stopReason(reason) != want {
			t.Error(reason)
		}
	}
}

const streamBody = `{"model":"alias","stream":true,"messages":[{"role":"user","content":"hi"}]}`
const startFrame = "data: " + `{"id":"id","choices":[{"delta":{"content":"hi"}}]}` + "\n\n"
const finishFrame = "data: " + `{"choices":[{"finish_reason":"stop","delta":{}}]}` + "\n\n"
const usageFrame = "data: " + `{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":17,"prompt_tokens_details":{"cached_tokens":8}}}` + "\n\n"

func events(t *testing.T, body string, names string) []object {
	t.Helper()
	reader := sse.NewReader(strings.NewReader(body))
	var out []object
	for _, name := range strings.Fields(names) {
		ev, err := reader.Next()
		if err != nil || ev.Event != name {
			t.Fatalf("want %s, got %s, %v in %s", name, ev.Event, err, body)
		}
		p := decode(t, ev.Data)
		if p["type"] != name {
			t.Fatalf("expected %s, got %s", name, ev.Data)
		}
		out = append(out, p)
	}
	if _, err := reader.Next(); err != io.EOF {
		t.Fatalf("unexpected extra event in %s", body)
	}
	return out
}

func TestDeferredTrailingUsage(t *testing.T) {
	// Leave upstream open after the trailing frame. Returning too early loses
	// usage and waiting for [DONE] hangs, so either mistake fails this test.
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
			if r.Path != chatPath || !strings.Contains(string(r.Body), `"include_usage":true`) {
				t.Error(string(r.Body))
			}
			return &http.Response{StatusCode: 200, Body: reader}, nil
		}, chatPath)
		mux := http.NewServeMux()
		Register(mux, d)
		m := &record{}
		r := httptest.NewRequestWithContext(core.WithMeta(context.Background(), m), "POST", messagesPath, strings.NewReader(streamBody))
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			mux.ServeHTTP(w, r)
		}()
		if _, err := io.WriteString(writer, startFrame+finishFrame); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		events(t, w.Body.String(), "message_start content_block_start content_block_delta content_block_stop")
		select {
		case <-done:
			t.Fatal("returned on finish_reason")
		default:
		}
		if _, err := io.WriteString(writer, usageFrame); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("did not finish on trailing usage")
		}
		if !m.Stream || m.Model != "alias" || m.UpstreamStatus != 200 || m.InputTokens != 12 || m.OutputTokens != 17 || m.CachedTokens != 8 {
			t.Errorf("%+v", m)
		}
		ev := events(t, w.Body.String(), "message_start content_block_start content_block_delta content_block_stop message_delta message_stop")
		usage := obj(ev[4]["usage"])
		if obj(ev[2]["delta"])["text"] != "hi" || obj(ev[4]["delta"])["stop_reason"] != "end_turn" || number(usage["output_tokens"]) != 17 || number(usage["input_tokens"]) != 4 || number(usage["cache_read_input_tokens"]) != 8 {
			t.Error(w.Body)
		}
	})
}

func TestChatStreamEnd(t *testing.T) {
	for _, end := range []string{"", "data: [DONE]\n\n", usageFrame + "data: [DONE]\n\n"} {
		d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
			return response(200, startFrame+finishFrame+end), nil
		}, chatPath)
		w, _ := request(d, messagesPath, streamBody, nil)
		ev := events(t, w.Body.String(), "message_start content_block_start content_block_delta content_block_stop message_delta message_stop")
		want := 0
		if strings.Contains(end, "usage") {
			want = 17
		}
		if got := number(obj(ev[4]["usage"])["output_tokens"]); got != want {
			t.Fatal(got, w.Body)
		}
	}
}

func TestChatStreamToolCalls(t *testing.T) {
	const frames = `data: {"choices":[{"delta":{"tool_calls":[{"index":2,"id":"a","function":{"name":"f","arguments":"{"}},{"index":5,"id":"b","function":{"name":"g","arguments":"{}"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":2,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}],"usage":{"completion_tokens":7}}

data: [DONE]

`
	d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
		return response(200, frames), nil
	}, chatPath)
	w, m := request(d, messagesPath, streamBody, nil)
	ev := events(t, w.Body.String(), "message_start content_block_start content_block_delta content_block_delta content_block_stop content_block_start content_block_delta content_block_stop message_delta message_stop")
	if number(ev[1]["index"]) != 0 || number(ev[5]["index"]) != 1 || obj(ev[1]["content_block"])["id"] != "a" || obj(ev[5]["content_block"])["id"] != "b" ||
		obj(ev[2]["delta"])["partial_json"] != "{" || obj(ev[3]["delta"])["partial_json"] != "}" || obj(ev[6]["delta"])["partial_json"] != "{}" ||
		obj(ev[8]["delta"])["stop_reason"] != "tool_use" || number(obj(ev[8]["usage"])["output_tokens"]) != 7 || m.OutputTokens != 7 {
		t.Fatal(w.Body, m)
	}
}

func TestPingBeforeHeadersAndDuringIdle(t *testing.T) {
	const start = "event: message_start\ndata: " + `{"type":"message_start","message":{"usage":{"input_tokens":12,"cache_read_input_tokens":8}}}` + "\n\n"
	const end = "event: message_delta\ndata: " + `{"type":"message_delta","usage":{"output_tokens":9}}` + "\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, interval := range []time.Duration{0, time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
					time.Sleep(1500 * time.Millisecond)
					reader, writer := io.Pipe()
					go func() {
						defer writer.Close()
						fmt.Fprint(writer, start)
						time.Sleep(1500 * time.Millisecond)
						fmt.Fprint(writer, end)
					}()
					return &http.Response{StatusCode: 200, Body: reader}, nil
				}, messagesPath)
				d.Config.SSEKeepaliveInterval = config.Duration(interval)
				w, m := request(d, messagesPath, streamBody, nil)
				ping := ""
				if interval > 0 {
					ping = "event: ping\ndata: {\"type\": \"ping\"}\n\n"
				}
				if !w.Flushed || w.Header().Get("Content-Type") != "text/event-stream; charset=utf-8" || w.Body.String() != ping+start+ping+end || m.InputTokens != 12 || m.OutputTokens != 9 || m.CachedTokens != 8 || !m.Stream {
					t.Fatal(w.Body, m)
				}
			})
		})
	}
}

func TestPreHeaderPingThenEOF(t *testing.T) {
	for _, path := range []string{messagesPath, chatPath} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
					time.Sleep(1500 * time.Millisecond)
					return nil, io.EOF
				}, path)
				d.Config.SSEKeepaliveInterval = config.Duration(time.Second)
				w, m := request(d, messagesPath, streamBody, nil)
				ev := events(t, w.Body.String(), "ping error")
				err := obj(ev[1]["error"])
				if w.Code != 200 || m.UpstreamStatus != 0 || err["type"] != "api_error" || err["message"] != "Upstream request failed" {
					t.Fatal(w.Body, m)
				}
			})
		})
	}
}

func TestChatChunkError(t *testing.T) {
	d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
		return response(200, startFrame+"data: "+`{"error":{"message":"overloaded"}}`+"\n\n"+finishFrame+usageFrame), nil
	}, chatPath)
	w, _ := request(d, messagesPath, streamBody, nil)
	ev := events(t, w.Body.String(), "message_start content_block_start content_block_delta error")
	if obj(ev[3]["error"])["type"] != "api_error" {
		t.Fatal(w.Body)
	}
}

func TestStreamErrors(t *testing.T) {
	const msg = `{"type":"error","error":{"type":"rate_limit_error","message":"wait"}}`
	synctest.Test(t, func(t *testing.T) {
		d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
			time.Sleep(1500 * time.Millisecond)
			return response(429, msg), nil
		}, messagesPath)
		w, m := request(d, messagesPath, streamBody, nil)
		if w.Code != 429 || w.Body.String() != msg || m.UpstreamStatus != 429 {
			t.Fatal(w, m)
		}
		d.Config.SSEKeepaliveInterval = config.Duration(time.Second)
		w, m = request(d, messagesPath, streamBody, nil)
		ev := events(t, w.Body.String(), "ping error")
		if w.Code != 200 || obj(ev[1]["error"])["message"] != "wait" || m.UpstreamStatus != 429 {
			t.Fatal(w, m)
		}
	})
}

func TestDirectStreamRetryAndCancel(t *testing.T) {
	var attempts atomic.Int32
	canceled := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/messages" || r.Method != "POST" {
			t.Error(r.URL, r.Method)
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"message":"tool_result tool_use_id toolu_bad"}}`)
			return
		}
		if strings.Contains(string(body), "toolu_bad") {
			t.Error(string(body))
		}
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\"}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-time.After(5 * time.Second):
			t.Error("upstream request not canceled")
		}
	}))
	defer up.Close()
	d := deps(func(ctx context.Context, r core.UpstreamRequest) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, r.Method, up.URL+r.Path, strings.NewReader(string(r.Body)))
		if err != nil {
			return nil, err
		}
		req.Header = r.Header
		return up.Client().Do(req)
	}, messagesPath)
	mux := http.NewServeMux()
	Register(mux, d)
	server := httptest.NewServer(mux)
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Post(server.URL+messagesPath, "application/json", strings.NewReader(
		`{"model":"alias","stream":true,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_bad"},{"type":"text","text":"keep"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	ev, err := sse.NewReader(resp.Body).Next()
	resp.Body.Close()
	if err != nil || ev.Event != "message_start" || attempts.Load() != 2 {
		t.Fatal(ev, err, attempts.Load())
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("downstream close did not cancel upstream")
	}
}
