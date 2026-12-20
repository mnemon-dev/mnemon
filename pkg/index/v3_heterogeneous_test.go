package index

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestV3_MigrateLegacyV2Database(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy_v2.db")

	rawDB, err := sql.Open("sqlite", sqliteURI(dbPath, ""))
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	if _, err := rawDB.Exec(ddlSchemaV2); err != nil {
		t.Fatalf("exec ddl v2: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, kv := range [][2]string{{"schema_version", "2"}, {"index_generation", "legacygen"}, {"global_index_seq", "5"}, {"inserted_since_merge", "0"}} {
		if _, err := rawDB.Exec(`INSERT INTO idx_meta(key,value,updated_at) VALUES (?,?,?)`, kv[0], kv[1], now); err != nil {
			t.Fatalf("seed meta: %v", err)
		}
	}
	if _, err := rawDB.Exec(`INSERT INTO idx_sessions (session_uid,agent,native_session_id,cwd,status,updated_at) VALUES ('s-legacy','codex','n1','/tmp/ws','active',?)`, now); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	_ = rawDB.Close()

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open v2 db with v3 failed: %v", err)
	}
	defer store.Close()

	rep, err := store.Status(ctx, false)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if rep.SchemaVersion != 3 {
		t.Fatalf("expected SchemaVersion=3, got %d", rep.SchemaVersion)
	}
	if rep.Sessions != 1 {
		t.Fatalf("expected legacy session preserved, got %d", rep.Sessions)
	}
	if !dbTableHasColumn(ctx, store.DB(), "", "idx_sessions", "device_id") {
		t.Fatalf("expected idx_sessions.device_id after v3 migration")
	}
	if !dbSchemaHasTable(ctx, store.DB(), "", "idx_docs") || !dbSchemaHasTable(ctx, store.DB(), "", "idx_route_stores") {
		t.Fatalf("expected v3 tables idx_docs and idx_route_stores after migration")
	}
}

func TestV3_MarkdownASTAndSyncDirectory(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	wikiDir := filepath.Join(dir, "wiki")
	if err := os.MkdirAll(wikiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mdPath := filepath.Join(wikiDir, "sync-architecture.md")
	mdContent := strings.Join([]string{
		"---",
		"title: Mnemon 同步架构指南",
		"tags: [tailscale, cloud, sqlite]",
		"---",
		"# 总览",
		"采用单核同构架构。",
		"```bash",
		"# 这不是标题，而是代码注释",
		"echo hello",
		"```",
		"## Edge 与 Hub 协议",
		"从机只保留轻量游标并推送 POST /api/v1/ingest 到中心 Hub。",
		"### 冲突与冷归档",
		"超过 180 天的历史对话导出压缩冷归档。",
	}, "\n")
	if err := os.WriteFile(mdPath, []byte(mdContent), 0o644); err != nil {
		t.Fatal(err)
	}

	title, fmJSON, tags, secs := ParseMarkdownSections(mdPath, mdContent)
	if title != "Mnemon 同步架构指南" {
		t.Fatalf("unexpected title: %q", title)
	}
	if !strings.Contains(fmJSON, "tailscale") || !strings.Contains(tags, "sqlite") {
		t.Fatalf("unexpected frontmatter/tags: %s / %s", fmJSON, tags)
	}
	if len(secs) != 3 {
		t.Fatalf("expected 3 AST heading sections (ignoring fenced # comment), got %d: %+v", len(secs), secs)
	}
	if secs[1].HeadingPath != "总览 > Edge 与 Hub 协议" {
		t.Fatalf("unexpected heading path: %q", secs[1].HeadingPath)
	}
	if secs[2].HeadingPath != "总览 > Edge 与 Hub 协议 > 冲突与冷归档" {
		t.Fatalf("unexpected nested heading path: %q", secs[2].HeadingPath)
	}

	store, err := Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ing, err := store.SyncMarkdownDirectory(ctx, "wiki-main", "mac-studio", wikiDir, "mnemon/docs")
	if err != nil {
		t.Fatalf("SyncMarkdownDirectory: %v", err)
	}
	if ing.DocsWritten != 1 || ing.SectionsWritten != 3 {
		t.Fatalf("unexpected ingest counts: %+v", ing)
	}

	guard := NewGuard(store.Path(), "")
	defer guard.Close()

	sRes, err := guard.Search(ctx, SearchRequest{Query: "轻量游标", Scope: Scope{All: true}, Mode: "docs", Limit: 5})
	if err != nil {
		t.Fatalf("Search docs: %v", err)
	}
	if sRes.RowCount == 0 {
		t.Fatalf("expected doc search match for 轻量游标")
	}
	secUID, _ := sRes.Rows[0]["section_uid"].(string)
	if secUID == "" {
		t.Fatalf("missing section_uid in doc search row: %+v", sRes.Rows[0])
	}

	res, err := store.Resolve(ctx, ResolveRequest{MessageUID: secUID})
	if err != nil {
		t.Fatalf("Resolve doc section: %v", err)
	}
	if res.SourceKind != "wiki_md" || res.Status != "verified" || !res.HashVerified {
		t.Fatalf("expected verified wiki_md resolution, got %+v", res)
	}
	if res.HeadingPath != "总览 > Edge 与 Hub 协议" || res.StartLine <= 1 {
		t.Fatalf("unexpected heading/lines: %+v", res)
	}
}

func TestV3_MultiDeviceIngestAndClassAExternalSQLiteAttach(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := Open(filepath.Join(dir, "hub_index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	extPath := filepath.Join(dir, "legacy_mnemon.db")
	extDB, err := sql.Open("sqlite", sqliteURI(extPath, ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := extDB.Exec(`CREATE TABLE legacy_facts (fact_id TEXT PRIMARY KEY, topic TEXT, value TEXT);
		INSERT INTO legacy_facts VALUES ('lf-1', 'recording-studio', 'F2 room 14:20 confirmed');`); err != nil {
		t.Fatal(err)
	}
	_ = extDB.Close()

	ing, err := store.CommitIngest(ctx, IngestBatch{
		DeviceID: "macbook-air",
		StoreID:  "edge-macbook",
		Stores: []RouteStore{
			{StoreID: "legacy-mnemon", Kind: "sqlite_ro", Name: "Legacy Mnemon", URI: extPath, Enabled: true},
			{StoreID: "mem0-cloud", Kind: "mcp_ro", Name: "Mem0 Cloud", URI: "http://127.0.0.1:9999/mcp", Enabled: true, Config: map[string]any{"allowedTools": []string{"search_memories"}}},
		},
		Sessions: []SessionInput{{
			SessionUID:      "sess-edge-1",
			Agent:           "codex",
			NativeSessionID: "nat-1",
			CWD:             "/work/alpha",
			Title:           "Studio Schedule",
			DeviceID:        "macbook-air",
			StoreID:         "edge-macbook",
			Messages: []MessageInput{
				{MessageUID: "msg-edge-1", NativeMsgID: "m1", Role: "user", Ordinal: 1, CreatedAt: "2026-12-01T10:00:00Z", DialogueText: "Recording studio booking is moving to F2 at 14:20.", LocatorKind: "jsonl_offset", SourceLocator: `{"byteOffset":0,"byteLen":48}`},
			},
		}},
		Documents: []DocumentInput{{
			Path:        "/notes/studio.md",
			DeviceID:    "macbook-air",
			StoreID:     "edge-notes",
			RawMarkdown: "# Studio\nBackup room is B3 if F2 is occupied.",
		}},
	})
	if err != nil {
		t.Fatalf("CommitIngest: %v", err)
	}
	if ing.MessagesWritten != 1 || ing.DocsWritten != 1 || ing.StoresUpserted != 2 {
		t.Fatalf("unexpected ingest result: %+v", ing)
	}

	guard := NewGuard(store.Path(), "")
	defer guard.Close()

	qStores, err := guard.Query(ctx, QueryRequest{SQL: `SELECT store_id, kind, trust_level FROM route_stores ORDER BY store_id`, Scope: Scope{All: true}})
	if err != nil {
		t.Fatalf("query route_stores: %v", err)
	}
	if qStores.RowCount < 3 {
		t.Fatalf("expected >=3 route_stores, got %d (%+v)", qStores.RowCount, qStores.Rows)
	}

	hidden, err := guard.Query(ctx, QueryRequest{SQL: `SELECT store_id,length(uri) AS n FROM route_stores WHERE kind='mcp_ro'`, Scope: Scope{All: true}})
	if err != nil || len(hidden.Rows) != 1 || hidden.Rows[0]["store_id"] != "mem0-cloud" || hidden.Rows[0]["n"] != int64(0) {
		t.Fatalf("MCP route projection: rows=%v err=%v", hidden.Rows, err)
	}

	qExt, err := guard.Query(ctx, QueryRequest{SQL: `SELECT schema_alias, table_name, columns FROM ext_schemas`, Scope: Scope{All: true}})
	if err != nil {
		t.Fatalf("query ext_schemas: %v", err)
	}
	if qExt.RowCount != 1 || qExt.Rows[0]["schema_alias"] != "ext_legacy_mnemon" || qExt.Rows[0]["table_name"] != "legacy_facts" {
		t.Fatalf("unexpected ext_schemas: %+v", qExt.Rows)
	}

	qJoin, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT lf.fact_id, lf.value, m.message_uid FROM ext_legacy_mnemon.legacy_facts lf JOIN messages m ON m.dialogue_text LIKE '%14:20%'`,
		Scope: Scope{All: true},
	})
	if err != nil {
		t.Fatalf("cross-db JOIN: %v", err)
	}
	if qJoin.RowCount != 1 || qJoin.Rows[0]["fact_id"] != "lf-1" || qJoin.Rows[0]["message_uid"] != "msg-edge-1" {
		t.Fatalf("unexpected cross-db join rows: %+v", qJoin.Rows)
	}

	if _, werr := guard.Query(ctx, QueryRequest{SQL: `DELETE FROM ext_legacy_mnemon.legacy_facts`, Scope: Scope{All: true}}); werr == nil {
		t.Fatalf("expected DELETE on external attached DB to be rejected")
	}

	sAll, err := guard.Search(ctx, SearchRequest{Query: "F2", Scope: Scope{All: true}, Mode: "all", Limit: 10})
	if err != nil {
		t.Fatalf("search all: %v", err)
	}
	if sAll.RowCount < 2 {
		t.Fatalf("expected both chat and wiki_md matches for F2, got %d: %+v", sAll.RowCount, sAll.Rows)
	}
}

func TestV3_ColdArchiveAndPruneHot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	_, err = store.CommitIngest(ctx, IngestBatch{
		DeviceID: "mac-mini",
		Sessions: []SessionInput{{
			SessionUID: "sess-age", Agent: "claude", NativeSessionID: "n-age", CWD: "/work/app",
			Messages: []MessageInput{
				{MessageUID: "msg-old", NativeMsgID: "m1", Role: "user", Ordinal: 1, CreatedAt: "2025-01-10T08:00:00Z", DialogueText: "Old archived discussion from last year."},
				{MessageUID: "msg-hot", NativeMsgID: "m2", Role: "user", Ordinal: 2, CreatedAt: "2026-12-05T08:00:00Z", DialogueText: "Recent active discussion this week."},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	archRes, err := store.ArchiveColdMessages(ctx, ColdArchiveOptions{
		ArchiveDir: filepath.Join(dir, "cold"),
		BeforeTime: "2026-01-01T00:00:00Z",
		PruneHot:   true,
	})
	if err != nil {
		t.Fatalf("ArchiveColdMessages: %v", err)
	}
	if archRes.ArchivedCount != 1 || archRes.PrunedCount != 1 || archRes.CompressedBytes <= 0 {
		t.Fatalf("unexpected archive result: %+v", archRes)
	}
	if _, err := os.Stat(archRes.ArchivePath); err != nil {
		t.Fatalf("cold archive file missing: %v", err)
	}

	rep, err := store.Status(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Messages != 1 {
		t.Fatalf("expected 1 remaining hot message after prune, got %d", rep.Messages)
	}
	cats, err := store.QueryRouteCatalog(ctx, "", "parquet_cold", "", 10)
	if err != nil || len(cats) != 1 {
		t.Fatalf("expected 1 cold catalog entry, got %d (err=%v)", len(cats), err)
	}
}
