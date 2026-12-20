package workspace

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func TestWorkspaceTimelineCacheInvalidatesOnTimelineTokenAndDistinguishesScopeAndSources(t *testing.T) {
	ctx := context.Background()
	srv, ts := newEngineBoundaryHarness(t, &fakeWSJudge{})

	for _, sid := range []string{"src-a", "src-b"} {
		code, body := postJSON(t, ts, "/v1/sources/register", map[string]any{
			"userId": "u-tl",
			"source": map[string]any{
				"id":            sid,
				"name":          sid,
				"writes":        "replace",
				"consolidation": "manual",
			},
		})
		if code != 200 {
			t.Fatalf("register %s %d: %s", sid, code, body)
		}
	}

	// Put a >1200-char record into src-a so it splits into >=2 chunks in the SAME source,
	// and a single record into src-b.
	longA := "CHUNK-A-START " + strings.Repeat("季度库存清单按地区分组输出，不要省略汇总行。", 35) + " CHUNK-A-END"
	code, putA := postJSON(t, ts, "/v1/sources/put", map[string]any{
		"userId": "u-tl",
		"record": map[string]any{
			"sourceId": "src-a",
			"id":       "doc-a",
			"title":    "Session A",
			"content":  longA,
			"eventAt":  "2026-12-01T10:00:00Z",
		},
	})
	if code != 200 {
		t.Fatalf("put doc-a %d: %s", code, putA)
	}
	var respA struct {
		Chunks []struct {
			ID string `json:"id"`
		} `json:"chunks"`
	}
	_ = json.Unmarshal(putA, &respA)
	if len(respA.Chunks) < 2 {
		t.Fatalf("expected >=2 chunks in src-a, got %d", len(respA.Chunks))
	}
	chunkA0, chunkA1 := respA.Chunks[0].ID, respA.Chunks[1].ID

	code, putB := postJSON(t, ts, "/v1/sources/put", map[string]any{
		"userId": "u-tl",
		"record": map[string]any{
			"sourceId": "src-b",
			"id":       "doc-b",
			"title":    "Session B",
			"content":  "季度库存清单按地区分组输出。",
			"eventAt":  "2026-12-02T10:00:00Z",
		},
	})
	if code != 200 {
		t.Fatalf("put doc-b %d: %s", code, putB)
	}
	var respB struct {
		Chunks []struct {
			ID string `json:"id"`
		} `json:"chunks"`
	}
	_ = json.Unmarshal(putB, &respB)
	if len(respB.Chunks) < 1 {
		t.Fatalf("expected >=1 chunk in src-b")
	}
	recB0 := respB.Chunks[0].ID

	// Seed initial timeline with 2 threads + 2 December directives:
	// - d0 backed by 2 chunks of the SAME source (src-a) -> distinctSourceCount MUST be 1
	// - d1 backed by 2 records across src-a & src-b -> distinctSourceCount MUST be 2
	u, err := srv.users.acquire(ctx, "u-tl", false)
	if err != nil || u == nil {
		t.Fatalf("acquire u-tl: %v", err)
	}
	tl1 := hzstore.EmptyTimelineState()
	tl1.Memory = hzstore.TimelineMemory{
		Threads: []hzstore.Thread{
			{ID: "T1", Title: "旧话题"},
			{ID: "T2", Title: "最新库存分组"},
		},
		Events: []hzstore.Event{
			{Thread: "T1", Date: "2026/11/01", Text: "旧事件", Records: []string{chunkA0}},
			{Thread: "T2", Date: "2026/12/02", Text: "最新事件", Records: []string{recB0}},
		},
		Directives: []hzstore.Directive{
			{Text: "同一来源双切块指令", Date: "2026/12/01", Records: []string{chunkA0, chunkA1}},
			{Text: "季度库存清单按地区分组。", Date: "2026/12/02", Records: []string{chunkA0, recB0}},
		},
	}
	tok1, err := u.agent.Overlay().SaveTimelines(ctx, hzstore.Scope{}, "", tl1)
	if err != nil {
		t.Fatalf("save tl1: %v", err)
	}
	srv.users.release(u)

	// 1. Cold read (summaryOnly + sort: recent + limit: 1)
	code, b1 := postJSON(t, ts, "/v1/workspace/timeline", map[string]any{
		"userId":         "u-tl",
		"summaryOnly":     true,
		"sort":            "recent",
		"limit":           1,
		"directivesLimit": 10,
	})
	if code != 200 {
		t.Fatalf("timeline cold %d: %s", code, b1)
	}
	var r1 workspaceTimelineResponse
	if err := json.Unmarshal(b1, &r1); err != nil {
		t.Fatalf("unmarshal r1: %v", err)
	}
	if r1.CacheHit {
		t.Fatalf("expected cold read cacheHit=false")
	}
	if r1.TimelineToken != tok1 || r1.RawRevision == "" {
		t.Fatalf("unexpected token/rev: tok=%q want=%q rawRev=%q", r1.TimelineToken, tok1, r1.RawRevision)
	}
	if r1.TotalThreads != 2 || len(r1.Threads) != 1 || r1.Threads[0].ID != "T2" {
		t.Fatalf("expected recent limit=1 to return T2 out of 2, got total=%d threads=%+v", r1.TotalThreads, r1.Threads)
	}
	if len(r1.Events) != 0 {
		t.Fatalf("expected summaryOnly to omit events")
	}

	// Verify objective distinctSourceCount (not fooled by 2 chunks in same source or December date).
	dirByText := map[string]memoryDirective{}
	for _, d := range r1.Directives {
		dirByText[d.Text] = d
	}
	dSame := dirByText["同一来源双切块指令"]
	if dSame.DistinctSourceCount != 1 || len(dSame.SourceIDs) != 1 || dSame.SourceIDs[0] != "src-a" {
		t.Fatalf("expected same-source 2-chunk directive to have distinctSourceCount=1 [src-a], got %+v", dSame)
	}
	dCross := dirByText["季度库存清单按地区分组。"]
	if dCross.DistinctSourceCount != 2 || len(dCross.SourceIDs) != 2 {
		t.Fatalf("expected cross-source December directive to have distinctSourceCount=2, got %+v", dCross)
	}

	// 2. Warm cache hit with identical scope & unchanged DB.
	code, b2 := postJSON(t, ts, "/v1/workspace/timeline", map[string]any{
		"userId":     "u-tl",
		"summaryOnly": true,
		"sort":        "recent",
		"limit":       1,
	})
	if code != 200 {
		t.Fatalf("timeline hit %d: %s", code, b2)
	}
	var r2 workspaceTimelineResponse
	_ = json.Unmarshal(b2, &r2)
	if !r2.CacheHit {
		t.Fatalf("expected second identical read to be cacheHit=true")
	}

	// 3. Different Scope (only src-a) MUST miss cache and exclude T2 (which is in src-b).
	code, bScoped := postJSON(t, ts, "/v1/workspace/timeline", map[string]any{
		"userId":     "u-tl",
		"scope":       map[string]any{"sourceIds": []string{"src-a"}},
		"summaryOnly": true,
		"sort":        "recent",
		"limit":       5,
	})
	if code != 200 {
		t.Fatalf("timeline scoped %d: %s", code, bScoped)
	}
	var rScoped workspaceTimelineResponse
	_ = json.Unmarshal(bScoped, &rScoped)
	if rScoped.CacheHit {
		t.Fatalf("expected different scope to miss unscoped cache")
	}
	if rScoped.TotalThreads != 1 || rScoped.Threads[0].ID != "T1" {
		t.Fatalf("expected scoped src-a to only see T1, got %+v", rScoped.Threads)
	}

	// 4. Simulate background E backfill updating timelines WITHOUT writing any new raw record!
	// rawRevision stays IDENTICAL, only timelineToken changes -> cache MUST invalidate immediately!
	u, err = srv.users.acquire(ctx, "u-tl", false)
	if err != nil || u == nil {
		t.Fatalf("re-acquire u-tl: %v", err)
	}
	tl2 := hzstore.EmptyTimelineState()
	tl2.Memory = hzstore.TimelineMemory{
		Threads: []hzstore.Thread{
			{ID: "T1", Title: "合并后话题"},
		},
		Events: []hzstore.Event{
			{Thread: "T1", Date: "2026/11/01", Text: "旧事件", Records: []string{chunkA0}},
			{Thread: "T1", Date: "2026/12/02", Text: "最新事件", Records: []string{recB0}},
		},
		Directives: tl1.Memory.Directives,
	}
	tok2, err := u.agent.Overlay().SaveTimelines(ctx, hzstore.Scope{}, tok1, tl2)
	if err != nil {
		t.Fatalf("save tl2: %v", err)
	}
	srv.users.release(u)

	code, b3 := postJSON(t, ts, "/v1/workspace/timeline", map[string]any{
		"userId":     "u-tl",
		"summaryOnly": true,
		"sort":        "recent",
		"limit":       5,
	})
	if code != 200 {
		t.Fatalf("timeline post-backfill %d: %s", code, b3)
	}
	var r3 workspaceTimelineResponse
	_ = json.Unmarshal(b3, &r3)
	if r3.CacheHit {
		t.Fatalf("expected post-backfill read with unchanged rawRevision to MISS cache")
	}
	if r3.RawRevision != r1.RawRevision {
		t.Fatalf("expected rawRevision unchanged (%q vs %q)", r3.RawRevision, r1.RawRevision)
	}
	if r3.TimelineToken != tok2 || r3.TotalThreads != 1 || r3.Threads[0].Title != "合并后话题" {
		t.Fatalf("expected fresh merged timeline after backfill, got tok=%q threads=%+v", r3.TimelineToken, r3.Threads)
	}
}
