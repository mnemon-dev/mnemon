package workspace

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	hzconsolidate "github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
	hzview "github.com/mnemon-dev/mnemon/internal/horizon/view"
)

// RegisterWorkspaceRoutes mounts zero-model workspace discovery, timeline
// memory snapshot, and citation resolution endpoints in Full runtime mode.
func (s *Server) RegisterWorkspaceRoutes(mux *http.ServeMux) {
	mux.Handle("POST /v1/workspace/discover", s.guardedScoped(routeOther, "views", nil, s.serveWorkspaceDiscover))
	mux.Handle("POST /v1/workspace/timeline", s.guardedScoped(routeOther, "views", nil, s.serveWorkspaceTimeline))
	mux.Handle("POST /v1/citations/resolve", s.guardedScoped(routeOther, "views", nil, s.serveCitationsResolve))
	s.registerEngineEventRoutes(mux)
}

type workspaceDiscoverRequest struct {
	viewOwner
	Query string        `json:"query,omitempty"`
	Scope hzstore.Scope `json:"scope,omitempty"`
	Limit int           `json:"limit,omitempty"`
}

type discoverRecordSummary struct {
	ID        string `json:"id"`
	Role      string `json:"role,omitempty"`
	Title     string `json:"title,omitempty"`
	Locator   string `json:"locator,omitempty"`
	Version   string `json:"version"`
	UpdatedAt string `json:"updatedAt"`
}

type discoverSourceItem struct {
	v1SourceResponse
	Records []discoverRecordSummary `json:"recordSummaries,omitempty"`
}

type discoverHitItem struct {
	RecordID       string `json:"recordId"`
	Hash           string `json:"hash"`
	OriginRecordID string `json:"originRecordId,omitempty"`
	SourceID       string `json:"sourceId,omitempty"`
	SourceRecordID string `json:"sourceRecordId,omitempty"`
	Role           string `json:"role,omitempty"`
	Title          string `json:"title,omitempty"`
	Locator        string `json:"locator,omitempty"`
	StartByte      int    `json:"startByte"`
	EndByte        int    `json:"endByte"`
	Snippet        string `json:"snippet"`
}

const pendingIDsMax = 200

type zeroModelStats struct {
	ModelCalls int `json:"modelCalls"`
}

type inspectPending struct {
	Count int      `json:"count"`
	IDs   []string `json:"ids"`
}

type (
	memoryThread struct {
		Position int    `json:"position"`
		ID       string `json:"id"`
		Title    string `json:"title"`
		Events   int    `json:"events"`
		First    string `json:"first"`
		Last     string `json:"last"`
	}
	memoryEvent struct {
		Position int      `json:"position"`
		ID       string   `json:"id"`
		Thread   string   `json:"thread"`
		Date     string   `json:"date"`
		Text     string   `json:"text"`
		Records  []string `json:"records"`
		Entities []string `json:"entities,omitempty"`
	}
	memoryFact struct {
		Position int           `json:"position"`
		ID       string        `json:"id"`
		Key      string        `json:"key"`
		Values   []memoryValue `json:"values"`
	}
	memoryValue struct {
		Value      string   `json:"value"`
		Date       string   `json:"date"`
		Records    []string `json:"records"`
		Conflict   bool     `json:"conflict"`
		Supersedes *int     `json:"supersedes"`
		Withdrawn  bool     `json:"withdrawn,omitempty"`
	}
	memoryDirective struct {
		Position            int      `json:"position"`
		ID                  string   `json:"id"`
		Date                string   `json:"date"`
		Text                string   `json:"text"`
		Records             []string `json:"records"`
		SourceIDs           []string `json:"sourceIds,omitempty"`
		DistinctSourceCount int      `json:"distinctSourceCount,omitempty"`
	}
)

type workspaceDiscoverResponse struct {
	Sources []discoverSourceItem    `json:"sources"`
	Views   []hzview.RegisteredView `json:"views"`
	Hits    []discoverHitItem       `json:"hits"`
	Stats   zeroModelStats          `json:"stats"`
}

type citationsResolveRequest struct {
	viewOwner
	ChunkIDs       []string      `json:"chunkIds,omitempty"`
	RecordIDs      []string      `json:"recordIds,omitempty"`
	Revision       string        `json:"revision,omitempty"`
	Scope          hzstore.Scope `json:"scope,omitempty"`
	ExpandContext  bool          `json:"expandContext,omitempty"`
	NeighborChunks int           `json:"neighborChunks,omitempty"`
	MaxExpandChars int           `json:"maxExpandChars,omitempty"`
}

type resolvedCitationItem struct {
	ChunkID           string   `json:"chunkId"`
	RecordID          string   `json:"recordId"`
	Hash              string   `json:"hash"`
	OriginRecordID    string   `json:"originRecordId,omitempty"`
	Version           int      `json:"version,omitempty"`
	SourceID          string   `json:"sourceId,omitempty"`
	SourceRecordID    string   `json:"sourceRecordId,omitempty"`
	Role              string   `json:"role,omitempty"`
	Heading           string   `json:"heading,omitempty"`
	Anchor            string   `json:"anchor,omitempty"`
	Title             string   `json:"title,omitempty"`
	Locator           string   `json:"locator,omitempty"`
	StartByte         int      `json:"startByte"`
	EndByte           int      `json:"endByte"`
	Snippet           string   `json:"snippet"`
	ExpandedContent   string   `json:"expandedContent,omitempty"`
	ExpandedRecordIDs []string `json:"expandedRecordIds,omitempty"`
	ExpandedChunks    int      `json:"expandedChunks,omitempty"`
	Truncated         bool     `json:"truncated,omitempty"`
	Live              bool     `json:"live"`
	Replaced          bool     `json:"replaced"`
}

type citationsResolveResponse struct {
	Citations []resolvedCitationItem `json:"citations"`
	Stats     zeroModelStats         `json:"stats"`
}

func decodeSmallJSON(w http.ResponseWriter, r *http.Request, out any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil || d.Decode(new(any)) != io.EOF {
		viewError(w, hzview.ErrViewInvalid)
		return false
	}
	return true
}

func truncateSnippetRunes(text string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	var b strings.Builder
	count := 0
	for _, r := range text {
		if count >= limit {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

func (s *Server) acquireReadOnlyUser(w http.ResponseWriter, r *http.Request, owner viewOwner) (context.Context, context.CancelFunc, *userEntry, bool) {
	admin, _ := r.Context().Value(viewAdminKey{}).(bool)
	if owner.Key != "" && (!admin || !isUserKey(owner.Key) || owner.UserID != "") ||
		owner.Key == "" && (strings.TrimSpace(owner.UserID) == "" || len(owner.UserID) > 512) {
		viewError(w, hzview.ErrViewInvalid)
		return nil, nil, nil, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	var (
		user *userEntry
		err  error
	)
	if owner.Key != "" {
		user, err = s.users.acquireKey(ctx, owner.Key, false)
	} else {
		user, err = s.users.acquire(ctx, owner.UserID, false)
	}
	if err != nil {
		cancel()
		viewError(w, err)
		return nil, nil, nil, false
	}
	return ctx, cancel, user, true
}

func (s *Server) serveWorkspaceDiscover(w http.ResponseWriter, r *http.Request) {
	var req workspaceDiscoverRequest
	if !decodeSmallJSON(w, r, &req) {
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	if req.Limit < 0 || req.Limit > 1000 || len(req.Query) > 16384 {
		viewError(w, hzview.ErrViewInvalid)
		return
	}
	limit := req.Limit
	if limit == 0 {
		limit = 20
	}
	ctx, cancel, user, ok := s.acquireReadOnlyUser(w, r, req.viewOwner)
	if !ok {
		return
	}
	defer cancel()
	if user == nil {
		writeJSON(w, http.StatusOK, workspaceDiscoverResponse{
			Sources: []discoverSourceItem{},
			Views:   []hzview.RegisteredView{},
			Hits:    []discoverHitItem{},
			Stats:   zeroModelStats{ModelCalls: 0},
		})
		return
	}
	defer s.users.release(user)

	qLower := strings.ToLower(strings.TrimSpace(req.Query))
	maskOn := s.currentSafetyMask()

	if len(req.Scope.SourceIDs) > 0 {
		if err := user.store.CheckSourcesExist(ctx, req.Scope.SourceIDs); err != nil {
			viewError(w, err)
			return
		}
	}

	srcList, err := user.store.ListSources(ctx, user.agent.Overlay())
	if err != nil {
		viewError(w, err)
		return
	}
	scopeSet := map[string]bool{}
	for _, id := range req.Scope.SourceIDs {
		scopeSet[id] = true
	}

	outSources := []discoverSourceItem{}
	for _, src := range srcList.Sources {
		if len(outSources) >= limit {
			continue
		}
		if len(scopeSet) > 0 && !scopeSet[src.ID] {
			continue
		}
		docs, dErr := user.store.ListSourceDocumentsPage(ctx, src.ID, "", 50)
		var recSummaries []discoverRecordSummary
		recMatched := false
		if dErr == nil {
			for _, d := range docs.Documents {
				title := d.Title
				if maskOn {
					title, _ = safety.Mask(title)
				}
				if qLower == "" || strings.Contains(strings.ToLower(d.ID), qLower) ||
					strings.Contains(strings.ToLower(title), qLower) ||
					strings.Contains(strings.ToLower(d.Locator), qLower) {
					recMatched = true
					recSummaries = append(recSummaries, discoverRecordSummary{
						ID:        d.ID,
						Role:      d.Role,
						Title:     title,
						Locator:   d.Locator,
						Version:   d.Version,
						UpdatedAt: d.UpdatedAt,
					})
				}
			}
		}
		srcMatched := qLower == "" ||
			strings.Contains(strings.ToLower(src.ID), qLower) ||
			strings.Contains(strings.ToLower(src.Name), qLower) ||
			recMatched
		if srcMatched && len(outSources) < limit {
			outSources = append(outSources, discoverSourceItem{
				v1SourceResponse: toV1Source(src),
				Records:          recSummaries,
			})
		}
	}

	outViews := []hzview.RegisteredView{}
	views, err := user.openViews(s.users.dir(user.key), false)
	if err != nil {
		viewError(w, err)
		return
	}
	if views != nil {
		vList, err := views.List(ctx, hzview.ListViewsRequest{
			AllScopes:             req.Scope.WorkspaceID == nil && req.Scope.SessionID == nil && len(req.Scope.SourceIDs) == 0,
			Scope:                 req.Scope,
			EnrichProductMetadata: true,
			Limit:                 min(max(limit, 50), 100),
		})
		if err != nil {
			viewError(w, err)
			return
		}
		for _, v := range vList.Views {
			if qLower == "" ||
				strings.Contains(strings.ToLower(v.ID), qLower) ||
				strings.Contains(strings.ToLower(v.Task), qLower) {
				outViews = append(outViews, v)
				if len(outViews) >= limit {
					break
				}
			}
		}
	}

	outHits := []discoverHitItem{}
	if strings.TrimSpace(req.Query) != "" {
		rawQ, _ := json.Marshal(strings.TrimSpace(req.Query))
		qRes, err := user.store.Query(ctx, hzstore.QueryRequest{
			Scope: req.Scope,
			Input: map[string]json.RawMessage{
				"query": rawQ,
				"match": json.RawMessage(`"bm25"`),
			},
			Embedding:      nil,
			CandidateLimit: limit,
		})
		if err != nil {
			viewError(w, err)
			return
		}
		hitIDs := qRes.IDs
		if len(hitIDs) == 0 {
			subRes, subErr := user.store.Query(ctx, hzstore.QueryRequest{
				Scope: req.Scope,
				Input: map[string]json.RawMessage{
					"query": rawQ,
				},
				Embedding:      nil,
				CandidateLimit: limit,
			})
			if subErr == nil && len(subRes.IDs) > 0 {
				hitIDs = subRes.IDs
			}
		}
		if len(hitIDs) > limit {
			hitIDs = hitIDs[:limit]
		}
		if len(hitIDs) > 0 {
			originsMap, err := hzstore.LoadCitationOrigins(ctx, user.store, "", hitIDs)
			if err != nil {
				viewError(w, err)
				return
			}
			snap, err := user.store.Get(ctx, hzstore.GetRequest{IDs: hitIDs})
			if err != nil {
				viewError(w, err)
				return
			}
			snippetByID := make(map[string]string, len(snap.Records))
			for _, raw := range snap.Records {
				var rec struct {
					ID      string `json:"id"`
					Content string `json:"content"`
				}
				if json.Unmarshal([]byte(raw), &rec) == nil && rec.ID != "" {
					snippetByID[rec.ID] = rec.Content
				}
			}
			for _, id := range hitIDs {
				metaList := originsMap[id]
				if len(metaList) == 0 {
					continue
				}
				snippet := truncateSnippetRunes(snippetByID[id], 500)
				if maskOn {
					snippet, _ = safety.Mask(snippet)
				}
				for _, meta := range metaList {
					title := meta.Title
					if maskOn {
						title, _ = safety.Mask(title)
					}
					outHits = append(outHits, discoverHitItem{
						RecordID:       meta.ID,
						Hash:           meta.Hash,
						OriginRecordID: meta.OriginRecordID,
						SourceID:       meta.SourceID,
						SourceRecordID: meta.DocumentID,
						Role:           meta.Role,
						Title:          title,
						Locator:        meta.Locator,
						StartByte:      meta.Start,
						EndByte:        meta.End,
						Snippet:        snippet,
					})
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, workspaceDiscoverResponse{
		Sources: outSources,
		Views:   outViews,
		Hits:    outHits,
		Stats:   zeroModelStats{ModelCalls: 0},
	})
}

func (s *Server) serveCitationsResolve(w http.ResponseWriter, r *http.Request) {
	var req citationsResolveRequest
	if !decodeSmallJSON(w, r, &req) {
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	rawIDs := make([]string, 0, len(req.ChunkIDs)+len(req.RecordIDs))
	rawIDs = append(rawIDs, req.ChunkIDs...)
	rawIDs = append(rawIDs, req.RecordIDs...)
	if len(rawIDs) > 2000 {
		viewError(w, hzview.ErrViewInvalid)
		return
	}
	seen := map[string]bool{}
	uniqueIDs := make([]string, 0, len(rawIDs))
	for _, id := range rawIDs {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			uniqueIDs = append(uniqueIDs, id)
		}
	}
	ctx, cancel, user, ok := s.acquireReadOnlyUser(w, r, req.viewOwner)
	if !ok {
		return
	}
	defer cancel()
	if user == nil {
		writeJSON(w, http.StatusOK, citationsResolveResponse{
			Citations: []resolvedCitationItem{},
			Stats:     zeroModelStats{ModelCalls: 0},
		})
		return
	}
	defer s.users.release(user)

	if len(req.Scope.SourceIDs) > 0 {
		if err := user.store.CheckSourcesExist(ctx, req.Scope.SourceIDs); err != nil {
			viewError(w, err)
			return
		}
	}
	if len(uniqueIDs) == 0 {
		writeJSON(w, http.StatusOK, citationsResolveResponse{
			Citations: []resolvedCitationItem{},
			Stats:     zeroModelStats{ModelCalls: 0},
		})
		return
	}

	hasScopeFilter := req.Scope.WorkspaceID != nil || req.Scope.SessionID != nil || len(req.Scope.SourceIDs) > 0
	allowedIDs := map[string]bool{}
	if hasScopeFilter {
		filtered, err := user.store.FilterIDsByScope(ctx, req.Revision, req.Scope, uniqueIDs)
		if err != nil {
			viewError(w, err)
			return
		}
		for _, id := range filtered {
			allowedIDs[id] = true
		}
	}

	revOrigins, err := hzstore.LoadCitationOrigins(ctx, user.store, req.Revision, uniqueIDs)
	if err != nil {
		viewError(w, err)
		return
	}
	checkLiveIDs := make([]string, 0, len(uniqueIDs)*2)
	checkSeen := map[string]bool{}
	for _, id := range uniqueIDs {
		if !checkSeen[id] {
			checkSeen[id] = true
			checkLiveIDs = append(checkLiveIDs, id)
		}
		for _, meta := range revOrigins[id] {
			if meta.OriginRecordID != "" && !checkSeen[meta.OriginRecordID] {
				checkSeen[meta.OriginRecordID] = true
				checkLiveIDs = append(checkLiveIDs, meta.OriginRecordID)
			}
		}
	}
	liveMeta, err := hzstore.LoadCitationMetadata(ctx, user.store, "", checkLiveIDs)
	if err != nil {
		viewError(w, err)
		return
	}
	replacedMap := make(map[string]bool, len(checkLiveIDs))
	for start := 0; start < len(checkLiveIDs); start += 200 {
		sub := checkLiveIDs[start:min(start+200, len(checkLiveIDs))]
		part, rErr := user.store.ReplacedIDs(ctx, "", sub)
		if rErr != nil {
			viewError(w, rErr)
			return
		}
		for k, v := range part {
			if v {
				replacedMap[k] = true
			}
		}
	}
	snap, err := user.store.Get(ctx, hzstore.GetRequest{Revision: req.Revision, IDs: uniqueIDs})
	if err != nil {
		viewError(w, err)
		return
	}
	type rawRecInfo struct {
		Content string `json:"content"`
		Version int    `json:"version"`
	}
	recInfoByID := make(map[string]rawRecInfo, len(snap.Records))
	for _, raw := range snap.Records {
		var rec struct {
			ID      string `json:"id"`
			Content string `json:"content"`
			Version int    `json:"version"`
		}
		if json.Unmarshal([]byte(raw), &rec) == nil && rec.ID != "" {
			recInfoByID[rec.ID] = rawRecInfo{Content: rec.Content, Version: rec.Version}
		}
	}

	maskOn := s.currentSafetyMask()
	maxExpand := req.MaxExpandChars
	if maxExpand <= 0 {
		maxExpand = 16000
	}
	if maxExpand > 64000 {
		maxExpand = 64000
	}
	neighborChunks := req.NeighborChunks
	if neighborChunks < 0 {
		neighborChunks = 0
	}
	if neighborChunks > 32 {
		neighborChunks = 32
	}

	type docCacheKey struct{ sourceID, docID string }
	docCache := map[docCacheKey]hzstore.SourceDocument{}
	docMissing := map[docCacheKey]bool{}

	expandDocContext := func(meta hzstore.CitationMetadata, fallbackSnippet string) (string, []string, int, bool) {
		if meta.SourceID == "" || meta.DocumentID == "" {
			return fallbackSnippet, []string{meta.ID}, 1, false
		}
		dk := docCacheKey{sourceID: meta.SourceID, docID: meta.DocumentID}
		if docMissing[dk] {
			return fallbackSnippet, []string{meta.ID}, 1, false
		}
		doc, ok := docCache[dk]
		if !ok {
			loaded, dErr := user.store.GetSourceDocumentAt(ctx, req.Revision, meta.SourceID, meta.DocumentID)
			if dErr != nil || len(loaded.Records) == 0 {
				docMissing[dk] = true
				return fallbackSnippet, []string{meta.ID}, 1, false
			}
			doc = loaded
			docCache[dk] = doc
		}
		anchorIdx := -1
		for i, ref := range doc.Records {
			if ref.ID == meta.ID || (meta.OriginRecordID != "" && ref.ID == meta.OriginRecordID) {
				anchorIdx = i
				break
			}
		}
		start, end := 0, len(doc.Records)
		if anchorIdx >= 0 && neighborChunks > 0 {
			start = max(0, anchorIdx-neighborChunks)
			end = min(len(doc.Records), anchorIdx+neighborChunks+1)
		} else if end > 64 {
			if anchorIdx >= 0 {
				start = max(0, anchorIdx-32)
				end = min(len(doc.Records), start+64)
			} else {
				end = 64
			}
		}
		candIDs := make([]string, 0, end-start)
		for _, ref := range doc.Records[start:end] {
			if ref.ID != "" {
				candIDs = append(candIDs, ref.ID)
			}
		}
		if len(candIDs) == 0 {
			return fallbackSnippet, []string{meta.ID}, 1, false
		}
		authIDs := candIDs
		if hasScopeFilter {
			filtered, qErr := user.store.FilterIDsByScope(ctx, req.Revision, req.Scope, candIDs)
			if qErr != nil {
				return fallbackSnippet, []string{meta.ID}, 1, false
			}
			authIDs = filtered
		}
		if len(authIDs) == 0 {
			return fallbackSnippet, []string{meta.ID}, 1, false
		}
		cSnap, gErr := user.store.Get(ctx, hzstore.GetRequest{Revision: req.Revision, IDs: authIDs})
		if gErr != nil || len(cSnap.Records) == 0 {
			return fallbackSnippet, []string{meta.ID}, 1, false
		}
		contentByID := make(map[string]string, len(cSnap.Records))
		for _, raw := range cSnap.Records {
			var rec struct {
				ID      string `json:"id"`
				Content string `json:"content"`
			}
			if json.Unmarshal([]byte(raw), &rec) == nil && rec.ID != "" {
				contentByID[rec.ID] = rec.Content
			}
		}
		type resolvedChunk struct {
			id    string
			text  string
			runes int
		}
		chunks := make([]resolvedChunk, 0, len(authIDs))
		anchorChunkPos := -1
		for _, id := range authIDs {
			c, exists := contentByID[id]
			if !exists {
				continue
			}
			if maskOn {
				c, _ = safety.Mask(c)
			}
			if anchorChunkPos < 0 && (id == meta.ID || (meta.OriginRecordID != "" && id == meta.OriginRecordID)) {
				anchorChunkPos = len(chunks)
			}
			chunks = append(chunks, resolvedChunk{
				id:    id,
				text:  c,
				runes: utf8.RuneCountInString(c),
			})
		}
		if len(chunks) == 0 {
			return fallbackSnippet, []string{meta.ID}, 1, false
		}
		if anchorChunkPos < 0 {
			anchorChunkPos = 0
		}

		// Always keep the user's clicked anchor chunk first; if the anchor alone exceeds
		// maxExpand, truncate only the anchor and emit only its ID.
		anchor := chunks[anchorChunkPos]
		if anchor.runes > maxExpand {
			return truncateSnippetRunes(anchor.text, maxExpand), []string{anchor.id}, 1, true
		}

		lo, hi := anchorChunkPos, anchorChunkPos
		usedRunes := anchor.runes
		truncated := false
		canLeft, canRight := lo > 0, hi+1 < len(chunks)
		for canLeft || canRight {
			progressed := false
			if canLeft {
				cand := chunks[lo-1]
				if usedRunes+cand.runes <= maxExpand {
					lo--
					usedRunes += cand.runes
					progressed = true
					canLeft = lo > 0
				} else {
					truncated = true
					canLeft = false
				}
			}
			if canRight {
				cand := chunks[hi+1]
				if usedRunes+cand.runes <= maxExpand {
					hi++
					usedRunes += cand.runes
					progressed = true
					canRight = hi+1 < len(chunks)
				} else {
					truncated = true
					canRight = false
				}
			}
			if !progressed {
				break
			}
		}

		var b strings.Builder
		usedIDs := make([]string, 0, hi-lo+1)
		for i := lo; i <= hi; i++ {
			b.WriteString(chunks[i].text)
			usedIDs = append(usedIDs, chunks[i].id)
		}
		return b.String(), usedIDs, len(usedIDs), truncated
	}

	out := make([]resolvedCitationItem, 0, len(uniqueIDs))
	for _, id := range uniqueIDs {
		if hasScopeFilter && !allowedIDs[id] {
			continue
		}
		metaList := revOrigins[id]
		if len(metaList) == 0 {
			continue
		}
		info := recInfoByID[id]
		snippet := info.Content
		if maskOn {
			snippet, _ = safety.Mask(snippet)
		}
		lSelf, hasSelf := liveMeta[id]
		for _, meta := range metaList {
			selfLive := hasSelf && lSelf.Hash == meta.Hash && !replacedMap[id]
			origLive := true
			if meta.OriginRecordID != "" {
				lOrig, hasOrig := liveMeta[meta.OriginRecordID]
				origLive = hasOrig && (meta.OriginHash == "" || lOrig.Hash == meta.OriginHash) && !replacedMap[meta.OriginRecordID]
			}
			isLive := selfLive && origLive
			isReplaced := !isLive
			title := meta.Title
			heading := meta.Heading
			if maskOn {
				title, _ = safety.Mask(title)
				heading, _ = safety.Mask(heading)
			}
			item := resolvedCitationItem{
				ChunkID:        meta.ID,
				RecordID:       meta.ID,
				Hash:           meta.Hash,
				OriginRecordID: meta.OriginRecordID,
				Version:        info.Version,
				SourceID:       meta.SourceID,
				SourceRecordID: meta.DocumentID,
				Role:           meta.Role,
				Heading:        heading,
				Anchor:         meta.Anchor,
				Title:          title,
				Locator:        meta.Locator,
				StartByte:      meta.Start,
				EndByte:        meta.End,
				Snippet:        snippet,
				Live:           isLive,
				Replaced:       isReplaced,
			}
			if req.ExpandContext {
				expText, expIDs, expChunks, expTrunc := expandDocContext(meta, snippet)
				item.ExpandedContent = expText
				item.ExpandedRecordIDs = expIDs
				item.ExpandedChunks = expChunks
				item.Truncated = expTrunc
			}
			out = append(out, item)
		}
	}
	slices.SortStableFunc(out, func(a, b resolvedCitationItem) int {
		return strings.Compare(a.RecordID, b.RecordID)
	})
	writeJSON(w, http.StatusOK, citationsResolveResponse{
		Citations: out,
		Stats:     zeroModelStats{ModelCalls: 0},
	})
}

type workspaceTimelineRequest struct {
	viewOwner
	Scope           hzstore.Scope `json:"scope,omitempty"`
	HydrateRecords  bool          `json:"hydrateRecords,omitempty"`
	SummaryOnly     bool          `json:"summaryOnly,omitempty"`
	Sort            string        `json:"sort,omitempty"`
	Limit           int           `json:"limit,omitempty"`
	DirectivesLimit int           `json:"directivesLimit,omitempty"`
	ThreadIDs       []string      `json:"threadIds,omitempty"`
}

type workspaceTimelineEvidence struct {
	ID        string `json:"id"`
	Session   string `json:"session,omitempty"`
	CreatedAt string `json:"createdAt,omitempty"`
	SourceID  string `json:"sourceId,omitempty"`
	Title     string `json:"title,omitempty"`
	Locator   string `json:"locator,omitempty"`
	Content   string `json:"content"`
}

type workspaceTimelineResponse struct {
	Threads           []memoryThread              `json:"threads"`
	Events            []memoryEvent               `json:"events"`
	Facts             []memoryFact                `json:"facts"`
	Directives        []memoryDirective           `json:"directives"`
	Evidence          []workspaceTimelineEvidence `json:"evidence,omitempty"`
	Watermark         *int64                      `json:"watermark,omitempty"`
	Pending           *inspectPending             `json:"pending,omitempty"`
	RawRevision       string                      `json:"rawRevision,omitempty"`
	TimelineToken     string                      `json:"timelineToken,omitempty"`
	AttachmentVersion int64                       `json:"attachmentVersion,omitempty"`
	TotalThreads      int                         `json:"totalThreads"`
	TotalEvents       int                         `json:"totalEvents"`
	TotalFacts        int                         `json:"totalFacts"`
	TotalDirectives   int                         `json:"totalDirectives"`
	CacheHit          bool                        `json:"cacheHit,omitempty"`
	Stats             zeroModelStats              `json:"stats"`
}

type cachedWorkspaceTimeline struct {
	consolidation  hzconsolidate.Consolidation
	consolidates   bool
	recentThreads  []int
	recentDirs     []int
	threadPosByID  map[string]int
	eventsByThread map[string][]int
	sourceByRecMu  sync.Mutex
	sourceByRec    map[string]string
}

func canonicalScopeCacheKey(scope hzstore.Scope) string {
	norm := hzstore.Scope{
		WorkspaceID: scope.WorkspaceID,
		SessionID:   scope.SessionID,
	}
	if len(scope.SourceIDs) > 0 {
		ids := slices.Clone(scope.SourceIDs)
		slices.Sort(ids)
		norm.SourceIDs = slices.Compact(ids)
	}
	raw, _ := json.Marshal(norm)
	return string(raw)
}

var errTimelineSnapshotBusy = errors.New("timeline snapshot changed concurrently")

func (s *Server) loadCachedWorkspaceTimeline(
	ctx context.Context,
	user *userEntry,
	scope hzstore.Scope,
) (entry *cachedWorkspaceTimeline, rawRev, tlToken string, attVer int64, cacheHit bool, err error) {
	scopeKeyStr := canonicalScopeCacheKey(scope)
	for attempt := 0; attempt < 3; attempt++ {
		rawRev, tlToken, attVer, err = user.store.TimelineCacheSnapshot(ctx, user.agent.Overlay(), scope)
		if err != nil {
			return nil, "", "", 0, false, err
		}
		cacheKey := user.key + "|" + scopeKeyStr + "|" + rawRev + "|" + strconv.FormatInt(attVer, 10) + "|" + tlToken

		s.timelineCacheMu.Lock()
		if s.timelineCache != nil {
			if hit, ok := s.timelineCache[cacheKey]; ok {
				s.timelineCacheMu.Unlock()
				return hit, rawRev, tlToken, attVer, true, nil
			}
		}
		s.timelineCacheMu.Unlock()

		c, consolidates, cErr := user.agent.Consolidated(ctx, scope, pendingIDsMax)
		if cErr != nil {
			return nil, "", "", 0, false, cErr
		}
		if s.onTimelineVerify != nil {
			s.onTimelineVerify()
		}

		// Verify the snapshot tuple did not advance mid-read before publishing into cache
		// or returning a response. Never pair a stale body with newer version tokens.
		rawRev2, tlToken2, attVer2, sErr := user.store.TimelineCacheSnapshot(ctx, user.agent.Overlay(), scope)
		if sErr != nil {
			return nil, "", "", 0, false, sErr
		}
		consistent := rawRev2 == rawRev && tlToken2 == tlToken && attVer2 == attVer
		if !consistent {
			continue
		}

		recentThreads := make([]int, len(c.Threads))
		threadPosByID := make(map[string]int, len(c.Threads))
		for i, t := range c.Threads {
			recentThreads[i] = i
			threadPosByID[t.ID] = i
		}
		slices.SortStableFunc(recentThreads, func(a, b int) int {
			ta, tb := c.Threads[a], c.Threads[b]
			if ta.Last != tb.Last {
				return cmp.Compare(tb.Last, ta.Last)
			}
			if ta.Events != tb.Events {
				return cmp.Compare(tb.Events, ta.Events)
			}
			return cmp.Compare(b, a)
		})

		recentDirs := make([]int, len(c.Directives))
		for i := range c.Directives {
			recentDirs[i] = i
		}
		slices.SortStableFunc(recentDirs, func(a, b int) int {
			da, db := c.Directives[a], c.Directives[b]
			if da.Date != db.Date {
				return cmp.Compare(db.Date, da.Date)
			}
			return cmp.Compare(b, a)
		})

		eventsByThread := make(map[string][]int, len(c.Threads))
		for i, ev := range c.Events {
			eventsByThread[ev.Thread] = append(eventsByThread[ev.Thread], i)
		}

		built := &cachedWorkspaceTimeline{
			consolidation:  c,
			consolidates:   consolidates,
			recentThreads:  recentThreads,
			recentDirs:     recentDirs,
			threadPosByID:  threadPosByID,
			eventsByThread: eventsByThread,
			sourceByRec:    map[string]string{},
		}

		s.timelineCacheMu.Lock()
		if s.timelineCache == nil {
			s.timelineCache = map[string]*cachedWorkspaceTimeline{}
		}
		if _, exists := s.timelineCache[cacheKey]; !exists {
			if len(s.timelineCacheOrder) >= 16 {
				evict := s.timelineCacheOrder[0]
				s.timelineCacheOrder = s.timelineCacheOrder[1:]
				delete(s.timelineCache, evict)
			}
			s.timelineCache[cacheKey] = built
			s.timelineCacheOrder = append(s.timelineCacheOrder, cacheKey)
		}
		s.timelineCacheMu.Unlock()

		return built, rawRev, tlToken, attVer, false, nil
	}
	return nil, "", "", 0, false, errTimelineSnapshotBusy
}

func (s *Server) serveWorkspaceTimeline(w http.ResponseWriter, r *http.Request) {
	var req workspaceTimelineRequest
	if !decodeSmallJSON(w, r, &req) {
		return
	}
	if !s.resolveOwner(w, r, &req.viewOwner) {
		return
	}
	ctx, cancel, user, ok := s.acquireReadOnlyUser(w, r, req.viewOwner)
	if !ok {
		return
	}
	defer cancel()
	if user == nil {
		resp := workspaceTimelineResponse{
			Threads:    []memoryThread{},
			Events:     []memoryEvent{},
			Facts:      []memoryFact{},
			Directives: []memoryDirective{},
			Evidence:   []workspaceTimelineEvidence{},
			Stats:      zeroModelStats{ModelCalls: 0},
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	defer s.users.release(user)

	if len(req.Scope.SourceIDs) > 0 {
		if err := user.store.CheckSourcesExist(ctx, req.Scope.SourceIDs); err != nil {
			viewError(w, err)
			return
		}
	}

	cached, rawRev, tlToken, attVer, cacheHit, err := s.loadCachedWorkspaceTimeline(ctx, user, req.Scope)
	if err != nil {
		if errors.Is(err, errTimelineSnapshotBusy) {
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"code":  "snapshot_busy",
				"error": "Timeline snapshot changed concurrently; please retry",
			})
			return
		}
		viewError(w, err)
		return
	}
	c := cached.consolidation
	consolidates := cached.consolidates

	maskOn := s.currentSafetyMask()
	maskStr := func(val string) string {
		if !maskOn || val == "" {
			return val
		}
		masked, _ := safety.Mask(val)
		return masked
	}

	// Determine selected thread indices according to threadIds / sort / limit.
	var threadIndices []int
	targetedThreads := map[string]bool{}
	if len(req.ThreadIDs) > 0 {
		seenTID := map[string]bool{}
		for _, tid := range req.ThreadIDs {
			tid = strings.TrimSpace(tid)
			if tid == "" || seenTID[tid] {
				continue
			}
			seenTID[tid] = true
			if pos, exists := cached.threadPosByID[tid]; exists {
				threadIndices = append(threadIndices, pos)
				targetedThreads[tid] = true
			}
		}
	} else {
		if strings.EqualFold(strings.TrimSpace(req.Sort), "recent") {
			threadIndices = cached.recentThreads
		} else {
			threadIndices = make([]int, len(c.Threads))
			for i := range c.Threads {
				threadIndices[i] = i
			}
		}
		if req.Limit > 0 && req.Limit < len(threadIndices) {
			threadIndices = threadIndices[:req.Limit]
		}
	}

	threads := make([]memoryThread, 0, len(threadIndices))
	for _, p := range threadIndices {
		t := c.Threads[p]
		threads = append(threads, memoryThread{
			Position: p,
			ID:       t.ID,
			Title:    maskStr(t.Title),
			Events:   t.Events,
			First:    t.First,
			Last:     t.Last,
		})
	}

	seenRecIDs := map[string]bool{}
	linkedRecIDs := []string{}
	noteRecs := func(ids []string) {
		for _, id := range ids {
			if id != "" && !seenRecIDs[id] && len(linkedRecIDs) < 200 {
				seenRecIDs[id] = true
				linkedRecIDs = append(linkedRecIDs, id)
			}
		}
	}

	slicedMode := req.SummaryOnly || len(req.ThreadIDs) > 0 || req.Limit > 0 || req.DirectivesLimit != 0
	events := []memoryEvent{}
	facts := []memoryFact{}
	if !req.SummaryOnly || len(req.ThreadIDs) > 0 {
		if len(req.ThreadIDs) > 0 {
			targetedRecs := map[string]bool{}
			for _, p := range threadIndices {
				tid := c.Threads[p].ID
				for _, ei := range cached.eventsByThread[tid] {
					e := c.Events[ei]
					recs := slices.Clone(e.Records)
					if recs == nil {
						recs = []string{}
					}
					for _, r := range recs {
						targetedRecs[r] = true
					}
					noteRecs(recs)
					events = append(events, memoryEvent{
						Position: ei,
						ID:       e.ID,
						Thread:   maskStr(e.Thread),
						Date:     e.Date,
						Text:     maskStr(e.Text),
						Records:  recs,
						Entities: slices.Clone(e.Entities),
					})
				}
			}
			for p, f := range c.Facts {
				matched := false
				for _, v := range f.Values {
					for _, rid := range v.Records {
						if targetedRecs[rid] {
							matched = true
							break
						}
					}
					if matched {
						break
					}
				}
				if !matched {
					continue
				}
				key := maskStr(f.Key)
				vals := make([]memoryValue, 0, len(f.Values))
				for _, v := range f.Values {
					recs := slices.Clone(v.Records)
					if recs == nil {
						recs = []string{}
					}
					noteRecs(recs)
					mv := memoryValue{
						Value:    maskStr(v.Value),
						Date:     v.Date,
						Records:  recs,
						Conflict: v.Conflict, Withdrawn: v.Withdrawn,
					}
					if v.Supersedes >= 0 {
						sup := v.Supersedes
						mv.Supersedes = &sup
					}
					vals = append(vals, mv)
				}
				facts = append(facts, memoryFact{Position: p, ID: key, Key: key, Values: vals})
			}
		} else if !slicedMode {
			events = make([]memoryEvent, 0, len(c.Events))
			for p, e := range c.Events {
				recs := slices.Clone(e.Records)
				if recs == nil {
					recs = []string{}
				}
				noteRecs(recs)
				events = append(events, memoryEvent{
					Position: p,
					ID:       e.ID,
					Thread:   maskStr(e.Thread),
					Date:     e.Date,
					Text:     maskStr(e.Text),
					Records:  recs,
					Entities: slices.Clone(e.Entities),
				})
			}
			facts = make([]memoryFact, 0, len(c.Facts))
			for p, f := range c.Facts {
				key := maskStr(f.Key)
				vals := make([]memoryValue, 0, len(f.Values))
				for _, v := range f.Values {
					recs := slices.Clone(v.Records)
					if recs == nil {
						recs = []string{}
					}
					noteRecs(recs)
					mv := memoryValue{
						Value:    maskStr(v.Value),
						Date:     v.Date,
						Records:  recs,
						Conflict: v.Conflict, Withdrawn: v.Withdrawn,
					}
					if v.Supersedes >= 0 {
						sup := v.Supersedes
						mv.Supersedes = &sup
					}
					vals = append(vals, mv)
				}
				facts = append(facts, memoryFact{Position: p, ID: key, Key: key, Values: vals})
			}
		}
	}

	// Select directives (with real deduplicated sourceIds & distinctSourceCount).
	var dirIndices []int
	if req.DirectivesLimit >= 0 {
		if strings.EqualFold(strings.TrimSpace(req.Sort), "recent") {
			dirIndices = cached.recentDirs
		} else {
			dirIndices = make([]int, len(c.Directives))
			for i := range c.Directives {
				dirIndices[i] = i
			}
		}
		dCap := req.DirectivesLimit
		if dCap == 0 && (req.SummaryOnly || req.Limit > 0) && len(req.ThreadIDs) == 0 {
			if req.Limit > 0 {
				dCap = req.Limit
			}
		}
		if dCap > 0 && dCap < len(dirIndices) {
			dirIndices = dirIndices[:dCap]
		}
	}

	// Batch-resolve objective distinct source IDs for all returned directive records (cached on entry).
	missingDirRecs := []string{}
	missingSeen := map[string]bool{}
	cached.sourceByRecMu.Lock()
	for _, p := range dirIndices {
		for _, rid := range c.Directives[p].Records {
			if rid == "" || missingSeen[rid] {
				continue
			}
			if _, ok := cached.sourceByRec[rid]; !ok {
				missingSeen[rid] = true
				missingDirRecs = append(missingDirRecs, rid)
			}
		}
	}
	cached.sourceByRecMu.Unlock()
	if len(missingDirRecs) > 0 {
		resolved, rErr := user.store.RecordSourceIDs(ctx, rawRev, missingDirRecs)
		if rErr == nil {
			cached.sourceByRecMu.Lock()
			for _, rid := range missingDirRecs {
				cached.sourceByRec[rid] = resolved[rid]
			}
			cached.sourceByRecMu.Unlock()
		}
	}

	directives := make([]memoryDirective, 0, len(dirIndices))
	cached.sourceByRecMu.Lock()
	for _, p := range dirIndices {
		d := c.Directives[p]
		recs := slices.Clone(d.Records)
		if recs == nil {
			recs = []string{}
		}
		noteRecs(recs)
		srcSet := map[string]bool{}
		var srcList []string
		for _, rid := range recs {
			sid := cached.sourceByRec[rid]
			if sid != "" && !srcSet[sid] {
				srcSet[sid] = true
				srcList = append(srcList, sid)
			}
		}
		slices.Sort(srcList)
		directives = append(directives, memoryDirective{
			Position:            p,
			ID:                  d.ID,
			Date:                d.Date,
			Text:                maskStr(d.Text),
			Records:             recs,
			SourceIDs:           srcList,
			DistinctSourceCount: len(srcList),
		})
	}
	cached.sourceByRecMu.Unlock()

	evidenceOut := []workspaceTimelineEvidence{}
	if req.HydrateRecords && len(linkedRecIDs) > 0 {
		hydrated, hErr := user.agent.Hydrate(ctx, "", req.Scope, linkedRecIDs)
		if hErr == nil && len(hydrated) > 0 {
			originsMap, _ := hzstore.LoadCitationOrigins(ctx, user.store, "", linkedRecIDs)
			for _, ev := range hydrated {
				item := workspaceTimelineEvidence{
					ID:        ev.ID,
					Session:   ev.Source,
					CreatedAt: ev.Date,
					SourceID:  ev.SourceID,
					Content:   maskStr(truncateSnippetRunes(ev.Text, 1600)),
				}
				if origins := originsMap[ev.ID]; len(origins) > 0 {
					if item.SourceID == "" {
						item.SourceID = origins[0].SourceID
					}
					item.Title = maskStr(origins[0].Title)
					item.Locator = origins[0].Locator
				}
				evidenceOut = append(evidenceOut, item)
			}
		}
	}

	resp := workspaceTimelineResponse{
		Threads:           threads,
		Events:            events,
		Facts:             facts,
		Directives:        directives,
		Evidence:          evidenceOut,
		RawRevision:       rawRev,
		TimelineToken:     tlToken,
		AttachmentVersion: attVer,
		TotalThreads:      len(c.Threads),
		TotalEvents:       len(c.Events),
		TotalFacts:        len(c.Facts),
		TotalDirectives:   len(c.Directives),
		CacheHit:          cacheHit,
		Stats:             zeroModelStats{ModelCalls: 0},
	}
	if consolidates {
		wm := c.Watermark
		resp.Watermark = &wm
		resp.Pending = &inspectPending{Count: c.Pending, IDs: c.PendingIDs}
	}
	writeJSON(w, http.StatusOK, resp)
}
