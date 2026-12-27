package store

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

func isHanRune(r rune) bool {
	if r >= 0x4E00 && r <= 0x9FA5 {
		return true
	}
	if r < 0x2E80 {
		return false
	}
	return unicode.Is(unicode.Han, r)
}

func nextLatinByte(text string, i int) (ch byte, advance int, endsToken bool, needsNorm bool, ok bool) {
	if i >= len(text) {
		return 0, 0, false, false, false
	}
	b := text[i]
	if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
		return b, 1, false, false, true
	}
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A'), 1, false, true, true
	}
	if b == 0xC4 && i+1 < len(text) && text[i+1] == 0xB0 {
		return 'i', 2, true, true, true
	}
	if b == 0xE2 && i+2 < len(text) && text[i+1] == 0x84 && text[i+2] == 0xAA {
		return 'k', 3, false, true, true
	}
	return 0, 0, false, false, false
}

func isLatinSepByte(b byte) bool {
	return b == '-' || b == '_' || b == ':'
}

func scanAllTokens(text string, utf16Han bool, dst []string) []string {
	n := len(text)
	if n == 0 {
		if dst == nil {
			return []string{}
		}
		return dst
	}
	if dst == nil {
		dst = make([]string, 0, min(64, n/4+2))
	}
	var hanStack [32]string
	han := hanStack[:0]
	var offStack [64]int
	var normArena []byte

	i := 0
	for i < n {
		b := text[i]
		if b < 0x80 {
			if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') {
				dst, i, normArena = scanOneLatinToken(text, i, dst, normArena)
				continue
			}
			i++
			continue
		}
		if b == 0xC4 && i+1 < n && text[i+1] == 0xB0 {
			dst, i, normArena = scanOneLatinToken(text, i, dst, normArena)
			continue
		}
		if b == 0xE2 && i+2 < n && text[i+1] == 0x84 && text[i+2] == 0xAA {
			dst, i, normArena = scanOneLatinToken(text, i, dst, normArena)
			continue
		}
		if b < 0xE2 {
			_, w := utf8.DecodeRuneInString(text[i:])
			i += w
			continue
		}
		r, w := utf8.DecodeRuneInString(text[i:])
		if !isHanRune(r) {
			i += w
			continue
		}
		offsets := offStack[:0]
		offsets = append(offsets, i)
		hasSupp := r >= 0x10000
		i += w
		for i < n {
			if text[i] < 0xE2 {
				break
			}
			nr, nw := utf8.DecodeRuneInString(text[i:])
			if !isHanRune(nr) {
				break
			}
			offsets = append(offsets, i)
			if nr >= 0x10000 {
				hasSupp = true
			}
			i += nw
		}
		offsets = append(offsets, i)
		runLen := len(offsets) - 1
		if utf16Han && hasSupp {
			han = appendUTF16HanRun(han, text[offsets[0]:offsets[runLen]])
		} else if runLen == 1 {
			han = append(han, text[offsets[0]:offsets[1]])
		} else {
			for k := 0; k+1 < runLen; k++ {
				han = append(han, text[offsets[k]:offsets[k+2]])
			}
		}
	}
	if len(han) > 0 {
		dst = append(dst, han...)
	}
	if !utf16Han {
		for word := range IndicWords(text) {
			dst = append(dst, word)
		}
	}
	return dst
}

func visitLexicalTokensUnordered(text string, utf16Han bool, visit func(string)) int {
	n := len(text)
	if n == 0 {
		return 0
	}
	var offStack [64]int
	var normArena []byte
	var tmpLatin [1]string
	count := 0

	i := 0
	for i < n {
		b := text[i]
		if b < 0x80 {
			if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') {
				var out []string
				out, i, normArena = scanOneLatinToken(text, i, tmpLatin[:0], normArena)
				visit(out[0])
				count++
				continue
			}
			i++
			continue
		}
		if (b == 0xC4 && i+1 < n && text[i+1] == 0xB0) || (b == 0xE2 && i+2 < n && text[i+1] == 0x84 && text[i+2] == 0xAA) {
			var out []string
			out, i, normArena = scanOneLatinToken(text, i, tmpLatin[:0], normArena)
			visit(out[0])
			count++
			continue
		}
		if b < 0xE2 {
			_, w := utf8.DecodeRuneInString(text[i:])
			i += w
			continue
		}
		r, w := utf8.DecodeRuneInString(text[i:])
		if !isHanRune(r) {
			i += w
			continue
		}
		offsets := offStack[:0]
		offsets = append(offsets, i)
		hasSupp := r >= 0x10000
		i += w
		for i < n {
			if text[i] < 0xE2 {
				break
			}
			nr, nw := utf8.DecodeRuneInString(text[i:])
			if !isHanRune(nr) {
				break
			}
			offsets = append(offsets, i)
			if nr >= 0x10000 {
				hasSupp = true
			}
			i += nw
		}
		offsets = append(offsets, i)
		runLen := len(offsets) - 1
		if utf16Han && hasSupp {
			var suppStack [16]string
			for _, tok := range appendUTF16HanRun(suppStack[:0], text[offsets[0]:offsets[runLen]]) {
				visit(tok)
				count++
			}
		} else if runLen == 1 {
			visit(text[offsets[0]:offsets[1]])
			count++
		} else {
			for k := 0; k+1 < runLen; k++ {
				visit(text[offsets[k]:offsets[k+2]])
				count++
			}
		}
	}
	if !utf16Han {
		for word := range IndicWords(text) {
			visit(word)
			count++
		}
	}
	return count
}

func scanOneLatinToken(text string, start int, dst []string, normArena []byte) ([]string, int, []byte) {
	n := len(text)
	i := start
	needsNorm := false
	for i < n {
		b := text[i]
		if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
			i++
			continue
		}
		if b >= 'A' && b <= 'Z' {
			needsNorm = true
			i++
			continue
		}
		if isLatinSepByte(b) && i+1 < n {
			nb := text[i+1]
			if (nb >= 'a' && nb <= 'z') || (nb >= '0' && nb <= '9') {
				i += 2
				continue
			}
			if nb >= 'A' && nb <= 'Z' {
				needsNorm = true
				i += 2
				continue
			}
		}
		break
	}
	if i < n && (text[i] == 0xC4 || text[i] == 0xE2 || (isLatinSepByte(text[i]) && i+1 < n && (text[i+1] == 0xC4 || text[i+1] == 0xE2))) {
		return scanOneLatinTokenGeneral(text, start, dst, normArena)
	}
	if !needsNorm {
		return append(dst, text[start:i]), i, normArena
	}
	if normArena == nil {
		normArena = make([]byte, 0, len(text))
	}
	aStart := len(normArena)
	for k := start; k < i; k++ {
		c := text[k]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		normArena = append(normArena, c)
	}
	aEnd := len(normArena)
	tok := unsafe.String(&normArena[aStart], aEnd-aStart)
	return append(dst, tok), i, normArena
}

func scanOneLatinTokenGeneral(text string, start int, dst []string, normArena []byte) ([]string, int, []byte) {
	if normArena == nil {
		normArena = make([]byte, 0, len(text))
	}
	aStart := len(normArena)
	i := start
	for {
		ch, adv, ends, _, ok := nextLatinByte(text, i)
		if !ok {
			break
		}
		normArena = append(normArena, ch)
		i += adv
		if ends {
			aEnd := len(normArena)
			return append(dst, unsafe.String(&normArena[aStart], aEnd-aStart)), i, normArena
		}
		for {
			ch2, adv2, ends2, _, ok2 := nextLatinByte(text, i)
			if !ok2 {
				break
			}
			normArena = append(normArena, ch2)
			i += adv2
			if ends2 {
				aEnd := len(normArena)
				return append(dst, unsafe.String(&normArena[aStart], aEnd-aStart)), i, normArena
			}
		}
		if i < len(text) && isLatinSepByte(text[i]) {
			if _, _, _, _, okNext := nextLatinByte(text, i+1); okNext {
				normArena = append(normArena, text[i])
				i++
				continue
			}
		}
		break
	}
	aEnd := len(normArena)
	return append(dst, unsafe.String(&normArena[aStart], aEnd-aStart)), i, normArena
}

func appendUTF16HanRun(out []string, run string) []string {
	units := utf16.Encode([]rune(run))
	if len(units) == 1 {
		out = append(out, run)
	}
	for i := 0; i+1 < len(units); i++ {
		pair := units[i : i+2]
		if utf16.IsSurrogate(rune(pair[0])) != utf16.IsSurrogate(rune(pair[1])) || utf16.IsSurrogate(rune(pair[0])) && (pair[0] >= 0xdc00 || pair[1] < 0xdc00) {
			out = append(out, fmt.Sprintf("\x00%04x%04x", pair[0], pair[1]))
		} else {
			out = append(out, string(utf16.Decode(pair)))
		}
	}
	return out
}

func LexicalTokens(text string) []string {
	return scanAllTokens(text, true, nil)
}

func BM25Top(texts []string, query string, limit int) []int {
	if len(texts) == 0 {
		return []int{}
	}
	return NewBM25(texts).Top(query, limit)
}

type bm25Posting struct {
	doc uint32
	tf  uint32
}

type BM25Index struct {
	lengths  []int
	postings map[string][]bm25Posting
	average  float64
}

func NewBM25(texts []string) *BM25Index {
	x := &BM25Index{
		lengths:  make([]int, len(texts)),
		postings: make(map[string][]bm25Posting, min(4096, len(texts)*8+8)),
	}
	total := 0
	for i, text := range texts {
		docID := uint32(i)
		length := visitLexicalTokensUnordered(text, true, func(token string) {
			list := x.postings[token]
			if last := len(list) - 1; last >= 0 && list[last].doc == docID {
				list[last].tf++
				return
			}
			x.postings[token] = append(list, bm25Posting{doc: docID, tf: 1})
		})
		x.lengths[i] = length
		total += length
	}
	if len(x.lengths) > 0 {
		x.average = float64(total) / float64(len(x.lengths))
	}
	return x
}

type bm25Hit struct {
	i     int
	score float64
}

func compareLexDecimalInt(a, b int) int {
	if a == b {
		return 0
	}
	var bufA, bufB [20]byte
	sa := strconv.AppendInt(bufA[:0], int64(a), 10)
	sb := strconv.AppendInt(bufB[:0], int64(b), 10)
	return bytes.Compare(sa, sb)
}

func compareBM25Hit(a, b bm25Hit) int {
	if a.score != b.score {
		return cmp.Compare(b.score, a.score)
	}
	return compareLexDecimalInt(a.i, b.i)
}

func topBM25Hits(hits []bm25Hit, k int) []bm25Hit {
	keep := hits[:k]
	for i := k/2 - 1; i >= 0; i-- {
		bm25HitDown(keep, i)
	}
	for _, hit := range hits[k:] {
		if compareBM25Hit(hit, keep[0]) < 0 {
			keep[0] = hit
			bm25HitDown(keep, 0)
		}
	}
	return keep
}

func bm25HitDown(hits []bm25Hit, root int) {
	for {
		child := 2*root + 1
		if child >= len(hits) {
			return
		}
		if child+1 < len(hits) && compareBM25Hit(hits[child+1], hits[child]) > 0 {
			child++
		}
		if compareBM25Hit(hits[root], hits[child]) >= 0 {
			return
		}
		hits[root], hits[child] = hits[child], hits[root]
		root = child
	}
}

func (x *BM25Index) Top(query string, limit int) []int {
	if limit <= 0 || len(x.lengths) == 0 {
		return []int{}
	}
	var termStack [16][]bm25Posting
	termLists := termStack[:0]
	var idfStack [16]float64
	idfs := idfStack[:0]
	n := float64(len(x.lengths))

	qTokens := LexicalTokens(query)
	seen := make(map[string]bool, len(qTokens))
	potential := 0
	for _, token := range qTokens {
		if !seen[token] {
			seen[token] = true
			list := x.postings[token]
			if len(list) == 0 {
				continue
			}
			count := float64(len(list))
			termLists = append(termLists, list)
			idfs = append(idfs, JSLog(1+(n-count+0.5)/(count+0.5)))
			potential += len(list)
		}
	}
	if len(termLists) == 0 {
		return []int{}
	}

	average := x.average
	var hits []bm25Hit
	if potential < len(x.lengths)/4 {
		scores := make(map[uint32]float64, potential)
		for tIdx, list := range termLists {
			idf := idfs[tIdx]
			for _, p := range list {
				tf := float64(p.tf)
				scaled := float64(1.2 * (0.25 + 0.75*float64(x.lengths[p.doc])/average))
				scores[p.doc] += float64(1*idf) * float64(tf*2.2) / (tf + scaled)
			}
		}
		hits = make([]bm25Hit, 0, len(scores))
		for docIdx, score := range scores {
			if score > 0 {
				hits = append(hits, bm25Hit{i: int(docIdx), score: score})
			}
		}
	} else {
		scores := make([]float64, len(x.lengths))
		for tIdx, list := range termLists {
			idf := idfs[tIdx]
			for _, p := range list {
				tf := float64(p.tf)
				scaled := float64(1.2 * (0.25 + 0.75*float64(x.lengths[p.doc])/average))
				scores[p.doc] += float64(1*idf) * float64(tf*2.2) / (tf + scaled)
			}
		}
		hits = make([]bm25Hit, 0, min(len(x.lengths), potential))
		for docIdx, score := range scores {
			if score > 0 {
				hits = append(hits, bm25Hit{i: docIdx, score: score})
			}
		}
	}

	if len(hits) > limit {
		hits = topBM25Hits(hits, limit)
	}
	slices.SortFunc(hits, compareBM25Hit)
	take := min(limit, len(hits))
	out := make([]int, take)
	for idx := 0; idx < take; idx++ {
		out[idx] = hits[idx].i
	}
	return out
}

func ShownItems(n, limit int, text func(int) string, recency func(a, b int) int, query string) []bool {
	keep := make([]bool, n)
	if limit < 0 || n <= limit {
		for i := range keep {
			keep[i] = true
		}
		return keep
	}
	texts := make([]string, n)
	for i := range texts {
		texts[i] = text(i)
	}
	size := 0
	for _, i := range BM25Top(texts, query, (limit+1)/2) {
		keep[i] = true
		size++
	}
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return recency(b, a) })
	for _, i := range order {
		if size >= limit {
			break
		}
		if !keep[i] {
			keep[i] = true
			size++
		}
	}
	return keep
}

type StoredRecord struct {
	ID, Date, Session, Text string
	Lines                   []RecordLine
}

type RecordLine struct {
	Role      string `json:"role"`
	Continued bool   `json:"continued,omitempty"`
	Text      string `json:"text"`
}

func recordLines(content string, data map[string]any) []RecordLine {
	owners := chunkLines(data)
	if owners == nil {
		return nil
	}
	_, rest, found := strings.Cut(content, "\n")
	lines := strings.Split(rest, "\n")
	if !found || len(lines) != len(owners) {
		return nil
	}
	out := make([]RecordLine, len(lines))
	for i, line := range lines {
		owner := owners[i]
		if owner.offset == 0 {
			line = strings.TrimPrefix(line, owner.role+": ")
		}
		out[i] = RecordLine{Role: owner.role, Continued: owner.offset > 0, Text: line}
	}
	return out
}

func DecodeRecord(raw string) (record StoredRecord, ok bool) {
	var value recordValue
	if json.Unmarshal([]byte(raw), &value) != nil {
		return StoredRecord{}, false
	}
	record = StoredRecord{ID: value.ID, Date: evidenceDate(value), Text: value.Content, Lines: recordLines(value.Content, value.Data)}
	record.Session, _ = value.Data["session"].(string)
	return record, true
}
