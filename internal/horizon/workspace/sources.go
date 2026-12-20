package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	hzconsolidate "github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzsafety "github.com/mnemon-dev/mnemon/internal/horizon/safety"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
	hzview "github.com/mnemon-dev/mnemon/internal/horizon/view"
)

// Source operations are opt-in siblings of the AML protocol. They commit raw
// text immediately; only a source checkpoint/background policy queues folding.
type sourceRequest struct {
	After string `json:"after,omitempty"`
	Limit int    `json:"limit,omitempty"`
	viewOwner
	Source               *hzstore.SourceSpec                `json:"source,omitempty"`
	Document             *hzstore.PutSourceDocumentRequest  `json:"document,omitempty"`
	Upserts              []hzstore.PutSourceDocumentRequest `json:"upserts,omitempty"`
	Deletes              []hzstore.SyncDocumentDelete       `json:"deletes,omitempty"`
	SourceID             string                             `json:"sourceId,omitempty"`
	DocumentID           string                             `json:"documentId,omitempty"`
	IfVersion            string                             `json:"ifVersion,omitempty"`
	ThroughRevision      string                             `json:"throughRevision,omitempty"`
	SourceIDs            []string                           `json:"sourceIds,omitempty"`
	Question             string                             `json:"question,omitempty"`
	TopK                 int                                `json:"topK,omitempty"`
	AllowNewEmbedding    bool                               `json:"allowNewEmbedding,omitempty"`
	StreamID             string                             `json:"streamId,omitempty"`
	Format               string                             `json:"format,omitempty"`
	ExpectedBytes        *int64                             `json:"expectedBytes,omitempty"`
	ExpectedPrefixDigest string                             `json:"expectedPrefixDigest,omitempty"`
	Title                string                             `json:"title,omitempty"`
	Locator              string                             `json:"locator,omitempty"`
	EventAt              string                             `json:"eventAt,omitempty"`
	Data                 string                             `json:"data,omitempty"`
	TargetSourceID       string                             `json:"targetSourceId,omitempty"`
	OriginSourceID       string                             `json:"originSourceId,omitempty"`
	RecordIDs            []string                           `json:"recordIds,omitempty"`
	AttachmentID         string                             `json:"attachmentId,omitempty"`
	Mandatory            *bool                              `json:"mandatory,omitempty"`
	SupersedesID         string                             `json:"supersedesId,omitempty"`
	RevokeAttachmentID   string                             `json:"revokeAttachmentId,omitempty"`
	OpID                 string                             `json:"opId,omitempty"`
	RequestDigest        string                             `json:"requestDigest,omitempty"`
}

func (s *Server) registerSourceRoutes(mux *http.ServeMux, prefix string, admin bool) {
	isV1 := strings.Contains(prefix, "/v1/")
	canonicalV1 := !admin && strings.HasPrefix(prefix, "/v1/sources")
	for _, name := range []string{"list", "register", "status", "records", "documents", "get", "put", "sync", "delete", "consolidate", "search", "manifest", "append", "attach-records"} {
		// Ad-hoc search on canonical v1 and admin surfaces is unified under POST /v1/search;
		// keep legacy /sources/search only for AML benchmark/golden replay compatibility.
		if name == "search" && (canonicalV1 || admin || isV1) {
			continue
		}
		// Canonical v1 surfaces expose /records exclusively and standardize writes on Record put/sync.
		if (name == "documents" || name == "append") && isV1 {
			continue
		}
		if name == "records" && !isV1 {
			continue
		}
		kind := routeOther
		var gate *gate
		switch name {
		case "put", "sync", "append", "attach-records":
			kind, gate = routeAdd, s.addGate
		case "register", "delete":
			gate = s.addGate
		case "consolidate":
			// Gate acquired inside executeOperation after opId singleflight / lock check.
			gate = nil
		case "search":
			kind, gate = routeSearch, nil
		case "list", "status", "records", "documents", "get", "manifest":
			gate = nil
		}
		actionName := name
		call := func(w http.ResponseWriter, r *http.Request) {
			if admin {
				r = r.WithContext(context.WithValue(r.Context(), viewAdminKey{}, true))
			}
			s.sourceRequestWithMode(w, r, actionName, isV1)
		}
		var handler http.Handler = s.guardedScoped(kind, "sources", gate, call)
		if admin {
			handler = s.admitted(kind, gate, s.recovered(kind, call))
		}
		mux.Handle("POST "+prefix+"/"+name, handler)
		if name == "list" {
			mux.Handle("GET "+prefix, handler)
		}
	}
}

func sourceError(w http.ResponseWriter, action string, err error) {
	targetKind := hzstore.TargetSourceSearch
	if action == "consolidate" {
		targetKind = hzstore.TargetSourceConsolidate
	}
	if writeOperationError(w, targetKind, err) {
		return
	}
	status, code, message := 500, "source_unavailable", "Source request failed"
	switch {
	case errors.Is(err, hzstore.ErrSourceInvalid):
		status, code, message = 400, "invalid_source", "Invalid source request"
	case errors.Is(err, hzretrieve.ErrNoModelConfigured):
		status, code, message = 400, "model_not_configured", err.Error()
	case errors.Is(err, hzstore.ErrSourceNotFound):
		status, code, message = 404, "source_not_found", "Source or document not found"
	case errors.Is(err, hzstore.ErrStreamPrefixMismatch):
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":         "stream_prefix_mismatch",
			"syncRequired": true,
			"error":        err.Error(),
		})
		return
	case errors.Is(err, hzstore.ErrStreamOffsetMismatch):
		status, code, message = 409, "stream_offset_mismatch", err.Error()
	case errors.Is(err, hzstore.ErrSourceConflict):
		status, code, message = 409, "source_conflict", "Source or document changed; reload before saving"
	case errors.Is(err, hzllm.ErrBudgetCap):
		status, code, message = 429, "budget_exceeded", err.Error()
	case retryable(err), errors.Is(err, hzllm.ErrModelUnavailable):
		status, code, message = 503, "source_unavailable", "Source request canceled or service unavailable"
	}
	writeJSON(w, status, map[string]string{"code": code, "error": message})
}

func (s *Server) sourceRequestWithMode(w http.ResponseWriter, r *http.Request, action string, canonicalV1 bool) {
	var req sourceRequest
	if r.Method == http.MethodGet && action == "list" {
		q := r.URL.Query()
		req.UserID = q.Get("userId")
		req.Key = q.Get("key")
	} else if canonicalV1 {
		var v1Req v1SourceRequest
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
		d.DisallowUnknownFields()
		if d.Decode(&v1Req) != nil || d.Decode(new(any)) != io.EOF {
			sourceError(w, action, hzstore.ErrSourceInvalid)
			return
		}
		req = v1Req.toInternalRequest()
	} else {
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
		d.DisallowUnknownFields()
		if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF {
			sourceError(w, action, hzstore.ErrSourceInvalid)
			return
		}
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}

	admin, _ := r.Context().Value(viewAdminKey{}).(bool)
	if req.Key != "" && (!admin || !isUserKey(req.Key) || req.UserID != "") ||
		req.Key == "" && (strings.TrimSpace(req.UserID) == "" || len(req.UserID) > 512) {
		sourceError(w, action, hzstore.ErrSourceInvalid)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), max(30*time.Second, s.searchTimeout))
	defer cancel()
	var user *userEntry
	var err error
	if req.Key != "" {
		user, err = s.users.acquireKey(ctx, req.Key, false)
	} else {
		user, err = s.users.acquire(ctx, req.UserID, action == "register")
	}
	if err == nil && user == nil {
		if action == "list" {
			empty := hzstore.SourceList{Sources: []hzstore.Source{}, Revision: hzstore.EmptyRevision}
			if canonicalV1 {
				writeJSON(w, 200, toV1SourceList(empty))
			} else {
				writeJSON(w, 200, empty)
			}
			return
		}
		err = hzstore.ErrSourceNotFound
	}
	if err != nil {
		sourceError(w, action, err)
		return
	}
	defer s.users.release(user)
	nameUser(ctx, user.key)
	value, err := s.sourceAction(ctx, user, action, req, canonicalV1)
	if err != nil {
		sourceError(w, action, err)
		return
	}
	if raw, ok := value.(json.RawMessage); ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	writeJSON(w, 200, value)
}

func (s *Server) sourceAction(ctx context.Context, user *userEntry, action string, req sourceRequest, canonicalV1 bool) (any, error) {
	switch action {
	case "register":
		if req.Source == nil {
			return nil, hzstore.ErrSourceInvalid
		}
		user.writes.Lock()
		out, err := user.agent.RegisterSource(ctx, hzstore.RegisterSourceRequest{SourceSpec: *req.Source, IfVersion: req.IfVersion})
		user.writes.Unlock()
		if err != nil {
			return nil, err
		}
		if out.Consolidation == "background" && s.sched != nil {
			s.sched.Notify(ctx, user.key, 0)
		}
		if canonicalV1 {
			return toV1Source(out), nil
		}
		return out, nil
	case "list":
		out, err := user.agent.ListSources(ctx)
		if err != nil || !canonicalV1 {
			return out, err
		}
		return toV1SourceList(out), nil
	case "status":
		out, err := user.agent.GetSource(ctx, req.SourceID)
		if err != nil || !canonicalV1 {
			return out, err
		}
		return toV1Source(out), nil
	case "records", "documents":
		out, err := user.agent.ListSourceDocumentsPage(ctx, req.SourceID, req.After, req.Limit)
		if err != nil || !canonicalV1 {
			return out, err
		}
		return toV1RecordList(out), nil
	case "get":
		out, err := user.agent.GetSourceDocument(ctx, req.SourceID, req.DocumentID)
		if err != nil || !canonicalV1 {
			return out, err
		}
		return toV1SourceRecord(out), nil
	case "put":
		if req.Document == nil {
			return nil, hzstore.ErrSourceInvalid
		}
		opID := strings.TrimSpace(req.OpID)
		clientDigest := strings.TrimSpace(req.RequestDigest)
		if len(opID) > 256 || len(clientDigest) > 512 {
			return nil, hzstore.ErrSourceInvalid
		}
		docReq := *req.Document
		var receipt *hzstore.WriteReceiptSpec
		if opID != "" {
			canonicalPayload := map[string]any{
				"route":      "source_put",
				"sourceId":   docReq.SourceID,
				"id":         docReq.ID,
				"role":       docReq.Role,
				"title":      docReq.Title,
				"content":    docReq.Content,
				"locator":    docReq.Locator,
				"eventAt":    docReq.EventAt,
				"supersedes": docReq.Supersedes,
				"ifVersion":  docReq.IfVersion,
			}
			encodedDigest := hzstore.EncodeRequestDigest(clientDigest, canonicalRequestDigest(canonicalPayload))
			receipt = &hzstore.WriteReceiptSpec{
				OpID:          opID,
				Action:        hzstore.TargetSourcePut,
				SourceID:      docReq.SourceID,
				RequestDigest: encodedDigest,
			}
			docReq.Receipt = receipt
			docReq.BuildResponse = func(doc hzstore.SourceDocument, _, _ string) string {
				var out any = doc
				if canonicalV1 {
					out = toV1SourceRecord(doc)
				}
				b, _ := json.Marshal(out)
				return string(b)
			}
		}
		user.LockWrites()
		defer user.UnlockWrites()
		out, err := s.putSource(ctx, user, &docReq)
		if err != nil {
			return nil, err
		}
		if receipt != nil && receipt.Replayed {
			return json.RawMessage(receipt.Committed.ResponseJSON), nil
		}
		if !canonicalV1 {
			return out, nil
		}
		if doc, ok := out.(hzstore.SourceDocument); ok {
			return toV1SourceRecord(doc), nil
		}
		return out, nil
	case "sync":
		opID := strings.TrimSpace(req.OpID)
		clientDigest := strings.TrimSpace(req.RequestDigest)
		if len(opID) > 256 || len(clientDigest) > 512 {
			return nil, hzstore.ErrSourceInvalid
		}
		syncReq := hzstore.SyncSourceRequest{
			SourceID: req.SourceID,
			Upserts:  req.Upserts,
			Deletes:  req.Deletes,
		}
		var receipt *hzstore.WriteReceiptSpec
		if opID != "" {
			canonicalPayload := map[string]any{
				"route":    "source_sync",
				"sourceId": req.SourceID,
				"upserts":  req.Upserts,
				"deletes":  req.Deletes,
			}
			encodedDigest := hzstore.EncodeRequestDigest(clientDigest, canonicalRequestDigest(canonicalPayload))
			receipt = &hzstore.WriteReceiptSpec{
				OpID:          opID,
				Action:        hzstore.TargetSourceSync,
				SourceID:      req.SourceID,
				RequestDigest: encodedDigest,
			}
			syncReq.Receipt = receipt
			syncReq.BuildResponse = func(res hzstore.SyncSourceResult, _, _ string) string {
				var out any = res
				if canonicalV1 {
					out = toV1SyncResult(res)
				}
				b, _ := json.Marshal(out)
				return string(b)
			}
		}
		user.LockWrites()
		defer user.UnlockWrites()
		res, err := user.agent.SyncSourceDocuments(ctx, syncReq)
		if err != nil {
			return nil, err
		}
		if receipt != nil && receipt.Replayed {
			return json.RawMessage(receipt.Committed.ResponseJSON), nil
		}
		if len(res.Deleted) > 0 || slices.ContainsFunc(res.Upserted, func(d hzstore.SourceDocument) bool { return d.Generation > 1 }) {
			_ = user.store.RedactOperationCachePayloads(context.WithoutCancel(ctx), "source_replaced", []string{req.SourceID}, false)
		}
		if res.Source.Consolidation == "background" && s.sched != nil && res.TotalBytes > 0 {
			s.sched.Notify(ctx, user.key, res.TotalBytes)
		}
		if len(res.Upserted) > 0 || len(res.Deleted) > 0 {
			s.emitSourceUpdated(ctx, user, req.SourceID)
		}
		if canonicalV1 {
			return toV1SyncResult(res), nil
		}
		return res, nil
	case "delete":
		user.LockWrites()
		defer user.UnlockWrites()
		var err error
		reason := "source_deleted"
		if strings.TrimSpace(req.DocumentID) == "" {
			err = user.agent.DeleteSource(ctx, req.SourceID, req.IfVersion)
		} else {
			reason = "source_replaced"
			err = user.agent.DeleteSourceDocument(ctx, req.SourceID, req.DocumentID, req.IfVersion)
		}
		if err != nil {
			return nil, err
		}
		_ = user.store.RedactOperationCachePayloads(context.WithoutCancel(ctx), reason, []string{req.SourceID}, false)
		s.emitSourceUpdated(ctx, user, req.SourceID)
		return map[string]bool{"deleted": true}, nil
	case "consolidate":
		return s.consolidateSourceOp(ctx, user, req, canonicalV1)
	case "search":
		return s.searchSourceOp(ctx, user, req)
	case "manifest":
		sid := req.SourceID
		out, err := user.store.GetSourceManifest(ctx, user.agent.Overlay(), sid)
		if err != nil || !canonicalV1 {
			return out, err
		}
		return toV1Manifest(out), nil
	case "append":
		streamID := req.StreamID
		var expBytes int64
		if req.ExpectedBytes != nil {
			expBytes = *req.ExpectedBytes
		}
		expDigest := req.ExpectedPrefixDigest
		opID := strings.TrimSpace(req.OpID)
		clientDigest := strings.TrimSpace(req.RequestDigest)
		user.LockWrites()
		defer user.UnlockWrites()
		res, err := user.store.AppendSourceStream(ctx, user.agent.Overlay(), hzstore.AppendStreamRequest{
			SourceID:             req.SourceID,
			StreamID:             streamID,
			Format:               req.Format,
			ExpectedBytes:        expBytes,
			ExpectedPrefixDigest: expDigest,
			OpID:                 opID,
			RequestDigest:        clientDigest,
			Title:                req.Title,
			Locator:              req.Locator,
			EventAt:              req.EventAt,
			Data:                 req.Data,
		})
		if err != nil {
			return nil, err
		}
		if res.Source.Consolidation == "background" && s.sched != nil && len(req.Data) > 0 {
			s.sched.Notify(ctx, user.key, int64(len(req.Data)))
		}
		s.emitSourceUpdated(ctx, user, req.SourceID)
		return res, nil
	case "attach-records":
		targetID := strings.TrimSpace(req.TargetSourceID)
		if targetID == "" {
			targetID = req.SourceID
		}
		opID := strings.TrimSpace(req.OpID)
		clientDigest := strings.TrimSpace(req.RequestDigest)
		if len(opID) > 256 || len(clientDigest) > 512 {
			return nil, hzstore.ErrSourceInvalid
		}
		recIDs := req.RecordIDs
		mandatory := true
		if req.Mandatory != nil {
			mandatory = *req.Mandatory
		}
		attReq := hzstore.AttachRecordsRequest{
			TargetSourceID:     targetID,
			OriginSourceID:     req.OriginSourceID,
			RecordIDs:          recIDs,
			AttachmentID:       req.AttachmentID,
			Mandatory:          mandatory,
			SupersedesID:       req.SupersedesID,
			RevokeAttachmentID: req.RevokeAttachmentID,
		}
		var receipt *hzstore.WriteReceiptSpec
		if opID != "" {
			canonicalPayload := map[string]any{
				"route":              "source_attach_records",
				"targetSourceId":     targetID,
				"originSourceId":     strings.TrimSpace(req.OriginSourceID),
				"recordIds":          recIDs,
				"attachmentId":       strings.TrimSpace(req.AttachmentID),
				"mandatory":          mandatory,
				"supersedesId":       strings.TrimSpace(req.SupersedesID),
				"revokeAttachmentId": strings.TrimSpace(req.RevokeAttachmentID),
			}
			encodedDigest := hzstore.EncodeRequestDigest(clientDigest, canonicalRequestDigest(canonicalPayload))
			receipt = &hzstore.WriteReceiptSpec{
				OpID:          opID,
				Action:        hzstore.TargetSourceAttach,
				SourceID:      targetID,
				RequestDigest: encodedDigest,
			}
			attReq.Receipt = receipt
			attReq.BuildResponse = func(atts []hzstore.SourceAttachment, _, _ string) string {
				b, _ := json.Marshal(map[string]any{"attachments": atts})
				return string(b)
			}
		}
		user.LockWrites()
		defer user.UnlockWrites()
		atts, err := user.store.AttachSourceRecords(ctx, attReq)
		if err != nil {
			return nil, err
		}
		if receipt != nil && receipt.Replayed {
			return json.RawMessage(receipt.Committed.ResponseJSON), nil
		}
		s.emitSourceUpdated(ctx, user, targetID)
		return map[string]any{"attachments": atts}, nil
	}
	return nil, hzstore.ErrSourceInvalid
}

func (s *Server) consolidateSourceOp(ctx context.Context, user *userEntry, req sourceRequest, canonicalV1 bool) (any, error) {
	if !hzstore.ValidSourceID(req.SourceID) {
		return nil, hzstore.ErrSourceInvalid
	}
	if !s.HasModels() {
		return nil, hzretrieve.ErrNoModelConfigured
	}
	opID := strings.TrimSpace(req.OpID)
	clientDigest := strings.TrimSpace(req.RequestDigest)

	if s.amlCompat && opID == "" {
		if err := s.acquireGateSlot(ctx, routeOther, s.searchGate); err != nil {
			return nil, err
		}
		defer s.releaseGateSlot(s.searchGate)
		if s.sched == nil {
			return nil, hzstore.ErrSourceConflict
		}
		user.writes.Lock()
		out, err := user.agent.RequestSourceConsolidation(ctx, req.SourceID, req.ThroughRevision)
		user.writes.Unlock()
		if err == nil {
			s.sched.Notify(ctx, user.key, 0)
		}
		return out, err
	}

	canonicalPayload := map[string]any{
		"route":           "source_consolidate",
		"sourceId":        req.SourceID,
		"throughRevision": req.ThroughRevision,
	}
	if req.AllowNewEmbedding {
		canonicalPayload["allowNewEmbedding"] = req.AllowNewEmbedding
	}

	rawJSON, _, err := s.executeOperation(
		ctx,
		user,
		opID,
		clientDigest,
		canonicalPayload,
		hzstore.TargetSourceConsolidate,
		req.SourceID,
		true,
		routeOther,
		s.searchGate,
		nil,
		func(opCtx context.Context, runner *opRunner) (any, string, error) {
			if err := user.agent.CheckSourcesExist(opCtx, []string{req.SourceID}); err != nil {
				return nil, "", err
			}
			src, err := s.foldSourceBatches(opCtx, user, runner, req.SourceID, req.ThroughRevision)
			if err != nil {
				return nil, "", err
			}
			if err := checkOpRunnerHealthy(runner); err != nil {
				return nil, "", err
			}

			if !canonicalV1 && opID == "" {
				return src, src.Version, nil
			}
			return func(st hzstore.OperationStatus) any {
				var wireSrc any = src
				if canonicalV1 {
					wireSrc = toV1Source(src)
				}
				return map[string]any{
					"source":    wireSrc,
					"opId":      st.OpID,
					"operation": st,
				}
			}, src.Version, nil
		},
	)
	if err != nil {
		return nil, err
	}
	s.emitConsolidated(ctx, user, req.SourceID, hzstore.Scope{}, nil)
	return json.RawMessage(rawJSON), nil
}

func (s *Server) foldSourceBatches(ctx context.Context, user *userEntry, runner *opRunner, sourceID, throughRevision string) (hzstore.Source, error) {
	user.writes.Lock()
	src, err := user.agent.RequestSourceConsolidation(ctx, sourceID, throughRevision)
	user.writes.Unlock()
	if err != nil {
		return hzstore.Source{}, err
	}
	if s.timelines {
		if s.sched != nil {
			releaseSched := s.sched.Hold(user.key)
			defer releaseSched()
		}
		foldedTotal := 0
		for batch := 0; batch < maxConsolidateCalls; batch++ {
			cur, err := user.agent.GetSource(ctx, sourceID)
			if err != nil {
				return hzstore.Source{}, err
			}
			src = cur
			if cur.Ready == 0 {
				break
			}
			eCtx := withStepKindOverride(ctx, "consolidate")
			res, err := s.consolidateOnce(eCtx, user, hzconsolidate.ConsolidateRequest{
				TargetSourceIDs: []string{sourceID},
				MaxBatches:      1,
				DeferLinks:      s.mode == ConsolidationBackground,
			})
			s.metrics.consolidated(res)
			if err != nil {
				return hzstore.Source{}, err
			}
			foldedTotal += res.Folded
			if runner != nil {
				if wm, wmErr := user.agent.SourceSettledWatermark(ctx, sourceID); wmErr == nil && wm != "" {
					_ = runner.recordSettledWatermarks(ctx, map[string]string{sourceID: wm})
				}
			}
			if res.Folded == 0 || res.Remaining == 0 {
				break
			}
		}
		if foldedTotal > 0 {
			_ = user.agent.WarmLayerForSources(ctx, hzstore.Scope{}, []string{sourceID})
		}
		if s.mode == ConsolidationOff && user.store.CountPendingLinkBackfills(ctx, hzstore.Scope{}) > 0 {
			_, _ = user.agent.BackfillDegradedLinks(ctx, hzstore.Scope{})
		}
		if refreshed, err := user.agent.GetSource(ctx, sourceID); err == nil {
			src = refreshed
		}
	} else if s.sched != nil {
		s.sched.Notify(ctx, user.key, 0)
	}
	return src, nil
}

func (s *Server) searchSourceOp(ctx context.Context, user *userEntry, req sourceRequest) (any, error) {
	opID := strings.TrimSpace(req.OpID)
	clientDigest := strings.TrimSpace(req.RequestDigest)

	if s.amlCompat && opID == "" {
		if err := s.acquireGateSlot(ctx, routeSearch, s.searchGate); err != nil {
			return nil, err
		}
		defer s.releaseGateSlot(s.searchGate)
		start := time.Now()
		items, view, err := s.executeSourceSearch(ctx, user, hzstore.Scope{SourceIDs: req.SourceIDs}, req.Question, req.TopK)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"items":      s.prepareSearchItems(items),
			"view":       s.maskRetrieveView(view),
			"noEvidence": view.NoEvidence,
			"elapsedMs":  time.Since(start).Milliseconds(),
		}, nil
	}

	if len(req.SourceIDs) == 0 || len(req.SourceIDs) > 4096 || strings.TrimSpace(req.Question) == "" || len(req.Question) > 65536 || req.TopK < 0 || req.TopK > 500 {
		return nil, hzstore.ErrSourceInvalid
	}

	sortedSrcs := slices.Clone(req.SourceIDs)
	slices.Sort(sortedSrcs)
	canonicalPayload := map[string]any{
		"route":     "source_search",
		"sourceIds": sortedSrcs,
		"question":  strings.TrimSpace(req.Question),
		"topK":      req.TopK,
	}
	targetID := strings.Join(sortedSrcs, ",")

	var builtSpec hzview.ViewSpec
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
		hzstore.TargetSourceSearch,
		targetID,
		false,
		routeSearch,
		s.searchGate,
		nil,
		hooks,
		func(opCtx context.Context, runner *opRunner) (any, string, error) {
			start := time.Now()
			var (
				items []SearchItem
				view  hzretrieve.View
				err   error
				mode  = "grounded"
			)
			if !s.HasModels() {
				mode = "lexical-only"
				items, view, err = s.lexicalSearchForScope(opCtx, user, hzstore.Scope{SourceIDs: req.SourceIDs}, req.Question, nil, req.TopK)
			} else {
				items, view, err = s.executeSourceSearch(opCtx, user, hzstore.Scope{SourceIDs: req.SourceIDs}, req.Question, req.TopK)
			}
			if err != nil {
				return nil, "", err
			}
			if err := checkOpRunnerHealthy(runner); err != nil {
				return nil, "", err
			}
			elapsed := time.Since(start).Milliseconds()
			preparedItems := s.prepareSearchItems(items)
			maskedView := s.maskRetrieveView(view)

			builtSpec = hzview.ViewSpec{
				ID:       "src-search:" + targetID,
				Task:     req.Question,
				Source:   "search",
				Scope:    hzstore.Scope{SourceIDs: slices.Clone(sortedSrcs)},
				MaxItems: max(1, s.topK(req.TopK)),
			}
			snapVal := s.viewSearchSnapshotForSpec(builtSpec, preparedItems, view)
			builtSnap = &snapVal

			return func(st hzstore.OperationStatus) any {
				resp := map[string]any{
					"mode":       mode,
					"items":      preparedItems,
					"view":       maskedView,
					"noEvidence": view.NoEvidence,
					"builtMask":  s.currentSafetyMask(),
					"elapsedMs":  elapsed,
				}
				if opID != "" {
					resp["opId"] = st.OpID
					resp["operation"] = st
				}
				return resp
			}, view.Revision, nil
		},
	)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(rawJSON), nil
}

func (s *Server) verifySearchOperationDeliverable(ctx context.Context, user *userEntry, st hzstore.OperationStatus, rawJSON []byte) ([]byte, error) {
	if reason, redacted := redactReasonFromPayload(rawJSON); redacted {
		return nil, &opSecurityFenceError{
			OpID:          st.OpID,
			ResultVersion: st.ResultVersion,
			Reason:        reason,
			Message:       "Cached search result was redacted (" + reason + ")",
		}
	}
	dir := s.users.dir(user.key)
	mask := s.currentSafetyMask()

	var legacy struct {
		Items     []hzview.ViewSearchItem `json:"items"`
		View      hzretrieve.View         `json:"view"`
		BuiltMask *bool                   `json:"builtMask,omitempty"`
	}
	if err := json.Unmarshal(rawJSON, &legacy); err != nil {
		return rawJSON, nil
	}
	var sourceIDs []string
	for _, rawID := range strings.Split(st.TargetID, ",") {
		if sid := strings.TrimSpace(rawID); sid != "" {
			sourceIDs = append(sourceIDs, sid)
		}
	}
	sources := map[string][]hzstore.Reference{}
	for _, rec := range legacy.View.Records {
		sources[rec.ID] = []hzstore.Reference{rec.Reference}
	}
	for _, block := range legacy.View.Index {
		if id := blockID(block); id != "" && len(sources[id]) == 0 {
			if len(block.SourceRecords) > 0 {
				sources[id] = block.SourceRecords
			} else {
				sources[id] = block.Records
			}
		}
	}
	builtMask := false
	if legacy.BuiltMask != nil {
		builtMask = *legacy.BuiltMask
	}
	spec := hzview.ViewSpec{
		ID:     "src-search:" + st.TargetID,
		Source: "search",
		Scope:  hzstore.Scope{SourceIDs: sourceIDs},
	}
	snap := hzview.ViewSearchSnapshot{
		DeliveryPolicyVersion: hzview.CurrentDeliveryPolicyVersion,
		BuiltMask:             builtMask,
		Items:                 legacy.Items,
		Sources:               sources,
		RawRevision:           legacy.View.Revision,
		IndexRevision:         legacy.View.IndexRevision,
		NoEvidence:            legacy.View.NoEvidence,
	}
	if _, _, fErr := hzview.VerifySnapshotDeliverable(
		ctx, user.store, dir, spec, &snap,
		s.viewSearchPolicy(), hzview.CurrentDeliveryPolicyVersion, &mask, s.currentBuildSignature,
	); fErr != nil {
		return nil, opSecurityFenceFromErr(st.OpID, st.ResultVersion, fErr)
	}
	return rawJSON, nil
}

func (s *Server) maskRetrieveView(v hzretrieve.View) hzretrieve.View {
	if !s.currentSafetyMask() {
		return v
	}
	if len(v.Records) > 0 {
		v.Records = slices.Clone(v.Records)
		for i := range v.Records {
			v.Records[i].Text, _ = hzsafety.Mask(v.Records[i].Text)
		}
	}
	if len(v.Index) > 0 {
		v.Index = slices.Clone(v.Index)
		for i := range v.Index {
			v.Index[i].Title, _ = hzsafety.Mask(v.Index[i].Title)
			v.Index[i].Text, _ = hzsafety.Mask(v.Index[i].Text)
		}
	}
	return v
}

func (s *Server) putSource(ctx context.Context, user *userEntry, doc *hzstore.PutSourceDocumentRequest) (any, error) {
	if doc == nil {
		return nil, hzstore.ErrSourceInvalid
	}
	out, err := user.agent.PutSourceDocument(ctx, *doc)
	if err != nil {
		return nil, err
	}
	if doc.Receipt != nil && doc.Receipt.Replayed {
		return out, nil
	}
	if out.Generation > 1 {
		_ = user.store.RedactOperationCachePayloads(context.WithoutCancel(ctx), "source_replaced", []string{doc.SourceID}, false)
	}
	source, err := user.agent.GetSource(ctx, doc.SourceID)
	if err != nil {
		return nil, err
	}
	if source.Consolidation == "background" && s.sched != nil {
		s.sched.Notify(ctx, user.key, int64(len(doc.Content)))
	}
	s.emitSourceUpdated(ctx, user, doc.SourceID)
	return out, nil
}

func (s *Server) executeSourceSearch(ctx context.Context, user *userEntry, scope hzstore.Scope, question string, topK int) ([]SearchItem, hzretrieve.View, error) {
	return s.executeSourceSearchWithLimits(ctx, user, scope, question, nil, topK, 0, 0)
}

func (s *Server) executeSourceSearchForSpec(ctx context.Context, user *userEntry, spec hzview.ViewSpec) ([]SearchItem, hzretrieve.View, error) {
	return s.executeSourceSearchWithLimits(ctx, user, spec.Scope, spec.Task, nil, s.effectiveSpecTopK(spec), spec.MaxCharacters, spec.MaxCandidates)
}

func (s *Server) executeSourceSearchWithLimits(ctx context.Context, user *userEntry, scope hzstore.Scope, question string, recent []hzretrieve.Message, topK, maxChars, maxCand int) ([]SearchItem, hzretrieve.View, error) {
	if len(scope.SourceIDs) == 0 || len(scope.SourceIDs) > 4096 || strings.TrimSpace(question) == "" || len(question) > 65536 || topK < 0 || topK > 500 {
		return nil, hzretrieve.View{}, hzstore.ErrSourceInvalid
	}
	if err := user.agent.CheckSourcesExist(ctx, scope.SourceIDs); err != nil {
		return nil, hzretrieve.View{}, err
	}
	topK = s.topK(topK)
	if s.maxItems > 0 {
		topK = min(topK, s.maxItems)
	}
	// In particular, do not call AML's executeSearch: its flush would override
	// the source checkpoint chosen by a content adapter.
	view, err := user.agent.Read(ctx, hzretrieve.ReadRequest{
		Question:      question,
		Recent:        recent,
		Scope:         scope,
		MaxItems:      topK,
		MaxCharacters: maxChars,
		MaxCandidates: maxCand,
	})
	if err != nil {
		return nil, view, err
	}
	return searchItems(view, topK, s.config.MemoryConfig.View != nil && s.config.MemoryConfig.View.Compact), view, nil
}
