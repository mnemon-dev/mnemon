package view

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

const maxSearchViewStateBytes = 32 << 20

type ViewSearchItem struct {
	ID        string  `json:"id"`
	Content   string  `json:"content"`
	Score     float64 `json:"score,omitempty"`
	CreatedAt string  `json:"createdAt,omitempty"`
}

type ViewSearchSnapshot struct {
	Witnesses             []Witness                    `json:"witnesses,omitempty"`
	RawOnly               bool                         `json:"rawOnly,omitempty"`
	Policy                string                       `json:"policy,omitempty"`
	DeliveryPolicyVersion string                       `json:"deliveryPolicyVersion,omitempty"`
	BuiltMask             bool                         `json:"builtMask,omitempty"`
	BuildSignature        string                       `json:"buildSignature,omitempty"`
	Items                 []ViewSearchItem             `json:"items"`
	Sources               map[string][]store.Reference `json:"sources,omitempty"`
	RawRevision           string                       `json:"rawRevision"`
	IndexRevision         string                       `json:"indexRevision"`
	IndexStale            bool                         `json:"indexStale,omitempty"`
	NoEvidence            bool                         `json:"noEvidence,omitempty"`
	Truncated             bool                         `json:"truncated,omitempty"`
	Stats                 ReadStats                    `json:"stats"`
}

type ViewSearchBuilder func(context.Context, ViewSpec) (ViewSearchSnapshot, error)

type RefreshViewRequest struct {
	ID               string      `json:"id"`
	Scope            store.Scope `json:"scope,omitempty"`
	ExpectedRevision string      `json:"expectedRevision"`
}

func viewStateLimit(s viewState) int {
	if s.Spec.Source == "search" {
		return maxSearchViewStateBytes
	}
	return 65536
}

func ViewHandle(kind string, value any) string {
	raw, _ := json.Marshal(value)
	return kind + ":" + store.MakeReference(kind, string(raw)).Hash[:24]
}

func SnapshotItemsVersion(items []ViewSearchItem) string {
	return ViewHandle("search", items)
}

func parsePolicyParts(policy string) (version string, mask bool, hasMask bool, tuning string) {
	if policy == "" {
		return "", false, false, ""
	}
	idx := strings.Index(policy, ":mask=")
	if idx < 0 {
		return policy, false, false, ""
	}
	version = policy[:idx]
	rest := policy[idx+len(":mask="):]
	switch {
	case strings.HasPrefix(rest, "true"):
		mask, hasMask = true, true
		tuning = strings.TrimPrefix(rest, "true")
	case strings.HasPrefix(rest, "false"):
		mask, hasMask = false, true
		tuning = strings.TrimPrefix(rest, "false")
	default:
		tuning = rest
	}
	return version, mask, hasMask, tuning
}

func snapshotFenceAttrs(snap *ViewSearchSnapshot) (policyVersion string, builtMask bool, hasMask bool, tuning string) {
	if snap == nil {
		return "", false, false, ""
	}
	pVer, pMask, pHasMask, pTuning := parsePolicyParts(snap.Policy)
	if snap.DeliveryPolicyVersion != "" {
		return snap.DeliveryPolicyVersion, snap.BuiltMask, true, pTuning
	}
	return pVer, pMask, pHasMask, pTuning
}

func parseByteCursor(cursor string) (int, error) {
	if !strings.HasPrefix(cursor, "b1:") {
		return 0, ErrInvalidCursor
	}
	raw := strings.TrimPrefix(cursor, "b1:")
	if raw == "" || len(raw) > 12 {
		return 0, ErrInvalidCursor
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, ErrInvalidCursor
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, ErrInvalidCursor
	}
	return n, nil
}

func sliceUTF8RuneBounded(content string, byteCursor int, maxRunes int) (text string, start, end int, truncated bool, err error) {
	if byteCursor < 0 || byteCursor > len(content) {
		return "", 0, 0, false, ErrInvalidCursor
	}
	if maxRunes < 1 {
		maxRunes = 1200
	}
	start = byteCursor
	if start < len(content) {
		for start > 0 && !utf8.RuneStart(content[start]) {
			start--
		}
	}
	pos := start
	runes := 0
	for pos < len(content) && runes < maxRunes {
		_, width := utf8.DecodeRuneInString(content[pos:])
		if width <= 0 {
			break
		}
		pos += width
		runes++
	}
	end = pos
	truncated = end < len(content)
	return content[start:end], start, end, truncated, nil
}

func (v *ViewStore) Read(ctx context.Context, req ReadViewRequest) (ViewPage, error) {
	if req.Cursor != "" {
		if _, err := parseByteCursor(req.Cursor); err != nil {
			return ViewPage{}, err
		}
	}
	if !safety.ViewString(req.ID, 128) || len(req.Node) > 256 || req.Offset < 0 ||
		len(req.ConsumerID) > 256 || len(req.WindowID) > 256 ||
		!validScopeFields(req.Scope) ||
		(!req.UseByteCursor && req.Cursor == "" && (req.Node != "" || req.Offset != 0) && req.Version == "") ||
		req.IfVersion != "" && (req.Node != "" || req.Offset != 0 || req.Cursor != "") ||
		(req.SourceDetail != "" && req.SourceDetail != "full" && req.SourceDetail != "summary") {
		return ViewPage{}, ErrViewInvalid
	}
	s, token, err := v.load(ctx, req.ID, req.Scope)
	if err != nil {
		return ViewPage{}, err
	}
	decodeVersionRecord := func(vv store.ViewVersionRecord) (viewState, error) {
		var histSpec ViewSpec
		if err := json.Unmarshal([]byte(vv.SpecJSON), &histSpec); err != nil {
			return viewState{}, err
		}
		var histSnap ViewSearchSnapshot
		if err := json.Unmarshal([]byte(vv.SnapshotJSON), &histSnap); err != nil {
			return viewState{}, err
		}
		return viewState{
			Spec:        histSpec,
			SpecVersion: vv.SpecVersion,
			Serial:      vv.Generation,
			Expanded:    []string{},
			Search:      &histSnap,
		}, nil
	}
	loadVersionState := func(ver string) (viewState, error) {
		if s.Search != nil && ViewHandle("search", s.Search.Items) == ver {
			return s, nil
		}
		vv, vErr := v.raw.GetViewVersion(ctx, req.ID, store.ScopeKey(s.Spec.Scope), ver)
		if vErr != nil {
			return viewState{}, vErr
		}
		return decodeVersionRecord(vv)
	}
	loadGenerationState := func(gen int64, expectVer string) (viewState, error) {
		if s.Serial == gen && s.Search != nil {
			if expectVer != "" && ViewHandle("search", s.Search.Items) != expectVer {
				return viewState{}, newViewStale("source_replaced", "Requested View snapshot version does not match generation")
			}
			return s, nil
		}
		vv, vErr := v.raw.GetViewVersionByGeneration(ctx, req.ID, store.ScopeKey(s.Spec.Scope), gen)
		if vErr != nil {
			return viewState{}, vErr
		}
		if expectVer != "" && vv.ResultVersion != expectVer {
			return viewState{}, newViewStale("source_replaced", "Requested View snapshot version does not match generation")
		}
		return decodeVersionRecord(vv)
	}

	consumerID := strings.TrimSpace(req.ConsumerID)
	if req.Generation > 0 {
		targetState, err := loadGenerationState(req.Generation, req.Version)
		if err != nil {
			return ViewPage{}, err
		}
		return v.readSearchWithMode(ctx, targetState, token, req, consumerID != "", false)
	}
	if req.Version != "" {
		targetState, err := loadVersionState(req.Version)
		if err != nil {
			return ViewPage{}, err
		}
		return v.readSearchWithMode(ctx, targetState, token, req, consumerID != "", false)
	}

	if s.Search == nil {
		return ViewPage{}, ErrViewUnbuilt
	}
	return v.readSearchWithMode(ctx, s, token, req, true, false)
}

type StagedView struct {
	View             RegisteredView
	AlreadyCommitted bool
	Token            string
	PrevToken        string
	StateJSON        string
	SpecJSON         string
	SnapshotJSON     string
	Manifest         store.DependencyManifest
	ManifestJSON     string
	ResultVersion    string
	Generation       int64
	SpecVersion      int64

	state     viewState
	raw       *store.Store
	directory string
}

func (sv *StagedView) VerifyPublishPreconditions(
	ctx context.Context,
	searchPolicy string,
	requiredPolicyVersion string,
	currentMask *bool,
	currentBuildSig func(ViewSpec) string,
) error {
	if sv == nil || sv.AlreadyCommitted {
		return nil
	}
	_, _, err := VerifySnapshotDeliverable(
		ctx,
		sv.raw,
		sv.directory,
		sv.state.Spec,
		sv.state.Search,
		searchPolicy,
		requiredPolicyVersion,
		currentMask,
		currentBuildSig,
	)
	return err
}

func (sv *StagedView) CommitPublishTx(ctx context.Context, tx *sql.Tx, publishedOpID string, keepVersions int) (RegisteredView, error) {
	if sv.AlreadyCommitted {
		return sv.View, nil
	}
	scopeKey := store.ScopeKey(sv.state.Spec.Scope)
	var result sql.Result
	var err error
	if sv.PrevToken == "" {
		result, err = tx.ExecContext(ctx,
			"INSERT OR IGNORE INTO views(id,scope,token,payload) VALUES(?,?,?,?)",
			sv.state.Spec.ID, scopeKey, sv.Token, sv.StateJSON,
		)
	} else {
		result, err = tx.ExecContext(ctx,
			"UPDATE views SET scope=?,token=?,payload=? WHERE id=? AND token=?",
			scopeKey, sv.Token, sv.StateJSON, sv.state.Spec.ID, sv.PrevToken,
		)
	}
	if err != nil {
		return RegisteredView{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return RegisteredView{}, err
	}
	if n != 1 {
		return RegisteredView{}, ErrViewConflict
	}
	rawRev := ""
	if sv.state.Search != nil {
		rawRev = sv.state.Search.RawRevision
	}
	if err := store.InsertViewVersionTx(ctx, tx, store.ViewVersionRecord{
		ViewID:             sv.state.Spec.ID,
		ScopeKey:           scopeKey,
		Generation:         sv.state.Serial,
		ResultVersion:      sv.ResultVersion,
		RawRevision:        rawRev,
		SpecVersion:        sv.SpecVersion,
		SpecJSON:           sv.SpecJSON,
		SnapshotJSON:       sv.SnapshotJSON,
		DependencyManifest: sv.ManifestJSON,
		PublishedOpID:      publishedOpID,
	}, keepVersions); err != nil {
		if errors.Is(err, store.ErrViewVersionConflict) {
			return RegisteredView{}, ErrViewConflict
		}
		return RegisteredView{}, err
	}
	return sv.View, nil
}

func BuildDependencyManifest(ctx context.Context, raw *store.Store, directory string, spec ViewSpec, snap *ViewSearchSnapshot) (store.DependencyManifest, error) {
	man := store.DependencyManifest{
		MaxItems:      spec.MaxItems,
		MaxCharacters: spec.MaxCharacters,
		MaxCandidates: spec.MaxCandidates,
		Preset:        spec.Preset,
		TaskDigest:    store.MakeReference("task", spec.Task).Hash[:24],
	}
	if snap != nil {
		man.RawRevision = snap.RawRevision
		man.IndexRevision = snap.IndexRevision
		man.BuildSignature = snap.BuildSignature
		man.DeliveryPolicyVersion = snap.DeliveryPolicyVersion
		man.BuiltMask = snap.BuiltMask
	}
	var overlay *store.Overlay
	if raw != nil && (raw.IsUnified() || (directory != "" && store.OverlayExists(directory))) {
		if ov, err := store.OpenOverlayForStore(raw, directory, true); err == nil {
			overlay = ov
			defer ov.Close()
		}
	}
	if raw != nil && len(spec.Scope.SourceIDs) > 0 {
		sids := slices.Clone(spec.Scope.SourceIDs)
		slices.Sort(sids)
		sids = slices.Compact(sids)
		man.Members = make([]store.DependencyMember, 0, len(sids))
		seen := map[string]bool{}
		for _, sid := range sids {
			mem := store.DependencyMember{SourceID: sid, Kind: "records", Mode: "follow"}
			if src, err := raw.GetSource(ctx, overlay, sid); err == nil {
				mem.SourceVersion = src.Version
				mem.ActiveRecords = src.Records
				if src.Kind != "" {
					mem.Kind = src.Kind
				}
			}
			if !seen[sid] {
				seen[sid] = true
				man.Members = append(man.Members, mem)
			}
		}
		if snap != nil {
			deltaSources := slices.Clone(sids)
			for _, m := range man.Members {
				if m.SourceID != "" {
					deltaSources = append(deltaSources, m.SourceID)
				}
			}
			if atts, maxAtt, aErr := raw.ListMandatoryAttachments(ctx, deltaSources); aErr == nil {
				man.AttachmentWatermark = maxAtt
				for _, att := range atts {
					if attachmentCoveredByItems(att, snap.Items, snap.Sources, snap.BuiltMask) {
						man.CoveredDeltaIDs = append(man.CoveredDeltaIDs, att.AttachmentID)
					}
				}
			}
		}
	}
	matPayload, _ := json.Marshal(struct {
		RawRev  string                   `json:"rawRev"`
		Members []store.DependencyMember `json:"members,omitempty"`
	}{RawRev: man.RawRevision, Members: man.Members})
	man.MaterialVersion = store.MakeReference("mat", string(matPayload)).Hash[:24]
	return man, nil
}

func VerifySnapshotDeliverable(
	ctx context.Context,
	raw *store.Store,
	directory string,
	spec ViewSpec,
	snap *ViewSearchSnapshot,
	searchPolicy string,
	requiredPolicyVersion string,
	currentMask *bool,
	currentBuildSig func(ViewSpec) string,
) (needsRefresh bool, configOutdated bool, err error) {
	if snap == nil {
		return false, false, newViewStale("view_unbuilt", "View has no built snapshot")
	}
	v := &ViewStore{raw: raw, directory: directory, readonly: true}
	s := viewState{Spec: spec, Search: snap}
	curRaw, index, err := v.searchSourceFence(ctx, spec.Scope)
	if err != nil {
		return false, false, err
	}
	configOutdated, err = v.evaluateSecurityAndBuildSignature(
		ctx, s, curRaw, searchPolicy, requiredPolicyVersion, currentMask, currentBuildSig,
	)
	if err != nil {
		return false, configOutdated, err
	}
	rawChanged := curRaw != snap.RawRevision
	if rawChanged && len(spec.Scope.SourceIDs) > 0 {
		if _, before, bErr := raw.Heads(ctx, snap.RawRevision, spec.Scope); bErr == nil {
			if _, after, aErr := raw.Heads(ctx, curRaw, spec.Scope); aErr == nil {
				rawChanged = !slices.Equal(before, after)
			}
		}
	}
	hasRevokedInSnap := false
	if raw != nil && raw.HasAnyAttachments() && len(spec.Scope.SourceIDs) > 0 {
		targets := v.targetSourcesForScope(ctx, curRaw, spec.Scope)
		if revokedMap, rErr := raw.RevokedAttachedRecordsByTarget(ctx, targets); rErr == nil && len(revokedMap) > 0 {
			for _, item := range snap.Items {
				if itemCitesAny(snap.Sources[item.ID], revokedMap) {
					hasRevokedInSnap = true
					break
				}
			}
		}
	}
	needsRefresh = rawChanged || (!snap.RawOnly && index != snap.IndexRevision) || hasRevokedInSnap
	return needsRefresh, configOutdated, nil
}

func (v *ViewStore) finalizeStagedView(ctx context.Context, s viewState, prevToken string) (*StagedView, error) {
	payload, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	if len(payload) > viewStateLimit(s) {
		return nil, ErrViewInvalid
	}
	token := store.MakeReference("view", string(payload)).Hash
	specJSON, _ := json.Marshal(s.Spec)
	snapJSON, _ := json.Marshal(s.Search)
	man, err := BuildDependencyManifest(ctx, v.raw, v.directory, s.Spec, s.Search)
	if err != nil {
		return nil, err
	}
	manJSON, _ := json.Marshal(man)
	resVer := ViewHandle("search", s.Search.Items)
	rv := s.registered(token)
	return &StagedView{
		View:          rv,
		Token:         token,
		PrevToken:     prevToken,
		StateJSON:     string(payload),
		SpecJSON:      string(specJSON),
		SnapshotJSON:  string(snapJSON),
		Manifest:      man,
		ManifestJSON:  string(manJSON),
		ResultVersion: resVer,
		Generation:    s.Serial,
		SpecVersion:   s.SpecVersion,
		state:         s,
		raw:           v.raw,
		directory:     v.directory,
	}, nil
}

func (v *ViewStore) stageSearch(ctx context.Context, req RegisterViewRequest, allowSpecUpdate bool, build ViewSearchBuilder) (*StagedView, error) {
	if v.readonly {
		return nil, errors.New("View store is read-only")
	}
	if err := normalizeView(&req.ViewSpec); err != nil {
		return nil, err
	}
	if build == nil {
		return nil, ErrViewInvalid
	}
	s, token, err := v.loadRaw(ctx, v.readDB(), req.ID)
	if errors.Is(err, ErrViewNotFound) {
		if req.ExpectedRevision != "" {
			return nil, ErrViewConflict
		}
		s = viewState{Spec: req.ViewSpec, SpecVersion: 1}
		err = nil
	}
	if err != nil {
		return nil, err
	}
	if req.ExpectedRevision != "" && req.ExpectedRevision != token {
		return nil, ErrViewConflict
	}
	specChanged := token != "" && !reflect.DeepEqual(s.Spec, req.ViewSpec)
	if token != "" && !allowSpecUpdate {
		if store.ScopeKey(s.Spec.Scope) != store.ScopeKey(req.Scope) {
			return nil, ErrViewNotFound
		}
		if !specChanged {
			if req.ExpectedRevision == "" && s.Search != nil {
				return &StagedView{
					View:             s.registered(token),
					AlreadyCommitted: true,
					PrevToken:        token,
					Token:            token,
					SpecVersion:      max(1, s.SpecVersion),
					Generation:       s.Serial,
					state:            s,
					raw:              v.raw,
					directory:        v.directory,
				}, nil
			}
		} else if req.ExpectedRevision == "" {
			return nil, ErrViewConflict
		}
	}
	built, err := v.buildSearch(ctx, req.ViewSpec, build)
	if err != nil {
		return nil, err
	}
	specVer := max(1, s.SpecVersion)
	if token == "" {
		specVer = 1
	} else if allowSpecUpdate && specChanged {
		specVer++
	}
	s.Spec = req.ViewSpec
	s.SpecVersion = specVer
	s.Seen = ""
	s.Resume = ViewPosition{}
	s.Expanded = []string{}
	s.Serial = v.nextGeneration(ctx, s.Spec.ID, s.Spec.Scope, s.Serial)
	s.Search = built
	return v.finalizeStagedView(ctx, s, token)
}

func (v *ViewStore) nextGeneration(ctx context.Context, viewID string, scope store.Scope, currentSerial int64) int64 {
	base := currentSerial
	if v != nil && v.raw != nil {
		if maxHist, err := v.raw.MaxViewGeneration(ctx, viewID, store.ScopeKey(scope)); err == nil && maxHist > base {
			base = maxHist
		}
	}
	return base + 1
}

func (v *ViewStore) StageRegisterSearch(ctx context.Context, req RegisterViewRequest, build ViewSearchBuilder) (*StagedView, error) {
	if req.Source == "" {
		req.Source = "search"
	}
	if req.Source != "search" || build == nil {
		return nil, ErrViewInvalid
	}
	return v.stageSearch(ctx, req, false, build)
}

func (v *ViewStore) StageBuildSearch(ctx context.Context, req RegisterViewRequest, allowSpecUpdate bool, build ViewSearchBuilder) (*StagedView, error) {
	if req.Source == "" {
		req.Source = "search"
	}
	if req.Source != "search" || build == nil {
		return nil, ErrViewInvalid
	}
	return v.stageSearch(ctx, req, allowSpecUpdate, build)
}

func (v *ViewStore) StageRefreshSearch(ctx context.Context, req RefreshViewRequest, build ViewSearchBuilder) (*StagedView, error) {
	if !safety.ViewString(req.ID, 128) || !validScopeFields(req.Scope) {
		return nil, ErrViewInvalid
	}
	s, token, err := v.load(ctx, req.ID, req.Scope)
	if err != nil {
		return nil, err
	}
	if req.ExpectedRevision != "" && token != req.ExpectedRevision {
		return nil, ErrViewConflict
	}
	return v.stageSearch(ctx, RegisterViewRequest{ViewSpec: s.Spec, ExpectedRevision: token}, false, build)
}

func (v *ViewStore) RegisterSearch(ctx context.Context, req RegisterViewRequest, build ViewSearchBuilder) (RegisteredView, error) {
	if req.Source == "" {
		req.Source = "search"
	}
	if req.Source != "search" || build == nil {
		return RegisteredView{}, ErrViewInvalid
	}
	return v.register(ctx, req, false, build)
}

func (v *ViewStore) BuildSearch(ctx context.Context, req RegisterViewRequest, allowSpecUpdate bool, build ViewSearchBuilder) (RegisteredView, error) {
	if req.Source == "" {
		req.Source = "search"
	}
	if req.Source != "search" || build == nil {
		return RegisteredView{}, ErrViewInvalid
	}
	return v.register(ctx, req, allowSpecUpdate, build)
}

func (v *ViewStore) RefreshSearch(ctx context.Context, req RefreshViewRequest, build ViewSearchBuilder) (RegisteredView, error) {
	if !safety.ViewString(req.ID, 128) || !validScopeFields(req.Scope) {
		return RegisteredView{}, ErrViewInvalid
	}
	s, token, err := v.load(ctx, req.ID, req.Scope)
	if err != nil {
		return RegisteredView{}, err
	}
	if req.ExpectedRevision != "" && token != req.ExpectedRevision {
		return RegisteredView{}, ErrViewConflict
	}
	return v.register(ctx, RegisterViewRequest{ViewSpec: s.Spec, ExpectedRevision: token}, false, build)
}

func (v *ViewStore) searchSourceFence(ctx context.Context, scope store.Scope) (string, string, error) {
	rawRev, err := v.raw.CurrentRevision(ctx)
	if err != nil {
		return "", "", err
	}
	var index string
	if (v.raw != nil && v.raw.IsUnified()) || store.OverlayExists(v.directory) {
		overlay, err := store.OpenOverlayForStore(v.raw, v.directory, true)
		if err != nil {
			return "", "", err
		}
		defer overlay.Close()
		index, err = overlay.LoadTimelineToken(ctx, scope)
		if err != nil {
			return "", "", err
		}
	}
	return rawRev, index, nil
}

func (v *ViewStore) buildSearch(ctx context.Context, spec ViewSpec, build ViewSearchBuilder) (*ViewSearchSnapshot, error) {
	raw, index, err := v.searchSourceFence(ctx, spec.Scope)
	if err != nil {
		return nil, err
	}
	snapshot, err := build(ctx, spec)
	if err != nil {
		return nil, err
	}
	if snapshot.IndexRevision == "" {
		snapshot.IndexRevision = index
	}
	if snapshot.RawRevision == "" {
		snapshot.RawRevision = raw
	}
	if snapshot.Items == nil {
		snapshot.Items = []ViewSearchItem{}
	}
	if snapshot.Sources == nil {
		snapshot.Sources = map[string][]store.Reference{}
	}
	seen := map[string]bool{}
	for _, item := range snapshot.Items {
		if !safety.ViewString(item.ID, 256) || !utf8.ValidString(item.Content) || seen[item.ID] {
			return nil, ErrViewInvalid
		}
		seen[item.ID] = true
		if len(snapshot.Sources[item.ID]) == 0 {
			snapshot.Sources[item.ID] = []store.Reference{{ID: item.ID}}
		}
	}
	if err := v.resolveSearchSources(ctx, spec.Scope, &snapshot); err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func (v *ViewStore) resolveSearchSources(ctx context.Context, scope store.Scope, snapshot *ViewSearchSnapshot) error {
	ids, seen, unversioned := []string{}, map[string]bool{}, map[string]bool{}
	for _, item := range snapshot.Items {
		for _, ref := range snapshot.Sources[item.ID] {
			if !seen[ref.ID] {
				seen[ref.ID] = true
				ids = append(ids, ref.ID)
			}
			if ref.Hash == "" {
				unversioned[ref.ID] = true
			}
		}
	}
	resolved := map[string]store.Reference{}
	for len(ids) > 0 {
		n := min(len(ids), 200)
		items, err := store.LoadEvidence(ctx, v.raw, snapshot.RawRevision, scope, ids[:n])
		if err != nil {
			return err
		}
		if len(items) != n {
			return newViewStale("source_replaced", "Cited source record is missing or replaced")
		}
		unknown := []string{}
		for _, item := range items {
			resolved[item.ID] = item.Reference
			if unversioned[item.ID] {
				unknown = append(unknown, item.ID)
			}
		}
		if len(unknown) > 0 {
			replaced, err := v.raw.ReplacedIDs(ctx, snapshot.RawRevision, unknown)
			if err != nil {
				return err
			}
			if len(replaced) > 0 {
				return newViewStale("source_replaced", "Cited source record was replaced")
			}
		}
		ids = ids[n:]
	}
	for _, item := range snapshot.Items {
		for i, ref := range snapshot.Sources[item.ID] {
			current := resolved[ref.ID]
			if ref.Hash != "" && ref.Hash != current.Hash {
				return newViewStale("source_replaced", "Cited source record version changed")
			}
			snapshot.Sources[item.ID][i] = current
		}
	}
	return nil
}

func mapViewStoreError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, store.ErrSourceConflict) {
		return newViewStale("source_replaced", err.Error())
	}
	if errors.Is(err, store.ErrSourceNotFound) || errors.Is(err, store.ErrSourceInvalid) {
		return newViewStale("unauthorized", err.Error())
	}
	return err
}

func (v *ViewStore) targetSourcesForScope(ctx context.Context, rawRev string, scope store.Scope) []string {
	if v == nil || v.raw == nil || len(scope.SourceIDs) == 0 {
		return nil
	}
	targetSet := map[string]bool{}
	var targets []string
	addTarget := func(id string) {
		if id != "" && !targetSet[id] {
			targetSet[id] = true
			targets = append(targets, id)
		}
	}
	for _, sid := range scope.SourceIDs {
		addTarget(sid)
	}
	return targets
}

func itemCitesAny(refs []store.Reference, m map[string]store.SourceAttachment) bool {
	for _, ref := range refs {
		if _, ok := m[ref.ID]; ok {
			return true
		}
	}
	return false
}

func attachmentCoveredByItems(att store.SourceAttachment, items []ViewSearchItem, sources map[string][]store.Reference, maskText bool) bool {
	if att.IsRevocation || att.SupersedesID != "" || att.RecordID == "" {
		return false
	}
	needle := strings.TrimSpace(att.Content)
	if maskText && needle != "" {
		needle, _ = safety.Mask(needle)
		needle = strings.TrimSpace(needle)
	}
	if needle == "" {
		return false
	}
	collapsedNeedle := safety.CollapseSpace(needle)
	for _, item := range items {
		citedMatch := false
		for _, ref := range sources[item.ID] {
			if ref.ID == att.RecordID && (att.RecordHash == "" || ref.Hash == "" || ref.Hash == att.RecordHash) {
				citedMatch = true
				break
			}
		}
		if !citedMatch {
			continue
		}
		hay := item.Content
		if maskText && hay != "" {
			hay, _ = safety.Mask(hay)
		}
		if strings.Contains(hay, needle) || (collapsedNeedle != "" && strings.Contains(safety.CollapseSpace(hay), collapsedNeedle)) {
			return true
		}
	}
	return false
}

func (v *ViewStore) checkSearchSources(ctx context.Context, s viewState, rawRevision string) error {
	if rawRevision == s.Search.RawRevision {
		return nil
	}
	refs := map[string]string{}
	unversioned := []string{}
	for _, item := range s.Search.Items {
		for _, ref := range s.Search.Sources[item.ID] {
			if _, ok := refs[ref.ID]; !ok && ref.Hash == "" {
				unversioned = append(unversioned, ref.ID)
			}
			refs[ref.ID] = ref.Hash
		}
	}
	ids := make([]string, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	var revokedMap map[string]store.SourceAttachment
	revokedLoaded := false
	loadRevoked := func() (map[string]store.SourceAttachment, error) {
		if revokedLoaded {
			return revokedMap, nil
		}
		revokedLoaded = true
		if v.raw == nil || !v.raw.HasAnyAttachments() || len(s.Spec.Scope.SourceIDs) == 0 {
			return nil, nil
		}
		m, rErr := v.raw.RevokedAttachedRecordsByTarget(ctx, v.targetSourcesForScope(ctx, rawRevision, s.Spec.Scope))
		if rErr != nil {
			return nil, rErr
		}
		revokedMap = m
		return revokedMap, nil
	}

	for len(ids) > 0 {
		n := min(len(ids), 200)
		items, err := store.LoadEvidence(ctx, v.raw, rawRevision, s.Spec.Scope, ids[:n])
		if err != nil {
			return mapViewStoreError(err)
		}
		if len(items) != n {
			rm, rErr := loadRevoked()
			if rErr != nil {
				return rErr
			}
			if len(rm) == 0 {
				return newViewStale("source_replaced", "Cited source record was replaced or deleted")
			}
			found := make(map[string]bool, len(items))
			for _, e := range items {
				found[e.ID] = true
			}
			for _, missingID := range ids[:n] {
				if found[missingID] {
					continue
				}
				att, wasRevoked := rm[missingID]
				if !wasRevoked {
					return newViewStale("source_replaced", "Cited source record was replaced or deleted")
				}
				origScope := store.Scope{WorkspaceID: s.Spec.Scope.WorkspaceID, SessionID: s.Spec.Scope.SessionID}
				if att.OriginSourceID != "" {
					if srcErr := v.raw.CheckSourcesExist(ctx, []string{att.OriginSourceID}); srcErr != nil {
						return newViewStale("source_replaced", "Cited revoked attachment origin source is missing or replaced")
					}
					origScope.SourceIDs = []string{att.OriginSourceID}
				}
				origItems, oErr := store.LoadEvidence(ctx, v.raw, rawRevision, origScope, []string{missingID})
				if oErr != nil || len(origItems) != 1 {
					return newViewStale("source_replaced", "Cited revoked attachment origin record was replaced or deleted")
				}
				if refs[missingID] != "" && refs[missingID] != origItems[0].Hash {
					return newViewStale("source_replaced", "Cited revoked attachment origin record content changed")
				}
				if refs[missingID] == "" {
					if rep, repErr := v.raw.ReplacedIDs(ctx, rawRevision, []string{missingID}); repErr != nil || len(rep) > 0 {
						return newViewStale("source_replaced", "Cited revoked attachment origin record was replaced")
					}
				}
			}
		}
		for _, e := range items {
			if refs[e.ID] != "" && refs[e.ID] != e.Hash {
				return newViewStale("source_replaced", "Cited source record content changed")
			}
		}
		ids = ids[n:]
	}
	for len(unversioned) > 0 {
		n := min(len(unversioned), 200)
		replaced, err := v.raw.ReplacedIDs(ctx, rawRevision, unversioned[:n])
		if err != nil {
			return err
		}
		if len(replaced) > 0 {
			return newViewStale("source_replaced", "Cited source record hits ReplacedIDs")
		}
		unversioned = unversioned[n:]
	}
	return nil
}

func (v *ViewStore) evaluateSecurityAndBuildSignature(
	ctx context.Context,
	s viewState,
	rawRevision string,
	searchPolicy string,
	requiredPolicyVersion string,
	currentMask *bool,
	currentBuildSig func(ViewSpec) string,
) (configOutdated bool, err error) {
	snapVer, snapMask, snapHasMask, snapTuning := snapshotFenceAttrs(s.Search)
	reqVer, reqMask, reqHasMask, reqTuning := parsePolicyParts(searchPolicy)

	expectedPolicyVer := requiredPolicyVersion
	if expectedPolicyVer == "" {
		if reqVer != "" {
			expectedPolicyVer = reqVer
		} else if snapVer != "" {
			expectedPolicyVer = CurrentDeliveryPolicyVersion
		}
	}
	if expectedPolicyVer != "" && snapVer != expectedPolicyVer {
		return false, newViewStale("policy_version", fmt.Sprintf("View delivery policy version %q != required %q", snapVer, expectedPolicyVer))
	}

	effectiveMask, checkMask := false, false
	if currentMask != nil {
		effectiveMask, checkMask = *currentMask, true
	} else if reqHasMask {
		effectiveMask, checkMask = reqMask, true
	}
	if checkMask && snapHasMask && effectiveMask && !snapMask {
		return false, newViewStale("mask_upgraded", "Safety.Mask was upgraded to true since View snapshot was built")
	}

	if len(s.Spec.Scope.SourceIDs) > 0 {
		if srcErr := v.raw.CheckSourcesExist(ctx, s.Spec.Scope.SourceIDs); srcErr != nil {
			if errors.Is(srcErr, store.ErrSourceNotFound) || errors.Is(srcErr, store.ErrSourceInvalid) {
				return false, newViewStale("unauthorized", "Subscribed Source no longer exists or is unauthorized")
			}
			return false, srcErr
		}
	}

	if err := v.checkSearchSources(ctx, s, rawRevision); err != nil {
		return false, err
	}

	if currentBuildSig != nil && s.Search.BuildSignature != "" {
		if s.Search.BuildSignature != currentBuildSig(s.Spec) {
			configOutdated = true
		}
	} else if searchPolicy != "" && s.Search.Policy != "" && snapTuning != reqTuning {
		configOutdated = true
	}
	return configOutdated, nil
}

func (v *ViewStore) inspectSnapshotStatus(
	ctx context.Context,
	s viewState,
	currentRawRev string,
	searchPolicy string,
	requiredPolicyVersion string,
	currentMask *bool,
	currentBuildSig func(ViewSpec) string,
) (fenceReason string, configOutdated bool, needsRefresh bool, err error) {
	raw := currentRawRev
	var index string
	if raw == "" {
		var fErr error
		raw, index, fErr = v.searchSourceFence(ctx, s.Spec.Scope)
		if fErr != nil {
			return "", false, false, fErr
		}
	} else if (v.raw != nil && v.raw.IsUnified()) || store.OverlayExists(v.directory) {
		if overlay, oErr := store.OpenOverlayForStore(v.raw, v.directory, true); oErr == nil {
			index, _ = overlay.LoadTimelineToken(ctx, s.Spec.Scope)
			_ = overlay.Close()
		}
	}
	configOutdated, fenceErr := v.evaluateSecurityAndBuildSignature(ctx, s, raw, searchPolicy, requiredPolicyVersion, currentMask, currentBuildSig)
	if fenceErr != nil {
		var se *ViewStaleError
		if errors.As(fenceErr, &se) {
			fenceReason = se.Reason
		} else if errors.Is(fenceErr, ErrViewStale) {
			fenceReason = "source_replaced"
		} else {
			return "", false, false, fenceErr
		}
	}
	rawChanged := raw != s.Search.RawRevision
	if rawChanged && len(s.Spec.Scope.SourceIDs) > 0 && fenceReason == "" {
		if _, before, bErr := v.raw.Heads(ctx, s.Search.RawRevision, s.Spec.Scope); bErr == nil {
			if _, after, aErr := v.raw.Heads(ctx, raw, s.Spec.Scope); aErr == nil {
				rawChanged = !slices.Equal(before, after)
			}
		}
	}
	hasRevokedInSnap := false
	if v.raw != nil && v.raw.HasAnyAttachments() && len(s.Spec.Scope.SourceIDs) > 0 {
		targets := v.targetSourcesForScope(ctx, raw, s.Spec.Scope)
		if revokedMap, rErr := v.raw.RevokedAttachedRecordsByTarget(ctx, targets); rErr == nil && len(revokedMap) > 0 {
			for _, item := range s.Search.Items {
				if itemCitesAny(s.Search.Sources[item.ID], revokedMap) {
					hasRevokedInSnap = true
					break
				}
			}
		}
	}
	needsRefresh = rawChanged || (!s.Search.RawOnly && index != s.Search.IndexRevision) || hasRevokedInSnap
	return fenceReason, configOutdated, needsRefresh, nil
}

func (v *ViewStore) citationSummaries(ctx context.Context, s viewState) (map[string][]CitationSummary, error) {
	return BuildCitationSummaries(ctx, v.raw, s.Search.RawRevision, s.Search.Items, s.Search.Sources)
}

func BuildCitationSummaries(ctx context.Context, raw *store.Store, rawRevision string, items []ViewSearchItem, sources map[string][]store.Reference) (map[string][]CitationSummary, error) {
	out := make(map[string][]CitationSummary, len(items))
	ids := make([]string, 0, len(items))
	for _, item := range items {
		for _, ref := range sources[item.ID] {
			ids = append(ids, ref.ID)
		}
	}
	origins, err := store.LoadCitationOrigins(ctx, raw, rawRevision, ids)
	if err != nil {
		return nil, err
	}
	type dedupKey struct {
		ID             string
		OriginRecordID string
		SourceID       string
		RecordID       string
		Locator        string
		Start          int
		End            int
	}
	for _, item := range items {
		refs := sources[item.ID]
		list := make([]CitationSummary, 0, len(refs))
		seen := make(map[dedupKey]bool, len(refs))
		appendUnique := func(cs CitationSummary) {
			k := dedupKey{
				ID:             cs.ID,
				OriginRecordID: cs.OriginRecordID,
				SourceID:       cs.SourceID,
				RecordID:       cs.RecordID,
				Locator:        cs.Locator,
				Start:          cs.Start,
				End:            cs.End,
			}
			if !seen[k] {
				seen[k] = true
				list = append(list, cs)
			}
		}
		for _, ref := range refs {
			metaList := origins[ref.ID]
			if len(metaList) == 0 {
				appendUnique(CitationSummary{ID: ref.ID, Hash: ref.Hash})
				continue
			}
			for _, m := range metaList {
				hash := ref.Hash
				if hash == "" {
					hash = m.Hash
				}
				appendUnique(CitationSummary{
					ID:             ref.ID,
					Hash:           hash,
					OriginRecordID: m.OriginRecordID,
					SourceID:       m.SourceID,
					RecordID:       m.DocumentID,
					Role:           m.Role,
					Heading:        m.Heading,
					Anchor:         m.Anchor,
					Title:          m.Title,
					Locator:        m.Locator,
					Start:          m.Start,
					End:            m.End,
				})
			}
		}
		out[item.ID] = list
	}
	return out, nil
}

func (v *ViewStore) readSearch(ctx context.Context, s viewState, token string, req ReadViewRequest) (ViewPage, error) {
	return v.readSearchWithMode(ctx, s, token, req, true, false)
}

func (v *ViewStore) mandatoryDeltasContext(ctx context.Context, rawRev string, s viewState, req ReadViewRequest) (atts []MandatoryDelta, rawAtts []store.SourceAttachment, acked map[string]bool) {
	if v.raw == nil || !v.raw.HasAnyAttachments() || len(s.Spec.Scope.SourceIDs) == 0 {
		return nil, nil, nil
	}
	targets := v.targetSourcesForScope(ctx, rawRev, s.Spec.Scope)
	rawAtts, _, err := v.raw.ListMandatoryAttachments(ctx, targets)
	if err != nil || len(rawAtts) == 0 {
		return nil, nil, nil
	}
	maskText := req.CurrentMask != nil && *req.CurrentMask
	atts = make([]MandatoryDelta, len(rawAtts))
	for i, att := range rawAtts {
		content := att.Content
		if maskText && content != "" {
			content, _ = safety.Mask(content)
		}
		atts[i] = MandatoryDelta{
			DeltaID:        att.AttachmentID,
			RecordID:       att.RecordID,
			OriginSourceID: att.OriginSourceID,
			SupersedesID:   att.SupersedesID,
			IsRevocation:   att.IsRevocation,
			Title:          att.Title,
			Content:        content,
		}
	}
	return atts, rawAtts, acked
}

func sliceSearchItemsWindow(items []ViewSearchItem, byteCursor int, maxRunes int) (
	sliced []ViewSearchItem, text string, startByte, endByte, nextCursorByte int, more bool, err error,
) {
	if len(items) == 0 {
		if byteCursor != 0 {
			return nil, "", 0, 0, 0, false, ErrInvalidCursor
		}
		return []ViewSearchItem{}, "", 0, 0, 0, false, nil
	}
	type span struct {
		start int
		end   int
	}
	spans := make([]span, len(items))
	var b strings.Builder
	for i, item := range items {
		if i > 0 {
			b.WriteString("\n\n")
		}
		s := b.Len()
		b.WriteString(item.Content)
		spans[i] = span{start: s, end: b.Len()}
	}
	full := b.String()
	if byteCursor < 0 || byteCursor > len(full) {
		return nil, "", 0, 0, 0, false, ErrInvalidCursor
	}
	startByte = byteCursor
	if startByte < len(full) {
		for startByte > 0 && !utf8.RuneStart(full[startByte]) {
			startByte--
		}
		for i := 0; i+1 < len(spans); i++ {
			if startByte >= spans[i].end && startByte < spans[i+1].start {
				startByte = spans[i+1].start
				break
			}
		}
	}
	if maxRunes <= 0 || startByte >= len(full) {
		return []ViewSearchItem{}, "", startByte, startByte, startByte, startByte < len(full), nil
	}
	pos := startByte
	runes := 0
	for pos < len(full) && runes < maxRunes {
		_, w := utf8.DecodeRuneInString(full[pos:])
		if w <= 0 {
			break
		}
		pos += w
		runes++
	}
	endByte = pos
	nextCursorByte = endByte
	more = endByte < len(full)
	for i := 0; i+1 < len(spans); i++ {
		if endByte >= spans[i].end && endByte <= spans[i+1].start {
			endByte = spans[i].end
			nextCursorByte = spans[i+1].start
			more = true
			break
		}
	}
	sliced = make([]ViewSearchItem, 0, len(items))
	for i, item := range items {
		ovStart := max(startByte, spans[i].start)
		ovEnd := min(endByte, spans[i].end)
		if ovStart < ovEnd {
			cp := item
			cp.Content = full[ovStart:ovEnd]
			sliced = append(sliced, cp)
		}
	}
	return sliced, full[startByte:endByte], startByte, endByte, nextCursorByte, more, nil
}

func (v *ViewStore) readSearchWithMode(ctx context.Context, s viewState, token string, req ReadViewRequest, applyDeltas, versionGap bool) (ViewPage, error) {
	raw, index, err := v.searchSourceFence(ctx, s.Spec.Scope)
	if err != nil {
		return ViewPage{}, err
	}
	configOutdated, err := v.evaluateSecurityAndBuildSignature(
		ctx, s, raw,
		req.SearchPolicy, req.RequiredPolicyVersion, req.CurrentMask, req.CurrentBuildSignature,
	)
	if err != nil {
		return ViewPage{}, err
	}
	version := ViewHandle("search", s.Search.Items)
	if req.Version != "" && req.Version != version {
		return ViewPage{}, newViewStale("source_replaced", "Requested View snapshot version is no longer current")
	}
	rawChanged := raw != s.Search.RawRevision
	if rawChanged && len(s.Spec.Scope.SourceIDs) > 0 {
		_, before, err := v.raw.Heads(ctx, s.Search.RawRevision, s.Spec.Scope)
		if err != nil {
			return ViewPage{}, mapViewStoreError(err)
		}
		_, after, err := v.raw.Heads(ctx, raw, s.Spec.Scope)
		if err != nil {
			return ViewPage{}, mapViewStoreError(err)
		}
		rawChanged = !slices.Equal(before, after)
	}
	specVer := s.SpecVersion
	if specVer < 1 {
		specVer = 1
	}
	page := ViewPage{
		Spec: s.Spec, ID: s.Spec.ID, Version: version, Revision: token,
		RawRevision: s.Search.RawRevision, IndexRevision: s.Search.IndexRevision,
		IndexStale: s.Search.IndexStale, NoEvidence: s.Search.NoEvidence,
		ConfigOutdated: configOutdated, Generation: s.Serial, SpecVersion: specVer,
		NeedsRefresh: rawChanged || !s.Search.RawOnly && index != s.Search.IndexRevision,
		VersionGap:   versionGap,
		Items:        []ViewEntry{}, Expanded: []string{}, Invalidated: []string{}, SearchStats: &s.Search.Stats,
	}
	if v.raw != nil {
		page.LatestOperation, _ = v.raw.LatestTargetOperation(ctx, store.TargetViewBuild, s.Spec.ID)
	}

	activeItems := s.Search.Items
	invalidatedSet := map[string]bool{}
	if applyDeltas && v.raw != nil && v.raw.HasAnyAttachments() && len(s.Spec.Scope.SourceIDs) > 0 {
		targets := v.targetSourcesForScope(ctx, raw, s.Spec.Scope)
		if revokedMap, rErr := v.raw.RevokedAttachedRecordsByTarget(ctx, targets); rErr == nil && len(revokedMap) > 0 {
			filtered := make([]ViewSearchItem, 0, len(activeItems))
			for _, item := range activeItems {
				if itemCitesAny(s.Search.Sources[item.ID], revokedMap) {
					page.Invalidated = append(page.Invalidated, item.ID)
					invalidatedSet[item.ID] = true
					continue
				}
				filtered = append(filtered, item)
			}
			activeItems = filtered
			if len(page.Invalidated) > 0 {
				page.NeedsRefresh = true
			}
		}
	}

	var (
		allDeltas []MandatoryDelta
		rawAtts   []store.SourceAttachment
		acked     map[string]bool
	)
	if applyDeltas {
		allDeltas, rawAtts, acked = v.mandatoryDeltasContext(ctx, raw, s, req)
	}

	byteStart := 0
	if req.Cursor != "" {
		var cErr error
		byteStart, cErr = parseByteCursor(req.Cursor)
		if cErr != nil {
			return ViewPage{}, cErr
		}
	}
	maskText := req.CurrentMask != nil && *req.CurrentMask
	budget := s.Spec.MaxCharacters
	if budget < 1 {
		budget = 1200
	}

	if req.Node != "" {
		return searchItemPage(s, req, page, version, applyDeltas, maskText, budget, invalidatedSet, allDeltas, rawAtts, acked)
	}

	enforceRootCapacity := req.UseByteCursor || s.Search.DeliveryPolicyVersion != "" || req.Cursor != "" || len(rawAtts) > 0

	coveredSet := map[string]bool{}
	if applyDeltas && byteStart == 0 && len(rawAtts) > 0 {
		for _, att := range rawAtts {
			if attachmentCoveredByItems(att, activeItems, s.Search.Sources, maskText) {
				coveredSet[att.AttachmentID] = true
			}
		}
	}

	var (
		queuedDeltas    []MandatoryDelta
		deliveredDeltas []MandatoryDelta
		undeliveredIDs  []string
		slicedItems     []ViewSearchItem
		slicedText      string
		startB, endB    int
		nextB           int
		moreBytes       bool
	)
	if enforceRootCapacity {
		for iter := 0; iter <= len(rawAtts); iter++ {
			queuedDeltas = nil
			for i, att := range rawAtts {
				if coveredSet[att.AttachmentID] || acked[att.AttachmentID] {
					continue
				}
				queuedDeltas = append(queuedDeltas, allDeltas[i])
			}
			deliveredDeltas = nil
			undeliveredIDs = nil
			usedDelta := 0
			for i, d := range queuedDeltas {
				need := utf8.RuneCountInString(d.Content)
				if usedDelta+need > budget {
					for _, rem := range queuedDeltas[i:] {
						undeliveredIDs = append(undeliveredIDs, rem.DeltaID)
					}
					break
				}
				usedDelta += need
				deliveredDeltas = append(deliveredDeltas, d)
			}
			remBudget := max(0, budget-usedDelta)
			slicedItems, slicedText, startB, endB, nextB, moreBytes, err = sliceSearchItemsWindow(activeItems, byteStart, remBudget)
			if err != nil {
				return ViewPage{}, err
			}
			demoted := false
			for _, att := range rawAtts {
				if coveredSet[att.AttachmentID] && !attachmentCoveredByItems(att, slicedItems, s.Search.Sources, maskText) {
					delete(coveredSet, att.AttachmentID)
					demoted = true
				}
			}
			if !demoted {
				break
			}
		}
	} else {
		for i, att := range rawAtts {
			if !coveredSet[att.AttachmentID] && !acked[att.AttachmentID] {
				queuedDeltas = append(queuedDeltas, allDeltas[i])
			}
		}
	}

	if len(queuedDeltas) > 0 {
		page.NeedsRefresh = true
	}
	for _, att := range rawAtts {
		if coveredSet[att.AttachmentID] {
			page.CoveredDeltaIDs = append(page.CoveredDeltaIDs, att.AttachmentID)
		}
	}

	if req.IfVersion == version && len(queuedDeltas) == 0 && len(page.Invalidated) == 0 {
		page.NotModified = true
		return page, nil
	}
	if req.Offset != 0 {
		return ViewPage{}, ErrViewInvalid
	}
	targetSummaryItems := activeItems
	if enforceRootCapacity {
		targetSummaryItems = slicedItems
	}
	summaries, err := BuildCitationSummaries(ctx, v.raw, s.Search.RawRevision, targetSummaryItems, s.Search.Sources)
	if err != nil {
		return ViewPage{}, err
	}
	detail := req.SourceDetail
	if detail == "" {
		detail = "full"
	}
	page.Total = len(activeItems)
	if enforceRootCapacity {
		page.SearchItems = slicedItems
		page.CitationSummaries = summaries
		if detail == "full" {
			filteredSources := make(map[string][]store.Reference, len(slicedItems))
			for _, item := range slicedItems {
				if sr, ok := s.Search.Sources[item.ID]; ok {
					filteredSources[item.ID] = sr
				}
			}
			page.Sources = filteredSources
		}
		page.MandatoryDeltas = deliveredDeltas
		page.UndeliveredDeltaIDs = undeliveredIDs
		page.Text = slicedText
		page.Truncated = moreBytes || len(undeliveredIDs) > 0 || (req.Cursor == "" && s.Search.Truncated)
		if moreBytes {
			page.NextCursor = fmt.Sprintf("b1:%d", nextB)
		}
		if req.Cursor != "" {
			fullTexts := make([]string, 0, len(activeItems))
			for _, it := range activeItems {
				fullTexts = append(fullTexts, it.Content)
			}
			joinedFull := strings.Join(fullTexts, "\n\n")
			handle := s.Spec.ID
			if len(activeItems) == 1 {
				handle = activeItems[0].ID
			}
			page.Evidence = []ViewEvidence{{
				Handle: handle,
				Evidence: store.Evidence{
					Reference: store.MakeReference(handle, joinedFull),
					Text:      slicedText,
					Start:     startB,
					End:       endB,
					Truncated: page.Truncated,
				},
			}}
		}
	} else {
		page.SearchItems, page.CitationSummaries = activeItems, summaries
		if detail == "full" {
			page.Sources = s.Search.Sources
		}
		texts := make([]string, 0, len(activeItems))
		for _, item := range activeItems {
			texts = append(texts, item.Content)
		}
		page.Text = strings.Join(texts, "\n\n")
	}
	if req.IncludeDeliveryDigest || strings.TrimSpace(req.ConsumerID) != "" || strings.TrimSpace(req.WindowID) != "" ||
		len(page.MandatoryDeltas) > 0 || len(page.CoveredDeltaIDs) > 0 || len(page.UndeliveredDeltaIDs) > 0 {
		digestInput, _ := json.Marshal(struct {
			Ver    string           `json:"v"`
			Text   string           `json:"t"`
			Deltas []MandatoryDelta `json:"d,omitempty"`
		}{Ver: version, Text: page.Text, Deltas: page.MandatoryDeltas})
		page.PayloadDigest = store.MakeReference("delivery", string(digestInput)).Hash[:24]
		page.DeliveryID = "dlv_" + page.PayloadDigest[:16]
	}
	return page, nil
}

func packMandatoryDeltasForBudget(queued []MandatoryDelta, budget int) (delivered []MandatoryDelta, undeliveredIDs []string, used int) {
	for i, d := range queued {
		need := utf8.RuneCountInString(d.Content)
		if used+need > budget {
			for _, rem := range queued[i:] {
				undeliveredIDs = append(undeliveredIDs, rem.DeltaID)
			}
			break
		}
		used += need
		delivered = append(delivered, d)
	}
	return delivered, undeliveredIDs, used
}

func searchItemPage(
	s viewState,
	req ReadViewRequest,
	page ViewPage,
	version string,
	applyDeltas bool,
	maskText bool,
	budget int,
	invalidatedSet map[string]bool,
	allDeltas []MandatoryDelta,
	rawAtts []store.SourceAttachment,
	acked map[string]bool,
) (ViewPage, error) {
	for _, item := range s.Search.Items {
		if item.ID != req.Node {
			continue
		}
		useByteCursor := req.UseByteCursor || req.Cursor != ""
		byteOffset := 0
		if useByteCursor {
			if req.Cursor != "" {
				var err error
				byteOffset, err = parseByteCursor(req.Cursor)
				if err != nil {
					return ViewPage{}, err
				}
			}
			if byteOffset < 0 || byteOffset > len(item.Content) {
				return ViewPage{}, ErrInvalidCursor
			}
		}
		itemRunes := []rune(item.Content)
		if !useByteCursor && req.Offset > len(itemRunes) {
			return ViewPage{}, ErrViewInvalid
		}

		slicePlain := func(limit int) (sliced string, byteStart, byteEnd int, truncated bool, nextOffset *int, err error) {
			if useByteCursor {
				sliced, byteStart, byteEnd, truncated, err = sliceUTF8RuneBounded(item.Content, byteOffset, limit)
				return sliced, byteStart, byteEnd, truncated, nil, err
			}
			end := min(len(itemRunes), req.Offset+limit)
			sliced = string(itemRunes[req.Offset:end])
			truncated = end < len(itemRunes)
			if truncated {
				nextVal := end
				nextOffset = &nextVal
			}
			byteStart = len(string(itemRunes[:req.Offset]))
			byteEnd = byteStart + len(sliced)
			return sliced, byteStart, byteEnd, truncated, nextOffset, nil
		}

		if !applyDeltas {
			sliced, byteStart, byteEnd, truncated, nextOffset, err := slicePlain(s.Spec.MaxCharacters)
			if err != nil {
				return ViewPage{}, err
			}
			page.Text = sliced
			page.Total = len(itemRunes)
			page.Truncated = truncated
			page.Next = nextOffset
			if useByteCursor && truncated {
				page.NextCursor = fmt.Sprintf("b1:%d", byteEnd)
			}
			page.Evidence = []ViewEvidence{{
				Handle: item.ID,
				Evidence: store.Evidence{
					Reference: store.MakeReference(item.ID, item.Content),
					Text:      page.Text,
					Date:      item.CreatedAt,
					Score:     item.Score,
					Start:     byteStart,
					End:       byteEnd,
					Truncated: page.Truncated,
				},
			}}
			return page, nil
		}

		if invalidatedSet[item.ID] {
			var queuedDeltas []MandatoryDelta
			for i, att := range rawAtts {
				if !acked[att.AttachmentID] {
					queuedDeltas = append(queuedDeltas, allDeltas[i])
				}
			}
			deliveredDeltas, undeliveredIDs, _ := packMandatoryDeltasForBudget(queuedDeltas, budget)
			page.Text = ""
			page.Total = 0
			page.Truncated = len(undeliveredIDs) > 0
			page.MandatoryDeltas = deliveredDeltas
			page.UndeliveredDeltaIDs = undeliveredIDs
			page.NeedsRefresh = true
		} else if len(rawAtts) == 0 {
			sliced, byteStart, byteEnd, truncated, nextOffset, err := slicePlain(s.Spec.MaxCharacters)
			if err != nil {
				return ViewPage{}, err
			}
			page.Text = sliced
			page.Total = len(itemRunes)
			page.Truncated = truncated
			page.Next = nextOffset
			if useByteCursor && truncated {
				page.NextCursor = fmt.Sprintf("b1:%d", byteEnd)
			}
			page.Evidence = []ViewEvidence{{
				Handle: item.ID,
				Evidence: store.Evidence{
					Reference: store.MakeReference(item.ID, item.Content),
					Text:      page.Text,
					Date:      item.CreatedAt,
					Score:     item.Score,
					Start:     byteStart,
					End:       byteEnd,
					Truncated: page.Truncated,
				},
			}}
		} else {
			nodeCovered := map[string]bool{}
			if byteOffset == 0 && req.Offset == 0 {
				for _, att := range rawAtts {
					if attachmentCoveredByItems(att, []ViewSearchItem{item}, s.Search.Sources, maskText) {
						nodeCovered[att.AttachmentID] = true
					}
				}
			}
			var (
				queuedDeltas    []MandatoryDelta
				deliveredDeltas []MandatoryDelta
				undeliveredIDs  []string
				sliced          string
				byteStart       int
				byteEnd         int
				itemTruncated   bool
				nextOffset      *int
			)
			for iter := 0; iter <= len(rawAtts); iter++ {
				queuedDeltas = nil
				for i, att := range rawAtts {
					if nodeCovered[att.AttachmentID] || acked[att.AttachmentID] {
						continue
					}
					queuedDeltas = append(queuedDeltas, allDeltas[i])
				}
				var usedDelta int
				deliveredDeltas, undeliveredIDs, usedDelta = packMandatoryDeltasForBudget(queuedDeltas, budget)
				remBudget := max(0, budget-usedDelta)
				if useByteCursor {
					nextOffset = nil
					if remBudget == 0 {
						byteStart = byteOffset
						if byteStart < len(item.Content) {
							for byteStart > 0 && !utf8.RuneStart(item.Content[byteStart]) {
								byteStart--
							}
						}
						sliced = ""
						byteEnd = byteStart
						itemTruncated = byteStart < len(item.Content)
					} else {
						var sErr error
						sliced, byteStart, byteEnd, itemTruncated, sErr = sliceUTF8RuneBounded(item.Content, byteOffset, remBudget)
						if sErr != nil {
							return ViewPage{}, sErr
						}
					}
				} else {
					var sErr error
					sliced, byteStart, byteEnd, itemTruncated, nextOffset, sErr = slicePlain(remBudget)
					if sErr != nil {
						return ViewPage{}, sErr
					}
				}
				demoted := false
				for _, att := range rawAtts {
					if nodeCovered[att.AttachmentID] && !attachmentCoveredByItems(att, []ViewSearchItem{{ID: item.ID, Content: sliced}}, s.Search.Sources, maskText) {
						delete(nodeCovered, att.AttachmentID)
						demoted = true
					}
				}
				if !demoted {
					break
				}
			}
			page.Text = sliced
			page.Total = len(itemRunes)
			page.Truncated = itemTruncated || len(undeliveredIDs) > 0
			page.Next = nextOffset
			if useByteCursor && itemTruncated {
				page.NextCursor = fmt.Sprintf("b1:%d", byteEnd)
			}
			page.Evidence = []ViewEvidence{{
				Handle: item.ID,
				Evidence: store.Evidence{
					Reference: store.MakeReference(item.ID, item.Content),
					Text:      page.Text,
					Date:      item.CreatedAt,
					Score:     item.Score,
					Start:     byteStart,
					End:       byteEnd,
					Truncated: page.Truncated,
				},
			}}
			page.MandatoryDeltas = deliveredDeltas
			page.UndeliveredDeltaIDs = undeliveredIDs
			for _, att := range rawAtts {
				if nodeCovered[att.AttachmentID] {
					page.CoveredDeltaIDs = append(page.CoveredDeltaIDs, att.AttachmentID)
				}
			}
			if len(queuedDeltas) > 0 {
				page.NeedsRefresh = true
			}
		}

		if req.IncludeDeliveryDigest || strings.TrimSpace(req.ConsumerID) != "" || strings.TrimSpace(req.WindowID) != "" ||
			len(page.MandatoryDeltas) > 0 || len(page.CoveredDeltaIDs) > 0 || len(page.UndeliveredDeltaIDs) > 0 {
			digestInput, _ := json.Marshal(struct {
				Ver    string           `json:"v"`
				Text   string           `json:"t"`
				Deltas []MandatoryDelta `json:"d,omitempty"`
			}{Ver: version, Text: page.Text, Deltas: page.MandatoryDeltas})
			page.PayloadDigest = store.MakeReference("delivery", string(digestInput)).Hash[:24]
			page.DeliveryID = "dlv_" + page.PayloadDigest[:16]
		}
		return page, nil
	}
	return ViewPage{}, ErrViewNotFound
}
