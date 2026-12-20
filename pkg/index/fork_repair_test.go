package index

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnchangedEmptyPaginatedForkIsRepairedOnce(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "rollout-2026-12-17T21-06-02-22222222-2222-4222-8222-222222222222.jsonl")
	transcript := `{"type":"session_meta","ordinal":51,"payload":{"id":"22222222-2222-4222-8222-222222222222","forked_from_id":"parent","history_mode":"paginated","forked_from_ordinal_exclusive":51,"history_base":{"thread_id":"parent","end_ordinal_exclusive":51}}}
{"type":"response_item","ordinal":52,"payload":{"type":"message","role":"user","content":"local choice"}}
{"type":"event_msg","ordinal":53,"payload":{"type":"task_complete","last_agent_message":"accepted"}}
`
	if err := os.WriteFile(file, []byte(strings.Replace(transcript, "paginated", "ambiguous", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "test.db")
	opts := SyncOptions{Sources: []SourceRoot{{Agent: "codex", Roots: []string{file}}}}
	s, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	event, err := Sync(ctx, s, opts)
	if err != nil || event.MessagesWritten != 0 || event.FilesScanned != 1 {
		t.Fatal(event, err)
	}
	if err := os.WriteFile(file, []byte(transcript), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec("UPDATE idx_files SET parser_version=1,size_bytes=?,mtime_ns=?,byte_offset=?", info.Size(), info.ModTime().UnixNano(), info.Size()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cp, ok, err := s.GetFileCheckpoint(ctx, file)
	if !ok || err != nil || !cp.emptyFork {
		t.Fatalf("missing old empty fork: %+v, %v", cp, err)
	}
	ev, err := Sync(ctx, s, opts)
	if err != nil || ev.MessagesWritten != 2 || ev.MessagesRemoved != 0 {
		t.Fatalf("recovery: %+v, %v", ev, err)
	}
	again, err := Sync(ctx, s, opts)
	if err != nil || again.FilesSkipped != 1 || again.MessagesWritten != 0 {
		t.Fatalf("repeated recovery: %+v, %v", again, err)
	}
}
