package store

import (
	"context"
	"errors"
	"strings"
)

// ReplacedIDs identifies IDs with more than one stored version at revision.
// Source-linked indexes that retain only IDs cannot prove which version of
// a reused ID a derived sentence describes. At most 200 IDs per call.
func (s *Store) ReplacedIDs(ctx context.Context, hash string, ids []string) (map[string]bool, error) {
	if len(ids) > 200 {
		return nil, errors.New("replacement check exceeds 200 IDs")
	}
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	rev, _, err := revision(ctx, s.readDB(), hash)
	if err != nil {
		return nil, err
	}
	args := []any{rev}
	for _, id := range ids {
		args = append(args, id)
	}
	query := "SELECT id FROM record_versions WHERE rev_from<=? AND id IN (" +
		strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ") GROUP BY id HAVING COUNT(*)>1"
	rows, err := s.readDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
