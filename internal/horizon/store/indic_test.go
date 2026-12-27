package store

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

func TestIndicSearchTokens(t *testing.T) {
	text := "া বাংলা ভাষা। काली बिल्ली! १२৩ \ufe0f cedar 玄鲸"
	want := []string{"বাংলা", "ভাষা", "काली", "बिल्ली", "१२", "৩", "cedar", "玄鲸"}
	slices.Sort(want)
	got := Tokens(text)
	var visited []string
	n := visitLexicalTokensUnordered(text, false, func(token string) { visited = append(visited, token) })
	slices.Sort(got)
	slices.Sort(visited)
	if !slices.Equal(got, want) || !slices.Equal(visited, want) || n != len(want) {
		t.Fatalf("tokens %q, visited %q, count %d, want %q", got, visited, n, want)
	}
}

func TestIndicLexicalUpgrade(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	bn, hi := sample("bn", "বাংলা ভাষা"), sample("hi", "काली बिल्ली")
	bn.SearchText, hi.SearchText = bn.VectorText, hi.VectorText
	rev, err := s.Put(ctx, PutRequest{Upsert: []Upsert{bn, hi, sample("en", "cedar"), sample("han", "玄鲸")}})
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.Get(ctx, GetRequest{})
	if err != nil {
		t.Fatal(err)
	}
	checkIndicSearch(t, s, rev)
	if err = s.buildLexical(ctx); err != nil {
		t.Fatal(err)
	}
	checkIndicSearch(t, s, rev)
	// Simulate a v1 index whose high water mark covers even the empty postings.
	if _, err = s.db.Exec(`
UPDATE meta SET value='ts-v1' WHERE key='tokenizer';
UPDATE lexical_documents SET tokens='',token_count=0
WHERE version_id IN (SELECT rowid FROM record_versions WHERE id IN ('bn','hi'));
INSERT INTO lexical_fts(lexical_fts) VALUES('rebuild')`); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReader(dir)
	if err != nil {
		t.Fatal(err)
	}
	checkIndicSearch(t, ro, rev)
	if err = ro.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	checkIndicSearch(t, upgraded, rev)
	if err = upgraded.buildLexical(ctx); err != nil {
		t.Fatal(err)
	}
	checkIndicSearch(t, upgraded, rev)
	reopened, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	after, err := reopened.Get(ctx, GetRequest{})
	if err != nil || before.Revision != after.Revision || !slices.Equal(before.Records, after.Records) {
		t.Fatalf("original records or revision changed: %v", err)
	}
	var count int
	if err = reopened.db.QueryRow("SELECT count(*) FROM lexical_fts WHERE lexical_fts MATCH 'বাংলা OR बिल्ली'").Scan(&count); err != nil || count != 2 {
		t.Fatalf("persisted postings: %d, %v", count, err)
	}
}

func checkIndicSearch(t *testing.T, s *Store, rev string) {
	t.Helper()
	for _, match := range []string{"words", "bm25"} {
		for _, tc := range []struct {
			query string
			want  []string
		}{
			{"বাংলা", []string{"bn"}},
			{"बिल्ली", []string{"hi"}},
			{"बिल", nil},
			{"cedar বাংলা", []string{"bn", "en"}},
			{"玄鲸", []string{"han"}},
		} {
			result, err := s.Query(context.Background(), QueryRequest{Revision: rev, Input: map[string]json.RawMessage{
				"match": json.RawMessage(strconvJSON(match)), "query": json.RawMessage(strconvJSON(tc.query)),
			}})
			slices.Sort(result.IDs)
			if err != nil || !slices.Equal(result.IDs, tc.want) {
				t.Fatalf("%s query %q: got %v, want %v, err %v", match, tc.query, result.IDs, tc.want, err)
			}
		}
	}
}

func TestLexicalUpgradeRollsBackOnFailure(t *testing.T) {
	s := testStore(t)
	if _, err := s.db.Exec(`
UPDATE meta SET value='ts-v1' WHERE key='tokenizer';
INSERT INTO lexical_documents VALUES(1,'cedar',1);
INSERT INTO lexical_fts(rowid,tokens) VALUES(1,'cedar');
CREATE TRIGGER interrupt_upgrade BEFORE UPDATE ON meta WHEN old.key='tokenizer'
BEGIN SELECT RAISE(ABORT,'interrupted upgrade'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := s.openLexicalIndex(); err == nil {
		t.Fatal("expected upgrade to fail")
	}
	var version string
	var docs, hits int
	if err := s.db.QueryRow(`SELECT value, (SELECT count(*) FROM lexical_documents),
(SELECT count(*) FROM lexical_fts WHERE lexical_fts MATCH 'cedar') FROM meta WHERE key='tokenizer'`).Scan(&version, &docs, &hits); err != nil {
		t.Fatal(err)
	}
	if version != "ts-v1" || docs != 1 || hits != 1 {
		t.Fatalf("partial upgrade: %q, %d docs, %d hits", version, docs, hits)
	}
}
