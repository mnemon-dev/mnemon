package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
)

type Head struct {
	ID            string
	Version       int64
	SourceID      string `json:"sourceId,omitempty"`
	WriteRevision int64
}

func (s *Store) Heads(ctx context.Context, hash string, scope Scope) (string, []Head, error) {
	rev, hash, err := revision(ctx, s.readDB(), hash)
	if err != nil {
		return "", nil, err
	}
	var resolved ResolvedScope
	effScope := scope
	if len(scope.SourceIDs) > 0 && s.hasAttachments.Load() {
		resolved, err = s.ResolveEffectiveScope(ctx, hash, scope)
		if err != nil {
			return "", nil, err
		}
		effScope = resolved.Scope
	}
	docs, err := s.queryRecords(ctx, rev, hash)
	if err != nil {
		return "", nil, err
	}
	heads := make([]Head, 0, len(docs))
	for _, r := range docs {
		if isHead(r, effScope) && (!resolved.HasRestrictions || resolved.AllowsRecord(r)) {
			heads = append(heads, Head{ID: r.ID, Version: r.VersionID, WriteRevision: r.WriteRevision, SourceID: stringValue(r.Data["sourceId"])})
		}
	}
	return hash, heads, nil
}

func (s *Store) readRecords(ctx context.Context, rev int64, hash string, ids []string) (Snapshot, error) {
	out := Snapshot{Revision: hash, Records: []string{}}
	if ids != nil && len(ids) == 0 {
		return out, nil
	}
	query := `SELECT id,record_json FROM record_versions WHERE rev_from<=? AND (rev_to IS NULL OR rev_to>?)`
	args := make([]any, 0, 2+min(500, len(ids)))
	args = append(args, rev, rev)
	var wanted map[string]bool
	if ids != nil {
		wanted = make(map[string]bool, len(ids))
		for _, id := range ids {
			wanted[id] = true
		}
		out.Records = make([]string, 0, len(ids))
	}
	if ids != nil && len(ids) <= 500 {
		query += " AND id IN (" + sqlPlaceholders(len(ids)) + ")"
		for _, id := range ids {
			args = append(args, id)
		}
	}
	query += " ORDER BY seq"
	rows, err := s.readDB().QueryContext(ctx, query, args...)
	if err != nil {
		return Snapshot{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		if err = rows.Scan(&id, &raw); err != nil {
			return Snapshot{}, err
		}
		if ids == nil || wanted[id] {
			out.Records = append(out.Records, raw)
		}
	}
	return out, rows.Err()
}

func (s *Store) queryRecords(ctx context.Context, rev int64, hash string) ([]record, error) {
	current := ""
	var lexicalBuild uint64
	for c := s.cache; c != nil; {
		_, value, err := revision(ctx, s.readDB(), "")
		if err != nil {
			return nil, err
		}
		current = value
		c.mu.Lock()
		lexicalBuild = c.lexicalBuild
		if c.current != current {
			c.current = current
			c.indexes, c.order, c.documents = map[string]*lexicalIndex{}, nil, 0
			c.snapshotHash, c.snapshot = "", nil
			c.clearSelections()
		}
		if c.snapshotHash == hash {
			snapshot := c.snapshot
			c.mu.Unlock()
			return snapshot, nil
		}
		if pending := c.snapshotLoading; pending != nil {
			c.mu.Unlock()
			select {
			case <-pending:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		pending := make(chan struct{})
		c.snapshotLoading = pending
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			c.snapshotLoading = nil
			close(pending)
			c.mu.Unlock()
		}()
		break
	}
	columns, join := "-1", ""
	if s.fts {
		columns = "COALESCE(l.token_count,-1)"
		join = " LEFT JOIN lexical_documents l ON l.version_id=r.rowid"
	}
	rows, err := s.readDB().QueryContext(ctx, `SELECT r.id,r.kind,r.scope,r.workspace_id,r.session_id,r.date,r.state,r.status_json,r.created_at,r.search_text,r.vector_text,r.seq,r.rowid,r.rev_from,CASE WHEN json_type(r.record_json,'$.data.sourceId')='text' THEN json_extract(r.record_json,'$.data.sourceId') END,`+columns+`
FROM record_versions r`+join+` WHERE r.rev_from<=? AND (r.rev_to IS NULL OR r.rev_to>?) ORDER BY r.seq`, rev, rev)
	if err != nil {
		return nil, err
	}
	out := make([]record, 0, 64)
	var quoteScratch [64]byte
	for rows.Next() {
		var r record
		var status, source sql.NullString
		if err = rows.Scan(&r.ID, &r.Kind, &r.Scope, &r.WorkspaceID, &r.SessionID, &r.Date, &r.State, &status, &r.CreatedAt, &r.SearchText, &r.VectorText, &r.Seq, &r.VersionID, &r.WriteRevision, &source, &r.TokenCount); err != nil {
			rows.Close()
			return nil, err
		}
		if status.Valid && source.Valid {
			q := strconv.AppendQuote(quoteScratch[:0], source.String)
			r.Data = map[string]json.RawMessage{
				"status":   json.RawMessage(status.String),
				"sourceId": append([]byte(nil), q...),
			}
		} else if status.Valid {
			r.Data = map[string]json.RawMessage{"status": json.RawMessage(status.String)}
		} else if source.Valid {
			q := strconv.AppendQuote(quoteScratch[:0], source.String)
			r.Data = map[string]json.RawMessage{"sourceId": append([]byte(nil), q...)}
		}
		if s.cache != nil {
			r.SearchLower = lower(r.SearchText)
		}
		out = append(out, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if c := s.cache; c != nil && len(out) <= 500000 {
		prepared := newSelection(out)
		prepared.prefixLimit = min(300000, len(out))
		c.mu.Lock()
		if c.current == current && c.lexicalBuild == lexicalBuild {
			if c.snapshotHash != hash {
				c.clearSelections()
			}
			c.snapshotHash = hash
			c.snapshot = out
			c.allSelection = prepared
		}
		c.mu.Unlock()
	}
	return out, nil
}
