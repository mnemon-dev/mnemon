package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// choiceServer stands in, over plain HTTP on loopback, for every provider a
// role's candidates call: DeepSeek's chat completions (/chat/completions, a
// model's testEndpoint), OpenAI's Responses (/v1/responses) and chat
// completions (/v1/chat/completions), and the lists of models a key check
// reads (any GET). It keeps each request: its method, path, credential and
// body. fail, when set, answers the next request 503 and is cleared.
type choiceServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []choiceRequest
	fail     func()
}

type choiceRequest struct {
	method, path, authorization string
	body                        map[string]any
}

const (
	choiceChatReply      = `{"choices":[{"message":{"content":"{\"ok\":true}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10}}`
	choiceResponsesReply = `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"{\"ok\":true}"}]}],"usage":{"input_tokens":1000,"output_tokens":2000}}`
)

func newChoiceServer(t *testing.T) *choiceServer {
	t.Helper()
	s := &choiceServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		s.mu.Lock()
		s.requests = append(s.requests, choiceRequest{r.Method, r.URL.Path, r.Header.Get("Authorization"), body})
		fail := s.fail
		s.fail = nil
		s.mu.Unlock()
		switch {
		case fail != nil:
			fail()
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.Method == http.MethodGet:
			io.WriteString(w, `{"object":"list","data":[]}`)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			io.WriteString(w, choiceResponsesReply)
		default:
			io.WriteString(w, choiceChatReply)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// failNext answers the next request 503, after calling then.
func (s *choiceServer) failNext(then func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = then
}

// count is how many requests the server received.
func (s *choiceServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// last is the last request the server received.
func (s *choiceServer) last(t *testing.T) choiceRequest {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		t.Fatal("no request reached the server")
	}
	return s.requests[len(s.requests)-1]
}

// choicesConfig is a configuration over server whose planner and
// consolidator are DeepSeek, without thinking, each of which may switch to
// two OpenAI Responses models (gpt-6-astra at effort high, gpt-6-mini
// asking no effort) and the planner to a local model, with JEV judging and
// every host key set.
func choicesConfig(t *testing.T, server *choiceServer) Config {
	t.Helper()
	t.Setenv("UNIT_CHOICE_OPENAI", "sk-unit-openai-0001")
	t.Setenv("UNIT_CHOICE_DEEPSEEK", "unit-deepseek-0001")
	t.Setenv("UNIT_CHOICE_JEV", "unit-jev-0001")
	deepseek := func() *ModelConfig {
		return &ModelConfig{Kind: "deepseek", Model: "deepseek-flash", KeyEnv: "UNIT_CHOICE_DEEPSEEK", TestEndpoint: server.URL + "/chat/completions"}
	}
	astra := ModelConfig{Kind: "openai", Model: "gpt-6-astra", BaseURL: server.URL + "/v1", KeyEnv: "UNIT_CHOICE_OPENAI", API: "responses", ReasoningEffort: "high", PriceIn: 10, PriceOut: 50}
	mini := ModelConfig{Kind: "openai", Model: "gpt-6-mini", BaseURL: server.URL + "/v1", KeyEnv: "UNIT_CHOICE_OPENAI", API: "responses", PriceIn: 1, PriceOut: 4}
	local := ModelConfig{Kind: "local", Model: "local-test", BaseURL: server.URL + "/v1"}
	return Config{
		Planner: deepseek(), Consolidator: deepseek(),
		Judge:      &ModelConfig{Kind: "jev", Model: "jev-1.13.0", KeyEnv: "UNIT_CHOICE_JEV", TestEndpoint: server.URL + "/v1/systemone"},
		Choices:    map[string][]ModelConfig{RolePlanner: {astra, mini, local}, RoleConsolidator: {astra}},
		BudgetFile: filepath.Join(t.TempDir(), "budget.db"),
		Budgets:    map[string]float64{"openai": 1000, "jev": 60, "deepseek": 600},
	}
}

// openChoices opens config's models with keys, and closes them with the
// files they share when the test ends.
func openChoices(t *testing.T, config Config, keys *ProviderKeys) Models {
	t.Helper()
	models, budget, cache, err := OpenModelsWith(config, keys)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		models.Close()
		closeModelFiles(budget, cache)
	})
	return models
}

// What each kind may think at, and how its configuration reasons: DeepSeek
// at low, high or max, high unless set; a Responses model at its efforts
// but none, medium while it does not think; any other model not at all.
func TestModelConfigReasoning(t *testing.T) {
	responses := []string{"minimal", "low", "medium", "high", "xhigh"}
	for _, tc := range []struct {
		config  ModelConfig
		name    string
		efforts []string
		want    Reasoning
	}{
		{ModelConfig{Kind: "deepseek", Model: "deepseek-flash"}, "deepseek:deepseek-flash", []string{"low", "high", "max"}, Reasoning{Effort: "high"}},
		{ModelConfig{Kind: "deepseek", Model: "deepseek-flash", Thinking: true}, "deepseek:deepseek-flash", []string{"low", "high", "max"}, Reasoning{Thinking: true, Effort: "high"}},
		{ModelConfig{Kind: "deepseek", Model: "deepseek-flash", Thinking: true, ReasoningEffort: "max"}, "deepseek:deepseek-flash", []string{"low", "high", "max"}, Reasoning{Thinking: true, Effort: "max"}},
		{ModelConfig{Kind: "openai", Model: "gpt-6-astra", API: "responses", ReasoningEffort: "xhigh"}, "openai:gpt-6-astra", responses, Reasoning{Thinking: true, Effort: "xhigh"}},
		{ModelConfig{Kind: "openai", Model: "gpt-6-astra", API: "responses", ReasoningEffort: "none"}, "openai:gpt-6-astra", responses, Reasoning{Effort: "medium"}},
		{ModelConfig{Kind: "openai", Model: "gpt-6-astra", API: "responses"}, "openai:gpt-6-astra", responses, Reasoning{Effort: "medium"}},
		{ModelConfig{Kind: "openai", Model: "gpt-4.1-mini"}, "openai:gpt-4.1-mini", []string{}, Reasoning{}},
		{ModelConfig{Kind: "local", Model: "local-test"}, "local:local-test", []string{}, Reasoning{}},
		{ModelConfig{Kind: "jev", Model: "jev-1.13.0"}, "jev:jev-1.13.0", []string{}, Reasoning{}},
	} {
		if got := tc.config.Candidate(); got != tc.name {
			t.Error(tc.name, "is named", got)
		}
		if got := tc.config.Efforts(); got == nil || !slices.Equal(got, tc.efforts) {
			t.Errorf("%s %+v thinks at %v, want %v", tc.name, tc.config, got, tc.efforts)
		}
		if got := tc.config.Reasoning(); got != tc.want {
			t.Errorf("%s %+v reasons %+v, want %+v", tc.name, tc.config, got, tc.want)
		}
		if err := tc.config.CheckReasoning(tc.want); err != nil {
			t.Errorf("%s refuses its own reasoning: %v", tc.name, err)
		}
	}
	deepseek := ModelConfig{Kind: "deepseek", Model: "deepseek-flash"}
	for _, r := range []Reasoning{{Thinking: true, Effort: "medium"}, {Thinking: true}, {Effort: "none"}} {
		if deepseek.CheckReasoning(r) == nil {
			t.Errorf("DeepSeek takes %+v", r)
		}
	}
	astra := ModelConfig{Kind: "openai", Model: "gpt-6-astra", API: "responses"}
	for _, r := range []Reasoning{{Thinking: true, Effort: "none"}, {Thinking: true, Effort: "max"}, {}} {
		if astra.CheckReasoning(r) == nil {
			t.Errorf("a Responses model takes %+v", r)
		}
	}
	local := ModelConfig{Kind: "local", Model: "local-test"}
	for _, r := range []Reasoning{{Thinking: true}, {Effort: "high"}} {
		if local.CheckReasoning(r) == nil {
			t.Errorf("a local model takes %+v", r)
		}
	}
}

// A DeepSeek model's reasoning set at run time applies to the calls that
// start after it: thinking at its effort with the room for it, or not
// thinking; nil goes back to the configuration's. A reasoning it does not
// take is refused, and nothing changes. A call keeps the reasoning it began
// with through its retries.
func TestRunTimeReasoningDeepSeek(t *testing.T) {
	server := newChoiceServer(t)
	models := openChoices(t, choicesConfig(t, server), nil)
	planner := models.Planner.(*RoleModel).candidates[0]
	ctx := context.Background()
	call := func() map[string]any {
		t.Helper()
		if _, _, err := planner.Complete(ctx, "s", "p"); err != nil {
			t.Fatal(err)
		}
		return server.last(t).body
	}
	plain := func(body map[string]any) bool {
		return thinkingType(body) == "disabled" && body["temperature"] == float64(0) && body["max_tokens"] == float64(1024) && body["reasoning_effort"] == nil
	}
	if body := call(); !plain(body) {
		t.Fatal("the configuration's request", body)
	}
	if err := planner.setReasoning(&Reasoning{Thinking: true, Effort: "max"}); err != nil {
		t.Fatal(err)
	}
	if body := call(); thinkingType(body) != "enabled" || body["reasoning_effort"] != "max" || body["max_tokens"] != float64(1024+131072) || body["temperature"] != nil {
		t.Fatal("thinking at max", body)
	}
	for _, refused := range []Reasoning{{Thinking: true, Effort: "xhigh"}, {Thinking: true}} {
		if err := planner.setReasoning(&refused); err == nil {
			t.Fatal("DeepSeek took", refused)
		}
	}
	if body := call(); body["reasoning_effort"] != "max" {
		t.Fatal("a refused reasoning changed the calls", body)
	}
	// The first attempt fails, and the reasoning changes before its retry,
	// which keeps the call's.
	server.failNext(func() { planner.setReasoning(&Reasoning{Effort: "low"}) })
	if body := call(); body["reasoning_effort"] != "max" || body["max_tokens"] != float64(1024+131072) {
		t.Fatal("a retry took the reasoning set during its call", body)
	}
	if body := call(); !plain(body) {
		t.Fatal("not thinking", body)
	}
	if err := planner.setReasoning(nil); err != nil {
		t.Fatal(err)
	}
	if body := call(); !plain(body) {
		t.Fatal("the configuration's again", body)
	}
}

// A Responses model set to think asks for its effort with the room for it;
// set not to, it asks none, or, when its configuration asks no effort at
// all, temperature 0, as the configuration's calls do.
func TestRunTimeReasoningResponses(t *testing.T) {
	server := newChoiceServer(t)
	models := openChoices(t, choicesConfig(t, server), nil)
	candidates := models.Planner.(*RoleModel).candidates
	astra, mini := candidates[1], candidates[2]
	ctx := context.Background()
	call := func(p *Provider) map[string]any {
		t.Helper()
		if _, _, err := p.Complete(ctx, "s", "p"); err != nil {
			t.Fatal(err)
		}
		return server.last(t).body
	}
	effort := func(body map[string]any) any {
		reasoning, _ := body["reasoning"].(map[string]any)
		return reasoning["effort"]
	}
	if body := call(astra); effort(body) != "high" || body["max_output_tokens"] != float64(1024+defaultReasoningTokens) {
		t.Fatal("the configuration's request", body)
	}
	astra.setReasoning(&Reasoning{Effort: "high"})
	if body := call(astra); effort(body) != "none" || body["max_output_tokens"] != float64(1024) || body["temperature"] != nil {
		t.Fatal("not thinking asks none", body)
	}
	astra.setReasoning(&Reasoning{Thinking: true, Effort: "xhigh"})
	if body := call(astra); effort(body) != "xhigh" || body["max_output_tokens"] != float64(1024+defaultReasoningTokens) {
		t.Fatal("thinking at xhigh", body)
	}
	if body := call(mini); body["reasoning"] != nil || body["temperature"] != float64(0) || body["max_output_tokens"] != float64(1024) {
		t.Fatal("the configuration's request without an effort", body)
	}
	mini.setReasoning(&Reasoning{Thinking: true, Effort: "low"})
	if body := call(mini); effort(body) != "low" || body["max_output_tokens"] != float64(1024+defaultReasoningTokens) || body["temperature"] != nil {
		t.Fatal("thinking at low", body)
	}
	mini.setReasoning(&Reasoning{Effort: "low"})
	if body := call(mini); body["reasoning"] != nil || body["temperature"] != float64(0) {
		t.Fatal("not thinking, as its configuration does not", body)
	}
	for _, refused := range []Reasoning{{Thinking: true, Effort: "none"}, {Thinking: true, Effort: "max"}} {
		if err := astra.setReasoning(&refused); err == nil {
			t.Fatal("a Responses model took", refused)
		}
	}
}

// A configuration's choices: of the planner and the consolidator only, each
// with a model of its own and at least one choice, every choice of kind
// deepseek, openai or local and a model on its own by the rules of a role's
// model, and a role's candidates named apart; two may share a kind. Without
// choices every role is a provider, as before.
func TestChoicesConfigRules(t *testing.T) {
	server := newChoiceServer(t)
	good := choicesConfig(t, server)
	models := openChoices(t, good, NewProviderKeys(good))
	if names := func() []string {
		out := []string{}
		for _, p := range models.Planner.(*RoleModel).candidates {
			out = append(out, p.config.Candidate())
		}
		return out
	}(); !slices.Equal(names, []string{"deepseek:deepseek-flash", "openai:gpt-6-astra", "openai:gpt-6-mini", "local:local-test"}) {
		t.Fatal("the planner's candidates", names)
	}
	jev := *good.Judge
	for name, change := range map[string]func(*Config){
		"a role that does not switch":      func(c *Config) { c.Choices["judge"] = []ModelConfig{c.Choices[RolePlanner][2]} },
		"choices without the role's model": func(c *Config) { c.Consolidator = nil },
		"a role with no choice":            func(c *Config) { c.Choices[RolePlanner] = nil },
		"a JEV choice":                     func(c *Config) { c.Choices[RolePlanner] = []ModelConfig{jev} },
		"the role's own model again":       func(c *Config) { c.Choices[RoleConsolidator] = []ModelConfig{*c.Consolidator} },
		"one choice twice": func(c *Config) {
			c.Choices[RolePlanner] = append(c.Choices[RolePlanner], c.Choices[RolePlanner][0])
		},
		"a choice that is no model": func(c *Config) {
			c.Choices[RoleConsolidator] = []ModelConfig{{Kind: "deepseek", Model: "", KeyEnv: "UNIT_CHOICE_DEEPSEEK"}}
		},
		"a choice with an effort it does not take": func(c *Config) {
			c.Choices[RoleConsolidator] = []ModelConfig{{Kind: "local", Model: "local-test", BaseURL: server.URL + "/v1", ReasoningEffort: "high"}}
		},
		"a choice without a key variable": func(c *Config) {
			c.Choices[RoleConsolidator][0].KeyEnv = ""
		},
	} {
		config := choicesConfig(t, server)
		change(&config)
		models, budget, cache, err := OpenModelsWith(config, NewProviderKeys(config))
		if err == nil || !strings.Contains(err.Error(), "choices") {
			t.Errorf("%s: %v", name, err)
		}
		models.Close()
		closeModelFiles(budget, cache)
	}
	// Without choices, each role is the provider of its model.
	plain := choicesConfig(t, server)
	plain.Choices = nil
	models = openChoices(t, plain, NewProviderKeys(plain))
	if _, ok := models.Planner.(*Provider); !ok {
		t.Fatalf("a planner without choices is a %T", models.Planner)
	}
	if _, ok := models.Consolidator.(*Provider); !ok || len(models.providers()) != 3 {
		t.Fatalf("a consolidator without choices is a %T; providers %d", models.Consolidator, len(models.providers()))
	}
}

// A choice may lack its key at the start: it is built, and its calls fail as
// unavailable, sending nothing, until a key exists. The role's own model
// needs one, as before.
func TestChoiceMayLackItsKey(t *testing.T) {
	server := newChoiceServer(t)
	config := choicesConfig(t, server)
	t.Setenv("UNIT_CHOICE_OPENAI", "")
	keys := NewProviderKeys(config)
	models := openChoices(t, config, keys)
	if keys.Keyed(config.Choices[RolePlanner][0]) || !keys.Keyed(*config.Planner) || !keys.Keyed(config.Choices[RolePlanner][2]) {
		t.Fatal("Keyed does not say which candidate has a key")
	}
	if err := models.Use(RolePlanner, "openai:gpt-6-astra", nil); err != nil {
		t.Fatal(err)
	}
	before := server.count()
	if _, _, err := models.Planner.Complete(context.Background(), "system", "prompt"); !errors.Is(err, ErrModelUnavailable) || server.count() != before {
		t.Fatal("a call without a key must fail as unavailable, sending nothing:", err, server.count()-before)
	}
	if err := keys.SetAccount(map[string]string{"openai": "sk-account-openai-0001"}); err != nil {
		t.Fatal(err)
	}
	if !keys.Keyed(config.Choices[RolePlanner][0]) {
		t.Fatal("an account key does not make the choice keyed")
	}
	if _, _, err := models.Planner.Complete(context.Background(), "system", "prompt"); err != nil {
		t.Fatal(err)
	}
	if request := server.last(t); request.path != "/v1/responses" || request.authorization != "Bearer sk-account-openai-0001" {
		t.Fatalf("the call went to %s with %q", request.path, request.authorization)
	}
	t.Setenv("UNIT_CHOICE_DEEPSEEK", "")
	if _, budget, cache, err := OpenModelsWith(config, NewProviderKeys(config)); err == nil || !strings.Contains(err.Error(), "credential environment variable") {
		closeModelFiles(budget, cache)
		t.Fatal("a role's own model without any key was built:", err)
	}
}

// A role's own model left without a key, its account's reverted while the
// host's is empty, fails its calls as unavailable, sending nothing: a fold
// does not count the failure toward its batch's drop mode (countedError).
func TestOwnModelWithoutKeyIsNotCounted(t *testing.T) {
	server := newChoiceServer(t)
	config := choicesConfig(t, server)
	config.Choices = nil
	t.Setenv("UNIT_CHOICE_DEEPSEEK", "")
	keys := NewProviderKeys(config)
	if err := keys.SetAccount(map[string]string{"deepseek": "account-deepseek-0001"}); err != nil {
		t.Fatal(err)
	}
	models := openChoices(t, config, keys)
	if err := keys.SetAccount(nil); err != nil {
		t.Fatal(err)
	}
	ctx := consolidationCalls(context.Background())
	before := server.count()
	_, _, err := models.Consolidator.Complete(ctx, "fold", "batch")
	if !errors.Is(err, errNoCredential) || !errors.Is(err, ErrModelUnavailable) || server.count() != before {
		t.Fatal("a call without a key must fail as unavailable, sending nothing:", err, server.count()-before)
	}
	if countedError(ctx, err) {
		t.Fatal("a call without a key counts toward drop mode:", err)
	}
}

// A role with choices is a RoleModel: each call goes to the candidate
// current when it starts, the configured model at first, reasoning as it
// was set with it; the planner's optional interfaces stay. Every candidate
// is one of the models' providers: observed, closed and used to check keys.
func TestRoleModelSwitches(t *testing.T) {
	server := newChoiceServer(t)
	config := choicesConfig(t, server)
	models := openChoices(t, config, NewProviderKeys(config))
	planner, ok := models.Planner.(*RoleModel)
	if !ok {
		t.Fatalf("the planner is a %T", models.Planner)
	}
	var _ CompleterWithMax = planner
	var _ JSONCompleter = planner
	ctx := context.Background()
	if _, _, err := planner.Complete(ctx, "system", "prompt"); err != nil || server.last(t).path != "/chat/completions" {
		t.Fatal("the configured model does not answer first:", err)
	}
	if err := models.Use(RolePlanner, "openai:gpt-6-astra", &Reasoning{Thinking: true, Effort: "low"}); err != nil {
		t.Fatal(err)
	}
	for _, call := range completionCalls(planner) {
		if err := call.run(); err != nil {
			t.Fatal(call.name, err)
		}
		request := server.last(t)
		reasoning, _ := request.body["reasoning"].(map[string]any)
		if request.path != "/v1/responses" || request.body["model"] != "gpt-6-astra" || reasoning["effort"] != "low" ||
			request.body["max_output_tokens"] != float64(call.limit+defaultReasoningTokens) || (request.body["text"] != nil) != call.json {
			t.Fatalf("%s went to %s with %v", call.name, request.path, request.body)
		}
	}
	// Two candidates of one kind are told apart by their names.
	if err := models.Use(RolePlanner, "openai:gpt-6-mini", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := planner.Complete(ctx, "s", "p"); err != nil || server.last(t).body["model"] != "gpt-6-mini" {
		t.Fatal("the second OpenAI candidate does not answer:", err, server.last(t).body)
	}
	// A candidate the role does not have, or a reasoning the candidate does
	// not take, is refused, and the role goes on calling the one it calls.
	for _, refused := range []struct {
		role, candidate string
		r               *Reasoning
	}{
		{RolePlanner, "openai:gpt-4.1-mini", nil},
		{RoleConsolidator, "local:local-test", nil},
		{RolePlanner, "local:local-test", &Reasoning{Thinking: true}},
		{RolePlanner, "deepseek:deepseek-flash", &Reasoning{Thinking: true, Effort: "xhigh"}},
		{"judge", "jev:jev-1.13.0", nil},
	} {
		if err := models.Use(refused.role, refused.candidate, refused.r); err == nil {
			t.Fatal("taken:", refused)
		}
	}
	if _, _, err := planner.Complete(ctx, "s", "p"); err != nil || server.last(t).body["model"] != "gpt-6-mini" {
		t.Fatal("a refusal changed the candidate:", err, server.last(t).body)
	}
	// The way back, with its reasoning.
	if err := models.Use(RolePlanner, "deepseek:deepseek-flash", &Reasoning{Thinking: true, Effort: "high"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := planner.Complete(ctx, "s", "p"); err != nil || server.last(t).path != "/chat/completions" || server.last(t).body["reasoning_effort"] != "high" {
		t.Fatal("back to DeepSeek:", err, server.last(t).body)
	}
	// The models' providers: every candidate once, in role order.
	kinds := []string{}
	for _, p := range models.providers() {
		kinds = append(kinds, p.config.Kind)
	}
	if !slices.Equal(kinds, []string{"deepseek", "openai", "openai", "local", "jev", "deepseek", "openai"}) {
		t.Fatal("the providers' kinds", kinds)
	}
	if trips := models.BreakerTrips(); len(trips) != 4 {
		t.Fatal("the breakers' kinds", trips)
	}
	seen := &attemptLog{}
	models.Observe(seen)
	if err := models.Use(RoleConsolidator, "openai:gpt-6-astra", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := models.Consolidator.Complete(ctx, "s", "observed"); err != nil {
		t.Fatal(err)
	}
	if events := seen.seen(); len(events) != 1 || events[0].Kind != "openai" {
		t.Fatal("the observer does not see a choice's attempts", events)
	}
	// A key of a kind only choices have is checked with a choice.
	if check, err := models.CheckKey(ctx, "openai", "sk-candidate-openai-0001"); err != nil || check.Via != KeyCheckModels {
		t.Fatal(check, err)
	}
	if request := server.last(t); request.method != http.MethodGet || request.path != "/v1/models" || request.authorization != "Bearer sk-candidate-openai-0001" {
		t.Fatalf("the key check went to %s %s", request.method, request.path)
	}
}

// Calls made while a role switches back and forth each go to one candidate
// with the reasoning set with it, never another's: the reasoning is set
// before the candidate is made current.
func TestRoleModelSwitchesUnderCalls(t *testing.T) {
	server := newChoiceServer(t)
	models := openChoices(t, choicesConfig(t, server), nil)
	deepseek, astra := &Reasoning{Thinking: true, Effort: "max"}, &Reasoning{Thinking: true, Effort: "low"}
	if err := models.Use(RolePlanner, "deepseek:deepseek-flash", deepseek); err != nil {
		t.Fatal(err)
	}
	var calls sync.WaitGroup
	for range 8 {
		calls.Add(1)
		go func() {
			defer calls.Done()
			for range 20 {
				if _, _, err := models.Planner.Complete(context.Background(), "s", "p"); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for i := range 50 {
		candidate, r := "openai:gpt-6-astra", astra
		if i%2 == 1 {
			candidate, r = "deepseek:deepseek-flash", deepseek
		}
		if err := models.Use(RolePlanner, candidate, r); err != nil {
			t.Fatal(err)
		}
	}
	calls.Wait()
	server.mu.Lock()
	defer server.mu.Unlock()
	for _, request := range server.requests {
		reasoning, _ := request.body["reasoning"].(map[string]any)
		switch {
		case request.path == "/chat/completions" && request.body["reasoning_effort"] == "max":
		case request.path == "/v1/responses" && reasoning["effort"] == "low":
		default:
			t.Fatalf("a call went to %s with %v", request.path, request.body)
		}
	}
}

// A role without choices is its one model: Use sets its reasoning, and
// names no other candidate.
func TestUseWithoutChoices(t *testing.T) {
	server := newChoiceServer(t)
	config := choicesConfig(t, server)
	config.Choices = nil
	models := openChoices(t, config, nil)
	if err := models.Use(RoleConsolidator, "deepseek:deepseek-flash", &Reasoning{Thinking: true, Effort: "max"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := models.Consolidator.Complete(context.Background(), "s", "p"); err != nil || server.last(t).body["reasoning_effort"] != "max" {
		t.Fatal(err, server.last(t).body)
	}
	if _, _, err := models.Planner.Complete(context.Background(), "s", "p"); err != nil || thinkingType(server.last(t).body) != "disabled" {
		t.Fatal("the planner took the consolidator's reasoning", err, server.last(t).body)
	}
	if err := models.Use(RolePlanner, "openai:gpt-6-astra", nil); err == nil {
		t.Fatal("a role without choices took another model")
	}
	none := Models{Planner: models.Planner}
	if err := none.Use(RoleConsolidator, "deepseek:deepseek-flash", nil); err == nil {
		t.Fatal("a role without a model took one")
	}
}

// The key kinds of a configuration with choices are those of every role's
// model, the judge and every choice; a kind's host variable and configured
// base URL come from its first model in role order, then the choices.
func TestProviderKeysWithChoices(t *testing.T) {
	t.Setenv("UNIT_KINDS_DS", "host-deepseek-0001")
	t.Setenv("UNIT_KINDS_JEV", "host-jev-0001")
	t.Setenv("UNIT_KINDS_OPENAI_PLANNER", "sk-planner-0001")
	t.Setenv("UNIT_KINDS_OPENAI_FOLDER", "sk-folder-0001")
	openai := func(base, env string) ModelConfig {
		return ModelConfig{Kind: "openai", Model: "gpt-6-astra", BaseURL: base, KeyEnv: env, PriceIn: 10, PriceOut: 50}
	}
	config := Config{
		Planner:      &ModelConfig{Kind: "deepseek", Model: "deepseek-flash", KeyEnv: "UNIT_KINDS_DS"},
		Judge:        &ModelConfig{Kind: "jev", Model: "jev-1.13.0", KeyEnv: "UNIT_KINDS_JEV"},
		Consolidator: &ModelConfig{Kind: "deepseek", Model: "deepseek-flash", KeyEnv: "UNIT_KINDS_DS"},
		Choices: map[string][]ModelConfig{
			RoleConsolidator: {openai("https://folder.example.com/v1", "UNIT_KINDS_OPENAI_FOLDER")},
			RolePlanner:      {openai("https://planner.example.com/v1", "UNIT_KINDS_OPENAI_PLANNER")},
		},
	}
	keys := NewProviderKeys(config)
	if got := keys.Kinds(); !slices.Equal(got, []string{"deepseek", "jev", "openai"}) {
		t.Fatal(got)
	}
	want := KeyStatus{Source: KeySourceHost, Fingerprint: Fingerprint("sk-planner-0001"), BaseURL: "https://planner.example.com/v1"}
	if got := keys.Status()["openai"]; got != want {
		t.Fatalf("the openai key status %v, want %v", got, want)
	}
	if err := keys.SetAccount(map[string]string{"openai": "sk-account-0001"}); err != nil {
		t.Fatal("an account may bring the key of a kind only a choice has:", err)
	}
}
