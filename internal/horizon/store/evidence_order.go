package store

import "slices"

// OrderByEvidence gives the next link step the same history as the SQL
// projection. Neither arrival version nor the day in an extraction is an
// adequate ordering of session evidence. Leave the legacy unscoped path alone.
func (s *TimelineState) OrderByEvidence() {
	if len(s.SourceProcessed) == 0 {
		return
	}
	origins := make(map[string]string, len(s.SourceProcessed))
	for id, p := range s.SourceProcessed {
		if !p.Failed {
			origins[id] = p.EventAt
		}
	}
	m := &s.Memory
	for key, values := range m.Facts {
		if len(values) > 1 || len(values) == 1 && missingClock(values[0], origins) {
			m.Facts[key] = orderedFactValues(values, origins)
		}
	}
	orderEvidence(m.Events, origins, func(e Event) []string { return e.Records })
	orderEvidence(m.Directives, origins, func(d Directive) []string { return d.Records })
}

func orderEvidence[T any](items []T, origins map[string]string, refs func(T) []string) {
	stamp := func(item T) string {
		return resolveFactOriginTime(FactValue{Records: refs(item)}, origins)
	}
	compare := func(a, b T) int {
		if c := CompareEventAt(stamp(a), stamp(b)); c != 0 {
			return c
		}
		return slices.Compare(refs(a), refs(b))
	}
	if !slices.IsSortedFunc(items, compare) {
		slices.SortStableFunc(items, compare)
	}
}

func hasEvidenceClock(v FactValue, origins map[string]string) bool {
	for _, id := range v.Records {
		if _, ok := origins[id]; ok {
			return true
		}
	}
	return false
}

func missingClock(v FactValue, origins map[string]string) bool {
	return hasEvidenceClock(v, origins) && resolveFactOriginTime(v, origins) == ""
}
