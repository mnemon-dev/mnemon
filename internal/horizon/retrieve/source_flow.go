package retrieve

import (
	"cmp"
	"context"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func sourceRankMass(rankings [][]string) map[string]float64 {
	mass := map[string]float64{}
	count := 0
	for _, ranking := range rankings {
		ids, seen, sum := []string{}, map[string]bool{}, 0.0
		for _, id := range ranking {
			if id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
				sum += 1 / float64(16+len(ids))
			}
		}
		if len(ids) == 0 {
			continue
		}
		count++
		for i, id := range ids {
			mass[id] += 1 / float64(17+i) / sum
		}
	}
	for id := range mass {
		mass[id] /= float64(count)
	}
	return mass
}

func sourceLinkedMass(rankings [][]string, references map[string][]string) map[string]float64 {
	refs := map[string][]string{}
	for id, ids := range references {
		seen := map[string]bool{}
		for _, rid := range ids {
			if rid != "" && !seen[rid] {
				seen[rid] = true
				refs[id] = append(refs[id], rid)
			}
		}
	}
	filtered := make([][]string, len(rankings))
	for i, ranking := range rankings {
		for _, id := range ranking {
			if len(refs[id]) > 0 {
				filtered[i] = append(filtered[i], id)
			}
		}
	}
	mass, linked := sourceRankMass(filtered), map[string]float64{}
	for _, id := range slices.Sorted(maps.Keys(mass)) {
		for _, rid := range refs[id] {
			linked[rid] += mass[id] / float64(len(refs[id]))
		}
	}
	return linked
}

func rankSourceFlow(raw, directory [][]string, refs map[string][]string, ages map[string]int, recent bool) []TraceSourceFlow {
	rm, lm := sourceRankMass(raw), sourceLinkedMass(directory, refs)
	rw, lw := .5, .5
	if len(rm) == 0 {
		lw = 1
	}
	if len(lm) == 0 {
		rw = 1
	}
	ids := maps.Clone(rm)
	maps.Copy(ids, lm)
	out := make([]TraceSourceFlow, 0, len(ids))
	for id := range ids {
		age, known := ages[id]
		if !known {
			age = -1
		}
		score := rw*rm[id] + lw*lm[id]
		if recent && age >= 0 {
			score *= .2 + .8*math.Exp2(-float64(age)/16)
		}
		out = append(out, TraceSourceFlow{ID: id, Raw: rm[id], Linked: lm[id], Score: score, WriteAge: age})
	}
	slices.SortFunc(out, func(a, b TraceSourceFlow) int {
		if a.Score != b.Score {
			return cmp.Compare(b.Score, a.Score)
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func sourceWriteAges(heads []store.Head) map[string]int {
	revisions := map[int64]int{}
	for _, h := range heads {
		revisions[h.WriteRevision] = 0
	}
	ordered := slices.Sorted(maps.Keys(revisions))
	for i, revision := range ordered {
		revisions[revision] = len(ordered) - 1 - i
	}
	ages := map[string]int{}
	for _, h := range heads {
		ages[h.ID] = revisions[h.WriteRevision]
	}
	return ages
}

func plannedSourceEntries(p *jointSearchPlan) []int {
	selected, seen := []int{}, map[int]bool{}
	for _, need := range p.needs {
		for _, alias := range need.Anchors {
			i, ok := p.anchors[alias]
			if ok && i >= 0 && i < len(p.directory) && !seen[i] {
				seen[i] = true
				selected = append(selected, i)
			}
		}
	}
	return selected
}

func sourceDirectoryRoutes(p *jointSearchPlan, cues []cue) ([][]string, map[string][]string) {
	rankings, refs := [][]string{}, map[string][]string{}
	if p.index == nil {
		return rankings, refs
	}
	for _, c := range cues {
		ranking := []string{}
		for _, i := range p.index.Top(c.Text, 120) {
			id := strconv.Itoa(i)
			ranking = append(ranking, id)
			if _, seen := refs[id]; !seen {
				for _, ref := range p.directory[i].Records {
					refs[id] = append(refs[id], ref.ID)
				}
			}
		}
		rankings = append(rankings, ranking)
	}
	selected := []string{}
	for _, i := range plannedSourceEntries(p) {
		id := strconv.Itoa(i)
		selected = append(selected, id)
		if _, exists := refs[id]; !exists {
			for _, ref := range p.directory[i].Records {
				refs[id] = append(refs[id], ref.ID)
			}
		}
	}
	if len(selected) > 0 {
		rankings = append(rankings, selected)
	}
	return rankings, refs
}

func (r *simpleRun) admitSourceFlow(ctx context.Context, cues []cue, size int) ([]*simpleItem, error) {
	p := r.joint
	if p == nil {
		var err error
		p, err = r.buildSearchDirectory(ctx, true)
		if err != nil {
			return nil, err
		}
	}
	if r.trace != nil {
		r.trace.mu.Lock()
		for _, i := range plannedSourceEntries(p) {
			entry := TracePlannedSource{ID: p.directory[i].ID}
			for _, ref := range p.directory[i].Records {
				entry.Records = append(entry.Records, ref.ID)
			}
			r.trace.PlannedSources = append(r.trace.PlannedSources, entry)
		}
		r.trace.mu.Unlock()
	}
	raw, pages := [][]string{}, [][]string{}
	for _, c := range cues {
		search, err := r.search(ctx, c)
		if err != nil {
			return nil, err
		}
		raw, pages = append(raw, search.IDs), append(pages, r.next(search))
	}
	directory, refs := sourceDirectoryRoutes(p, cues)
	if r.trace != nil {
		r.trace.mu.Lock()
		for _, route := range raw {
			r.trace.RawRoutes = append(r.trace.RawRoutes, slices.Clone(route))
		}
		r.trace.mu.Unlock()
	}
	if len(refs) == 0 || r.pageReads >= simplePageBudget {
		return r.admit(ctx, mixCues(pages, size), r.sourceReserve())
	}
	frontier := rankSourceFlow(raw, directory, refs, p.ages, false)
	frontier = frontier[:min(simpleSearchLimit, len(frontier))]
	ids := make([]string, len(frontier))
	for i, item := range frontier {
		ids[i] = item.ID
	}
	pool, err := r.admit(ctx, ids[:min(size, len(ids))], r.sourceReserve())
	if err != nil {
		return nil, err
	}
	offset := min(size, len(ids))
	r.searches = append(r.searches, &cueSearch{Cue: cue{Text: structuredQuery(r.needs), Kind: "source-flow"}, IDs: ids, Offset: offset, Exhausted: offset == len(ids)})
	r.pageReads++
	if r.trace != nil {
		r.trace.mu.Lock()
		r.trace.Flow = slices.Clone(frontier)
		r.trace.mu.Unlock()
	}
	return pool, nil
}
