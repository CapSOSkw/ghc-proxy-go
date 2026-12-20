package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

func testMediaPNG(t *testing.T, transparent bool) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 640, 320))
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range img.Pix {
		img.Pix[i] = byte(rng.Uint32())
		if i%4 == 3 {
			img.Pix[i] = 255
		}
	}
	if transparent {
		img.Pix[3] = 254
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(b.Bytes())
}

func TestMediaPreservesInputsAndParallelBatch(t *testing.T) {
	clip := "data:audio/wav;base64," + strings.Repeat("M", 512)
	screenshot := "data:image/png;base64," + strings.Repeat("P", 512)
	extra := strings.Repeat("A", 512)
	audio := `{"type":"input_audio","audio_url":"` + clip + `"}`
	img := `{"type":"input_image","image_url":"` + screenshot + `"}`
	raw := `{"type":"input_audio","input_audio":{"data":"` + extra + `","format":"wav"}}`
	file := `{"type":"input_file","file_data":"` + clip + `"}`
	untouched := `{"type":"input_audio","audio_url":"https://example.com/keep"},{"type":"input_text","text":"data:image/png;base64,not media"},{"type":"input_file","file_data":"data:application/pdf;base64,abc"}`
	old := `{"type":"function_call_output","call_id":"old","output":[` + audio + "," + img + "," + raw + "," + file + "," + untouched + `]}`
	pending := `{"type":"function_call","call_id":"x"},{"type":"custom_tool_call","call_id":"y"},
	{"type":"function_call_output","call_id":"x","output":[` + audio + `]},
	{"type":"custom_tool_call_output","call_id":"y","output":[` + img + `]}`
	input := `{"n":999999999999999999,"input":[` + img + `,{"role":"user","content":[` + raw + `]},
	{"type":"function_call","call_id":"old"},` + old + `,{"role":"assistant","content":"ok"},
	{"role":"user","content":[` + file + `]},` + pending + `]}`
	obj, err := httpx.Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	images, audios, user := mediaBytes(obj)
	if images != 3*len(screenshot) || audios != 4*len(clip)+2*len(extra) || user != len(screenshot)+len(extra)+len(clip) {
		t.Fatal(images, audios, user)
	}
	req := core.UpstreamRequest{Body: []byte(input), Header: http.Header{"Original": {"yes"}}}
	out, stats, ok := optimizeMedia(t.Context(), req, 1, 0, 75)
	if !ok || stats != (mediaStats{Deduplicated: 2, Omitted: 2}) || string(req.Body) != input || req.Header.Get("Original") != "yes" {
		t.Fatalf("changed=%v stats=%+v", ok, stats)
	}
	for _, keep := range []string{pending, untouched, raw, file, `"n":999999999999999999`, `"call_id":"old","output"`, "(duplicate)", "Earlier audio omitted due to request size"} {
		if !bytes.Contains(out.Body, []byte(keep)) {
			t.Fatal("lost", keep)
		}
	}
	if _, err := httpx.Decode(out.Body); err != nil {
		t.Fatal(err)
	}
}

func TestMediaExactBudgetAndUserCopies(t *testing.T) {
	data := testMediaPNG(t, false)
	img := `{"type":"input_image","image_url":"` + data + `","detail":"high"}`
	message := `{"role":"user","content":[` + img + `]}`
	tool := `{"type":"function_call_output","call_id":"f","output":[` + img + `]}`
	input := `{"input":[` + message + `,{"type":"function_call","call_id":"f"},` + tool + `,{"role":"assistant","content":"<ok>"},{"role":"user","content":"next"}]}`
	req := core.UpstreamRequest{Body: []byte(input)}
	out, stats, ok := optimizeMedia(t.Context(), req, len(input)-1, 320, 75)
	if !ok || stats != (mediaStats{Compressed: 1}) || !bytes.Contains(out.Body, []byte(message)) || out.Header.Get("Copilot-Vision-Request") != "true" {
		t.Fatal(ok, stats)
	}
	obj, err := httpx.Decode(out.Body)
	if err != nil {
		t.Fatal(err)
	}
	part := object(array(object(array(obj["input"])[2])["output"])[0])
	url, _ := part["image_url"].(string)
	if part["detail"] != "high" || !strings.HasPrefix(url, "data:image/jpeg;base64,") {
		t.Fatal("unexpected preview")
	}
	imgData, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(url, "data:image/jpeg;base64,"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(imgData))
	if err != nil || cfg.Width != 320 || cfg.Height != 160 {
		t.Fatal(cfg, err)
	}
	same, _, _ := optimizeMedia(t.Context(), req, len(out.Body), 320, 75)
	if !bytes.Equal(out.Body, same.Body) {
		t.Fatal("changed at exact target")
	}
	smaller, stats, ok := optimizeMedia(t.Context(), req, len(out.Body)-1, 320, 75)
	if !ok || len(smaller.Body) >= len(out.Body) || stats != (mediaStats{Omitted: 1}) || !bytes.Contains(smaller.Body, []byte(message)) {
		t.Fatal(ok, stats)
	}
	last, stats, ok := optimizeMedia(t.Context(), req, 1, 320, 75)
	if !ok || stats != (mediaStats{Omitted: 1, Compressed: 1}) || !bytes.Contains(last.Body, []byte("data:image/jpeg")) {
		t.Fatal(ok, stats)
	}
	if _, _, ok := optimizeMedia(t.Context(), req, len(input), 320, 75); ok {
		t.Fatal("changed request at target")
	}

	// The two user originals are identical, so the later one must remain
	// full resolution even if the request is still over budget.
	dupe := strings.Replace(input, tool, message, 1)
	out, stats, ok = optimizeMedia(t.Context(), core.UpstreamRequest{Body: []byte(dupe)}, 1, 320, 75)
	if !ok || stats != (mediaStats{Deduplicated: 1}) || bytes.Count(out.Body, []byte(data)) != 1 || !bytes.Contains(out.Body, []byte(`"call_id":"f"},`+message)) {
		t.Fatal(ok, stats)
	}
}

func TestMediaPreviewSafety(t *testing.T) {
	data := testMediaPNG(t, false)
	prefix, encoded, _ := strings.Cut(data, ",")
	src, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	oversized := bytes.Clone(src)
	binary.BigEndian.PutUint32(oversized[16:], 12000)
	binary.BigEndian.PutUint32(oversized[20:], 12000)
	binary.BigEndian.PutUint32(oversized[29:], crc32.ChecksumIEEE(oversized[12:29]))
	for name, uri := range map[string]string{
		"transparent":     testMediaPNG(t, true),
		"bad content":     prefix + ",AAAA",
		"bad encoding":    prefix + ",%%",
		"animation":       prefix + "," + base64.StdEncoding.EncodeToString(append(src, "acTL"...)),
		"too many pixels": prefix + "," + base64.StdEncoding.EncodeToString(oversized),
		"unsupported":     "data:image/gif;base64," + encoded,
	} {
		t.Run(name, func(t *testing.T) {
			b := previewBudget{}
			if out := b.preview(t.Context(), uri, 320, 75); out != "" {
				t.Fatal("unexpected preview")
			}
		})
	}
	b := previewBudget{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if b.preview(ctx, data, 320, 75) != "" || b.preview(t.Context(), data, 0, 75) != "" || b.preview(t.Context(), data, maxPreviewEdge+1, 75) != "" {
		t.Fatal("preview should not be attempted")
	}
}

func TestMediaToolDuplicatesUnderPressure(t *testing.T) {
	a := strings.Repeat("A", 512)
	b := strings.Repeat("B", 512)
	first := `{"type":"input_audio","input_audio":{"format":"wav","data":"` + a + `"}}`
	second := `{"input_audio":{"data":"` + a + `","format":"wav"},"type":"input_audio"}`
	third := strings.Replace(first, a, b, 1)
	input := `{"input":[{"type":"function_call_output","call_id":"id","output":[` + first + "," + second + "," + third + `]},{"role":"assistant","content":"ok"}]}`
	req := core.UpstreamRequest{Body: []byte(input)}
	for _, tc := range []struct {
		target       int
		want         mediaStats
		keepA, keepB bool
	}{
		{len(input) - 1, mediaStats{Deduplicated: 1}, true, true},
		{len(input) - 700, mediaStats{Deduplicated: 1, Omitted: 1}, true, false},
		{1, mediaStats{Deduplicated: 1, Omitted: 2}, false, false},
	} {
		out, stats, ok := optimizeMedia(t.Context(), req, tc.target, 0, 75)
		if !ok || stats != tc.want || bytes.Contains(out.Body, []byte(first)) || bytes.Contains(out.Body, []byte(second)) != tc.keepA || bytes.Contains(out.Body, []byte(third)) != tc.keepB || bytes.Contains(out.Body, []byte("later attachment")) {
			t.Fatal(ok, stats, string(out.Body))
		}
	}
}

func TestMediaNoUnhelpfulRewrite(t *testing.T) {
	old := `{"input":[{"type":"function_call_output","output":[{"type":"input_audio","input_audio":{"data":"A"}}]},{"role":"assistant","content":"ok"}]}`
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	large := strings.Replace(old, `"A"`, `"`+strings.Repeat("A", 512)+`"`, 1)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		body string
	}{
		{"marker would be larger", t.Context(), old},
		{"cancelled", ctx, large},
		{"invalid JSON", t.Context(), large[:len(large)-1]},
		{"ambiguous input", t.Context(), `{"input":[],` + large[1:]},
		{"unconsumed", t.Context(), strings.Replace(large, `"assistant"`, `"user"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := core.UpstreamRequest{Body: []byte(tc.body)}
			out, stats, ok := optimizeMedia(tc.ctx, req, 1, 320, 75)
			if ok || stats != (mediaStats{}) || string(out.Body) != tc.body {
				t.Fatal(ok, stats)
			}
		})
	}
}

func TestMediaJPEGPreview(t *testing.T) {
	data := testMediaPNG(t, false)
	b := previewBudget{}
	j := b.preview(t.Context(), data, 640, 95)
	resized := b.preview(t.Context(), j, 320, 75)
	if resized == "" || len(resized) >= len(j) {
		t.Fatal("expected a smaller JPEG")
	}
	b.pixels = 4 * maxPreviewPixels
	if b.preview(t.Context(), data, 320, 75) != "" {
		t.Fatal("exceeded pixel budget")
	}
	b = previewBudget{attempts: 32}
	if b.preview(t.Context(), data, 320, 75) != "" {
		t.Fatal("exceeded decode budget")
	}
}
