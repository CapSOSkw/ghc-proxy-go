package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/jsontext"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

func serveNative(w http.ResponseWriter, r *http.Request, d core.Deps, login context.Context, path string, raw []byte) {
	ctx := r.Context()
	meta := core.MetaFrom(ctx)
	reject := func(code, message string) {
		meta.SetError(code)
		httpx.OpenAIError(w, 400, "invalid_request_error", code, message)
	}
	input, code := parseNative(r, path, raw)
	if code == "request_too_large" || int64(len(input.body)) > d.Config.MaxBodyBytes {
		meta.SetError("request_too_large")
		httpx.OpenAIError(w, 413, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	if code != "" {
		reject(code, "Invalid or unsupported request for "+path)
		return
	}
	// Require the exact advertised model and path. Never fall back to a
	// mapped model or send a prompt when the catalog is unavailable.
	catalog, scoped := d.Catalog.(interface {
		GetForLogin(string, context.Context) (core.Model, bool)
	})
	if !scoped || login == nil || login.Done() == nil {
		sendError(w, meta, core.ErrNotSignedIn)
		return
	}
	// Inspect both parents directly. The request's AfterFunc may still be
	// pending, and a buffered body can reach EOF even after cancellation.
	stopped := func() bool {
		if login.Err() != nil {
			sendError(w, meta, core.ErrNotSignedIn)
			return true
		}
		if err := r.Context().Err(); err != nil {
			sendError(w, meta, err)
			return true
		}
		return false
	}
	if stopped() {
		return
	}
	// The manager cancels this parent synchronously before making another
	// account's token available. An asynchronous watcher alone can race a retry.
	bound, cancel := context.WithCancel(login)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	ctx = core.WithMeta(bound, meta)
	loaded := d.Catalog.EnsureLoaded(ctx)
	if stopped() {
		return
	}
	if !loaded {
		var err error
		if c, ok := d.Catalog.(interface{ LastRefresh() (time.Time, error) }); ok {
			_, err = c.LastRefresh()
		}
		sendError(w, meta, err)
		return
	}
	entry, ok := catalog.GetForLogin(input.model, login)
	if !ok || !slices.Contains(entry.SupportedEndpoints, path) {
		reject("unsupported_model", "This model does not support "+path)
		return
	}
	meta.SetModel(entry.ID, entry.ID)
	if stopped() {
		return
	}
	resp, err := d.Upstream.Do(ctx, core.UpstreamRequest{
		Method: http.MethodPost, Path: path, Body: input.body,
		Header: http.Header{"X-Initiator": {"user"}},
	})
	if err != nil {
		if !stopped() {
			sendError(w, meta, err)
		}
		return
	}
	defer resp.Body.Close()
	meta.SetUpstreamStatus(resp.StatusCode)
	if stopped() {
		return
	}
	// Upstream diagnostics can echo prompts and credentials. Only relay
	// the status and a parsed retry delay, never raw error bodies or headers.
	if resp.StatusCode/100 != 2 {
		status := resp.StatusCode
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		if delay := httpx.RetryAfterSeconds(resp.Header.Get("Retry-After"), time.Now()); delay > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(delay))
		}
		meta.SetError("upstream_http_error")
		httpx.OpenAIError(w, status, "api_error", "upstream_http_error", "Upstream request failed")
		return
	}
	const maxResponse = 256 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if stopped() {
		return
	}
	if err != nil || len(data) > maxResponse {
		sendError(w, meta, err)
		return
	}
	if !jsontext.Value(data).IsValid() || httpx.CheckDepth(data, httpx.MaxJSONDepth) != nil {
		sendError(w, meta, nil)
		return
	}
	result, err := httpx.Decode(data)
	if err != nil || len(result) == 0 || result["error"] != nil || result["type"] == "error" ||
		result["status"] == "failed" || result["status"] == "error" || result["success"] == false || len(array(result["errors"])) > 0 {
		sendError(w, meta, err)
		return
	}
	if path == imagesPath || path == editsPath {
		images := array(result["data"])
		if len(images) == 0 {
			sendError(w, meta, nil)
			return
		}
		for _, v := range images {
			if stopped() {
				return
			}
			if !validGeneratedImage(object(v)) {
				sendError(w, meta, nil)
				return
			}
		}
	}
	recordNativeUsage(meta, object(result["usage"]))
	w.Header().Set("Content-Type", "application/json")
	if stopped() {
		return
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

// Check the container without expanding pixels or fetching remote URLs.
func validGeneratedImage(item map[string]any) bool {
	if item["error"] != nil || (item["url"] != nil && item["b64_json"] != nil) {
		return false
	}
	if raw, ok := item["url"].(string); ok {
		if len(raw) > 16<<10 || strings.ContainsAny(raw, " \t\r\n\\") {
			return false
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.HasSuffix(u.Host, ":") {
			return false
		}
		if port := u.Port(); port != "" {
			n, err := strconv.ParseUint(port, 10, 16)
			return err == nil && n != 0
		}
		return true
	}
	const maxImageBytes = 64 << 20
	encoded, _ := item["b64_json"].(string)
	if encoded == "" || len(encoded) > base64.StdEncoding.EncodedLen(maxImageBytes) {
		return false
	}
	b, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(b) > maxImageBytes {
		return false
	}
	switch http.DetectContentType(b) {
	case "image/png":
		_, err := png.DecodeConfig(bytes.NewReader(b))
		return err == nil && bytes.Contains(b, []byte("IDAT")) && bytes.HasSuffix(b, []byte("\x00\x00\x00\x00IEND\xaeB\x60\x82"))
	case "image/jpeg":
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(b))
		return err == nil && cfg.Width > 0 && cfg.Height > 0 && bytes.HasSuffix(b, []byte("\xff\xd9"))
	case "image/webp":
		return validWebP(b)
	}
	return false
}

// Go's standard library has no WebP decoder. Check the RIFF length and
// locate a frame header, skipping extended headers and metadata chunks.
func validWebP(b []byte) bool {
	le := binary.LittleEndian
	if len(b) < 20 || int(le.Uint32(b[4:])) != len(b)-8 {
		return false
	}
	for b = b[12:]; len(b) >= 8; {
		n := int(le.Uint32(b[4:]))
		if n < 0 || n > len(b)-8 {
			return false
		}
		frame := b[8 : 8+n]
		switch string(b[:4]) {
		case "VP8 ":
			return n > 10 && frame[0]&1 == 0 && string(frame[3:6]) == "\x9d\x01\x2a" &&
				le.Uint16(frame[6:])&0x3fff != 0 && le.Uint16(frame[8:])&0x3fff != 0
		case "VP8L":
			return n > 5 && frame[0] == 0x2f && frame[4]&0xe0 == 0
		case "ANMF":
			return n > 24 && (string(frame[16:20]) == "VP8 " || string(frame[16:20]) == "VP8L" || string(frame[16:20]) == "ALPH")
		}
		b = b[8+n:]
		if n%2 != 0 && len(b) > 0 {
			b = b[1:]
		}
	}
	return false
}

// Model-specific choices such as supported sizes and quality levels are
// decided by Copilot. Only non-streaming requests are supported.
func validImageOptions(obj map[string]any, edit bool) bool {
	for key, value := range obj {
		switch key {
		case "model", "prompt":
			// Checked separately.
		case "input_fidelity":
			if !edit {
				return false
			}
			fallthrough
		case "size", "quality", "background", "output_format", "moderation", "style", "user":
			if s, _ := value.(string); strings.TrimSpace(s) == "" {
				return false
			}
		case "n":
			if n, ok := number(value); !ok || n < 1 || n > 10 {
				return false
			}
		case "output_compression":
			if n, ok := number(value); !ok || n > 100 {
				return false
			}
		case "response_format":
			if value != "b64_json" && value != "url" {
				return false
			}
		case "stream":
			if value != false {
				return false
			}
		default:
			return false
		}
	}
	return true
}
