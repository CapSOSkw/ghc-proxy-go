package openai

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

const streaming = `{"model":"alias","stream":true}`

func frame(data string) string { return "data: " + data + "\n\n" }

func TestChatStream(t *testing.T) {
	const tail = `{ "choices": [], "usage": {"prompt_tokens":70,"completion_tokens":18,"prompt_tokens_details":{"cached_tokens":9}} }`
	first := frame(`{"choices":[{"delta":{"tool_calls":[{"index":2,"function":{"name":"test"}},{"index":5,"function":{"arguments":"x"}}]}}]}`)
	second := frame(`{"choices":[{"delta":{"content":"ok","tool_calls":[{"index":5},{"index":0},{"index":2}]}},{"index":1,"delta":{"tool_calls":[{"index":9}]}}]}`)
	last := frame(`{"choices":[{"finish_reason":"tool_calls"}]}`) + frame(tail)
	want := frame(`{"choices":[{"delta":{"content":null,"tool_calls":[{"function":{"arguments":"","name":"test"},"index":0},{"function":{"arguments":"x"},"index":1}]}}]}`) +
		frame(`{"choices":[{"delta":{"content":"ok","tool_calls":[{"index":1},{"index":2},{"index":0}]}},{"delta":{"content":null,"tool_calls":[{"index":0}]},"index":1}]}`) + last + frame("[DONE]")
	for _, end := range []string{"", frame("[DONE]"), "broken"} {
		t.Run(end, func(t *testing.T) {
			up := localUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/chat/completions" {
					t.Error(r.URL)
				}
				if end == "broken" {
					w.Header().Set("Content-Length", "10000")
				}
				fmt.Fprint(w, first+second+last+end)
			})
			w, m := run(config.Default(), up, chatPath, streaming)
			expected := want
			if end == "broken" {
				expected = strings.TrimSuffix(want, frame("[DONE]"))
			}
			if (end == "broken") != (m.Error == "upstream_stream_error") {
				t.Errorf("stream error metadata: %q", m.Error)
			}
			if w.Body.String() != expected || !w.Flushed || w.Header().Get("Content-Type") != "text/event-stream; charset=utf-8" || w.Header().Get("Cache-Control") != "no-cache" || w.Header().Get("X-Accel-Buffering") != "no" {
				t.Errorf("got %s %v", w.Body, w.Header())
			}
			if !m.Stream || m.UpstreamStatus != 200 || m.UpstreamModel != "both" || m.InputTokens != 70 || m.OutputTokens != 18 || m.CachedTokens != 9 || m.usages != 1 {
				t.Fatalf("meta: %+v", m)
			}
		})
	}
}

func TestChatIdleKeepalive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
			r, w := io.Pipe()
			go func() {
				defer w.Close()
				time.Sleep(29 * time.Second)
				io.WriteString(w, frame("{}"))
				time.Sleep(31 * time.Second)
			}()
			return &http.Response{StatusCode: 200, Body: r}, nil
		})
		w, _ := run(config.Default(), up, chatPath, streaming)
		if w.Body.String() != frame("{}")+": keepalive\n\n"+frame("[DONE]") {
			t.Fatalf("idle: %q", w.Body)
		}
	})
}

func TestKeepaliveAcrossHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.Default()
		cfg.SSEKeepaliveInterval = config.Duration(time.Second)
		up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
			// The first comment is due at 500 ms, then one per second.
			time.Sleep(1400 * time.Millisecond)
			r, w := io.Pipe()
			go func() {
				defer w.Close()
				time.Sleep(200 * time.Millisecond)
				io.WriteString(w, frame(`{"type":"response.completed"}`))
			}()
			return &http.Response{StatusCode: 200, Body: r}, nil
		})
		w, _ := run(cfg, up, responsesPath, streaming)
		if w.Body.String() != strings.Repeat(": keepalive\n\n", 2)+frame(`{"type":"response.completed"}`) {
			t.Fatalf("through 1600 ms: %q", w.Body)
		}
	})
}

func TestLargeMediaGraceWindow(t *testing.T) {
	body := `{"model":"both","stream":true,"input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` +
		strings.Repeat("A", 640<<10) + `","format":"wav"}}]}]}`
	for _, tc := range []struct {
		name                   string
		grace, interval, delay time.Duration
		status                 int
	}{
		{"before first heartbeat", 500 * time.Millisecond, 30 * time.Second, 4 * time.Second, 413},
		{"bounded wait", 500 * time.Millisecond, 30 * time.Second, 6 * time.Second, 200},
		{"short interval", 500 * time.Millisecond, time.Second, 1100 * time.Millisecond, 200},
		{"immediate", 0, time.Second, 0, 200},
		{"disabled", time.Second, 0, 10 * time.Second, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := config.Default()
				cfg.MediaOptimization.TargetMiB = 1
				cfg.ResponsesPreHeaderGrace = config.Duration(tc.grace)
				cfg.SSEKeepaliveInterval = config.Duration(tc.interval)
				up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
					time.Sleep(tc.delay)
					return reply(413, "upstream rejection"), nil
				})
				w, m := run(cfg, up, responsesPath, body)
				if w.Code != tc.status || m.UpstreamStatus != 413 || m.Error != "request_too_large" {
					t.Fatal(w.Code, w.Body, m)
				}
				if tc.status == 413 {
					if w.Body.String() != "upstream rejection" {
						t.Fatal(w.Body)
					}
				} else if !strings.HasPrefix(w.Body.String(), ": keepalive\n\nevent: error\n") || !strings.Contains(w.Body.String(), `"status":413`) {
					t.Fatal(w.Body)
				}
			})
		})
	}
}

func TestGraceWindow(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		grace, interval, delay time.Duration
		status, beats          int
	}{
		{"early HTTP", 500 * time.Millisecond, 30 * time.Second, 499 * time.Millisecond, 429, 0},
		{"early success", 500 * time.Millisecond, 30 * time.Second, 499 * time.Millisecond, 200, 0},
		{"late HTTP", 500 * time.Millisecond, 30 * time.Second, 501 * time.Millisecond, 429, 1},
		{"disabled", 0, 0, 10 * time.Second, 429, 0},
		{"zero grace", 0, time.Second, 0, 429, 1},
		{"clamp", 9 * time.Second, 30 * time.Second, 5001 * time.Millisecond, 500, 1},
		{"interval", 9 * time.Second, time.Second, 2100 * time.Millisecond, 429, 2},
		{"transport", 0, time.Second, 100 * time.Millisecond, 0, 1},
		{"late success", 0, time.Second, 100 * time.Millisecond, 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := config.Default()
				cfg.ResponsesPreHeaderGrace = config.Duration(tc.grace)
				cfg.SSEKeepaliveInterval = config.Duration(tc.interval)
				body := `{"error":{"message":"rate limit"}}`
				if tc.status == 200 {
					body = frame(`{"type":"response.completed"}`)
				}
				up := upstreamFunc(func(context.Context, core.UpstreamRequest) (*http.Response, error) {
					time.Sleep(tc.delay)
					if tc.status == 0 {
						return nil, errors.New("synthetic transport failure")
					}
					r := reply(tc.status, body)
					r.Header.Set("Retry-After", "90")
					return r, nil
				})
				w, m := run(cfg, up, responsesPath, streaming)
				if m.UpstreamStatus != tc.status || (m.Error != "") != (tc.status != 200) {
					t.Fatal(m)
				}
				prefix := strings.Repeat(": keepalive\n\n", tc.beats)
				if tc.beats == 0 || tc.status == 200 {
					if w.Code != tc.status || w.Body.String() != prefix+body || tc.status == 429 && w.Header().Get("Retry-After") != "90" {
						t.Errorf("%d %q", w.Code, w.Body)
					}
					return
				}
				status, ra := tc.status, "90"
				if tc.status == 0 {
					status, ra = 502, ""
				}
				want := prefix + "event: error\n" + frame(fmt.Sprintf(`{"code":"upstream_error","message":"Upstream request failed","param":null,"retry_after":%q,"sequence_number":0,"status":%d,"type":"error"}`, ra, status))
				if w.Code != 200 || w.Body.String() != want || !w.Flushed {
					t.Fatalf("got %d %q", w.Code, w.Body)
				}
			})
		})
	}
}

func TestClientDisconnect(t *testing.T) {
	for _, path := range []string{chatPath, responsesPath} {
		t.Run(path, func(t *testing.T) {
			started := make(chan struct{})
			canceled := make(chan struct{})
			stop := make(chan struct{})
			up := localUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				close(started)
				if path == chatPath {
					fmt.Fprint(w, frame("{}"))
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-stop:
				}
			})
			cfg := config.Default()
			cfg.ResponsesPreHeaderGrace = config.Duration(10 * time.Millisecond)
			srv := httptest.NewServer(handler(cfg, up))
			defer srv.Close()
			defer close(stop)
			client := srv.Client()
			client.Timeout = 5 * time.Second
			resp, err := client.Post(srv.URL+path, "application/json", strings.NewReader(streaming))
			if err != nil {
				t.Fatal(err)
			}
			line, err := bufio.NewReader(resp.Body).ReadString('\n')
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				resp.Body.Close()
				t.Fatal("upstream did not receive request")
			}
			resp.Body.Close()
			if err != nil || path == responsesPath && line != ": keepalive\n" {
				t.Fatalf("first line %q %v", line, err)
			}
			select {
			case <-canceled:
			case <-time.After(3 * time.Second):
				t.Fatal("upstream still running")
			}
		})
	}
}
