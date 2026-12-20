// Package sse reads and writes Server-Sent Events.
//
// The reader has no fixed line-length limit below MaxEventBytes, because
// Copilot frames can carry large encrypted reasoning payloads (a
// bufio.Scanner with its default 64 KiB limit would fail on them).
package sse

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
)

// MaxEventBytes is the largest single event the reader accepts.
const MaxEventBytes = 32 << 20

// ErrEventTooLarge is returned when an event exceeds MaxEventBytes.
var ErrEventTooLarge = errors.New("sse: event too large")

// Event is one parsed SSE event. Comment-only blocks are skipped.
type Event struct {
	// Event is the "event:" field, empty when absent.
	Event string
	// Data is the "data:" lines joined with "\n".
	Data []byte
	// ID is the "id:" field, empty when absent.
	ID string
}

// IsDone reports whether the event is the OpenAI "[DONE]" sentinel.
func (e Event) IsDone() bool { return bytes.Equal(bytes.TrimSpace(e.Data), []byte("[DONE]")) }

// Reader parses an SSE stream.
type Reader struct {
	r *bufio.Reader
}

// NewReader returns a Reader for r.
func NewReader(r io.Reader) *Reader { return &Reader{r: bufio.NewReaderSize(r, 64<<10)} }

// Next returns the next event. It returns io.EOF after the last complete
// event. A final event without a terminating blank line is still returned
// before io.EOF. LF and CRLF line endings are accepted.
func (r *Reader) Next() (Event, error) {
	var (
		ev      Event
		data    bytes.Buffer
		hasData bool
		hasAny  bool
		size    int
	)
	finish := func() (Event, error) {
		ev.Data = data.Bytes()
		return ev, nil
	}
	for {
		line, err := r.readLine()
		eof := errors.Is(err, io.EOF)
		if err != nil && !eof {
			return Event{}, err
		}
		if len(line) == 0 || line[0] != ':' {
			size += len(line)
			if size > MaxEventBytes {
				return Event{}, ErrEventTooLarge
			}
		}
		switch {
		case len(line) == 0:
			if hasAny {
				return finish()
			}
		case line[0] == ':':
			// Comment line, ignored.
		default:
			field, value := line, []byte(nil)
			if i := bytes.IndexByte(line, ':'); i >= 0 {
				field, value = line[:i], line[i+1:]
				if len(value) > 0 && value[0] == ' ' {
					value = value[1:]
				}
			}
			switch string(field) {
			case "event":
				ev.Event = string(value)
				hasAny = true
			case "data":
				if hasData {
					data.WriteByte('\n')
				}
				data.Write(value)
				hasData = true
				hasAny = true
			case "id":
				ev.ID = string(value)
				hasAny = true
			}
		}
		if eof {
			if hasAny {
				return finish()
			}
			return Event{}, io.EOF
		}
	}
}

// readLine returns one line without its line ending.
func (r *Reader) readLine() ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > MaxEventBytes {
			return nil, ErrEventTooLarge
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return trimEOL(buf), err
		}
		return trimEOL(buf), nil
	}
}

func trimEOL(b []byte) []byte {
	b = bytes.TrimSuffix(b, []byte("\n"))
	return bytes.TrimSuffix(b, []byte("\r"))
}

// Writer writes SSE frames to an http.ResponseWriter and flushes after each
// frame. It is safe for concurrent use (keepalive goroutine + main loop).
type Writer struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	rc      *http.ResponseController
	started bool
}

// NewWriter returns a Writer for w. Headers are sent by Start or by the
// first write.
func NewWriter(w http.ResponseWriter) *Writer {
	return &Writer{w: w, rc: http.NewResponseController(w)}
}

// SetHeaders sets the standard SSE response headers on h.
func SetHeaders(h http.Header) {
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	h.Del("Content-Length")
}

// Start sends the SSE headers with the given status, once.
func (s *Writer) Start(status int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startLocked(status)
}

// Started reports whether headers have been sent.
func (s *Writer) Started() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

func (s *Writer) startLocked(status int) error {
	if s.started {
		return nil
	}
	SetHeaders(s.w.Header())
	s.w.WriteHeader(status)
	s.started = true
	return s.flushLocked()
}

func (s *Writer) flushLocked() error {
	if err := s.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

// Raw writes b as-is (it must already be a complete SSE frame) and flushes.
func (s *Writer) Raw(b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.startLocked(http.StatusOK); err != nil {
		return err
	}
	if _, err := s.w.Write(b); err != nil {
		return err
	}
	return s.flushLocked()
}

// Data writes "data: <payload>\n\n".
func (s *Writer) Data(payload []byte) error { return s.Raw(Frame("", payload)) }

// Event writes "event: <name>\ndata: <payload>\n\n".
func (s *Writer) Event(name string, payload []byte) error { return s.Raw(Frame(name, payload)) }

// Comment writes ": <text>\n\n", for example ": keepalive".
func (s *Writer) Comment(text string) error { return s.Raw([]byte(fmt.Sprintf(": %s\n\n", text))) }

// Done writes "data: [DONE]\n\n".
func (s *Writer) Done() error { return s.Raw([]byte("data: [DONE]\n\n")) }

// Frame encodes one SSE frame. Multi-line payloads become several data lines.
func Frame(event string, payload []byte) []byte {
	var b bytes.Buffer
	if event != "" {
		b.WriteString("event: ")
		b.WriteString(event)
		b.WriteByte('\n')
	}
	for _, line := range bytes.Split(payload, []byte("\n")) {
		b.WriteString("data: ")
		b.Write(bytes.TrimSuffix(line, []byte("\r")))
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	return b.Bytes()
}
