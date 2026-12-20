package consolidate

import (
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
	"testing"
)

func TestReplayExtractionReusesOnlyIdenticalEvidence(t *testing.T) {
	batch := []store.PendingRecord{{ID: "a", Text: "inserted"}, {ID: "b", Text: "original", Checkpoint: 12, BatchStart: true, Version: 15, SourceID: "s"}}
	if got := nextBatch(batch, 2000, false); len(got) != 1 || cap(got) != 1 || got[0].ID != "a" {
		t.Fatalf("shifted boundary %v", got)
	}
	if got := nextBatch(batch[1:], 2000, false); len(got) != 0 {
		t.Fatal("empty batch at boundary")
	}
	spec := foldSpec{prompt: func(m store.TimelineMemory, b []store.PendingRecord) string { return batchSection("input", b) }}
	key := func(b store.PendingRecord) string {
		return extractionKeyWithModel(spec, "model", false, []store.PendingRecord{b})
	}
	old := extractionKeyWithModel(spec, "model", false, batch[1:])
	if batch[1].Checkpoint != 12 || !batch[1].BatchStart {
		t.Fatal("cache mutated progress")
	}
	base := batch[1]
	base.BatchStart = false
	base.Checkpoint = 200
	if key(base) != old {
		t.Fatal("requeued input cannot reuse its extraction")
	}
	for _, change := range []func(*store.PendingRecord){
		func(b *store.PendingRecord) { b.Text += "!" }, func(b *store.PendingRecord) { b.Version++ },
		func(b *store.PendingRecord) { b.SourceID = "t" }, func(b *store.PendingRecord) { b.EventAt = "2026-12-18" },
	} {
		b := base
		change(&b)
		if key(b) == old {
			t.Fatalf("reused different evidence %+v", b)
		}
	}
	if old == extractionKeyWithModel(spec, "other", false, batch[1:]) {
		t.Fatal("cache leaked across models")
	}
}
