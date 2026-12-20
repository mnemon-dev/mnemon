package llm

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// responsesServer answers every request with reply and keeps the last
// request's path, credential and body.
type responsesServer struct {
	*httptest.Server
	path, authorization string
	body                map[string]any
}

func newResponsesServer(t *testing.T, reply string) *responsesServer {
	s := &responsesServer{}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.path, s.authorization = r.URL.Path, r.Header.Get("Authorization")
		s.body = nil
		json.NewDecoder(r.Body).Decode(&s.body)
		io.WriteString(w, reply)
	}))
	t.Cleanup(s.Close)
	return s
}

func responsesProvider(t *testing.T, server *responsesServer, config ModelConfig) *Provider {
	budget, err := OpenBudget(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { budget.Close() })
	t.Setenv("UNIT_OPENAI_CREDENTIAL", "test-only-placeholder")
	config.Kind, config.BaseURL, config.KeyEnv = "openai", server.URL+"/v1", "UNIT_OPENAI_CREDENTIAL"
	p, err := NewProvider(config, budget)
	if err != nil {
		t.Fatal(err)
	}
	p.client.Transport = server.Client().Transport
	return p
}

const responsesReply = `{"status":"completed","output":[{"type":"reasoning","summary":[]},` +
	`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"ok\":"},{"type":"output_text","text":"true}"}]}],` +
	`"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":200},"output_tokens":3000,"output_tokens_details":{"reasoning_tokens":2500}}}`

func TestOpenAIResponsesAPIRequestAndReply(t *testing.T) {
	server := newResponsesServer(t, responsesReply)
	p := responsesProvider(t, server, ModelConfig{Model: "gpt-6-astra", API: "responses", ReasoningEffort: "high", PriceIn: 2, PriceOut: 8})
	text, usage, err := p.CompleteJSON(context.Background(), "system", "prompt")
	if err != nil || text != `{"ok":true}` {
		t.Fatal(text, err)
	}
	if usage.InputTokens != 1000 || usage.OutputTokens != 3000 || usage.CacheHitTokens != 200 || math.Abs(usage.USD-0.026) > 1e-12 || usage.CNY != 0 {
		t.Fatal("Responses usage not metered at the model's prices", usage)
	}
	if server.path != "/v1/responses" || server.authorization != "Bearer test-only-placeholder" {
		t.Fatal("Responses routing or authentication failed", server.path, server.authorization)
	}
	body := server.body
	reasoning, _ := body["reasoning"].(map[string]any)
	format, _ := body["text"].(map[string]any)["format"].(map[string]any)
	if body["model"] != "gpt-6-astra" || body["instructions"] != "system" || body["input"] != "prompt" || body["store"] != false ||
		body["max_output_tokens"] != float64(2048+defaultReasoningTokens) || reasoning["effort"] != "high" || format["type"] != "json_object" {
		t.Fatal("Responses request is not the expected one", body)
	}
	for _, field := range []string{"messages", "max_tokens", "temperature", "response_format"} {
		if _, ok := body[field]; ok {
			t.Fatal("Responses request carries a Chat Completions field", field, body)
		}
	}
}

func TestOpenAIResponsesWithoutReasoning(t *testing.T) {
	server := newResponsesServer(t, responsesReply)
	p := responsesProvider(t, server, ModelConfig{Model: "gpt-4.1-mini", API: "responses"})
	if _, _, err := p.Complete(context.Background(), "system", "prompt"); err != nil {
		t.Fatal(err)
	}
	body := server.body
	if body["max_output_tokens"] != float64(1024) || body["temperature"] != float64(0) || body["reasoning"] != nil || body["text"] != nil {
		t.Fatal("a Responses request without reasoning is not a plain one", body)
	}
}

func TestOpenAIResponsesReasoningTokensOverride(t *testing.T) {
	server := newResponsesServer(t, responsesReply)
	p := responsesProvider(t, server, ModelConfig{Model: "gpt-6-astra", API: "responses", ReasoningEffort: "medium", ReasoningTokens: 5000, MaxTokens: 3000, PriceIn: 2, PriceOut: 8})
	if _, _, err := p.Complete(context.Background(), "system", "prompt"); err != nil {
		t.Fatal(err)
	}
	if server.body["max_output_tokens"] != float64(8000) {
		t.Fatal("reasoningTokens is not added to the output limit", server.body)
	}
}

func TestOpenAIResponsesIncompleteReplyIsCut(t *testing.T) {
	server := newResponsesServer(t, `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},`+
		`"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial"}]}],"usage":{"input_tokens":10,"output_tokens":20}}`)
	p := responsesProvider(t, server, ModelConfig{Model: "gpt-6-astra", API: "responses", ReasoningEffort: "high", PriceIn: 2, PriceOut: 8})
	if _, _, err := p.Complete(context.Background(), "system", "prompt"); err == nil || !strings.Contains(err.Error(), "output token budget") {
		t.Fatal("a reply cut at its output limit was accepted", err)
	}
	text, _, err := p.CompleteWith(context.Background(), "system", "prompt", 100)
	if err != nil || text != "partial" {
		t.Fatal("a call with its own limit must take the cut reply", text, err)
	}
	if server.body["max_output_tokens"] != float64(100+defaultReasoningTokens) {
		t.Fatal("a call's own limit keeps the reasoning headroom", server.body)
	}
}

func TestOpenAIResponsesReplyWithoutTextIsInvalid(t *testing.T) {
	reply := responsesReply
	reply = strings.Replace(reply, `{"type":"output_text","text":"{\"ok\":"},{"type":"output_text","text":"true}"}`, `{"type":"refusal","refusal":"no"}`, 1)
	server := newResponsesServer(t, reply)
	p := responsesProvider(t, server, ModelConfig{Model: "gpt-6-astra", API: "responses", ReasoningEffort: "high", PriceIn: 2, PriceOut: 8, MaxAttempts: 1})
	_, usage, err := p.Complete(context.Background(), "system", "prompt")
	if err == nil || usage.InputTokens < 1000 {
		t.Fatal("a reply without output text must fail but keep its metering", usage, err)
	}
}

func TestOpenAIResponsesConfigGuards(t *testing.T) {
	budget, err := OpenBudget(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer budget.Close()
	t.Setenv("UNIT_OPENAI_CREDENTIAL", "test-only-placeholder")
	t.Setenv("UNIT_DEEPSEEK_CREDENTIAL", "test-only-placeholder")
	good := ModelConfig{Kind: "openai", Model: "gpt-6-astra", BaseURL: "https://api.example.com/v1", KeyEnv: "UNIT_OPENAI_CREDENTIAL", PriceIn: 2, PriceOut: 8, API: "responses", ReasoningEffort: "high"}
	for _, config := range []ModelConfig{good, {Kind: "openai", Model: "gpt-4o-mini", BaseURL: "https://api.example.com/v1", KeyEnv: "UNIT_OPENAI_CREDENTIAL", API: "chat"}} {
		if _, err := NewProvider(config, budget); err != nil {
			t.Fatal("valid configuration rejected", config, err)
		}
	}
	bad := map[string]func(*ModelConfig){
		"unknown api":                  func(c *ModelConfig) { c.API = "completions" },
		"unknown effort":               func(c *ModelConfig) { c.ReasoningEffort = "ultra" },
		"effort over chat completions": func(c *ModelConfig) { c.API = "" },
		"negative reasoning tokens":    func(c *ModelConfig) { c.ReasoningTokens = -1 },
		"reasoning tokens over limit":  func(c *ModelConfig) { c.ReasoningTokens = maxReasoningTokens + 1 },
		"reasoning tokens with no effort": func(c *ModelConfig) {
			c.ReasoningEffort, c.ReasoningTokens = "", 1000
		},
		"api on deepseek": func(c *ModelConfig) {
			*c = ModelConfig{Kind: "deepseek", Model: "deepseek-flash", KeyEnv: "UNIT_DEEPSEEK_CREDENTIAL", API: "responses"}
		},
	}
	for name, change := range bad {
		config := good
		change(&config)
		if _, err := NewProvider(config, budget); err == nil {
			t.Fatal("invalid configuration accepted:", name)
		}
	}
}

func TestOpenAIResponsesKeyCheck(t *testing.T) {
	server := newResponsesServer(t, `{"data":[]}`)
	p := responsesProvider(t, server, ModelConfig{Model: "gpt-6-astra", API: "responses", ReasoningEffort: "high", PriceIn: 2, PriceOut: 8})
	if got := p.modelsURL(p.endpoint); got != server.URL+"/v1/models" {
		t.Fatal("the key check of a Responses model lists the wrong route", got)
	}
	var body map[string]any
	json.Unmarshal(p.checkBody(), &body)
	if body["input"] != "ping" || body["model"] != "gpt-6-astra" || body["messages"] != nil || body["store"] != false {
		t.Fatal("the fallback check of a Responses model is not a Responses request", body)
	}
}

func TestResponsesReservationCoversReasoning(t *testing.T) {
	server := newResponsesServer(t, responsesReply)
	p := responsesProvider(t, server, ModelConfig{Model: "gpt-6-astra", API: "responses", ReasoningEffort: "high", PriceIn: 2, PriceOut: 8})
	want := (1000.0/4*2/1e6 + float64(1024+defaultReasoningTokens)*8/1e6) * 1.2
	if got := p.reservation(1000, p.outputLimit(p.effort(nil), 1024)); math.Abs(got-want) > 1e-9 {
		t.Fatal("the reservation does not cover the reasoning headroom", got, want)
	}
}

func TestFlushAttemptTimeoutIsConfigurable(t *testing.T) {
	flush := func(config ModelConfig, hard time.Duration) time.Duration {
		return classPolicies(config, hard)[Flush].attemptTimeout
	}
	if got := flush(ModelConfig{}, defaultModelTimeout); got != defaultModelTimeout {
		t.Fatal("the flush attempt timeout must stay at most the hard timeout", got)
	}
	if got := flush(ModelConfig{TimeoutSeconds: 900}, 900*time.Second); got != flushAttemptTimeout {
		t.Fatal("the default flush attempt timeout changed", got)
	}
	if got := flush(ModelConfig{TimeoutSeconds: 900, FlushAttemptTimeoutSeconds: 600}, 900*time.Second); got != 600*time.Second {
		t.Fatal("flushAttemptTimeoutSeconds is not the flush attempt timeout", got)
	}
	if err := checkResilience(ModelConfig{TimeoutSeconds: 300, FlushAttemptTimeoutSeconds: 301}, 300*time.Second); err == nil {
		t.Fatal("a flush attempt timeout over the hard timeout was accepted")
	}
	if err := checkResilience(ModelConfig{FlushAttemptTimeoutSeconds: -1}, defaultModelTimeout); err == nil {
		t.Fatal("a negative flush attempt timeout was accepted")
	}
}

func TestAccountsMayBringOpenAIKeys(t *testing.T) {
	if !slices.Contains(KeyKinds(), "openai") {
		t.Fatal("openai is not a key kind", KeyKinds())
	}
	keys := NewProviderKeys(Config{
		Planner:      &ModelConfig{Kind: "openai", Model: "gpt-6-astra", KeyEnv: "UNIT_OPENAI_CREDENTIAL"},
		Judge:        &ModelConfig{Kind: "jev", Model: "jev-1.13.0", KeyEnv: "UNIT_JEV_CREDENTIAL"},
		Consolidator: &ModelConfig{Kind: "openai", Model: "gpt-6-astra", KeyEnv: "UNIT_OPENAI_CREDENTIAL"},
	})
	if got := keys.Kinds(); !slices.Equal(got, []string{"jev", "openai"}) {
		t.Fatal("the key kinds of an OpenAI configuration", got)
	}
	if err := keys.SetAccount(map[string]string{"openai": "sk-test-only-placeholder"}); err != nil {
		t.Fatal(err)
	}
	if keys.credential("openai", "UNIT_OPENAI_CREDENTIAL") != "sk-test-only-placeholder" {
		t.Fatal("the account's OpenAI key is not the one sent")
	}
}
