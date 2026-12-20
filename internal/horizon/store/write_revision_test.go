package store

import (
	"context"
	"testing"
)

func TestHeadsExposeWriteRevisionIndependentlyOfVersionIdentity(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	first, err := s.Put(ctx, PutRequest{Upsert: []Upsert{sample("a", "one"), sample("b", "two")}})
	if err != nil {
		t.Fatal(err)
	}
	_, before, err := s.Heads(ctx, first, Scope{})
	if err != nil || len(before) != 2 {
		t.Fatal(before, err)
	}
	if before[0].Version == before[1].Version || before[0].WriteRevision != before[1].WriteRevision || before[0].WriteRevision <= 0 {
		t.Fatalf("batch age and immutable version identity conflated: %+v", before)
	}
	if _, err = s.Put(ctx, PutRequest{Upsert: []Upsert{sample("a", "updated")}}); err != nil {
		t.Fatal(err)
	}
	_, current, err := s.Heads(ctx, "", Scope{})
	if err != nil || len(current) != 2 {
		t.Fatal(current, err)
	}
	if current[0].WriteRevision <= current[1].WriteRevision || current[0].Version == before[0].Version {
		t.Fatal(current, before)
	}
	_, pinned, err := s.Heads(ctx, first, Scope{})
	if err != nil || len(pinned) != 2 || pinned[0] != before[0] || pinned[1] != before[1] {
		t.Fatal(pinned, before, err)
	}
}
