package index

import (
	"context"
	"database/sql"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type scaleFixture struct {
	n              int
	dir            string
	dbPath         string
	codexDir       string
	wikiDir        string
	extSQLitePath  string
	targetWS       string
	otherWS        string
	firstJSONLPath string
	jsonlUIDs      []string
	docUIDs        []string
	sqliteUIDs     []string
	store          *Store
	guard          *Guard
}

func buildScaleFixture(tb testing.TB, n int) *scaleFixture {
	tb.Helper()
	ctx := context.Background()
	dir := tb.TempDir()
	dbPath := filepath.Join(dir, "index.db")
	codexDir := filepath.Join(dir, "codex")
	wikiDir := filepath.Join(dir, "wiki")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.MkdirAll(wikiDir, 0o755); err != nil {
		tb.Fatal(err)
	}

	wsList := make([]string, 10)
	for i := range wsList {
		ws := filepath.Join(dir, fmt.Sprintf("ws-%02d", i))
		if err := os.MkdirAll(ws, 0o755); err != nil {
			tb.Fatal(err)
		}
		wsList[i] = ws
	}

	var firstJSONL string
	for sIdx := 0; sIdx < n; sIdx++ {
		ws := wsList[0]
		if sIdx > 0 {
			ws = wsList[1+(sIdx%9)]
		}
		sessID := fmt.Sprintf("sess-%03d", sIdx)
		fPath := filepath.Join(codexDir, fmt.Sprintf("rollout-%03d.jsonl", sIdx))
		if sIdx == 0 {
			firstJSONL = fPath
		}
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-01T00:00:00Z","payload":{"id":%q,"cwd":%q,"git":{"branch":"main"}}}`+"\n", sessID, ws))
		sb.WriteString(`{"type":"event_msg","timestamp":"2026-12-01T00:00:01Z","payload":{"type":"task_started"}}` + "\n")
		for mIdx := 0; mIdx < 100; mIdx++ {
			roleType := "user_message"
			if mIdx%2 == 1 {
				roleType = "agent_message"
			}
			msgID := fmt.Sprintf("m-%03d-%03d", sIdx, mIdx)
			ts := fmt.Sprintf("2026-12-01T%02d:%02d:%02dZ", (mIdx/60)%24, mIdx%60, sIdx%60)
			body := fmt.Sprintf("Session %d turn %d baseline record: 系统模块状态巡检正常，吞吐量稳定运行在批次 %d-%d，延迟指标符合预期设定。", sIdx, mIdx, sIdx, mIdx)
			if mIdx%3 == 0 {
				body += " sharedcluster alpha metric check."
			}
			if sIdx == 0 {
				switch mIdx {
				case 5, 25:
					body = fmt.Sprintf("Session 0 turn %d target: 核心数据层启用二级缓存与 redis 缓存淘汰策略，降低热点读取放大 (%d).", mIdx, mIdx)
				case 15, 35:
					body = fmt.Sprintf("Session 0 turn %d target: 生产集群自动化部署流水线已完成灰度发布与 canarytoken 校验 (%d).", mIdx, mIdx)
				case 45:
					body = fmt.Sprintf("Session 0 turn %d target: 出差签证材料清单与行程安排确认完毕 (%d).", mIdx, mIdx)
				case 55:
					body = fmt.Sprintf("Session 0 turn %d target: 架构平滑演进核心路线已经评审通过 (%d).", mIdx, mIdx)
				}
			}
			if roleType == "user_message" {
				sb.WriteString(fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"user_message","id":%q,"message":%q}}`+"\n", ts, msgID, body))
			} else {
				sb.WriteString(fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"agent_message","id":%q,"message":%q}}`+"\n", ts, msgID, body))
			}
		}
		sb.WriteString(`{"type":"event_msg","timestamp":"2026-12-01T23:59:59Z","payload":{"type":"task_complete"}}` + "\n")
		if err := os.WriteFile(fPath, []byte(sb.String()), 0o600); err != nil {
			tb.Fatal(err)
		}
	}

	for dIdx := 0; dIdx < n; dIdx++ {
		mdPath := filepath.Join(wikiDir, fmt.Sprintf("doc-%03d.md", dIdx))
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("---\ntitle: 知识库文档 %03d\ntags: [arch, scale]\n---\n", dIdx))
		secCount := 10
		if dIdx == 0 && n >= 10 {
			secCount = max(10, n)
		}
		for sec := 0; sec < secCount; sec++ {
			sb.WriteString(fmt.Sprintf("## 章节 %03d-%03d\n", dIdx, sec))
			lineText := fmt.Sprintf("文档 %d 小节 %d 记录了常规服务监控规范与容量基线说明，编号 %d-%d。\n", dIdx, sec, dIdx, sec)
			if dIdx == 0 && sec == 1 {
				lineText = "跨国团队商务签证办理周期与轻量游标同步规约说明，支持 redis 缓存加速。\n"
			}
			for pad := 0; pad < 6; pad++ {
				sb.WriteString(fmt.Sprintf("补充段落 %d-%d-%d：保持分布式节点时钟同步与状态收敛观测。\n", dIdx, sec, pad))
			}
			sb.WriteString(lineText)
		}
		if err := os.WriteFile(mdPath, []byte(sb.String()), 0o644); err != nil {
			tb.Fatal(err)
		}
	}

	extPath := filepath.Join(dir, "ext_notes.db")
	extDB, err := sql.Open("sqlite", sqliteURI(extPath, ""))
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := extDB.Exec(`CREATE TABLE notes (id TEXT PRIMARY KEY, title TEXT, content TEXT, updated_at TEXT)`); err != nil {
		tb.Fatal(err)
	}
	tx, err := extDB.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	for i := 0; i < max(n, 10); i++ {
		_, err := tx.Exec(`INSERT INTO notes(id,title,content,updated_at) VALUES (?,?,?,?)`,
			fmt.Sprintf("note-%03d", i),
			fmt.Sprintf("External Note %03d", i),
			fmt.Sprintf("External SQLite record %03d tracking inventory batch and checkpoint state.", i),
			"2026-12-01T12:00:00Z")
		if err != nil {
			tb.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	_ = extDB.Close()

	store, err := Open(dbPath)
	if err != nil {
		tb.Fatal(err)
	}
	if _, err := store.UpsertRouteStore(ctx, RouteStore{
		StoreID:      "wiki-store",
		Kind:         "markdown_dir",
		Name:         "Wiki Store",
		URI:          wikiDir,
		WorkspaceKey: wsList[0],
		Enabled:      true,
	}); err != nil {
		tb.Fatal(err)
	}
	if _, err := store.UpsertRouteStore(ctx, RouteStore{
		StoreID:      "ext-sqlite",
		Kind:         "sqlite_ro",
		Name:         "Ext SQLite",
		URI:          extPath,
		WorkspaceKey: wsList[0],
		Enabled:      true,
	}); err != nil {
		tb.Fatal(err)
	}

	ev, err := Sync(ctx, store, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{codexDir}}},
	})
	if err != nil {
		tb.Fatalf("initial sync failed: %v", err)
	}
	if ev.MessagesWritten != n*100 {
		tb.Fatalf("expected %d messages written, got %d", n*100, ev.MessagesWritten)
	}

	var jsonlUIDs []string
	rows, err := store.DB().QueryContext(ctx, `SELECT message_uid FROM idx_messages ORDER BY msg_rowid ASC LIMIT ?`, max(n, 1))
	if err != nil {
		tb.Fatal(err)
	}
	for rows.Next() {
		var u string
		if rows.Scan(&u) == nil {
			jsonlUIDs = append(jsonlUIDs, u)
		}
	}
	rows.Close()

	var docUIDs []string
	dRows, err := store.DB().QueryContext(ctx, `SELECT sec.section_uid FROM idx_doc_sections sec JOIN idx_docs d ON d.doc_id=sec.doc_id WHERE d.mime='text/markdown' ORDER BY sec.sec_rowid ASC LIMIT ?`, max(n, 1))
	if err != nil {
		tb.Fatal(err)
	}
	for dRows.Next() {
		var u string
		if dRows.Scan(&u) == nil {
			docUIDs = append(docUIDs, u)
		}
	}
	dRows.Close()

	var sqliteUIDs []string
	sRows, err := store.DB().QueryContext(ctx, `SELECT sec.section_uid FROM idx_doc_sections sec JOIN idx_docs d ON d.doc_id=sec.doc_id WHERE d.mime='application/vnd.sqlite3' ORDER BY sec.sec_rowid ASC LIMIT ?`, max(n, 1))
	if err != nil {
		tb.Fatal(err)
	}
	for sRows.Next() {
		var u string
		if sRows.Scan(&u) == nil {
			sqliteUIDs = append(sqliteUIDs, u)
		}
	}
	sRows.Close()

	guard := NewGuard(dbPath, "")
	tb.Cleanup(func() {
		_ = guard.Close()
		_ = store.Close()
	})

	return &scaleFixture{
		n:              n,
		dir:            dir,
		dbPath:         dbPath,
		codexDir:       codexDir,
		wikiDir:        wikiDir,
		extSQLitePath:  extPath,
		targetWS:       wsList[0],
		otherWS:        wsList[1],
		firstJSONLPath: firstJSONL,
		jsonlUIDs:      jsonlUIDs,
		docUIDs:        docUIDs,
		sqliteUIDs:     sqliteUIDs,
		store:          store,
		guard:          guard,
	}
}

func explainPlanSummary(t *testing.T, db *sql.DB, sqlStr string, args ...any) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+sqlStr, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v\nSQL: %s", err, sqlStr)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	return strings.Join(lines, " | ")
}

func TestScaleZeroCommentsAndBaselineCorrectness(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") {
			continue
		}
		f, perr := parser.ParseFile(fset, ent.Name(), nil, parser.ParseComments)
		if perr != nil {
			t.Fatalf("parse %s: %v", ent.Name(), perr)
		}
		if len(f.Comments) > 0 {
			pos := fset.Position(f.Comments[0].Pos())
			t.Fatalf("zero-comment violation in %s:%d", ent.Name(), pos.Line)
		}
	}

	ctx := context.Background()
	fx := buildScaleFixture(t, 10)

	for _, tc := range []struct {
		name  string
		req   SearchRequest
		minN  int
	}{
		{"CJK2_All", SearchRequest{Query: "缓存", Scope: Scope{All: true}, Limit: 10}, 2},
		{"CJK2_Deploy_Scoped", SearchRequest{Query: "部署", Scope: Scope{CWD: fx.targetWS}, Limit: 10}, 2},
		{"Mixed_EN_CJK2", SearchRequest{Query: "redis 缓存", Scope: Scope{All: true}, Limit: 10}, 2},
		{"CJK_FallbackBigram", SearchRequest{Query: "架构演进路线", Scope: Scope{All: true}, Limit: 10}, 1},
		{"CJK3Plus", SearchRequest{Query: "灰度发布", Scope: Scope{CWD: fx.targetWS}, Limit: 10}, 2},
		{"EN_FTS_All", SearchRequest{Query: "canarytoken", Scope: Scope{All: true}, Limit: 10}, 2},
		{"EN_FTS_ScopedCommon", SearchRequest{Query: "sharedcluster", Scope: Scope{CWD: fx.targetWS}, Limit: 10}, 10},
		{"Docs_CJK2", SearchRequest{Query: "签证", Scope: Scope{All: true}, Mode: "docs", Limit: 10}, 1},
		{"Docs_CJK4", SearchRequest{Query: "轻量游标", Scope: Scope{All: true}, Mode: "docs", Limit: 10}, 1},
	} {
		res, serr := fx.guard.Search(ctx, tc.req)
		if serr != nil {
			t.Fatalf("%s search error: %v", tc.name, serr)
		}
		if res.RowCount < tc.minN {
			t.Fatalf("%s expected >=%d rows, got %d", tc.name, tc.minN, res.RowCount)
		}
	}

	h, herr := fx.guard.acquireHandle(ctx)
	if herr == nil {
		defer fx.guard.releaseHandle(h, false)
		idx := h.idxAlias
		t.Logf("DB tables in index: hasCJK_msg=%v hasCJK_doc=%v",
			dbSchemaHasTable(ctx, h.db, idx, "idx_messages_cjk"),
			dbSchemaHasTable(ctx, h.db, idx, "idx_doc_sections_cjk"))
		if dbSchemaHasTable(ctx, h.db, idx, "idx_messages_cjk") {
			planCJK2 := explainPlanSummary(t, h.db,
				fmt.Sprintf(`WITH cand(rid) AS MATERIALIZED (SELECT rowid FROM %s.idx_messages_cjk WHERE idx_messages_cjk MATCH ?) SELECT m.message_uid FROM cand CROSS JOIN %s.idx_messages m ON m.msg_rowid=cand.rid CROSS JOIN %s.idx_sessions s ON s.session_uid=m.session_uid LIMIT 20`, idx, idx, idx),
				`"缓存"`)
			t.Logf("EQP Post-Opt CJK2 Search: %s", planCJK2)
			if !strings.Contains(planCJK2, "idx_messages_cjk VIRTUAL TABLE INDEX") || !strings.Contains(planCJK2, "SEARCH m USING INTEGER PRIMARY KEY") {
				t.Fatalf("expected FTS CJK virtual index + PK search in CJK2 plan, got: %s", planCJK2)
			}

			planMixed := explainPlanSummary(t, h.db,
				fmt.Sprintf(`WITH cand(rid) AS MATERIALIZED (SELECT rowid FROM %s.idx_messages_fts WHERE idx_messages_fts MATCH ? UNION SELECT rowid FROM %s.idx_messages_cjk WHERE idx_messages_cjk MATCH ?) SELECT m.message_uid FROM cand CROSS JOIN %s.idx_messages m ON m.msg_rowid=cand.rid CROSS JOIN %s.idx_sessions s ON s.session_uid=m.session_uid LIMIT 20`, idx, idx, idx, idx),
				`"redis"`, `"缓存"`)
			t.Logf("EQP Post-Opt Mixed EN+CJK2 Search: %s", planMixed)
			if !strings.Contains(planMixed, "idx_messages_fts VIRTUAL TABLE INDEX") || !strings.Contains(planMixed, "idx_messages_cjk VIRTUAL TABLE INDEX") {
				t.Fatalf("expected UNION of FTS + CJK virtual indexes in mixed plan, got: %s", planMixed)
			}

			planDoc := explainPlanSummary(t, h.db,
				fmt.Sprintf(`WITH cand(rid) AS MATERIALIZED (SELECT rowid FROM %s.idx_doc_sections_cjk WHERE idx_doc_sections_cjk MATCH ?) SELECT sec.section_uid FROM cand CROSS JOIN %s.idx_doc_sections sec ON sec.sec_rowid=cand.rid CROSS JOIN %s.idx_docs d ON d.doc_id=sec.doc_id LIMIT 20`, idx, idx, idx),
				`"签证"`)
			t.Logf("EQP Post-Opt Docs CJK2 Search: %s", planDoc)
			if !strings.Contains(planDoc, "idx_doc_sections_cjk VIRTUAL TABLE INDEX") || !strings.Contains(planDoc, "SEARCH sec USING INTEGER PRIMARY KEY") {
				t.Fatalf("expected doc CJK virtual index + PK search, got: %s", planDoc)
			}
		} else {
			plan := explainPlanSummary(t, h.db,
				fmt.Sprintf(`SELECT m.message_uid FROM %s.idx_messages AS m JOIN %s.idx_sessions AS s ON s.session_uid=m.session_uid WHERE m.dialogue_text LIKE ? ORDER BY m.created_at DESC LIMIT 20`, idx, idx),
				"%缓存%")
			t.Logf("EQP Baseline CJK2 Search: %s", plan)
		}
	}
}

func TestScaleLegacyCJKBackfillAndTriggerMutationParity(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy_pre_cjk.db")

	rawDB, err := sql.Open("sqlite", sqliteURI(dbPath, ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(ddlSchemaV2); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(ddlSchemaV3Addon); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, kv := range [][2]string{{"schema_version", "3"}, {"index_generation", "pre_cjk_gen"}, {"global_index_seq", "10"}, {"inserted_since_merge", "0"}, {"noise_cleanup_v1", "1"}} {
		if _, err := rawDB.Exec(`INSERT INTO idx_meta(key,value,updated_at) VALUES (?,?,?)`, kv[0], kv[1], now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rawDB.Exec(`INSERT INTO idx_sessions(session_uid,agent,native_session_id,cwd,message_count,last_index_seq,status,updated_at) VALUES ('codex:leg1','codex','leg1','/tmp/ws-leg',2,2,'active',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`INSERT INTO idx_messages(message_uid,session_uid,ordinal,native_msg_id,role,created_at,dialogue_text,byte_len,content_sha256,index_seq,locator_kind) VALUES ('m-leg-1','codex:leg1',1,'1','user','2026-12-01T00:00:00Z','遗留数据库启用二级缓存与 redis 加速',42,'sha1',1,'opaque'), ('m-leg-2','codex:leg1',2,'2','assistant','2026-12-01T00:01:00Z','跨国出差签证材料已归档',30,'sha2',2,'opaque')`); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`INSERT INTO idx_docs(doc_id,path,title,workspace_key,content_sha256,section_count,index_seq,status,updated_at) VALUES ('doc:leg1','/tmp/ws-leg/guide.md','部署指南','/tmp/ws-leg','dsha',1,3,'active',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`INSERT INTO idx_doc_sections(section_uid,doc_id,ordinal,heading_path,start_line,end_line,content_text,content_sha256,index_seq) VALUES ('docsec:leg1:1:abcd1234','doc:leg1',1,'部署章节',1,5,'生产环境自动化部署检查清单','ssha',4)`); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	roGuard := NewGuard(dbPath, "")
	preRes, err := roGuard.Search(ctx, SearchRequest{Query: "缓存", Scope: Scope{All: true}, Limit: 5})
	if err != nil || preRes.RowCount != 1 {
		t.Fatalf("expected unmigrated RO fallback search to return 1 row, got err=%v count=%d", err, preRes.RowCount)
	}
	_ = roGuard.Close()

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open migration failed: %v", err)
	}
	defer store.Close()

	guard := NewGuard(dbPath, "")
	defer guard.Close()

	for _, q := range []struct {
		query string
		mode  string
		want  string
	}{
		{"缓存", "", "m-leg-1"},
		{"签证", "", "m-leg-2"},
		{"redis 缓存", "", "m-leg-1"},
		{"部署", "docs", "docsec:leg1:1:abcd1234"},
	} {
		res, serr := guard.Search(ctx, SearchRequest{Query: q.query, Scope: Scope{All: true}, Mode: q.mode, Limit: 5})
		if serr != nil || res.RowCount != 1 {
			t.Fatalf("backfilled search %q (mode=%s) failed: err=%v rows=%+v", q.query, q.mode, serr, res.Rows)
		}
		gotID := fmt.Sprint(res.Rows[0]["message_uid"])
		if q.mode == "docs" {
			gotID = fmt.Sprint(res.Rows[0]["section_uid"])
		}
		if gotID != q.want {
			t.Fatalf("backfilled search %q expected %s, got %s", q.query, q.want, gotID)
		}
	}

	if _, err := store.DB().ExecContext(ctx, `UPDATE idx_messages SET dialogue_text='更新后启用灰度扩容方案' WHERE message_uid='m-leg-1'; UPDATE idx_meta SET value='11' WHERE key='global_index_seq'`); err != nil {
		t.Fatal(err)
	}
	oldHit, err := guard.Search(ctx, SearchRequest{Query: "缓存", Scope: Scope{All: true}, Limit: 5})
	if err != nil || oldHit.RowCount != 0 {
		t.Fatalf("expected 0 rows for old bigram after UPDATE trigger, got err=%v count=%d", err, oldHit.RowCount)
	}
	newHit, err := guard.Search(ctx, SearchRequest{Query: "扩容", Scope: Scope{All: true}, Limit: 5})
	if err != nil || newHit.RowCount != 1 {
		t.Fatalf("expected 1 row for new bigram after UPDATE trigger, got err=%v count=%d", err, newHit.RowCount)
	}

	if _, err := store.DB().ExecContext(ctx, `DELETE FROM idx_messages WHERE message_uid='m-leg-1'; UPDATE idx_meta SET value='12' WHERE key='global_index_seq'`); err != nil {
		t.Fatal(err)
	}
	delHit, err := guard.Search(ctx, SearchRequest{Query: "扩容", Scope: Scope{All: true}, Limit: 5})
	if err != nil || delHit.RowCount != 0 {
		t.Fatalf("expected 0 rows after DELETE trigger, got err=%v count=%d", err, delHit.RowCount)
	}

	rep, err := store.Status(ctx, true)
	if err != nil || rep.FTSIntegrityOK == nil || !*rep.FTSIntegrityOK {
		t.Fatalf("expected FTS integrity check OK across all 6 FTS5 tables, got err=%v rep=%+v", err, rep)
	}
}

func BenchmarkScaleSearchCJK2(b *testing.B) {
	ctx := context.Background()
	queries := []string{"缓存", "部署", "签证"}
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			_, _ = fx.guard.Search(ctx, SearchRequest{Query: "缓存", Scope: Scope{All: true}, Limit: 20})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := fx.guard.Search(ctx, SearchRequest{
					Query: queries[i%len(queries)],
					Scope: Scope{All: true},
					Limit: 20,
				})
				if err != nil || res.RowCount == 0 {
					b.Fatalf("err=%v count=%d", err, res.RowCount)
				}
			}
		})
	}
}

func BenchmarkScaleSearchMixedENCJK2(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			_, _ = fx.guard.Search(ctx, SearchRequest{Query: "redis 缓存", Scope: Scope{All: true}, Limit: 20})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := fx.guard.Search(ctx, SearchRequest{
					Query: "redis 缓存",
					Scope: Scope{All: true},
					Limit: 20,
				})
				if err != nil || res.RowCount == 0 {
					b.Fatalf("err=%v count=%d", err, res.RowCount)
				}
			}
		})
	}
}

func BenchmarkScaleSearchCJKFallbackBigram(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			_, _ = fx.guard.Search(ctx, SearchRequest{Query: "架构演进路线", Scope: Scope{All: true}, Limit: 20})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := fx.guard.Search(ctx, SearchRequest{
					Query: "架构演进路线",
					Scope: Scope{All: true},
					Limit: 20,
				})
				if err != nil || res.RowCount == 0 {
					b.Fatalf("err=%v count=%d", err, res.RowCount)
				}
			}
		})
	}
}

func BenchmarkScaleSearchScoped(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("EN_Common/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			_, _ = fx.guard.Search(ctx, SearchRequest{Query: "sharedcluster", Scope: Scope{CWD: fx.targetWS}, Limit: 20})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := fx.guard.Search(ctx, SearchRequest{
					Query: "sharedcluster",
					Scope: Scope{CWD: fx.targetWS},
					Limit: 20,
				})
				if err != nil || res.RowCount == 0 {
					b.Fatalf("err=%v count=%d", err, res.RowCount)
				}
			}
		})
		b.Run(fmt.Sprintf("CJK2_Scoped/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			_, _ = fx.guard.Search(ctx, SearchRequest{Query: "缓存", Scope: Scope{CWD: fx.targetWS}, Limit: 20})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := fx.guard.Search(ctx, SearchRequest{
					Query: "缓存",
					Scope: Scope{CWD: fx.targetWS},
					Limit: 20,
				})
				if err != nil || res.RowCount == 0 {
					b.Fatalf("err=%v count=%d", err, res.RowCount)
				}
			}
		})
		b.Run(fmt.Sprintf("CJK3Plus_Scoped/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			_, _ = fx.guard.Search(ctx, SearchRequest{Query: "灰度发布", Scope: Scope{CWD: fx.targetWS}, Limit: 20})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := fx.guard.Search(ctx, SearchRequest{
					Query: "灰度发布",
					Scope: Scope{CWD: fx.targetWS},
					Limit: 20,
				})
				if err != nil || res.RowCount == 0 {
					b.Fatalf("err=%v count=%d", err, res.RowCount)
				}
			}
		})
	}
}

func BenchmarkScaleSearchDocs(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("CJK2/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			_, _ = fx.guard.Search(ctx, SearchRequest{Query: "签证", Scope: Scope{All: true}, Mode: "docs", Limit: 20})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := fx.guard.Search(ctx, SearchRequest{
					Query: "签证",
					Scope: Scope{All: true},
					Mode:  "docs",
					Limit: 20,
				})
				if err != nil || res.RowCount == 0 {
					b.Fatalf("err=%v count=%d", err, res.RowCount)
				}
			}
		})
		b.Run(fmt.Sprintf("Mixed_EN_CJK2/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			_, _ = fx.guard.Search(ctx, SearchRequest{Query: "redis 签证", Scope: Scope{All: true}, Mode: "docs", Limit: 20})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := fx.guard.Search(ctx, SearchRequest{
					Query: "redis 签证",
					Scope: Scope{All: true},
					Mode:  "docs",
					Limit: 20,
				})
				if err != nil || res.RowCount == 0 {
					b.Fatalf("err=%v count=%d", err, res.RowCount)
				}
			}
		})
	}
}

func BenchmarkScaleGuardQuery(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("ScopedFTS/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			q := `SELECT m.message_uid, bm25(messages_fts) AS rk FROM messages_fts f JOIN messages m ON m.msg_rowid = f.rowid WHERE messages_fts MATCH 'sharedcluster' ORDER BY rk LIMIT 20`
			_, _ = fx.guard.Query(ctx, QueryRequest{SQL: q, Scope: Scope{CWD: fx.targetWS}})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := fx.guard.Query(ctx, QueryRequest{SQL: q, Scope: Scope{CWD: fx.targetWS}})
				if err != nil || res.RowCount == 0 {
					b.Fatalf("err=%v count=%d", err, res.RowCount)
				}
			}
		})
		b.Run(fmt.Sprintf("ScopeSwitchViews/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			scopes := []Scope{{CWD: fx.targetWS}, {All: true}}
			if n > 1 {
				scopes = append(scopes, Scope{CWD: fx.otherWS})
			}
			q := `SELECT session_uid, message_count FROM sessions ORDER BY last_index_seq DESC LIMIT 5`
			_, _ = fx.guard.Query(ctx, QueryRequest{SQL: q, Scope: scopes[0]})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, err := fx.guard.Query(ctx, QueryRequest{SQL: q, Scope: scopes[i%len(scopes)]})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("WatermarkAll/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			_, _ = fx.guard.Watermark(ctx, Scope{All: true}, 0)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				wm, err := fx.guard.Watermark(ctx, Scope{All: true}, 0)
				if err != nil || wm.MaxLastIndexSeq == 0 {
					b.Fatalf("err=%v wm=%+v", err, wm)
				}
			}
		})
	}
}

func BenchmarkScaleIncrementalSync(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("NoOp/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			opts := SyncOptions{Sources: []SourceRoot{{Agent: "codex", Roots: []string{fx.codexDir}}}}
			_, _ = Sync(ctx, fx.store, opts)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ev, err := Sync(ctx, fx.store, opts)
				if err != nil || ev.FilesScanned != 0 {
					b.Fatalf("err=%v scanned=%d", err, ev.FilesScanned)
				}
			}
		})
		b.Run(fmt.Sprintf("OneFileAppend/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			opts := SyncOptions{Sources: []SourceRoot{{Agent: "codex", Roots: []string{fx.codexDir}}}}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				fh, err := os.OpenFile(fx.firstJSONLPath, os.O_APPEND|os.O_WRONLY, 0o600)
				if err != nil {
					b.Fatal(err)
				}
				ts := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second).Format(time.RFC3339)
				lines := fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"task_started"}}`+"\n"+
					`{"type":"event_msg","timestamp":%q,"payload":{"type":"user_message","id":"app-%d","message":"Incremental append delta message #%d for benchmark."}}`+"\n"+
					`{"type":"event_msg","timestamp":%q,"payload":{"type":"task_complete"}}`+"\n", ts, ts, i, i, ts)
				if _, err := fh.WriteString(lines); err != nil {
					_ = fh.Close()
					b.Fatal(err)
				}
				_ = fh.Close()
				b.StartTimer()

				ev, err := Sync(ctx, fx.store, opts)
				if err != nil || ev.MessagesWritten != 1 {
					b.Fatalf("err=%v written=%d ev=%+v", err, ev.MessagesWritten, ev)
				}
			}
		})
	}
}

func BenchmarkScaleLocatorResolve(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("JSONL_Batch/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			uids := fx.jsonlUIDs[:n]
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for _, uid := range uids {
					res, err := fx.store.Resolve(ctx, ResolveRequest{MessageUID: uid})
					if err != nil || res.Status != "verified" {
						b.Fatalf("err=%v status=%s", err, res.Status)
					}
				}
			}
		})
		b.Run(fmt.Sprintf("Docs_Batch/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			uids := fx.docUIDs
			if len(uids) > n {
				uids = uids[:n]
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for _, uid := range uids {
					res, err := fx.store.Resolve(ctx, ResolveRequest{MessageUID: uid})
					if err != nil || res.Status != "verified" {
						b.Fatalf("err=%v status=%s", err, res.Status)
					}
				}
			}
		})
		b.Run(fmt.Sprintf("ExtSQLite_Batch/n=%d", n), func(b *testing.B) {
			fx := buildScaleFixture(b, n)
			uids := fx.sqliteUIDs
			if len(uids) > n {
				uids = uids[:n]
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for _, uid := range uids {
					res, err := fx.store.Resolve(ctx, ResolveRequest{MessageUID: uid})
					if err != nil || res.Status != "verified" {
						b.Fatalf("err=%v status=%s", err, res.Status)
					}
				}
			}
		})
	}
}
