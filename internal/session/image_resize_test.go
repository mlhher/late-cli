package session

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"late/internal/common"
)

// testImageGradient builds a deterministic w x h RGBA image filled with a
// position-dependent pattern, so that downscaling has real pixels to average
// and the same fixture bytes are produced on every run. seed shifts every
// channel, so two different seeds give different pixels and therefore
// different encoded bytes.
func testImageGradient(w, h int, seed byte) *image.RGBA {
	s := int(seed)
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x + s) % 256),
				G: uint8((y + s) % 256),
				B: uint8((x + y + s) % 256),
				A: 255,
			})
		}
	}
	return img
}

// encodeTestImagePNG encodes a w x h seeded gradient as PNG and hands the
// encoder's error back instead of failing a test, so that a package-level
// fixture built outside any *testing.T can reuse it.
func encodeTestImagePNG(w, h int, seed byte) ([]byte, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, testImageGradient(w, h, seed)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// testImagePNG is the package's shared deterministic PNG builder: a w x h
// position-dependent gradient whose colours are shifted by seed, so two
// different seeds produce different bytes. It fails the test if the encoder
// refuses the image, so a table entry can never be silently vacuous.
func testImagePNG(t *testing.T, w, h int, seed byte) []byte {
	t.Helper()
	blob, err := encodeTestImagePNG(w, h, seed)
	if err != nil {
		t.Fatalf("png.Encode(%dx%d, seed %d) failed: %v", w, h, seed, err)
	}
	return blob
}

// testImageJPEG is the JPEG twin of testImagePNG: the same deterministic
// gradient encoded as JPEG, failing the test if the encoder refuses it.
func testImageJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, testImageGradient(w, h, 0), &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode(%dx%d) failed: %v", w, h, err)
	}
	return buf.Bytes()
}

// bigTestPNG is the expensive 2000x1000 PNG the downscale tests share: encoding
// it costs roughly 0.2 s, so the whole package builds it at most once however
// many tests ask for it.
var bigTestPNG = sync.OnceValue(func() []byte {
	blob, err := encodeTestImagePNG(2000, 1000, 0)
	if err != nil {
		panic(fmt.Sprintf("building the shared 2000x1000 PNG fixture failed: %v", err))
	}
	return blob
})

// prepTestDecodeConfig decodes just the dimensions and format name of blob.
func prepTestDecodeConfig(t *testing.T, blob []byte) (w, h int, format string) {
	t.Helper()
	cfg, format, err := image.DecodeConfig(bytes.NewReader(blob))
	if err != nil {
		t.Fatalf("image.DecodeConfig failed: %v", err)
	}
	return cfg.Width, cfg.Height, format
}

// prepTestPNGHeader hand-builds a minimal PNG that declares a w x h canvas in
// its IHDR chunk and carries no IDAT at all: the PNG signature, the IHDR chunk
// (big-endian width and height, bit depth 8, colour type 2, then the three
// reserved zero bytes) and the CRC32 over "IHDR"+data. It is the tiny file
// whose header claims an enormous canvas — DecodeConfig accepts it and a real
// image.Decode would allocate the claimed pixels, which is exactly the shape
// the pixel bound has to refuse before any decode happens.
func prepTestPNGHeader(w, h int) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})

	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(h))
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // colour type: truecolour
	// Compression, filter and interlace method stay 0.

	if len(ihdr) > 0xff {
		panic("ihdr too long for the single-byte length written below")
	}
	buf.Write([]byte{0, 0, 0, byte(len(ihdr))})
	chunk := append([]byte("IHDR"), ihdr...)
	buf.Write(chunk)

	crc := make([]byte, 4)
	binary.BigEndian.PutUint32(crc, crc32.ChecksumIEEE(chunk))
	buf.Write(crc)

	return buf.Bytes()
}

// prepTestGIF builds a GIF whose logical screen is screenW x screenH while its
// only frame is frameW x frameH. gif.EncodeAll writes the frame's own bounds
// into the image descriptor and the Config into the logical screen descriptor,
// so the header and the decodable pixels disagree by construction: that
// mismatch is what PrepareImage must not confuse for a real source size.
func prepTestGIF(t *testing.T, screenW, screenH, frameW, frameH int) []byte {
	t.Helper()

	palette := color.Palette{
		color.RGBA{R: 0, G: 0, B: 0, A: 255},
		color.RGBA{R: 255, G: 0, B: 0, A: 255},
	}
	frame := image.NewPaletted(image.Rect(0, 0, frameW, frameH), palette)
	for y := 0; y < frameH; y++ {
		for x := 0; x < frameW; x++ {
			frame.SetColorIndex(x, y, uint8((x+y)%len(palette)))
		}
	}

	var buf bytes.Buffer
	err := gif.EncodeAll(&buf, &gif.GIF{
		Image:  []*image.Paletted{frame},
		Delay:  []int{0},
		Config: image.Config{Width: screenW, Height: screenH, ColorModel: palette},
	})
	if err != nil {
		t.Fatalf("gif.EncodeAll(%dx%d screen, %dx%d frame) failed: %v", screenW, screenH, frameW, frameH, err)
	}
	if buf.Len() == 0 {
		t.Fatalf("gif.EncodeAll(%dx%d screen, %dx%d frame) produced no bytes", screenW, screenH, frameW, frameH)
	}
	return buf.Bytes()
}

// TestPrepareImageSmallPassthrough pins the M1 property: an image already
// inside the long-edge bound is handed back byte-identically, so the stored
// blob's hash equals the source file's hash.
func TestPrepareImageSmallPassthrough(t *testing.T) {
	cases := []struct {
		name     string
		encode   func(t *testing.T, w, h int) []byte
		format   string // image.DecodeConfig format name
		wantMime string
		w, h     int
	}{
		{
			name:     "jpeg 64x48",
			encode:   testImageJPEG,
			format:   "jpeg",
			wantMime: "image/jpeg",
			w:        64,
			h:        48,
		},
		{
			name:     "png 40x30",
			encode:   func(t *testing.T, w, h int) []byte { return testImagePNG(t, w, h, 0) },
			format:   "png",
			wantMime: "image/png",
			w:        40,
			h:        30,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := tc.encode(t, tc.w, tc.h)

			// Guard: the fixture really is what the assertions below assume,
			// so a toolchain change cannot make this case vacuous.
			if got := http.DetectContentType(src); got != tc.wantMime {
				t.Fatalf("fixture sniffs as %q, want %q", got, tc.wantMime)
			}
			fw, fh, format := prepTestDecodeConfig(t, src)
			if fw != tc.w || fh != tc.h {
				t.Fatalf("fixture decodes as %dx%d, want %dx%d", fw, fh, tc.w, tc.h)
			}
			if format != tc.format {
				t.Fatalf("fixture format is %q, want %q", format, tc.format)
			}
			if max(tc.w, tc.h) > common.MaxImageLongEdge {
				t.Fatalf("fixture %dx%d is not below the %d long-edge bound", tc.w, tc.h, common.MaxImageLongEdge)
			}

			blob, mime, w, h, err := PrepareImage(src)
			if err != nil {
				t.Fatalf("PrepareImage returned error for small image: %v", err)
			}
			if !bytes.Equal(blob, src) {
				t.Fatalf("small image was re-encoded: got %d bytes, source is %d bytes", len(blob), len(src))
			}
			if mime != tc.wantMime {
				t.Fatalf("mime = %q, want %q", mime, tc.wantMime)
			}
			if w != tc.w || h != tc.h {
				t.Fatalf("dims = %dx%d, want %dx%d", w, h, tc.w, tc.h)
			}
		})
	}
}

// TestPrepareImageDownscalesOversized covers the long-edge reduction for a wide
// PNG, a tall PNG and a wide JPEG: the long edge lands exactly on
// common.MaxImageLongEdge, the short edge follows the integer proportion, the
// bytes are re-encoded (so they no longer equal the source) and the resulting
// blob really decodes at the reported dimensions. JPEG sources stay JPEG; PNG
// sources stay PNG.
func TestPrepareImageDownscalesOversized(t *testing.T) {
	const long = common.MaxImageLongEdge

	cases := []struct {
		name      string
		src       func(t *testing.T) []byte
		srcW      int
		srcH      int
		wantMime  string
		wantFmt   string
		wantW     int
		wantH     int
		inputMime string
	}{
		{
			name: "png wide 2000x1000",
			// This is the expensive 2000x1000 PNG, shared package-wide so it
			// is encoded only once.
			src:      func(*testing.T) []byte { return bigTestPNG() },
			srcW:     2000,
			srcH:     1000,
			wantMime: "image/png",
			wantFmt:  "png",
			// 1000 * 1568 / 2000 = 784, exactly.
			wantW:     long,
			wantH:     1000 * long / 2000,
			inputMime: "image/png",
		},
		{
			name:      "png tall 1000x2000",
			src:       func(t *testing.T) []byte { return testImagePNG(t, 1000, 2000, 0) },
			srcW:      1000,
			srcH:      2000,
			wantMime:  "image/png",
			wantFmt:   "png",
			wantW:     1000 * long / 2000, // 784, long edge on h
			wantH:     long,
			inputMime: "image/png",
		},
		{
			name:      "jpeg wide 2000x1000",
			src:       func(t *testing.T) []byte { return testImageJPEG(t, 2000, 1000) },
			srcW:      2000,
			srcH:      1000,
			wantMime:  "image/jpeg",
			wantFmt:   "jpeg",
			wantW:     long,
			wantH:     1000 * long / 2000,
			inputMime: "image/jpeg",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := tc.src(t)

			// Guards: the fixture really is the oversized image this row
			// claims to exercise.
			if got := http.DetectContentType(src); got != tc.inputMime {
				t.Fatalf("fixture sniffs as %q, want %q", got, tc.inputMime)
			}
			fw, fh, _ := prepTestDecodeConfig(t, src)
			if fw != tc.srcW || fh != tc.srcH {
				t.Fatalf("fixture decodes as %dx%d, want %dx%d", fw, fh, tc.srcW, tc.srcH)
			}
			if max(fw, fh) <= long {
				t.Fatalf("fixture long edge %d does not exceed the %d bound; case would be vacuous", max(fw, fh), long)
			}

			blob, mime, w, h, err := PrepareImage(src)
			if err != nil {
				t.Fatalf("PrepareImage returned error: %v", err)
			}
			if mime != tc.wantMime {
				t.Fatalf("mime = %q, want %q", mime, tc.wantMime)
			}
			if w != tc.wantW || h != tc.wantH {
				t.Fatalf("dims = %dx%d, want %dx%d", w, h, tc.wantW, tc.wantH)
			}
			if bytes.Equal(blob, src) {
				t.Fatal("oversized image was passed through unchanged instead of being downscaled")
			}

			// The returned dimensions are what the caller will report, so the
			// blob itself must decode at exactly those dimensions.
			dw, dh, format := prepTestDecodeConfig(t, blob)
			if dw != tc.wantW || dh != tc.wantH {
				t.Fatalf("blob decodes as %dx%d, want %dx%d", dw, dh, tc.wantW, tc.wantH)
			}
			if format != tc.wantFmt {
				t.Fatalf("blob format is %q, want %q", format, tc.wantFmt)
			}
		})
	}
}

// TestPrepareImageDeterministic asserts the correctness requirement behind the
// content-addressed refs: the same oversized input must produce byte-identical
// output on repeated calls (no clocks, no randomness, integer arithmetic only).
func TestPrepareImageDeterministic(t *testing.T) {
	src := bigTestPNG()
	if fw, fh, _ := prepTestDecodeConfig(t, src); max(fw, fh) <= common.MaxImageLongEdge {
		t.Fatalf("fixture %dx%d is not oversized", fw, fh)
	}

	blob1, mime1, w1, h1, err := PrepareImage(src)
	if err != nil {
		t.Fatalf("first PrepareImage returned error: %v", err)
	}
	blob2, mime2, w2, h2, err := PrepareImage(src)
	if err != nil {
		t.Fatalf("second PrepareImage returned error: %v", err)
	}

	if !bytes.Equal(blob1, blob2) {
		t.Fatalf("PrepareImage is not deterministic: %d bytes vs %d bytes differ", len(blob1), len(blob2))
	}
	if mime1 != mime2 {
		t.Fatalf("mime differs between calls: %q vs %q", mime1, mime2)
	}
	if w1 != w2 || h1 != h2 {
		t.Fatalf("dims differ between calls: %dx%d vs %dx%d", w1, h1, w2, h2)
	}
}

// TestPrepareImageRefusals covers every way PrepareImage says no: an
// unsupported format, an oversized source, and bytes that are not an image at
// all. Every refusal returns an error and nothing else — a nil/empty blob,
// empty mime and zero dimensions — so a caller cannot accidentally store or
// measure a refused image.
func TestPrepareImageRefusals(t *testing.T) {
	// Masked WebP signature: http.DetectContentType only needs RIFF, four
	// skipped bytes and "WEBPVP" at offset 8. The NUL bytes make it binary.
	webp := []byte("RIFF\x00\x00\x00\x00WEBPVP")
	if got := http.DetectContentType(webp); got != "image/webp" {
		t.Fatalf("webp fixture sniffs as %q, want %q", got, "image/webp")
	}

	cases := []struct {
		name string
		data func() []byte
		// wantText lists substrings that must all appear in the error message;
		// empty means any error at all is acceptable.
		wantText []string
	}{
		{
			name: "webp unsupported",
			data: func() []byte { return webp },
			// The refusal must name the offending format and say what to do
			// about it: convert to one of the three accepted formats.
			wantText: []string{"webp", "png", "jpeg", "gif"},
		},
		{
			name: "over the byte limit",
			data: func() []byte { return make([]byte, common.MaxImageBytes+1) },
			// The size refusal must say it is the limit and name the numeric
			// limit it enforced, not merely fail.
			wantText: []string{"limit", strconv.Itoa(common.MaxImageBytes)},
		},
		{
			name:     "plain text",
			data:     func() []byte { return []byte("hello, world") },
			wantText: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blob, mime, w, h, err := PrepareImage(tc.data())
			if err == nil {
				t.Fatalf("PrepareImage accepted %s: blob=%d bytes, mime=%q, dims=%dx%d", tc.name, len(blob), mime, w, h)
			}
			if len(blob) != 0 {
				t.Errorf("refusal returned a non-empty blob (%d bytes)", len(blob))
			}
			if mime != "" {
				t.Errorf("refusal returned mime %q, want empty", mime)
			}
			if w != 0 || h != 0 {
				t.Errorf("refusal returned dims %dx%d, want 0x0", w, h)
			}
			for _, want := range tc.wantText {
				if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(want)) {
					t.Errorf("error %q does not mention %q", err.Error(), want)
				}
			}
		})
	}
}

// TestPrepareImagePixelLimit pins the refusal that runs between DecodeConfig
// and Decode: a 33-byte PNG whose IHDR claims 60000x60000 must be rejected on
// its declared pixel count. The fixture carries no IDAT, so a decoder that got
// as far as image.Decode would fail with a decode error instead — asserting the
// error is the pixel one is what proves no decode was attempted.
func TestPrepareImagePixelLimit(t *testing.T) {
	const decW, decH = 60000, 60000
	src := prepTestPNGHeader(decW, decH)

	// Guards: the fixture sniffs as PNG, its header really declares the huge
	// canvas, and that canvas really is outside the pixel bound.
	if got := http.DetectContentType(src); got != "image/png" {
		t.Fatalf("fixture sniffs as %q, want %q", got, "image/png")
	}
	cfgW, cfgH, format := prepTestDecodeConfig(t, src)
	if cfgW != decW || cfgH != decH {
		t.Fatalf("fixture header declares %dx%d, want %dx%d", cfgW, cfgH, decW, decH)
	}
	if format != "png" {
		t.Fatalf("fixture format is %q, want %q", format, "png")
	}
	if int64(cfgW)*int64(cfgH) <= int64(common.MaxImagePixels) {
		t.Fatalf("fixture %dx%d is inside the %d pixel bound; case would be vacuous", cfgW, cfgH, common.MaxImagePixels)
	}

	blob, mime, w, h, err := PrepareImage(src)
	if err == nil {
		t.Fatalf("PrepareImage accepted a %dx%d header-only PNG: blob=%d bytes, mime=%q, dims=%dx%d", decW, decH, len(blob), mime, w, h)
	}
	if len(blob) != 0 || mime != "" || w != 0 || h != 0 {
		t.Errorf("refusal returned blob=%d bytes, mime=%q, dims=%dx%d; want 0, %q, 0x0", len(blob), mime, w, h, "")
	}

	msg := err.Error()
	if !strings.Contains(msg, "pixel limit") {
		t.Errorf("error %q does not mention the pixel limit", msg)
	}
	if !strings.Contains(msg, strconv.Itoa(common.MaxImagePixels)) {
		t.Errorf("error %q does not name the %d pixel limit", msg, common.MaxImagePixels)
	}
	// The refusal must come from the pixel bound, not from a decode attempt:
	// this fixture has no IDAT, so a decode failure would read "cannot decode".
	if strings.Contains(strings.ToLower(msg), "decode") {
		t.Errorf("error %q looks like a decode failure; the pixel bound must refuse before any decode", msg)
	}
}

// TestPrepareImageGIFFrameNotUpscaled pins the container-vs-decoded fix: a GIF
// whose logical screen is 2000x1000 but whose first frame is 100x50 must report
// the frame's 100x50 and be handed back unchanged. Sizing the target from the
// header would stretch the 100x50 frame to 1568x784 of garbage.
func TestPrepareImageGIFFrameNotUpscaled(t *testing.T) {
	const (
		screenW, screenH = 2000, 1000
		frameW, frameH   = 100, 50
	)
	src := prepTestGIF(t, screenW, screenH, frameW, frameH)

	// Guards: the container header claims a screen past the long-edge bound
	// (so the early passthrough is skipped) while the decodable frame is a
	// small sub-rectangle that must never be upscaled.
	if got := http.DetectContentType(src); got != "image/gif" {
		t.Fatalf("fixture sniffs as %q, want %q", got, "image/gif")
	}
	cfgW, cfgH, format := prepTestDecodeConfig(t, src)
	if cfgW != screenW || cfgH != screenH {
		t.Fatalf("fixture header declares %dx%d, want %dx%d", cfgW, cfgH, screenW, screenH)
	}
	if format != "gif" {
		t.Fatalf("fixture format is %q, want %q", format, "gif")
	}
	if max(cfgW, cfgH) <= common.MaxImageLongEdge {
		t.Fatalf("fixture screen long edge %d does not exceed the %d bound; case would be vacuous", max(cfgW, cfgH), common.MaxImageLongEdge)
	}
	if int64(cfgW)*int64(cfgH) > int64(common.MaxImagePixels) {
		t.Fatalf("fixture screen %dx%d is rejected by the pixel bound before the resize path is reached", cfgW, cfgH)
	}

	decoded, _, err := image.Decode(bytes.NewReader(src))
	if err != nil {
		t.Fatalf("image.Decode of the gif fixture failed: %v", err)
	}
	if b := decoded.Bounds(); b.Dx() != frameW || b.Dy() != frameH {
		t.Fatalf("fixture's first frame decodes as %dx%d, want %dx%d", b.Dx(), b.Dy(), frameW, frameH)
	}
	if max(frameW, frameH) > common.MaxImageLongEdge {
		t.Fatalf("fixture frame %dx%d is not inside the %d long-edge bound", frameW, frameH, common.MaxImageLongEdge)
	}

	blob, mime, w, h, err := PrepareImage(src)
	if err != nil {
		t.Fatalf("PrepareImage returned error for the gif fixture: %v", err)
	}
	if w != frameW || h != frameH {
		t.Fatalf("dims = %dx%d, want the frame's %dx%d (not the %dx%d screen, and never upscaled)", w, h, frameW, frameH, screenW, screenH)
	}
	if !bytes.Equal(blob, src) {
		t.Fatalf("undersized frame was re-encoded: got %d bytes, source is %d bytes", len(blob), len(src))
	}
	if mime != "image/gif" {
		t.Fatalf("mime = %q, want %q", mime, "image/gif")
	}
}

// TestPrepareImageGIFFrameDimsSmallScreen is the twin of
// TestPrepareImageGIFFrameNotUpscaled for a GIF whose logical screen is itself
// inside the long-edge bound: even there the reported dimensions must be the
// decoded frame's (20x10), not the screen's (100x100). Sizing from the header
// was what the old early-passthrough path did, and it reported a canvas the
// model never sees. The bytes still pass through unchanged, so the blob hash
// keeps matching the source file.
func TestPrepareImageGIFFrameDimsSmallScreen(t *testing.T) {
	const (
		screenW, screenH = 100, 100
		frameW, frameH   = 20, 10
	)
	src := prepTestGIF(t, screenW, screenH, frameW, frameH)

	// Guards: the header really does report the screen, the screen really is
	// inside the long-edge bound (so the old code took the early passthrough),
	// and the frame is a genuinely smaller sub-rectangle.
	if got := http.DetectContentType(src); got != "image/gif" {
		t.Fatalf("fixture sniffs as %q, want %q", got, "image/gif")
	}
	cfgW, cfgH, format := prepTestDecodeConfig(t, src)
	if cfgW != screenW || cfgH != screenH {
		t.Fatalf("fixture header declares %dx%d, want %dx%d", cfgW, cfgH, screenW, screenH)
	}
	if format != "gif" {
		t.Fatalf("fixture format is %q, want %q", format, "gif")
	}
	if max(cfgW, cfgH) > common.MaxImageLongEdge {
		t.Fatalf("fixture screen %dx%d exceeds the %d long-edge bound; the early-passthrough case is not exercised", cfgW, cfgH, common.MaxImageLongEdge)
	}
	decoded, _, err := image.Decode(bytes.NewReader(src))
	if err != nil {
		t.Fatalf("image.Decode of the gif fixture failed: %v", err)
	}
	if b := decoded.Bounds(); b.Dx() != frameW || b.Dy() != frameH {
		t.Fatalf("fixture's first frame decodes as %dx%d, want %dx%d", b.Dx(), b.Dy(), frameW, frameH)
	}

	blob, mime, w, h, err := PrepareImage(src)
	if err != nil {
		t.Fatalf("PrepareImage returned error for the gif fixture: %v", err)
	}
	if w != frameW || h != frameH {
		t.Fatalf("dims = %dx%d, want the frame's %dx%d (not the %dx%d screen)", w, h, frameW, frameH, screenW, screenH)
	}
	if !bytes.Equal(blob, src) {
		t.Fatalf("in-bound gif was re-encoded: got %d bytes, source is %d bytes", len(blob), len(src))
	}
	if mime != "image/gif" {
		t.Fatalf("mime = %q, want %q", mime, "image/gif")
	}
}

// prepTestZeroWidthGIFFrame hand-builds the malformed GIF that used to kill the
// process: a 1x2000 logical screen whose only frame is 0x2000. Go's GIF decoder
// accepts the frame (the descriptor check is only left+width <= screen width
// and top+height <= screen height), so decoding "succeeds" and yields an image
// with zero width — the shape that made the downscale divide by zero.
func prepTestZeroWidthGIFFrame() []byte {
	var buf bytes.Buffer
	buf.WriteString("GIF89a")

	// Logical screen descriptor: 1x2000 little-endian, global colour table
	// flag set (0x80) with a 2-entry table, background index 0, aspect 0.
	var lsd [7]byte
	binary.LittleEndian.PutUint16(lsd[0:2], 1)
	binary.LittleEndian.PutUint16(lsd[2:4], 2000)
	lsd[4] = 0x80
	buf.Write(lsd[:])

	// The two palette entries: black, then red.
	buf.Write([]byte{0, 0, 0, 255, 0, 0})

	// Image descriptor (0x2C): left=0, top=0, width=0, height=2000, flags 0
	// (no local colour table, not interlaced).
	buf.WriteByte(0x2C)
	var desc [9]byte
	binary.LittleEndian.PutUint16(desc[4:6], 0)
	binary.LittleEndian.PutUint16(desc[6:8], 2000)
	buf.Write(desc[:])

	// LZW minimum code size 2, then an immediate block terminator: a
	// zero-pixel frame carries no image data at all.
	buf.WriteByte(2)
	buf.WriteByte(0x00)

	return buf.Bytes()
}

// TestPrepareImageZeroWidthGIFFrameDoesNotPanic is the regression test for the
// integer divide-by-zero: the frame decodes to zero width, so the resize target
// clamps to width 1 while the source is 0 wide and an empty source span used to
// be divided by. PrepareImage must refuse instead, and above all must not take
// the process down with it.
func TestPrepareImageZeroWidthGIFFrameDoesNotPanic(t *testing.T) {
	src := prepTestZeroWidthGIFFrame()

	// Guards: without these the fixture could silently stop being the
	// zero-width GIF this test is about.
	if got := http.DetectContentType(src); got != "image/gif" {
		t.Fatalf("fixture sniffs as %q, want %q", got, "image/gif")
	}
	cfgW, cfgH, format := prepTestDecodeConfig(t, src)
	if cfgW != 1 || cfgH != 2000 {
		t.Fatalf("fixture header declares %dx%d, want 1x2000", cfgW, cfgH)
	}
	if format != "gif" {
		t.Fatalf("fixture format is %q, want %q", format, "gif")
	}
	if int64(cfgW)*int64(cfgH) > int64(common.MaxImagePixels) {
		t.Fatalf("fixture screen %dx%d is refused by the pixel bound before the resize path is reached", cfgW, cfgH)
	}
	decoded, _, err := image.Decode(bytes.NewReader(src))
	if err != nil {
		t.Fatalf("image.Decode of the zero-width gif fixture failed: %v", err)
	}
	if b := decoded.Bounds(); b.Dx() != 0 || b.Dy() != 2000 {
		t.Fatalf("fixture decodes to %dx%d, want the zero-width 0x2000 frame", b.Dx(), b.Dy())
	}

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("PrepareImage panicked on a zero-width GIF frame: %v", r)
		}
	}()

	blob, mime, w, h, err := PrepareImage(src)
	if err == nil {
		t.Fatalf("PrepareImage accepted a zero-width GIF frame: blob=%d bytes, mime=%q, dims=%dx%d", len(blob), mime, w, h)
	}
	if len(blob) != 0 {
		t.Errorf("refusal returned a non-empty blob (%d bytes)", len(blob))
	}
	if mime != "" {
		t.Errorf("refusal returned mime %q, want empty", mime)
	}
	if w != 0 || h != 0 {
		t.Errorf("refusal returned dims %dx%d, want 0x0", w, h)
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "pixels") && !strings.Contains(msg, "decode") {
		t.Errorf("error %q mentions neither pixels nor decode", err.Error())
	}
}

// TestPrepareImageTruncatedImageRefused pins the second defect the single
// decode path fixes: an image whose header parses but whose pixels do not
// decode must be refused rather than stored and re-sent on every later
// request. This image is inside the long-edge bound, so it used to be handed
// back untouched after DecodeConfig alone.
func TestPrepareImageTruncatedImageRefused(t *testing.T) {
	// 256x256, because a small JPEG's header is a large fraction of the file
	// and 60% of it would cut into the header instead of the pixel data.
	src := testImageJPEG(t, 256, 256)
	cut := len(src) * 6 / 10
	if cut >= len(src) {
		t.Fatalf("fixture is only %d bytes; nothing to truncate", len(src))
	}
	trunc := src[:cut]

	// Guards: the truncated header still parses and still claims the small
	// canvas, so the refusal has to come from decoding the pixels, and a raw
	// image.Decode really does reject what is left.
	if got := http.DetectContentType(trunc); got != "image/jpeg" {
		t.Fatalf("truncated fixture sniffs as %q, want %q", got, "image/jpeg")
	}
	cfgW, cfgH, format := prepTestDecodeConfig(t, trunc)
	if cfgW != 256 || cfgH != 256 {
		t.Fatalf("truncated fixture header declares %dx%d, want 256x256", cfgW, cfgH)
	}
	if format != "jpeg" {
		t.Fatalf("truncated fixture format is %q, want %q", format, "jpeg")
	}
	if max(cfgW, cfgH) > common.MaxImageLongEdge {
		t.Fatalf("truncated fixture %dx%d is not inside the %d long-edge bound; a decode would happen anyway", cfgW, cfgH, common.MaxImageLongEdge)
	}
	if _, _, err := image.Decode(bytes.NewReader(trunc)); err == nil {
		t.Fatalf("image.Decode accepted the first %d of %d bytes; the truncation is not corrupting", len(trunc), len(src))
	}

	blob, mime, w, h, err := PrepareImage(trunc)
	if err == nil {
		t.Fatalf("PrepareImage accepted a truncated JPEG: blob=%d bytes, mime=%q, dims=%dx%d", len(blob), mime, w, h)
	}
	if len(blob) != 0 {
		t.Errorf("refusal returned a non-empty blob (%d bytes)", len(blob))
	}
	if mime != "" {
		t.Errorf("refusal returned mime %q, want empty", mime)
	}
	if w != 0 || h != 0 {
		t.Errorf("refusal returned dims %dx%d, want 0x0", w, h)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "cannot decode image") {
		t.Errorf("error %q does not say the image could not be decoded", err.Error())
	}
}

// TestDownscaleBoxEmptySourceSpanDoesNotPanic covers the standalone helper's
// own guard: downscaleBox can be called directly with a zero-dimension source,
// and the empty source span must skip the pixel instead of dividing by zero.
func TestDownscaleBoxEmptySourceSpanDoesNotPanic(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("downscaleBox panicked on an empty source span: %v", r)
		}
	}()

	for _, src := range []image.Image{
		image.NewRGBA(image.Rect(0, 0, 0, 2000)),
		image.NewRGBA(image.Rect(0, 0, 2000, 0)),
	} {
		dw, dh := downscaledSize(src.Bounds().Dx(), src.Bounds().Dy())
		dst := downscaleBox(src, dw, dh)
		if b := dst.Bounds(); b.Dx() != dw || b.Dy() != dh {
			t.Errorf("downscaleBox for source %v returned bounds %v, want %dx%d", src.Bounds(), b, dw, dh)
		}
	}
}
