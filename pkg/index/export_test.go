package index

import (
	"database/sql"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestSessionExportChangesAndReplay(t *testing.T) {
	root := t.TempDir()
	appendFile := func(path, text string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err = f.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	header := `{"type":"session_meta","payload":{"id":"session1","cwd":"/work"}}` + "\n"
	msg := func(id, text string) string {
		return `{"type":"response_item","payload":{"type":"message","role":"user","id":"` + id + `","content":[{"type":"input_text","text":"` + text + `"}]}}` + "\n"
	}
	reply := func(id string) string {
		return `{"type":"response_item","payload":{"type":"message","role":"assistant","id":"` + id + `","content":[{"type":"output_text","text":"ack"}]}}` + "\n"
	}
	path := writeFixture(t, root, "rollout-demo.jsonl", header+msg("m1", "first")+reply("a1"))
	writeFixture(t, root, "private.jsonl", header+msg("m2", "private"))
	writeFixture(t, root, "rollout-corrupt.jsonl.zstd", "corrupt")
	req := ExportRequest{Sources: []SourceRoot{{Agent: "codex", Roots: []string{root, root}}}, Checkpoints: map[string]ExportCheckpoint{}}
	export := func() SessionChanges {
		t.Helper()
		out, err := ExportChanges(t.Context(), req)
		if err != nil || out.Failed != 1 {
			t.Fatalf("expected corrupt group to be retried separately: %v %+v", err, out)
		}
		maps.Copy(req.Checkpoints, out.Checkpoints)
		return out
	}
	first := export()
	if len(first.Checkpoints) != 1 || len(first.Snapshots) != 1 || first.Snapshots[0].NativeSessionID != "session1" || len(first.Snapshots[0].Messages) != 2 {
		t.Fatal(first)
	}
	if next := export(); len(next.Checkpoints) != 0 || len(next.Snapshots)+len(next.Appends) != 0 {
		t.Fatal(next)
	}
	line := msg("m2", "second")
	appendFile(path, line[:18])
	if partial := export(); len(partial.Appends)+len(partial.Snapshots) != 0 {
		t.Fatal(partial)
	}
	appendFile(path, line[18:]+reply("a2"))
	delta := export()
	if len(delta.Snapshots) != 0 || len(delta.Appends) != 1 || len(delta.Appends[0].Messages) != 2 || delta.Appends[0].Messages[0].DialogueText != "second" || delta.Appends[0].SessionUID != first.Snapshots[0].SessionUID {
		t.Fatal(delta)
	}
	writeFixture(t, root, "rollout-demo.jsonl", header+msg("m1", "replacement with longer record")+reply("a1"))
	if edit := export(); len(edit.Snapshots) != 1 || len(edit.Snapshots[0].Messages) != 2 || edit.Snapshots[0].Messages[0].DialogueText != "replacement with longer record" {
		t.Fatal(edit)
	}
	appendFile(path, msg("m3", "wait until the round is committed"))
	pending := export()
	if len(pending.Snapshots)+len(pending.Appends) != 0 {
		t.Fatal("uncommitted request exported", pending)
	}
	appendFile(path, reply("a3"))
	committed := export()
	if len(committed.Appends) != 1 || len(committed.Appends[0].Messages) != 2 || committed.Appends[0].Messages[0].NativeMsgID != "m3" {
		t.Fatal("completed turn lost its user message", committed)
	}
	req.Checkpoints = map[string]ExportCheckpoint{}
	writeFixture(t, root, "rollout-demo.jsonl", header+msg("m1", "waiting"))
	firstOpen := export()
	if len(firstOpen.Snapshots) != 1 || len(firstOpen.Snapshots[0].Messages) != 0 {
		t.Fatal(firstOpen)
	}
	appendFile(path, reply("a1"))
	if firstDone := export(); len(firstDone.Snapshots) != 1 || len(firstDone.Snapshots[0].Messages) != 2 || firstDone.Snapshots[0].Messages[0].NativeMsgID != "m1" {
		t.Fatal(firstDone)
	}
}

func TestExportSQLiteTracksWALAndSkipsUnchangedSessions(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "opencode.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
	CREATE TABLE session(id TEXT PRIMARY KEY);
	CREATE TABLE message(id TEXT PRIMARY KEY,session_id TEXT,time_created INTEGER,data TEXT);
	CREATE TABLE part(id TEXT PRIMARY KEY,message_id TEXT,session_id TEXT,time_created INTEGER,data TEXT);
	INSERT INTO session VALUES ('paper'),('deliver');
	INSERT INTO message VALUES ('m1','paper',1700000000,'{"role":"user"}'),('m2','deliver',1700000002,'{"role":"user"}'),('r1','paper',1700000001,'{"role":"assistant"}'),('r2','deliver',1700000003,'{"role":"assistant"}');
	INSERT INTO part VALUES ('ra','r1','paper',1700000001,'{"type":"text","text":"fine"}'),('rb','r2','deliver',1700000003,'{"type":"text","text":"fine"}');
	INSERT INTO part VALUES ('a','m1','paper',1700000000,'{"type":"text","text":"grey"}'),('b','m2','deliver',1700000002,'{"type":"text","text":"Friday"}');`)
	req := ExportRequest{Sources: []SourceRoot{{Agent: "opencode", Roots: []string{root}}}, Checkpoints: map[string]ExportCheckpoint{}}
	export := func() []SessionInput {
		t.Helper()
		out, err := ExportChanges(t.Context(), req)
		if err != nil || out.Failed != 0 || len(out.Appends) > 0 {
			t.Fatalf("unexpected export: %v %+v", err, out)
		}
		maps.Copy(req.Checkpoints, out.Checkpoints)
		return out.Snapshots
	}
	if first := export(); len(first) != 2 {
		t.Fatalf("expected both sessions: %+v", first)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE part SET data='{"type":"text","text":"blue"}' WHERE id='a'`)
	after, err := os.Stat(path)
	if err != nil || info.Size() != after.Size() || info.ModTime() != after.ModTime() {
		t.Fatal("expected WAL-only change", err)
	}
	if changed := export(); len(changed) != 1 || changed[0].NativeSessionID != "paper" || changed[0].Messages[0].DialogueText != "blue" || changed[0].Messages[0].LocatorKind != "sqlite_row" {
		t.Fatalf("wrong changed sessions: %+v", changed)
	}
	if replay := export(); len(replay) != 0 {
		t.Fatal(replay)
	}
	exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	if replay := export(); len(replay) != 0 {
		t.Fatal(replay)
	}
}
