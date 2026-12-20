package retrieve

import (
	"context"

	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func (r *simpleRun) completeSourcePool(ctx context.Context, heads []store.Head) ([]*simpleItem, bool, error) {
	bound := judgeBatch
	if n := r.maxCandidates(); n > 0 {
		bound = min(bound, n)
	}
	if len(heads) > bound {
		return nil, false, nil
	}
	ids := make([]string, 0, len(heads))
	for _, head := range heads {
		ids = append(ids, head.ID)
	}
	values, err := store.LoadEvidence(ctx, r.agent.store, r.revision, r.req.Scope, ids)
	if err != nil {
		return nil, false, err
	}
	units := 0
	for i, value := range values {
		units += r.textUnits(value.Text, i > 0)
	}
	if units > max(r.agent.config.View.CharacterLimit(), r.maxCharacters()) {
		return nil, false, nil
	}
	pool := make([]*simpleItem, 0, len(values))
	for _, value := range values {
		item := &simpleItem{ID: value.ID, Evidence: value, FirstSeen: len(r.order)}
		r.items[value.ID] = item
		r.order = append(r.order, value.ID)
		pool = append(pool, item)
	}
	r.stats.Candidates = len(pool)
	return pool, true, nil
}

func (r *simpleRun) readSmallSource(ctx context.Context, pool []*simpleItem) (View, error) {
	needText := r.req.Question
	if len(r.dialogue) > 1 {
		needText = conversationText(r.dialogue)
	}
	r.needs, r.needless = []Need{{Text: needText}}, true
	r.stage(traceCandidates)
	if r.trace != nil {
		r.tracePool(pool)
	}
	r.stage(traceJudge)
	if err := r.judgeAll(ctx, pool); err != nil {
		return View{}, err
	}
	r.stage(traceCompose)
	v, err := r.compose(ctx, "source-complete", pool)
	if err != nil {
		return View{}, err
	}
	v.NoEvidence = r.noEvidence(pool) && len(v.Records) == 0
	if v.NoEvidence {
		v.Index = nil
	}
	if r.trace != nil {
		r.traceStop(v.StopReason)
	}
	return r.orderView(ctx, v)
}

func recallEvidence(e store.Evidence) string {
	if e.SourceID != "" {
		if e.Role != "" {
			return e.Role + ": " + e.Text
		}
		return e.Text
	}
	return recallText(e.Text)
}
