package search

import (
	"container/heap"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/internal/memory/model"
)

// ScoredInsight pairs an insight with a relevance score.
type ScoredInsight struct {
	Insight *model.Insight `json:"insight"`
	Score   float64        `json:"score"`
}

// scoredHeap implements a min-heap for top-k ScoredInsight selection.
// Lowest score (weakest candidate) sits at the root for efficient eviction.
type scoredHeap []ScoredInsight

func (h scoredHeap) Len() int { return len(h) }
func (h scoredHeap) Less(i, j int) bool {
	if h[i].Score != h[j].Score {
		return h[i].Score < h[j].Score
	}
	return h[i].Insight.Importance < h[j].Insight.Importance
}
func (h scoredHeap) Swap(i, j int)       { h[i], h[j] = h[j], h[i] }
func (h *scoredHeap) Push(x interface{}) { *h = append(*h, x.(ScoredInsight)) }
func (h *scoredHeap) Pop() interface{} {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// KeywordSearch scores insights by token overlap with the query.
// Score = |intersection(query_tokens, content_tokens)| / |query_tokens|
func KeywordSearch(insights []*model.Insight, query string, limit int) []ScoredInsight {
	return keywordSearchCached(insights, query, limit, nil)
}

// keywordSearchCached is the internal implementation that optionally retains keyword scores.
// If scoreCache is non-nil, it stores overlap scores for reranking, including zeros.
func keywordSearchCached(insights []*model.Insight, query string, limit int, scoreCache map[string]float64) []ScoredInsight {
	queryTokens := Tokenize(query)
	if len(queryTokens) == 0 {
		return nil
	}

	// Mark only query tokens, once per row across all its fields. Row numbers
	// start at one so zero means the token has never matched.
	last := make(map[string]int, len(queryTokens))
	for token := range queryTokens {
		last[token] = 0
	}
	h := &scoredHeap{}
	for i, ins := range insights {
		intersection := 0
		match := func(token string) {
			if row, ok := last[token]; ok && row != i+1 {
				last[token] = i + 1
				intersection++
			}
		}
		visitTokens(ins.Content, match)
		for _, tag := range ins.Tags {
			visitTokens(tag, match)
		}
		for _, entity := range ins.Entities {
			visitTokens(entity, match)
		}
		score := float64(intersection) / float64(len(queryTokens))
		if scoreCache != nil {
			scoreCache[ins.ID] = score
		}
		if intersection == 0 {
			continue
		}

		if limit <= 0 || h.Len() < limit {
			heap.Push(h, ScoredInsight{Insight: ins, Score: score})
		} else if score > (*h)[0].Score || (score == (*h)[0].Score && ins.Importance > (*h)[0].Insight.Importance) {
			(*h)[0] = ScoredInsight{Insight: ins, Score: score}
			heap.Fix(h, 0)
		}
	}

	// Extract results in descending order (highest score first).
	result := make([]ScoredInsight, h.Len())
	for i := len(result) - 1; i >= 0; i-- {
		result[i] = heap.Pop(h).(ScoredInsight)
	}
	return result
}

// stopwords contains common English words that are filtered from token sets
// to improve similarity precision (MAGMA compliance: P7).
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

// Tokenize splits text into lowercase tokens with stopword filtering.
// English words split on whitespace/punctuation; CJK characters generate
// character bigrams. Common English stopwords are excluded.
func Tokenize(text string) map[string]bool {
	tokens := make(map[string]bool)
	visitTokens(text, func(token string) {
		if !stopwords[token] && !tokens[token] {
			tokens[strings.Clone(token)] = true
		}
	})
	return tokens
}

// visitTokens yields substrings of one field synchronously, including repeats
// and stopwords. A keyword query already excludes stopwords. Only Tokenize
// needs to retain the strings beyond the visit.
func visitTokens(text string, yield func(string)) {
	text = strings.ToLower(text)
	start, previousHan := -1, -1
	flush := func(end int) {
		if start >= 0 && (previousHan < 0 || previousHan == start) {
			yield(text[start:end])
		}
		start, previousHan = -1, -1
	}
	for i, r := range text {
		if r >= utf8.RuneSelf && unicode.Is(unicode.Han, r) {
			if previousHan < 0 {
				flush(i)
				start = i
			} else {
				yield(text[previousHan : i+utf8.RuneLen(r)])
			}
			previousHan = i
			continue
		}
		if previousHan >= 0 {
			flush(i)
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || (start >= 0 && continuesWord(r)) {
			if start < 0 {
				start = i
			}
		} else {
			flush(i)
		}
	}
	flush(len(text))
}

// continuesWord reports whether r belongs to the word before it: vowel signs
// and other combining marks, and the zero-width joiner of Indic conjuncts.
// Variation selectors only pick how an emoji or symbol is drawn, so they stay
// separators.
func continuesWord(r rune) bool {
	return r == '\u200d' || unicode.IsMark(r) && !unicode.Is(unicode.Variation_Selector, r)
}

// JaccardSimilarity computes token-set Jaccard similarity: |A∩B| / |A∪B|.
// Used for deduplication — stricter than ContentSimilarity because it penalises
// texts that share domain vocabulary but differ in the specific facts they state
// (e.g. same species name, different location).
func JaccardSimilarity(a, b string) float64 {
	tokA := Tokenize(a)
	tokB := Tokenize(b)
	if len(tokA) == 0 || len(tokB) == 0 {
		return 0
	}
	intersection := 0
	for t := range tokA {
		if tokB[t] {
			intersection++
		}
	}
	union := len(tokA) + len(tokB) - intersection
	if union == 0 {
		return 0
	}
	return float64(intersection) / float64(union)
}

// ContentSimilarity computes bidirectional token overlap between two texts.
// Returns max(overlap_a_to_b, overlap_b_to_a) for a symmetric measure.
func ContentSimilarity(a, b string) float64 {
	return TokenOverlapSimilarity(Tokenize(a), Tokenize(b))
}

// TokenOverlapSimilarity computes the same bidirectional overlap as
// ContentSimilarity over already-tokenized text. Neither input is modified.
func TokenOverlapSimilarity(tokA, tokB map[string]bool) float64 {
	if len(tokA) == 0 || len(tokB) == 0 {
		return 0
	}

	intersection := 0
	for t := range tokA {
		if tokB[t] {
			intersection++
		}
	}

	scoreA := float64(intersection) / float64(len(tokA))
	scoreB := float64(intersection) / float64(len(tokB))
	if scoreA > scoreB {
		return scoreA
	}
	return scoreB
}
