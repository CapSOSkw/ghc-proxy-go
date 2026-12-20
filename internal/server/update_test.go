package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUpdateAction(t *testing.T) {
	ready := make(chan func() error, 1)
	calls := 0
	handler := updateHandler(nil, func(context.Context, *http.Client, string) (string, func() error, error) {
		calls++
		switch calls {
		case 1:
			return "", nil, errors.New("download failed")
		case 2:
			return "v0.1.0", nil, nil
		default:
			return "v0.2.0", func() error { return nil }, nil
		}
	}, ready)
	post := func(header string, code int, content string) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/update", nil)
		r.Header.Set("X-GHC-Update", header)
		handler(w, r)
		if w.Code != code || !strings.Contains(w.Body.String(), content) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	post("", 400, "dashboard")
	post("latest", 502, "download failed")
	post("latest", 200, `"restarting":false`)
	post("latest", 200, `"restarting":true`)
	post("latest", 409, "already")
	if calls != 3 || len(ready) != 1 {
		t.Fatal(calls, len(ready))
	}
}
