package store

import (
	"encoding/json"
	"slices"
)

func (index *derivedIndex) related(seeds []string, intent Intent, supersedes bool, limit int) []string {
	scores := make(map[string]int, min(limit, 64))
	for rank, id := range seeds[:min(20, len(seeds))] {
		added := 0
		links := index.links[id]
		if supersedes && len(index.replacements[id]) > 0 {
			links = append(append([]Link(nil), links...), index.replacements[id]...)
		}
		for _, link := range links {
			if (link.Type == "supersedes") != supersedes || !supersedes && !relationForIntent(link.Type, intent) {
				continue
			}
			scores[link.ID] += int(link.Weight*1000) + 20 - rank
			added++
			if added == 5 || len(scores) >= limit {
				break
			}
		}
		if len(scores) >= limit {
			break
		}
	}
	return orderedScores(scores)
}

func relationForIntent(kind string, intent Intent) bool {
	switch intent {
	case IntentWhy:
		return kind == "causal" || kind == "entity"
	case IntentWhen:
		return kind == "temporal" || kind == "entity"
	case IntentEntity:
		return kind == "entity" || kind == "semantic"
	default:
		return kind == "entity" || kind == "causal"
	}
}

func (index *derivedIndex) byTime(seeds []string, input map[string]json.RawMessage) []string {
	ids := append([]string(nil), seeds...)
	if len(ids) == 0 && (input["since"] != nil || input["until"] != nil) {
		ids = make([]string, len(index.docs))
		for i, r := range index.docs {
			ids[i] = r.ID
		}
	}
	order := stringValue(input["timeOrder"])
	if order != "" {
		oldest := order == "oldest"
		slices.SortStableFunc(ids, func(a, b string) int {
			if oldest {
				return index.meta[a].at.Compare(index.meta[b].at)
			}
			return index.meta[b].at.Compare(index.meta[a].at)
		})
	}
	return ids
}

func (index *derivedIndex) demoteSuperseded(ids []string) {
	if len(ids) <= 1 {
		return
	}
	var stale map[string]bool
	for _, id := range ids {
		for _, link := range index.links[id] {
			if link.Type == "supersedes" && link.authoritative {
				if stale == nil {
					stale = make(map[string]bool, 8)
				}
				stale[link.ID] = true
			}
		}
	}
	if len(stale) == 0 {
		return
	}
	slices.SortStableFunc(ids, func(a, b string) int {
		sa, sb := stale[a], stale[b]
		if sa == sb {
			return 0
		}
		if sa {
			return 1
		}
		return -1
	})
}
