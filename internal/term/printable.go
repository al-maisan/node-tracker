package term

import (
	"strings"
	"unicode"
)

// Printable replaces what a terminal could interpret, such as C0 and C1
// control characters and so escape sequences, in untrusted text.
func Printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}
