package workspace

import (
	"regexp"
	"strings"
	"unicode"

	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
)

// zhNoisePhrases lists conversational and interrogative framing phrases ordered
// longest-first. Replacing them with ASCII spaces prevents bogus cross-boundary
// Han bigrams (e.g. "问杭" in "请问杭州") and lets single-character nouns stand
// alone as 1-rune tokens in store.Tokens.
var zhNoisePhrases = []string{
	"帮我查一下", "帮我看一下", "帮我找一下", "帮我搜一下", "帮我问一下",
	"麻烦查一下", "麻烦看一下", "麻烦找一下",
	"请问一下", "我想知道", "能告诉我", "可以告诉我",
	"是多少钱", "什么时候", "什么地方",
	"查一下", "看一下", "找一下", "搜一下",
	"是多少", "多少钱", "是什么", "有哪些", "有啥",
	"在哪里", "在哪儿", "在哪", "怎么样", "怎么弄", "怎么办", "为什么",
	"现在的", "目前的", "上次定的", "之前定的", "刚才说的", "上次说的",
	"那就按", "那就", "那现在", "请问", "告诉我",
	"我们的", "你们的", "他们的", "我的", "你的",
	"哪些", "哪个", "什么", "多少", "怎么", "哪里",
}

var zhTrailingModalRe = regexp.MustCompile(`([吗呢吧啊呀哦嘛])(\s|$|[？?！!。，,；;：:])`)

var enLexicalStopWords = map[string]bool{
	"a": true, "about": true, "actually": true, "again": true, "all": true,
	"also": true, "am": true, "an": true, "and": true, "any": true, "are": true,
	"as": true, "at": true, "be": true, "been": true, "being": true, "both": true,
	"but": true, "by": true, "can": true, "could": true, "current": true,
	"currently": true, "did": true, "do": true, "does": true, "doing": true,
	"for": true, "from": true, "had": true, "has": true, "have": true,
	"having": true, "he": true, "her": true, "here": true, "hers": true,
	"him": true, "his": true, "how": true, "i": true, "if": true, "in": true,
	"into": true, "is": true, "it": true, "its": true, "just": true, "know": true,
	"let": true, "like": true, "many": true, "may": true, "me": true, "might": true,
	"much": true, "my": true, "now": true, "of": true, "on": true, "or": true,
	"our": true, "ours": true, "out": true, "please": true, "really": true,
	"search": true, "she": true, "should": true, "show": true, "so": true,
	"some": true, "tell": true, "than": true, "that": true, "the": true,
	"their": true, "theirs": true, "them": true, "then": true, "there": true,
	"these": true, "they": true, "this": true, "those": true, "through": true,
	"to": true, "too": true, "up": true, "us": true, "very": true, "was": true,
	"we": true, "were": true, "what": true, "whats": true, "when": true,
	"where": true, "which": true, "while": true, "who": true, "whom": true,
	"why": true, "will": true, "with": true, "would": true, "you": true,
	"your": true, "yours": true,
}

var zhAnaphoraMarkers = []string{
	"上次", "刚才", "之前", "先前", "那个", "这个", "那里", "这儿", "那儿",
	"那就", "那现在", "按原", "继续", "同样", "照旧", "它", "它们", "他", "她", "他们",
}

var enAnaphoraWords = map[string]bool{
	"it": true, "its": true, "that": true, "this": true, "those": true, "these": true,
	"they": true, "them": true, "there": true, "same": true, "previous": true,
	"previously": true, "earlier": true, "agreed": true, "last": true,
}

// sanitizeLexicalQuery strips conversational and interrogative filler from a
// natural-language query so zero-model BM25 search works cleanly on the exact
// same query string as LLM-grounded search. If stripping leaves no tokens, it
// returns raw trimmed unchanged.
func sanitizeLexicalQuery(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	s := zhTrailingModalRe.ReplaceAllString(trimmed, " $2")
	for _, phrase := range zhNoisePhrases {
		if strings.Contains(s, phrase) {
			s = strings.ReplaceAll(s, phrase, " ")
		}
	}

	// Replace punctuation with spaces and filter English stop words while keeping
	// Han segments, numbers, and domain identifiers intact.
	var b strings.Builder
	b.Grow(len(s))
	runes := []rune(s)
	for i := 0; i < len(runes); {
		r := runes[i]
		if unicode.Is(unicode.Han, r) {
			start := i
			for i < len(runes) && unicode.Is(unicode.Han, runes[i]) {
				i++
			}
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(string(runes[start:i]))
			continue
		}
		if isLatinTokenRune(r) {
			start := i
			for i < len(runes) && (isLatinTokenRune(runes[i]) || (i > start && (runes[i] == '-' || runes[i] == '_' || runes[i] == ':') && i+1 < len(runes) && isLatinTokenRune(runes[i+1]))) {
				i++
			}
			word := strings.ToLower(string(runes[start:i]))
			if !enLexicalStopWords[word] {
				if b.Len() > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(word)
			}
			continue
		}
		i++
	}

	for word := range hzstore.IndicWords(s) {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(word)
	}
	cleaned := strings.TrimSpace(b.String())
	if len(hzstore.Tokens(cleaned)) == 0 {
		return trimmed
	}
	return cleaned
}

func isLatinTokenRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// isAnaphoricQuery reports whether raw contains explicit co-reference cues
// (e.g. "上次", "那就", "那个", "that", "previous", "agreed") indicating that
// recent dialogue turns may carry the subject entity.
func isAnaphoricQuery(raw string) bool {
	for _, m := range zhAnaphoraMarkers {
		if strings.Contains(raw, m) {
			return true
		}
	}
	lower := strings.ToLower(raw)
	var word strings.Builder
	flush := func() bool {
		if word.Len() == 0 {
			return false
		}
		w := word.String()
		word.Reset()
		return enAnaphoraWords[w]
	}
	for _, r := range lower {
		if r >= 'a' && r <= 'z' {
			word.WriteRune(r)
		} else if flush() {
			return true
		}
	}
	return flush()
}

// extractRecentLexicalContext builds a compact sanitized query string from up to
// the last 2 user messages in recent (falling back to the last assistant message
// when no user messages are present).
func extractRecentLexicalContext(recent []hzretrieve.Message) string {
	if len(recent) == 0 {
		return ""
	}
	var parts []string
	for i := len(recent) - 1; i >= 0 && len(parts) < 2; i-- {
		if strings.TrimSpace(recent[i].Role) == "user" {
			if c := sanitizeLexicalQuery(recent[i].Text); c != "" {
				parts = append(parts, c)
			}
		}
	}
	if len(parts) == 0 {
		for i := len(recent) - 1; i >= 0; i-- {
			if c := sanitizeLexicalQuery(recent[i].Text); c != "" {
				parts = append(parts, c)
				break
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	// Deduplicate and cap token count so long prior turns cannot drown out BM25.
	joined := strings.Join(parts, " ")
	tokens := hzstore.Tokens(joined)
	if len(tokens) <= 16 {
		return joined
	}
	seen := make(map[string]bool, 16)
	capped := make([]string, 0, 16)
	for _, tok := range tokens {
		if !seen[tok] {
			seen[tok] = true
			capped = append(capped, tok)
			if len(capped) == 16 {
				break
			}
		}
	}
	return strings.Join(capped, " ")
}
