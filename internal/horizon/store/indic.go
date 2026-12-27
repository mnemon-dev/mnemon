package store

import (
	"iter"
	"strings"
	"unicode"
)

// IndicWords yields Bengali and Devanagari words with their vowel signs and
// viramas intact. Use the same boundaries for indexing and query cleanup.
func IndicWords(input string) iter.Seq[string] {
	return func(yield func(string) bool) {
		// Both script blocks (U+0900..U+09FF) start with E0 in UTF-8.
		first := strings.IndexByte(input, 0xe0)
		if first < 0 {
			return
		}
		text := input[first:]
		start := 0
		var script *unicode.RangeTable
		for i, r := range text {
			if script != nil {
				if unicode.Is(script, r) && (unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)) {
					continue
				}
				if !yield(text[start:i]) {
					return
				}
				script = nil
			}
			if r < 0x900 || r > 0x9ff || !(unicode.IsLetter(r) || unicode.IsDigit(r)) {
				continue
			}
			switch {
			case unicode.Is(unicode.Bengali, r):
				script = unicode.Bengali
			case unicode.Is(unicode.Devanagari, r):
				script = unicode.Devanagari
			}
			start = i
		}
		if script != nil {
			yield(text[start:])
		}
	}
}
