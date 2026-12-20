package retrieve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
	"github.com/mnemon-dev/mnemon/internal/horizon/view"
)

const (
	StrategySimple     = "simple"
	SearchModeGrounded = "source-flow-grounded"
)

type ReadPolicy struct {
	Planning      bool `json:"planning"`
	Screening     bool `json:"screening"`
	Judging       bool `json:"judging"`
	Coverage      bool `json:"coverage"`
	Loop          bool `json:"loop"`
	Consolidation bool `json:"consolidation"`
}

// Config configures Horizon's G retrieval and E consolidation organs.
// Field names, order, and JSON tags match memoryagent.Config byte-for-byte
// so View.Policy digests remain 100% identical.
type Config struct {
	Mode                string                          `json:"mode,omitempty"`
	ReadTraceDirectory  string                          `json:"readTraceDirectory,omitempty"`
	Version             int                             `json:"version"`
	Policy              *ReadPolicy                     `json:"policy,omitempty"`
	Index               *store.IndexPolicy              `json:"index,omitempty"`
	Embedding           *store.EmbeddingConfig          `json:"embedding,omitempty"`
	Planner             *llm.ModelConfig                `json:"planner,omitempty"`
	Judge               *llm.ModelConfig                `json:"judge,omitempty"`
	BudgetFile          string                          `json:"budgetFile,omitempty"`
	Budgets             map[string]float64              `json:"budgets,omitempty"`
	ReserveUnknownUsage bool                            `json:"reserveUnknownUsage,omitempty"`
	ModelCache          string                          `json:"modelCache,omitempty"`
	Strategy            string                          `json:"strategy,omitempty"`
	View                *ViewConfig                     `json:"view,omitempty"`
	Consolidation       *consolidate.Config             `json:"consolidation,omitempty"`
	Consolidator        *llm.ModelConfig                `json:"consolidator,omitempty"`
	Choices             map[string][]llm.ModelConfig    `json:"choices,omitempty"`
	ReadOverride        func() *consolidate.RoleReading `json:"-"`
	Safety              *SafetyConfig                   `json:"safety,omitempty"`
	Prompts             map[string]json.RawMessage      `json:"prompts,omitempty"`
	PromptsOverride     func() *llm.PromptSet           `json:"-"`
	AllowModelFree      bool                            `json:"-"`
}

func (c Config) ModelsConfig() llm.ModelsConfig {
	return llm.ModelsConfig{
		Planner:             c.Planner,
		Judge:               c.Judge,
		BudgetFile:          c.BudgetFile,
		Budgets:             c.Budgets,
		ReserveUnknownUsage: c.ReserveUnknownUsage,
		ModelCache:          c.ModelCache,
		Consolidator:        c.Consolidator,
		Choices:             c.Choices,
	}
}

func (c Config) Candidates(role string) []llm.ModelConfig {
	return c.ModelsConfig().Candidates(role)
}

func (c Config) CheckChoices() error {
	return c.ModelsConfig().CheckChoices()
}

type SafetyConfig struct {
	Mask bool `json:"mask,omitempty"`
}

type ViewConfig struct {
	SearchMode       string `json:"searchMode,omitempty"`
	MaxItems         int    `json:"maxItems,omitempty"`
	MaxCharacters    int    `json:"maxCharacters,omitempty"`
	MaxCandidates    int    `json:"maxCandidates,omitempty"`
	SourceCandidates int    `json:"sourceCandidates,omitempty"`
	Compact          bool   `json:"compact,omitempty"`
	RouteBeforePack  bool   `json:"routeBeforePack,omitempty"`
	Order            string `json:"order,omitempty"`
}

func (v ViewConfig) CharacterLimit() int {
	if v.MaxCharacters == 0 {
		return 12000
	}
	return v.MaxCharacters
}

func (v *ViewConfig) normalize() error {
	if v.SearchMode != "" && v.SearchMode != SearchModeGrounded {
		return fmt.Errorf("unsupported memory view searchMode %q", v.SearchMode)
	}
	if v.SearchMode != "" && (!v.Compact || v.MaxCandidates < 1 || v.MaxCandidates > 2000) {
		return errors.New("experimental searchMode requires compact mode and maxCandidates 1–2000")
	}
	if v.MaxItems == 0 {
		v.MaxItems = 16
	}
	v.MaxCharacters = v.CharacterLimit()
	if v.MaxItems < 1 || v.MaxItems > 1000 || v.MaxCharacters < 1 || v.MaxCharacters > 1000000 {
		return errors.New("memory view requires maxItems 1–1000 and maxCharacters 1–1000000")
	}
	if v.MaxCandidates < 0 || v.MaxCandidates > 2000 {
		return errors.New("memory view maxCandidates must be 0–2000")
	}
	if v.SourceCandidates < 0 || v.SourceCandidates > 0 &&
		(!v.Compact || v.SourceCandidates > v.MaxCandidates-max(1, v.MaxCandidates*3/4)) {
		return errors.New("memory view sourceCandidates requires compact mode and must fit after the initial candidate pool")
	}
	if v.RouteBeforePack && (!v.Compact || v.MaxCandidates == 0 || v.SourceCandidates != 0) {
		return errors.New("memory view routeBeforePack requires compact mode and a candidate limit without a source reservation")
	}
	if v.Order != "" && v.Order != viewOrderTime {
		return errors.New("memory view requires order \"\" or \"time\"")
	}
	return nil
}

type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type ReadRequest struct {
	Question      string      `json:"question"`
	Recent        []Message   `json:"recent,omitempty"`
	Scope         store.Scope `json:"scope,omitempty"`
	Revision      string      `json:"revision,omitempty"`
	MaxItems      int         `json:"maxItems,omitempty"`
	MaxCharacters int         `json:"maxCharacters,omitempty"`
	MaxCandidates int         `json:"maxCandidates,omitempty"`
}

type Need = view.Need
type ReadStats = view.ReadStats

type View struct {
	Revision      string            `json:"revision"`
	Policy        string            `json:"policy"`
	Records       []store.Evidence  `json:"records"`
	RankOrder     []string          `json:"-"`
	IndexRevision string            `json:"-"`
	Index         []store.IndexItem `json:"index,omitempty"`
	Needs         []Need            `json:"needs"`
	StopReason    string            `json:"stopReason"`
	Truncated     bool              `json:"truncated"`
	IndexStale    bool              `json:"indexStale"`
	Stats         ReadStats         `json:"stats"`
	NoEvidence    bool              `json:"noEvidence,omitempty"`
}

var (
	errCallBudget        = errors.New("memory model-call budget reached")
	ErrNoModelConfigured = errors.New("model is not configured; set OPENAI_API_KEY or DEEPSEEK_API_KEY, or configure ~/.config/mnemon-horizon/memory-config.json")
)

type Agent struct {
	store         *store.Store
	overlay       *store.Overlay
	consolidator  *consolidate.Engine
	config        Config
	policyHash    string
	models        llm.Models
	indexError    error
	budget        *llm.Budget
	cache         *llm.ModelCache
	ownsModels    bool
	indexCheck    func() error
	configPrompts *llm.PromptSet
}

func Open(s *store.Store, directory string, config Config, readonly bool) (*Agent, error) {
	models, budget, cache, err := OpenModels(config)
	if err != nil {
		return nil, err
	}
	agent, err := OpenWithModels(s, directory, config, readonly, models)
	if err != nil {
		llm.CloseModelFiles(budget, cache)
		return nil, err
	}
	agent.budget, agent.cache, agent.ownsModels = budget, cache, true
	return agent, nil
}

func OpenModels(config Config) (llm.Models, *llm.Budget, *llm.ModelCache, error) {
	return OpenModelsWith(config, nil)
}

func OpenModelsWith(config Config, keys *llm.ProviderKeys) (llm.Models, *llm.Budget, *llm.ModelCache, error) {
	return llm.OpenModelsWith(config.ModelsConfig(), keys)
}

func OpenWithModels(s *store.Store, directory string, config Config, readonly bool, models llm.Models) (*Agent, error) {
	var overlay *store.Overlay
	var indexError error
	if config.Policy == nil || config.Policy.Consolidation {
		if !readonly || store.OverlayExists(directory) {
			var err error
			overlay, err = store.OpenOverlayForStore(s, directory, readonly)
			if err != nil {
				overlay, indexError = nil, err
			}
		}
	}
	agent, err := New(s, config, models, overlay)
	if err != nil {
		if overlay != nil {
			_ = overlay.Close()
		}
		return nil, err
	}
	agent.indexError = indexError
	agent.consolidator.IndexError = indexError
	return agent, nil
}

func OpenReader(s *store.Store, directory string, config Config, models llm.Models) (*Agent, error) {
	var overlay *store.Overlay
	var check func() error
	if config.Policy == nil || config.Policy.Consolidation {
		ov, unchanged, err := store.OpenReaderOverlayForStore(s, directory)
		switch {
		case err == nil:
			overlay, check = ov, unchanged
		case !errors.Is(err, fs.ErrNotExist):
			return nil, err
		}
	}
	agent, err := New(s, config, models, overlay)
	if err != nil {
		if overlay != nil {
			_ = overlay.Close()
		}
		return nil, err
	}
	agent.indexCheck = check
	return agent, nil
}

func New(s *store.Store, config Config, models llm.Models, overlay *store.Overlay) (*Agent, error) {
	if config.ReadTraceDirectory != "" && !filepath.IsAbs(config.ReadTraceDirectory) {
		return nil, errors.New("read trace directory must be absolute")
	}
	if s == nil {
		return nil, errors.New("memory strategy requires a records store")
	}
	if config.Version != 1 {
		return nil, errors.New("memory strategy requires config version 1")
	}
	if err := config.Index.Validate(); err != nil {
		return nil, err
	}
	if config.Policy == nil {
		config.Policy = &ReadPolicy{Planning: true, Screening: true, Judging: true, Coverage: true, Loop: true, Consolidation: true}
	}
	if config.Strategy != StrategySimple {
		return nil, fmt.Errorf("unknown memory strategy %q", config.Strategy)
	}
	if models.Planner == nil && models.Consolidator != nil {
		models.Planner = models.Consolidator
	}
	if models.Judge == nil {
		if d, ok := models.Planner.(llm.Decider); ok && d != nil {
			models.Judge = d
		} else if d, ok := models.Consolidator.(llm.Decider); ok && d != nil {
			models.Judge = d
		}
	}
	hasAnyModel := models.Planner != nil || models.Judge != nil || models.Consolidator != nil
	if hasAnyModel && (models.Planner == nil || models.Judge == nil) {
		return nil, errors.New("simple memory strategy requires planner and decision models")
	}
	if config.Consolidator != nil && !config.Consolidation.Timelines() {
		return nil, errors.New("a consolidator model requires consolidation mode \"layered\"")
	}
	if config.Consolidation.Layered() && (!config.AllowModelFree || hasAnyModel) && (models.Judge == nil || models.Consolidator == nil && models.Planner == nil) {
		return nil, errors.New("layered consolidation requires a decision model and a completion model (consolidator or planner)")
	}
	prompts, err := llm.CheckPrompts(config.Prompts)
	if err != nil {
		return nil, fmt.Errorf("prompts: %w", err)
	}
	raw, _ := json.Marshal(config)
	var own Config
	if err := json.Unmarshal(raw, &own); err != nil {
		return nil, err
	}
	if own.Mode != "" && own.Mode != "full" && own.Mode != "lite" {
		return nil, fmt.Errorf("invalid memory config mode %q (must be full or lite)", own.Mode)
	}
	own.ModelCache = ""
	own.ReserveUnknownUsage = false
	own.ReadOverride, own.PromptsOverride = config.ReadOverride, config.PromptsOverride
	if own.View == nil {
		own.View = &ViewConfig{}
	}
	if err := own.View.normalize(); err != nil {
		return nil, err
	}
	if own.Consolidation != nil {
		if err := own.Consolidation.Normalize(); err != nil {
			return nil, err
		}
	}
	if own.View != nil && own.View.RouteBeforePack && (!own.Consolidation.Timelines() || !own.Policy.Consolidation) {
		return nil, errors.New("memory view routeBeforePack requires the timelines layer")
	}
	copyCfg := own
	copyCfg.Mode = ""
	copyCfg.ReadTraceDirectory = ""
	cfgRaw, _ := json.Marshal(copyCfg)
	agent := &Agent{
		store:         s,
		overlay:       overlay,
		config:        own,
		policyHash:    "memory-agent/simple/" + safety.SHA256Hex(string(cfgRaw)),
		models:        models,
		configPrompts: llm.NewPromptSet(prompts),
	}
	agent.consolidator = &consolidate.Engine{
		Store:               s,
		Overlay:             overlay,
		Models:              models,
		Config:              own.Consolidation,
		PolicyConsolidation: own.Policy.Consolidation,
		Embedding:           own.Embedding,
		ReadOverride:        own.ReadOverride,
		Prompts:             agent.prompts,
		Clock:               time.Now,
	}
	return agent, nil
}

func (a *Agent) prompts() *llm.PromptSet {
	if a.config.PromptsOverride != nil {
		if p := a.config.PromptsOverride(); p != nil {
			return p
		}
	}
	return a.configPrompts
}

func (a *Agent) SetClock(fn func() time.Time) {
	if a.consolidator != nil {
		a.consolidator.SetClock(fn)
	}
}

func (a *Agent) Store() *store.Store               { return a.store }
func (a *Agent) Overlay() *store.Overlay           { return a.overlay }
func (a *Agent) Consolidator() *consolidate.Engine { return a.consolidator }
func (a *Agent) Config() Config                    { return a.config }
func (a *Agent) Budget() *llm.Budget               { return a.budget }
func (a *Agent) ModelCache() *llm.ModelCache       { return a.cache }

func (a *Agent) Unchanged() error {
	if a.indexCheck == nil {
		return nil
	}
	return a.indexCheck()
}

func (a *Agent) MaxItems() int {
	if a.config.View == nil {
		return 0
	}
	return a.config.View.MaxItems
}

func (a *Agent) Close() error {
	if a.ownsModels {
		_ = a.models.Close()
	}
	if a.overlay != nil {
		_ = a.overlay.Close()
	}
	if a.cache != nil {
		_ = a.cache.Close()
	}
	if a.budget != nil {
		return a.budget.Close()
	}
	return nil
}

func (a *Agent) HasModels() bool {
	return a != nil && a.models.Planner != nil && a.models.Judge != nil
}

func (a *Agent) Read(ctx context.Context, req ReadRequest) (View, error) {
	if strings.TrimSpace(req.Question) == "" || len(req.Question) > 65536 {
		return View{}, errors.New("read requires a question of at most 65536 bytes")
	}
	if a.models.Planner == nil || a.models.Judge == nil {
		if a.config.AllowModelFree {
			return View{}, ErrNoModelConfigured
		}
		return View{}, errors.New("simple memory strategy requires planner and decision models")
	}
	if a.config.Policy.Consolidation && a.models.Judge == nil {
		return View{}, errors.New("reading consolidation hints requires a decision model")
	}
	if req.Scope.WorkspaceID != nil && !filepath.IsAbs(*req.Scope.WorkspaceID) || req.Scope.SessionID != nil && len(*req.Scope.SessionID) > 256 {
		return View{}, errors.New("invalid read scope")
	}
	if a.config.View == nil && req.MaxItems != 0 {
		return View{}, errors.New("read maxItems requires the simple strategy")
	}
	if a.config.View != nil && (req.MaxItems < 0 || req.MaxItems > a.config.View.MaxItems) {
		return View{}, fmt.Errorf("read maxItems must be 0–%d", a.config.View.MaxItems)
	}
	behind := false
	lexStart := time.Now()
	if err := a.store.CatchUpLexical(ctx); err != nil {
		if ctx.Err() != nil {
			return View{}, ctx.Err()
		}
		behind = true
	}
	lexicalMS := float64(time.Since(lexStart).Microseconds()) / 1000
	snapshot, err := a.store.Get(ctx, store.GetRequest{Revision: req.Revision, IDs: []string{}})
	if err != nil {
		return View{}, err
	}
	out, err := a.readSimple(ctx, req, snapshot.Revision, behind)
	if err != nil {
		return View{}, err
	}
	out.Stats.LexicalMS += lexicalMS
	return out, nil
}

// Delegations to consolidate.Engine and store.Store so workspace/api/aml callers
// have a unified tenant handle surface.
func (a *Agent) Consolidate(ctx context.Context, req consolidate.ConsolidateRequest) (consolidate.ConsolidateResult, error) {
	if req.Managed == nil && a.config.AllowModelFree && !a.HasModels() {
		return consolidate.ConsolidateResult{}, ErrNoModelConfigured
	}
	return a.consolidator.Consolidate(ctx, req)
}

func (a *Agent) Backlog(ctx context.Context, scope store.Scope) (consolidate.Backlog, error) {
	return a.consolidator.Backlog(ctx, scope)
}

func (a *Agent) JobWindow() int64 {
	return a.consolidator.JobWindow()
}

func (a *Agent) Consolidated(ctx context.Context, scope store.Scope, pendingIDs int) (consolidate.Consolidation, bool, error) {
	return a.consolidator.Consolidated(ctx, scope, pendingIDs)
}

func (a *Agent) Progress(ctx context.Context, scope store.Scope) (consolidate.Progress, error) {
	return a.consolidator.Progress(ctx, scope)
}

func (a *Agent) WarmLayer(ctx context.Context, scope store.Scope) error {
	return a.consolidator.WarmLayer(ctx, scope)
}

func (a *Agent) WarmLayerForSources(ctx context.Context, scope store.Scope, targetSourceIDs []string) error {
	return a.consolidator.WarmLayerForSources(ctx, scope, targetSourceIDs)
}

func (a *Agent) Hydrate(ctx context.Context, revision string, scope store.Scope, ids []string) ([]store.Evidence, error) {
	return a.store.Hydrate(ctx, revision, scope, ids)
}

func (a *Agent) RegisterSource(ctx context.Context, req store.RegisterSourceRequest) (store.Source, error) {
	return a.store.RegisterSource(ctx, a.overlay, req)
}

func (a *Agent) BackfillDegradedLinks(ctx context.Context, scope store.Scope) (consolidate.BackfillLinksResult, error) {
	if a == nil || a.consolidator == nil {
		return consolidate.BackfillLinksResult{}, nil
	}
	return a.consolidator.BackfillDegradedLinks(ctx, scope)
}

func (a *Agent) ListSources(ctx context.Context) (store.SourceList, error) {
	return a.store.ListSources(ctx, a.overlay)
}

func (a *Agent) GetSource(ctx context.Context, id string) (store.Source, error) {
	return a.store.GetSource(ctx, a.overlay, id)
}

func (a *Agent) CheckSourcesExist(ctx context.Context, ids []string) error {
	return a.store.CheckSourcesExist(ctx, ids)
}

func (a *Agent) RequestSourceConsolidation(ctx context.Context, id, through string) (store.Source, error) {
	return a.store.RequestSourceConsolidation(ctx, a.overlay, id, through)
}

func (a *Agent) PutSourceDocument(ctx context.Context, req store.PutSourceDocumentRequest) (store.SourceDocument, error) {
	return a.store.PutSourceDocument(ctx, req)
}

func (a *Agent) GetSourceDocument(ctx context.Context, source, id string) (store.SourceDocument, error) {
	return a.store.GetSourceDocument(ctx, source, id)
}

func (a *Agent) ListSourceDocuments(ctx context.Context, source string) (store.SourceDocumentList, error) {
	return a.store.ListSourceDocuments(ctx, source)
}

func (a *Agent) ListSourceDocumentsPage(ctx context.Context, source, after string, limit int) (store.SourceDocumentList, error) {
	return a.store.ListSourceDocumentsPage(ctx, source, after, limit)
}

func (a *Agent) DeleteSourceDocument(ctx context.Context, source, id, version string) error {
	return a.store.DeleteSourceDocument(ctx, source, id, version)
}

func (a *Agent) SyncSourceDocuments(ctx context.Context, req store.SyncSourceRequest) (store.SyncSourceResult, error) {
	return a.store.SyncSourceDocuments(ctx, a.overlay, req)
}

func (a *Agent) DeleteSource(ctx context.Context, id, ifVersion string) error {
	return a.store.DeleteSource(ctx, id, ifVersion)
}

func (a *Agent) SourceSettledWatermark(ctx context.Context, sourceID string) (string, error) {
	return a.store.SourceSettledWatermark(ctx, a.overlay, sourceID)
}

func (a *Agent) HasPendingConsolidationBatch(ctx context.Context, scope store.Scope, hold bool) (bool, error) {
	return a.consolidator.HasPendingBatch(ctx, scope, hold)
}

func (a *Agent) HasPendingConsolidationBatchForTargets(ctx context.Context, scope store.Scope, hold bool, targetSourceIDs []string) (bool, error) {
	return a.consolidator.HasPendingBatchForTargets(ctx, scope, hold, targetSourceIDs)
}

// CanCompleteSmallSource checks in 0 model calls whether scope's subscribed raw chunks
// fit completeSourcePool so views/build can skip E and Planner and run readSmallSource directly.
func (a *Agent) CanCompleteSmallSource(ctx context.Context, scope store.Scope) (bool, error) {
	return a.CanCompleteSmallSourceForView(ctx, scope, 0, 0)
}

// CanCompleteSmallSourceForView checks whether scope's subscribed raw chunks fit
// the caller View's effective capacity and candidate budget in 0 model calls.
func (a *Agent) CanCompleteSmallSourceForView(ctx context.Context, scope store.Scope, maxCharacters, maxCandidates int) (bool, error) {
	if len(scope.SourceIDs) == 0 {
		return false, nil
	}
	if err := a.store.CheckSourcesExist(ctx, scope.SourceIDs); err != nil {
		return false, err
	}
	snap, err := a.store.Get(ctx, store.GetRequest{IDs: []string{}})
	if err != nil {
		return false, err
	}
	_, heads, err := a.store.Heads(ctx, snap.Revision, scope)
	if err != nil {
		return false, err
	}
	r := &simpleRun{
		agent:    a,
		req:      ReadRequest{Scope: scope, MaxCharacters: maxCharacters, MaxCandidates: maxCandidates},
		revision: snap.Revision,
		items:    map[string]*simpleItem{},
	}
	_, complete, err := r.completeSourcePool(ctx, heads)
	return complete, err
}
