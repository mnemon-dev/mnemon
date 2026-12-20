package view

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

var (
	ErrViewInvalid   = errors.New("invalid View request")
	ErrViewNotFound  = errors.New("View or item not found in this scope")
	ErrViewConflict  = errors.New("View state changed; reload before updating")
	ErrViewStale     = errors.New("View sources changed; reopen the root before expanding")
	ErrViewUnbuilt   = errors.New("View definition exists but has not been built")
	ErrInvalidCursor = errors.New("invalid cursor; expected b1:<nonNegativeByteOffset>")
)

// ViewStaleError wraps ErrViewStale with one of the 4 canonical securityFence
// reasons: "policy_version", "mask_upgraded", "source_replaced", "unauthorized".
type ViewStaleError struct {
	Reason  string
	Message string
}

func (e *ViewStaleError) Error() string {
	if e != nil && e.Message != "" {
		return e.Message
	}
	return ErrViewStale.Error()
}

func (e *ViewStaleError) Unwrap() error { return ErrViewStale }

func newViewStale(reason, msg string) error {
	return &ViewStaleError{Reason: reason, Message: msg}
}

type ViewSpec struct {
	ID            string      `json:"id"`
	Task          string      `json:"task"`
	Scope         store.Scope `json:"scope,omitempty"`
	MaxItems      int         `json:"maxItems,omitempty"`
	MaxCharacters int         `json:"maxCharacters,omitempty"`
	MaxCandidates int         `json:"maxCandidates,omitempty"`
	Preset        string      `json:"preset,omitempty"`
	Source        string      `json:"source,omitempty"`
	TopK          int         `json:"topK,omitempty"`
}

type RegisterViewRequest struct {
	ViewSpec
	ExpectedRevision string                  `json:"expectedRevision,omitempty"`
	Receipt          *store.WriteReceiptSpec `json:"-"`
}

type ViewPosition struct {
	Node   string `json:"node,omitempty"`
	Offset int    `json:"offset,omitempty"`
}

type RegisteredView struct {
	ViewSpec
	Version         string                     `json:"version,omitempty"`
	Revision        string                     `json:"revision"`
	Expanded        []string                   `json:"expanded"`
	Resume          ViewPosition               `json:"resume"`
	Generation      int64                      `json:"generation,omitempty"`
	SpecVersion     int64                      `json:"specVersion,omitempty"`
	Unbuilt         bool                       `json:"unbuilt,omitempty"`
	NoEvidence      bool                       `json:"noEvidence"`
	NeedsRefresh    *bool                      `json:"needsRefresh,omitempty"`
	ConfigOutdated  *bool                      `json:"configOutdated,omitempty"`
	FenceBlocked    *bool                      `json:"fenceBlocked,omitempty"`
	FenceReason     string                     `json:"fenceReason,omitempty"`
	LatestOperation *store.OperationSummary `json:"latestOperation,omitempty"`
	OpID            string                  `json:"opId,omitempty"`
	Operation       *store.OperationStatus  `json:"operation,omitempty"`
}

type DeleteViewRequest struct {
	ID               string      `json:"id"`
	Scope            store.Scope `json:"scope,omitempty"`
	ExpectedRevision string      `json:"expectedRevision,omitempty"`
}

type viewState struct {
	Spec        ViewSpec            `json:"spec"`
	SpecVersion int64               `json:"specVersion,omitempty"`
	Serial      int64               `json:"serial"`
	Seen        string              `json:"seen,omitempty"`
	Expanded    []string            `json:"expanded"`
	Resume      ViewPosition        `json:"resume"`
	Search      *ViewSearchSnapshot `json:"search,omitempty"`
}

type ViewStore struct {
	db        *sql.DB
	readers   *sql.DB
	raw       *store.Store
	directory string
	readonly  bool
	borrowed  bool
}

func (v *ViewStore) readDB() *sql.DB {
	if v.readers != nil {
		return v.readers
	}
	return v.db
}

func viewsDSN(path string, readonly bool) string {
	q := url.Values{}
	q.Set("_pragma", "busy_timeout(10000)")
	if readonly {
		q.Set("mode", "ro")
	}
	return safety.SQLiteURI(path, q)
}

func OpenViews(raw *store.Store, directory string, readonly bool) (*ViewStore, error) {
	if raw == nil || !filepath.IsAbs(directory) {
		return nil, ErrViewInvalid
	}
	readonly = readonly || raw.ReadOnly()
	if raw.IsUnified() || !readonly {
		wdb, rdb, err := raw.AuxDB(!readonly)
		if err != nil {
			return nil, err
		}
		if wdb == nil && rdb == nil {
			return nil, ErrViewNotFound
		}
		if wdb == nil {
			wdb = rdb
		}
		if rdb == nil {
			rdb = wdb
		}
		return &ViewStore{
			db:        wdb,
			readers:   rdb,
			raw:       raw,
			directory: directory,
			readonly:  readonly,
			borrowed:  true,
		}, nil
	}
	path := filepath.Join(directory, store.ViewsDBName)
	db, err := sql.Open("sqlite", viewsDSN(path, true))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &ViewStore{db: db, readers: db, raw: raw, directory: directory, readonly: true}, nil
}

func (v *ViewStore) Close() error {
	if v == nil || v.borrowed {
		return nil
	}
	if v.readers != nil && v.readers != v.db {
		_ = v.readers.Close()
	}
	return v.db.Close()
}


func validScopeFields(scope store.Scope) bool {
	if len(scope.SourceIDs) > 4096 {
		return false
	}
	for _, id := range scope.SourceIDs {
		if !store.ValidSourceID(id) {
			return false
		}
	}
	if scope.WorkspaceID != nil && (len(*scope.WorkspaceID) == 0 || len(*scope.WorkspaceID) > 1024) {
		return false
	}
	if scope.SessionID != nil && (len(*scope.SessionID) == 0 || len(*scope.SessionID) > 512) {
		return false
	}
	return true
}

func normalizeView(spec *ViewSpec) error {
	if !validScopeFields(spec.Scope) {
		return ErrViewInvalid
	}
	spec.Task = strings.TrimSpace(spec.Task)
	if !safety.ViewString(spec.ID, 128) || !safety.ViewString(spec.Task, 16384) {
		return ErrViewInvalid
	}
	if spec.Preset != "" && spec.Preset != PresetHorizonV1 {
		return ErrViewInvalid
	}
	if spec.Source == "" {
		spec.Source = "search"
	}
	if spec.Source != "search" || spec.TopK < 0 || spec.TopK > 1000000 || spec.MaxCandidates < 0 || spec.MaxCandidates > 2000 {
		return ErrViewInvalid
	}
	if spec.Preset == PresetHorizonV1 {
		if spec.MaxItems == 0 {
			spec.MaxItems = 12
		}
		if spec.MaxCharacters == 0 {
			spec.MaxCharacters = 2400
		}
		if spec.MaxCandidates == 0 {
			spec.MaxCandidates = 32
		}
	} else {
		if spec.MaxItems == 0 {
			spec.MaxItems = 6
		}
		if spec.MaxCharacters == 0 {
			spec.MaxCharacters = 1200
		}
	}
	if spec.MaxItems < 1 || spec.MaxItems > 500 || spec.MaxCharacters < 64 || spec.MaxCharacters > 1000000 {
		return ErrViewInvalid
	}
	return nil
}

// NormalizeNewViewSpec validates and fills defaults on a new ViewSpec.
func NormalizeNewViewSpec(spec *ViewSpec) error {
	return normalizeView(spec)
}

func (s viewState) registered(token string) RegisteredView {
	specVer := s.SpecVersion
	if specVer < 1 {
		specVer = 1
	}
	out := RegisteredView{
		ViewSpec:    s.Spec,
		Revision:    token,
		Expanded:    s.Expanded,
		Resume:      s.Resume,
		SpecVersion: specVer,
	}
	if s.Search != nil {
		out.Generation = s.Serial
		out.NoEvidence = s.Search.NoEvidence
		if s.Search.DeliveryPolicyVersion != "" {
			out.Version = ViewHandle("search", s.Search.Items)
		}
	} else {
		out.Generation = s.Serial
		out.Unbuilt = true
	}
	return out
}

func decodeStoredView(id, token, payload string) (viewState, error) {
	var s viewState
	if len(payload) > maxSearchViewStateBytes || store.MakeReference("view", payload).Hash != token {
		return s, errors.New("View state digest or size is invalid")
	}
	if err := json.Unmarshal([]byte(payload), &s); err != nil {
		return s, err
	}
	if s.Serial < 0 || len(s.Expanded) > 1024 || s.Spec.ID != id || normalizeView(&s.Spec) != nil {
		return s, errors.New("invalid stored View state")
	}
	if len(payload) > viewStateLimit(s) {
		return s, errors.New("invalid stored View snapshot")
	}
	return s, nil
}

func checkCallerScopeAuth(savedScope, callerScope store.Scope, requireMatch bool) error {
	if savedScope.WorkspaceID != nil {
		if callerScope.WorkspaceID == nil || *callerScope.WorkspaceID != *savedScope.WorkspaceID {
			return newViewStale("unauthorized", "Caller lacks workspace authorization for View")
		}
	} else if callerScope.WorkspaceID != nil {
		return newViewStale("unauthorized", "Caller workspace scope does not match View")
	}
	if savedScope.SessionID != nil {
		if callerScope.SessionID == nil || *callerScope.SessionID != *savedScope.SessionID {
			return newViewStale("unauthorized", "Caller lacks session authorization for View")
		}
	} else if callerScope.SessionID != nil {
		return newViewStale("unauthorized", "Caller session scope does not match View")
	}
	if requireMatch && len(callerScope.SourceIDs) > 0 && store.ScopeKey(savedScope) != store.ScopeKey(callerScope) {
		return newViewStale("unauthorized", "Caller scope does not match View scope")
	}
	return nil
}

func (v *ViewStore) loadRaw(ctx context.Context, q *sql.DB, id string) (viewState, string, error) {
	var token, payload string
	err := q.QueryRowContext(ctx, "SELECT token,payload FROM views WHERE id=?", id).Scan(&token, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return viewState{}, "", ErrViewNotFound
	}
	if err != nil {
		return viewState{}, "", err
	}
	s, err := decodeStoredView(id, token, payload)
	if err != nil {
		return viewState{}, "", err
	}
	return s, token, nil
}

func (v *ViewStore) load(ctx context.Context, id string, scope store.Scope) (viewState, string, error) {
	s, token, err := v.loadRaw(ctx, v.readDB(), id)
	if err != nil {
		return viewState{}, "", err
	}
	if err := checkCallerScopeAuth(s.Spec.Scope, scope, true); err != nil {
		return viewState{}, "", err
	}
	return s, token, nil
}

// LookupSpec loads the saved ViewSpec and revision token for id if it exists (0 model calls).
func (v *ViewStore) LookupSpec(ctx context.Context, id string) (ViewSpec, string, bool, error) {
	if !safety.ViewString(id, 128) {
		return ViewSpec{}, "", false, ErrViewInvalid
	}
	s, token, err := v.loadRaw(ctx, v.readDB(), id)
	if errors.Is(err, ErrViewNotFound) {
		return ViewSpec{}, "", false, nil
	}
	if err != nil {
		return ViewSpec{}, "", false, err
	}
	return s.Spec, token, true, nil
}

func (v *ViewStore) save(ctx context.Context, s viewState, previous string) (string, error) {
	if v.readonly {
		return "", errors.New("View store is read-only")
	}
	payload, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	if len(payload) > viewStateLimit(s) {
		return "", ErrViewInvalid
	}
	token := store.MakeReference("view", string(payload)).Hash
	var result sql.Result
	if previous == "" {
		result, err = v.db.ExecContext(ctx, "INSERT OR IGNORE INTO views(id,scope,token,payload) VALUES(?,?,?,?)", s.Spec.ID, store.ScopeKey(s.Spec.Scope), token, string(payload))
	} else {
		result, err = v.db.ExecContext(ctx, "UPDATE views SET scope=?,token=?,payload=? WHERE id=? AND token=?", store.ScopeKey(s.Spec.Scope), token, string(payload), s.Spec.ID, previous)
	}
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", ErrViewConflict
	}
	return token, nil
}

func (v *ViewStore) saveDefinitionWithReceipt(ctx context.Context, s viewState, previous string, receipt *store.WriteReceiptSpec) (RegisteredView, error) {
	if receipt == nil || strings.TrimSpace(receipt.OpID) == "" {
		newToken, err := v.save(ctx, s, previous)
		if err != nil {
			return RegisteredView{}, err
		}
		return s.registered(newToken), nil
	}
	if v.readonly {
		return RegisteredView{}, errors.New("View store is read-only")
	}
	payload, err := json.Marshal(s)
	if err != nil {
		return RegisteredView{}, err
	}
	if len(payload) > viewStateLimit(s) {
		return RegisteredView{}, ErrViewInvalid
	}
	token := store.MakeReference("view", string(payload)).Hash
	rv := s.registered(token)
	rv.OpID = strings.TrimSpace(receipt.OpID)

	if v.raw == nil || v.raw.IsUnified() {
		tx, txErr := v.db.BeginTx(ctx, nil)
		if txErr != nil {
			return RegisteredView{}, txErr
		}
		defer tx.Rollback()
		var result sql.Result
		if previous == "" {
			result, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO views(id,scope,token,payload) VALUES(?,?,?,?)", s.Spec.ID, store.ScopeKey(s.Spec.Scope), token, string(payload))
		} else {
			result, err = tx.ExecContext(ctx, "UPDATE views SET scope=?,token=?,payload=? WHERE id=? AND token=?", store.ScopeKey(s.Spec.Scope), token, string(payload), s.Spec.ID, previous)
		}
		if err != nil {
			return RegisteredView{}, err
		}
		n, rErr := result.RowsAffected()
		if rErr != nil {
			return RegisteredView{}, rErr
		}
		if n != 1 {
			return RegisteredView{}, ErrViewConflict
		}
		spec := *receipt
		spec.SourceID = s.Spec.ID
		spec.BuildResponse = func(_, _ string) string {
			b, _ := json.Marshal(rv)
			return string(b)
		}
		rec, replayed, iErr := store.InsertWriteReceiptTx(ctx, tx, spec, token)
		if iErr != nil {
			return RegisteredView{}, iErr
		}
		if replayed {
			receipt.Committed = rec
			receipt.Replayed = true
			var prevRV RegisteredView
			if json.Unmarshal([]byte(rec.ResponseJSON), &prevRV) == nil && prevRV.ID != "" {
				return prevRV, nil
			}
			return rv, nil
		}
		if cErr := tx.Commit(); cErr != nil {
			return RegisteredView{}, cErr
		}
		receipt.Committed = rec
		return rv, nil
	}

	newToken, saveErr := v.save(ctx, s, previous)
	if saveErr != nil {
		return RegisteredView{}, saveErr
	}
	rv = s.registered(newToken)
	rv.OpID = strings.TrimSpace(receipt.OpID)
	spec := *receipt
	spec.SourceID = s.Spec.ID
	spec.BuildResponse = func(_, _ string) string {
		b, _ := json.Marshal(rv)
		return string(b)
	}
	rec, replayed, cErr := v.raw.CommitUnchangedWriteReceipt(ctx, spec, newToken)
	if cErr != nil {
		return RegisteredView{}, cErr
	}
	receipt.Committed = rec
	receipt.Replayed = replayed
	if replayed {
		var prevRV RegisteredView
		if json.Unmarshal([]byte(rec.ResponseJSON), &prevRV) == nil && prevRV.ID != "" {
			return prevRV, nil
		}
	}
	return rv, nil
}

type ListViewsRequest struct {
	AllScopes             bool                  `json:"allScopes,omitempty"`
	Scope                 store.Scope           `json:"scope,omitempty"`
	After                 string                `json:"after,omitempty"`
	Limit                 int                   `json:"limit,omitempty"`
	EnrichProductMetadata bool                  `json:"-"`
	SearchPolicy          string                `json:"-"`
	RequiredPolicyVersion string                `json:"-"`
	CurrentMask           *bool                 `json:"-"`
	CurrentBuildSignature func(ViewSpec) string `json:"-"`
}

type ViewList struct {
	Views []RegisteredView `json:"views"`
	Next  string           `json:"next,omitempty"`
}

func (v *ViewStore) List(ctx context.Context, req ListViewsRequest) (ViewList, error) {
	out := ViewList{Views: []RegisteredView{}}
	if req.Limit == 0 {
		req.Limit = 50
	}
	if req.Limit < 1 || req.Limit > 100 || len(req.After) > 128 || !validScopeFields(req.Scope) ||
		req.AllScopes && (req.Scope.WorkspaceID != nil || req.Scope.SessionID != nil) {
		return out, ErrViewInvalid
	}
	filterByContextScope := !req.AllScopes && len(req.Scope.SourceIDs) == 0 && (req.Scope.WorkspaceID != nil || req.Scope.SessionID != nil)
	var (
		rows *sql.Rows
		err  error
	)
	if filterByContextScope {
		rows, err = v.readDB().QueryContext(ctx, "SELECT id,token,payload FROM views WHERE id>? ORDER BY id", req.After)
	} else {
		rows, err = v.readDB().QueryContext(ctx, "SELECT id,token,payload FROM views WHERE (? OR scope=?) AND id>? ORDER BY id LIMIT ?", req.AllScopes, store.ScopeKey(req.Scope), req.After, req.Limit+1)
	}
	if err != nil {
		return out, err
	}
	type loadedRow struct {
		state viewState
		token string
	}
	var loaded []loadedRow
	for rows.Next() {
		var id, token, payload string
		if err := rows.Scan(&id, &token, &payload); err != nil {
			rows.Close()
			return out, err
		}
		s, err := decodeStoredView(id, token, payload)
		if err != nil {
			rows.Close()
			return out, err
		}
		if filterByContextScope {
			if checkCallerScopeAuth(s.Spec.Scope, req.Scope, false) != nil {
				continue
			}
		} else if !req.AllScopes && store.ScopeKey(s.Spec.Scope) != store.ScopeKey(req.Scope) {
			rows.Close()
			return out, ErrViewNotFound
		}
		loaded = append(loaded, loadedRow{state: s, token: token})
		if filterByContextScope && len(loaded) == req.Limit+1 {
			break
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	var latestOps map[string]*store.OperationSummary
	var currentRawRev string
	if req.EnrichProductMetadata && v.raw != nil && len(loaded) > 0 {
		if snap, err := v.raw.Get(ctx, store.GetRequest{IDs: []string{}}); err == nil {
			currentRawRev = snap.Revision
		}
		latestOps, _ = v.raw.LatestTargetOperations(ctx, store.TargetViewBuild)
	}

	for i, entry := range loaded {
		if i == req.Limit {
			out.Next = out.Views[len(out.Views)-1].ID
			break
		}
		rv := entry.state.registered(entry.token)
		if req.EnrichProductMetadata {
			if entry.state.Search != nil {
				rv.Version = ViewHandle("search", entry.state.Search.Items)
				fenceReason, configOutdated, needsRefresh, evalErr := v.inspectSnapshotStatus(ctx, entry.state, currentRawRev, req.SearchPolicy, req.RequiredPolicyVersion, req.CurrentMask, req.CurrentBuildSignature)
				if evalErr == nil {
					co := configOutdated
					nr := needsRefresh
					fb := fenceReason != ""
					rv.ConfigOutdated = &co
					rv.NeedsRefresh = &nr
					rv.FenceBlocked = &fb
					if fb {
						rv.FenceReason = fenceReason
					}
				}
			} else {
				nr := true
				rv.NeedsRefresh = &nr
			}
			if latestOps != nil {
				rv.LatestOperation = latestOps[rv.ID]
			}
		}
		out.Views = append(out.Views, rv)
	}
	return out, nil
}

func (v *ViewStore) Delete(ctx context.Context, req DeleteViewRequest) error {
	if v.readonly {
		return errors.New("View store is read-only")
	}
	if !safety.ViewString(req.ID, 128) || !validScopeFields(req.Scope) {
		return ErrViewInvalid
	}
	for range 3 {
		_, token, err := v.load(ctx, req.ID, req.Scope)
		if err != nil {
			return err
		}
		if req.ExpectedRevision != "" && req.ExpectedRevision != token {
			return ErrViewConflict
		}
		res, err := v.db.ExecContext(ctx, "DELETE FROM views WHERE id=? AND token=?", req.ID, token)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			return nil
		}
		if req.ExpectedRevision != "" {
			return ErrViewConflict
		}
	}
	return ErrViewConflict
}

func (v *ViewStore) register(ctx context.Context, req RegisterViewRequest, allowSpecUpdate bool, build ViewSearchBuilder) (RegisteredView, error) {
	if v.readonly {
		return RegisteredView{}, errors.New("View store is read-only")
	}
	if err := normalizeView(&req.ViewSpec); err != nil {
		return RegisteredView{}, err
	}
	if build == nil {
		return RegisteredView{}, ErrViewInvalid
	}
	var built *ViewSearchSnapshot
	for range 3 {
		cachedBuilder := build
		if built != nil {
			prevBuilt := *built
			cachedBuilder = func(context.Context, ViewSpec) (ViewSearchSnapshot, error) {
				return prevBuilt, nil
			}
		}
		staged, err := v.stageSearch(ctx, req, allowSpecUpdate, cachedBuilder)
		if err != nil {
			return RegisteredView{}, err
		}
		if staged.AlreadyCommitted {
			return staged.View, nil
		}
		built = staged.state.Search
		wdb, _, err := v.raw.AuxDB(true)
		if err != nil {
			return RegisteredView{}, err
		}
		tx, err := wdb.BeginTx(ctx, nil)
		if err != nil {
			return RegisteredView{}, err
		}
		rv, saveErr := staged.CommitPublishTx(ctx, tx, "", 0)
		if saveErr == nil {
			if cErr := tx.Commit(); cErr != nil {
				return RegisteredView{}, cErr
			}
			return rv, nil
		}
		_ = tx.Rollback()
		if req.ExpectedRevision != "" || !errors.Is(saveErr, ErrViewConflict) {
			return RegisteredView{}, saveErr
		}
	}
	return RegisteredView{}, ErrViewConflict
}

// RegisterDefinition creates or updates a View definition without building a snapshot
// (0 model calls). Modifying the spec increments SpecVersion and clears the active
// unversioned snapshot reference while keeping prior published rows in view_versions.
func (v *ViewStore) RegisterDefinition(ctx context.Context, req RegisterViewRequest) (RegisteredView, error) {
	if v.readonly {
		return RegisteredView{}, errors.New("View store is read-only")
	}
	if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" && v.raw != nil {
		prev, found, rErr := v.raw.CheckWriteReceiptReplay(ctx, *req.Receipt)
		if rErr != nil {
			return RegisteredView{}, rErr
		}
		if found {
			req.Receipt.Committed = prev
			req.Receipt.Replayed = true
			var prevRV RegisteredView
			if json.Unmarshal([]byte(prev.ResponseJSON), &prevRV) == nil && prevRV.ID != "" {
				return prevRV, nil
			}
		}
	}
	if req.Source == "" {
		req.Source = "search"
	}
	if req.Source != "search" {
		return RegisteredView{}, ErrViewInvalid
	}
	if err := normalizeView(&req.ViewSpec); err != nil {
		return RegisteredView{}, err
	}
	if len(req.Scope.SourceIDs) > 0 && v.raw != nil {
		if err := v.raw.CheckSourcesExist(ctx, req.Scope.SourceIDs); err != nil {
			return RegisteredView{}, err
		}
	}
	for range 3 {
		s, token, err := v.loadRaw(ctx, v.readDB(), req.ID)
		if errors.Is(err, ErrViewNotFound) {
			if req.ExpectedRevision != "" {
				return RegisteredView{}, ErrViewConflict
			}
			s = viewState{
				Spec:        req.ViewSpec,
				SpecVersion: 1,
				Serial:      0,
				Expanded:    []string{},
				Search:      nil,
			}
			rv, saveErr := v.saveDefinitionWithReceipt(ctx, s, "", req.Receipt)
			if saveErr != nil {
				if errors.Is(saveErr, ErrViewConflict) {
					continue
				}
				return RegisteredView{}, saveErr
			}
			return rv, nil
		}
		if err != nil {
			return RegisteredView{}, err
		}
		if authErr := checkCallerScopeAuth(s.Spec.Scope, req.Scope, false); authErr != nil {
			return RegisteredView{}, authErr
		}
		if req.ExpectedRevision != "" && req.ExpectedRevision != token {
			return RegisteredView{}, ErrViewConflict
		}
		if reflect.DeepEqual(s.Spec, req.ViewSpec) {
			rv := s.registered(token)
			if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" {
				rv.OpID = strings.TrimSpace(req.Receipt.OpID)
				if v.raw != nil {
					spec := *req.Receipt
					spec.SourceID = s.Spec.ID
					spec.BuildResponse = func(_, _ string) string {
						b, _ := json.Marshal(rv)
						return string(b)
					}
					rec, replayed, cErr := v.raw.CommitUnchangedWriteReceipt(ctx, spec, token)
					if cErr != nil {
						return RegisteredView{}, cErr
					}
					req.Receipt.Committed = rec
					req.Receipt.Replayed = replayed
					if replayed {
						var prevRV RegisteredView
						if json.Unmarshal([]byte(rec.ResponseJSON), &prevRV) == nil && prevRV.ID != "" {
							return prevRV, nil
						}
					}
				}
			}
			return rv, nil
		}
		if req.ExpectedRevision == "" {
			return RegisteredView{}, ErrViewConflict
		}
		specVer := s.SpecVersion
		if specVer < 1 {
			specVer = 1
		}
		s.Spec = req.ViewSpec
		s.SpecVersion = specVer + 1
		s.Seen = ""
		s.Resume = ViewPosition{}
		s.Expanded = []string{}
		s.Search = nil
		rv, saveErr := v.saveDefinitionWithReceipt(ctx, s, token, req.Receipt)
		if saveErr != nil {
			return RegisteredView{}, saveErr
		}
		return rv, nil
	}
	return RegisteredView{}, ErrViewConflict
}

// ViewVersionsResponse summarizes a View definition's current pointer and immutable published versions.
type ViewVersionsResponse struct {
	ViewID         string                    `json:"viewId"`
	Scope          store.Scope               `json:"scope,omitempty"`
	SpecVersion    int64                     `json:"specVersion"`
	CurrentVersion string                    `json:"currentVersion,omitempty"`
	Unbuilt        bool                      `json:"unbuilt,omitempty"`
	Revision       string                    `json:"revision"`
	Versions       []store.ViewVersionRecord `json:"versions"`
}

// ListVersions returns all persisted versions for id after verifying caller scope (0 model calls).
func (v *ViewStore) ListVersions(ctx context.Context, id string, scope store.Scope) (ViewVersionsResponse, error) {
	if !safety.ViewString(id, 128) || !validScopeFields(scope) {
		return ViewVersionsResponse{}, ErrViewInvalid
	}
	s, token, err := v.load(ctx, id, scope)
	if err != nil {
		return ViewVersionsResponse{}, err
	}
	rv := s.registered(token)
	versions, err := v.raw.ListViewVersions(ctx, id, store.ScopeKey(s.Spec.Scope))
	if err != nil {
		return ViewVersionsResponse{}, err
	}
	if versions == nil {
		versions = []store.ViewVersionRecord{}
	}
	return ViewVersionsResponse{
		ViewID:         rv.ID,
		Scope:          rv.Scope,
		SpecVersion:    rv.SpecVersion,
		CurrentVersion: rv.Version,
		Unbuilt:        rv.Unbuilt,
		Revision:       token,
		Versions:       versions,
	}, nil
}
