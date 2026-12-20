package e2e

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func testVideoSession(t *testing.T, p *proxy, upstream *fakeCopilot) {
	upstream.approved.Store(true)
	p.request(t, "POST", authRoot+"device-login", "", false, "", 202)
	eventually(t, "video session login", func() bool {
		status := p.request(t, "GET", "/api/providers/status", "", false, "", 200)
		got := decode[providerStatus](t, status.body)
		return got.SignedIn && got.Models > 0
	})
	assertUpstream(t, upstream.drain(), p.key)

	// Synthetic data URLs keep both turns below the fake's 16 KiB read
	// ceiling. Only the historical tool audio needs to go to fit in 8 KiB.
	image := func(c string) string {
		return `{"type":"input_image","image_url":"data:image/png;base64,` + strings.Repeat(c, 512) + `"}`
	}
	audio := func(c string, n int) string {
		return `{"type":"input_audio","audio_url":"data:audio/wav;base64,` + strings.Repeat(c, n) + `"}`
	}
	old := audio("A", 8192)
	history := `{"role":"user","content":[{"type":"input_text","text":"Edit this video"},` + image("B") + `,` + audio("C", 512) + `]},
		{"type":"function_call","name":"extract","call_id":"old","arguments":"{}"},
		{"type":"function_call_output","call_id":"old","output":[{"type":"input_text","text":"00:01"},` + old + `]},
		{"role":"assistant","content":"Reviewed intro"},
		{"role":"user","content":"Check the next shots"}`
	batch := func(id, frame, clip string) string {
		return fmt.Sprintf(`,
		{"type":"function_call","name":"frame","call_id":"frame%[1]s","arguments":"{}"},
		{"type":"function_call","name":"sound","call_id":"sound%[1]s","arguments":"{}"},
		{"type":"function_call_output","call_id":"frame%[1]s","output":[%[2]s]},
		{"type":"function_call_output","call_id":"sound%[1]s","output":[%[3]s]}`, id, image(frame), audio(clip, 512))
	}
	first := history + batch("1", "D", "E")
	next := first + batch("2", "F", "G")
	for _, turn := range []struct {
		thread, input string
		calls         int
	}{
		{"video-a", first, 2},
		{"video-a", next, 1},
		{"video-b", next, 2},
	} {
		body := `{"model":"` + responsesModel + `","stream":true,"input":[` + turn.input + `]}`
		const path = "/v1/responses"
		reply := p.threadRequest(t, "POST", path, body, true, "", 200, turn.thread)
		assertStream(t, inferenceCase{path: path}, reply.body)
		calls := upstream.drain()
		assertUpstream(t, calls, p.key)
		if len(calls) != turn.calls {
			t.Fatalf("%s: %d upstream calls, want %d", turn.thread, len(calls), turn.calls)
		}
		for i, call := range calls {
			if call.path != path {
				t.Fatalf("unexpected upstream path %s", call.path)
			}
			assertHeaders(t, call, map[string]string{"Copilot-Vision-Request": "true", "X-Initiator": "agent"})
			want := body
			rejected := i < len(calls)-1
			if !rejected {
				want = strings.Replace(body, old, `{"type":"input_text","text":"[Earlier audio omitted due to request size]"}`, 1)
			}
			if (len(call.body) > upstream.responsesLimit) != rejected ||
				!reflect.DeepEqual(decode[any](t, call.body), decode[any](t, want)) {
				t.Fatalf("%s call %d (%d bytes): expected oversized original=%t, only historical audio may change", turn.thread, i+1, len(call.body), rejected)
			}
			t.Logf("%s upstream attempt %d: %d bytes, over limit=%t", turn.thread, i+1, len(call.body), rejected)
		}
	}

	// The dashboard should show one record per client turn, even on retry.
	type record struct {
		Initial   int  `json:"initial_upstream_status"`
		Final     int  `json:"upstream_status"`
		Preflight bool `json:"preflight"`
		Omitted   int  `json:"omitted_media"`
	}
	var rows []record
	eventually(t, "three completed video turns", func() bool {
		recent := p.request(t, "GET", "/api/requests/recent", "", false, "", 200)
		rows = decode[[]record](t, recent.body)
		return len(rows) >= 3
	})
	retry := record{Initial: 413, Final: 200, Omitted: 1}
	preflight := record{Initial: 200, Final: 200, Preflight: true, Omitted: 1}
	if !reflect.DeepEqual(rows, []record{retry, preflight, retry}) {
		t.Fatalf("unexpected video request records: %+v", rows)
	}
}
