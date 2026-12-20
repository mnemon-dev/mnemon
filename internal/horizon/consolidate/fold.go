package consolidate

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

const (
	timelineMaxTokens = 8192
	dropErrors        = 3
	dropAfter         = 10 * time.Minute
)

var (
	authorSessionHeading = regexp.MustCompile(`^Conversation #(\d+) on (\d{4}/\d{2}/\d{2})[^\n]*\n?`)
	sessionHeading       = regexp.MustCompile(`^Conversation (\S+) on (\d{4}/\d{2}/\d{2})[^\n]*\n?`)
)

func readable(reading RoleReading, title, content string, data map[string]any, tally map[string]ReadUnits) (header, body string, ok bool) {
	if data["format"] == "text-v1" {
		if role, _ := data["role"].(string); strings.TrimSpace(role) != "" {
			role = strings.TrimSpace(role)
			trimmed := strings.TrimSpace(content)
			if trimmed == "" {
				return "", "", false
			}
			units := safety.JSLen(content)
			read := 0
			out := ""
			startByte, _ := data["start"].(float64)
			switch reading.modeOf(role) {
			case ReadIgnore:
				// Skip ignored roles completely.
			case ReadExcerpt:
				if startByte == 0 {
					read = min(units, reading.Excerpt)
					line := content
					if units > reading.Excerpt {
						line = safety.JSSlice(content, 0, reading.Excerpt) + " …"
					}
					out = role + ": " + line
				}
			default: // ReadFull
				read = units
				out = role + ": " + content
			}
			if tally != nil {
				bucket := reading.Bucket(role)
				counted := tally[bucket]
				counted.Read += read
				counted.Skipped += units - read
				tally[bucket] = counted
			}
			if out == "" {
				return "", "", false
			}
			return safety.JSSlice(title, 0, 40), out, true
		}
		return safety.JSSlice(title, 0, 40), content, strings.TrimSpace(content) != ""
	}
	if owners := chunkLines(data); owners != nil {
		heading, rest, found := strings.Cut(content, "\n")
		if lines := strings.Split(rest, "\n"); found && len(lines) == len(owners) {
			body, ok = readLines(reading, lines, owners, tally)
			if !ok {
				return "", "", false
			}
			return chunkHeader(heading), body, true
		}
	}
	if lines := strings.Split(content, "\n"); isDataLine(lines[len(lines)-1]) {
		content = strings.Join(lines[:len(lines)-1], "\n")
	}
	session := authorSessionHeading.FindStringSubmatch(content)
	if session == nil {
		session = sessionHeading.FindStringSubmatch(content)
	}
	if session == nil {
		if strings.TrimFunc(content, safety.IsJSSpace) == "" {
			return "", "", false
		}
		return safety.JSSlice(title, 0, 40), safety.JSSlice(content, 2000*0, 2000), true
	}
	header, body = session[2]+" (session "+session[1]+")", content[len(session[0]):]
	if strings.TrimFunc(body, safety.IsJSSpace) == "" {
		return "", "", false
	}
	return header, body, true
}

type lineOwner struct {
	role   string
	offset int
}

func chunkLines(data map[string]any) []lineOwner {
	raw, ok := data["lines"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	owners := make([]lineOwner, len(raw))
	for i, item := range raw {
		entry, _ := item.(map[string]any)
		role, isRole := entry["role"].(string)
		offset, isOffset := entry["offset"].(float64)
		if !isRole || !isOffset || offset < 0 {
			return nil
		}
		owners[i] = lineOwner{role: role, offset: int(offset)}
	}
	return owners
}

func readLines(reading RoleReading, lines []string, owners []lineOwner, tally map[string]ReadUnits) (string, bool) {
	var kept []string
	for i, line := range lines {
		owner, units, read := owners[i], safety.JSLen(line), 0
		switch reading.modeOf(owner.role) {
		case ReadFull:
			kept, read = append(kept, line), units
		case ReadExcerpt:
			room := reading.Excerpt - owner.offset
			if room <= 0 {
				break
			}
			prefix := ""
			if owner.offset == 0 && strings.HasPrefix(line, owner.role+": ") {
				prefix, line = owner.role+": ", line[len(owner.role)+2:]
			}
			read = safety.JSLen(prefix) + min(safety.JSLen(line), room)
			if safety.JSLen(line) > room {
				line = safety.JSSlice(line, 0, room) + " …"
			}
			kept = append(kept, prefix+line)
		}
		if tally != nil {
			bucket := reading.Bucket(owner.role)
			counted := tally[bucket]
			counted.Read += read
			counted.Skipped += units - read
			tally[bucket] = counted
		}
	}
	return strings.Join(kept, "\n"), len(kept) > 0
}

func chunkHeader(heading string) string {
	if session := sessionHeading.FindStringSubmatch(heading + "\n"); session != nil {
		return session[2] + " (session " + session[1] + ")"
	}
	return strings.TrimSuffix(heading, ":")
}

func isDataLine(line string) bool {
	t := strings.TrimFunc(line, safety.IsJSSpace)
	return len(t) >= 2 && t[0] == '{' && t[len(t)-1] == '}' && !strings.ContainsAny(t, "\r\n\u2028\u2029")
}

func nextBatch(pending []store.PendingRecord, chars int, flush bool) []store.PendingRecord {
	if len(pending) > 0 && pending[0].Span != nil {
		return interactionBatch(pending, chars, flush)
	}
	size := 0
	for i, record := range pending {
		// A late insertion can change the prefix, but need not shift every
		// subsequent extraction. Only the exact model-input hash permits reuse.
		if i > 0 && (record.BatchStart || record.Span != nil) {
			return pending[:i:i]
		}
		size += safety.JSLen(record.Text)
		if size >= chars {
			return pending[: i+1 : i+1]
		}
	}
	if flush && len(pending) > 0 {
		return pending[:len(pending):len(pending)]
	}
	return nil
}

func batchSection(heading string, batch []store.PendingRecord) string {
	if len(batch) > 0 && batch[0].Span != nil {
		return interactionSection(heading, batch)
	}
	shown := []string{}
	for i, record := range batch {
		header := formatPendingRecordHeader(record)
		shown = append(shown, fmt.Sprintf("[r%d] %s\n%s", i, header, record.Text))
	}
	return heading + "\n\n" + strings.Join(shown, "\n\n")
}

func formatPendingRecordHeader(record store.PendingRecord) string {
	header := strings.TrimSpace(record.Header)
	if !record.ExplicitEventAt {
		return header
	}
	evAt := strings.TrimSpace(record.EventAt)
	if evAt == "" {
		return header
	}
	dateISO := canonicalDatePrefix(evAt)
	dateSlash := strings.ReplaceAll(dateISO, "-", "/")
	if header == "" {
		return evAt
	}
	if dateISO != "" && (strings.Contains(header, dateISO) || strings.Contains(header, dateSlash)) {
		return header
	}
	return header + " | " + evAt
}

func canonicalDatePrefix(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) < 10 {
		return ""
	}
	head := strings.ReplaceAll(s[:10], "/", "-")
	if head[4] != '-' || head[7] != '-' {
		return ""
	}
	if _, err := time.Parse(time.DateOnly, head); err != nil || head[:4] == "0000" {
		return ""
	}
	return head
}

func dateExplicitlyMentionedInRecords(rawDate, normDate string, cited []store.PendingRecord) bool {
	if normDate == "" {
		return false
	}
	slashDate := strings.ReplaceAll(normDate, "-", "/")
	year := normDate[:4]
	month := strings.TrimLeft(normDate[5:7], "0")
	day := strings.TrimLeft(normDate[8:10], "0")
	zhDate := fmt.Sprintf("%s年%s月%s日", year, month, day)
	zhDatePad := fmt.Sprintf("%s年%s月%s日", year, normDate[5:7], normDate[8:10])
	rawTrim := strings.TrimSpace(rawDate)
	for _, rec := range cited {
		txt := rec.Text
		if strings.Contains(txt, normDate) || strings.Contains(txt, slashDate) ||
			strings.Contains(txt, zhDate) || strings.Contains(txt, zhDatePad) ||
			(rawTrim != "" && len(rawTrim) >= 8 && strings.Contains(txt, rawTrim)) {
			return true
		}
	}
	return false
}

func groundExtractedDate(rawDate string, cited []store.PendingRecord) string {
	originDates := map[string]bool{}
	bestOrigin := ""
	for _, rec := range cited {
		if !rec.ExplicitEventAt {
			continue
		}
		if d := canonicalDatePrefix(rec.EventAt); d != "" {
			originDates[d] = true
			if d > bestOrigin {
				bestOrigin = d
			}
		}
	}
	normRaw := canonicalDatePrefix(rawDate)
	if bestOrigin == "" {
		// Legacy transcripts can carry a dated header without an explicit
		// timestamp. Otherwise a date must be supported by the cited text.
		// EventAt alone may be the import time and is not evidence.
		if normRaw != "" {
			for _, rec := range cited {
				if canonicalDatePrefix(rec.Header) == normRaw {
					return strings.TrimSpace(rawDate)[:10]
				}
			}
		}
		if dateExplicitlyMentionedInRecords(rawDate, normRaw, cited) {
			return normRaw
		}
		return ""
	}
	if normRaw == "" {
		return bestOrigin
	}
	if originDates[normRaw] {
		return normRaw
	}
	if dateExplicitlyMentionedInRecords(rawDate, normRaw, cited) {
		return normRaw
	}
	return bestOrigin
}

var (
	lexicalLatin = regexp.MustCompile(`[a-z0-9]+(?:[-_:][a-z0-9]+)*`)
	lexicalHan   = regexp.MustCompile(`\p{Han}+`)
)

// LexicalTokens tokenizes text as the reference LexicalIndex does.
func LexicalTokens(text string) []string {
	out := lexicalLatin.FindAllString(strings.ToLower(strings.ReplaceAll(text, "\u0130", "i\u0307")), -1)
	if out == nil {
		out = []string{}
	}
	for _, run := range lexicalHan.FindAllString(text, -1) {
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
	}
	return out
}

// BM25Top ranks texts against query using JS-rounded BM25.
func BM25Top(texts []string, query string, limit int) []int {
	if len(texts) == 0 {
		return []int{}
	}
	return NewBM25(texts).Top(query, limit)
}

type BM25Index struct {
	docs    []bm25Doc
	df      map[string]int
	average float64
}

type bm25Doc struct {
	tf     map[string]int
	length int
}

func NewBM25(texts []string) *BM25Index {
	x, total := &BM25Index{docs: make([]bm25Doc, len(texts)), df: map[string]int{}}, 0
	for i, text := range texts {
		tokens := LexicalTokens(text)
		x.docs[i] = bm25Doc{tf: map[string]int{}, length: len(tokens)}
		for _, token := range tokens {
			if x.docs[i].tf[token] == 0 {
				x.df[token]++
			}
			x.docs[i].tf[token]++
		}
		total += len(tokens)
	}
	x.average = float64(total) / float64(len(x.docs))
	return x
}

func (x *BM25Index) Top(query string, limit int) []int {
	docs, df, average := x.docs, x.df, x.average
	terms, seen := []string{}, map[string]bool{}
	for _, token := range LexicalTokens(query) {
		if !seen[token] {
			terms, seen[token] = append(terms, token), true
		}
	}
	n := float64(len(docs))
	type hit struct {
		i     int
		id    string
		score float64
	}
	hits := []hit{}
	for i, d := range docs {
		score := 0.0
		for _, token := range terms {
			tf := float64(d.tf[token])
			if tf == 0 {
				continue
			}
			count := float64(df[token])
			idf := store.JSLog(1 + (n-count+0.5)/(count+0.5))
			scaled := float64(1.2 * (0.25 + 0.75*float64(d.length)/average))
			score += float64(1*idf) * float64(tf*2.2) / (tf + scaled)
		}
		if score > 0 {
			hits = append(hits, hit{i, strconv.Itoa(i), score})
		}
	}
	slices.SortFunc(hits, func(a, b hit) int {
		if a.score != b.score {
			return cmp.Compare(b.score, a.score)
		}
		return strings.Compare(a.id, b.id)
	})
	out := []int{}
	for _, h := range hits[:min(limit, len(hits))] {
		out = append(out, h.i)
	}
	return out
}

// ParseTimelineReply extracts the outer JSON object from a model completion reply.
func ParseTimelineReply(text string) (map[string]json.RawMessage, bool) {
	return parseTimelineReply(text)
}

func parseTimelineReply(text string) (map[string]json.RawMessage, bool) {
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return nil, false
	}
	var value map[string]json.RawMessage
	if json.Unmarshal([]byte(text[start:end+1]), &value) != nil || value == nil {
		return nil, false
	}
	return value, true
}

var batchRef = regexp.MustCompile(`^r?([0-9]+)$`)

func applyReplyWith(m *store.TimelineMemory, batch []store.PendingRecord, reply string, entities bool, untitled string) error {
	value, ok := parseTimelineReply(reply)
	if !ok {
		return errors.New("consolidation reply holds no JSON object")
	}
	if m.Facts == nil {
		m.Facts = map[string][]store.FactValue{}
	}
	refIndices := func(raw json.RawMessage) ([]string, []store.PendingRecord) {
		outIDs := []string{}
		outRecs := []store.PendingRecord{}
		for _, item := range jsonList(raw) {
			match := batchRef.FindStringSubmatch(strings.TrimFunc(jsString(item), safety.IsJSSpace))
			if match == nil {
				continue
			}
			if i, err := strconv.Atoi(match[1]); err == nil && i < len(batch) {
				outIDs = append(outIDs, batch[i].ID)
				outRecs = append(outRecs, batch[i])
			}
		}
		return outIDs, outRecs
	}
	names := func(raw json.RawMessage) []string {
		if !entities {
			return nil
		}
		var out []string
		for _, item := range jsonList(raw) {
			if name := jsonText(item); name != "" && !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
		return out
	}
	events := jsonList(value["events"])
	for _, raw := range events {
		ev := jsonObject(raw)
		said := jsonText(ev["text"])
		if said == "" {
			continue
		}
		label := jsonText(ev["thread"])
		evIDs, evRecs := refIndices(ev["records"])
		if len(evIDs) == 0 || len(evIDs) != len(jsonList(ev["records"])) {
			continue
		}
		at := slices.IndexFunc(m.Threads, func(t store.Thread) bool { return t.ID == label })
		if at < 0 {
			title := label
			if len(title) >= 4 && strings.EqualFold(title[:4], "new:") {
				title = title[4:]
			}
			if title = strings.TrimFunc(title, safety.IsJSSpace); title == "" {
				title = untitled
			}
			for i := len(m.Threads) - 1; i >= 0; i-- {
				t := m.Threads[i]
				if strings.EqualFold(t.Title, title) {
					at = i
					break
				}
			}
			if at < 0 {
				m.Threads = append(m.Threads, store.Thread{ID: m.AllocateThreadID(), Title: title})
				at = len(m.Threads) - 1
			}
		}

		evDate := groundExtractedDate(jsonText(ev["date"]), evRecs)
		m.Events = append(m.Events, store.Event{Thread: m.Threads[at].ID, Date: evDate, Text: said, Records: evIDs, Entities: names(ev["entities"])})
	}
	for _, raw := range jsonList(value["facts"]) {
		f := jsonObject(raw)
		key, said := strings.ToLower(jsonText(f["key"])), jsonText(f["value"])
		if key == "" || said == "" {
			continue
		}
		var conflict bool
		if json.Unmarshal(f["conflict"], &conflict) != nil {
			conflict = false
		}
		fIDs, fRecs := refIndices(f["records"])
		var withdrawn bool
		if raw, ok := f["withdrawn"]; ok && json.Unmarshal(raw, &withdrawn) != nil {
			continue
		}
		if len(fIDs) == 0 || len(fIDs) != len(jsonList(f["records"])) || withdrawn && conflict {
			continue
		}
		if _, known := m.Facts[key]; !known {
			m.FactOrder = append(m.FactOrder, key)
		}
		next := store.FactValue{
			Value: said, Date: groundExtractedDate(jsonText(f["date"]), fRecs), Records: fIDs,
			Conflict: conflict, Withdrawn: &withdrawn, Entities: names(f["entities"]),
		}
		m.Facts[key] = store.NormalizeFactValueChain(append(m.Facts[key], next))
	}
	for _, raw := range jsonList(value["directives"]) {
		d := jsonObject(raw)
		said := jsonText(d["text"])
		if said == "" {
			continue
		}
		dIDs, dRecs := refIndices(d["records"])
		if len(batch) > 0 && batch[0].Span != nil && (len(dIDs) != len(jsonList(d["records"])) || !standingEvidence(dRecs, jsonText(d["standingQuote"]))) {
			continue
		}
		dDate := groundExtractedDate(jsonText(d["date"]), dRecs)
		next := store.Directive{Text: said, Date: dDate, Records: dIDs}
		if !slices.ContainsFunc(m.Directives, func(old store.Directive) bool { return sameDirective(old, next) }) {
			m.Directives = append(m.Directives, next)
		}
	}
	return nil
}

func sameDirective(a, b store.Directive) bool {
	if a.Text != b.Text || a.Date != b.Date {
		return false
	}
	refs := func(ids []string) []string {
		ids = slices.Clone(ids)
		slices.Sort(ids)
		return slices.Compact(ids)
	}
	return slices.Equal(refs(a.Records), refs(b.Records))
}

func jsonList(raw json.RawMessage) []json.RawMessage {
	var out []json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func jsonObject(raw json.RawMessage) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func jsonText(raw json.RawMessage) string {
	var out string
	if json.Unmarshal(raw, &out) != nil {
		return ""
	}
	return strings.TrimFunc(out, safety.IsJSSpace)
}

func jsString(raw json.RawMessage) string {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	var format func(any, bool) string
	format = func(value any, inArray bool) string {
		switch v := value.(type) {
		case string:
			return v
		case float64:
			if v == 0 {
				return "0"
			}
			if v > -1e21 && v < 1e21 && v == math.Trunc(v) {
				return strconv.FormatFloat(v, 'f', -1, 64)
			}
			return strconv.FormatFloat(v, 'g', -1, 64)
		case bool:
			return strconv.FormatBool(v)
		case nil:
			if inArray {
				return ""
			}
			return "null"
		case []any:
			parts := make([]string, len(v))
			for i, item := range v {
				parts[i] = format(item, true)
			}
			return strings.Join(parts, ",")
		default:
			return "[object Object]"
		}
	}
	return format(value, false)
}

func (e *Engine) consolidateLayered(ctx context.Context, req ConsolidateRequest) (ConsolidateResult, error) {
	totalStart := time.Now()
	timings := &ConsolidateTimings{}
	settings := e.Config
	model := e.Models.Consolidator
	if model == nil {
		model = e.Models.Planner
	}
	if e.Overlay == nil || (model == nil && req.Managed == nil) {
		return ConsolidateResult{}, errors.New("timelines consolidation requires an overlay store and a completion model")
	}
	if e.Store.ReadOnly() || e.Overlay.ReadOnly() {
		return ConsolidateResult{}, errors.New("consolidation is unavailable with readonly storage")
	}
	if e.Models.Judge == nil && req.Managed == nil && !req.AllowConservativeOnLinkOutage {
		return ConsolidateResult{}, errors.New("layered consolidation requires a decision model")
	}
	if req.MaxBatches == 0 {
		req.MaxBatches = settings.MaxBatches
	}
	if req.MaxBatches < 1 || req.MaxBatches > 64 {
		return ConsolidateResult{}, errors.New("maxBatches must be 1–64")
	}
	targetSet, err := targetSourceSet(req.TargetSourceIDs)
	if err != nil {
		return ConsolidateResult{}, err
	}
	unlock, err := e.lockTimelines(ctx, req.Scope)
	if err != nil {
		return ConsolidateResult{}, err
	}
	defer unlock()
	loadStart := time.Now()
	state, token, err := e.Overlay.LoadTimelines(ctx, req.Scope)
	if req.Reset {
		state, err = store.EmptyTimelineState(), nil
	}
	if err != nil {
		return ConsolidateResult{}, err
	}
	state.Mode = settings.Mode
	if len(state.SourceProcessed) > 0 || store.SourceBatchReady(state.Pending) {
		if err := e.Store.ReconcileSourceMemory(ctx, req.Scope, &state); err != nil {
			return ConsolidateResult{}, err
		}
	}
	timings.LoadMS = float64(time.Since(loadStart).Microseconds()) / 1000
	readStart := time.Now()
	reading, tally := e.roleReading(), map[string]ReadUnits{}
	revision, read, unread, err := e.readNewRecords(ctx, req.Scope, &state, reading, settings.MaxBatches*settings.BatchCharacters, tally, targetSet)
	timings.ReadRecordsMS = float64(time.Since(readStart).Microseconds()) / 1000
	if err != nil {
		return ConsolidateResult{}, err
	}
	result := ConsolidateResult{Revision: revision, Visited: read, Timings: timings}
	if len(tally) > 0 {
		result.Reading = tally
	}
	before := store.MemorySize(state.Memory)
	eligiblePending := store.PendingForTargets(state.Pending, targetSet)
	flush := store.SourceBatchReady(eligiblePending) || !req.Hold && read == 0 && unread == 0 ||
		unread > 0 && nextBatch(eligiblePending, settings.BatchCharacters, false) == nil
	dirty := read > 0 || req.Reset || state.SourceDirty
	ctx = withFoldJob(ctx, &foldJob{
		deferLinks:                    req.DeferLinks,
		allowConservativeOnLinkOutage: req.AllowConservativeOnLinkOutage,
	})
	foldErr, err := e.foldLayered(ctx, model, req, &state, &token, flush, &dirty, &result, targetSet)
	if err != nil {
		return result, err
	}
	if errors.Is(foldErr, llm.ErrStepAborted) {
		return result, foldErr
	}
	if dirty {
		saveCtx := ctx
		if foldErr != nil {
			saveCtx = context.WithoutCancel(ctx)
		}
		saveStart := time.Now()
		if _, err = e.Overlay.SaveTimelines(saveCtx, req.Scope, token, state); err != nil {
			return result, err
		}
		timings.SaveMS += float64(time.Since(saveStart).Microseconds()) / 1000
	}
	timings.TotalMS = float64(time.Since(totalStart).Microseconds()) / 1000
	result.Added = store.MemorySize(state.Memory) - before
	result.Remaining = len(store.PendingForTargets(state.Pending, targetSet)) + unread
	return result, foldErr
}

func countedError(ctx context.Context, err error) bool {
	return llm.CountedError(ctx, err)
}

func (e *Engine) countError(ctx context.Context, state *store.TimelineState, err error) {
	if foldJobOf(ctx).counts(ctx, err) {
		e.countFailure(&state.ModelErrors, &state.FirstModelError)
	}
}

func (e *Engine) countFailure(n *int, first *int64) {
	if *n == 0 {
		*first = e.now().UnixMilli()
	}
	(*n)++
}

func (e *Engine) dropDue(state store.TimelineState) bool {
	return e.ruleDue(state.ModelErrors, state.FirstModelError)
}

func (e *Engine) linkDue(state store.TimelineState) bool {
	return e.ruleDue(state.LinkErrors, state.FirstLinkError)
}

func (e *Engine) ruleDue(n int, first int64) bool {
	return n >= dropErrors && e.now().Sub(time.UnixMilli(first)) >= dropAfter
}

type halfFailure struct {
	records int
	err     error
}

func (e *Engine) foldDropping(ctx context.Context, model llm.Completer, spec foldSpec, state *store.TimelineState, batch []store.PendingRecord, result *ConsolidateResult) error {
	cause := fmt.Sprintf("%d failed jobs over %s", state.ModelErrors, e.now().Sub(time.UnixMilli(state.FirstModelError)).Round(time.Second))
	parts := [][]store.PendingRecord{batch}
	if len(batch) > 1 {
		half := (len(batch) + 1) / 2
		parts = [][]store.PendingRecord{batch[:half], batch[half:]}
	}
	job := foldJobOf(ctx)
	var failures []halfFailure
	for _, part := range parts {
		memory, batches, failed, drops := cloneMemory(state.Memory), state.Batches, state.Failed, len(result.Drops)
		err := e.foldTimelines(ctx, model, spec, state, part, false, result)
		if err == nil {
			continue
		}
		state.Memory, state.Batches, state.Failed = memory, batches, failed
		result.keepDrops(drops)
		if !job.mayCount(ctx, err) {
			return err
		}
		failures = append(failures, halfFailure{len(part), err})
	}
	for _, f := range failures {
		if !job.counts(ctx, f.err) {
			return f.err
		}
	}
	for _, f := range failures {
		state.Failed++
		result.drop(f.records, fmt.Sprintf("model error after %s: %v", cause, f.err))
	}
	return nil
}

func (e *Engine) lockTimelines(ctx context.Context, scope store.Scope) (func(), error) {
	value, _ := e.timelineLocks.LoadOrStore(store.ScopeKey(scope), make(chan struct{}, 1))
	lock := value.(chan struct{})
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (e *Engine) readNewRecords(ctx context.Context, scope store.Scope, state *store.TimelineState, reading RoleReading, bound int, tally map[string]ReadUnits, targetSet map[string]bool) (string, int, int, error) {
	revision, heads, err := e.Store.Heads(ctx, "", scope)
	if err != nil {
		return "", 0, 0, err
	}
	fresh, err := e.Store.SourceWorkForTargets(ctx, revision, heads, state, targetSet)
	if err != nil {
		return "", 0, 0, err
	}
	slices.SortFunc(fresh, func(x, y store.Head) int { return cmp.Compare(x.Version, y.Version) })
	size := 0
	targetPendingCount := 0
	for _, record := range store.PendingForTargets(state.Pending, targetSet) {
		size += safety.JSLen(record.Header) + safety.JSLen(record.Text)
		targetPendingCount++
	}
	read := 0
	for start := 0; start < len(fresh); start += 500 {
		part := fresh[start:min(start+500, len(fresh))]
		ids := make([]string, len(part))
		for i, head := range part {
			ids[i] = head.ID
		}
		snapshot, err := e.Store.Get(ctx, store.GetRequest{Revision: revision, IDs: ids})
		if err != nil {
			return "", 0, 0, err
		}
		values := map[string]store.RecordValue{}
		for _, raw := range snapshot.Records {
			var value store.RecordValue
			if json.Unmarshal([]byte(raw), &value) == nil {
				values[value.ID] = value
			}
		}
		// A new, older source record only contributes its own extraction. Version
		// changes and deletions are handled separately by ReconcileSourceMemory.
		for _, head := range part {
			if value, ok := values[head.ID]; ok {
				syn, _ := value.Data["syntheticOrigin"].(string)
				if syn != "" {
					if head.SourceID != "" {
						state.CompleteSourceBatch([]store.PendingRecord{{ID: head.ID, Version: head.Version, SourceID: head.SourceID, Checkpoint: state.SourceCheckpoints[head.SourceID]}}, false)
					}
				} else if header, body, ok := readable(e.messageReading(reading, value), value.Title, value.Content, value.Data, tally); ok {
					units := safety.JSLen(header) + safety.JSLen(body)
					if targetPendingCount > 0 && size+units > bound {
						interleaveSortPendingRecords(state.Pending)
						return revision, read, max(0, len(fresh)-read), nil
					}
					eventAt := extractRecordEventAt(value)
					explicitEventAt := hasExplicitRecordEventAt(value)
					pending := store.PendingRecord{Span: messageSpan(value, body), ID: head.ID, Header: header, Text: body, EventAt: eventAt, ExplicitEventAt: explicitEventAt}
					if head.SourceID != "" {
						pending.Version, pending.SourceID = head.Version, head.SourceID
						pending.Checkpoint = state.SourceCheckpoints[head.SourceID]
					}
					state.Pending = append(state.Pending, pending)
					size += units
					targetPendingCount++
				} else if head.SourceID != "" {
					state.CompleteSourceBatch([]store.PendingRecord{{ID: head.ID, Version: head.Version, SourceID: head.SourceID, Checkpoint: state.SourceCheckpoints[head.SourceID]}}, false)
					if value.Data["position"] != nil {
						prog := state.SourceProcessed[head.ID]
						prog.ReadStatus = "skipped"
						state.SourceProcessed[head.ID] = prog
					}
				}
			}
			// Never advance the unscoped Watermark while filtering to target sources,
			// or interleaved legacy records (SourceID=="") below head.Version would be skipped.
			if len(targetSet) == 0 {
				state.Watermark = max(state.Watermark, head.Version)
			}
			read++
		}
	}
	interleaveSortPendingRecords(state.Pending)
	return revision, read, 0, nil
}

func hasExplicitRecordEventAt(value store.RecordValue) bool {
	if ev, ok := value.Data["eventAt"].(string); ok && strings.TrimSpace(ev) != "" {
		return true
	}
	return false
}

func extractRecordEventAt(value store.RecordValue) string {
	if ev, ok := value.Data["eventAt"].(string); ok && strings.TrimSpace(ev) != "" {
		return strings.TrimSpace(ev)
	}
	if src, ok := value.Data["source"].(map[string]any); ok {
		if locator, _ := src["locator"].(string); strings.HasPrefix(locator, "session://") {
			return ""
		}
	}
	if ev, ok := value.Data["createdAt"].(string); ok && strings.TrimSpace(ev) != "" {
		return strings.TrimSpace(ev)
	}
	if strings.TrimSpace(value.CreatedAt) != "" {
		return strings.TrimSpace(value.CreatedAt)
	}
	return ""
}

func interleaveSortPendingRecords(pending []store.PendingRecord) {
	if len(pending) <= 1 {
		return
	}
	hasAnyEventAt := false
	for _, p := range pending {
		if strings.TrimSpace(p.EventAt) != "" {
			hasAnyEventAt = true
			break
		}
	}
	if !hasAnyEventAt {
		groupTurns(pending)
		return
	}
	slices.SortStableFunc(pending, func(a, b store.PendingRecord) int {
		ea := strings.TrimSpace(a.EventAt)
		eb := strings.TrimSpace(b.EventAt)
		if ea != eb {
			if ea == "" {
				return -1
			}
			if eb == "" {
				return 1
			}
			if c := store.CompareEventAt(ea, eb); c != 0 {
				return c
			}
		}
		return cmp.Compare(a.Version, b.Version)
	})
	groupTurns(pending)
}

type foldSpec struct {
	system   string
	prompt   func(m store.TimelineMemory, batch []store.PendingRecord) string
	entities bool
	untitled string
}

func (e *Engine) foldTimelines(ctx context.Context, model llm.Completer, spec foldSpec, state *store.TimelineState, batch []store.PendingRecord, split bool, result *ConsolidateResult) error {
	for attempt := 0; attempt < 2; attempt++ {
		reply, err := e.completeFold(ctx, model, spec.system, spec.prompt(state.Memory, batch), state, result)
		if errors.Is(err, llm.ErrRequestTooLarge) {
			if len(batch) == 1 {
				state.Failed++
				result.drop(1, "the fold request is too large to send")
				return nil
			}
			half := (len(batch) + 1) / 2
			if err := e.foldTimelines(ctx, model, spec, state, batch[:half], split, result); err != nil {
				return err
			}
			return e.foldTimelines(ctx, model, spec, state, batch[half:], split, result)
		}
		if err != nil {
			return err
		}
		if applyReplyWith(&state.Memory, batch, reply, spec.entities, spec.untitled) == nil {
			state.Batches++
			return nil
		}
	}
	if split && len(batch) > 1 {
		half := (len(batch) + 1) / 2
		if err := e.foldTimelines(ctx, model, spec, state, batch[:half], false, result); err != nil {
			return err
		}
		return e.foldTimelines(ctx, model, spec, state, batch[half:], false, result)
	}
	state.Failed++
	result.drop(len(batch), "the model's reply did not parse twice")
	return nil
}

func (e *Engine) completeFold(ctx context.Context, model llm.Completer, system, prompt string, state *store.TimelineState, result *ConsolidateResult) (string, error) {
	start := time.Now()
	var reply string
	var usage safety.Usage
	var err error
	if limited, ok := model.(llm.CompleterWithMax); ok {
		reply, usage, err = limited.CompleteWith(ctx, system, prompt, timelineMaxTokens)
	} else {
		reply, usage, err = model.Complete(ctx, system, prompt)
	}
	result.ModelMS += float64(time.Since(start).Microseconds()) / 1000
	result.Usage.Add(usage)
	state.Usage.Add(usage)
	if err != nil {
		return "", err
	}
	state.Calls++
	foldJobOf(ctx).answer()
	return reply, nil
}

func cloneMemory(m store.TimelineMemory) store.TimelineMemory {
	out := store.TimelineMemory{ThreadSequence: m.ThreadSequence, Threads: slices.Clone(m.Threads), Events: slices.Clone(m.Events), Facts: make(map[string][]store.FactValue, len(m.Facts)),
		FactOrder: slices.Clone(m.FactOrder), Directives: slices.Clone(m.Directives)}
	for key, values := range m.Facts {
		out.Facts[key] = slices.Clone(values)
	}
	return out
}
