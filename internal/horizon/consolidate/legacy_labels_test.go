package consolidate

import (
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
	"testing"
)

func TestLegacyLabelsAreIgnoredAndCitationsRequired(t *testing.T) {
	var m store.TimelineMemory
	batch := []store.PendingRecord{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}}
	reply := `{"events":[{"thread":"new: copy","goal":"brochure","text":"first","records":["r0"]},{"thread":"new: copy","text":"correction","records":["r1"]},{"thread":"new: print","goal":"brochure","text":"proof","records":["r2"]},{"thread":"new: copy","goal":"poster","text":"other","records":["r3"]},{"thread":"new: invalid","goal":"bad","text":"bad","records":["r3","r99"]}]}`
	if err := applyReplyWith(&m, batch, reply, true, "untitled"); err != nil {
		t.Fatal(err)
	}
	if len(m.Threads) != 2 || len(m.Events) != 4 || m.Events[1].Thread != m.Events[0].Thread || m.Events[3].Thread != m.Events[0].Thread {
		t.Fatal(m)
	}
	e := &Engine{Config: &Config{LinkCandidates: 8}}
	state := store.EmptyTimelineState()
	linked, _, err := e.newLinker().link(t.Context(), &state, m, &ConsolidateResult{})
	if err != nil {
		t.Fatal(err)
	}
	if len(linked.Threads) != 2 {
		t.Fatal(linked.Threads)
	}
}
func TestSessionImportClockIsNotEvidence(t *testing.T) {
	r := store.RecordValue{CreatedAt: "2026-01-01T10:00:00Z", Data: map[string]any{"source": map[string]any{"locator": "session://host/original"}}}
	if at := extractRecordEventAt(r); at != "" {
		t.Fatal(at)
	}
}
