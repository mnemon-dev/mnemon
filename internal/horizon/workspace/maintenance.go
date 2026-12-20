package workspace

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

type maintenanceRequest struct {
	viewOwner
	OpID string
	Plan consolidate.Maintenance
}

// Only the local owner may install externally compiled memory. A scoped
// token for search or source ingestion is not a maintenance capability.
func (s *Server) serveMaintenance(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if boundTokenFromContext(r.Context()) != nil || s.mode != ConsolidationOff {
		writeLiteAddError(w, http.StatusForbidden, "maintenance_disabled", "Requires local owner and manual consolidation")
		return
	}
	var req maintenanceRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	d.DisallowUnknownFields()
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || req.Key != "" || strings.TrimSpace(req.UserID) == "" || len(req.UserID) > 512 || req.OpID == "" || len(req.Plan.Evidence) == 0 {
		writeLiteAddError(w, 400, "invalid_maintenance", "Invalid maintenance batch")
		return
	}
	var ids []string
	for _, x := range req.Plan.Evidence {
		if !store.ValidSourceID(x.Source) {
			sourceError(w, "maintain", store.ErrSourceInvalid)
			return
		}
		if !slices.Contains(ids, x.Source) {
			ids = append(ids, x.Source)
		}
	}
	slices.Sort(ids)
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	user, err := s.users.acquire(ctx, req.UserID, false)
	if err != nil || user == nil {
		if err == nil {
			err = store.ErrSourceInvalid
		}
		sourceError(w, "maintain", err)
		return
	}
	defer s.users.release(user)
	raw, _, err := s.executeOperation(ctx, user, req.OpID, "", map[string]any{"route": "maintain", "plan": req.Plan}, store.TargetSourceConsolidate, ids[0], true, routeOther, s.searchGate, nil,
		func(ctx context.Context, runner *opRunner) (any, string, error) {
			if err := user.agent.CheckSourcesExist(ctx, ids); err != nil {
				return nil, "", err
			}
			if err := checkOpRunnerHealthy(runner); err != nil {
				return nil, "", err
			}
			user.writes.Lock()
			defer user.writes.Unlock()
			for _, id := range ids {
				if _, err := user.agent.RequestSourceConsolidation(ctx, id, ""); err != nil {
					return nil, "", err
				}
			}
			res, err := s.consolidateOnce(ctx, user, consolidate.ConsolidateRequest{TargetSourceIDs: ids, Managed: &req.Plan})
			if err != nil {
				return nil, "", err
			}
			return map[string]any{"threads": res.ManagedThreads}, res.Revision, nil
		})
	if err != nil {
		sourceError(w, "maintain", err)
		return
	}
	for _, id := range ids {
		s.emitConsolidated(ctx, user, id, store.Scope{}, nil)
	}
	writeJSON(w, http.StatusOK, json.RawMessage(raw))
}
