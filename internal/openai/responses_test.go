package openai

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

func TestResponseIDsAndTerminalUsage(t *testing.T) {
	for _, terminal := range []string{"response.completed", "response.incomplete", "response.failed"} {
		t.Run(terminal, func(t *testing.T) {
			start := "id: 100\nevent: response.output_item.added\n" + frame(`{ "type":"response.output_item.added","output_index":0,"item":{"id":"A"} }`) +
				frame(`{"type":"response.output_text.delta","output_index":1,"item_id":""}`) +
				frame(`{"type":"response.output_text.delta","output_index":1,"item_id":"B"}`)
			rest := frame(`{"delta":9007199254740993,"item_id":"newA","output_index":0,"type":"response.output_text.delta"}`) +
				frame(`{"item":{"id":"newB"},"output_index":1,"type":"response.output_item.done"}`) +
				"event: " + terminal + "\n" + frame(`{"response":{"output":[{"id":"newA"},{"id":"newB"}],"usage":{"input_tokens":7,"input_tokens_details":{"cached_tokens":3},"output_tokens":5}},"type":"`+terminal+`"}`)
			up := localUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/responses" {
					t.Error(r.URL)
				}
				fmt.Fprint(w, start+rest)
			})
			w, m := run(config.Default(), up, "/responses", streaming)
			want := start + strings.NewReplacer("newA", "A", "newB", "B").Replace(rest)
			if w.Body.String() != want || m.InputTokens != 7 || m.CachedTokens != 3 || m.OutputTokens != 5 || m.usages != 1 || m.UpstreamStatus != 200 {
				t.Fatalf("got %q %+v", w.Body, m)
			}
		})
	}
}

type countedBody struct {
	io.Reader
	closes int
}

func (b *countedBody) Close() error {
	b.closes++
	return nil
}

func TestPreOutputRetry(t *testing.T) {
	prefix := frame(`{"type":"response.created","response":{"id":"first"}}`) + frame(`{"type":"response.queued"}`) + frame(`{"type":"response.in_progress"}`)
	failure := frame(`{"type":"response.failed","response":{"error":{"code":"temporary"},"output":[],"usage":{"output_tokens":4}}}`)
	success := frame(`{"type":"response.created","response":{"id":"second"}}`) + frame(`{"type":"response.completed","response":{"usage":{"output_tokens":9}}}`)
	output := frame(`{"type":"response.output_text.delta","delta":"visible"}`)
	pad := func(id string, n int) string {
		s := frame(fmt.Sprintf(`{"type":"response.created","response":{"id":%q},"pad":""}`, id))
		return strings.Replace(s, `""`, `"`+strings.Repeat("x", n-len(s))+`"`, 1)
	}
	const limit = 256 << 10
	firstCreated := pad("resp_1", 150<<10)
	secondCreated := pad("resp_2", 150<<10)
	secondFailure := frame(`{"type":"response.failed","response":{"error":{"code":"another"},"output":[],"usage":{"output_tokens":1}}}`)
	visibleRetry := secondCreated + output + secondFailure
	for _, tc := range []struct {
		name, first, replay  string
		status, calls, usage int
	}{
		{"silent success", prefix + failure, success, 200, 2, 9},
		{"exact limit", pad("resp_1", limit-len(failure)) + failure, success, 200, 2, 9},
		{"overflow", pad("resp_1", limit+1) + failure, "", 200, 1, 4},
		{"retry HTTP failure", prefix + failure, "rejected", 503, 2, 4},
		{"retry transport failure", prefix + failure, "", 0, 2, 4},
		{"retry SSE failure", prefix + failure, strings.Replace(failure, "temporary", "another", 1), 200, 2, 4},
		{"retry broken stream", prefix + failure, frame(`{"type":"response.queued"}`), 200, 2, 4},
		{"large prelude broken retry", firstCreated + failure, secondCreated, 200, 2, 4},
		{"large prelude failed retry", firstCreated + failure, secondCreated + secondFailure, 200, 2, 4},
		{"large prelude retry sentinel only", firstCreated + failure, secondCreated + frame("[DONE]"), 200, 2, 4},
		{"large prelude retry visible output", firstCreated + failure, visibleRetry, 200, 2, 1},
		{"output committed", prefix + output + failure, "", 200, 1, 4},
		{"embedded output", strings.Replace(failure, "[]", `[{"id":"id"}]`, 1), "", 200, 1, 4},
		{"independent error", prefix + "event: error\n" + frame(`{"usage":{"output_tokens":2}}`) + failure, "", 200, 1, 2},
		{"invalid body", strings.Replace(failure, "temporary", "invalid_request_body", 1), "", 200, 1, 4},
		{"invalid request", strings.Replace(failure, `"code":"temporary"`, `"type":"invalid_request_error"`, 1), "", 200, 1, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			first := &countedBody{Reader: strings.NewReader(tc.first)}
			up := upstreamFunc(func(_ context.Context, req core.UpstreamRequest) (*http.Response, error) {
				calls++
				if string(req.Body) != `{"model":"both","stream":true}` || req.Header.Get("X-Initiator") != "user" || req.Path != "/v1/responses" || calls > tc.calls {
					t.Fatalf("request %d: %s %v", calls, req.Body, req.Header)
				}
				if calls == 1 {
					return &http.Response{StatusCode: 200, Body: first}, nil
				}
				if first.closes != 1 {
					t.Fatalf("first body closed %d times before retry", first.closes)
				}
				if tc.status == 0 {
					return nil, io.ErrUnexpectedEOF
				}
				return reply(tc.status, tc.replay), nil
			})
			w, m := run(config.Default(), up, responsesPath, streaming)
			if first.closes != 1 {
				t.Fatalf("first body closed %d times", first.closes)
			}
			want := tc.first
			if tc.replay == success || tc.replay == visibleRetry {
				want = tc.replay
			}
			if (m.Error == "") != (tc.replay == success) {
				t.Fatalf("unexpected error metadata: %q", m.Error)
			}
			if calls != tc.calls || w.Body.String() != want || m.OutputTokens != tc.usage || m.usages != 1 || tc.status != 0 && m.UpstreamStatus != tc.status {
				t.Fatalf("calls=%d body length=%d want=%d meta=%+v", calls, w.Body.Len(), len(want), m)
			}
		})
	}
}

type disconnectWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
	meta   *metadata
	seen   int
}

func (w *disconnectWriter) Write(p []byte) (int, error) {
	w.seen = w.meta.OutputTokens
	w.cancel()
	return 0, io.ErrClosedPipe
}

func TestTerminalBeforeDisconnect(t *testing.T) {
	m := new(metadata)
	ctx, cancel := context.WithCancel(core.WithMeta(context.Background(), m))
	defer cancel()
	w := &disconnectWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, meta: m}
	up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
		return reply(200, frame(`{"type":"response.completed","response":{"usage":{"output_tokens":42}}}`)), nil
	})
	r := httptest.NewRequestWithContext(ctx, "POST", responsesPath, strings.NewReader(streaming))
	handler(config.Default(), up).ServeHTTP(w, r)
	if w.seen != 42 || m.usages != 1 || m.UpstreamStatus != 200 || m.Error != "" || w.Code != 200 {
		t.Fatalf("tokens at disconnect=%d meta=%+v", w.seen, m)
	}
}
