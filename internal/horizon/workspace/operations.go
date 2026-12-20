package workspace

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	hzsafety "github.com/mnemon-dev/mnemon/internal/horizon/safety"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
	hzview "github.com/mnemon-dev/mnemon/internal/horizon/view"
)

type opRunnerKey struct{}
type stepKindOverrideKey struct{}
type deciderStepKindOverrideKey struct{}

type opUnknownError struct {
	OpID   string
	Status hzstore.OperationStatus
}

func (e *opUnknownError) Error() string {
	return "Operation entered unknown billing state; inspect settledWatermarks and issue a new opId to continue"
}

type opFailedReplayError struct {
	OpID   string
	Status hzstore.OperationStatus
}

func (e *opFailedReplayError) Error() string {
	if e.Status.Error != "" {
		return e.Status.Error
	}
	return "Operation previously failed"
}

type opSucceededMissingResultError struct {
	OpID   string
	Status hzstore.OperationStatus
}

func (e *opSucceededMissingResultError) Error() string {
	return "Operation previously succeeded but its stored result payload is missing; issue a new opId to re-run"
}

type opAmbiguousError struct {
	OpID         string
	Operation    hzstore.OperationStatus
	WriteReceipt hzstore.WriteReceipt
}

func (e *opAmbiguousError) Error() string {
	return "opId refers to distinct legacy records in operations and write_receipts; inspect both records"
}

type opSecurityFenceError struct {
	OpID          string
	ResultVersion string
	Reason        string
	Message       string
}

func (e *opSecurityFenceError) Error() string {
	if e != nil && e.Message != "" {
		return e.Message
	}
	return "Cached operation result can no longer be delivered under current delivery rules"
}

func opSecurityFenceFromErr(opID, resultVersion string, err error) error {
	if err == nil {
		return nil
	}
	var existing *opSecurityFenceError
	if errors.As(err, &existing) {
		return existing
	}
	var stale *hzview.ViewStaleError
	if errors.As(err, &stale) {
		return &opSecurityFenceError{
			OpID:          opID,
			ResultVersion: resultVersion,
			Reason:        stale.Reason,
			Message:       stale.Error(),
		}
	}
	if errors.Is(err, hzview.ErrViewStale) {
		return &opSecurityFenceError{
			OpID:          opID,
			ResultVersion: resultVersion,
			Reason:        "source_replaced",
			Message:       err.Error(),
		}
	}
	return err
}

func redactReasonFromPayload(raw []byte) (string, bool) {
	var env hzstore.RedactedResultEnvelope
	if json.Unmarshal(raw, &env) != nil || !env.Redacted {
		return "", false
	}
	if env.Reason == "" {
		return "redacted", true
	}
	return env.Reason, true
}

type opRunner struct {
	opID  string
	store *hzstore.Store

	mu         sync.Mutex
	nextIdx    int
	aborted    bool
	unknown    bool
	watermarks map[string]string
}

func newOpRunner(opID string, store *hzstore.Store, seed map[string]string) *opRunner {
	wm := map[string]string{}
	for k, v := range seed {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			wm[k] = v
		}
	}
	return &opRunner{
		opID:       opID,
		store:      store,
		watermarks: wm,
	}
}

func withOpRunner(ctx context.Context, r *opRunner) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, opRunnerKey{}, r)
}

func opRunnerFromContext(ctx context.Context) *opRunner {
	r, _ := ctx.Value(opRunnerKey{}).(*opRunner)
	return r
}

func withStepKindOverride(ctx context.Context, kind string) context.Context {
	return context.WithValue(ctx, stepKindOverrideKey{}, kind)
}

func stepKindOverrideFromContext(ctx context.Context) string {
	k, _ := ctx.Value(stepKindOverrideKey{}).(string)
	return k
}

func withDeciderStepKindOverride(ctx context.Context, kind string) context.Context {
	return context.WithValue(ctx, deciderStepKindOverrideKey{}, kind)
}

func deciderStepKindOverrideFromContext(ctx context.Context) string {
	k, _ := ctx.Value(deciderStepKindOverrideKey{}).(string)
	return k
}

func (r *opRunner) nextStepIndex() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := r.nextIdx
	r.nextIdx++
	return idx
}

func (r *opRunner) markAborted() {
	r.mu.Lock()
	r.aborted = true
	r.mu.Unlock()
}

func (r *opRunner) isAborted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.aborted
}

func (r *opRunner) markUnknown() {
	r.mu.Lock()
	r.unknown = true
	r.mu.Unlock()
}

func (r *opRunner) isUnknown() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unknown
}

func (r *opRunner) watermarksClone() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.watermarks) == 0 {
		return nil
	}
	return maps.Clone(r.watermarks)
}

func (r *opRunner) recordSettledWatermarks(ctx context.Context, updates map[string]string) error {
	if len(updates) == 0 {
		return nil
	}
	r.mu.Lock()
	changed := false
	for k, v := range updates {
		if v != "" && r.watermarks[k] != v {
			r.watermarks[k] = v
			changed = true
		}
	}
	snapshot := maps.Clone(r.watermarks)
	r.mu.Unlock()
	if !changed {
		return nil
	}
	return r.store.UpdateSettledWatermarks(context.WithoutCancel(ctx), r.opID, snapshot)
}

type opStepCompleter struct {
	srv      *Server
	role     string
	stepKind string
	inner    hzllm.Completer
}

func (c *opStepCompleter) Complete(ctx context.Context, system, user string) (string, hzsafety.Usage, error) {
	runner := opRunnerFromContext(ctx)
	if runner == nil {
		return c.inner.Complete(ctx, system, user)
	}
	return c.runComplete(ctx, runner, func(stepCtx context.Context) (string, hzsafety.Usage, error) {
		return c.inner.Complete(stepCtx, system, user)
	})
}

func (c *opStepCompleter) runComplete(
	ctx context.Context,
	runner *opRunner,
	fn func(stepCtx context.Context) (string, hzsafety.Usage, error),
) (string, hzsafety.Usage, error) {
	stepKind := c.stepKind
	if override := stepKindOverrideFromContext(ctx); override != "" {
		stepKind = hzstore.NormalizeStepKind(override)
	}
	budgetKind := c.srv.roleBudgetKind(c.role)
	var out string
	var usage hzsafety.Usage
	err := c.srv.runMeteredStep(ctx, runner, stepKind, budgetKind, budgetKind, "complete", func(stepCtx context.Context) (hzsafety.Usage, error) {
		var callErr error
		out, usage, callErr = fn(stepCtx)
		return usage, callErr
	})
	return out, usage, err
}

type opStepCompleterFull struct {
	opStepCompleter
}

func (c *opStepCompleterFull) CompleteWith(ctx context.Context, system, prompt string, maxTokens int) (string, hzsafety.Usage, error) {
	cw := c.inner.(hzllm.CompleterWithMax)
	runner := opRunnerFromContext(ctx)
	if runner == nil {
		return cw.CompleteWith(ctx, system, prompt, maxTokens)
	}
	return c.runComplete(ctx, runner, func(stepCtx context.Context) (string, hzsafety.Usage, error) {
		return cw.CompleteWith(stepCtx, system, prompt, maxTokens)
	})
}

func (c *opStepCompleterFull) CompleteJSON(ctx context.Context, system, prompt string) (string, hzsafety.Usage, error) {
	if jc, ok := c.inner.(hzllm.JSONCompleter); ok {
		runner := opRunnerFromContext(ctx)
		if runner == nil {
			return jc.CompleteJSON(ctx, system, prompt)
		}
		return c.runComplete(ctx, runner, func(stepCtx context.Context) (string, hzsafety.Usage, error) {
			return jc.CompleteJSON(stepCtx, system, prompt)
		})
	}
	return c.Complete(ctx, system, prompt)
}

func wrapStepCompleter(srv *Server, role, stepKind string, inner hzllm.Completer) hzllm.Completer {
	base := opStepCompleter{srv: srv, role: role, stepKind: stepKind, inner: inner}
	if _, ok := inner.(hzllm.CompleterWithMax); ok {
		return &opStepCompleterFull{opStepCompleter: base}
	}
	return &base
}

type opStepDecider struct {
	srv   *Server
	inner hzllm.Decider
}

func (d *opStepDecider) MaxQuestions() int {
	if mq, ok := d.inner.(interface{ MaxQuestions() int }); ok {
		return mq.MaxQuestions()
	}
	return 128
}

func (d *opStepDecider) Decide(ctx context.Context, spec any, questions map[string]hzllm.Question) (map[string]float64, hzsafety.Usage, error) {
	runner := opRunnerFromContext(ctx)
	if runner == nil {
		return d.inner.Decide(ctx, spec, questions)
	}
	stepKind := "judge"
	if override := deciderStepKindOverrideFromContext(ctx); override != "" {
		stepKind = hzstore.NormalizeStepKind(override)
	}
	budgetKind := d.srv.roleBudgetKind("jev")
	var out map[string]float64
	var usage hzsafety.Usage
	err := d.srv.runMeteredStep(ctx, runner, stepKind, budgetKind, budgetKind, "decide", func(stepCtx context.Context) (hzsafety.Usage, error) {
		var callErr error
		out, usage, callErr = d.inner.Decide(stepCtx, spec, questions)
		return usage, callErr
	})
	return out, usage, err
}

func (s *Server) agentModels() hzllm.Models {
	m := s.models
	if m.Judge == nil {
		if d, ok := m.Planner.(hzllm.Decider); ok && d != nil {
			m.Judge = d
		} else if d, ok := m.Consolidator.(hzllm.Decider); ok && d != nil {
			m.Judge = d
		}
	}
	if m.Planner == nil && m.Consolidator != nil {
		m.Planner = m.Consolidator
	}
	if m.Planner != nil {
		m.Planner = wrapStepCompleter(s, hzllm.RolePlanner, "plan", m.Planner)
	}
	if m.Consolidator != nil {
		m.Consolidator = wrapStepCompleter(s, hzllm.RoleConsolidator, "consolidate", m.Consolidator)
	}
	if m.Judge != nil {
		m.Judge = &opStepDecider{srv: s, inner: m.Judge}
	}
	return m
}

func (s *Server) roleBudgetKind(role string) string {
	switch role {
	case "embed":
		return "local"
	case "jev", "judge", "consolidate_cross_link":
		if s.config.MemoryConfig.Judge != nil && s.config.MemoryConfig.Judge.Kind != "" {
			return s.config.MemoryConfig.Judge.Kind
		}
		if s.config.MemoryConfig.Consolidator != nil && s.config.MemoryConfig.Consolidator.Kind != "" && s.config.MemoryConfig.Judge == nil {
			return s.config.MemoryConfig.Consolidator.Kind
		}
		return "jev"
	case hzllm.RoleConsolidator:
		if s.config.MemoryConfig.Consolidator != nil && s.config.MemoryConfig.Consolidator.Kind != "" {
			return s.config.MemoryConfig.Consolidator.Kind
		}
		fallthrough
	default:
		if s.config.MemoryConfig.Planner != nil && s.config.MemoryConfig.Planner.Kind != "" {
			return s.config.MemoryConfig.Planner.Kind
		}
		return "deepseek"
	}
}

func (s *Server) runMeteredStep(
	ctx context.Context,
	runner *opRunner,
	stepKind, budgetKind, providerKind, callType string,
	call func(stepCtx context.Context) (hzsafety.Usage, error),
) error {
	idx := runner.nextStepIndex()
	hold, err := s.budget.ReserveHold(ctx, budgetKind, fmt.Sprintf("%s:%d", runner.opID, idx), 0)
	if err != nil {
		return err
	}
	step := hzstore.OperationStep{
		Index:        idx,
		Kind:         stepKind,
		ProviderKind: providerKind,
		CallType:     callType,
		State:        hzstore.StepStatePrepared,
		ReservedCost: hold.Reserved,
		Currency:     hold.Currency,
		BudgetHoldID: hold.HoldID,
	}
	if err := runner.store.PrepareOperationStep(context.WithoutCancel(ctx), runner.opID, step); err != nil {
		_ = s.budget.ReleaseHold(context.WithoutCancel(ctx), hold)
		return err
	}
	if s.config.StepHook != nil {
		if hookErr := s.config.StepHook(ctx, runner.opID, step); hookErr != nil {
			if errors.Is(hookErr, hzllm.ErrStepAborted) {
				// Leave ops_steps in 'prepared' and budget.db hold intact so recovery
				// transitions the step and parent operation to 'unknown' with full liability.
				runner.markAborted()
				return hookErr
			}
			_ = s.budget.ReleaseHold(context.WithoutCancel(ctx), hold)
			_ = runner.store.FailOperationStep(context.WithoutCancel(ctx), runner.opID, idx, false)
			return hookErr
		}
	}

	stepCtx := hzllm.WithStepHold(ctx, hold)
	usage, callErr := call(stepCtx)
	if callErr != nil {
		if errors.Is(callErr, hzllm.ErrStepAborted) {
			runner.markAborted()
			return callErr
		}
		handled, released, unknown, settledCost := hold.Resolution()
		totalReserved := hold.TotalReserved()
		ledgerHoldID := hold.LedgerHoldID()
		switch {
		case unknown:
			runner.markUnknown()
			_ = runner.store.FailOperationStepWithLedger(context.WithoutCancel(ctx), runner.opID, idx, true, settledCost, totalReserved, ledgerHoldID)
		case handled && !released:
			_ = runner.store.FailOperationStepWithLedger(context.WithoutCancel(ctx), runner.opID, idx, false, settledCost, totalReserved, ledgerHoldID)
		default:
			_ = s.budget.ReleaseHold(context.WithoutCancel(ctx), hold)
			_ = runner.store.FailOperationStepWithLedger(context.WithoutCancel(ctx), runner.opID, idx, false, 0, totalReserved, ledgerHoldID)
		}
		return callErr
	}

	settledCost, err := s.budget.SettleHold(context.WithoutCancel(ctx), hold, usage)
	if err != nil {
		runner.markUnknown()
		_ = runner.store.FailOperationStepWithLedger(context.WithoutCancel(ctx), runner.opID, idx, true, hold.TotalReserved(), hold.TotalReserved(), hold.LedgerHoldID())
		return err
	}
	currency := hold.Currency
	if currency == "" {
		if usage.CNY > 0 {
			currency = "CNY"
		} else if usage.USD > 0 {
			currency = "USD"
		}
	}
	return runner.store.SettleOperationStepWithLedger(context.WithoutCancel(ctx), runner.opID, idx, settledCost, hold.TotalReserved(), hold.LedgerHoldID(), currency, "", nil)
}

type opFlight struct {
	userKey       string
	opID          string
	encodedDigest string
	done          chan struct{}
	resultJSON    []byte
	status        hzstore.OperationStatus
	err           error
}

func canonicalRequestDigest(payload any) string {
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *Server) activeTenantOpIDs(userKey string) map[string]bool {
	return s.activeTenantOpIDsExcept(userKey, "")
}

func (s *Server) activeTenantOpIDsExcept(userKey, excludeOpID string) map[string]bool {
	s.opsMu.Lock()
	defer s.opsMu.Unlock()
	if len(s.activeOps) == 0 {
		return nil
	}
	out := map[string]bool{}
	prefix := userKey + "\x00"
	for k, f := range s.activeOps {
		if strings.HasPrefix(k, prefix) && f.opID != excludeOpID {
			out[f.opID] = true
		}
	}
	return out
}

func (s *Server) acquireGateSlot(ctx context.Context, operation string, g *gate) error {
	if g == nil {
		return nil
	}
	wait, stop := context.WithTimeout(ctx, s.admitWait)
	err := g.slots.Acquire(wait, 1)
	stop()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.metrics.shed.WithLabelValues(operation).Inc()
	s.logf(ctx, slog.LevelWarn, "%s shed: no free slot within %s (limit %d)", operation, s.admitWait, g.limit)
	return hzllm.ErrModelUnavailable
}

func (s *Server) releaseGateSlot(g *gate) {
	if g != nil {
		g.slots.Release(1)
	}
}

type opHooks struct {
	VerifyDeliverable func(ctx context.Context, st hzstore.OperationStatus, rawJSON []byte) ([]byte, error)
	AroundComplete    func(commitFn func() error) error
	BeforeCommitTx    func(ctx context.Context, tx *sql.Tx) error
}

func (s *Server) executeOperation(
	ctx context.Context,
	user *userEntry,
	explicitOpID string,
	clientDigest string,
	canonicalPayload any,
	targetKind, targetID string,
	enforceTargetLock bool,
	gateKind string,
	g *gate,
	seedWatermarks map[string]string,
	run func(opCtx context.Context, runner *opRunner) (result any, resultVersion string, err error),
) ([]byte, hzstore.OperationStatus, error) {
	return s.executeOperationWithHooks(
		ctx, user, explicitOpID, clientDigest, canonicalPayload,
		targetKind, targetID, enforceTargetLock, gateKind, g, seedWatermarks, opHooks{}, run,
	)
}

func (s *Server) executeOperationWithHooks(
	ctx context.Context,
	user *userEntry,
	explicitOpID string,
	clientDigest string,
	canonicalPayload any,
	targetKind, targetID string,
	enforceTargetLock bool,
	gateKind string,
	g *gate,
	seedWatermarks map[string]string,
	hooks opHooks,
	run func(opCtx context.Context, runner *opRunner) (result any, resultVersion string, err error),
) ([]byte, hzstore.OperationStatus, error) {
	opID := strings.TrimSpace(explicitOpID)
	if opID == "" {
		opID = "op_auto_" + newRequestID()
	}
	if len(opID) > 256 || len(clientDigest) > 512 {
		return nil, hzstore.OperationStatus{}, errors.New("invalid opId or requestDigest")
	}
	encodedDigest := hzstore.EncodeRequestDigest(clientDigest, canonicalRequestDigest(canonicalPayload))
	flightKey := user.key + "\x00" + opID

	s.opsMu.Lock()
	if s.activeOps == nil {
		s.activeOps = map[string]*opFlight{}
	}
	if existingFlight, ok := s.activeOps[flightKey]; ok {
		s.opsMu.Unlock()
		if !hzstore.MatchRequestDigest(existingFlight.encodedDigest, encodedDigest) {
			return nil, hzstore.OperationStatus{}, hzstore.ErrOpDigestMismatch
		}
		select {
		case <-existingFlight.done:
			if existingFlight.err != nil {
				return existingFlight.resultJSON, existingFlight.status, existingFlight.err
			}
			if hooks.VerifyDeliverable != nil {
				verifiedJSON, vErr := hooks.VerifyDeliverable(ctx, existingFlight.status, existingFlight.resultJSON)
				if vErr != nil {
					return nil, existingFlight.status, opSecurityFenceFromErr(opID, existingFlight.status.ResultVersion, vErr)
				}
				return verifiedJSON, existingFlight.status, nil
			}
			return existingFlight.resultJSON, existingFlight.status, nil
		case <-ctx.Done():
			return nil, hzstore.OperationStatus{}, ctx.Err()
		}
	}
	flight := &opFlight{
		userKey:       user.key,
		opID:          opID,
		encodedDigest: encodedDigest,
		done:          make(chan struct{}),
	}
	s.activeOps[flightKey] = flight
	s.opsMu.Unlock()

	aborted := false
	defer func() {
		s.opsMu.Lock()
		delete(s.activeOps, flightKey)
		s.opsMu.Unlock()
		if aborted {
			if !s.config.DisableRecovery {
				_ = user.store.RecoverOperations(context.WithoutCancel(ctx), s.activeTenantOpIDs(user.key))
			} else {
				_ = user.store.RecoverSingleOperation(context.WithoutCancel(ctx), opID)
			}
			if st, err := user.store.GetOperation(context.WithoutCancel(ctx), opID); err == nil {
				flight.status = st
			}
		}
		close(flight.done)
	}()

	if !s.config.DisableRecovery {
		_ = user.store.RecoverOperations(ctx, s.activeTenantOpIDsExcept(user.key, opID))
	}

	existing, created, err := user.store.CreateOrGetOperation(ctx, hzstore.OperationStatus{
		OpID:              opID,
		TargetKind:        targetKind,
		TargetID:          targetID,
		RequestDigest:     encodedDigest,
		SettledWatermarks: seedWatermarks,
	}, enforceTargetLock)
	if err != nil {
		flight.status = existing
		flight.err = err
		return nil, existing, err
	}

	if !created {
		switch existing.State {
		case hzstore.OpStateUnknown:
			uErr := &opUnknownError{OpID: opID, Status: existing}
			flight.status, flight.err = existing, uErr
			return nil, existing, uErr
		case hzstore.OpStateSucceeded:
			if strings.TrimSpace(existing.ResultJSON) == "" {
				mErr := &opSucceededMissingResultError{OpID: opID, Status: existing}
				flight.status, flight.err = existing, mErr
				return nil, existing, mErr
			}
			raw := []byte(existing.ResultJSON)
			if hooks.VerifyDeliverable != nil {
				verifiedRaw, vErr := hooks.VerifyDeliverable(ctx, existing, raw)
				if vErr != nil {
					fErr := opSecurityFenceFromErr(opID, existing.ResultVersion, vErr)
					flight.status, flight.err = existing, fErr
					return nil, existing, fErr
				}
				raw = verifiedRaw
			}
			flight.resultJSON, flight.status = raw, existing
			return raw, existing, nil
		case hzstore.OpStateFailed:
			fErr := &opFailedReplayError{OpID: opID, Status: existing}
			flight.status, flight.err = existing, fErr
			return nil, existing, fErr
		}
	}

	if err := s.acquireGateSlot(ctx, gateKind, g); err != nil {
		_ = user.store.FinishOperationFailedOrUnknown(context.WithoutCancel(ctx), opID, false, err.Error())
		st, _ := user.store.GetOperation(context.WithoutCancel(ctx), opID)
		flight.status, flight.err = st, err
		return nil, st, err
	}
	defer s.releaseGateSlot(g)

	runner := newOpRunner(opID, user.store, seedWatermarks)
	if !created {
		runner.nextIdx = len(existing.Steps)
	}
	opCtx := withOpRunner(ctx, runner)
	opCtx = hzstore.WithEmbedHook(opCtx, func(eCtx context.Context, _ int, _ string, call func(context.Context) error) error {
		return s.runMeteredStep(eCtx, runner, "embed", s.roleBudgetKind("embed"), "ollama", "embed", func(stepCtx context.Context) (hzsafety.Usage, error) {
			return hzsafety.Usage{}, call(stepCtx)
		})
	})
	resVal, resVer, runErr := run(opCtx, runner)
	if runner.isAborted() || errors.Is(runErr, hzllm.ErrStepAborted) {
		aborted = true
		flight.err = runErr
		return nil, hzstore.OperationStatus{}, runErr
	}
	if runErr != nil {
		isUnknown := runner.isUnknown()
		_ = user.store.FinishOperationFailedOrUnknown(context.WithoutCancel(ctx), opID, isUnknown, runErr.Error())
		st, _ := user.store.GetOperation(context.WithoutCancel(ctx), opID)
		if isUnknown {
			uErr := &opUnknownError{OpID: opID, Status: st}
			flight.status, flight.err = st, uErr
			return nil, st, uErr
		}
		flight.status, flight.err = st, runErr
		return nil, st, runErr
	}
	if runner.isUnknown() {
		_ = user.store.FinishOperationFailedOrUnknown(context.WithoutCancel(ctx), opID, true, "operation step entered unknown billing state")
		st, _ := user.store.GetOperation(context.WithoutCancel(ctx), opID)
		uErr := &opUnknownError{OpID: opID, Status: st}
		flight.status, flight.err = st, uErr
		return nil, st, uErr
	}

	var st hzstore.OperationStatus
	var rawJSON []byte
	var commitErr error
	doCommit := func() error {
		st, rawJSON, commitErr = user.store.CompleteOperationTx(
			context.WithoutCancel(ctx),
			opID,
			resVer,
			runner.watermarksClone(),
			hooks.BeforeCommitTx,
			func(st hzstore.OperationStatus) ([]byte, error) {
				val := resVal
				if fn, ok := val.(func(hzstore.OperationStatus) any); ok {
					val = fn(st)
				}
				raw, err := json.Marshal(val)
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(string(raw)) == "" {
					return nil, errors.New("complete operation produced empty resultJSON")
				}
				return raw, nil
			},
		)
		return commitErr
	}
	if hooks.AroundComplete != nil {
		commitErr = hooks.AroundComplete(doCommit)
	} else {
		commitErr = doCommit()
	}
	if commitErr != nil {
		_ = user.store.FinishOperationFailedOrUnknown(context.WithoutCancel(ctx), opID, false, commitErr.Error())
		failSt, _ := user.store.GetOperation(context.WithoutCancel(ctx), opID)
		flight.status, flight.err = failSt, commitErr
		return nil, failSt, commitErr
	}
	flight.resultJSON, flight.status = rawJSON, st
	return rawJSON, st, nil
}

func writeOperationError(w http.ResponseWriter, targetKind string, err error) bool {
	var fence *opSecurityFenceError
	if errors.As(err, &fence) {
		resp := map[string]any{
			"code":   "security_fence_blocked",
			"reason": fence.Reason,
			"opId":   fence.OpID,
			"error":  fence.Error(),
		}
		if fence.ResultVersion != "" {
			resp["resultVersion"] = fence.ResultVersion
		}
		writeJSON(w, http.StatusConflict, resp)
		return true
	}
	var unk *opUnknownError
	if errors.As(err, &unk) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":      "operation_unknown",
			"opId":      unk.OpID,
			"operation": unk.Status,
			"error":     unk.Error(),
		})
		return true
	}
	var missingRes *opSucceededMissingResultError
	if errors.As(err, &missingRes) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":      "operation_result_missing",
			"opId":      missingRes.OpID,
			"operation": missingRes.Status,
			"error":     missingRes.Error(),
		})
		return true
	}
	var failedReplay *opFailedReplayError
	if errors.As(err, &failedReplay) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":      "operation_failed",
			"opId":      failedReplay.OpID,
			"operation": failedReplay.Status,
			"error":     failedReplay.Error(),
		})
		return true
	}
	var ambig *opAmbiguousError
	if errors.As(err, &ambig) {
		pubRec := ambig.WriteReceipt
		pubRec.RequestDigest = hzstore.PublicRequestDigest(pubRec.RequestDigest)
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":         "op_ambiguous",
			"opId":         ambig.OpID,
			"operation":    ambig.Operation,
			"writeReceipt": pubRec,
			"error":        ambig.Error(),
		})
		return true
	}
	if errors.Is(err, hzstore.ErrOpDigestMismatch) {
		writeJSON(w, http.StatusConflict, map[string]string{
			"code":  "op_conflict",
			"error": "opId was already used with a different request payload or digest",
		})
		return true
	}
	if errors.Is(err, hzstore.ErrTargetOperationInProgress) {
		code := "operation_in_progress"
		msg := "Another operation is already running on this target"
		switch targetKind {
		case hzstore.TargetViewBuild:
			code = "view_operation_in_progress"
			msg = "Another view build operation is already running on this view"
		case hzstore.TargetSourceConsolidate:
			code = "source_operation_in_progress"
			msg = "Another consolidation operation is already running on this source"
		}
		writeJSON(w, http.StatusConflict, map[string]string{
			"code":  code,
			"error": msg,
		})
		return true
	}
	if errors.Is(err, hzllm.ErrStepAborted) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"code":  "operation_interrupted",
			"error": err.Error(),
		})
		return true
	}
	return false
}

// RegisterOperationRoutes mounts zero-model operation status endpoints on prefix (e.g. /v1/operations).
func (s *Server) RegisterOperationRoutes(mux *http.ServeMux, prefix string, admin bool) {
	wrap := func(fn http.HandlerFunc) http.Handler {
		if admin {
			return s.admitted(routeOther, nil, s.recovered(routeOther, func(w http.ResponseWriter, r *http.Request) {
				fn(w, r.WithContext(context.WithValue(r.Context(), viewAdminKey{}, true)))
			}))
		}
		return s.guardedScoped(routeOther, "operations", nil, fn)
	}
	mux.Handle("POST "+prefix+"/get", wrap(s.serveOperationPost))
	mux.Handle("GET "+prefix+"/{opId}", wrap(s.serveOperationGet))
}

func (s *Server) serveOperationPost(w http.ResponseWriter, r *http.Request) {
	var req struct {
		viewOwner
		OpID          string `json:"opId"`
		IncludeResult bool   `json:"includeResult,omitempty"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || d.Decode(new(any)) != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_operation", "error": "Invalid operation status request"})
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	opID := strings.TrimSpace(req.OpID)
	if opID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_operation", "error": "opId is required"})
		return
	}
	s.lookupAndWriteOperation(w, r, req.viewOwner, opID, req.IncludeResult)
}

func (s *Server) serveOperationGet(w http.ResponseWriter, r *http.Request) {
	opID := strings.TrimSpace(r.PathValue("opId"))
	q := r.URL.Query()
	owner := viewOwner{
		UserID: q.Get("userId"),
		Key:    q.Get("key"),
	}
	if !s.resolveOwner(w, r, &owner) {
		return
	}
	if opID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_operation", "error": "opId is required"})
		return
	}
	includeResult := q.Get("includeResult") == "true"
	s.lookupAndWriteOperation(w, r, owner, opID, includeResult)
}

func (s *Server) verifyOperationResultForRead(ctx context.Context, user *userEntry, st hzstore.OperationStatus) (json.RawMessage, error) {
	if st.State != hzstore.OpStateSucceeded || strings.TrimSpace(st.ResultJSON) == "" {
		return nil, nil
	}
	raw := []byte(st.ResultJSON)
	switch st.TargetKind {
	case hzstore.TargetSourceSearch, hzstore.TargetLiteSearch:
		verified, err := s.verifySearchOperationDeliverable(ctx, user, st, raw)
		if err != nil {
			return nil, err
		}
		return json.RawMessage(verified), nil
	case hzstore.TargetViewBuild:
		verified, err := s.verifyViewOperationDeliverable(ctx, user, st, raw)
		if err != nil {
			return nil, err
		}
		return json.RawMessage(verified), nil
	default:
		if reason, redacted := redactReasonFromPayload(raw); redacted {
			return nil, &opSecurityFenceError{
				OpID:          st.OpID,
				ResultVersion: st.ResultVersion,
				Reason:        reason,
				Message:       "Cached operation result was redacted (" + reason + ")",
			}
		}
		return json.RawMessage(raw), nil
	}
}

func (s *Server) lookupAndWriteOperation(w http.ResponseWriter, r *http.Request, owner viewOwner, opID string, includeResult bool) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	admin, _ := r.Context().Value(viewAdminKey{}).(bool)
	if owner.Key != "" && (!admin || !isUserKey(owner.Key) || owner.UserID != "") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_operation", "error": "Invalid tenant selector"})
		return
	}

	type opLookupResult struct {
		status hzstore.OperationStatus
		result json.RawMessage
	}
	lookupKey := func(key string) (opLookupResult, bool, error) {
		user, err := s.users.acquireKey(ctx, key, false)
		if err != nil || user == nil {
			return opLookupResult{}, false, err
		}
		defer s.users.release(user)
		st, opErr := user.store.GetOperation(ctx, opID)
		hasOp := opErr == nil
		if opErr != nil && !errors.Is(opErr, hzstore.ErrOpNotFound) {
			return opLookupResult{}, false, opErr
		}
		rec, hasRec, recErr := user.store.LookupWriteReceipt(ctx, opID)
		if recErr != nil {
			return opLookupResult{}, false, recErr
		}
		if !hasOp && !hasRec {
			return opLookupResult{}, false, nil
		}

		ensureReceiptIDInPayload := func(rawJSON string, receiptID string) string {
			if receiptID == "" || strings.TrimSpace(rawJSON) == "" {
				return rawJSON
			}
			var m map[string]any
			if json.Unmarshal([]byte(rawJSON), &m) != nil || m == nil {
				return rawJSON
			}
			if _, ok := m["writeReceiptId"]; ok {
				return rawJSON
			}
			m["writeReceiptId"] = receiptID
			b, mErr := json.Marshal(m)
			if mErr != nil {
				return rawJSON
			}
			return string(b)
		}

		if hasOp && hasRec {
			if st.TargetKind != hzstore.TargetLiteAdd || rec.Action != hzstore.TargetLiteAdd || !hzstore.MatchRequestDigest(rec.RequestDigest, st.RawRequestDigest()) {
				return opLookupResult{}, true, &opAmbiguousError{
					OpID:         opID,
					Operation:    st,
					WriteReceipt: rec,
				}
			}
			if st.WriteReceiptID == "" {
				st.WriteReceiptID = rec.ReceiptID
			}
			var resPayload json.RawMessage
			if includeResult {
				synth := st
				mergedStr := ensureReceiptIDInPayload(rec.ResponseJSON, rec.ReceiptID)
				var m map[string]any
				if json.Unmarshal([]byte(mergedStr), &m) == nil && m != nil {
					if st.State == hzstore.OpStateSucceeded && st.ResultJSON != "" {
						var opRes map[string]any
						if json.Unmarshal([]byte(st.ResultJSON), &opRes) == nil && opRes["source"] != nil {
							m["source"] = opRes["source"]
						}
					}
					m["operation"] = st
					if b, mErr := json.Marshal(m); mErr == nil {
						mergedStr = string(b)
					}
				}
				synth.ResultJSON = mergedStr
				verified, vErr := s.verifyOperationResultForRead(ctx, user, synth)
				if vErr != nil {
					return opLookupResult{}, true, vErr
				}
				resPayload = verified
			}
			return opLookupResult{status: st, result: resPayload}, true, nil
		}

		if !hasOp && hasRec {
			respJSON := rec.ResponseJSON
			if rec.Action == hzstore.TargetLiteAdd {
				respJSON = ensureReceiptIDInPayload(respJSON, rec.ReceiptID)
			}
			st = hzstore.OperationStatus{
				OpID:           rec.OpID,
				TargetKind:     rec.Action,
				TargetID:       rec.SourceID,
				RequestDigest:  hzstore.PublicRequestDigest(rec.RequestDigest),
				State:          hzstore.OpStateSucceeded,
				ResultVersion:  rec.Revision,
				ResultJSON:     respJSON,
				WriteReceiptID: rec.ReceiptID,
				Steps:          []hzstore.OperationStep{},
				CreatedAt:      rec.CreatedAt,
				UpdatedAt:      rec.CreatedAt,
			}
		}

		var resPayload json.RawMessage
		if includeResult {
			verified, vErr := s.verifyOperationResultForRead(ctx, user, st)
			if vErr != nil {
				return opLookupResult{}, true, vErr
			}
			resPayload = verified
		}
		return opLookupResult{status: st, result: resPayload}, true, nil
	}

	writeResult := func(res opLookupResult) {
		if !includeResult || len(res.result) == 0 {
			writeJSON(w, http.StatusOK, res.status)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			hzstore.OperationStatus
			Result json.RawMessage `json:"result,omitempty"`
		}{
			OperationStatus: res.status,
			Result:          res.result,
		})
	}
	writeLookupErr := func(err error) {
		if writeOperationError(w, hzstore.TargetViewBuild, err) {
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "operation_unavailable", "error": "Failed to read operation"})
	}

	if owner.Key != "" {
		res, found, err := lookupKey(owner.Key)
		if err != nil {
			writeLookupErr(err)
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"code": "operation_not_found", "error": "Operation not found"})
			return
		}
		writeResult(res)
		return
	}

	if strings.TrimSpace(owner.UserID) != "" {
		if len(owner.UserID) > 512 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_operation", "error": "Invalid user_id"})
			return
		}
		res, found, err := lookupKey(userKey(owner.UserID))
		if err != nil {
			writeLookupErr(err)
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"code": "operation_not_found", "error": "Operation not found"})
			return
		}
		writeResult(res)
		return
	}

	// Non-restricted API-key / admin callers omitting user_id on GET /v1/operations/{opId}:
	// scan existing tenant directories without creating any new store.
	entries, err := os.ReadDir(filepath.Join(s.config.DataRoot, "users"))
	if err != nil && !os.IsNotExist(err) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "operation_unavailable", "error": "Failed to read operation"})
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isUserKey(entry.Name()) {
			continue
		}
		res, found, err := lookupKey(entry.Name())
		if err != nil {
			if found {
				writeLookupErr(err)
				return
			}
			continue
		}
		if found {
			writeResult(res)
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"code": "operation_not_found", "error": "Operation not found"})
}
