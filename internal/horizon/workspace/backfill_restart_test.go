package workspace

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	hzconsolidate "github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
)

// TestBackfillResumesAfterRestartWithNoNewWrites verifies the three-condition recovery
// requirement: JEV recovers after outage, no new raw records are written, and the server
// process restarts — pending link backfills must still be automatically reconciled.
func TestBackfillResumesAfterRestartWithNoNewWrites(t *testing.T) {
	ctx := context.Background()
	dataRoot := t.TempDir()
	userID := "restart-backfill-user"

	newServer := func(judge hzllm.Decider) *Server {
		cfg := ServerConfig{
			DataRoot:      dataRoot,
			AuthKey:       testAuthKey,
			AdminToken:    testAdminToken,
			Consolidation: ConsolidationBackground,
			MemoryConfig: hzretrieve.Config{
				Version:       1,
				Strategy:      "simple",
				View:          &hzretrieve.ViewConfig{MaxItems: 100, MaxCharacters: 240000},
				Consolidation: &hzconsolidate.Config{Mode: "layered", LinkCandidates: 8},
			},
			Models: func(hzretrieve.Config) (hzllm.Models, error) {
				return hzllm.Models{
					Planner:      &fakeWSPlanner{},
					Judge:        judge,
					Consolidator: &fakeWSConsolidator{},
				}, nil
			},
			Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		}
		srv, err := NewServer(cfg)
		if err != nil {
			t.Fatalf("new server: %v", err)
		}
		return srv
	}

	// Process #1: seed user store with a conservative-fallback timeline + 1 pending backfill, then shut down.
	srv1 := newServer(&fakeWSJudge{})
	u1, err := srv1.users.acquire(ctx, userID, true)
	if err != nil {
		t.Fatalf("acquire user: %v", err)
	}
	initial := hzstore.EmptyTimelineState()
	initial.Memory = hzstore.TimelineMemory{
		Threads: []hzstore.Thread{
			{ID: "T1", Title: "杭州周末行程"},
			{ID: "T2", Title: "杭州旅行预算调整"},
		},
		Events: []hzstore.Event{
			{Thread: "T1", Date: "2026/11/28", Text: "预算定为 1500 元", Records: []string{"r1"}},
			{Thread: "T2", Date: "2026/11/29", Text: "预算改成 1000 元", Records: []string{"r2"}},
		},
		Facts: map[string][]hzstore.FactValue{
			"杭州预算":    {{Value: "1500 元", Date: "2026/11/28", Records: []string{"r1"}, Thread: "T1"}},
			"杭州旅行总预算": {{Value: "1000 元", Date: "2026/11/29", Records: []string{"r2"}, Thread: "T2"}},
		},
		FactOrder: []string{"杭州预算", "杭州旅行总预算"},
	}
	if _, err := u1.agent.Overlay().SaveTimelines(ctx, hzstore.Scope{}, "", initial); err != nil {
		t.Fatalf("seed timelines: %v", err)
	}
	batchMem := hzstore.TimelineMemory{
		Threads: []hzstore.Thread{{ID: "T2", Title: "杭州旅行预算调整"}},
		Events:  []hzstore.Event{{Thread: "T2", Date: "2026/11/29", Text: "预算改成 1000 元", Records: []string{"r2"}}},
		Facts: map[string][]hzstore.FactValue{
			"杭州旅行总预算": {{Value: "1000 元", Date: "2026/11/29", Records: []string{"r2"}, Thread: "T2"}},
		},
		FactOrder: []string{"杭州旅行总预算"},
	}
	if err := u1.store.EnqueueLinkBackfill(ctx, hzstore.Scope{}, hzstore.LinkBackfillRecord{
		BackfillID:      "bf-restart-1",
		SourceID:        "sess-a",
		ExtractionKey:   "bf-restart-1",
		RecordsJSON:     `[{"id":"r2"}]`,
		BatchMemoryJSON: hzstore.MarshalBatchRecordsJSON(batchMem),
		Status:          "pending",
		Reason:          "jev_conservative_fallback",
	}); err != nil {
		t.Fatalf("enqueue backfill: %v", err)
	}
	srv1.users.release(u1)
	if err := srv1.Close(); err != nil {
		t.Fatalf("close srv1: %v", err)
	}

	// Process #2: fresh Server after restart with recovered JEV and ZERO new raw writes.
	srv2 := newServer(&fakeWSJudge{})
	defer srv2.Close()

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	ready := make(chan struct{})
	runDone := make(chan error, 1)
	go func() {
		runDone <- srv2.Run(runCtx, func() { close(ready) })
	}()
	<-ready

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		u2, aErr := srv2.users.acquire(ctx, userID, false)
		if aErr == nil && u2 != nil {
			rem := u2.store.CountPendingLinkBackfills(ctx, hzstore.Scope{})
			srv2.users.release(u2)
			if rem == 0 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	u2, err := srv2.users.acquire(ctx, userID, false)
	if err != nil || u2 == nil {
		t.Fatalf("re-acquire user: %v", err)
	}
	defer srv2.users.release(u2)

	if rem := u2.store.CountPendingLinkBackfills(ctx, hzstore.Scope{}); rem != 0 {
		t.Fatalf("expected 0 pending backfills after restart with no new writes, got %d", rem)
	}
	state, _, err := u2.agent.Overlay().LoadTimelines(ctx, hzstore.Scope{})
	if err != nil {
		t.Fatalf("load timelines: %v", err)
	}
	if len(state.Memory.Threads) != 1 {
		t.Fatalf("expected merged 1 thread after restart backfill, got %d (%+v)", len(state.Memory.Threads), state.Memory.Threads)
	}
	if len(state.Memory.FactOrder) != 1 || len(state.Memory.Facts[state.Memory.FactOrder[0]]) != 2 {
		t.Fatalf("expected 1 merged fact key with 2 values (1500 -> 1000), got %+v", state.Memory.Facts)
	}

	cancelRun()
	<-runDone
}
