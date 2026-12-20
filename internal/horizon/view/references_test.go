package view

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func TestComposeSharedWitnessCAS(t *testing.T) {
	dir := t.TempDir()
	raw, err := store.OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	v, err := OpenViews(raw, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	ctx := context.Background()
	text := strings.Repeat("a", 120)
	record := store.RecordValue{ID: "c", Kind: "memory-record", Title: "record", Content: text, Scope: "global", State: "active", Version: 1, Signals: 1, CreatedAt: "2026-10-19T00:00:00Z", UpdatedAt: "2026-10-19T00:00:00Z", History: []any{}, Data: map[string]any{"sourceId": "s", "source": "session://example", "role": "user", "documentID": "doc", "start": 10, "end": 120}}
	doc := record
	doc.ID, doc.Kind, doc.State = "doc", "memory-document", "archived"
	doc.Data = map[string]any{"sourceId": "s", "source": "session://example", "role": "user"}
	record.Content = text[10:]
	if _, err := raw.Put(ctx, store.PutRequest{Upsert: []store.Upsert{store.EncodeRecord(doc, ""), store.EncodeRecord(record, record.Content)}}); err != nil {
		t.Fatal(err)
	}
	const sha = "0123456789abcdef0123456789abcdef"
	_, err = raw.WriteDB().ExecContext(ctx, `INSERT INTO hz_records(record_id,source_id,content_hash,consolidated) VALUES('r','s','0123456789abcdef0123456789abcdef',1);
 INSERT OR REPLACE INTO hz_chunks(chunk_id,record_id,start_byte,end_byte) VALUES('c','r',10,120);
 INSERT INTO hz_evidence VALUES('thread','T1','c');`)
	if err != nil {
		t.Fatal(err)
	}
	save := func(c Composition) (Composition, error) {
		return v.Compose(ctx, c, "policy", false, func(ViewSpec) string { return "signature" })
	}
	c := Composition{ID: "question-one", Task: "issue", Evidence: []Witness{{Thread: "T1", Chunk: "c", Hash: sha, Start: 12, End: 57}}}
	one, err := save(c)
	if err != nil || one.Revision == "" || one.Generation < 1 {
		t.Fatal(one, err)
	}
	retry, err := save(c)
	if err != nil || one.Generation != retry.Generation || one.Revision != retry.Revision {
		t.Fatal(retry, err)
	}
	c.ID = "question-two"
	if _, err := save(c); err != nil {
		t.Fatal(err)
	}
	c.ID = one.ID
	c.Evidence[0].Start = 18
	if _, err := save(c); !errors.Is(err, ErrViewConflict) {
		t.Fatal("overwrote existing definition", err)
	}
	c.Revision = one.Revision
	two, err := save(c)
	if err != nil || two.Generation <= one.Generation {
		t.Fatal(two, err)
	}
	for _, bad := range []Witness{{"T1", "c", sha, 6, 29}, {"T1", "c", sha, 10, 121}, {"T1", "c", strings.Repeat("f", 32), 12, 33}, {"T2", "c", sha, 12, 33}} {
		c.Evidence = []Witness{bad}
		c.Revision = two.Revision
		if _, err := save(c); err == nil {
			t.Fatal("accepted unrelated or invalid witness", bad)
		}
	}
	saved, err := v.Composition(ctx, one.ID)
	if err != nil || saved.Generation != two.Generation || saved.Evidence[0].Start != 18 {
		t.Fatal(saved, err)
	}
}
