package retrieve

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

type stubPlanner struct {
	fn func(system, prompt string) string
}

func (s *stubPlanner) Complete(_ context.Context, system, prompt string) (string, safety.Usage, error) {
	return s.fn(system, prompt), safety.Usage{InputTokens: 10, OutputTokens: 5}, nil
}

type stubJudge struct {
	fn func(state any, questions map[string]llm.Question) map[string]float64
}

func (s *stubJudge) Decide(_ context.Context, state any, questions map[string]llm.Question) (map[string]float64, safety.Usage, error) {
	return s.fn(state, questions), safety.Usage{InputTokens: 8, OutputTokens: 2}, nil
}

func TestRetrieveRejectsRetiredModesAndRunsSmallAndGroundedPaths(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "records.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	models := llm.Models{
		Planner: &stubPlanner{fn: func(system, prompt string) string {
			if strings.Contains(system, "Return JSON {\"needs\"") {
				return `{"needs":[{"text":"release schedule","all":false,"queries":["release monday"],"anchors":["a0"]}]}`
			}
			return `{"events":[{"thread":"new: Release","date":"2026/03/01","text":"Release moved to Monday.","entities":["Release"],"records":["r0"]}],"facts":[],"directives":[]}`
		}},
		Judge: &stubJudge{fn: func(_ any, questions map[string]llm.Question) map[string]float64 {
			out := make(map[string]float64, len(questions))
			for k := range questions {
				if strings.HasPrefix(k, "s") {
					out[k] = 0.05
				} else {
					out[k] = 0.9
				}
			}
			return out
		}},
	}

	// Reject retired "memory-agent/v1" (Strategy: "") and retired SearchModes.
	if _, err := OpenWithModels(st, dir, Config{Version: 1, Strategy: ""}, false, models); err == nil {
		t.Fatal("expected empty strategy (retired memory-agent/v1) to be rejected")
	}
	if _, err := OpenWithModels(st, dir, Config{
		Version:  1,
		Strategy: StrategySimple,
		View:     &ViewConfig{SearchMode: "structured", Compact: true, MaxCandidates: 24},
	}, false, models); err == nil {
		t.Fatal("expected retired searchMode \"structured\" to be rejected")
	}

	agent, err := OpenWithModels(st, dir, Config{
		Version:       1,
		Strategy:      StrategySimple,
		Consolidation: &consolidate.Config{Mode: consolidate.ModeLayered, BatchCharacters: 100, MaxBatches: 4},
		View: &ViewConfig{
			SearchMode:      SearchModeGrounded,
			MaxItems:        8,
			MaxCharacters:   4000,
			MaxCandidates:   24,
			Compact:         true,
			RouteBeforePack: true,
		},
	}, false, models)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()

	// Small source fast-path -> StopReason == "source-complete" with 0 PlannerCalls.
	if _, err := agent.RegisterSource(context.Background(), store.RegisterSourceRequest{
		SourceSpec: store.SourceSpec{ID: "notes", Writes: "replace", Consolidation: "background"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.PutSourceDocument(context.Background(), store.PutSourceDocumentRequest{
		SourceID: "notes",
		ID:       "doc-1",
		Content:  "Release moved to Monday after QA signoff.",
	}); err != nil {
		t.Fatal(err)
	}
	smallView, err := agent.Read(context.Background(), ReadRequest{
		Question: "When is release?",
		Scope:    store.Scope{SourceIDs: []string{"notes"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if smallView.StopReason != "source-complete" || smallView.Stats.PlannerCalls != 0 || len(smallView.Records) != 1 {
		t.Fatalf("unexpected small-source view: %+v", smallView)
	}

	// Unscoped read uses grounded JointPlan -> SourceFlow -> JEV -> RouteBeforePack.
	if _, err := store.Write(context.Background(), st, store.WriteRequest{
		ID:   "conv-1",
		Text: strings.Repeat("Discussion context. ", 6) + "Release moved to Monday.",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Consolidate(context.Background(), consolidate.ConsolidateRequest{}); err != nil {
		t.Fatal(err)
	}
	groundedView, err := agent.Read(context.Background(), ReadRequest{Question: "When is release?"})
	if err != nil {
		t.Fatal(err)
	}
	if groundedView.Stats.PlannerCalls != 1 || len(groundedView.Records) == 0 || len(groundedView.Index) == 0 {
		t.Fatalf("unexpected grounded view: %+v", groundedView)
	}
}
