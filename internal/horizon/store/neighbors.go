package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
)

var linkPolicy = IndexPolicy{Version: 1, Relations: true}

func (s *Store) Links(ctx context.Context, revisionHash string, scope Scope, ids []string) (map[string][]Link, error) {
	rev, hash, err := revision(ctx, s.readDB(), revisionHash)
	if err != nil {
		return nil, err
	}
	generation, err := derivedGeneration(ctx, s.readDB())
	if err != nil {
		return nil, err
	}
	all, err := s.queryRecords(ctx, rev, hash)
	if err != nil {
		return nil, err
	}
	policy := linkPolicy
	index, err := s.derived(ctx, rev, hash, all, QueryRequest{Revision: hash, Scope: scope, Input: map[string]json.RawMessage{}, Index: &policy, derived: generation})
	if err != nil {
		return nil, err
	}
	out := make(map[string][]Link, len(ids))
	for _, id := range ids {
		if _, done := out[id]; done {
			continue
		}
		l1 := index.links[id]
		l2 := index.replacements[id]
		if len(l1)+len(l2) == 0 {
			continue
		}
		links := make([]Link, 0, len(l1)+len(l2))
		for _, link := range l1 {
			links = append(links, Link{ID: link.ID, Version: link.Version, Type: link.Type, Weight: link.Weight})
		}
		for _, link := range l2 {
			links = append(links, Link{ID: link.ID, Version: link.Version, Type: link.Type, Weight: link.Weight})
		}
		out[id] = links
	}
	return out, nil
}

type Nearby struct {
	ID     string
	Offset int
}

func (s *Store) Adjacent(ctx context.Context, revisionHash string, scope Scope, ids []string, window int) (map[string][]Nearby, error) {
	if window < 1 {
		return nil, errors.New("adjacent window must be at least 1")
	}
	rev, hash, err := revision(ctx, s.readDB(), revisionHash)
	if err != nil {
		return nil, err
	}
	index, err := s.sessionIndex(ctx, rev, hash, scope)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]Nearby, len(ids))
	for _, id := range ids {
		session, ok := index.key[id]
		if _, done := out[id]; done || !ok {
			continue
		}
		list, at := index.sessions[session], index.position[id]
		near := make([]Nearby, 0, min(window*2, len(list)))
		for distance := 1; distance <= window; distance++ {
			if at-distance >= 0 {
				near = append(near, Nearby{list[at-distance], -distance})
			}
			if at+distance < len(list) {
				near = append(near, Nearby{list[at+distance], distance})
			}
		}
		if len(near) > 0 {
			out[id] = near
		}
	}
	return out, nil
}

type sessions struct {
	key      map[string]string
	sessions map[string][]string
	position map[string]int
}

type sessionCache struct {
	mu      sync.Mutex
	entries map[string]*sessions
	order   []string
	loading map[string]chan struct{}
}

const sessionEntries = 8

func buildSessionScopeCacheKey(hash string, scope Scope) string {
	var b strings.Builder
	b.Grow(len(hash) + 64)
	b.WriteString(hash)
	b.WriteByte(0)
	if scope.WorkspaceID != nil {
		b.WriteByte('1')
		b.WriteString(*scope.WorkspaceID)
	} else {
		b.WriteByte('0')
	}
	b.WriteByte(0)
	if scope.SessionID != nil {
		b.WriteByte('1')
		b.WriteString(*scope.SessionID)
	} else {
		b.WriteByte('0')
	}
	for _, sid := range scope.SourceIDs {
		b.WriteByte(0)
		b.WriteString(sid)
	}
	return b.String()
}

func (s *Store) sessionIndex(ctx context.Context, rev int64, hash string, scope Scope) (*sessions, error) {
	return s.sessionCache.get(ctx, buildSessionScopeCacheKey(hash, scope), func() (*sessions, error) {
		return s.buildSessions(ctx, rev, hash, scope)
	})
}

func (c *sessionCache) get(ctx context.Context, key string, build func() (*sessions, error)) (*sessions, error) {
	for {
		c.mu.Lock()
		if index := c.entries[key]; index != nil {
			c.mu.Unlock()
			return index, nil
		}
		if wait := c.loading[key]; wait != nil {
			c.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		if c.loading == nil {
			c.loading = map[string]chan struct{}{}
		}
		c.loading[key] = done
		c.mu.Unlock()
		return c.built(key, done, build)
	}
}

func (c *sessionCache) built(key string, done chan struct{}, build func() (*sessions, error)) (index *sessions, err error) {
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.loading, key)
		close(done)
		if err != nil || index == nil {
			return
		}
		if c.entries == nil {
			c.entries = map[string]*sessions{}
		}
		for len(c.order) >= sessionEntries {
			delete(c.entries, c.order[0])
			c.order = c.order[1:]
		}
		c.entries[key] = index
		c.order = append(c.order, key)
	}()
	return build()
}

func (s *Store) buildSessions(ctx context.Context, rev int64, hash string, scope Scope) (*sessions, error) {
	s.sessionBuilds.Add(1)
	all, err := s.queryRecords(ctx, rev, hash)
	if err != nil {
		return nil, err
	}
	var sourceSet map[string]bool
	if len(scope.SourceIDs) > 4 {
		sourceSet = make(map[string]bool, len(scope.SourceIDs))
		for _, sid := range scope.SourceIDs {
			sourceSet[sid] = true
		}
	}
	eligible := make([]record, 0, len(all))
	wanted := make(map[string]bool, len(all))
	for _, r := range all {
		if r.State != "active" || r.Kind == "memory-document" || r.Kind == "memory-index" || r.Kind == "memory-source" || !visibleWithSourceSet(r, scope, sourceSet) {
			continue
		}
		eligible = append(eligible, r)
		wanted[r.ID] = true
	}
	index := &sessions{
		key:      make(map[string]string, len(eligible)),
		sessions: map[string][]string{},
		position: make(map[string]int, len(eligible)),
	}
	if len(eligible) == 0 {
		return index, nil
	}
	rows, err := s.readDB().QueryContext(ctx, `SELECT id,
 CASE json_type(record_json,'$.data.session') WHEN 'text' THEN json_extract(record_json,'$.data.session') ELSE '' END,
 CASE json_type(record_json,'$.data.documentID') WHEN 'text' THEN json_extract(record_json,'$.data.documentID') ELSE '' END,
 CASE json_type(record_json,'$.data.eventAt') WHEN 'text' THEN json_extract(record_json,'$.data.eventAt') ELSE '' END
FROM record_versions WHERE rev_from<=? AND (rev_to IS NULL OR rev_to>?) AND state='active' AND kind NOT IN ('memory-document','memory-index','memory-source')`, rev, rev)
	if err != nil {
		return nil, err
	}
	written := make(map[string][3]string, len(eligible))
	for rows.Next() {
		var id, session, document, eventAt string
		if err = rows.Scan(&id, &session, &document, &eventAt); err != nil {
			rows.Close()
			return nil, err
		}
		if wanted[id] {
			written[id] = [3]string{session, document, eventAt}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, r := range eligible {
		fields := written[r.ID]
		if session, ok := sessionOf(r, fields[0], fields[1], fields[2]); ok {
			index.key[r.ID] = session
			index.position[r.ID] = len(index.sessions[session])
			index.sessions[session] = append(index.sessions[session], r.ID)
		}
	}
	return index, nil
}

func writePlaceKey(b *strings.Builder, r record) {
	b.WriteString(r.Scope)
	b.WriteByte(0)
	if r.WorkspaceID != nil {
		b.WriteByte('1')
		b.WriteString(*r.WorkspaceID)
	} else {
		b.WriteByte('0')
	}
	b.WriteByte(0)
	if r.SessionID != nil {
		b.WriteByte('1')
		b.WriteString(*r.SessionID)
	} else {
		b.WriteByte('0')
	}
}

func sessionOf(r record, session, document, eventAt string) (string, bool) {
	if session != "" {
		var b strings.Builder
		b.Grow(len(r.Scope) + len(session) + 32)
		writePlaceKey(&b, r)
		b.WriteString("\x00session\x00")
		b.WriteString(session)
		return b.String(), true
	}
	if document != "" {
		var b strings.Builder
		b.Grow(len(r.Scope) + len(document) + 32)
		writePlaceKey(&b, r)
		b.WriteString("\x00document\x00")
		b.WriteString(document)
		return b.String(), true
	}
	for _, value := range []*string{&eventAt, r.Date} {
		if value == nil || *value == "" {
			continue
		}
		if at, err := parseTime(*value); err == nil {
			var b strings.Builder
			b.Grow(len(r.Scope) + 32)
			writePlaceKey(&b, r)
			b.WriteString("\x00day\x00")
			b.WriteString(at.Format("2006-01-02"))
			return b.String(), true
		}
	}
	return "", false
}
