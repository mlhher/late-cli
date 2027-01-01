package session

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"late/internal/common"
	"net/http"
)

// PrepareImage validates and normalises an image for the session store. The
// returned blob is what gets hashed and stored; w and h are the dimensions the
// model will actually see, which is what the caption and the token estimator must
// use — not the source dimensions.
//
// Determinism is a correctness requirement: a ref is the digest of the exact
// bytes that were sent, frozen when it was written. The same input must produce
// byte-identical output on every run, so no clocks, no randomness, integer
// arithmetic only. A changed downscale would produce new hashes for new reads
// while old messages keep resolving to their old blob.
//
// Everything after the header check is measured on the DECODED image, not the
// container header, because a GIF's logical screen can exceed its first frame
// (and an undersized frame must never be upscaled). The pre-decode pixel bound
// is the one place the container header is trusted: it is a conservative upper
// bound that keeps a declared-but-huge canvas from reaching the decoder.
func PrepareImage(data []byte) (blob []byte, mime string, w, h int, err error) {
	if len(data) > common.MaxImageBytes {
		return nil, "", 0, 0, fmt.Errorf("image too large: %d bytes exceeds the %d byte limit", len(data), common.MaxImageBytes)
	}

	mime = http.DetectContentType(data)
	if !common.IsSupportedImageMime(mime) {
		return nil, "", 0, 0, fmt.Errorf("unsupported image format %s; convert it to PNG, JPEG or GIF", mime)
	}

	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", 0, 0, fmt.Errorf("cannot decode image: %w", err)
	}

	// A header can declare an enormous canvas for a handful of bytes. Refuse
	// before the decode, which is the step that allocates the pixels: a 60k x
	// 60k claim would cost ~14 GB and nothing recovers from that. For a GIF
	// this measures the logical screen, which is a conservative upper bound on
	// any frame — the frame's own size is not known before decoding.
	if int64(cfg.Width)*int64(cfg.Height) > int64(common.MaxImagePixels) {
		return nil, "", 0, 0, fmt.Errorf("image too large: %dx%d exceeds the %d pixel limit", cfg.Width, cfg.Height, common.MaxImagePixels)
	}

	// Always decode. A header that parses is not proof the pixels decode:
	// storing a corrupt file would poison every later request, and the decoded
	// bounds are the only authoritative dimensions.
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", 0, 0, fmt.Errorf("cannot decode image: %w", err)
	}

	b := src.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return nil, "", 0, 0, fmt.Errorf("cannot decode image: no pixels")
	}

	// Already within the long-edge bound: hand back the original bytes so the
	// stored blob's hash equals the source file's hash (and GIF animation
	// survives). The dimensions are still the decoded frame's.
	if max(b.Dx(), b.Dy()) <= common.MaxImageLongEdge {
		return data, mime, b.Dx(), b.Dy(), nil
	}

	dw, dh := downscaledSize(b.Dx(), b.Dy())
	dst := downscaleBox(src, dw, dh)

	var buf bytes.Buffer
	if format == "jpeg" {
		// Re-encode as JPEG only for JPEG sources: anything else (PNG, GIF)
		// would lose its alpha channel, so it stays lossless PNG.
		err = jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85})
		mime = "image/jpeg"
	} else {
		err = png.Encode(&buf, dst)
		mime = "image/png"
	}
	if err != nil {
		return nil, "", 0, 0, fmt.Errorf("cannot encode image: %w", err)
	}

	return buf.Bytes(), mime, dw, dh, nil
}

// downscaledSize returns the target dimensions for a sw x sh image whose long
// edge exceeds common.MaxImageLongEdge: the long edge becomes exactly
// common.MaxImageLongEdge and the short edge scales proportionally, but never
// collapses to zero.
func downscaledSize(sw, sh int) (dw, dh int) {
	long := common.MaxImageLongEdge
	if sw >= sh {
		dw = long
		dh = sh * long / sw
	} else {
		dh = long
		dw = sw * long / sh
	}
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	return dw, dh
}

// downscaleBox resizes src to dw x dh with a deterministic box filter: each
// destination pixel is the integer average of the source pixels in its source
// rectangle. Every step is integer arithmetic over the high byte of the
// premultiplied channels, so the same source bytes always yield the same
// output pixels. An empty source span skips the pixel instead of dividing by
// zero.
func downscaleBox(src image.Image, dw, dh int) *image.RGBA {
	bounds := src.Bounds()
	sw, sh := bounds.Dx(), bounds.Dy()

	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))

	// span maps destination index i (of d) to the half-open source span
	// [lo, hi) (of s). Non-empty by construction: downscaling means d <= s,
	// and the guard keeps truncation from ever yielding an empty rectangle.
	span := func(i, d, s int) (lo, hi int) {
		lo = i * s / d
		hi = (i + 1) * s / d
		if hi <= lo {
			hi = lo + 1
		}
		if hi > s {
			hi = s
		}
		return lo, hi
	}

	for y := 0; y < dh; y++ {
		y0, y1 := span(y, dh, sh)
		if y1 <= y0 {
			continue
		}
		for x := 0; x < dw; x++ {
			x0, x1 := span(x, dw, sw)
			if x1 <= x0 {
				continue
			}

			var r, g, bl, a uint32
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					pr, pg, pb, pa := src.At(bounds.Min.X+sx, bounds.Min.Y+sy).RGBA()
					r += pr >> 8
					g += pg >> 8
					bl += pb >> 8
					a += pa >> 8
				}
			}

			n := uint32((x1 - x0) * (y1 - y0))
			if n == 0 {
				continue
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8(r / n),
				G: uint8(g / n),
				B: uint8(bl / n),
				A: uint8(a / n),
			})
		}
	}

	return dst
}
