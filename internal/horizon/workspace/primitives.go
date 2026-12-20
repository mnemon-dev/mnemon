package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

func (s *Server) RegisterPrimitiveRoutes(mux *http.ServeMux) {
	mux.Handle("POST /v1/maintain", s.guardedScoped(routeOther, "sources", nil, s.serveMaintenance))
	mux.Handle("POST /v1/compose", s.guardedScoped(routeOther, "views", s.addGate, s.serveComposition))
	mux.Handle("POST /v1/write", s.guardedScoped(routeAdd, "sources", s.addGate, s.servePrimitiveWrite))
	mux.Handle("POST /v1/consolidate", s.guardedScoped(routeOther, "sources", nil, s.servePrimitiveConsolidate))
	mux.Handle("POST /v1/search", s.guardedScoped(routeSearch, "views", nil, s.serveLiteSearch))
	mux.Handle("POST /v1/resolve", s.guardedScoped(routeOther, "views", nil, s.serveCitationsResolve))
	s.registerEngineEventRoutes(mux)
}

type primitiveWriteRecord struct {
	liteAddRecord
	ContentHash string `json:"contentHash,omitempty"`
}

type primitiveWriteRequest struct {
	viewOwner
	SourceID      string                 `json:"sourceId,omitempty"`
	SourceName    string                 `json:"sourceName,omitempty"`
	Name          string                 `json:"name,omitempty"`
	ID            string                 `json:"id,omitempty"`
	Role          string                 `json:"role,omitempty"`
	Title         string                 `json:"title,omitempty"`
	Content       string                 `json:"content,omitempty"`
	Locator       string                 `json:"locator,omitempty"`
	ContentHash   string                 `json:"contentHash,omitempty"`
	EventAt       string                 `json:"eventAt,omitempty"`
	Supersedes    []string               `json:"supersedes,omitempty"`
	Record        *primitiveWriteRecord  `json:"record,omitempty"`
	Records       []primitiveWriteRecord `json:"records,omitempty"`
	JSONL         string                 `json:"jsonl,omitempty"`
	WriteMode     string                 `json:"writeMode,omitempty"`
	IfVersion     string                 `json:"ifVersion,omitempty"`
	Prepare       string                 `json:"prepare,omitempty"`
	OpID          string                 `json:"opId,omitempty"`
	RequestDigest string                 `json:"requestDigest,omitempty"`
}

func deterministicLocatorRecordID(locator string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(locator)))
	return "loc-" + hex.EncodeToString(sum[:16])
}

func sha256Prefix32(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:16])
}

func verifyOptionalHash(content, expected string) bool {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return true
	}
	full := sha256.Sum256([]byte(content))
	fullHex := hex.EncodeToString(full[:])
	shortHex := sha256Prefix32(content)
	return strings.EqualFold(expected, shortHex) || strings.EqualFold(expected, fullHex)
}

func (s *Server) servePrimitiveWrite(w http.ResponseWriter, r *http.Request) {
	var req primitiveWriteRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || d.Decode(new(any)) != io.EOF {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_write", "Invalid write request body")
		return
	}

	if req.Content != "" && !verifyOptionalHash(req.Content, req.ContentHash) {
		writeLiteAddError(w, http.StatusBadRequest, "content_hash_mismatch", "contentHash does not match content SHA-256")
		return
	}
	if req.Record != nil && !verifyOptionalHash(req.Record.Content, firstNonEmpty(req.Record.ContentHash, req.ContentHash)) {
		writeLiteAddError(w, http.StatusBadRequest, "content_hash_mismatch", "record contentHash does not match content SHA-256")
		return
	}
	for _, rec := range req.Records {
		if !verifyOptionalHash(rec.Content, rec.ContentHash) {
			writeLiteAddError(w, http.StatusBadRequest, "content_hash_mismatch", "batch record contentHash does not match content SHA-256")
			return
		}
	}

	fwd := liteAddRequest{
		viewOwner:     req.viewOwner,
		SourceID:      req.SourceID,
		SourceName:    req.SourceName,
		Name:          req.Name,
		ID:            req.ID,
		Role:          req.Role,
		Title:         req.Title,
		Content:       req.Content,
		Locator:       req.Locator,
		EventAt:       req.EventAt,
		Supersedes:    req.Supersedes,
		JSONL:         req.JSONL,
		WriteMode:     req.WriteMode,
		IfVersion:     req.IfVersion,
		Prepare:       req.Prepare,
		OpID:          req.OpID,
		RequestDigest: req.RequestDigest,
	}
	if req.Record == nil && req.Content != "" && strings.TrimSpace(fwd.ID) == "" && strings.TrimSpace(fwd.Locator) != "" {
		fwd.ID = deterministicLocatorRecordID(fwd.Locator)
	}
	if req.Record != nil {
		rec := req.Record.liteAddRecord
		if strings.TrimSpace(rec.ID) == "" {
			if loc := firstNonEmpty(rec.Locator, req.Locator); loc != "" {
				rec.ID = deterministicLocatorRecordID(loc)
			}
		}
		fwd.Record = &rec
	}
	if len(req.Records) > 0 {
		fwd.Records = make([]liteAddRecord, len(req.Records))
		for i, rec := range req.Records {
			lr := rec.liteAddRecord
			if strings.TrimSpace(lr.ID) == "" {
				if loc := firstNonEmpty(lr.Locator, req.Locator); loc != "" {
					lr.ID = deterministicLocatorRecordID(loc)
				}
			}
			fwd.Records[i] = lr
		}
	}

	raw, err := json.Marshal(fwd)
	if err != nil {
		writeLiteAddError(w, http.StatusInternalServerError, "encode_error", "failed to forward write")
		return
	}
	r2 := r.Clone(r.Context())
	r2.Body = io.NopCloser(bytes.NewReader(raw))
	r2.ContentLength = int64(len(raw))
	s.serveLiteAdd(w, r2)
}

type primitiveConsolidateRequest struct {
	viewOwner
	SourceID      string   `json:"sourceId,omitempty"`
	SourceIDs     []string `json:"sourceIds,omitempty"`
	OpID          string   `json:"opId,omitempty"`
	RequestDigest string   `json:"requestDigest,omitempty"`
}

func (s *Server) servePrimitiveConsolidate(w http.ResponseWriter, r *http.Request) {
	var req primitiveConsolidateRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || d.Decode(new(any)) != io.EOF {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_consolidate", "Invalid consolidate request body")
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	admin, _ := r.Context().Value(viewAdminKey{}).(bool)
	if req.Key != "" && (!admin || !isUserKey(req.Key) || req.UserID != "") ||
		req.Key == "" && (strings.TrimSpace(req.UserID) == "" || len(req.UserID) > 512) {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_consolidate", "Invalid or missing userId")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), max(30*time.Second, s.searchTimeout))
	defer cancel()

	var (
		user *userEntry
		err  error
	)
	if req.Key != "" {
		user, err = s.users.acquireKey(ctx, req.Key, false)
	} else {
		user, err = s.users.acquire(ctx, req.UserID, false)
	}
	if err != nil {
		sourceError(w, "consolidate", err)
		return
	}
	if user == nil {
		writeJSON(w, http.StatusOK, map[string]any{"consolidated": 0, "pending": 0})
		return
	}
	defer s.users.release(user)

	sreq := sourceRequest{
		viewOwner:     req.viewOwner,
		SourceID:      req.SourceID,
		SourceIDs:     req.SourceIDs,
		OpID:          req.OpID,
		RequestDigest: req.RequestDigest,
	}
	out, err := s.consolidateSourceOp(ctx, user, sreq, true)
	if err != nil {
		sourceError(w, "consolidate", err)
		return
	}

	respMap := map[string]any{}
	if raw, ok := out.(json.RawMessage); ok {
		_ = json.Unmarshal(raw, &respMap)
	}
	if len(respMap) == 0 {
		respMap["result"] = out
	}
	if req.SourceID != "" {
		settled := false
		if src, sErr := user.agent.GetSource(ctx, req.SourceID); sErr == nil {
			respMap["sourceId"] = src.ID
			respMap["sourceVersion"] = src.Version
			respMap["pending"] = src.Ready
			settled = src.Ready == 0
		}
		if rawRev, rErr := user.store.CurrentRevision(ctx); rErr == nil && rawRev != "" {
			respMap["rawRevision"] = rawRev
		}
		if art, aErr := user.store.ConsolidatedArtifactsForSource(ctx, req.SourceID, settled); aErr == nil {
			respMap["consolidatedLocators"] = art.Locators
			respMap["consolidatedRecordIds"] = art.RecordIDs
			respMap["locatorHashes"] = art.LocatorHashes
			respMap["consolidated"] = len(art.RecordIDs)
		}
	}
	writeJSON(w, http.StatusOK, respMap)
}
