package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
)

func TestHorizonV2FourPrimitivesAndNoSQLGateway(t *testing.T) {
	judge := &apiJudge{}
	planner := &apiPlanner{}
	authKey := "primitives-v2-key"

	srv, err := NewServer(ServerConfig{
		DataRoot: t.TempDir(),
		AuthKey:  authKey,
		MemoryConfig: hzretrieve.Config{
			Version:  1,
			Strategy: "simple",
			View:     &hzretrieve.ViewConfig{MaxItems: 50, MaxCharacters: 120000},
		},
		Models: func(hzretrieve.Config) (hzllm.Models, error) {
			return hzllm.Models{Planner: planner, Judge: judge}, nil
		},
		Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	do := func(method, path string, body any) *httptest.ResponseRecorder {
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+authKey)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	if r := do("GET", "/ready", nil); r.Code != http.StatusOK {
		t.Fatalf("GET /ready failed: %d %s", r.Code, r.Body.String())
	}

	for _, blocked := range []string{
		"/v1/sql", "/v1/query",
		"/v1/views/subscribe", "/v1/views/subscriptions", "/v1/views/ack-delivery",
		"/v1/views/build", "/v1/views/read", "/v1/views/list",
		"/v1/sources/put", "/v1/sources/register",
		"/v1/workspace/timeline", "/v1/citations/resolve", "/v1/add",
	} {
		if r := do("POST", blocked, map[string]any{"userId": "u-prim"}); r.Code != http.StatusNotFound {
			t.Fatalf("expected 404 on retired/forbidden route %s, got %d %s", blocked, r.Code, r.Body.String())
		}
	}

	if r := do("POST", "/v1/write", map[string]any{
		"userId":      "u-prim",
		"sourceId":    "codex-main",
		"id":          "doc-1",
		"role":        "user",
		"locator":     "session://codex/s1#user/m1",
		"content":     "主干流水线切换为只读 ed25519 Deploy Key",
		"contentHash": "00000000000000000000000000000000",
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on contentHash mismatch, got %d %s", r.Code, r.Body.String())
	}

	rWrite := do("POST", "/v1/write", map[string]any{
		"userId":   "u-prim",
		"sourceId": "codex-main",
		"id":       "doc-1",
		"role":     "user",
		"locator":  "session://codex/s1#user/m1",
		"content":  "主干流水线切换为只读 ed25519 Deploy Key",
		"eventAt":  "2026-12-05T10:00:00Z",
	})
	if rWrite.Code != http.StatusOK {
		t.Fatalf("POST /v1/write failed: %d %s", rWrite.Code, rWrite.Body.String())
	}
	var writeResp map[string]any
	_ = json.Unmarshal(rWrite.Body.Bytes(), &writeResp)

	rCons := do("POST", "/v1/consolidate", map[string]any{
		"userId":   "u-prim",
		"sourceId": "codex-main",
	})
	if rCons.Code != http.StatusOK {
		t.Fatalf("POST /v1/consolidate failed: %d %s", rCons.Code, rCons.Body.String())
	}

	rSearch := do("POST", "/v1/search", map[string]any{
		"userId": "u-prim",
		"query":  "ed25519",
	})
	if rSearch.Code != http.StatusOK {
		t.Fatalf("POST /v1/search failed: %d %s", rSearch.Code, rSearch.Body.String())
	}

	var chunkID string
	if recs, ok := writeResp["records"].([]any); ok && len(recs) > 0 {
		if m, ok := recs[0].(map[string]any); ok {
			if id, ok := m["id"].(string); ok {
				chunkID = id
			}
		}
	}
	rResolve := do("POST", "/v1/resolve", map[string]any{
		"userId":   "u-prim",
		"chunkIds": []string{chunkID},
	})
	if rResolve.Code != http.StatusOK {
		t.Fatalf("POST /v1/resolve failed: %d %s", rResolve.Code, rResolve.Body.String())
	}
}

func TestPrimitiveWriteLongSharedPrefixLocatorsAndExactWhitespace(t *testing.T) {
	judge := &apiJudge{}
	planner := &apiPlanner{}
	authKey := "primitives-loc-key"

	srv, err := NewServer(ServerConfig{
		DataRoot: t.TempDir(),
		AuthKey:  authKey,
		MemoryConfig: hzretrieve.Config{
			Version:  1,
			Strategy: "simple",
			View:     &hzretrieve.ViewConfig{MaxItems: 50, MaxCharacters: 120000},
		},
		Models: func(hzretrieve.Config) (hzllm.Models, error) {
			return hzllm.Models{Planner: planner, Judge: judge}, nil
		},
		Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	do := func(method, path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+authKey)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	prefix := "session://codex/" + strings.Repeat("deeply-nested-workspace-path-prefix-", 4)
	if len(prefix) <= 120 {
		t.Fatalf("prefix must exceed 120 bytes, got %d", len(prefix))
	}

	batch := make([]map[string]any, 0, 11)
	for i := 0; i < 11; i++ {
		content := fmt.Sprintf("第 %d 条消息：评测中途叫停后继续跑完。", i)
		if i < 3 {
			content = "\n  " + content + " \t\n"
		}
		sum := sha256.Sum256([]byte(content))
		batch = append(batch, map[string]any{
			"role":        "user",
			"locator":     fmt.Sprintf("%s#msg-%02d", prefix, i),
			"content":     content,
			"contentHash": hex.EncodeToString(sum[:]),
			"eventAt":     fmt.Sprintf("2026-10-14T14:%02d:00Z", i),
		})
	}

	rWrite := do("POST", "/v1/write", map[string]any{
		"userId":   "u-long-loc",
		"sourceId": "ws-reversal",
		"records":  batch,
	})
	if rWrite.Code != http.StatusOK {
		t.Fatalf("POST /v1/write 11 long-prefix records failed: %d %s", rWrite.Code, rWrite.Body.String())
	}
	var resp struct {
		Written int              `json:"written"`
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(rWrite.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode write resp: %v", err)
	}
	if resp.Written != 11 || len(resp.Records) != 11 {
		t.Fatalf("expected 11 written records, got written=%d len=%d", resp.Written, len(resp.Records))
	}
	seenID := map[string]bool{}
	for _, rec := range resp.Records {
		id, _ := rec["id"].(string)
		if id == "" || seenID[id] {
			t.Fatalf("expected 11 unique derived record IDs, got collision %q", id)
		}
		seenID[id] = true
	}

	rReplay := do("POST", "/v1/write", map[string]any{
		"userId":   "u-long-loc",
		"sourceId": "ws-reversal",
		"records":  batch,
	})
	if rReplay.Code != http.StatusOK {
		t.Fatalf("expected idempotent replay HTTP 200, got %d %s", rReplay.Code, rReplay.Body.String())
	}
}
