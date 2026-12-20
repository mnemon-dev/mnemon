package retrieve

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

const (
	judgeBatch    = 40
	shortlistSize = 64
)

type batchState struct {
	Dialogue   []judgeMessage   `json:"dialogue"`
	Candidates []judgeCandidate `json:"candidates"`
}

func batchRequest(texts *llm.PromptSet, dialogue []Message, candidates []judgeCandidate) (batchState, map[string]llm.Question) {
	state, questions := batchState{Dialogue: judgeDialogue(dialogue, 6, safety.SimpleListing), Candidates: []judgeCandidate{}}, map[string]llm.Question{}
	neededYes, neededNo := texts.Text("judge.needed.yes"), texts.Text("judge.needed.no")
	supersededYes, supersededNo := texts.Text("judge.superseded.yes"), texts.Text("judge.superseded.no")
	for i, candidate := range candidates {
		id := fmt.Sprintf("c%d", i)
		ref := texts.Text("judge.ref", "candidate", id)
		state.Candidates = append(state.Candidates, judgeCandidate{ID: id, Source: candidate.Source, Text: safety.AuthorExcerpt(candidate.Text, safety.SimpleListing)})
		questions[fmt.Sprintf("n%d", i)] = llm.Question{Type: "noul", Instructions: texts.Text("judge.needed.question", "ref", ref), Criteria: map[string]string{"true": neededYes, "false": neededNo}}
		questions[fmt.Sprintf("s%d", i)] = llm.Question{Type: "noul", Instructions: texts.Text("judge.superseded.question", "ref", ref), Criteria: map[string]string{"true": supersededYes, "false": supersededNo}}
	}
	return state, questions
}

func (r *simpleRun) tableItems() []*simpleItem {
	out := []*simpleItem{}
	for _, id := range r.rows {
		out = append(out, r.items[id])
	}
	return out
}

func shortlist(table, screened []*simpleItem, needs []Need) []*simpleItem {
	list := []*simpleItem{}
	for k := range needs {
		yes := []*simpleItem{}
		for _, item := range table {
			if k < len(item.Row) && item.Row[k] >= 0.5 {
				yes = append(yes, item)
			}
		}
		slices.SortStableFunc(yes, func(a, b *simpleItem) int { return safety.ProbabilityOrder(a.Row[k], b.Row[k]) })
		list = append(list, yes...)
	}
	out, seen := []*simpleItem{}, map[string]bool{}
	for _, item := range append(list, screened...) {
		if !seen[item.ID] && len(out) < shortlistSize {
			seen[item.ID] = true
			out = append(out, item)
		}
	}
	return out
}

func (r *simpleRun) judgeAll(ctx context.Context, list []*simpleItem) error {
	for _, item := range list {
		item.Needed, item.Superseded, item.Judged = item.Screen, 0, false
	}
	batches := [][]*simpleItem{}
	for start := 0; start < len(list); start += judgeBatch {
		batches = append(batches, list[start:min(start+judgeBatch, len(list))])
	}
	afford := min(len(batches), r.decisionsLeft())
	errs := make([]error, afford)
	prompts := r.agent.prompts()
	var work sync.WaitGroup
	for b, batch := range batches[:afford] {
		work.Add(1)
		go func() {
			defer work.Done()
			errs[b] = safety.Recovered(func() error {
				texts := []judgeCandidate{}
				for _, item := range batch {
					texts = append(texts, judgeCandidate{Source: judgeSource, Text: safety.AuthorExcerpt(item.Evidence.Text, safety.SimpleListing)})
				}
				state, questions := batchRequest(prompts, r.dialogue, texts)
				answers, err := r.decide(ctx, state, questions)
				if err != nil {
					return err
				}
				for i, item := range batch {
					item.Needed, item.Superseded, item.Judged = answers[fmt.Sprintf("n%d", i)], answers[fmt.Sprintf("s%d", i)], true
				}
				return nil
			})
		}()
	}
	work.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	if afford < len(batches) {
		return errCallBudget
	}
	return nil
}

func current(item *simpleItem) bool { return item.Superseded < 0.5 }

func judgedOrder(scored []*simpleItem) []*simpleItem {
	order := slices.Clone(scored)
	slices.SortStableFunc(order, func(a, b *simpleItem) int { return safety.ProbabilityOrder(a.Needed, b.Needed) })
	return order
}

type viewFill struct {
	maxItems, maxChars, used int
	selected                 []*simpleItem
	texts                    map[string]bool
	joined                   bool
	runeUnits                bool
}

func newViewFill(maxItems, maxChars int) *viewFill {
	return &viewFill{maxItems: maxItems, maxChars: maxChars, texts: map[string]bool{}}
}

func (v *viewFill) fits(item *simpleItem) bool {
	return !v.texts[safety.CollapseSpace(item.Evidence.Text)] && len(v.selected) < v.maxItems && v.used+v.cost(item) <= v.maxChars
}

func (v *viewFill) take(item *simpleItem) {
	v.used += v.cost(item)
	v.selected = append(v.selected, item)
	v.texts[safety.CollapseSpace(item.Evidence.Text)] = true
}

func EvidenceTextUnits(text string, afterItem bool) int {
	units := safety.JSLen(text)
	if afterItem {
		units += 2
	}
	return units
}

func (v *viewFill) cost(item *simpleItem) int {
	if v.runeUnits {
		units := utf8.RuneCountInString(item.Evidence.Text)
		if v.joined && len(v.selected) != 0 {
			units += 2
		}
		return units
	}
	return EvidenceTextUnits(item.Evidence.Text, v.joined && len(v.selected) != 0)
}

func (v *viewFill) cut(candidates []*simpleItem) bool {
	return slices.ContainsFunc(candidates, func(item *simpleItem) bool {
		return !slices.Contains(v.selected, item) && !v.texts[safety.CollapseSpace(item.Evidence.Text)]
	})
}

func composeSimple(scored []*simpleItem, needless bool, maxItems, maxChars int) (selected, withdrawn []*simpleItem) {
	v := composed(scored, needless, maxItems, maxChars)
	for _, item := range judgedOrder(scored) {
		if !current(item) && item.Needed >= 0.5 {
			withdrawn = append(withdrawn, item)
		}
	}
	return v.selected, withdrawn
}

func composed(scored []*simpleItem, needless bool, maxItems, maxChars int) *viewFill {
	return composedWithUnits(scored, needless, maxItems, maxChars, false)
}

func composedWithUnits(scored []*simpleItem, needless bool, maxItems, maxChars int, runeUnits bool) *viewFill {
	order, fill := judgedOrder(scored), maxItems
	if needless {
		fill = 0
	}
	v := newViewFill(maxItems, maxChars)
	v.runeUnits = runeUnits
	for _, item := range order {
		if current(item) && item.Needed >= 0.5 && v.fits(item) {
			v.take(item)
		}
	}
	for _, item := range order {
		if len(v.selected) >= fill {
			break
		}
		if current(item) && !slices.Contains(v.selected, item) && v.fits(item) {
			v.take(item)
		}
	}
	return v
}

func givesNeed(item *simpleItem, k int) bool {
	return k < len(item.Row) && item.Row[k] >= 0.5
}

func routingAnchors(scored []*simpleItem, needCount int) map[string]bool {
	order := slices.DeleteFunc(judgedOrder(scored), func(item *simpleItem) bool {
		return !item.Judged || !current(item)
	})
	anchors := map[string]bool{}
	for k := 0; k < needCount && len(anchors) < simpleTabled; k++ {
		if i := slices.IndexFunc(order, func(item *simpleItem) bool { return givesNeed(item, k) }); i >= 0 {
			anchors[order[i].ID] = true
		}
	}
	for _, item := range order {
		if len(anchors) == simpleTabled {
			break
		}
		anchors[item.ID] = true
	}
	return anchors
}

func compactComposed(scored []*simpleItem, needCount, maxItems, maxChars int, supplement bool) (*viewFill, bool) {
	return compactComposedWithUnits(scored, needCount, maxItems, maxChars, supplement, false)
}

func compactComposedWithUnits(scored []*simpleItem, needCount, maxItems, maxChars int, supplement, runeUnits bool) (*viewFill, bool) {
	v := newViewFill(maxItems, maxChars)
	v.joined = true
	v.runeUnits = runeUnits
	ranked := judgedOrder(scored)
	order := eligible(ranked, true)
	for k := 0; k < needCount; k++ {
		gives := func(item *simpleItem) bool { return givesNeed(item, k) }
		if slices.ContainsFunc(v.selected, gives) {
			continue
		}
		for _, item := range order {
			if gives(item) && v.fits(item) {
				v.take(item)
				break
			}
		}
	}
	cut := false
	if supplement {
		cut = v.supplementNeeds(ranked, needCount)
	}
	for _, item := range order {
		if v.fits(item) {
			v.take(item)
		}
	}
	return v, cut
}

func (v *viewFill) supplementNeeds(ranked []*simpleItem, needCount int) (cut bool) {
	room, slots := v.maxChars/6, 2
	for k := 0; k < needCount; k++ {
		if slices.ContainsFunc(v.selected, func(item *simpleItem) bool { return givesNeed(item, k) }) {
			continue
		}
		var best *simpleItem
		hasSource := false
		for _, item := range ranked {
			if !item.Judged || !current(item) || item.Needed >= 0.5 || !givesNeed(item, k) {
				continue
			}
			hasSource = true
			if slots > 0 && v.cost(item) <= room && v.fits(item) && (best == nil || item.Row[k] > best.Row[k]) {
				best = item
			}
		}
		if best == nil {
			cut = cut || hasSource
			continue
		}
		room -= v.cost(best)
		slots--
		v.take(best)
	}
	return cut
}

func eligible(scored []*simpleItem, needless bool) []*simpleItem {
	return slices.DeleteFunc(slices.Clone(scored), func(item *simpleItem) bool { return !current(item) || needless && item.Needed < 0.5 })
}

func (r *simpleRun) compose(ctx context.Context, stop string, scored []*simpleItem) (View, error) {
	config := r.agent.config.View
	maxChars, runeUnits := r.maxCharacters(), r.req.MaxCharacters > 0
	var v *viewFill
	cut := false
	if config.Compact {
		v, cut = compactComposedWithUnits(scored, len(r.needs), r.req.MaxItems, maxChars, config.RouteBeforePack, runeUnits)
	} else {
		v = composedWithUnits(scored, r.needless, r.req.MaxItems, maxChars, runeUnits)
	}
	if runeUnits && len(v.selected) == 0 && v.maxItems > 0 {
		for _, item := range eligible(judgedOrder(scored), true) {
			if item.Needed >= 0.5 {
				v.take(item)
				cut = true
				break
			}
		}
	}
	records, err := r.records(ctx, v.selected)
	if err != nil {
		return View{}, err
	}
	return View{Revision: r.revision, Policy: r.policy(), Records: records, Needs: r.viewNeeds(records), StopReason: stop, Truncated: cut || v.cut(eligible(scored, r.needless || config.Compact)), Stats: r.statsNow()}, nil
}

func (r *simpleRun) viewNeeds(records []store.Evidence) []Need {
	needs := []Need{}
	for k, need := range r.needs {
		need.Covered = k < len(r.needStates) && (r.needStates[k] == needMet || r.needStates[k] == needDone)
		need.HasEvidence = slices.ContainsFunc(records, func(record store.Evidence) bool { return r.answer(record.ID, k) >= 0.5 })
		need.Evaluated = r.tabled()
		needs = append(needs, need)
	}
	return needs
}

func (r *simpleRun) records(ctx context.Context, shown []*simpleItem) ([]store.Evidence, error) {
	ids := []string{}
	for _, item := range shown {
		ids = append(ids, item.ID)
	}
	values := map[string]store.Evidence{}
	for start := 0; start < len(ids); start += 200 {
		batch, err := store.LoadEvidence(ctx, r.agent.store, r.revision, r.req.Scope, ids[start:min(start+200, len(ids))])
		if err != nil {
			return nil, err
		}
		for _, value := range batch {
			values[value.ID] = value
		}
	}
	out := []store.Evidence{}
	for _, item := range shown {
		value, ok := values[item.ID]
		if !ok || value.Hash != item.Evidence.Hash {
			return nil, errors.New("evidence changed inside pinned revision")
		}
		value.Score = item.Needed
		out = append(out, value)
	}
	return out, nil
}
