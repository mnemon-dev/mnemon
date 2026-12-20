package view

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

// A reference view is a materialized set of authorized witnesses. Never feed
// its contents back through extraction. Each chunk may support several views.
type Witness struct {
	Thread string `json:"thread"`
	Chunk  string `json:"chunk"`
	Hash   string `json:"hash"`
	Start  int    `json:"start,omitempty"`
	End    int    `json:"end,omitempty"`
}
type Composition struct {
	ID         string    `json:"id"`
	Task       string    `json:"task,omitempty"`
	Revision   string    `json:"revision,omitempty"`
	Generation int64     `json:"generation,omitempty"`
	Evidence   []Witness `json:"evidence,omitempty"`
}

func (v *ViewStore) Composition(ctx context.Context, id string) (Composition, error) {
	if !strings.HasPrefix(id, "question-") || !safety.ViewString(id, 128) {
		return Composition{}, ErrViewInvalid
	}
	state, token, err := v.loadRaw(ctx, v.readDB(), id)
	if err != nil {
		return Composition{}, err
	}
	if state.Search == nil || len(state.Search.Witnesses) == 0 {
		return Composition{}, ErrViewInvalid
	}
	return Composition{ID: id, Task: state.Spec.Task, Revision: token, Generation: state.Serial, Evidence: state.Search.Witnesses}, nil
}
func (v *ViewStore) referenceItems(ctx context.Context, refs []Witness) (ViewSearchSnapshot, []string, error) {
	snap := ViewSearchSnapshot{Sources: map[string][]store.Reference{}, Witnesses: refs}
	sources := map[string]bool{}
	seen := map[string]bool{}
	stmt, err := v.readDB().PrepareContext(ctx, `SELECT r.source_id,r.content_hash,c.start_byte,c.end_byte FROM hz_evidence e
 JOIN hz_chunks c ON e.chunk_id=c.chunk_id JOIN hz_records r ON r.record_id=c.record_id
 WHERE e.target_kind='thread' AND e.target_id=? AND e.chunk_id=? AND r.consolidated=1`)
	if err != nil {
		return snap, nil, err
	}
	defer stmt.Close()
	for _, w := range refs {
		var src, hash string
		var lo, hi int
		if !safety.ViewString(w.Thread, 256) || !safety.ViewString(w.Chunk, 512) || len(w.Hash) != 32 {
			return snap, nil, ErrViewInvalid
		}
		if err := stmt.QueryRowContext(ctx, w.Thread, w.Chunk).Scan(&src, &hash, &lo, &hi); err != nil || src == "" || len(hash) < 32 || hash[:32] != w.Hash[:32] {
			return snap, nil, ErrViewStale
		}
		if (w.Start != 0 || w.End != 0) && (w.Start < lo || w.Start >= w.End || w.End > hi) {
			return snap, nil, ErrViewInvalid
		}
		id := ViewHandle("member", w)
		if seen[id] {
			return snap, nil, ErrViewInvalid
		}
		seen[id] = true
		sources[src] = true
		// Keep the snapshot opaque. The scoped projection supplies readable text.
		snap.Items = append(snap.Items, ViewSearchItem{ID: id, Content: w.Thread})
		snap.Sources[id] = []store.Reference{{ID: w.Chunk}}
	}
	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return snap, ids, nil
}

// Compose runs under the tenant's write and view locks. StageBuildSearch
// revalidates source versions, then the normal CAS publishes both tables.
func (v *ViewStore) Compose(ctx context.Context, c Composition, policy string, mask bool, signature func(ViewSpec) string) (Composition, error) {
	if !v.raw.IsUnified() || v.readonly || len(c.Evidence) == 0 || len(c.Evidence) > 4096 {
		return Composition{}, ErrViewInvalid
	}
	before, err := v.Composition(ctx, c.ID)
	if err != nil && !errors.Is(err, ErrViewNotFound) {
		return Composition{}, err
	}
	snap, ids, err := v.referenceItems(ctx, c.Evidence)
	if err != nil {
		return Composition{}, err
	}
	if before.Task == c.Task && slices.Equal(before.Evidence, c.Evidence) {
		return before, nil
	}
	if before.Revision != c.Revision {
		return Composition{}, ErrViewConflict
	}
	spec := ViewSpec{ID: c.ID, Task: c.Task, Scope: store.Scope{SourceIDs: ids}, Source: "search"}
	snap.Policy = policy
	snap.DeliveryPolicyVersion = CurrentDeliveryPolicyVersion
	snap.BuiltMask = mask
	snap.BuildSignature = signature(spec)
	sv, err := v.StageBuildSearch(ctx, RegisterViewRequest{ViewSpec: spec, ExpectedRevision: c.Revision}, true, func(context.Context, ViewSpec) (ViewSearchSnapshot, error) { return snap, nil })
	if err != nil {
		return Composition{}, err
	}
	tx, err := v.db.BeginTx(ctx, nil)
	if err != nil {
		return Composition{}, err
	}
	defer tx.Rollback()
	rv, err := sv.CommitPublishTx(ctx, tx, "", 32)
	if err != nil {
		return Composition{}, err
	}
	if err = tx.Commit(); err != nil {
		return Composition{}, err
	}
	c.Generation, c.Revision = rv.Generation, rv.Revision
	return c, nil
}
