package store_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
	_ "modernc.org/sqlite"
)

func TestExistingMemoryDatabaseUnchanged(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "mnemon.db")
	db, err := sql.Open("sqlite", safety.SQLiteURI(legacyPath, nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE memories(id TEXT PRIMARY KEY, content TEXT); PRAGMA user_version = 7;"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	bytesBefore, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Get(context.Background(), store.GetRequest{}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	bytesAfter, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(bytesBefore, bytesAfter) {
		t.Fatal("legacy database bytes changed")
	}
	if _, err := os.Stat(filepath.Join(dir, "records.db")); err != nil {
		t.Fatal(err)
	}
}
