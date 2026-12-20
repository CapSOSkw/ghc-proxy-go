package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/jpeg"
	"image/png"
	"strings"
)

// In addition to the request limit, bound individual decodes, aggregate
// decode work and the dimensions of the JPEG destination.
const (
	maxPreviewBytes     = 16 << 20
	maxPreviewPixels    = 12 << 20
	maxPreviewDimension = 16384
	maxPreviewEdge      = 2048
)

type previewBudget struct {
	attempts, pixels int
}

// Never resize an animation or discard transparency. Only try the two
// supported static formats, with matching data URI and decoder signatures.
func (budget *previewBudget) preview(ctx context.Context, data string, edge, quality int) string {
	if ctx.Err() != nil || edge <= 0 || edge > maxPreviewEdge || quality < 1 || quality > 100 ||
		budget.attempts >= 32 || len(data) > base64.StdEncoding.EncodedLen(maxPreviewBytes)+64 {
		return ""
	}
	header, encoded, ok := strings.Cut(data, ",")
	if !ok || len(header) > 64 || base64.StdEncoding.DecodedLen(len(encoded)) > maxPreviewBytes {
		return ""
	}
	decodeConfig, decode := jpeg.DecodeConfig, jpeg.Decode
	isPNG := strings.EqualFold(header, "data:image/png;base64")
	if isPNG {
		decodeConfig, decode = png.DecodeConfig, png.Decode
	} else if !strings.EqualFold(header, "data:image/jpeg;base64") && !strings.EqualFold(header, "data:image/jpg;base64") {
		return ""
	}
	budget.attempts++
	src, err := base64.StdEncoding.DecodeString(encoded)
	// The standard decoders do not apply EXIF orientation. Preserve that
	// metadata rather than sending a rotated preview.
	if err != nil || ctx.Err() != nil || bytes.Contains(src, []byte("Exif\x00\x00")) ||
		(isPNG && (bytes.Contains(src, []byte("acTL")) || bytes.Contains(src, []byte("eXIf")))) {
		return ""
	}
	cfg, err := decodeConfig(bytes.NewReader(src))
	w, h := cfg.Width, cfg.Height
	if err != nil || w < 1 || h < 1 || w > maxPreviewDimension || h > maxPreviewDimension ||
		w*h > maxPreviewPixels || budget.pixels+w*h > 4*maxPreviewPixels || ctx.Err() != nil {
		return ""
	}
	budget.pixels += w * h
	img, err := decode(bytes.NewReader(src))
	if err != nil || ctx.Err() != nil {
		return ""
	}
	opaque, ok := img.(interface{ Opaque() bool })
	if !ok || !opaque.Opaque() {
		return ""
	}
	if longest := max(w, h); longest > edge {
		rgba, ok := img.(image.RGBA64Image)
		if !ok {
			return ""
		}
		img = resizePreview(ctx, rgba, max(1, w*edge/longest), max(1, h*edge/longest))
	}
	var out bytes.Buffer
	if ctx.Err() != nil || jpeg.Encode(&out, img, &jpeg.Options{Quality: quality}) != nil || ctx.Err() != nil {
		return ""
	}
	const prefix = "data:image/jpeg;base64,"
	if len(prefix)+base64.StdEncoding.EncodedLen(out.Len()) >= len(data) {
		return ""
	}
	return prefix + base64.StdEncoding.EncodeToString(out.Bytes())
}

// Area averaging keeps fine lines visible when shrinking large screenshots.
// The source is opaque, and standard JPEG and PNG decoders return zero-based
// images implementing RGBA64Image.
func resizePreview(ctx context.Context, src image.RGBA64Image, width, height int) image.Image {
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	for y := 0; y < height; y++ {
		if ctx.Err() != nil {
			return nil
		}
		y0, y1 := y*h/height, (y+1)*h/height
		for x := 0; x < width; x++ {
			x0, x1 := x*w/width, (x+1)*w/width
			var r, g, b uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					c := src.RGBA64At(sx, sy)
					r += uint64(c.R)
					g += uint64(c.G)
					b += uint64(c.B)
				}
			}
			n := uint64((x1-x0)*(y1-y0)) * 257
			i := dst.PixOffset(x, y)
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = byte(r/n), byte(g/n), byte(b/n), 255
		}
	}
	return dst
}
