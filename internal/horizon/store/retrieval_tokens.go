package store

import (
	"unicode"
	"unicode/utf8"
)

var stopwords = map[string]bool{
	"a": true, "an": true, "the": true, "is": true, "are": true, "was": true,
	"were": true, "be": true, "been": true, "being": true, "have": true,
	"has": true, "had": true, "do": true, "does": true, "did": true,
	"will": true, "would": true, "could": true, "should": true, "may": true,
	"might": true, "shall": true, "can": true, "to": true, "of": true,
	"in": true, "for": true, "on": true, "with": true, "at": true, "by": true,
	"from": true, "as": true, "into": true, "about": true, "that": true,
	"this": true, "it": true, "its": true, "or": true, "and": true, "but": true,
	"if": true, "not": true, "no": true, "so": true, "up": true, "out": true,
	"than": true, "then": true, "too": true, "very": true, "just": true,
	"also": true, "more": true, "some": true, "any": true, "all": true,
	"each": true, "i": true, "me": true, "my": true, "we": true, "you": true,
	"your": true, "he": true, "she": true, "they": true, "them": true,
	"his": true, "her": true, "our": true, "their": true, "what": true,
	"which": true, "who": true, "how": true, "when": true, "where": true,
}

func Tokenize(text string) map[string]bool {
	tokens := make(map[string]bool, min(64, len(text)/6+4))
	AddTokens(tokens, text)
	return tokens
}

func emitASCIIWord(tokens map[string]bool, text string, start, end int, hasUpper bool) {
	if !hasUpper {
		w := text[start:end]
		if !stopwords[w] {
			tokens[w] = true
		}
		return
	}
	L := end - start
	var stack [64]byte
	var buf []byte
	if L <= len(stack) {
		buf = stack[:L]
	} else {
		buf = make([]byte, L)
	}
	for k := 0; k < L; k++ {
		c := text[start+k]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[k] = c
	}
	if !stopwords[string(buf)] && !tokens[string(buf)] {
		tokens[string(buf)] = true
	}
}

func emitBytesWord(tokens map[string]bool, buf []byte) {
	if len(buf) == 0 {
		return
	}
	if !stopwords[string(buf)] && !tokens[string(buf)] {
		tokens[string(buf)] = true
	}
}

func AddTokens(tokens map[string]bool, text string) {
	n := len(text)
	if n == 0 {
		return
	}
	var mixedStack [128]byte
	i := 0
	for i < n {
		b := text[i]
		if b < 0x80 {
			if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') {
				start := i
				hasUpper := b >= 'A' && b <= 'Z'
				i++
				for i < n && text[i] < 0x80 {
					c := text[i]
					if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
						i++
					} else if c >= 'A' && c <= 'Z' {
						hasUpper = true
						i++
					} else {
						break
					}
				}
				if i < n && text[i] >= 0x80 {
					r, rw := utf8.DecodeRuneInString(text[i:])
					if !isHanRune(r) && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
						mb := mixedStack[:0]
						for k := start; k < i; k++ {
							c := text[k]
							if c >= 'A' && c <= 'Z' {
								c += 'a' - 'A'
							}
							mb = append(mb, c)
						}
						mb = utf8.AppendRune(mb, unicode.ToLower(r))
						i += rw
						i = scanMixedUnicodeWord(text, i, mb, tokens)
						continue
					}
				}
				emitASCIIWord(tokens, text, start, i, hasUpper)
				continue
			}
			i++
			continue
		}

		r, w := utf8.DecodeRuneInString(text[i:])
		if isHanRune(r) {
			firstStart := i
			prevStart := i
			i += w
			firstEnd := i
			runLen := 1
			for i < n {
				if text[i] < 0xE2 {
					break
				}
				nr, nw := utf8.DecodeRuneInString(text[i:])
				if !isHanRune(nr) {
					break
				}
				curStart := i
				i += nw
				tokens[text[prevStart:i]] = true
				prevStart = curStart
				runLen++
			}
			if runLen == 1 {
				tokens[text[firstStart:firstEnd]] = true
			}
			continue
		}

		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			mb := utf8.AppendRune(mixedStack[:0], unicode.ToLower(r))
			i += w
			i = scanMixedUnicodeWord(text, i, mb, tokens)
			continue
		}
		i += w
	}
}

func scanMixedUnicodeWord(text string, i int, mb []byte, tokens map[string]bool) int {
	n := len(text)
	for i < n {
		b := text[i]
		if b < 0x80 {
			if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
				mb = append(mb, b)
				i++
				continue
			}
			if b >= 'A' && b <= 'Z' {
				mb = append(mb, b+('a'-'A'))
				i++
				continue
			}
			break
		}
		r, w := utf8.DecodeRuneInString(text[i:])
		if isHanRune(r) || (!unicode.IsLetter(r) && !unicode.IsDigit(r)) {
			break
		}
		mb = utf8.AppendRune(mb, unicode.ToLower(r))
		i += w
	}
	emitBytesWord(tokens, mb)
	return i
}
