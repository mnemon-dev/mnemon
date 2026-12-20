package consolidate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

type stubLinkDecider struct {
	err   error
	calls int
}

func (j *stubLinkDecider) Decide(_ context.Context, _ any, questions map[string]llm.Question) (map[string]float64, safety.Usage, error) {
	j.calls++
	if j.err != nil {
		return nil, safety.Usage{}, j.err
	}
	out := make(map[string]float64, len(questions))
	for k := range questions {
		out[k] = 0.92
	}
	return out, safety.Usage{}, nil
}

func TestBackfillDegradedLinksAtomicOnTimelineSaveFailure(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	st, err := store.OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("open unified store: %v", err)
	}
	defer st.Close()

	ov, err := store.OpenOverlayForStore(st, dir, false)
	if err != nil {
		t.Fatalf("open overlay: %v", err)
	}
	defer ov.Close()

	initial := store.EmptyTimelineState()
	initial.Memory = store.TimelineMemory{
		Threads: []store.Thread{
			{ID: "T1", Title: "杭州周末行程"},
			{ID: "T2", Title: "杭州旅行预算调整"},
		},
		Events: []store.Event{
			{Thread: "T1", Date: "2026/11/28", Text: "确定杭州行程预算为 1500 元", Records: []string{"r1"}},
			{Thread: "T2", Date: "2026/11/29", Text: "把杭州行程预算改成 1000 元", Records: []string{"r2"}},
		},
		Facts: map[string][]store.FactValue{
			"杭州预算": {
				{Value: "1500 元", Date: "2026/11/28", Records: []string{"r1"}, Thread: "T1"},
			},
			"杭州旅行总预算": {
				{Value: "1000 元", Date: "2026/11/29", Records: []string{"r2"}, Thread: "T2"},
			},
		},
		FactOrder: []string{"杭州预算", "杭州旅行总预算"},
	}
	if _, err := ov.SaveTimelines(ctx, store.Scope{}, "", initial); err != nil {
		t.Fatalf("seed timelines: %v", err)
	}

	batchMem := store.TimelineMemory{
		Threads: []store.Thread{
			{ID: "T2", Title: "杭州旅行预算调整"},
		},
		Events: []store.Event{
			{Thread: "T2", Date: "2026/11/29", Text: "把杭州行程预算改成 1000 元", Records: []string{"r2"}},
		},
		Facts: map[string][]store.FactValue{
			"杭州旅行总预算": {
				{Value: "1000 元", Date: "2026/11/29", Records: []string{"r2"}, Thread: "T2"},
			},
		},
		FactOrder: []string{"杭州旅行总预算"},
	}
	if err := st.EnqueueLinkBackfill(ctx, store.Scope{}, store.LinkBackfillRecord{
		BackfillID:      "bf-hangzhou-budget",
		SourceID:        "sess-a",
		ExtractionKey:   "bf-hangzhou-budget",
		RecordsJSON:     `[{"id":"r2"}]`,
		BatchMemoryJSON: store.MarshalBatchRecordsJSON(batchMem),
		Status:          "pending",
		Reason:          "jev_conservative_fallback",
	}); err != nil {
		t.Fatalf("enqueue backfill: %v", err)
	}

	// Inject a SQLite trigger that forces timelines UPDATE to fail.
	wdb, _, err := st.AuxDB(true)
	if err != nil {
		t.Fatalf("aux db: %v", err)
	}
	if _, err := wdb.ExecContext(ctx, `
		CREATE TRIGGER fail_timelines_update
		BEFORE UPDATE ON timelines
		BEGIN
			SELECT RAISE(ABORT, 'injected timelines save failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	judge := &stubLinkDecider{}
	eng := &Engine{
		Store:   st,
		Overlay: ov,
		Models:  llm.Models{Judge: judge},
		Config:  &Config{LinkCandidates: 8},
	}

	res, bfErr := eng.BackfillDegradedLinks(ctx, store.Scope{})
	if bfErr == nil {
		t.Fatalf("expected SaveTimelines failure, got nil")
	}
	if res.Verified != 0 {
		t.Fatalf("expected Verified=0 on save failure, got %d", res.Verified)
	}
	if got := st.CountPendingLinkBackfills(ctx, store.Scope{}); got != 1 {
		t.Fatalf("expected pending link backfills to stay 1 after save failure, got %d", got)
	}
	afterFail, _, err := ov.LoadTimelines(ctx, store.Scope{})
	if err != nil {
		t.Fatalf("reload timelines after failure: %v", err)
	}
	if len(afterFail.Memory.Threads) != 2 {
		t.Fatalf("expected timelines unchanged (2 threads) after failure, got %d", len(afterFail.Memory.Threads))
	}

	// Remove fault trigger and retry backfill: must succeed and atomically mark verified.
	if _, err := wdb.ExecContext(ctx, `DROP TRIGGER fail_timelines_update`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	res2, bfErr2 := eng.BackfillDegradedLinks(ctx, store.Scope{})
	if bfErr2 != nil {
		t.Fatalf("expected backfill retry to succeed, got %v", bfErr2)
	}
	if res2.Verified != 1 || res2.Remaining != 0 {
		t.Fatalf("expected Verified=1 Remaining=0, got %+v", res2)
	}
	if got := st.CountPendingLinkBackfills(ctx, store.Scope{}); got != 0 {
		t.Fatalf("expected pending link backfills=0 after success, got %d", got)
	}
	merged, _, err := ov.LoadTimelines(ctx, store.Scope{})
	if err != nil {
		t.Fatalf("reload merged timelines: %v", err)
	}
	if len(merged.Memory.Threads) != 1 {
		t.Fatalf("expected 1 merged thread after backfill, got %d (%+v)", len(merged.Memory.Threads), merged.Memory.Threads)
	}
	if len(merged.Memory.FactOrder) != 1 || len(merged.Memory.Facts[merged.Memory.FactOrder[0]]) != 2 {
		t.Fatalf("expected 1 merged fact key with 2 chronological values (1500 -> 1000), got %+v", merged.Memory.Facts)
	}
}

type cancelingBatchExtractor struct {
	reply  string
	cancel context.CancelFunc
}

func (c *cancelingBatchExtractor) Complete(_ context.Context, _, _ string) (string, safety.Usage, error) {
	if c.cancel != nil {
		c.cancel()
	}
	return c.reply, safety.Usage{}, nil
}

// P1-4: Canceling context right before SaveTimelinesAndEnqueueBackfills on unified SQLite
// MUST NOT allow fold.go's outer WithoutCancel SaveTimelines to persist the uncommitted
// 1000-yuan batch without its backfill outbox row.
func TestFoldCancellationDoesNotCommitTimelineWithoutBackfillOutbox(t *testing.T) {
	baseCtx := context.Background()
	dir := t.TempDir()

	st, err := store.OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("OpenUnified: %v", err)
	}
	ov, err := store.OpenOverlayForStore(st, dir, false)
	if err != nil {
		t.Fatalf("OpenOverlayForStore: %v", err)
	}

	// Seed initial 1500-yuan timeline (already committed).
	initial := store.EmptyTimelineState()
	initial.Memory = store.TimelineMemory{
		Threads: []store.Thread{{ID: "T1", Title: "杭州周末行程"}},
		Events:  []store.Event{{Thread: "T1", Date: "2026/11/28", Text: "确定杭州行程预算为 1500 元", Records: []string{"r1"}}},
		Facts: map[string][]store.FactValue{
			"杭州预算": {{Value: "1500 元", Date: "2026/11/28", Records: []string{"r1"}, Thread: "T1"}},
		},
		FactOrder: []string{"杭州预算"},
	}
	if _, err := ov.SaveTimelines(baseCtx, store.Scope{}, "", initial); err != nil {
		t.Fatalf("seed timelines: %v", err)
	}

	// Register source and put new 1000-yuan document so Engine.Consolidate reads it as pending.
	if _, err := st.RegisterSource(baseCtx, ov, store.RegisterSourceRequest{
		SourceSpec: store.SourceSpec{ID: "src-hz", Name: "杭州行程", Kind: "session", Writes: "replace", Consolidation: "background"},
	}); err != nil {
		t.Fatalf("RegisterSource: %v", err)
	}
	doc2, err := st.PutSourceDocument(baseCtx, store.PutSourceDocumentRequest{
		SourceID: "src-hz",
		ID:       "turn-2",
		Title:    "预算改口",
		Content:  "把杭州行程预算改成 1000 元",
		EventAt:  "2026-11-29T10:00:00Z",
	})
	if err != nil || len(doc2.Records) == 0 {
		t.Fatalf("PutSourceDocument turn-2: %v (records=%d)", err, len(doc2.Records))
	}
	r2ID := doc2.Records[0].ID

	// Build extractor reply for r2 and cancel ctx right as extraction completes;
	// Judge == nil triggers conservative fallback (counts.Fallback=true) so
	// SaveTimelinesAndEnqueueBackfills fails with context.Canceled, then outer fold.go:524 runs!
	extractReply, _ := json.Marshal(map[string]any{
		"threads": []map[string]any{{"id": "T2", "title": "杭州旅行预算调整"}},
		"events":  []map[string]any{{"thread": "T2", "date": "2026/11/29", "text": "把杭州行程预算改成 1000 元", "records": []string{r2ID}}},
		"facts": []map[string]any{{
			"key": "杭州旅行总预算",
			"values": []map[string]any{{
				"value": "1000 元", "date": "2026/11/29", "records": []string{r2ID}, "thread": "T2",
			}},
		}},
		"directives": []any{},
	})

	runCtx, cancel := context.WithCancel(baseCtx)
	eng := &Engine{
		Store:   st,
		Overlay: ov,
		Models: llm.Models{
			Consolidator: &cancelingBatchExtractor{reply: string(extractReply), cancel: cancel},
			Judge:        nil, // triggers conservative fallback + backfill outbox enqueue
		},
		Config: &Config{
			Mode:            "layered",
			BatchCharacters: 2000,
			LinkCandidates:  8,
			Parallel:        1,
		},
	}

	_, foldErr := eng.Consolidate(runCtx, ConsolidateRequest{
		MaxBatches:                    1,
		AllowConservativeOnLinkOutage: true,
	})
	if !errors.Is(foldErr, context.Canceled) {
		t.Fatalf("expected context.Canceled from Consolidate, got: %v", foldErr)
	}

	// Close and reopen DB to verify on-disk consistency.
	_ = ov.Close()
	_ = st.Close()

	st2, err := store.OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("reopen unified: %v", err)
	}
	defer st2.Close()
	ov2, err := store.OpenOverlayForStore(st2, dir, false)
	if err != nil {
		t.Fatalf("reopen overlay: %v", err)
	}
	defer ov2.Close()

	after, _, err := ov2.LoadTimelines(baseCtx, store.Scope{})
	if err != nil {
		t.Fatalf("LoadTimelines after cancel: %v", err)
	}
	rawAfter, _ := json.Marshal(after.Memory)
	if strings.Contains(string(rawAfter), "1000 元") {
		t.Fatalf("canceled fold leaked uncommitted 1000-yuan batch into timelines without backfill outbox! memory=%s", rawAfter)
	}
	if _, done := after.SourceProcessed[r2ID]; done {
		t.Fatalf("canceled batch %s must NOT be marked done in SourceProcessed!", r2ID)
	}
	if got := st2.CountPendingLinkBackfills(baseCtx, store.Scope{}); got != 0 {
		t.Fatalf("expected 0 pending backfills when conservative fold rolled back, got %d", got)
	}
}

// BackfillDegradedLinks on unified horizon.db MUST mark unparseable BatchMemoryJSON
// as status='corrupt' while preserving original payload (never silently verifying
// corrupt payloads), and atomically verify valid conservative batches.
func TestBackfillMarksCorruptPayloadAndMergesValidBatchOnUnifiedHorizonDB(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	st, err := store.OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("OpenUnified: %v", err)
	}
	defer st.Close()
	ov, err := store.OpenOverlayForStore(st, dir, false)
	if err != nil {
		t.Fatalf("OpenOverlayForStore unified: %v", err)
	}
	defer ov.Close()

	// Seed conservative timeline with T1 (r1 = 1500) + T2 (r2 = 1000) and enqueue valid + corrupt backfills.
	seeded := store.EmptyTimelineState()
	seeded.Memory = store.TimelineMemory{
		Threads: []store.Thread{
			{ID: "T1", Title: "杭州周末行程"},
			{ID: "T2", Title: "杭州旅行预算调整"},
		},
		Events: []store.Event{
			{Thread: "T1", Date: "2026/11/28", Text: "预算 1500 元", Records: []string{"r1"}},
			{Thread: "T2", Date: "2026/11/29", Text: "预算改成 1000 元", Records: []string{"r2"}},
		},
	}
	batchR2 := store.TimelineMemory{
		Threads: []store.Thread{{ID: "T2", Title: "杭州旅行预算调整"}},
		Events:  []store.Event{{Thread: "T2", Date: "2026/11/29", Text: "预算改成 1000 元", Records: []string{"r2"}}},
	}
	if _, err := ov.SaveTimelinesAndEnqueueBackfills(ctx, st, store.Scope{}, "", seeded, []store.LinkBackfillRecord{
		{
			ExtractionKey:   "ext-valid-r2",
			SourceID:        "src-hz",
			RecordsJSON:     `[{"id":"r2"}]`,
			BatchMemoryJSON: store.MarshalBatchRecordsJSON(batchR2),
			Status:          "pending",
			Reason:          "jev_conservative_fallback",
		},
		{
			ExtractionKey:   "ext-corrupt-json",
			SourceID:        "src-hz",
			RecordsJSON:     `[{"id":"r-bad"}]`,
			BatchMemoryJSON: `{not-valid-json`,
			Status:          "pending",
			Reason:          "jev_conservative_fallback",
		},
	}); err != nil {
		t.Fatalf("SaveTimelinesAndEnqueueBackfills: %v", err)
	}

	eng := &Engine{
		Store:   st,
		Overlay: ov,
		Models:  llm.Models{Judge: &stubLinkDecider{}},
		Config:  &Config{LinkCandidates: 8},
	}

	res, err := eng.BackfillDegradedLinks(ctx, store.Scope{})
	if err != nil {
		t.Fatalf("BackfillDegradedLinks: %v", err)
	}
	if res.Verified != 1 || res.Remaining != 0 {
		t.Fatalf("expected Verified=1 (valid batch) and Remaining=0 (corrupt isolated), got %+v", res)
	}

	// Verify ext-corrupt-json is status='corrupt' with original payload preserved.
	_, rdb, _ := st.AuxDB(false)
	var corruptStatus, corruptPayload string
	if qErr := rdb.QueryRowContext(ctx,
		`SELECT status, batch_memory_json FROM horizon_link_backfills WHERE extraction_key = 'ext-corrupt-json'`,
	).Scan(&corruptStatus, &corruptPayload); qErr != nil {
		t.Fatalf("query corrupt row: %v", qErr)
	}
	if corruptStatus != "corrupt" || corruptPayload != `{not-valid-json` {
		t.Fatalf("expected status='corrupt' with preserved payload, got status=%q payload=%q", corruptStatus, corruptPayload)
	}

	merged, _, _ := ov.LoadTimelines(ctx, store.Scope{})
	if len(merged.Memory.Threads) != 1 {
		t.Fatalf("expected T1 & T2 merged into 1 thread after backfill, got %d (%+v)", len(merged.Memory.Threads), merged.Memory.Threads)
	}
}
