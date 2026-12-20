package retrieve

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

type simpleRun struct {
	agent       *Agent
	req         ReadRequest
	revision    string
	dialogue    []Message
	needs       []Need
	needless    bool
	joint       *jointSearchPlan
	items       map[string]*simpleItem
	order       []string
	searches    []*cueSearch
	tried       []string
	rows        []string
	rounds      int
	needStates  []string
	stats       ReadStats
	pageReads   int
	trace       *ReadTrace
	layerNeeded bool
	mu          sync.Mutex
}

type simpleItem struct {
	ID         string
	Evidence   store.Evidence
	Screen     float64
	HasScreen  bool
	Row        []float64
	Needed     float64
	Superseded float64
	Judged     bool
	FirstSeen  int
}

func (r *simpleRun) sourceFlowMode() bool {
	return r.agent.config.View.SearchMode == SearchModeGrounded
}

func (r *simpleRun) visibleSourceHeads(ctx context.Context, state *store.TimelineState) ([]store.Head, map[string]bool, error) {
	return store.VisibleSourceHeadsWithState(ctx, r.agent.store, r.agent.overlay, r.revision, r.req.Scope, state)
}

func (r *simpleRun) maxCharacters() int {
	if r.req.MaxCharacters > 0 {
		return r.req.MaxCharacters
	}
	return r.agent.config.View.CharacterLimit()
}

func (r *simpleRun) maxCandidates() int {
	if r.req.MaxCandidates > 0 {
		return r.req.MaxCandidates
	}
	return r.agent.config.View.MaxCandidates
}

func (r *simpleRun) textUnits(text string, afterItem bool) int {
	if r.req.MaxCharacters > 0 {
		n := utf8.RuneCountInString(text)
		if afterItem {
			n += 2
		}
		return n
	}
	return EvidenceTextUnits(text, afterItem)
}

func (a *Agent) readSimple(ctx context.Context, req ReadRequest, revision string, lexicalBehind bool) (result View, readErr error) {
	if req.MaxItems == 0 {
		req.MaxItems = a.config.View.MaxItems
	}
	r := &simpleRun{agent: a, req: req, revision: revision, items: map[string]*simpleItem{}, trace: readTraceFrom(ctx)}
	if a.config.ReadTraceDirectory != "" {
		finish, err := r.beginTraceFile()
		if err != nil {
			return View{}, err
		}
		defer func() {
			if err := finish(result, readErr); readErr == nil && err != nil {
				readErr = err
			}
		}()
	}
	if lexicalBehind {
		r.degrade("lexical-index")
	}
	if r.trace != nil {
		r.traceStart()
		defer r.traceEnd()
	}
	for _, message := range req.Recent[max(0, len(req.Recent)-5):] {
		if message.Role != "user" && message.Role != "assistant" {
			return View{}, errors.New("recent dialogue roles must be user or assistant")
		}
		r.dialogue = append(r.dialogue, message)
	}
	r.dialogue = append(r.dialogue, Message{Role: "user", Text: req.Question})
	if len(req.Scope.SourceIDs) > 0 {
		_, heads, err := a.store.Heads(ctx, revision, req.Scope)
		if err != nil {
			return View{}, err
		}
		pool, complete, err := r.completeSourcePool(ctx, heads)
		if err != nil {
			return View{}, err
		}
		if complete {
			return r.readSmallSource(ctx, pool)
		}
	}
	cues, err := r.plan(ctx)
	if err != nil {
		return View{}, err
	}
	if r.trace != nil {
		r.tracePlan(cues)
	}
	r.stage(traceCandidates)
	poolSize := simplePoolSize
	if limit := r.maxCandidates(); limit > 0 {
		poolSize = min(poolSize, max(1, limit*3/4))
	}
	var pool []*simpleItem
	if r.sourceFlowMode() {
		pool, err = r.admitSourceFlow(ctx, cues, poolSize)
	} else {
		var pages [][]string
		pages, err = r.runCues(ctx, cues)
		if err == nil {
			pool, err = r.admit(ctx, mixCues(pages, poolSize), r.sourceReserve())
		}
	}
	if err != nil {
		return View{}, err
	}
	if r.trace != nil {
		r.traceSearches()
		r.tracePool(pool)
	}
	r.stage(traceJudge)
	if err = r.screen(ctx, pool); err != nil {
		return View{}, err
	}
	r.stage(traceNeed)
	stop, err := r.loop(ctx)
	if err != nil {
		return View{}, err
	}
	if r.trace != nil {
		r.traceStop(stop)
	}
	r.stage(traceJudge)
	scored := shortlist(r.tableItems(), r.viewable(r.screened()), r.needs)
	if err = r.judgeAll(ctx, scored); err != nil {
		if ctx.Err() != nil {
			return View{}, ctx.Err()
		}
		if errors.Is(err, llm.ErrStepAborted) {
			return View{}, err
		}
		r.degrade("judge")
	}
	r.stage(traceCompose)
	var blocks []store.IndexItem
	var indexRevision string
	if a.config.View.RouteBeforePack {
		blocks, indexRevision, err = r.layerBlocks(ctx, routingAnchors(scored, len(r.needs)))
		if err != nil {
			return View{}, err
		}
	}
	v, err := r.compose(ctx, stop, scored)
	if err == nil && a.layerOn() {
		if a.config.View.RouteBeforePack {
			v, err = r.packLayer(ctx, v, blocks, indexRevision)
		} else {
			v, err = r.layer(ctx, v)
		}
	}
	if err != nil {
		return View{}, err
	}
	v.NoEvidence = r.noEvidence(scored) && (!a.config.View.RouteBeforePack || len(v.Records) == 0)
	if v.NoEvidence {
		v.Index = nil
	}
	return r.orderView(ctx, v)
}

func (r *simpleRun) noEvidence(scored []*simpleItem) bool {
	if len(r.statsNow().Degraded) > 0 || r.layerNeeded {
		return false
	}
	return !slices.ContainsFunc(scored, func(item *simpleItem) bool { return !item.Judged || current(item) && item.Needed >= 0.5 })
}

func (r *simpleRun) screen(ctx context.Context, pool []*simpleItem) error {
	err := r.scan(ctx, pool)
	if errors.Is(err, errCallBudget) {
		r.degrade("scan-budget")
		return nil
	}
	return err
}

func (r *simpleRun) degrade(stage string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.stats.Degraded, stage) {
		r.stats.Degraded = append(r.stats.Degraded, stage)
	}
}

func (r *simpleRun) statsNow() ReadStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	stats := r.stats
	stats.Degraded = slices.Clone(r.stats.Degraded)
	stats.IndexRoutes = maps.Clone(r.stats.IndexRoutes)
	return stats
}

func (r *simpleRun) complete(ctx context.Context, system, prompt string, maxTokens int) (string, error) {
	start := time.Now()
	var text string
	var usage safety.Usage
	var err error
	if planner, ok := r.agent.models.Planner.(llm.CompleterWithMax); ok {
		text, usage, err = planner.CompleteWith(ctx, system, prompt, maxTokens)
	} else {
		text, usage, err = r.agent.models.Planner.Complete(ctx, system, prompt)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stats.PlannerCalls++
	r.stats.ModelMS += float64(time.Since(start).Microseconds()) / 1000
	r.stats.Usage.Add(usage)
	return text, err
}

func (r *simpleRun) policy() string {
	return r.agent.policyHash
}
