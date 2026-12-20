package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
)

const (
	HorizonDBName       = "horizon.db"
	RecordsDBName       = "records.db"
	OverlayDBName       = "memory-index.db"
	AltOverlayDBName    = "memory-agent.db"
	ViewsDBName         = "memory-views.db"
	StorageManifestName = "horizon-storage.json"

	LayoutUnified = "unified"
	LayoutSplit   = "split"
)

const (
	viewsTableSchema = `CREATE TABLE IF NOT EXISTS views(id TEXT PRIMARY KEY, scope TEXT NOT NULL, token TEXT NOT NULL, payload TEXT NOT NULL);`

	operationsTableSchema = `
CREATE TABLE IF NOT EXISTS operations(
 op_id TEXT PRIMARY KEY,
 target_kind TEXT NOT NULL,
 target_id TEXT NOT NULL,
 request_digest TEXT NOT NULL,
 state TEXT NOT NULL,
 result_version TEXT NOT NULL DEFAULT '',
 result_json TEXT NOT NULL DEFAULT '',
 settled_watermarks_json TEXT NOT NULL DEFAULT '{}',
 error TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS operations_target_idx ON operations(target_kind, target_id, updated_at DESC);
CREATE TABLE IF NOT EXISTS ops_steps(
 op_id TEXT NOT NULL,
 step_index INTEGER NOT NULL,
 step_kind TEXT NOT NULL,
 state TEXT NOT NULL,
 reserved_cost REAL NOT NULL DEFAULT 0,
 settled_cost REAL NOT NULL DEFAULT 0,
 currency TEXT NOT NULL DEFAULT '',
 budget_hold_id TEXT NOT NULL DEFAULT '',
 watermark TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL,
 PRIMARY KEY(op_id, step_index),
 FOREIGN KEY(op_id) REFERENCES operations(op_id) ON DELETE CASCADE
);`
)

// StorageManifest records the active layout and ordered business schema
// version of a tenant directory after migration or rollback-export.
type StorageManifest struct {
	Version       int    `json:"version"`
	SchemaVersion int    `json:"schemaVersion,omitempty"`
	Layout        string `json:"layout"`
	OverlayFile   string `json:"overlayFile,omitempty"`
	MigratedAt    string `json:"migratedAt,omitempty"`
	RolledBackAt  string `json:"rolledBackAt,omitempty"`
}

func readStorageManifest(dir string) (StorageManifest, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, StorageManifestName))
	if errors.Is(err, fs.ErrNotExist) {
		return StorageManifest{}, false, nil
	}
	if err != nil {
		return StorageManifest{}, false, err
	}
	var m StorageManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return StorageManifest{}, false, err
	}
	return m, true, nil
}

func writeStorageManifest(dir string, m StorageManifest) error {
	m.Version = 1
	if m.SchemaVersion == 0 {
		m.SchemaVersion = CurrentBusinessSchemaVersion
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, StorageManifestName+".tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, StorageManifestName))
}

// IsUnifiedDir reports whether directory actively uses unified horizon.db.
func IsUnifiedDir(directory string) bool {
	if m, ok, err := readStorageManifest(directory); err == nil && ok {
		if m.Layout == LayoutSplit {
			return false
		}
		if m.Layout == LayoutUnified {
			return exists(filepath.Join(directory, HorizonDBName))
		}
	}
	return exists(filepath.Join(directory, HorizonDBName))
}

// TenantExists reports whether directory holds an initialized tenant store
// in either unified (horizon.db) or 3-DB (records.db) layout.
func TenantExists(directory string) bool {
	return IsUnifiedDir(directory) || exists(filepath.Join(directory, RecordsDBName))
}

// ViewsExist reports whether directory holds saved views / aux state.
func ViewsExist(directory string) bool {
	return IsUnifiedDir(directory) || exists(filepath.Join(directory, ViewsDBName))
}

// OverlayExists reports whether directory holds an active overlay/timelines database.
func OverlayExists(directory string) bool {
	return IsUnifiedDir(directory) || exists(OverlayPath(directory))
}

// OverlayPath resolves the active overlay/timelines SQLite file in directory.
func OverlayPath(directory string) string {
	if IsUnifiedDir(directory) {
		return filepath.Join(directory, HorizonDBName)
	}
	if exists(filepath.Join(directory, OverlayDBName)) {
		return filepath.Join(directory, OverlayDBName)
	}
	if exists(filepath.Join(directory, AltOverlayDBName)) {
		return filepath.Join(directory, AltOverlayDBName)
	}
	if m, ok, err := readStorageManifest(directory); err == nil && ok && m.OverlayFile != "" {
		return filepath.Join(directory, m.OverlayFile)
	}
	return filepath.Join(directory, OverlayDBName)
}

func unifiedWriterDSN(path string, readonly bool) string {
	q := url.Values{}
	q.Set("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Set("_txlock", "immediate")
	if readonly {
		q.Set("mode", "ro")
	}
	return SQLiteURI(path, q)
}

func unifiedReaderDSN(path string) string {
	q := url.Values{}
	q.Set("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "query_only(ON)")
	q.Add("_pragma", "cache_size(-1000)")
	q.Set("mode", "ro")
	return SQLiteURI(path, q)
}

// ErrLegacySplitStore indicates that a tenant directory still holds unmigrated
// legacy 3-DB files (records.db) instead of unified horizon.db.
var ErrLegacySplitStore = errors.New("legacy 3-DB tenant store requires offline migration; run 'mnemon-horizon storage migrate'")

// OpenTenant opens or creates the tenant's unified single-file horizon.db store,
// refusing unmigrated legacy 3-DB directories at runtime.
func OpenTenant(directory string, readonly bool) (*Store, error) {
	if IsUnifiedDir(directory) {
		return OpenUnified(directory, readonly)
	}
	if exists(filepath.Join(directory, RecordsDBName)) {
		return nil, fmt.Errorf("%w: %s", ErrLegacySplitStore, directory)
	}
	return OpenUnified(directory, readonly)
}

// OpenUnified opens or creates unified single-tenant <directory>/horizon.db
// hosting all 5 tenant domains in SQLite WAL mode.
func OpenUnified(directory string, readonly bool) (*Store, error) {
	absDir, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if !readonly {
		if err := os.MkdirAll(absDir, 0o700); err != nil {
			return nil, err
		}
		path := filepath.Join(absDir, HorizonDBName)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
		} else if !os.IsExist(err) {
			return nil, err
		}
	}
	path := filepath.Join(absDir, HorizonDBName)
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	if readonly {
		q.Set("mode", "ro")
	} else {
		q.Set("_txlock", "immediate")
	}
	db, err := sql.Open("sqlite", SQLiteURI(path, q))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, dir: absDir, path: path, readonly: readonly, unified: true}
	if err = db.Ping(); err == nil && !readonly {
		err = s.initializeUnified()
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	var tables int
	if err = db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name IN ('lexical_documents','lexical_terms')").Scan(&tables); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.fts = tables == 2

	if !readonly {
		readers, err := sql.Open("sqlite", unifiedReaderDSN(path))
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		readers.SetMaxOpenConns(4)
		readers.SetMaxIdleConns(2)
		if err := readers.Ping(); err != nil {
			_ = readers.Close()
			_ = db.Close()
			return nil, err
		}
		s.unifiedReaders = readers
	}
	s.refreshAttachmentFlag()
	return s, nil
}

func (s *Store) initializeUnified() error {
	if _, err := s.db.Exec(`PRAGMA journal_mode=WAL;
PRAGMA synchronous=NORMAL;
PRAGMA busy_timeout=5000;
PRAGMA foreign_keys=ON;
PRAGMA journal_size_limit=1048576;
PRAGMA wal_autocheckpoint=100;
PRAGMA cache_size=-1000;`); err != nil {
		return err
	}
	if err := s.initialize(); err != nil {
		return err
	}
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS overlays(scope TEXT PRIMARY KEY,token TEXT NOT NULL,payload TEXT NOT NULL);
` + timelinesSchema + `;
` + viewsTableSchema + `
` + operationsTableSchema)
	if err != nil {
		return err
	}
	if err := migrateOverlaySchema(s.db); err != nil {
		return err
	}
	if err := migrateAuxSchema(s.db); err != nil {
		return err
	}
	s.extractionsReady.Store(true)
	return nil
}

// Dir returns the absolute tenant directory of s.
func (s *Store) Dir() string { return s.dir }

// IsUnified reports whether s uses unified horizon.db.
func (s *Store) IsUnified() bool { return s != nil && s.unified }

// WriteDB returns the single-writer SQLite handle of s.
func (s *Store) WriteDB() *sql.DB { return s.db }

// ReadDB returns the concurrent WAL reader pool (or fallback handle) of s.
func (s *Store) ReadDB() *sql.DB { return s.readDB() }

// AuxDB returns the writer and reader handles for views, operations, and ops_steps:
// horizon.db directly in unified mode, or lazily opened memory-views.db in 3-DB mode. When create is false and memory-views.db does
// not exist in 3-DB mode, (nil, nil, nil) is returned without creating a file.
func (s *Store) AuxDB(create bool) (*sql.DB, *sql.DB, error) {
	if s == nil {
		return nil, nil, errors.New("nil store")
	}
	if s.unified {
		return s.db, s.readDB(), nil
	}
	s.auxMu.Lock()
	defer s.auxMu.Unlock()
	if s.auxDB != nil {
		if s.auxReaders != nil {
			return s.auxDB, s.auxReaders, nil
		}
		return s.auxDB, s.auxDB, nil
	}
	if s.dir == "" {
		return nil, nil, fmt.Errorf("store directory is unset")
	}
	path := filepath.Join(s.dir, ViewsDBName)
	if !exists(path) {
		if !create || s.readonly {
			return nil, nil, nil
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
		} else if !os.IsExist(err) {
			return nil, nil, err
		}
	}
	if s.readonly && s.unchanged != nil {
		db, _, err := OpenReaderDB(path)
		if err != nil {
			return nil, nil, err
		}
		s.auxDB = db
		return db, db, nil
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	if s.readonly {
		q.Set("mode", "ro")
	} else {
		q.Set("_txlock", "immediate")
	}
	db, err := sql.Open("sqlite", SQLiteURI(path, q))
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	if !s.readonly {
		_, err = db.Exec(`PRAGMA journal_mode=WAL;
PRAGMA synchronous=NORMAL;
PRAGMA busy_timeout=5000;
PRAGMA foreign_keys=ON;
PRAGMA journal_size_limit=1048576;
PRAGMA wal_autocheckpoint=100;
PRAGMA cache_size=-1000;
` + viewsTableSchema + `
` + operationsTableSchema)
		if err == nil {
			err = migrateAuxSchema(db)
			if err == nil {
				s.extractionsReady.Store(true)
			}
		}
	} else {
		err = db.Ping()
	}
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	s.auxDB = db
	if !s.readonly {
		readers, rErr := sql.Open("sqlite", unifiedReaderDSN(path))
		if rErr == nil {
			readers.SetMaxOpenConns(4)
			readers.SetMaxIdleConns(1)
			if readers.Ping() == nil {
				s.auxReaders = readers
			} else {
				_ = readers.Close()
			}
		}
	}
	if s.auxReaders != nil {
		return s.auxDB, s.auxReaders, nil
	}
	return s.auxDB, s.auxDB, nil
}

// OpenOverlayForStore opens the tenant's overlay/timelines store, sharing s's
// horizon.db writer/reader handles when s is unified.
func OpenOverlayForStore(s *Store, directory string, readonly bool) (*Overlay, error) {
	if s != nil && s.IsUnified() {
		return &Overlay{
			db:       s.WriteDB(),
			readers:  s.ReadDB(),
			readonly: readonly || s.ReadOnly(),
			borrowed: true,
		}, nil
	}
	return OpenOverlay(OverlayPath(directory), readonly)
}

// OpenReaderOverlayForStore opens a read-only overlay for Inspector/reader paths.
func OpenReaderOverlayForStore(s *Store, directory string) (*Overlay, func() error, error) {
	if s != nil && s.IsUnified() {
		return &Overlay{
			db:       s.ReadDB(),
			readers:  s.ReadDB(),
			readonly: true,
			borrowed: true,
		}, s.Unchanged, nil
	}
	return OpenReaderOverlay(OverlayPath(directory))
}
