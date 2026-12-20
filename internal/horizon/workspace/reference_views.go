package workspace

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	hzview "github.com/mnemon-dev/mnemon/internal/horizon/view"
)

func (s *Server) serveComposition(w http.ResponseWriter, r *http.Request) {
	var req struct {
		viewOwner
		hzview.Composition
		Action string `json:"action"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	d.DisallowUnknownFields()
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || req.Key != "" {
		viewError(w, hzview.ErrViewInvalid)
		return
	}
	s.withViews(w, r, req.viewOwner, false, false, func(ctx context.Context, v *hzview.ViewStore, user *userEntry) (any, error) {
		user.LockWrites()
		defer user.UnlockWrites()
		user.viewWrites.Lock()
		defer user.viewWrites.Unlock()
		switch req.Action {
		case "read":
			return v.Composition(ctx, req.ID)
		case "compose":
			return v.Compose(ctx, req.Composition, s.viewSearchPolicy(), s.currentSafetyMask(), s.currentBuildSignature)
		case "delete":
			old, err := v.Composition(ctx, req.ID)
			if err != nil {
				return nil, err
			}
			if req.Revision == "" || req.Revision != old.Revision {
				return nil, hzview.ErrViewConflict
			}
			spec, _, ok, err := v.LookupSpec(ctx, req.ID)
			if err != nil || !ok {
				return nil, hzview.ErrViewNotFound
			}
			return struct{}{}, v.Delete(ctx, hzview.DeleteViewRequest{ID: req.ID, Scope: spec.Scope, ExpectedRevision: req.Revision})
		default:
			return nil, hzview.ErrViewInvalid
		}
	})
}
