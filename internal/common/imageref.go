package common

import (
	"context"
	"encoding/json"
	mimepkg "mime"
	"strings"
)

// ToolOutput is what a tool that can return images produces. Text is what the
// tool message carries; Images travel out of band to the executor.
type ToolOutput struct {
	Text   string
	Images []ImageRef
}

// ImageRef is one image a tool produced: a file read from disk (read_file) or
// in-memory bytes (MCP ImageContent). Every producer already hands over the
// bytes it read or decoded, so Data is mandatory and authoritative: the
// consumer uses those bytes as they are, with no lazy-read fallback. Data is
// the image bytes; Name is the display label; Mime is what the producer
// sniffed, which is advisory only — the image store re-sniffs the bytes and
// re-derives the delivered dimensions itself. It is a producer->executor value
// only; what gets persisted is the late_image_ref content part.
type ImageRef struct {
	Name string // display label: filepath.Base(path), or "<tool> (<n>)" for MCP
	Data []byte // image bytes; never persisted as such
	Mime string // mime sniffed by the producer; advisory, the store re-sniffs
}

// ImageTool is the optional interface a tool implements to return images. It
// lives in common (not tool) because internal/mcp is a second implementer.
type ImageTool interface {
	ExecuteWithImages(ctx context.Context, args json.RawMessage) (ToolOutput, error)
}

const (
	MaxImageBytes    = 8 << 20 // reject image sources larger than 8 MiB
	MaxImageLongEdge = 1568    // downscale target; Anthropic-safe
	// MaxImagePixels bounds how many pixels an image may declare before it is
	// refused. Decoding is the expensive step, and it always happens: a 50 MP
	// image is a few hundred MB decoded — 8-bit RGBA alone is 4 bytes per
	// pixel, and a 16-bit or interlaced PNG costs more while decoding. A tiny
	// PNG/JPEG header can declare an enormous canvas, so the long-edge bound
	// alone does not stop a decode from exhausting memory.
	MaxImagePixels = 50_000_000
	// MaxImagesPerSession is the per-session image budget: a request carries
	// every image in the session's history, and Anthropic rejects a request
	// with more than 100 images, so the cap is the provider ceiling expressed
	// as a refusal to add more (existing history is never rewritten).
	MaxImagesPerSession = 100
)

// IsSupportedImageMime reports whether late can decode, measure and downscale
// this image type with the standard library. It reads imageMimeTable, the one
// accept-set shared by the read_file image branch and by PrepareImage, so
// widening it is a single edit.
//
// It is deliberately narrower than the provider-supported set: on llama-server
// (the only backend whose vision support late can auto-detect) images are
// decoded by stb_image, which has no WebP decoder, and a WebP part is dropped
// silently — no HTTP error, no log line, the model simply never sees the image
// and confabulates. Refusing with a note is the honest behaviour. Adding
// golang.org/x/image/webp would make WebP decodable and measurable.
func IsSupportedImageMime(mime string) bool {
	return ImageMimeToExt(mime) != ""
}

// webp/bmp/avif are deliberately absent (see the doc comment above); the list
// below is the single accept-set that IsSupportedImageMime, ImageMimeToExt and
// ImageExtToMime all read, so widening it is a one-site edit.
var imageMimeTable = []struct {
	mime string   // canonical mime, as it appears in message content parts
	ext  string   // canonical file extension, without the dot
	alts []string // further extensions that decode identically
}{
	{mime: "image/jpeg", ext: "jpg", alts: []string{"jpeg"}},
	{mime: "image/png", ext: "png"},
	{mime: "image/gif", ext: "gif"},
}

// ImageMimeToExt maps a supported image mime to its canonical extension:
// "jpg", "png" or "gif", or "" when the mime is not supported. The media type
// is parsed exactly as IsSupportedImageMime parses it, falling back to the raw
// string when ParseMediaType fails.
func ImageMimeToExt(mime string) string {
	mediaType, _, err := mimepkg.ParseMediaType(mime)
	if err != nil {
		mediaType = mime
	}
	for _, entry := range imageMimeTable {
		if entry.mime == mediaType {
			return entry.ext
		}
	}
	return ""
}

// ImageExtToMime is the inverse of ImageMimeToExt: it maps a bare extension
// ("jpg", ".jpg") or a file or blob name ("photo.jpg", "<sha256>.png") to the
// mime of the format its suffix names, or "" when the suffix is not supported.
// The comparison is on the lowercased suffix.
func ImageExtToMime(extOrName string) string {
	ext := extOrName
	if i := strings.LastIndex(ext, "."); i >= 0 {
		ext = ext[i+1:]
	}
	ext = strings.ToLower(ext)
	for _, entry := range imageMimeTable {
		if entry.ext == ext {
			return entry.mime
		}
		for _, alt := range entry.alts {
			if alt == ext {
				return entry.mime
			}
		}
	}
	return ""
}
