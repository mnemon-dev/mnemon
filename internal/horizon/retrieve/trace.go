package retrieve

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

const (
	traceCues       = "cues"
	traceCandidates = "candidates"
	traceJudge      = "judge"
	traceNeed       = "need"
	traceCompose    = "compose"
)

type ReadTrace struct {
	mu             sync.Mutex
	Revision       string
	Stages         []TraceStage
	Cues           []TraceCue
	Needs          []Need
	Needless       bool
	Searches       []TraceSearch
	Pool           []string
	Rounds         []TraceRound
	NeedStates     []string
	Stop           string
	Items          []TraceItem
	Layer          []TraceLayerItem
	Linked         []TraceLinked
	Sets           []TraceEvidenceSet
	Flow           []TraceSourceFlow
	RawRoutes      [][]string           `json:",omitempty"`
	PlannedSources []TracePlannedSource `json:",omitempty"`
	SourceScores   []TraceSourceScore   `json:",omitempty"`
	NeedRoutes     [][]string           `json:",omitempty"`

	open  string
	since time.Time
	stats ReadStats
}

type TraceSourceFlow struct {
	ID                 string
	Raw, Linked, Score float64
	WriteAge           int
}

type TracePlannedSource struct {
	ID      string
	Records []string
}

type TraceSourceScore struct {
	ID             string
	Score          float64
	DirectoryIndex int
	Records        []string `json:",omitempty"`
	Selected       bool
}

type TraceEvidenceSet struct {
	IDs    []string
	Scores []float64
}

type TraceStage struct {
	Name                        string
	Duration                    time.Duration
	PlannerCalls, DecisionCalls int
	Usage                       safety.Usage
}

type TraceCue struct{ Text, Kind string }

type TraceSearch struct {
	Text, Kind string
	Ranked     int
	First      []string
}

type TraceRound struct {
	Round    int
	Steps    []string
	Pages    []TracePage
	Searches []int
	Fresh    []string
}

type TracePage struct {
	Search int
	IDs    []string
}

type TraceItem struct {
	ID, Text           string
	ScreenExcerpt      string `json:",omitempty"`
	FinalExcerpt       string `json:",omitempty"`
	Screen             float64
	HasScreen          bool
	Row                []float64
	Needed, Superseded float64
	Judged             bool
}

type TraceLayerItem struct {
	ID, Kind, Text string
	Lit, Near      int
	Needed         float64
	Events         []string
}

type TraceLinked struct {
	ID, Text string
	Needed   float64
	Joined   bool
}

type readTraceKey struct{}

func WithReadTrace(ctx context.Context, t *ReadTrace) context.Context {
	return context.WithValue(ctx, readTraceKey{}, t)
}

func readTraceFrom(ctx context.Context) *ReadTrace {
	t, _ := ctx.Value(readTraceKey{}).(*ReadTrace)
	return t
}

func (t *ReadTrace) enter(stage string, stats ReadStats) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeStage(stats)
	t.open, t.since, t.stats = stage, time.Now(), stats
}

func (t *ReadTrace) closeStage(stats ReadStats) {
	if t.open == "" {
		return
	}
	i := slices.IndexFunc(t.Stages, func(s TraceStage) bool { return s.Name == t.open })
	if i < 0 {
		t.Stages, i = append(t.Stages, TraceStage{Name: t.open}), len(t.Stages)
	}
	s := &t.Stages[i]
	s.Duration += time.Since(t.since)
	s.PlannerCalls += stats.PlannerCalls - t.stats.PlannerCalls
	s.DecisionCalls += stats.DecisionCalls - t.stats.DecisionCalls
	s.Usage.Add(safety.Usage{
		InputTokens:    stats.Usage.InputTokens - t.stats.Usage.InputTokens,
		OutputTokens:   stats.Usage.OutputTokens - t.stats.Usage.OutputTokens,
		CacheHitTokens: stats.Usage.CacheHitTokens - t.stats.Usage.CacheHitTokens,
		USD:            stats.Usage.USD - t.stats.Usage.USD,
		CNY:            stats.Usage.CNY - t.stats.Usage.CNY,
		Cached:         stats.Usage.Cached - t.stats.Usage.Cached,
	})
	t.open = ""
}

func (r *simpleRun) stage(name string) {
	if r.trace != nil {
		r.trace.enter(name, r.statsNow())
	}
}

func (r *simpleRun) traceStart() {
	r.trace.mu.Lock()
	r.trace.Revision = r.revision
	r.trace.mu.Unlock()
	r.stage(traceCues)
}

func (r *simpleRun) traceEnd() {
	stats := r.statsNow()
	items := make([]TraceItem, 0, len(r.order))
	for _, id := range r.order {
		item := r.items[id]
		traced := TraceItem{ID: id, Text: item.Evidence.Text, Screen: item.Screen, HasScreen: item.HasScreen, Row: slices.Clone(item.Row),
			Needed: item.Needed, Superseded: item.Superseded, Judged: item.Judged}
		if !item.Judged {
			traced.Needed, traced.Superseded = item.Screen, 0
		}
		items = append(items, traced)
	}
	t := r.trace
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeStage(stats)
	t.Items, t.NeedStates = items, slices.Clone(r.needStates)
}

func (r *simpleRun) tracePlan(cues []cue) {
	traced := []TraceCue{}
	for _, c := range cues {
		traced = append(traced, TraceCue{Text: c.Text, Kind: c.Kind})
	}
	t := r.trace
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Cues, t.Needs, t.Needless = traced, slices.Clone(r.needs), r.needless
}

func (r *simpleRun) traceSearches() []int {
	t := r.trace
	t.mu.Lock()
	defer t.mu.Unlock()
	added := []int{}
	for i := len(t.Searches); i < len(r.searches); i++ {
		s := r.searches[i]
		t.Searches = append(t.Searches, TraceSearch{Text: s.Cue.Text, Kind: s.Cue.Kind, Ranked: len(s.IDs), First: slices.Clone(s.IDs[:s.Offset])})
		added = append(added, i)
	}
	return added
}

func (r *simpleRun) tracePool(pool []*simpleItem) {
	ids := []string{}
	for _, item := range pool {
		ids = append(ids, item.ID)
	}
	r.trace.mu.Lock()
	r.trace.Pool = ids
	r.trace.mu.Unlock()
}

func (r *simpleRun) traceRound(round int, steps []string, pages []TracePage, fresh []string) {
	searches := r.traceSearches()
	t := r.trace
	t.mu.Lock()
	defer t.mu.Unlock()
	t.Rounds = append(t.Rounds, TraceRound{Round: round, Steps: slices.Clone(steps), Pages: pages, Searches: searches, Fresh: slices.Clone(fresh)})
}

func (r *simpleRun) traceStop(stop string) {
	r.trace.mu.Lock()
	r.trace.Stop = stop
	r.trace.mu.Unlock()
}

type layerTrace struct {
	memory                  store.TimelineMemory
	anchors                 map[string]bool
	lit                     litSets
	threadIDs               []string
	topics, values          []string
	nearThreads, nearValues []int
	threadTexts, valueTexts map[string]string
	scores                  []float64
}

func (r *simpleRun) traceLayer(in layerTrace) {
	near := func(indexes []int, names []string, id string) int {
		return slices.IndexFunc(indexes, func(i int) bool { return names[i] == id })
	}
	litValue := func(key string) int {
		n := 0
		for _, v := range in.memory.Facts[key] {
			for _, id := range v.Records {
				if in.anchors[id] {
					n++
				}
			}
		}
		return n
	}
	_, threadEvents := store.EventThreads(in.memory)
	items := []TraceLayerItem{}
	for i, id := range in.topics {
		events := []string{}
		for _, e := range threadEvents[id] {
			events = append(events, consolidate.ItemID("e", e))
		}
		items = append(items, TraceLayerItem{ID: id, Kind: "topic", Text: in.threadTexts[id], Lit: in.lit.Counts[id], Near: near(in.nearThreads, in.threadIDs, id), Needed: in.scores[i], Events: events})
	}
	for i, key := range in.values {
		items = append(items, TraceLayerItem{ID: key, Kind: "value", Text: in.valueTexts[key], Lit: litValue(key), Near: near(in.nearValues, in.memory.FactOrder, key), Needed: in.scores[len(in.topics)+i]})
	}
	r.trace.mu.Lock()
	r.trace.Layer = items
	r.trace.mu.Unlock()
}

func (r *simpleRun) traceLinked(found []store.Evidence, scores []float64, kept []store.Evidence) {
	items := []TraceLinked{}
	for i, value := range found {
		joined := slices.ContainsFunc(kept, func(k store.Evidence) bool { return k.ID == value.ID })
		items = append(items, TraceLinked{ID: value.ID, Text: value.Text, Needed: scores[i], Joined: joined})
	}
	r.trace.mu.Lock()
	r.trace.Linked = items
	r.trace.mu.Unlock()
}

func (r *simpleRun) beginTraceFile() (func(View, error) error, error) {
	f, err := os.CreateTemp(r.agent.config.ReadTraceDirectory, "read-*.json")
	if err != nil {
		return nil, fmt.Errorf("open private read trace: %w", err)
	}
	if r.trace == nil {
		r.trace = &ReadTrace{}
	}
	return func(v View, readErr error) error {
		errorType := ""
		if readErr != nil {
			errorType = fmt.Sprintf("%T", readErr)
		}
		err := json.NewEncoder(f).Encode(struct {
			Request   ReadRequest `json:"request"`
			View      View        `json:"view"`
			Trace     *ReadTrace  `json:"trace"`
			ErrorType string      `json:"errorType,omitempty"`
		}{r.req, v, r.trace, errorType})
		closeErr := f.Close()
		if err != nil {
			return fmt.Errorf("write private read trace: %w", err)
		}
		return closeErr
	}, nil
}
