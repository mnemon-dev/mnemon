package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrStreamOffsetMismatch = errors.New("stream byte offset does not match committed watermark")
	ErrStreamPrefixMismatch = errors.New("stream prefix digest changed; sync required")
)

// StreamState describes the committed byte watermark and prefix digest of one
// append stream inside a Source.
type StreamState struct {
	SourceID       string `json:"sourceId"`
	StreamID       string `json:"streamId"`
	CommittedBytes int64  `json:"committedBytes"`
	PrefixDigest   string `json:"prefixDigest"`
	NextSeq        int64  `json:"nextSeq"`
	LatestVersion  string `json:"latestVersion,omitempty"`
	UpdatedAt      string `json:"updatedAt,omitempty"`
}

// WriteReceipt records the durable outcome of an idempotent write request (append/add).
type WriteReceipt struct {
	ReceiptID     string `json:"receiptId"`
	OpID          string `json:"opId"`
	Action        string `json:"action"`
	SourceID      string `json:"sourceId"`
	RequestDigest string `json:"requestDigest"`
	Revision      string `json:"revision"`
	ResponseJSON  string `json:"responseJson"`
	CreatedAt     string `json:"createdAt"`
}

// SourceManifest summarizes a Source's current version, documents, and stream watermarks.
type SourceManifest struct {
	Source    Source           `json:"source"`
	Revision  string           `json:"revision"`
	Documents []SourceDocument `json:"documents"`
	Streams   []StreamState    `json:"streams"`
}

// AppendStreamRequest commits a complete UTF-8 / JSONL tail segment to (SourceID, StreamID)
// in one atomic SQLite transaction with write_receipts idempotency.
type AppendStreamRequest struct {
	SourceID             string `json:"sourceId"`
	StreamID             string `json:"streamId"`
	Format               string `json:"format,omitempty"` // "" | "jsonl" | "text"
	ExpectedBytes        int64  `json:"expectedBytes"`
	ExpectedPrefixDigest string `json:"expectedPrefixDigest,omitempty"`
	OpID                 string `json:"opId,omitempty"`
	RequestDigest        string `json:"requestDigest,omitempty"`
	Title                string `json:"title,omitempty"`
	Locator              string `json:"locator,omitempty"`
	EventAt              string `json:"eventAt,omitempty"`
	Data                 string `json:"data"`
}

// AppendStreamResult is returned by AppendSourceStream.
type AppendStreamResult struct {
	Source         Source         `json:"source"`
	Document       SourceDocument `json:"document"`
	Stream         StreamState    `json:"stream"`
	ReceiptID      string         `json:"receiptId,omitempty"`
	OpID           string         `json:"opId,omitempty"`
	Replayed       bool           `json:"replayed,omitempty"`
	Revision       string         `json:"revision"`
}

func newWriteReceiptID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "wrcpt_" + hex.EncodeToString(b[:])
}

func chainPrefixDigest(prevDigest, chunk string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(prevDigest))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(chunk))
	return hex.EncodeToString(h.Sum(nil))
}

// WriteReceiptSpec configures atomic in-transaction idempotency and write_receipts persistence.
type WriteReceiptSpec struct {
	OpID          string
	Action        string
	SourceID      string
	RequestDigest string
	BuildResponse func(revision, receiptID string) string
	Committed     WriteReceipt
	Replayed      bool
}

func lookupWriteReceiptRow(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, opID string) (WriteReceipt, bool, error) {
	if strings.TrimSpace(opID) == "" {
		return WriteReceipt{}, false, nil
	}
	var rec WriteReceipt
	err := q.QueryRowContext(ctx,
		`SELECT receipt_id, op_id, action, source_id, request_digest, revision, response_json, created_at
		 FROM write_receipts WHERE op_id = ?`,
		opID,
	).Scan(&rec.ReceiptID, &rec.OpID, &rec.Action, &rec.SourceID, &rec.RequestDigest, &rec.Revision, &rec.ResponseJSON, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return WriteReceipt{}, false, nil
	}
	if err != nil {
		return WriteReceipt{}, false, err
	}
	return rec, true, nil
}

var errReceiptAlreadyCommitted = errors.New("write receipt already committed by concurrent caller")

func checkOperationConflictForReceipt(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, spec WriteReceiptSpec) error {
	if q == nil || strings.TrimSpace(spec.OpID) == "" {
		return nil
	}
	var targetKind, rawDigest string
	err := q.QueryRowContext(ctx,
		`SELECT target_kind, request_digest FROM operations WHERE op_id = ?`,
		spec.OpID,
	).Scan(&targetKind, &rawDigest)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return nil
	}
	if err != nil {
		return err
	}
	if spec.Action == TargetLiteAdd && targetKind == TargetLiteAdd && MatchRequestDigest(rawDigest, spec.RequestDigest) {
		return nil
	}
	return ErrOpDigestMismatch
}

// CheckWriteReceiptReplay checks whether opID already has a committed WriteReceipt
// or conflicts with an existing operations row in the same tenant store.
// Returns (receipt, true, nil) on matching replay, (_, false, ErrOpDigestMismatch)
// on action/target/digest conflict, or (_, false, nil) when opID has not been committed yet.
func (s *Store) CheckWriteReceiptReplay(ctx context.Context, spec WriteReceiptSpec) (WriteReceipt, bool, error) {
	if s == nil || strings.TrimSpace(spec.OpID) == "" {
		return WriteReceipt{}, false, nil
	}
	prev, found, err := lookupWriteReceiptRow(ctx, s.readDB(), spec.OpID)
	if err != nil {
		return WriteReceipt{}, false, err
	}
	if found {
		if prev.Action != spec.Action || !MatchRequestDigest(prev.RequestDigest, spec.RequestDigest) {
			return WriteReceipt{}, false, ErrOpDigestMismatch
		}
		return prev, true, nil
	}
	if err := checkOperationConflictForReceipt(ctx, s.readDB(), spec); err != nil {
		return WriteReceipt{}, false, err
	}
	if !s.unified {
		if _, rdb, aErr := s.AuxDB(false); aErr == nil && rdb != nil {
			if err := checkOperationConflictForReceipt(ctx, rdb, spec); err != nil {
				return WriteReceipt{}, false, err
			}
		}
	}
	return WriteReceipt{}, false, nil
}

// InsertWriteReceiptTx verifies tenant-wide opID uniqueness inside tx and inserts
// the immutable WriteReceipt atomically. Returns (existing, true, nil) when an
// identical receipt was already committed.
func InsertWriteReceiptTx(ctx context.Context, tx *sql.Tx, spec WriteReceiptSpec, revision string) (WriteReceipt, bool, error) {
	if strings.TrimSpace(spec.OpID) == "" {
		return WriteReceipt{}, false, nil
	}
	if prev, found, err := lookupWriteReceiptRow(ctx, tx, spec.OpID); err != nil {
		return WriteReceipt{}, false, err
	} else if found {
		if prev.Action != spec.Action || !MatchRequestDigest(prev.RequestDigest, spec.RequestDigest) {
			return WriteReceipt{}, false, ErrOpDigestMismatch
		}
		return prev, true, nil
	}
	if err := checkOperationConflictForReceipt(ctx, tx, spec); err != nil {
		return WriteReceipt{}, false, err
	}
	rec := WriteReceipt{
		ReceiptID:     newWriteReceiptID(),
		OpID:          spec.OpID,
		Action:        spec.Action,
		SourceID:      spec.SourceID,
		RequestDigest: spec.RequestDigest,
		Revision:      revision,
		CreatedAt:     time.Now().UTC().Format(time.RFC3339Nano),
	}
	if spec.BuildResponse != nil {
		rec.ResponseJSON = spec.BuildResponse(revision, rec.ReceiptID)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO write_receipts(receipt_id, op_id, action, source_id, request_digest, revision, response_json, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ReceiptID, rec.OpID, rec.Action, rec.SourceID, rec.RequestDigest, rec.Revision, rec.ResponseJSON, rec.CreatedAt,
	); err != nil {
		return WriteReceipt{}, false, err
	}
	return rec, false, nil
}

// CommitUnchangedWriteReceipt persists a WriteReceipt inside a transaction when a write request is a content no-op.
func (s *Store) CommitUnchangedWriteReceipt(ctx context.Context, spec WriteReceiptSpec, revision string) (WriteReceipt, bool, error) {
	if s == nil || s.readonly || strings.TrimSpace(spec.OpID) == "" {
		return WriteReceipt{}, false, nil
	}
	if !s.unified {
		if _, rdb, aErr := s.AuxDB(false); aErr == nil && rdb != nil {
			if err := checkOperationConflictForReceipt(ctx, rdb, spec); err != nil {
				return WriteReceipt{}, false, err
			}
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WriteReceipt{}, false, err
	}
	defer tx.Rollback()
	rec, replayed, err := InsertWriteReceiptTx(ctx, tx, spec, revision)
	if err != nil {
		return WriteReceipt{}, false, err
	}
	if replayed {
		return rec, true, nil
	}
	if err := tx.Commit(); err != nil {
		return WriteReceipt{}, false, err
	}
	return rec, false, nil
}

// LookupWriteReceipt looks up a persisted write_receipts row by opID (0 model calls).
func (s *Store) LookupWriteReceipt(ctx context.Context, opID string) (WriteReceipt, bool, error) {
	if s == nil || strings.TrimSpace(opID) == "" {
		return WriteReceipt{}, false, nil
	}
	return lookupWriteReceiptRow(ctx, s.readDB(), opID)
}

// SaveWriteReceipt persists an idempotent write receipt when opID is provided.
func (s *Store) SaveWriteReceipt(ctx context.Context, rec WriteReceipt) (WriteReceipt, error) {
	if s == nil || s.readonly || strings.TrimSpace(rec.OpID) == "" {
		return rec, nil
	}
	if rec.ReceiptID == "" {
		rec.ReceiptID = newWriteReceiptID()
	}
	if rec.CreatedAt == "" {
		rec.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO write_receipts(receipt_id, op_id, action, source_id, request_digest, revision, response_json, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(op_id) DO NOTHING`,
		rec.ReceiptID, rec.OpID, rec.Action, rec.SourceID, rec.RequestDigest, rec.Revision, rec.ResponseJSON, rec.CreatedAt,
	)
	return rec, err
}

// GetSourceManifest returns document summaries and committed stream watermarks for sourceID (0 model calls).
func (s *Store) GetSourceManifest(ctx context.Context, overlay *Overlay, sourceID string) (SourceManifest, error) {
	src, err := s.GetSource(ctx, overlay, sourceID)
	if err != nil {
		return SourceManifest{}, err
	}
	docList, err := s.ListSourceDocumentsPage(ctx, sourceID, "", 1000)
	if err != nil {
		return SourceManifest{}, err
	}
	streams := []StreamState{}
	rows, qErr := s.readDB().QueryContext(ctx,
		`SELECT source_id, stream_id, committed_bytes, prefix_digest, next_seq, latest_version, updated_at
		 FROM source_streams WHERE source_id = ? ORDER BY stream_id ASC`,
		sourceID,
	)
	if qErr != nil && !strings.Contains(qErr.Error(), "no such table") {
		return SourceManifest{}, qErr
	}
	if qErr == nil {
		defer rows.Close()
		for rows.Next() {
			var st StreamState
			if sErr := rows.Scan(&st.SourceID, &st.StreamID, &st.CommittedBytes, &st.PrefixDigest, &st.NextSeq, &st.LatestVersion, &st.UpdatedAt); sErr != nil {
				return SourceManifest{}, sErr
			}
			streams = append(streams, st)
		}
		if rErr := rows.Err(); rErr != nil {
			return SourceManifest{}, rErr
		}
	}
	return SourceManifest{
		Source:    src,
		Revision:  docList.Revision,
		Documents: docList.Documents,
		Streams:   streams,
	}, nil
}

func validateStreamAppendPayload(format, data string) error {
	if len(data) == 0 || len(data) > 4000000 || !utf8.ValidString(data) || strings.ContainsRune(data, 0) {
		return ErrSourceInvalid
	}
	isJSONL := strings.EqualFold(strings.TrimSpace(format), "jsonl")
	if !isJSONL {
		trimmed := strings.TrimSpace(data)
		if strings.HasPrefix(trimmed, "{") {
			isJSONL = true
		}
	}
	if isJSONL {
		if !strings.HasSuffix(data, "\n") {
			return fmt.Errorf("%w: jsonl append must end on a complete newline boundary", ErrSourceInvalid)
		}
		lines := strings.Split(strings.TrimSuffix(data, "\n"), "\n")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if !json.Valid([]byte(line)) {
				return fmt.Errorf("%w: jsonl line is incomplete or invalid JSON", ErrSourceInvalid)
			}
		}
	}
	return nil
}

// AppendSourceStream atomically commits a tail segment document, source_streams
// byte watermark/prefix digest, and write_receipts entry in one SQLite transaction.
func (s *Store) AppendSourceStream(ctx context.Context, overlay *Overlay, req AppendStreamRequest) (AppendStreamResult, error) {
	if s == nil || s.readonly {
		return AppendStreamResult{}, errors.New("store is readonly")
	}
	sourceID := strings.TrimSpace(req.SourceID)
	streamID := strings.TrimSpace(req.StreamID)
	if !validSourceID(sourceID) || streamID == "" || len(streamID) > 128 || req.ExpectedBytes < 0 {
		return AppendStreamResult{}, ErrSourceInvalid
	}
	if err := validateStreamAppendPayload(req.Format, req.Data); err != nil {
		return AppendStreamResult{}, err
	}
	opID := strings.TrimSpace(req.OpID)
	digest := strings.TrimSpace(req.RequestDigest)
	if digest == "" {
		digest = MakeReference("append", fmt.Sprintf("%s\x00%s\x00%d\x00%s\x00%s", sourceID, streamID, req.ExpectedBytes, req.ExpectedPrefixDigest, req.Data)).Hash
	}
	if opID != "" {
		if prev, found, err := s.LookupWriteReceipt(ctx, opID); err != nil {
			return AppendStreamResult{}, err
		} else if found {
			if prev.Action != "source_append" || prev.SourceID != sourceID || prev.RequestDigest != digest {
				return AppendStreamResult{}, ErrOpDigestMismatch
			}
			var cached AppendStreamResult
			if json.Unmarshal([]byte(prev.ResponseJSON), &cached) == nil {
				cached.Replayed = true
				return cached, nil
			}
		}
	}

	source, _, revHash, err := s.SourceAt(ctx, "", sourceID)
	if err != nil {
		return AppendStreamResult{}, err
	}
	_ = source

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AppendStreamResult{}, err
	}
	defer tx.Rollback()

	var cur StreamState
	cur.SourceID, cur.StreamID = sourceID, streamID
	err = tx.QueryRowContext(ctx,
		`SELECT committed_bytes, prefix_digest, next_seq, latest_version, updated_at
		 FROM source_streams WHERE source_id = ? AND stream_id = ?`,
		sourceID, streamID,
	).Scan(&cur.CommittedBytes, &cur.PrefixDigest, &cur.NextSeq, &cur.LatestVersion, &cur.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		cur.CommittedBytes = 0
		cur.PrefixDigest = ""
		cur.NextSeq = 0
	} else if err != nil {
		return AppendStreamResult{}, err
	}

	if req.ExpectedPrefixDigest != "" && cur.CommittedBytes > 0 && req.ExpectedPrefixDigest != cur.PrefixDigest {
		return AppendStreamResult{Stream: cur}, fmt.Errorf("%w: expected prefix %s, got %s", ErrStreamPrefixMismatch, req.ExpectedPrefixDigest, cur.PrefixDigest)
	}
	if req.ExpectedBytes != cur.CommittedBytes {
		return AppendStreamResult{Stream: cur}, fmt.Errorf("%w: expected byte offset %d, committed %d", ErrStreamOffsetMismatch, req.ExpectedBytes, cur.CommittedBytes)
	}

	nextSeq := cur.NextSeq + 1
	docID := fmt.Sprintf("stream-%s-%06d", streamID, nextSeq)
	docReq := PutSourceDocumentRequest{
		SourceID:        sourceID,
		ID:              docID,
		Title:           req.Title,
		Content:         req.Data,
		Locator:         req.Locator,
		EventAt:         req.EventAt,
		SyntheticOrigin: source.Spec.SyntheticOrigin,
	}
	if err := normalizeSourceDocument(&docReq); err != nil {
		return AppendStreamResult{}, err
	}
	value, upserts := sourceDocumentRecords(docReq, 1)
	value.Data["streamId"] = streamID
	value.Data["streamSeq"] = nextSeq
	value.Data["startByte"] = cur.CommittedBytes
	value.Data["endByte"] = cur.CommittedBytes + int64(len(req.Data))
	upserts[0] = encodeRecord(value, "")

	newRev, err := s.putInTx(ctx, tx, PutRequest{
		ExpectedRevision: &revHash,
		Upsert:           upserts,
	})
	if err != nil {
		return AppendStreamResult{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	nextState := StreamState{
		SourceID:       sourceID,
		StreamID:       streamID,
		CommittedBytes: cur.CommittedBytes + int64(len(req.Data)),
		PrefixDigest:   chainPrefixDigest(cur.PrefixDigest, req.Data),
		NextSeq:        nextSeq,
		LatestVersion:  documentOf(value).Version,
		UpdatedAt:      now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO source_streams(source_id, stream_id, committed_bytes, prefix_digest, next_seq, latest_version, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(source_id, stream_id) DO UPDATE SET
		   committed_bytes = excluded.committed_bytes,
		   prefix_digest = excluded.prefix_digest,
		   next_seq = excluded.next_seq,
		   latest_version = excluded.latest_version,
		   updated_at = excluded.updated_at`,
		sourceID, streamID, nextState.CommittedBytes, nextState.PrefixDigest, nextState.NextSeq, nextState.LatestVersion, now,
	); err != nil {
		return AppendStreamResult{}, err
	}

	docOut := documentOf(value)
	res := AppendStreamResult{
		Document: docOut,
		Stream:   nextState,
		OpID:     opID,
		Revision: newRev,
	}
	if opID != "" {
		res.ReceiptID = newWriteReceiptID()
		rawResp, _ := json.Marshal(res)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO write_receipts(receipt_id, op_id, action, source_id, request_digest, revision, response_json, created_at)
			 VALUES(?, ?, 'source_append', ?, ?, ?, ?, ?)`,
			res.ReceiptID, opID, sourceID, digest, newRev, string(rawResp), now,
		); err != nil {
			return AppendStreamResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return AppendStreamResult{}, err
	}
	s.wakeLexical()
	if refreshed, rErr := s.GetSource(ctx, overlay, sourceID); rErr == nil {
		res.Source = refreshed
	}
	return res, nil
}
