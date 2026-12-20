package index

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIndexIdentityAcrossAppendAndRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "会话 a.jsonl")
	if err := os.WriteFile(path, []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	first := pathInode(path)
	if first == 0 {
		t.Fatal("file identity unavailable")
	}
	if err := os.WriteFile(path, []byte("ab"), 0600); err != nil {
		t.Fatal(err)
	}
	if pathInode(path) != first {
		t.Fatal("contents changed the identity")
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("ab"), 0600); err != nil {
		t.Fatal(err)
	}
	if id := pathInode(path); id == 0 || id == first {
		t.Fatalf("replacement identity %d, original %d", id, first)
	}
}

func TestIndexPathRoundTrip(t *testing.T) {
	name := filepath.Join(t.TempDir(), "用户 #1 100%.db")
	store, err := Open(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(name); err != nil || info.Size() == 0 {
		t.Fatalf("index file missing or empty: %v", err)
	}
	reader, err := OpenReadOnly(name)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var n int
	if err := reader.db.QueryRow("SELECT COUNT(*) FROM idx_sessions").Scan(&n); err != nil || n != 0 {
		t.Fatalf("unexpected session count %d, error %v", n, err)
	}
}
