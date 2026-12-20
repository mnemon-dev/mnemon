package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
)

var (
	ErrSourceInvalid  = errors.New("invalid source request")
	ErrSourceNotFound = errors.New("source or document not found")
	ErrSourceConflict = errors.New("source or document changed; reload before saving")
)

type SourceParent struct {
	SourceID string `json:"sourceId"`
	Relation string `json:"relation"`
}

type SessionParent = SourceParent

func mergeSourceParents(a, b []SourceParent) []SourceParent {
	out := append(slices.Clone(a), b...)
	slices.SortFunc(out, func(a, b SourceParent) int {
		if cmp := strings.Compare(a.SourceID, b.SourceID); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Relation, b.Relation)
	})
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func sameSourceSpec(a, b SourceSpec) bool {
	return a.ID == b.ID &&
		a.Name == b.Name &&
		a.Format == b.Format &&
		a.Writes == b.Writes &&
		a.Consolidation == b.Consolidation &&
		a.Kind == b.Kind &&
		a.SyntheticOrigin == b.SyntheticOrigin &&
		slices.Equal(a.Parents, b.Parents) &&
		sameDocMeta(a.Meta, b.Meta)
}

// SourceSpec is a versioned record container contract.
type SourceSpec struct {
	// Parents describes optional upstream lineage (e.g. fork, subagent, continuation).
	// It grants no access and does not implicitly include parent records in Scope.
	Parents         []SourceParent `json:"parents,omitempty"`
	Meta            map[string]any `json:"meta,omitempty"`
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	Format          string         `json:"format,omitempty"`
	Writes          string         `json:"writes"`
	Consolidation   string         `json:"consolidation"`
	Kind            string         `json:"kind,omitempty"`
	SyntheticOrigin string         `json:"syntheticOrigin,omitempty"`
}

type Source struct {
	SourceSpec
	Version      string `json:"version"`
	ReadyThrough int64  `json:"readyThrough"`
	Documents    int    `json:"documents"`
	Records      int    `json:"records"`
	Pending      int    `json:"pending"`
	Failed       int    `json:"failed"`
	Ready        int    `json:"ready"`
	UpdatedAt    string `json:"updatedAt"`
}

type RegisterSourceRequest struct {
	SourceSpec
	IfVersion string `json:"ifVersion,omitempty"`
}

type SourceList struct {
	Sources  []Source `json:"sources"`
	Revision string   `json:"revision"`
}

type sourceState struct {
	Checkpoint   int        `json:"checkpoint"`
	Spec         SourceSpec `json:"spec"`
	ReadyThrough int64      `json:"readyThrough"`
}

// SourceDocumentIdentity resolves a public document key to its stable parent record.
func SourceDocumentIdentity(source, document string) string {
	return sourceIdentity("document", source, document)
}

func sourceIdentity(kind, source, document string) string {
	digest := sha256.Sum256([]byte(source + "\x00" + document))
	return kind + "-" + hex.EncodeToString(digest[:16])
}

func validSourceID(id string) bool {
	return len(id) <= 128 && documentID.MatchString(id)
}

// ValidateSourceSpec validates and normalizes a SourceSpec in memory without touching SQLite.
func ValidateSourceSpec(spec *SourceSpec) error {
	if spec == nil {
		return ErrSourceInvalid
	}
	return normalizeSource(spec)
}

func normalizeSource(spec *SourceSpec) error {
	for i := range spec.Parents {
		p := &spec.Parents[i]
		p.Relation = strings.TrimSpace(p.Relation)
		if !validSourceID(p.SourceID) || p.SourceID == spec.ID || !safety.ViewString(p.Relation, 64) {
			return ErrSourceInvalid
		}
	}
	spec.Parents = mergeSourceParents(nil, spec.Parents)
	if len(spec.Meta) == 0 {
		spec.Meta = nil
	}
	if spec.Name == "" {
		spec.Name = spec.ID
	}
	if spec.Format == "" {
		spec.Format = "text"
	}
	if spec.Writes == "" {
		spec.Writes = "append"
	}
	if spec.Consolidation == "" {
		spec.Consolidation = "manual"
	}
	if !validSourceID(spec.ID) || !safety.ViewString(spec.Name, 1024) || spec.Format != "text" ||
		(spec.Writes != "append" && spec.Writes != "replace") ||
		(spec.Consolidation != "manual" && spec.Consolidation != "background" && spec.Consolidation != "off") {
		return ErrSourceInvalid
	}
	switch spec.Kind {
	case "", "documents", "session", "memory_model":
	default:
		return ErrSourceInvalid
	}
	return nil
}

func sourceValue(state sourceState) recordValue {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return recordValue{ID: sourceIdentity("source", state.Spec.ID, ""), Kind: "memory-source", State: "archived",
		Scope: "global", Title: state.Spec.Name, Content: state.Spec.Name, Version: 1, CreatedAt: now, UpdatedAt: now,
		Data: map[string]any{"sourceId": state.Spec.ID, "sourceState": sourceStateData(state)}, History: []any{}}
}

// Use JSON maps at the write boundary so an identical read/write retains the
// same reference hash regardless of Go struct field order.
func sourceStateData(s sourceState) map[string]any {
	specMap := map[string]any{
		"id":            s.Spec.ID,
		"name":          s.Spec.Name,
		"format":        s.Spec.Format,
		"writes":        s.Spec.Writes,
		"consolidation": s.Spec.Consolidation,
	}
	if s.Spec.Kind != "" {
		specMap["kind"] = s.Spec.Kind
	}
	if len(s.Spec.Parents) > 0 {
		parents := make([]map[string]string, 0, len(s.Spec.Parents))
		for _, p := range s.Spec.Parents {
			parents = append(parents, map[string]string{"sourceId": p.SourceID, "relation": p.Relation})
		}
		specMap["parents"] = parents
	}
	if len(s.Spec.Meta) > 0 {
		specMap["meta"] = s.Spec.Meta
	}
	if s.Spec.SyntheticOrigin != "" {
		specMap["syntheticOrigin"] = s.Spec.SyntheticOrigin
	}
	return map[string]any{"readyThrough": s.ReadyThrough, "checkpoint": s.Checkpoint, "spec": specMap}
}

func decodeSource(value recordValue) (sourceState, error) {
	var state sourceState
	raw, err := json.Marshal(value.Data["sourceState"])
	if err != nil || json.Unmarshal(raw, &state) != nil || value.Kind != "memory-source" {
		return state, ErrSourceInvalid
	}
	if len(state.Spec.Parents) == 0 {
		var onDisk struct {
			Spec struct {
				LegacyParents []struct {
					SourceID string `json:"source_id"`
					Relation string `json:"relation"`
				} `json:"session_parents"`
			} `json:"spec"`
		}
		if json.Unmarshal(raw, &onDisk) == nil && len(onDisk.Spec.LegacyParents) > 0 {
			state.Spec.Parents = make([]SourceParent, len(onDisk.Spec.LegacyParents))
			for i, p := range onDisk.Spec.LegacyParents {
				state.Spec.Parents[i] = SourceParent{SourceID: p.SourceID, Relation: p.Relation}
			}
		}
	}
	if err := normalizeSource(&state.Spec); err != nil || value.ID != sourceIdentity("source", state.Spec.ID, "") {
		return state, ErrSourceInvalid
	}
	return state, nil
}

func (s *Store) SourceAt(ctx context.Context, revision, id string) (sourceState, recordValue, string, error) {
	if !validSourceID(id) {
		return sourceState{}, recordValue{}, "", ErrSourceInvalid
	}
	snap, err := s.Get(ctx, GetRequest{Revision: revision, IDs: []string{sourceIdentity("source", id, "")}})
	if err != nil {
		return sourceState{}, recordValue{}, "", err
	}
	if len(snap.Records) != 1 {
		return sourceState{}, recordValue{}, snap.Revision, ErrSourceNotFound
	}
	var value recordValue
	if json.Unmarshal([]byte(snap.Records[0]), &value) != nil {
		return sourceState{}, value, snap.Revision, ErrSourceInvalid
	}
	state, err := decodeSource(value)
	return state, value, snap.Revision, err
}

// SourceKinds fetches the kind ("session", "documents", "composed", etc.) for a
// specific set of source IDs via a single primary-key lookup, avoiding the full
// ListSources scan and timeline overlay decode.
func (s *Store) SourceKinds(ctx context.Context, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	if s == nil || len(ids) == 0 {
		return out, nil
	}
	recIDs := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] || !validSourceID(id) {
			continue
		}
		seen[id] = true
		recIDs = append(recIDs, sourceIdentity("source", id, ""))
	}
	if len(recIDs) == 0 {
		return out, nil
	}
	snap, err := s.Get(ctx, GetRequest{IDs: recIDs})
	if err != nil {
		return nil, err
	}
	for _, raw := range snap.Records {
		var value recordValue
		if json.Unmarshal([]byte(raw), &value) != nil {
			continue
		}
		if state, err := decodeSource(value); err == nil && state.Spec.ID != "" {
			out[state.Spec.ID] = state.Spec.Kind
		}
	}
	return out, nil
}

// sourceValues reads only the requested metadata kind at one pinned snapshot.
// Metadata is archived, so it cannot become raw evidence or organizer input.
func (s *Store) SourceValues(ctx context.Context, revision, kind, source string) (string, []recordValue, error) {
	if revision == "" {
		snap, err := s.Get(ctx, GetRequest{IDs: []string{}})
		if err != nil {
			return "", nil, err
		}
		revision = snap.Revision
	}
	rawKind, _ := json.Marshal(kind)
	scope := Scope{}
	if source != "" {
		scope.SourceIDs = []string{source}
	}
	query, err := s.Query(ctx, QueryRequest{Revision: revision, Scope: scope, Input: map[string]json.RawMessage{
		"kind": rawKind, "archived": json.RawMessage(`true`), "recent": json.RawMessage(`false`),
	}})
	if err != nil {
		return "", nil, err
	}
	values := []recordValue{}
	for start := 0; start < len(query.IDs); start += 200 {
		snap, err := s.Get(ctx, GetRequest{Revision: revision, IDs: query.IDs[start:min(start+200, len(query.IDs))]})
		if err != nil {
			return "", nil, err
		}
		for _, raw := range snap.Records {
			var value recordValue
			if json.Unmarshal([]byte(raw), &value) != nil {
				return "", nil, ErrSourceInvalid
			}
			values = append(values, value)
		}
	}
	return revision, values, nil
}

func (s *Store) CheckSourcesExist(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return ErrSourceInvalid
	}
	seen := make(map[string]bool, len(ids))
	recordIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		if !validSourceID(id) {
			return ErrSourceInvalid
		}
		if !seen[id] {
			seen[id] = true
			recordIDs = append(recordIDs, sourceIdentity("source", id, ""))
		}
	}
	snap, err := s.Get(ctx, GetRequest{IDs: recordIDs})
	if err != nil {
		return err
	}
	if len(snap.Records) != len(recordIDs) {
		return ErrSourceNotFound
	}
	for _, raw := range snap.Records {
		var value recordValue
		if json.Unmarshal([]byte(raw), &value) != nil {
			return ErrSourceInvalid
		}
		if _, err := decodeSource(value); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) RegisterSource(ctx context.Context, overlay *Overlay, req RegisterSourceRequest) (Source, error) {
	for range 3 {
		out, err := s.registerSource(ctx, overlay, req)
		if !errors.Is(err, ErrConflict) {
			return out, err
		}
	}
	return Source{}, ErrSourceConflict
}

func (s *Store) registerSource(ctx context.Context, overlay *Overlay, req RegisterSourceRequest) (Source, error) {
	if err := normalizeSource(&req.SourceSpec); err != nil {
		return Source{}, err
	}
	state, old, revision, err := s.SourceAt(ctx, "", req.ID)
	if err != nil && !errors.Is(err, ErrSourceNotFound) {
		return Source{}, err
	}
	// Non-versioned imports report observed parents. Concurrent or partial inputs
	// can only add provenance. Changes to any other property retain the existing
	// version check; the Put below fences the whole merge.
	observationOnly := false
	if err == nil && req.IfVersion == "" && (len(req.Parents) > 0 || len(state.Spec.Parents) > 0) {
		req.Parents = mergeSourceParents(state.Spec.Parents, req.Parents)
		prior := state.Spec
		prior.Parents = req.Parents
		observationOnly = sameSourceSpec(prior, req.SourceSpec)
	}
	sameSpec := err == nil && sameSourceSpec(state.Spec, req.SourceSpec)
	if err == nil && !sameSpec {
		version := reference(old.ID, recordJSON(old)).Hash
		if !observationOnly && req.IfVersion != version {
			return Source{}, ErrSourceConflict
		}
	} else if errors.Is(err, ErrSourceNotFound) && req.IfVersion != "" {
		return Source{}, ErrSourceConflict
	}
	if sameSpec {
		return s.GetSource(ctx, overlay, req.ID)
	}
	state.Spec = req.SourceSpec
	value := sourceValue(state)
	if old.ID != "" {
		value.CreatedAt = old.CreatedAt
		value.Version = old.Version + 1
	}
	_, err = s.Put(ctx, PutRequest{ExpectedRevision: &revision, Upsert: []Upsert{encodeRecord(value, "")}})
	if err != nil {
		return Source{}, err
	}
	return s.GetSource(ctx, overlay, req.ID)
}

func (s *Store) countActiveDocumentsBySource(ctx context.Context, rev int64) (map[string]int, error) {
	rows, err := s.readDB().QueryContext(ctx, `SELECT COALESCE(json_extract(record_json, '$.data.sourceId'), ''), COUNT(*)
FROM record_versions
WHERE rev_from<=? AND (rev_to IS NULL OR rev_to>?)
  AND kind='memory-document'
  AND COALESCE(json_extract(record_json, '$.data.deleted'), 0) != 1
GROUP BY 1`, rev, rev)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var src string
		var n int
		if err := rows.Scan(&src, &n); err != nil {
			return nil, err
		}
		counts[src] = n
	}
	return counts, rows.Err()
}

func (s *Store) countActiveSourceDocuments(ctx context.Context, rev int64, sourceID string) (int, error) {
	var n int
	err := s.readDB().QueryRowContext(ctx, `SELECT COUNT(*)
FROM record_versions
WHERE rev_from<=? AND (rev_to IS NULL OR rev_to>?)
  AND kind='memory-document'
  AND json_extract(record_json, '$.data.sourceId')=?
  AND COALESCE(json_extract(record_json, '$.data.deleted'), 0) != 1`, rev, rev, sourceID).Scan(&n)
	return n, err
}

func (s *Store) ListSources(ctx context.Context, overlay *Overlay) (SourceList, error) {
	revNum, revisionHash, err := revision(ctx, s.readDB(), "")
	if err != nil {
		return SourceList{}, err
	}
	_, values, err := s.SourceValues(ctx, revisionHash, "memory-source", "")
	if err != nil {
		return SourceList{}, err
	}
	out := SourceList{Revision: revisionHash, Sources: []Source{}}
	if len(values) == 0 {
		return out, nil
	}
	docCounts, err := s.countActiveDocumentsBySource(ctx, revNum)
	if err != nil {
		return SourceList{}, err
	}
	completed := map[string]SourceProgress{}
	if overlay != nil {
		organizer, _, err := overlay.LoadTimelines(ctx, Scope{})
		if err != nil {
			return SourceList{}, err
		}
		completed = organizer.SourceProcessed
	}
	decoded := make([]struct {
		state sourceState
		value recordValue
	}, 0, len(values))
	sourceIDs := make([]string, 0, len(values))
	for _, value := range values {
		state, err := decodeSource(value)
		if err != nil {
			return SourceList{}, err
		}
		decoded = append(decoded, struct {
			state sourceState
			value recordValue
		}{state: state, value: value})
		sourceIDs = append(sourceIDs, state.Spec.ID)
	}
	headsBySource := map[string][]Head{}
	for start := 0; start < len(sourceIDs); start += 32 {
		_, heads, err := s.Heads(ctx, revisionHash, Scope{SourceIDs: sourceIDs[start:min(start+32, len(sourceIDs))]})
		if err != nil {
			return SourceList{}, err
		}
		for _, h := range heads {
			headsBySource[h.SourceID] = append(headsBySource[h.SourceID], h)
		}
	}
	for _, item := range decoded {
		docsCount := docCounts[item.state.Spec.ID]
		out.Sources = append(out.Sources, buildSourceStatus(item.state, item.value, docsCount, headsBySource[item.state.Spec.ID], completed))
	}
	slices.SortFunc(out.Sources, func(x, y Source) int { return strings.Compare(x.ID, y.ID) })
	return out, nil
}

func (s *Store) GetSource(ctx context.Context, overlay *Overlay, id string) (Source, error) {
	state, value, revisionHash, err := s.SourceAt(ctx, "", id)
	if err != nil {
		return Source{}, err
	}
	return s.sourceStatus(ctx, overlay, revisionHash, state, value)
}

func (s *Store) sourceStatus(ctx context.Context, overlay *Overlay, revisionHash string, state sourceState, value recordValue) (Source, error) {
	revNum, _, err := revision(ctx, s.readDB(), revisionHash)
	if err != nil {
		return Source{}, err
	}
	docs, err := s.countActiveSourceDocuments(ctx, revNum, state.Spec.ID)
	if err != nil {
		return Source{}, err
	}
	_, heads, err := s.Heads(ctx, revisionHash, Scope{SourceIDs: []string{state.Spec.ID}})
	if err != nil {
		return Source{}, err
	}
	completed := map[string]SourceProgress{}
	if overlay != nil {
		organizer, _, err := overlay.LoadTimelines(ctx, Scope{})
		if err != nil {
			return Source{}, err
		}
		completed = organizer.SourceProcessed
	}
	return buildSourceStatus(state, value, docs, heads, completed), nil
}

func (s *Store) sourceStatusInTx(
	ctx context.Context,
	tx *sql.Tx,
	state sourceState,
	value recordValue,
	completed map[string]SourceProgress,
	resolved ResolvedScope,
	revisionHash string,
) (Source, error) {
	revNum, _, err := revision(ctx, tx, revisionHash)
	if err != nil {
		return Source{}, err
	}
	var docs int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*)
FROM record_versions
WHERE rev_from<=? AND (rev_to IS NULL OR rev_to>?)
  AND kind='memory-document'
  AND json_extract(record_json, '$.data.sourceId')=?
  AND COALESCE(json_extract(record_json, '$.data.deleted'), 0) != 1`, revNum, revNum, state.Spec.ID).Scan(&docs); err != nil {
		return Source{}, err
	}
	var heads []Head
	if !resolved.HasRestrictions {
		rows, err := tx.QueryContext(ctx, `SELECT id, rowid, rev_from, scope
FROM record_versions
WHERE rev_from<=? AND (rev_to IS NULL OR rev_to>?)
  AND state='active'
  AND kind NOT IN ('memory-document','memory-index','memory-source')
  AND CASE WHEN json_type(record_json,'$.data.sourceId')='text' THEN json_extract(record_json,'$.data.sourceId') END = ?
ORDER BY seq`, revNum, revNum, state.Spec.ID)
		if err != nil {
			return Source{}, err
		}
		for rows.Next() {
			var h Head
			var recScope string
			if err := rows.Scan(&h.ID, &h.Version, &h.WriteRevision, &recScope); err != nil {
				rows.Close()
				return Source{}, err
			}
			if recScope == "project" || recScope == "session" {
				continue
			}
			h.SourceID = state.Spec.ID
			heads = append(heads, h)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Source{}, err
		}
		rows.Close()
	} else {
		rows, err := tx.QueryContext(ctx, `SELECT id, kind, scope, workspace_id, session_id, state, rowid, rev_from,
CASE WHEN json_type(record_json,'$.data.sourceId')='text' THEN json_extract(record_json,'$.data.sourceId') END
FROM record_versions
WHERE rev_from<=? AND (rev_to IS NULL OR rev_to>?)
  AND state='active'
  AND kind NOT IN ('memory-document','memory-index','memory-source')
ORDER BY seq`, revNum, revNum)
		if err != nil {
			return Source{}, err
		}
		for rows.Next() {
			var r record
			var src sql.NullString
			if err := rows.Scan(&r.ID, &r.Kind, &r.Scope, &r.WorkspaceID, &r.SessionID, &r.State, &r.VersionID, &r.WriteRevision, &src); err != nil {
				rows.Close()
				return Source{}, err
			}
			if src.Valid {
				rawSrc, _ := json.Marshal(src.String)
				r.Data = map[string]json.RawMessage{"sourceId": rawSrc}
			}
			if isHead(r, resolved.Scope) && resolved.AllowsRecord(r) {
				heads = append(heads, Head{
					ID:            r.ID,
					Version:       r.VersionID,
					WriteRevision: r.WriteRevision,
					SourceID:      src.String,
				})
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Source{}, err
		}
		rows.Close()
	}
	return buildSourceStatus(state, value, docs, heads, completed), nil
}

func buildSourceStatus(state sourceState, value recordValue, docs int, heads []Head, completed map[string]SourceProgress) Source {
	out := Source{
		SourceSpec:   state.Spec,
		Version:      reference(value.ID, recordJSON(value)).Hash,
		ReadyThrough: state.ReadyThrough,
		Documents:    docs,
		UpdatedAt:    value.UpdatedAt,
	}
	for _, h := range heads {
		out.Records++
		progress := completed[h.ID]
		if progress.Version == h.Version && !progress.Failed {
			continue
		}
		out.Pending++
		if progress.Failed && progress.Settled(h.Version, state.Checkpoint) {
			out.Failed++
			continue
		}
		if state.admits(h.Version) {
			out.Ready++
		}
	}
	return out
}

func (s sourceState) admits(version int64) bool {
	return s.Spec.Consolidation == "background" || s.Spec.Consolidation == "manual" && version <= s.ReadyThrough
}

// RequestSourceConsolidation persists readiness before the server notifies its
// worker. Duplicate or older checkpoints cannot regress readiness.
func (s *Store) RequestSourceConsolidation(ctx context.Context, overlay *Overlay, id, through string) (Source, error) {
	for range 3 {
		out, err := s.requestSourceConsolidation(ctx, overlay, id, through)
		if !errors.Is(err, ErrConflict) {
			return out, err
		}
	}
	return Source{}, ErrSourceConflict
}

func (s *Store) requestSourceConsolidation(ctx context.Context, overlay *Overlay, id, through string) (Source, error) {
	state, value, revision, err := s.SourceAt(ctx, "", id)
	if err != nil {
		return Source{}, err
	}
	if state.Spec.Consolidation == "off" {
		return Source{}, ErrSourceInvalid
	}
	target := through
	if target == "" {
		target = revision
	}
	_, heads, err := s.Heads(ctx, target, Scope{SourceIDs: []string{id}})
	if err != nil {
		return Source{}, ErrSourceInvalid
	}
	ready := state.ReadyThrough
	for _, head := range heads {
		ready = max(ready, head.Version)
	}
	// Successful versions remain settled; a new checkpoint permits an explicit retry of failures.
	state.ReadyThrough = ready
	state.Checkpoint++
	value.Data["sourceState"] = sourceStateData(state)
	value.Version++
	value.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	_, err = s.Put(ctx, PutRequest{ExpectedRevision: &revision, Upsert: []Upsert{encodeRecord(value, "")}})
	if err != nil {
		return Source{}, err
	}
	return s.GetSource(ctx, overlay, id)
}

// SourceSettledWatermark returns a deterministic watermark ("rev:<maxVersion>/<settledCount>")
// summarizing all raw records of sourceID whose E consolidation has durably settled in overlay.
func (s *Store) SourceSettledWatermark(ctx context.Context, overlay *Overlay, sourceID string) (string, error) {
	if s == nil || overlay == nil || strings.TrimSpace(sourceID) == "" {
		return "", nil
	}
	_, heads, err := s.Heads(ctx, "", Scope{SourceIDs: []string{sourceID}})
	if err != nil {
		return "", err
	}
	organizer, _, err := overlay.LoadTimelines(ctx, Scope{})
	if err != nil {
		return "", err
	}
	var maxVer int64
	settled := 0
	for _, h := range heads {
		prog := organizer.SourceProcessed[h.ID]
		if prog.Version == h.Version && !prog.Failed {
			settled++
			if h.Version > maxVer {
				maxVer = h.Version
			}
		}
	}
	if settled == 0 {
		return "", nil
	}
	return fmt.Sprintf("rev:%d/%d", maxVer, settled), nil
}

func validSourceText(text string, limit int) bool {
	return len(text) <= limit && utf8.ValidString(text) && !strings.ContainsRune(text, 0)
}

// ValidSourceID reports whether id is a valid source identifier.
func ValidSourceID(id string) bool { return validSourceID(id) }

// SourceWork reconciles source-managed pending inputs with pinned current originals.
func (s *Store) SourceWork(ctx context.Context, revision string, heads []Head, state *TimelineState) ([]Head, error) {
	return s.SourceWorkForTargets(ctx, revision, heads, state, nil)
}

// SourceWorkForTargets reconciles pending inputs against all live tenant heads so
// unselected sources are never pruned or forgotten, while restricting newly
// admitted fresh heads to targetSet when non-empty.
func (s *Store) SourceWorkForTargets(ctx context.Context, revision string, heads []Head, state *TimelineState, targetSet map[string]bool) ([]Head, error) {
	_, values, err := s.SourceValues(ctx, revision, "memory-source", "")
	if err != nil {
		return nil, err
	}
	sources := map[string]sourceState{}
	state.SourceCheckpoints = map[string]int{}
	for _, value := range values {
		source, err := decodeSource(value)
		if err != nil {
			return nil, err
		}
		sources[source.Spec.ID] = source
		state.SourceCheckpoints[source.Spec.ID] = source.Checkpoint
	}
	current := map[string]Head{}
	for _, head := range heads {
		current[head.ID] = head
	}
	kept := make([]PendingRecord, 0, len(state.Pending))
	queued := map[string]bool{}
	for _, p := range state.Pending {
		if p.SourceID != "" {
			h := current[p.ID]
			if h.Version != p.Version || !sources[p.SourceID].admits(p.Version) {
				state.SourceDirty = true
				continue
			}
		}
		kept = append(kept, p)
		queued[p.ID] = true
	}
	state.Pending = kept
	for id := range state.SourceProcessed {
		if _, live := current[id]; !live {
			delete(state.SourceProcessed, id)
			state.SourceDirty = true
		}
	}
	attachedRecs := map[string]bool{}
	if len(targetSet) > 0 && s.hasAttachments.Load() {
		targetList := make([]string, 0, len(targetSet))
		for k := range targetSet {
			targetList = append(targetList, k)
		}
		if atts, aErr := s.ActiveAttachedRecordsByTarget(ctx, targetList); aErr == nil {
			for _, att := range atts {
				if att.RecordID != "" {
					attachedRecs[att.RecordID] = true
				}
			}
		}
	}
	fresh := []Head{}
	for _, h := range heads {
		src, registered := sources[h.SourceID]
		if !registered {
			h.SourceID = ""
		} else if src.Spec.Kind == "memory_model" || src.Spec.SyntheticOrigin != "" {
			continue
		}
		if len(targetSet) > 0 {
			inTarget := h.SourceID != "" && targetSet[h.SourceID] && sources[h.SourceID].admits(h.Version)
			inAttached := attachedRecs[h.ID]
			if (inTarget || inAttached) && !queued[h.ID] &&
				!state.SourceProcessed[h.ID].Settled(h.Version, sources[h.SourceID].Checkpoint) {
				fresh = append(fresh, h)
			}
			continue
		}
		if h.SourceID == "" {
			if h.Version > state.Watermark {
				fresh = append(fresh, h)
			}
		} else if !queued[h.ID] && !state.SourceProcessed[h.ID].Settled(h.Version, sources[h.SourceID].Checkpoint) && sources[h.SourceID].admits(h.Version) {
			fresh = append(fresh, h)
		}
	}
	return fresh, nil
}

// ResolvedScope holds the expanded leaf scope and optional record-level filter
// produced by resolving cross-source record attachments in a Scope.
type ResolvedScope struct {
	Scope               Scope
	HasRestrictions     bool
	UnrestrictedSources map[string]bool
	RestrictedIDs       map[string]bool
}

func (rs ResolvedScope) AllowsRecord(r record) bool {
	if !rs.HasRestrictions {
		return true
	}
	sid := stringValue(r.Data["sourceId"])
	if rs.UnrestrictedSources[sid] {
		return true
	}
	return rs.RestrictedIDs[r.ID]
}

// ResolveEffectiveScope expands any active source_attachments targeting scope.SourceIDs
// into leaf record constraints (0 model calls). Returns immediately when no attachments exist.
func (s *Store) ResolveEffectiveScope(ctx context.Context, _ string, scope Scope) (ResolvedScope, error) {
	if len(scope.SourceIDs) == 0 || !s.hasAttachments.Load() {
		return ResolvedScope{Scope: scope}, nil
	}
	atts, err := s.ActiveAttachedRecordsByTarget(ctx, scope.SourceIDs)
	if err != nil || len(atts) == 0 {
		return ResolvedScope{Scope: scope}, nil
	}
	out := ResolvedScope{
		Scope:               Scope{WorkspaceID: scope.WorkspaceID, SessionID: scope.SessionID},
		HasRestrictions:     true,
		UnrestrictedSources: make(map[string]bool, len(scope.SourceIDs)),
		RestrictedIDs:       make(map[string]bool, len(atts)),
	}
	seenLeaf := make(map[string]bool, len(scope.SourceIDs)+len(atts))
	addLeaf := func(id string, unrestricted bool) {
		if id == "" {
			return
		}
		if unrestricted {
			out.UnrestrictedSources[id] = true
		}
		if !seenLeaf[id] {
			seenLeaf[id] = true
			out.Scope.SourceIDs = append(out.Scope.SourceIDs, id)
		}
	}
	for _, sid := range scope.SourceIDs {
		addLeaf(sid, true)
	}
	anySourceScope := false
	for _, att := range atts {
		if att.OriginSourceID != "" {
			addLeaf(att.OriginSourceID, false)
		} else {
			anySourceScope = true
		}
		if att.RecordID != "" {
			out.RestrictedIDs[att.RecordID] = true
		}
	}
	if anySourceScope {
		out.Scope.SourceIDs = nil
	}
	return out, nil
}

// ReconcileSourceMemory projects stale source references out of state.Memory.
func (s *Store) ReconcileSourceMemory(ctx context.Context, scope Scope, state *TimelineState) error {
	_, heads, err := s.Heads(ctx, "", scope)
	if err != nil {
		return err
	}
	allowed := map[string]bool{}
	for _, h := range heads {
		allowed[h.ID] = true
		if progress, tracked := state.SourceProcessed[h.ID]; tracked && (progress.Version != h.Version || progress.Failed) {
			allowed[h.ID] = false
		}
	}
	before := MemorySize(state.Memory)
	state.Memory = ProjectTimelineMemory(state.Memory, allowed, len(state.SourceCheckpoints) > 0 || len(state.SourceProcessed) > 0)
	if MemorySize(state.Memory) != before {
		state.SourceDirty = true
	}
	return nil
}
