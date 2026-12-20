package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	hzconsolidate "github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzsafety "github.com/mnemon-dev/mnemon/internal/horizon/safety"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
	hzview "github.com/mnemon-dev/mnemon/internal/horizon/view"
)

const testAuthKey = "ws-test-key"
const testAdminToken = "ws-admin-token-0123456789abcdef0123456789"

type fakeWSPlanner struct {
	mu      sync.Mutex
	prompts []string
}

func (p *fakeWSPlanner) Complete(_ context.Context, system, prompt string) (string, hzsafety.Usage, error) {
	p.mu.Lock()
	p.prompts = append(p.prompts, prompt)
	p.mu.Unlock()
	if strings.HasPrefix(system, "Plan a memory search.") {
		return `{"needs":[{"text":"release schedule","all":false,"queries":["release"],"anchors":[]}]}`, hzsafety.Usage{}, nil
	}
	return "release", hzsafety.Usage{}, nil
}

func (p *fakeWSPlanner) seen() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.prompts)
}

type fakeWSJudge struct{}

func (j *fakeWSJudge) Decide(_ context.Context, _ any, questions map[string]hzllm.Question) (map[string]float64, hzsafety.Usage, error) {
	out := make(map[string]float64, len(questions))
	for k := range questions {
		out[k] = 0.9
		if strings.HasPrefix(k, "s") {
			out[k] = 0
		}
	}
	return out, hzsafety.Usage{}, nil
}

type fakeWSConsolidator struct {
	calls atomic.Int64
}

func (c *fakeWSConsolidator) Complete(_ context.Context, _, _ string) (string, hzsafety.Usage, error) {
	c.calls.Add(1)
	return `{"events":[{"thread":"new: Release","date":"2026/01/01","text":"Release Friday.","records":["r0"]}]}`, hzsafety.Usage{}, nil
}

type wsHarness struct {
	server       *Server
	root         string
	planner      *fakeWSPlanner
	judge        *fakeWSJudge
	consolidator *fakeWSConsolidator
}

func newWSHarness(t *testing.T, edit func(*ServerConfig)) *wsHarness {
	t.Helper()
	h := &wsHarness{
		root:         t.TempDir(),
		planner:      &fakeWSPlanner{},
		judge:        &fakeWSJudge{},
		consolidator: &fakeWSConsolidator{},
	}
	cfg := ServerConfig{
		DataRoot:   h.root,
		AuthKey:    testAuthKey,
		AdminToken: testAdminToken,
		MemoryConfig: hzretrieve.Config{
			Version:  1,
			Strategy: "simple",
			View:     &hzretrieve.ViewConfig{MaxItems: 100, MaxCharacters: 240000},
		},
		Models: func(hzretrieve.Config) (hzllm.Models, error) {
			return hzllm.Models{Planner: h.planner, Judge: h.judge, Consolidator: h.consolidator}, nil
		},
		Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	if edit != nil {
		edit(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.freeDisk = func(string) (uint64, error) { return 100 << 30, nil }
	t.Cleanup(func() { _ = srv.Close() })
	h.server = srv
	return h
}

func (h *wsHarness) call(method, path string, body any, headers ...string) *httptest.ResponseRecorder {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if len(headers) == 0 {
		req.Header.Set("Authorization", "Bearer "+testAuthKey)
	} else {
		for i := 0; i+1 < len(headers); i += 2 {
			if headers[i+1] != "" {
				req.Header.Set(headers[i], headers[i+1])
			}
		}
	}
	rec := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(rec, req)
	return rec
}

func (h *wsHarness) adminCall(method, path string, body any, token string) *httptest.ResponseRecorder {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.server.AdminHandler().ServeHTTP(rec, req)
	return rec
}

func decodeWS[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %T: %v (%s)", out, err, rec.Body.String())
	}
	return out
}

func TestOpenUserStoreClosesWhatItOpenedOnPanic(t *testing.T) {
	var opened *hzstore.Store
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic")
			}
		}()
		_, _, _, _ = openUserStore(t.TempDir(), nil, func(st *hzstore.Store, _ string) (*hzretrieve.Agent, error) {
			opened = st
			panic("agent bug")
		})
	}()
	if opened == nil {
		t.Fatal("store was not opened")
	}
	if _, err := opened.Get(context.Background(), hzstore.GetRequest{IDs: []string{}}); err == nil {
		t.Fatal("store remained open after panic")
	}
}

func TestRegistryOpenPanicIsAnErrorAndEvictsLRU(t *testing.T) {
	calls := 0
	g := newRegistry(t.TempDir(), 4, func(string) (*hzstore.Store, *hzretrieve.Agent, func(), error) {
		calls++
		if calls == 1 {
			panic("open bug")
		}
		return nil, nil, nil, nil
	})
	_, err := g.acquire(context.Background(), "u1", true)
	if err == nil || !strings.Contains(err.Error(), "open bug") {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	entry, err := g.acquire(ctx, "u1", true)
	if err != nil || calls != 2 {
		t.Fatal(err, calls)
	}
	g.release(entry)

	h := newWSHarness(t, func(c *ServerConfig) { c.MaxOpenStores = 1 })
	a, b := userKey("u1"), userKey("u2")
	if h.server.users.isOpen(a) {
		t.Fatal("u1 should not be open initially")
	}
	decodeWS[hzstore.Source](t, h.call("POST", "/sources/register", map[string]any{
		"userId": "u1", "source": map[string]any{"id": "notes", "writes": "replace", "consolidation": "manual"},
	}))
	if !h.server.users.isOpen(a) || h.server.users.isOpen(b) {
		t.Fatal("expected only u1 open")
	}
	decodeWS[hzstore.Source](t, h.call("POST", "/sources/register", map[string]any{
		"userId": "u2", "source": map[string]any{"id": "notes", "writes": "replace", "consolidation": "manual"},
	}))
	if h.server.users.isOpen(a) || !h.server.users.isOpen(b) {
		t.Fatal("expected u2 to evict u1")
	}
}

func TestSourceAndViewLifecycleWithManualCheckpointAndFences(t *testing.T) {
	h := newWSHarness(t, nil)
	callSrc := func(action string, fields map[string]any) *httptest.ResponseRecorder {
		body := map[string]any{"userId": "source-user"}
		for k, v := range fields {
			body[k] = v
		}
		return h.call("POST", "/sources/"+action, body)
	}
	decodeWS[hzstore.Source](t, callSrc("register", map[string]any{
		"source": map[string]any{"id": "notes", "writes": "replace", "consolidation": "manual"},
	}))
	text := `Release Friday. Ticket {"id":"2ce73d2a-e832-497f-b65f-72820f912c2a"}.`
	doc := decodeWS[hzstore.SourceDocument](t, callSrc("put", map[string]any{
		"document": map[string]any{"sourceId": "notes", "id": "release.txt", "content": text},
	}))
	if doc.Content != text || len(doc.Records) != 1 {
		t.Fatal(doc)
	}
	before := h.planner.seen()
	result := decodeWS[struct{ View hzretrieve.View }](t, callSrc("search", map[string]any{
		"sourceIds": []string{"notes"}, "question": "When is release?",
	}))
	if result.View.StopReason != "source-complete" || result.View.Stats.PlannerCalls != 0 || result.View.Stats.DecisionCalls != 1 || h.planner.seen() != before || h.consolidator.calls.Load() != 0 {
		t.Fatalf("unexpected search stats: %+v", result.View)
	}
	reg := decodeWS[hzview.RegisteredView](t, h.call("POST", "/views/register", map[string]any{
		"userId": "source-user", "id": "release-view", "task": "When is release?", "source": "search",
		"scope": map[string]any{"sourceIds": []string{"notes"}},
	}))
	page := decodeWS[hzview.ViewPage](t, h.call("POST", "/views/read", map[string]any{
		"userId": "source-user", "id": reg.ID, "scope": reg.Scope,
	}))
	if page.Stats.ModelCalls != 0 {
		t.Fatal(page.Stats)
	}
	updated := decodeWS[hzstore.SourceDocument](t, callSrc("put", map[string]any{
		"document": map[string]any{"sourceId": "notes", "id": doc.ID, "content": "Release Monday.", "ifVersion": doc.Version},
	}))
	if updated.Version == doc.Version {
		t.Fatal("expected updated version")
	}
	if stale := h.call("POST", "/views/read", map[string]any{
		"userId": "source-user", "id": reg.ID, "scope": reg.Scope,
	}); stale.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale view, got %d", stale.Code)
	}
	decodeWS[hzview.RegisteredView](t, h.call("POST", "/views/refresh", map[string]any{
		"userId": "source-user", "id": reg.ID, "scope": reg.Scope, "expectedRevision": page.Revision,
	}))
	if h.consolidator.calls.Load() != 0 {
		t.Fatal("manual checkpoint violated during refresh")
	}
}

func TestAdminCanonicalPrefixAndAuth(t *testing.T) {
	h := newWSHarness(t, func(c *ServerConfig) {
		c.MemoryConfig.Consolidation = &hzconsolidate.Config{Mode: "layered"}
	})
	if unauth := h.adminCall("GET", "/v1/admin/status", nil, ""); unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without admin token, got %d", unauth.Code)
	}
	st := decodeWS[AdminStatus](t, h.adminCall("GET", "/v1/admin/status", nil, testAdminToken))
	if st.OpenStores < 0 {
		t.Fatalf("/v1/admin/status invalid openStores")
	}
	if r := h.adminCall("GET", "/v1/admin/stores", nil, testAdminToken); r.Code != http.StatusOK {
		t.Fatalf("/v1/admin/stores status %d", r.Code)
	}
	if r := h.adminCall("GET", "/admin/status", nil, testAdminToken); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on retired /admin/status, got %d", r.Code)
	}
	if r := h.adminCall("GET", "/admin/v1/stores", nil, testAdminToken); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on retired /admin/v1/stores, got %d", r.Code)
	}
	ready := decodeWS[struct {
		Ready bool `json:"ready"`
	}](t, h.adminCall("GET", "/ready", nil, testAdminToken))
	if !ready.Ready {
		t.Fatal("expected server ready")
	}
}

func TestBackgroundSchedulerAndConcurrentWorkspaceRace(t *testing.T) {
	h := newWSHarness(t, func(c *ServerConfig) {
		c.MemoryConfig.Consolidation = &hzconsolidate.Config{Mode: "layered", BatchCharacters: 100}
		c.Consolidation = ConsolidationBackground
		c.ConsolidationWorkers = 2
	})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			uid := fmt.Sprintf("user-%d", idx)
			srcID := "docs"
			r1 := h.call("POST", "/sources/register", map[string]any{
				"userId": uid, "source": map[string]any{"id": srcID, "writes": "replace", "consolidation": "background"},
			})
			if r1.Code != http.StatusOK {
				t.Errorf("register %d: %s", r1.Code, r1.Body.String())
				return
			}
			r2 := h.call("POST", "/sources/put", map[string]any{
				"userId": uid, "document": map[string]any{
					"sourceId": srcID, "id": "d1", "content": strings.Repeat("Release notes update. ", 10),
				},
			})
			if r2.Code != http.StatusOK {
				t.Errorf("put %d: %s", r2.Code, r2.Body.String())
				return
			}
			r3 := h.call("POST", "/views/register", map[string]any{
				"userId": uid, "id": "v1", "task": "Release notes", "source": "search",
				"scope": map[string]any{"sourceIds": []string{srcID}},
			})
			if r3.Code != http.StatusOK {
				t.Errorf("view register %d: %s", r3.Code, r3.Body.String())
				return
			}
			r4 := h.call("POST", "/views/read", map[string]any{
				"userId": uid, "id": "v1", "scope": map[string]any{"sourceIds": []string{srcID}},
			})
			if r4.Code != http.StatusOK && r4.Code != http.StatusConflict {
				t.Errorf("view read %d: %s", r4.Code, r4.Body.String())
			}
		}(i)
	}
	wg.Wait()
	if err := errors.Join(h.server.SettleHolds(context.Background())); err != nil {
		t.Fatal(err)
	}
}
