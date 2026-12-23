package text

import (
	"strings"
	"testing"
)

func TestCut(t *testing.T) {
	for _, tc := range []struct {
		in    string
		limit int
		want  string
	}{
		{"abc", 5, "abc"}, {"abc", 3, "abc"}, {"abc", 2, "ab"}, {"abc", 0, ""}, {"abc", -1, ""},
		{"a界b", 1, "a"}, {"a界b", 2, "a"}, {"a界b", 3, "a"}, {"a界b", 4, "a界"},
		{"👋", 3, ""},
		{strings.Repeat("\x80", 10), 6, strings.Repeat("\x80", 6)}, // not UTF-8
	} {
		if got := Cut(tc.in, tc.limit); got != tc.want {
			t.Errorf("Cut(%q, %d) = %q, want %q", tc.in, tc.limit, got, tc.want)
		}
	}
}
