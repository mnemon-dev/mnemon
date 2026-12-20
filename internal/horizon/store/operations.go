package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"
)

const (
	OpStateRunning   = "running"
	OpStateSucceeded = "succeeded"
	OpStateFailed    = "failed"
	OpStateUnknown   = "unknown"

	StepStatePrepared  = "prepared"
	StepStateSucceeded = "succeeded"
	StepStateFailed    = "failed"
	StepStateUnknown   = "unknown"

	TargetViewBuild         = "view_build"
	TargetViewRegister      = "view_register"
	TargetSourceConsolidate = "source_consolidate"
	TargetSourceSearch      = "source_search"
	TargetSourcePut         = "source_put"
	TargetSourceSync        = "source_sync"
	TargetSourceAttach      = "source_attach_records"
	TargetLiteAdd           = "lite_add"
	TargetLiteSearch        = "lite_search"
)

var (
	ErrOpNotFound                = errors.New("operation not found")
	ErrOpDigestMismatch          = errors.New("operation request digest mismatch")
	ErrOpUnknown                 = errors.New("operation entered unknown billing state")
	ErrTargetOperationInProgress = errors.New("another operation is already running on target")
)

// OperationStep records one externally metered model/JEV reservation and receipt.
type OperationStep struct {
	Index        int     `json:"index"`
	Kind         string  `json:"kind"`
	ProviderKind string  `json:"providerKind,omitempty"`
	CallType     string  `json:"callType,omitempty"`
	State        string  `json:"state"`
	ReservedCost float64 `json:"reservedCost"`
	SettledCost  float64 `json:"settledCost"`
	Currency     string  `json:"currency"`
	BudgetHoldID string  `json:"-"`
	Watermark    string  `json:"-"`
	UpdatedAt    string  `json:"-"`
}

// NormalizeStepKind maps legacy v4 step kinds ("planner", "jev") to the canonical
// 5 v4.1 step kinds ("plan", "judge", "consolidate", "consolidate_cross_link", "embed").
func NormalizeStepKind(kind string) string {
	switch strings.TrimSpace(kind) {
	case "planner":
		return "plan"
	case "jev":
		return "judge"
	default:
		return strings.TrimSpace(kind)
	}
}

// OperationStatus describes the durable 4-state ledger entry of a paid operation.
type OperationStatus struct {
	OpID              string            `json:"opId"`
	TargetKind        string            `json:"targetKind"`
	TargetID          string            `json:"targetId"`
	RequestDigest     string            `json:"requestDigest"`
	State             string            `json:"state"`
	ResultVersion     string            `json:"resultVersion,omitempty"`
	WriteReceiptID    string            `json:"writeReceiptId,omitempty"`
	SettledWatermarks map[string]string `json:"settledWatermarks,omitempty"`
	Steps             []OperationStep   `json:"steps"`
	Error             string            `json:"error,omitempty"`
	CreatedAt         string            `json:"-"`
	UpdatedAt         string            `json:"updatedAt"`
	ResultJSON        string            `json:"-"`
	rawRequestDigest  string
}

// RawRequestDigest returns the full stored request digest (including optional client\x00canonical encoding).
func (st OperationStatus) RawRequestDigest() string {
	if st.rawRequestDigest != "" {
		return st.rawRequestDigest
	}
	return st.RequestDigest
}

// EncodeRequestDigest combines an optional caller-supplied requestDigest with
// the server's canonical request payload digest so both are immutably bound.
func EncodeRequestDigest(clientDigest, canonicalDigest string) string {
	clientDigest = strings.TrimSpace(clientDigest)
	if clientDigest == "" {
		return canonicalDigest
	}
	return clientDigest + "\x00" + canonicalDigest
}

// PublicRequestDigest returns the external requestDigest exposed on the wire.
func PublicRequestDigest(stored string) string {
	if pub, _, ok := strings.Cut(stored, "\x00"); ok && pub != "" {
		return pub
	}
	return stored
}

func splitRequestDigest(d string) (client, canonical string) {
	if c, k, ok := strings.Cut(d, "\x00"); ok {
		return c, k
	}
	return "", d
}

// MatchRequestDigest checks whether an incoming encoded digest matches a stored encoded digest.
func MatchRequestDigest(stored, incoming string) bool {
	if stored == incoming {
		return true
	}
	sClient, sCanon := splitRequestDigest(stored)
	iClient, iCanon := splitRequestDigest(incoming)
	if sCanon != iCanon {
		return false
	}
	if iClient == "" {
		return true
	}
	if sClient != "" {
		return sClient == iClient
	}
	return iClient == sCanon
}

// OperationSummary is the compact operation projection attached to View reads/lists.
type OperationSummary struct {
	OpID              string            `json:"opId"`
	State             string            `json:"state"`
	ResultVersion     string            `json:"resultVersion,omitempty"`
	SettledWatermarks map[string]string `json:"settledWatermarks,omitempty"`
	Error             string            `json:"error,omitempty"`
	UpdatedAt         string            `json:"updatedAt"`
}

// Summary converts st to a compact OperationSummary.
func (st OperationStatus) Summary() *OperationSummary {
	if st.OpID == "" {
		return nil
	}
	var wm map[string]string
	if len(st.SettledWatermarks) > 0 {
		wm = maps.Clone(st.SettledWatermarks)
	}
	return &OperationSummary{
		OpID:              st.OpID,
		State:             st.State,
		ResultVersion:     st.ResultVersion,
		SettledWatermarks: wm,
		Error:             st.Error,
		UpdatedAt:         st.UpdatedAt,
	}
}

// RecoverOperations transitions any orphaned prepared steps and their parent running
// operations (not present in activeOpIDs) to unknown, and any running operations
// without prepared/unknown steps to failed. Budget holds on budget.db are NEVER
// released here so unknown-usage reservation liability stays enforced.
func (s *Store) RecoverOperations(ctx context.Context, activeOpIDs map[string]bool) error {
	if s == nil || s.readonly {
		return nil
	}
	wdb, _, err := s.AuxDB(false)
	if err != nil || wdb == nil {
		return err
	}
	tx, err := wdb.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var tableExists int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='operations'`).Scan(&tableExists); err != nil {
		return err
	}
	if tableExists == 0 {
		return nil
	}

	rows, err := tx.QueryContext(ctx, `SELECT op_id FROM operations WHERE state = ?`, OpStateRunning)
	if err != nil {
		return err
	}
	var running []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if !activeOpIDs[id] {
			running = append(running, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	// Also check any orphaned prepared steps whose parent op isn't active.
	pRows, err := tx.QueryContext(ctx, `SELECT DISTINCT op_id FROM ops_steps WHERE state = ?`, StepStatePrepared)
	if err != nil {
		return err
	}
	seenRunning := map[string]bool{}
	for _, id := range running {
		seenRunning[id] = true
	}
	for pRows.Next() {
		var id string
		if err := pRows.Scan(&id); err != nil {
			pRows.Close()
			return err
		}
		if !activeOpIDs[id] && !seenRunning[id] {
			running = append(running, id)
			seenRunning[id] = true
		}
	}
	if err := pRows.Err(); err != nil {
		pRows.Close()
		return err
	}
	pRows.Close()

	if len(running) == 0 {
		return nil
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, id := range running {
		if err := recoverOneOpTx(ctx, tx, id, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecoverSingleOperation transitions one specific aborted opID (and its prepared
// steps) without touching any other running operation in the tenant store.
func (s *Store) RecoverSingleOperation(ctx context.Context, opID string) error {
	if s == nil || s.readonly || strings.TrimSpace(opID) == "" {
		return nil
	}
	wdb, _, err := s.AuxDB(false)
	if err != nil || wdb == nil {
		return err
	}
	tx, err := wdb.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var tableExists int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='operations'`).Scan(&tableExists); err != nil || tableExists == 0 {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := recoverOneOpTx(ctx, tx, opID, now); err != nil {
		return err
	}
	return tx.Commit()
}

func recoverOneOpTx(ctx context.Context, tx *sql.Tx, id, now string) error {
	res, err := tx.ExecContext(ctx,
		`UPDATE ops_steps SET state = ?, updated_at = ? WHERE op_id = ? AND state = ?`,
		StepStateUnknown, now, id, StepStatePrepared,
	)
	if err != nil {
		return err
	}
	changedPrepared, _ := res.RowsAffected()
	var unknownCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM ops_steps WHERE op_id = ? AND state = ?`,
		id, StepStateUnknown,
	).Scan(&unknownCount); err != nil {
		return err
	}
	if changedPrepared > 0 || unknownCount > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE operations
			 SET state = ?,
			     error = CASE WHEN error = '' THEN 'Operation interrupted while external step was prepared; inspect settledWatermarks and issue a new opId' ELSE error END,
			     updated_at = ?
			 WHERE op_id = ?`,
			OpStateUnknown, now, id,
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE operations
			 SET state = ?,
			     error = CASE WHEN error = '' THEN 'Operation interrupted before step preparation' ELSE error END,
			     updated_at = ?
			 WHERE op_id = ? AND state = ?`,
			OpStateFailed, now, id, OpStateRunning,
		); err != nil {
			return err
		}
	}
	return nil
}

// CreateOrGetOperation atomically registers a new running operation or returns an
// existing operation with the same op_id. When enforceTargetLock is true and another
// distinct op_id is already running on (TargetKind, TargetID), ErrTargetOperationInProgress
// is returned without modifying the database.
func (s *Store) CreateOrGetOperation(ctx context.Context, op OperationStatus, enforceTargetLock bool) (OperationStatus, bool, error) {
	wdb, _, err := s.AuxDB(true)
	if err != nil {
		return OperationStatus{}, false, err
	}
	tx, err := wdb.BeginTx(ctx, nil)
	if err != nil {
		return OperationStatus{}, false, err
	}
	defer tx.Rollback()

	existing, err := loadOperationQuery(ctx, tx, op.OpID)
	if err == nil {
		rawExisting := existing.rawRequestDigest
		if rawExisting == "" {
			rawExisting = existing.RequestDigest
		}
		if existing.TargetKind != op.TargetKind || !MatchRequestDigest(rawExisting, op.RequestDigest) {
			return existing, false, ErrOpDigestMismatch
		}
		return existing, false, nil
	}
	if !errors.Is(err, ErrOpNotFound) {
		return OperationStatus{}, false, err
	}

	// Enforce tenant-wide opId uniqueness across write_receipts and operations.
	// Only the inline consolidation phase of a single /v1/add request shares opId
	// with its own TargetLiteAdd write receipt when both digests match.
	checkWriteReceipt := func(rec WriteReceipt) error {
		if rec.Action == TargetLiteAdd && op.TargetKind == TargetLiteAdd && MatchRequestDigest(rec.RequestDigest, op.RequestDigest) {
			if op.WriteReceiptID == "" {
				op.WriteReceiptID = rec.ReceiptID
			}
			return nil
		}
		return ErrOpDigestMismatch
	}
	if rec, found, rErr := lookupWriteReceiptRow(ctx, tx, op.OpID); rErr != nil {
		return OperationStatus{}, false, rErr
	} else if found {
		if cErr := checkWriteReceipt(rec); cErr != nil {
			return OperationStatus{}, false, cErr
		}
	} else if !s.unified {
		if rec, found, rErr := s.LookupWriteReceipt(ctx, op.OpID); rErr != nil {
			return OperationStatus{}, false, rErr
		} else if found {
			if cErr := checkWriteReceipt(rec); cErr != nil {
				return OperationStatus{}, false, cErr
			}
		}
	}

	if enforceTargetLock && op.TargetID != "" {
		var runningOpID string
		err := tx.QueryRowContext(ctx,
			`SELECT op_id FROM operations WHERE target_kind = ? AND target_id = ? AND state = ? LIMIT 1`,
			op.TargetKind, op.TargetID, OpStateRunning,
		).Scan(&runningOpID)
		if err == nil && runningOpID != "" && runningOpID != op.OpID {
			return OperationStatus{}, false, ErrTargetOperationInProgress
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return OperationStatus{}, false, err
		}
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	if op.CreatedAt == "" {
		op.CreatedAt = now
	}
	op.UpdatedAt = now
	op.State = OpStateRunning
	if op.Steps == nil {
		op.Steps = []OperationStep{}
	}
	wmJSON := "{}"
	if len(op.SettledWatermarks) > 0 {
		raw, mErr := json.Marshal(op.SettledWatermarks)
		if mErr != nil {
			return OperationStatus{}, false, mErr
		}
		wmJSON = string(raw)
	}
	storedDigest := op.RequestDigest
	op.rawRequestDigest = storedDigest
	op.RequestDigest = PublicRequestDigest(storedDigest)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO operations(op_id, target_kind, target_id, request_digest, state, result_version, result_json, settled_watermarks_json, write_receipt_id, error, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, '', '', ?, ?, '', ?, ?)`,
		op.OpID, op.TargetKind, op.TargetID, storedDigest, OpStateRunning, wmJSON, op.WriteReceiptID, op.CreatedAt, op.UpdatedAt,
	); err != nil {
		if strings.Contains(err.Error(), "no such column") {
			if _, fbErr := tx.ExecContext(ctx,
				`INSERT INTO operations(op_id, target_kind, target_id, request_digest, state, result_version, result_json, settled_watermarks_json, error, created_at, updated_at)
				 VALUES(?, ?, ?, ?, ?, '', '', ?, '', ?, ?)`,
				op.OpID, op.TargetKind, op.TargetID, storedDigest, OpStateRunning, wmJSON, op.CreatedAt, op.UpdatedAt,
			); fbErr != nil {
				return OperationStatus{}, false, fbErr
			}
		} else {
			return OperationStatus{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return OperationStatus{}, false, err
	}
	return op, true, nil
}

// GetOperation reads a persisted OperationStatus and its ordered steps (0 model calls).
func (s *Store) GetOperation(ctx context.Context, opID string) (OperationStatus, error) {
	if s == nil || strings.TrimSpace(opID) == "" {
		return OperationStatus{}, ErrOpNotFound
	}
	_, rdb, err := s.AuxDB(false)
	if err != nil {
		return OperationStatus{}, err
	}
	if rdb == nil {
		return OperationStatus{}, ErrOpNotFound
	}
	return loadOperationQuery(ctx, rdb, opID)
}

func loadOperationQuery(ctx context.Context, q reader, opID string) (OperationStatus, error) {
	var out OperationStatus
	var wmJSON, rawDigest string
	err := q.QueryRowContext(ctx,
		`SELECT op_id, target_kind, target_id, request_digest, state, result_version, result_json, settled_watermarks_json, write_receipt_id, error, created_at, updated_at
		 FROM operations WHERE op_id = ?`,
		opID,
	).Scan(
		&out.OpID, &out.TargetKind, &out.TargetID, &rawDigest, &out.State,
		&out.ResultVersion, &out.ResultJSON, &wmJSON, &out.WriteReceiptID, &out.Error, &out.CreatedAt, &out.UpdatedAt,
	)
	if err != nil && strings.Contains(err.Error(), "no such column") {
		err = q.QueryRowContext(ctx,
			`SELECT op_id, target_kind, target_id, request_digest, state, result_version, result_json, settled_watermarks_json, error, created_at, updated_at
			 FROM operations WHERE op_id = ?`,
			opID,
		).Scan(
			&out.OpID, &out.TargetKind, &out.TargetID, &rawDigest, &out.State,
			&out.ResultVersion, &out.ResultJSON, &wmJSON, &out.Error, &out.CreatedAt, &out.UpdatedAt,
		)
	}
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return OperationStatus{}, ErrOpNotFound
	}
	if err != nil {
		return OperationStatus{}, err
	}
	out.rawRequestDigest = rawDigest
	out.RequestDigest = PublicRequestDigest(rawDigest)
	if wmJSON != "" && wmJSON != "{}" {
		var wm map[string]string
		if err := json.Unmarshal([]byte(wmJSON), &wm); err == nil && len(wm) > 0 {
			out.SettledWatermarks = wm
		}
	}
	out.Steps = []OperationStep{}
	hasExtStepCols := true
	rows, err := q.QueryContext(ctx,
		`SELECT step_index, step_kind, provider_kind, call_type, state, reserved_cost, settled_cost, currency, budget_hold_id, watermark, updated_at
		 FROM ops_steps WHERE op_id = ? ORDER BY step_index ASC`,
		opID,
	)
	if err != nil && strings.Contains(err.Error(), "no such column") {
		hasExtStepCols = false
		rows, err = q.QueryContext(ctx,
			`SELECT step_index, step_kind, state, reserved_cost, settled_cost, currency, budget_hold_id, watermark, updated_at
			 FROM ops_steps WHERE op_id = ? ORDER BY step_index ASC`,
			opID,
		)
	}
	if err != nil {
		return OperationStatus{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var st OperationStep
		if hasExtStepCols {
			err = rows.Scan(
				&st.Index, &st.Kind, &st.ProviderKind, &st.CallType, &st.State, &st.ReservedCost, &st.SettledCost,
				&st.Currency, &st.BudgetHoldID, &st.Watermark, &st.UpdatedAt,
			)
		} else {
			err = rows.Scan(
				&st.Index, &st.Kind, &st.State, &st.ReservedCost, &st.SettledCost,
				&st.Currency, &st.BudgetHoldID, &st.Watermark, &st.UpdatedAt,
			)
		}
		if err != nil {
			return OperationStatus{}, err
		}
		out.Steps = append(out.Steps, st)
	}
	if err := rows.Err(); err != nil {
		return OperationStatus{}, err
	}
	return out, nil
}

// PrepareOperationStep commits a step in state="prepared" BEFORE external LLM/JEV I/O.
func (s *Store) PrepareOperationStep(ctx context.Context, opID string, step OperationStep) error {
	wdb, _, err := s.AuxDB(true)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := wdb.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO ops_steps(op_id, step_index, step_kind, provider_kind, call_type, state, reserved_cost, settled_cost, currency, budget_hold_id, watermark, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)
		 ON CONFLICT(op_id, step_index) DO UPDATE SET
		   step_kind = excluded.step_kind,
		   provider_kind = excluded.provider_kind,
		   call_type = excluded.call_type,
		   state = excluded.state,
		   reserved_cost = excluded.reserved_cost,
		   settled_cost = 0,
		   currency = excluded.currency,
		   budget_hold_id = excluded.budget_hold_id,
		   watermark = excluded.watermark,
		   updated_at = excluded.updated_at`,
		opID, step.Index, step.Kind, step.ProviderKind, step.CallType, StepStatePrepared, step.ReservedCost, step.Currency, step.BudgetHoldID, step.Watermark, now,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE operations SET updated_at = ? WHERE op_id = ?`, now, opID); err != nil {
		return err
	}
	return tx.Commit()
}

// SettleOperationStep commits a step receipt (state="succeeded" and optional settledWatermarks)
// immediately after external LLM/JEV I/O returns.
func (s *Store) SettleOperationStep(ctx context.Context, opID string, stepIndex int, settledCost float64, currency string, watermark string, settledWatermarks map[string]string) error {
	return s.SettleOperationStepWithLedger(ctx, opID, stepIndex, settledCost, 0, "", currency, watermark, settledWatermarks)
}

// SettleOperationStepWithLedger commits a step receipt alongside cumulative
// retry reservation and budget hold associations.
func (s *Store) SettleOperationStepWithLedger(ctx context.Context, opID string, stepIndex int, settledCost float64, reservedCost float64, budgetHoldID string, currency string, watermark string, settledWatermarks map[string]string) error {
	wdb, _, err := s.AuxDB(true)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := wdb.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`UPDATE ops_steps
		 SET state = ?,
		     settled_cost = ?,
		     reserved_cost = CASE WHEN ? > reserved_cost THEN ? ELSE reserved_cost END,
		     budget_hold_id = CASE WHEN ? != '' THEN ? ELSE budget_hold_id END,
		     currency = CASE WHEN ? != '' THEN ? ELSE currency END,
		     watermark = CASE WHEN ? != '' THEN ? ELSE watermark END,
		     updated_at = ?
		 WHERE op_id = ? AND step_index = ?`,
		StepStateSucceeded, settledCost, reservedCost, reservedCost, budgetHoldID, budgetHoldID, currency, currency, watermark, watermark, now, opID, stepIndex,
	); err != nil {
		return err
	}
	if settledWatermarks != nil {
		wmJSON, err := json.Marshal(settledWatermarks)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE operations SET settled_watermarks_json = ?, updated_at = ? WHERE op_id = ?`,
			string(wmJSON), now, opID,
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE operations SET updated_at = ? WHERE op_id = ?`, now, opID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// FailOperationStep marks a step failed when an external call deterministically returns an error
// without leaving an ambiguous in-flight billable request, or marks it unknown when ambiguous.
func (s *Store) FailOperationStep(ctx context.Context, opID string, stepIndex int, unknown bool) error {
	return s.FailOperationStepWithCost(ctx, opID, stepIndex, unknown, 0)
}

// FailOperationStepWithCost marks a step failed or unknown, optionally recording any
// unknown-usage settlement liability cost recorded in budget.db.
func (s *Store) FailOperationStepWithCost(ctx context.Context, opID string, stepIndex int, unknown bool, settledCost float64) error {
	return s.FailOperationStepWithLedger(ctx, opID, stepIndex, unknown, settledCost, 0, "")
}

// FailOperationStepWithLedger marks a step failed or unknown, recording cumulative
// settlement cost, reserved cost, and budget hold IDs from all attempts.
func (s *Store) FailOperationStepWithLedger(ctx context.Context, opID string, stepIndex int, unknown bool, settledCost float64, reservedCost float64, budgetHoldID string) error {
	wdb, _, err := s.AuxDB(true)
	if err != nil {
		return err
	}
	state := StepStateFailed
	if unknown {
		state = StepStateUnknown
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = wdb.ExecContext(ctx,
		`UPDATE ops_steps
		 SET state = ?,
		     settled_cost = CASE WHEN ? > 0 THEN ? ELSE settled_cost END,
		     reserved_cost = CASE WHEN ? > reserved_cost THEN ? ELSE reserved_cost END,
		     budget_hold_id = CASE WHEN ? != '' THEN ? ELSE budget_hold_id END,
		     updated_at = ?
		 WHERE op_id = ? AND step_index = ?`,
		state, settledCost, settledCost, reservedCost, reservedCost, budgetHoldID, budgetHoldID, now, opID, stepIndex,
	)
	return err
}

// UpdateSettledWatermarks persists settledWatermarks on opID.
func (s *Store) UpdateSettledWatermarks(ctx context.Context, opID string, settledWatermarks map[string]string) error {
	wdb, _, err := s.AuxDB(true)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(settledWatermarks)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = wdb.ExecContext(ctx,
		`UPDATE operations SET settled_watermarks_json = ?, updated_at = ? WHERE op_id = ?`,
		string(raw), now, opID,
	)
	return err
}

// CompleteOperation marks opID succeeded with resultVersion and serialized non-empty resultJSON.
func (s *Store) CompleteOperation(ctx context.Context, opID string, resultVersion string, resultJSON string, settledWatermarks map[string]string) error {
	if strings.TrimSpace(resultJSON) == "" {
		return errors.New("complete operation requires non-empty resultJSON")
	}
	wdb, _, err := s.AuxDB(true)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if settledWatermarks != nil {
		wmJSON, err := json.Marshal(settledWatermarks)
		if err != nil {
			return err
		}
		_, err = wdb.ExecContext(ctx,
			`UPDATE operations
			 SET state = ?, result_version = ?, result_json = ?, settled_watermarks_json = ?, error = '', updated_at = ?
			 WHERE op_id = ?`,
			OpStateSucceeded, resultVersion, resultJSON, string(wmJSON), now, opID,
		)
		return err
	}
	_, err = wdb.ExecContext(ctx,
		`UPDATE operations
		 SET state = ?, result_version = ?, result_json = ?, error = '', updated_at = ?
		 WHERE op_id = ?`,
		OpStateSucceeded, resultVersion, resultJSON, now, opID,
	)
	return err
}

// CompleteOperationWithBuilder atomically constructs the final OperationStatus (state="succeeded"),
// invokes buildResult to serialize the non-empty response payload, and commits state="succeeded"
// together with result_json in a single SQLite transaction.
func (s *Store) CompleteOperationWithBuilder(
	ctx context.Context,
	opID string,
	resultVersion string,
	settledWatermarks map[string]string,
	buildResult func(OperationStatus) ([]byte, error),
) (OperationStatus, []byte, error) {
	return s.CompleteOperationTx(ctx, opID, resultVersion, settledWatermarks, nil, buildResult)
}

// CompleteOperationTx runs an optional pre-commit callback (e.g. View CAS +
// view_versions insert) and commits operations.state='succeeded' with
// result_json inside ONE atomic AuxDB SQLite transaction.
func (s *Store) CompleteOperationTx(
	ctx context.Context,
	opID string,
	resultVersion string,
	settledWatermarks map[string]string,
	beforeCommit func(context.Context, *sql.Tx) error,
	buildResult func(OperationStatus) ([]byte, error),
) (OperationStatus, []byte, error) {
	if buildResult == nil {
		return OperationStatus{}, nil, errors.New("complete operation requires buildResult callback")
	}
	wdb, _, err := s.AuxDB(true)
	if err != nil {
		return OperationStatus{}, nil, err
	}
	tx, err := wdb.BeginTx(ctx, nil)
	if err != nil {
		return OperationStatus{}, nil, err
	}
	defer tx.Rollback()

	if beforeCommit != nil {
		if err := beforeCommit(ctx, tx); err != nil {
			return OperationStatus{}, nil, err
		}
	}

	st, err := loadOperationQuery(ctx, tx, opID)
	if err != nil {
		return OperationStatus{}, nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	st.State = OpStateSucceeded
	if resultVersion != "" {
		st.ResultVersion = resultVersion
	}
	st.Error = ""
	st.UpdatedAt = now
	if settledWatermarks != nil {
		st.SettledWatermarks = maps.Clone(settledWatermarks)
	}

	rawJSON, err := buildResult(st)
	if err != nil {
		return OperationStatus{}, nil, err
	}
	if len(bytes.TrimSpace(rawJSON)) == 0 {
		return OperationStatus{}, nil, errors.New("complete operation produced empty resultJSON")
	}
	resultStr := string(rawJSON)

	if settledWatermarks != nil {
		wmJSON, err := json.Marshal(settledWatermarks)
		if err != nil {
			return OperationStatus{}, nil, err
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE operations
			 SET state = ?, result_version = ?, result_json = ?, settled_watermarks_json = ?, error = '', updated_at = ?
			 WHERE op_id = ?`,
			OpStateSucceeded, st.ResultVersion, resultStr, string(wmJSON), now, opID,
		)
		if err != nil {
			return OperationStatus{}, nil, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return OperationStatus{}, nil, ErrOpNotFound
		}
	} else {
		res, err := tx.ExecContext(ctx,
			`UPDATE operations
			 SET state = ?, result_version = ?, result_json = ?, error = '', updated_at = ?
			 WHERE op_id = ?`,
			OpStateSucceeded, st.ResultVersion, resultStr, now, opID,
		)
		if err != nil {
			return OperationStatus{}, nil, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return OperationStatus{}, nil, ErrOpNotFound
		}
	}
	if err := tx.Commit(); err != nil {
		return OperationStatus{}, nil, err
	}
	st.ResultJSON = resultStr
	return st, rawJSON, nil
}

// FinishOperationFailedOrUnknown transitions opID to failed or unknown.
func (s *Store) FinishOperationFailedOrUnknown(ctx context.Context, opID string, unknown bool, errMsg string) error {
	wdb, _, err := s.AuxDB(true)
	if err != nil {
		return err
	}
	state := OpStateFailed
	if unknown {
		state = OpStateUnknown
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = wdb.ExecContext(ctx,
		`UPDATE operations SET state = ?, error = ?, updated_at = ? WHERE op_id = ?`,
		state, errMsg, now, opID,
	)
	return err
}

// LatestTargetOperation returns the most recent OperationSummary for (targetKind, targetID).
func (s *Store) LatestTargetOperation(ctx context.Context, targetKind, targetID string) (*OperationSummary, error) {
	if s == nil || targetID == "" {
		return nil, nil
	}
	_, rdb, err := s.AuxDB(false)
	if err != nil || rdb == nil {
		return nil, err
	}
	var sum OperationSummary
	var wmJSON string
	err = rdb.QueryRowContext(ctx,
		`SELECT op_id, state, result_version, settled_watermarks_json, error, updated_at
		 FROM operations
		 WHERE target_kind = ? AND target_id = ?
		 ORDER BY updated_at DESC, rowid DESC LIMIT 1`,
		targetKind, targetID,
	).Scan(&sum.OpID, &sum.State, &sum.ResultVersion, &wmJSON, &sum.Error, &sum.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if wmJSON != "" && wmJSON != "{}" {
		var wm map[string]string
		if json.Unmarshal([]byte(wmJSON), &wm) == nil && len(wm) > 0 {
			sum.SettledWatermarks = wm
		}
	}
	return &sum, nil
}

// LatestTargetOperations returns the latest OperationSummary keyed by target_id for targetKind.
func (s *Store) LatestTargetOperations(ctx context.Context, targetKind string) (map[string]*OperationSummary, error) {
	if s == nil {
		return nil, nil
	}
	_, rdb, err := s.AuxDB(false)
	if err != nil || rdb == nil {
		return nil, err
	}
	rows, err := rdb.QueryContext(ctx,
		`SELECT target_id, op_id, state, result_version, settled_watermarks_json, error, updated_at
		 FROM operations
		 WHERE target_kind = ?
		 ORDER BY updated_at DESC, rowid DESC`,
		targetKind,
	)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	out := map[string]*OperationSummary{}
	for rows.Next() {
		var targetID, wmJSON string
		var sum OperationSummary
		if err := rows.Scan(&targetID, &sum.OpID, &sum.State, &sum.ResultVersion, &wmJSON, &sum.Error, &sum.UpdatedAt); err != nil {
			return nil, err
		}
		if _, exists := out[targetID]; exists {
			continue
		}
		if wmJSON != "" && wmJSON != "{}" {
			var wm map[string]string
			if json.Unmarshal([]byte(wmJSON), &wm) == nil && len(wm) > 0 {
				sum.SettledWatermarks = wm
			}
		}
		cp := sum
		out[targetID] = &cp
	}
	return out, rows.Err()
}
