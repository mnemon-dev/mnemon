package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
	hzview "github.com/mnemon-dev/mnemon/internal/horizon/view"
)

// Views are optional sibling operations. Add/Search handlers, wire shapes,
// prompts and consolidation triggers are deliberately shared unchanged.
type viewAdminKey struct{}

type viewOwner struct {
	UserID string `json:"userId,omitempty"`
	Key    string `json:"key,omitempty"`
}

func (s *Server) registerViewRoutes(mux *http.ServeMux, prefix string, admin bool) {
	canonicalV1 := !admin && strings.HasPrefix(prefix, "/v1/views")
	wrap := func(gate *gate, fn http.HandlerFunc) http.Handler {
		if admin {
			// AdminHandler already verifies its own token. Never require the
			// public bearer as a second credential or bypass admission.
			return s.admitted(routeOther, gate, s.recovered(routeOther, func(w http.ResponseWriter, r *http.Request) {
				fn(w, r.WithContext(context.WithValue(r.Context(), viewAdminKey{}, true)))
			}))
		}
		return s.guardedScoped(routeOther, "views", gate, fn)
	}
	for _, route := range []struct {
		name    string
		gate    *gate
		handler http.HandlerFunc
	}{
		{"build", nil, s.buildOrRegisterView(true)},
		{"register", nil, s.buildOrRegisterView(false)},
		{"versions", nil, s.listViewVersions},
		{"read", nil, func(w http.ResponseWriter, r *http.Request) { s.readViewWithMode(w, r, canonicalV1) }},
		{"list", nil, func(w http.ResponseWriter, r *http.Request) { s.listViewsWithMode(w, r, canonicalV1) }},
		{"refresh", nil, s.refreshView},
		{"delete", s.addGate, s.deleteView},
	} {
		mux.Handle("POST "+prefix+"/"+route.name, wrap(route.gate, route.handler))
	}
	mux.Handle("GET "+prefix, wrap(nil, func(w http.ResponseWriter, r *http.Request) { s.listViewsGETWithMode(w, r, canonicalV1) }))
	mux.Handle("DELETE "+prefix+"/{id}", wrap(s.addGate, s.deleteViewByID))
}

func decodeViewRequest(w http.ResponseWriter, r *http.Request, out any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			writeJSON(w, 413, map[string]string{"error": "View request exceeds 16 MiB", "code": "invalid_view"})
		} else {
			viewError(w, hzview.ErrViewInvalid)
		}
		return false
	}
	if d.Decode(new(any)) != io.EOF {
		viewError(w, hzview.ErrViewInvalid)
		return false
	}
	return true
}

func viewError(w http.ResponseWriter, err error) {
	if writeOperationError(w, hzstore.TargetViewBuild, err) {
		return
	}
	var staleErr *hzview.ViewStaleError
	if errors.As(err, &staleErr) {
		writeJSON(w, http.StatusConflict, map[string]string{
			"code":   "view_stale",
			"reason": staleErr.Reason,
			"error":  staleErr.Error(),
		})
		return
	}
	status, code, message := 500, "view_unavailable", "View request failed"
	switch {
	case errors.Is(err, hzretrieve.ErrNoModelConfigured):
		status, code, message = 400, "model_not_configured", err.Error()
	case errors.Is(err, hzview.ErrInvalidCursor):
		status, code, message = 400, "invalid_cursor", err.Error()
	case errors.Is(err, hzview.ErrViewInvalid):
		status, code, message = 400, "invalid_view", err.Error()
	case errors.Is(err, hzview.ErrViewNotFound):
		status, code, message = 404, "view_not_found", err.Error()
	case errors.Is(err, hzstore.ErrViewVersionNotFound):
		status, code, message = 404, "view_version_not_found", err.Error()
	case errors.Is(err, hzstore.ErrSourceNotFound):
		status, code, message = 404, "source_not_found", err.Error()
	case errors.Is(err, hzview.ErrViewUnbuilt):
		status, code, message = 409, "view_unbuilt", err.Error()
	case errors.Is(err, hzstore.ErrSourceConflict):
		status, code, message = 409, "view_conflict", err.Error()
	case errors.Is(err, hzview.ErrViewConflict):
		status, code, message = 409, "view_conflict", err.Error()
	case errors.Is(err, hzview.ErrViewStale):
		status, code, message = 409, "view_stale", err.Error()
	case errors.Is(err, hzllm.ErrBudgetCap):
		status, code, message = 429, "budget_exceeded", err.Error()
	case retryable(err), errors.Is(err, hzllm.ErrModelUnavailable):
		status, code, message = 503, "view_unavailable", "View request canceled or service unavailable"
	}
	writeJSON(w, status, map[string]string{"error": message, "code": code})
}

// withViews borrows the pooled tenant store and pooled ViewStore handle.
// Read/list/delete never create records.db, memory-views.db, or horizon.db on disk when absent.
func (s *Server) withViews(w http.ResponseWriter, r *http.Request, owner viewOwner, create, list bool,
	call func(context.Context, *hzview.ViewStore, *userEntry) (any, error)) {
	admin, _ := r.Context().Value(viewAdminKey{}).(bool)
	if owner.Key != "" && (!admin || !isUserKey(owner.Key) || owner.UserID != "") ||
		owner.Key == "" && (strings.TrimSpace(owner.UserID) == "" || len(owner.UserID) > 512) {
		viewError(w, hzview.ErrViewInvalid)
		return
	}
	timeout := 30 * time.Second
	if strings.HasSuffix(r.URL.Path, "/build") || strings.HasSuffix(r.URL.Path, "/register") || strings.HasSuffix(r.URL.Path, "/refresh") || strings.HasSuffix(r.URL.Path, "/stage") {
		timeout = max(timeout, s.searchTimeout)
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	var user *userEntry
	var err error
	if owner.Key != "" {
		user, err = s.users.acquireKey(ctx, owner.Key, false)
	} else {
		user, err = s.users.acquire(ctx, owner.UserID, create)
	}
	if err != nil {
		viewError(w, err)
		return
	}
	if user == nil {
		if list {
			writeJSON(w, 200, hzview.ViewList{Views: []hzview.RegisteredView{}})
		} else {
			viewError(w, hzview.ErrViewNotFound)
		}
		return
	}
	defer s.users.release(user)
	dir := s.users.dir(user.key)
	views, err := user.openViews(dir, create)
	if err != nil {
		viewError(w, err)
		return
	}
	if views == nil {
		if list {
			writeJSON(w, 200, hzview.ViewList{Views: []hzview.RegisteredView{}})
		} else {
			viewError(w, hzview.ErrViewNotFound)
		}
		return
	}
	result, err := call(ctx, views, user)
	if err != nil {
		viewError(w, err)
		return
	}
	if raw, ok := result.(json.RawMessage); ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	writeJSON(w, 200, result)
}

type buildViewWireRequest struct {
	viewOwner
	ID                string            `json:"id"`
	Name              string            `json:"name,omitempty"`
	Task              string            `json:"task,omitempty"`
	Source            string            `json:"source,omitempty"`
	Scope             hzstore.Scope     `json:"scope,omitempty"`
	TopK              int               `json:"topK,omitempty"`
	MaxCandidates     int               `json:"maxCandidates,omitempty"`
	MaxItems          int               `json:"maxItems,omitempty"`
	MaxCharacters     int               `json:"maxCharacters,omitempty"`
	Preset            string            `json:"preset,omitempty"`
	Build             *bool             `json:"build,omitempty"`
	ExpectedRevision  string            `json:"expectedRevision,omitempty"`
	Force             bool              `json:"force,omitempty"`
	OpID              string            `json:"opId,omitempty"`
	RequestDigest     string            `json:"requestDigest,omitempty"`
	SettledWatermarks map[string]string `json:"settledWatermarks,omitempty"`
}

func (s *Server) defaultViewSpecMaxCharacters(explicit int, preset string) int {
	if s.amlCompat || explicit != 0 || preset != "" {
		return explicit
	}
	if vc := s.config.MemoryConfig.View; vc != nil && vc.MaxCharacters >= 256 && vc.MaxCharacters <= 16000 && vc.MaxCharacters != 12000 {
		return vc.MaxCharacters
	}
	return 0
}

func (s *Server) buildOrRegisterView(isBuildRoute bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req buildViewWireRequest
		if !decodeViewRequest(w, r, &req) {
			return
		}
		if !s.resolveOwner(w, r, &req.viewOwner) {
			return
		}
		topK := req.TopK
		opID := strings.TrimSpace(req.OpID)
		clientDigest := strings.TrimSpace(req.RequestDigest)
		seedWM := req.SettledWatermarks

		regReq := hzview.RegisterViewRequest{
			ViewSpec: hzview.ViewSpec{
				ID:            req.ID,
				Task:          req.Task,
				Source:        req.Source,
				Scope:         req.Scope,
				TopK:          topK,
				MaxCandidates: req.MaxCandidates,
				MaxItems:      req.MaxItems,
				MaxCharacters: s.defaultViewSpecMaxCharacters(req.MaxCharacters, req.Preset),
				Preset:        req.Preset,
			},
			ExpectedRevision: req.ExpectedRevision,
		}

		// AML benchmark replay mode without explicit opId runs directly without extra ledger writes.
		if s.amlCompat && opID == "" {
			if err := s.acquireGateSlot(r.Context(), routeOther, s.searchGate); err != nil {
				viewError(w, err)
				return
			}
			defer s.releaseGateSlot(s.searchGate)
			s.withViews(w, r, req.viewOwner, true, false, func(ctx context.Context, v *hzview.ViewStore, user *userEntry) (any, error) {
				user.viewWrites.Lock()
				defer user.viewWrites.Unlock()
				return v.RegisterSearch(ctx, regReq, s.viewSearchBuilder(user))
			})
			return
		}

		if strings.TrimSpace(req.ID) == "" || len(req.ID) > 128 {
			viewError(w, hzview.ErrViewInvalid)
			return
		}
		if isBuildRoute && req.Build != nil && !*req.Build {
			viewError(w, hzview.ErrViewInvalid)
			return
		}
		if !isBuildRoute && req.Build != nil && !*req.Build {
			if len(opID) > 256 || len(clientDigest) > 512 {
				viewError(w, hzview.ErrViewInvalid)
				return
			}
			if opID != "" {
				defPayload := map[string]any{
					"route":            "register",
					"build":            false,
					"id":               req.ID,
					"task":             strings.TrimSpace(req.Task),
					"source":           req.Source,
					"scope":            hzstore.ScopeKey(req.Scope),
					"topK":             topK,
					"maxCandidates":    req.MaxCandidates,
					"maxItems":         req.MaxItems,
					"maxCharacters":    req.MaxCharacters,
					"preset":           req.Preset,
					"expectedRevision": req.ExpectedRevision,
				}
				regReq.Receipt = &hzstore.WriteReceiptSpec{
					OpID:          opID,
					Action:        hzstore.TargetViewRegister,
					SourceID:      req.ID,
					RequestDigest: hzstore.EncodeRequestDigest(clientDigest, canonicalRequestDigest(defPayload)),
				}
			}
			s.withViews(w, r, req.viewOwner, true, false, func(ctx context.Context, v *hzview.ViewStore, user *userEntry) (any, error) {
				user.LockWrites()
				defer user.UnlockWrites()
				user.viewWrites.Lock()
				defer user.viewWrites.Unlock()
				return v.RegisterDefinition(ctx, regReq)
			})
			return
		}
		if !s.HasModels() {
			viewError(w, hzretrieve.ErrNoModelConfigured)
			return
		}

		canonicalPayload := map[string]any{
			"route":            map[bool]string{true: "build", false: "register"}[isBuildRoute],
			"id":               req.ID,
			"task":             strings.TrimSpace(req.Task),
			"source":           req.Source,
			"scope":            hzstore.ScopeKey(req.Scope),
			"topK":             topK,
			"maxCandidates":    req.MaxCandidates,
			"maxItems":         req.MaxItems,
			"maxCharacters":    req.MaxCharacters,
			"preset":           req.Preset,
			"expectedRevision": req.ExpectedRevision,
		}

		s.withViews(w, r, req.viewOwner, true, false, func(ctx context.Context, v *hzview.ViewStore, user *userEntry) (any, error) {
			rawJSON, _, err := s.executeViewPublishOp(
				ctx,
				v,
				user,
				opID,
				clientDigest,
				canonicalPayload,
				req.ID,
				seedWM,
				opID != "" || isBuildRoute,
				req.ExpectedRevision,
				func(opCtx context.Context) (*hzview.StagedView, error) {
					if isBuildRoute && strings.TrimSpace(req.Task) == "" {
						// Refresh existing View via /v1/views/build without mutating saved ViewSpec!
						return v.StageRefreshSearch(opCtx, hzview.RefreshViewRequest{
							ID:               req.ID,
							Scope:            req.Scope,
							ExpectedRevision: req.ExpectedRevision,
						}, s.viewSearchBuilder(user))
					}
					if isBuildRoute {
						return v.StageBuildSearch(opCtx, regReq, true, s.viewSearchBuilder(user))
					}
					return v.StageRegisterSearch(opCtx, regReq, s.viewSearchBuilder(user))
				},
			)
			if err != nil {
				return nil, err
			}
			return json.RawMessage(rawJSON), nil
		})
	}
}

func (s *Server) verifyViewOperationDeliverable(ctx context.Context, user *userEntry, st hzstore.OperationStatus, rawJSON []byte) ([]byte, error) {
	if reason, redacted := redactReasonFromPayload(rawJSON); redacted {
		return nil, &opSecurityFenceError{
			OpID:          st.OpID,
			ResultVersion: st.ResultVersion,
			Reason:        reason,
			Message:       "Cached View result was redacted (" + reason + ")",
		}
	}
	var rv hzview.RegisteredView
	if err := json.Unmarshal(rawJSON, &rv); err != nil {
		return rawJSON, nil
	}
	dir := s.users.dir(user.key)
	mask := s.currentSafetyMask()

	// Verify against immutable published version record in view_versions, pinned by exact generation when available.
	if rv.ID != "" && rv.Generation > 0 {
		vv, vErr := user.store.GetViewVersionByGeneration(ctx, rv.ID, hzstore.ScopeKey(rv.Scope), rv.Generation)
		if errors.Is(vErr, hzstore.ErrViewVersionNotFound) || (vErr == nil && rv.Version != "" && vv.ResultVersion != rv.Version) {
			return nil, &opSecurityFenceError{
				OpID:          st.OpID,
				ResultVersion: st.ResultVersion,
				Reason:        "version_evicted",
				Message:       "Published View generation is no longer retained",
			}
		}
		if vErr != nil {
			return nil, vErr
		}
		var spec hzview.ViewSpec
		var snap hzview.ViewSearchSnapshot
		if json.Unmarshal([]byte(vv.SpecJSON), &spec) == nil && json.Unmarshal([]byte(vv.SnapshotJSON), &snap) == nil {
			if _, _, fErr := hzview.VerifySnapshotDeliverable(
				ctx, user.store, dir, spec, &snap,
				s.viewSearchPolicy(), hzview.CurrentDeliveryPolicyVersion, &mask, s.currentBuildSignature,
			); fErr != nil {
				return nil, opSecurityFenceFromErr(st.OpID, st.ResultVersion, fErr)
			}
			return rawJSON, nil
		}
	} else if rv.ID != "" && rv.Version != "" {
		if vv, vErr := user.store.GetViewVersion(ctx, rv.ID, hzstore.ScopeKey(rv.Scope), rv.Version); vErr == nil {
			var spec hzview.ViewSpec
			var snap hzview.ViewSearchSnapshot
			if json.Unmarshal([]byte(vv.SpecJSON), &spec) == nil && json.Unmarshal([]byte(vv.SnapshotJSON), &snap) == nil {
				if _, _, fErr := hzview.VerifySnapshotDeliverable(
					ctx, user.store, dir, spec, &snap,
					s.viewSearchPolicy(), hzview.CurrentDeliveryPolicyVersion, &mask, s.currentBuildSignature,
				); fErr != nil {
					return nil, opSecurityFenceFromErr(st.OpID, st.ResultVersion, fErr)
				}
				return rawJSON, nil
			}
		}
	}

	if len(rv.Scope.SourceIDs) > 0 {
		if err := user.agent.CheckSourcesExist(ctx, rv.Scope.SourceIDs); err != nil {
			if errors.Is(err, hzstore.ErrSourceNotFound) || errors.Is(err, hzstore.ErrSourceInvalid) {
				return nil, &opSecurityFenceError{
					OpID:          st.OpID,
					ResultVersion: st.ResultVersion,
					Reason:        "unauthorized",
					Message:       "Subscribed Source no longer exists or is unauthorized",
				}
			}
			return nil, err
		}
	}
	return rawJSON, nil
}

func (s *Server) executeViewPublishOp(
	ctx context.Context,
	v *hzview.ViewStore,
	user *userEntry,
	opID, clientDigest string,
	canonicalPayload any,
	viewID string,
	seedWM map[string]string,
	includeOpInResp bool,
	expectedRevision string,
	stageFn func(opCtx context.Context) (*hzview.StagedView, error),
) ([]byte, hzstore.OperationStatus, error) {
	return s.executeViewPublishOpWithTarget(
		ctx, v, user, hzstore.TargetViewBuild, s.searchGate,
		opID, clientDigest, canonicalPayload, viewID, seedWM,
		includeOpInResp, expectedRevision, stageFn,
	)
}

func (s *Server) executeViewPublishOpWithTarget(
	ctx context.Context,
	v *hzview.ViewStore,
	user *userEntry,
	targetKind string,
	g *gate,
	opID, clientDigest string,
	canonicalPayload any,
	viewID string,
	seedWM map[string]string,
	includeOpInResp bool,
	expectedRevision string,
	stageFn func(opCtx context.Context) (*hzview.StagedView, error),
) ([]byte, hzstore.OperationStatus, error) {
	var staged *hzview.StagedView
	var publishedRV hzview.RegisteredView
	var actualOpID string

	hooks := opHooks{
		VerifyDeliverable: func(vCtx context.Context, st hzstore.OperationStatus, rawJSON []byte) ([]byte, error) {
			return s.verifyViewOperationDeliverable(vCtx, user, st, rawJSON)
		},
		AroundComplete: func(commitFn func() error) error {
			user.LockWrites()
			defer user.UnlockWrites()
			user.viewWrites.Lock()
			defer user.viewWrites.Unlock()
			if staged != nil && !staged.AlreadyCommitted && !s.amlCompat {
				mask := s.currentSafetyMask()
				if err := staged.VerifyPublishPreconditions(ctx, s.viewSearchPolicy(), hzview.CurrentDeliveryPolicyVersion, &mask, s.currentBuildSignature); err != nil {
					return err
				}
			}
			return commitFn()
		},
		BeforeCommitTx: func(txCtx context.Context, tx *sql.Tx) error {
			if staged == nil {
				return nil
			}
			var err error
			publishedRV, err = staged.CommitPublishTx(txCtx, tx, actualOpID, 0)
			return err
		},
	}

	rawJSON, opSt, err := s.executeOperationWithHooks(
		ctx,
		user,
		opID,
		clientDigest,
		canonicalPayload,
		targetKind,
		viewID,
		true,
		routeOther,
		g,
		seedWM,
		hooks,
		func(opCtx context.Context, runner *opRunner) (any, string, error) {
			actualOpID = runner.opID
			st, sErr := stageFn(opCtx)
			if sErr != nil {
				return nil, "", sErr
			}
			if err := checkOpRunnerHealthy(runner); err != nil {
				return nil, "", err
			}
			staged = st
			publishedRV = st.View
			return func(st hzstore.OperationStatus) any {
				out := publishedRV
				if includeOpInResp {
					out.OpID = st.OpID
					opCopy := st
					out.Operation = &opCopy
				}
				return out
			}, publishedRV.Revision, nil
		},
	)
	if err == nil && publishedRV.ID != "" {
		s.emitViewPublished(ctx, user, publishedRV)
	}
	return rawJSON, opSt, err
}

func (s *Server) readViewWithMode(w http.ResponseWriter, r *http.Request, canonicalV1 bool) {
	var req struct {
		viewOwner
		ID           string        `json:"id"`
		Scope        hzstore.Scope `json:"scope,omitempty"`
		Node         string        `json:"node,omitempty"`
		Path         string        `json:"path,omitempty"`
		Version      string        `json:"version,omitempty"`
		Generation   int64         `json:"generation,omitempty"`
		Cursor       string        `json:"cursor,omitempty"`
		Offset       *int          `json:"offset,omitempty"`
		IfVersion    string        `json:"ifVersion,omitempty"`
		SourceDetail string        `json:"sourceDetail,omitempty"`
		ConsumerID   string        `json:"consumerId,omitempty"`
		WindowID     string        `json:"windowId,omitempty"`
	}
	if !decodeViewRequest(w, r, &req) {
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	if canonicalV1 && req.Offset != nil {
		viewError(w, hzview.ErrInvalidCursor)
		return
	}
	node := req.Node
	if node == "" && req.Path != "" {
		node = req.Path
	}
	readReq := hzview.ReadViewRequest{
		ID:                    req.ID,
		Scope:                 req.Scope,
		Node:                  node,
		Version:               req.Version,
		Generation:            req.Generation,
		Cursor:                req.Cursor,
		IfVersion:             req.IfVersion,
		SourceDetail:          req.SourceDetail,
		ConsumerID:            req.ConsumerID,
		WindowID:              req.WindowID,
		IncludeDeliveryDigest: !s.amlCompat && canonicalV1,
	}
	if canonicalV1 {
		readReq.UseByteCursor = true
		if readReq.SourceDetail == "" {
			readReq.SourceDetail = "summary"
		}
	} else if req.Offset != nil {
		readReq.Offset = *req.Offset
	}
	s.withViews(w, r, req.viewOwner, false, false, func(ctx context.Context, v *hzview.ViewStore, _ *userEntry) (any, error) {
		readReq.SearchPolicy = s.viewSearchPolicy()
		if !s.amlCompat {
			readReq.RequiredPolicyVersion = hzview.CurrentDeliveryPolicyVersion
			mask := s.currentSafetyMask()
			readReq.CurrentMask = &mask
			readReq.CurrentBuildSignature = s.currentBuildSignature
		}
		return v.Read(ctx, readReq)
	})
}

func (s *Server) listViewsWithMode(w http.ResponseWriter, r *http.Request, canonicalV1 bool) {
	var req struct {
		viewOwner
		hzview.ListViewsRequest
	}
	if !decodeViewRequest(w, r, &req) {
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	admin, _ := r.Context().Value(viewAdminKey{}).(bool)
	boundTok := boundTokenFromContext(r.Context()) != nil
	if req.AllScopes && !admin && !canonicalV1 && !boundTok {
		viewError(w, hzview.ErrViewInvalid)
		return
	}
	s.withViews(w, r, req.viewOwner, false, true, func(ctx context.Context, v *hzview.ViewStore, _ *userEntry) (any, error) {
		if !s.amlCompat && canonicalV1 {
			req.EnrichProductMetadata = true
			req.SearchPolicy = s.viewSearchPolicy()
			req.RequiredPolicyVersion = hzview.CurrentDeliveryPolicyVersion
			mask := s.currentSafetyMask()
			req.CurrentMask = &mask
			req.CurrentBuildSignature = s.currentBuildSignature
		}
		return v.List(ctx, req.ListViewsRequest)
	})
}

func (s *Server) listViewsGETWithMode(w http.ResponseWriter, r *http.Request, canonicalV1 bool) {
	q := r.URL.Query()
	owner := viewOwner{UserID: q.Get("userId"), Key: q.Get("key")}
	if !s.resolveOwner(w, r, &owner) {
		return
	}
	var listReq hzview.ListViewsRequest
	listReq.After = q.Get("after")
	if rawLimit := q.Get("limit"); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil {
			viewError(w, hzview.ErrViewInvalid)
			return
		}
		listReq.Limit = n
	}
	if rawAll := q.Get("allScopes"); rawAll != "" {
		b, err := strconv.ParseBool(rawAll)
		if err != nil {
			viewError(w, hzview.ErrViewInvalid)
			return
		}
		listReq.AllScopes = b
	}
	if srcIDs := q["sourceId"]; len(srcIDs) > 0 {
		listReq.Scope.SourceIDs = srcIDs
	} else if csv := q.Get("sourceIds"); csv != "" {
		listReq.Scope.SourceIDs = strings.Split(csv, ",")
	}
	admin, _ := r.Context().Value(viewAdminKey{}).(bool)
	boundTok := boundTokenFromContext(r.Context()) != nil
	if listReq.AllScopes && !admin && !canonicalV1 && !boundTok {
		viewError(w, hzview.ErrViewInvalid)
		return
	}
	s.withViews(w, r, owner, false, true, func(ctx context.Context, v *hzview.ViewStore, _ *userEntry) (any, error) {
		if !s.amlCompat && canonicalV1 {
			listReq.EnrichProductMetadata = true
			listReq.SearchPolicy = s.viewSearchPolicy()
			listReq.RequiredPolicyVersion = hzview.CurrentDeliveryPolicyVersion
			mask := s.currentSafetyMask()
			listReq.CurrentMask = &mask
			listReq.CurrentBuildSignature = s.currentBuildSignature
		}
		return v.List(ctx, listReq)
	})
}

func (s *Server) deleteView(w http.ResponseWriter, r *http.Request) {
	var req struct {
		viewOwner
		hzview.DeleteViewRequest
	}
	if !decodeViewRequest(w, r, &req) {
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	s.withViews(w, r, req.viewOwner, false, false, func(ctx context.Context, v *hzview.ViewStore, user *userEntry) (any, error) {
		user.viewWrites.Lock()
		defer user.viewWrites.Unlock()
		if err := v.Delete(ctx, req.DeleteViewRequest); err != nil {
			return nil, err
		}
		return map[string]bool{"deleted": true}, nil
	})
}

func (s *Server) deleteViewByID(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		viewOwner
		hzview.DeleteViewRequest
	}
	if r.Body != nil {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
		if err != nil {
			var large *http.MaxBytesError
			if errors.As(err, &large) {
				writeJSON(w, 413, map[string]string{"error": "View request exceeds 16 MiB", "code": "invalid_view"})
			} else {
				viewError(w, hzview.ErrViewInvalid)
			}
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			d := json.NewDecoder(strings.NewReader(string(raw)))
			d.DisallowUnknownFields()
			if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF {
				viewError(w, hzview.ErrViewInvalid)
				return
			}
		}
	}
	q := r.URL.Query()
	if req.UserID == "" {
		req.UserID = q.Get("userId")
	}
	if req.Key == "" {
		req.Key = q.Get("key")
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	if req.ExpectedRevision == "" {
		req.ExpectedRevision = q.Get("expectedRevision")
	}
	if len(req.Scope.SourceIDs) == 0 {
		if srcs := q["sourceId"]; len(srcs) > 0 {
			req.Scope = hzstore.Scope{SourceIDs: srcs}
		} else if csv := q.Get("sourceIds"); csv != "" {
			req.Scope = hzstore.Scope{SourceIDs: strings.Split(csv, ",")}
		}
	}
	if req.ID != "" && req.ID != id {
		viewError(w, hzview.ErrViewInvalid)
		return
	}
	req.ID = id
	s.withViews(w, r, req.viewOwner, false, false, func(ctx context.Context, v *hzview.ViewStore, user *userEntry) (any, error) {
		user.viewWrites.Lock()
		defer user.viewWrites.Unlock()
		if err := v.Delete(ctx, req.DeleteViewRequest); err != nil {
			return nil, err
		}
		return map[string]bool{"deleted": true}, nil
	})
}

func (s *Server) listViewVersions(w http.ResponseWriter, r *http.Request) {
	var req struct {
		viewOwner
		ID    string        `json:"id"`
		Scope hzstore.Scope `json:"scope,omitempty"`
	}
	if !decodeViewRequest(w, r, &req) {
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	s.withViews(w, r, req.viewOwner, false, false, func(ctx context.Context, v *hzview.ViewStore, _ *userEntry) (any, error) {
		return v.ListVersions(ctx, req.ID, req.Scope)
	})
}
