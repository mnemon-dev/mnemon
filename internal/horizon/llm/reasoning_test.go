package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// deepseekBodies is a DeepSeek provider of config, billed to a budget of its
// own, whose calls are answered with a short JSON reply; last is the body of
// the last request it sent.
func deepseekBodies(t *testing.T, config ModelConfig) (p *Provider, budget *Budget, last func() map[string]any) {
	t.Helper()
	budget, err := OpenBudget(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { budget.Close() })
	t.Setenv("UNIT_DEEPSEEK_CREDENTIAL", "test-only-placeholder")
	config.Kind, config.Model, config.KeyEnv = "deepseek", "deepseek-flash", "UNIT_DEEPSEEK_CREDENTIAL"
	p, err = NewProvider(config, budget)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var body map[string]any
	p.client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		body = nil
		json.NewDecoder(req.Body).Decode(&body)
		return mockResponse(`{"choices":[{"message":{"content":"{}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10}}`), nil
	})
	return p, budget, func() map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return body
	}
}

// thinkingType is a chat completion request's thinking type.
func thinkingType(body map[string]any) any {
	thinking, _ := body["thinking"].(map[string]any)
	return thinking["type"]
}

// completionCalls are a provider's three completion calls with the output
// limit each asks for by default (Complete 1024, CompleteJSON 2048) or by
// itself (CompleteWith 300), and whether it asks for JSON.
func completionCalls(model interface {
	Completer
	CompleterWithMax
	JSONCompleter
}) []struct {
	name  string
	run   func() error
	limit int
	json  bool
} {
	ctx := context.Background()
	return []struct {
		name  string
		run   func() error
		limit int
		json  bool
	}{
		{"Complete", func() error { _, _, err := model.Complete(ctx, "s", "p"); return err }, 1024, false},
		{"CompleteJSON", func() error { _, _, err := model.CompleteJSON(ctx, "s", "p"); return err }, 2048, true},
		{"CompleteWith", func() error { _, _, err := model.CompleteWith(ctx, "s", "p", 300); return err }, 300, false},
	}
}

// A DeepSeek model that thinks asks for its effort, high unless it sets one,
// with no temperature, and its max_tokens is the call's own limit plus room
// for the reasoning: DeepSeek's thinking default of 65536 tokens at low and
// high, 131072 at max. JSON mode is unchanged.
func TestDeepSeekReasoningRequest(t *testing.T) {
	for _, tc := range []struct {
		effort, sent string
		room         int
	}{{"", "high", 65536}, {"low", "low", 65536}, {"high", "high", 65536}, {"max", "max", 131072}} {
		p, _, last := deepseekBodies(t, ModelConfig{Thinking: true, ReasoningEffort: tc.effort})
		for _, call := range completionCalls(p) {
			if err := call.run(); err != nil {
				t.Fatal(tc.effort, call.name, err)
			}
			body := last()
			if thinkingType(body) != "enabled" || body["reasoning_effort"] != tc.sent || body["max_tokens"] != float64(call.limit+tc.room) {
				t.Fatalf("effort %q, %s: %v", tc.effort, call.name, body)
			}
			if _, ok := body["temperature"]; ok || (body["response_format"] != nil) != call.json {
				t.Fatalf("effort %q, %s: temperature or JSON mode: %v", tc.effort, call.name, body)
			}
		}
	}
}

// reasoningTokens replaces the room at any effort, up to the API's bound of
// 393216 tokens for the limit and the room together.
func TestDeepSeekReasoningTokensOverride(t *testing.T) {
	p, _, last := deepseekBodies(t, ModelConfig{Thinking: true, ReasoningEffort: "max", ReasoningTokens: 20000})
	if _, _, err := p.Complete(context.Background(), "s", "p"); err != nil || last()["max_tokens"] != float64(1024+20000) {
		t.Fatal("reasoningTokens is not the room", last(), err)
	}
	p, _, last = deepseekBodies(t, ModelConfig{Thinking: true, MaxTokens: maxDeepSeekTokens, ReasoningTokens: maxDeepSeekReasoningTokens})
	if _, _, err := p.Complete(context.Background(), "s", "p"); err != nil || last()["max_tokens"] != float64(393216) {
		t.Fatal("the largest limit and room are not the API's bound", last(), err)
	}
}

// The DeepSeek cap of 16384 output tokens bounds the call's own limit, not
// the room: a thinking call may ask 16384 with its room on top, and a call
// that asks more is refused before the network.
func TestDeepSeekVisibleCapExcludesTheRoom(t *testing.T) {
	p, _, last := deepseekBodies(t, ModelConfig{Thinking: true, ReasoningEffort: "max", MaxTokens: maxDeepSeekTokens})
	if _, _, err := p.Complete(context.Background(), "s", "p"); err != nil || last()["max_tokens"] != float64(maxDeepSeekTokens+131072) {
		t.Fatal(last(), err)
	}
	before := last()
	if _, _, err := p.CompleteWith(context.Background(), "s", "p", maxDeepSeekTokens+1); err == nil {
		t.Fatal("a call over the visible cap was taken")
	}
	if last()["max_tokens"] != before["max_tokens"] {
		t.Fatal("a call over the visible cap reached the network")
	}
}

// A thinking reply whose reasoning used up max_tokens carries
// reasoning_content and no content, finish_reason length: it is invalid,
// retried once, each attempt settled at its metering, and the call fails,
// with its own limit as without one.
func TestDeepSeekReasoningWithoutContentFails(t *testing.T) {
	budget, err := OpenBudget(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer budget.Close()
	t.Setenv("UNIT_DEEPSEEK_CREDENTIAL", "test-only-placeholder")
	p, err := NewProvider(ModelConfig{Kind: "deepseek", Model: "deepseek-flash", KeyEnv: "UNIT_DEEPSEEK_CREDENTIAL", Thinking: true, ReasoningEffort: "max"}, budget)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	sent := []float64{}
	p.client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		var body map[string]any
		json.NewDecoder(req.Body).Decode(&body)
		limit, _ := body["max_tokens"].(float64)
		mu.Lock()
		sent = append(sent, limit)
		mu.Unlock()
		return mockResponse(fmt.Sprintf(`{"choices":[{"message":{"content":"","reasoning_content":"First, the cues"},"finish_reason":"length"}],`+
			`"usage":{"prompt_tokens":100,"completion_tokens":%d}}`, int(limit))), nil
	})
	seen := &attemptLog{}
	Models{Planner: p}.Observe(seen)
	ctx := context.Background()
	for _, call := range []struct {
		name  string
		run   func() (string, Usage, error)
		limit int
	}{
		{"Complete", func() (string, Usage, error) { return p.Complete(ctx, "s", "p") }, 1024},
		{"CompleteWith", func() (string, Usage, error) { return p.CompleteWith(ctx, "s", "p", 400) }, 400},
	} {
		mu.Lock()
		sent = sent[:0]
		mu.Unlock()
		text, _, err := call.run()
		mu.Lock()
		attempts := slices.Clone(sent)
		mu.Unlock()
		if !errors.Is(err, errInvalidCompletion) || text != "" || !slices.Equal(attempts, []float64{float64(call.limit + 131072), float64(call.limit + 131072)}) {
			t.Fatalf("%s: %q, %v, after attempts of max_tokens %v", call.name, text, err, attempts)
		}
	}
	if got := seen.outcomes(); got != "invalid invalid invalid invalid" {
		t.Fatal("the attempts", got)
	}
	var held, spent float64
	if err := budget.db.QueryRow("SELECT held,spent FROM accounts WHERE kind='deepseek'").Scan(&held, &spent); err != nil {
		t.Fatal(err)
	}
	if want := 2*(100*2+float64(1024+131072)*8)/1e6 + 2*(100*2+float64(400+131072)*8)/1e6; !near(held, 0) || !near(spent, want) {
		t.Fatal("the replies were not settled at their metering", held, spent, want)
	}
}

// The reservation follows the max_tokens sent, the room included; a model
// that does not think keeps the flat reservation of a small request.
func TestDeepSeekReservationCoversReasoning(t *testing.T) {
	reserved := func(budget *Budget) float64 {
		t.Helper()
		var amount float64
		if err := budget.db.QueryRow("SELECT max(reserved) FROM attempts WHERE kind='deepseek'").Scan(&amount); err != nil {
			t.Fatal(err)
		}
		return amount
	}
	p, budget, _ := deepseekBodies(t, ModelConfig{Thinking: true, ReasoningEffort: "max"})
	if want := (1000.0*2/1e6 + float64(1024+131072)*8/1e6) * 1.2; !near(p.reservation(1000, p.outputLimit(p.effort(nil), 1024)), want) {
		t.Fatal("the reservation does not cover the room", p.reservation(1000, p.outputLimit(p.effort(nil), 1024)), want)
	}
	if _, _, err := p.Complete(context.Background(), "s", "p"); err != nil {
		t.Fatal(err)
	}
	if got := reserved(budget); got < float64(1024+131072)*8/1e6*1.2 {
		t.Fatal("the call reserved less than its room costs", got)
	}
	plain, budget, _ := deepseekBodies(t, ModelConfig{})
	if _, _, err := plain.Complete(context.Background(), "s", "p"); err != nil {
		t.Fatal(err)
	}
	if got := reserved(budget); !near(got, reservations["deepseek"]) {
		t.Fatal("a call without thinking changed its reservation", got)
	}
}

// reasoningEffort and reasoningTokens are DeepSeek's only while it thinks;
// its efforts are low, high and max, and the room is bounded by the API.
func TestDeepSeekReasoningConfigGuards(t *testing.T) {
	budget, err := OpenBudget(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer budget.Close()
	t.Setenv("UNIT_DEEPSEEK_CREDENTIAL", "test-only-placeholder")
	good := ModelConfig{Kind: "deepseek", Model: "deepseek-flash", KeyEnv: "UNIT_DEEPSEEK_CREDENTIAL", Thinking: true, ReasoningEffort: "max", ReasoningTokens: 1000}
	for _, change := range []func(*ModelConfig){
		func(*ModelConfig) {},
		func(c *ModelConfig) { c.ReasoningEffort, c.ReasoningTokens = "", 0 },
		func(c *ModelConfig) { c.ReasoningEffort = "low" },
		func(c *ModelConfig) { c.ReasoningTokens = maxDeepSeekReasoningTokens },
		func(c *ModelConfig) { c.Thinking, c.ReasoningEffort, c.ReasoningTokens = false, "", 0 },
	} {
		config := good
		change(&config)
		if _, err := NewProvider(config, budget); err != nil {
			t.Fatal("valid configuration rejected", config, err)
		}
	}
	for name, change := range map[string]func(*ModelConfig){
		"an effort without thinking":        func(c *ModelConfig) { c.Thinking, c.ReasoningTokens = false, 0 },
		"reasoning tokens without thinking": func(c *ModelConfig) { c.Thinking, c.ReasoningEffort = false, "" },
		"a Responses effort":                func(c *ModelConfig) { c.ReasoningEffort = "medium" },
		"effort none":                       func(c *ModelConfig) { c.ReasoningEffort = "none" },
		"negative reasoning tokens":         func(c *ModelConfig) { c.ReasoningTokens = -1 },
		"reasoning tokens over the API":     func(c *ModelConfig) { c.ReasoningTokens = maxDeepSeekReasoningTokens + 1 },
		"the Responses api":                 func(c *ModelConfig) { c.API = "responses" },
		"an effort for a local model": func(c *ModelConfig) {
			*c = ModelConfig{Kind: "local", Model: "local-test", BaseURL: "http://127.0.0.1:1/v1", ReasoningEffort: "high"}
		},
		"reasoning tokens for a local model": func(c *ModelConfig) {
			*c = ModelConfig{Kind: "local", Model: "local-test", BaseURL: "http://127.0.0.1:1/v1", ReasoningTokens: 1000}
		},
	} {
		config := good
		change(&config)
		if _, err := NewProvider(config, budget); err == nil {
			t.Error("invalid configuration accepted:", name)
		}
	}
}
