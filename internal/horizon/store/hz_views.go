package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const hzViewsSchema = `
CREATE TABLE IF NOT EXISTS hz_records (
	record_id    TEXT PRIMARY KEY,
	workspace_id TEXT NOT NULL DEFAULT '',
	source_id    TEXT NOT NULL DEFAULT '',
	locator      TEXT NOT NULL DEFAULT '',
	content_hash TEXT NOT NULL DEFAULT '',
	role         TEXT NOT NULL DEFAULT '',
	created_at   TEXT NOT NULL DEFAULT '',
	rev          INTEGER NOT NULL DEFAULT 0,
	consolidated INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS hz_records_locator_idx   ON hz_records(locator);
CREATE INDEX IF NOT EXISTS hz_records_workspace_idx ON hz_records(workspace_id);

CREATE TABLE IF NOT EXISTS hz_chunks (
	chunk_id        TEXT PRIMARY KEY,
	record_id       TEXT NOT NULL,
	start_byte      INTEGER NOT NULL DEFAULT 0,
	end_byte        INTEGER NOT NULL DEFAULT 0,
	content_preview TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS hz_chunks_record_idx ON hz_chunks(record_id);

CREATE TABLE IF NOT EXISTS hz_threads (
	thread_id    TEXT PRIMARY KEY,
	workspace_id TEXT NOT NULL DEFAULT '',
	title        TEXT NOT NULL DEFAULT '',
	status       TEXT NOT NULL DEFAULT 'active',
	updated_at   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS hz_threads_workspace_idx ON hz_threads(workspace_id);

CREATE TABLE IF NOT EXISTS hz_events (
	event_id   TEXT PRIMARY KEY,
	thread_id  TEXT NOT NULL,
	event_date TEXT NOT NULL DEFAULT '',
	summary    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS hz_events_thread_idx ON hz_events(thread_id);

CREATE TABLE IF NOT EXISTS hz_facts (
	fact_id            TEXT PRIMARY KEY,
	workspace_id       TEXT NOT NULL DEFAULT '',
	key                TEXT NOT NULL,
	value              TEXT NOT NULL,
	status             TEXT NOT NULL DEFAULT 'confirmed',
	supersedes_fact_id TEXT NOT NULL DEFAULT '',
	updated_at         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS hz_facts_workspace_key_idx ON hz_facts(workspace_id, key);

CREATE TABLE IF NOT EXISTS hz_directives (
	directive_id TEXT PRIMARY KEY,
	workspace_id TEXT NOT NULL DEFAULT '',
	thread_id    TEXT NOT NULL DEFAULT '',
	text         TEXT NOT NULL,
	date         TEXT NOT NULL DEFAULT '',
	updated_at   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS hz_directives_workspace_idx ON hz_directives(workspace_id);

CREATE TABLE IF NOT EXISTS hz_evidence (
	target_kind TEXT NOT NULL,
	target_id   TEXT NOT NULL,
	chunk_id    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS hz_evidence_target_idx ON hz_evidence(target_kind, target_id);
CREATE INDEX IF NOT EXISTS hz_evidence_chunk_idx  ON hz_evidence(chunk_id);
`

func ensureHzViewsSchemaTx(ctx context.Context, tx *sql.Tx) error {
	var readyCount int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND ((name='hz_records' AND sql LIKE '%consolidated%') OR name IN ('hz_threads','hz_chunks','hz_events','hz_facts','hz_directives','hz_evidence'))`,
	).Scan(&readyCount); err == nil && readyCount == 7 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, hzViewsSchema); err != nil {
		return err
	}
	return ensureHzRecordsConsolidatedColumnTx(ctx, tx)
}

func ensureHzRecordsConsolidatedColumnTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(hz_records)`)
	if err != nil {
		return err
	}
	hasConsolidated := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk) == nil && name == "consolidated" {
			hasConsolidated = true
		}
	}
	_ = rows.Close()
	if hasConsolidated {
		return nil
	}
	_, err = tx.ExecContext(ctx, `ALTER TABLE hz_records ADD COLUMN consolidated INTEGER NOT NULL DEFAULT 0`)
	return err
}

func hzContentHash32(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:16])
}

func hzPreview(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxRunes {
		return s
	}
	pos := 0
	runes := 0
	for pos < len(s) && runes < maxRunes {
		_, w := utf8.DecodeRuneInString(s[pos:])
		pos += w
		runes++
	}
	return s[:pos]
}

func hzRawDataString(data map[string]json.RawMessage, keys ...string) string {
	if len(data) == 0 {
		return ""
	}
	for _, k := range keys {
		raw, ok := data[k]
		if !ok || len(raw) == 0 {
			continue
		}
		var s string
		if unmarshalFastJSONString(raw, &s) == nil && s != "" {
			return s
		}
	}
	return ""
}

func hzRawDataInt(data map[string]json.RawMessage, key string) int {
	if len(data) == 0 {
		return 0
	}
	raw, ok := data[key]
	if !ok || len(raw) == 0 {
		return 0
	}
	trimmed := trimRawJSONSpace(raw)
	if len(trimmed) == 0 {
		return 0
	}
	if n, err := strconv.Atoi(string(trimmed)); err == nil {
		return n
	}
	var f float64
	if json.Unmarshal(trimmed, &f) == nil {
		return int(f)
	}
	return 0
}

func hzRawDataBoolTrue(data map[string]json.RawMessage, key string) bool {
	if len(data) == 0 {
		return false
	}
	raw, ok := data[key]
	if !ok || len(raw) == 0 {
		return false
	}
	return string(trimRawJSONSpace(raw)) == "true"
}

type hzRecordRow struct {
	recordID    string
	workspaceID string
	sourceID    string
	locator     string
	hash        string
	role        string
	createdAt   string
	rev         int64
}

type hzChunkRow struct {
	chunkID   string
	recordID  string
	startByte int
	endByte   int
	preview   string
}

type hzThreadRow struct {
	threadID    string
	workspaceID string
	title       string
	updatedAt   string
}

type hzEventRow struct {
	eventID   string
	threadID  string
	eventDate string
	summary   string
}

type hzFactRow struct {
	factID      string
	workspaceID string
	key         string
	value       string
	status      string
	supersedes  string
	updatedAt   string
}

type hzDirectiveRow struct {
	directiveID string
	workspaceID string
	threadID    string
	text        string
	date        string
	updatedAt   string
}

type hzEvidenceRow struct {
	targetKind string
	targetID   string
	chunkID    string
}

func deleteHzIDsInBatchesTx(ctx context.Context, tx *sql.Tx, ids []string, includeEvidence bool) error {
	for start := 0; start < len(ids); start += 400 {
		batch := ids[start:min(start+400, len(ids))]
		ph := sqlPlaceholders(len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		if includeEvidence {
			if _, err := tx.ExecContext(ctx, "DELETE FROM hz_evidence WHERE chunk_id IN ("+ph+")", args...); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM hz_chunks WHERE chunk_id IN ("+ph+")", args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM hz_chunks WHERE record_id IN ("+ph+")", args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM hz_records WHERE record_id IN ("+ph+")", args...); err != nil {
			return err
		}
	}
	return nil
}

func projectRecordsToHzInTx(ctx context.Context, tx *sql.Tx, values []record, deletedIDs []string, rev int64) error {
	if len(values) == 0 && len(deletedIDs) == 0 {
		return nil
	}
	if len(deletedIDs) > 0 {
		if err := deleteHzIDsInBatchesTx(ctx, tx, deletedIDs, true); err != nil {
			return err
		}
	}

	var softDeletedIDs []string
	recRows := make([]hzRecordRow, 0, len(values))
	chunkRows := make([]hzChunkRow, 0, len(values))

	for _, r := range values {
		if r.Kind != "memory-document" && r.Kind != "memory-record" {
			continue
		}
		content := r.Content
		if !r.HasContent && r.Raw != "" {
			var fallback recordValue
			if err := json.Unmarshal([]byte(r.Raw), &fallback); err != nil {
				continue
			}
			content = fallback.Content
		}
		if hzRawDataBoolTrue(r.Data, "deleted") {
			softDeletedIDs = append(softDeletedIDs, r.ID)
			continue
		}
		wsID := ""
		if r.WorkspaceID != nil {
			wsID = *r.WorkspaceID
		}
		if wsID == "" {
			wsID = hzRawDataString(r.Data, "workspaceId")
		}
		sourceID := hzRawDataString(r.Data, "sourceId")
		locator := hzRawDataString(r.Data, "source", "locator")
		role := hzRawDataString(r.Data, "role")
		createdAt := hzRawDataString(r.Data, "eventAt")
		if createdAt == "" && !strings.HasPrefix(locator, "session://") {
			createdAt = r.CreatedAt
		}

		switch r.Kind {
		case "memory-document":
			hash := hzRawDataString(r.Data, "contentHash")
			if hash == "" {
				hash = hzContentHash32(content)
			}
			recRows = append(recRows, hzRecordRow{
				recordID:    r.ID,
				workspaceID: wsID,
				sourceID:    sourceID,
				locator:     locator,
				hash:        hash,
				role:        role,
				createdAt:   createdAt,
				rev:         rev,
			})
		case "memory-record":
			docID := hzRawDataString(r.Data, "documentID")
			startByte := hzRawDataInt(r.Data, "start")
			endByte := hzRawDataInt(r.Data, "end")
			if endByte <= startByte {
				endByte = startByte + len(content)
			}
			if docID == "" {
				docID = r.ID
				hash := hzRawDataString(r.Data, "contentHash")
				if hash == "" {
					hash = hzContentHash32(content)
				}
				recRows = append(recRows, hzRecordRow{
					recordID:    docID,
					workspaceID: wsID,
					sourceID:    sourceID,
					locator:     locator,
					hash:        hash,
					role:        role,
					createdAt:   createdAt,
					rev:         rev,
				})
			}
			chunkRows = append(chunkRows, hzChunkRow{
				chunkID:   r.ID,
				recordID:  docID,
				startByte: startByte,
				endByte:   endByte,
				preview:   hzPreview(content, 240),
			})
		}
	}

	if len(softDeletedIDs) > 0 {
		if err := deleteHzIDsInBatchesTx(ctx, tx, softDeletedIDs, false); err != nil {
			return err
		}
	}

	if len(recRows) > 0 {
		const recBatchSize = 100
		var qBuilder strings.Builder
		args := make([]any, 0, recBatchSize*8)
		for start := 0; start < len(recRows); start += recBatchSize {
			batch := recRows[start:min(start+recBatchSize, len(recRows))]
			qBuilder.Reset()
			qBuilder.Grow(280 + len(batch)*24)
			qBuilder.WriteString("INSERT INTO hz_records(record_id, workspace_id, source_id, locator, content_hash, role, created_at, rev, consolidated) VALUES ")
			args = args[:0]
			for i, rr := range batch {
				if i > 0 {
					qBuilder.WriteByte(',')
				}
				qBuilder.WriteString("(?,?,?,?,?,?,?,?,0)")
				args = append(args, rr.recordID, rr.workspaceID, rr.sourceID, rr.locator, rr.hash, rr.role, rr.createdAt, rr.rev)
			}
			qBuilder.WriteString(` ON CONFLICT(record_id) DO UPDATE SET
				workspace_id = excluded.workspace_id,
				source_id = excluded.source_id,
				locator = excluded.locator,
				content_hash = excluded.content_hash,
				role = excluded.role,
				created_at = excluded.created_at,
				rev = excluded.rev,
				consolidated = CASE WHEN hz_records.content_hash = excluded.content_hash THEN hz_records.consolidated ELSE 0 END`)
			if _, err := tx.ExecContext(ctx, qBuilder.String(), args...); err != nil {
				return fmt.Errorf("project hz_records batch: %w", err)
			}
		}
	}

	if len(chunkRows) > 0 {
		const chunkBatchSize = 150
		var qBuilder strings.Builder
		args := make([]any, 0, chunkBatchSize*5)
		for start := 0; start < len(chunkRows); start += chunkBatchSize {
			batch := chunkRows[start:min(start+chunkBatchSize, len(chunkRows))]
			qBuilder.Reset()
			qBuilder.Grow(220 + len(batch)*16)
			qBuilder.WriteString("INSERT INTO hz_chunks(chunk_id, record_id, start_byte, end_byte, content_preview) VALUES ")
			args = args[:0]
			for i, cr := range batch {
				if i > 0 {
					qBuilder.WriteByte(',')
				}
				qBuilder.WriteString("(?,?,?,?,?)")
				args = append(args, cr.chunkID, cr.recordID, cr.startByte, cr.endByte, cr.preview)
			}
			qBuilder.WriteString(` ON CONFLICT(chunk_id) DO UPDATE SET
				record_id = excluded.record_id,
				start_byte = excluded.start_byte,
				end_byte = excluded.end_byte,
				content_preview = excluded.content_preview`)
			if _, err := tx.ExecContext(ctx, qBuilder.String(), args...); err != nil {
				return fmt.Errorf("project hz_chunks batch: %w", err)
			}
		}
	}
	return nil
}

func hzWorkspaceIDForScope(scope Scope) string {
	if scope.WorkspaceID != nil && *scope.WorkspaceID != "" {
		return *scope.WorkspaceID
	}
	return scopeKey(scope)
}

func collectMemoryCitedRefs(mem TimelineMemory, factKeys []string) []string {
	capHint := len(mem.Events)*2 + len(factKeys)*2 + len(mem.Directives)*2
	if capHint == 0 {
		return nil
	}
	seen := make(map[string]bool, capHint)
	refs := make([]string, 0, capHint)
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			refs = append(refs, id)
		}
	}
	for _, ev := range mem.Events {
		for _, rid := range ev.Records {
			add(rid)
		}
	}
	for _, key := range factKeys {
		for _, fv := range mem.Facts[key] {
			for _, rid := range fv.Records {
				add(rid)
			}
		}
	}
	for _, dir := range mem.Directives {
		for _, rid := range dir.Records {
			add(strings.TrimSpace(rid))
		}
	}
	return refs
}

func projectTimelineToHzInTx(ctx context.Context, tx *sql.Tx, scope Scope, state TimelineState) error {
	if err := ensureHzViewsSchemaTx(ctx, tx); err != nil {
		return err
	}
	wsID := hzWorkspaceIDForScope(scope)
	now := time.Now().UTC().Format(time.RFC3339Nano)

	if err := validateBindings(ctx, tx, wsID, state.Memory); err != nil {
		return err
	}
	if err := clearWorkspaceHzTimelineTx(ctx, tx, wsID); err != nil {
		return err
	}
	factKeys := orderedFactKeys(state.Memory)
	citedRefs := collectMemoryCitedRefs(state.Memory, factKeys)
	originTimeByRef := loadHzOriginTimeForRefsTx(ctx, tx, citedRefs)

	var evidenceRows []hzEvidenceRow
	evCap := len(state.Memory.Events)*4 + len(factKeys)*2 + len(state.Memory.Directives)*2
	if evCap > 0 {
		evidenceRows = make([]hzEvidenceRow, 0, evCap)
	}

	var err error
	evidenceRows, err = insertHzThreadsAndEventsTx(ctx, tx, wsID, now, state.Memory, originTimeByRef, evidenceRows)
	if err != nil {
		return err
	}
	evidenceRows, err = insertHzFactsChronologicallyTx(ctx, tx, wsID, now, state.Memory.Facts, factKeys, originTimeByRef, evidenceRows)
	if err != nil {
		return err
	}
	evidenceRows, err = insertHzDirectivesTx(ctx, tx, wsID, now, state.Memory.Directives, originTimeByRef, evidenceRows)
	if err != nil {
		return err
	}
	if err := batchInsertHzEvidenceTx(ctx, tx, evidenceRows); err != nil {
		return err
	}
	return syncHzRecordsConsolidatedFlagsTx(ctx, tx, wsID, state, factKeys)
}

func batchInsertHzEvidenceTx(ctx context.Context, tx *sql.Tx, rows []hzEvidenceRow) error {
	if len(rows) == 0 {
		return nil
	}
	const batchSize = 300
	var qBuilder strings.Builder
	args := make([]any, 0, batchSize*3)
	for start := 0; start < len(rows); start += batchSize {
		batch := rows[start:min(start+batchSize, len(rows))]
		qBuilder.Reset()
		qBuilder.Grow(64 + len(batch)*8)
		qBuilder.WriteString("INSERT INTO hz_evidence(target_kind, target_id, chunk_id) VALUES ")
		args = args[:0]
		for i, r := range batch {
			if i > 0 {
				qBuilder.WriteByte(',')
			}
			qBuilder.WriteString("(?,?,?)")
			args = append(args, r.targetKind, r.targetID, r.chunkID)
		}
		if _, err := tx.ExecContext(ctx, qBuilder.String(), args...); err != nil {
			return fmt.Errorf("insert hz_evidence batch: %w", err)
		}
	}
	return nil
}

func clearWorkspaceHzTimelineTx(ctx context.Context, tx *sql.Tx, wsID string) error {
	cleanupStmts := []string{
		`DELETE FROM hz_evidence WHERE target_kind = 'event' AND target_id IN (SELECT e.event_id FROM hz_events e JOIN hz_threads t ON t.thread_id = e.thread_id WHERE t.workspace_id = ?)`,
		`DELETE FROM hz_evidence WHERE target_kind = 'fact' AND target_id IN (SELECT fact_id FROM hz_facts WHERE workspace_id = ?)`,
		`DELETE FROM hz_evidence WHERE target_kind = 'thread' AND target_id IN (SELECT thread_id FROM hz_threads WHERE workspace_id = ?)`,
		`DELETE FROM hz_evidence WHERE target_kind = 'directive' AND target_id IN (SELECT directive_id FROM hz_directives WHERE workspace_id = ?)`,
		`DELETE FROM hz_events WHERE thread_id IN (SELECT thread_id FROM hz_threads WHERE workspace_id = ?)`,
		`DELETE FROM hz_threads WHERE workspace_id = ?`,
		`DELETE FROM hz_facts WHERE workspace_id = ?`,
		`DELETE FROM hz_directives WHERE workspace_id = ?`,
	}
	for _, q := range cleanupStmts {
		if _, err := tx.ExecContext(ctx, q, wsID); err != nil {
			return fmt.Errorf("clear hz_* timeline projection: %w", err)
		}
	}
	return nil
}

func scopedHzThreadKey(wsID, rawID string) string {
	if wsID == "" || wsID == "global" {
		return rawID
	}
	return wsID + ":" + rawID
}

func resolveEventDate(ev Event, originTimeByRef map[string]string) string {
	bestOrigin := ""
	for _, rid := range ev.Records {
		if ts := originTimeByRef[rid]; ts != "" && CompareEventAt(ts, bestOrigin) > 0 {
			bestOrigin = ts
		}
	}
	raw := strings.TrimSpace(ev.Date)
	if raw == "" && bestOrigin != "" {
		if len(bestOrigin) >= 10 {
			return bestOrigin[:10]
		}
		return bestOrigin
	}
	return raw
}

func insertHzThreadsAndEventsTx(
	ctx context.Context,
	tx *sql.Tx,
	wsID, now string,
	mem TimelineMemory,
	originTimeByRef map[string]string,
	evidenceRows []hzEvidenceRow,
) ([]hzEvidenceRow, error) {
	knownThreads := make(map[string]bool, len(mem.Threads)+8)
	threadRows := make([]hzThreadRow, 0, len(mem.Threads)+4)
	for _, th := range mem.Threads {
		tid := scopedHzThreadKey(wsID, th.ID)
		knownThreads[tid] = true
		threadRows = append(threadRows, hzThreadRow{
			threadID:    tid,
			workspaceID: wsID,
			title:       th.Title,
			updatedAt:   now,
		})
	}
	eventRows := make([]hzEventRow, 0, len(mem.Events))
	for _, ev := range mem.Events {
		tid := scopedHzThreadKey(wsID, ev.Thread)
		if !knownThreads[tid] {
			knownThreads[tid] = true
			threadRows = append(threadRows, hzThreadRow{
				threadID:    tid,
				workspaceID: wsID,
				title:       ev.Thread,
				updatedAt:   now,
			})
		}
		evID := ev.EventID
		evDate := resolveEventDate(ev, originTimeByRef)
		eventRows = append(eventRows, hzEventRow{
			eventID:   evID,
			threadID:  tid,
			eventDate: evDate,
			summary:   ev.Text,
		})
		for _, recID := range ev.Records {
			if recID == "" {
				continue
			}
			evidenceRows = append(evidenceRows,
				hzEvidenceRow{targetKind: "event", targetID: evID, chunkID: recID},
				hzEvidenceRow{targetKind: "thread", targetID: tid, chunkID: recID},
			)
		}
	}

	if len(threadRows) > 0 {
		const batchSize = 150
		var qBuilder strings.Builder
		args := make([]any, 0, batchSize*4)
		for start := 0; start < len(threadRows); start += batchSize {
			batch := threadRows[start:min(start+batchSize, len(threadRows))]
			qBuilder.Reset()
			qBuilder.Grow(84 + len(batch)*18)
			qBuilder.WriteString("INSERT OR REPLACE INTO hz_threads(thread_id, workspace_id, title, status, updated_at) VALUES ")
			args = args[:0]
			for i, tr := range batch {
				if i > 0 {
					qBuilder.WriteByte(',')
				}
				qBuilder.WriteString("(?,?,?,'active',?)")
				args = append(args, tr.threadID, tr.workspaceID, tr.title, tr.updatedAt)
			}
			if _, err := tx.ExecContext(ctx, qBuilder.String(), args...); err != nil {
				return evidenceRows, fmt.Errorf("insert hz_threads: %w", err)
			}
		}
	}

	if len(eventRows) > 0 {
		const batchSize = 200
		var qBuilder strings.Builder
		args := make([]any, 0, batchSize*4)
		for start := 0; start < len(eventRows); start += batchSize {
			batch := eventRows[start:min(start+batchSize, len(eventRows))]
			qBuilder.Reset()
			qBuilder.Grow(76 + len(batch)*12)
			qBuilder.WriteString("INSERT OR REPLACE INTO hz_events(event_id, thread_id, event_date, summary) VALUES ")
			args = args[:0]
			for i, er := range batch {
				if i > 0 {
					qBuilder.WriteByte(',')
				}
				qBuilder.WriteString("(?,?,?,?)")
				args = append(args, er.eventID, er.threadID, er.eventDate, er.summary)
			}
			if _, err := tx.ExecContext(ctx, qBuilder.String(), args...); err != nil {
				return evidenceRows, fmt.Errorf("insert hz_events: %w", err)
			}
		}
	}
	return evidenceRows, nil
}

func loadHzOriginTimeForRefsTx(ctx context.Context, tx *sql.Tx, refs []string) map[string]string {
	originTimeByRef := make(map[string]string, len(refs))
	if len(refs) == 0 {
		return originTimeByRef
	}
	for start := 0; start < len(refs); start += 400 {
		batch := refs[start:min(start+400, len(refs))]
		ph := sqlPlaceholders(len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		rows, err := tx.QueryContext(ctx, "SELECT record_id, created_at FROM hz_records WHERE record_id IN ("+ph+")", args...)
		if err == nil {
			for rows.Next() {
				var id, created string
				if rows.Scan(&id, &created) == nil && id != "" {
					originTimeByRef[id] = created
				}
			}
			rows.Close()
		}
		cRows, cErr := tx.QueryContext(ctx, "SELECT c.chunk_id, r.created_at FROM hz_chunks c JOIN hz_records r ON r.record_id = c.record_id WHERE c.chunk_id IN ("+ph+")", args...)
		if cErr == nil {
			for cRows.Next() {
				var cid, created string
				if cRows.Scan(&cid, &created) == nil && cid != "" {
					originTimeByRef[cid] = created
				}
			}
			cRows.Close()
		}
	}
	return originTimeByRef
}

func loadHzOriginTimeByRefTx(ctx context.Context, tx *sql.Tx) map[string]string {
	originTimeByRef := map[string]string{}
	rows, err := tx.QueryContext(ctx, `
		SELECT c.chunk_id, r.record_id, r.created_at
		FROM hz_records r
		LEFT JOIN hz_chunks c ON c.record_id = r.record_id
	`)
	if err != nil {
		return originTimeByRef
	}
	defer rows.Close()
	for rows.Next() {
		var chunkID sql.NullString
		var recID, created string
		if rows.Scan(&chunkID, &recID, &created) == nil {
			if recID != "" {
				originTimeByRef[recID] = created
			}
			if chunkID.Valid && chunkID.String != "" {
				originTimeByRef[chunkID.String] = created
			}
		}
	}
	return originTimeByRef
}

func orderedFactKeys(mem TimelineMemory) []string {
	if len(mem.FactOrder) > 0 {
		return mem.FactOrder
	}
	keys := make([]string, 0, len(mem.Facts))
	for k := range mem.Facts {
		keys = append(keys, k)
	}
	return keys
}

func resolveFactOriginTime(fv FactValue, originTimeByRef map[string]string) string {
	best := ""
	for _, rid := range fv.Records {
		if ts := originTimeByRef[rid]; ts != "" && CompareEventAt(ts, best) > 0 {
			best = ts
		}
	}
	if best != "" || hasEvidenceClock(fv, originTimeByRef) {
		return best
	}
	return normalizeHzFactTime(fv.Date)
}

func (v FactValue) WithdrawalTarget() string {
	if v.Withdrawn != nil {
		if *v.Withdrawn {
			return strings.TrimSpace(v.Value)
		}
		return ""
	}
	s := strings.TrimSpace(v.Value)
	for _, pair := range [][2]string{{"（", "）"}, {"(", ")"}, {"[", "]"}, {"【", "】"}} {
		if rest, ok := strings.CutSuffix(s, pair[1]); ok {
			if i := strings.LastIndex(rest, pair[0]); i > 0 {
				switch strings.ToLower(strings.TrimSpace(rest[i+len(pair[0]):])) {
				case "已作废", "作废", "已废弃", "废弃", "已取消", "已淘汰", "已撤销", "不再采用", "不再有效", "已失效",
					"obsolete", "deprecated", "superseded", "retracted", "invalidated", "cancelled", "canceled":
					return strings.TrimSpace(rest[:i])
				}
			}
			break
		}
	}
	return ""
}

func AdvanceFact(values []FactValue, current, i int) (next, replaces int) {
	v := values[i]
	if target := v.WithdrawalTarget(); target != "" {
		if current >= 0 && target == strings.TrimSpace(values[current].Value) {
			return -1, current
		}
		return current, -1
	}
	if current >= 0 && values[current].Value != v.Value {
		return i, current
	}
	return i, -1
}

func CurrentFactIndex(values []FactValue) int {
	current := -1
	for i := range values {
		current, _ = AdvanceFact(values, current, i)
	}
	return current
}

var compositeSeparators = []string{"，", ",", "、", "；", ";", " + ", "+"}

func legacyCompositeRestatement(prevVal, nextVal string) bool {
	p := strings.TrimSpace(prevVal)
	n := strings.TrimSpace(nextVal)
	if p == "" || n == "" || strings.EqualFold(p, n) {
		return false
	}
	pRunes := utf8.RuneCountInString(p)
	if pRunes > 48 {
		return false
	}
	nRunes := utf8.RuneCountInString(n)
	if nRunes < max(36, pRunes*3) {
		return false
	}
	if !strings.Contains(strings.ToLower(n), strings.ToLower(p)) {
		return false
	}
	sepCount := 0
	for _, sep := range compositeSeparators {
		sepCount += strings.Count(n, sep)
	}
	return sepCount >= 2
}

func NormalizeFactValueChain(in []FactValue) []FactValue {
	return orderedFactValues(in, nil)
}

func orderedFactValues(in []FactValue, origins map[string]string) []FactValue {
	if len(in) <= 1 {
		out := slices.Clone(in)
		if len(out) == 1 && missingClock(out[0], origins) {
			out[0].Conflict = true
		}
		return out
	}
	type dated struct {
		value        FactValue
		origin, date string
	}
	ordered := make([]dated, 0, len(in))
	for _, v := range in {
		ordered = append(ordered, dated{v, resolveFactOriginTime(v, origins), normalizeHzFactTime(v.Date)})
	}
	slices.SortStableFunc(ordered, func(a, b dated) int {
		if c := CompareEventAt(a.origin, b.origin); c != 0 {
			return c
		}
		if origins != nil {
			return slices.Compare(a.value.Records, b.value.Records)
		}
		return CompareEventAt(a.date, b.date)
	})
	if origins != nil {
		for start := 0; start < len(ordered); {
			end := start + 1
			ambiguous := false
			for end < len(ordered) && CompareEventAt(ordered[start].origin, ordered[end].origin) == 0 {
				a, b := ordered[start].value, ordered[end].value
				if (a.Value != b.Value || a.WithdrawalTarget() != b.WithdrawalTarget()) && !slices.Equal(a.Records, b.Records) && hasEvidenceClock(a, origins) && hasEvidenceClock(b, origins) {
					ambiguous = true
				}
				end++
			}
			for i := start; i < end; i++ {
				if ambiguous || ordered[i].origin == "" && hasEvidenceClock(ordered[i].value, origins) {
					ordered[i].value.Conflict = true
				}
			}
			start = end
		}
	}
	out := make([]FactValue, 0, len(in))
	for _, item := range ordered {
		v := item.value
		if len(out) > 0 {
			last := &out[len(out)-1]
			if last.Value == v.Value && normalizeHzFactTime(last.Date) == item.date && last.WithdrawalTarget() == v.WithdrawalTarget() &&
				last.Conflict == v.Conflict && slices.Equal(last.Records, v.Records) && last.Thread == v.Thread {
				last.Entities = mergeUniqueStrings(last.Entities, v.Entities)
				continue
			}
			if last.Withdrawn == nil && v.Withdrawn == nil && !v.Conflict && last.WithdrawalTarget() == "" && v.WithdrawalTarget() == "" &&
				legacyCompositeRestatement(last.Value, v.Value) {
				last.Records = mergeUniqueStrings(last.Records, v.Records)
				continue
			}
		}
		out = append(out, v)
	}
	return out
}

func mergeUniqueStrings(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for _, item := range a {
		if item != "" && !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	for _, item := range b {
		if item != "" && !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}

func insertHzFactsChronologicallyTx(
	ctx context.Context,
	tx *sql.Tx,
	wsID, now string,
	facts map[string][]FactValue,
	keys []string,
	originTimeByRef map[string]string,
	evidenceRows []hzEvidenceRow,
) ([]hzEvidenceRow, error) {
	factRows := make([]hzFactRow, 0, len(keys)*2)

	for _, key := range keys {
		vals := orderedFactValues(facts[key], originTimeByRef)
		current := CurrentFactIndex(vals)
		if current >= 0 && current != len(vals)-1 {
			active := vals[current]
			copy(vals[current:], vals[current+1:])
			current = len(vals) - 1
			vals[current] = active
		}
		prevFactID := ""
		for idx, fv := range vals {
			factID := fv.FactID
			status := "confirmed"
			if idx != current {
				status = "superseded"
			} else if fv.Conflict {
				status = "proposed"
			}
			supersedes := ""
			if idx > 0 {
				supersedes = prevFactID
			}
			updatedAt := resolveFactOriginTime(fv, originTimeByRef)
			if updatedAt == "" && !hasEvidenceClock(fv, originTimeByRef) {
				updatedAt = now
			}
			factRows = append(factRows, hzFactRow{
				factID:      factID,
				workspaceID: wsID,
				key:         key,
				value:       fv.Value,
				status:      status,
				supersedes:  supersedes,
				updatedAt:   updatedAt,
			})
			for _, recID := range fv.Records {
				if recID == "" {
					continue
				}
				evidenceRows = append(evidenceRows, hzEvidenceRow{
					targetKind: "fact",
					targetID:   factID,
					chunkID:    recID,
				})
			}
			prevFactID = factID
		}
	}

	if len(factRows) > 0 {
		const batchSize = 120
		var qBuilder strings.Builder
		args := make([]any, 0, batchSize*7)
		for start := 0; start < len(factRows); start += batchSize {
			batch := factRows[start:min(start+batchSize, len(factRows))]
			qBuilder.Reset()
			qBuilder.Grow(110 + len(batch)*18)
			qBuilder.WriteString("INSERT OR REPLACE INTO hz_facts(fact_id, workspace_id, key, value, status, supersedes_fact_id, updated_at) VALUES ")
			args = args[:0]
			for i, fr := range batch {
				if i > 0 {
					qBuilder.WriteByte(',')
				}
				qBuilder.WriteString("(?,?,?,?,?,?,?)")
				args = append(args, fr.factID, fr.workspaceID, fr.key, fr.value, fr.status, fr.supersedes, fr.updatedAt)
			}
			if _, err := tx.ExecContext(ctx, qBuilder.String(), args...); err != nil {
				return evidenceRows, fmt.Errorf("insert hz_facts: %w", err)
			}
		}
	}
	return evidenceRows, nil
}

func stableHzDirectiveID(wsID, text string) string {
	norm := strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(text)), " "))
	sum := sha256.Sum256([]byte(wsID + "\x00" + norm))
	return wsID + ":dir:" + hex.EncodeToString(sum[:6])
}

func resolveDirectiveOriginTime(d Directive, originTimeByRef map[string]string, now string) string {
	best := ""
	for _, rid := range d.Records {
		if ts := originTimeByRef[rid]; ts != "" && CompareEventAt(ts, best) > 0 {
			best = ts
		}
	}
	if best != "" || hasEvidenceClock(FactValue{Records: d.Records}, originTimeByRef) {
		return best
	}
	if ts := normalizeHzFactTime(d.Date); ts != "" {
		return ts
	}
	return now
}

func insertHzDirectivesTx(
	ctx context.Context,
	tx *sql.Tx,
	wsID, now string,
	directives []Directive,
	originTimeByRef map[string]string,
	evidenceRows []hzEvidenceRow,
) ([]hzEvidenceRow, error) {
	if len(directives) == 0 {
		return evidenceRows, nil
	}
	type evPair struct{ dirID, recID string }
	seenEv := make(map[evPair]bool, len(directives)*2)
	dirRows := make([]hzDirectiveRow, 0, len(directives))

	for _, d := range directives {
		txt := strings.TrimSpace(d.Text)
		if txt == "" {
			continue
		}
		dirID := stableHzDirectiveID(wsID, txt)
		threadID := ""
		if th := strings.TrimSpace(d.Thread); th != "" {
			threadID = scopedHzThreadKey(wsID, th)
		}
		dateStr := strings.TrimSpace(d.Date)
		updatedAt := resolveDirectiveOriginTime(d, originTimeByRef, now)
		dirRows = append(dirRows, hzDirectiveRow{
			directiveID: dirID,
			workspaceID: wsID,
			threadID:    threadID,
			text:        txt,
			date:        dateStr,
			updatedAt:   updatedAt,
		})
		for _, recID := range d.Records {
			recID = strings.TrimSpace(recID)
			if recID == "" {
				continue
			}
			pair := evPair{dirID: dirID, recID: recID}
			if seenEv[pair] {
				continue
			}
			seenEv[pair] = true
			evidenceRows = append(evidenceRows, hzEvidenceRow{
				targetKind: "directive",
				targetID:   dirID,
				chunkID:    recID,
			})
		}
	}

	if len(dirRows) > 0 {
		const batchSize = 150
		var qBuilder strings.Builder
		args := make([]any, 0, batchSize*6)
		for start := 0; start < len(dirRows); start += batchSize {
			batch := dirRows[start:min(start+batchSize, len(dirRows))]
			qBuilder.Reset()
			qBuilder.Grow(100 + len(batch)*16)
			qBuilder.WriteString("INSERT OR REPLACE INTO hz_directives(directive_id, workspace_id, thread_id, text, date, updated_at) VALUES ")
			args = args[:0]
			for i, dr := range batch {
				if i > 0 {
					qBuilder.WriteByte(',')
				}
				qBuilder.WriteString("(?,?,?,?,?,?)")
				args = append(args, dr.directiveID, dr.workspaceID, dr.threadID, dr.text, dr.date, dr.updatedAt)
			}
			if _, err := tx.ExecContext(ctx, qBuilder.String(), args...); err != nil {
				return evidenceRows, fmt.Errorf("insert hz_directives: %w", err)
			}
		}
	}
	return evidenceRows, nil
}

func backfillHzDirectivesFromTimelinesTx(ctx context.Context, tx *sql.Tx) error {
	if err := ensureHzViewsSchemaTx(ctx, tx); err != nil {
		return err
	}
	var existingDirCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM hz_directives`).Scan(&existingDirCount); err == nil && existingDirCount > 0 {
		return nil
	}
	var hasTimelines int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='timelines'`).Scan(&hasTimelines); err != nil || hasTimelines == 0 {
		return err
	}
	type tlRow struct{ scope, payload string }
	rows, err := tx.QueryContext(ctx, `SELECT scope, payload FROM timelines`)
	if err != nil {
		return err
	}
	var items []tlRow
	for rows.Next() {
		var r tlRow
		if err := rows.Scan(&r.scope, &r.payload); err != nil {
			rows.Close()
			return err
		}
		items = append(items, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	originTimeByRef := loadHzOriginTimeByRefTx(ctx, tx)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, it := range items {
		var state TimelineState
		if err := json.Unmarshal([]byte(it.payload), &state); err != nil || len(state.Memory.Directives) == 0 {
			continue
		}
		wsID := strings.TrimSpace(it.scope)
		if len(state.Memory.Threads) > 0 && state.Memory.Threads[0].ID != "" {
			var foundWS string
			if tx.QueryRowContext(ctx, `SELECT workspace_id FROM hz_threads WHERE thread_id LIKE '%:' || ? OR thread_id = ? LIMIT 1`, state.Memory.Threads[0].ID, state.Memory.Threads[0].ID).Scan(&foundWS) == nil && strings.TrimSpace(foundWS) != "" {
				wsID = strings.TrimSpace(foundWS)
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM hz_evidence WHERE target_kind = 'directive' AND target_id IN (SELECT directive_id FROM hz_directives WHERE workspace_id = ?)`, wsID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM hz_directives WHERE workspace_id = ?`, wsID); err != nil {
			return err
		}
		evRows, err := insertHzDirectivesTx(ctx, tx, wsID, now, state.Memory.Directives, originTimeByRef, nil)
		if err != nil {
			return err
		}
		if err := batchInsertHzEvidenceTx(ctx, tx, evRows); err != nil {
			return err
		}
	}
	return nil
}

func syncHzRecordsConsolidatedFlagsTx(ctx context.Context, tx *sql.Tx, wsID string, state TimelineState, factKeys []string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE hz_records SET consolidated = 0 WHERE workspace_id = ?`, wsID); err != nil {
		return fmt.Errorf("reset hz_records consolidated flags: %w", err)
	}
	settledIDs := collectSettledRecordIDSlice(state, factKeys)
	if len(settledIDs) == 0 {
		return nil
	}
	for start := 0; start < len(settledIDs); start += 400 {
		batch := settledIDs[start:min(start+400, len(settledIDs))]
		ph := sqlPlaceholders(len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		if _, err := tx.ExecContext(ctx, "UPDATE hz_records SET consolidated = 1 WHERE record_id IN ("+ph+")", args...); err != nil {
			return fmt.Errorf("mark hz_records consolidated direct: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE hz_records SET consolidated = 1 WHERE record_id IN (SELECT record_id FROM hz_chunks WHERE chunk_id IN ("+ph+"))", args...); err != nil {
			return fmt.Errorf("mark hz_records consolidated chunks: %w", err)
		}
	}
	return nil
}

func collectSettledRecordIDSlice(state TimelineState, factKeys []string) []string {
	capHint := len(state.SourceProcessed) + len(state.Memory.Events)*2 + len(factKeys)*2 + len(state.Memory.Directives)*2
	if capHint == 0 {
		return nil
	}
	seen := make(map[string]bool, capHint)
	out := make([]string, 0, capHint)
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for id, prog := range state.SourceProcessed {
		if !prog.Failed {
			add(id)
		}
	}
	for _, ev := range state.Memory.Events {
		for _, rid := range ev.Records {
			add(rid)
		}
	}
	for _, key := range factKeys {
		for _, fv := range state.Memory.Facts[key] {
			for _, rid := range fv.Records {
				add(rid)
			}
		}
	}
	for _, dir := range state.Memory.Directives {
		for _, rid := range dir.Records {
			add(rid)
		}
	}
	return out
}

func normalizeHzFactTime(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "n/a") || strings.EqualFold(s, "unknown") {
		return ""
	}
	if strings.IndexByte(s, '/') >= 0 {
		s = strings.ReplaceAll(s, "/", "-")
	}
	if len(s) == 10 {
		return s + "T00:00:00Z"
	}
	return s
}

type ConsolidatedArtifacts struct {
	RecordIDs     []string          `json:"recordIds,omitempty"`
	Locators      []string          `json:"locators,omitempty"`
	LocatorHashes map[string]string `json:"locatorHashes,omitempty"`
}

func (s *Store) ConsolidatedArtifactsForSource(ctx context.Context, sourceID string, includeAllSettled bool) (ConsolidatedArtifacts, error) {
	out := ConsolidatedArtifacts{
		RecordIDs:     []string{},
		Locators:      []string{},
		LocatorHashes: map[string]string{},
	}
	sourceID = strings.TrimSpace(sourceID)
	if s == nil || s.db == nil || sourceID == "" {
		return out, nil
	}
	q := `
		SELECT DISTINCT r.record_id, r.locator, r.content_hash
		FROM hz_records r
		JOIN hz_chunks c ON c.record_id = r.record_id
		JOIN hz_evidence e ON e.chunk_id = c.chunk_id
		WHERE r.source_id = ?
		ORDER BY r.rev ASC, r.record_id ASC
	`
	if includeAllSettled {
		q = `
			SELECT DISTINCT r.record_id, r.locator, r.content_hash
			FROM hz_records r
			WHERE r.source_id = ? AND r.consolidated = 1
			ORDER BY r.rev ASC, r.record_id ASC
		`
	}
	rows, err := s.db.QueryContext(ctx, q, sourceID)
	if err != nil {
		return out, nil
	}
	defer rows.Close()
	seenRec := map[string]bool{}
	seenLoc := map[string]bool{}
	for rows.Next() {
		var recID, loc, hash string
		if rows.Scan(&recID, &loc, &hash) != nil {
			continue
		}
		if recID != "" && !seenRec[recID] {
			seenRec[recID] = true
			out.RecordIDs = append(out.RecordIDs, recID)
		}
		if loc != "" && !seenLoc[loc] {
			seenLoc[loc] = true
			out.Locators = append(out.Locators, loc)
			if hash != "" {
				out.LocatorHashes[loc] = hash
			}
		}
	}
	return out, nil
}
