package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestReindexFillsOnlyMissingTimeWithoutContentChurn(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	msg := MessageInput{MessageUID: "session://antigravity/a#user/3", Ordinal: 1, NativeMsgID: "3", Role: "user", DialogueText: "same"}
	batch := FileBatch{File: FileCheckpoint{Agent: "antigravity", Path: filepath.Join(dir, "a.db"), FormatKind: "sqlite"}, FullSessionScan: true, Sessions: []SessionInput{{SessionUID: "antigravity:a", Agent: "antigravity", NativeSessionID: "a", Messages: []MessageInput{msg}}}}
	const want = "2026-12-12T01:55:39Z"
	for i, stamp := range []string{"", want, "", "2026-12-15T13:37:00Z"} {
		batch.Sessions[0].Messages[0].CreatedAt = stamp
		stats, err := s.CommitFileBatch(context.Background(), batch)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			continue
		}
		var got string
		if err := s.DB().QueryRow("select created_at from idx_messages where message_uid=?", msg.MessageUID).Scan(&got); err != nil || got != want || stats.MessagesWritten != 0 {
			t.Fatalf("pass %d time %q, %v, %+v", i, got, err, stats)
		}
	}
}

func TestLegacyTranscriptTimeRepair(t *testing.T) {
	for _, tc := range []struct {
		agent  string
		append bool
	}{{"antigravity", false}, {"antigravity-cli", true}} {
		t.Run(tc.agent, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			file := filepath.Join(dir, "brain", "topic", ".system_generated", "logs", "transcript.jsonl")
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			log := `{"step_index":1,"status":"DONE","source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-11T16:03:00Z","content":"Set a date."}
{"step_index":2,"status":"DONE","source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-11T16:04:00Z","content":"On Friday."}
`
			if err := os.WriteFile(file, []byte(log), 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "index.db")
			opts := SyncOptions{Sources: []SourceRoot{{Agent: tc.agent, Roots: []string{file}}}}
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			first, err := Sync(ctx, s, opts)
			if err != nil || first.MessagesWritten != 2 {
				t.Fatalf("initial import: %+v, %v", first, err)
			}
			if _, err := s.DB().Exec(`UPDATE idx_files SET parser_version=1;
				UPDATE idx_messages SET created_at=CASE role WHEN 'user' THEN '' ELSE '2026-12-11T16:03:59Z' END;
				UPDATE idx_sessions SET started_at='2026-12-11T16:03:59Z'`); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			wantNew := 0
			if tc.append {
				log += `{"step_index":3,"status":"DONE","source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-12T01:00:00Z","content":"Confirmed."}
{"step_index":4,"status":"DONE","source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-12T01:01:00Z","content":"OK."}
`
				if err := os.WriteFile(file, []byte(log), 0600); err != nil {
					t.Fatal(err)
				}
				wantNew = 2
			}
			restored, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			next, err := Sync(ctx, restored, opts)
			if err != nil || next.Errors != 0 || next.MessagesWritten != wantNew || next.MessagesRemoved != 0 || next.MaxSeq != first.MaxSeq+int64(wantNew) {
				t.Fatalf("repair: %+v, %v", next, err)
			}
			var start, user, reply string
			if err := restored.DB().QueryRow(`SELECT started_at,
				(SELECT created_at FROM idx_messages WHERE ordinal=1),
				(SELECT created_at FROM idx_messages WHERE ordinal=2) FROM idx_sessions`).Scan(&start, &user, &reply); err != nil {
				t.Fatal(err)
			}
			if start != "2026-12-11T16:03:00Z" || user != start || reply != "2026-12-11T16:03:59Z" {
				t.Fatalf("session=%q user=%q reply=%q", start, user, reply)
			}
			again, err := Sync(ctx, restored, opts)
			if err != nil || again.FilesSkipped != 1 || again.MaxSeq != next.MaxSeq {
				t.Fatalf("repeat: %+v, %v", again, err)
			}
		})
	}
}

func TestTranscriptTimeRepairPreservesSourceAndCheckpoint(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	log := FileCheckpoint{Agent: "antigravity", Path: filepath.Join(dir, "transcript.jsonl"), FormatKind: "jsonl", ByteOffset: 123, ParserVersion: 1}
	mirror := FileCheckpoint{Agent: log.Agent, Path: filepath.Join(dir, "topic.db"), FormatKind: "sqlite"}
	messages := []MessageInput{
		{MessageUID: "a", Role: "user", Ordinal: 1, DialogueText: "correct"},
		{MessageUID: "b", Role: "assistant", Ordinal: 2, DialogueText: "edited"},
		{MessageUID: "c", Role: "user", Ordinal: 3, DialogueText: "from database"},
	}
	session := func(ms []MessageInput) []SessionInput {
		return []SessionInput{{SessionUID: "antigravity:topic", Agent: log.Agent, Messages: ms}}
	}
	for _, b := range []FileBatch{{File: log, Sessions: session(messages[:2])}, {File: mirror, Sessions: session(messages[2:])}} {
		if _, err := s.CommitFileBatch(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	cp, ok, err := s.GetFileCheckpoint(ctx, log.Path)
	if err != nil || !ok || !cp.missingTime {
		t.Fatalf("missing legacy checkpoint: %+v, %v", cp, err)
	}
	for i := range messages {
		messages[i].CreatedAt = "2026-12-04T15:12:27Z"
	}
	messages[1].DialogueText = "different content"
	if _, err := s.DB().Exec(`CREATE TRIGGER fail_bounds BEFORE UPDATE OF started_at ON idx_sessions BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.restoreLogTimes(ctx, cp, 2, session(messages)); err == nil {
		t.Fatal("expected failed bounds write")
	}
	check := func(version, filled int) {
		t.Helper()
		current, _, err := s.GetFileCheckpoint(ctx, log.Path)
		if err != nil || current.ParserVersion != version || current.ByteOffset != log.ByteOffset {
			t.Fatalf("checkpoint: %+v, %v", current, err)
		}
		var total, dated, correct int
		if err := s.DB().QueryRow(`SELECT COUNT(*),SUM(created_at<>''),SUM(message_uid='a' AND created_at=?) FROM idx_messages`, messages[0].CreatedAt).Scan(&total, &dated, &correct); err != nil || total != 3 || dated != filled || correct != filled {
			t.Fatalf("messages: %d, dated: %d, matched: %d, err: %v", total, dated, correct, err)
		}
	}
	check(1, 0)
	if _, err := s.DB().Exec(`DROP TRIGGER fail_bounds`); err != nil {
		t.Fatal(err)
	}
	if err := s.restoreLogTimes(ctx, cp, 2, session(messages)); err != nil {
		t.Fatal(err)
	}
	check(2, 1)
}
