package store

import (
	"context"
	"database/sql"
	"slices"
	"testing"
)

func TestEvidenceOrderIndependentOfArrival(t *testing.T) {
	times := map[string]string{"a": "2026-04-25T08:01:02.06+08:00", "b": "2026-04-25T00:01:02.062Z", "c": "2026-04-25T01:01:02.063+01:00"}
	for _, order := range []string{"abc", "acb", "bac", "bca", "cab", "cba"} {
		s := EmptyTimelineState()
		for i, x := range order {
			id := string(x)
			s.CompleteSourceBatch([]PendingRecord{{ID: id, SourceID: "source" + id, Version: int64(i + 1), EventAt: times[id]}}, false)
			refs := []string{id}
			s.Memory.Events = append(s.Memory.Events, Event{Thread: "T1", Text: id, Records: refs})
			s.Memory.Directives = append(s.Memory.Directives, Directive{Text: id, Records: refs})
			s.Memory.Facts["k"] = append(s.Memory.Facts["k"], FactValue{Value: id, Records: refs, Date: "2026-04-25"})
			s.OrderByEvidence()
		}
		got := s.Memory.Facts["k"]
		if got[CurrentFactIndex(got)].Value != "c" || s.Memory.Events[2].Text != "c" || s.Memory.Directives[2].Text != "c" || len(s.SourceProcessed) != 3 {
			t.Fatal(order, s.Memory)
		}
		if resolveFactOriginTime(FactValue{Records: []string{"b", "a"}}, times) != times["b"] {
			t.Fatal("offset or fractional comparison")
		}
	}
}
func TestGroundedWithdrawalAndAmbiguousClocks(t *testing.T) {
	yes := true
	times := map[string]string{"a": "2026-12-01T00:00:00Z", "b": "2026-12-02T00:00:00Z", "c": "2026-12-03T00:00:00Z", "d": "2026-12-03T08:00:00+08:00", "unknown": ""}
	f := func(id, value string) FactValue { return FactValue{Value: value, Records: []string{id}} }
	withdrawn := f("b", "old")
	withdrawn.Withdrawn = &yes
	a := orderedFactValues([]FactValue{f("c", "old"), withdrawn, f("a", "old")}, times)
	if CurrentFactIndex(a) != 2 {
		t.Fatalf("later re-adoption lost: %+v", a)
	}
	un := f("unknown", "import")
	un.Date = "2099-01-01"
	vs := []FactValue{f("d", "different"), un, f("c", "new")}
	for range 2 {
		chain := orderedFactValues(vs, times)
		if chain[0].Value != "import" || !chain[1].Conflict || !chain[2].Conflict || chain[2].Value != "different" {
			t.Fatal(chain)
		}
		slices.Reverse(vs)
	}
}
func TestThreadSchemaUpgradePreservesLegacyRows(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("CREATE TABLE hz_threads(thread_id TEXT PRIMARY KEY,workspace_id TEXT,title TEXT,status TEXT,updated_at TEXT);INSERT INTO hz_threads VALUES ('T3','w','old','active','2026')"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = ensureHzViewsSchemaTx(ctx, tx); err != nil {
			t.Fatal(err)
		}
	}
	var a string
	if err := tx.QueryRow("SELECT title FROM hz_threads WHERE thread_id='T3'").Scan(&a); err != nil || a != "old" {
		t.Fatal(err, a)
	}
}
func TestMissingSessionTimeAndTieOrdering(t *testing.T) {
	s := EmptyTimelineState()
	s.CompleteSourceBatch([]PendingRecord{{ID: "u", SourceID: "a"}, {ID: "2", SourceID: "b", EventAt: "2026-04-25T09:00:00+08:00"}, {ID: "1", SourceID: "a", EventAt: "2026-04-25T01:00:00Z"}}, false)
	s.Memory.Events = []Event{{Text: "second", Records: []string{"2"}}, {Text: "first", Records: []string{"1"}}, {Text: "unknown", Records: []string{"u"}}}
	s.Memory.Facts["k"] = []FactValue{{Value: "import", Date: "2099-01-01", Records: []string{"u"}}}
	s.OrderByEvidence()
	if !s.Memory.Facts["k"][0].Conflict || s.Memory.Events[0].Text != "unknown" || s.Memory.Events[1].Text != "first" {
		t.Fatal(s.Memory)
	}
	d := Directive{Date: "2099-01-01", Records: []string{"u"}}
	if ts := resolveDirectiveOriginTime(d, map[string]string{"u": ""}, "import"); ts != "" {
		t.Fatal(ts)
	}
}
