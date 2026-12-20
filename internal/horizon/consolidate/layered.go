package consolidate

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

type foldJob struct {
	deferLinks                    bool
	allowConservativeOnLinkOutage bool
	answered                      atomic.Bool
}

type foldJobKey struct{}

func withFoldJob(ctx context.Context, job *foldJob) context.Context {
	return context.WithValue(ctx, foldJobKey{}, job)
}

func foldJobOf(ctx context.Context) *foldJob {
	job, _ := ctx.Value(foldJobKey{}).(*foldJob)
	return job
}

func (j *foldJob) defersLinks() bool {
	return j != nil && j.deferLinks && !j.allowConservativeOnLinkOutage
}

func (j *foldJob) allowsConservative() bool {
	return j != nil && j.allowConservativeOnLinkOutage
}

func (j *foldJob) answer() {
	if j != nil {
		j.answered.Store(true)
	}
}

func (j *foldJob) counts(ctx context.Context, err error) bool {
	return countedError(ctx, err) || j.timedOut(ctx, err) && j.answered.Load()
}

func (j *foldJob) mayCount(ctx context.Context, err error) bool {
	return countedError(ctx, err) || j.timedOut(ctx, err)
}

func (j *foldJob) timedOut(ctx context.Context, err error) bool {
	return j != nil && errors.Is(err, llm.ErrAttemptTimeout) && ctx.Err() == nil &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func batchPrimarySourceID(batch []store.PendingRecord) string {
	for _, r := range batch {
		if r.SourceID != "" {
			return r.SourceID
		}
	}
	return ""
}

func modelSignature(model llm.Completer) string {
	if model == nil {
		return "default"
	}
	if named, ok := model.(interface{ Name() string }); ok {
		return named.Name()
	}
	return fmt.Sprintf("%T", model)
}

func (e *Engine) foldLayered(ctx context.Context, model llm.Completer, req ConsolidateRequest, state *store.TimelineState, token *string, flush bool, dirty *bool, result *ConsolidateResult, targetSet map[string]bool) (foldErr, err error) {
	settings := e.Config
	eligible := store.PendingForTargets(state.Pending, targetSet)
	if req.Managed != nil {
		aliases, err := applyMaintenance(state, eligible, req.Managed)
		if err != nil {
			return nil, err
		}
		*dirty = true
		result.ManagedThreads = aliases
		result.Folded++
		return nil, nil
	}
	batches, err := e.planExtractions(ctx, model, eligible, settings.BatchCharacters, req.MaxBatches, flush)
	if err != nil {
		return nil, err
	}
	if len(batches) == 0 {
		return nil, nil
	}
	*dirty = true
	extractStart := time.Now()
	run, keys := e.extractBatches(ctx, model, *state, batches, settings.Parallel)
	defer run.stop()
	metered := 0
	meter := func(x *extraction) {
		state.Calls += x.state.Calls
		result.ExtractCalls += x.state.Calls
		state.Usage.Add(x.state.Usage)
		result.Usage.Add(x.result.Usage)
		result.ModelMS += x.result.ModelMS
		if x.reused {
			result.ExtractionsReused++
		}
		metered++
	}
	link := e.newLinker()
	linked := 0
	var extractErr error
	for i := 0; i < len(batches); {
		end := turnGroupEnd(batches, i)
		waitStart := time.Now()
		for j := i; j < end; j++ {
			part := run.wait(j)
			meter(part)
			if part.err != nil {
				foldErr, extractErr = part.err, part.err
				break
			}
		}
		if result.Timings != nil {
			result.Timings.ExtractMS += float64(time.Since(waitStart).Microseconds()) / 1000
		}
		if extractErr != nil {
			break
		}
		x, batch, parts := joinTurn(run.out[i:end], batches[i:end])
		linkStart := time.Now()
		memory, counts, err := link.linkParts(ctx, state, x.state.Memory, result, parts)
		if result.Timings != nil {
			result.Timings.LinkMS += float64(time.Since(linkStart).Microseconds()) / 1000
		}
		if err != nil {
			var counted bool
			if foldErr, counted = linkStopped(ctx, err, result); counted {
				e.countFailure(&state.LinkErrors, &state.FirstLinkError)
			}
			break
		}
		// Stage the linked batch on a copy of *state so a canceled or failed
		// SaveTimelinesAndEnqueueBackfills never leaves uncommitted memory or
		// SourceProcessed mutations in *state for outer cleanup to persist without outbox rows.
		candidate := *state
		candidate.Pending = slices.Clone(state.Pending)
		candidate.SourceProcessed = maps.Clone(state.SourceProcessed)
		candidate.SourceRanges = maps.Clone(state.SourceRanges)
		candidateResult := *result
		applyLinked(&candidate, memory, x, counts, batch, targetSet, &candidateResult)
		for j := i; j < end; j++ {
			for _, p := range batches[j] {
				if p.Span == nil || p.SourceID == "" {
					continue
				}
				prog := candidate.SourceProcessed[p.ID]
				if prog.Failed {
					prog.ReadStatus = "failed"
				} else {
					prog.ExtractionKey = keys[j]
					prog.ReadStatus = "extracted"
				}
				candidate.SourceProcessed[p.ID] = prog
			}
		}

		var pendingBackfills []store.LinkBackfillRecord
		if counts.Fallback && e.Store != nil && i < len(keys) {
			pendingBackfills = append(pendingBackfills, store.LinkBackfillRecord{
				ExtractionKey:   strings.Join(keys[i:end], "/"),
				SourceID:        batchPrimarySourceID(batch),
				RecordsJSON:     store.MarshalBatchRecordsJSON(batch),
				BatchMemoryJSON: store.MarshalBatchRecordsJSON(x.state.Memory),
				Status:          "pending",
				Reason:          "jev_conservative_fallback",
			})
		}
		saveStart := time.Now()
		var saved string
		if err = candidate.BindIdentities(req.Scope, *token); err == nil {
			saved, err = e.Overlay.SaveTimelinesAndEnqueueBackfills(ctx, e.Store, req.Scope, *token, candidate, pendingBackfills)
		}
		if result.Timings != nil {
			result.Timings.SaveMS += float64(time.Since(saveStart).Microseconds()) / 1000
		}
		if err != nil {
			if ctx.Err() != nil {
				foldErr = err
				break
			}
			if value := run.stop(); value != nil {
				panic(value)
			}
			return nil, err
		}
		*state = candidate
		*result = candidateResult
		linked = end
		i = end
		if len(pendingBackfills) > 0 {
			result.BackfillsQueued += len(pendingBackfills)
		}
		*token, *dirty = saved, false
	}
	_ = extractStart
	keep := keys != nil && foldErr != nil && !errors.Is(extractErr, llm.ErrStepAborted)
	if keep {
		run.drain()
	}
	if value := run.stop(); value != nil {
		panic(value)
	}
	for i := metered; i < len(batches); i++ {
		meter(&run.out[i])
	}
	if extractErr != nil {
		e.countError(ctx, state, extractErr)
	}
	if keep {
		e.keepExtractions(run, keys, linked)
	}
	if foldErr != nil {
		*dirty = true
	}
	return foldErr, nil
}

func layeredBatches(pending []store.PendingRecord, chars, max int, flush bool) [][]store.PendingRecord {
	batches := [][]store.PendingRecord{}
	for len(batches) < max {
		batch := nextBatch(pending, chars, flush)
		if batch == nil {
			break
		}
		batches, pending = append(batches, batch), pending[len(batch):]
	}
	return batches
}

func applyLinked(s *store.TimelineState, memory store.TimelineMemory, x *extraction, counts linkCounts, batch []store.PendingRecord, targetSet map[string]bool, result *ConsolidateResult) {
	s.Memory = memory
	s.CompleteSourceBatch(batch, len(x.result.Drops) > 0)
	s.OrderByEvidence()
	if len(batch) > 0 && batch[0].SourceID != "" && len(x.result.Drops) == 0 {
		p := s.SourceProcessed[batch[0].ID]
		p.BatchStart = true
		s.SourceProcessed[batch[0].ID] = p
	}
	s.Batches += x.state.Batches
	s.Failed += x.state.Failed
	for _, d := range x.result.Drops {
		result.drop(d.Records, d.Reason)
	}
	result.addLinks(counts)
	if len(targetSet) == 0 && batch[0].Span == nil {
		s.Pending = s.Pending[len(batch):]
	} else {
		s.Pending = store.RemovePendingInPlace(s.Pending, batch)
	}
	s.ModelErrors, s.FirstModelError = 0, 0
	s.LinkErrors, s.FirstLinkError = 0, 0
	result.Folded++
}

func linkStopped(ctx context.Context, err error, result *ConsolidateResult) (error, bool) {
	if ctx.Err() != nil {
		return err, false
	}
	result.Deferred++
	if outageError(err) {
		return fmt.Errorf("%w: %w", ErrLinkDeferred, err), false
	}
	return fmt.Errorf("linking failed: %w", err), countedError(ctx, err)
}

func outageError(err error) bool {
	return errors.Is(err, llm.ErrModelUnavailable) || errors.Is(err, llm.ErrBudgetCap)
}

func (e *Engine) keepExtractions(run *extractionRun, keys []string, linked int) {
	for i := len(keys) - 1; i >= linked; i-- {
		if run.extracted(i) {
			e.extractions.put(keys[i], run.out[i].unmetered())
		}
	}
}

type extraction struct {
	state  store.TimelineState
	result ConsolidateResult
	reused bool
	err    error
}

type durableExtractionPayload struct {
	Memory  store.TimelineMemory `json:"memory"`
	Batches int                  `json:"batches"`
	Failed  int                  `json:"failed"`
	Drops   []ConsolidateDrop    `json:"drops,omitempty"`
}

func (x extraction) unmetered() extraction {
	x.state.Calls, x.state.Usage = 0, safety.Usage{}
	x.result.Usage, x.result.ModelMS = safety.Usage{}, 0
	return x
}

type extractionRun struct {
	out      []extraction
	done     []chan struct{}
	cancels  []context.CancelFunc
	mu       sync.Mutex
	next     int
	failed   int
	halted   bool
	panicked any
	work     sync.WaitGroup
	once     sync.Once
}

var errExtractionPanic = errors.New("extraction panicked")

func (e *Engine) batchSpec(spec foldSpec, batch []store.PendingRecord) foldSpec {
	if len(batch) > 0 && batch[0].Span != nil && e.roleReading().sessionFull {
		spec.system = e.prompts().Text("consolidation.instructions", "cut", "")
	}
	return spec
}

// A late insertion can land inside a successfully extracted but unlinked
// batch. Restore that exact batch before packing the newly arrived records.
func (e *Engine) planExtractions(ctx context.Context, model llm.Completer, pending []store.PendingRecord, chars, limit int, flush bool) ([][]store.PendingRecord, error) {
	if e.Store == nil {
		return layeredBatches(pending, chars, limit, flush), nil
	}
	groups, err := e.Store.ExtractionGroups(ctx, pending)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return layeredBatches(pending, chars, limit, flush), nil
	}
	cached := map[string][]store.PendingRecord{}
	spec := e.extractionFold()
	for key, group := range groups {
		if key != extractionKeyWithModel(e.batchSpec(spec, group), modelSignature(model), false, group) {
			continue
		}
		for _, p := range group {
			cached[p.ID] = group
		}
	}
	if len(cached) == 0 {
		return layeredBatches(pending, chars, limit, flush), nil
	}
	var batches [][]store.PendingRecord
	var fresh []store.PendingRecord
	for _, p := range pending {
		if group, hit := cached[p.ID]; hit {
			if group == nil {
				continue
			}
			batches = append(batches, layeredBatches(fresh, chars, limit-len(batches), true)...)
			if len(batches) == limit {
				return batches, nil
			}
			batches = append(batches, group)
			if len(batches) == limit {
				return batches, nil
			}
			for _, r := range group {
				cached[r.ID] = nil
			}
			fresh = nil
		} else {
			fresh = append(fresh, p)
		}
	}
	return append(batches, layeredBatches(fresh, chars, limit-len(batches), flush)...), nil
}

func (e *Engine) extractBatches(ctx context.Context, model llm.Completer, head store.TimelineState, batches [][]store.PendingRecord, parallel int) (run *extractionRun, keys []string) {
	dropping, spec := e.dropDue(head), e.extractionFold()
	mSig := modelSignature(model)
	specs := make([]foldSpec, len(batches))
	keys = make([]string, len(batches))
	for i, batch := range batches {
		specs[i] = e.batchSpec(spec, batch)
		keys[i] = extractionKeyWithModel(specs[i], mSig, i == 0 && dropping, batch)
	}
	return startExtractions(ctx, len(batches), parallel, func(ctx context.Context, i int, x *extraction) error {
		spec := specs[i]
		key := keys[i]
		if kept, ok := e.extractions.take(key); ok {
			*x = kept
			x.reused = true
			return nil
		}
		if e.Store != nil {
			if rec, found, lErr := e.Store.LoadExtraction(ctx, key); lErr == nil && found {
				var dp durableExtractionPayload
				if json.Unmarshal([]byte(rec.PayloadJSON), &dp) == nil {
					x.state = store.TimelineState{
						Memory:  dp.Memory,
						Batches: dp.Batches,
						Failed:  dp.Failed,
					}
					x.result = ConsolidateResult{Drops: dp.Drops}
					for _, d := range dp.Drops {
						x.result.Dropped += d.Records
					}
					x.reused = true
					return nil
				}
			}
		}
		x.state = store.TimelineState{Memory: store.EmptyTimelineState().Memory, ModelErrors: head.ModelErrors, FirstModelError: head.FirstModelError}
		var err error
		if i == 0 && dropping {
			err = e.foldDropping(ctx, model, spec, &x.state, batches[i], &x.result)
		} else {
			err = e.foldTimelines(ctx, model, spec, &x.state, batches[i], true, &x.result)
		}
		if err == nil && len(x.result.Drops) == 0 && x.state.Failed == 0 {
			unm := x.unmetered()
			e.extractions.put(key, unm)
			if e.Store != nil {
				dp := durableExtractionPayload{
					Memory:  unm.state.Memory,
					Batches: unm.state.Batches,
					Failed:  unm.state.Failed,
				}
				if rawDP, mErr := json.Marshal(dp); mErr == nil {
					var spanIDs []string
					if batches[i][0].Span != nil {
						for _, p := range batches[i] {
							spanIDs = append(spanIDs, p.ID)
						}
					}
					saveErr := e.Store.SaveExtraction(context.WithoutCancel(ctx), store.DurableExtraction{
						SpanIDs:     spanIDs,
						CacheKey:    key,
						SourceID:    batchPrimarySourceID(batches[i]),
						ModelSig:    mSig,
						RecordsJSON: store.MarshalBatchRecordsJSON(batches[i]),
						PayloadJSON: string(rawDP),
					})
					if saveErr != nil && len(spanIDs) > 0 {
						return saveErr
					}
				}
			}
		}
		return err
	}), keys
}

func (e *Engine) extractionFold() foldSpec {
	texts := e.prompts()
	heading := texts.Text("consolidation.records.heading")
	return foldSpec{system: texts.Text("consolidation.instructions", "cut", e.roleReading().CutShort(texts)),
		prompt:   func(_ store.TimelineMemory, batch []store.PendingRecord) string { return batchSection(heading, batch) },
		entities: true, untitled: texts.Text("consolidation.thread.untitled")}
}

func shouldAbortSiblingExtractions(err error) bool {
	return errors.Is(err, llm.ErrBudgetCap) ||
		errors.Is(err, llm.ErrStepAborted) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func startExtractions(ctx context.Context, n, parallel int, extract func(ctx context.Context, i int, x *extraction) error) *extractionRun {
	if parallel < 1 {
		parallel = 1
	}
	run := &extractionRun{out: make([]extraction, n), done: make([]chan struct{}, n), cancels: make([]context.CancelFunc, n), failed: n}
	contexts := make([]context.Context, n)
	for i := range n {
		run.done[i] = make(chan struct{})
		contexts[i], run.cancels[i] = context.WithCancel(ctx)
	}
	for range min(parallel, n) {
		run.work.Add(1)
		go func() {
			defer run.work.Done()
			for {
				run.mu.Lock()
				i := run.next
				if i >= run.failed || run.halted {
					run.mu.Unlock()
					return
				}
				run.next++
				run.mu.Unlock()
				x := &run.out[i]
				x.err = run.guard(func() error { return extract(contexts[i], i, x) })
				if x.err != nil && shouldAbortSiblingExtractions(x.err) {
					run.mu.Lock()
					if i < run.failed {
						run.failed = i
						for _, cancel := range run.cancels[i+1:] {
							cancel()
						}
					}
					run.mu.Unlock()
				}
				close(run.done[i])
			}
		}()
	}
	return run
}

func (r *extractionRun) guard(f func() error) (err error) {
	defer func() {
		if value := recover(); value != nil {
			r.mu.Lock()
			if r.panicked == nil {
				r.panicked = fmt.Sprintf("%v\n%s", value, debug.Stack())
			}
			r.mu.Unlock()
			err = errExtractionPanic
		}
	}()
	return f()
}

func (r *extractionRun) wait(i int) *extraction {
	<-r.done[i]
	return &r.out[i]
}

func (r *extractionRun) drain() {
	r.halt()
	r.work.Wait()
}

func (r *extractionRun) halt() {
	r.mu.Lock()
	r.halted = true
	r.mu.Unlock()
}

func (r *extractionRun) extracted(i int) bool {
	select {
	case <-r.done[i]:
		return r.out[i].err == nil
	default:
		return false
	}
}

func (r *extractionRun) stop() any {
	r.once.Do(func() {
		for _, cancel := range r.cancels {
			cancel()
		}
		r.work.Wait()
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.panicked
}

const extractionCacheSize = 256

type extractionCache struct {
	mu      sync.Mutex
	order   *list.List
	entries map[string]*list.Element
}

type keptExtraction struct {
	key string
	x   extraction
}

func (c *extractionCache) take(key string) (extraction, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return extraction{}, false
	}
	c.order.Remove(e)
	delete(c.entries, key)
	return e.Value.(*keptExtraction).x, true
}

func (c *extractionCache) put(key string, x extraction) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.order, c.entries = list.New(), map[string]*list.Element{}
	}
	if e, ok := c.entries[key]; ok {
		c.order.Remove(e)
	}
	c.entries[key] = c.order.PushFront(&keptExtraction{key: key, x: x})
	for c.order.Len() > extractionCacheSize {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*keptExtraction).key)
	}
}

func extractionKey(spec foldSpec, dropping bool, batch []store.PendingRecord) string {
	return extractionKeyWithModel(spec, "", dropping, batch)
}

func extractionKeyWithModel(spec foldSpec, modelSig string, dropping bool, batch []store.PendingRecord) string {
	// Checkpoints are mutable queue positions. They never enter the model
	// evidence or the cached extraction. Completion still uses the live batch.
	batch = slices.Clone(batch)
	for i := range batch {
		batch[i].Checkpoint = 0
		batch[i].BatchStart = false
	}
	raw, _ := json.Marshal(struct {
		ModelSig string                `json:"modelSig,omitempty"`
		System   string                `json:"system"`
		Prompt   string                `json:"prompt"`
		Untitled string                `json:"untitled"`
		Dropping bool                  `json:"dropping"`
		Records  []store.PendingRecord `json:"records"`
	}{modelSig, spec.system, spec.prompt(store.TimelineMemory{}, batch), spec.untitled, dropping, batch})
	return safety.SHA256Hex(string(raw))
}
