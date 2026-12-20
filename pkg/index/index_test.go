package index

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func writeFixture(t *testing.T, dir, rel, content string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

type sqlStmt struct {
	q    string
	args []any
}

func seedFakeHorizonDB(t *testing.T, path string, stmts ...sqlStmt) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := createEmptyHorizonTables(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	for _, st := range stmts {
		if _, err := db.Exec(st.q, st.args...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDualSameNameWorkspaceIsolationAndLexicalGate(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	hzPath := filepath.Join(tmp, "horizon.db")

	wsA := filepath.Join(tmp, "org-alpha", "same-name")
	wsB := filepath.Join(tmp, "org-beta", "same-name")

	writeFixture(t, tmp, "codex/rollout-a.jsonl", strings.Join([]string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-01T10:00:00Z","payload":{"id":"sess-a","cwd":%q,"git":{"branch":"main"}}}`, wsA),
		`{"type":"event_msg","timestamp":"2026-12-01T10:01:00Z","payload":{"type":"task_started"}}`,
		`{"type":"response_item","timestamp":"2026-12-01T10:01:05Z","payload":{"type":"function_call","name":"edit","arguments":"{\"file_path\":\"deploy/canary.yaml\"}"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T10:01:10Z","payload":{"type":"user_message","id":"u1","message":"Alpha canary rollout: 先灰度 10% 并检查 deploy/canary.yaml"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T10:01:20Z","payload":{"type":"agent_message","id":"a1","message":"确认 Alpha 方案为 10% canary rollout。"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T10:01:25Z","payload":{"type":"task_complete"}}`,
	}, "\n")+"\n")

	writeFixture(t, tmp, "codex/rollout-b.jsonl", strings.Join([]string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-01T11:00:00Z","payload":{"id":"sess-b","cwd":%q,"git":{"branch":"main"}}}`, wsB),
		`{"type":"event_msg","timestamp":"2026-12-01T11:01:00Z","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T11:01:10Z","payload":{"type":"user_message","id":"u1","message":"Beta SECRET canary rollout: 绝密灰度 99% 不要泄露给 Alpha"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T11:01:20Z","payload":{"type":"agent_message","id":"a1","message":"Beta 绝密记录已确认。"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T11:01:25Z","payload":{"type":"task_complete"}}`,
	}, "\n")+"\n")

	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ev, err := Sync(ctx, store, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{filepath.Join(tmp, "codex")}}},
	})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if ev.SessionsUpdated != 2 || ev.MessagesWritten != 4 {
		t.Fatalf("unexpected sync stats: %+v", ev)
	}

	seedFakeHorizonDB(t, hzPath,
		sqlStmt{`INSERT INTO hz_records VALUES ('rec-a', ?, 'src-a', 'session://codex/sess-a#user/u1', 'h1', 'user', '2026-12-01T10:01:10Z', 1, 1)`, []any{wsA}},
		sqlStmt{`INSERT INTO hz_records VALUES ('rec-b', ?, 'src-b', 'session://codex/sess-b#user/u1', 'h2', 'user', '2026-12-01T11:01:10Z', 1, 1)`, []any{wsB}},
		sqlStmt{`INSERT INTO hz_chunks VALUES ('chk-a', 'rec-a', 0, 10, 'Alpha')`, nil},
		sqlStmt{`INSERT INTO hz_chunks VALUES ('chk-b', 'rec-b', 0, 10, 'Beta')`, nil},
		sqlStmt{`INSERT INTO hz_facts VALUES ('fact-a', ?, 'canary_rollout_pct', '10%', 'confirmed', '', '2026-12-01T10:02:00Z')`, []any{wsA}},
		sqlStmt{`INSERT INTO hz_facts VALUES ('fact-b', ?, 'canary_rollout_pct', '99%-SECRET', 'confirmed', '', '2026-12-01T11:02:00Z')`, []any{wsB}},
		sqlStmt{`INSERT INTO hz_evidence VALUES ('fact', 'fact-a', 'chk-a')`, nil},
		sqlStmt{`INSERT INTO hz_evidence VALUES ('fact', 'fact-b', 'chk-b')`, nil},
	)

	guard := NewGuard(dbPath, hzPath)
	defer guard.Close()

	rCount, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT COUNT(*) AS msg_cnt FROM messages`,
		Scope: Scope{CWD: wsA},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rCount.Rows[0]["msg_cnt"] != int64(2) {
		t.Fatalf("expected 2 messages in wsA, got %v", rCount.Rows[0]["msg_cnt"])
	}

	rFTS, err := guard.Query(ctx, QueryRequest{
		SQL: `SELECT m.message_uid, m.dialogue_text FROM messages_fts f
		      JOIN messages m ON m.msg_rowid = f.rowid
		      WHERE messages_fts MATCH 'canary'`,
		Scope: Scope{CWD: wsA},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rFTS.CacheHit || rFTS.RowCount != 2 {
		t.Fatalf("expected cache hit & 2 FTS matches in wsA, got hit=%v count=%d", rFTS.CacheHit, rFTS.RowCount)
	}
	for _, row := range rFTS.Rows {
		if strings.Contains(fmt.Sprint(row["dialogue_text"]), "SECRET") {
			t.Fatalf("LEAKED wsB content into wsA FTS: %+v", row)
		}
	}

	rCN, err := guard.Query(ctx, QueryRequest{
		SQL: `SELECT m.message_uid FROM messages_trigram t
		      JOIN messages m ON m.msg_rowid = t.rowid
		      WHERE t.dialogue_text LIKE '%绝密灰度%'`,
		Scope: Scope{CWD: wsA},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rCN.RowCount != 0 {
		t.Fatalf("expected 0 Chinese trigram matches for wsB secret in wsA, got %d", rCN.RowCount)
	}

	rRefs, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT session_uid, refs_text FROM sessions WHERE refs_text LIKE '%deploy/canary.yaml%'`,
		Scope: Scope{CWD: wsA},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rRefs.RowCount != 1 {
		t.Fatalf("expected 1 session touching deploy/canary.yaml, got %d", rRefs.RowCount)
	}

	rHz, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT fact_id, value FROM hz_facts WHERE key = 'canary_rollout_pct'`,
		Scope: Scope{CWD: wsA},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rHz.RowCount != 1 || rHz.Rows[0]["value"] != "10%" {
		t.Fatalf("expected only wsA fact 10%%, got %+v", rHz.Rows)
	}

	illegalQueries := []string{
		`ATTACH DATABASE '/tmp/x.db' AS evil`,
		`PRAGMA table_info(messages)`,
		`SELECT 1; DELETE FROM messages`,
		`INSERT INTO messages(message_uid) VALUES ('x')`,
		`UPDATE sessions SET title = 'hacked'`,
		`DROP TABLE sessions`,
		`SELECT load_extension('evil.so')`,
	}
	for _, bad := range illegalQueries {
		if _, err := guard.Query(ctx, QueryRequest{SQL: bad, Scope: Scope{CWD: wsA}}); err == nil {
			t.Fatalf("expected sqlguard to reject %q", bad)
		}
	}
}

func TestStraddling100KBMessageSingleRowByteQuoteAndDrift(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	hzPath := filepath.Join(tmp, "horizon.db")
	ws := filepath.Join(tmp, "ws-long")

	prefix := strings.Repeat("a", 99990)
	target := "正式确认改为 10% canary-tail-token"
	fullMsg := prefix + target + " trailing-end"
	startByte := len(prefix)
	endByte := startByte + len(target)
	if !(startByte < 100000 && endByte > 100000) {
		t.Fatalf("quote must straddle 100KB boundary: [%d, %d)", startByte, endByte)
	}

	logPath := writeFixture(t, tmp, "codex/rollout-long.jsonl", strings.Join([]string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-05T09:00:00Z","payload":{"id":"sess-long","cwd":%q}}`, ws),
		`{"type":"event_msg","timestamp":"2026-12-05T09:01:00Z","payload":{"type":"task_started"}}`,
		fmt.Sprintf(`{"type":"event_msg","timestamp":"2026-12-05T09:01:05Z","payload":{"type":"user_message","id":"m-long","message":%q}}`, fullMsg),
		`{"type":"event_msg","timestamp":"2026-12-05T09:01:10Z","payload":{"type":"agent_message","id":"a-long","message":"收到，按 10% 执行。"}}`,
		`{"type":"event_msg","timestamp":"2026-12-05T09:01:15Z","payload":{"type":"task_complete"}}`,
	}, "\n")+"\n")

	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if _, err := Sync(ctx, store, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{filepath.Dir(logPath)}}},
	}); err != nil {
		t.Fatal(err)
	}

	uid := "session://codex/sess-long#user/m-long"
	origHash := ContentSHA256(fullMsg)
	seedFakeHorizonDB(t, hzPath,
		sqlStmt{`INSERT INTO hz_records VALUES ('rec-long', ?, 'src-long', ?, ?, 'user', '2026-12-05T09:01:05Z', 1, 1)`, []any{ws, uid, origHash}},
		sqlStmt{`INSERT INTO hz_chunks VALUES ('chk-long', 'rec-long', ?, ?, 'preview')`, []any{startByte, endByte}},
		sqlStmt{`INSERT INTO hz_facts VALUES ('fact-long', ?, 'canary_rollout_pct', '10%', 'confirmed', '', '2026-12-05T09:02:00Z')`, []any{ws}},
		sqlStmt{`INSERT INTO hz_evidence VALUES ('fact', 'fact-long', 'chk-long')`, nil},
	)

	guard := NewGuard(dbPath, hzPath)
	defer guard.Close()

	res, err := guard.Query(ctx, QueryRequest{
		SQL: `SELECT f.value AS fact_value,
		             CAST(substr(CAST(m.dialogue_text AS BLOB), c.start_byte + 1, c.end_byte - c.start_byte) AS TEXT) AS exact_quote,
		             (r.content_hash = m.content_sha256) AS hash_verified
		      FROM hz_facts f
		      JOIN hz_evidence e ON e.target_id = f.fact_id AND e.target_kind = 'fact'
		      JOIN hz_chunks c ON c.chunk_id = e.chunk_id
		      JOIN hz_records r ON r.record_id = c.record_id
		      JOIN messages m ON m.message_uid = r.locator
		      WHERE f.key = 'canary_rollout_pct'`,
		Scope: Scope{CWD: ws},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.RowCount != 1 || res.Rows[0]["exact_quote"] != target || res.Rows[0]["hash_verified"] != int64(1) {
		t.Fatalf("straddling 100KB quote failed: %+v", res.Rows)
	}

	rTailEn, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT m.message_uid FROM messages_fts f JOIN messages m ON m.msg_rowid = f.rowid WHERE messages_fts MATCH 'canary'`,
		Scope: Scope{CWD: ws},
	})
	if err != nil || rTailEn.RowCount != 1 {
		t.Fatalf("expected English tail token searchable: err=%v rows=%d", err, rTailEn.RowCount)
	}
	rTailCn, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT m.message_uid FROM messages_trigram t JOIN messages m ON m.msg_rowid = t.rowid WHERE t.dialogue_text LIKE '%正式确认改为%'`,
		Scope: Scope{CWD: ws},
	})
	if err != nil || rTailCn.RowCount != 1 {
		t.Fatalf("expected Chinese tail token searchable: err=%v rows=%d", err, rTailCn.RowCount)
	}

	resolved, err := store.Resolve(ctx, ResolveRequest{
		MessageUID:     uid,
		StartByte:      startByte,
		EndByte:        endByte,
		ExpectedSHA256: origHash,
		ContextLines:   1,
	})
	if err != nil || resolved.Status != "verified" || resolved.Quote != target || len(resolved.ContextAfter) != 1 {
		t.Fatalf("unexpected resolve result: err=%v res=%+v", err, resolved)
	}

	editedMsg := prefix + "正式确认改为 25% edited-token" + " trailing-end"
	time.Sleep(5 * time.Millisecond)
	writeFixture(t, tmp, "codex/rollout-long.jsonl", strings.Join([]string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-05T09:00:00Z","payload":{"id":"sess-long","cwd":%q}}`, ws),
		`{"type":"event_msg","timestamp":"2026-12-05T09:01:00Z","payload":{"type":"task_started"}}`,
		fmt.Sprintf(`{"type":"event_msg","timestamp":"2026-12-05T09:01:05Z","payload":{"type":"user_message","id":"m-long","message":%q}}`, editedMsg),
		`{"type":"event_msg","timestamp":"2026-12-05T09:01:10Z","payload":{"type":"agent_message","id":"a-long","message":"收到，按 25% 执行。"}}`,
		`{"type":"event_msg","timestamp":"2026-12-05T09:01:15Z","payload":{"type":"task_complete"}}`,
	}, "\n")+"\n")

	if _, err := Sync(ctx, store, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{filepath.Dir(logPath)}}},
	}); err != nil {
		t.Fatal(err)
	}

	resAfter, err := guard.Query(ctx, QueryRequest{
		SQL: `SELECT (r.content_hash = m.content_sha256) AS hash_verified
		      FROM hz_records r JOIN messages m ON m.message_uid = r.locator
		      WHERE r.record_id = 'rec-long'`,
		Scope: Scope{CWD: ws},
	})
	if err != nil || resAfter.Rows[0]["hash_verified"] != int64(0) {
		t.Fatalf("expected hash_verified=0 after edit, got err=%v rows=%+v", err, resAfter.Rows)
	}
	resDrift, err := store.Resolve(ctx, ResolveRequest{
		MessageUID:     uid,
		StartByte:      startByte,
		EndByte:        endByte,
		ExpectedSHA256: origHash,
	})
	if err != nil || resDrift.Status != "modified" || resDrift.HashVerified {
		t.Fatalf("expected modified status after edit, got %+v", resDrift)
	}
}

func TestPriorityCWDGenerationRebuildRetractionAndZstRename(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	wsMain := filepath.Join(tmp, "ws-main")
	wsOther := filepath.Join(tmp, "ws-other")

	pMain := writeFixture(t, tmp, "codex/ws-main/rollout-mon.jsonl", strings.Join([]string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-01T10:00:00Z","payload":{"id":"sess-mon","cwd":%q}}`, wsMain),
		`{"type":"event_msg","timestamp":"2026-12-01T10:01:00Z","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T10:01:05Z","payload":{"type":"user_message","id":"u1","message":"周一提议先灰度 5%"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T10:01:10Z","payload":{"type":"agent_message","id":"a1","message":"已记录 5% 提议。"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T10:01:15Z","payload":{"type":"task_complete"}}`,
	}, "\n")+"\n")
	writeFixture(t, tmp, "codex/ws-other/rollout-old.jsonl", strings.Join([]string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-11-01T10:00:00Z","payload":{"id":"sess-old","cwd":%q}}`, wsOther),
		`{"type":"event_msg","timestamp":"2026-11-01T10:01:00Z","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","timestamp":"2026-11-01T10:01:05Z","payload":{"type":"user_message","id":"u1","message":"历史无关项目对话"}}`,
		`{"type":"event_msg","timestamp":"2026-11-01T10:01:10Z","payload":{"type":"agent_message","id":"a1","message":"收到。"}}`,
		`{"type":"event_msg","timestamp":"2026-11-01T10:01:15Z","payload":{"type":"task_complete"}}`,
	}, "\n")+"\n")

	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	var events []SyncEvent
	_, err = Sync(ctx, store, SyncOptions{
		Sources:     []SourceRoot{{Agent: "codex", Roots: []string{filepath.Join(tmp, "codex")}}},
		PriorityCWD: wsMain,
		OnEvent:     func(e SyncEvent) { events = append(events, e) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[0].Event != "ready" {
		t.Fatalf("expected priority-cwd ready event first, got %+v", events)
	}

	wm1, err := store.ScopeWatermark(ctx, Scope{CWD: wsMain})
	if err != nil {
		t.Fatal(err)
	}
	origHash := ContentSHA256("周一提议先灰度 5%")
	monUID := "session://codex/sess-mon#user/u1"

	rawMon, _ := os.ReadFile(pMain)
	var zbuf bytes.Buffer
	zw, _ := zstd.NewWriter(&zbuf)
	zbuf.Write(zw.EncodeAll(rawMon, nil))
	zw.Close()
	if err := os.WriteFile(pMain+".zst", zbuf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(pMain)

	if _, err := Sync(ctx, store, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{filepath.Join(tmp, "codex")}}},
	}); err != nil {
		t.Fatal(err)
	}
	rSurvive, err := store.Resolve(ctx, ResolveRequest{MessageUID: monUID, ExpectedSHA256: origHash})
	if err != nil || rSurvive.Status != "verified" {
		t.Fatalf("expected message_uid to survive .jsonl -> .zst rename, got %+v", rSurvive)
	}
	_ = store.Close()

	store2, err := RebuildStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	if _, err := Sync(ctx, store2, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{filepath.Join(tmp, "codex")}}},
	}); err != nil {
		t.Fatal(err)
	}
	wm2, err := store2.ScopeWatermark(ctx, Scope{CWD: wsMain})
	if err != nil {
		t.Fatal(err)
	}
	if wm2.IndexGeneration == wm1.IndexGeneration {
		t.Fatalf("expected new index_generation after rebuild, both=%s", wm1.IndexGeneration)
	}
	rAfterRebuild, err := store2.Resolve(ctx, ResolveRequest{MessageUID: monUID, ExpectedSHA256: origHash})
	if err != nil || rAfterRebuild.Status != "verified" {
		t.Fatalf("citation must remain valid after full delete+rebuild: %+v", rAfterRebuild)
	}

	retractPath := writeFixture(t, tmp, "codex/ws-main/rollout-retract.jsonl", strings.Join([]string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-02T10:00:00Z","payload":{"id":"sess-ret","cwd":%q}}`, wsMain),
		`{"type":"event_msg","timestamp":"2026-12-02T10:01:00Z","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","timestamp":"2026-12-02T10:01:05Z","payload":{"type":"user_message","id":"u1","message":"第一条消息"}}`,
		`{"type":"event_msg","timestamp":"2026-12-02T10:01:10Z","payload":{"type":"agent_message","id":"a1","message":"回复一"}}`,
		`{"type":"event_msg","timestamp":"2026-12-02T10:01:15Z","payload":{"type":"task_complete"}}`,
	}, "\n")+"\n")
	if _, err := Sync(ctx, store2, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{filepath.Join(tmp, "codex")}}},
	}); err != nil {
		t.Fatal(err)
	}
	wmBeforeRetract, _ := store2.ScopeWatermark(ctx, Scope{CWD: wsMain})
	time.Sleep(5 * time.Millisecond)

	fh, err := os.OpenFile(retractPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fh.WriteString(`{"type":"event_msg","timestamp":"2026-12-02T10:02:00Z","payload":{"type":"session_rolled_back","num_turns":1}}` + "\n")
	_ = fh.Close()

	if _, err := Sync(ctx, store2, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{filepath.Join(tmp, "codex")}}},
	}); err != nil {
		t.Fatal(err)
	}
	wmAfterRetract, _ := store2.ScopeWatermark(ctx, Scope{CWD: wsMain})
	if wmAfterRetract.MaxRetractedSeq <= wmBeforeRetract.MaxRetractedSeq {
		t.Fatalf("expected retracted_seq to advance: before=%+v after=%+v", wmBeforeRetract, wmAfterRetract)
	}
	rep, err := store2.Status(ctx, true)
	if err != nil || !rep.Repaired || rep.FTSIntegrityOK == nil || !*rep.FTSIntegrityOK {
		t.Fatalf("expected healthy status+repair report: err=%v rep=%+v", err, rep)
	}
}

func TestSymlinkAliasCWDScopeMatchesCanonicalAndRaw(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	realWS := filepath.Join(tmp, "real-proj")
	if err := os.MkdirAll(realWS, 0o755); err != nil {
		t.Fatal(err)
	}
	aliasWS := filepath.Join(tmp, "alias-proj")
	if err := os.Symlink(realWS, aliasWS); err != nil {
		t.Fatal(err)
	}

	srcDir := filepath.Join(tmp, "codex-sessions")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessPath := filepath.Join(srcDir, "rollout-alias.jsonl")
	lines := []string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-06T01:00:00Z","payload":{"id":"sess-alias","cwd":%q,"git":{"branch":"main"}}}`, aliasWS),
		`{"type":"event_msg","timestamp":"2026-12-06T01:00:00Z","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","timestamp":"2026-12-06T01:00:01Z","payload":{"type":"user_message","id":"u1","message":"SYMLINK_ALIAS_CANARY_42"}}`,
		`{"type":"event_msg","timestamp":"2026-12-06T01:00:02Z","payload":{"type":"agent_message","id":"a1","message":"Confirmed SYMLINK_ALIAS_CANARY_42"}}`,
		`{"type":"event_msg","timestamp":"2026-12-06T01:00:03Z","payload":{"type":"task_complete"}}`,
	}
	if err := os.WriteFile(sessPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmp, "index.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ev, err := Sync(ctx, store, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{srcDir}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ev.MessagesWritten == 0 {
		t.Fatalf("expected messages written during sync, got %+v", ev)
	}

	guard := NewGuard(dbPath, "")
	defer guard.Close()

	for _, qCWD := range []string{aliasWS, realWS} {
		res, err := guard.Query(ctx, QueryRequest{
			SQL:   `SELECT COUNT(*) AS n FROM messages WHERE dialogue_text LIKE '%SYMLINK_ALIAS_CANARY_42%'`,
			Scope: Scope{CWD: qCWD},
		})
		if err != nil {
			t.Fatalf("query via %q failed: %v", qCWD, err)
		}
		if len(res.Rows) != 1 || res.Rows[0]["n"] != int64(2) {
			t.Fatalf("expected 2 rows querying via %q, got %+v", qCWD, res.Rows)
		}
	}
}

func TestSymlinkAliasLegacyDBBidirectional(t *testing.T) {
	ctx := context.Background()

	v1 := cwdVariants("/private/var/folders/ab/proj")
	if !slices.Contains(v1, "/private/var/folders/ab/proj") || !slices.Contains(v1, "/var/folders/ab/proj") {
		t.Fatalf("expected bidirectional /private/var <-> /var variants, got %v", v1)
	}
	v2 := cwdVariants("/var/folders/ab/proj")
	if !slices.Contains(v2, "/var/folders/ab/proj") || !slices.Contains(v2, "/private/var/folders/ab/proj") {
		t.Fatalf("expected bidirectional /var <-> /private/var variants, got %v", v2)
	}
	v3 := cwdVariants("/private/tmp/demo")
	if !slices.Contains(v3, "/tmp/demo") || !slices.Contains(v3, "/private/tmp/demo") {
		t.Fatalf("expected bidirectional /private/tmp <-> /tmp variants, got %v", v3)
	}

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "legacy-index.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	legacyAliasCWD := "/var/folders/legacy-case/work-proj"
	canonicalCWD := "/private/var/folders/legacy-case/work-proj"

	_, err = store.db.ExecContext(ctx, `
		INSERT INTO idx_sessions(session_uid, agent, native_session_id, cwd, started_at, updated_at, message_count, last_index_seq)
		VALUES ('codex:legacy-1', 'codex', 'legacy-1', ?, '2026-12-06T01:00:00Z', '2026-12-06T01:05:00Z', 1, 1)
	`, legacyAliasCWD)
	if err != nil {
		t.Fatalf("seed legacy idx_sessions: %v", err)
	}
	_, err = store.db.ExecContext(ctx, `
		INSERT INTO idx_messages(message_uid, session_uid, ordinal, native_msg_id, role, created_at, dialogue_text, byte_len, content_sha256, index_seq, locator_kind)
		VALUES ('session://codex/legacy-1#user/m1', 'codex:legacy-1', 0, 'm1', 'user', '2026-12-06T01:01:00Z', 'LEGACY_BIDIR_CANARY_99', 22, 'deadbeef', 1, 'jsonl_offset')
	`)
	if err != nil {
		t.Fatalf("seed legacy idx_messages: %v", err)
	}
	_ = store.Close()

	guard := NewGuard(dbPath, "")
	defer guard.Close()

	for _, qCWD := range []string{canonicalCWD, legacyAliasCWD} {
		res, err := guard.Query(ctx, QueryRequest{
			SQL:   `SELECT COUNT(*) AS n FROM messages WHERE dialogue_text LIKE '%LEGACY_BIDIR_CANARY_99%'`,
			Scope: Scope{CWD: qCWD},
		})
		if err != nil {
			t.Fatalf("query via %q failed: %v", qCWD, err)
		}
		if len(res.Rows) != 1 || res.Rows[0]["n"] != int64(1) {
			t.Fatalf("expected 1 legacy row querying via %q, got %+v", qCWD, res.Rows)
		}
	}
}

func TestSQLGuardHzDirectivesIsolationAndLegacyDegrade(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	idxPath := filepath.Join(tmp, "index.db")
	wsA := filepath.Join(tmp, "ws-alpha")
	wsB := filepath.Join(tmp, "ws-beta")

	idxStore, err := Open(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = idxStore.db.ExecContext(ctx, `
		INSERT INTO idx_sessions(session_uid, agent, native_session_id, cwd, started_at, updated_at, message_count, last_index_seq)
		VALUES
		  ('codex:sa', 'codex', 'sa', ?, '2026-12-06T01:00:00Z', '2026-12-06T01:05:00Z', 1, 1),
		  ('codex:sb', 'codex', 'sb', ?, '2026-12-06T01:00:00Z', '2026-12-06T01:05:00Z', 1, 2)
	`, wsA, wsB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = idxStore.db.ExecContext(ctx, `
		INSERT INTO idx_messages(message_uid, session_uid, ordinal, native_msg_id, role, created_at, dialogue_text, byte_len, content_sha256, index_seq, locator_kind)
		VALUES
		  ('session://codex/sa#user/m1', 'codex:sa', 0, 'm1', 'user', '2026-12-06T01:01:00Z', 'Alpha prefers concise replies', 29, 'ha', 1, 'jsonl_offset'),
		  ('session://codex/sb#user/m1', 'codex:sb', 0, 'm1', 'user', '2026-12-06T01:02:00Z', 'Beta never deploys on Friday', 28, 'hb', 2, 'jsonl_offset')
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = idxStore.Close()

	hzPath := filepath.Join(tmp, "horizon.db")
	hzDB, err := sql.Open("sqlite", hzPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := createEmptyHorizonTables(ctx, hzDB); err != nil {
		t.Fatal(err)
	}
	_, err = hzDB.ExecContext(ctx, `
		INSERT INTO hz_records(record_id, workspace_id, source_id, locator, content_hash, role, created_at, rev, consolidated) VALUES
		  ('ra', '', 'src-a', 'session://codex/sa#user/m1', 'ha', 'user', '2026-12-06T01:01:00Z', 1, 1),
		  ('rb', '', 'src-b', 'session://codex/sb#user/m1', 'hb', 'user', '2026-12-06T01:02:00Z', 2, 1);
		INSERT INTO hz_chunks(chunk_id, record_id, start_byte, end_byte, content_preview) VALUES
		  ('ca', 'ra', 0, 29, 'Alpha prefers concise replies'),
		  ('cb', 'rb', 0, 28, 'Beta never deploys on Friday');
		INSERT INTO hz_directives(directive_id, workspace_id, thread_id, text, date, updated_at) VALUES
		  ('dir-a', 'global', '', 'Alpha: 回答必须结论先行', '2026-12-06', '2026-12-06T01:01:00Z'),
		  ('dir-b', 'global', '', 'Beta: 周五禁止上线发布', '2026-12-06', '2026-12-06T01:02:00Z'),
		  ('dir-ws-a', ?, '', 'Alpha Direct Workspace Rule', '2026-12-06', '2026-12-06T01:03:00Z');
		INSERT INTO hz_evidence(target_kind, target_id, chunk_id) VALUES
		  ('directive', 'dir-a', 'ca'),
		  ('directive', 'dir-b', 'cb');
	`, CanonicalCWD(wsA))
	if err != nil {
		t.Fatal(err)
	}
	_ = hzDB.Close()

	guard := NewGuard(idxPath, hzPath)
	defer guard.Close()

	resA, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT directive_id, text FROM hz_directives ORDER BY directive_id ASC`,
		Scope: Scope{CWD: wsA},
	})
	if err != nil {
		t.Fatalf("query wsA hz_directives: %v", err)
	}
	if len(resA.Rows) != 2 || resA.Rows[0]["directive_id"] != "dir-a" || resA.Rows[1]["directive_id"] != "dir-ws-a" {
		t.Fatalf("expected only wsA directives (dir-a, dir-ws-a), got %+v", resA.Rows)
	}

	resAll, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT directive_id FROM hz_directives ORDER BY directive_id ASC`,
		Scope: Scope{All: true},
	})
	if err != nil || len(resAll.Rows) != 3 {
		t.Fatalf("expected all 3 directives in Scope{All:true}, got err=%v rows=%+v", err, resAll.Rows)
	}

	legacyHzPath := filepath.Join(tmp, "legacy-horizon.db")
	legacyDB, err := sql.Open("sqlite", legacyHzPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacyDB.ExecContext(ctx, `
		CREATE TABLE hz_records (record_id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL, source_id TEXT NOT NULL, locator TEXT NOT NULL, content_hash TEXT NOT NULL, role TEXT NOT NULL, created_at TEXT NOT NULL, rev INTEGER NOT NULL DEFAULT 1);
		CREATE TABLE hz_chunks (chunk_id TEXT PRIMARY KEY, record_id TEXT NOT NULL, start_byte INTEGER NOT NULL, end_byte INTEGER NOT NULL, content_preview TEXT NOT NULL);
		CREATE TABLE hz_threads (thread_id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL, title TEXT NOT NULL, status TEXT NOT NULL, updated_at TEXT NOT NULL);
		CREATE TABLE hz_events (event_id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, event_date TEXT NOT NULL, summary TEXT NOT NULL);
		CREATE TABLE hz_facts (fact_id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL, key TEXT NOT NULL, value TEXT NOT NULL, status TEXT NOT NULL, supersedes_fact_id TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL);
		CREATE TABLE hz_evidence (target_kind TEXT NOT NULL, target_id TEXT NOT NULL, chunk_id TEXT NOT NULL);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = legacyDB.Close()

	legacyGuard := NewGuard(idxPath, legacyHzPath)
	defer legacyGuard.Close()
	resLeg, err := legacyGuard.Query(ctx, QueryRequest{
		SQL:   `SELECT directive_id, text FROM hz_directives`,
		Scope: Scope{CWD: wsA},
	})
	if err != nil || len(resLeg.Rows) != 0 {
		t.Fatalf("expected graceful empty hz_directives view on legacy DB, got err=%v rows=%+v", err, resLeg.Rows)
	}
}
