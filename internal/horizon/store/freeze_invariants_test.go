package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestViewVersionsABAIndependentPublications(t *testing.T) {
	ctx := context.Background()
	st, err := OpenUnified(t.TempDir(), false)
	if err != nil {
		t.Fatalf("OpenUnified: %v", err)
	}
	defer st.Close()

	wdb, _, err := st.AuxDB(true)
	if err != nil {
		t.Fatalf("AuxDB: %v", err)
	}
	scope := ScopeKey(Scope{SourceIDs: []string{"src-hz"}})

	publish := func(gen int64, resVer, rawRev, snapText string) {
		t.Helper()
		tx, err := wdb.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		defer tx.Rollback()
		err = InsertViewVersionTx(ctx, tx, ViewVersionRecord{
			ViewID:             "view-aba",
			ScopeKey:           scope,
			Generation:         gen,
			ResultVersion:      resVer,
			RawRevision:        rawRev,
			SpecVersion:        1,
			SpecJSON:           `{"id":"view-aba"}`,
			SnapshotJSON:       `{"rawRevision":"` + rawRev + `","marker":"` + snapText + `"}`,
			DependencyManifest: `{"rawRevision":"` + rawRev + `"}`,
			PublishedOpID:      "op-" + snapText,
		}, 8)
		if err != nil {
			t.Fatalf("InsertViewVersionTx gen=%d: %v", gen, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit gen=%d: %v", gen, err)
		}
	}

	// Publish A -> B -> A across generations 1, 2, 3.
	publish(1, "ver-A", "rev-1", "pub1-A")
	publish(2, "ver-B", "rev-2", "pub2-B")
	publish(3, "ver-A", "rev-3", "pub3-A")

	all, err := st.ListViewVersions(ctx, "view-aba", scope)
	if err != nil {
		t.Fatalf("ListViewVersions: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("expected 3 distinct publication rows for A->B->A, got %d: %+v", len(all), all)
	}

	v1, err := st.GetViewVersionByGeneration(ctx, "view-aba", scope, 1)
	if err != nil {
		t.Fatalf("GetViewVersionByGeneration(1): %v", err)
	}
	if v1.Generation != 1 || v1.ResultVersion != "ver-A" || v1.RawRevision != "rev-1" || v1.PublishedOpID != "op-pub1-A" {
		t.Fatalf("gen 1 must preserve its own snapshot/manifest, got %+v", v1)
	}

	v3, err := st.GetViewVersionByGeneration(ctx, "view-aba", scope, 3)
	if err != nil {
		t.Fatalf("GetViewVersionByGeneration(3): %v", err)
	}
	if v3.Generation != 3 || v3.ResultVersion != "ver-A" || v3.RawRevision != "rev-3" || v3.PublishedOpID != "op-pub3-A" {
		t.Fatalf("gen 3 must preserve its own snapshot/manifest, got %+v", v3)
	}

	// Querying by content version A returns the latest matching publication (gen 3), NOT gen 3 label + gen 1 snapshot.
	latestA, err := st.GetViewVersion(ctx, "view-aba", scope, "ver-A")
	if err != nil {
		t.Fatalf("GetViewVersion(ver-A): %v", err)
	}
	if latestA.Generation != 3 || latestA.RawRevision != "rev-3" || latestA.PublishedOpID != "op-pub3-A" {
		t.Fatalf("GetViewVersion(ver-A) returned mismatched generation/snapshot: %+v", latestA)
	}

	matchesA, err := st.ListViewVersionsByResultVersion(ctx, "view-aba", scope, "ver-A")
	if err != nil || len(matchesA) != 2 || matchesA[0].Generation != 3 || matchesA[1].Generation != 1 {
		t.Fatalf("expected 2 publications [gen 3, gen 1] for ver-A, got %+v (err=%v)", matchesA, err)
	}
}

func TestLinkBackfillsCompositePKMultiScopeReuse(t *testing.T) {
	ctx := context.Background()
	st, err := OpenUnified(t.TempDir(), false)
	if err != nil {
		t.Fatalf("OpenUnified: %v", err)
	}
	defer st.Close()

	// Extraction cached once under extraction_key, reused across two distinct scopes.
	if err := st.SaveExtraction(ctx, DurableExtraction{
		CacheKey:    "ext-shared-1",
		SourceID:    "src-shared",
		RecordsJSON: `[]`,
		PayloadJSON: `{"threads":[]}`,
	}); err != nil {
		t.Fatalf("SaveExtraction: %v", err)
	}

	ws := "ws-travel"
	scopeDefault := Scope{}
	scopeWS := Scope{WorkspaceID: &ws}
	rec := LinkBackfillRecord{
		BackfillID:      "ext-shared-1", // legacy callers may still pass extraction_key here
		ExtractionKey:   "ext-shared-1",
		SourceID:        "src-shared",
		RecordsJSON:     `[]`,
		BatchMemoryJSON: `{"threads":[]}`,
		Status:          "pending",
		Reason:          "jev_conservative_fallback",
	}
	if err := st.EnqueueLinkBackfill(ctx, scopeDefault, rec); err != nil {
		t.Fatalf("enqueue default scope: %v", err)
	}
	if err := st.EnqueueLinkBackfill(ctx, scopeWS, rec); err != nil {
		t.Fatalf("enqueue workspace scope: %v", err)
	}

	defPending, err := st.ListPendingLinkBackfills(ctx, scopeDefault)
	if err != nil || len(defPending) != 1 {
		t.Fatalf("expected 1 pending in default scope, got %d (err=%v)", len(defPending), err)
	}
	wsPending, err := st.ListPendingLinkBackfills(ctx, scopeWS)
	if err != nil || len(wsPending) != 1 {
		t.Fatalf("expected 1 pending in workspace scope, got %d (err=%v)", len(wsPending), err)
	}

	// Verify scope_key and scope_json agree on BOTH rows.
	var parsedDef, parsedWS Scope
	if err := json.Unmarshal([]byte(defPending[0].ScopeJSON), &parsedDef); err != nil || ScopeKey(parsedDef) != defPending[0].ScopeKey {
		t.Fatalf("default row scope_key/scope_json mismatch: key=%s json=%s", defPending[0].ScopeKey, defPending[0].ScopeJSON)
	}
	if err := json.Unmarshal([]byte(wsPending[0].ScopeJSON), &parsedWS); err != nil || ScopeKey(parsedWS) != wsPending[0].ScopeKey {
		t.Fatalf("workspace row scope_key/scope_json mismatch: key=%s json=%s", wsPending[0].ScopeKey, wsPending[0].ScopeJSON)
	}

	scopes, err := st.ListPendingLinkBackfillScopes(ctx)
	if err != nil || len(scopes) != 2 {
		t.Fatalf("expected 2 distinct pending scopes, got %+v (err=%v)", scopes, err)
	}

	// Verifying workspace scope MUST NOT mark default scope verified.
	n, err := st.MarkLinkBackfillsVerifiedForScope(ctx, scopeWS, []string{"ext-shared-1"})
	if err != nil || n != 1 {
		t.Fatalf("MarkLinkBackfillsVerifiedForScope(ws): n=%d err=%v", n, err)
	}
	if got := st.CountPendingLinkBackfills(ctx, scopeWS); got != 0 {
		t.Fatalf("expected 0 pending in ws after verify, got %d", got)
	}
	if got := st.CountPendingLinkBackfills(ctx, scopeDefault); got != 1 {
		t.Fatalf("default scope pending row was erroneously verified! got %d", got)
	}
}

func TestTransactionalOutboxRollbackCrashAndConcurrentWorkers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("OpenUnified: %v", err)
	}
	ov, err := OpenOverlayForStore(st, dir, false)
	if err != nil {
		t.Fatalf("OpenOverlayForStore: %v", err)
	}

	// Seed baseline timeline token.
	baseState := EmptyTimelineState()
	baseState.Watermark = 1
	baseTok, err := ov.SaveTimelines(ctx, Scope{}, "", baseState)
	if err != nil {
		t.Fatalf("SaveTimelines base: %v", err)
	}

	// 1. Fault-inject enqueue failure -> entire conservative fold MUST roll back!
	wdb, _, _ := st.AuxDB(true)
	if err := ensureExtractionsSchema(ctx, wdb); err != nil {
		t.Fatalf("ensureExtractionsSchema: %v", err)
	}
	if _, err := wdb.ExecContext(ctx, `
		CREATE TRIGGER fail_backfill_enqueue
		BEFORE INSERT ON horizon_link_backfills
		BEGIN
			SELECT RAISE(ABORT, 'injected_outbox_enqueue_failure');
		END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	nextState := baseState
	nextState.Watermark = 2
	bf := LinkBackfillRecord{
		ExtractionKey:   "ext-outbox-1",
		SourceID:        "src-hz",
		RecordsJSON:     `[]`,
		BatchMemoryJSON: `{"threads":[]}`,
		Status:          "pending",
		Reason:          "jev_conservative_fallback",
	}
	if _, err := ov.SaveTimelinesAndEnqueueBackfills(ctx, st, Scope{}, baseTok, nextState, []LinkBackfillRecord{bf}); err == nil {
		t.Fatalf("expected SaveTimelinesAndEnqueueBackfills to fail under trigger")
	}
	afterFail, afterFailTok, err := ov.LoadTimelines(ctx, Scope{})
	if err != nil || afterFailTok != baseTok || afterFail.Watermark != 1 {
		t.Fatalf("fold was NOT rolled back on enqueue failure! watermark=%d tok=%s", afterFail.Watermark, afterFailTok)
	}
	if got := st.CountPendingLinkBackfills(ctx, Scope{}); got != 0 {
		t.Fatalf("expected 0 pending backfills after rollback, got %d", got)
	}

	// 2. Drop trigger -> atomic commit -> simulate immediate crash (close & reopen).
	if _, err := wdb.ExecContext(ctx, `DROP TRIGGER fail_backfill_enqueue`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	committedTok, err := ov.SaveTimelinesAndEnqueueBackfills(ctx, st, Scope{}, baseTok, nextState, []LinkBackfillRecord{bf})
	if err != nil {
		t.Fatalf("SaveTimelinesAndEnqueueBackfills: %v", err)
	}
	_ = ov.Close()
	_ = st.Close()

	st2, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("reopen OpenUnified: %v", err)
	}
	defer st2.Close()
	ov2, err := OpenOverlayForStore(st2, dir, false)
	if err != nil {
		t.Fatalf("reopen Overlay: %v", err)
	}
	defer ov2.Close()

	reloaded, reloadedTok, err := ov2.LoadTimelines(ctx, Scope{})
	if err != nil || reloadedTok != committedTok || reloaded.Watermark != 2 {
		t.Fatalf("reloaded timeline mismatch: wm=%d tok=%s err=%v", reloaded.Watermark, reloadedTok, err)
	}
	if got := st2.CountPendingLinkBackfills(ctx, Scope{}); got != 1 {
		t.Fatalf("expected 1 durable pending backfill after restart, got %d", got)
	}

	// 3. Two concurrent workers process the same pending item with the same base token:
	//    database MUST accept strictly ONCE.
	mergedA := reloaded
	mergedA.Watermark = 2
	mergedA.Calls = 1
	mergedB := reloaded
	mergedB.Watermark = 2
	mergedB.Calls = 2

	if _, err := ov2.SaveTimelinesAndVerifyBackfills(ctx, st2, Scope{}, reloadedTok, mergedA, true, []string{"ext-outbox-1"}); err != nil {
		t.Fatalf("worker 1 verify failed: %v", err)
	}
	if _, err := ov2.SaveTimelinesAndVerifyBackfills(ctx, st2, Scope{}, reloadedTok, mergedB, true, []string{"ext-outbox-1"}); !errors.Is(err, ErrBackfillConcurrentConflict) {
		t.Fatalf("worker 2 MUST fail with ErrBackfillConcurrentConflict, got %v", err)
	}
	// Even a no-op timeline worker racing on the same already-verified backfill MUST be rejected!
	finalState, finalTok, _ := ov2.LoadTimelines(ctx, Scope{})
	if finalState.Calls != 1 {
		t.Fatalf("expected worker 1 result preserved (Calls=1), got %d", finalState.Calls)
	}
	if _, err := ov2.SaveTimelinesAndVerifyBackfills(ctx, st2, Scope{}, finalTok, finalState, false, []string{"ext-outbox-1"}); !errors.Is(err, ErrBackfillConcurrentConflict) {
		t.Fatalf("duplicate verify with saveTimeline=false MUST fail with ErrBackfillConcurrentConflict, got %v", err)
	}
}

func TestOrderedLegacyMigrationV2ToV3AndUnresolvedScopeAudit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// Create a valid unified DB first, then downgrade its aux tables to legacy v2 schemas.
	stInit, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("OpenUnified init: %v", err)
	}
	_ = stInit.Close()

	dbPath := filepath.Join(dir, HorizonDBName)
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}

	defaultKey := ScopeKey(Scope{})
	ws := "ws-legacy-orphan"
	orphanKey := ScopeKey(Scope{WorkspaceID: &ws})
	viewScope := ScopeKey(Scope{SourceIDs: []string{"src-old"}})

	legacySetup := []string{
		`DELETE FROM schema_migrations WHERE version >= 3`,
		`DROP TABLE IF EXISTS view_versions`,
		`CREATE TABLE view_versions(
			view_id TEXT NOT NULL, scope TEXT NOT NULL, result_version TEXT NOT NULL,
			generation INTEGER NOT NULL, spec_version INTEGER NOT NULL DEFAULT 1,
			spec_json TEXT NOT NULL, snapshot_json TEXT NOT NULL, dependency_manifest_json TEXT NOT NULL,
			retained INTEGER NOT NULL DEFAULT 0, published_op_id TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
			PRIMARY KEY(view_id, scope, result_version)
		)`,
		`INSERT INTO view_versions VALUES('v-old', '` + viewScope + `', 'ver-1', 1, 1, '{"id":"v-old"}', '{"rawRevision":"raw-legacy-1"}', '{"rawRevision":"raw-legacy-1"}', 0, 'op-1', '2026-11-01T00:00:00Z')`,
		`DROP TABLE IF EXISTS view_subscriptions`,
		`CREATE TABLE view_subscriptions(
			consumer_id TEXT NOT NULL, view_id TEXT NOT NULL, scope TEXT NOT NULL,
			mode TEXT NOT NULL, pinned_version TEXT NOT NULL DEFAULT '', last_version TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL, PRIMARY KEY(consumer_id, view_id, scope)
		)`,
		`INSERT INTO view_subscriptions VALUES('agent-old', 'v-old', '` + viewScope + `', 'follow', '', 'ver-1', '2026-11-01T00:00:00Z')`,
		`DROP TABLE IF EXISTS horizon_link_backfills`,
		`CREATE TABLE horizon_link_backfills(
			backfill_id TEXT PRIMARY KEY,
			scope_key TEXT NOT NULL DEFAULT '',
			source_id TEXT NOT NULL DEFAULT '',
			extraction_key TEXT NOT NULL,
			records_json TEXT NOT NULL,
			batch_memory_json TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			reason TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			verified_at TEXT NOT NULL DEFAULT ''
		)`,
		// Legacy default-scope row (recoverable) AND legacy non-default workspace row (unrecoverable without scope_json).
		`INSERT INTO horizon_link_backfills VALUES('bf-default', '` + defaultKey + `', 'src-a', 'ext-def', '[]', '{}', 'pending', 'jev_down', '2026-11-01T00:00:00Z', '')`,
		`INSERT INTO horizon_link_backfills VALUES('bf-orphan', '` + orphanKey + `', 'src-b', 'ext-orph', '[]', '{}', 'pending', 'jev_down', '2026-11-01T00:00:01Z', '')`,
	}
	for _, stmt := range legacySetup {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			rawDB.Close()
			t.Fatalf("legacy setup failed on %q: %v", stmt, err)
		}
	}
	rawDB.Close()

	// Reopen via OpenUnified -> triggers ordered schema v3 migration!
	stMig, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("OpenUnified after legacy downgrade: %v", err)
	}
	defer stMig.Close()

	ver, err := BusinessSchemaVersion(ctx, stMig.readDB())
	if err != nil || ver != CurrentBusinessSchemaVersion {
		t.Fatalf("expected BusinessSchemaVersion=%d, got %d (err=%v)", CurrentBusinessSchemaVersion, ver, err)
	}

	// 1. view_versions migrated with raw_revision and (view_id, scope, generation) PK.
	vv, err := stMig.GetViewVersionByGeneration(ctx, "v-old", viewScope, 1)
	if err != nil || vv.RawRevision != "raw-legacy-1" {
		t.Fatalf("expected migrated view_versions row with raw_revision=raw-legacy-1, got %+v (err=%v)", vv, err)
	}

	// 2. Retired view_subscriptions / view_deliveries tables are dropped cleanly during migration.
	for _, retiredTbl := range []string{"view_subscriptions", "view_deliveries"} {
		if exists, qErr := sqliteTableExists(ctx, stMig.readDB(), retiredTbl); qErr != nil || exists {
			t.Fatalf("expected retired table %q to be dropped on migration, exists=%v err=%v", retiredTbl, exists, qErr)
		}
	}

	// 3. Legacy backfill scope reconciliation: default row auto-recovered; non-default row preserved & surfaced, NOT misrouted!
	pendingScopes, err := stMig.ListPendingLinkBackfillScopes(ctx)
	if err != nil || len(pendingScopes) != 1 || ScopeKey(pendingScopes[0]) != defaultKey {
		t.Fatalf("expected only recoverable default scope in ListPendingLinkBackfillScopes, got %+v (err=%v)", pendingScopes, err)
	}
	unresolved, err := stMig.ListUnresolvedLinkBackfills(ctx)
	if err != nil || len(unresolved) != 1 || unresolved[0].ScopeKey != orphanKey || unresolved[0].ExtractionKey != "ext-orph" {
		t.Fatalf("expected 1 preserved unresolved legacy row for orphan workspace, got %+v (err=%v)", unresolved, err)
	}
	// Verify the preserved non-default row is still queryable by its actual Scope once caller knows ws!
	wsRows, err := stMig.ListPendingLinkBackfills(ctx, Scope{WorkspaceID: &ws})
	if err != nil || len(wsRows) != 1 || wsRows[0].ExtractionKey != "ext-orph" {
		t.Fatalf("expected preserved non-default backfill row intact for ws-legacy-orphan, got %+v (err=%v)", wsRows, err)
	}
}

func TestLegacySplitStoreRejectedByRuntimeUntilMigrated(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	userDir := filepath.Join(root, "users", "u-split")

	// Legacy 3-DB split layout created before v1: records.db + memory-index.db + memory-views.db.
	st, err := Open(userDir, false)
	if err != nil {
		t.Fatalf("Open split store for fixture: %v", err)
	}
	ov, err := OpenOverlayForStore(st, userDir, false)
	if err != nil {
		t.Fatalf("OpenOverlayForStore split: %v", err)
	}
	bf := LinkBackfillRecord{
		ExtractionKey:   "ext-split-1",
		SourceID:        "src-split",
		RecordsJSON:     `[]`,
		BatchMemoryJSON: `{"threads":[]}`,
		Status:          "pending",
		Reason:          "jev_conservative_fallback",
	}
	if _, err := ov.SaveTimelinesAndEnqueueBackfills(ctx, st, Scope{}, "", EmptyTimelineState(), []LinkBackfillRecord{bf}); err == nil {
		t.Fatalf("expected SaveTimelinesAndEnqueueBackfills to reject non-unified split store")
	}
	_ = ov.Close()
	_ = st.Close()

	// Runtime OpenTenant MUST refuse unmigrated legacy split directories with ErrLegacySplitStore.
	if _, err := OpenTenant(userDir, false); !errors.Is(err, ErrLegacySplitStore) {
		t.Fatalf("expected ErrLegacySplitStore from OpenTenant on unmigrated split directory, got %v", err)
	}

	// Offline MigrateStorage converts split layout -> unified horizon.db, after which OpenTenant succeeds.
	rep, err := MigrateStorage(ctx, root)
	if err != nil || rep.Status != "ok" {
		t.Fatalf("MigrateStorage: %+v, err=%v", rep, err)
	}
	st2, err := OpenTenant(userDir, false)
	if err != nil {
		t.Fatalf("OpenTenant after migration: %v", err)
	}
	_ = st2.Close()
}

// P1-1: Legal v2 DB with duplicate (view_id, scope, generation) rows MUST abort
// v3 migration with a conflict report instead of silently dropping rows via INSERT OR REPLACE.
func TestV2ToV3MigrationAbortsOnDuplicateViewGeneration(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	stInit, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("OpenUnified init: %v", err)
	}
	_ = stInit.Close()

	dbPath := filepath.Join(dir, HorizonDBName)
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	viewScope := ScopeKey(Scope{SourceIDs: []string{"src-dup"}})
	for _, stmt := range []string{
		`DELETE FROM schema_migrations WHERE version >= 3`,
		`DROP TABLE IF EXISTS view_versions`,
		`CREATE TABLE view_versions(
			view_id TEXT NOT NULL, scope TEXT NOT NULL, result_version TEXT NOT NULL,
			generation INTEGER NOT NULL, spec_version INTEGER NOT NULL DEFAULT 1,
			spec_json TEXT NOT NULL, snapshot_json TEXT NOT NULL, dependency_manifest_json TEXT NOT NULL,
			retained INTEGER NOT NULL DEFAULT 0, published_op_id TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL,
			PRIMARY KEY(view_id, scope, result_version)
		)`,
		`INSERT INTO view_versions VALUES('v-dup', '` + viewScope + `', 'ver-1a', 1, 1, '{"id":"v-dup"}', '{"rawRevision":"r1"}', '{"rawRevision":"r1"}', 0, 'op-1', '2026-11-01T00:00:00Z')`,
		`INSERT INTO view_versions VALUES('v-dup', '` + viewScope + `', 'ver-1b', 1, 1, '{"id":"v-dup"}', '{"rawRevision":"r2"}', '{"rawRevision":"r2"}', 0, 'op-2', '2026-11-02T00:00:00Z')`,
	} {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			rawDB.Close()
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	rawDB.Close()

	stMig, err := OpenUnified(dir, false)
	if err == nil {
		stMig.Close()
		t.Fatalf("expected OpenUnified v3 migration to abort on duplicate (view_id, scope, generation)")
	}
	if !errors.Is(err, ErrViewVersionMigrationConflict) {
		t.Fatalf("expected ErrViewVersionMigrationConflict, got: %v", err)
	}

	// Verify rollback left BOTH original rows intact in view_versions!
	checkDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("reopen raw sqlite: %v", err)
	}
	defer checkDB.Close()
	var cnt int
	if err := checkDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM view_versions WHERE view_id = 'v-dup'`).Scan(&cnt); err != nil || cnt != 2 {
		t.Fatalf("migration rollback must preserve both original rows, got count=%d err=%v", cnt, err)
	}
}

// P1-2 (store layer): Same (view_id, scope, generation) with different content MUST fail with ErrViewVersionConflict.
func TestInsertViewVersionRejectsDifferentContentAtSameGeneration(t *testing.T) {
	ctx := context.Background()
	st, err := OpenUnified(t.TempDir(), false)
	if err != nil {
		t.Fatalf("OpenUnified: %v", err)
	}
	defer st.Close()
	wdb, _, _ := st.AuxDB(true)
	scope := ScopeKey(Scope{SourceIDs: []string{"src-c"}})

	tx1, _ := wdb.BeginTx(ctx, nil)
	if err := InsertViewVersionTx(ctx, tx1, ViewVersionRecord{
		ViewID: "v-c", ScopeKey: scope, Generation: 1, ResultVersion: "ver-A", RawRevision: "r1",
		SpecJSON: `{"id":"v-c"}`, SnapshotJSON: `{"x":1}`, DependencyManifest: `{"rawRevision":"r1"}`,
	}, 8); err != nil {
		t.Fatalf("insert gen 1: %v", err)
	}
	_ = tx1.Commit()

	tx2, _ := wdb.BeginTx(ctx, nil)
	err = InsertViewVersionTx(ctx, tx2, ViewVersionRecord{
		ViewID: "v-c", ScopeKey: scope, Generation: 1, ResultVersion: "ver-B", RawRevision: "r2",
		SpecJSON: `{"id":"v-c"}`, SnapshotJSON: `{"x":2}`, DependencyManifest: `{"rawRevision":"r2"}`,
	}, 8)
	_ = tx2.Rollback()
	if !errors.Is(err, ErrViewVersionConflict) {
		t.Fatalf("expected ErrViewVersionConflict on different content at same generation, got: %v", err)
	}
}

// P2-2: Conflicting non-empty scope_json on BOTH default and non-default rows MUST be
// preserved untouched as original evidence and BOTH surfaced by ListUnresolvedLinkBackfills.
func TestMigrationPreservesContradictoryScopeEvidence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	stInit, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("OpenUnified init: %v", err)
	}
	_ = stInit.Close()

	dbPath := filepath.Join(dir, HorizonDBName)
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defaultKey := ScopeKey(Scope{})
	ws := "ws-conflict"
	wsKey := ScopeKey(Scope{WorkspaceID: &ws})
	for _, stmt := range []string{
		`DELETE FROM schema_migrations WHERE version >= 3`,
		`DROP TABLE IF EXISTS horizon_link_backfills`,
		`CREATE TABLE horizon_link_backfills(
			backfill_id TEXT PRIMARY KEY,
			scope_key TEXT NOT NULL DEFAULT '',
			scope_json TEXT NOT NULL DEFAULT '',
			source_id TEXT NOT NULL DEFAULT '',
			extraction_key TEXT NOT NULL,
			records_json TEXT NOT NULL,
			batch_memory_json TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			reason TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			verified_at TEXT NOT NULL DEFAULT ''
		)`,
		// Contradiction 1: scope_key is default, but scope_json points to ws-conflict.
		`INSERT INTO horizon_link_backfills VALUES('bf-c1', '` + defaultKey + `', '{"workspaceId":"ws-conflict"}', 'src-a', 'ext-c1', '[]', '{}', 'pending', 'jev_down', '2026-11-01T00:00:00Z', '')`,
		// Contradiction 2: scope_key is ws-conflict, but scope_json is "{}".
		`INSERT INTO horizon_link_backfills VALUES('bf-c2', '` + wsKey + `', '{}', 'src-b', 'ext-c2', '[]', '{}', 'pending', 'jev_down', '2026-11-01T00:00:01Z', '')`,
	} {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			rawDB.Close()
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	rawDB.Close()

	stMig, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("OpenUnified after conflicting rows: %v", err)
	}
	defer stMig.Close()

	// Neither contradictory row should be auto-executed.
	runnable, err := stMig.ListPendingLinkBackfillScopes(ctx)
	if err != nil || len(runnable) != 0 {
		t.Fatalf("contradictory rows MUST NOT become executable, got runnable=%+v err=%v", runnable, err)
	}
	// BOTH rows must appear in unresolved audit with their original scope_json preserved untouched!
	unresolved, err := stMig.ListUnresolvedLinkBackfills(ctx)
	if err != nil || len(unresolved) != 2 {
		t.Fatalf("expected BOTH contradictory rows in ListUnresolvedLinkBackfills, got %+v (err=%v)", unresolved, err)
	}
	byKey := map[string]UnresolvedLinkBackfill{}
	for _, u := range unresolved {
		byKey[u.ExtractionKey] = u
	}
	if byKey["ext-c1"].ScopeKey != defaultKey || byKey["ext-c1"].ScopeJSON != `{"workspaceId":"ws-conflict"}` {
		t.Fatalf("original evidence overwritten on ext-c1: %+v", byKey["ext-c1"])
	}
	if byKey["ext-c2"].ScopeKey != wsKey || byKey["ext-c2"].ScopeJSON != `{}` {
		t.Fatalf("original evidence overwritten on ext-c2: %+v", byKey["ext-c2"])
	}
}

// P2-3: SaveExtraction MUST NOT scan horizon_link_backfills on every write.
// Even with 10,000 verified rows in horizon_link_backfills, median SaveExtraction
// latency must remain sub-millisecond (regression previously 6.3ms vs 0.06ms).
func TestSaveExtractionConstantTimeWith10KBackfills(t *testing.T) {
	ctx := context.Background()
	st, err := OpenUnified(t.TempDir(), false)
	if err != nil {
		t.Fatalf("OpenUnified: %v", err)
	}
	defer st.Close()

	wdb, _, _ := st.AuxDB(true)
	tx, err := wdb.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO horizon_link_backfills(scope_key, extraction_key, backfill_id, scope_json, source_id, records_json, batch_memory_json, status, reason, created_at, verified_at)
		 VALUES(?, ?, ?, '{}', 'src-perf', '[]', '{}', 'verified', 'ok', '2026-11-01T00:00:00Z', '2026-11-01T00:00:01Z')`)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defaultKey := ScopeKey(Scope{})
	for i := 0; i < 10000; i++ {
		ek := fmt.Sprintf("ext-perf-%05d", i)
		if _, err := stmt.ExecContext(ctx, defaultKey, ek, ek); err != nil {
			t.Fatalf("seed row %d: %v", i, err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit 10k rows: %v", err)
	}

	// Warm once then measure 25 SaveExtraction writes.
	rec := DurableExtraction{
		CacheKey:    "ext-hot-key",
		SourceID:    "src-perf",
		ModelSig:    "m",
		RecordsJSON: `[]`,
		PayloadJSON: `{"memory":{}}`,
	}
	if err := st.SaveExtraction(ctx, rec); err != nil {
		t.Fatalf("warm SaveExtraction: %v", err)
	}
	durations := make([]time.Duration, 0, 25)
	for i := 0; i < 25; i++ {
		t0 := time.Now()
		if err := st.SaveExtraction(ctx, rec); err != nil {
			t.Fatalf("SaveExtraction %d: %v", i, err)
		}
		durations = append(durations, time.Since(t0))
	}
	slices.Sort(durations)
	median := durations[len(durations)/2]
	if median > 2*time.Millisecond {
		t.Fatalf("SaveExtraction median latency regressed with 10K backfill rows: got %v (want <2ms)", median)
	}
}

