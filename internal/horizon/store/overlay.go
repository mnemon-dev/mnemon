package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"

	"io/fs"
)

type IndexItem struct {
	ID      string      `json:"id"`
	Kind    string      `json:"kind"`
	Title   string      `json:"title"`
	Text    string      `json:"text"`
	Date    string      `json:"date"`
	Records []Reference `json:"records"`
	// SourceRecords retains complete provenance before read-time raw-evidence
	// trimming. It never changes the serialized Search/View delivery. A blank
	// hash is an ID-only dependency, which a persistent snapshot must resolve
	// conservatively before treating it as an exact source version.
	SourceRecords []Reference `json:"-"`
	// Items names the consolidated items a block of a simple read's
	// timelines layer shows, by their Consolidation ids, in the order it
	// shows them. It is never serialized: neither a View nor a stored
	// overlay carries it.
	Items []string `json:"-"`
}

type overlayState struct {
	Revision    string               `json:"revision"`
	Processed   map[string]int64     `json:"processed"`
	Items       []IndexItem          `json:"items"`
	Truncated   bool                 `json:"truncated"`
	Vectors     map[string][]float32 `json:"vectors,omitempty"`
	VectorModel string               `json:"vectorModel,omitempty"`
}

type Overlay struct {
	db       *sql.DB
	readers  *sql.DB
	readonly bool
	borrowed bool
}

func (o *Overlay) readDB() *sql.DB {
	if o.readers != nil {
		return o.readers
	}
	return o.db
}

func OpenOverlay(path string, readonly bool) (*Overlay, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("overlay path must be absolute")
	}
	isUnifiedFile := filepath.Base(path) == HorizonDBName
	if !readonly {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			f.Close()
		} else if !os.IsExist(err) {
			return nil, err
		}
	}
	dsn := overlayDSN(path, readonly)
	if isUnifiedFile {
		dsn = unifiedWriterDSN(path, readonly)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if !readonly {
		if isUnifiedFile {
			_, err = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON;`)
		}
		if err == nil {
			_, err = db.Exec(`CREATE TABLE IF NOT EXISTS overlays(scope TEXT PRIMARY KEY,token TEXT NOT NULL,payload TEXT NOT NULL)`)
		}
		if err == nil {
			_, err = db.Exec(timelinesSchema)
		}
		if err == nil && isUnifiedFile {
			err = migrateOverlaySchema(db)
		}
	} else {
		err = db.Ping()
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	out := &Overlay{db: db, readonly: readonly}
	if isUnifiedFile && !readonly {
		if readers, rErr := sql.Open("sqlite", unifiedReaderDSN(path)); rErr == nil {
			readers.SetMaxOpenConns(4)
			readers.SetMaxIdleConns(4)
			if readers.Ping() == nil {
				out.readers = readers
			} else {
				_ = readers.Close()
			}
		}
	}
	return out, nil
}

// overlayDSN is the DSN of the overlay file at path (SQLiteURI),
// mode=ro for a read-only one.
func overlayDSN(path string, readonly bool) string {
	q := url.Values{}
	q.Set("_pragma", "busy_timeout(10000)")
	if readonly {
		q.Set("mode", "ro")
	}
	return SQLiteURI(path, q)
}

func (o *Overlay) Close() error {
	if o == nil || o.borrowed {
		return nil
	}
	if o.readers != nil {
		_ = o.readers.Close()
		o.readers = nil
	}
	return o.db.Close()
}

func scopeKey(scope Scope) string {
	if len(scope.SourceIDs) > 1 {
		scope.SourceIDs = slices.Clone(scope.SourceIDs)
		slices.Sort(scope.SourceIDs)
		scope.SourceIDs = slices.Compact(scope.SourceIDs)
	}
	raw, _ := json.Marshal(scope)
	return reference("scope", string(raw)).Hash
}

func (o *Overlay) load(ctx context.Context, scope Scope) (overlayState, string, error) {
	state := overlayState{Processed: map[string]int64{}, Items: []IndexItem{}}
	if o == nil {
		return state, "", nil
	}
	var raw, token string
	err := o.readDB().QueryRowContext(ctx, `SELECT token,payload FROM overlays WHERE scope=?`, scopeKey(scope)).Scan(&token, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return state, "", nil
	}
	if err == nil && token != reference("index", raw).Hash {
		err = errors.New("derived index payload digest changed")
	}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &state)
	}
	if err == nil && (len(state.Items) > 420 || len(state.Processed) > 200000 || state.Processed == nil) {
		err = errors.New("derived index exceeds its supported bounds")
	}
	return state, token, err
}

func (o *Overlay) save(ctx context.Context, scope Scope, previous string, state overlayState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	token := reference("index", string(raw)).Hash
	var result sql.Result
	if previous == "" {
		result, err = o.db.ExecContext(ctx, `INSERT OR IGNORE INTO overlays(scope,token,payload) VALUES(?,?,?)`, scopeKey(scope), token, string(raw))
	} else {
		result, err = o.db.ExecContext(ctx, `UPDATE overlays SET token=?,payload=? WHERE scope=? AND token=?`, token, string(raw), scopeKey(scope), previous)
	}
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		err = errors.New("derived index changed concurrently; rerun the bounded consolidation job")
	}
	return err
}


// OpenReaderOverlay opens memory-index.db using quiescent reader rules when present.
func OpenReaderOverlay(path string) (*Overlay, func() error, error) {
	db, unchanged, err := OpenReaderDB(path)
	switch {
	case err == nil:
		return &Overlay{db: db, readonly: true}, unchanged, nil
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil, nil
	default:
		return nil, nil, err
	}
}

// ScopeKey returns the canonical hash key for scope in overlays/timelines tables.
func ScopeKey(scope Scope) string { return scopeKey(scope) }

// ReadOnly reports whether the overlay was opened read-only.
func (o *Overlay) ReadOnly() bool { return o != nil && o.readonly }

