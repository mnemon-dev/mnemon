package store

import (
	"errors"
	"testing"
)

func TestPositionRepairRequeuesOnlyPendingVersions(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ov, err := OpenOverlay(OverlayPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ov.Close()
	const src = "inbox"
	_, err = st.RegisterSource(ctx, ov, RegisterSourceRequest{SourceSpec: SourceSpec{ID: src, Writes: "replace", Consolidation: "background"}})
	if err != nil {
		t.Fatal(err)
	}

	req := PutSourceDocumentRequest{SourceID: src, ID: "m1", Locator: "session://test/demo#assistant/m1", Role: "assistant", Content: "发版待定。"}
	first, err := st.PutSourceDocument(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	prev, heads, err := st.Heads(ctx, "", Scope{})
	if err != nil || len(heads) != 1 {
		t.Fatalf("heads %v, %v", heads, err)
	}
	state := EmptyTimelineState()
	state.Pending = []PendingRecord{{ID: heads[0].ID, Version: heads[0].Version, SourceID: src}}
	if _, err = ov.SaveTimelines(ctx, Scope{}, "", state); err != nil {
		t.Fatal(err)
	}

	req.Position = &SessionPosition{Session: "s", Turn: "q", Ordinal: 2}
	req.IfVersion = first.Version
	req.Locator = "session://test/other"
	req.ForceReplace = true
	if _, err := st.PutSourceDocument(ctx, req); !errors.Is(err, ErrSourceConflict) {
		t.Fatalf("changed locator: %v", err)
	}
	req.Locator = first.Locator
	req.ForceReplace = false
	fixed, err := st.PutSourceDocument(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if fixed.Position == nil || *fixed.Position != *req.Position || fixed.Generation != first.Generation || fixed.Records[0].ID != heads[0].ID {
		t.Fatalf("repair changed identity: %+v", fixed)
	}
	original, err := st.GetSourceDocumentAt(ctx, prev, src, req.ID)
	if err != nil || original.Position != nil || original.Records[0] != first.Records[0] || original.Version != first.Version {
		t.Fatalf("lost prior revision: %+v, %v", original, err)
	}
	current, heads, err := st.Heads(ctx, "", Scope{})
	if err != nil {
		t.Fatal(err)
	}
	state, _, err = ov.LoadTimelines(ctx, Scope{})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := st.SourceWorkForTargets(ctx, current, heads, &state, nil)
	if err != nil || len(state.Pending) != 0 || len(fresh) != 1 || fresh[0].ID != fixed.Records[0].ID {
		t.Fatalf("stale pending %v, fresh %v, error %v", state.Pending, fresh, err)
	}
}

func TestPositionRepairRejectsSettledDocumentAtomically(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ov, err := OpenOverlay(OverlayPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ov.Close()
	_, err = st.RegisterSource(ctx, ov, RegisterSourceRequest{SourceSpec: SourceSpec{ID: "inbox", Writes: "replace", Consolidation: "manual"}})
	if err != nil {
		t.Fatal(err)
	}
	req := PutSourceDocumentRequest{SourceID: "inbox", ID: "done", Role: "user", Content: "请保留版本。"}
	doc, err := st.PutSourceDocument(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	rev, heads, err := st.Heads(ctx, "", Scope{})
	if err != nil || len(heads) != 1 {
		t.Fatalf("heads: %v, %v", heads, err)
	}
	state := EmptyTimelineState()
	state.CompleteSourceBatch([]PendingRecord{{ID: heads[0].ID, Version: heads[0].Version, SourceID: "inbox"}}, false)
	if _, err = ov.SaveTimelines(ctx, Scope{}, "", state); err != nil {
		t.Fatal(err)
	}
	req.Position = &SessionPosition{Session: "s", Ordinal: 1}
	if _, err = st.PutSourceDocument(ctx, req); !errors.Is(err, ErrSourceConflict) {
		t.Fatalf("single settled repair: %v", err)
	}
	if _, err = st.SyncSourceDocuments(ctx, ov, SyncSourceRequest{SourceID: "inbox", Upserts: []PutSourceDocumentRequest{{ID: "extra", Content: "new"}, req}}); !errors.Is(err, ErrSourceConflict) {
		t.Fatalf("settled batch: %v", err)
	}
	if _, err = st.GetSourceDocument(ctx, "inbox", "extra"); !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("partial batch: %v", err)
	}
	after, err := st.GetSourceDocument(ctx, "inbox", "done")
	if err != nil || after.Version != doc.Version || after.Position != nil {
		t.Fatalf("settled doc changed: %+v, %v", after, err)
	}
	cur, _, err := st.Heads(ctx, "", Scope{})
	if err != nil || cur != rev {
		t.Fatalf("unexpected revision %q -> %q: %v", rev, cur, err)
	}
}
