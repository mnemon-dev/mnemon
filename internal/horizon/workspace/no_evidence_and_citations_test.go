package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	hzconsolidate "github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzsafety "github.com/mnemon-dev/mnemon/internal/horizon/safety"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
)

type selectiveJudge struct {
	scoreFn func(questionText string) float64
}

func (j *selectiveJudge) Decide(_ context.Context, _ any, questions map[string]hzllm.Question) (map[string]float64, hzsafety.Usage, error) {
	out := make(map[string]float64, len(questions))
	for k := range questions {
		if j.scoreFn != nil {
			out[k] = j.scoreFn(k)
		} else {
			out[k] = 0.0
		}
	}
	return out, hzsafety.Usage{}, nil
}

func newEngineBoundaryHarness(t *testing.T, judge hzllm.Decider) (*Server, *httptest.Server) {
	t.Helper()
	cfg := ServerConfig{
		DataRoot:   t.TempDir(),
		AuthKey:    testAuthKey,
		AdminToken: testAdminToken,
		MemoryConfig: hzretrieve.Config{
			Version:  1,
			Strategy: "simple",
			View:     &hzretrieve.ViewConfig{MaxItems: 32, MaxCharacters: 120000},
			Consolidation: &hzconsolidate.Config{
				Mode:           "layered",
				LinkCandidates: 8,
			},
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
	mux := http.NewServeMux()
	srv.RegisterLiteRoutes(mux)
	srv.RegisterViewRoutes(mux, "/v1/views", false)
	srv.RegisterSourceRoutes(mux, "/v1/sources", false)
	srv.RegisterOperationRoutes(mux, "/v1/operations", false)
	srv.RegisterWorkspaceRoutes(mux)
	ts := httptest.NewServer(srv.WrapHandler(mux))
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close()
	})
	return srv, ts
}

func postJSON(t *testing.T, ts *httptest.Server, path string, body any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testAuthKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do %s: %v", path, err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

// TestNoEvidenceStrictOnSmallSourceAndNonEmptyTimelines verifies that when neither
// raw records nor consolidated threads match, filler 1-instructions / 2-topics blocks
// do NOT flip noEvidence to false on the small-source path or standard View build.
func TestNoEvidenceStrictOnSmallSourceAndNonEmptyTimelines(t *testing.T) {
	ctx := context.Background()
	zeroJudge := &selectiveJudge{scoreFn: func(string) float64 { return 0.05 }}
	srv, ts := newEngineBoundaryHarness(t, zeroJudge)

	// Register one small source with unrelated content + consolidated directives & threads.
	code, body := postJSON(t, ts, "/v1/sources/register", map[string]any{
		"userId": "u-noev",
		"source": map[string]any{
			"id":            "src-hangzhou",
			"name":          "Hangzhou Notes",
			"writes":        "replace",
			"consolidation": "manual",
		},
	})
	if code != 200 {
		t.Fatalf("register source %d: %s", code, body)
	}
	code, body = postJSON(t, ts, "/v1/sources/put", map[string]any{
		"userId": "u-noev",
		"record": map[string]any{
			"sourceId": "src-hangzhou",
			"id":       "turn-1",
			"title":    "杭州计划",
			"content":  "杭州周末行程预算先定为 1500 元，住西湖附近。",
			"eventAt":  "2026-11-28T10:00:00Z",
		},
	})
	if code != 200 {
		t.Fatalf("put doc %d: %s", code, body)
	}

	// Seed consolidated timelines containing directives + an unrelated thread so layer() has content.
	u, err := srv.users.acquire(ctx, "u-noev", false)
	if err != nil || u == nil {
		t.Fatalf("acquire user: %v", err)
	}
	_, heads, err := u.store.Heads(ctx, "", hzstore.Scope{SourceIDs: []string{"src-hangzhou"}})
	if err != nil || len(heads) == 0 {
		t.Fatalf("heads: %v len=%d", err, len(heads))
	}
	recID := heads[0].ID
	tl := hzstore.EmptyTimelineState()
	tl.Memory = hzstore.TimelineMemory{
		Threads: []hzstore.Thread{{ID: "T1", Title: "杭州周末行程"}},
		Events:  []hzstore.Event{{Thread: "T1", Date: "2026/11/28", Text: "杭州预算 1500 元", Records: []string{recID}}},
		Directives: []hzstore.Directive{
			{Text: "回答一律先给结论，不要写废话。", Date: "2026/11/28", Records: []string{recID}},
		},
	}
	if _, err := u.agent.Overlay().SaveTimelines(ctx, hzstore.Scope{}, "", tl); err != nil {
		t.Fatalf("save timelines: %v", err)
	}
	srv.users.release(u)

	// Build a View asking about something completely absent (Synology NAS / ski gear).
	code, body = postJSON(t, ts, "/v1/views/build", map[string]any{
		"userId": "u-noev",
		"id":      "view-absent",
		"source":  "search",
		"task":    "群晖 NAS 软路由和滑雪装备怎么选？",
		"scope":   map[string]any{"sourceIds": []string{"src-hangzhou"}},
	})
	if code != 200 {
		t.Fatalf("views/build %d: %s", code, body)
	}
	var built struct {
		NoEvidence bool `json:"noEvidence"`
		View       struct {
			NoEvidence bool `json:"noEvidence"`
		} `json:"view"`
	}
	if err := json.Unmarshal(body, &built); err != nil {
		t.Fatalf("unmarshal build: %v (%s)", err, body)
	}

	// Read the built View and verify noEvidence is strictly true and no filler items were injected.
	code, readBody := postJSON(t, ts, "/v1/views/read", map[string]any{
		"userId": "u-noev",
		"id":      "view-absent",
		"scope":   map[string]any{"sourceIds": []string{"src-hangzhou"}},
	})
	if code != 200 {
		t.Fatalf("views/read %d: %s", code, readBody)
	}
	var page struct {
		NoEvidence  bool            `json:"noEvidence"`
		SearchItems json.RawMessage `json:"searchItems"`
		Items       []any           `json:"items"`
	}
	if err := json.Unmarshal(readBody, &page); err != nil {
		t.Fatalf("unmarshal read: %v", err)
	}
	if !page.NoEvidence {
		t.Fatalf("expected noEvidence=true for absent topic on small source with non-empty timelines, got body=%s", readBody)
	}
	if len(page.Items) != 0 {
		t.Fatalf("expected 0 filler items when noEvidence=true, got %d (%s)", len(page.Items), readBody)
	}
}

// TestBudgetCorrectionNotCollapsedAndScopeSafeCitationExpansion verifies:
// 1) Near-identical budget correction turns (1500 -> 1000) are BOTH preserved (never folded by fuzzy dedup).
// 2) /v1/citations/resolve with expandContext=true stitches all authorized chunks of a >600-char doc,
//    and strictly enforces Scope when only a single chunk/session is authorized.
func TestBudgetCorrectionNotCollapsedAndScopeSafeCitationExpansion(t *testing.T) {
	ctx := context.Background()
	yesJudge := &selectiveJudge{scoreFn: func(k string) float64 {
		if strings.HasPrefix(k, "s") {
			return 0.0
		}
		return 0.92
	}}
	srv, ts := newEngineBoundaryHarness(t, yesJudge)

	// Source A: two near-identical budget statements (1500 vs 1000) + a long >1200 char record that chunks into >=2 records.
	code, body := postJSON(t, ts, "/v1/sources/register", map[string]any{
		"userId": "u-cite",
		"source": map[string]any{
			"id":            "src-budget",
			"name":          "Budget Decisions",
			"writes":        "replace",
			"consolidation": "manual",
		},
	})
	if code != 200 {
		t.Fatalf("register src-budget %d: %s", code, body)
	}
	for _, doc := range []map[string]any{
		{
			"sourceId": "src-budget",
			"id":       "turn-1500",
			"title":    "预算初版",
			"content":  "杭州周末行程总预算先定为 1500 元，包含高铁票、西湖附近酒店和两天餐饮，周五晚上出发周日回。",
			"eventAt":  "2026-11-28T10:00:00Z",
		},
		{
			"sourceId": "src-budget",
			"id":       "turn-1000",
			"title":    "预算更正",
			"content":  "杭州周末行程总预算改定为 1000 元，包含高铁票、西湖附近酒店和两天餐饮，周五晚上出发周日回。",
			"eventAt":  "2026-11-29T10:00:00Z",
		},
	} {
		code, body = postJSON(t, ts, "/v1/sources/put", map[string]any{"userId": "u-cite", "record": doc})
		if code != 200 {
			t.Fatalf("put %v %d: %s", doc["id"], code, body)
		}
	}

	// Verify both 1500 and 1000 survive in View searchItems without fuzzy folding.
	code, body = postJSON(t, ts, "/v1/views/build", map[string]any{
		"userId": "u-cite",
		"id":     "view-budget",
		"source": "search",
		"task":   "杭州周末行程预算分别是多少？",
		"scope":  map[string]any{"sourceIds": []string{"src-budget"}},
	})
	if code != 200 {
		t.Fatalf("build view-budget %d: %s", code, body)
	}
	code, readBody := postJSON(t, ts, "/v1/views/read", map[string]any{
		"userId": "u-cite",
		"id":     "view-budget",
		"scope":  map[string]any{"sourceIds": []string{"src-budget"}},
	})
	if code != 200 {
		t.Fatalf("read view-budget %d: %s", code, readBody)
	}
	if !strings.Contains(string(readBody), "1500") || !strings.Contains(string(readBody), "1000") {
		t.Fatalf("expected BOTH 1500 and 1000 preserved in delivered view without fuzzy folding, got: %s", readBody)
	}

	// Put a long >1300-rune multi-chunk record into src-long, and verify expandContext stitches all chunks.
	code, body = postJSON(t, ts, "/v1/sources/register", map[string]any{
		"userId": "u-cite",
		"source": map[string]any{
			"id":            "src-long",
			"name":          "Long Note",
			"writes":        "replace",
			"consolidation": "manual",
		},
	})
	if code != 200 {
		t.Fatalf("register src-long %d: %s", code, body)
	}
	longBody := "HEAD-MARKER-001 " + strings.Repeat("这是关于杭州西湖行程与预算拆解的详细说明段落，用于触发多切块切分验证。", 25) + " TAIL-MARKER-999"
	code, body = postJSON(t, ts, "/v1/sources/put", map[string]any{
		"userId": "u-cite",
		"record": map[string]any{
			"sourceId": "src-long",
			"id":       "doc-multi",
			"title":    "详细行程文档",
			"content":  longBody,
			"eventAt":  "2026-11-29T11:00:00Z",
		},
	})
	if code != 200 {
		t.Fatalf("put doc-multi %d: %s", code, body)
	}
	var putResp struct {
		Chunks []struct {
			ID string `json:"id"`
		} `json:"chunks"`
	}
	if err := json.Unmarshal(body, &putResp); err != nil {
		t.Fatalf("unmarshal putResp: %v (%s)", err, body)
	}
	if len(putResp.Chunks) < 2 {
		t.Fatalf("expected >=2 chunks for long record, got %d", len(putResp.Chunks))
	}
	firstChunkID := putResp.Chunks[0].ID
	secondChunkID := putResp.Chunks[1].ID

	// Case A: Authorized for src-long -> expandContext returns full stitched doc containing BOTH markers.
	code, citeBody := postJSON(t, ts, "/v1/citations/resolve", map[string]any{
		"userId":       "u-cite",
		"recordIds":     []string{firstChunkID},
		"scope":         map[string]any{"sourceIds": []string{"src-long"}},
		"expandContext": true,
	})
	if code != 200 {
		t.Fatalf("citations/resolve authorized %d: %s", code, citeBody)
	}
	var citeResp struct {
		Citations []resolvedCitationItem `json:"citations"`
	}
	if err := json.Unmarshal(citeBody, &citeResp); err != nil {
		t.Fatalf("unmarshal citeResp: %v", err)
	}
	if len(citeResp.Citations) != 1 {
		t.Fatalf("expected 1 citation, got %d (%s)", len(citeResp.Citations), citeBody)
	}
	c0 := citeResp.Citations[0]
	if c0.ExpandedChunks < 2 || !strings.Contains(c0.ExpandedContent, "HEAD-MARKER-001") || !strings.Contains(c0.ExpandedContent, "TAIL-MARKER-999") {
		t.Fatalf("expected full stitched document with head+tail markers, got chunks=%d content=%q", c0.ExpandedChunks, c0.ExpandedContent)
	}

	// Case B: Scope only authorizes src-budget (NOT src-long) -> zero citations returned, zero leak!
	code, unauthBody := postJSON(t, ts, "/v1/citations/resolve", map[string]any{
		"userId":       "u-cite",
		"recordIds":     []string{firstChunkID},
		"scope":         map[string]any{"sourceIds": []string{"src-budget"}},
		"expandContext": true,
	})
	if code != 200 {
		t.Fatalf("citations/resolve unauth %d: %s", code, unauthBody)
	}
	var unauthResp struct {
		Citations []resolvedCitationItem `json:"citations"`
	}
	_ = json.Unmarshal(unauthBody, &unauthResp)
	if len(unauthResp.Citations) != 0 {
		t.Fatalf("expected 0 citations for unauthorized source scope, got %d (%s)", len(unauthResp.Citations), unauthBody)
	}

	// Case C: Single-chunk session scope! Tag chunk 0 with session_id="only-chunk-0" and chunk 1 with session_id="secret-chunk-1"
	// in record_versions to verify expandContext NEVER leaks an unauthorized sibling chunk.
	u, err := srv.users.acquire(ctx, "u-cite", false)
	if err != nil || u == nil {
		t.Fatalf("acquire u-cite: %v", err)
	}
	wdb := u.store.WriteDB()
	if _, err := wdb.ExecContext(ctx, `UPDATE record_versions SET session_id = 'only-chunk-0', scope = 'session' WHERE id = ?`, firstChunkID); err != nil {
		t.Fatalf("tag chunk0 session: %v", err)
	}
	if _, err := wdb.ExecContext(ctx, `UPDATE record_versions SET session_id = 'secret-chunk-1', scope = 'session' WHERE id = ?`, secondChunkID); err != nil {
		t.Fatalf("tag chunk1 session: %v", err)
	}
	srv.users.release(u)

	code, singleBody := postJSON(t, ts, "/v1/citations/resolve", map[string]any{
		"userId":       "u-cite",
		"recordIds":     []string{firstChunkID},
		"scope":         map[string]any{"sessionId": "only-chunk-0"},
		"expandContext": true,
	})
	if code != 200 {
		t.Fatalf("citations/resolve single-chunk %d: %s", code, singleBody)
	}
	var singleResp struct {
		Citations []resolvedCitationItem `json:"citations"`
	}
	if err := json.Unmarshal(singleBody, &singleResp); err != nil {
		t.Fatalf("unmarshal singleResp: %v", err)
	}
	if len(singleResp.Citations) != 1 {
		t.Fatalf("expected 1 citation for authorized chunk 0, got %d (%s)", len(singleResp.Citations), singleBody)
	}
	sc := singleResp.Citations[0]
	if sc.ExpandedChunks != 1 || strings.Contains(sc.ExpandedContent, "TAIL-MARKER-999") {
		t.Fatalf("single-chunk scope leaked unauthorized sibling chunk! chunks=%d ids=%v content=%q", sc.ExpandedChunks, sc.ExpandedRecordIDs, sc.ExpandedContent)
	}
}
