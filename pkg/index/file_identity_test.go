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
