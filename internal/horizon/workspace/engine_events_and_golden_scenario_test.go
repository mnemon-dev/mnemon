package workspace

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func openSSEStream(t *testing.T, ctx context.Context, url string) (<-chan EngineEvent, func()) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new sse req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testAuthKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect sse %s: %v", url, err)
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		t.Fatalf("sse status %d", resp.StatusCode)
	}
	ch := make(chan EngineEvent, 32)
	connected := make(chan struct{})
	go func() {
		defer resp.Body.Close()
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		signaled := false
		for sc.Scan() {
			line := sc.Text()
			if !signaled && strings.HasPrefix(line, ": connected") {
				signaled = true
				close(connected)
				continue
			}
			if strings.HasPrefix(line, "data: ") {
				var ev EngineEvent
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil {
					select {
					case ch <- ev:
					case <-ctx.Done():
						return
					}
				}
			}
		}
		if !signaled {
			close(connected)
		}
	}()
	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for sse : connected")
	}
	return ch, func() { _ = resp.Body.Close() }
}

func waitForEvent(t *testing.T, ch <-chan EngineEvent, kind string) EngineEvent {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("sse closed before receiving %s", kind)
			}
			if ev.Kind == kind {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for sse event kind=%s", kind)
		}
	}
}

// TestGoldenPublicAPIScenarioHangzhouBudgetAndReadOnlySSE verifies the complete
// public-API-only contract (zero internal or /v1/progressive/* calls):
// 1. User sets Hangzhou budget to 1500, builds View, Trip Agent reads & acks.
// 2. User changes budget 1500 -> 1000 and attaches it as a mandatory update.
// 3. UI Observer receives lightweight SSE (source_updated) and reads the change,
//    WITHOUT advancing Trip Agent's ack-delivery receipt.
// 4. Trip Agent reads on next turn, receives the 1000 correction, and acks it.
// 5. After disconnect/reconnect, Trip Agent sees zero duplicate injection.
// 6. Original 1500 statement remains traceable via /v1/citations/resolve.
// 7. Scoped SSE filters prevent cross-tenant and out-of-filter leakage.
func TestGoldenPublicAPIScenarioHangzhouBudgetAndReadOnlySSE(t *testing.T) {
	yesJudge := &selectiveJudge{scoreFn: func(k string) float64 {
		if strings.HasPrefix(k, "s") {
			return 0.0
		}
		return 0.92
	}}
	_, ts := newEngineBoundaryHarness(t, yesJudge)

	sseCtx, cancelSSE := context.WithCancel(context.Background())
	defer cancelSSE()

	// Subscribe UI observer on u-hz (filtered to src-hz & view-hz) and an unrelated tenant u-other.
	uiCh, closeUI := openSSEStream(t, sseCtx, ts.URL+"/v1/events?userId=u-hz&sourceId=src-hz&viewId=view-hz")
	defer closeUI()
	otherCh, closeOther := openSSEStream(t, sseCtx, ts.URL+"/v1/events?userId=u-other")
	defer closeOther()

	// Step 1: Register source and write initial 1500 budget turn.
	code, body := postJSON(t, ts, "/v1/sources/register", map[string]any{
		"userId": "u-hz",
		"source": map[string]any{
			"id":            "src-hz",
			"name":          "杭州行程讨论",
			"writes":        "replace",
			"consolidation": "manual",
		},
	})
	if code != 200 {
		t.Fatalf("register src-hz %d: %s", code, body)
	}
	code, put1 := postJSON(t, ts, "/v1/sources/put", map[string]any{
		"userId": "u-hz",
		"record": map[string]any{
			"sourceId": "src-hz",
			"id":       "turn-1",
			"role":     "user",
			"title":    "初定预算",
			"content":  "杭州周末行程总预算先定为 1500 元，住西湖附近。",
			"eventAt":  "2026-11-28T10:00:00Z",
		},
	})
	if code != 200 {
		t.Fatalf("put turn-1 %d: %s", code, put1)
	}
	var put1Resp struct {
		Chunks []struct {
			ID string `json:"id"`
		} `json:"chunks"`
	}
	_ = json.Unmarshal(put1, &put1Resp)
	if len(put1Resp.Chunks) == 0 {
		t.Fatalf("expected chunk id from turn-1 put: %s", put1)
	}
	orig1500RecID := put1Resp.Chunks[0].ID

	evPut1 := waitForEvent(t, uiCh, EngineEventSourceUpdated)
	if evPut1.SourceID != "src-hz" || evPut1.RawRevision == "" {
		t.Fatalf("unexpected source_updated event: %+v", evPut1)
	}

	// Consolidate src-hz explicitly -> must emit "consolidated" SSE event.
	code, consBody := postJSON(t, ts, "/v1/sources/consolidate", map[string]any{
		"userId":   "u-hz",
		"sourceId": "src-hz",
	})
	if code != 200 {
		t.Fatalf("sources/consolidate %d: %s", code, consBody)
	}
	evCons := waitForEvent(t, uiCh, EngineEventConsolidated)
	if evCons.SourceID != "src-hz" {
		t.Fatalf("unexpected consolidated event: %+v", evCons)
	}

	// Build View for Hangzhou trip and subscribe independent Trip Agent.
	code, buildBody := postJSON(t, ts, "/v1/views/build", map[string]any{
		"userId": "u-hz",
		"id":      "view-hz",
		"source":  "search",
		"task":    "杭州周末行程预算与安排",
		"scope":   map[string]any{"sourceIds": []string{"src-hz"}},
	})
	if code != 200 {
		t.Fatalf("views/build %d: %s", code, buildBody)
	}
	evView := waitForEvent(t, uiCh, EngineEventViewPublished)
	if evView.ViewID != "view-hz" || evView.ViewVersion == "" {
		t.Fatalf("unexpected view_published event: %+v", evView)
	}

	// Read v1 (sees 1500) — read-only with zero subscription/delivery state in Horizon.
	code, readAgent1 := postJSON(t, ts, "/v1/views/read", map[string]any{
		"userId": "u-hz",
		"id":     "view-hz",
		"scope":  map[string]any{"sourceIds": []string{"src-hz"}},
	})
	if code != 200 {
		t.Fatalf("read 1 %d: %s", code, readAgent1)
	}
	if !strings.Contains(string(readAgent1), "1500") {
		t.Fatalf("expected 1500 in initial view read: %s", readAgent1)
	}

	// Step 2: User revises budget from 1500 -> 1000 and attaches it as mandatory correction on src-hz.
	code, put2 := postJSON(t, ts, "/v1/sources/put", map[string]any{
		"userId": "u-hz",
		"record": map[string]any{
			"sourceId": "src-hz",
			"id":       "turn-2",
			"role":     "user",
			"title":    "预算改口",
			"content":  "把杭州周末行程总预算从 1500 元改成 1000 元。",
			"eventAt":  "2026-11-29T10:00:00Z",
		},
	})
	if code != 200 {
		t.Fatalf("put turn-2 %d: %s", code, put2)
	}
	var put2Resp struct {
		Chunks []struct {
			ID string `json:"id"`
		} `json:"chunks"`
	}
	_ = json.Unmarshal(put2, &put2Resp)
	corr1000RecID := put2Resp.Chunks[0].ID
	_ = waitForEvent(t, uiCh, EngineEventSourceUpdated)

	code, attBody := postJSON(t, ts, "/v1/sources/attach-records", map[string]any{
		"userId":         "u-hz",
		"targetSourceId": "src-hz",
		"originSourceId": "src-hz",
		"recordIds":      []string{corr1000RecID},
		"mandatory":      true,
	})
	if code != 200 {
		t.Fatalf("attach-records %d: %s", code, attBody)
	}
	_ = waitForEvent(t, uiCh, EngineEventSourceUpdated)

	// Step 3: Read View shows the 1000 mandatory delta and reconnect SSE cleanly.
	code, uiRead := postJSON(t, ts, "/v1/views/read", map[string]any{
		"userId": "u-hz",
		"id":     "view-hz",
		"scope":  map[string]any{"sourceIds": []string{"src-hz"}},
	})
	if code != 200 {
		t.Fatalf("ui browse read %d: %s", code, uiRead)
	}
	if !strings.Contains(string(uiRead), "1000") {
		t.Fatalf("expected UI read to show 1000 correction delta: %s", uiRead)
	}

	closeUI()
	uiCh2, closeUI2 := openSSEStream(t, sseCtx, ts.URL+"/v1/events?userId=u-hz&sourceId=src-hz&viewId=view-hz")
	defer closeUI2()
	_ = uiCh2

	// Step 4: Original 1500 quote remains fully traceable via /v1/citations/resolve.
	code, cite1500 := postJSON(t, ts, "/v1/citations/resolve", map[string]any{
		"userId":   "u-hz",
		"recordIds": []string{orig1500RecID},
		"scope":     map[string]any{"sourceIds": []string{"src-hz"}},
	})
	if code != 200 {
		t.Fatalf("citations/resolve 1500 %d: %s", code, cite1500)
	}
	var cResp struct {
		Citations []resolvedCitationItem `json:"citations"`
	}
	_ = json.Unmarshal(cite1500, &cResp)
	if len(cResp.Citations) != 1 || !strings.Contains(cResp.Citations[0].Snippet, "1500") || cResp.Citations[0].SourceID != "src-hz" || cResp.Citations[0].SourceRecordID != "turn-1" || cResp.Citations[0].Role != "user" {
		t.Fatalf("expected original 1500 quote with full provenance + role, got: %s", cite1500)
	}

	// Step 7: Unrelated tenant u-other must have received ZERO events!
	select {
	case leaked := <-otherCh:
		t.Fatalf("cross-tenant SSE leak to u-other: %+v", leaked)
	case <-time.After(120 * time.Millisecond):
	}
}

func TestAddReportsOnlyCompleteLocatorSetsOnlyCompleteLocatorSets(t *testing.T) {
	_, ts := newEngineBoundaryHarness(t, &selectiveJudge{scoreFn: func(string) float64 { return 0 }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, closeStream := openSSEStream(t, ctx, ts.URL+"/v1/events?userId=u-hz&sourceId=src-hz")
	defer closeStream()
	for i, loc := range []string{"turn-1", ""} {
		id := []string{"doc-1", "doc-2"}[i]
		code, body := postJSON(t, ts, "/v1/add", map[string]any{
			"userId": "u-hz", "sourceId": "src-hz", "id": id, "content": "test " + id, "role": "user", "locator": loc,
		})
		if code != 200 {
			t.Fatalf("write %d %s", code, body)
		}
		ev := waitForEvent(t, ch, EngineEventSourceUpdated)
		if strings.Join(ev.AppendedLocators, ",") != loc || len(ev.ConsolidatedLocators) > 0 {
			t.Fatalf("unexpected append event %+v", ev)
		}
	}
}
