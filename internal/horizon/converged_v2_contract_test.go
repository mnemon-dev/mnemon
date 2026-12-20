package horizon_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	hzapi "github.com/mnemon-dev/mnemon/internal/horizon/api"
	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzsafety "github.com/mnemon-dev/mnemon/internal/horizon/safety"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
	hzworkspace "github.com/mnemon-dev/mnemon/internal/horizon/workspace"
	_ "modernc.org/sqlite"
)

type v2StubJudge struct{}

func (v2StubJudge) Decide(_ context.Context, _ any, qs map[string]hzllm.Question) (map[string]float64, hzsafety.Usage, error) {
	out := make(map[string]float64, len(qs))
	for k := range qs {
		out[k] = 0.9
		if strings.HasPrefix(k, "s") {
			out[k] = 0
		}
	}
	return out, hzsafety.Usage{}, nil
}

type v2StubPlanner struct{}

func (v2StubPlanner) Complete(_ context.Context, system, prompt string) (string, hzsafety.Usage, error) {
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
			"events":[{"thread":"new: 灰度上线","date":"2026/12/05","text":"确认灰度比例为 10%","entities":["灰度"],"records":["` + recID + `"]}],
			"facts":[{"key":"灰度比例","value":"10%","date":"2026/12/05","entities":["灰度"],"records":["` + recID + `"],"conflict":false}],
			"directives":[{"text":"灰度发布前必须先确认回滚方案","date":"2026/12/05","records":["` + recID + `"]}]
		}`, hzsafety.Usage{}, nil
	}
	return `{"needs":[{"text":"灰度","all":false,"queries":["10%"],"anchors":[]}]}`, hzsafety.Usage{}, nil
}

func (p v2StubPlanner) CompleteWith(ctx context.Context, system, prompt string, _ int) (string, hzsafety.Usage, error) {
	return p.Complete(ctx, system, prompt)
}

func TestConvergedV2ContractInvariants(t *testing.T) {
	dataRoot := t.TempDir()
	authKey := "converged-v2-key"
	memCfg := hzworkspace.DefaultMemoryConfig()
	memCfg.View = &hzretrieve.ViewConfig{MaxItems: 50, MaxCharacters: 120000}
	srv, err := hzapi.NewServer(hzworkspace.ServerConfig{
		DataRoot:     dataRoot,
		AuthKey:      authKey,
		MemoryConfig: memCfg,
		Models: func(hzretrieve.Config) (hzllm.Models, error) {
			return hzllm.Models{Planner: v2StubPlanner{}, Judge: v2StubJudge{}}, nil
		},
		Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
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

	for _, retired := range []string{
		"/v1/sql", "/v1/query", "/v1/add",
		"/v1/sources/register", "/v1/sources/put", "/v1/sources/sync", "/v1/sources/consolidate",
		"/v1/views/subscribe", "/v1/views/subscriptions", "/v1/views/ack-delivery",
		"/v1/views/build", "/v1/views/read", "/v1/views/list",
		"/v1/workspace/timeline", "/v1/workspace/discover", "/v1/citations/resolve",
	} {
		if r := do("POST", retired, map[string]any{"userId": "u1"}); r.Code != http.StatusNotFound {
			t.Fatalf("expected 404 on %s, got %d %s", retired, r.Code, r.Body.String())
		}
	}

	writeBody := map[string]any{
		"userId":   "u1",
		"sourceId": "ws-alpha",
		"id":       "canary-doc-1",
		"opId":     "op-write-canary-1",
		"role":     "user",
		"locator":  "session://codex/s-alpha#user/m1",
		"content":  "最终拍板：灰度比例确定为 10% 上线。",
		"eventAt":  "2026-12-05T10:00:00Z",
	}
	r1 := do("POST", "/v1/write", writeBody)
	if r1.Code != http.StatusOK {
		t.Fatalf("POST /v1/write failed: %d %s", r1.Code, r1.Body.String())
	}
	r1Retry := do("POST", "/v1/write", writeBody)
	if r1Retry.Code != http.StatusOK {
		t.Fatalf("idempotent POST /v1/write retry failed: %d %s", r1Retry.Code, r1Retry.Body.String())
	}
	var wr struct {
		Records []struct {
			ID string `json:"id"`
		} `json:"records"`
	}
	_ = json.Unmarshal(r1.Body.Bytes(), &wr)
	if len(wr.Records) == 0 {
		t.Fatalf("expected records in write response: %s", r1.Body.String())
	}

	if rc := do("POST", "/v1/consolidate", map[string]any{"userId": "u1", "sourceId": "ws-alpha"}); rc.Code != http.StatusOK {
		t.Fatalf("POST /v1/consolidate failed: %d %s", rc.Code, rc.Body.String())
	} else {
		t.Logf("consolidate response: %s", rc.Body.String())
	}
	if rs := do("POST", "/v1/search", map[string]any{"userId": "u1", "query": "灰度 10%"}); rs.Code != http.StatusOK {
		t.Fatalf("POST /v1/search failed: %d %s", rs.Code, rs.Body.String())
	}
	if rr := do("POST", "/v1/resolve", map[string]any{"userId": "u1", "chunkIds": []string{wr.Records[0].ID}}); rr.Code != http.StatusOK {
		t.Fatalf("POST /v1/resolve failed: %d %s", rr.Code, rr.Body.String())
	}

	dbPath := filepath.Join(dataRoot, "users", hzworkspace.UserKey("u1"), hzstore.HorizonDBName)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open horizon.db: %v", err)
	}
	defer db.Close()

	for _, retiredTbl := range []string{"view_subscriptions", "view_deliveries"} {
		var cnt int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, retiredTbl).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("retired table %q must not exist in horizon.db (cnt=%d err=%v)", retiredTbl, cnt, err)
		}
	}
	for _, hzTbl := range []string{"hz_records", "hz_chunks", "hz_threads", "hz_events", "hz_facts", "hz_directives", "hz_evidence"} {
		var cnt int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + hzTbl).Scan(&cnt); err != nil || cnt == 0 {
			t.Fatalf("expected non-empty %s in horizon.db, got cnt=%d err=%v", hzTbl, cnt, err)
		}
	}
}

func TestArchZeroCommentsInNewV2Files(t *testing.T) {
	repoRoot := findRepoRoot(t)
	targets := []string{
		"pkg/index",
		"cmd/mnemon-index",
		"pkg/sessioninput/index_ext.go",
		"internal/horizon/store/hz_views.go",
		"internal/horizon/store/hz_views_test.go",
		"internal/horizon/workspace/primitives.go",
		"internal/horizon/api/primitives_v2_test.go",
		"internal/horizon/converged_v2_contract_test.go",
	}
	fset := token.NewFileSet()
	checkFile := func(fullPath, rel string) {
		file, err := parser.ParseFile(fset, fullPath, nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		if len(file.Comments) > 0 {
			pos := fset.Position(file.Comments[0].Pos())
			t.Errorf("comment violation in %s:%d: expected zero comments, found %d group(s)", rel, pos.Line, len(file.Comments))
		}
	}
	for _, rel := range targets {
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		info, err := os.Stat(full)
		if err != nil {
			t.Fatalf("stat %s: %v", rel, err)
		}
		if !info.IsDir() {
			checkFile(full, rel)
			continue
		}
		err = filepath.WalkDir(full, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") {
				return nil
			}
			r, _ := filepath.Rel(repoRoot, p)
			checkFile(p, filepath.ToSlash(r))
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", rel, err)
		}
	}
}
