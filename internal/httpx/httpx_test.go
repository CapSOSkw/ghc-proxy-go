package httpx

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCheckDepth(t *testing.T) {
	ok := strings.Repeat("[", 100) + strings.Repeat("]", 100)
	if err := CheckDepth([]byte(ok), 100); err != nil {
		t.Fatalf("depth 100 rejected: %v", err)
	}
	bad := strings.Repeat("[", 101) + strings.Repeat("]", 101)
	if err := CheckDepth([]byte(bad), 100); err != ErrTooDeep {
		t.Fatalf("depth 101 accepted: %v", err)
	}
	inString := `{"a":"` + strings.Repeat("[", 500) + `\" ["}`
	if err := CheckDepth([]byte(inString), 100); err != nil {
		t.Fatalf("brackets in string counted: %v", err)
	}
}

func TestReadJSONBodyLimits(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`))
	if _, err := ReadJSONBody(r, 7); err != nil {
		t.Fatalf("exact-size body rejected: %v", err)
	}
	r = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}`))
	if _, err := ReadJSONBody(r, 6); err == nil {
		t.Fatal("oversized body accepted")
	}
	r = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":`))
	if _, err := ReadJSONBody(r, 100); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}

func TestDecodeKeepsLargeIntegers(t *testing.T) {
	m, err := Decode([]byte(`{"n":9007199254740993}`))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(m)
	if string(out) != `{"n":9007199254740993}` {
		t.Fatalf("round trip changed number: %s", out)
	}
}

func TestStripClientCredentials(t *testing.T) {
	h := http.Header{}
	for _, k := range []string{"authorization", "x-api-key", "api-key", "cookie", "proxy-authorization", "x-goog-api-key", "anthropic-beta"} {
		h.Set(k, "v")
	}
	StripClientCredentials(h)
	if len(h) != 1 || h.Get("anthropic-beta") != "v" {
		t.Fatalf("headers left: %v", h)
	}
}

func TestApplyRetryAfterPolicy(t *testing.T) {
	h := http.Header{"Retry-After": {"61"}}
	ApplyRetryAfterPolicy(h, 429)
	if h.Get("x-should-retry") != "false" {
		t.Fatal("x-should-retry not set for 61s")
	}
	h = http.Header{"Retry-After": {"60"}}
	ApplyRetryAfterPolicy(h, 429)
	if h.Get("x-should-retry") != "" {
		t.Fatal("x-should-retry set for 60s")
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if got := RetryAfterSeconds("120", now); got != 120 {
		t.Fatalf("seconds: %d", got)
	}
	date := now.Add(90 * time.Second).Format(http.TimeFormat)
	if got := RetryAfterSeconds(date, now); got != 90 {
		t.Fatalf("http date: %d", got)
	}
	if got := RetryAfterSeconds("junk", now); got != 0 {
		t.Fatalf("junk: %d", got)
	}
}

func TestStripClientCredentialsNonCanonicalKeys(t *testing.T) {
	h := http.Header{"authorization": {"Bearer leaked"}, "x-api-key": {"leaked"}, "X-API-KEY": {"leaked"}, "keep": {"v"}}
	StripClientCredentials(h)
	if len(h) != 1 || h["keep"][0] != "v" {
		t.Fatalf("headers left: %v", h)
	}
}

func TestDecodeRejectsTrailingData(t *testing.T) {
	for _, in := range []string{`{"a":1} junk`, `{"a":1}{"b":2}`} {
		if _, err := Decode([]byte(in)); err == nil {
			t.Errorf("Decode(%q) accepted trailing data", in)
		}
	}
	if _, err := Decode([]byte("{\"a\":1}\n  ")); err != nil {
		t.Errorf("trailing whitespace rejected: %v", err)
	}
}

func TestCheckDepthRejectsUnbalanced(t *testing.T) {
	in := strings.Repeat("]", 105) + strings.Repeat("[", 105)
	if err := CheckDepth([]byte(in), 100); err != ErrUnbalanced {
		t.Fatalf("err = %v, want ErrUnbalanced", err)
	}
}
