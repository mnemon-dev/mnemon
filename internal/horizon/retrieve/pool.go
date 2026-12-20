package retrieve

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

const (
	simplePageSize    = 20
	simplePageBudget  = 15
	simpleSearchLimit = 200
	simplePoolSize    = 48
)

type cueSearch struct {
	Cue       cue
	IDs       []string
	Offset    int
	Exhausted bool
}

func (s *cueSearch) page() []string {
	end := min(s.Offset+simplePageSize, len(s.IDs))
	ids := s.IDs[s.Offset:end]
	s.Offset = end
	s.Exhausted = end == len(s.IDs)
	return ids
}

func (r *simpleRun) search(ctx context.Context, c cue) (*cueSearch, error) {
	s := &cueSearch{Cue: c}
	if r.pageReads >= simplePageBudget {
		s.Exhausted = true
		r.searches = append(r.searches, s)
		return s, nil
	}
	input := map[string]json.RawMessage{"match": json.RawMessage(`"bm25"`)}
	input["query"], _ = json.Marshal(c.Text)
	if r.agent.config.Embedding != nil {
		input["match"] = json.RawMessage(`"hybrid"`)
	}
	start := time.Now()
	result, err := r.agent.store.Query(ctx, store.QueryRequest{Revision: r.revision, Scope: r.req.Scope, Input: input, Embedding: r.agent.config.Embedding, Index: r.agent.config.Index, CandidateLimit: simpleSearchLimit})
	r.stats.Searches++
	r.stats.QueryMS += float64(time.Since(start).Microseconds()) / 1000
	if err != nil {
		return nil, err
	}
	if result.Index != nil {
		r.mu.Lock()
		for route, n := range result.Index.Routes {
			if route != "base" && n > 0 {
				if r.stats.IndexRoutes == nil {
					r.stats.IndexRoutes = map[string]int{}
				}
				r.stats.IndexRoutes[route]++
			}
		}
		r.mu.Unlock()
	}
	s.IDs = result.IDs[:min(simpleSearchLimit, len(result.IDs))]
	r.searches = append(r.searches, s)
	return s, nil
}

func (r *simpleRun) next(s *cueSearch) []string {
	if s.Exhausted {
		return nil
	}
	if r.pageReads >= simplePageBudget {
		s.Exhausted = true
		return nil
	}
	r.pageReads++
	return s.page()
}

func (r *simpleRun) runCues(ctx context.Context, cues []cue) ([][]string, error) {
	pages := make([][]string, 0, len(cues))
	for _, c := range cues {
		s, err := r.search(ctx, c)
		if err != nil {
			return nil, err
		}
		pages = append(pages, r.next(s))
	}
	return pages, nil
}

func mixCues(lists [][]string, limit int) []string {
	if limit <= 0 || len(lists) == 0 {
		return []string{}
	}
	capHint := 0
	for _, l := range lists {
		capHint += len(l)
	}
	score := make(map[string]float64, capHint)
	keys := make([]string, 0, capHint)
	for _, list := range lists {
		for rank, id := range list {
			if _, ok := score[id]; !ok {
				keys = append(keys, id)
			}
			score[id] += 1 / float64(60+rank)
		}
	}
	share := max(1, limit/max(1, len(lists)))
	chosen := make(map[string]bool, min(limit, len(keys)))
	out := make([]string, 0, min(limit, len(keys)))
	add := func(id string) {
		if !chosen[id] && len(out) < limit {
			chosen[id] = true
			out = append(out, id)
		}
	}
	for _, list := range lists {
		taken := 0
		for _, id := range list {
			if taken >= share || len(out) >= limit {
				break
			}
			if !chosen[id] {
				add(id)
				taken++
			}
		}
	}
	slices.SortStableFunc(keys, func(a, b string) int { return safety.ProbabilityOrder(score[a], score[b]) })
	for _, id := range keys {
		if len(out) >= limit {
			break
		}
		add(id)
	}
	return out
}

func (r *simpleRun) sourceReserve() int {
	if r.agent.layerOn() {
		return r.agent.config.View.SourceCandidates
	}
	return 0
}

func (r *simpleRun) candidateRoom(want, reserved int) int {
	if limit := r.maxCandidates(); limit > 0 {
		return min(want, max(0, limit-reserved-len(r.items)))
	}
	return want
}

func (r *simpleRun) admit(ctx context.Context, ids []string, reserved int) ([]*simpleItem, error) {
	room := r.candidateRoom(len(ids), reserved)
	if room == 0 {
		return nil, nil
	}
	seenFresh := make(map[string]bool, len(ids))
	fresh := make([]string, 0, len(ids))
	for _, id := range ids {
		if r.items[id] == nil && !seenFresh[id] {
			seenFresh[id] = true
			fresh = append(fresh, id)
		}
	}
	if len(fresh) == 0 {
		return nil, nil
	}
	values := make(map[string]store.Evidence, len(fresh))
	for start := 0; start < len(fresh); start += 200 {
		batch, err := store.LoadEvidence(ctx, r.agent.store, r.revision, r.req.Scope, fresh[start:min(start+200, len(fresh))])
		if err != nil {
			return nil, err
		}
		for _, value := range batch {
			values[value.ID] = value
		}
	}
	added := make([]*simpleItem, 0, min(room, len(values)))
	for _, id := range fresh {
		value, ok := values[id]
		if !ok {
			continue
		}
		item := &simpleItem{ID: id, Evidence: value, FirstSeen: len(r.order)}
		r.items[id] = item
		r.order = append(r.order, id)
		added = append(added, item)
		if len(added) == room {
			break
		}
	}
	r.stats.Candidates = len(r.items)
	return added, nil
}
