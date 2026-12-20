package llm

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
)

// Models chosen at run time (aml-serve's PUT /admin/v1/models, the console's
// model card; docs/admin-api.md). A completion role, the planner or the
// consolidator, may name in the configuration's choices (Config.Choices) the
// other completion models it may switch to. Its candidates, its configured
// model first, are named <kind>:<model> (ModelConfig.Candidate), and each
// has a provider of its own; a role with choices is a RoleModel, whose calls
// go to its current candidate. A candidate also reasons as it is set at run
// time (Reasoning): whether it thinks, and at which of its kind's efforts
// (ModelConfig.Efforts). A call takes its candidate and its reasoning as it
// starts and keeps them through its attempts, so a change (Models.Use)
// applies to the calls that start after it, while those in flight finish
// with theirs. A configuration without choices has a provider for each role,
// as before, which reasons as its configuration says until it is set.

// The completion roles (Config.Choices, Models.Use).
const (
	RolePlanner      = "planner"
	RoleConsolidator = "consolidator"
)

// choiceKinds are the kinds a choice may be: the completion kinds, local
// among them for tests.
var choiceKinds = []string{"deepseek", "openai", "local"}

// defaultResponsesEffort is the effort a Responses model whose configuration
// asks none thinks at when it is set to think without one: OpenAI's default
// effort for reasoning models.
const defaultResponsesEffort = "medium"

// Reasoning is how a completion model reasons, set at run time in place of
// its configuration's (Models.Use): whether it thinks, and the effort it
// thinks at, one of its kind's (ModelConfig.Efforts), which it keeps while
// it does not think. A model whose kind has no effort neither thinks nor
// has one.
type Reasoning struct {
	Thinking bool   `json:"thinking"`
	Effort   string `json:"reasoningEffort,omitempty"`
}

// Candidate is the model's name among a role's candidates: <kind>:<model>.
func (c ModelConfig) Candidate() string { return c.Kind + ":" + c.Model }

// Efforts are the efforts the model may think at, set at run time:
// DeepSeek's low, high and max, a Responses model's efforts but none, and
// none for any other model (an empty list: it does not think).
func (c ModelConfig) Efforts() []string {
	switch {
	case c.Kind == "deepseek":
		return slices.Clone(deepSeekEfforts)
	case c.Kind == "openai" && c.API == "responses":
		return slices.Clone(reasoningEfforts[1:])
	}
	return []string{}
}

// Reasoning is how the configuration says the model reasons: DeepSeek
// thinks with thinking set, at reasoningEffort, high unless set; a Responses
// model thinks at an effort other than none, and has defaultResponsesEffort
// while it does not; any other model does not think.
func (c ModelConfig) Reasoning() Reasoning {
	switch {
	case c.Kind == "deepseek" && c.ReasoningEffort != "":
		return Reasoning{Thinking: c.Thinking, Effort: c.ReasoningEffort}
	case c.Kind == "deepseek":
		return Reasoning{Thinking: c.Thinking, Effort: defaultDeepSeekEffort}
	case c.Kind == "openai" && c.API == "responses" && thinks(c.ReasoningEffort):
		return Reasoning{Thinking: true, Effort: c.ReasoningEffort}
	case c.Kind == "openai" && c.API == "responses":
		return Reasoning{Effort: defaultResponsesEffort}
	}
	return Reasoning{}
}

// CheckReasoning says why the model does not take r, nil when it does: its
// effort must be one of the model's efforts (Efforts), whether it thinks or
// not, and a model with none neither thinks nor has an effort. The error
// names the model and its efforts, never r's.
func (c ModelConfig) CheckReasoning(r Reasoning) error {
	efforts := c.Efforts()
	switch {
	case len(efforts) == 0 && (r.Thinking || r.Effort != ""):
		return fmt.Errorf("%s does not think", c.Candidate())
	case len(efforts) > 0 && !slices.Contains(efforts, r.Effort):
		return fmt.Errorf("%s thinks at %s", c.Candidate(), strings.Join(efforts, ", "))
	}
	return nil
}

// Candidates are the models a completion role (RolePlanner or
// RoleConsolidator) may call: its configured model, then its choices; none
// for a role without a model.
func candidatesFor(c ModelsConfig, role string) []ModelConfig {
	var own *ModelConfig
	switch role {
	case RolePlanner:
		own = c.Planner
	case RoleConsolidator:
		own = c.Consolidator
	}
	if own == nil {
		return nil
	}
	return append([]ModelConfig{*own}, c.Choices[role]...)
}

// checkChoices checks the configuration's choices: of the planner and the
// consolidator only, each with a model of its own and at least one choice,
// every choice of kind deepseek, openai or local, and the names of a role's
// candidates (ModelConfig.Candidate) all different, so that a name says
// which; two may share a kind. Whether a choice is a model is checked as it
// is made (OpenModelsWith).
func checkChoices(c ModelsConfig) error {
	for _, role := range slices.Sorted(maps.Keys(c.Choices)) {
		if role != RolePlanner && role != RoleConsolidator {
			return fmt.Errorf("choices names %q: its roles are planner and consolidator", role)
		}
		candidates := c.Candidates(role)
		switch {
		case len(candidates) == 0:
			return fmt.Errorf("choices.%s: the configuration has no %s model to switch from", role, role)
		case len(c.Choices[role]) == 0:
			return fmt.Errorf("choices.%s lists no model", role)
		}
		names := []string{candidates[0].Candidate()}
		for i, choice := range c.Choices[role] {
			switch {
			case !slices.Contains(choiceKinds, choice.Kind):
				return fmt.Errorf("choices.%s[%d] has kind %q: a choice is deepseek, openai or local", role, i, choice.Kind)
			case slices.Contains(names, choice.Candidate()):
				return fmt.Errorf("choices.%s[%d] is %s again: the candidates of a role have names of their own", role, i, choice.Candidate())
			}
			names = append(names, choice.Candidate())
		}
	}
	return nil
}

// RoleModel is the model of a completion role with choices (Config.Choices):
// a call goes to the candidate current as it starts (Models.Use), which its
// attempts keep. It is a Completer, a CompleterWithMax and a JSONCompleter,
// as its candidates are, and safe for concurrent use.
type RoleModel struct {
	// candidates are the role's providers, its configured model's first;
	// never changed once made.
	candidates []*Provider
	current    atomic.Pointer[Provider]
}

// newRoleModel is the role model over candidates, the configured one first,
// which its calls go to until Models.Use.
func newRoleModel(candidates []*Provider) *RoleModel {
	r := &RoleModel{candidates: candidates}
	r.current.Store(candidates[0])
	return r
}

func (r *RoleModel) Complete(ctx context.Context, system, prompt string) (string, Usage, error) {
	return r.current.Load().Complete(ctx, system, prompt)
}

func (r *RoleModel) CompleteJSON(ctx context.Context, system, prompt string) (string, Usage, error) {
	return r.current.Load().CompleteJSON(ctx, system, prompt)
}

func (r *RoleModel) CompleteWith(ctx context.Context, system, prompt string, maxTokens int) (string, Usage, error) {
	return r.current.Load().CompleteWith(ctx, system, prompt, maxTokens)
}

func (r *RoleModel) Decide(ctx context.Context, state any, questions map[string]Question) (map[string]float64, Usage, error) {
	return r.current.Load().Decide(ctx, state, questions)
}

func (r *RoleModel) MaxQuestions() int {
	return r.current.Load().MaxQuestions()
}

// use makes the role's calls that start from now on go to its candidate
// named candidate, which reasons as reasoning says (nil: as its
// configuration says). The reasoning is set before the candidate is made
// current, so no call reaches the candidate with another; a candidate the
// role leaves keeps its reasoning until the role takes it again, which sets
// it first. A candidate the role does not have, or a reasoning it does not
// take, is refused, and nothing changes.
func (r *RoleModel) use(candidate string, reasoning *Reasoning) error {
	for _, p := range r.candidates {
		if p.config.Candidate() != candidate {
			continue
		}
		if err := p.setReasoning(reasoning); err != nil {
			return err
		}
		r.current.Store(p)
		return nil
	}
	return fmt.Errorf("the role has no candidate %q", candidate)
}

// Use makes the calls of a completion role (RolePlanner or
// RoleConsolidator) that start from now on go to the role's candidate named
// candidate (ModelConfig.Candidate), its configured model or one of its
// choices, which reasons as r says (nil: as its configuration says). Calls
// in flight finish with the model and the reasoning they started with. A
// role without a model, a candidate the role does not have, or a reasoning
// the candidate does not take (ModelConfig.CheckReasoning) is refused, and
// nothing changes. A role whose model is not a provider (a test's scripted
// model) takes nothing.
func (m Models) Use(role, candidate string, r *Reasoning) error {
	var model Completer
	switch role {
	case RolePlanner:
		model = m.Planner
	case RoleConsolidator:
		model = m.Consolidator
	default:
		return fmt.Errorf("the completion roles are %s and %s", RolePlanner, RoleConsolidator)
	}
	switch model := model.(type) {
	case nil:
		return fmt.Errorf("no %s model", role)
	case *RoleModel:
		return model.use(candidate, r)
	case *Provider:
		if model.config.Candidate() != candidate {
			return fmt.Errorf("the %s has no candidate %q", role, candidate)
		}
		return model.setReasoning(r)
	}
	return nil
}
