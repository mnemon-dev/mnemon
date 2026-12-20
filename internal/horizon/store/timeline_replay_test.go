package store

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestReplayKeepsRetiredThreadIDsAcrossProjectionAndReload(t *testing.T) {
	s := EmptyTimelineState()
	s.CompleteSourceBatch([]PendingRecord{
		{ID: "a", SourceID: "one", Version: 1, EventAt: "2026-12-18T07:59:59.500+08:00"},
		{ID: "b", SourceID: "one", Version: 2, EventAt: "2026-12-18T00:00:00.001Z"},
		{ID: "c", SourceID: "two", Version: 3, EventAt: "2026-12-18T00:01:00Z"},
	}, false)
	s.Memory = TimelineMemory{Threads: []Thread{{ID: "T9"}, {ID: "T142"}, {ID: "T11"}}, Events: []Event{
		{Thread: "T9", Records: []string{"a"}}, {Thread: "T142", Records: []string{"b"}}, {Thread: "T11", Records: []string{"c"}},
	}}
	projected := ProjectTimelineMemory(s.Memory, map[string]bool{"a": true, "c": true}, true)
	if id := projected.AllocateThreadID(); id != "T143" {
		t.Fatalf("projection reused a retired slot: %s", id)
	}
	got := s.CompactRetroactiveOverlap("one", "2026-12-18T08:00:00+08:00")
	if !slices.Equal(got, []string{"b"}) || len(s.SourceProcessed) != 2 || len(s.Memory.Events) != 2 {
		t.Fatalf("wrong overlap %v %+v", got, s)
	}
	raw, err := json.Marshal(s.Memory)
	if err != nil {
		t.Fatal(err)
	}
	var reopened TimelineMemory
	if err := json.Unmarshal(raw, &reopened); err != nil {
		t.Fatal(err)
	}
	if id := reopened.AllocateThreadID(); id != "T143" {
		t.Fatalf("reopening reused a retired slot: %s", id)
	}
	if CompareEventAt("2026-12-18T08:00:00+08:00", "2026-12-18T00:00:00.000Z") != 0 {
		t.Fatal("equal instants are not equal")
	}
}
