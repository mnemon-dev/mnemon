package retrieve

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

const (
	layerInstructions = 1500
	layerDirectory    = 1500
	layerTimelines    = 3500
	layerThread       = 1500
	layerThreadFloor  = 300
	layerValues       = 1500
	layerNearThreads  = 12
	layerNearValues   = 16
	layerLinked       = 24
	layerSlack        = 400
	layerExpand       = 8
)

const instructionsBlock = "1-instructions"

func lightUp(m store.TimelineMemory, anchors map[string]bool) (threads []string, threadCounts map[string]int, events map[int]bool, values []string) {
	threads, threadCounts, events, values = []string{}, map[string]int{}, map[int]bool{}, []string{}
	anchored := func(id string) bool { return anchors[id] }
	for i, e := range m.Events {
		n := 0
		for _, id := range e.Records {
			if anchors[id] {
				n++
			}
		}
		if n == 0 {
			continue
		}
		if _, ok := threadCounts[e.Thread]; !ok {
			threads = append(threads, e.Thread)
		}
		threadCounts[e.Thread] += n
		events[i] = true
	}
	for _, key := range m.FactOrder {
		if slices.ContainsFunc(m.Facts[key], func(v store.FactValue) bool { return slices.ContainsFunc(v.Records, anchored) }) {
			values = append(values, key)
		}
	}
	return threads, threadCounts, events, values
}

type litSets struct {
	Threads []string
	Counts  map[string]int
	Events  map[int]bool
	Values  []string
}

func layerOrder(topics, values []string, lit litSets, threadScore, valueScore map[string]float64) (threads, vals []string) {
	yes := func(list []string, score map[string]float64) []string {
		out := slices.DeleteFunc(slices.Clone(list), func(id string) bool { return score[id] < 0.5 })
		slices.SortStableFunc(out, func(a, b string) int { return safety.ProbabilityOrder(score[a], score[b]) })
		return out
	}
	below := func(list []string, score map[string]float64) []string {
		return slices.DeleteFunc(slices.Clone(list), func(id string) bool { return score[id] >= 0.5 })
	}
	litThreads := below(lit.Threads, threadScore)
	slices.SortStableFunc(litThreads, func(a, b string) int { return cmp.Compare(lit.Counts[b], lit.Counts[a]) })
	return append(yes(topics, threadScore), litThreads...), append(yes(values, valueScore), below(lit.Values, valueScore)...)
}

func layerCandidates(lit litSets, threadIDs, keys []string, nearThreads, nearValues []int) (topics, values []string) {
	topics, values = slices.Clone(lit.Threads), slices.Clone(lit.Values)
	for _, i := range nearThreads {
		if !slices.Contains(topics, threadIDs[i]) {
			topics = append(topics, threadIDs[i])
		}
	}
	for _, i := range nearValues {
		if !slices.Contains(values, keys[i]) {
			values = append(values, keys[i])
		}
	}
	return topics, values
}

func composeLayer(texts *llm.PromptSet, m store.TimelineMemory, threadOrder, valueOrder []string, lit litSets) []store.IndexItem {
	_, by := store.EventThreads(m)
	blocks := []store.IndexItem{}
	add := func(id, text string, items, linked []string) {
		refs, seen := []store.Reference{}, map[string]bool{}
		for _, record := range linked {
			if !seen[record] {
				seen[record] = true
				refs = append(refs, store.Reference{ID: record})
			}
		}
		sources := slices.Clone(refs)
		if id == "2-topics" {
			for _, topic := range items {
				for _, i := range by[topic] {
					for _, source := range m.Events[i].Records {
						if !seen[source] {
							seen[source] = true
							sources = append(sources, store.Reference{ID: source})
						}
					}
				}
			}
		}
		blocks = append(blocks, store.IndexItem{ID: id, Kind: id, Text: text, Records: refs, SourceRecords: sources, Items: items})
	}

	focusRecs, litRecs, focusTitles := map[string]bool{}, map[string]bool{}, []string{}
	for idx, tid := range threadOrder {
		if idx < 4 {
			if ti := slices.IndexFunc(m.Threads, func(t store.Thread) bool { return t.ID == tid }); ti >= 0 {
				focusTitles = append(focusTitles, m.Threads[ti].Title)
			}
			for _, ei := range by[tid] {
				for _, r := range m.Events[ei].Records {
					focusRecs[r] = true
				}
			}
		} else {
			for _, ei := range by[tid] {
				for _, r := range m.Events[ei].Records {
					litRecs[r] = true
				}
			}
		}
	}
	for _, tid := range lit.Threads {
		for _, ei := range by[tid] {
			for _, r := range m.Events[ei].Records {
				litRecs[r] = true
			}
		}
	}
	text, linked, items := texts.Text("view.instructions.heading"), []string{}, []string{}
	size, shown := safety.JSLen(text), 0
	for _, i := range rankDirectiveIndices(m, focusRecs, litRecs, focusTitles) {
		d := m.Directives[i]
		line := "\n- (" + d.Date + ") " + d.Text
		if size+safety.JSLen(line) > layerInstructions {
			continue
		}
		text, size, shown = text+line, size+safety.JSLen(line), shown+1
		linked = append(linked, d.Records...)
		items = append(items, consolidate.ItemID("d", i))
	}
	if shown > 0 {
		add(instructionsBlock, text, items, linked)
	}

	type span struct {
		id, title, first, last string
		events                 int
	}
	spans := []span{}
	for _, t := range m.Threads {
		if events := by[t.ID]; len(events) > 0 {
			spans = append(spans, span{t.ID, t.Title, m.Events[events[0]].Date, m.Events[events[len(events)-1]].Date, len(events)})
		}
	}
	topicLine := func(s span) string {
		if s.first == s.last {
			return "\n- " + s.title + " (" + s.first + ")"
		}
		return "\n- " + s.title + " (" + texts.Text("view.topics.span", "first", s.first, "last", s.last) + ")"
	}
	ids := slices.Clone(threadOrder)
	spanByID := make(map[string]span, len(spans))
	for _, s := range spans {
		spanByID[s.id] = s
	}
	head, keep := texts.Text("view.topics.heading"), map[string]bool{}
	size = safety.JSLen(head)
	for _, id := range ids {
		sp, ok := spanByID[id]
		if !ok || keep[id] {
			continue
		}
		lineLen := safety.JSLen(topicLine(sp))
		if size+lineLen > layerDirectory {
			continue
		}
		keep[id] = true
		size += lineLen
	}
	if len(keep) > 0 {
		text, items = head, []string{}
		for _, s := range spans {
			if keep[s.id] {
				text += topicLine(s)
				items = append(items, s.id)
			}
		}
		add("2-topics", text, items, nil)
	}

	eventLine := func(i int) string { return "\n- " + m.Events[i].Date + ": " + m.Events[i].Text }
	timelines, linked, items := "", []string{}, []string{}
	size = 0
	for _, id := range threadOrder {
		room := min(layerThread, layerTimelines-size)
		if room < layerThreadFloor {
			break
		}
		name := id
		if i := slices.IndexFunc(m.Threads, func(t store.Thread) bool { return t.ID == id }); i >= 0 {
			name = m.Threads[i].Title
		}
		title := texts.Text("view.thread.heading", "title", name)
		events, used := by[id], safety.JSLen(title)
		for _, i := range events {
			used += safety.JSLen(eventLine(i))
		}
		chosen := events
		if used > room {
			pick, order := map[int]bool{}, []int{}
			for _, i := range events {
				if lit.Events[i] {
					order = append(order, i)
				}
			}
			for _, i := range slices.Backward(events) {
				if !lit.Events[i] {
					order = append(order, i)
				}
			}
			used = safety.JSLen(title)
			for _, i := range order {
				if n := safety.JSLen(eventLine(i)); used+n <= room {
					pick[i] = true
					used += n
				}
			}
			chosen = slices.DeleteFunc(slices.Clone(events), func(i int) bool { return !pick[i] })
		}
		if len(chosen) == 0 {
			continue
		}
		part := title
		for _, i := range chosen {
			part += eventLine(i)
			linked = append(linked, m.Events[i].Records...)
			items = append(items, consolidate.ItemID("e", i))
		}
		if timelines != "" {
			timelines, size = timelines+"\n\n", size+2
		}
		timelines, size = timelines+part, size+safety.JSLen(part)
	}
	if timelines != "" {
		add("3-timelines", texts.Text("view.timelines.heading")+"\n"+timelines, items, linked)
	}

	values, linked, items := "", []string{}, []string{}
	size = 0
	for _, key := range valueOrder {
		list, ok := m.Facts[key]
		if !ok {
			continue
		}
		line := "\n- " + consolidate.ValueText(texts, key, list)
		if size+safety.JSLen(line) > layerValues {
			continue
		}
		values, size = values+line, size+safety.JSLen(line)
		for _, v := range list {
			linked = append(linked, v.Records...)
		}
		items = append(items, key)
	}
	if values != "" {
		add("4-values", texts.Text("view.values.heading")+values, items, linked)
	}
	return blocks
}

func (a *Agent) layerOn() bool {
	return a.config.Consolidation.Timelines() && a.config.Policy.Consolidation
}

func (r *simpleRun) layer(ctx context.Context, v View) (View, error) {
	reserved := r.agent.config.View.SourceCandidates > 0
	anchors := map[string]bool{}
	for _, record := range v.Records {
		anchors[record.ID] = true
	}
	if reserved && len(anchors) < r.req.MaxItems {
		judged := []*simpleItem{}
		for _, id := range r.order {
			if item := r.items[id]; item.Judged && current(item) {
				judged = append(judged, item)
			}
		}
		for _, item := range judgedOrder(judged) {
			anchors[item.ID] = true
			if len(anchors) == r.req.MaxItems {
				break
			}
		}
	}
	blocks, revision, err := r.layerBlocks(ctx, anchors)
	if err != nil {
		return View{}, err
	}
	return r.packLayer(ctx, v, blocks, revision)
}

func (a *Agent) loadEffectiveTimelines(ctx context.Context, scope store.Scope) (store.TimelineState, string, error) {
	state, revision, err := a.overlay.LoadTimelines(ctx, scope)
	if err == nil && len(scope.SourceIDs) > 0 && (scope.WorkspaceID != nil || scope.SessionID != nil) &&
		len(state.Memory.Events) == 0 && len(state.Memory.Facts) == 0 && len(state.Memory.Directives) == 0 && len(state.SourceProcessed) == 0 {
		state, revision, err = a.overlay.LoadTimelines(ctx, store.Scope{})
	}
	return state, revision, err
}

func rankDirectiveIndices(m store.TimelineMemory, focusRecords, litRecords map[string]bool, focusTitles []string) []int {
	n := len(m.Directives)
	if n <= 1 {
		out := make([]int, n)
		for i := range out {
			out[i] = i
		}
		return out
	}
	hasOverlap := func(ids []string, set map[string]bool) bool {
		for _, id := range ids {
			if set[id] {
				return true
			}
		}
		return false
	}
	type scoredDirective struct {
		idx      int
		priority int
		date     string
	}
	scored := make([]scoredDirective, n)
	for i, d := range m.Directives {
		prio := 0
		if hasOverlap(d.Records, focusRecords) {
			prio += 20
		} else if hasOverlap(d.Records, litRecords) {
			prio += 10
		}
		if prio < 20 && len(focusTitles) > 0 {
			textLower := strings.ToLower(d.Text)
			for _, ft := range focusTitles {
				ftLower := strings.ToLower(strings.TrimSpace(ft))
				if utf8.RuneCountInString(ftLower) >= 3 && strings.Contains(textLower, ftLower) {
					prio += 15
					break
				}
			}
		}
		scored[i] = scoredDirective{idx: i, priority: prio, date: d.Date}
	}
	slices.SortStableFunc(scored, func(a, b scoredDirective) int {
		if a.priority != b.priority {
			return cmp.Compare(b.priority, a.priority)
		}
		if a.date != b.date {
			return cmp.Compare(b.date, a.date)
		}
		return cmp.Compare(b.idx, a.idx)
	})
	out := make([]int, n)
	for i, s := range scored {
		out[i] = s.idx
	}
	return out
}

func (r *simpleRun) layerBlocks(ctx context.Context, anchors map[string]bool) ([]store.IndexItem, string, error) {
	if r.agent.overlay == nil {
		r.degrade("layer-state")
		return nil, "", nil
	}
	state, revision, err := r.agent.loadEffectiveTimelines(ctx, r.req.Scope)
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if err != nil {
		r.degrade("layer-state")
		return nil, "", nil
	}
	m := state.Memory
	_, allowed, err := r.visibleSourceHeads(ctx, &state)
	if err != nil {
		if ctx.Err() != nil {
			return nil, revision, ctx.Err()
		}
		r.degrade("layer-sources")
		return nil, revision, nil
	}
	m = store.ProjectTimelineMemory(m, allowed, len(r.req.Scope.SourceIDs) > 0 || len(state.SourceProcessed) > 0)
	if r.agent.config.View.SourceCandidates == 0 && len(m.Events) == 0 && len(m.Directives) == 0 && len(m.Facts) == 0 {
		return nil, revision, nil
	}
	r.stage(traceCandidates)
	var lit litSets
	lit.Threads, lit.Counts, lit.Events, lit.Values = lightUp(m, anchors)
	ids, _ := store.EventThreads(m)
	texts := r.agent.prompts()
	threadTexts, valueTexts := consolidate.LayerTexts(texts, m)
	threadList, valueList := []string{}, []string{}
	for _, id := range ids {
		threadList = append(threadList, threadTexts[id])
	}
	for _, key := range m.FactOrder {
		valueList = append(valueList, valueTexts[key])
	}
	message := ""
	for _, value := range slices.Backward(r.dialogue) {
		if value.Role == "user" {
			message = value.Text
			break
		}
	}
	nearThreads, nearValues, _ := r.nearest(ctx, message, threadList, valueList)
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	topics, values := layerCandidates(lit, ids, m.FactOrder, nearThreads, nearValues)
	candidates := []judgeCandidate{}
	for _, id := range topics {
		candidates = append(candidates, judgeCandidate{Source: "topic", Text: threadTexts[id]})
	}
	for _, key := range values {
		candidates = append(candidates, judgeCandidate{Source: "value", Text: valueTexts[key]})
	}
	r.stage(traceJudge)
	scores, err := r.judgeNeeded(ctx, candidates)
	r.stage(traceCompose)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		r.degrade("layer")
	}
	if r.trace != nil {
		r.traceLayer(layerTrace{memory: m, anchors: anchors, lit: lit, threadIDs: ids, topics: topics, values: values,
			nearThreads: nearThreads, nearValues: nearValues, threadTexts: threadTexts, valueTexts: valueTexts, scores: scores})
	}
	r.layerNeeded = slices.ContainsFunc(scores, func(score float64) bool { return score >= 0.5 })
	threadScore, valueScore := map[string]float64{}, map[string]float64{}
	for i, id := range topics {
		threadScore[id] = scores[i]
	}
	for i, key := range values {
		valueScore[key] = scores[len(topics)+i]
	}
	priority := lit
	if r.agent.config.View.RouteBeforePack {
		priority = litSets{}
	}
	threadOrder, valueOrder := layerOrder(topics, values, priority, threadScore, valueScore)
	return composeLayer(texts, m, threadOrder, valueOrder, lit), revision, nil
}

func (r *simpleRun) packLayer(ctx context.Context, v View, blocks []store.IndexItem, revision string) (View, error) {
	v.IndexRevision = revision
	if blocks == nil {
		v.Stats = r.statsNow()
		return v, nil
	}
	var err error
	used, kept, cut := 0, []store.Evidence{}, false
	if r.agent.config.View.Compact {
		kept = v.Records
		for i, record := range kept {
			used += r.textUnits(record.Text, i > 0)
		}
		before := len(kept)
		if kept, err = r.expand(ctx, blocks, kept, used); err != nil {
			return View{}, err
		}
		for i := before; i < len(kept); i++ {
			used += r.textUnits(kept[i].Text, i > 0)
		}
		fit := blocks[:0]
		for _, block := range blocks {
			n := r.textUnits(block.Text, len(kept)+len(fit) > 0)
			if used+n <= r.maxCharacters() {
				fit, used = append(fit, block), used+n
			} else {
				cut = true
			}
		}
		blocks = fit
	} else {
		for _, block := range blocks {
			if r.req.MaxCharacters > 0 {
				used += r.textUnits(block.Text, false)
			} else {
				used += safety.JSLen(block.Text)
			}
		}
		for _, record := range v.Records {
			n := safety.JSLen(record.Text)
			if r.req.MaxCharacters > 0 {
				n = r.textUnits(record.Text, false)
			}
			if used+n <= r.maxCharacters() {
				kept, used = append(kept, record), used+n
			} else {
				cut = true
			}
		}
		if kept, err = r.expand(ctx, blocks, kept, used); err != nil {
			return View{}, err
		}
	}
	shown := map[string]store.Reference{}
	for _, record := range kept {
		shown[record.ID] = record.Reference
	}
	for i := range blocks {
		refs := []store.Reference{}
		for _, ref := range blocks[i].Records {
			if found, ok := shown[ref.ID]; ok {
				refs = append(refs, found)
			}
		}
		blocks[i].Records = refs
	}
	v.Index, v.Records = blocks, kept
	v.Truncated = v.Truncated || cut
	v.Needs = r.viewNeeds(kept)
	v.Stats = r.statsNow()
	return v, nil
}

func (r *simpleRun) expand(ctx context.Context, blocks []store.IndexItem, kept []store.Evidence, used int) ([]store.Evidence, error) {
	maxItems, maxChars := r.req.MaxItems, r.maxCharacters()
	if r.candidateRoom(1, 0) == 0 {
		return kept, nil
	}
	bounded := r.maxCandidates() > 0
	reserved := r.agent.config.View.SourceCandidates > 0
	shown, seen, linked := map[string]bool{}, map[string]bool{}, []string{}
	for _, record := range kept {
		shown[record.ID] = true
	}
	sources := [][]string{}
	for _, block := range blocks {
		fromBlock := []string{}
		for _, ref := range block.Records {
			if bounded && r.items[ref.ID] != nil {
				continue
			}
			if reserved && !shown[ref.ID] {
				fromBlock = append(fromBlock, ref.ID)
				continue
			}
			if !seen[ref.ID] && !shown[ref.ID] && len(linked) < layerLinked {
				linked = append(linked, ref.ID)
			}
			seen[ref.ID] = true
		}
		if len(fromBlock) > 0 {
			sources = append(sources, fromBlock)
		}
	}
	if reserved {
		linked = mixCues(sources, layerLinked)
		pages := [][]string{}
		for _, search := range r.searches {
			pages = append(pages, search.IDs[:search.Offset])
		}
		linked = append(linked, mixCues(pages, simplePageBudget*simplePageSize)...)
	}
	if len(linked) == 0 || used >= maxChars-layerSlack || len(kept) >= maxItems {
		return kept, nil
	}
	var values []store.Evidence
	var err error
	if bounded {
		var admitted []*simpleItem
		admitted, err = r.admit(ctx, linked, 0)
		for _, item := range admitted {
			values = append(values, item.Evidence)
		}
	} else {
		values, err = store.LoadEvidence(ctx, r.agent.store, r.revision, r.req.Scope, linked)
	}
	if err != nil {
		if ctx.Err() == nil {
			r.degrade("expand")
		}
		return kept, ctx.Err()
	}
	byID := map[string]store.Evidence{}
	for _, value := range values {
		byID[value.ID] = value
	}
	found, candidates := []store.Evidence{}, []judgeCandidate{}
	for _, id := range linked {
		if value, ok := byID[id]; ok {
			delete(byID, id)
			found = append(found, value)
			candidates = append(candidates, judgeCandidate{Source: judgeSource, Text: value.Text})
		}
	}
	r.stage(traceJudge)
	scores, err := r.judgeNeeded(ctx, candidates)
	r.stage(traceCompose)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r.degrade("expand")
	}
	order := []int{}
	for i := range found {
		if scores[i] >= 0.5 {
			order = append(order, i)
		}
	}
	slices.SortStableFunc(order, func(a, b int) int { return safety.ProbabilityOrder(scores[a], scores[b]) })
	expanded := 0
	for _, i := range order {
		n := safety.JSLen(found[i].Text)
		if r.agent.config.View.Compact {
			n = r.textUnits(found[i].Text, used > 0)
		} else if r.req.MaxCharacters > 0 {
			n = r.textUnits(found[i].Text, false)
		}
		if expanded >= layerExpand || len(kept) >= maxItems || used+n > maxChars {
			continue
		}
		found[i].Score = scores[i]
		kept, used, expanded = append(kept, found[i]), used+n, expanded+1
	}
	if r.trace != nil {
		r.traceLinked(found, scores, kept)
	}
	return kept, nil
}

func neededRequest(texts *llm.PromptSet, dialogue []Message, candidates []judgeCandidate) (batchState, map[string]llm.Question) {
	state, questions := batchRequest(texts, dialogue, candidates)
	for i := range candidates {
		delete(questions, fmt.Sprintf("s%d", i))
	}
	return state, questions
}

func (r *simpleRun) judgeNeeded(ctx context.Context, candidates []judgeCandidate) ([]float64, error) {
	scores := make([]float64, len(candidates))
	texts := r.agent.prompts()
	for start := 0; start < len(candidates); start += judgeBatch {
		part := candidates[start:min(start+judgeBatch, len(candidates))]
		state, questions := neededRequest(texts, r.dialogue, part)
		answers, err := r.decide(ctx, state, questions)
		if err != nil {
			return scores, err
		}
		for i := range part {
			scores[start+i] = answers[fmt.Sprintf("n%d", i)]
		}
	}
	return scores, nil
}

func (r *simpleRun) nearest(ctx context.Context, message string, threadTexts, valueTexts []string) (threads, values []int, lexical bool) {
	if query, threadVectors, valueVectors, ok := r.layerVectors(ctx, message, threadTexts, valueTexts); ok {
		return byDot(query, threadVectors, layerNearThreads), byDot(query, valueVectors, layerNearValues), false
	}
	if r.agent.config.Embedding != nil && ctx.Err() == nil {
		r.degrade("layer-lexical")
	}
	return consolidate.BM25Top(threadTexts, message, layerNearThreads), consolidate.BM25Top(valueTexts, message, layerNearValues), true
}

func (r *simpleRun) layerVectors(ctx context.Context, message string, threadTexts, valueTexts []string) (query []float32, threads, values [][]float32, ok bool) {
	config := r.agent.config.Embedding
	if config == nil {
		return nil, nil, nil, false
	}
	query, err := r.agent.store.QueryVector(ctx, safety.JSSlice(message, 0, store.LayerEmbedText), *config)
	if err != nil || len(query) == 0 {
		return nil, nil, nil, false
	}
	documents := func(texts []string) [][]float32 {
		vectors, err := r.agent.store.DocumentVectors(ctx, texts, *config, true)
		if err != nil || slices.ContainsFunc(vectors, func(v []float32) bool { return len(v) != len(query) }) {
			return nil
		}
		return vectors
	}
	if threads = documents(threadTexts); threads == nil {
		return nil, nil, nil, false
	}
	if values = documents(valueTexts); values == nil {
		return nil, nil, nil, false
	}
	return query, threads, values, true
}

func byDot(query []float32, vectors [][]float32, limit int) []int {
	order, score := []int{}, make([]float64, len(vectors))
	for i, vector := range vectors {
		order, score[i] = append(order, i), store.VectorDot(query, vector)
	}
	slices.SortStableFunc(order, func(a, b int) int { return safety.ProbabilityOrder(score[a], score[b]) })
	return order[:min(limit, len(order))]
}
