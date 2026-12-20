package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// The timelines state lives in memory-index.db beside the v1 overlays, one
// row per scope, written whole. Like the overlays, a write names the token of
// the state it read and fails if another writer got there first.
const timelinesSchema = `CREATE TABLE IF NOT EXISTS timelines(scope TEXT PRIMARY KEY,token TEXT NOT NULL,payload TEXT NOT NULL)`

// loadTimelines returns the scope's state and its token; a scope never
// written, or a readonly database from before the table, gives the empty
// state and token "".
func (o *Overlay) LoadTimelines(ctx context.Context, scope Scope) (TimelineState, string, error) {
	// Source selection narrows reads of one shared organizer; it does not
	// create a separate semantic index for each task's source combination.
	scope.SourceIDs = nil
	state := EmptyTimelineState()
	if o == nil {
		return state, "", nil
	}
	raw, token, found, err := o.TimelinesPayload(ctx, scope)
	if err == nil && found {
		if err = json.Unmarshal([]byte(raw), &state); err == nil {
			if err = o.adoptProjectionIDs(ctx, scope, token, &state.Memory); err == nil {
				err = state.Normalize()
			}
		}
	}
	return state, token, err
}

// timelinesPayload reads the scope's stored state and its token, its digest
// checked; found is false for a scope never written, or a readonly database
// from before the table.
func (o *Overlay) TimelinesPayload(ctx context.Context, scope Scope) (raw, token string, found bool, err error) {
	scope.SourceIDs = nil // Task source filters share the organizer's stored state.
	err = o.readDB().QueryRowContext(ctx, `SELECT token,payload FROM timelines WHERE scope=?`, scopeKey(scope)).Scan(&token, &raw)
	if errors.Is(err, sql.ErrNoRows) || err != nil && o.readonly && strings.Contains(err.Error(), "no such table") {
		return "", "", false, nil
	}
	if err == nil && token != reference("timelines", raw).Hash {
		err = errors.New("timelines payload digest changed")
	}
	return raw, token, err == nil, err
}

// LoadTimelineToken reads only the digest token of the scope's stored timeline
// without fetching or decoding the timeline JSON payload.
func (o *Overlay) LoadTimelineToken(ctx context.Context, scope Scope) (string, error) {
	if o == nil {
		return "", nil
	}
	scope.SourceIDs = nil
	var token string
	err := o.readDB().QueryRowContext(ctx, `SELECT token FROM timelines WHERE scope=?`, scopeKey(scope)).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && o.readonly && strings.Contains(err.Error(), "no such table")) {
		return "", nil
	}
	return token, err
}

// loadProgress returns the watermark of the scope's state and how many
// records it holds back (Pending), as loadTimelines would give them, checking
// the state as loadTimelines does (its digest and format) but decoding no
// more of it: neither its memory nor a held-back record's text. A scope never
// written gives 0 and 0.
func (o *Overlay) LoadProgress(ctx context.Context, scope Scope) (watermark int64, held int, err error) {
	if o == nil {
		return 0, 0, nil
	}
	raw, _, found, err := o.TimelinesPayload(ctx, scope)
	if err != nil || !found {
		return 0, 0, err
	}
	var head struct {
		Format    string     `json:"format"`
		Watermark int64      `json:"watermark"`
		Pending   []struct{} `json:"pending"`
	}
	if err := json.Unmarshal([]byte(raw), &head); err != nil {
		return 0, 0, err
	}
	if head.Format != TimelineFormat {
		return 0, 0, fmt.Errorf("unsupported timelines format %q", head.Format)
	}
	return head.Watermark, len(head.Pending), nil
}

// saveTimelines replaces the state read with token previous ("" for none)
// and returns the new token.
func (o *Overlay) SaveTimelines(ctx context.Context, scope Scope, previous string, state TimelineState) (string, error) {
	scope.SourceIDs = nil
	raw, err := marshalTimeline(scope, previous, &state)
	if err != nil {
		return "", err
	}
	token := reference("timelines", string(raw)).Hash
	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	var result sql.Result
	if previous == "" {
		result, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO timelines(scope,token,payload) VALUES(?,?,?)`, scopeKey(scope), token, string(raw))
	} else {
		result, err = tx.ExecContext(ctx, `UPDATE timelines SET token=?,payload=? WHERE scope=? AND token=?`, token, string(raw), scopeKey(scope), previous)
	}
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		err = errors.New("timelines state changed concurrently; rerun the consolidation job")
	}
	if err != nil {
		return "", err
	}
	if err := projectTimelineToHzInTx(ctx, tx, scope, state); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	_, _ = o.db.ExecContext(context.WithoutCancel(ctx), `PRAGMA wal_checkpoint(PASSIVE)`)
	return token, nil
}

// SaveTimelinesAndEnqueueBackfills commits the conservative timeline update and
// any pending link backfill outbox records together. On unified horizon.db both
// writes execute in one short SQLite transaction so an enqueue failure rolls
// back the fold cleanly. On legacy split DBs the idempotent outbox rows are
// written first and any error aborts before advancing the timeline watermark.
func (o *Overlay) SaveTimelinesAndEnqueueBackfills(
	ctx context.Context,
	st *Store,
	scope Scope,
	previous string,
	state TimelineState,
	backfills []LinkBackfillRecord,
) (string, error) {
	if o == nil {
		return "", errors.New("timelines overlay is nil")
	}
	if len(backfills) == 0 || st == nil || st.ReadOnly() {
		return o.SaveTimelines(ctx, scope, previous, state)
	}
	scope.SourceIDs = nil
	raw, err := marshalTimeline(scope, previous, &state)
	if err != nil {
		return "", err
	}
	token := reference("timelines", string(raw)).Hash

	wdb, _, aErr := st.AuxDB(true)
	if aErr != nil {
		return "", aErr
	}
	if wdb != nil && wdb == o.db {
		if err := st.ensureExtractionsReady(ctx, wdb); err != nil {
			return "", err
		}
		tx, err := o.db.BeginTx(ctx, nil)
		if err != nil {
			return "", err
		}
		defer func() { _ = tx.Rollback() }()

		var result sql.Result
		if previous == "" {
			result, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO timelines(scope,token,payload) VALUES(?,?,?)`, scopeKey(scope), token, string(raw))
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE timelines SET token=?,payload=? WHERE scope=? AND token=?`, token, string(raw), scopeKey(scope), previous)
		}
		if err != nil {
			return "", err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return "", err
		}
		if n != 1 {
			return "", errors.New("timelines state changed concurrently; rerun the consolidation job")
		}
		if err := projectTimelineToHzInTx(ctx, tx, scope, state); err != nil {
			return "", err
		}
		for _, bf := range backfills {
			if err := enqueueLinkBackfillExec(ctx, tx, scope, bf); err != nil {
				return "", err
			}
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		_, _ = o.db.ExecContext(context.WithoutCancel(ctx), `PRAGMA wal_checkpoint(PASSIVE)`)
		return token, nil
	}
	return "", errors.New("CompleteLayeredFoldTx requires unified horizon.db")
}

// SaveTimelinesAndVerifyBackfills saves the updated timeline state (when saveTimeline
// is true) and marks verifiedKeys in horizon_link_backfills for scope as verified.
// When the overlay and store share the same unified horizon.db writer handle, both
// updates commit atomically inside one short SQLite transaction guarded by timeline
// token CAS and status='pending' so concurrent workers can only accept once.
func (o *Overlay) SaveTimelinesAndVerifyBackfills(
	ctx context.Context,
	st *Store,
	scope Scope,
	previous string,
	state TimelineState,
	saveTimeline bool,
	verifiedKeys []string,
) (string, error) {
	if o == nil {
		return "", errors.New("timelines overlay is nil")
	}
	scope.SourceIDs = nil

	var (
		raw   []byte
		token string
		err   error
	)
	if saveTimeline {
		raw, err = marshalTimeline(scope, previous, &state)
		if err != nil {
			return "", err
		}
		token = reference("timelines", string(raw)).Hash
	} else {
		token = previous
	}

	// Unified horizon.db path: verify CAS + commit timelines update + mark pending backfills verified in one transaction.
	if st != nil && !st.ReadOnly() && len(verifiedKeys) > 0 {
		wdb, _, aErr := st.AuxDB(true)
		if aErr != nil {
			return "", aErr
		}
		if wdb != nil && wdb == o.db {
			if err := st.ensureExtractionsReady(ctx, wdb); err != nil {
				return "", err
			}
			tx, err := o.db.BeginTx(ctx, nil)
			if err != nil {
				return "", err
			}
			defer func() { _ = tx.Rollback() }()

			if saveTimeline {
				var result sql.Result
				if previous == "" {
					result, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO timelines(scope,token,payload) VALUES(?,?,?)`, scopeKey(scope), token, string(raw))
				} else {
					result, err = tx.ExecContext(ctx, `UPDATE timelines SET token=?,payload=? WHERE scope=? AND token=?`, token, string(raw), scopeKey(scope), previous)
				}
				if err != nil {
					return "", err
				}
				n, err := result.RowsAffected()
				if err != nil {
					return "", err
				}
				if n != 1 {
					return "", ErrBackfillConcurrentConflict
				}
				if err := projectTimelineToHzInTx(ctx, tx, scope, state); err != nil {
					return "", err
				}
			} else if previous != "" {
				var curTok string
				if qErr := tx.QueryRowContext(ctx, `SELECT token FROM timelines WHERE scope=?`, scopeKey(scope)).Scan(&curTok); qErr != nil || curTok != previous {
					return "", ErrBackfillConcurrentConflict
				}
			}
			updated, err := markLinkBackfillsVerifiedForScopeExec(ctx, tx, scope, verifiedKeys)
			if err != nil {
				return "", err
			}
			if updated == 0 {
				return "", ErrBackfillConcurrentConflict
			}
			if err := tx.Commit(); err != nil {
				return "", err
			}
			_, _ = o.db.ExecContext(context.WithoutCancel(ctx), `PRAGMA wal_checkpoint(PASSIVE)`)
			return token, nil
		}
	}

	// Non-unified or timeline-only / verify-only fallback: strictly save timeline first.
	if saveTimeline {
		token, err = o.SaveTimelines(ctx, scope, previous, state)
		if err != nil {
			return "", err
		}
	}
	if st != nil && len(verifiedKeys) > 0 {
		if _, err := st.MarkLinkBackfillsVerifiedForScope(ctx, scope, verifiedKeys); err != nil {
			return token, err
		}
	}
	return token, nil
}
