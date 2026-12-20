package workspace

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzsafety "github.com/mnemon-dev/mnemon/internal/horizon/safety"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
	hzview "github.com/mnemon-dev/mnemon/internal/horizon/view"
)

const defaultLiteSourceID = "lite-default"

// RegisterLiteRoutes mounts the shared convenience entrypoints (/v1/add and
// /v1/search) in both Lite and Full runtime modes.
func (s *Server) RegisterLiteRoutes(mux *http.ServeMux) {
	mux.Handle("POST /v1/add", s.guardedScoped(routeAdd, "sources", s.addGate, s.serveLiteAdd))
	mux.Handle("POST /v1/search", s.guardedScoped(routeSearch, "views", nil, s.serveLiteSearch))
}

// MountLiteDisabledRoutes registers explicit 404 lite_mode_disabled handlers for
// Full-mode lifecycle, workspace discovery, and citation routes when serving in
// Lite mode.
func (s *Server) MountLiteDisabledRoutes(mux *http.ServeMux) {
	disabled := s.metrics.instrument(routeOther, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if RejectRestrictedUserToken(w, r) {
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{
			"code":  "lite_mode_disabled",
			"error": "endpoint is disabled in lite mode",
		})
	}))
	for _, pat := range []string{
		"/v1/sources", "/v1/sources/",
		"/v1/views", "/v1/views/",
		"/v1/workspace/",
		"/v1/citations/",
	} {
		mux.Handle(pat, disabled)
	}
}

type liteAddRecord struct {
	Position   *hzstore.SessionPosition `json:"position,omitempty"`
	ID         string                   `json:"id,omitempty"`
	Role       string                   `json:"role,omitempty"`
	Title      string                   `json:"title,omitempty"`
	Content    string                   `json:"content"`
	Locator    string                   `json:"locator,omitempty"`
	EventAt    string                   `json:"eventAt,omitempty"`
	Supersedes []string                 `json:"supersedes,omitempty"`
	IfVersion  string                   `json:"ifVersion,omitempty"`
}

type liteAddRequest struct {
	viewOwner
	SourceID      string          `json:"sourceId,omitempty"`
	SourceName    string          `json:"sourceName,omitempty"`
	Name          string          `json:"name,omitempty"`
	ID            string          `json:"id,omitempty"`
	Role          string          `json:"role,omitempty"`
	Title         string          `json:"title,omitempty"`
	Content       string          `json:"content,omitempty"`
	Locator       string          `json:"locator,omitempty"`
	EventAt       string          `json:"eventAt,omitempty"`
	Supersedes    []string        `json:"supersedes,omitempty"`
	Record        *liteAddRecord  `json:"record,omitempty"`
	Records       []liteAddRecord `json:"records,omitempty"`
	JSONL         string          `json:"jsonl,omitempty"`
	WriteMode     string          `json:"writeMode,omitempty"`
	IfVersion     string          `json:"ifVersion,omitempty"`
	Prepare       string          `json:"prepare,omitempty"`
	OpID          string          `json:"opId,omitempty"`
	RequestDigest string          `json:"requestDigest,omitempty"`
}

type liteAddDocSpec struct {
	Position   *hzstore.SessionPosition `json:"position,omitempty"`
	ID         string                   `json:"id"`
	Role       string                   `json:"role,omitempty"`
	Title      string                   `json:"title,omitempty"`
	Content    string                   `json:"content"`
	Locator    string                   `json:"locator,omitempty"`
	EventAt    string                   `json:"eventAt,omitempty"`
	Supersedes []string                 `json:"supersedes,omitempty"`
	IfVersion  string                   `json:"ifVersion,omitempty"`
}

type liteSearchRequest struct {
	viewOwner
	Query         string               `json:"query"`
	Recent        []hzretrieve.Message `json:"recent,omitempty"`
	SourceIDs     []string             `json:"sourceIds,omitempty"`
	TopK          int                  `json:"topK,omitempty"`
	MaxCharacters int                  `json:"maxCharacters,omitempty"`
	OpID          string               `json:"opId,omitempty"`
	RequestDigest string               `json:"requestDigest,omitempty"`
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func writeLiteAddError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"code": code, "error": msg})
}

func deterministicLiteRecordID(sourceID, opID string, idx int) string {
	if opID != "" {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d", sourceID, opID, idx)))
		return "rec-" + hex.EncodeToString(sum[:8])
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "rec-" + hex.EncodeToString(b[:])
}

func normalizeLiteRecordSpec(r liteAddRecord, fallbackRole, fallbackTitle, fallbackLocator, fallbackEventAt string, fallbackSupersedes []string, sourceID, opID string, idx int) (liteAddDocSpec, error) {
	if !utf8.ValidString(r.Content) || strings.TrimSpace(r.Content) == "" {
		return liteAddDocSpec{}, errors.New("record content must be non-empty valid UTF-8")
	}
	id := strings.TrimSpace(r.ID)
	if id == "" {
		id = deterministicLiteRecordID(sourceID, opID, idx)
	}
	supersedes := r.Supersedes
	if len(supersedes) == 0 {
		supersedes = fallbackSupersedes
	}
	return liteAddDocSpec{
		Position: r.Position, ID: id,
		Role:       firstNonEmpty(r.Role, fallbackRole),
		Title:      firstNonEmpty(r.Title, fallbackTitle),
		Content:    r.Content,
		Locator:    firstNonEmpty(r.Locator, fallbackLocator),
		EventAt:    firstNonEmpty(r.EventAt, fallbackEventAt),
		Supersedes: supersedes,
		IfVersion:  strings.TrimSpace(r.IfVersion),
	}, nil
}

func parseLiteAddPlan(req liteAddRequest, sourceID, opID string) ([]liteAddDocSpec, error) {
	if req.Content != "" && !utf8.ValidString(req.Content) {
		return nil, errors.New("content must be valid UTF-8")
	}
	if req.JSONL != "" && !utf8.ValidString(req.JSONL) {
		return nil, errors.New("jsonl must be valid UTF-8")
	}
	hasBatch := req.JSONL != "" || len(req.Records) > 0
	hasSingle := req.Record != nil || req.Content != ""
	if !hasBatch && !hasSingle {
		return nil, errors.New("add requires content, record, records, or jsonl")
	}
	if hasBatch && hasSingle {
		return nil, errors.New("cannot combine single record/content with records or jsonl batch")
	}
	if req.Record != nil && req.Content != "" {
		return nil, errors.New("cannot combine inline content with record object")
	}

	if hasBatch {
		if req.JSONL != "" && len(req.Records) > 0 {
			return nil, errors.New("cannot combine jsonl and records in the same request")
		}
		var batch []liteAddRecord
		if req.JSONL != "" {
			if strings.ContainsRune(req.JSONL, '\x00') {
				return nil, errors.New("jsonl cannot contain NUL bytes")
			}
			lines := strings.Split(strings.TrimRight(req.JSONL, "\r\n"), "\n")
			for lineIdx, line := range lines {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				var item liteAddRecord
				dec := json.NewDecoder(strings.NewReader(line))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&item); err != nil || dec.Decode(new(any)) != io.EOF {
					return nil, fmt.Errorf("jsonl line %d is not a valid standard Record object", lineIdx+1)
				}
				batch = append(batch, item)
			}
			if len(batch) == 0 {
				return nil, errors.New("jsonl contains no complete records")
			}
		} else {
			batch = req.Records
		}
		if len(batch) > 500 {
			return nil, errors.New("batch exceeds 500 records per request")
		}
		out := make([]liteAddDocSpec, 0, len(batch))
		for i, r := range batch {
			spec, err := normalizeLiteRecordSpec(r, req.Role, req.Title, req.Locator, req.EventAt, req.Supersedes, sourceID, opID, i)
			if err != nil {
				return nil, fmt.Errorf("record %d: %w", i, err)
			}
			out = append(out, spec)
		}
		return out, nil
	}

	var single liteAddRecord
	if req.Record != nil {
		single = *req.Record
	} else {
		single = liteAddRecord{
			ID:         req.ID,
			Role:       req.Role,
			Title:      req.Title,
			Content:    req.Content,
			Locator:    req.Locator,
			EventAt:    req.EventAt,
			Supersedes: req.Supersedes,
		}
	}
	spec, err := normalizeLiteRecordSpec(single, req.Role, req.Title, req.Locator, req.EventAt, req.Supersedes, sourceID, opID, 0)
	if err != nil {
		return nil, err
	}
	return []liteAddDocSpec{spec}, nil
}

func (s *Server) serveLiteAdd(w http.ResponseWriter, r *http.Request) {
	var req liteAddRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || d.Decode(new(any)) != io.EOF {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_add", "Invalid add request body")
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	admin, _ := r.Context().Value(viewAdminKey{}).(bool)
	if req.Key != "" && (!admin || !isUserKey(req.Key) || req.UserID != "") ||
		req.Key == "" && (strings.TrimSpace(req.UserID) == "" || len(req.UserID) > 512) {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_add", "Invalid or missing userId")
		return
	}
	if req.WriteMode != "" && req.WriteMode != "append" && req.WriteMode != "replace" {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_add", "writeMode must be append or replace")
		return
	}
	if req.Prepare != "" && req.Prepare != "defer" && req.Prepare != "inline" {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_add", "prepare must be defer or inline")
		return
	}
	if req.Prepare == "inline" && !s.HasModels() {
		sourceError(w, "consolidate", hzretrieve.ErrNoModelConfigured)
		return
	}

	sourceID := firstNonEmpty(req.SourceID, defaultLiteSourceID)
	if !hzstore.ValidSourceID(sourceID) {
		sourceError(w, "put", hzstore.ErrSourceInvalid)
		return
	}
	opID := strings.TrimSpace(req.OpID)
	clientDigest := strings.TrimSpace(req.RequestDigest)
	ifVersion := strings.TrimSpace(req.IfVersion)
	if len(opID) > 256 || len(clientDigest) > 512 {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_add", "Invalid opId or requestDigest")
		return
	}

	docs, err := parseLiteAddPlan(req, sourceID, opID)
	if err != nil {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_add", err.Error())
		return
	}

	normalizedDocs := make([]hzstore.PutSourceDocumentRequest, len(docs))
	for i, spec := range docs {
		putReq := hzstore.PutSourceDocumentRequest{
			SourceID: sourceID,
			Position: spec.Position, ID: spec.ID,
			Role:         spec.Role,
			Title:        spec.Title,
			Content:      spec.Content,
			Locator:      spec.Locator,
			EventAt:      spec.EventAt,
			Supersedes:   slices.Clone(spec.Supersedes),
			IfVersion:    firstNonEmpty(spec.IfVersion, ifVersion),
			ForceReplace: req.WriteMode == "replace",
		}
		if vErr := hzstore.ValidatePutDocument(&putReq); vErr != nil {
			sourceError(w, "put", vErr)
			return
		}
		normalizedDocs[i] = putReq
	}

	canonicalPayload := map[string]any{
		"route":      "lite_add",
		"source_id":  sourceID,
		"write_mode": req.WriteMode,
		"if_version": ifVersion,
		"prepare":    req.Prepare,
		"records":    docs,
	}
	encodedDigest := hzstore.EncodeRequestDigest(clientDigest, canonicalRequestDigest(canonicalPayload))

	ctx, cancel := context.WithTimeout(r.Context(), max(30*time.Second, s.searchTimeout))
	defer cancel()

	var user *userEntry
	if req.Key != "" {
		user, err = s.users.acquireKey(ctx, req.Key, false)
	} else {
		user, err = s.users.acquire(ctx, req.UserID, true)
	}
	if err != nil {
		sourceError(w, "put", err)
		return
	}
	if user == nil {
		sourceError(w, "put", hzstore.ErrSourceNotFound)
		return
	}
	defer s.users.release(user)

	runInlinePrepare := func() (hzstore.Source, *hzstore.OperationStatus, error) {
		var opOut hzstore.OperationStatus
		var foldedSrc hzstore.Source
		_, opOut, err := s.executeOperation(
			ctx,
			user,
			opID,
			clientDigest,
			canonicalPayload,
			hzstore.TargetLiteAdd,
			sourceID,
			true,
			routeOther,
			s.searchGate,
			nil,
			func(opCtx context.Context, runner *opRunner) (any, string, error) {
				folded, err := s.foldSourceBatches(opCtx, user, runner, sourceID, "")
				if err != nil {
					return nil, "", err
				}
				if err := checkOpRunnerHealthy(runner); err != nil {
					return nil, "", err
				}
				foldedSrc = folded
				return map[string]any{"source": toV1Source(folded)}, folded.Version, nil
			},
		)
		if err != nil {
			return hzstore.Source{}, nil, err
		}
		if foldedSrc.ID == "" {
			foldedSrc, _ = user.agent.GetSource(ctx, sourceID)
		}
		return foldedSrc, &opOut, nil
	}

	var receiptSpec *hzstore.WriteReceiptSpec
	if opID != "" {
		receiptSpec = &hzstore.WriteReceiptSpec{
			OpID:          opID,
			Action:        hzstore.TargetLiteAdd,
			SourceID:      sourceID,
			RequestDigest: encodedDigest,
		}
	}

	writeAddReplay := func(prev hzstore.WriteReceipt) {
		var replayResp map[string]any
		if err := json.Unmarshal([]byte(prev.ResponseJSON), &replayResp); err != nil || replayResp == nil {
			replayResp = map[string]any{}
		}
		replayResp["replayed"] = true
		if opID != "" {
			replayResp["opId"] = opID
			if _, ok := replayResp["writeReceiptId"]; !ok && prev.ReceiptID != "" {
				replayResp["writeReceiptId"] = prev.ReceiptID
			}
		}
		if req.Prepare == "inline" {
			if st, sErr := user.store.GetOperation(ctx, opID); sErr == nil && st.State == hzstore.OpStateSucceeded {
				if st.ResultJSON != "" {
					var opRes map[string]any
					if json.Unmarshal([]byte(st.ResultJSON), &opRes) == nil && opRes["source"] != nil {
						replayResp["source"] = opRes["source"]
					}
				}
				replayResp["operation"] = st
			} else {
				foldedSrc, opSt, prepErr := runInlinePrepare()
				if prepErr != nil {
					sourceError(w, "consolidate", prepErr)
					return
				}
				if foldedSrc.ID != "" {
					replayResp["source"] = toV1Source(foldedSrc)
				}
				if opSt != nil {
					replayResp["operation"] = opSt
				}
			}
		}
		writeJSON(w, http.StatusOK, replayResp)
	}

	user.LockWrites()
	if receiptSpec != nil {
		prev, found, rErr := user.store.CheckWriteReceiptReplay(ctx, *receiptSpec)
		if rErr != nil {
			user.UnlockWrites()
			sourceError(w, "put", rErr)
			return
		}
		if found {
			user.UnlockWrites()
			writeAddReplay(prev)
			return
		}
	}

	var autoCreateSpec *hzstore.SourceSpec
	existingSrc, srcErr := user.agent.GetSource(ctx, sourceID)
	if errors.Is(srcErr, hzstore.ErrSourceNotFound) {
		spec := hzstore.SourceSpec{
			ID:            sourceID,
			Name:          firstNonEmpty(req.SourceName, req.Name, sourceID),
			Writes:        "append",
			Consolidation: "manual",
		}
		if vErr := hzstore.ValidateSourceSpec(&spec); vErr != nil {
			user.UnlockWrites()
			sourceError(w, "register", vErr)
			return
		}
		autoCreateSpec = &spec
	} else if srcErr != nil {
		user.UnlockWrites()
		sourceError(w, "put", srcErr)
		return
	}

	type simDocState struct {
		exists         bool
		preExisted     bool
		preExistingDoc hzstore.SourceDocument
		current        hzstore.SourceDocument
		mutatedInBatch bool
		firstIfVersion string
		writeCount     int
		finalReq       hzstore.PutSourceDocumentRequest
	}
	simByID := make(map[string]*simDocState, len(docs))
	mutatedOrder := make([]string, 0, len(docs))
	anyReplaced := false
	allUnchanged := true

	for i, rawSpec := range docs {
		putReq := normalizedDocs[i]
		effIfVer := putReq.IfVersion
		st, seen := simByID[putReq.ID]
		if !seen {
			st = &simDocState{}
			if autoCreateSpec == nil {
				ex, gErr := user.store.GetSourceDocument(ctx, sourceID, putReq.ID)
				if gErr == nil {
					st.exists = true
					st.preExisted = true
					st.preExistingDoc = ex
					st.current = ex
				} else if !errors.Is(gErr, hzstore.ErrSourceNotFound) {
					user.UnlockWrites()
					sourceError(w, "put", gErr)
					return
				}
			}
			simByID[putReq.ID] = st
		}

		if st.exists {
			sameMeta := (rawSpec.Role == "" || st.current.Role == putReq.Role) &&
				(rawSpec.Title == "" || st.current.Title == putReq.Title) &&
				(rawSpec.Locator == "" || st.current.Locator == putReq.Locator) &&
				(rawSpec.EventAt == "" || st.current.EventAt == putReq.EventAt) &&
				(len(rawSpec.Supersedes) == 0 || slices.Equal(st.current.Supersedes, putReq.Supersedes))
			fill, err := st.current.NeedsPosition(putReq.Position)
			if err != nil {
				user.UnlockWrites()
				sourceError(w, "put", err)
				return
			}
			same := st.current.Content == putReq.Content && sameMeta
			if same && !fill {
				if effIfVer != "" && (st.mutatedInBatch || effIfVer != st.current.Version) {
					user.UnlockWrites()
					sourceError(w, "put", hzstore.ErrSourceConflict)
					return
				}
				continue
			}
			if same {
				// A sparse retry can supply only missing position metadata.
				// Retain every other field from the authoritative document.
				putReq.Title, putReq.Locator = st.current.Title, st.current.Locator
				putReq.EventAt, putReq.Supersedes = st.current.EventAt, st.current.Supersedes
			} else if req.WriteMode != "replace" {
				user.UnlockWrites()
				resp := map[string]any{
					"code":     "replace_required",
					"error":    "record already exists with different content; set writeMode=\"replace\" to overwrite",
					"sourceId": sourceID,
					"recordId": putReq.ID,
				}
				if st.current.Version != "" {
					resp["currentVersion"] = st.current.Version
				}
				writeJSON(w, http.StatusConflict, resp)
				return
			}
			if st.mutatedInBatch {
				if effIfVer != "" {
					user.UnlockWrites()
					sourceError(w, "put", hzstore.ErrSourceConflict)
					return
				}
			} else {
				if effIfVer != "" && effIfVer != st.current.Version {
					user.UnlockWrites()
					sourceError(w, "put", hzstore.ErrSourceConflict)
					return
				}
				st.firstIfVersion = effIfVer
			}
			st.current = hzstore.SourceDocument{
				Position:   putReq.Position,
				SourceID:   sourceID,
				ID:         putReq.ID,
				Role:       putReq.Role,
				Title:      putReq.Title,
				Content:    putReq.Content,
				Locator:    putReq.Locator,
				EventAt:    putReq.EventAt,
				Supersedes: putReq.Supersedes,
			}
			if !st.mutatedInBatch {
				st.mutatedInBatch = true
				mutatedOrder = append(mutatedOrder, putReq.ID)
			}
			st.writeCount++
			anyReplaced = anyReplaced || !same
			allUnchanged = false
			putReq.IfVersion = st.firstIfVersion
			putReq.ForceReplace = true
			st.finalReq = putReq
			continue
		}

		if effIfVer != "" {
			user.UnlockWrites()
			sourceError(w, "put", hzstore.ErrSourceConflict)
			return
		}
		st.exists = true
		st.mutatedInBatch = true
		st.firstIfVersion = ""
		st.writeCount = 1
		st.current = hzstore.SourceDocument{
			Position:   putReq.Position,
			SourceID:   sourceID,
			ID:         putReq.ID,
			Role:       putReq.Role,
			Title:      putReq.Title,
			Content:    putReq.Content,
			Locator:    putReq.Locator,
			EventAt:    putReq.EventAt,
			Supersedes: putReq.Supersedes,
		}
		mutatedOrder = append(mutatedOrder, putReq.ID)
		allUnchanged = false
		st.finalReq = putReq
	}

	buildAddResp := func(src hzstore.Source, docsOut []hzstore.SourceDocument, replaced bool, rev, receiptID string) map[string]any {
		v1Records := toV1SourceRecords(docsOut)
		m := map[string]any{
			"sourceId":  sourceID,
			"source":    toV1Source(src),
			"records":   v1Records,
			"written":   len(v1Records),
			"replaced":  replaced,
			"unchanged": allUnchanged,
			"revision":  rev,
			"replayed":  false,
		}
		if len(v1Records) == 1 {
			m["record"] = v1Records[0]
			m["recordId"] = v1Records[0].ID
		}
		if opID != "" {
			m["opId"] = opID
			if receiptID != "" {
				m["writeReceiptId"] = receiptID
			}
		}
		return m
	}

	resolveWrittenDocs := func(upserted []hzstore.SourceDocument) ([]hzstore.SourceDocument, bool) {
		upsertedByID := make(map[string]hzstore.SourceDocument, len(upserted))
		replaced := anyReplaced
		for _, d := range upserted {
			upsertedByID[d.ID] = d
			if d.Generation > 1 && d.Generation != simByID[d.ID].preExistingDoc.Generation {
				replaced = true
			}
		}
		out := make([]hzstore.SourceDocument, len(normalizedDocs))
		for i, nd := range normalizedDocs {
			if d, ok := upsertedByID[nd.ID]; ok {
				out[i] = d
			} else if st := simByID[nd.ID]; st != nil {
				out[i] = st.preExistingDoc
			}
		}
		return out, replaced
	}

	var (
		writtenDocs      []hzstore.SourceDocument
		updatedSrc       hzstore.Source
		finalRevision    string
		committedReceipt hzstore.WriteReceipt
	)

	if !allUnchanged {
		syncUpserts := make([]hzstore.PutSourceDocumentRequest, len(mutatedOrder))
		for k, id := range mutatedOrder {
			syncUpserts[k] = simByID[id].finalReq
		}
		syncReq := hzstore.SyncSourceRequest{
			SourceID:         sourceID,
			Upserts:          syncUpserts,
			AutoCreateSource: autoCreateSpec,
			Receipt:          receiptSpec,
		}
		if receiptSpec != nil {
			syncReq.BuildResponse = func(res hzstore.SyncSourceResult, rev, rid string) string {
				merged, replaced := resolveWrittenDocs(res.Upserted)
				b, _ := json.Marshal(buildAddResp(res.Source, merged, replaced, rev, rid))
				return string(b)
			}
		}
		syncRes, syncErr := user.agent.SyncSourceDocuments(ctx, syncReq)
		if syncErr != nil {
			user.UnlockWrites()
			sourceError(w, "put", syncErr)
			return
		}
		if receiptSpec != nil && receiptSpec.Replayed {
			user.UnlockWrites()
			writeAddReplay(receiptSpec.Committed)
			return
		}
		writtenDocs, anyReplaced = resolveWrittenDocs(syncRes.Upserted)
		updatedSrc = syncRes.Source
		finalRevision = syncRes.Revision
		if receiptSpec != nil {
			committedReceipt = receiptSpec.Committed
		}
	} else {
		writtenDocs, _ = resolveWrittenDocs(nil)
		updatedSrc = existingSrc
		snap, gErr := user.store.Get(ctx, hzstore.GetRequest{IDs: []string{}})
		if gErr != nil {
			user.UnlockWrites()
			sourceError(w, "put", gErr)
			return
		}
		finalRevision = snap.Revision
		if receiptSpec != nil {
			spec := *receiptSpec
			spec.BuildResponse = func(rev, rid string) string {
				b, _ := json.Marshal(buildAddResp(updatedSrc, writtenDocs, false, rev, rid))
				return string(b)
			}
			rec, replayed, recErr := user.store.CommitUnchangedWriteReceipt(ctx, spec, finalRevision)
			if recErr != nil {
				user.UnlockWrites()
				sourceError(w, "put", recErr)
				return
			}
			if replayed {
				user.UnlockWrites()
				writeAddReplay(rec)
				return
			}
			committedReceipt = rec
		}
	}

	if anyReplaced {
		_ = user.store.RedactOperationCachePayloads(context.WithoutCancel(ctx), "source_replaced", []string{sourceID}, false)
	}
	if updatedSrc.Consolidation == "background" && s.sched != nil && !allUnchanged {
		totalLen := 0
		for _, id := range mutatedOrder {
			totalLen += len(simByID[id].finalReq.Content)
		}
		s.sched.Notify(ctx, user.key, int64(totalLen))
	}

	respMap := buildAddResp(updatedSrc, writtenDocs, anyReplaced, finalRevision, committedReceipt.ReceiptID)
	user.UnlockWrites()
	if !allUnchanged {
		var appended []string
		if !anyReplaced {
			for _, id := range mutatedOrder {
				loc := strings.TrimSpace(simByID[id].finalReq.Locator)
				if loc == "" {
					appended = nil
					break
				}
				appended = append(appended, loc)
			}
		}
		s.emitSourceUpdated(ctx, user, sourceID, appended...)
	}

	if req.Prepare == "inline" {
		foldedSrc, opSt, prepErr := runInlinePrepare()
		if prepErr != nil {
			sourceError(w, "consolidate", prepErr)
			return
		}
		if foldedSrc.ID != "" {
			respMap["source"] = toV1Source(foldedSrc)
		}
		if opSt != nil {
			respMap["operation"] = opSt
		}
		s.emitConsolidated(ctx, user, sourceID, hzstore.Scope{}, nil)
	}

	writeJSON(w, http.StatusOK, respMap)
}

func trimItemsByUnicodeChars(items []SearchItem, sources map[string][]hzstore.Reference, maxChars int) ([]SearchItem, map[string][]hzstore.Reference, string) {
	if maxChars <= 0 {
		texts := make([]string, 0, len(items))
		for _, item := range items {
			texts = append(texts, item.Content)
		}
		return items, sources, strings.Join(texts, "\n\n")
	}
	kept := make([]SearchItem, 0, len(items))
	keptSources := make(map[string][]hzstore.Reference, len(sources))
	texts := make([]string, 0, len(items))
	used := 0
	for _, item := range items {
		sep := 0
		if len(kept) > 0 {
			sep = 2
		}
		itemRunes := utf8.RuneCountInString(item.Content)
		if used+sep+itemRunes <= maxChars {
			kept = append(kept, item)
			if refs, ok := sources[item.ID]; ok {
				keptSources[item.ID] = refs
			}
			texts = append(texts, item.Content)
			used += sep + itemRunes
			continue
		}
		rem := maxChars - used - sep
		if rem > 0 {
			runes := []rune(item.Content)
			if len(runes) > rem {
				item.Content = string(runes[:rem])
			}
			kept = append(kept, item)
			if refs, ok := sources[item.ID]; ok {
				keptSources[item.ID] = refs
			}
			texts = append(texts, item.Content)
		}
		break
	}
	return kept, keptSources, strings.Join(texts, "\n\n")
}

func (s *Server) serveLiteSearch(w http.ResponseWriter, r *http.Request) {
	var req liteSearchRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || d.Decode(new(any)) != io.EOF {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_search", "Invalid search request body")
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	admin, _ := r.Context().Value(viewAdminKey{}).(bool)
	if req.Key != "" && (!admin || !isUserKey(req.Key) || req.UserID != "") ||
		req.Key == "" && (strings.TrimSpace(req.UserID) == "" || len(req.UserID) > 512) {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_search", "Invalid or missing userId")
		return
	}

	query := strings.TrimSpace(req.Query)
	if query == "" || len(query) > 16000 || !utf8.ValidString(query) {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_search", "query is required and must be <= 16000 valid UTF-8 bytes")
		return
	}
	if len(req.Recent) > 10 {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_search", "recent cannot exceed 10 messages")
		return
	}
	var recent []hzretrieve.Message
	if len(req.Recent) > 0 {
		recent = make([]hzretrieve.Message, 0, len(req.Recent))
		for _, m := range req.Recent {
			role := strings.TrimSpace(m.Role)
			text := strings.TrimSpace(m.Text)
			if (role != "user" && role != "assistant") || text == "" || len(text) > 8000 || !utf8.ValidString(text) {
				writeLiteAddError(w, http.StatusBadRequest, "invalid_search", "recent messages must have role user or assistant and 1..8000 valid UTF-8 bytes of text")
				return
			}
			recent = append(recent, hzretrieve.Message{Role: role, Text: text})
		}
	}
	sourceIDs := req.SourceIDs
	if len(sourceIDs) > 32 {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_search", "sourceIds cannot exceed 32 items")
		return
	}
	for _, sid := range sourceIDs {
		if !hzstore.ValidSourceID(sid) {
			sourceError(w, "search", hzstore.ErrSourceInvalid)
			return
		}
	}
	topK := req.TopK
	if topK < 0 || topK > 100 {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_search", "topK must be between 0 and 100")
		return
	}
	maxChars := req.MaxCharacters
	if maxChars != 0 && (maxChars < 256 || maxChars > 16000) {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_search", "maxCharacters must be between 256 and 16000")
		return
	}

	opID := strings.TrimSpace(req.OpID)
	clientDigest := strings.TrimSpace(req.RequestDigest)
	if len(opID) > 256 || len(clientDigest) > 512 {
		writeLiteAddError(w, http.StatusBadRequest, "invalid_search", "Invalid opId or requestDigest")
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
		user, err = s.users.acquire(ctx, req.UserID, opID != "")
	}
	if err != nil {
		sourceError(w, "search", err)
		return
	}
	if user == nil {
		if len(sourceIDs) > 0 {
			sourceError(w, "search", hzstore.ErrSourceNotFound)
			return
		}
		mode := "grounded"
		if !s.HasModels() {
			mode = "lexical-only"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"mode":              mode,
			"content":           "",
			"items":             []SearchItem{},
			"searchItems":       []SearchItem{},
			"citationSummaries": map[string][]hzview.CitationSummary{},
			"sources":           map[string][]hzstore.Reference{},
			"noEvidence":        true,
			"stats":             hzview.ReadStats{},
		})
		return
	}
	defer s.users.release(user)

	if len(sourceIDs) > 0 {
		if err := user.agent.CheckSourcesExist(ctx, sourceIDs); err != nil {
			sourceError(w, "search", err)
			return
		}
	}

	effTopK := s.topK(topK)
	if s.maxItems > 0 {
		effTopK = min(effTopK, s.maxItems)
	}
	effMaxChars := maxChars
	if effMaxChars == 0 {
		effMaxChars = 1200
		if vc := s.config.MemoryConfig.View; vc != nil && vc.CharacterLimit() > 0 {
			effMaxChars = vc.CharacterLimit()
		}
	}

	sortedSrcs := slices.Clone(sourceIDs)
	slices.Sort(sortedSrcs)
	builtSpec := hzview.ViewSpec{
		ID:            "lite-search",
		Task:          query,
		Source:        "search",
		Scope:         hzstore.Scope{SourceIDs: sortedSrcs},
		TopK:          effTopK,
		MaxItems:      effTopK,
		MaxCharacters: effMaxChars,
		Preset:        hzview.PresetHorizonV1,
	}

	canonicalPayload := map[string]any{
		"route":          "lite_search",
		"query":          query,
		"source_ids":     sortedSrcs,
		"top_k":          effTopK,
		"max_characters": effMaxChars,
		"preset":         builtSpec.Preset,
		"policy":         s.viewSearchPolicy(),
		"signature":      s.currentBuildSignature(builtSpec),
	}
	if len(recent) > 0 {
		canonicalPayload["recent"] = recent
	}

	targetID := defaultLiteSourceID
	if len(sortedSrcs) > 0 {
		targetID = strings.Join(sortedSrcs, ",")
	}

	var builtSnap *hzview.ViewSearchSnapshot
	hooks := opHooks{
		VerifyDeliverable: func(vCtx context.Context, st hzstore.OperationStatus, rawJSON []byte) ([]byte, error) {
			return s.verifySearchOperationDeliverable(vCtx, user, st, rawJSON)
		},
		AroundComplete: func(commitFn func() error) error {
			user.LockWrites()
			defer user.UnlockWrites()
			if builtSnap != nil && !s.amlCompat {
				mask := s.currentSafetyMask()
				if _, _, fErr := hzview.VerifySnapshotDeliverable(
					ctx, user.store, s.users.dir(user.key), builtSpec, builtSnap,
					s.viewSearchPolicy(), hzview.CurrentDeliveryPolicyVersion, &mask, s.currentBuildSignature,
				); fErr != nil {
					return opSecurityFenceFromErr(opID, builtSnap.RawRevision, fErr)
				}
			}
			return commitFn()
		},
	}

	rawJSON, _, err := s.executeOperationWithHooks(
		ctx,
		user,
		opID,
		clientDigest,
		canonicalPayload,
		hzstore.TargetLiteSearch,
		targetID,
		false,
		routeSearch,
		s.searchGate,
		nil,
		hooks,
		func(opCtx context.Context, runner *opRunner) (any, string, error) {
			var (
				snapVal hzview.ViewSearchSnapshot
				err     error
				mode    = "grounded"
			)
			if !s.HasModels() {
				mode = "lexical-only"
				lexItems, lexView, lexErr := s.lexicalSearchForScope(opCtx, user, builtSpec.Scope, builtSpec.Task, recent, effTopK)
				if lexErr != nil {
					return nil, "", lexErr
				}
				snapVal = s.viewSearchSnapshotWithUser(opCtx, user, builtSpec, lexItems, lexView)
			} else {
				snapVal, err = s.buildSearchSnapshot(opCtx, user, builtSpec, recent)
				if err != nil {
					return nil, "", err
				}
			}
			if err := checkOpRunnerHealthy(runner); err != nil {
				return nil, "", err
			}

			items := snapVal.Items
			sources := snapVal.Sources
			if sources == nil {
				sources = map[string][]hzstore.Reference{}
			}
			charCap := maxChars
			if charCap == 0 {
				charCap = 0
			}
			trimmedItems, trimmedSources, renderedContent := trimItemsByUnicodeChars(items, sources, charCap)
			snapVal.Items = trimmedItems
			snapVal.Sources = trimmedSources
			builtSnap = &snapVal

			summaries, err := hzview.BuildCitationSummaries(opCtx, user.store, snapVal.RawRevision, trimmedItems, trimmedSources)
			if err != nil {
				return nil, "", err
			}
			if s.currentSafetyMask() {
				for itemID, cites := range summaries {
					for i := range cites {
						cites[i].Title, _ = hzsafety.Mask(cites[i].Title)
					}
					summaries[itemID] = cites
				}
			}

			return func(st hzstore.OperationStatus) any {
				return map[string]any{
					"mode":              mode,
					"content":           renderedContent,
					"items":             trimmedItems,
					"searchItems":       trimmedItems,
					"citationSummaries": summaries,
					"sources":           trimmedSources,
					"noEvidence":        snapVal.NoEvidence,
					"builtMask":         snapVal.BuiltMask,
					"stats":             snapVal.Stats,
					"opId":              st.OpID,
					"operation":         st,
				}
			}, snapVal.RawRevision, nil
		},
	)
	if err != nil {
		sourceError(w, "search", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(rawJSON)
}
