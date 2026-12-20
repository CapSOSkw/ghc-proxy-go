package reqlog

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/sse"
)

func TestRingMetadataOnly(t *testing.T) {
	l := New(2)
	h := l.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := core.MetaFrom(r.Context())
		m.SetModel("alias", "resolved")
		m.SetStream(true)
		m.SetUpstreamStatus(403)
		m.SetUsage(123, 456, 7)
		m.SetError("rate_limited")
		w.WriteHeader(429)
		w.Write([]byte("secret-response"))
	}))
	for _, path := range []string{"/v1/chat/completions", "/chat/completions", "/responses", "/v1/messages/count_tokens", "/v1/messages", "/v1/responses"} {
		r := httptest.NewRequest("POST", path+"?key=secret-query", strings.NewReader("secret-prompt"))
		r.Header.Set("Authorization", "Bearer secret-token")
		r.Header.Set("X-Api-Key", "secret-key")
		h.ServeHTTP(httptest.NewRecorder(), r)
		if latest := l.Recent(1); len(latest) != 1 || latest[0].Path != path {
			t.Fatalf("%s: %+v", path, latest)
		}
	}
	for _, path := range []string{"/api/auth/copilot/github/token", "/secret-path", "/api/requests/recent", "/health", "/v1/models/full/"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}
	rows := l.Recent(100)
	if len(rows) != 2 || rows[0].Path != "/v1/responses" || rows[1].Path != "/v1/messages" {
		t.Fatalf("ring: %+v", rows)
	}
	b, err := json.Marshal(rows)
	if err != nil || strings.Contains(string(b), "secret") {
		t.Fatal("leaked data or invalid records")
	}
	x := rows[0]
	if x.ID == "" || x.ID == rows[1].ID || x.StartedAt.IsZero() || x.DurationMs < 0 || x.Method != "POST" || x.Model != "alias" || x.UpstreamModel != "resolved" || !x.Stream || x.Status != 429 || x.UpstreamStatus != 403 || x.InputTokens != 123 || x.OutputTokens != 456 || x.CachedTokens != 7 || x.Error != "rate_limited" {
		t.Fatalf("metadata: %+v", x)
	}
	rows[0].Status = 0
	if l.Recent(1)[0].Status != 429 || len(l.Recent(0)) != 0 {
		t.Fatal("snapshot or limit")
	}
}

func TestRetryAfterAndStreaming(t *testing.T) {
	for _, tc := range []struct {
		code        int
		wait, retry string
	}{
		{403, "61", "false"}, {429, "60", ""}, {503, "Tue, 01 Jan 2030 00:00:00 GMT", ""}, {200, "99", ""},
	} {
		l := New(1)
		w := httptest.NewRecorder()
		l.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", tc.wait)
			if tc.code == 200 {
				if err := sse.NewWriter(w).Data([]byte("chunk")); err != nil {
					t.Fatal(err)
				}
			} else {
				w.WriteHeader(tc.code)
			}
			w.WriteHeader(500)
		})).ServeHTTP(w, httptest.NewRequest("POST", "/responses", nil))
		h := w.Result().Header
		if h.Get("Retry-After") != tc.wait || h.Get("X-Should-Retry") != tc.retry || l.Recent(1)[0].Status != tc.code || w.Code != tc.code {
			t.Errorf("%+v: %v", tc, h)
		}
		if tc.code == 200 && (!w.Flushed || w.Body.String() != "data: chunk\n\n") {
			t.Fatal("SSE did not flush")
		}
	}
}

func TestConcurrentRequests(t *testing.T) {
	const n = 64
	l := New(n)
	h := l.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := core.MetaFrom(r.Context())
		var updates sync.WaitGroup
		updates.Go(func() { m.SetModel("a", "b") })
		updates.Go(func() { m.SetUsage(4, 5, 6) })
		updates.Go(func() { m.SetStream(true) })
		updates.Wait()
		w.Write([]byte("ok"))
	}))
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/responses", nil))
			l.Recent(10)
		})
	}
	wg.Wait()
	ids := map[string]bool{}
	for _, x := range l.Recent(n) {
		if x.Model != "a" || !x.Stream || x.OutputTokens != 5 || x.Status != 200 {
			t.Fatalf("partial record: %+v", x)
		}
		ids[x.ID] = true
	}
	if len(ids) != n {
		t.Errorf("got %d unique records", len(ids))
	}
}
