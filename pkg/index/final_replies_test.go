package index

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestFinalRepliesUpgradeAndAppend(t *testing.T) {
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-test.jsonl")
	log := `{"type":"session_meta","payload":{"id":"sample"}}
{"type":"event_msg","payload":{"type":"task_started"}}
{"type":"response_item","payload":{"type":"message","id":"u1","role":"user","content":"first"}}
{"type":"response_item","payload":{"type":"message","id":"p1","role":"assistant","phase":"commentary","content":"working"}}
{"type":"response_item","payload":{"type":"message","id":"a1","role":"assistant","phase":"final_answer","content":"answer"}}
{"type":"event_msg","payload":{"type":"task_complete"}}
`
	write := func() {
		if err := os.WriteFile(path, []byte(log), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	s, err := Open(filepath.Join(dir, "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	opts := SyncOptions{Sources: []SourceRoot{{Agent: "codex", Roots: []string{path}}}}
	syncNow := func() SyncEvent {
		ev, err := Sync(ctx, s, opts)
		if err != nil || ev.Errors != 0 {
			t.Fatalf("sync %+v %v", ev, err)
		}
		return ev
	}
	if first := syncNow(); first.MessagesWritten != 2 {
		t.Fatal(first)
	}
	var uid, hash string
	if err := s.DB().QueryRow("SELECT message_uid,content_sha256 FROM idx_messages WHERE dialogue_text='answer'").Scan(&uid, &hash); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB().Exec("UPDATE idx_files SET parser_version=2"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB().Exec(`INSERT INTO idx_messages(message_uid,session_uid,ordinal,native_msg_id,role,dialogue_text,content_sha256,locator_kind,source_file_id)
SELECT 'old-progress',session_uid,2,'p1','assistant','working',?,locator_kind,source_file_id FROM idx_messages WHERE message_uid=?`, ContentSHA256("working"), uid); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(filepath.Join(dir, "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	repaired := syncNow()
	if repaired.MessagesWritten != 0 || repaired.MessagesRemoved != 1 {
		t.Fatal(repaired)
	}
	if again := syncNow(); again.FilesSkipped != 1 || again.MaxSeq != repaired.MaxSeq {
		t.Fatal(again)
	}
	log += `{"type":"event_msg","payload":{"type":"task_started"}}
{"type":"response_item","payload":{"type":"message","id":"u2","role":"user","content":"second"}}
{"type":"response_item","payload":{"type":"message","id":"p2","role":"assistant","phase":"commentary","content":"checking"}}
{"type":"response_item","payload":{"type":"message","id":"a2","role":"assistant","phase":"final_answer","content":"done"}}
{"type":"event_msg","payload":{"type":"task_complete"}}
`
	write()
	if ev := syncNow(); ev.MessagesWritten != 2 || ev.MessagesRemoved != 0 {
		t.Fatal(ev)
	}
	rows, err := s.DB().Query("SELECT dialogue_text,ordinal FROM idx_messages ORDER BY ordinal")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var body string
		var ord int
		if err := rows.Scan(&body, &ord); err != nil || ord != len(got)+1 {
			t.Fatal(ord, err)
		}
		got = append(got, body)
	}
	if rows.Err() != nil || !slices.Equal(got, []string{"first", "answer", "second", "done"}) {
		t.Fatal(got, rows.Err())
	}
	v, err := s.Resolve(ctx, ResolveRequest{MessageUID: uid, ExpectedSHA256: hash})
	if err != nil || !v.HashVerified || v.FullText != "answer" {
		t.Fatal("lost existing identity", err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != log {
		t.Fatal("changed the source")
	}
}

func TestFinalRepliesAppendOnlyAssistant(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "qoder.jsonl")
	log := `{"type":"user","sessionId":"q","uuid":"user","message":{"role":"user","content":"question"}}
{"type":"assistant","sessionId":"q","uuid":"first","message":{"role":"assistant","stop_reason":"end_turn","content":"draft"}}
`
	st, err := Open(filepath.Join(dir, "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, suffix := range []string{"", `{"type":"assistant","sessionId":"q","uuid":"last","message":{"role":"assistant","stop_reason":"end_turn","content":"final"}}
`} {
		log += suffix
		if err = os.WriteFile(p, []byte(log), 0600); err != nil {
			t.Fatal(err)
		}
		ev, err := Sync(t.Context(), st, SyncOptions{Sources: []SourceRoot{{Agent: "qoder", Roots: []string{p}}}})
		if err != nil || ev.Errors != 0 {
			t.Fatal(ev, err)
		}
	}
	var count int
	var answer string
	if err = st.DB().QueryRow("SELECT COUNT(*),MAX(dialogue_text) FROM idx_messages WHERE role='assistant'").Scan(&count, &answer); err != nil || count != 1 || answer != "final" {
		t.Fatal(err, count, answer)
	}
}
