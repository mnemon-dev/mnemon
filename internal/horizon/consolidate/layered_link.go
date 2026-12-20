package consolidate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

var ErrLinkDeferred = fmt.Errorf("%w: linking deferred", llm.ErrModelUnavailable)

type linkItem struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type linkState struct {
	New        []linkItem `json:"new"`
	Candidates []linkItem `json:"candidates"`
}

type linkCounts struct {
	ThreadsLinked, ThreadsNew, KeysLinked, KeysNew, Conflicts int
	Fallback, Lexical                                         bool
}

type BackfillLinksResult struct {
	Verified       int          `json:"verified"`
	Remaining      int          `json:"remaining"`
	ThreadsMerged  int          `json:"threadsMerged"`
	KeysMerged     int          `json:"keysMerged"`
	ConflictsFound int          `json:"conflictsFound"`
	LinkCalls      int          `json:"linkCalls"`
	Usage          safety.Usage `json:"usage"`
}

func (r *ConsolidateResult) addLinks(c linkCounts) {
	r.ThreadsLinked += c.ThreadsLinked
	r.ThreadsNew += c.ThreadsNew
	r.KeysLinked += c.KeysLinked
	r.KeysNew += c.KeysNew
	r.Conflicts += c.Conflicts
	if c.Fallback {
		r.LinkFallbacks++
	}
	if c.Lexical {
		r.LinkLexical++
	}
}

const (
	linkThread = iota
	linkKey
	linkExact
)

type linkPair struct {
	kind              int
	item, candidate   int
	same, contradicts float64
}

type linker struct {
	engine            *Engine
	k                 int
	texts             *llm.PromptSet
	vectors           map[string][]float32
	cachedVectorsOnly bool
	embedCalls        int
}

func (e *Engine) newLinker() *linker {
	return &linker{engine: e, k: e.Config.LinkCandidates, texts: e.prompts(), vectors: map[string][]float32{}}
}

// Only the judge needs the opening and the latest evidence together.
// Keep the text used for candidate retrieval and embedding caches unchanged.
func (l *linker) linkContext(t store.Thread, m store.TimelineMemory, events []int, fallback string) string {
	if t.Title == "" || len(events) == 0 || !l.texts.DefaultTopicText() {
		return safety.AuthorExcerpt(fallback, safety.SimpleListing)
	}
	first, last := events[0], events[len(events)-1]
	if t.OriginRecord != "" {
		for _, i := range events {
			if slices.Contains(m.Events[i].Records, t.OriginRecord) {
				first = i
				break
			}
		}
	}
	// Keep the thread identity and both pieces of evidence visible inside
	// the existing 600-unit envelope, even when one of them is very long.
	line := func(i int) string { ev := m.Events[i]; return safety.AuthorExcerpt(ev.Date+" "+ev.Text, 172) }
	text := "Thread: " + safety.AuthorExcerpt(t.Title, 100) + "\nOpening: " + line(first)
	if last != first {
		text += "\nLatest: " + line(last)
	}
	return safety.AuthorExcerpt(text, safety.SimpleListing)
}

func latestText(key string, values []store.FactValue) string {
	if i := store.CurrentFactIndex(values); i >= 0 {
		return key + ": " + values[i].Value
	}
	return key
}

func normalizeKeyAttrStem(key string) string {
	low := strings.ToLower(strings.TrimSpace(key))
	for _, sep := range []string{" · ", " - ", " — ", ": ", "："} {
		if idx := strings.LastIndex(low, sep); idx >= 0 {
			low = strings.TrimSpace(low[idx+len(sep):])
			break
		}
	}
	return low
}

func conservativeOverlapScore(a, b string) float64 {
	ta := LexicalTokens(a)
	tb := LexicalTokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	setB := make(map[string]bool, len(tb))
	for _, tok := range tb {
		setB[tok] = true
	}
	inter := 0
	for _, tok := range ta {
		if setB[tok] {
			inter++
		}
	}
	denom := min(len(ta), len(tb))
	if denom == 0 {
		return 0
	}
	return float64(inter) / float64(denom)
}

func applyConservativeFallbackPairs(
	pairs []*linkPair,
	newThreads []string,
	batchTitles map[string]string,
	oldThreads []string,
	oldTitles map[string]string,
	batch store.TimelineMemory,
	m store.TimelineMemory,
) {
	for _, p := range pairs {
		p.same, p.contradicts = 0, 0
		switch p.kind {
		case linkExact:
			keyIdx := p.item - len(newThreads)
			if keyIdx >= 0 && keyIdx < len(batch.FactOrder) {
				key := batch.FactOrder[keyIdx]
				oldVals := m.Facts[key]
				newVals := batch.Facts[key]
				oldIdx, newIdx := store.CurrentFactIndex(oldVals), store.CurrentFactIndex(newVals)
				if oldIdx >= 0 && newIdx >= 0 &&
					strings.TrimSpace(oldVals[oldIdx].Value) != strings.TrimSpace(newVals[newIdx].Value) {
					p.contradicts = 1.0
				}
			}
		case linkThread:
			if p.item < len(newThreads) && p.candidate < len(oldThreads) {
				nt := strings.ToLower(strings.TrimSpace(batchTitles[newThreads[p.item]]))
				ot := strings.ToLower(strings.TrimSpace(oldTitles[oldThreads[p.candidate]]))
				if nt != "" && ot != "" && (nt == ot || strings.Contains(nt, ot) || strings.Contains(ot, nt) || conservativeOverlapScore(nt, ot) >= 0.65) {
					p.same = 0.75
				}
			}
		case linkKey:
			keyIdx := p.item - len(newThreads)
			candIdx := p.candidate - len(oldThreads)
			if keyIdx >= 0 && keyIdx < len(batch.FactOrder) && candIdx >= 0 && candIdx < len(m.FactOrder) {
				nk := batch.FactOrder[keyIdx]
				ok := m.FactOrder[candIdx]
				nStem := normalizeKeyAttrStem(nk)
				oStem := normalizeKeyAttrStem(ok)
				if nStem != "" && nStem == oStem && conservativeOverlapScore(nk, ok) >= 0.5 {
					p.same = 0.75
					oldVals := m.Facts[ok]
					newVals := batch.Facts[nk]
					oldIdx, newIdx := store.CurrentFactIndex(oldVals), store.CurrentFactIndex(newVals)
					if oldIdx >= 0 && newIdx >= 0 &&
						strings.TrimSpace(oldVals[oldIdx].Value) != strings.TrimSpace(newVals[newIdx].Value) {
						p.contradicts = 1.0
					}
				}
			}
		}
	}
}

func (l *linker) link(ctx context.Context, state *store.TimelineState, batch store.TimelineMemory, result *ConsolidateResult) (store.TimelineMemory, linkCounts, error) {
	return l.linkParts(ctx, state, batch, result, nil)
}

func (l *linker) linkParts(ctx context.Context, state *store.TimelineState, batch store.TimelineMemory, result *ConsolidateResult, parts map[string]int) (store.TimelineMemory, linkCounts, error) {
	m := state.Memory
	newThreads, newEvents := store.EventThreads(batch)
	oldThreads, oldEvents := store.EventThreads(m)
	titles := map[string]string{}
	freshMeta, oldMeta := map[string]store.Thread{}, map[string]store.Thread{}
	for _, t := range batch.Threads {
		freshMeta[t.ID] = t
		titles[t.ID] = t.Title
	}
	oldTitles := map[string]string{}
	for _, t := range m.Threads {
		oldTitles[t.ID] = t.Title
		oldMeta[t.ID] = t
	}
	news, cands := []linkItem{}, []linkItem{}
	threadQueries, threadDocs, keyQueries, keyDocs := []string{}, []string{}, []string{}, []string{}
	for _, id := range newThreads {
		text := ThreadText(l.texts, titles[id], batch, newEvents[id])
		news = append(news, linkItem{ID: fmt.Sprintf("n%d", len(news)+1), Text: l.linkContext(freshMeta[id], batch, newEvents[id], text)})
		threadQueries = append(threadQueries, text)
	}
	for _, key := range batch.FactOrder {
		text := latestText(key, batch.Facts[key])
		news = append(news, linkItem{ID: fmt.Sprintf("n%d", len(news)+1), Text: safety.AuthorExcerpt(text, safety.SimpleListing)})
	}
	for _, id := range oldThreads {
		text := ThreadText(l.texts, oldTitles[id], m, oldEvents[id])
		cands = append(cands, linkItem{ID: id, Text: l.linkContext(oldMeta[id], m, oldEvents[id], text)})
		threadDocs = append(threadDocs, text)
	}
	stored := map[string]int{}
	for i, key := range m.FactOrder {
		text := latestText(key, m.Facts[key])
		stored[key] = i
		cands = append(cands, linkItem{ID: fmt.Sprintf("K%d", i+1), Text: safety.AuthorExcerpt(text, safety.SimpleListing)})
		keyDocs = append(keyDocs, text)
	}
	query := map[int]int{}
	for j, key := range batch.FactOrder {
		if _, ok := stored[key]; !ok {
			query[j] = len(keyQueries)
			keyQueries = append(keyQueries, latestText(key, batch.Facts[key]))
		}
	}
	threadRanks, threadsLexical, err := l.rank(ctx, threadQueries, threadDocs)
	if err != nil {
		return store.TimelineMemory{}, linkCounts{}, err
	}
	keyRanks, keysLexical, err := l.rank(ctx, keyQueries, keyDocs)
	if err != nil {
		return store.TimelineMemory{}, linkCounts{}, err
	}
	counts := linkCounts{Lexical: threadsLexical || keysLexical}
	pairs := []*linkPair{}
	threadPairs, keyPairs := make([][]*linkPair, len(newThreads)), make([][]*linkPair, len(batch.FactOrder))
	for i, ranked := range threadRanks {
		for _, c := range ranked {
			threadPairs[i] = append(threadPairs[i], &linkPair{kind: linkThread, item: i, candidate: c})
		}
		pairs = append(pairs, threadPairs[i]...)
	}
	for j, key := range batch.FactOrder {
		item := len(newThreads) + j
		if at, ok := stored[key]; ok {
			keyPairs[j] = []*linkPair{{kind: linkExact, item: item, candidate: len(oldThreads) + at}}
		} else {
			for _, c := range keyRanks[query[j]] {
				keyPairs[j] = append(keyPairs[j], &linkPair{kind: linkKey, item: item, candidate: len(oldThreads) + c})
			}
		}
		pairs = append(pairs, keyPairs[j]...)
	}
	// Only independently extracted fragments of a single turn need local linking.
	localStart := len(cands)
	localPairs := make([][]*linkPair, len(newThreads))
	if parts != nil && l.engine.Models.Judge != nil {
		for i, id := range newThreads {
			for _, c := range BM25Top(threadQueries[:i], threadQueries[i], min(l.k, 3)) {
				if parts[id] == parts[newThreads[c]] {
					continue
				}
				p := &linkPair{kind: linkThread, item: i, candidate: localStart + c}
				localPairs[i] = append(localPairs[i], p)
				pairs = append(pairs, p)
			}
			cands = append(cands, news[i])
		}
	}
	if len(pairs) > 0 {
		if l.engine.Models.Judge == nil {
			counts.Fallback = true
			applyConservativeFallbackPairs(pairs, newThreads, titles, oldThreads, oldTitles, batch, m)
		} else if err := l.judge(ctx, news, cands, pairs, state, result); err != nil {
			if ctx.Err() != nil || errors.Is(err, llm.ErrStepAborted) || keepsPending(ctx, err, l.engine.linkDue(*state)) {
				return store.TimelineMemory{}, linkCounts{}, err
			}
			counts.Fallback = true
			applyConservativeFallbackPairs(pairs, newThreads, titles, oldThreads, oldTitles, batch, m)
		}
	}

	out := cloneMemory(m)
	threadOf := map[string]string{}
	founders := map[int]store.Thread{}
	for i, id := range newThreads {
		fresh := freshMeta[id]
		if opening := batch.Events[newEvents[id][0]]; len(opening.Records) > 0 {
			fresh.OriginRecord = opening.Records[0]
		}
		var continuation store.Thread
		var bestSame float64
		var sameTie bool
		for _, p := range threadPairs[i] {
			if p.same < 0.5 {
				continue
			}
			old := oldMeta[oldThreads[p.candidate]]
			if p.same > bestSame {
				continuation, bestSame, sameTie = old, p.same, false
			} else if p.same == bestSame && continuation.ID != old.ID {
				sameTie = true
			}
		}
		if continuation.ID != "" && !sameTie {
			if continuation.OriginRecord == "" {
				ev := m.Events[oldEvents[continuation.ID][0]]
				if len(ev.Records) > 0 {
					continuation.OriginRecord = ev.Records[0]
					for j := range out.Threads {
						if out.Threads[j].ID == continuation.ID {
							out.Threads[j].OriginRecord = continuation.OriginRecord
							break
						}
					}
				}
			}
			threadOf[id] = continuation.ID
			counts.ThreadsLinked++
			continue
		}
		// Cross-fragment continuation is local to this turn. A fresh candidate
		// cannot follow a chain of local aliases.
		if parts != nil && !counts.Fallback && bestSame == 0 {
			var prior store.Thread
			score := 0.0
			for _, p := range localPairs[i] {
				founder := founders[p.candidate-localStart]
				if p.kind != linkThread || p.same < 0.5 || founder.ID == "" {
					continue
				}
				if p.same > score {
					prior, score = founder, p.same
				} else if p.same == score {
					prior = store.Thread{}
				}
			}
			if prior.ID != "" {
				threadOf[id] = prior.ID

				counts.ThreadsLinked++
				continue
			}
		}
		fresh.ID = out.AllocateThreadID()
		founders[i] = fresh
		out.Threads = append(out.Threads, fresh)
		threadOf[id] = fresh.ID
		counts.ThreadsNew++
	}
	for _, ev := range batch.Events {
		ev.Thread = threadOf[ev.Thread]
		out.Events = append(out.Events, ev)
	}
	records := make(map[string]store.PendingRecord, len(state.Pending))
	for _, row := range state.Pending {
		records[row.ID] = row
	}
	support := turnSupport(batch.Events, records, threadOf)
	for j, key := range batch.FactOrder {
		values := slices.Clone(batch.Facts[key])
		for k := range values {
			if t := support(values[k].Records); t != "" {
				values[k].Thread = t
			}
		}
		target, contradicts := "", 0.0
		if ps := keyPairs[j]; len(ps) > 0 && ps[0].kind == linkExact {
			target, contradicts = key, ps[0].contradicts
		} else {
			answers := []float64{}
			for _, p := range ps {
				answers = append(answers, p.same)
			}
			if b := bestLink(answers); b >= 0 {
				target, contradicts = m.FactOrder[ps[b].candidate-len(oldThreads)], ps[b].contradicts
			}
		}
		if target == "" {
			out.FactOrder = append(out.FactOrder, key)
			out.Facts[key] = store.NormalizeFactValueChain(values)
			counts.KeysNew++
			continue
		}
		counts.KeysLinked++
		if contradicts >= 0.5 {
			counts.Conflicts++
			for i := range values {
				values[i].Conflict = true
			}
		}
		out.Facts[target] = store.NormalizeFactValueChain(append(out.Facts[target], values...))
	}
	for _, d := range batch.Directives {
		if t := support(d.Records); t != "" {
			d.Thread = t
		}
		if !slices.ContainsFunc(out.Directives, func(old store.Directive) bool { return sameDirective(old, d) }) {
			out.Directives = append(out.Directives, d)
		}
	}
	return out, counts, nil
}

// BackfillDegradedLinks re-evaluates pending conservative-fallback batches in causal
// order once JEV (Models.Judge) recovers, merging unlinked duplicate threads and fact
// keys into their earlier canonical counterparts while preserving chronological history
// (e.g. 1500 -> 1000) without re-running extraction LLM calls.
func (e *Engine) BackfillDegradedLinks(ctx context.Context, scope store.Scope) (BackfillLinksResult, error) {
	var out BackfillLinksResult
	if e == nil || e.Store == nil || e.Overlay == nil || e.Models.Judge == nil {
		return out, nil
	}
	if e.Store.ReadOnly() || e.Overlay.ReadOnly() {
		return out, nil
	}
	pending, err := e.Store.ListPendingLinkBackfills(ctx, scope)
	if err != nil || len(pending) == 0 {
		return out, err
	}

	unlock, err := e.lockTimelines(ctx, scope)
	if err != nil {
		return out, err
	}
	defer unlock()

	pending, err = e.Store.ListPendingLinkBackfills(ctx, scope)
	if err != nil || len(pending) == 0 {
		return out, err
	}
	state, token, err := e.Overlay.LoadTimelines(ctx, scope)
	if err != nil {
		return out, err
	}

	l := e.newLinker()
	dirty := false
	verifiedKeys := make([]string, 0, len(pending))
	var linkErr error
	for idx, rec := range pending {
		key := rec.ExtractionKey
		if key == "" {
			key = rec.BackfillID
		}
		var batchMem store.TimelineMemory
		if uErr := json.Unmarshal([]byte(rec.BatchMemoryJSON), &batchMem); uErr != nil {
			// Preserve corrupt payload with explicit repairable status; never silently verify.
			_ = e.Store.MarkLinkBackfillCorrupt(context.WithoutCancel(ctx), scope, key, "invalid_batch_memory_json: "+uErr.Error())
			continue
		}
		batchRecSet := collectMemoryRecordIDs(batchMem)
		changed, tMerged, kMerged, cFound, lRes, jErr := l.reconcileDegradedBatch(ctx, &state, batchMem, batchRecSet)
		out.LinkCalls += lRes.LinkCalls
		out.Usage.Add(lRes.Usage)
		if jErr != nil {
			linkErr = jErr
			out.Remaining = len(pending) - idx
			break
		}
		if changed {
			dirty = true
			out.ThreadsMerged += tMerged
			out.KeysMerged += kMerged
			out.ConflictsFound += cFound
		}
		verifiedKeys = append(verifiedKeys, key)
	}

	if dirty || len(verifiedKeys) > 0 {
		state.OrderByEvidence()
		if _, sErr := e.Overlay.SaveTimelinesAndVerifyBackfills(
			context.WithoutCancel(ctx),
			e.Store,
			scope,
			token,
			state,
			dirty,
			verifiedKeys,
		); sErr != nil {
			out.Verified = 0
			out.Remaining = e.Store.CountPendingLinkBackfills(ctx, scope)
			return out, sErr
		}
		out.Verified = len(verifiedKeys)
	}
	out.Remaining = e.Store.CountPendingLinkBackfills(ctx, scope)
	if linkErr != nil {
		return out, linkErr
	}
	return out, nil
}

func collectMemoryRecordIDs(m store.TimelineMemory) map[string]bool {
	set := map[string]bool{}
	for _, ev := range m.Events {
		for _, rid := range ev.Records {
			set[rid] = true
		}
	}
	for _, key := range m.FactOrder {
		for _, fv := range m.Facts[key] {
			for _, rid := range fv.Records {
				set[rid] = true
			}
		}
	}
	for _, d := range m.Directives {
		for _, rid := range d.Records {
			set[rid] = true
		}
	}
	return set
}

func intersectsSet(ids []string, set map[string]bool) bool {
	for _, id := range ids {
		if set[id] {
			return true
		}
	}
	return false
}

func (l *linker) reconcileDegradedBatch(
	ctx context.Context,
	state *store.TimelineState,
	batchMem store.TimelineMemory,
	batchRecSet map[string]bool,
) (changed bool, threadsMerged, keysMerged, conflictsFound int, res ConsolidateResult, err error) {
	m := state.Memory
	// Identify threads in m whose first event came from batchRecSet vs earlier candidate threads.
	allThreads, eventsByThread := store.EventThreads(m)
	threadByID := map[string]store.Thread{}
	for _, t := range m.Threads {
		threadByID[t.ID] = t
	}
	var candThreadIDs, batchThreadIDs []string
	for _, tid := range allThreads {
		evIdxs := eventsByThread[tid]
		if len(evIdxs) == 0 {
			continue
		}
		firstEv := m.Events[evIdxs[0]]
		if intersectsSet(firstEv.Records, batchRecSet) {
			batchThreadIDs = append(batchThreadIDs, tid)
		} else {
			candThreadIDs = append(candThreadIDs, tid)
		}
	}

	// Identify fact keys in m created by batchRecSet vs earlier candidate keys (or already-linked keys needing conflict check).
	var candKeys, batchKeys, exactCheckKeys []string
	for _, key := range m.FactOrder {
		vals := m.Facts[key]
		if len(vals) == 0 {
			continue
		}
		firstFromBatch := intersectsSet(vals[0].Records, batchRecSet)
		anyFromBatch := false
		for _, fv := range vals {
			if intersectsSet(fv.Records, batchRecSet) {
				anyFromBatch = true
				break
			}
		}
		if firstFromBatch {
			batchKeys = append(batchKeys, key)
		} else {
			candKeys = append(candKeys, key)
			if anyFromBatch && len(vals) >= 2 {
				exactCheckKeys = append(exactCheckKeys, key)
			}
		}
	}

	news, cands := []linkItem{}, []linkItem{}
	threadQueries, threadDocs, keyQueries, keyDocs := []string{}, []string{}, []string{}, []string{}

	for _, tid := range batchThreadIDs {
		txt := ThreadText(l.texts, threadByID[tid].Title, m, eventsByThread[tid])
		news = append(news, linkItem{ID: fmt.Sprintf("n%d", len(news)+1), Text: l.linkContext(threadByID[tid], m, eventsByThread[tid], txt)})
		threadQueries = append(threadQueries, txt)
	}
	for _, key := range batchKeys {
		txt := latestText(key, m.Facts[key])
		news = append(news, linkItem{ID: fmt.Sprintf("n%d", len(news)+1), Text: safety.AuthorExcerpt(txt, safety.SimpleListing)})
		keyQueries = append(keyQueries, txt)
	}
	// Exact-key contradiction check items (prior value vs batch value on same key)
	exactItemStart := len(news)
	exactCandIndices := make([]int, 0, len(exactCheckKeys))
	for _, key := range exactCheckKeys {
		vals := m.Facts[key]
		var batchVal store.FactValue
		var priorVals []store.FactValue
		for _, fv := range vals {
			if intersectsSet(fv.Records, batchRecSet) {
				batchVal = fv
			} else {
				priorVals = append(priorVals, fv)
			}
		}
		if len(priorVals) == 0 {
			priorVals = vals[:len(vals)-1]
			batchVal = vals[len(vals)-1]
		}
		news = append(news, linkItem{ID: fmt.Sprintf("n%d", len(news)+1), Text: safety.AuthorExcerpt(key+": "+batchVal.Value, safety.SimpleListing)})
		exactCandIdx := len(cands)
		cands = append(cands, linkItem{ID: fmt.Sprintf("E%d", exactCandIdx+1), Text: safety.AuthorExcerpt(latestText(key, priorVals), safety.SimpleListing)})
		exactCandIndices = append(exactCandIndices, exactCandIdx)
	}

	candThreadOffset := len(cands)
	for _, tid := range candThreadIDs {
		txt := ThreadText(l.texts, threadByID[tid].Title, m, eventsByThread[tid])
		cands = append(cands, linkItem{ID: tid, Text: l.linkContext(threadByID[tid], m, eventsByThread[tid], txt)})
		threadDocs = append(threadDocs, txt)
	}
	candKeyOffset := len(cands)
	for i, key := range candKeys {
		txt := latestText(key, m.Facts[key])
		cands = append(cands, linkItem{ID: fmt.Sprintf("K%d", i+1), Text: safety.AuthorExcerpt(txt, safety.SimpleListing)})
		keyDocs = append(keyDocs, txt)
	}

	threadRanks, _, err := l.rank(ctx, threadQueries, threadDocs)
	if err != nil {
		return false, 0, 0, 0, res, err
	}
	keyRanks, _, err := l.rank(ctx, keyQueries, keyDocs)
	if err != nil {
		return false, 0, 0, 0, res, err
	}

	var pairs []*linkPair
	tPairs := make([][]*linkPair, len(batchThreadIDs))
	for i, ranked := range threadRanks {
		for _, c := range ranked {
			p := &linkPair{kind: linkThread, item: i, candidate: candThreadOffset + c}
			tPairs[i] = append(tPairs[i], p)
			pairs = append(pairs, p)
		}
	}
	kPairs := make([][]*linkPair, len(batchKeys))
	for j, ranked := range keyRanks {
		item := len(batchThreadIDs) + j
		for _, c := range ranked {
			p := &linkPair{kind: linkKey, item: item, candidate: candKeyOffset + c}
			kPairs[j] = append(kPairs[j], p)
			pairs = append(pairs, p)
		}
	}
	ePairs := make([]*linkPair, len(exactCheckKeys))
	for j := range exactCheckKeys {
		p := &linkPair{kind: linkExact, item: exactItemStart + j, candidate: exactCandIndices[j]}
		ePairs[j] = p
		pairs = append(pairs, p)
	}

	if len(pairs) == 0 {
		return false, 0, 0, 0, res, nil
	}
	if err := l.judge(ctx, news, cands, pairs, state, &res); err != nil {
		return false, 0, 0, 0, res, err
	}

	next := cloneMemory(m)
	mergeThreadInto := map[string]string{}
	for i, btid := range batchThreadIDs {
		answers := make([]float64, len(tPairs[i]))
		for k, p := range tPairs[i] {
			answers[k] = p.same
		}
		if b := bestLink(answers); b >= 0 {
			targetTID := candThreadIDs[tPairs[i][b].candidate-candThreadOffset]
			mergeThreadInto[btid] = targetTID
			threadsMerged++
			changed = true
		}
	}
	if len(mergeThreadInto) > 0 {
		for i := range next.Events {
			if target, ok := mergeThreadInto[next.Events[i].Thread]; ok {
				next.Events[i].Thread = target
			}
		}
		keptThreads := make([]store.Thread, 0, len(next.Threads))
		for _, t := range next.Threads {
			if _, merged := mergeThreadInto[t.ID]; !merged {
				keptThreads = append(keptThreads, t)
			}
		}
		next.ReserveThreadIDs()
		next.Threads = keptThreads
	}

	removedKeys := map[string]bool{}
	for j, bkey := range batchKeys {
		answers := make([]float64, len(kPairs[j]))
		for k, p := range kPairs[j] {
			answers[k] = p.same
		}
		if b := bestLink(answers); b >= 0 {
			chosen := kPairs[j][b]
			targetKey := candKeys[chosen.candidate-candKeyOffset]
			vals := slices.Clone(next.Facts[bkey])
			if chosen.contradicts >= 0.5 {
				conflictsFound++
				for idx := range vals {
					vals[idx].Conflict = true
				}
			}
			combined := append(slices.Clone(next.Facts[targetKey]), vals...)
			slices.SortStableFunc(combined, func(a, b store.FactValue) int {
				return compareDates(a.Date, b.Date)
			})
			next.Facts[targetKey] = combined
			delete(next.Facts, bkey)
			removedKeys[bkey] = true
			keysMerged++
			changed = true
		}
	}
	if len(removedKeys) > 0 {
		keptOrder := make([]string, 0, len(next.FactOrder))
		for _, k := range next.FactOrder {
			if !removedKeys[k] {
				keptOrder = append(keptOrder, k)
			}
		}
		next.FactOrder = keptOrder
	}

	for j, ekey := range exactCheckKeys {
		if ePairs[j].contradicts >= 0.5 {
			vals := slices.Clone(next.Facts[ekey])
			for idx := range vals {
				if idx > 0 && intersectsSet(vals[idx].Records, batchRecSet) && !vals[idx].Conflict {
					vals[idx].Conflict = true
					conflictsFound++
					changed = true
				}
			}
			next.Facts[ekey] = vals
		}
	}

	if changed {
		state.Memory = sortAndDedupMemory(next)
	}
	_ = batchMem
	return changed, threadsMerged, keysMerged, conflictsFound, res, nil
}

func keepsPending(ctx context.Context, err error, due bool) bool {
	return foldJobOf(ctx).defersLinks() && (outageError(err) || !due)
}

func bestLink(answers []float64) int {
	best := -1
	for i, p := range answers {
		if p >= 0.5 && (best < 0 || p > answers[best]) {
			best = i
		}
	}
	return best
}

func (l *linker) rank(ctx context.Context, queries, docs []string) (ranks [][]int, lexical bool, err error) {
	out := make([][]int, len(queries))
	if len(queries) == 0 || len(docs) == 0 {
		return out, false, nil
	}
	queryVectors, ok := l.embed(ctx, queries, false)
	var docVectors [][]float32
	if ok {
		docVectors, ok = l.embed(ctx, docs, true)
	}
	if ok && len(queryVectors[0]) == len(docVectors[0]) {
		for i, query := range queryVectors {
			order, score := []int{}, make([]float64, len(docVectors))
			for j, doc := range docVectors {
				if score[j] = store.VectorDot(query, doc); score[j] > 0 {
					order = append(order, j)
				}
			}
			slices.SortStableFunc(order, func(a, b int) int { return safety.ProbabilityOrder(score[a], score[b]) })
			out[i] = order[:min(l.k, len(order))]
		}
		return out, false, nil
	}
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	index := NewBM25(docs)
	for i, query := range queries {
		out[i] = index.Top(query, l.k)
	}
	return out, l.engine.Embedding != nil, nil
}

func (l *linker) embed(ctx context.Context, texts []string, persist bool) ([][]float32, bool) {
	if l.engine.Embedding == nil {
		return nil, false
	}
	missing, seen := []string{}, map[string]bool{}
	for _, text := range texts {
		if l.vectors[text] == nil && !seen[text] {
			missing, seen[text] = append(missing, text), true
		}
	}
	if len(missing) > 0 {
		var (
			vectors [][]float32
			err     error
		)
		if l.cachedVectorsOnly {
			vectors, err = l.engine.Store.CachedDocumentVectors(ctx, missing, *l.engine.Embedding)
		} else {
			vectors, err = l.engine.Store.DocumentVectors(ctx, missing, *l.engine.Embedding, persist)
			if err == nil {
				l.embedCalls++
			}
		}
		if err != nil || len(vectors) != len(missing) {
			return nil, false
		}
		for i, text := range missing {
			l.vectors[text] = vectors[i]
		}
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		if out[i] = l.vectors[text]; len(out[i]) == 0 || len(out[i]) != len(out[0]) {
			return nil, false
		}
	}
	return out, true
}

type linkRequest struct {
	state     linkState
	questions map[string]llm.Question
	pairs     []*linkPair
	size      int
	news      map[int]bool
	cands     map[int]bool
	threads   map[int]string
}

// Give stored threads packet-local, non-numeric names. Reusing a number
// from a fact (e.g. T4 and n4) can make JEV read the wrong evidence. The
// original candidate index stays on the pair for routing the answer.
func threadAlias(i int) string {
	s := ""
	for ; i > 0; i = (i - 1) / 26 {
		s = string(rune('A'+(i-1)%26)) + s
	}
	return "T" + s
}

func (call *linkRequest) candidate(p *linkPair, c linkItem) linkItem {
	if p.kind == linkThread {
		if n, ok := call.threads[p.candidate]; ok {
			c.ID = n
		} else {
			c.ID = threadAlias(len(call.threads) + 1)
		}
	}
	return c
}

func pairQuestions(texts *llm.PromptSet, p *linkPair, n, c string, j int) map[string]llm.Question {
	question := func(id, yes, no string) llm.Question {
		return llm.Question{Type: "noul", Instructions: texts.Text(id, "new", n, "candidate", c), Criteria: map[string]string{"true": texts.Text(yes), "false": texts.Text(no)}}
	}
	contradicts := question("judge.contradicts.question", "judge.contradicts.yes", "judge.contradicts.no")
	switch p.kind {
	case linkThread:
		return map[string]llm.Question{fmt.Sprintf("t%d", j): question("judge.continues.question", "judge.continues.yes", "judge.continues.no")}
	case linkKey:
		return map[string]llm.Question{fmt.Sprintf("i%d", j): question("judge.samekey.question", "judge.samekey.yes", "judge.samekey.no"), fmt.Sprintf("x%d", j): contradicts}
	}
	return map[string]llm.Question{fmt.Sprintf("x%d", j): contradicts}
}

func jsonUnits(v any) int {
	text, _ := safety.StringifyJSON(v)
	return safety.JSLen(text)
}

func packLinks(texts *llm.PromptSet, news, cands []linkItem, pairs []*linkPair, limit int) []*linkRequest {
	empty, _ := llm.JEVRequest(linkState{New: []linkItem{}, Candidates: []linkItem{}}, map[string]llm.Question{})
	base := safety.JSLen(empty)
	cost := func(call *linkRequest, p *linkPair) (int, map[string]llm.Question) {
		cand := call.candidate(p, cands[p.candidate])
		questions, units := pairQuestions(texts, p, news[p.item].ID, cand.ID, len(call.pairs)), 0
		if !call.news[p.item] {
			units += jsonUnits(news[p.item]) + 1
		}
		if !call.cands[p.candidate] {
			units += jsonUnits(cand) + 1
		}
		for key, q := range questions {
			units += jsonUnits(key) + 1 + jsonUnits(q) + 1
		}
		return units, questions
	}
	calls := []*linkRequest{}
	for _, p := range pairs {
		var call *linkRequest
		var units int
		var questions map[string]llm.Question
		if len(calls) > 0 {
			call = calls[len(calls)-1]
			if units, questions = cost(call, p); len(call.questions)+len(questions) > limit || call.size+units > llm.MaxJEVRequest {
				call = nil
			}
		}
		if call == nil {
			call = &linkRequest{state: linkState{New: []linkItem{}, Candidates: []linkItem{}}, questions: map[string]llm.Question{}, size: base, news: map[int]bool{}, cands: map[int]bool{}, threads: map[int]string{}}
			calls = append(calls, call)
			units, questions = cost(call, p)
		}
		if !call.news[p.item] {
			call.news[p.item] = true
			call.state.New = append(call.state.New, news[p.item])
		}
		if !call.cands[p.candidate] {
			call.cands[p.candidate] = true
			cand := call.candidate(p, cands[p.candidate])
			if p.kind == linkThread {
				call.threads[p.candidate] = cand.ID
			}
			call.state.Candidates = append(call.state.Candidates, cand)
		}
		for key, q := range questions {
			call.questions[key] = q
		}
		call.pairs = append(call.pairs, p)
		call.size += units
	}
	return calls
}

func (l *linker) judge(ctx context.Context, news, cands []linkItem, pairs []*linkPair, state *store.TimelineState, result *ConsolidateResult) error {
	for _, call := range packLinks(l.texts, news, cands, pairs, l.questionLimit()) {
		answers, err := l.decide(ctx, call.state, call.questions, state, result)
		if err != nil {
			return err
		}
		for j, p := range call.pairs {
			switch p.kind {
			case linkThread:
				p.same = answers[fmt.Sprintf("t%d", j)]
			case linkKey:
				p.same, p.contradicts = answers[fmt.Sprintf("i%d", j)], answers[fmt.Sprintf("x%d", j)]
			default:
				p.contradicts = answers[fmt.Sprintf("x%d", j)]
			}
		}
	}
	return nil
}

func (l *linker) questionLimit() int {
	return JudgeQuestionLimit(l.engine.Models.Judge)
}

func JudgeQuestionLimit(judge llm.Decider) int {
	if limited, ok := judge.(interface{ MaxQuestions() int }); ok {
		return min(128, limited.MaxQuestions())
	}
	return 128
}

func (l *linker) decide(ctx context.Context, s linkState, questions map[string]llm.Question, state *store.TimelineState, result *ConsolidateResult) (map[string]float64, error) {
	start := time.Now()
	answers, usage, err := l.engine.Models.Judge.Decide(ctx, s, questions)
	if err == nil {
		foldJobOf(ctx).answer()
	}
	result.ModelMS += float64(time.Since(start).Microseconds()) / 1000
	result.Usage.Add(usage)
	state.Usage.Add(usage)
	if result.LinkUsage == nil {
		result.LinkUsage = &safety.Usage{}
	}
	result.LinkUsage.Add(usage)
	result.LinkCalls++
	if err == nil {
		err = llm.ValidateAnswers(answers, questions)
	}
	return answers, err
}
