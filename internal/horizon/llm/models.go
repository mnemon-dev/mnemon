package llm

import (
	"fmt"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
)

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

type Usage = safety.Usage

type Question struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria,omitempty"`
}

type Completer interface {
	Complete(context.Context, string, string) (string, Usage, error)
}

// CompleterWithMax is a Completer whose calls set their own output limit, as
// the reference system's recall completer takes one per call. The simple
// strategy uses it when the planner has it.
type CompleterWithMax interface {
	CompleteWith(ctx context.Context, system, prompt string, maxTokens int) (string, Usage, error)
}

type JSONCompleter interface {
	CompleteJSON(context.Context, string, string) (string, Usage, error)
}

type Decider interface {
	Decide(context.Context, any, map[string]Question) (map[string]float64, Usage, error)
}

// Models are a configuration's models by role. A completion role with
// choices (Config.Choices) is a RoleModel over its candidates' providers;
// without, its one model's provider, as is the judge.
type Models struct {
	Planner Completer
	Judge   Decider
	// Consolidator folds timelines consolidation batches; nil uses Planner.
	Consolidator Completer
}

// ModelObserver is shown every attempt of the providers' model calls
// (Models.Observe), for metrics. ModelAttempt runs on the calling goroutine,
// holding no lock; it must be quick and safe for concurrent use.
type ModelObserver interface {
	ModelAttempt(AttemptEvent)
}

// AttemptEvent is one attempt of a model call, or one its policies stopped
// before it was sent. Kind is the provider's kind and Class the call's class
// (CallClass.String). Outcome is "ok"; "throttled", refused with HTTP 429,
// retried after its Retry-After, patiently without one, or not; "invalid", a
// 200 reply that did not parse or failed validation, retried once or not;
// "rejected", refused with HTTP 401, 402 or 403 (the credential or the
// balance), not retried; "retryable", another failure a retry may not meet,
// retried or not; "failed"; "breaker-open"; "bulkhead-full"; or "budget",
// refused by the spending cap, its background reserve or the provider's
// retry budget. Attempt is its number in the call
// (1 for the first), Duration how long the caller waited for it, Status the
// HTTP status answered (0 without an answer) and Retried whether it follows
// an earlier attempt of the call.
type AttemptEvent struct {
	Kind, Class, Outcome string
	Attempt              int
	Duration             time.Duration
	Status               int
	Retried              bool
	// Usage is what the attempt was settled at: its reply's metering, or its
	// input estimate when it brought back none; zero when nothing was
	// reserved or it got no reply.
	Usage Usage
}

// The outcomes of an attempt (AttemptEvent.Outcome), which metrics label
// attempts by.
const (
	OutcomeOK           = "ok"
	OutcomeThrottled    = "throttled"
	OutcomeInvalid      = "invalid"
	OutcomeRejected     = "rejected"
	OutcomeRetryable    = "retryable"
	OutcomeFailed       = "failed"
	OutcomeBreakerOpen  = "breaker-open"
	OutcomeBulkheadFull = "bulkhead-full"
	OutcomeBudget       = "budget"
)

// Observe shows the attempts of every provider among the models to o; nil
// stops showing them.
func (m Models) Observe(o ModelObserver) {
	for _, p := range m.providers() {
		p.observer.Store(&observerRef{observer: o})
	}
}

// HalfOpenBreakers transitions any open provider circuit breakers to half-open
// so an explicit operator retry can immediately probe recovery without bypassing
// half-open failure protection.
func (m Models) HalfOpenBreakers() {
	for _, p := range m.providers() {
		p.breaker.halfOpen()
	}
}

// Close closes every provider among the models once, with no deadline
// (CloseWithin): after their requests in flight end, abandoned ones
// included. Close them before the budget and the model cache they share.
func (m Models) Close() error { return m.CloseWithin(context.Background()) }

// CloseWithin closes every provider among the models once, by the deadline
// of ctx (Provider.CloseWithin): all of them refuse calls from the start,
// then each waits for its requests in flight until the deadline and cuts
// what still runs at it. It returns what the providers cut, in one line
// (their errors joined by "; "), nil when nothing was cut. Close them before
// the budget and the model cache they share.
func (m Models) CloseWithin(ctx context.Context) error {
	providers := m.providers()
	for _, p := range providers {
		p.refuse()
	}
	var cut []string
	for _, p := range providers {
		if err := p.drain(ctx); err != nil {
			cut = append(cut, err.Error())
		}
	}
	if len(cut) == 0 {
		return nil
	}
	return errors.New(strings.Join(cut, "; "))
}

// providers are the distinct providers among the models' roles, in role
// order (planner, judge, consolidator): a RoleModel's every candidate, in
// its order.
func (m Models) providers() []*Provider {
	out := []*Provider{}
	add := func(p *Provider) {
		if p != nil && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, role := range []any{m.Planner, m.Judge, m.Consolidator} {
		switch model := role.(type) {
		case *Provider:
			add(model)
		case *RoleModel:
			if model != nil {
				for _, p := range model.candidates {
					add(p)
				}
			}
		}
	}
	return out
}


// ModelsConfig configures the model providers, spending budget, and replay cache.
type ModelsConfig struct {
	Planner             *ModelConfig             `json:"planner,omitempty"`
	Judge               *ModelConfig             `json:"judge,omitempty"`
	BudgetFile          string                   `json:"budgetFile,omitempty"`
	Budgets             map[string]float64       `json:"budgets,omitempty"`
	ReserveUnknownUsage bool                     `json:"reserveUnknownUsage,omitempty"`
	ModelCache          string                   `json:"modelCache,omitempty"`
	Consolidator        *ModelConfig             `json:"consolidator,omitempty"`
	Choices             map[string][]ModelConfig `json:"choices,omitempty"`
}

// CountedError reports whether a consolidation call failure counts toward
// batch drop mode (true when not canceled, timed out, budget-capped, or unavailable).
func CountedError(ctx context.Context, err error) bool {
	return ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrBudgetCap) && !errors.Is(err, ErrModelUnavailable)
}

func countedError(ctx context.Context, err error) bool { return CountedError(ctx, err) }

// Candidates returns the configured model and choices for a completion role.
func (c ModelsConfig) Candidates(role string) []ModelConfig {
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

// CheckChoices validates the role choices in c.
func (c ModelsConfig) CheckChoices() error {
	return checkChoices(c)
}

// OpenModels constructs the configured models, shared budget, and model cache.
func OpenModels(config ModelsConfig) (Models, *Budget, *ModelCache, error) {
	return OpenModelsWith(config, nil)
}

// OpenModelsWith constructs the configured models using optional BYOK ProviderKeys.
func OpenModelsWith(config ModelsConfig, keys *ProviderKeys) (Models, *Budget, *ModelCache, error) {
	if config.ReserveUnknownUsage && config.BudgetFile == "" {
		return Models{}, nil, nil, fmt.Errorf("reserveUnknownUsage requires a budget file")
	}
	if err := config.CheckChoices(); err != nil {
		return Models{}, nil, nil, err
	}
	var budget *Budget
	var cache *ModelCache
	var err error
	if config.BudgetFile != "" {
		budget, err = OpenBudgetWithCaps(config.BudgetFile, config.Budgets)
		if err != nil {
			return Models{}, nil, nil, err
		}
		budget.reserveUnknownUsage = config.ReserveUnknownUsage
	}
	if config.ModelCache != "" {
		cache, err = OpenModelCache(config.ModelCache)
		if err != nil {
			CloseModelFiles(budget, nil)
			return Models{}, nil, nil, err
		}
	}
	open := func(model ModelConfig, build func(ModelConfig, *Budget, *ProviderKeys) (*Provider, error)) (*Provider, error) {
		provider, err := build(model, budget, keys)
		if err != nil {
			return nil, err
		}
		provider.cache = cache
		return provider, nil
	}
	role := func(name string, own *ModelConfig) (Completer, error) {
		if own == nil {
			return nil, nil
		}
		provider, err := open(*own, newProvider)
		if err != nil {
			return nil, err
		}
		if len(config.Choices[name]) == 0 {
			return provider, nil
		}
		candidates := []*Provider{provider}
		for i, choice := range config.Choices[name] {
			candidate, err := open(choice, newChoice)
			if err != nil {
				return nil, fmt.Errorf("choices.%s[%d]: %w", name, i, err)
			}
			candidates = append(candidates, candidate)
		}
		return newRoleModel(candidates), nil
	}
	models := Models{}
	if models.Planner, err = role(RolePlanner, config.Planner); err == nil && config.Judge != nil {
		var judge *Provider
		if judge, err = open(*config.Judge, newProvider); err == nil {
			models.Judge = judge
		}
	}
	if err == nil {
		models.Consolidator, err = role(RoleConsolidator, config.Consolidator)
	}
	if err != nil {
		CloseModelFiles(budget, cache)
		return Models{}, nil, nil, err
	}
	return models, budget, cache, nil
}

// CloseModelFiles closes shared budget and model cache handles when non-nil.
func CloseModelFiles(budget *Budget, cache *ModelCache) {
	if budget != nil {
		_ = budget.Close()
	}
	if cache != nil {
		_ = cache.Close()
	}
}
