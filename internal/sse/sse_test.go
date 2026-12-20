package sse

import (
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func readAll(t *testing.T, in string) []Event {
	t.Helper()
	r := NewReader(strings.NewReader(in))
	var out []Event
	for {
		ev, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		out = append(out, ev)
	}
}

func TestReaderParsesEventsCommentsAndCRLF(t *testing.T) {
	in := ": keepalive\n\n" +
		"event: response.created\r\ndata: {\"a\":1}\r\n\r\n" +
		"data: line1\ndata: line2\n\n" +
		"data: [DONE]\n\n"
	got := readAll(t, in)
	if len(got) != 3 {
		t.Fatalf("got %d events, want 3: %+v", len(got), got)
	}
	if got[0].Event != "response.created" || string(got[0].Data) != `{"a":1}` {
		t.Errorf("event 0 = %+v", got[0])
	}
	if string(got[1].Data) != "line1\nline2" {
		t.Errorf("event 1 data = %q", got[1].Data)
	}
	if !got[2].IsDone() {
		t.Errorf("event 2 should be [DONE]")
	}
}

func TestReaderReturnsUnterminatedFinalEvent(t *testing.T) {
	got := readAll(t, "data: {\"x\":1}\n\ndata: tail")
	if len(got) != 2 || string(got[1].Data) != "tail" {
		t.Fatalf("got %+v", got)
	}
}

func TestReaderHandlesFramesLargerThan64KiB(t *testing.T) {
	big := strings.Repeat("a", 3<<20)
	got := readAll(t, "data: "+big+"\n\n")
	if len(got) != 1 || len(got[0].Data) != len(big) {
		t.Fatalf("large frame not read intact")
	}
}

func TestReaderRejectsOversizedEvent(t *testing.T) {
	r := NewReader(strings.NewReader("data: " + strings.Repeat("a", MaxEventBytes+1) + "\n\n"))
	if _, err := r.Next(); !errors.Is(err, ErrEventTooLarge) {
		t.Fatalf("err = %v, want ErrEventTooLarge", err)
	}
}

func TestWriterFramesAndHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	w := NewWriter(rec)
	if err := w.Comment("keepalive"); err != nil {
		t.Fatal(err)
	}
	if err := w.Event("ping", []byte(`{"type":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.Data([]byte("a\nb")); err != nil {
		t.Fatal(err)
	}
	if err := w.Done(); err != nil {
		t.Fatal(err)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	want := ": keepalive\n\nevent: ping\ndata: {\"type\":\"ping\"}\n\ndata: a\ndata: b\n\ndata: [DONE]\n\n"
	if rec.Body.String() != want {
		t.Errorf("body = %q, want %q", rec.Body.String(), want)
	}
	if !rec.Flushed {
		t.Error("writer did not flush")
	}
}

func TestReaderCommentsDoNotCountTowardEventSize(t *testing.T) {
	comment := ": " + strings.Repeat("k", 1<<20) + "\n"
	in := strings.Repeat(comment, 40) + "\ndata: ok\n\n"
	got := readAll(t, in)
	if len(got) != 1 || string(got[0].Data) != "ok" {
		t.Fatalf("got %+v", got)
	}
}
