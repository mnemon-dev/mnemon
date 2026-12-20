package store

import (
	"context"
	"database/sql"
	"testing"
)

func TestHzViewsAtomicProjectionOnRecordAndTimelineWrites(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ov, err := OpenOverlay(OverlayPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ov.Close()

	_, err = st.RegisterSource(ctx, ov, RegisterSourceRequest{SourceSpec: SourceSpec{ID: "codex-ws", Writes: "replace", Consolidation: "manual"}})
	if err != nil {
		t.Fatal(err)
	}
	msgText := "周五正式确认灰度比例从 5% 改为 10%，按 10% 发布。"
	locator := "session://codex/sess-fri#user/m12"
	doc, err := st.PutSourceDocument(ctx, PutSourceDocumentRequest{
		SourceID: "codex-ws",
		ID:       "doc-fri",
		Role:     "user",
		Content:  msgText,
		Locator:  locator,
		EventAt:  "2026-12-05T10:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Records) == 0 {
		t.Fatal("expected at least 1 chunk record")
	}
	chunkID := doc.Records[0].ID

	var gotLocator, gotHash, gotRole string
	var gotStart, gotEnd int
	err = st.readDB().QueryRowContext(ctx, `
		SELECT r.locator, r.content_hash, r.role, c.start_byte, c.end_byte
		FROM hz_chunks c
		JOIN hz_records r ON r.record_id = c.record_id
		WHERE c.chunk_id = ?
	`, chunkID).Scan(&gotLocator, &gotHash, &gotRole, &gotStart, &gotEnd)
	if err != nil {
		t.Fatalf("query hz_chunks JOIN hz_records: %v", err)
	}
	if gotLocator != locator || gotHash != hzContentHash32(msgText) || gotRole != "user" || gotEnd != len(msgText) {
		t.Fatalf("unexpected hz_records/hz_chunks row: locator=%q hash=%q role=%q [%d,%d)", gotLocator, gotHash, gotRole, gotStart, gotEnd)
	}

	state := EmptyTimelineState()
	state.Memory.Threads = []Thread{{ID: "t-rollout", Title: "Canary Rollout"}}
	state.Memory.Events = []Event{{
		Thread:  "t-rollout",
		Date:    "2026-12-05",
		Text:    "正式确认灰度比例提升至 10%",
		Records: []string{chunkID},
	}}
	state.Memory.FactOrder = []string{"canary_rollout_pct"}
	state.Memory.Facts["canary_rollout_pct"] = []FactValue{
		{Value: "5%", Date: "2026-12-01", Records: []string{chunkID}},
		{Value: "10%", Date: "2026-12-05", Records: []string{chunkID}},
	}
	if _, err := ov.SaveTimelines(ctx, Scope{}, "", state); err != nil {
		t.Fatalf("SaveTimelines: %v", err)
	}

	rows, err := st.readDB().QueryContext(ctx, `
		SELECT f.key, f.value, f.status, f.supersedes_fact_id, r.locator, c.start_byte, c.end_byte
		FROM hz_facts f
		JOIN hz_evidence e ON e.target_id = f.fact_id AND e.target_kind = 'fact'
		JOIN hz_chunks c ON c.chunk_id = e.chunk_id
		JOIN hz_records r ON r.record_id = c.record_id
		WHERE f.key = 'canary_rollout_pct'
		ORDER BY f.updated_at ASC, f.supersedes_fact_id ASC
	`)
	if err != nil {
		t.Fatalf("join hz_* tables: %v", err)
	}
	defer rows.Close()
	type factRow struct {
		key, val, status, sup, loc string
		sb, eb                     int
	}
	var got []factRow
	for rows.Next() {
		var fr factRow
		if err := rows.Scan(&fr.key, &fr.val, &fr.status, &fr.sup, &fr.loc, &fr.sb, &fr.eb); err != nil {
			t.Fatal(err)
		}
		got = append(got, fr)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 projected facts (5%% superseded -> 10%% confirmed), got %+v", got)
	}
	if got[0].val != "5%" || got[0].status != "superseded" || got[1].val != "10%" || got[1].status != "confirmed" || got[1].sup == "" {
		t.Fatalf("unexpected fact supersession chain: %+v", got)
	}
	if got[1].loc != locator {
		t.Fatalf("expected locator %q, got %q", locator, got[1].loc)
	}

	var evCount int
	if err := st.readDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM hz_events`).Scan(&evCount); err != nil || evCount != 1 {
		t.Fatalf("expected 1 hz_event, got err=%v count=%d", err, evCount)
	}
	_ = sql.ErrNoRows
}

func TestRetroactiveTimeRangeCompactionAndSameDayOriginOrdering(t *testing.T) {

	state := EmptyTimelineState()
	state.CompleteSourceBatch([]PendingRecord{
		{ID: "rec-jan", Version: 1, SourceID: "ws-proj", EventAt: "2026-01-10T09:00:00Z"},
		{ID: "rec-fri", Version: 2, SourceID: "ws-proj", EventAt: "2026-12-05T15:00:00Z"},
	}, false)
	state.Memory = TimelineMemory{
		Threads: []Thread{{ID: "t1", Title: "历史架构"}, {ID: "t2", Title: "发布灰度"}},
		Events: []Event{
			{Thread: "t1", Date: "2026-01-10", Text: "确定基础架构", Records: []string{"rec-jan"}},
			{Thread: "t2", Date: "2026-12-05", Text: "周五确认灰度 10%", Records: []string{"rec-fri"}},
		},
		Facts: map[string][]FactValue{
			"基础架构": {{Value: "SQLite", Date: "2026-01-10", Records: []string{"rec-jan"}}},
			"灰度比例": {{Value: "10%", Date: "2026-12-05", Records: []string{"rec-fri"}}},
		},
		FactOrder: []string{"基础架构", "灰度比例"},
	}

	if ev := state.CompactRetroactiveOverlap("ws-proj", "2026-12-06T08:00:00Z"); len(ev) != 0 {
		t.Fatalf("expected zero compaction for monotonic forward append, got evicted=%v", ev)
	}
	if state.SourceRanges["ws-proj"].Compactions != 0 {
		t.Fatalf("expected 0 compactions, got %+v", state.SourceRanges["ws-proj"])
	}

	evicted := state.CompactRetroactiveOverlap("ws-proj", "2026-12-03T12:00:00Z")
	if len(evicted) != 1 || evicted[0] != "rec-fri" {
		t.Fatalf("expected only rec-fri evicted, got %v", evicted)
	}
	if _, stillJan := state.SourceProcessed["rec-jan"]; !stillJan {
		t.Fatalf("expected unaffected prefix rec-jan preserved in SourceProcessed")
	}
	if _, stillFri := state.SourceProcessed["rec-fri"]; stillFri {
		t.Fatalf("expected overlapping suffix rec-fri removed from SourceProcessed for re-interleaving")
	}
	if len(state.Memory.Facts["基础架构"]) != 1 || len(state.Memory.Facts["灰度比例"]) != 0 {
		t.Fatalf("expected prefix fact preserved and overlapping fact pruned, got %+v", state.Memory.Facts)
	}
	if rng := state.SourceRanges["ws-proj"]; rng.MaxEventAt != "2026-01-10T09:00:00Z" || rng.Compactions != 1 {
		t.Fatalf("unexpected shrunk SourceRange after compaction: %+v", rng)
	}

	ctx := context.Background()
	dir := t.TempDir()
	st, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ov, err := OpenOverlay(OverlayPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ov.Close()

	if _, err := st.RegisterSource(ctx, ov, RegisterSourceRequest{SourceSpec: SourceSpec{ID: "ws-sameday", Writes: "replace", Consolidation: "manual"}}); err != nil {
		t.Fatal(err)
	}
	docFri15, err := st.PutSourceDocument(ctx, PutSourceDocumentRequest{
		SourceID: "ws-sameday",
		ID:       "doc-fri-15",
		Role:     "user",
		Content:  "周五下午拍板 10%",
		Locator:  "session://codex/s-fri#user/m2",
		EventAt:  "2026-12-05T15:00:00Z",
	})
	if err != nil || len(docFri15.Records) == 0 {
		t.Fatalf("put doc-fri-15: err=%v", err)
	}
	docFri10, err := st.PutSourceDocument(ctx, PutSourceDocumentRequest{
		SourceID: "ws-sameday",
		ID:       "doc-fri-10",
		Role:     "user",
		Content:  "周五上午提议 5%",
		Locator:  "session://codex/s-fri#user/m1",
		EventAt:  "2026-12-05T10:00:00Z",
	})
	if err != nil || len(docFri10.Records) == 0 {
		t.Fatalf("put doc-fri-10: err=%v", err)
	}

	tl := EmptyTimelineState()
	tl.Memory = TimelineMemory{
		Facts: map[string][]FactValue{

			"灰度比例": {
				{Value: "10%", Date: "2026-12-05", Records: []string{docFri15.Records[0].ID}},
				{Value: "5%", Date: "2026-12-05", Records: []string{docFri10.Records[0].ID}},
			},
		},
		FactOrder: []string{"灰度比例"},
	}
	if _, err := ov.SaveTimelines(ctx, Scope{}, "", tl); err != nil {
		t.Fatal(err)
	}
	rows, err := st.readDB().QueryContext(ctx, `SELECT fact_id, value, status, supersedes_fact_id FROM hz_facts WHERE key = '灰度比例' ORDER BY updated_at ASC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type fRow struct{ id, val, status, sup string }
	var out []fRow
	for rows.Next() {
		var r fRow
		if err := rows.Scan(&r.id, &r.val, &r.status, &r.sup); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if len(out) != 2 || out[0].val != "5%" || out[0].status != "superseded" || out[1].val != "10%" || out[1].status != "confirmed" || out[1].sup != out[0].id || out[0].sup != "" {
		t.Fatalf("expected same-day origin timestamps to order 5%%(superseded) -> 10%%(confirmed), got %+v", out)
	}
}

func TestHzDirectivesProjectionStableIDAndMigrationBackfill(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	ov, err := OpenOverlay(OverlayPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RegisterSource(ctx, ov, RegisterSourceRequest{SourceSpec: SourceSpec{ID: "ws-dir", Writes: "replace", Consolidation: "manual"}}); err != nil {
		t.Fatal(err)
	}
	doc, err := st.PutSourceDocument(ctx, PutSourceDocumentRequest{
		SourceID: "ws-dir",
		ID:       "doc-dir-1",
		Role:     "user",
		Content:  "以后回复一律结论先行，不要附带冗余客套。",
		Locator:  "session://codex/s-dir#user/m1",
		EventAt:  "2026-12-06T09:30:00Z",
	})
	if err != nil || len(doc.Records) == 0 {
		t.Fatalf("put doc: err=%v", err)
	}
	chunkID := doc.Records[0].ID

	tl := EmptyTimelineState()
	tl.Memory.Threads = []Thread{{ID: "t-comm", Title: "沟通规范"}}
	tl.Memory.Directives = []Directive{
		{Text: "回复一律结论先行，不要附带冗余客套。", Date: "2026-12-06", Thread: "t-comm", Records: []string{chunkID}},
		{Text: "未经用户确认禁止执行 git push。", Date: "2026-12-06", Records: []string{chunkID}},
	}
	tok1, err := ov.SaveTimelines(ctx, Scope{}, "", tl)
	if err != nil {
		t.Fatalf("SaveTimelines 1: %v", err)
	}

	readDirMap := func(db *sql.DB) map[string]struct{ threadID, date, updatedAt, locator string } {
		rows, qErr := db.QueryContext(ctx, `
			SELECT d.directive_id, d.thread_id, d.text, d.date, d.updated_at, COALESCE(r.locator, '')
			FROM hz_directives d
			LEFT JOIN hz_evidence e ON e.target_kind = 'directive' AND e.target_id = d.directive_id
			LEFT JOIN hz_chunks c ON c.chunk_id = e.chunk_id
			LEFT JOIN hz_records r ON r.record_id = c.record_id
		`)
		if qErr != nil {
			t.Fatalf("query hz_directives: %v", qErr)
		}
		defer rows.Close()
		out := map[string]struct{ threadID, date, updatedAt, locator string }{}
		for rows.Next() {
			var id, tid, txt, dt, upd, loc string
			if sErr := rows.Scan(&id, &tid, &txt, &dt, &upd, &loc); sErr != nil {
				t.Fatal(sErr)
			}
			out[id] = struct{ threadID, date, updatedAt, locator string }{tid, dt, upd, loc}
		}
		return out
	}

	first := readDirMap(st.readDB())
	if len(first) != 2 {
		t.Fatalf("expected 2 projected directives, got %+v", first)
	}
	for id, row := range first {
		if row.locator != "session://codex/s-dir#user/m1" || row.updatedAt != "2026-12-06T09:30:00Z" {
			t.Fatalf("directive %s missing evidence/origin time: %+v", id, row)
		}
	}

	tl.Memory.Directives = []Directive{tl.Memory.Directives[1], tl.Memory.Directives[0]}
	if _, err := ov.SaveTimelines(ctx, Scope{}, tok1, tl); err != nil {
		t.Fatalf("SaveTimelines reorder: %v", err)
	}
	second := readDirMap(st.readDB())
	if len(second) != 2 {
		t.Fatalf("expected 2 directives after reorder, got %+v", second)
	}
	for id := range first {
		if _, ok := second[id]; !ok {
			t.Fatalf("directive ID %s changed across slice reorder: before=%v after=%v", id, first, second)
		}
	}

	if _, err := st.WriteDB().ExecContext(ctx, `DELETE FROM hz_evidence WHERE target_kind = 'directive'`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `DROP TABLE hz_directives`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WriteDB().ExecContext(ctx, `DELETE FROM schema_migrations WHERE name LIKE '%hz_directives%'`); err != nil {
		t.Fatal(err)
	}
	_ = ov.Close()
	_ = st.Close()

	st2, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("reopen OpenUnified for migration backfill: %v", err)
	}
	defer st2.Close()

	backfilled := readDirMap(st2.readDB())
	if len(backfilled) != 2 {
		t.Fatalf("expected 2 directives backfilled from timelines on reopen, got %+v", backfilled)
	}
	for id := range first {
		if row, ok := backfilled[id]; !ok || row.locator != "session://codex/s-dir#user/m1" {
			t.Fatalf("expected stable backfilled directive %s with evidence locator, got %+v", id, backfilled)
		}
	}
}

func TestHzFactsObsoleteNeverSupersedesActiveAndGuardsCompositeRestatement(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("OpenUnified: %v", err)
	}
	defer st.Close()
	ov, err := OpenOverlay(OverlayPath(dir), false)
	if err != nil {
		t.Fatalf("OpenOverlay: %v", err)
	}
	defer ov.Close()

	tl := EmptyTimelineState()
	tl.Memory.FactOrder = []string{"unit bom", "old deadline", "battery"}
	tl.Memory.Facts = map[string][]FactValue{
		"unit bom": {
			{Value: "139 元", Date: "2026-12-11", Records: []string{"r2"}},
			{Value: "148 元（已作废）", Date: "2026-12-11", Records: []string{"r2"}},
		},
		"old deadline": {
			{Value: "2026-12-18（已作废）", Date: "2026-12-11", Records: []string{"r2"}},
		},
		"battery": {
			{Value: "36 小时", Date: "2026-12-04", Records: []string{"r1"}},
			{Value: "ESP32-S3 + MAX98357A DAC，CNC 黑胡桃木 + 喷砂阳极铝旋钮，36 小时续航，纯离线零 App/零订阅", Date: "2026-12-11", Records: []string{"r2"}},
		},
	}
	if _, err := ov.SaveTimelines(ctx, Scope{}, "", tl); err != nil {
		t.Fatalf("SaveTimelines: %v", err)
	}

	rows, err := st.readDB().QueryContext(ctx, `SELECT key, value, status, supersedes_fact_id, fact_id FROM hz_facts ORDER BY key, supersedes_fact_id`)
	if err != nil {
		t.Fatalf("query hz_facts: %v", err)
	}
	defer rows.Close()
	type frow struct{ val, status, sup, id string }
	byKey := map[string][]frow{}
	for rows.Next() {
		var k, v, s, sup, id string
		if err := rows.Scan(&k, &v, &s, &sup, &id); err != nil {
			t.Fatal(err)
		}
		byKey[k] = append(byKey[k], frow{v, s, sup, id})
	}
	bom := byKey["unit bom"]
	if len(bom) != 2 || bom[0].val != "148 元（已作废）" || bom[0].status != "superseded" || bom[1].val != "139 元" || bom[1].status != "confirmed" || bom[1].sup != bom[0].id || bom[0].sup != "" {
		t.Fatalf("expected active 139 元 to supersede obsolete 148 元, got %+v", bom)
	}
	old := byKey["old deadline"]
	if len(old) != 1 || old[0].status != "superseded" {
		t.Fatalf("expected standalone obsolete fact marked superseded, got %+v", old)
	}
	bat := byKey["battery"]
	if len(bat) != 1 || bat[0].val != "36 小时" || bat[0].status != "confirmed" {
		t.Fatalf("expected composite restatement not to overwrite scalar battery fact, got %+v", bat)
	}
}
