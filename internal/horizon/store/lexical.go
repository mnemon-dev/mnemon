package store

import (
	"cmp"
	"math"
	"slices"
	"sort"
	"strings"
)

var stop = func() map[string]bool {
	words := `about above after again against all also and any are aren't because been before being below between both but can
could did didn't does doesn't doing don't down during each few for from further had has have having her here hers herself him himself his
how into isn't it's its itself just like more most myself not now off once only other our ours ourselves out over own same she should some
such than that that's the their theirs them themselves then there these they this those through too under until very was wasn't were
weren't what what's when where which while who whom why will with would you your yours yourself yourselves really`
	out := map[string]bool{}
	for _, w := range strings.Fields(words) {
		out[w] = true
	}
	return out
}()

func Tokens(text string) []string {
	return scanAllTokens(text, false, nil)
}

type termCount struct {
	token string
	count int
}
type lexicalDoc struct {
	id         string
	searchText string
	terms      []termCount
	tf         map[string]int
	length     int
}
type lexicalIndex struct {
	docs     []lexicalDoc
	df       map[string]int
	total    int
	n        int
	postings map[string][]posting
	parts    []*lexicalIndex
}
type posting struct{ doc, count uint32 }
type scored struct {
	id    string
	score float64
}

func newLexical(records []record) *lexicalIndex {
	index := &lexicalIndex{
		docs:     make([]lexicalDoc, len(records)),
		df:       make(map[string]int, min(8192, len(records)*8+8)),
		n:        len(records),
		postings: make(map[string][]posting, min(8192, len(records)*8+8)),
	}
	for i, r := range records {
		docID := uint32(i)
		length := visitLexicalTokensUnordered(r.SearchText, false, func(token string) {
			list := index.postings[token]
			if last := len(list) - 1; last >= 0 && list[last].doc == docID {
				list[last].count++
				return
			}
			index.df[token]++
			index.postings[token] = append(list, posting{doc: docID, count: 1})
		})
		index.docs[i] = lexicalDoc{
			id:         r.ID,
			searchText: r.SearchText,
			length:     length,
		}
		index.total += length
	}
	return index
}

func (index *lexicalIndex) search(query string) []string {
	return index.searchN(query, index.n)
}

func (index *lexicalIndex) searchN(query string, limit int) []string {
	return rank(index.hits(query), limit)
}

func (index *lexicalIndex) hits(query string) []scored {
	qTokens := Tokens(query)
	terms := make([]string, 0, len(qTokens))
	seen := make(map[string]bool, len(qTokens))
	for _, t := range qTokens {
		if !seen[t] {
			terms = append(terms, t)
			seen[t] = true
		}
	}
	n := float64(index.n)
	if len(terms) == 0 {
		return nil
	}
	average := 1.0
	if n > 0 {
		average = float64(index.total) / n
	}
	parts := index.parts
	if index.postings != nil {
		parts = []*lexicalIndex{index}
	}
	if parts != nil {
		capacity := 0
		for _, part := range parts {
			capacity += part.potentialHits(terms)
		}
		hits := make([]scored, 0, capacity)
		for _, part := range parts {
			hits = part.appendPostingScores(hits, terms, n, average, index.df)
		}
		return hits
	}
	idfs := make([]float64, len(terms))
	for i, token := range terms {
		df := float64(index.df[token])
		idfs[i] = jsLog(1 + (n-df+0.5)/(df+0.5))
	}
	hits := make([]scored, 0, len(index.docs))
	for _, doc := range index.docs {
		score := 0.0
		scaled := 0.0
		hasScaled := false
		for i, token := range terms {
			tfInt := doc.tf[token]
			if tfInt == 0 {
				continue
			}
			if !hasScaled {
				scaled = float64(1.2 * (0.25 + 0.75*float64(doc.length)/average))
				hasScaled = true
			}
			tf := float64(tfInt)
			idf := idfs[i]
			score += 1 * idf * (tf * 2.2) / (tf + scaled)
		}
		if score > 0 {
			hits = append(hits, scored{doc.id, score})
		}
	}
	return hits
}

func (index *lexicalIndex) potentialHits(terms []string) int {
	potential := 0
	for _, token := range terms {
		potential += min(len(index.postings[token]), len(index.docs)-potential)
		if potential == len(index.docs) {
			break
		}
	}
	return potential
}

func (index *lexicalIndex) appendPostingScores(hits []scored, terms []string, n, average float64, dfCounts map[string]int) []scored {
	potential := index.potentialHits(terms)
	if potential == 0 {
		return hits
	}
	if potential < len(index.docs)/8 {
		return index.appendSparseScores(hits, terms, n, average, dfCounts, potential)
	}
	scores := make([]float64, len(index.docs))
	scaled := make([]float64, len(index.docs))
	for i, doc := range index.docs {
		scaled[i] = float64(1.2 * (0.25 + 0.75*float64(doc.length)/average))
	}
	for _, token := range terms {
		df := float64(dfCounts[token])
		idf := jsLog(1 + (n-df+0.5)/(df+0.5))
		for _, p := range index.postings[token] {
			tf := float64(p.count)
			scores[p.doc] += 1 * idf * (tf * 2.2) / (tf + scaled[p.doc])
		}
	}
	for i, score := range scores {
		if score > 0 {
			hits = append(hits, scored{index.docs[i].id, score})
		}
	}
	return hits
}

func (index *lexicalIndex) appendSparseScores(hits []scored, terms []string, n, average float64, dfCounts map[string]int, capacity int) []scored {
	scores := make(map[uint32]float64, capacity)
	for _, token := range terms {
		df := float64(dfCounts[token])
		idf := jsLog(1 + (n-df+0.5)/(df+0.5))
		for _, p := range index.postings[token] {
			tf := float64(p.count)
			scaled := float64(1.2 * (0.25 + 0.75*float64(index.docs[p.doc].length)/average))
			scores[p.doc] += 1 * idf * (tf * 2.2) / (tf + scaled)
		}
	}
	for pos, score := range scores {
		if score > 0 {
			hits = append(hits, scored{index.docs[pos].id, score})
		}
	}
	return hits
}

func rank(hits []scored, limit int) []string {
	finiteOrder := true
	for _, hit := range hits {
		if math.IsNaN(hit.score) {
			finiteOrder = false
			break
		}
	}
	if finiteOrder {
		if limit > 0 && len(hits) > limit {
			hits = topScores(hits, limit)
		}
		slices.SortFunc(hits, compareScore)
	} else {
		sort.SliceStable(hits, func(i, j int) bool {
			return hits[i].score == hits[j].score && hits[i].id < hits[j].id || hits[i].score > hits[j].score
		})
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.id
	}
	return out
}

func compareScore(a, b scored) int {
	if a.score == b.score {
		return cmp.Compare(a.id, b.id)
	}
	if a.score > b.score {
		return -1
	}
	return 1
}

func topScores(hits []scored, k int) []scored {
	keep := hits[:k]
	for i := k/2 - 1; i >= 0; i-- {
		scoreDown(keep, i)
	}
	for _, hit := range hits[k:] {
		if compareScore(hit, keep[0]) < 0 {
			keep[0] = hit
			scoreDown(keep, 0)
		}
	}
	return keep
}

func scoreDown(hits []scored, root int) {
	for {
		child := 2*root + 1
		if child >= len(hits) {
			return
		}
		if child+1 < len(hits) && compareScore(hits[child+1], hits[child]) > 0 {
			child++
		}
		if compareScore(hits[root], hits[child]) >= 0 {
			return
		}
		hits[root], hits[child] = hits[child], hits[root]
		root = child
	}
}

func (index *lexicalIndex) feedback(ids []string, query string) []string {
	if len(ids) == 0 {
		return []string{}
	}
	qTokens := Tokens(query)
	exclude := make(map[string]bool, len(qTokens))
	for _, token := range qTokens {
		exclude[token] = true
	}
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	docs := make(map[string]*lexicalDoc, len(ids))
	for i := range index.docs {
		if wanted[index.docs[i].id] {
			docs[index.docs[i].id] = &index.docs[i]
			if len(docs) == len(wanted) {
				break
			}
		}
	}
	scores := map[string]float64{}
	order := []string{}
	var tokBuf []string
	var docOrder []string
	for _, id := range ids {
		doc := docs[id]
		if doc == nil {
			continue
		}
		terms := doc.terms
		if len(terms) == 0 && doc.searchText != "" {
			tokBuf = scanAllTokens(doc.searchText, false, tokBuf[:0])
			tf := make(map[string]int, len(tokBuf))
			docOrder = docOrder[:0]
			for _, tok := range tokBuf {
				prev := tf[tok]
				if prev == 0 {
					docOrder = append(docOrder, tok)
				}
				tf[tok] = prev + 1
			}
			terms = make([]termCount, len(docOrder))
			for i, tok := range docOrder {
				terms[i] = termCount{token: tok, count: tf[tok]}
			}
			doc.terms = terms
		}
		for _, term := range terms {
			token := term.token
			if !feedbackToken(token, exclude) {
				continue
			}
			if _, ok := scores[token]; !ok {
				order = append(order, token)
			}
			scores[token] += float64(float64(term.count) * jsLog(1+float64(index.n)/(float64(index.df[token])+0.5)))
		}
	}
	hits := make([]scored, len(order))
	for i, t := range order {
		hits[i] = scored{t, scores[t]}
	}
	return rank(hits, 10)
}

func isASCIIAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func containsAnyHanRune(s string) bool {
	for _, r := range s {
		if isHanRune(r) {
			return true
		}
	}
	return false
}

func feedbackToken(token string, exclude map[string]bool) bool {
	return !exclude[token] && !stop[token] && !isASCIIAllDigits(token) &&
		(len(token) >= 3 || containsAnyHanRune(token))
}

func fuse(rankings ...[]string) []string {
	return scoredIDs(fuseRanked(rankings...))
}

func fuseRanked(rankings ...[]string) []scored {
	hits := fusedHits(rankings...)
	slices.SortFunc(hits, compareScore)
	return hits
}

func scoredIDs(hits []scored) []string {
	ids := make([]string, len(hits))
	for i, hit := range hits {
		ids[i] = hit.id
	}
	return ids
}

func fusedHits(rankings ...[]string) []scored {
	capHint := 0
	for _, r := range rankings {
		capHint += min(200, len(r))
	}
	scores := make(map[string]float64, capHint)
	ids := make([]string, 0, capHint)
	for _, ranking := range rankings {
		limit := min(200, len(ranking))
		for i := 0; i < limit; i++ {
			id := ranking[i]
			if _, ok := scores[id]; !ok {
				ids = append(ids, id)
			}
			scores[id] += 1 / (60 + float64(i))
		}
	}
	hits := make([]scored, len(ids))
	for i, id := range ids {
		hits[i] = scored{id, scores[id]}
	}
	return hits
}
