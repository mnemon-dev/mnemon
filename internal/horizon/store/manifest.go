package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	ErrViewVersionNotFound          = errors.New("view version not found")
	ErrViewVersionConflict          = errors.New("view publication generation already exists with different content")
	ErrViewVersionMigrationConflict = errors.New("view_versions migration conflict")
)

// DependencyMember records the versioned input state of one Source
// member captured in a View's DependencyManifest.
type DependencyMember struct {
	SourceID         string `json:"sourceId"`
	SourceVersion    string `json:"sourceVersion,omitempty"`
	Kind             string `json:"kind,omitempty"`
	Mode             string `json:"mode,omitempty"`
	PinnedVersion    string `json:"pinnedVersion,omitempty"`
	ViewID           string `json:"viewId,omitempty"`
	ResultVersion    string `json:"resultVersion,omitempty"`
	MaxRecordVersion int64  `json:"maxRecordVersion,omitempty"`
	ActiveRecords    int    `json:"activeRecords,omitempty"`
	SliceDigest      string `json:"sliceDigest,omitempty"`
	ConsolidationSig string `json:"consolidationSig,omitempty"`
}

// DependencyManifest captures the full input scope, member versions,
// processing/build rules, delivery policy, and covered mandatory corrections
// used to produce a candidate or published View result.
type DependencyManifest struct {
	RawRevision           string             `json:"rawRevision"`
	IndexRevision         string             `json:"indexRevision,omitempty"`
	MaterialVersion       string             `json:"materialVersion"`
	Members               []DependencyMember `json:"members,omitempty"`
	AttachmentWatermark   int64              `json:"attachmentWatermark,omitempty"`
	CoveredDeltaIDs       []string           `json:"coveredDeltaIds,omitempty"`
	ConsolidationSig      string             `json:"consolidationSig,omitempty"`
	BuildSignature        string             `json:"buildSignature,omitempty"`
	DeliveryPolicyVersion string             `json:"deliveryPolicyVersion,omitempty"`
	BuiltMask             bool               `json:"builtMask"`
	TaskDigest            string             `json:"taskDigest,omitempty"`
	MaxItems              int                `json:"maxItems,omitempty"`
	MaxCharacters         int                `json:"maxCharacters,omitempty"`
	MaxCandidates         int                `json:"maxCandidates,omitempty"`
	Preset                string             `json:"preset,omitempty"`
}

// ViewVersionRecord persists an immutable published View version in view_versions,
// uniquely identified by (view_id, scope, generation).
type ViewVersionRecord struct {
	ViewID             string `json:"viewId"`
	ScopeKey           string `json:"scope"`
	Generation         int64  `json:"generation"`
	ResultVersion      string `json:"resultVersion"`
	RawRevision        string `json:"rawRevision,omitempty"`
	SpecVersion        int64  `json:"specVersion"`
	SpecJSON           string `json:"specJson,omitempty"`
	SnapshotJSON       string `json:"-"`
	DependencyManifest string `json:"-"`
	Retained           bool   `json:"retained"`
	PublishedOpID      string `json:"publishedOpId,omitempty"`
	CreatedAt          string `json:"createdAt"`
}

// MaxViewGeneration returns the highest published generation ever recorded for
// (viewID, scopeKeyStr) across view_generation_seq and view_versions, surviving
// View deletion and historical version pruning.
func (s *Store) MaxViewGeneration(ctx context.Context, viewID, scopeKeyStr string) (int64, error) {
	if s == nil || strings.TrimSpace(viewID) == "" {
		return 0, nil
	}
	_, rdb, err := s.AuxDB(false)
	if err != nil || rdb == nil {
		return 0, err
	}
	return maxViewGenerationQuery(ctx, rdb, viewID, scopeKeyStr)
}

func maxViewGenerationQuery(ctx context.Context, q reader, viewID, scopeKeyStr string) (int64, error) {
	var seqMax int64
	if err := q.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(max_generation), 0) FROM view_generation_seq WHERE view_id = ? AND (? = '' OR scope = ?)`,
		viewID, scopeKeyStr, scopeKeyStr,
	).Scan(&seqMax); err != nil && !strings.Contains(err.Error(), "no such table") {
		return 0, err
	}
	var vvMax int64
	if err := q.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(generation), 0) FROM view_versions WHERE view_id = ? AND (? = '' OR scope = ?)`,
		viewID, scopeKeyStr, scopeKeyStr,
	).Scan(&vvMax); err != nil && !strings.Contains(err.Error(), "no such table") {
		return 0, err
	}
	if vvMax > seqMax {
		return vvMax, nil
	}
	return seqMax, nil
}

// InsertViewVersionTx records a published View generation inside tx, advances
// the persistent per-(view_id, scope) view_generation_seq high-water mark, and
// prunes excess unretained, unpinned historical publications beyond keepLimit.
// If (view_id, scope, generation) already exists with different content, it
// returns ErrViewVersionConflict instead of silently overwriting or keeping stale data.
func InsertViewVersionTx(ctx context.Context, tx *sql.Tx, rec ViewVersionRecord, keepLimit int) error {
	if strings.TrimSpace(rec.CreatedAt) == "" {
		rec.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	rawRev := strings.TrimSpace(rec.RawRevision)
	if rawRev == "" && rec.DependencyManifest != "" {
		var man struct {
			RawRevision string `json:"rawRevision"`
		}
		if json.Unmarshal([]byte(rec.DependencyManifest), &man) == nil {
			rawRev = man.RawRevision
		}
	}
	ret := 0
	if rec.Retained {
		ret = 1
	}

	var existingResVer, existingSnap, existingRawRev string
	exErr := tx.QueryRowContext(ctx,
		`SELECT result_version, snapshot_json, raw_revision FROM view_versions WHERE view_id = ? AND scope = ? AND generation = ?`,
		rec.ViewID, rec.ScopeKey, rec.Generation,
	).Scan(&existingResVer, &existingSnap, &existingRawRev)
	if exErr == nil {
		if existingResVer != rec.ResultVersion || existingSnap != rec.SnapshotJSON || (rawRev != "" && existingRawRev != "" && existingRawRev != rawRev) {
			return fmt.Errorf("%w: view=%s generation=%d", ErrViewVersionConflict, rec.ViewID, rec.Generation)
		}
		if ret == 1 {
			if _, err := tx.ExecContext(ctx,
				`UPDATE view_versions SET retained = 1 WHERE view_id = ? AND scope = ? AND generation = ?`,
				rec.ViewID, rec.ScopeKey, rec.Generation,
			); err != nil {
				return err
			}
		}
	} else if errors.Is(exErr, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO view_versions(
			   view_id, scope, generation, result_version, raw_revision, spec_version,
			   spec_json, snapshot_json, dependency_manifest_json, retained, published_op_id, created_at
			 ) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rec.ViewID, rec.ScopeKey, rec.Generation, rec.ResultVersion, rawRev, rec.SpecVersion,
			rec.SpecJSON, rec.SnapshotJSON, rec.DependencyManifest, ret, rec.PublishedOpID, rec.CreatedAt,
		); err != nil {
			return err
		}
	} else {
		return exErr
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO view_generation_seq(view_id, scope, max_generation) VALUES(?, ?, ?)
		 ON CONFLICT(view_id, scope) DO UPDATE SET
		   max_generation = CASE WHEN excluded.max_generation > view_generation_seq.max_generation THEN excluded.max_generation ELSE view_generation_seq.max_generation END`,
		rec.ViewID, rec.ScopeKey, rec.Generation,
	); err != nil {
		return err
	}

	if keepLimit <= 0 {
		keepLimit = 8
	}
	// Preserve current generation and retained=1 snapshots.
	rows, err := tx.QueryContext(ctx,
		`SELECT generation FROM view_versions
		 WHERE view_id = ? AND scope = ? AND retained = 0 AND generation != ?
		 ORDER BY generation DESC`,
		rec.ViewID, rec.ScopeKey, rec.Generation,
	)
	if err != nil {
		return err
	}
	var oldUnpinned []int64
	for rows.Next() {
		var gen int64
		if scanErr := rows.Scan(&gen); scanErr != nil {
			rows.Close()
			return scanErr
		}
		oldUnpinned = append(oldUnpinned, gen)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(oldUnpinned) > keepLimit {
		for _, gen := range oldUnpinned[keepLimit:] {
			if _, delErr := tx.ExecContext(ctx,
				`DELETE FROM view_versions WHERE view_id = ? AND scope = ? AND generation = ? AND retained = 0`,
				rec.ViewID, rec.ScopeKey, gen,
			); delErr != nil {
				return delErr
			}
		}
	}
	return nil
}

// SetViewVersionRetainedByGeneration toggles explicit historical retention for one exact generation.
func (s *Store) SetViewVersionRetainedByGeneration(ctx context.Context, viewID, scopeKeyStr string, generation int64, retained bool) error {
	if s == nil || s.readonly {
		return errors.New("store is readonly")
	}
	wdb, _, err := s.AuxDB(true)
	if err != nil {
		return err
	}
	ret := 0
	if retained {
		ret = 1
	}
	res, err := wdb.ExecContext(ctx,
		`UPDATE view_versions SET retained = ? WHERE view_id = ? AND (? = '' OR scope = ?) AND generation = ?`,
		ret, viewID, scopeKeyStr, scopeKeyStr, generation,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrViewVersionNotFound
	}
	return nil
}

// GetViewVersionByGeneration retrieves the exact immutable publication identified by (viewID, scopeKeyStr, generation).
func (s *Store) GetViewVersionByGeneration(ctx context.Context, viewID, scopeKeyStr string, generation int64) (ViewVersionRecord, error) {
	if s == nil || strings.TrimSpace(viewID) == "" || generation <= 0 {
		return ViewVersionRecord{}, ErrViewVersionNotFound
	}
	_, rdb, err := s.AuxDB(false)
	if err != nil || rdb == nil {
		return ViewVersionRecord{}, ErrViewVersionNotFound
	}
	var rec ViewVersionRecord
	var ret int
	var query string
	var args []any
	if scopeKeyStr != "" {
		query = `SELECT view_id, scope, generation, result_version, raw_revision, spec_version, spec_json, snapshot_json, dependency_manifest_json, retained, published_op_id, created_at
		         FROM view_versions WHERE view_id = ? AND scope = ? AND generation = ? LIMIT 1`
		args = []any{viewID, scopeKeyStr, generation}
	} else {
		query = `SELECT view_id, scope, generation, result_version, raw_revision, spec_version, spec_json, snapshot_json, dependency_manifest_json, retained, published_op_id, created_at
		         FROM view_versions WHERE view_id = ? AND generation = ? ORDER BY rowid DESC LIMIT 1`
		args = []any{viewID, generation}
	}
	err = rdb.QueryRowContext(ctx, query, args...).Scan(
		&rec.ViewID, &rec.ScopeKey, &rec.Generation, &rec.ResultVersion, &rec.RawRevision, &rec.SpecVersion,
		&rec.SpecJSON, &rec.SnapshotJSON, &rec.DependencyManifest, &ret, &rec.PublishedOpID, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return ViewVersionRecord{}, ErrViewVersionNotFound
	}
	rec.Retained = ret != 0
	return rec, err
}

// ListViewVersionsByResultVersion returns all published generations for (viewID, scopeKeyStr)
// whose content version equals resultVersion, ordered newest generation first.
func (s *Store) ListViewVersionsByResultVersion(ctx context.Context, viewID, scopeKeyStr, resultVersion string) ([]ViewVersionRecord, error) {
	if s == nil || strings.TrimSpace(viewID) == "" || strings.TrimSpace(resultVersion) == "" {
		return nil, nil
	}
	_, rdb, err := s.AuxDB(false)
	if err != nil || rdb == nil {
		return nil, nil
	}
	rows, err := rdb.QueryContext(ctx,
		`SELECT view_id, scope, generation, result_version, raw_revision, spec_version, spec_json, snapshot_json, dependency_manifest_json, retained, published_op_id, created_at
		 FROM view_versions
		 WHERE view_id = ? AND (? = '' OR scope = ?) AND result_version = ?
		 ORDER BY generation DESC`,
		viewID, scopeKeyStr, scopeKeyStr, resultVersion,
	)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []ViewVersionRecord
	for rows.Next() {
		var rec ViewVersionRecord
		var ret int
		if err := rows.Scan(
			&rec.ViewID, &rec.ScopeKey, &rec.Generation, &rec.ResultVersion, &rec.RawRevision, &rec.SpecVersion,
			&rec.SpecJSON, &rec.SnapshotJSON, &rec.DependencyManifest, &ret, &rec.PublishedOpID, &rec.CreatedAt,
		); err != nil {
			return nil, err
		}
		rec.Retained = ret != 0
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetViewVersion retrieves the latest immutable published View version matching resultVersion.
func (s *Store) GetViewVersion(ctx context.Context, viewID, scopeKeyStr, resultVersion string) (ViewVersionRecord, error) {
	if s == nil || strings.TrimSpace(viewID) == "" || strings.TrimSpace(resultVersion) == "" {
		return ViewVersionRecord{}, ErrViewVersionNotFound
	}
	_, rdb, err := s.AuxDB(false)
	if err != nil || rdb == nil {
		return ViewVersionRecord{}, ErrViewVersionNotFound
	}
	var rec ViewVersionRecord
	var ret int
	var query string
	var args []any
	if scopeKeyStr != "" {
		query = `SELECT view_id, scope, generation, result_version, raw_revision, spec_version, spec_json, snapshot_json, dependency_manifest_json, retained, published_op_id, created_at
		         FROM view_versions WHERE view_id = ? AND scope = ? AND result_version = ? ORDER BY generation DESC LIMIT 1`
		args = []any{viewID, scopeKeyStr, resultVersion}
	} else {
		query = `SELECT view_id, scope, generation, result_version, raw_revision, spec_version, spec_json, snapshot_json, dependency_manifest_json, retained, published_op_id, created_at
		         FROM view_versions WHERE view_id = ? AND result_version = ? ORDER BY generation DESC LIMIT 1`
		args = []any{viewID, resultVersion}
	}
	err = rdb.QueryRowContext(ctx, query, args...).Scan(
		&rec.ViewID, &rec.ScopeKey, &rec.Generation, &rec.ResultVersion, &rec.RawRevision, &rec.SpecVersion,
		&rec.SpecJSON, &rec.SnapshotJSON, &rec.DependencyManifest, &ret, &rec.PublishedOpID, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return ViewVersionRecord{}, ErrViewVersionNotFound
	}
	rec.Retained = ret != 0
	return rec, err
}

// ListViewVersions lists published versions retained for (viewID, scopeKeyStr) ordered newest first.
func (s *Store) ListViewVersions(ctx context.Context, viewID, scopeKeyStr string) ([]ViewVersionRecord, error) {
	if s == nil || strings.TrimSpace(viewID) == "" {
		return nil, ErrViewVersionNotFound
	}
	_, rdb, err := s.AuxDB(false)
	if err != nil || rdb == nil {
		return nil, nil
	}
	rows, err := rdb.QueryContext(ctx,
		`SELECT view_id, scope, generation, result_version, raw_revision, spec_version, spec_json, snapshot_json, dependency_manifest_json, retained, published_op_id, created_at
		 FROM view_versions WHERE view_id = ? AND (? = '' OR scope = ?) ORDER BY generation DESC`,
		viewID, scopeKeyStr, scopeKeyStr,
	)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []ViewVersionRecord
	for rows.Next() {
		var rec ViewVersionRecord
		var ret int
		if err := rows.Scan(
			&rec.ViewID, &rec.ScopeKey, &rec.Generation, &rec.ResultVersion, &rec.RawRevision, &rec.SpecVersion,
			&rec.SpecJSON, &rec.SnapshotJSON, &rec.DependencyManifest, &ret, &rec.PublishedOpID, &rec.CreatedAt,
		); err != nil {
			return nil, err
		}
		rec.Retained = ret != 0
		out = append(out, rec)
	}
	return out, rows.Err()
}

// SetViewVersionRetained toggles explicit historical retention for resultVersion.
func (s *Store) SetViewVersionRetained(ctx context.Context, viewID, scopeKeyStr, resultVersion string, retained bool) error {
	if s == nil || s.readonly {
		return errors.New("store is readonly")
	}
	wdb, _, err := s.AuxDB(true)
	if err != nil {
		return err
	}
	ret := 0
	if retained {
		ret = 1
	}
	res, err := wdb.ExecContext(ctx,
		`UPDATE view_versions SET retained = ? WHERE view_id = ? AND (? = '' OR scope = ?) AND result_version = ?`,
		ret, viewID, scopeKeyStr, scopeKeyStr, resultVersion,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrViewVersionNotFound
	}
	return nil
}

// RedactedResultEnvelope replaces cached body content in invalidated
// operations.result_json / view_candidates.snapshot_json without erasing billing/audit ledger rows.
type RedactedResultEnvelope struct {
	Redacted      bool     `json:"_redacted"`
	Reason        string   `json:"reason"`
	OpID          string   `json:"opId,omitempty"`
	ResultVersion string   `json:"resultVersion,omitempty"`
	SourceIDs     []string `json:"sourceIds,omitempty"`
	RedactedAt    string   `json:"redactedAt"`
}

// RedactOperationCachePayloads scrubs cached plaintext content from
// operations.result_json (for target_kind='source_search') and view_candidates.snapshot_json
// when sourceIDs are mutated/deleted or when maskUpgraded is true (global mask upgrade).
// Billing ledger rows (ops_steps, settled_watermarks_json, state) remain intact.
func (s *Store) RedactOperationCachePayloads(ctx context.Context, reason string, sourceIDs []string, maskUpgraded bool) error {
	if s == nil || s.readonly {
		return nil
	}
	wdb, _, err := s.AuxDB(false)
	if err != nil || wdb == nil {
		return err
	}
	srcSet := map[string]bool{}
	for _, sid := range sourceIDs {
		if sid != "" {
			srcSet[sid] = true
		}
	}
	tx, err := wdb.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	rows, err := tx.QueryContext(ctx,
		`SELECT op_id, target_id, result_version, result_json FROM operations
		 WHERE target_kind IN (?, ?) AND state = ? AND result_json != ''`,
		TargetSourceSearch, TargetLiteSearch, OpStateSucceeded,
	)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil
		}
		return err
	}
	type pendingRedact struct {
		opID      string
		sourceIDs []string
		resVer    string
	}
	var toRedact []pendingRedact
	for rows.Next() {
		var opID, targetID, resVer, resJSON string
		if err := rows.Scan(&opID, &targetID, &resVer, &resJSON); err != nil {
			rows.Close()
			return err
		}
		var marker struct {
			Redacted  bool `json:"_redacted"`
			BuiltMask *bool `json:"builtMask,omitempty"`
		}
		_ = json.Unmarshal([]byte(resJSON), &marker)
		if marker.Redacted {
			continue
		}
		opSrcs := strings.Split(targetID, ",")
		match := false
		if len(srcSet) > 0 {
			for _, sid := range opSrcs {
				if srcSet[strings.TrimSpace(sid)] {
					match = true
					break
				}
			}
		} else if maskUpgraded {
			if marker.BuiltMask == nil || !*marker.BuiltMask {
				match = true
			}
		}
		if match {
			toRedact = append(toRedact, pendingRedact{opID: opID, sourceIDs: opSrcs, resVer: resVer})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, item := range toRedact {
		raw, _ := json.Marshal(RedactedResultEnvelope{
			Redacted:      true,
			Reason:        reason,
			OpID:          item.opID,
			ResultVersion: item.resVer,
			SourceIDs:     item.sourceIDs,
			RedactedAt:    now,
		})
		if _, err := tx.ExecContext(ctx,
			`UPDATE operations SET result_json = ?, updated_at = ? WHERE op_id = ?`,
			string(raw), now, item.opID,
		); err != nil {
			return err
		}
	}

	return tx.Commit()
}
