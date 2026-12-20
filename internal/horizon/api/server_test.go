package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzsafety "github.com/mnemon-dev/mnemon/internal/horizon/safety"
)

type apiJudge struct {
	calls atomic.Int64
}

func (j *apiJudge) Decide(_ context.Context, _ any, questions map[string]hzllm.Question) (map[string]float64, hzsafety.Usage, error) {
	j.calls.Add(1)
	out := make(map[string]float64, len(questions))
	for k := range questions {
		out[k] = 0.9
		if strings.HasPrefix(k, "s") {
			out[k] = 0
		}
	}
	return out, hzsafety.Usage{}, nil
}

type apiPlanner struct {
	calls atomic.Int64
}

func (p *apiPlanner) Complete(_ context.Context, system, prompt string) (string, hzsafety.Usage, error) {
	p.calls.Add(1)
	if strings.Contains(system, `"events":[{`) && strings.Contains(system, `"directives":[{`) {
		recID := "r0"
		for _, line := range strings.Split(prompt, "\n") {
			if strings.HasPrefix(line, "[r") {
				if end := strings.IndexByte(line, ']'); end > 2 {
					recID = line[1:end]
					break
				}
			}
		}
		return `{
			"events":[{"thread":"new: SSH 密钥轮换","date":"2026/11/24","text":"主干流水线切换为只读 ed25519 Deploy Key","entities":["SSH","GitHub"],"records":["` + recID + `"]}],
			"facts":[{"key":"GitHub SSH · 密钥算法","value":"ed25519","date":"2026/11/24","entities":["SSH"],"records":["` + recID + `"],"conflict":false}],
			"directives":[{"text":"CI 自动化发版一律使用只读 Deploy Key","date":"2026/11/24","records":["` + recID + `"]}]
		}`, hzsafety.Usage{}, nil
	}
	return `{"needs":[{"text":"SSH","all":false,"queries":["ed25519"],"anchors":[]}]}`, hzsafety.Usage{}, nil
}

func (p *apiPlanner) CompleteWith(ctx context.Context, system, prompt string, _ int) (string, hzsafety.Usage, error) {
	return p.Complete(ctx, system, prompt)
}

func TestProductServerAdminAndPrimitiveRoutesIsolation(t *testing.T) {
	judge := &apiJudge{}
	planner := &apiPlanner{}
	adminToken := "api-admin-token-0123456789abcdef0123456789"
	authKey := "api-user-key"

	srv, err := NewServer(ServerConfig{
		DataRoot:   t.TempDir(),
		AuthKey:    authKey,
		AdminToken: adminToken,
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

	do := func(method, path string, body any, bearer string) *httptest.ResponseRecorder {
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Retired AML & legacy v1 scattered routes must all return 404.
	for _, retired := range []string{
		"/add", "/search",
		"/v1/add", "/v1/sql", "/v1/query",
		"/v1/sources/register", "/v1/sources/put",
		"/v1/views/subscribe", "/v1/views/subscriptions", "/v1/views/ack-delivery",
		"/v1/views/build", "/v1/views/read",
		"/v1/workspace/timeline", "/v1/citations/resolve",
	} {
		if r := do("POST", retired, map[string]any{"userId": "u1"}, authKey); r.Code != http.StatusNotFound {
			t.Fatalf("expected 404 on %s, got %d %s", retired, r.Code, r.Body.String())
		}
	}

	// Health, Ready, Operations, Admin status
	if r := do("GET", "/health", nil, ""); r.Code != http.StatusOK {
		t.Fatalf("/health status %d", r.Code)
	}
	if r := do("GET", "/ready", nil, ""); r.Code != http.StatusOK {
		t.Fatalf("/ready status %d", r.Code)
	}
	if r := do("GET", "/v1/operations/op-none", nil, authKey); r.Code != http.StatusNotFound {
		t.Fatalf("/v1/operations status %d", r.Code)
	}
	if r := do("GET", "/v1/admin/status", nil, adminToken); r.Code != http.StatusOK {
		t.Fatalf("/v1/admin/status failed: %d %s", r.Code, r.Body.String())
	}
	if r := do("GET", "/v1/admin/status", nil, authKey); r.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when user key calls /v1/admin/status, got %d", r.Code)
	}

	// Converged 4 primitives full flow: write -> consolidate -> search -> resolve
	rWrite := do("POST", "/v1/write", map[string]any{
		"userId":   "u1",
		"sourceId": "codex-ws",
		"id":       "rec-ssh-1",
		"role":     "user",
		"locator":  "session://codex/s1#user/m1",
		"content":  "主干流水线切换为只读 ed25519 Deploy Key",
		"eventAt":  "2026-12-05T10:00:00Z",
	}, authKey)
	if rWrite.Code != http.StatusOK {
		t.Fatalf("POST /v1/write failed: %d %s", rWrite.Code, rWrite.Body.String())
	}
	var wResp struct {
		OpID    string `json:"opId"`
		Records []struct {
			ID string `json:"id"`
		} `json:"records"`
	}
	_ = json.Unmarshal(rWrite.Body.Bytes(), &wResp)
	if len(wResp.Records) == 0 || wResp.Records[0].ID == "" {
		t.Fatalf("expected written chunk record id, got %s", rWrite.Body.String())
	}
	if wResp.OpID != "" {
		if rOp := do("GET", "/v1/operations/"+wResp.OpID, nil, authKey); rOp.Code != http.StatusOK {
			t.Fatalf("GET /v1/operations/%s failed: %d %s", wResp.OpID, rOp.Code, rOp.Body.String())
		}
	}

	if rCons := do("POST", "/v1/consolidate", map[string]any{"userId": "u1", "sourceId": "codex-ws"}, authKey); rCons.Code != http.StatusOK {
		t.Fatalf("POST /v1/consolidate failed: %d %s", rCons.Code, rCons.Body.String())
	}
	if rSearch := do("POST", "/v1/search", map[string]any{"userId": "u1", "query": "ed25519"}, authKey); rSearch.Code != http.StatusOK {
		t.Fatalf("POST /v1/search failed: %d %s", rSearch.Code, rSearch.Body.String())
	}
	if rRes := do("POST", "/v1/resolve", map[string]any{"userId": "u1", "chunkIds": []string{wResp.Records[0].ID}}, authKey); rRes.Code != http.StatusOK {
		t.Fatalf("POST /v1/resolve failed: %d %s", rRes.Code, rRes.Body.String())
	}
}
