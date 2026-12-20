package index

import (
	"path/filepath"
	"testing"
)

func TestScopedReaderFollowsCommittingEdge(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	guard := NewGuard(store.Path(), "")
	defer guard.Close()
	h, err := guard.acquireHandle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var waitMS int64
	err = h.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&waitMS)
	guard.releaseHandle(h, err != nil)
	if err != nil || waitMS <= 0 || waitMS > defaultQueryTimeout.Milliseconds() {
		t.Errorf("unexpected reader lock budget: %dms, %v", waitMS, err)
	}

	ws := t.TempDir()
	q := QueryRequest{SQL: "SELECT dialogue_text FROM messages ORDER BY ordinal", Scope: Scope{CWD: ws}}
	check := func(want ...string) {
		t.Helper()
		res, err := guard.Query(ctx, q)
		if err != nil || len(res.Rows) != len(want) {
			t.Fatalf("read %d messages, want %d: %v", len(res.Rows), len(want), err)
		}
		for i, line := range want {
			if got := res.Rows[i]["dialogue_text"]; got != line {
				t.Fatalf("row %d: got %v, want %q", i, got, line)
			}
		}
	}
	check()
	sess := SessionInput{SessionUID: "s1", NativeSessionID: "n1", Agent: "codex", CWD: ws}
	write := func(messages ...MessageInput) {
		t.Helper()
		sess.Messages = messages
		if _, err := store.CommitIngest(ctx, IngestBatch{DeviceID: "desk", StoreID: "edge", Sessions: []SessionInput{sess}, FullSessionScan: true}); err != nil {
			t.Fatal(err)
		}
	}
	first := MessageInput{MessageUID: "m1", NativeMsgID: "a", Role: "user", Ordinal: 1, DialogueText: "begin"}
	second := MessageInput{MessageUID: "m2", NativeMsgID: "b", Role: "assistant", Ordinal: 2, DialogueText: "draft"}
	write(first)
	check("begin")
	write(first, second)
	check("begin", "draft")
	first.DialogueText = "corrected"
	write(first)
	check("corrected")
}
