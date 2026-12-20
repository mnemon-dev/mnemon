package consolidate_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

type fakeCompleter struct {
	fn func(system, prompt string) (string, safety.Usage, error)
}

func (f *fakeCompleter) Complete(_ context.Context, system, prompt string) (string, safety.Usage, error) {
	return f.fn(system, prompt)
}

type fakeDecider struct {
	fn func(state any, questions map[string]llm.Question) (map[string]float64, safety.Usage, error)
}

func (f *fakeDecider) Decide(_ context.Context, state any, questions map[string]llm.Question) (map[string]float64, safety.Usage, error) {
	return f.fn(state, questions)
}

func TestConfigRejectsFlatTimelinesAndNormalizesLayered(t *testing.T) {
	bad := consolidate.Config{Mode: "timelines"}
	if err := bad.Normalize(); err == nil {
		t.Fatal("expected retired timelines mode to be rejected")
	}
	cfg := consolidate.Config{Mode: "layered"}
	if err := cfg.Normalize(); err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if cfg.BatchCharacters != 10000 || cfg.MaxBatches != 16 || cfg.LinkCandidates != 8 || cfg.Parallel != 4 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestEngineLayeredConsolidationAndConflict(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := store.Open(filepath.Join(dir, "records.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ov, err := store.OpenOverlay(filepath.Join(dir, "memory-index.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ov.Close()

	if _, err := s.RegisterSource(ctx, ov, store.RegisterSourceRequest{
		SourceSpec: store.SourceSpec{ID: "ops", Name: "Ops", Format: "text", Writes: "replace", Consolidation: "background"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutSourceDocument(ctx, store.PutSourceDocumentRequest{
		SourceID: "ops", ID: "d1", Title: "Doc 1", Content: "DB port is 5432 in production cluster alpha-01 according to the February architecture consensus document and runbook.",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutSourceDocument(ctx, store.PutSourceDocumentRequest{
		SourceID: "ops", ID: "d2", Title: "Doc 2", Content: "DB port changed to 6432 in production cluster alpha-01 after PgBouncer connection pooling cutover in March.",
	}); err != nil {
		t.Fatal(err)
	}

	cfg := &consolidate.Config{Mode: "layered", BatchCharacters: 100, MaxBatches: 4, Parallel: 2}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}

	eng := &consolidate.Engine{
		Store:               s,
		Overlay:             ov,
		Config:              cfg,
		PolicyConsolidation: true,
		Models: llm.Models{
			Consolidator: &fakeCompleter{fn: func(_, prompt string) (string, safety.Usage, error) {
				if safety.JSLen(prompt) > 0 && contains(prompt, "5432") {
					return `{"events":[{"thread":"new: DB Port","date":"2026/02/01","text":"DB port set to 5432.","entities":["DB"],"records":["r0"]}],"facts":[{"key":"db · port","value":"5432","date":"2026/02/01","entities":["DB"],"records":["r0"],"conflict":false}],"directives":[]}`, safety.Usage{InputTokens: 10, OutputTokens: 5}, nil
				}
				return `{"events":[{"thread":"new: DB Port","date":"2026/02/02","text":"DB port changed to 6432.","entities":["DB"],"records":["r0"]}],"facts":[{"key":"db · port","value":"6432","date":"2026/02/02","entities":["DB"],"records":["r0"],"conflict":false}],"directives":[]}`, safety.Usage{InputTokens: 10, OutputTokens: 5}, nil
			}},
			Judge: &fakeDecider{fn: func(_ any, questions map[string]llm.Question) (map[string]float64, safety.Usage, error) {
				ans := map[string]float64{}
				for k := range questions {
					ans[k] = 0.9
				}
				return ans, safety.Usage{InputTokens: 4, OutputTokens: 1}, nil
			}},
		},
	}

	res, err := eng.Consolidate(ctx, consolidate.ConsolidateRequest{})
	if err != nil {
		t.Fatalf("Consolidate: %v", err)
	}
	if res.Folded != 2 || res.Conflicts != 1 || res.ThreadsLinked != 1 {
		t.Fatalf("unexpected ConsolidateResult: %+v", res)
	}
	c, ok, err := eng.Consolidated(ctx, store.Scope{}, 10)
	if err != nil || !ok || len(c.Threads) != 1 || len(c.Facts) != 1 || len(c.Facts[0].Values) != 2 || !c.Facts[0].Values[1].Conflict {
		t.Fatalf("unexpected Consolidated state: ok=%v err=%v c=%+v", ok, err, c)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexString(s, sub) >= 0)
}

func indexString(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
