package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUnifiedHorizonDBWALContention(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	st, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatalf("OpenUnified: %v", err)
	}
	defer st.Close()

	ov, err := OpenOverlayForStore(st, dir, false)
	if err != nil {
		t.Fatalf("OpenOverlayForStore: %v", err)
	}
	defer ov.Close()

	// Verify WAL journal mode is active on unified horizon.db.
	wdb, rdb, err := st.AuxDB(true)
	if err != nil {
		t.Fatalf("AuxDB(true): %v", err)
	}
	var journalMode string
	if err := wdb.QueryRowContext(ctx, `PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Fatalf("expected WAL journal_mode on horizon.db, got %q", journalMode)
	}

	// Seed initial Source, initial document, initial View snapshot v1, and initial E timeline state.
	if _, err := st.RegisterSource(ctx, ov, RegisterSourceRequest{
		SourceSpec: SourceSpec{
			ID:            "wal-src",
			Name:          "WAL Contention Source",
			Format:        "text",
			Writes:        "replace",
			Consolidation: "background",
		},
	}); err != nil {
		t.Fatalf("RegisterSource: %v", err)
	}
	if _, err := st.SyncSourceDocuments(ctx, ov, SyncSourceRequest{
		SourceID: "wal-src",
		Upserts: []PutSourceDocumentRequest{
			{ID: "doc-seed", Title: "Seed Doc", Content: "Initial deterministic WAL seed content for reader verification."},
		},
	}); err != nil {
		t.Fatalf("seed SyncSourceDocuments: %v", err)
	}

	seedViewPayload := func(gen int) string {
		b, _ := json.Marshal(map[string]any{
			"id":         "wal-view",
			"generation": gen,
			"version":    fmt.Sprintf("search:gen-%d", gen),
			"items": []map[string]any{
				{"id": "item-1", "content": fmt.Sprintf("Coherent snapshot generation %d", gen)},
			},
		})
		return string(b)
	}
	if _, err := wdb.ExecContext(ctx,
		`INSERT INTO views(id, scope, token, payload) VALUES (?, ?, ?, ?)`,
		"wal-view", "src:wal-src", "rev-1", seedViewPayload(1),
	); err != nil {
		t.Fatalf("seed view: %v", err)
	}

	var (
		busyErrors  atomic.Int64
		otherErrors atomic.Int64
		tornReads   atomic.Int64
		writeOps    atomic.Int64
		readOps     atomic.Int64
		latMu       sync.Mutex
		readLatNs   []int64
	)
	recordErr := func(label string, err error) {
		if err == nil {
			return
		}
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "database is locked") || strings.Contains(msg, "busy") {
			busyErrors.Add(1)
			t.Errorf("SQLITE_BUSY on %s: %v", label, err)
			return
		}
		otherErrors.Add(1)
		t.Errorf("unexpected error on %s: %v", label, err)
	}

	var wg sync.WaitGroup
	const iterations = 25

	// 1. Concurrent /sources/sync writers (records + mechanical FTS5 index domain).
	for w := 0; w < 3; w++ {
		workerID := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				docID := fmt.Sprintf("doc-w%d-%d", workerID, i%6)
				_, err := st.SyncSourceDocuments(ctx, ov, SyncSourceRequest{
					SourceID: "wal-src",
					Upserts: []PutSourceDocumentRequest{
						{
							ID:      docID,
							Title:   fmt.Sprintf("Worker %d Iter %d", workerID, i),
							Content: fmt.Sprintf("Concurrent WAL sync payload worker=%d iter=%d token=horizon_wal_%d", workerID, i, i),
						},
					},
				})
				if errors.Is(err, ErrSourceConflict) || errors.Is(err, ErrConflict) {
					continue
				}
				recordErr("SyncSourceDocuments", err)
				writeOps.Add(1)
			}
		}()
	}

	// 2. Concurrent paid E semantic state batch writers (Overlay.SaveTimelines CAS loop).
	var timelineSeq atomic.Int64
	for w := 0; w < 2; w++ {
		workerID := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				_, prevToken, _, tErr := ov.TimelinesPayload(ctx, Scope{})
				if tErr != nil {
					recordErr("TimelinesPayload", tErr)
					continue
				}
				seq := timelineSeq.Add(1)
				state := EmptyTimelineState()
				state.Watermark = seq
				state.SourceProcessed = map[string]SourceProgress{
					"doc-seed": {Version: seq, Checkpoint: 1},
				}
				state.Memory.Threads = []Thread{{ID: "T1", Title: "WAL Contention"}}
				state.Memory.Events = []Event{{
					Thread:  "T1",
					Date:    "2026-03-15",
					Text:    fmt.Sprintf("Consolidated batch worker=%d seq=%d", workerID, seq),
					Records: []string{"doc-seed"},
				}}
				state.Memory.Facts["wal_status"] = []FactValue{{Value: fmt.Sprintf("healthy-%d", seq), Date: "2026-03-15", Records: []string{"doc-seed"}}}
				state.Memory.FactOrder = []string{"wal_status"}
				_, err := ov.SaveTimelines(ctx, Scope{}, prevToken, state)
				if err != nil && strings.Contains(err.Error(), "timelines state changed concurrently") {
					continue
				}
				recordErr("Overlay.SaveTimelines", err)
				writeOps.Add(1)
			}
		}()
	}

	// 3. Concurrent View CAS writers + view_deliveries writers.
	for w := 0; w < 2; w++ {
		workerID := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				var curToken, curRaw string
				err := wdb.QueryRowContext(ctx,
					`SELECT token, payload FROM views WHERE id = ? AND scope = ?`,
					"wal-view", "src:wal-src",
				).Scan(&curToken, &curRaw)
				if err != nil {
					recordErr("View CAS read", err)
					continue
				}
				var curDoc struct {
					Generation int `json:"generation"`
				}
				_ = json.Unmarshal([]byte(curRaw), &curDoc)
				nextGen := curDoc.Generation + 1
				nextToken := fmt.Sprintf("rev-%d-%d-%d", workerID, i, nextGen)
				res, err := wdb.ExecContext(ctx,
					`UPDATE views SET token = ?, payload = ?
					 WHERE id = ? AND scope = ? AND token = ?`,
					nextToken, seedViewPayload(nextGen), "wal-view", "src:wal-src", curToken,
				)
				if err != nil {
					recordErr("View CAS update", err)
					continue
				}
				if n, _ := res.RowsAffected(); n > 0 {
					writeOps.Add(1)
				}
			}
		}()
	}

	// 4. Concurrent operations & ops_steps state transitions.
	for w := 0; w < 2; w++ {
		workerID := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				opID := fmt.Sprintf("op-wal-w%d-%d", workerID, i)
				_, created, err := st.CreateOrGetOperation(ctx, OperationStatus{
					OpID:          opID,
					TargetKind:    TargetSourceSearch,
					TargetID:      "wal-src",
					RequestDigest: fmt.Sprintf("digest-%s", opID),
				}, false)
				if err != nil || !created {
					recordErr("CreateOrGetOperation", err)
					continue
				}
				if err := st.PrepareOperationStep(ctx, opID, OperationStep{
					Index:        0,
					Kind:         "jev",
					ReservedCost: 0.01,
					Currency:     "USD",
					Watermark:    "rev:1",
				}); err != nil {
					recordErr("PrepareOperationStep", err)
					continue
				}
				if err := st.SettleOperationStep(ctx, opID, 0, 0.004, "USD", "rev:1", map[string]string{"wal-src": "rev:1"}); err != nil {
					recordErr("SettleOperationStep", err)
					continue
				}
				if err := st.CompleteOperation(ctx, opID, "v1", `{"ok":true}`, map[string]string{"wal-src": "rev:1"}); err != nil {
					recordErr("CompleteOperation", err)
					continue
				}
				writeOps.Add(1)
			}
		}()
	}

	// 5. High-concurrency zero-model readers across WAL read pool.
	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			localLats := make([]int64, 0, iterations*2)
			for i := 0; i < iterations*2; i++ {
				t0 := time.Now()
				var rawJSON string
				err := rdb.QueryRowContext(ctx,
					`SELECT payload FROM views WHERE id = ? AND scope = ?`,
					"wal-view", "src:wal-src",
				).Scan(&rawJSON)
				elapsed := time.Since(t0).Nanoseconds()
				localLats = append(localLats, elapsed)
				if err != nil {
					recordErr("View reader QueryRow", err)
					continue
				}
				var parsed struct {
					ID         string `json:"id"`
					Generation int    `json:"generation"`
					Items      []struct {
						ID      string `json:"id"`
						Content string `json:"content"`
					} `json:"items"`
				}
				if uErr := json.Unmarshal([]byte(rawJSON), &parsed); uErr != nil || parsed.ID != "wal-view" || parsed.Generation < 1 || len(parsed.Items) != 1 {
					tornReads.Add(1)
					t.Errorf("torn/corrupt view read: raw=%q err=%v", rawJSON, uErr)
				}

				if i%3 == 0 {
					t1 := time.Now()
					_, lErr := st.ListSources(ctx, ov)
					localLats = append(localLats, time.Since(t1).Nanoseconds())
					recordErr("ListSources reader", lErr)
				}
				if i%4 == 0 {
					t2 := time.Now()
					var hzCnt int
					dErr := rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM hz_records`).Scan(&hzCnt)
					localLats = append(localLats, time.Since(t2).Nanoseconds())
					recordErr("hz_records reader", dErr)
				}
				readOps.Add(1)
			}
			latMu.Lock()
			readLatNs = append(readLatNs, localLats...)
			latMu.Unlock()
		}()
	}

	wg.Wait()

	if busyErrors.Load() != 0 {
		t.Fatalf("expected 0 SQLITE_BUSY errors, got %d", busyErrors.Load())
	}
	if otherErrors.Load() != 0 {
		t.Fatalf("expected 0 unexpected errors, got %d", otherErrors.Load())
	}
	if tornReads.Load() != 0 {
		t.Fatalf("expected 0 torn reads, got %d", tornReads.Load())
	}
	if len(readLatNs) == 0 {
		t.Fatal("expected recorded read latency samples")
	}
	slices.Sort(readLatNs)
	p50 := time.Duration(readLatNs[len(readLatNs)*50/100])
	p99 := time.Duration(readLatNs[len(readLatNs)*99/100])
	t.Logf("Unified horizon.db WAL contention: writeOps=%d readOps=%d samples=%d p50=%s p99=%s",
		writeOps.Load(), readOps.Load(), len(readLatNs), p50, p99)
	if p99 > 500*time.Millisecond {
		t.Fatalf("read p99 latency exceeded bound (500ms): got %s", p99)
	}
}

func BenchmarkUnifiedHorizonDBWALContention(b *testing.B) {
	ctx := context.Background()
	dir := b.TempDir()

	st, err := OpenUnified(dir, false)
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()

	ov, err := OpenOverlayForStore(st, dir, false)
	if err != nil {
		b.Fatal(err)
	}
	defer ov.Close()

	if _, err := st.RegisterSource(ctx, ov, RegisterSourceRequest{
		SourceSpec: SourceSpec{
			ID:            "bench-src",
			Name:          "Bench Source",
			Format:        "text",
			Writes:        "replace",
			Consolidation: "background",
		},
	}); err != nil {
		b.Fatal(err)
	}
	if _, err := st.SyncSourceDocuments(ctx, ov, SyncSourceRequest{
		SourceID: "bench-src",
		Upserts: []PutSourceDocumentRequest{
			{ID: "doc-0", Title: "Doc 0", Content: "Benchmark seed document"},
		},
	}); err != nil {
		b.Fatal(err)
	}

	var seq atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n := seq.Add(1)
			if n%8 == 0 {
				_, err := st.SyncSourceDocuments(ctx, ov, SyncSourceRequest{
					SourceID: "bench-src",
					Upserts: []PutSourceDocumentRequest{
						{
							ID:      fmt.Sprintf("doc-%d", n%16),
							Title:   "Updated Doc",
							Content: fmt.Sprintf("Updated benchmark content seq=%d", n),
						},
					},
				})
				if err != nil && !errors.Is(err, ErrSourceConflict) && !errors.Is(err, ErrConflict) {
					b.Errorf("SyncSourceDocuments: %v", err)
				}
			} else {
				if _, err := st.ListSources(ctx, ov); err != nil {
					b.Errorf("ListSources: %v", err)
				}
			}
		}
	})
}
