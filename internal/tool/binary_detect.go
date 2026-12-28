package tool

import (
	"bytes"
	"net/http"
	"strings"
	"unicode/utf16"
)

// looksBinary classifies a file head as binary or text, returning the sniffed
// MIME type alongside the verdict.
//
// This classification exists because ReadFileTool previously returned binary
// content as line-numbered text: opening an image, archive, or compiled object
// dumped up to 32 KiB of junk into the model context, wasting the window on
// bytes that carry no meaning for the model. Callers are expected to use this
// to refuse the read instead of splicing raw bytes into a prompt.
//
// A NUL byte anywhere in head is treated as decisive evidence of binary
// content. Otherwise the head is sniffed with http.DetectContentType; the file
// counts as text when the MIME type is a text/* type or one of the structured
// text types listed below. Note that http.DetectContentType is conservative
// and reports text/plain when it cannot recognize anything, so the fallback
// only triggers for content that actually looks printable. Everything else is
// binary.
func looksBinary(head []byte) (mime string, binary bool) {
	mime = http.DetectContentType(head)

	if bytes.IndexByte(head, 0) >= 0 {
		return mime, true
	}

	// Strip any "; charset=..." or other parameters so the comparison below
	// only has to look at the type/subtype.
	base := mime
	if idx := strings.IndexByte(base, ';'); idx >= 0 {
		base = base[:idx]
	}
	base = strings.TrimSpace(base)

	if strings.HasPrefix(base, "text/") {
		return mime, false
	}
	switch base {
	case "application/json",
		"application/xml",
		"application/javascript",
		"application/x-sh",
		"application/toml",
		"image/svg+xml":
		return mime, false
	}
	return mime, true
}

// decodeUTF16 decodes data that begins with a UTF-16 byte order mark, returning
// the decoded text and true. Data without a UTF-16 BOM yields ("", false).
//
// Ordering matters: UTF-16 text contains NUL bytes (every ASCII character is
// encoded with one zero byte), so it must be decoded BEFORE the binary
// decision is made in looksBinary — otherwise a perfectly readable text file
// would be rejected as binary.
//
// UTF-16 without a BOM is deliberately NOT guessed: inferring the endianness
// from null-byte patterns silently produces garbage when the guess is wrong,
// and garbage in the model's context is worse than reporting the file as
// binary. The caller reports such a file as binary instead.
//
// UTF-8 BOM stripping is a deliberate non-goal: a UTF-8 BOM is harmless text
// and stays part of the returned content.
func decodeUTF16(data []byte) (text string, ok bool) {
	var bigEndian bool
	switch {
	case len(data) >= 2 && data[0] == 0xFF && data[1] == 0xFE:
		bigEndian = false
	case len(data) >= 2 && data[0] == 0xFE && data[1] == 0xFF:
		bigEndian = true
	default:
		return "", false
	}

	// The BOM is a signature only: it must not survive as U+FEFF in the text.
	body := data[2:]
	units := make([]uint16, 0, len(body)/2)
	for i := 0; i+1 < len(body); i += 2 {
		// Byte order is decoded explicitly rather than by reinterpreting the
		// slice, so the result does not depend on the host's endianness.
		var u uint16
		if bigEndian {
			u = uint16(body[i])<<8 | uint16(body[i+1])
		} else {
			u = uint16(body[i]) | uint16(body[i+1])<<8
		}
		units = append(units, u)
	}
	// A trailing odd byte cannot form a code unit and is dropped.
	return string(utf16.Decode(units)), true
}
