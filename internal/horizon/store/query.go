package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

type Scope struct {
	WorkspaceID *string  `json:"workspaceId,omitempty"`
	SessionID   *string  `json:"sessionId,omitempty"`
	SourceIDs   []string `json:"sourceIds,omitempty"`
}
type QueryRequest struct {
	Revision       string                     `json:"revision"`
	Input          map[string]json.RawMessage `json:"input"`
	Scope          Scope                      `json:"scope"`
	Embedding      *EmbeddingConfig           `json:"embedding,omitempty"`
	Index          *IndexPolicy               `json:"index,omitempty"`
	CandidateLimit int                        `json:"candidateLimit,omitempty"`
	derived        string
	resolvedScope  ResolvedScope
}
type QueryResult struct {
	IDs       []string     `json:"ids"`
	Expansion *[]string    `json:"expansion,omitempty"`
	Index     *IndexResult `json:"index,omitempty"`
}

func stringValue(value json.RawMessage) string {
	if len(value) == 0 {
		return ""
	}
	var v string
	_ = unmarshalFastJSONString(value, &v)
	return v
}
func trueValue(value json.RawMessage) bool { return string(value) == "true" }
func equalString(filter json.RawMessage, value string) bool {
	if filter == nil {
		return true
	}
	var v any
	if json.Unmarshal(filter, &v) != nil {
		return false
	}
	return v == value
}
func parseStringFilter(filter json.RawMessage) (enabled bool, validString bool, want string) {
	if filter == nil {
		return false, false, ""
	}
	var v any
	if json.Unmarshal(filter, &v) != nil {
		return true, false, ""
	}
	s, ok := v.(string)
	return true, ok, s
}
func same(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
func visible(r record, scope Scope) bool {
	if len(scope.SourceIDs) > 0 && !slices.Contains(scope.SourceIDs, stringValue(r.Data["sourceId"])) {
		return false
	}
	if r.Scope == "project" {
		return scope.WorkspaceID != nil && *scope.WorkspaceID != "" && same(r.WorkspaceID, scope.WorkspaceID)
	}
	if r.Scope == "session" {
		return scope.SessionID != nil && *scope.SessionID != "" && same(r.SessionID, scope.SessionID) && same(r.WorkspaceID, scope.WorkspaceID)
	}
	return true
}
func visibleWithSourceSet(r record, scope Scope, sourceSet map[string]bool) bool {
	if len(scope.SourceIDs) > 0 {
		sid := stringValue(r.Data["sourceId"])
		if sourceSet != nil {
			if !sourceSet[sid] {
				return false
			}
		} else if !slices.Contains(scope.SourceIDs, sid) {
			return false
		}
	}
	if r.Scope == "project" {
		return scope.WorkspaceID != nil && *scope.WorkspaceID != "" && same(r.WorkspaceID, scope.WorkspaceID)
	}
	if r.Scope == "session" {
		return scope.SessionID != nil && *scope.SessionID != "" && same(r.SessionID, scope.SessionID) && same(r.WorkspaceID, scope.WorkspaceID)
	}
	return true
}
func jsString(value json.RawMessage) string {
	var v any
	if json.Unmarshal(value, &v) != nil {
		return "undefined"
	}
	if v == nil {
		return "null"
	}
	if text, ok := v.(string); ok {
		return text
	}
	return fmt.Sprint(v)
}

func candidates(all []record, req QueryRequest, term string, words bool) []record {
	in := req.Input
	var values []json.RawMessage
	idsEnabled := in["ids"] != nil && json.Unmarshal(in["ids"], &values) == nil && string(in["ids"]) != "null"
	var ids map[string]bool
	if idsEnabled {
		ids = make(map[string]bool, len(values))
		for _, v := range values {
			var id string
			if unmarshalFastJSONString(v, &id) == nil && len(trimRawJSONSpace(v)) >= 2 && trimRawJSONSpace(v)[0] == '"' {
				ids[id] = true
			}
		}
	}

	var sourceSet map[string]bool
	if len(req.Scope.SourceIDs) > 4 {
		sourceSet = make(map[string]bool, len(req.Scope.SourceIDs))
		for _, sid := range req.Scope.SourceIDs {
			sourceSet[sid] = true
		}
	}

	allowArchived := trueValue(in["archived"])
	idFilterOn, idFilterOK, idWant := parseStringFilter(in["id"])
	kindFilterOn, kindFilterOK, kindWant := parseStringFilter(in["kind"])
	dateFilterOn, dateFilterOK, dateWant := parseStringFilter(in["date"])
	statusRaw := in["status"]
	statusFilterOn := statusRaw != nil

	sinceRaw := in["since"]
	sinceOn := sinceRaw != nil
	var sinceBound string
	var sinceHasT bool
	if sinceOn {
		sinceBound = jsString(sinceRaw)
		sinceHasT = strings.IndexByte(sinceBound, 'T') >= 0
	}

	untilRaw := in["until"]
	untilOn := untilRaw != nil
	var untilBound string
	var untilHasT bool
	if untilOn {
		untilBound = jsString(untilRaw)
		untilHasT = strings.IndexByte(untilBound, 'T') >= 0
	}

	if (idFilterOn && !idFilterOK) || (kindFilterOn && !kindFilterOK) || (dateFilterOn && !dateFilterOK) {
		return []record{}
	}

	out := []record{}
	var filtered bool
	for i, r := range all {
		ok := (r.State == "active" || (allowArchived && r.State == "archived")) &&
			visibleWithSourceSet(r, req.Scope, sourceSet) &&
			(!req.resolvedScope.HasRestrictions || req.resolvedScope.AllowsRecord(r)) &&
			(!idFilterOn || r.ID == idWant) &&
			(!idsEnabled || ids[r.ID]) &&
			(!kindFilterOn || r.Kind == kindWant) &&
			(!dateFilterOn || (r.Date != nil && *r.Date == dateWant)) &&
			(!statusFilterOn || scalarEqual(r.Data["status"], statusRaw))
		if ok && (sinceOn || untilOn) {
			day := r.CreatedAt
			if len(day) > 10 {
				day = day[:10]
			}
			if r.Date != nil {
				day = *r.Date
			}
			if sinceOn {
				actual := day
				if sinceHasT {
					actual = r.CreatedAt
				}
				if actual < sinceBound {
					ok = false
				}
			}
			if ok && untilOn {
				actual := day
				if untilHasT {
					actual = r.CreatedAt
				}
				if actual > untilBound {
					ok = false
				}
			}
		}
		if ok && term != "" && !words && !strings.Contains(searchLower(r), term) {
			ok = false
		}
		if !ok {
			if !filtered {
				out = make([]record, 0, len(all))
				out = append(out, all[:i]...)
				filtered = true
			}
			continue
		}
		if filtered {
			out = append(out, r)
		}
	}
	if !filtered {
		return all
	}
	return out
}

func (s *Store) Query(ctx context.Context, req QueryRequest) (QueryResult, error) {
	if err := req.Index.Validate(); err != nil {
		return QueryResult{}, err
	}
	if len(req.Scope.SourceIDs) > 0 && s.hasAttachments.Load() {
		resolved, err := s.ResolveEffectiveScope(ctx, req.Revision, req.Scope)
		if err != nil {
			return QueryResult{}, err
		}
		req.Scope = resolved.Scope
		if resolved.HasRestrictions {
			req.resolvedScope = resolved
		}
	}
	if req.Index.Enabled() {
		return s.queryIndexed(ctx, req)
	}
	rev, hash, err := revision(ctx, s.readDB(), req.Revision)
	if err != nil {
		return QueryResult{}, err
	}
	all, err := s.queryRecords(ctx, rev, hash)
	if err != nil {
		return QueryResult{}, err
	}
	selection := s.selectRecords(all, hash, req)
	return s.rankSelection(ctx, hash, req, selection)
}

func (s *Store) rankSelection(ctx context.Context, hash string, req QueryRequest, selection *querySelection) (QueryResult, error) {
	result, _, err := s.rankSelectionCosines(ctx, hash, req, selection, false)
	return result, err
}

func (s *Store) rankSelectionCosines(ctx context.Context, hash string, req QueryRequest, selection *querySelection, keep bool) (QueryResult, []scored, error) {
	query := stringValue(req.Input["query"])
	term := lower(query)
	match := stringValue(req.Input["match"])
	if match == "bm25" && term != "" {
		ids, ready, err := s.nativeLexical(ctx, selection, term, req.CandidateLimit)
		if err != nil {
			return QueryResult{}, nil, err
		}
		if ready {
			return QueryResult{IDs: ids}, nil, nil
		}
		match = "words"
	}
	words := (match == "words" || match == "hybrid") && term != ""
	records := selection.docs
	var err error
	var cosines []scored
	result := QueryResult{IDs: []string{}}
	if words {
		index, precomputed, err := s.queryLexical(ctx, hash, req, selection, term)
		if err == nil && !precomputed {
			index, err = s.lexical(ctx, hash, req, records)
		}
		if err != nil {
			return QueryResult{}, nil, err
		}
		limit := index.n
		if match == "hybrid" && req.Embedding != nil {
			limit = 200
		}
		result.IDs = index.searchN(term, limit)
		if match == "hybrid" && req.Embedding != nil {
			target, err := s.queryVector(ctx, query, *req.Embedding)
			if err != nil {
				return QueryResult{}, nil, err
			}
			hits, err := s.selectionCosines(ctx, target, selection, *req.Embedding)
			if err != nil {
				return QueryResult{}, nil, err
			}
			if keep {
				cosines = slices.Clone(hits)
			}
			result.IDs = fuse(result.IDs, rank(hits, 200))
		}
		if trueValue(req.Input["expand"]) && req.Input["cursor"] == nil {
			ids := result.IDs
			if len(ids) > 10 {
				ids = ids[:10]
			}
			if precomputed {
				index, err = s.selectionFeedback(ctx, selection, ids)
				if err != nil {
					return QueryResult{}, nil, err
				}
			}
			expansion := index.feedback(ids, term)
			result.Expansion = &expansion
		}
	} else {
		result.IDs, err = selection.queryIDs(ctx, term, string(req.Input["recent"]) != "false")
		if err != nil {
			return QueryResult{}, nil, err
		}
	}
	return result, cosines, nil
}
