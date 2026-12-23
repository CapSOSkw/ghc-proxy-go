package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Local memory and decode limits, independent of a model's own limits.
const (
	maxEditImages = 16
	maxEditFile   = 64 << 20
	maxEditPixels = 32 << 20
)

type editFile struct {
	URL string `json:"image_url"`
}

// Only JSON crosses the upstream boundary. No temporary files, supplied
// filenames, transfer encodings, arbitrary part headers or MIME epilogue.
func multipartEdit(ctx context.Context, body []byte, boundary string) (nativeInput, string) {
	var empty nativeInput
	if len(boundary) > 70 || strings.ContainsAny(boundary, "\r\n") {
		return empty, "invalid_content_type"
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	fields := make(map[string]any)
	var images []editFile
	var imageField string
	var mask editFile
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil || ctx.Err() != nil || len(part.Header.Values("Content-Disposition")) != 1 ||
			len(part.Header.Values("Content-Type")) > 1 || part.Header.Get("Content-Transfer-Encoding") != "" {
			return empty, "invalid_multipart"
		}
		name := part.FormName()
		switch name {
		case "image", "image[]", "mask":
			if name == "mask" {
				if mask.URL != "" {
					return empty, "invalid_mask"
				}
			} else {
				if len(images) >= maxEditImages || imageField != "" && imageField != name {
					return empty, "invalid_image"
				}
				imageField = name
			}
			data, err := io.ReadAll(io.LimitReader(part, maxEditFile+1))
			if err != nil {
				return empty, "invalid_multipart"
			}
			kind, code := checkEditFile(data, part.Header.Get("Content-Type"), name == "mask")
			if code != "" {
				return empty, code
			}
			item := editFile{URL: "data:" + kind + ";base64," + base64.StdEncoding.EncodeToString(data)}
			if name == "mask" {
				mask = item
			} else {
				images = append(images, item)
			}
		default:
			if name == "" || part.FileName() != "" || fields[name] != nil {
				return empty, "invalid_multipart"
			}
			data, err := io.ReadAll(part)
			if err != nil || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
				return empty, "invalid_multipart"
			}
			text := string(data)
			switch name {
			case "n", "output_compression":
				if !json.Valid(data) {
					return empty, "invalid_image_options"
				}
				fields[name] = json.Number(text)
			case "stream":
				if text != "false" {
					return empty, "invalid_stream"
				}
				fields[name] = false
			default:
				fields[name] = text
			}
			if !validImageOptions(fields, true) {
				return empty, "invalid_image_options"
			}
		}
	}
	return encodeEdit(fields, images, mask)
}

func encodeEdit(fields map[string]any, images []editFile, mask editFile) (nativeInput, string) {
	model, _ := fields["model"].(string)
	prompt, _ := fields["prompt"].(string)
	if strings.TrimSpace(model) == "" || strings.TrimSpace(prompt) == "" || len(images) == 0 || !validImageOptions(fields, true) {
		return nativeInput{}, "invalid_request_body"
	}
	fields["images"] = images
	if mask.URL != "" {
		// This optional mapping has not been confirmed by the provider.
		fields["mask"] = mask
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return nativeInput{}, "invalid_request_body"
	}
	return nativeInput{model, body}, ""
}

func jsonEdit(ctx context.Context, obj map[string]any) (nativeInput, string) {
	var images []any
	for _, key := range []string{"image", "image[]", "images"} {
		if value, ok := obj[key]; ok {
			if images != nil {
				return nativeInput{}, "invalid_image"
			}
			if list, ok := value.([]any); ok {
				images = list
			} else {
				images = []any{value}
			}
			delete(obj, key)
		}
	}
	if len(images) == 0 || len(images) > maxEditImages {
		return nativeInput{}, "invalid_image"
	}
	files := make([]editFile, 0, len(images))
	for _, item := range images {
		if ctx.Err() != nil {
			return nativeInput{}, "invalid_request_body"
		}
		file, code := inlineEditFile(item, false)
		if code != "" {
			return nativeInput{}, code
		}
		files = append(files, file)
	}
	var mask editFile
	if item, ok := obj["mask"]; ok {
		var code string
		mask, code = inlineEditFile(item, true)
		if code != "" {
			return nativeInput{}, code
		}
		delete(obj, "mask")
	}
	return encodeEdit(obj, files, mask)
}

func inlineEditFile(value any, mask bool) (editFile, string) {
	if obj, ok := value.(map[string]any); ok {
		if len(obj) != 1 {
			return editFile{}, "invalid_image"
		}
		if v, ok := obj["image_url"]; ok {
			value = v
		} else {
			value = obj["b64_json"]
		}
	}
	encoded, _ := value.(string)
	var declared string
	if prefix, data, found := strings.Cut(encoded, ","); found {
		switch prefix {
		case "data:image/png;base64", "data:image/jpeg;base64", "data:image/webp;base64":
			declared = strings.TrimSuffix(strings.TrimPrefix(prefix, "data:"), ";base64")
		default:
			return editFile{}, "invalid_image"
		}
		encoded = data
	}
	if len(encoded) > base64.StdEncoding.EncodedLen(maxEditFile) {
		return editFile{}, "request_too_large"
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return editFile{}, "invalid_image"
	}
	kind, code := checkEditFile(data, declared, mask)
	if code != "" {
		return editFile{}, code
	}
	return editFile{URL: "data:" + kind + ";base64," + encoded}, ""
}

func checkEditFile(data []byte, declared string, mask bool) (string, string) {
	if len(data) > maxEditFile {
		return "", "request_too_large"
	}
	kind := http.DetectContentType(data)
	if declared != "" {
		media, _, err := mime.ParseMediaType(declared)
		if err != nil || media != "application/octet-stream" && media != kind {
			return "", "invalid_image"
		}
	}
	if mask && kind != "image/png" {
		return "", "invalid_mask"
	}
	switch kind {
	case "image/webp":
		if !validWebP(data) {
			return "", "invalid_image"
		}
		return kind, ""
	case "image/png", "image/jpeg":
	default:
		return "", "invalid_image"
	}
	reader := bytes.NewReader(data)
	cfg, _, err := image.DecodeConfig(reader)
	if err != nil {
		return "", "invalid_image"
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxEditPixels/cfg.Height {
		return "", "request_too_large"
	}
	reader.Reset(data)
	// Isolate the last byte from decoder read-ahead. PNG and JPEG must
	// request it to finish IEND or EOI. If the image ends earlier, even
	// a single trailing byte stays unread. Keep bulk reads for the rest.
	prefix := io.LimitReader(reader, reader.Size()-1)
	_, _, err = image.Decode(io.MultiReader(prefix, reader))
	if err != nil || reader.Len() != 0 {
		return "", "invalid_image"
	}
	return kind, ""
}
