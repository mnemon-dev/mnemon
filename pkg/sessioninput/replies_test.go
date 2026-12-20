package sessioninput

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func readMemoryRecords(t *testing.T, format, path string) []Record {
	t.Helper()
	res, err := ReadPathsWithOptions(t.Context(), format, []string{path}, ReadOptions{NoSplit: true, FinalRepliesOnly: true})
	if err != nil || len(res.Sessions) != 1 || len(res.Diagnostics) != 0 {
		t.Fatalf("read %s: sessions %d diagnostics %d err %v", format, len(res.Sessions), len(res.Diagnostics), err)
	}
	return res.Sessions[0].Records
}

func requireDialogue(t *testing.T, recs []Record, want ...string) {
	t.Helper()
	var got []string
	for _, m := range recs {
		got = append(got, m.Role+" "+m.Content)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestFinalRepliesCodex(t *testing.T) {
	path := fixture(t, t.TempDir(), "rollout-replies.jsonl", strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"r"}}`,
		`{"type":"event_msg","payload":{"type":"task_started"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","id":"u","content":"[external_agent_tool_call: Bash]\nexplain"}}`,
		`{"type":"response_item","payload":{"type":"reasoning","text":"ignored"}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"id":"p","type":"AgentMessage","phase":"commentary","text":"progress"}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"id":"tool","type":"AgentMessage","text":"[external_agent_tool_call: Shell]\nlog"}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"id":"f","type":"AgentMessage","phase":"final_answer","text":"finished"}}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"id":"extra","type":"AgentMessage","text":"unmarked"}}}`,
		`{"type":"event_msg","payload":{"type":"task_complete"}}`,
		`{"type":"event_msg","payload":{"type":"task_started"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","id":"u2","content":"question"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","id":"p2","phase":"commentary","content":"not an answer"}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"id":"p2","type":"AgentMessage","text":"not an answer"}}}`,
		`{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"not an answer"}}`,
		`{"type":"event_msg","payload":{"type":"task_started"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":"cancelled"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":"did not commit"}}`,
		`{"type":"event_msg","payload":{"type":"turn_aborted"}}`,
	}, "\n")+"\n")
	r := readMemoryRecords(t, "codex", path)
	requireDialogue(t, r, "user [external_agent_tool_call: Bash]\nexplain", "assistant finished", "user question")
	if r[1].NativeMsgID != "f" || r[1].LineNo != 7 || !strings.HasSuffix(r[1].Locator, "#assistant/f") {
		t.Fatal(r[1])
	}
	pub := checkRead(t, "codex", path)
	if len(pub.Sessions[0].Records) <= len(r) {
		t.Fatal("public transcript was filtered too")
	}
}

func TestFinalRepliesDSHSurface(t *testing.T) {
	path := fixture(t, t.TempDir(), "session.v4.jsonl", strings.Join([]string{
		`{"type":"session","version":4,"id":"d"}`,
		`{"type":"turn/start","seq":0,"data":{"turn":1}}`,
		`{"type":"user/message","seq":1,"data":{"id":"q","role":"user","source":{"kind":"user"},"content":"ask"}}`,
		`{"type":"assistant/message","seq":2,"data":{"role":"assistant","content":"interim"}}`,
		`{"type":"assistant/message","seq":3,"data":{"role":"assistant","content":[{"type":"text","text":"preamble"},{"type":"tool-call","name":"read"}]}}`,
		`{"type":"assistant/message","seq":4,"data":{"message":{"role":"assistant","content":[{"type":"thinking","text":"hidden"},{"type":"text","thought":true,"text":"hidden"},{"type":"text","text":"answer"}]}}}`,
		`{"type":"turn/end","seq":5,"data":{"turn":1}}`,
		`{"type":"turn/start","seq":6,"data":{"turn":2}}`,
		`{"type":"user/message","seq":7,"data":{"id":"u2","source":{"kind":"user"},"content":"new"}}`,
		`{"type":"assistant/message","seq":8,"data":{"role":"assistant","content":[{"type":"text","text":"will check"},{"type":"tool_call","name":"check"}]}}`,
		`{"type":"turn/end","seq":9,"data":{"turn":2}}`,
		`{"type":"turn/start","seq":10,"data":{"turn":3}}`,
		`{"type":"user/message","seq":11,"data":{"id":"u3","source":{"kind":"user"},"content":"third"}}`,
		`{"type":"assistant/message","seq":12,"data":{"content":"about to start"}}`,
		`{"type":"assistant/message","seq":13,"data":{"content":[{"type":"tool-call","name":"read"}]}}`,
		`{"type":"turn/end","seq":14,"data":{"turn":3}}`,
	}, "\n")+"\n")
	requireDialogue(t, readMemoryRecords(t, "deepseek-harness", path), "user ask", "assistant answer", "user new", "user third")
}

func TestFinalRepliesTerminalSelection(t *testing.T) {
	tr := &transcript{explicit: true, id: "closed"}
	tr.say("a", "user", "first", "")
	tr.say("b", "user", "clarify", "")
	tr.say("c", "assistant", "working", "")
	tr.say("d", "assistant", "[external_agent_tool_result: error]\ntool output", "")
	tr.say("e", "user", "next", "")
	tr.say("f", "assistant", "first draft", "")
	tr.say("g", "assistant", "final text mentions [external_agent_tool_call: read]", "")
	tr.commit()
	tr.say("h", "user", "still open", "")
	tr.say("i", "assistant", "pending", "")
	got := tr.sessionWithOptions("qoder", "x", ReadOptions{FinalRepliesOnly: true})
	requireDialogue(t, got.Records, "user first", "user clarify", "user next", "assistant final text mentions [external_agent_tool_call: read]")
	if got.Pending != 2 {
		t.Fatalf("pending %d", got.Pending)
	}
}

func TestFinalRepliesBeforeSplitting(t *testing.T) {
	tr := &transcript{id: "length"}
	body := strings.Repeat("答", 40001)
	tr.say("a", "user", "question", "")
	tr.public("b", "assistant", "progress", "", false)
	tr.public("c", "assistant", body, "", true)
	r := tr.sessionWithOptions("qoder", "x", ReadOptions{FinalRepliesOnly: true}).Records
	if len(r) != 3 || r[1].Locator != r[2].Locator || r[1].Content+r[2].Content != body {
		t.Fatalf("lost answer, records %d", len(r))
	}
}

func TestFinalRepliesAntigravitySQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	wrap := func(n protowire.Number, b []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), b)
	}
	user := func(s string) []byte { return wrap(19, wrap(3, wrap(1, []byte(s)))) }
	reply := func(s string) []byte { return wrap(20, wrap(1, []byte(s))) }
	turn := wrap(12, []byte("turn"))
	call := append(wrap(1, []byte("id")), wrap(2, []byte("name"))...)
	inline := wrap(20, append(wrap(1, []byte("calling")), wrap(7, call)...))
	next := append(wrap(4, call), turn...)
	_, err = db.Exec(`CREATE TABLE steps(idx INTEGER PRIMARY KEY,step_type,step_payload,metadata);
 INSERT INTO steps VALUES(1,14,?,NULL),(2,15,?,?),(3,132,NULL,?),(4,14,?,NULL),(5,15,?,NULL),
 (6,14,?,NULL),(7,15,?,?),(8,132,NULL,?)`, user("one"), reply("compacted tool"), turn, next, user("two"), inline, user("three"), reply("done"), wrap(12, []byte("other")), next)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	requireDialogue(t, readMemoryRecords(t, "antigravity", path), "user one", "user two", "user three", "assistant done")
}

func TestFinalRepliesAcrossInvisibleUserTurns(t *testing.T) {
	tr := &transcript{explicit: true, id: "closed"}
	tr.say("user", "user", "start", "")
	tr.sayPhase("a", "assistant", "first", "", finalReply)
	tr.sayPhase("b", "assistant", "second", "", finalReply)
	tr.say("c", "assistant", "unmarked extra", "")
	tr.commit()
	tr.say("d", "assistant", "independent reply", "")
	tr.commit()
	tr.sayPhase("e", "assistant", "still working", "", intermediateReply)
	tr.commit()
	r := tr.sessionWithOptions("codex", "x", ReadOptions{FinalRepliesOnly: true})
	requireDialogue(t, r.Records, "user start", "assistant first", "assistant second", "assistant independent reply")
}
