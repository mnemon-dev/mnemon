package index

import (
	"context"
	"path/filepath"
	"testing"
)

func TestNoiseFilteringAndWorkspaceScopedDedup(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	wsA := "/work/project-a"
	wsB := "/work/project-b"
	dupBody := "We finalized the SQLite WAL + HLC field-level LWW edge sync design with p99 <= 80ms across three devices."

	_, err = st.CommitFileBatch(ctx, FileBatch{
		File:            FileCheckpoint{Agent: "codex", Path: "/tmp/a1.jsonl", FormatKind: "jsonl"},
		FullSessionScan: true,
		Sessions: []SessionInput{{
			SessionUID: "codex:a1", Agent: "codex", NativeSessionID: "a1", CWD: wsA,
			Messages: []MessageInput{
				{MessageUID: "session://codex/a1#user/1", Ordinal: 0, Role: "user", CreatedAt: "2026-12-09T10:00:00Z", DialogueText: dupBody},
				{MessageUID: "session://codex/a1#assistant/2", Ordinal: 1, Role: "assistant", CreatedAt: "2026-12-09T10:00:01Z", DialogueText: "[external_agent_tool_result]\nok\n[/external_agent_tool_result]"},
				{MessageUID: "session://codex/a1#assistant/3", Ordinal: 2, Role: "assistant", CreatedAt: "2026-12-09T10:00:02Z", DialogueText: "NO_REPLY"},
				{MessageUID: "session://codex/a1#assistant/4", Ordinal: 3, Role: "assistant", CreatedAt: "2026-12-09T10:00:03Z", DialogueText: "<heartbeat>\n<automation_id>nightly</automation_id>\n</heartbeat>"},
				{MessageUID: "session://codex/a1#user/5", Ordinal: 4, Role: "user", CreatedAt: "2026-12-09T10:00:04Z", DialogueText: "<recommended_plugins>\nPlugin catalog\n</recommended_plugins>"},
				{MessageUID: "session://codex/a1#assistant/6", Ordinal: 5, Role: "assistant", CreatedAt: "2026-12-09T10:00:05Z", DialogueText: "Confirmed architecture plan for Project A."},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.CommitFileBatch(ctx, FileBatch{
		File:            FileCheckpoint{Agent: "codex", Path: "/tmp/a2.jsonl", FormatKind: "jsonl"},
		FullSessionScan: true,
		Sessions: []SessionInput{{
			SessionUID: "codex:a2", Agent: "codex", NativeSessionID: "a2", CWD: wsA,
			Messages: []MessageInput{
				{MessageUID: "session://codex/a2#user/1", Ordinal: 0, Role: "user", CreatedAt: "2026-12-09T11:00:00Z", DialogueText: dupBody},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.CommitFileBatch(ctx, FileBatch{
		File:            FileCheckpoint{Agent: "codex", Path: "/tmp/b1.jsonl", FormatKind: "jsonl"},
		FullSessionScan: true,
		Sessions: []SessionInput{{
			SessionUID: "codex:b1", Agent: "codex", NativeSessionID: "b1", CWD: wsB,
			Messages: []MessageInput{
				{MessageUID: "session://codex/b1#user/1", Ordinal: 0, Role: "user", CreatedAt: "2026-12-09T12:00:00Z", DialogueText: dupBody},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	guard := NewGuard(dbPath, "")
	defer guard.Close()

	qRes, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT message_uid, role, dialogue_text FROM messages ORDER BY message_uid`,
		Scope: Scope{CWD: wsA},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(qRes.Rows) != 2 {
		t.Fatalf("expected 2 clean deduplicated rows in wsA, got %d: %+v", len(qRes.Rows), qRes.Rows)
	}

	qResB, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT message_uid FROM messages`,
		Scope: Scope{CWD: wsB},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(qResB.Rows) != 1 {
		t.Fatalf("expected 1 canonical row in wsB, got %d: %+v", len(qResB.Rows), qResB.Rows)
	}

	sRes, err := guard.Search(ctx, SearchRequest{Query: "HLC field-level LWW", Scope: Scope{All: true}, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(sRes.Rows) != 1 {
		t.Fatalf("expected 1 deduplicated global search hit, got %d: %+v", len(sRes.Rows), sRes.Rows)
	}
}

func TestSearchRepresentativeSurvivesRescan(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const ws = "/work/site"
	const body = "画册的封面用了新版白底插图，原先的彩色封面这次不再印刷。"
	write := func(session, text string) {
		t.Helper()
		b := FileBatch{File: FileCheckpoint{Agent: "codex", Path: "/tmp/" + session + ".jsonl", FormatKind: "jsonl"}, FullSessionScan: true}
		if text != "" {
			b.Sessions = []SessionInput{{SessionUID: session, Agent: "codex", CWD: ws, Messages: []MessageInput{{MessageUID: session + "-1", Role: "user", DialogueText: text}}}}
			if session == "hidden" {
				b.Sessions[0].ParentRelation = "subagent"
			}
		}
		if _, err := st.CommitFileBatch(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	guard := NewGuard(st.Path(), "")
	defer guard.Close()
	check := func(label, id string) {
		t.Helper()
		r, err := guard.Query(ctx, QueryRequest{SQL: `SELECT session_uid FROM messages WHERE role='user' AND dialogue_text LIKE '画册%'`, Scope: Scope{CWD: ws}})
		if err != nil || len(r.Rows) != 1 || r.Rows[0]["session_uid"] != id {
			t.Errorf("%s: want %s, got %v (%v)", label, id, r.Rows, err)
		}
	}
	write("first", body)
	write("second", body)
	check("duplicate", "second")
	write("first", body)
	check("rescan original", "second")
	write("second", body)
	check("rescan both", "second")
	write("hidden", body)
	check("hidden source must not displace the representative", "second")
	write("second", "")
	write("first", body)
	check("withdrawal and rescan", "first")
}
