package sessioninput

import (
	"archive/zip"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestRolloutProjectsOneDialogueAndHonorsRollback(t *testing.T) {
	events := `{"type":"session_meta","payload":{"id":"planning"}}
{"type":"event_msg","payload":{"type":"task_started"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":"<environment_context>host</environment_context>"}}
{"type":"event_msg","payload":{"type":"user_message","message":"legacy copy"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":"raw copy"}}
{"type":"response_item","payload":{"type":"message","role":"assistant","content":"The meeting is Friday."}}
{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"q","content":[{"type":"Text","text":"Which day?"}]}}}
{"type":"event_msg","payload":{"type":"turn_complete","last_agent_message":"The meeting is Friday."}}
{"type":"event_msg","payload":{"type":"task_started"}}
{"type":"event_msg","payload":{"type":"user_message","id":"q2","message":"a withdrawn question"}}
{"type":"event_msg","payload":{"type":"agent_message","id":"a2","message":"a withdrawn answer"}}
{"type":"event_msg","payload":{"type":"task_complete"}}
{"type":"event_msg","payload":{"type":"session_rolled_back","num_turns":1}}
{"type":"event_msg","payload":{"type":"turn_started"}}
{"type":"event_msg","payload":{"type":"user_message","message":"aborted"}}
{"type":"event_msg","payload":{"type":"turn_aborted"}}
{"type":"event_msg","payload":{"type":"turn_started"}}
{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"userMessage","content":"in flight"}}}`
	p := fixture(t, t.TempDir(), "rollout-test.jsonl", events)
	got := checkRead(t, "codex", p)
	if dialogue(got) != "user: Which day?\nassistant: The meeting is Friday." || len(got.Sessions) != 1 || got.Sessions[0].Pending != 1 || len(got.Sessions[0].Withdrawn) != 2 {
		t.Fatalf("projection: %+v", got)
	}
}

func TestNativeDatabaseWALAndCompressedEvents(t *testing.T) {
	p := filepath.Join(t.TempDir(), "events.sqlite")
	writer, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	writer.SetMaxOpenConns(1)
	_, err = writer.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
CREATE TABLE transcript_events(session_id TEXT,seq INTEGER,event_json TEXT,event_zstd BLOB); PRAGMA wal_checkpoint(TRUNCATE);`)
	if err != nil {
		t.Fatal(err)
	}
	z, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	data := z.EncodeAll([]byte(`{"id":"a","type":"message","message":{"role":"assistant","content":[{"type":"thinking","text":"private"},{"type":"text","text":"WAL answer"}]}}`), nil)
	z.Close()
	if _, err = writer.Exec(`INSERT INTO transcript_events VALUES('w',0,?,NULL),('w',1,NULL,?)`, `{"id":"u","type":"message","message":{"role":"user","content":"WAL question"}}`, data); err != nil {
		t.Fatal(err)
	}
	want := "user: WAL question\nassistant: WAL answer"
	if got := dialogue(checkRead(t, "openclaw", p)); got != want {
		t.Fatal(got)
	}
	copy := filepath.Join(t.TempDir(), "events.sqlite")
	for _, suffix := range []string{"", "-wal"} {
		if err := copySQLiteFile(p+suffix, copy+suffix); err != nil {
			t.Fatal(err)
		}
	}
	if got := dialogue(checkRead(t, "qclaw", copy)); got != want {
		t.Fatal(got)
	}
	if _, err := os.Stat(copy + "-shm"); !os.IsNotExist(err) {
		t.Fatal("reader created an SHM beside the input")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if got := dialogue(checkRead(t, "openclaw", p)); got != want {
		t.Fatal(got)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(p + suffix); !os.IsNotExist(err) {
			t.Fatal("reader created a sidecar", suffix)
		}
	}
}

func TestAntigravityTypedBinaryMessages(t *testing.T) {
	p := filepath.Join(t.TempDir(), "chat.db")
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	wrap := func(n protowire.Number, data []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), data)
	}
	user := wrap(19, wrap(3, wrap(1, []byte("<USER_REQUEST>hello</USER_REQUEST><ADDITIONAL_METADATA>private"))))
	reply := wrap(20, append(wrap(1, []byte("public reply")), wrap(2, []byte("private reasoning"))...))
	if _, err = db.Exec("CREATE TABLE steps(idx,step_type,step_payload);"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO steps VALUES(0,14,?),(1,15,?),(2,99,?)", user, reply, wrap(17, []byte("tool output"))); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if got := dialogue(checkRead(t, "antigravity-cli", p)); got != "user: hello\nassistant: public reply" {
		t.Fatal(got)
	}
}

func TestVibeFollowsPublishedGenerationJournalAndDisplayText(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "unified", "friday")
	const chunk = `[{"id":"u","type":"message","role":"user","content":[{"type":"text","text":"hidden workspace context"}],"userDisplayContent":{"content":[{"type":"text","text":"book Friday"}]}},{"id":"reason","type":"reasoning","text":"private"},{"id":"a","type":"message","role":"assistant","content":"draft"}]`
	hash := sha256Text([]byte(chunk))
	fixture(t, base, "chunks/"+hash+".json", chunk+"\n")
	const gen = "0000000000000001"
	dir := "generations/" + gen + "/"
	manifest := `{"manifest_version":1,"session_id":"friday","projection_state":{"chunks":["` + hash + `"]},"recovery_journal_segment":{"path":"journal/0000000000000002.jsonl","first_sequence":2}}`
	fixture(t, base, dir+"manifest.json", manifest+"\n")
	fixture(t, base, dir+"projection-state.json", `{"projection_state_version":1,"snapshot":{"session":{"id":"friday"}}}`)
	fixture(t, base, "CURRENT", `{"generation":"`+gen+`","manifest_sha256":"`+sha256Text([]byte(manifest))+`","store_format":"mistral.vibe.unified-session-store/v1","session_id":"friday"}`)
	const record = `{"payload":{"delta":[{"op":"replace_entry","id":"a","entry":{"type":"message","role":"assistant","id":"a","content":"revised reply"}}]},"previous_record_sha256":null,"recovery_journal_record_version":1,"sequence":2,"type":"projection_delta"}`
	journal := strings.Replace(record, `,"recovery_journal_record_version"`, `,"record_sha256":"`+sha256Text([]byte(record))+`","recovery_journal_record_version"`, 1)
	fixture(t, base, "journal/0000000000000002.jsonl", journal+"\n")
	if got := dialogue(checkRead(t, "vibe", root)); got != "user: book Friday\nassistant: revised reply" {
		t.Fatal(got)
	}
	fixture(t, base, "journal/0000000000000002.jsonl", strings.Replace(journal, "revised reply", "tampered", 1)+"\n")
	if _, err := Read(t.Context(), "vibe", root); err == nil {
		t.Fatal("unverified journal accepted")
	}
}
func TestMuseRetainedFrameOwnStream(t *testing.T) {
	root := t.TempDir()
	record := func(stream, id, ev string) string {
		return `{"id":"` + id + `","stream":{"id":"` + stream + `","kind":"session"},"payload_type":"runtime.session","payload":{"kind":"run","event":` + ev + `}}`
	}
	children := []map[string]string{}
	for _, r := range []string{record("child", "x", `{"kind":"started","prompt":"private child prompt"}`), record("main", "u", `{"kind":"started","prompt":"main question"}`), record("main", "a", `{"kind":"assistant_message_committed","message_id":"a","text":"main reply"}`)} {
		children = append(children, map[string]string{"record_json": r})
	}
	frame, err := json.Marshal(map[string]any{"retained_frame": true, "children": children})
	if err != nil {
		t.Fatal(err)
	}
	path := fixture(t, root, "main/session.jsonl", string(frame))
	if got := dialogue(checkRead(t, "muse", path)); got != "user: main question\nassistant: main reply" {
		t.Fatal(got)
	}
}

func TestNativeEpochPrecision(t *testing.T) {
	for _, s := range []string{"1700000000.003001002", "1700000000003.001002", "1700000000003001.002", "1700000000003001002"} {
		if got := stamp(json.Number(s)); got != "2023-11-14T22:13:20.003001002Z" {
			t.Fatalf("%s => %s", s, got)
		}
	}
}

func TestExportArchiveSeparatesSessionsWithoutIDs(t *testing.T) {
	file := filepath.Join(t.TempDir(), "grok.zip")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	for _, session := range []string{"friday", "monday"} {
		w, err := z.Create(session + "/responses.json")
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"responses": []any{map[string]string{"sender": "assistant", "responseId": "reply", "message": session}}})
		if _, err = w.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	r := checkRead(t, "grok-web", file)
	if len(r.Sessions) != 2 || r.Sessions[0].SourceID == r.Sessions[1].SourceID {
		t.Fatal("archive combined independent conversations")
	}
	for _, s := range r.Sessions {
		if len(s.Records) != 1 || len(s.Artifacts) != 1 || !strings.Contains(s.Artifacts[0], "!/") {
			t.Fatal(s)
		}
	}
}

func TestGeminiTakeoutAttributesMultilineReply(t *testing.T) {
	p := fixture(t, t.TempDir(), "MyActivity.html", `<div class="outer-cell"><div class="header-cell"><p>Gemini Apps<br></p></div><div class="content-cell">Prompted&nbsp;Move the meeting<br>to Friday.<br>Nov 9, 2026, 9:15:42 PM PST<br><p>Friday is confirmed.</p><script>private</script></div></div>`)
	r := checkRead(t, "gemini-apps", p)
	if dialogue(r) != "user: Move the meeting\nto Friday.\nassistant: Friday is confirmed." || r.Sessions[0].Records[0].EventAt != "2026-11-10T05:15:42Z" {
		t.Fatal(r)
	}
}
