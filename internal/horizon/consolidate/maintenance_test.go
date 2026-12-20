package consolidate

import (
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func TestMaintainScopedEvidence(t *testing.T) {
	s := store.EmptyTimelineState()
	hash := strings.Repeat("c", 64)
	r := func(doc, id string, a, b int) store.PendingRecord {
		return store.PendingRecord{ID: id, SourceID: "s", ExplicitEventAt: true, EventAt: "2026-12-01T01:00:00Z", Span: &store.MessageSpan{Message: store.SourceDocumentIdentity("s", doc), SHA256: hash, Start: a, End: b}}
	}
	s.Pending = []store.PendingRecord{r("d", "one", 0, 5), r("d", "two", 5, 10), r("e", "other", 0, 2)}
	s.Memory.Threads = []store.Thread{{ID: "T5", Title: "before", OriginRecord: "founder"}}
	plan := Maintenance{Evidence: []Witness{{"s", "d", hash, 2, 9}}, Changes: []Change{
		{Kind: "event", Thread: "new:1", Title: "new", Text: "first", Evidence: []int{0}},
		{Kind: "event", Thread: "T5", Title: "before", Text: "linked", Evidence: []int{0}},
		{Kind: "fact", Thread: "new:1", Key: "topic · fact", Text: "result", Evidence: []int{0}},
	}}
	for _, mutate := range []func(*Maintenance){
		func(p *Maintenance) { p.Evidence[0].Source = "unknown" },
		func(p *Maintenance) { p.Evidence[0].Hash = strings.Repeat("a", 64) },
		func(p *Maintenance) { p.Evidence[0].End = 13 },
		func(p *Maintenance) { p.Changes[1].Evidence = []int{2} },
		func(p *Maintenance) { p.Changes[1].Title = "other" },
		func(p *Maintenance) { p.Changes[1].Thread = "T99" },
		func(p *Maintenance) { p.Changes[1].Kind = "sql" },
	} {
		x := Maintenance{append([]Witness{}, plan.Evidence...), append([]Change{}, plan.Changes...)}
		mutate(&x)
		if _, err := applyMaintenance(&s, s.Pending, &x); err == nil {
			t.Fatal("accepted invalid reference")
		}
		if len(s.Memory.Events) != 0 || len(s.Memory.Threads) != 1 || len(s.Pending) != 3 {
			t.Fatal("failed script partially applied")
		}
	}
	ids, err := applyMaintenance(&s, s.Pending, &plan)
	if err != nil || ids["new:1"] != "T6" || ids["T5"] != "T5" || len(s.Pending) != 1 || s.Pending[0].ID != "other" {
		t.Fatalf("identity/pending %+v %v", ids, err)
	}
	if s.Memory.Threads[0].OriginRecord != "founder" || len(s.Memory.Events) != 2 || len(s.Memory.Facts) != 1 || len(s.Memory.Events[0].Records) != 2 {
		t.Fatal("wrong binding")
	}
	if _, err := applyMaintenance(&s, s.Pending, &plan); err == nil {
		t.Fatal("already settled evidence reused as fresh")
	}
}
