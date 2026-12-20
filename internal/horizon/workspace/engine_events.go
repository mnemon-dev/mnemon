package workspace

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
	hzview "github.com/mnemon-dev/mnemon/internal/horizon/view"
)

const (
	EngineEventSourceUpdated = "source_updated"
	EngineEventConsolidated  = "consolidated"
	EngineEventViewPublished = "view_published"
)

// EngineEvent is a lightweight, read-only change signal carrying only authorized
// identifiers and version tokens. Clients catch up after disconnect via standard
// read endpoints using their last seen version; there is no server replay queue.
type EngineEvent struct {
	Kind                  string   `json:"kind"`
	At                    string   `json:"at"`
	SourceID              string   `json:"sourceId,omitempty"`
	ViewID                string   `json:"viewId,omitempty"`
	RawRevision           string   `json:"rawRevision,omitempty"`
	TimelineToken         string   `json:"timelineToken,omitempty"`
	ViewVersion           string   `json:"viewVersion,omitempty"`
	Generation            int64    `json:"generation,omitempty"`
	Pending               *int     `json:"pending,omitempty"`
	AppendedLocators      []string `json:"appendedLocators,omitempty"`
	ConsolidatedLocators  []string `json:"consolidatedLocators,omitempty"`
	ConsolidatedRecordIDs []string `json:"consolidatedRecordIds,omitempty"`
}

type engineEventSub struct {
	userKey      string
	tokenID      string
	sourceIDs    map[string]bool // nil = all authorized sources for user
	viewIDs      map[string]bool // nil = all authorized views for user
	allowSources bool
	allowViews   bool
	ch           chan string
}

type engineEventHub struct {
	mu   sync.Mutex
	subs map[*engineEventSub]struct{}
}

func (s *Server) eventsHub() *engineEventHub {
	s.eventsHubMu.Lock()
	defer s.eventsHubMu.Unlock()
	if s.eventsHubInst == nil {
		s.eventsHubInst = &engineEventHub{subs: map[*engineEventSub]struct{}{}}
	}
	return s.eventsHubInst
}

func (s *Server) closeTokenEventStreams(tokenID string) {
	if s == nil || strings.TrimSpace(tokenID) == "" {
		return
	}
	s.eventsHubMu.Lock()
	h := s.eventsHubInst
	s.eventsHubMu.Unlock()
	if h != nil {
		h.closeToken(tokenID)
	}
}

func (h *engineEventHub) subscribe(userKey, tokenID string, sourceIDs, viewIDs map[string]bool, allowSources, allowViews bool) (*engineEventSub, func()) {
	sub := &engineEventSub{
		userKey:      userKey,
		tokenID:      tokenID,
		sourceIDs:    sourceIDs,
		viewIDs:      viewIDs,
		allowSources: allowSources,
		allowViews:   allowViews,
		ch:           make(chan string, 32),
	}
	h.mu.Lock()
	h.subs[sub] = struct{}{}
	h.mu.Unlock()
	return sub, func() {
		h.mu.Lock()
		if _, ok := h.subs[sub]; ok {
			delete(h.subs, sub)
			close(sub.ch)
		}
		h.mu.Unlock()
	}
}

func (h *engineEventHub) closeToken(tokenID string) {
	if h == nil || strings.TrimSpace(tokenID) == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.subs {
		if sub.tokenID == tokenID {
			delete(h.subs, sub)
			close(sub.ch)
		}
	}
}

func (h *engineEventHub) publish(userKey string, ev EngineEvent) {
	if h == nil || userKey == "" {
		return
	}
	if ev.At == "" {
		ev.At = time.Now().UTC().Format(time.RFC3339Nano)
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	payload := string(raw)

	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.subs {
		if sub.userKey != userKey {
			continue
		}
		if (ev.Kind == EngineEventSourceUpdated || ev.Kind == EngineEventConsolidated) && !sub.allowSources {
			continue
		}
		if ev.Kind == EngineEventViewPublished && !sub.allowViews {
			continue
		}
		if (ev.Kind == EngineEventSourceUpdated || (ev.Kind == EngineEventConsolidated && ev.SourceID != "")) && len(sub.sourceIDs) > 0 && !sub.sourceIDs[ev.SourceID] {
			continue
		}
		if ev.Kind == EngineEventViewPublished && len(sub.viewIDs) > 0 && !sub.viewIDs[ev.ViewID] {
			continue
		}
		select {
		case sub.ch <- payload:
		default:
			// Slow subscriber buffer overflow: close the stream to force reconnect and full state resync.
			delete(h.subs, sub)
			close(sub.ch)
		}
	}
}

func (s *Server) emitSourceUpdated(ctx context.Context, user *userEntry, sourceID string, appended ...string) {
	if s == nil || user == nil || user.store == nil {
		return
	}
	rawRev, _ := user.store.CurrentRevision(ctx)
	s.eventsHub().publish(user.key, EngineEvent{
		Kind:             EngineEventSourceUpdated,
		AppendedLocators: appended,
		SourceID:         sourceID,
		RawRevision:      rawRev,
	})
}

func (s *Server) emitConsolidated(ctx context.Context, user *userEntry, sourceID string, scope hzstore.Scope, pending *int) {
	if s == nil || user == nil || user.store == nil {
		return
	}
	rawRev, _ := user.store.CurrentRevision(ctx)
	tlToken := ""
	if user.agent != nil && user.agent.Overlay() != nil {
		tlToken, _ = user.agent.Overlay().LoadTimelineToken(ctx, scope)
	}
	srcID := strings.TrimSpace(sourceID)
	if srcID == "" && len(scope.SourceIDs) == 1 {
		srcID = scope.SourceIDs[0]
	}
	var locators, recIDs []string
	if srcID != "" {
		settled := pending != nil && *pending == 0
		if !settled && user.agent != nil {
			if src, err := user.agent.GetSource(ctx, srcID); err == nil && src.Ready == 0 {
				settled = true
			}
		}
		if art, err := user.store.ConsolidatedArtifactsForSource(ctx, srcID, settled); err == nil {
			locators = art.Locators
			recIDs = art.RecordIDs
		}
	}
	s.eventsHub().publish(user.key, EngineEvent{
		Kind:                  EngineEventConsolidated,
		SourceID:              srcID,
		RawRevision:           rawRev,
		TimelineToken:         tlToken,
		Pending:               pending,
		ConsolidatedLocators:  locators,
		ConsolidatedRecordIDs: recIDs,
	})
}

func (s *Server) emitViewPublished(ctx context.Context, user *userEntry, rv hzview.RegisteredView) {
	if s == nil || user == nil || rv.ID == "" {
		return
	}
	rawRev := ""
	if user.store != nil {
		if rv.Generation > 0 {
			if vv, err := user.store.GetViewVersionByGeneration(ctx, rv.ID, hzstore.ScopeKey(rv.Scope), rv.Generation); err == nil && vv.RawRevision != "" {
				rawRev = vv.RawRevision
			}
		}
		if rawRev == "" && rv.Version != "" {
			if vv, err := user.store.GetViewVersion(ctx, rv.ID, hzstore.ScopeKey(rv.Scope), rv.Version); err == nil && vv.RawRevision != "" {
				rawRev = vv.RawRevision
			}
		}
		if rawRev == "" {
			rawRev, _ = user.store.CurrentRevision(ctx)
		}
	}
	s.eventsHub().publish(user.key, EngineEvent{
		Kind:        EngineEventViewPublished,
		ViewID:      rv.ID,
		ViewVersion: rv.Version,
		Generation:  rv.Generation,
		RawRevision: rawRev,
	})
}

func parseEventFilterSet(vals []string) map[string]bool {
	var out map[string]bool
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if out == nil {
				out = map[string]bool{}
			}
			out[part] = true
		}
	}
	return out
}

func (s *Server) registerEngineEventRoutes(mux *http.ServeMux) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			if qTok := strings.TrimSpace(r.URL.Query().Get("token")); qTok != "" {
				r.Header.Set("Authorization", "Bearer "+qTok)
			}
		}
		s.guardedScoped(routeOther, "views", nil, s.serveEngineEvents).ServeHTTP(w, r)
	})
	mux.Handle("GET /v1/events", handler)
}

func (s *Server) serveEngineEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	owner := viewOwner{
		UserID: strings.TrimSpace(q.Get("userId")),
		Key:    strings.TrimSpace(q.Get("key")),
	}
	if !s.resolveOwner(w, r, &owner) {
		return
	}
	admin, _ := r.Context().Value(viewAdminKey{}).(bool)
	if owner.Key != "" && (!admin || !isUserKey(owner.Key) || owner.UserID != "") ||
		owner.Key == "" && (strings.TrimSpace(owner.UserID) == "" || len(owner.UserID) > 512) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_user", "error": "valid userId is required"})
		return
	}
	key := owner.Key
	if key == "" {
		key = userKey(owner.UserID)
	}

	sourceIDs := parseEventFilterSet(append(append([]string{}, q["sourceId"]...), q["sourceIds"]...))
	viewIDs := parseEventFilterSet(append(append([]string{}, q["viewId"]...), q["viewIds"]...))

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	_ = rc.SetWriteDeadline(time.Time{})

	allowSources, allowViews := true, true
	tokenID := ""
	if tok := boundTokenFromContext(r.Context()); tok != nil {
		tokenID = tok.TokenID
		allowSources = slices.Contains(tok.Scopes, "sources")
		allowViews = slices.Contains(tok.Scopes, "views")
	}

	sub, unsub := s.eventsHub().subscribe(key, tokenID, sourceIDs, viewIDs, allowSources, allowViews)
	defer unsub()

	_, _ = fmt.Fprintf(w, ": connected\n\n")
	if err := rc.Flush(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, open := <-sub.ch:
			if !open {
				return
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", msg)
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}
