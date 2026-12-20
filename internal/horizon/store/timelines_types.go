package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
)

const TimelineFormat = "mnemon-consolidation/v1"

// MessageSpan preserves the actual byte interval offered to extraction.
// The document and generation of its child ID remain the evidence identity.
type MessageSpan struct {
	SessionPosition
	Message string `json:"message"`
	SHA256  string `json:"sha256"`
	Role    string `json:"role"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
	Part    int    `json:"part"`
	Parts   int    `json:"parts"`
}

type PendingRecord struct {
	Span       *MessageSpan `json:"span,omitempty"`
	BatchStart bool         `json:"batchStart,omitempty"`

	ID              string `json:"id"`
	Header          string `json:"header"`
	Text            string `json:"text"`
	EventAt         string `json:"eventAt,omitempty"`
	ExplicitEventAt bool   `json:"explicitEventAt,omitempty"`
	Version         int64  `json:"version,omitempty"`
	SourceID        string `json:"sourceId,omitempty"`
	Checkpoint      int    `json:"checkpoint,omitempty"`
}

type Thread struct {
	// Reference the founding evidence, not its text. A late earlier event
	// must not silently redefine which question this thread was following.
	OriginRecord string `json:"originRecord,omitempty"`
	ID           string `json:"id"`
	Title        string `json:"title"`
}

type Event struct {
	EventID  string   `json:"eventId,omitempty"`
	Thread   string   `json:"thread"`
	Date     string   `json:"date"`
	Text     string   `json:"text"`
	Records  []string `json:"records"`
	Entities []string `json:"entities,omitempty"`
}

type FactValue struct {
	FactID    string   `json:"factId,omitempty"`
	Value     string   `json:"value"`
	Date      string   `json:"date"`
	Records   []string `json:"records"`
	Conflict  bool     `json:"conflict"`
	Withdrawn *bool    `json:"withdrawn,omitempty"`
	Entities  []string `json:"entities,omitempty"`
	Thread    string   `json:"thread,omitempty"`
}

type Directive struct {
	Text    string   `json:"text"`
	Date    string   `json:"date"`
	Records []string `json:"records"`
	Thread  string   `json:"thread,omitempty"`
}

// ReserveThreadIDs upgrades timelines written before the high-water mark existed.
// Call before pruning so even a deleted tail cannot donate its ID to a new topic.
func (m *TimelineMemory) ReserveThreadIDs() {
	for _, t := range m.Threads {
		if suffix, ok := strings.CutPrefix(t.ID, "T"); ok {
			if n, err := strconv.Atoi(suffix); err == nil {
				m.ThreadSequence = max(m.ThreadSequence, n)
			}
		}
	}
}

func (m *TimelineMemory) AllocateThreadID() string {
	if m.ThreadSequence == 0 {
		m.ReserveThreadIDs()
	}
	m.ThreadSequence++
	return "T" + strconv.Itoa(m.ThreadSequence)
}

// CompareEventAt compares source times across offsets and fractional precision.
// Sort unknown legacy keys separately to keep the ordering transitive.
func CompareEventAt(a, b string) int {
	if a == b {
		return 0
	}
	x, errX := time.Parse(time.RFC3339Nano, a)
	y, errY := time.Parse(time.RFC3339Nano, b)
	if errX == nil && errY == nil {
		return x.Compare(y)
	}
	if errX == nil {
		return 1
	}
	if errY == nil {
		return -1
	}
	return strings.Compare(a, b)
}

type TimelineMemory struct {
	ThreadSequence int                    `json:"threadSequence,omitempty"`
	Threads        []Thread               `json:"threads"`
	Events         []Event                `json:"events"`
	Facts          map[string][]FactValue `json:"facts"`
	FactOrder      []string               `json:"factOrder"`
	Directives     []Directive            `json:"directives"`
}

type SourceProgress struct {
	// Present on positioned records only. Successful extraction, skipped
	// material and explicit drops have distinct outcomes.
	ExtractionKey string `json:"extractionKey,omitempty"`
	ReadStatus    string `json:"readStatus,omitempty"`
	BatchStart    bool   `json:"batchStart,omitempty"`

	Version    int64  `json:"version"`
	Checkpoint int    `json:"checkpoint"`
	EventAt    string `json:"eventAt,omitempty"`
	SourceID   string `json:"sourceId,omitempty"`
	Failed     bool   `json:"failed,omitempty"`
}

type SourceTimeRange struct {
	MinEventAt  string `json:"minEventAt,omitempty"`
	MaxEventAt  string `json:"maxEventAt,omitempty"`
	Compactions int    `json:"compactions,omitempty"`
}

func (p SourceProgress) Settled(version int64, checkpoint int) bool {
	return p.Version == version && (!p.Failed || p.Checkpoint >= checkpoint)
}

type TimelineState struct {
	Format            string                     `json:"format"`
	Mode              string                     `json:"mode,omitempty"`
	Watermark         int64                      `json:"watermark"`
	Pending           []PendingRecord            `json:"pending"`
	SourceProcessed   map[string]SourceProgress  `json:"sourceProcessed,omitempty"`
	SourceRanges      map[string]SourceTimeRange `json:"sourceRanges,omitempty"`
	SourceCheckpoints map[string]int             `json:"-"`
	SourceDirty       bool                       `json:"-"`
	Memory            TimelineMemory             `json:"memory"`
	Usage             safety.Usage               `json:"usage"`
	Calls             int                        `json:"calls"`
	Batches           int                        `json:"batches"`
	Failed            int                        `json:"failed"`
	ModelErrors       int                        `json:"modelErrors,omitempty"`
	FirstModelError   int64                      `json:"firstModelError,omitempty"`
	LinkErrors        int                        `json:"linkErrors,omitempty"`
	FirstLinkError    int64                      `json:"firstLinkError,omitempty"`
}

func EmptyTimelineState() TimelineState {
	return TimelineState{Format: TimelineFormat, Pending: []PendingRecord{}, Memory: TimelineMemory{
		Threads: []Thread{}, Events: []Event{}, Facts: map[string][]FactValue{}, FactOrder: []string{}, Directives: []Directive{},
	}}
}

func (s *TimelineState) Normalize() error {
	if s.Format != TimelineFormat {
		return fmt.Errorf("unsupported timelines format %q", s.Format)
	}
	m := &s.Memory
	if s.Pending == nil {
		s.Pending = []PendingRecord{}
	}
	if m.Threads == nil {
		m.Threads = []Thread{}
	}
	if m.Events == nil {
		m.Events = []Event{}
	}
	if m.Facts == nil {
		m.Facts = map[string][]FactValue{}
	}
	if m.FactOrder == nil {
		m.FactOrder = []string{}
	}
	if m.Directives == nil {
		m.Directives = []Directive{}
	}
	seen := map[string]bool{}
	for _, key := range m.FactOrder {
		if seen[key] || len(m.Facts[key]) == 0 {
			return errors.New("timelines fact order does not match its facts")
		}
		seen[key] = true
	}
	if len(seen) != len(m.Facts) {
		return errors.New("timelines fact order does not match its facts")
	}
	s.OrderByEvidence()
	return nil
}

func (s *TimelineState) CompleteSourceBatch(batch []PendingRecord, dropped bool) {
	for _, p := range batch {
		if p.SourceID == "" {
			continue
		}
		if s.SourceProcessed == nil {
			s.SourceProcessed = map[string]SourceProgress{}
		}
		s.SourceProcessed[p.ID] = SourceProgress{
			Version:    p.Version,
			Checkpoint: p.Checkpoint,
			EventAt:    p.EventAt,
			SourceID:   p.SourceID,
			Failed:     dropped,
		}
		if !dropped && p.EventAt != "" {
			if s.SourceRanges == nil {
				s.SourceRanges = map[string]SourceTimeRange{}
			}
			rng := s.SourceRanges[p.SourceID]
			if rng.MinEventAt == "" || CompareEventAt(p.EventAt, rng.MinEventAt) < 0 {
				rng.MinEventAt = p.EventAt
			}
			if rng.MaxEventAt == "" || CompareEventAt(p.EventAt, rng.MaxEventAt) > 0 {
				rng.MaxEventAt = p.EventAt
			}
			s.SourceRanges[p.SourceID] = rng
		}
	}
}

func (s *TimelineState) CompactRetroactiveOverlap(sourceID, incomingMinEventAt string) []string {
	if s == nil || sourceID == "" || incomingMinEventAt == "" || s.SourceRanges == nil {
		return nil
	}
	rng, ok := s.SourceRanges[sourceID]
	if !ok || rng.MaxEventAt == "" || CompareEventAt(incomingMinEventAt, rng.MaxEventAt) >= 0 {
		return nil
	}
	evictedSet := map[string]bool{}
	var evictedIDs []string
	var keptMin, keptMax string
	for recID, prog := range s.SourceProcessed {
		if prog.SourceID != sourceID {
			continue
		}
		if prog.EventAt != "" && CompareEventAt(prog.EventAt, incomingMinEventAt) >= 0 {
			evictedSet[recID] = true
			evictedIDs = append(evictedIDs, recID)
			delete(s.SourceProcessed, recID)
		} else if prog.EventAt != "" {
			if keptMin == "" || CompareEventAt(prog.EventAt, keptMin) < 0 {
				keptMin = prog.EventAt
			}
			if keptMax == "" || CompareEventAt(prog.EventAt, keptMax) > 0 {
				keptMax = prog.EventAt
			}
		}
	}
	if len(evictedIDs) == 0 {
		return nil
	}
	slices.Sort(evictedIDs)
	rng.MinEventAt = keptMin
	rng.MaxEventAt = keptMax
	rng.Compactions++
	s.SourceRanges[sourceID] = rng
	s.pruneTimelineMemoryForEvictedRecords(evictedSet)
	s.SourceDirty = true
	return evictedIDs
}

func (s *TimelineState) pruneTimelineMemoryForEvictedRecords(evictedSet map[string]bool) {
	retainNonEvicted := func(recs []string) ([]string, bool) {
		if len(recs) == 0 {
			return recs, true
		}
		kept := make([]string, 0, len(recs))
		for _, rid := range recs {
			if !evictedSet[rid] {
				kept = append(kept, rid)
			}
		}
		return kept, len(kept) > 0
	}

	keptEvents := []Event{}
	usedThreads := map[string]bool{}
	for _, ev := range s.Memory.Events {
		if recs, keep := retainNonEvicted(ev.Records); keep {
			ev.Records = recs
			keptEvents = append(keptEvents, ev)
			usedThreads[ev.Thread] = true
		}
	}
	s.Memory.Events = keptEvents

	keptThreads := []Thread{}
	for _, th := range s.Memory.Threads {
		if usedThreads[th.ID] {
			keptThreads = append(keptThreads, th)
		}
	}
	s.Memory.ReserveThreadIDs()
	s.Memory.Threads = keptThreads

	keptFactOrder := []string{}
	newFacts := map[string][]FactValue{}
	for _, key := range s.Memory.FactOrder {
		var keptVals []FactValue
		for _, fv := range s.Memory.Facts[key] {
			if recs, keep := retainNonEvicted(fv.Records); keep {
				fv.Records = recs
				keptVals = append(keptVals, fv)
			}
		}
		if len(keptVals) > 0 {
			keptFactOrder = append(keptFactOrder, key)
			newFacts[key] = keptVals
		}
	}
	s.Memory.Facts = newFacts
	s.Memory.FactOrder = keptFactOrder

	keptDirectives := []Directive{}
	for _, d := range s.Memory.Directives {
		if recs, keep := retainNonEvicted(d.Records); keep {
			d.Records = recs
			keptDirectives = append(keptDirectives, d)
		}
	}
	s.Memory.Directives = keptDirectives
}

func SourceBatchReady(pending []PendingRecord) bool {
	return slices.ContainsFunc(pending, func(p PendingRecord) bool { return p.SourceID != "" })
}

// PendingForTargets filters pending down to records belonging to targetSet
// while preserving their exact original relative order.
func PendingForTargets(pending []PendingRecord, targetSet map[string]bool) []PendingRecord {
	if len(targetSet) == 0 {
		return pending
	}
	out := make([]PendingRecord, 0, len(pending))
	for _, p := range pending {
		if p.SourceID != "" && targetSet[p.SourceID] {
			out = append(out, p)
		}
	}
	return out
}

// RemovePendingInPlace removes consumed records identified by (ID, Version, SourceID)
// from pending while preserving the relative order of all remaining records.
// For example, removing A1 from [A1, B1, A2, B2] strictly yields [B1, A2, B2].
func RemovePendingInPlace(pending []PendingRecord, consumed []PendingRecord) []PendingRecord {
	if len(consumed) == 0 {
		return pending
	}
	type pendingKey struct {
		id       string
		version  int64
		sourceID string
	}
	remCounts := make(map[pendingKey]int, len(consumed))
	for _, c := range consumed {
		remCounts[pendingKey{id: c.ID, version: c.Version, sourceID: c.SourceID}]++
	}
	out := make([]PendingRecord, 0, max(0, len(pending)-len(consumed)))
	for _, p := range pending {
		k := pendingKey{id: p.ID, version: p.Version, sourceID: p.SourceID}
		if remCounts[k] > 0 {
			remCounts[k]--
			continue
		}
		out = append(out, p)
	}
	return out
}

func MemorySize(m TimelineMemory) int {
	n := len(m.Events) + len(m.Directives)
	for _, v := range m.Facts {
		n += len(v)
	}
	return n
}

func EventThreads(m TimelineMemory) (ids []string, by map[string][]int) {
	ids, by = []string{}, map[string][]int{}
	for i, e := range m.Events {
		by[e.Thread] = append(by[e.Thread], i)
	}
	for _, t := range m.Threads {
		if len(by[t.ID]) > 0 {
			ids = append(ids, t.ID)
		}
	}
	return ids, by
}

const (
	LayerEmbedText  = 1500
	LayerEmbedBatch = 256
)

// DocumentVectors embeds texts in batches of LayerEmbedBatch (each cut to LayerEmbedText UTF-16 units).
// When persist is true, missing vectors are stored via DerivedVectors; otherwise EmbedDocuments is used.
func (s *Store) DocumentVectors(ctx context.Context, texts []string, cfg EmbeddingConfig, persist bool) ([][]float32, error) {
	out := [][]float32{}
	for start := 0; start < len(texts); start += LayerEmbedBatch {
		part := []string{}
		for _, text := range texts[start:min(start+LayerEmbedBatch, len(texts))] {
			part = append(part, safety.JSSlice(text, 0, LayerEmbedText))
		}
		var (
			values [][]float32
			err    error
		)
		if persist {
			values, err = s.DerivedVectors(ctx, part, cfg, true)
		} else {
			values, err = s.EmbedDocuments(ctx, part, cfg)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, values...)
	}
	return out, nil
}

// CachedDocumentVectors reads cached embeddings only (fill=false) for texts sliced
// to LayerEmbedText without triggering external /api/embed calls.
func (s *Store) CachedDocumentVectors(ctx context.Context, texts []string, cfg EmbeddingConfig) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += LayerEmbedBatch {
		part := make([]string, 0, LayerEmbedBatch)
		for _, text := range texts[start:min(start+LayerEmbedBatch, len(texts))] {
			part = append(part, safety.JSSlice(text, 0, LayerEmbedText))
		}
		values, err := s.DerivedVectors(ctx, part, cfg, false)
		if err != nil {
			return nil, err
		}
		out = append(out, values...)
	}
	return out, nil
}

// VisibleReferences reports whether refs is non-empty and every ref is in allowed.
func VisibleReferences(refs []string, allowed map[string]bool) bool {
	return len(refs) > 0 && !slices.ContainsFunc(refs, func(id string) bool { return !allowed[id] })
}

// VisibleTimelineMemory filters consolidated memory to entries whose source records are all allowed.
func VisibleTimelineMemory(m TimelineMemory, allowed map[string]bool) TimelineMemory {
	return ProjectTimelineMemory(m, allowed, false)
}

// ProjectTimelineMemory projects consolidated memory onto allowed record IDs.
func ProjectTimelineMemory(m TimelineMemory, allowed map[string]bool, rebaseTitles bool) TimelineMemory {
	changed := slices.ContainsFunc(m.Events, func(e Event) bool { return !VisibleReferences(e.Records, allowed) }) ||
		slices.ContainsFunc(m.Directives, func(d Directive) bool { return !VisibleReferences(d.Records, allowed) })
	for _, values := range m.Facts {
		changed = changed || slices.ContainsFunc(values, func(v FactValue) bool { return !VisibleReferences(v.Records, allowed) })
	}
	if !changed {
		return m
	}
	m.ReserveThreadIDs()
	out := TimelineMemory{ThreadSequence: m.ThreadSequence, Facts: map[string][]FactValue{}}
	threads := map[string]bool{}
	partial, titles := map[string]bool{}, map[string]string{}
	for _, e := range m.Events {
		if VisibleReferences(e.Records, allowed) {
			out.Events = append(out.Events, e)
			threads[e.Thread] = true
			if titles[e.Thread] == "" {
				titles[e.Thread] = safety.AuthorExcerpt(e.Text, 160)
			}
		} else {
			partial[e.Thread] = true
		}
	}
	for _, t := range m.Threads {
		if threads[t.ID] {
			if rebaseTitles && partial[t.ID] {
				t.Title = titles[t.ID]

			}
			out.Threads = append(out.Threads, t)
		}
	}
	for key, values := range m.Facts {
		for _, v := range values {
			if VisibleReferences(v.Records, allowed) {
				out.Facts[key] = append(out.Facts[key], v)
			}
		}
	}
	for _, key := range m.FactOrder {
		if len(out.Facts[key]) > 0 {
			out.FactOrder = append(out.FactOrder, key)
		}
	}
	for _, d := range m.Directives {
		if VisibleReferences(d.Records, allowed) {
			out.Directives = append(out.Directives, d)
		}
	}
	return out
}

// VisibleSourceHeads returns the heads at revision in scope and the allowed-ID map.
func VisibleSourceHeads(ctx context.Context, s *Store, overlay *Overlay, revision string, scope Scope) ([]Head, map[string]bool, error) {
	return VisibleSourceHeadsWithState(ctx, s, overlay, revision, scope, nil)
}

// VisibleSourceHeadsWithState returns the heads at revision in scope and the allowed-ID map,
// reusing state when already loaded by the caller so LoadTimelines is not decoded multiple times per search.
func VisibleSourceHeadsWithState(ctx context.Context, s *Store, overlay *Overlay, revision string, scope Scope, state *TimelineState) ([]Head, map[string]bool, error) {
	_, heads, err := s.Heads(ctx, revision, scope)
	if err != nil {
		return nil, nil, err
	}
	latestRevision, latest, err := s.Heads(ctx, "", scope)
	if err != nil {
		return nil, nil, err
	}
	versions := map[string]int64{}
	for _, h := range latest {
		versions[h.ID] = h.Version
	}
	allowed := map[string]bool{}
	if state == nil {
		loaded, _, err := overlay.LoadTimelines(ctx, scope)
		if err != nil {
			return nil, nil, err
		}
		state = &loaded
	}
	for _, h := range heads {
		allowed[h.ID] = latestRevision == revision || versions[h.ID] == h.Version
		if progress, tracked := state.SourceProcessed[h.ID]; tracked && (progress.Version != h.Version || progress.Failed) {
			allowed[h.ID] = false
		}
	}
	return heads, allowed, nil
}
