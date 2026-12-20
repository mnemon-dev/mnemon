package store

import (
	"encoding/json"
	"strconv"
	"testing"
)

func TestClaimIdentityLateInsertAndRestart(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	open := func() *Overlay {
		o, err := OpenOverlay(OverlayPath(dir), false)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	state := EmptyTimelineState()
	state.Memory.FactOrder = []string{"plan"}
	var first, event, token string
	for _, day := range []string{"2", "1", "3"} {
		at := "2026-01-0" + day + "T12:00:00Z"
		state.CompleteSourceBatch([]PendingRecord{{ID: day, SourceID: "session", Version: 1, EventAt: at}}, false)
		refs := []string{day}
		state.Memory.Events = append(state.Memory.Events, Event{Thread: "T1", Text: day, Date: at, Records: refs})
		state.Memory.Facts["plan"] = append(state.Memory.Facts["plan"], FactValue{Value: day, Date: at, Records: refs})
		state.OrderByEvidence()
		o := open()
		token, err = o.SaveTimelines(ctx, Scope{}, token, state)
		if err != nil {
			t.Fatal(err)
		}
		o.Close()
		o = open()
		var stored string
		state, stored, err = o.LoadTimelines(ctx, Scope{})
		if err != nil || stored != token {
			t.Fatal(err)
		}
		o.Close()
		for i, v := range state.Memory.Facts["plan"] {
			if v.FactID == "" {
				t.Fatal(v)
			}
			if day == "2" {
				first, event = v.FactID, state.Memory.Events[i].EventID
			}
			if (v.Value == "2") != (first == v.FactID) || (v.Value == "2") != (event == state.Memory.Events[i].EventID) {
				t.Fatal(day, v)
			}
		}
	}
	o := open()
	defer o.Close()
	original := state.Memory.Facts["plan"][0]
	state.Memory.Facts["plan"][0].Value = "reassigned"
	if _, err = o.SaveTimelines(ctx, Scope{}, token, state); err == nil {
		t.Fatal("changed value reused ID")
	}
	state.Memory.Facts["plan"][0] = original
	state.Memory.Facts["plan"][0].Records = []string{"3"}
	if _, err = o.SaveTimelines(ctx, Scope{}, token, state); err == nil {
		t.Fatal("disjoint evidence reused ID")
	}
	state.Memory.Facts["plan"][0] = original
	state.Memory.Events[1].EventID = state.Memory.Events[0].EventID
	if _, err = o.SaveTimelines(ctx, Scope{}, token, state); err == nil {
		t.Fatal("duplicate ID accepted")
	}
	if after, err := o.LoadTimelineToken(ctx, Scope{}); err != nil || after != token {
		t.Fatal("failed write changed timeline")
	}
	var target string
	if err := db.readDB().QueryRow("SELECT supersedes_fact_id FROM hz_facts WHERE fact_id=?", first).Scan(&target); err != nil || target != state.Memory.Facts["plan"][0].FactID {
		t.Fatal(target, err)
	}
}

func TestClaimIdentityMultipleClaimsAndScope(t *testing.T) {
	s := EmptyTimelineState()
	s.Memory.FactOrder = []string{"A", "B"}
	for _, k := range s.Memory.FactOrder {
		s.Memory.Facts[k] = []FactValue{{Records: []string{"r"}, Value: "same"}}
	}
	if err := s.BindIdentities(Scope{}, ""); err != nil {
		t.Fatal(err)
	}
	a, b := s.Memory.Facts["A"][0], s.Memory.Facts["B"][0]
	if a.FactID == b.FactID {
		t.Fatal("shared source conflated subjects")
	}
	a.Records = append(a.Records, "another")

	s.Memory.Facts["B"] = append(s.Memory.Facts["B"], a)
	delete(s.Memory.Facts, "A")
	s.Memory.FactOrder = []string{"B"}
	if err := s.BindIdentities(Scope{}, "token"); err != nil {
		t.Fatal(err)
	}
	if v := s.Memory.Facts["B"][1]; v.FactID != a.FactID {
		t.Fatal("lost original binding")
	}
	ws := "other"
	if err := s.BindIdentities(Scope{WorkspaceID: &ws}, "token"); err == nil {
		t.Fatal("foreign scope")
	}
}

// Old databases use timeline position for events and projected chain
// position for facts. The chain need not have the same order as the payload.
func TestAdoptLegacyTimelineIdentities(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	o, err := OpenOverlay(OverlayPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	s := EmptyTimelineState()
	s.Memory.Events = []Event{{Text: "B", Thread: "T1", Records: []string{"b"}}, {Text: "A", Thread: "T1", Records: []string{"a"}}}
	s.Memory.FactOrder = []string{"x"}
	s.Memory.Facts["x"] = []FactValue{{Value: "same", Records: []string{"b"}}, {Value: "same", Records: []string{"a"}}}
	ws := hzWorkspaceIDForScope(Scope{})
	seeded := EmptyTimelineState()
	seeded.Memory = s.Memory
	if err := seeded.BindIdentities(Scope{}, ""); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		seeded.Memory.Events[i].EventID = ws + ":ev:" + strconv.Itoa(i)
		seeded.Memory.Facts["x"][i].FactID = ws + ":fact:x#" + strconv.Itoa(1-i)
	}
	if _, err = o.SaveTimelines(ctx, Scope{}, "", seeded); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	token := reference("timelines", string(raw)).Hash
	if _, err = o.db.ExecContext(ctx, "UPDATE timelines SET payload=?,token=?", string(raw), token); err != nil {
		t.Fatal(err)
	}
	got, prior, err := o.LoadTimelines(ctx, Scope{})
	if err != nil || prior != token {
		t.Fatal(err)
	}
	for _, e := range got.Memory.Events {
		if e.EventID != map[string]string{"A": ws + ":ev:1", "B": ws + ":ev:0"}[e.Text] {
			t.Fatal(e)
		}
	}
	for _, v := range got.Memory.Facts["x"] {
		if v.FactID != map[string]string{"a": ws + ":fact:x#0", "b": ws + ":fact:x#1"}[v.Records[0]] {
			t.Fatal(v)
		}
	}
	if actual, err := o.LoadTimelineToken(ctx, Scope{}); err != nil || actual != token {
		t.Fatal("migration wrote on read")
	}
	if _, err = o.SaveTimelines(ctx, Scope{}, prior, got); err != nil {
		t.Fatal(err)
	}
}
