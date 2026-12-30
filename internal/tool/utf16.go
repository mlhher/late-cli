package tool

import (
	"unicode/utf16"
)

// decodeUTF16 decodes data that begins with a UTF-16 byte order mark, returning
// the decoded text and true. Data without a UTF-16 BOM yields ("", false).
//
// Ordering matters: UTF-16 text contains NUL bytes (every ASCII character is
// encoded with one zero byte), so it must be decoded BEFORE the binary
// decision is made by the existing IsBinary in utils.go — otherwise a
// perfectly readable text file would be rejected as binary.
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
