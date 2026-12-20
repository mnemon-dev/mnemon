package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func unknownBudgetConfig(t *testing.T, strict bool, kind, endpoint, file string, cap float64) Config {
	t.Helper()
	t.Setenv("UNIT_UNKNOWN_BUDGET_KEY", "unit-test-only")
	role, model := "planner", "deepseek-flash"
	if kind == "jev" {
		role, model = "judge", "jev-1.13.0"
	}
	raw, err := json.Marshal(map[string]any{"version": 1, "reserveUnknownUsage": strict, "budgetFile": file, "budgets": map[string]float64{kind: cap}, role: ModelConfig{Kind: kind, Model: model, KeyEnv: "UNIT_UNKNOWN_BUDGET_KEY", TestEndpoint: endpoint, MaxAttempts: 1}})
	if err != nil {
		t.Fatal(err)
	}
	var config Config
	if err = json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func TestReserveUnknownUsagePreventsCapReuse(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "strict"}[strict], func(t *testing.T) {
			var calls atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.Write([]byte(`{"choices":[{"message":{"content":"unmetered"}}]}`))
					return
				}
				w.Write([]byte(deepseekReply))
			}))
			defer srv.Close()
			config := unknownBudgetConfig(t, strict, "deepseek", srv.URL+"/chat/completions", filepath.Join(t.TempDir(), "budget.db"), .35)
			models, budget, _, err := OpenModels(config)
			if err != nil {
				t.Fatal(err)
			}
			defer budget.Close()
			defer models.Close()
			if _, _, err = models.Planner.Complete(context.Background(), "s", "p"); err == nil {
				t.Fatal("missing usage accepted")
			}
			_, _, err = models.Planner.Complete(context.Background(), "s", "p")
			if !strict {
				if err != nil || calls.Load() != 2 {
					t.Fatal("legacy behavior changed", err, calls.Load())
				}
				return
			}
			if !errors.Is(err, ErrBudgetCap) || calls.Load() != 1 {
				t.Fatal("unknown liability reused before next HTTP", err, calls.Load())
			}
			var actual, reserved, estimate float64
			var input, estimatedInput, output int
			if err := budget.db.QueryRow("SELECT actual,reserved,estimate,input_tokens,estimate_tokens,output_tokens FROM attempts").Scan(&actual, &reserved, &estimate, &input, &estimatedInput, &output); err != nil || actual != .25 || actual != reserved || actual != estimate || input != estimatedInput || output != 0 {
				t.Fatal("unknown usage must remain recognizable", err, actual, reserved, estimate, input, estimatedInput, output)
			}
			models.Close()
			budget.Close()
			reopened, b2, _, err := OpenModels(config)
			if err != nil {
				t.Fatal(err)
			}
			defer b2.Close()
			defer reopened.Close()
			if _, _, err = reopened.Planner.Complete(context.Background(), "s", "p"); !errors.Is(err, ErrBudgetCap) || calls.Load() != 1 {
				t.Fatal("restart released unknown liability", err, calls.Load())
			}
		})
	}
}

func TestReserveUnknownUsageJEVAndCrashSettlement(t *testing.T) {
	config := unknownBudgetConfig(t, true, "jev", "http://127.0.0.1:1/decide", filepath.Join(t.TempDir(), "budget.db"), .015)
	models, budget, _, err := OpenModels(config)
	if err != nil {
		t.Fatal(err)
	}
	p := models.Judge.(*Provider)
	estimate := p.inputEstimate(1000, .01)
	if _, err = budget.reserveWithin(context.Background(), "jev", "simulated-crashed-request", .01, 1, estimate); err != nil {
		t.Fatal(err)
	}
	models.Close()
	budget.Close()
	_, reopened, _, err := OpenModels(Config{BudgetFile: config.BudgetFile, Budgets: config.Budgets})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err = reopened.SettleHolds(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err = reopened.reserveAmount(context.Background(), "jev", "next", .01); !errors.Is(err, ErrBudgetCap) {
		t.Fatal("crash settlement discarded persisted strict estimate", err)
	}
}

func TestReserveUnknownUsageRequiresBudget(t *testing.T) {
	config := unknownBudgetConfig(t, true, "deepseek", "http://127.0.0.1:1/chat/completions", "", .35)
	config.Budgets = nil
	config.Planner = nil
	if m, b, _, err := OpenModels(config); err == nil {
		m.Close()
		if b != nil {
			b.Close()
		}
		t.Fatal("strict accounting without a budget file accepted")
	}
}
