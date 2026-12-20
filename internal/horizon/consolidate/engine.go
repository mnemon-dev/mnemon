package consolidate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

type ConsolidateRequest struct {
	Managed                       *Maintenance `json:"-"`
	Scope                         store.Scope  `json:"scope,omitempty"`
	TargetSourceIDs               []string     `json:"targetSourceIds,omitempty"`
	MaxBatches                    int          `json:"maxBatches,omitempty"`
	Reset                         bool         `json:"reset,omitempty"`
	Hold                          bool         `json:"hold,omitempty"`
	DeferLinks                    bool         `json:"deferLinks,omitempty"`
	AllowConservativeOnLinkOutage bool         `json:"allowConservativeOnLinkOutage,omitempty"`
	AllowNewEmbedding             bool         `json:"allowNewEmbedding,omitempty"`
}

type ConsolidateTimings struct {
	LoadMS        float64 `json:"loadMs"`
	ReadRecordsMS float64 `json:"readRecordsMs"`
	ExtractMS     float64 `json:"extractMs"`
	LinkMS        float64 `json:"linkMs"`
	SaveMS        float64 `json:"saveMs"`
	TotalMS       float64 `json:"totalMs"`
}

type ConsolidateResult struct {
	ManagedThreads    map[string]string    `json:"managedThreads,omitempty"`
	Revision          string               `json:"revision"`
	Visited           int                  `json:"visited"`
	Added             int                  `json:"added"`
	Remaining         int                  `json:"remaining"`
	Truncated         bool                 `json:"truncated"`
	EmbeddingReady    bool                 `json:"embeddingReady"`
	ModelMS           float64              `json:"modelMs"`
	Usage             safety.Usage         `json:"usage"`
	Folded            int                  `json:"folded,omitempty"`
	Dropped           int                  `json:"dropped,omitempty"`
	Drops             []ConsolidateDrop    `json:"drops,omitempty"`
	LinkCalls         int                  `json:"linkCalls,omitempty"`
	LinkUsage         *safety.Usage        `json:"linkUsage,omitempty"`
	ThreadsLinked     int                  `json:"threadsLinked,omitempty"`
	ThreadsNew        int                  `json:"threadsNew,omitempty"`
	KeysLinked        int                  `json:"keysLinked,omitempty"`
	KeysNew           int                  `json:"keysNew,omitempty"`
	Conflicts         int                  `json:"conflicts,omitempty"`
	LinkFallbacks     int                  `json:"linkFallbacks,omitempty"`
	LinkLexical       int                  `json:"linkLexical,omitempty"`
	ExtractCalls      int                  `json:"-"`
	ExtractionsReused int                  `json:"extractionsReused,omitempty"`
	BackfillsQueued   int                  `json:"backfillsQueued,omitempty"`
	Deferred          int                  `json:"deferred,omitempty"`
	Reading           map[string]ReadUnits `json:"reading,omitempty"`
	Timings           *ConsolidateTimings  `json:"-"`
}

type ReadUnits struct {
	Read    int `json:"read"`
	Skipped int `json:"skipped"`
}

type ConsolidateDrop struct {
	Records int    `json:"records"`
	Reason  string `json:"reason"`
}

func (r *ConsolidateResult) drop(n int, reason string) {
	r.Drops = append(r.Drops, ConsolidateDrop{Records: n, Reason: reason})
	r.Dropped += n
}

func (r *ConsolidateResult) keepDrops(n int) {
	for _, d := range r.Drops[n:] {
		r.Dropped -= d.Records
	}
	r.Drops = r.Drops[:n]
}

type Backlog struct {
	Records    int
	Characters int64
}

type Consolidation struct {
	Watermark  int64
	Pending    int
	PendingIDs []string
	Threads    []MemoryThread
	Events     []MemoryEvent
	Facts      []MemoryFact
	Directives []MemoryDirective
}

type MemoryThread struct {
	ID, Title, First, Last string
	Events                 int
}

type MemoryEvent struct {
	ID, Thread, Date, Text string
	Records, Entities      []string
}

type MemoryFact struct {
	Key    string
	Values []MemoryValue
}

type MemoryValue struct {
	Value, Date string
	Records     []string
	Conflict    bool
	Withdrawn   bool
	Supersedes  int
}

type MemoryDirective struct {
	ID, Date, Text string
	Records        []string
}

type Progress struct {
	Records      int
	Consolidates bool
	Watermark    int64
	Pending      int
}

type StoredRecord struct {
	ID, Date, Session, Text string
	Lines                   []RecordLine
}

type RecordLine struct {
	Role      string `json:"role"`
	Continued bool   `json:"continued,omitempty"`
	Text      string `json:"text"`
}

func ItemID(prefix string, position int) string { return prefix + strconv.Itoa(position) }

// Edited replaces, in order, each old text of pairs (old, new, ...) that s holds once.
func Edited(s string, pairs ...string) string {
	for i := 0; i+1 < len(pairs); i += 2 {
		if strings.Count(s, pairs[i]) != 1 {
			panic("prompt edit does not apply: " + pairs[i])
		}
		s = strings.Replace(s, pairs[i], pairs[i+1], 1)
	}
	return s
}

// ThreadText renders a topic thread as JEV and the embedder read it.
func ThreadText(texts *llm.PromptSet, title string, m store.TimelineMemory, events []int) string {
	latest := []string{}
	for _, i := range events[max(0, len(events)-3):] {
		latest = append(latest, m.Events[i].Date+" "+m.Events[i].Text)
	}
	return texts.Text("judge.topic.text", "title", title, "count", strconv.Itoa(len(events)),
		"first", m.Events[events[0]].Date, "last", m.Events[events[len(events)-1]].Date, "latest", strings.Join(latest, " / "))
}

// ValueText renders a key's fact history.
func ValueText(texts *llm.PromptSet, key string, values []store.FactValue) string {
	parts := []string{}
	for _, v := range values {
		part := v.Date + " " + v.Value
		if v.WithdrawalTarget() != "" {
			part += " [withdrawn]"
		} else if v.Conflict {
			part += " " + texts.Text("view.values.conflict")
		}
		parts = append(parts, part)
	}
	return key + ": " + strings.Join(parts, "; ")
}

// LayerTexts renders all non-empty topic threads and fact histories in m.
func LayerTexts(texts *llm.PromptSet, m store.TimelineMemory) (threadTexts map[string]string, valueTexts map[string]string) {
	ids, by := store.EventThreads(m)
	titles := map[string]string{}
	for _, t := range m.Threads {
		titles[t.ID] = t.Title
	}
	threadTexts, valueTexts = map[string]string{}, map[string]string{}
	for _, id := range ids {
		threadTexts[id] = ThreadText(texts, titles[id], m, by[id])
	}
	for _, key := range m.FactOrder {
		valueTexts[key] = ValueText(texts, key, m.Facts[key])
	}
	return threadTexts, valueTexts
}

// Engine executes Horizon's paid layered consolidation organ (E).
type Engine struct {
	Store               *store.Store
	Overlay             *store.Overlay
	Models              llm.Models
	Config              *Config
	PolicyConsolidation bool
	Embedding           *store.EmbeddingConfig
	IndexError          error
	ReadOverride        func() *RoleReading
	Prompts             func() *llm.PromptSet
	Clock               func() time.Time

	timelineLocks sync.Map
	extractions   extractionCache
}

func (e *Engine) now() time.Time {
	if e.Clock != nil {
		return e.Clock()
	}
	return time.Now()
}

func (e *Engine) SetClock(fn func() time.Time) { e.Clock = fn }

func (e *Engine) KeptExtractionsCount() int {
	e.extractions.mu.Lock()
	defer e.extractions.mu.Unlock()
	return len(e.extractions.entries)
}

func (e *Engine) prompts() *llm.PromptSet {
	if e.Prompts != nil {
		if p := e.Prompts(); p != nil {
			return p
		}
	}
	return llm.NewPromptSet(nil)
}

func (e *Engine) roleReading() RoleReading {
	if e.ReadOverride != nil {
		if policy := e.ReadOverride(); policy != nil {
			return *policy
		}
	}
	return e.Config.RoleReading()
}

func targetSourceSet(ids []string) (map[string]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !store.ValidSourceID(id) {
			return nil, store.ErrSourceInvalid
		}
		set[id] = true
	}
	return set, nil
}

func (e *Engine) Consolidate(ctx context.Context, req ConsolidateRequest) (ConsolidateResult, error) {
	if len(req.Scope.SourceIDs) > 0 {
		return ConsolidateResult{}, store.ErrSourceInvalid
	}
	ctx = llm.ConsolidationCalls(ctx)
	if e.IndexError != nil {
		return ConsolidateResult{}, fmt.Errorf("derived index is unavailable: %w", e.IndexError)
	}
	if !e.Config.Layered() {
		return ConsolidateResult{}, errors.New("consolidation requires mode \"layered\"")
	}
	return e.consolidateLayered(ctx, req)
}

func (e *Engine) Backlog(ctx context.Context, scope store.Scope) (Backlog, error) {
	return e.BacklogForTargets(ctx, scope, nil)
}

// BacklogForTargets computes pending record count and character volume restricted
// to targetSourceIDs when non-empty, or across the whole scope when empty.
func (e *Engine) BacklogForTargets(ctx context.Context, scope store.Scope, targetSourceIDs []string) (Backlog, error) {
	if !e.Config.Layered() || e.Overlay == nil {
		return Backlog{}, nil
	}
	targetSet, err := targetSourceSet(targetSourceIDs)
	if err != nil {
		return Backlog{}, err
	}
	reading := e.roleReading()
	state, _, err := e.Overlay.LoadTimelines(ctx, scope)
	if err != nil {
		return Backlog{}, err
	}
	revision, heads, err := e.Store.Heads(ctx, "", scope)
	if err != nil {
		return Backlog{}, err
	}
	processed := map[string]store.SourceProgress{}
	for id, version := range state.SourceProcessed {
		processed[id] = version
	}
	state.SourceProcessed = processed
	work, err := e.Store.SourceWorkForTargets(ctx, revision, heads, &state, targetSet)
	if err != nil {
		return Backlog{}, err
	}
	pending := store.PendingForTargets(state.Pending, targetSet)
	backlog := Backlog{Records: len(pending)}
	for _, record := range pending {
		backlog.Characters += int64(safety.JSLen(record.Header) + safety.JSLen(record.Text))
	}
	fresh := []string{}
	for _, head := range work {
		fresh = append(fresh, head.ID)
	}
	backlog.Records += len(fresh)
	for start := 0; start < len(fresh); start += 500 {
		snapshot, err := e.Store.Get(ctx, store.GetRequest{Revision: revision, IDs: fresh[start:min(start+500, len(fresh))]})
		if err != nil {
			return Backlog{}, err
		}
		for _, raw := range snapshot.Records {
			var value store.RecordValue
			if json.Unmarshal([]byte(raw), &value) != nil {
				continue
			}
			if header, body, ok := readable(reading, value.Title, value.Content, value.Data, nil); ok {
				backlog.Characters += int64(safety.JSLen(header) + safety.JSLen(body))
			}
		}
	}
	return backlog, nil
}

func (e *Engine) JobWindow() int64 {
	if !e.Config.Layered() {
		return 0
	}
	return int64(e.Config.MaxBatches) * int64(e.Config.BatchCharacters)
}

// HasPendingBatch checks in 0 model calls and 0 SQLite writes whether Consolidate
// would execute at least one extraction/link batch for scope.
func (e *Engine) HasPendingBatch(ctx context.Context, scope store.Scope, hold bool) (bool, error) {
	return e.HasPendingBatchForTargets(ctx, scope, hold, nil)
}

// HasPendingBatchForTargets checks in 0 model calls and 0 SQLite writes whether
// Consolidate would execute at least one batch for targetSourceIDs (or all of
// scope when targetSourceIDs is empty).
func (e *Engine) HasPendingBatchForTargets(ctx context.Context, scope store.Scope, hold bool, targetSourceIDs []string) (bool, error) {
	if !e.Config.Layered() || e.Overlay == nil || e.IndexError != nil {
		return false, nil
	}
	targetSet, err := targetSourceSet(targetSourceIDs)
	if err != nil {
		return false, err
	}
	state, _, err := e.Overlay.LoadTimelines(ctx, scope)
	if err != nil {
		return false, err
	}
	processed := make(map[string]store.SourceProgress, len(state.SourceProcessed))
	for id, p := range state.SourceProcessed {
		processed[id] = p
	}
	state.SourceProcessed = processed
	state.Pending = append([]store.PendingRecord(nil), state.Pending...)
	reading := e.roleReading()
	_, read, unread, err := e.readNewRecords(ctx, scope, &state, reading, e.Config.MaxBatches*e.Config.BatchCharacters, nil, targetSet)
	if err != nil {
		return false, err
	}
	eligible := store.PendingForTargets(state.Pending, targetSet)
	flush := store.SourceBatchReady(eligible) || !hold && read == 0 && unread == 0 ||
		unread > 0 && nextBatch(eligible, e.Config.BatchCharacters, false) == nil
	return len(layeredBatches(eligible, e.Config.BatchCharacters, 1, flush)) > 0, nil
}

func formatConsolidationMemory(c Consolidation, m store.TimelineMemory) Consolidation {
	_, events := store.EventThreads(m)
	for _, t := range m.Threads {
		thread := MemoryThread{ID: t.ID, Title: t.Title, Events: len(events[t.ID])}
		if n := len(events[t.ID]); n > 0 {
			thread.First, thread.Last = m.Events[events[t.ID][0]].Date, m.Events[events[t.ID][n-1]].Date
		}
		c.Threads = append(c.Threads, thread)
	}
	for i, ev := range m.Events {
		c.Events = append(c.Events, MemoryEvent{ID: ItemID("e", i), Thread: ev.Thread, Date: ev.Date, Text: ev.Text, Records: copyIDs(ev.Records), Entities: ev.Entities})
	}
	for _, key := range m.FactOrder {
		fact := MemoryFact{Key: key}
		current := -1
		for i, v := range m.Facts[key] {
			value := MemoryValue{Value: v.Value, Date: v.Date, Records: copyIDs(v.Records), Conflict: v.Conflict, Withdrawn: v.WithdrawalTarget() != ""}
			current, value.Supersedes = store.AdvanceFact(m.Facts[key], current, i)
			fact.Values = append(fact.Values, value)
		}
		c.Facts = append(c.Facts, fact)
	}
	for i, d := range m.Directives {
		c.Directives = append(c.Directives, MemoryDirective{ID: ItemID("d", i), Date: d.Date, Text: d.Text, Records: copyIDs(d.Records)})
	}
	return c
}

func (e *Engine) Consolidated(ctx context.Context, scope store.Scope, pendingIDs int) (c Consolidation, ok bool, err error) {
	if !e.Config.Layered() {
		return Consolidation{}, false, nil
	}
	state, _, err := e.Overlay.LoadTimelines(ctx, scope)
	if err != nil {
		return Consolidation{}, false, err
	}
	c = Consolidation{Watermark: state.Watermark, PendingIDs: []string{}}
	for _, record := range state.Pending {
		if len(c.PendingIDs) < pendingIDs {
			c.PendingIDs = append(c.PendingIDs, record.ID)
		}
	}
	after, ids, err := e.Store.Tail(ctx, scope, state.Watermark, max(0, pendingIDs-len(c.PendingIDs)))
	if err != nil {
		return Consolidation{}, false, err
	}
	c.Pending, c.PendingIDs = len(state.Pending)+after, append(c.PendingIDs, ids...)
	_, allowed, err := store.VisibleSourceHeadsWithState(ctx, e.Store, e.Overlay, "", scope, &state)
	if err != nil {
		return Consolidation{}, false, err
	}
	m := store.VisibleTimelineMemory(state.Memory, allowed)
	return formatConsolidationMemory(c, m), true, nil
}

func (e *Engine) Progress(ctx context.Context, scope store.Scope) (Progress, error) {
	var p Progress
	held := 0
	if e.Config.Layered() {
		var err error
		if p.Watermark, held, err = e.Overlay.LoadProgress(ctx, scope); err != nil {
			return Progress{}, err
		}
		p.Consolidates = true
	}
	heads, after, err := e.Store.Count(ctx, scope, p.Watermark)
	if err != nil {
		return Progress{}, err
	}
	p.Records = heads
	if p.Consolidates {
		p.Pending = held + after
	}
	return p, nil
}

func (e *Engine) WarmLayer(ctx context.Context, scope store.Scope) error {
	return e.WarmLayerForSources(ctx, scope, nil)
}

// WarmLayerForSources warms cached embeddings strictly for the memory entries
// whose provenance belongs to targetSourceIDs (or all entries when empty),
// avoiding vector/embed cost for unselected tenant sources.
func (e *Engine) WarmLayerForSources(ctx context.Context, scope store.Scope, targetSourceIDs []string) error {
	if !e.Config.Layered() || !e.PolicyConsolidation || e.Embedding == nil {
		return nil
	}
	state, _, err := e.Overlay.LoadTimelines(ctx, scope)
	if err != nil {
		return err
	}
	m := state.Memory
	if len(targetSourceIDs) > 0 {
		targetScope := store.Scope{
			WorkspaceID: scope.WorkspaceID,
			SessionID:   scope.SessionID,
			SourceIDs:   targetSourceIDs,
		}
		_, allowed, err := store.VisibleSourceHeadsWithState(ctx, e.Store, e.Overlay, "", targetScope, &state)
		if err != nil {
			return err
		}
		m = store.VisibleTimelineMemory(state.Memory, allowed)
	}
	ids, _ := store.EventThreads(m)
	threadTexts, valueTexts := LayerTexts(e.prompts(), m)
	texts := []string{}
	for _, id := range ids {
		texts = append(texts, threadTexts[id])
	}
	for _, key := range m.FactOrder {
		texts = append(texts, valueTexts[key])
	}
	if len(texts) == 0 {
		return nil
	}
	_, err = e.Store.DocumentVectors(ctx, texts, *e.Embedding, true)
	return err
}

func recordLines(content string, data map[string]any) []RecordLine {
	owners := chunkLines(data)
	if owners == nil {
		return nil
	}
	_, rest, found := strings.Cut(content, "\n")
	lines := strings.Split(rest, "\n")
	if !found || len(lines) != len(owners) {
		return nil
	}
	out := make([]RecordLine, len(lines))
	for i, line := range lines {
		owner := owners[i]
		if owner.offset == 0 {
			line = strings.TrimPrefix(line, owner.role+": ")
		}
		out[i] = RecordLine{Role: owner.role, Continued: owner.offset > 0, Text: line}
	}
	return out
}

func DecodeRecord(raw string) (record StoredRecord, ok bool) {
	var value store.RecordValue
	if json.Unmarshal([]byte(raw), &value) != nil {
		return StoredRecord{}, false
	}
	record = StoredRecord{ID: value.ID, Date: store.EvidenceDate(value), Text: value.Content, Lines: recordLines(value.Content, value.Data)}
	record.Session, _ = value.Data["session"].(string)
	return record, true
}

func copyIDs(ids []string) []string { return append([]string{}, ids...) }
