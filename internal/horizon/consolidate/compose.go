package consolidate

import (
	"cmp"
	"slices"

	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func normalizeMemory(m store.TimelineMemory) store.TimelineMemory {
	out := cloneMemory(m)
	if out.Threads == nil {
		out.Threads = []store.Thread{}
	}
	if out.Events == nil {
		out.Events = []store.Event{}
	}
	if out.Facts == nil {
		out.Facts = map[string][]store.FactValue{}
	}
	if out.FactOrder == nil {
		out.FactOrder = []string{}
	}
	if out.Directives == nil {
		out.Directives = []store.Directive{}
	}
	return out
}

func compareDates(a, b string) int {
	if a == "" && b == "" {
		return 0
	}
	if a == "" {
		return 1
	}
	if b == "" {
		return -1
	}
	return cmp.Compare(a, b)
}

func sortAndDedupMemory(m store.TimelineMemory) store.TimelineMemory {
	out := normalizeMemory(m)
	slices.SortStableFunc(out.Events, func(a, b store.Event) int {
		return compareDates(a.Date, b.Date)
	})
	for _, key := range out.FactOrder {
		vals := out.Facts[key]
		deduped := make([]store.FactValue, 0, len(vals))
		hasDistinct := false
		firstVal := ""
		for _, v := range vals {
			if firstVal == "" {
				firstVal = v.Value
			} else if v.Value != firstVal {
				hasDistinct = true
			}
			idx := slices.IndexFunc(deduped, func(old store.FactValue) bool {
				return old.Value == v.Value && old.Date == v.Date && old.WithdrawalTarget() == v.WithdrawalTarget() && slices.Equal(old.Records, v.Records)
			})
			if idx >= 0 {
				deduped[idx].Conflict = deduped[idx].Conflict || v.Conflict
				continue
			}
			deduped = append(deduped, v)
		}
		if hasDistinct {
			anyConflict := slices.ContainsFunc(deduped, func(v store.FactValue) bool { return v.Conflict })
			if anyConflict && len(deduped) > 1 {
				for i := range deduped {
					if i > 0 {
						deduped[i].Conflict = true
					}
				}
			}
		}
		slices.SortStableFunc(deduped, func(a, b store.FactValue) int {
			return compareDates(a.Date, b.Date)
		})
		out.Facts[key] = deduped
	}
	return out
}
