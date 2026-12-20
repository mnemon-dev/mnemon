package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

type WriteRequest struct {
	ID          string `json:"id,omitempty"`
	Text        string `json:"text"`
	Source      string `json:"source,omitempty"`
	At          string `json:"at,omitempty"`
	Scope       string `json:"scope,omitempty"`
	WorkspaceID string `json:"workspaceId,omitempty"`
	SessionID   string `json:"sessionId,omitempty"`
}

type Reference struct {
	ID   string `json:"id"`
	Hash string `json:"hash"`
}

type WriteResult struct {
	Revision string      `json:"revision"`
	Document Reference   `json:"document"`
	Records  []Reference `json:"records"`
}

type recordValue struct {
	ID          string         `json:"id"`
	Kind        string         `json:"kind"`
	Title       string         `json:"title"`
	Content     string         `json:"content"`
	Scope       string         `json:"scope"`
	WorkspaceID *string        `json:"workspaceId,omitempty"`
	SessionID   *string        `json:"sessionId,omitempty"`
	Date        *string        `json:"date,omitempty"`
	State       string         `json:"state"`
	Data        map[string]any `json:"data"`
	Signals     int            `json:"signals"`
	Version     int            `json:"version"`
	CreatedAt   string         `json:"createdAt"`
	UpdatedAt   string         `json:"updatedAt"`
	History     []any          `json:"history"`
}

func unmarshalFastJSONInt(raw json.RawMessage, dst *int) error {
	trimmed := trimRawJSONSpace(raw)
	if len(trimmed) == 4 && string(trimmed) == "null" {
		*dst = 0
		return nil
	}
	if n, err := strconv.Atoi(string(trimmed)); err == nil {
		*dst = n
		return nil
	}
	return json.Unmarshal(trimmed, dst)
}

func (v *recordValue) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if f, ok := fields["id"]; ok {
		if err := unmarshalFastJSONString(f, &v.ID); err != nil {
			return err
		}
	}
	if f, ok := fields["kind"]; ok {
		if err := unmarshalFastJSONString(f, &v.Kind); err != nil {
			return err
		}
	}
	if f, ok := fields["title"]; ok {
		if err := unmarshalFastJSONString(f, &v.Title); err != nil {
			return err
		}
	}
	if f, ok := fields["content"]; ok {
		if err := unmarshalFastJSONString(f, &v.Content); err != nil {
			return err
		}
	}
	if f, ok := fields["scope"]; ok {
		if err := unmarshalFastJSONString(f, &v.Scope); err != nil {
			return err
		}
	}
	if f, ok := fields["workspaceId"]; ok {
		if err := unmarshalFastJSONOptString(f, &v.WorkspaceID); err != nil {
			return err
		}
	}
	if f, ok := fields["sessionId"]; ok {
		if err := unmarshalFastJSONOptString(f, &v.SessionID); err != nil {
			return err
		}
	}
	if f, ok := fields["date"]; ok {
		if err := unmarshalFastJSONOptString(f, &v.Date); err != nil {
			return err
		}
	}
	if f, ok := fields["state"]; ok {
		if err := unmarshalFastJSONString(f, &v.State); err != nil {
			return err
		}
	}
	if f, ok := fields["data"]; ok {
		if err := json.Unmarshal(f, &v.Data); err != nil {
			return err
		}
	}
	if f, ok := fields["signals"]; ok {
		if err := unmarshalFastJSONInt(f, &v.Signals); err != nil {
			return err
		}
	}
	if f, ok := fields["version"]; ok {
		if err := unmarshalFastJSONInt(f, &v.Version); err != nil {
			return err
		}
	}
	if f, ok := fields["createdAt"]; ok {
		if err := unmarshalFastJSONString(f, &v.CreatedAt); err != nil {
			return err
		}
	}
	if f, ok := fields["updatedAt"]; ok {
		if err := unmarshalFastJSONString(f, &v.UpdatedAt); err != nil {
			return err
		}
	}
	if f, ok := fields["history"]; ok {
		trimmed := trimRawJSONSpace(f)
		if len(trimmed) == 2 && trimmed[0] == '[' && trimmed[1] == ']' {
			v.History = []any{}
		} else if err := json.Unmarshal(trimmed, &v.History); err != nil {
			return err
		}
	}
	return nil
}

type Evidence struct {
	Reference
	Text         string     `json:"text"`
	Role         string     `json:"role,omitempty"`
	Source       string     `json:"source,omitempty"`
	SourceID     string     `json:"sourceId,omitempty"`
	Date         string     `json:"date,omitempty"`
	Parent       *Reference `json:"parent,omitempty"`
	ChangedLater bool       `json:"changedLater,omitempty"`
	Truncated    bool       `json:"truncated,omitempty"`
	Start        int        `json:"start"`
	End          int        `json:"end"`
	Score        float64    `json:"score,omitempty"`
}

var documentID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

var ErrDocumentExists = errors.New("document id already exists; append a new document for a correction")

func Write(ctx context.Context, store *Store, req WriteRequest) (WriteResult, error) {
	if len(req.Text) == 0 || len(req.Text) > 4000000 || !utf8.ValidString(req.Text) || len(req.Source) > 4096 {
		return WriteResult{}, errors.New("write requires valid UTF-8 text of 1–4000000 bytes and a bounded source")
	}
	if err := prepareWrite(&req); err != nil {
		return WriteResult{}, err
	}
	at := time.Now().UTC()
	if req.At != "" {
		var err error
		at, err = time.Parse(time.RFC3339Nano, req.At)
		if err != nil {
			return WriteResult{}, errors.New("at must be RFC3339")
		}
	}
	upserts, result := documentRecords(req, at)
	return putDocument(ctx, store, upserts, result)
}

func isValidDocumentIDFast(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func prepareWrite(req *WriteRequest) error {
	if req.Scope == "" {
		req.Scope = "global"
	}
	if err := validateScope(*req); err != nil {
		return err
	}
	if req.ID == "" {
		req.ID = uuid.NewString()
	}
	if !isValidDocumentIDFast(req.ID) {
		return errors.New("invalid document id")
	}
	return nil
}

func putDocument(ctx context.Context, store *Store, upserts []Upsert, result WriteResult) (WriteResult, error) {
	ids := make([]string, 0, len(upserts))
	if len(upserts) == 1+len(result.Records) && result.Document.ID != "" {
		ids = append(ids, result.Document.ID)
		for _, rec := range result.Records {
			ids = append(ids, rec.ID)
		}
	} else {
		for _, upsert := range upserts {
			var value recordValue
			_ = json.Unmarshal([]byte(upsert.RecordJSON), &value)
			ids = append(ids, value.ID)
		}
	}
	snapshot, err := store.Get(ctx, GetRequest{IDs: ids})
	if err != nil {
		return WriteResult{}, err
	}
	if len(snapshot.Records) != 0 {
		return WriteResult{}, ErrDocumentExists
	}
	result.Revision, err = store.Put(ctx, PutRequest{ExpectedRevision: &snapshot.Revision, Upsert: upserts})
	return result, err
}

func validateScope(req WriteRequest) error {
	switch req.Scope {
	case "global", "daily":
		if req.WorkspaceID != "" || req.SessionID != "" {
			return errors.New("global/daily writes cannot carry workspace or session")
		}
	case "project":
		if !filepath.IsAbs(req.WorkspaceID) || req.SessionID != "" {
			return errors.New("project writes require an absolute workspace and no session")
		}
	case "session":
		if req.SessionID == "" || req.WorkspaceID != "" && !filepath.IsAbs(req.WorkspaceID) {
			return errors.New("session writes require a session and an optional absolute workspace")
		}
	default:
		return errors.New("unsupported scope")
	}
	return nil
}

func documentRecords(req WriteRequest, at time.Time) ([]Upsert, WriteResult) {
	var spans [][2]int
	for start := 0; start < len(req.Text); {
		end := runeEnd(req.Text, start, 600)
		spans = append(spans, [2]int{start, end})
		start = end
	}
	return buildDocument(req, at, req.Text, spans, nil)
}

func buildDocument(req WriteRequest, at time.Time, content string, spans [][2]int, extras []map[string]any) ([]Upsert, WriteResult) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	day := at.UTC().Format("2006-01-02")
	eventAt := at.Format(time.RFC3339Nano)
	value := recordValue{
		ID:        req.ID,
		Kind:      "memory-document",
		Title:     "Original document",
		Content:   content,
		Scope:     req.Scope,
		Date:      &day,
		State:     "archived",
		Signals:   1,
		Version:   1,
		CreatedAt: now,
		UpdatedAt: now,
		History:   []any{},
		Data:      map[string]any{"source": req.Source, "eventAt": eventAt},
	}
	if req.WorkspaceID != "" {
		value.WorkspaceID = &req.WorkspaceID
	}
	if req.SessionID != "" {
		value.SessionID = &req.SessionID
	}
	parent := encodeRecord(value, "")
	upserts := make([]Upsert, 0, 1+len(spans))
	upserts = append(upserts, parent)
	result := WriteResult{Document: reference(req.ID, parent.RecordJSON), Records: make([]Reference, 0, len(spans))}
	for ordinal, span := range spans {
		start, end := span[0], span[1]
		value.ID = fmt.Sprintf("%s-%05d", req.ID, ordinal)
		value.Kind, value.Title, value.Content = "memory-record", "Original record", content[start:end]
		value.State = "active"
		value.Data = map[string]any{"source": req.Source, "eventAt": eventAt, "documentID": req.ID, "start": start, "end": end}
		if ordinal < len(extras) {
			for key, item := range extras[ordinal] {
				value.Data[key] = item
			}
		}
		upsert := encodeRecord(value, value.Content)
		upserts = append(upserts, upsert)
		result.Records = append(result.Records, reference(value.ID, upsert.RecordJSON))
	}
	return upserts, result
}

func encodeRecord(value recordValue, text string) Upsert {
	return Upsert{RecordJSON: recordJSON(value), SearchText: text, VectorText: text}
}

func recordJSON(value recordValue) string {
	raw, _ := stringifyJSON(value)
	return raw
}

func stringifyJSON(v any) (string, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return "", err
	}
	raw := strings.TrimSuffix(buffer.String(), "\n")
	if !strings.Contains(raw, `\u202`) {
		return raw, nil
	}
	var out strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			out.WriteByte(raw[i])
			continue
		}
		if strings.HasPrefix(raw[i:], `\u2028`) || strings.HasPrefix(raw[i:], `\u2029`) {
			separator := '\u2028'
			if raw[i+5] == '9' {
				separator = '\u2029'
			}
			out.WriteRune(separator)
			i += 5
			continue
		}
		out.WriteByte(raw[i])
		if i+1 < len(raw) {
			i++
			out.WriteByte(raw[i])
		}
	}
	return out.String(), nil
}

func reference(id, raw string) Reference {
	h := sha256.Sum256([]byte(raw))
	return Reference{ID: id, Hash: hex.EncodeToString(h[:])}
}

func runeEnd(text string, start, count int) int {
	end := start
	for end < len(text) && count > 0 {
		_, width := utf8.DecodeRuneInString(text[end:])
		end += width
		count--
	}
	return end
}

func (s *Store) Hydrate(ctx context.Context, revision string, scope Scope, ids []string) ([]Evidence, error) {
	if len(ids) > 200 {
		return nil, errors.New("evidence batch exceeds 200")
	}
	if revision == "" {
		snapshot, err := s.Get(ctx, GetRequest{IDs: []string{}})
		if err != nil {
			return nil, err
		}
		revision = snapshot.Revision
	}
	items, err := evidence(ctx, s, revision, scope, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Evidence, len(items))
	for _, item := range items {
		byID[item.ID] = item
	}
	out := make([]Evidence, 0, len(items))
	for _, id := range ids {
		if item, ok := byID[id]; ok {
			out = append(out, item)
			delete(byID, id)
		}
	}
	return out, nil
}

func (s *Store) CurrentRevision(ctx context.Context) (string, error) {
	if s == nil {
		return "", nil
	}
	_, hash, err := revision(ctx, s.readDB(), "")
	return hash, err
}

func (s *Store) RecordSourceIDs(ctx context.Context, revHash string, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	if s == nil || len(ids) == 0 {
		return out, nil
	}
	rev, _, err := revision(ctx, s.readDB(), revHash)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	for start := 0; start < len(unique); start += 200 {
		batch := unique[start:min(start+200, len(unique))]
		placeholders := sqlPlaceholders(len(batch))
		args := make([]any, 0, len(batch)+2)
		for _, id := range batch {
			args = append(args, id)
		}
		args = append(args, rev, rev)
		rows, qErr := s.readDB().QueryContext(ctx,
			`SELECT r.id,
			        COALESCE(
			          NULLIF(CASE WHEN json_type(r.record_json,'$.data.sourceId')='text' THEN json_extract(r.record_json,'$.data.sourceId') END, ''),
			          NULLIF(r.session_id, ''),
			          NULLIF(CASE WHEN json_type(r.record_json,'$.data.source')='text' THEN json_extract(r.record_json,'$.data.source') END, ''),
			          ''
			        )
			 FROM record_versions r
			 WHERE r.id IN (`+placeholders+`) AND r.rev_from<=? AND (r.rev_to IS NULL OR r.rev_to>?)`,
			args...,
		)
		if qErr != nil {
			return nil, qErr
		}
		for rows.Next() {
			var id, src string
			if sErr := rows.Scan(&id, &src); sErr == nil && id != "" && src != "" {
				out[id] = src
			}
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			return nil, rErr
		}
		rows.Close()
	}
	return out, nil
}

func (s *Store) FilterIDsByScope(ctx context.Context, revHash string, scope Scope, ids []string) ([]string, error) {
	if s == nil || len(ids) == 0 {
		return []string{}, nil
	}
	rev, resolvedHash, err := revision(ctx, s.readDB(), revHash)
	if err != nil {
		return nil, err
	}
	rs, err := s.ResolveEffectiveScope(ctx, resolvedHash, scope)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return []string{}, nil
	}
	var srcBuf [64]byte
	allowedSet := make(map[string]bool, len(unique))
	for start := 0; start < len(unique); start += 200 {
		batch := unique[start:min(start+200, len(unique))]
		placeholders := sqlPlaceholders(len(batch))
		args := make([]any, 0, len(batch)+2)
		for _, id := range batch {
			args = append(args, id)
		}
		args = append(args, rev, rev)
		rows, qErr := s.readDB().QueryContext(ctx,
			`SELECT r.id, r.kind, r.scope, r.workspace_id, r.session_id, r.state,
			        CASE WHEN json_type(r.record_json,'$.data.sourceId')='text' THEN json_extract(r.record_json,'$.data.sourceId') END
			 FROM record_versions r
			 WHERE r.id IN (`+placeholders+`) AND r.rev_from<=? AND (r.rev_to IS NULL OR r.rev_to>?)`,
			args...,
		)
		if qErr != nil {
			return nil, qErr
		}
		for rows.Next() {
			var r record
			var source sql.NullString
			if sErr := rows.Scan(&r.ID, &r.Kind, &r.Scope, &r.WorkspaceID, &r.SessionID, &r.State, &source); sErr != nil {
				rows.Close()
				return nil, sErr
			}
			if r.State != "active" {
				continue
			}
			if source.Valid {
				r.Data = map[string]json.RawMessage{"sourceId": append([]byte(nil), strconv.AppendQuote(srcBuf[:0], source.String)...)}
			}
			if !visible(r, rs.Scope) {
				continue
			}
			if rs.HasRestrictions && !rs.AllowsRecord(r) {
				continue
			}
			allowedSet[r.ID] = true
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			return nil, rErr
		}
		rows.Close()
	}
	out := make([]string, 0, len(allowedSet))
	for _, id := range unique {
		if allowedSet[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

type leanEvidenceRecord struct {
	raw                string
	id                 string
	kind               string
	title              string
	content            string
	scope              string
	workspaceID        *string
	sessionID          *string
	date               *string
	createdAt          string
	role               string
	source             string
	sourceID           string
	sourceDocumentID   string
	documentID         string
	heading            string
	anchor             string
	eventAt            string
	format             string
	conversationFormat string
	start              int
	end                int
	hasStart           bool
	hasEnd             bool
}

func parseExactNonNegJSONInt(raw json.RawMessage) (int, bool) {
	trimmed := trimRawJSONSpace(raw)
	if len(trimmed) == 0 {
		return 0, false
	}
	if n, err := strconv.Atoi(string(trimmed)); err == nil {
		if n >= 0 {
			return n, true
		}
		return 0, false
	}
	var f float64
	if json.Unmarshal(trimmed, &f) == nil && f >= 0 && f == float64(int(f)) {
		return int(f), true
	}
	return 0, false
}

func decodeLeanEvidenceRecord(raw string) (leanEvidenceRecord, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &fields) != nil {
		return leanEvidenceRecord{}, false
	}
	out := leanEvidenceRecord{raw: raw}
	if f, ok := fields["id"]; ok && unmarshalFastJSONString(f, &out.id) != nil {
		return leanEvidenceRecord{}, false
	}
	if f, ok := fields["kind"]; ok && unmarshalFastJSONString(f, &out.kind) != nil {
		return leanEvidenceRecord{}, false
	}
	if f, ok := fields["title"]; ok && unmarshalFastJSONString(f, &out.title) != nil {
		return leanEvidenceRecord{}, false
	}
	if f, ok := fields["content"]; ok && unmarshalFastJSONString(f, &out.content) != nil {
		return leanEvidenceRecord{}, false
	}
	if f, ok := fields["scope"]; ok && unmarshalFastJSONString(f, &out.scope) != nil {
		return leanEvidenceRecord{}, false
	}
	if f, ok := fields["workspaceId"]; ok && unmarshalFastJSONOptString(f, &out.workspaceID) != nil {
		return leanEvidenceRecord{}, false
	}
	if f, ok := fields["sessionId"]; ok && unmarshalFastJSONOptString(f, &out.sessionID) != nil {
		return leanEvidenceRecord{}, false
	}
	if f, ok := fields["date"]; ok && unmarshalFastJSONOptString(f, &out.date) != nil {
		return leanEvidenceRecord{}, false
	}
	if f, ok := fields["createdAt"]; ok && unmarshalFastJSONString(f, &out.createdAt) != nil {
		return leanEvidenceRecord{}, false
	}
	if dRaw, ok := fields["data"]; ok {
		trimmed := trimRawJSONSpace(dRaw)
		if len(trimmed) > 0 && string(trimmed) != "null" {
			var df map[string]json.RawMessage
			if json.Unmarshal(trimmed, &df) != nil {
				return leanEvidenceRecord{}, false
			}
			_ = unmarshalFastJSONString(df["role"], &out.role)
			_ = unmarshalFastJSONString(df["source"], &out.source)
			_ = unmarshalFastJSONString(df["sourceId"], &out.sourceID)
			_ = unmarshalFastJSONString(df["sourceDocumentId"], &out.sourceDocumentID)
			_ = unmarshalFastJSONString(df["documentID"], &out.documentID)
			_ = unmarshalFastJSONString(df["heading"], &out.heading)
			_ = unmarshalFastJSONString(df["anchor"], &out.anchor)
			_ = unmarshalFastJSONString(df["eventAt"], &out.eventAt)
			_ = unmarshalFastJSONString(df["format"], &out.format)
			_ = unmarshalFastJSONString(df["conversationFormat"], &out.conversationFormat)
			if v, has := df["start"]; has {
				out.start, out.hasStart = parseExactNonNegJSONInt(v)
			}
			if v, has := df["end"]; has {
				out.end, out.hasEnd = parseExactNonNegJSONInt(v)
			}
		}
	}
	return out, true
}

func leanEvidenceDate(rec leanEvidenceRecord) string {
	date := rec.eventAt
	if rec.format == "text-v1" {
		return date
	}
	if date == "" && rec.date != nil {
		date = *rec.date
	}
	if date == "" {
		date = rec.createdAt
	}
	return date
}

func evidence(ctx context.Context, store *Store, revision string, scope Scope, ids []string) ([]Evidence, error) {
	if len(ids) > 200 {
		return nil, errors.New("evidence batch exceeds 200")
	}
	targetIDs := ids
	if scope.WorkspaceID != nil || scope.SessionID != nil || len(scope.SourceIDs) > 0 {
		allowed, err := store.FilterIDsByScope(ctx, revision, scope, ids)
		if err != nil {
			return nil, err
		}
		targetIDs = allowed
	}
	snapshot, err := store.Get(ctx, GetRequest{Revision: revision, IDs: targetIDs})
	if err != nil {
		return nil, err
	}
	decoded := make([]leanEvidenceRecord, 0, len(snapshot.Records))
	wantParentSet := make(map[string]bool, len(snapshot.Records))
	wantParents := make([]string, 0, len(snapshot.Records))
	for _, raw := range snapshot.Records {
		rec, ok := decodeLeanEvidenceRecord(raw)
		if !ok || rec.kind == "memory-document" || rec.kind == "memory-index" || rec.kind == "memory-source" {
			continue
		}
		decoded = append(decoded, rec)
		if rec.kind == "memory-record" {
			if rec.documentID != "" && !wantParentSet[rec.documentID] {
				wantParentSet[rec.documentID] = true
				wantParents = append(wantParents, rec.documentID)
			}
		}
	}

	parents := make(map[string]originalProof, len(wantParents))
	if len(wantParents) > 0 {
		parentSnap, pErr := store.Get(ctx, GetRequest{Revision: revision, IDs: wantParents})
		if pErr != nil {
			return nil, pErr
		}
		for _, pRaw := range parentSnap.Records {
			proof, decErr := decodeOriginalProofRaw(pRaw)
			if decErr == nil && proof.reference.ID != "" {
				parents[proof.reference.ID] = proof
			}
		}
	}

	out := make([]Evidence, 0, len(decoded))
	for _, rec := range decoded {
		item := Evidence{
			Reference: reference(rec.id, rec.raw),
			Text:      rec.content,
			End:       len(rec.content),
			Date:      leanEvidenceDate(rec),
			Role:      rec.role,
			Source:    rec.source,
			SourceID:  rec.sourceID,
		}
		if rec.kind == "memory-record" {
			parent, err := verifyParentLean(ctx, store, revision, rec, parents)
			if err != nil {
				return nil, err
			}
			item.Parent = &parent
		}
		if strings.TrimSpace(item.Text) != "" {
			out = append(out, item)
		}
	}
	return out, nil
}

func evidenceDate(value recordValue) string {
	date, _ := value.Data["eventAt"].(string)
	if value.Data["format"] == "text-v1" {
		return date
	}
	if date == "" && value.Date != nil {
		date = *value.Date
	}
	if date == "" {
		date = value.CreatedAt
	}
	return date
}

type originalProof struct {
	value      recordValue
	reference  Reference
	projection string
}

func decodeOriginalProofRaw(raw string) (originalProof, error) {
	rec, ok := decodeLeanEvidenceRecord(raw)
	if !ok {
		return originalProof{}, errors.New("invalid original document JSON")
	}
	if rec.kind != "memory-document" {
		return originalProof{}, errors.New("memory record does not match its original document")
	}
	if rec.conversationFormat == "" {
		return originalProof{
			value: recordValue{
				ID:          rec.id,
				Kind:        rec.kind,
				Scope:       rec.scope,
				WorkspaceID: rec.workspaceID,
				SessionID:   rec.sessionID,
			},
			reference:  reference(rec.id, raw),
			projection: rec.content,
		}, nil
	}
	proof := originalProof{}
	if err := json.Unmarshal([]byte(raw), &proof.value); err != nil {
		return originalProof{}, err
	}
	var err error
	proof.reference = reference(proof.value.ID, raw)
	proof.projection, err = documentProjection(proof.value)
	proof.value.Content = ""
	return proof, err
}

func verifyParentLean(ctx context.Context, store *Store, revision string, child leanEvidenceRecord, cache map[string]originalProof) (Reference, error) {
	id := child.documentID
	proof, cached := cache[id]
	if !cached {
		var err error
		proof, err = loadOriginalProof(ctx, store, revision, id)
		if err != nil {
			return Reference{}, err
		}
		cache[id] = proof
	}
	if child.hasStart && child.hasEnd && child.end >= child.start {
		value, text := proof.value, proof.projection
		if child.end <= len(text) && text[child.start:child.end] == child.content && value.Scope == child.scope && sameString(value.WorkspaceID, child.workspaceID) && sameString(value.SessionID, child.sessionID) {
			return proof.reference, nil
		}
	}
	return Reference{}, errors.New("memory record does not match its original document")
}

func verifyParent(ctx context.Context, store *Store, revision string, child recordValue, cache map[string]originalProof) (Reference, error) {
	id, _ := child.Data["documentID"].(string)
	start, startOK := child.Data["start"].(float64)
	end, endOK := child.Data["end"].(float64)
	proof, cached := cache[id]
	if !cached {
		var err error
		proof, err = loadOriginalProof(ctx, store, revision, id)
		if err != nil {
			return Reference{}, err
		}
		cache[id] = proof
	}
	if startOK && endOK && start >= 0 && end >= start && start == float64(int(start)) && end == float64(int(end)) {
		value, text := proof.value, proof.projection
		if int(end) <= len(text) && text[int(start):int(end)] == child.Content && value.Scope == child.Scope && sameString(value.WorkspaceID, child.WorkspaceID) && sameString(value.SessionID, child.SessionID) {
			return proof.reference, nil
		}
	}
	return Reference{}, errors.New("memory record does not match its original document")
}

func loadOriginalProof(ctx context.Context, store *Store, revision, id string) (originalProof, error) {
	if id == "" {
		return originalProof{}, errors.New("memory record does not match its original document")
	}
	parent, err := store.Get(ctx, GetRequest{Revision: revision, IDs: []string{id}})
	if err != nil {
		return originalProof{}, err
	}
	if len(parent.Records) != 1 {
		return originalProof{}, errors.New("memory record does not match its original document")
	}
	return decodeOriginalProofRaw(parent.Records[0])
}

func sameString(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

type RecordValue = recordValue

func MakeReference(id, raw string) Reference { return reference(id, raw) }

func EncodeRecord(value RecordValue, text string) Upsert { return encodeRecord(value, text) }

func RecordJSON(value RecordValue) string { return recordJSON(value) }

func LoadEvidence(ctx context.Context, s *Store, revision string, scope Scope, ids []string) ([]Evidence, error) {
	return evidence(ctx, s, revision, scope, ids)
}

func EvidenceDate(value RecordValue) string { return evidenceDate(value) }

type CitationMetadata struct {
	ID             string
	Hash           string
	OriginRecordID string
	OriginHash     string
	SourceID       string
	DocumentID     string
	Role           string
	Heading        string
	Anchor         string
	Title          string
	Locator        string
	Start          int
	End            int
}

func LoadCitationOrigins(ctx context.Context, s *Store, revHash string, ids []string) (map[string][]CitationMetadata, error) {
	out := make(map[string][]CitationMetadata, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return out, nil
	}
	for start := 0; start < len(unique); start += 200 {
		batch := unique[start:min(start+200, len(unique))]
		snap, err := s.Get(ctx, GetRequest{Revision: revHash, IDs: batch})
		if err != nil {
			return nil, err
		}
		for _, raw := range snap.Records {
			rec, ok := decodeLeanEvidenceRecord(raw)
			if !ok || rec.id == "" {
				continue
			}
			docID := rec.sourceDocumentID
			if docID == "" {
				docID = rec.documentID
			}
			cStart, cEnd := 0, len(rec.content)
			if rec.hasStart {
				cStart = rec.start
			}
			if rec.hasEnd && rec.end >= cStart {
				cEnd = rec.end
			}
			ref := reference(rec.id, raw)
			out[rec.id] = []CitationMetadata{{
				ID:         rec.id,
				Hash:       ref.Hash,
				SourceID:   rec.sourceID,
				DocumentID: docID,
				Role:       rec.role,
				Heading:    rec.heading,
				Anchor:     rec.anchor,
				Title:      rec.title,
				Locator:    rec.source,
				Start:      cStart,
				End:        cEnd,
			}}
		}
	}
	return out, nil
}

func LoadCitationMetadata(ctx context.Context, s *Store, revision string, ids []string) (map[string]CitationMetadata, error) {
	origins, err := LoadCitationOrigins(ctx, s, revision, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]CitationMetadata, len(origins))
	for id, list := range origins {
		if len(list) > 0 {
			out[id] = list[0]
		}
	}
	return out, nil
}

func citationMetadataFromValue(value recordValue, raw string) CitationMetadata {
	ref := reference(value.ID, raw)
	srcID, _ := value.Data["sourceId"].(string)
	docID, _ := value.Data["sourceDocumentId"].(string)
	if docID == "" {
		docID, _ = value.Data["documentID"].(string)
	}
	role, _ := value.Data["role"].(string)
	heading, _ := value.Data["heading"].(string)
	anchor, _ := value.Data["anchor"].(string)
	locator, _ := value.Data["source"].(string)
	cStart, cEnd := 0, len(value.Content)
	if fs, ok := value.Data["start"].(float64); ok && fs >= 0 && fs == float64(int(fs)) {
		cStart = int(fs)
	}
	if fe, ok := value.Data["end"].(float64); ok && fe >= float64(cStart) && fe == float64(int(fe)) {
		cEnd = int(fe)
	}
	return CitationMetadata{
		ID:         value.ID,
		Hash:       ref.Hash,
		SourceID:   srcID,
		DocumentID: docID,
		Role:       role,
		Heading:    heading,
		Anchor:     anchor,
		Title:      value.Title,
		Locator:    locator,
		Start:      cStart,
		End:        cEnd,
	}
}
