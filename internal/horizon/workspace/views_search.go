package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	hzconsolidate "github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	hzllm "github.com/mnemon-dev/mnemon/internal/horizon/llm"
	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzsafety "github.com/mnemon-dev/mnemon/internal/horizon/safety"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
	hzview "github.com/mnemon-dev/mnemon/internal/horizon/view"
)

func checkOpRunnerHealthy(runner *opRunner) error {
	if runner == nil {
		return nil
	}
	if runner.isAborted() {
		return hzllm.ErrStepAborted
	}
	if runner.isUnknown() {
		return hzstore.ErrOpUnknown
	}
	return nil
}

func (s *Server) viewSearchBuilder(user *userEntry) hzview.ViewSearchBuilder {
	return func(ctx context.Context, spec hzview.ViewSpec) (hzview.ViewSearchSnapshot, error) {
		return s.buildSearchSnapshot(ctx, user, spec, nil)
	}
}

func (s *Server) buildSearchSnapshot(ctx context.Context, user *userEntry, spec hzview.ViewSpec, recent []hzretrieve.Message) (hzview.ViewSearchSnapshot, error) {
	nameUser(ctx, user.key)
	runner := opRunnerFromContext(ctx)
	if len(spec.Scope.SourceIDs) > 0 {
		if !s.amlCompat {
			if err := s.prepareViewBuildSources(ctx, user, spec); err != nil {
				return hzview.ViewSearchSnapshot{}, err
			}
			if err := checkOpRunnerHealthy(runner); err != nil {
				return hzview.ViewSearchSnapshot{}, err
			}
		}
		var (
			items []SearchItem
			view  hzretrieve.View
			err   error
		)
		if !s.amlCompat {
			items, view, err = s.executeSourceSearchWithLimits(ctx, user, spec.Scope, spec.Task, recent, s.effectiveSpecTopK(spec), spec.MaxCharacters, spec.MaxCandidates)
		} else {
			items, view, err = s.executeSourceSearchWithLimits(ctx, user, spec.Scope, spec.Task, recent, spec.TopK, 0, 0)
		}
		if err != nil {
			return hzview.ViewSearchSnapshot{}, err
		}
		if err := checkOpRunnerHealthy(runner); err != nil {
			return hzview.ViewSearchSnapshot{}, err
		}
		return s.viewSearchSnapshotWithUser(ctx, user, spec, items, view), nil
	}
	var (
		items []SearchItem
		view  hzretrieve.View
		err   error
	)
	if !s.amlCompat {
		items, view, err = s.executeUnscopedSearchWithLimits(ctx, user, spec.Task, recent, s.effectiveSpecTopK(spec), spec.MaxCharacters, spec.MaxCandidates)
	} else {
		items, view, err = s.executeUnscopedSearchWithLimits(ctx, user, spec.Task, recent, spec.TopK, 0, 0)
	}
	if err != nil {
		return hzview.ViewSearchSnapshot{}, err
	}
	if err := checkOpRunnerHealthy(runner); err != nil {
		return hzview.ViewSearchSnapshot{}, err
	}
	return s.viewSearchSnapshotWithUser(ctx, user, spec, items, view), nil
}

// prepareViewBuildSources enforces the Stage 2.1 small-source fast path and
// per-Source consolidation checkpoint contract during views/build:
//  1. Check CanCompleteSmallSourceForView FIRST (0 model calls). If satisfied, skip E & Planner!
//  2. Otherwise strictly obey each Source's consolidation mode:
//     - "off"        -> 0 E steps (Ready == 0)
//     - "manual"     -> never fold past explicit ReadyThrough (Ready counts only <= ReadyThrough)
//     - "background" -> fold bounded batches one batch at a time (MaxBatches: 1), recording
//       each batch's ops_steps receipt and settledWatermarks[sourceId] immediately.
func (s *Server) prepareViewBuildSources(ctx context.Context, user *userEntry, spec hzview.ViewSpec) error {
	scope := spec.Scope
	small, err := user.agent.CanCompleteSmallSourceForView(ctx, scope, spec.MaxCharacters, spec.MaxCandidates)
	if err != nil {
		return err
	}
	if small || !s.timelines {
		return nil
	}

	prepSet := map[string]bool{}
	prepTargets := make([]string, 0, len(scope.SourceIDs))
	for _, sid := range scope.SourceIDs {
		if prepSet[sid] {
			continue
		}
		src, sErr := user.agent.GetSource(ctx, sid)
		if sErr != nil {
			return sErr
		}
		if src.Kind == "memory_model" || src.SyntheticOrigin != "" {
			continue
		}
		prepSet[sid] = true
		prepTargets = append(prepTargets, sid)
	}
	if len(prepTargets) == 0 {
		return nil
	}

	// Record any already-settled watermarks for subscribed sources before folding.
	if runner := opRunnerFromContext(ctx); runner != nil {
		initial := map[string]string{}
		for _, sid := range prepTargets {
			if wm, wmErr := user.agent.SourceSettledWatermark(ctx, sid); wmErr == nil && wm != "" {
				initial[sid] = wm
			}
		}
		_ = runner.recordSettledWatermarks(ctx, initial)
	}

	if s.sched != nil {
		releaseSched := s.sched.Hold(user.key)
		defer releaseSched()
	}

	tenantScope := hzstore.Scope{WorkspaceID: scope.WorkspaceID, SessionID: scope.SessionID}
	foldedTotal := 0
	for batch := 0; batch < maxConsolidateCalls; batch++ {
		anyReady := false
		for _, sid := range prepTargets {
			src, err := user.agent.GetSource(ctx, sid)
			if err != nil {
				return err
			}
			if src.Ready > 0 {
				anyReady = true
			}
		}
		if !anyReady {
			break
		}
		eCtx := withStepKindOverride(ctx, "consolidate")
		res, err := s.consolidateOnce(eCtx, user, hzconsolidate.ConsolidateRequest{
			Scope:           tenantScope,
			TargetSourceIDs: slices.Clone(prepTargets),
			MaxBatches:      1,
			DeferLinks:      s.mode == ConsolidationBackground,
		})
		s.metrics.consolidated(res)
		if err != nil {
			return err
		}
		foldedTotal += res.Folded
		if runner := opRunnerFromContext(ctx); runner != nil {
			updates := map[string]string{}
			for _, sid := range prepTargets {
				if wm, wmErr := user.agent.SourceSettledWatermark(ctx, sid); wmErr == nil && wm != "" {
					updates[sid] = wm
				}
			}
			_ = runner.recordSettledWatermarks(ctx, updates)
		}
		if res.Folded == 0 || res.Remaining == 0 {
			break
		}
	}
	if foldedTotal > 0 {
		_ = user.agent.WarmLayerForSources(ctx, tenantScope, prepTargets)
	}
	if s.mode == ConsolidationOff && s.HasModels() && user.store.CountPendingLinkBackfills(ctx, tenantScope) > 0 {
		_, _ = user.agent.BackfillDegradedLinks(ctx, tenantScope)
	}
	return nil
}

func (s *Server) viewSearchSnapshot(items []SearchItem, view hzretrieve.View) hzview.ViewSearchSnapshot {
	return s.viewSearchSnapshotWithUser(context.Background(), nil, hzview.ViewSpec{}, items, view)
}

func (s *Server) viewSearchSnapshotForSpec(spec hzview.ViewSpec, items []SearchItem, view hzretrieve.View) hzview.ViewSearchSnapshot {
	return s.viewSearchSnapshotWithUser(context.Background(), nil, spec, items, view)
}

func itemCoversMandatoryAttachment(att hzstore.SourceAttachment, items []SearchItem, sources map[string][]hzstore.Reference) bool {
	needle := strings.TrimSpace(att.Content)
	if needle == "" {
		return false
	}
	collapsedNeedle := hzsafety.CollapseSpace(needle)
	for _, item := range items {
		cited := false
		for _, ref := range sources[item.ID] {
			if ref.ID == att.RecordID && (att.RecordHash == "" || ref.Hash == "" || ref.Hash == att.RecordHash) {
				cited = true
				break
			}
		}
		if !cited {
			continue
		}
		if strings.Contains(item.Content, needle) || (collapsedNeedle != "" && strings.Contains(hzsafety.CollapseSpace(item.Content), collapsedNeedle)) {
			return true
		}
	}
	return false
}

func (s *Server) viewSearchSnapshotWithUser(ctx context.Context, user *userEntry, spec hzview.ViewSpec, items []SearchItem, view hzretrieve.View) hzview.ViewSearchSnapshot {
	sources := map[string][]hzstore.Reference{}
	for _, block := range view.Index {
		id := blockID(block)
		sources[id] = block.SourceRecords
		if sources[id] == nil {
			sources[id] = block.Records
		}
	}
	for _, record := range view.Records {
		sources[record.ID] = []hzstore.Reference{record.Reference}
	}

	if !s.amlCompat && user != nil && user.store != nil && user.store.HasAnyAttachments() && len(spec.Scope.SourceIDs) > 0 {
		targetSet := map[string]bool{}
		targets := make([]string, 0, len(spec.Scope.SourceIDs))
		addTarget := func(id string) {
			if id != "" && !targetSet[id] {
				targetSet[id] = true
				targets = append(targets, id)
			}
		}
		for _, sid := range spec.Scope.SourceIDs {
			addTarget(sid)
		}
		if atts, _, aErr := user.store.ListMandatoryAttachments(ctx, targets); aErr == nil && len(atts) > 0 {
			existingIDs := make(map[string]bool, len(items))
			for _, it := range items {
				existingIDs[it.ID] = true
			}
			var retainIDs []string
			seenRetain := map[string]bool{}
			for _, att := range atts {
				if att.IsRevocation || att.SupersedesID != "" || att.RecordID == "" {
					continue
				}
				if itemCoversMandatoryAttachment(att, items, sources) || existingIDs[att.RecordID] || seenRetain[att.RecordID] {
					continue
				}
				seenRetain[att.RecordID] = true
				retainIDs = append(retainIDs, att.RecordID)
			}
			var retained []SearchItem
			for start := 0; start < len(retainIDs); start += 200 {
				batch := retainIDs[start:min(start+200, len(retainIDs))]
				if evs, eErr := hzstore.LoadEvidence(ctx, user.store, view.Revision, spec.Scope, batch); eErr == nil {
					for _, ev := range evs {
						retained = append(retained, SearchItem{
							ID:        ev.ID,
							Content:   ev.Text,
							Score:     1,
							CreatedAt: ev.Date,
						})
						sources[ev.ID] = []hzstore.Reference{ev.Reference}
					}
				}
			}
			if len(retained) > 0 {
				items = append(retained, items...)
			}
		}
	}

	var wasCut bool
	items, wasCut = s.prepareSearchItemsForSpec(items, spec.MaxCharacters)
	selected := map[string]bool{}
	for _, item := range items {
		selected[item.ID] = true
	}
	keptSources := make(map[string][]hzstore.Reference, len(items))
	for _, item := range items {
		if refs, ok := sources[item.ID]; ok {
			keptSources[item.ID] = refs
		}
	}
	snap := hzview.ViewSearchSnapshot{
		RawOnly:       view.StopReason == "source-complete",
		Policy:        s.viewSearchPolicy(),
		Items:         items,
		Sources:       keptSources,
		RawRevision:   view.Revision,
		IndexRevision: view.IndexRevision,
		IndexStale:    view.IndexStale,
		NoEvidence:    view.NoEvidence && len(items) == 0,
		Truncated:     view.Truncated || wasCut,
		Stats:         view.Stats,
	}
	if !s.amlCompat {
		mask := s.currentSafetyMask()
		snap.DeliveryPolicyVersion = hzview.CurrentDeliveryPolicyVersion
		snap.BuiltMask = mask
		snap.BuildSignature = s.currentBuildSignature(spec)
	}
	return snap
}

func (s *Server) currentBuildSignature(spec hzview.ViewSpec) string {
	h := sha256.New()
	plannerStr := ""
	if p := s.config.MemoryConfig.Planner; p != nil {
		plannerStr = p.Candidate()
	}
	consolidatorStr := ""
	if c := s.config.MemoryConfig.Consolidator; c != nil {
		consolidatorStr = c.Candidate()
	}
	judgeStr := ""
	if j := s.config.MemoryConfig.Judge; j != nil {
		judgeStr = j.Kind + ":" + j.Model
	}
	promptHash := ""
	if s.promptSet != nil {
		promptHash = s.promptSet.Hash()
	}
	compact, charLimit, maxCand, srcCand, rbp, order, searchMode := false, 12000, 0, 0, false, "", ""
	if vc := s.config.MemoryConfig.View; vc != nil {
		compact = vc.Compact
		charLimit = vc.CharacterLimit()
		maxCand = vc.MaxCandidates
		srcCand = vc.SourceCandidates
		rbp = vc.RouteBeforePack
		order = vc.Order
		searchMode = vc.SearchMode
	}
	_, _ = fmt.Fprintf(
		h,
		"planner=%s|consolidator=%s|judge=%s|prompts=%s|compact=%t|maxItems=%d|charLimit=%d|maxCandidates=%d|sourceCandidates=%d|routeBeforePack=%t|order=%s|searchMode=%s|preset=%s|specMaxItems=%d|specMaxChars=%d|specMaxCand=%d",
		plannerStr, consolidatorStr, judgeStr, promptHash,
		compact, s.maxItems, charLimit, maxCand, srcCand, rbp, order, searchMode, spec.Preset,
		spec.MaxItems, spec.MaxCharacters, spec.MaxCandidates,
	)
	return "sig1:" + hex.EncodeToString(h.Sum(nil))
}

func (s *Server) refreshSearchPolicy() string {
	// Version 2 filters explicit sources before composing the derived layer.
	// A saved v1 snapshot must be refreshed; ordinary reads do not re-run that
	// projection and must not silently retain its old unproved claims.
	policy := "search-delivery/2:mask=" + strconv.FormatBool(s.currentSafetyMask())
	if view := s.config.MemoryConfig.View; view != nil && (view.Compact || view.MaxCandidates > 0) {
		policy += fmt.Sprintf(":compact=%t:records=%d:units=%d:candidates=%d", view.Compact, s.maxItems, view.CharacterLimit(), view.MaxCandidates)
		if view.SourceCandidates > 0 {
			policy += fmt.Sprintf(":sources=%d", view.SourceCandidates)
		}
		if view.RouteBeforePack {
			policy += ":route-before-pack=1"
		}
		if view.SearchMode != "" {
			policy += ":search-mode=" + view.SearchMode + "/1"
		}
	}
	s.searchPolicy.Store(&policy)
	return policy
}

func (s *Server) viewSearchPolicy() string {
	if cached := s.searchPolicy.Load(); cached != nil {
		return *cached
	}
	return s.refreshSearchPolicy()
}

func (s *Server) refreshView(w http.ResponseWriter, r *http.Request) {
	var req struct {
		viewOwner
		hzview.RefreshViewRequest
		OpID              string            `json:"opId,omitempty"`
		RequestDigest     string            `json:"requestDigest,omitempty"`
		SettledWatermarks map[string]string `json:"settledWatermarks,omitempty"`
	}
	if !decodeViewRequest(w, r, &req) {
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	opID := strings.TrimSpace(req.OpID)
	clientDigest := strings.TrimSpace(req.RequestDigest)
	seedWM := req.SettledWatermarks

	if s.amlCompat && opID == "" {
		if err := s.acquireGateSlot(r.Context(), routeOther, s.searchGate); err != nil {
			viewError(w, err)
			return
		}
		defer s.releaseGateSlot(s.searchGate)
		s.withViews(w, r, req.viewOwner, false, false, func(ctx context.Context, v *hzview.ViewStore, user *userEntry) (any, error) {
			user.viewWrites.Lock()
			defer user.viewWrites.Unlock()
			return v.RefreshSearch(ctx, req.RefreshViewRequest, s.viewSearchBuilder(user))
		})
		return
	}

	if strings.TrimSpace(req.ID) == "" || len(req.ID) > 128 {
		viewError(w, hzview.ErrViewInvalid)
		return
	}
	if !s.HasModels() {
		viewError(w, hzretrieve.ErrNoModelConfigured)
		return
	}

	canonicalPayload := map[string]any{
		"route":            "refresh",
		"id":               req.ID,
		"scope":            hzstore.ScopeKey(req.Scope),
		"expectedRevision": req.ExpectedRevision,
	}

	s.withViews(w, r, req.viewOwner, false, false, func(ctx context.Context, v *hzview.ViewStore, user *userEntry) (any, error) {
		rawJSON, _, err := s.executeViewPublishOp(
			ctx,
			v,
			user,
			opID,
			clientDigest,
			canonicalPayload,
			req.ID,
			seedWM,
			opID != "",
			req.ExpectedRevision,
			func(opCtx context.Context) (*hzview.StagedView, error) {
				return v.StageRefreshSearch(opCtx, req.RefreshViewRequest, s.viewSearchBuilder(user))
			},
		)
		if err != nil {
			return nil, err
		}
		return json.RawMessage(rawJSON), nil
	})
}
