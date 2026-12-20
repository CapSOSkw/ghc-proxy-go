// Package httpx holds small HTTP helpers shared by the protocol blocks:
// error envelopes, JSON body reading with limits, and header filtering.
package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MaxJSONDepth is the deepest object/array nesting accepted in a request body.
const MaxJSONDepth = 100

// ErrTooDeep is returned when a JSON body nests deeper than MaxJSONDepth.
var ErrTooDeep = errors.New("json nesting too deep")

// ErrUnbalanced is returned when a closing bracket has no opening bracket.
var ErrUnbalanced = errors.New("json brackets unbalanced")

// WriteJSON writes v as JSON with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":{"message":"internal encode error"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// OpenAIError writes {"error":{"message","type","code","param":null}}.
func OpenAIError(w http.ResponseWriter, status int, typ, code, msg string) {
	WriteJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": typ, "code": code, "param": nil},
	})
}

// AnthropicError writes {"type":"error","error":{"type","message"}}.
func AnthropicError(w http.ResponseWriter, status int, typ, msg string) {
	WriteJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": typ, "message": msg},
	})
}

// ReadJSONBody reads at most max bytes from r.Body, rejects larger bodies,
// checks nesting depth and that the body is one valid JSON value.
func ReadJSONBody(r *http.Request, max int64) ([]byte, error) {
	if r.Body == nil {
		return nil, errors.New("empty request body")
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("request body larger than %d bytes", max)
	}
	if err := CheckDepth(b, MaxJSONDepth); err != nil {
		return nil, err
	}
	if !json.Valid(b) {
		return nil, errors.New("request body is not valid JSON")
	}
	return b, nil
}

// CheckDepth scans raw JSON bytes and fails when nesting exceeds max.
// Strings are skipped so brackets inside them do not count.
func CheckDepth(b []byte, max int) error {
	depth, inStr, esc := 0, false, false
	for _, c := range b {
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			depth++
			if depth > max {
				return ErrTooDeep
			}
		case '}', ']':
			depth--
			if depth < 0 {
				return ErrUnbalanced
			}
		}
	}
	return nil
}

// Decode unmarshals b into a generic value with json.Number for numbers,
// so large integers survive a decode/encode round trip unchanged.
func Decode(b []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var m map[string]any
	if err := d.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("JSON body must be an object")
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after JSON object")
	}
	return m, nil
}

// clientCredentialHeaders are removed before a request goes upstream.
var clientCredentialHeaders = []string{"Authorization", "X-Api-Key", "Api-Key", "Cookie", "Proxy-Authorization", "X-Goog-Api-Key"}

// StripClientCredentials deletes client credential headers from h. Keys
// are matched case-insensitively, so non-canonical map keys are removed too.
func StripClientCredentials(h http.Header) {
	for key := range h {
		for _, k := range clientCredentialHeaders {
			if strings.EqualFold(key, k) {
				delete(h, key)
				break
			}
		}
	}
}

// CopyUpstreamError copies an upstream error response (status, body,
// Content-Type and Retry-After) to w. It reads at most 1 MiB of the body.
func CopyUpstreamError(w http.ResponseWriter, resp *http.Response) {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		w.Header().Set("Retry-After", ra)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

// ApplyRetryAfterPolicy sets x-should-retry: false when status >= 400 and
// Retry-After is a number of seconds greater than 60, so SDK clients do not
// block for a long time on pointless retries.
func ApplyRetryAfterPolicy(h http.Header, status int) {
	if status < 400 {
		return
	}
	ra := strings.TrimSpace(h.Get("Retry-After"))
	if ra == "" {
		return
	}
	if n, err := strconv.Atoi(ra); err == nil && n > 60 {
		h.Set("x-should-retry", "false")
	}
}

// RetryAfterSeconds parses a Retry-After value (seconds or HTTP date)
// relative to now. It returns 0 when absent, invalid or in the past.
func RetryAfterSeconds(v string, now time.Time) int {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil {
		if n > 0 {
			return n
		}
		return 0
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return int((d + time.Second - 1) / time.Second)
		}
	}
	return 0
}
