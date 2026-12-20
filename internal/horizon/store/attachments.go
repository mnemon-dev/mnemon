package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// SourceAttachment binds an existing record (e.g. a correction in Session D) to
// a target Source (e.g. Travel View's Source) without importing unrelated records
// from OriginSourceID.
type SourceAttachment struct {
	AttachmentID   string `json:"attachmentId"`
	TargetSourceID string `json:"targetSourceId"`
	OriginSourceID string `json:"originSourceId,omitempty"`
	ChunkID        string `json:"chunkId,omitempty"`
	RecordID       string `json:"recordId,omitempty"`
	RecordVersion  int64  `json:"recordVersion,omitempty"`
	RecordHash     string `json:"recordHash,omitempty"`
	Mandatory      bool   `json:"mandatory"`
	SupersedesID   string `json:"supersedesId,omitempty"`
	RevokedAt      string `json:"revokedAt,omitempty"`
	CreatedAt      string `json:"createdAt"`
	Title          string `json:"title,omitempty"`
	Content        string `json:"content,omitempty"`
	IsRevocation   bool   `json:"isRevocation,omitempty"`
}

// AttachRecordsRequest links one or more existing records into TargetSourceID,
// or revokes a prior attachment when RevokeAttachmentID is specified (0 model calls).
type AttachRecordsRequest struct {
	TargetSourceID     string                                                      `json:"targetSourceId"`
	OriginSourceID     string                                                      `json:"originSourceId,omitempty"`
	RecordIDs          []string                                                    `json:"recordIds,omitempty"`
	AttachmentID       string                                                      `json:"attachmentId,omitempty"`
	Mandatory          bool                                                        `json:"mandatory"`
	SupersedesID       string                                                      `json:"supersedesId,omitempty"`
	RevokeAttachmentID string                                                      `json:"revokeAttachmentId,omitempty"`
	Receipt            *WriteReceiptSpec                                           `json:"-"`
	BuildResponse      func(atts []SourceAttachment, rev, receiptID string) string `json:"-"`
}

// AttachSourceRecords persists record-level links or revocations in source_attachments
// inside a single atomic transaction on s.db (0 model calls, idempotent).
func (s *Store) AttachSourceRecords(ctx context.Context, req AttachRecordsRequest) ([]SourceAttachment, error) {
	if s == nil || s.readonly {
		return nil, errors.New("store is readonly")
	}
	if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" {
		prev, found, err := s.CheckWriteReceiptReplay(ctx, *req.Receipt)
		if err != nil {
			return nil, err
		}
		if found {
			req.Receipt.Committed = prev
			req.Receipt.Replayed = true
			return nil, nil
		}
	}
	targetID := strings.TrimSpace(req.TargetSourceID)
	if !validSourceID(targetID) {
		return nil, ErrSourceInvalid
	}
	if _, _, _, err := s.SourceAt(ctx, "", targetID); err != nil {
		return nil, err
	}
	revokeID := strings.TrimSpace(req.RevokeAttachmentID)
	supersedesID := strings.TrimSpace(req.SupersedesID)
	if len(req.AttachmentID) > 128 || len(supersedesID) > 128 || len(revokeID) > 128 {
		return nil, ErrSourceInvalid
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	if revokeID != "" {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()

		var origSrc, recID, recHash string
		var recVer int64
		err = tx.QueryRowContext(ctx,
			`SELECT origin_source_id, record_id, record_version, record_hash
			 FROM source_attachments WHERE attachment_id = ? AND target_source_id = ?`,
			revokeID, targetID,
		).Scan(&origSrc, &recID, &recVer, &recHash)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSourceNotFound
		}
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE source_attachments SET revoked_at = ? WHERE attachment_id = ? AND revoked_at = ''`,
			now, revokeID,
		); err != nil {
			return nil, err
		}
		noticeID := "rev_" + MakeReference("rev", targetID+"\x00"+revokeID).Hash[:20]
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO source_attachments(attachment_id, target_source_id, origin_source_id, record_id, record_version, record_hash, mandatory, supersedes_id, revoked_at, created_at)
			 VALUES(?, ?, ?, '', ?, ?, 1, ?, '', ?)
			 ON CONFLICT(attachment_id) DO NOTHING`,
			noticeID, targetID, origSrc, recVer, recHash, revokeID, now,
		); err != nil {
			return nil, err
		}
		if err := bumpAttachmentVersionTx(ctx, tx); err != nil {
			return nil, err
		}
		out := []SourceAttachment{{
			AttachmentID:   noticeID,
			TargetSourceID: targetID,
			OriginSourceID: origSrc,
			RecordVersion:  recVer,
			RecordHash:     recHash,
			Mandatory:      true,
			SupersedesID:   revokeID,
			CreatedAt:      now,
			IsRevocation:   true,
			Content:        fmt.Sprintf("Revoked prior requirement %s", revokeID),
		}}
		if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" {
			_, revHash, _ := revision(ctx, tx, "")
			spec := *req.Receipt
			spec.SourceID = targetID
			if req.BuildResponse != nil {
				spec.BuildResponse = func(rev, rid string) string {
					return req.BuildResponse(out, rev, rid)
				}
			}
			rec, replayed, iErr := InsertWriteReceiptTx(ctx, tx, spec, revHash)
			if iErr != nil {
				return nil, iErr
			}
			req.Receipt.Committed = rec
			if replayed {
				req.Receipt.Replayed = true
				return nil, nil
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		s.refreshAttachmentFlag()
		s.hasAnyAttachments.Store(true)
		return out, nil
	}

	if len(req.RecordIDs) == 0 || len(req.RecordIDs) > 100 {
		return nil, ErrSourceInvalid
	}
	originFilter := strings.TrimSpace(req.OriginSourceID)
	if originFilter != "" && !validSourceID(originFilter) {
		return nil, ErrSourceInvalid
	}
	if len(req.RecordIDs) > 1 && strings.TrimSpace(req.AttachmentID) != "" {
		return nil, ErrSourceInvalid
	}

	uniqueIDs := make([]string, 0, len(req.RecordIDs))
	seen := map[string]bool{}
	for _, rid := range req.RecordIDs {
		rid = strings.TrimSpace(rid)
		if rid == "" || len(rid) > 256 {
			return nil, ErrSourceInvalid
		}
		if !seen[rid] {
			seen[rid] = true
			uniqueIDs = append(uniqueIDs, rid)
		}
	}

	snap, err := s.Get(ctx, GetRequest{IDs: uniqueIDs})
	if err != nil {
		return nil, err
	}
	type resolvedRec struct {
		origin string
		hash   string
		ver    int64
		title  string
		text   string
	}
	recMeta := make(map[string]resolvedRec, len(uniqueIDs))
	for _, raw := range snap.Records {
		var val recordValue
		if json.Unmarshal([]byte(raw), &val) != nil || val.ID == "" {
			continue
		}
		if val.Kind == "memory-document" || val.Kind == "memory-index" || val.Kind == "memory-source" {
			return nil, ErrSourceInvalid
		}
		sid, _ := val.Data["sourceId"].(string)
		if originFilter != "" && sid != originFilter {
			return nil, ErrSourceNotFound
		}
		ref := reference(val.ID, raw)
		recMeta[val.ID] = resolvedRec{
			origin: sid,
			hash:   ref.Hash,
			ver:    int64(val.Version),
			title:  val.Title,
			text:   val.Content,
		}
	}
	if len(recMeta) != len(uniqueIDs) {
		return nil, ErrSourceNotFound
	}
	// Resolve current SQLite head rowids for version tracking.
	if originFilter != "" {
		if _, heads, hErr := s.Heads(ctx, snap.Revision, Scope{SourceIDs: []string{originFilter}}); hErr == nil {
			headVer := map[string]int64{}
			for _, h := range heads {
				headVer[h.ID] = h.Version
			}
			for id, m := range recMeta {
				if hv, ok := headVer[id]; ok {
					m.ver = hv
					recMeta[id] = m
				}
			}
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if supersedesID != "" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE source_attachments SET revoked_at = ? WHERE attachment_id = ? AND target_source_id = ? AND revoked_at = ''`,
			now, supersedesID, targetID,
		); err != nil {
			return nil, err
		}
	}

	mandInt := 0
	if req.Mandatory {
		mandInt = 1
	}
	out := make([]SourceAttachment, 0, len(uniqueIDs))
	for _, rid := range uniqueIDs {
		meta := recMeta[rid]
		attID := strings.TrimSpace(req.AttachmentID)
		if attID == "" {
			attID = "att_" + MakeReference("att", fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d", targetID, meta.origin, rid, supersedesID, mandInt)).Hash[:20]
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO source_attachments(attachment_id, target_source_id, origin_source_id, record_id, record_version, record_hash, mandatory, supersedes_id, revoked_at, created_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, '', ?)
			 ON CONFLICT(attachment_id) DO UPDATE SET
			   record_version = excluded.record_version,
			   record_hash = excluded.record_hash,
			   mandatory = excluded.mandatory,
			   supersedes_id = excluded.supersedes_id,
			   revoked_at = ''`,
			attID, targetID, meta.origin, rid, meta.ver, meta.hash, mandInt, supersedesID, now,
		); err != nil {
			return nil, err
		}
		out = append(out, SourceAttachment{
			AttachmentID:   attID,
			TargetSourceID: targetID,
			OriginSourceID: meta.origin,
			ChunkID:        rid,
			RecordID:       rid,
			RecordVersion:  meta.ver,
			RecordHash:     meta.hash,
			Mandatory:      req.Mandatory,
			SupersedesID:   supersedesID,
			CreatedAt:      now,
			Title:          meta.title,
			Content:        meta.text,
		})
	}
	if err := bumpAttachmentVersionTx(ctx, tx); err != nil {
		return nil, err
	}
	if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" {
		_, revHash, _ := revision(ctx, tx, "")
		spec := *req.Receipt
		spec.SourceID = targetID
		if req.BuildResponse != nil {
			spec.BuildResponse = func(rev, rid string) string {
				return req.BuildResponse(out, rev, rid)
			}
		}
		rec, replayed, iErr := InsertWriteReceiptTx(ctx, tx, spec, revHash)
		if iErr != nil {
			return nil, iErr
		}
		req.Receipt.Committed = rec
		if replayed {
			req.Receipt.Replayed = true
			return nil, nil
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.hasAttachments.Store(true)
	s.hasAnyAttachments.Store(true)
	return out, nil
}

func bumpAttachmentVersionTx(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES('attachment_version', '1')
		 ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)`,
	)
	return err
}

// AttachmentVersion returns the persistent tenant-wide source relationship version
// incremented atomically on every source attachment, supersession, or revocation.
func (s *Store) AttachmentVersion(ctx context.Context) (int64, error) {
	if s == nil {
		return 0, nil
	}
	var raw string
	err := s.readDB().QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'attachment_version'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	v, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return v, nil
}

// TimelineCacheSnapshot reads (rawRevision, timelineToken, attachmentVersion)
// from a single SQLite read-only snapshot transaction on unified horizon.db
// (or minimal consistent reads on legacy split DBs).
func (s *Store) TimelineCacheSnapshot(ctx context.Context, overlay *Overlay, scope Scope) (rawRev, tlToken string, attVer int64, err error) {
	if s == nil {
		return "", "", 0, nil
	}
	tx, err := s.readDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", "", 0, err
	}
	defer func() { _ = tx.Rollback() }()

	_, rawRev, err = revision(ctx, tx, "")
	if err != nil {
		return "", "", 0, err
	}

	var attRaw string
	if aErr := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'attachment_version'`).Scan(&attRaw); aErr == nil {
		attVer, _ = strconv.ParseInt(strings.TrimSpace(attRaw), 10, 64)
	} else if !errors.Is(aErr, sql.ErrNoRows) {
		return "", "", 0, aErr
	}

	if overlay != nil {
		tlScope := scope
		tlScope.SourceIDs = nil
		if overlay.readDB() == s.readDB() {
			tErr := tx.QueryRowContext(ctx, `SELECT token FROM timelines WHERE scope = ?`, scopeKey(tlScope)).Scan(&tlToken)
			if tErr != nil && !errors.Is(tErr, sql.ErrNoRows) && !(overlay.readonly && strings.Contains(tErr.Error(), "no such table")) {
				return "", "", 0, tErr
			}
		} else {
			tlToken, err = overlay.LoadTimelineToken(ctx, tlScope)
			if err != nil {
				return "", "", 0, err
			}
		}
	}
	return rawRev, tlToken, attVer, nil
}

// RevokedAttachedRecordsByTarget returns records previously attached to targetSourceIDs
// whose attachment rows are now revoked/superseded (revoked_at != '') and not currently
// re-attached by an active row on the same target source (0 model calls).
func (s *Store) RevokedAttachedRecordsByTarget(ctx context.Context, targetSourceIDs []string) (map[string]SourceAttachment, error) {
	if s == nil || len(targetSourceIDs) == 0 || !s.hasAnyAttachments.Load() {
		return nil, nil
	}
	clean := make([]string, 0, len(targetSourceIDs))
	seen := map[string]bool{}
	for _, id := range targetSourceIDs {
		if id != "" && !seen[id] {
			seen[id] = true
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(clean))
	for _, id := range clean {
		args = append(args, id)
	}
	q := `SELECT attachment_id, target_source_id, origin_source_id, record_id, record_version, record_hash, mandatory, supersedes_id, revoked_at, created_at
	      FROM source_attachments
	      WHERE record_id != '' AND target_source_id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + `)
	      ORDER BY rowid ASC`
	rows, err := s.readDB().QueryContext(ctx, q, args...)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	active := map[string]bool{}
	revoked := map[string]SourceAttachment{}
	for rows.Next() {
		var a SourceAttachment
		var mand int
		if err := rows.Scan(&a.AttachmentID, &a.TargetSourceID, &a.OriginSourceID, &a.RecordID, &a.RecordVersion, &a.RecordHash, &mand, &a.SupersedesID, &a.RevokedAt, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.Mandatory = mand != 0
		if a.RevokedAt == "" {
			active[a.RecordID] = true
		} else {
			revoked[a.RecordID] = a
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for id := range active {
		delete(revoked, id)
	}
	return revoked, nil
}

// ActiveAttachedRecordsByTarget returns all active (non-revoked, record-bearing)
// attachments targeting any Source in targetSourceIDs (0 model calls).
func (s *Store) ActiveAttachedRecordsByTarget(ctx context.Context, targetSourceIDs []string) ([]SourceAttachment, error) {
	if s == nil || len(targetSourceIDs) == 0 || !s.hasAttachments.Load() {
		return nil, nil
	}
	args := make([]any, 0, len(targetSourceIDs))
	for _, id := range targetSourceIDs {
		if id != "" {
			args = append(args, id)
		}
	}
	if len(args) == 0 {
		return nil, nil
	}
	q := `SELECT attachment_id, target_source_id, origin_source_id, record_id, record_version, record_hash, mandatory, supersedes_id, revoked_at, created_at
	      FROM source_attachments
	      WHERE revoked_at = '' AND record_id != '' AND target_source_id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + `)
	      ORDER BY rowid ASC`
	rows, err := s.readDB().QueryContext(ctx, q, args...)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []SourceAttachment
	for rows.Next() {
		var a SourceAttachment
		var mand int
		if err := rows.Scan(&a.AttachmentID, &a.TargetSourceID, &a.OriginSourceID, &a.RecordID, &a.RecordVersion, &a.RecordHash, &mand, &a.SupersedesID, &a.RevokedAt, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.Mandatory = mand != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListMandatoryAttachments returns all active mandatory deltas (including
// supersession and revocation notices) targeting targetSourceIDs, hydrated with
// current record text where applicable, plus the highest SQLite rowid watermark.
func (s *Store) ListMandatoryAttachments(ctx context.Context, targetSourceIDs []string) ([]SourceAttachment, int64, error) {
	if s == nil || len(targetSourceIDs) == 0 {
		return nil, 0, nil
	}
	clean := make([]string, 0, len(targetSourceIDs))
	seen := map[string]bool{}
	for _, id := range targetSourceIDs {
		if id != "" && !seen[id] {
			seen[id] = true
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return nil, 0, nil
	}
	args := make([]any, 0, len(clean))
	for _, id := range clean {
		args = append(args, id)
	}
	q := `SELECT rowid, attachment_id, target_source_id, origin_source_id, record_id, record_version, record_hash, mandatory, supersedes_id, revoked_at, created_at
	      FROM source_attachments
	      WHERE revoked_at = '' AND mandatory = 1 AND target_source_id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + `)
	      ORDER BY rowid ASC`
	rows, err := s.readDB().QueryContext(ctx, q, args...)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	defer rows.Close()
	var out []SourceAttachment
	var maxRowID int64
	recIDs := []string{}
	for rows.Next() {
		var ridNum int64
		var a SourceAttachment
		var mand int
		if err := rows.Scan(&ridNum, &a.AttachmentID, &a.TargetSourceID, &a.OriginSourceID, &a.RecordID, &a.RecordVersion, &a.RecordHash, &mand, &a.SupersedesID, &a.RevokedAt, &a.CreatedAt); err != nil {
			return nil, 0, err
		}
		a.Mandatory = mand != 0
		if ridNum > maxRowID {
			maxRowID = ridNum
		}
		if a.RecordID == "" {
			a.IsRevocation = true
			a.Content = fmt.Sprintf("Revoked prior requirement %s", a.SupersedesID)
		} else {
			recIDs = append(recIDs, a.RecordID)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(recIDs) > 0 {
		slices.Sort(recIDs)
		recIDs = slices.Compact(recIDs)
		values := map[string]recordValue{}
		hashes := map[string]string{}
		for start := 0; start < len(recIDs); start += 200 {
			snap, gErr := s.Get(ctx, GetRequest{IDs: recIDs[start:min(start+200, len(recIDs))]})
			if gErr != nil {
				return nil, 0, gErr
			}
			for _, raw := range snap.Records {
				var rv recordValue
				if json.Unmarshal([]byte(raw), &rv) == nil && rv.ID != "" {
					values[rv.ID] = rv
					hashes[rv.ID] = reference(rv.ID, raw).Hash
				}
			}
		}
		filtered := make([]SourceAttachment, 0, len(out))
		for _, a := range out {
			if a.IsRevocation {
				filtered = append(filtered, a)
				continue
			}
			rv, ok := values[a.RecordID]
			if !ok {
				// Record deleted or replaced away in OriginSource: treat as revoked notice if needed, omit raw content.
				continue
			}
			a.Title = rv.Title
			a.Content = rv.Content
			a.RecordHash = hashes[a.RecordID]
			if a.SupersedesID != "" && a.Content != "" {
				a.Content = fmt.Sprintf("[Supersedes %s] %s", a.SupersedesID, a.Content)
			}
			filtered = append(filtered, a)
		}
		out = filtered
	}
	return out, maxRowID, nil
}
