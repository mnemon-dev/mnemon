package safety

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"runtime/debug"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SHA256Hex returns the lowercase hex SHA-256 digest of raw.
func SHA256Hex(raw string) string {
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:])
}

// Recovered runs f and converts any panic into an error with its stack trace.
func Recovered(f func() error) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = fmt.Errorf("panic: %v\n%s", value, debug.Stack())
		}
	}()
	return f()
}

// IsJSSpace reports whether r matches JavaScript's \s and String.prototype.trim:
// Unicode space separators, the ASCII spaces, line terminators and the byte
// order mark, but not U+0085.
func IsJSSpace(r rune) bool {
	return r == 0xFEFF || r != '\u0085' && unicode.IsSpace(r)
}

// CollapseSpace is text.replace(/\s+/g, ' ').trim().
func CollapseSpace(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	pending := false
	for _, r := range text {
		if IsJSSpace(r) {
			pending = out.Len() > 0
			continue
		}
		if pending {
			out.WriteByte(' ')
			pending = false
		}
		out.WriteRune(r)
	}
	return out.String()
}

// JSLen is JavaScript's string length: the number of UTF-16 code units.
func JSLen(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r >= 0x10000 {
			n++
		}
	}
	return n
}

// JSSlice is s.slice(start, end) over UTF-16 unit indexes. A cut inside a
// surrogate pair moves left, so the result is always valid UTF-8 and never
// holds half a pair: a pair at the end cut is left out, a pair at the start
// cut is kept. Out-of-range indexes clamp, and end before start gives "".
func JSSlice(s string, start, end int) string {
	from, to := JSOffset(s, start), JSOffset(s, end)
	if to < from {
		return ""
	}
	return s[from:to]
}

// JSOffset is the byte offset of UTF-16 unit index unit in s, clamped to
// [0, len(s)]; a unit inside a surrogate pair gives the offset of the pair.
func JSOffset(s string, unit int) int {
	pos := 0
	for i, r := range s {
		width := 1
		if r >= 0x10000 {
			width = 2
		}
		if pos+width > unit {
			return i
		}
		pos += width
	}
	return len(s)
}

// StringifyJSON encodes v as JavaScript's JSON.stringify does: no HTML escaping
// of <, > and &, and the line separators U+2028 and U+2029 left as they are.
func StringifyJSON(v any) (string, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return "", err
	}
	raw := strings.TrimSuffix(buffer.String(), "\n")
	var out strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			out.WriteByte(raw[i])
			continue
		}
		if strings.HasPrefix(raw[i:], `\u2028`) || strings.HasPrefix(raw[i:], `\u2029`) {
			separator := '\u2028'
			if raw[i+5] == '9' {
				separator = '\u2029'
			}
			out.WriteRune(separator)
			i += 5
			continue
		}
		out.WriteByte(raw[i])
		if i+1 < len(raw) {
			i++
			out.WriteByte(raw[i])
		}
	}
	return out.String(), nil
}

// RuneEnd advances count UTF-8 runes from byte offset start in text.
func RuneEnd(text string, start, count int) int {
	end := start
	for end < len(text) && count > 0 {
		_, width := utf8.DecodeRuneInString(text[end:])
		end += width
		count--
	}
	return end
}

// Excerpt truncates text by runes around " … " when len([]rune(text)) > limit.
func Excerpt(text string, limit int) string {
	if utf := []rune(text); len(utf) > limit {
		return string(utf[:limit/2]) + " … " + string(utf[len(utf)-limit/2:])
	}
	return text
}

// AuthorExcerpt keeps head and tail of floor((limit-3)/2) UTF-16 units each
// around " … ", dropping any split surrogate pair. limit must be at least 3.
func AuthorExcerpt(s string, limit int) string {
	n := JSLen(s)
	if n <= limit {
		return s
	}
	half := (limit - 3) / 2
	head := JSOffset(s, half)
	tail := JSOffset(s, n-half)
	if JSLen(s[:tail]) < n-half {
		tail = JSOffset(s, n-half+1)
	}
	return s[:head] + " … " + s[tail:]
}

// ValidSourceText reports whether text fits limit bytes, is valid UTF-8, and has no NUL byte.
func ValidSourceText(text string, limit int) bool {
	return len(text) <= limit && utf8.ValidString(text) && !strings.ContainsRune(text, 0)
}

// ViewString reports whether s is non-blank, fits limit bytes, is valid UTF-8, and has no NUL byte.
func ViewString(s string, limit int) bool {
	return strings.TrimSpace(s) != "" && len(s) <= limit && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// SimpleListing is the reference excerpt and scan cost cap in UTF-16 units.
const SimpleListing = 600

// ProbabilityOrder orders probabilities highest-first, preserving ties.
func ProbabilityOrder(a, b float64) int {
	if a > b {
		return -1
	}
	if a < b {
		return 1
	}
	return 0
}

