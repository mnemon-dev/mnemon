package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// This is an index over successful extractions, not a second copy of text.
// A hit only restores the original boundary. Reuse still requires the full
// model input and all live evidence to match the extraction key.
const spanIndexSchema = `CREATE TABLE IF NOT EXISTS horizon_extraction_spans (
 record_id TEXT PRIMARY KEY, cache_key TEXT NOT NULL, ordinal INTEGER NOT NULL, total INTEGER NOT NULL
);`

const extractionsAndBackfillSchema = spanIndexSchema + `
CREATE TABLE IF NOT EXISTS horizon_extractions (
	cache_key TEXT PRIMARY KEY,
	source_id TEXT NOT NULL DEFAULT '',
	model_sig TEXT NOT NULL DEFAULT '',
	records_json TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_horizon_extractions_source ON horizon_extractions(source_id);

CREATE TABLE IF NOT EXISTS horizon_link_backfills (
	scope_key TEXT NOT NULL DEFAULT '',
	extraction_key TEXT NOT NULL,
	backfill_id TEXT NOT NULL DEFAULT '',
	scope_json TEXT NOT NULL DEFAULT '',
	source_id TEXT NOT NULL DEFAULT '',
	records_json TEXT NOT NULL,
	batch_memory_json TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	reason TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	verified_at TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(scope_key, extraction_key)
);
CREATE INDEX IF NOT EXISTS idx_horizon_link_backfills_scope_status ON horizon_link_backfills(scope_key, status, created_at);
`

var ErrBackfillConcurrentConflict = errors.New("link backfill state changed concurrently")

// UnresolvedLinkBackfill reports a legacy pending backfill row whose scope_key
// does not match any recoverable scope_json and is preserved intact for inspection.
type UnresolvedLinkBackfill struct {
	ScopeKey      string `json:"scopeKey"`
	ExtractionKey string `json:"extractionKey"`
	BackfillID    string `json:"backfillId,omitempty"`
	ScopeJSON     string `json:"scopeJson,omitempty"`
	Status        string `json:"status"`
	CreatedAt     string `json:"createdAt"`
}

func migrateLinkBackfillsSchemaTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, spanIndexSchema); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS horizon_extractions (
	cache_key TEXT PRIMARY KEY,
	source_id TEXT NOT NULL DEFAULT '',
	model_sig TEXT NOT NULL DEFAULT '',
	records_json TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_horizon_extractions_source ON horizon_extractions(source_id);`); err != nil {
		return err
	}

	rows, err := tx.QueryContext(ctx, `SELECT name, pk FROM pragma_table_info('horizon_link_backfills')`)
	if err != nil {
		return err
	}
	colCount := 0
	hasScopeJSON := false
	scopeKeyPK := 0
	extractKeyPK := 0
	backfillIDPK := 0
	for rows.Next() {
		var name string
		var pk int
		if err := rows.Scan(&name, &pk); err != nil {
			rows.Close()
			return err
		}
		colCount++
		switch name {
		case "scope_json":
			hasScopeJSON = true
		case "scope_key":
			scopeKeyPK = pk
		case "extraction_key":
			extractKeyPK = pk
		case "backfill_id":
			backfillIDPK = pk
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if colCount == 0 {
		_, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS horizon_link_backfills (
	scope_key TEXT NOT NULL DEFAULT '',
	extraction_key TEXT NOT NULL,
	backfill_id TEXT NOT NULL DEFAULT '',
	scope_json TEXT NOT NULL DEFAULT '',
	source_id TEXT NOT NULL DEFAULT '',
	records_json TEXT NOT NULL,
	batch_memory_json TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	reason TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	verified_at TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(scope_key, extraction_key)
);
CREATE INDEX IF NOT EXISTS idx_horizon_link_backfills_scope_status ON horizon_link_backfills(scope_key, status, created_at);`)
		return err
	}

	if scopeKeyPK == 0 || extractKeyPK == 0 || backfillIDPK != 0 {
		scopeJSONExpr := "''"
		if hasScopeJSON {
			scopeJSONExpr = "COALESCE(scope_json, '')"
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS horizon_link_backfills_v3_mig`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
CREATE TABLE horizon_link_backfills_v3_mig (
	scope_key TEXT NOT NULL DEFAULT '',
	extraction_key TEXT NOT NULL,
	backfill_id TEXT NOT NULL DEFAULT '',
	scope_json TEXT NOT NULL DEFAULT '',
	source_id TEXT NOT NULL DEFAULT '',
	records_json TEXT NOT NULL,
	batch_memory_json TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	reason TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	verified_at TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(scope_key, extraction_key)
)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT OR REPLACE INTO horizon_link_backfills_v3_mig(
	scope_key, extraction_key, backfill_id, scope_json, source_id, records_json, batch_memory_json, status, reason, created_at, verified_at
)
SELECT
	scope_key,
	COALESCE(NULLIF(extraction_key, ''), backfill_id),
	backfill_id,
	`+scopeJSONExpr+`,
	source_id,
	records_json,
	batch_memory_json,
	status,
	reason,
	created_at,
	verified_at
FROM horizon_link_backfills ORDER BY rowid ASC`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE horizon_link_backfills`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE horizon_link_backfills_v3_mig RENAME TO horizon_link_backfills`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_horizon_link_backfills_scope_status ON horizon_link_backfills(scope_key, status, created_at)`); err != nil {
			return err
		}
	} else if !hasScopeJSON {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE horizon_link_backfills ADD COLUMN scope_json TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return err
		}
	}

	return reconcileLinkBackfillScopesTx(ctx, tx)
}

// reconcileLinkBackfillScopesTx validates every row's (scope_key, scope_json).
// ONLY rows whose scope_json is completely missing (empty) AND whose scope_key
// matches default Scope{} are auto-filled to "{}". Any row with a non-empty
// scope_json that contradicts scope_key (whether default or non-default) is
// left completely untouched so original evidence is preserved and surfaced by
// ListUnresolvedLinkBackfills.
func reconcileLinkBackfillScopesTx(ctx context.Context, tx *sql.Tx) error {
	defaultKey := scopeKey(Scope{})
	rows, err := tx.QueryContext(ctx, `SELECT scope_key, extraction_key, COALESCE(scope_json, '') FROM horizon_link_backfills`)
	if err != nil {
		return err
	}
	type fixRow struct {
		sKey, eKey, newJSON string
	}
	var fixes []fixRow
	for rows.Next() {
		var sKey, eKey, sJSON string
		if err := rows.Scan(&sKey, &eKey, &sJSON); err != nil {
			rows.Close()
			return err
		}
		if strings.TrimSpace(sJSON) == "" && sKey == defaultKey {
			fixes = append(fixes, fixRow{sKey: sKey, eKey: eKey, newJSON: "{}"})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, f := range fixes {
		if _, err := tx.ExecContext(ctx,
			`UPDATE horizon_link_backfills SET scope_json = ? WHERE scope_key = ? AND extraction_key = ?`,
			f.newJSON, f.sKey, f.eKey,
		); err != nil {
			return err
		}
	}
	return nil
}

type DurableExtraction struct {
	SpanIDs     []string `json:"-"`
	CacheKey    string   `json:"cacheKey"`
	SourceID    string   `json:"sourceId,omitempty"`
	ModelSig    string   `json:"modelSig,omitempty"`
	RecordsJSON string   `json:"recordsJson"`
	PayloadJSON string   `json:"payloadJson"`
	CreatedAt   string   `json:"createdAt"`
}

type LinkBackfillRecord struct {
	BackfillID      string `json:"backfillId"`
	ScopeKey        string `json:"scopeKey"`
	ScopeJSON       string `json:"scopeJson,omitempty"`
	SourceID        string `json:"sourceId,omitempty"`
	ExtractionKey   string `json:"extractionKey"`
	RecordsJSON     string `json:"recordsJson"`
	BatchMemoryJSON string `json:"batchMemoryJson"`
	Status          string `json:"status"`
	Reason          string `json:"reason,omitempty"`
	CreatedAt       string `json:"createdAt"`
	VerifiedAt      string `json:"verifiedAt,omitempty"`
}

func ensureExtractionsSchema(ctx context.Context, wdb *sql.DB) error {
	if wdb == nil {
		return errors.New("durable extraction store requires writable AuxDB")
	}
	tx, err := wdb.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := migrateLinkBackfillsSchemaTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ensureExtractionsReady runs schema init/migration at most once per open Store
// instance so hot-path SaveExtraction / EnqueueLinkBackfill writes never scan
// horizon_link_backfills on every call.
func (s *Store) ensureExtractionsReady(ctx context.Context, wdb *sql.DB) error {
	if s != nil && s.extractionsReady.Load() {
		return nil
	}
	if s == nil {
		return ensureExtractionsSchema(ctx, wdb)
	}
	s.extractionsMu.Lock()
	defer s.extractionsMu.Unlock()
	if s.extractionsReady.Load() {
		return nil
	}
	if err := ensureExtractionsSchema(ctx, wdb); err != nil {
		return err
	}
	s.extractionsReady.Store(true)
	return nil
}

func (s *Store) SaveExtraction(ctx context.Context, rec DurableExtraction) error {
	if s == nil || s.ReadOnly() || strings.TrimSpace(rec.CacheKey) == "" {
		return nil
	}
	wdb, _, err := s.AuxDB(true)
	if err != nil || wdb == nil {
		return err
	}
	if err := s.ensureExtractionsReady(ctx, wdb); err != nil {
		return err
	}
	now := rec.CreatedAt
	if now == "" {
		now = time.Now().UTC().Format(time.RFC3339Nano)
	}
	tx, err := wdb.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx,
		`INSERT INTO horizon_extractions(cache_key, source_id, model_sig, records_json, payload_json, created_at)
		 VALUES(?, ?, ?, ?, ?, ?)
		 ON CONFLICT(cache_key) DO UPDATE SET
		   payload_json = excluded.payload_json,
		   created_at = excluded.created_at`,
		rec.CacheKey, rec.SourceID, rec.ModelSig, rec.RecordsJSON, rec.PayloadJSON, now,
	)
	if err != nil {
		return err
	}
	if len(rec.SpanIDs) > 0 {
		stmt, e := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO horizon_extraction_spans(record_id,cache_key,ordinal,total) VALUES(?,?,?,?)`)
		if e != nil {
			return e
		}
		defer stmt.Close()
		for i, id := range rec.SpanIDs {
			if _, e = stmt.ExecContext(ctx, id, rec.CacheKey, i, len(rec.SpanIDs)); e != nil {
				return e
			}
		}
	}
	return tx.Commit()
}

// ExtractionGroups returns only complete sets present in this authorized
// work list. Partial, replaced or deleted groups never restore stale context.
func (s *Store) ExtractionGroups(ctx context.Context, pending []PendingRecord) (map[string][]PendingRecord, error) {
	var ids []any
	live := map[string]PendingRecord{}
	for _, r := range pending {
		if r.Span != nil {
			ids = append(ids, r.ID)
			live[r.ID] = r
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	w, r, err := s.AuxDB(false)
	if err != nil {
		return nil, err
	}
	if r == nil {
		r = w
	}
	if r == nil {
		return nil, nil
	}
	groups := map[string][]PendingRecord{}
	counts := map[string]int{}
	for len(ids) > 0 {
		n := min(len(ids), 500)
		rows, err := r.QueryContext(ctx, "SELECT record_id,cache_key,ordinal,total FROM horizon_extraction_spans WHERE record_id IN ("+strings.Repeat("?,", n-1)+"?)", ids[:n]...)
		if err != nil {
			if strings.Contains(err.Error(), "no such table") {
				return nil, nil
			}
			return nil, err
		}
		for rows.Next() {
			var id, key string
			var i, total int
			if err = rows.Scan(&id, &key, &i, &total); err != nil {
				rows.Close()
				return nil, err
			}
			if total > len(live) || i < 0 || i >= total {
				continue
			}
			if groups[key] == nil {
				groups[key] = make([]PendingRecord, total)
			}
			if len(groups[key]) != total || groups[key][i].ID != "" {
				continue
			}
			groups[key][i] = live[id]
			counts[key]++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	for k, rows := range groups {
		if counts[k] != len(rows) {
			delete(groups, k)
		}
	}
	return groups, nil
}

func (s *Store) LoadExtraction(ctx context.Context, cacheKey string) (DurableExtraction, bool, error) {
	if s == nil || strings.TrimSpace(cacheKey) == "" {
		return DurableExtraction{}, false, nil
	}
	wdb, rdb, err := s.AuxDB(false)
	if err != nil || (wdb == nil && rdb == nil) {
		return DurableExtraction{}, false, nil
	}
	q := rdb
	if q == nil {
		q = wdb
	}
	var out DurableExtraction
	err = q.QueryRowContext(ctx,
		`SELECT cache_key, source_id, model_sig, records_json, payload_json, created_at
		 FROM horizon_extractions WHERE cache_key = ?`,
		cacheKey,
	).Scan(&out.CacheKey, &out.SourceID, &out.ModelSig, &out.RecordsJSON, &out.PayloadJSON, &out.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return DurableExtraction{}, false, nil
	}
	if err != nil {
		return DurableExtraction{}, false, err
	}
	return out, true, nil
}

func (s *Store) CountExtractions(ctx context.Context) int {
	if s == nil {
		return 0
	}
	wdb, rdb, err := s.AuxDB(false)
	if err != nil || (wdb == nil && rdb == nil) {
		return 0
	}
	q := rdb
	if q == nil {
		q = wdb
	}
	var n int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM horizon_extractions`).Scan(&n); err != nil {
		return 0
	}
	return n
}

func enqueueLinkBackfillExec(ctx context.Context, exec sqlExecer, scope Scope, rec LinkBackfillRecord) error {
	extKey := strings.TrimSpace(rec.ExtractionKey)
	if extKey == "" {
		extKey = strings.TrimSpace(rec.BackfillID)
	}
	if extKey == "" {
		return nil
	}
	scope.SourceIDs = nil
	sKey := scopeKey(scope)
	scopeRaw, _ := json.Marshal(scope)
	bfID := strings.TrimSpace(rec.BackfillID)
	if bfID == "" || bfID == extKey {
		bfID = sKey[:min(16, len(sKey))] + ":" + extKey
	}
	now := rec.CreatedAt
	if now == "" {
		now = time.Now().UTC().Format(time.RFC3339Nano)
	}
	status := rec.Status
	if status == "" {
		status = "pending"
	}
	_, err := exec.ExecContext(ctx,
		`INSERT INTO horizon_link_backfills(
		   scope_key, extraction_key, backfill_id, scope_json, source_id, records_json, batch_memory_json, status, reason, created_at, verified_at
		 ) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')
		 ON CONFLICT(scope_key, extraction_key) DO UPDATE SET
		   backfill_id = excluded.backfill_id,
		   scope_json = CASE WHEN excluded.scope_json <> '' THEN excluded.scope_json ELSE horizon_link_backfills.scope_json END,
		   batch_memory_json = excluded.batch_memory_json,
		   status = CASE WHEN horizon_link_backfills.status = 'verified' THEN 'verified' ELSE excluded.status END,
		   reason = excluded.reason`,
		sKey, extKey, bfID, string(scopeRaw), rec.SourceID, rec.RecordsJSON, rec.BatchMemoryJSON, status, rec.Reason, now,
	)
	return err
}

func (s *Store) EnqueueLinkBackfill(ctx context.Context, scope Scope, rec LinkBackfillRecord) error {
	if s == nil || s.ReadOnly() || (strings.TrimSpace(rec.ExtractionKey) == "" && strings.TrimSpace(rec.BackfillID) == "") {
		return nil
	}
	wdb, _, err := s.AuxDB(true)
	if err != nil || wdb == nil {
		return err
	}
	if err := s.ensureExtractionsReady(ctx, wdb); err != nil {
		return err
	}
	return enqueueLinkBackfillExec(ctx, wdb, scope, rec)
}

func (s *Store) ListPendingLinkBackfills(ctx context.Context, scope Scope) ([]LinkBackfillRecord, error) {
	if s == nil {
		return nil, nil
	}
	wdb, rdb, err := s.AuxDB(false)
	if err != nil || (wdb == nil && rdb == nil) {
		return nil, nil
	}
	q := rdb
	if q == nil {
		q = wdb
	}
	scope.SourceIDs = nil
	sKey := scopeKey(scope)
	rows, err := q.QueryContext(ctx,
		`SELECT backfill_id, scope_key, COALESCE(scope_json, ''), source_id, extraction_key, records_json, batch_memory_json, status, reason, created_at, verified_at
		 FROM horizon_link_backfills
		 WHERE scope_key = ? AND status = 'pending'
		 ORDER BY created_at ASC, extraction_key ASC`,
		sKey,
	)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []LinkBackfillRecord
	for rows.Next() {
		var r LinkBackfillRecord
		if sErr := rows.Scan(
			&r.BackfillID, &r.ScopeKey, &r.ScopeJSON, &r.SourceID, &r.ExtractionKey,
			&r.RecordsJSON, &r.BatchMemoryJSON, &r.Status, &r.Reason, &r.CreatedAt, &r.VerifiedAt,
		); sErr == nil {
			out = append(out, r)
		}
	}
	return out, nil
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func markLinkBackfillsVerifiedForScopeExec(ctx context.Context, exec sqlExecer, scope Scope, keys []string) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	scope.SourceIDs = nil
	sKey := scopeKey(scope)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var updated int64
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		res, err := exec.ExecContext(ctx,
			`UPDATE horizon_link_backfills
			 SET status = 'verified', verified_at = ?
			 WHERE scope_key = ? AND (extraction_key = ? OR backfill_id = ?) AND status = 'pending'`,
			now, sKey, key, key,
		)
		if err != nil {
			return updated, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated += n
		}
	}
	return updated, nil
}

func (s *Store) MarkLinkBackfillVerified(ctx context.Context, backfillID string) error {
	if s == nil || s.ReadOnly() || strings.TrimSpace(backfillID) == "" {
		return nil
	}
	wdb, _, err := s.AuxDB(true)
	if err != nil || wdb == nil {
		return err
	}
	if err := s.ensureExtractionsReady(ctx, wdb); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = wdb.ExecContext(ctx,
		`UPDATE horizon_link_backfills SET status = 'verified', verified_at = ? WHERE (backfill_id = ? OR extraction_key = ?) AND status = 'pending'`,
		now, strings.TrimSpace(backfillID), strings.TrimSpace(backfillID),
	)
	return err
}

func (s *Store) MarkLinkBackfillsVerifiedForScope(ctx context.Context, scope Scope, extractionKeys []string) (int64, error) {
	if s == nil || s.ReadOnly() || len(extractionKeys) == 0 {
		return 0, nil
	}
	wdb, _, err := s.AuxDB(true)
	if err != nil || wdb == nil {
		return 0, err
	}
	if err := s.ensureExtractionsReady(ctx, wdb); err != nil {
		return 0, err
	}
	return markLinkBackfillsVerifiedForScopeExec(ctx, wdb, scope, extractionKeys)
}

func (s *Store) MarkLinkBackfillsVerified(ctx context.Context, backfillIDs []string) error {
	for _, id := range backfillIDs {
		if err := s.MarkLinkBackfillVerified(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// MarkLinkBackfillCorrupt transitions a pending backfill row whose payload cannot
// be parsed into status='corrupt' while preserving its original records_json and
// batch_memory_json for inspection or repair (never silently marking it verified).
func (s *Store) MarkLinkBackfillCorrupt(ctx context.Context, scope Scope, extractionKey, reason string) error {
	if s == nil || s.ReadOnly() || strings.TrimSpace(extractionKey) == "" {
		return nil
	}
	wdb, _, err := s.AuxDB(true)
	if err != nil || wdb == nil {
		return err
	}
	if err := s.ensureExtractionsReady(ctx, wdb); err != nil {
		return err
	}
	scope.SourceIDs = nil
	sKey := scopeKey(scope)
	key := strings.TrimSpace(extractionKey)
	_, err = wdb.ExecContext(ctx,
		`UPDATE horizon_link_backfills
		 SET status = 'corrupt', reason = ?
		 WHERE scope_key = ? AND (extraction_key = ? OR backfill_id = ?) AND status = 'pending'`,
		reason, sKey, key, key,
	)
	return err
}

func (s *Store) HasPendingLinkBackfills(ctx context.Context) bool {
	if s == nil {
		return false
	}
	wdb, rdb, err := s.AuxDB(false)
	if err != nil || (wdb == nil && rdb == nil) {
		return false
	}
	q := rdb
	if q == nil {
		q = wdb
	}
	var one int
	err = q.QueryRowContext(ctx, `SELECT 1 FROM horizon_link_backfills WHERE status = 'pending' LIMIT 1`).Scan(&one)
	return err == nil && one == 1
}

// ListPendingLinkBackfillScopes returns every distinct scope that has pending
// backfills AND a verified scope_json matching scope_key (or default Scope{}).
// Unrecoverable legacy rows with non-default scope_key and blank/mismatched
// scope_json are never misrouted to Scope{} and can be inspected via
// ListUnresolvedLinkBackfills.
func (s *Store) ListPendingLinkBackfillScopes(ctx context.Context) ([]Scope, error) {
	if s == nil {
		return nil, nil
	}
	wdb, rdb, err := s.AuxDB(false)
	if err != nil || (wdb == nil && rdb == nil) {
		return nil, nil
	}
	q := rdb
	if q == nil {
		q = wdb
	}
	defaultKey := scopeKey(Scope{})
	rows, err := q.QueryContext(ctx,
		`SELECT DISTINCT scope_key, COALESCE(scope_json, '') FROM horizon_link_backfills WHERE status = 'pending' ORDER BY scope_key ASC`,
	)
	if err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "no such table") {
			return nil, nil
		}
		if strings.Contains(low, "no such column") {
			// Legacy table before scope_json existed: only recover default-scope rows;
			// never misattribute non-default scope_keys to Scope{}.
			var one int
			if q.QueryRowContext(ctx, `SELECT 1 FROM horizon_link_backfills WHERE status = 'pending' AND scope_key = ? LIMIT 1`, defaultKey).Scan(&one) == nil && one == 1 {
				return []Scope{{}}, nil
			}
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var scopes []Scope
	seen := map[string]bool{}
	for rows.Next() {
		var sKey, sJSON string
		if sErr := rows.Scan(&sKey, &sJSON); sErr != nil {
			continue
		}
		if seen[sKey] {
			continue
		}
		var sc Scope
		valid := false
		if strings.TrimSpace(sJSON) != "" {
			if json.Unmarshal([]byte(sJSON), &sc) == nil {
				sc.SourceIDs = nil
				if scopeKey(sc) == sKey {
					valid = true
				}
			}
		} else if sKey == defaultKey {
			sc = Scope{}
			valid = true
		}
		if !valid {
			continue
		}
		seen[sKey] = true
		scopes = append(scopes, sc)
	}
	return scopes, nil
}

// ListUnresolvedLinkBackfills lists link backfill rows whose scope_key cannot be
// reliably matched to scope_json (e.g., legacy non-default workspace/session rows
// preserved intact during schema migration).
func (s *Store) ListUnresolvedLinkBackfills(ctx context.Context) ([]UnresolvedLinkBackfill, error) {
	if s == nil {
		return nil, nil
	}
	wdb, rdb, err := s.AuxDB(false)
	if err != nil || (wdb == nil && rdb == nil) {
		return nil, nil
	}
	q := rdb
	if q == nil {
		q = wdb
	}
	defaultKey := scopeKey(Scope{})
	rows, err := q.QueryContext(ctx,
		`SELECT scope_key, extraction_key, backfill_id, COALESCE(scope_json, ''), status, created_at
		 FROM horizon_link_backfills ORDER BY created_at ASC, scope_key ASC, extraction_key ASC`,
	)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []UnresolvedLinkBackfill
	for rows.Next() {
		var u UnresolvedLinkBackfill
		if err := rows.Scan(&u.ScopeKey, &u.ExtractionKey, &u.BackfillID, &u.ScopeJSON, &u.Status, &u.CreatedAt); err != nil {
			return nil, err
		}
		valid := false
		if strings.TrimSpace(u.ScopeJSON) != "" {
			var parsed Scope
			if json.Unmarshal([]byte(u.ScopeJSON), &parsed) == nil {
				parsed.SourceIDs = nil
				if scopeKey(parsed) == u.ScopeKey {
					valid = true
				}
			}
		} else if u.ScopeKey == defaultKey {
			valid = true
		}
		if !valid {
			out = append(out, u)
		}
	}
	return out, rows.Err()
}

func (s *Store) CountPendingLinkBackfills(ctx context.Context, scope Scope) int {
	if s == nil {
		return 0
	}
	wdb, rdb, err := s.AuxDB(false)
	if err != nil || (wdb == nil && rdb == nil) {
		return 0
	}
	q := rdb
	if q == nil {
		q = wdb
	}
	scope.SourceIDs = nil
	var n int
	if err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM horizon_link_backfills WHERE scope_key = ? AND status = 'pending'`,
		scopeKey(scope),
	).Scan(&n); err != nil {
		return 0
	}
	return n
}

func MarshalBatchRecordsJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
