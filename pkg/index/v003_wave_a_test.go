package index

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestV003_OriginAndTurnKindFilteringAndOptIn(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	wsA := filepath.Join(tmp, "wsA")
	wsB := filepath.Join(tmp, "wsB")
	_ = os.MkdirAll(wsA, 0o755)
	_ = os.MkdirAll(wsB, 0o755)

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	_, err = store.CommitFileBatch(ctx, FileBatch{
		File: FileCheckpoint{Agent: "codex", Path: filepath.Join(tmp, "mixed.jsonl"), FormatKind: "jsonl"},
		Sessions: []SessionInput{
			{
				SessionUID:      "codex:human-mixed",
				Agent:           "codex",
				NativeSessionID: "human-mixed",
				OriginKind:      "human",
				CWD:             wsA,
				Title:           "Deploy architecture",
				Messages: []MessageInput{
					{MessageUID: "m1", Ordinal: 1, NativeMsgID: "1", Role: "user", TurnKind: "human", DialogueText: "我们需要确定 v0.0.3 大屏自适应方案", CreatedAt: "2026-12-06T01:00:00Z"},
					{MessageUID: "m2", Ordinal: 2, NativeMsgID: "2", Role: "assistant", TurnKind: "human", DialogueText: "已确定大屏方案采用自适应屏幕 85% 宽高", CreatedAt: "2026-12-06T01:01:00Z"},
					{MessageUID: "m3", Ordinal: 3, NativeMsgID: "3", Role: "user", TurnKind: "automated", DialogueText: "<heartbeat>\n<automation_id>watch-1</automation_id>\n检查大屏方案</heartbeat>", CreatedAt: "2026-12-06T01:02:00Z"},
					{MessageUID: "m4", Ordinal: 4, NativeMsgID: "4", Role: "assistant", TurnKind: "automated", DialogueText: "HEARTBEAT_OK 大屏巡检无异常", CreatedAt: "2026-12-06T01:03:00Z"},
				},
			},
			{
				SessionUID:       "codex:guardian-1",
				Agent:            "codex",
				NativeSessionID:  "guardian-1",
				ParentSessionUID: "codex:human-mixed",
				ParentRelation:   "subagent",
				OriginKind:       "reviewer",
				CWD:              wsA,
				Title:            "Guardian review",
				Messages: []MessageInput{
					{MessageUID: "g1", Ordinal: 1, NativeMsgID: "1", Role: "user", DialogueText: "APPROVAL REQUEST START 大屏方案审核", CreatedAt: "2026-12-06T01:04:00Z"},
				},
			},
			{
				SessionUID:      "codex:other-ws",
				Agent:           "codex",
				NativeSessionID: "other-ws",
				OriginKind:      "human",
				CWD:             wsB,
				Title:           "Other workspace secret",
				Messages: []MessageInput{
					{MessageUID: "b1", Ordinal: 1, NativeMsgID: "1", Role: "user", DialogueText: "绝密其他工作区大屏方案 SECRET_WS_B", CreatedAt: "2026-12-06T01:05:00Z"},
				},
			},
		},
		FullSessionScan: true,
	})
	if err != nil {
		t.Fatalf("commit batch: %v", err)
	}

	guard := NewGuard(dbPath, "")
	defer guard.Close()

	qRes, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT message_uid FROM messages ORDER BY message_uid`,
		Scope: Scope{CWD: wsA},
	})
	if err != nil {
		t.Fatalf("default query: %v", err)
	}
	if qRes.RowCount != 2 {
		t.Fatalf("expected 2 human messages in wsA, got %d: %+v", qRes.RowCount, qRes.Rows)
	}

	sRes, err := guard.Search(ctx, SearchRequest{
		Query: "大屏方案",
		Scope: Scope{CWD: wsA},
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("default search: %v", err)
	}
	for _, r := range sRes.Rows {
		uid := r["message_uid"].(string)
		if uid == "m3" || uid == "m4" || uid == "g1" || uid == "b1" {
			t.Fatalf("default search leaked filtered/out-of-scope row: %s", uid)
		}
	}
	if sRes.RowCount == 0 {
		t.Fatalf("expected persisted trigram search to match human wsA messages")
	}

	autoRes, err := guard.Search(ctx, SearchRequest{
		Query: "大屏方案",
		Scope: Scope{CWD: wsA, IncludeAutomated: true},
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("opt-in search: %v", err)
	}
	seen := map[string]bool{}
	for _, r := range autoRes.Rows {
		uid := r["message_uid"].(string)
		seen[uid] = true
		if uid == "b1" {
			t.Fatalf("opt-in search leaked cross-workspace row b1")
		}
	}
	if !seen["g1"] || !seen["m3"] {
		t.Fatalf("expected opt-in search to include g1 and m3, got %v", seen)
	}
}

func TestV003_IncrementalScopedMemoryDBPatchUpdatesTrigramWithoutFullRebuild(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	ws := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(ws, 0o755)

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer store.Close()

	_, err = store.CommitFileBatch(ctx, FileBatch{
		File: FileCheckpoint{Agent: "codex", Path: filepath.Join(tmp, "s1.jsonl"), FormatKind: "jsonl"},
		Sessions: []SessionInput{{
			SessionUID:      "codex:s1",
			Agent:           "codex",
			NativeSessionID: "s1",
			CWD:             ws,
			Messages: []MessageInput{
				{MessageUID: "m1", Ordinal: 1, NativeMsgID: "1", Role: "user", DialogueText: "初始会话测试消息"},
			},
		}},
		FullSessionScan: true,
	})
	if err != nil {
		t.Fatalf("commit 1: %v", err)
	}

	guard := NewGuard(dbPath, "")
	defer guard.Close()

	res1, err := guard.Query(ctx, QueryRequest{
		SQL:            `SELECT m.message_uid FROM messages m WHERE m.msg_rowid IN (SELECT rowid FROM messages_trigram WHERE dialogue_text LIKE '%初始会话%')`,
		Scope:          Scope{CWD: ws},
		LazyProjection: true,
	})
	if err != nil || res1.RowCount != 1 {
		t.Fatalf("warm trigram query failed: err=%v rows=%d", err, res1.RowCount)
	}

	_, err = store.CommitFileBatch(ctx, FileBatch{
		File: FileCheckpoint{Agent: "codex", Path: filepath.Join(tmp, "s1.jsonl"), FormatKind: "jsonl"},
		Sessions: []SessionInput{{
			SessionUID:      "codex:s1",
			Agent:           "codex",
			NativeSessionID: "s1",
			CWD:             ws,
			Messages: []MessageInput{
				{MessageUID: "m2", Ordinal: 1, NativeMsgID: "2", Role: "assistant", DialogueText: "增量补丁命中关键词凤凰计划"},
			},
		}},
		FullSessionScan: false,
	})
	if err != nil {
		t.Fatalf("commit 2: %v", err)
	}

	res2, err := guard.Query(ctx, QueryRequest{
		SQL:            `SELECT m.message_uid FROM messages m WHERE m.msg_rowid IN (SELECT rowid FROM messages_trigram WHERE dialogue_text LIKE '%凤凰计划%')`,
		Scope:          Scope{CWD: ws},
		LazyProjection: true,
	})
	if err != nil {
		t.Fatalf("patched trigram query: %v", err)
	}
	if !res2.CacheHit {
		t.Fatalf("expected incremental patch to reuse cached :memory: DB (CacheHit=true)")
	}
	if res2.RowCount != 1 || res2.Rows[0]["message_uid"] != "m2" {
		t.Fatalf("expected m2 via patched trigram trigger, got %+v", res2.Rows)
	}
}

func TestV003_SyncSkipsUnchangedErroredFile(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	srcDir := filepath.Join(tmp, "codex")
	_ = os.MkdirAll(srcDir, 0o755)
	badFile := filepath.Join(srcDir, "rollout-2026-12-06T00-00-00-corrupt.jsonl.zst")
	if err := os.WriteFile(badFile, []byte("not valid zstd data"), 0o644); err != nil {
		t.Fatalf("write bad zst: %v", err)
	}

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer store.Close()

	opts := SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{srcDir}}},
	}
	ev1, err := Sync(ctx, store, opts)
	if err != nil {
		t.Fatalf("sync 1: %v", err)
	}
	if ev1.Errors != 1 {
		t.Fatalf("expected 1 error on initial corrupt file parse, got %+v", ev1)
	}

	ev2, err := Sync(ctx, store, opts)
	if err != nil {
		t.Fatalf("sync 2: %v", err)
	}
	if ev2.Errors != 0 || ev2.FilesSkipped != 1 {
		t.Fatalf("expected unchanged errored file to be skipped (Errors=0, FilesSkipped=1), got %+v", ev2)
	}
	cp, ok, err := store.GetFileCheckpoint(ctx, CanonicalCWD(badFile))
	if err != nil || !ok || !strings.Contains(strings.ToLower(cp.LastError), "zstd") && cp.LastError == "" {
		t.Fatalf("expected persisted LastError on checkpoint, got ok=%v err=%v cp=%+v", ok, err, cp)
	}
}

func TestACPWorkerTurnsVisibleWhileAutomatedExcluded(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	ws := CanonicalCWD(filepath.Join(tmp, "ws-acp"))

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer store.Close()

	_, err = store.CommitFileBatch(ctx, FileBatch{
		File: FileCheckpoint{Agent: "acp", Path: filepath.Join(tmp, "acp.jsonl"), FormatKind: "jsonl"},
		Sessions: []SessionInput{
			{
				SessionUID: "acp:w-1", Agent: "codex-acp", NativeSessionID: "w-1", OriginKind: "acp_worker", CWD: ws, Title: "Worker Turn",
				Messages: []MessageInput{
					{MessageUID: "w-u1", Ordinal: 1, NativeMsgID: "1", Role: "user", TurnKind: "invoke", DialogueText: "Check NebulaDB WAL zstd level 3"},
					{MessageUID: "w-a1", Ordinal: 2, NativeMsgID: "2", Role: "assistant", TurnKind: "worker_reply", DialogueText: "Confirmed WAL zstd level 3 and port 7444"},
				},
			},
			{
				SessionUID: "cron:auto-1", Agent: "codex", NativeSessionID: "auto-1", OriginKind: "automated", CWD: ws, Title: "Heartbeat",
				Messages: []MessageInput{
					{MessageUID: "auto-u1", Ordinal: 1, NativeMsgID: "1", Role: "user", TurnKind: "automated", DialogueText: "HEARTBEAT_OK"},
				},
			},
		},
		FullSessionScan: true,
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}

	guard := NewGuard(dbPath, "")
	defer guard.Close()
	res, err := guard.Query(ctx, QueryRequest{
		SQL:            `SELECT message_uid FROM messages ORDER BY ordinal ASC`,
		Scope:          Scope{CWD: ws},
		LazyProjection: true,
	})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if res.RowCount != 2 || res.Rows[0]["message_uid"] != "w-u1" || res.Rows[1]["message_uid"] != "w-a1" {
		t.Fatalf("expected 2 acp_worker messages visible and automated excluded, got %+v", res.Rows)
	}
}
