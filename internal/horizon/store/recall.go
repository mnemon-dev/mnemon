package store

import (
	"container/heap"
	"context"
	"math"
	"slices"
	"strings"
)

const recallAnchors = 20

const (
	traversalStructural = 1.0
	traversalSemantic   = 0.4
)

var traversalWeights = map[Intent]map[string]float64{
	IntentWhy:     {"causal": 0.70, "temporal": 0.20, "entity": 0.05, "semantic": 0.05},
	IntentWhen:    {"temporal": 0.65, "causal": 0.15, "entity": 0.10, "semantic": 0.10},
	IntentEntity:  {"entity": 0.55, "semantic": 0.30, "temporal": 0.05, "causal": 0.10},
	IntentGeneral: {"temporal": 0.25, "semantic": 0.25, "causal": 0.25, "entity": 0.25},
}

type traversalBudget struct{ width, depth, visited int }

var traversalBudgets = map[Intent]traversalBudget{
	IntentWhy:     {width: 15, depth: 5, visited: 500},
	IntentWhen:    {width: 10, depth: 5, visited: 400},
	IntentEntity:  {width: 10, depth: 4, visited: 400},
	IntentGeneral: {width: 10, depth: 4, visited: 500},
}

type rerankWeights struct{ keyword, entity, similarity, graph float64 }

var (
	recallRerankWithVectors    = rerankWeights{keyword: 0.30, entity: 0.15, similarity: 0.35, graph: 0.20}
	recallRerankWithoutVectors = rerankWeights{keyword: 0.45, entity: 0.25, similarity: 0, graph: 0.30}
)

func (index *derivedIndex) newest(n int) []string {
	newer := func(a, b string) int {
		if c := index.meta[b].at.Compare(index.meta[a].at); c != 0 {
			return c
		}
		return compareID(a, b)
	}
	out := make([]string, 0, n+1)
	for _, r := range index.docs {
		if len(out) == n && newer(r.ID, out[n-1]) >= 0 {
			continue
		}
		at, _ := slices.BinarySearchFunc(out, r.ID, newer)
		out = slices.Insert(out, at, r.ID)
		if len(out) > n {
			out = out[:n]
		}
	}
	return out
}

type similarities struct {
	cosines []scored
	at      map[string]int
}

func (s *similarities) of(id string) float64 {
	if s == nil {
		return 0
	}
	at, ok := s.at[id]
	if !ok || at >= len(s.cosines) || s.cosines[at].id != id || !(s.cosines[at].score > 0) {
		return 0
	}
	return s.cosines[at].score
}

func (s *similarities) available() bool {
	if s == nil {
		return false
	}
	for _, c := range s.cosines {
		if !math.IsNaN(c.score) {
			return true
		}
	}
	return false
}

type recallQuery struct {
	intent   Intent
	tokens   map[string]bool
	entities []string
	similar  *similarities
	limit    int
}

func (index *derivedIndex) recall(ctx context.Context, anchors []scored, q recallQuery) ([]string, int, error) {
	best, err := index.traverse(ctx, anchors, q.intent, q.similar)
	if err != nil {
		return nil, 0, err
	}
	ids := make([]string, 0, len(best))
	for id := range best {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	keyword := make(map[string]int, len(best))
	for token := range q.tokens {
		for _, id := range index.words[token] {
			if _, ok := best[id]; ok {
				keyword[id]++
			}
		}
	}
	var entities map[string]bool
	if len(q.entities) > 0 {
		entities = make(map[string]bool, len(q.entities))
		for _, entity := range q.entities {
			entities[strings.ToLower(entity)] = true
		}
	}
	var seenEntities map[string]bool
	candidates := make(map[string]recallSignals, len(best))
	tokDenom := float64(len(q.tokens))
	entDenom := math.Max(1, float64(len(entities)))
	for _, id := range ids {
		signals := recallSignals{similarity: q.similar.of(id), graph: best[id]}
		if len(q.tokens) > 0 {
			signals.keyword = float64(keyword[id]) / tokDenom
		}
		if len(entities) > 0 {
			namedList := index.named[id]
			if len(namedList) > 0 {
				matched := 0
				if seenEntities != nil {
					clear(seenEntities)
				}
				for _, entity := range namedList {
					name := strings.ToLower(entity)
					if entities[name] && (seenEntities == nil || !seenEntities[name]) {
						if seenEntities == nil {
							seenEntities = make(map[string]bool, len(entities))
						}
						seenEntities[name] = true
						matched++
					}
				}
				signals.entity = float64(matched) / entDenom
			}
		}
		candidates[id] = signals
	}
	ranked := rerankRecall(candidates, q.similar.available())
	ranked = ranked[:min(q.limit, len(ranked))]
	if q.intent == IntentWhy {
		ranked = index.causalOrder(ranked)
	}
	isAnchor := make(map[string]bool, len(anchors))
	for _, anchor := range anchors {
		isAnchor[anchor.id] = true
	}
	reached := 0
	for _, id := range ranked {
		if !isAnchor[id] {
			reached++
		}
	}
	return ranked, reached, nil
}

type recallSignals struct{ keyword, entity, similarity, graph float64 }

func rerankRecall(candidates map[string]recallSignals, withVectors bool) []string {
	w := recallRerankWithoutVectors
	if withVectors {
		w = recallRerankWithVectors
	}
	first := true
	var low, high float64
	for _, s := range candidates {
		if first || s.graph < low {
			low = s.graph
		}
		if first || s.graph > high {
			high = s.graph
		}
		first = false
	}
	span := high - low
	if span == 0 {
		span = 1
	}
	hits := make([]scored, 0, len(candidates))
	for id, s := range candidates {
		graph := (s.graph - low) / span
		hits = append(hits, scored{id, w.keyword*s.keyword + w.entity*s.entity + w.similarity*s.similarity + w.graph*graph})
	}
	return rank(hits, len(hits))
}

func (index *derivedIndex) causalOrder(results []string) []string {
	if len(results) <= 1 {
		return results
	}
	position := make(map[string]int, len(results))
	for i, id := range results {
		position[id] = i
	}
	effects := make([][]int, len(results))
	causes := make([]int, len(results))
	for i, id := range results {
		for _, link := range index.links[id] {
			if at, ok := position[link.ID]; ok && link.Type == "causal" {
				effects[i] = append(effects[i], at)
				causes[at]++
			}
		}
	}
	ready := &positionHeap{}
	for i := range results {
		if causes[i] == 0 {
			heap.Push(ready, i)
		}
	}
	ordered := make([]string, 0, len(results))
	placed := make([]bool, len(results))
	for ready.Len() > 0 {
		i := heap.Pop(ready).(int)
		ordered = append(ordered, results[i])
		placed[i] = true
		for _, effect := range effects[i] {
			if causes[effect]--; causes[effect] == 0 {
				heap.Push(ready, effect)
			}
		}
	}
	for i, id := range results {
		if !placed[i] {
			ordered = append(ordered, id)
		}
	}
	return ordered
}

type positionHeap []int

func (h positionHeap) Len() int           { return len(h) }
func (h positionHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h positionHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *positionHeap) Push(x any)        { *h = append(*h, x.(int)) }
func (h *positionHeap) Pop() any {
	old := *h
	item := old[len(old)-1]
	*h = old[:len(old)-1]
	return item
}

type traversal struct {
	links   map[string][]Link
	weights map[string]float64
	similar *similarities
	steps   map[string][]traversalStep
}

type traversalStep struct {
	id, kind string
	delta    float64
}

func (index *derivedIndex) traverse(ctx context.Context, anchors []scored, intent Intent, similar *similarities) (map[string]float64, error) {
	weights, ok := traversalWeights[intent]
	if !ok {
		weights = traversalWeights[IntentGeneral]
	}
	budget, ok := traversalBudgets[intent]
	if !ok {
		budget = traversalBudgets[IntentGeneral]
	}
	t := &traversal{
		links:   index.links,
		weights: weights,
		similar: similar,
		steps:   make(map[string][]traversalStep, len(anchors)*4),
	}
	top := 0.0
	for _, anchor := range anchors {
		top = max(top, anchor.score)
	}
	normalized := func(score float64) float64 {
		if top > 0 {
			return score / top
		}
		return score
	}
	best := make(map[string]float64, len(anchors)*4)
	for _, anchor := range anchors {
		best[anchor.id] = normalized(anchor.score)
	}
	visited := make(map[string]bool, 64)
	for _, anchor := range anchors {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		clear(visited)
		t.beam(anchor.id, normalized(anchor.score), budget, best, visited)
	}
	return best, nil
}

func (t *traversal) beam(start string, score float64, budget traversalBudget, best map[string]float64, visited map[string]bool) {
	visited[start] = true
	total := 1
	current := make([]scored, 1, max(1, budget.width))
	current[0] = scored{start, score}
	next := make([]scored, 0, budget.width*4)
	for depth := 0; depth < budget.depth; depth++ {
		if len(current) == 0 || total >= budget.visited {
			break
		}
		next = next[:0]
		for _, node := range current {
			if total >= budget.visited {
				break
			}
			for _, step := range t.stepsFrom(node.id) {
				if total >= budget.visited {
					break
				}
				reached := node.score + step.delta
				if old, ok := best[step.id]; !ok || reached > old {
					best[step.id] = reached
				}
				if !visited[step.id] {
					visited[step.id] = true
					total++
					next = append(next, scored{step.id, reached})
				}
			}
		}
		if len(next) > budget.width {
			next = topScores(next, budget.width)
		}
		slices.SortFunc(next, compareScore)
		current = append(current[:0], next...)
	}
}

func (t *traversal) stepsFrom(id string) []traversalStep {
	if steps, ok := t.steps[id]; ok {
		return steps
	}
	links := t.links[id]
	if len(links) == 0 {
		t.steps[id] = nil
		return nil
	}
	steps := make([]traversalStep, 0, len(links))
	for _, link := range links {
		weight, ok := t.weights[link.Type]
		if !ok {
			continue
		}
		delta := traversalStructural * weight * link.Weight
		if similarity := t.similar.of(link.ID); similarity > 0 {
			delta += traversalSemantic * similarity
		}
		steps = append(steps, traversalStep{id: link.ID, kind: link.Type, delta: delta})
	}
	slices.SortFunc(steps, func(a, b traversalStep) int {
		if a.delta != b.delta {
			if a.delta > b.delta {
				return -1
			}
			return 1
		}
		if c := compareID(a.id, b.id); c != 0 {
			return c
		}
		return strings.Compare(a.kind, b.kind)
	})
	t.steps[id] = steps
	return steps
}
