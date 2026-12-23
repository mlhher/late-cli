// Package text holds string helpers that every other package can import.
package text

import "unicode/utf8"

// Cut returns at most limit bytes from the start of s. When the limit falls
// inside a character, that character is left out.
func Cut(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	// A character has at most utf8.UTFMax bytes; stop there so invalid input
	// loses no more than that.
	for cut := limit; cut > limit-utf8.UTFMax && cut >= 0; cut-- {
		if utf8.RuneStart(s[cut]) {
			return s[:cut]
		}
	}
	return s[:limit]
}
