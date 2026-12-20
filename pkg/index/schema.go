package index

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mnemon-dev/mnemon/pkg/sessioninput"
	sqlite "modernc.org/sqlite"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("cjk_bigrams", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if len(args) == 0 || args[0] == nil {
			return "", nil
		}
		switch v := args[0].(type) {
		case string:
			return extractCJKBigrams(v), nil
		case []byte:
			return extractCJKBigrams(string(v)), nil
		default:
			return extractCJKBigrams(fmt.Sprint(v)), nil
		}
	})
}

func extractCJKBigrams(s string) string {
	if len(s) < 6 {
		return ""
	}
	hasNonASCII := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			hasNonASCII = true
			break
		}
	}
	if !hasNonASCII {
		return ""
	}
	var sb strings.Builder
	var seen map[uint64]struct{}
	var prev rune
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			if prev != 0 {
				key := uint64(prev)<<32 | uint64(r)
				if seen == nil {
					seen = make(map[uint64]struct{}, 32)
				}
				if _, dup := seen[key]; !dup {
					seen[key] = struct{}{}
					if sb.Len() > 0 {
						sb.WriteByte(' ')
					}
					sb.WriteRune(prev)
					sb.WriteRune(r)
				}
			}
			prev = r
		} else {
			prev = 0
		}
	}
	return sb.String()
}

const (
	SchemaVersion      = 3
	ftsMergeThreshold  = 5000
	defaultBusyTimeout = 5000
	checkpointCols     = `file_id,agent,path,format_kind,inode,size_bytes,mtime_ns,byte_offset,line_count,tail_anchor_digest,sqlite_watermark,parser_version,lifecycle_state,last_error,
		device_id='local' AND EXISTS(SELECT 1 FROM idx_messages WHERE source_file_id=idx_files.file_id AND created_at=''),
 device_id='local' AND agent='codex' AND parser_version<2 AND file_id IN
 (SELECT primary_file_id FROM idx_sessions WHERE agent='codex' AND parent_relation IN ('fork','continuation') AND message_count=0 AND status IN ('active','archived')),
 CASE WHEN device_id='local' AND parser_version<3 THEN file_id IN
 (SELECT source_file_id FROM idx_messages WHERE role='assistant' AND source_file_id IS NOT NULL) ELSE 0 END`
)

const ddlSchemaV2 = `
CREATE TABLE IF NOT EXISTS idx_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS idx_files (file_id INTEGER PRIMARY KEY AUTOINCREMENT, agent TEXT NOT NULL, path TEXT NOT NULL UNIQUE, format_kind TEXT NOT NULL CHECK (format_kind IN ('jsonl','zst','sqlite','json','text','zip','opaque')), inode INTEGER NOT NULL DEFAULT 0, size_bytes INTEGER NOT NULL DEFAULT 0, mtime_ns INTEGER NOT NULL DEFAULT 0, byte_offset INTEGER NOT NULL DEFAULT 0, line_count INTEGER NOT NULL DEFAULT 0, tail_anchor_digest TEXT NOT NULL DEFAULT '', sqlite_watermark TEXT NOT NULL DEFAULT '', parser_version INTEGER NOT NULL DEFAULT 1, lifecycle_state TEXT NOT NULL DEFAULT 'active' CHECK (lifecycle_state IN ('active','archived','missing')), last_error TEXT, updated_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_files_agent_state ON idx_files(agent, lifecycle_state);
CREATE TABLE IF NOT EXISTS idx_sessions (session_uid TEXT PRIMARY KEY, agent TEXT NOT NULL, native_session_id TEXT NOT NULL, parent_session_uid TEXT, parent_relation TEXT, origin_kind TEXT NOT NULL DEFAULT 'human', title TEXT NOT NULL DEFAULT '', project_name TEXT NOT NULL DEFAULT '', cwd TEXT NOT NULL DEFAULT '', git_branch TEXT NOT NULL DEFAULT '', primary_model TEXT NOT NULL DEFAULT '', refs_text TEXT NOT NULL DEFAULT '', started_at TEXT NOT NULL DEFAULT '', ended_at TEXT NOT NULL DEFAULT '', message_count INTEGER NOT NULL DEFAULT 0, transcript_revision INTEGER NOT NULL DEFAULT 1, last_index_seq INTEGER NOT NULL DEFAULT 0, retracted_seq INTEGER NOT NULL DEFAULT 0, primary_file_id INTEGER REFERENCES idx_files(file_id) ON DELETE SET NULL, status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','archived','opaque','error')), updated_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_sessions_cwd_origin_seq ON idx_sessions(cwd, origin_kind, last_index_seq DESC);
CREATE TABLE IF NOT EXISTS idx_messages (msg_rowid INTEGER PRIMARY KEY AUTOINCREMENT, message_uid TEXT NOT NULL UNIQUE, session_uid TEXT NOT NULL REFERENCES idx_sessions(session_uid) ON DELETE CASCADE, ordinal INTEGER NOT NULL, native_msg_id TEXT NOT NULL, role TEXT NOT NULL CHECK (role IN ('user','assistant')), turn_kind TEXT NOT NULL DEFAULT 'human', created_at TEXT NOT NULL DEFAULT '', dialogue_text TEXT NOT NULL, byte_len INTEGER NOT NULL DEFAULT 0, content_sha256 TEXT NOT NULL, index_seq INTEGER NOT NULL DEFAULT 0, locator_kind TEXT NOT NULL CHECK (locator_kind IN ('jsonl_offset','zst_line','sqlite_row','json_path','opaque')), source_file_id INTEGER REFERENCES idx_files(file_id) ON DELETE SET NULL, source_locator TEXT NOT NULL DEFAULT '{}');
CREATE INDEX IF NOT EXISTS idx_messages_session_ord ON idx_messages(session_uid, ordinal);
CREATE INDEX IF NOT EXISTS idx_messages_sess_turn ON idx_messages(session_uid, turn_kind, ordinal);
CREATE INDEX IF NOT EXISTS idx_messages_seq ON idx_messages(index_seq DESC);
CREATE INDEX IF NOT EXISTS idx_messages_missing_time ON idx_messages(source_file_id) WHERE created_at='';
CREATE VIRTUAL TABLE IF NOT EXISTS idx_messages_fts USING fts5(dialogue_text, content='idx_messages', content_rowid='msg_rowid', tokenize='porter unicode61');
CREATE VIRTUAL TABLE IF NOT EXISTS idx_messages_trigram USING fts5(dialogue_text, content='idx_messages', content_rowid='msg_rowid', tokenize='trigram', detail='none', columnsize=0);
CREATE TRIGGER IF NOT EXISTS idx_messages_ai AFTER INSERT ON idx_messages BEGIN INSERT INTO idx_messages_fts(rowid, dialogue_text) VALUES (new.msg_rowid, new.dialogue_text); INSERT INTO idx_messages_trigram(rowid, dialogue_text) VALUES (new.msg_rowid, new.dialogue_text); END;
CREATE TRIGGER IF NOT EXISTS idx_messages_ad AFTER DELETE ON idx_messages BEGIN INSERT INTO idx_messages_fts(idx_messages_fts, rowid, dialogue_text) VALUES ('delete', old.msg_rowid, old.dialogue_text); INSERT INTO idx_messages_trigram(idx_messages_trigram, rowid, dialogue_text) VALUES ('delete', old.msg_rowid, old.dialogue_text); END;
CREATE TRIGGER IF NOT EXISTS idx_messages_au AFTER UPDATE OF dialogue_text ON idx_messages BEGIN INSERT INTO idx_messages_fts(idx_messages_fts, rowid, dialogue_text) VALUES ('delete', old.msg_rowid, old.dialogue_text); INSERT INTO idx_messages_trigram(idx_messages_trigram, rowid, dialogue_text) VALUES ('delete', old.msg_rowid, old.dialogue_text); INSERT INTO idx_messages_fts(rowid, dialogue_text) VALUES (new.msg_rowid, new.dialogue_text); INSERT INTO idx_messages_trigram(rowid, dialogue_text) VALUES (new.msg_rowid, new.dialogue_text); END;`

const ddlSchemaCJKBigram = `
CREATE INDEX IF NOT EXISTS idx_sessions_origin_seq ON idx_sessions(origin_kind, parent_relation, last_index_seq DESC, retracted_seq DESC);
CREATE INDEX IF NOT EXISTS idx_messages_sess_native ON idx_messages(session_uid, role, native_msg_id);
CREATE VIEW IF NOT EXISTS idx_messages_cjk_src AS SELECT msg_rowid, cjk_bigrams(dialogue_text) AS bigrams FROM idx_messages;
CREATE VIRTUAL TABLE IF NOT EXISTS idx_messages_cjk USING fts5(bigrams, content='idx_messages_cjk_src', content_rowid='msg_rowid', tokenize='unicode61 remove_diacritics 0', detail='none', columnsize=0);
CREATE TRIGGER IF NOT EXISTS idx_messages_cjk_ai AFTER INSERT ON idx_messages BEGIN INSERT INTO idx_messages_cjk(rowid, bigrams) VALUES (new.msg_rowid, cjk_bigrams(new.dialogue_text)); END;
CREATE TRIGGER IF NOT EXISTS idx_messages_cjk_ad AFTER DELETE ON idx_messages BEGIN INSERT INTO idx_messages_cjk(idx_messages_cjk, rowid, bigrams) VALUES ('delete', old.msg_rowid, cjk_bigrams(old.dialogue_text)); END;
CREATE TRIGGER IF NOT EXISTS idx_messages_cjk_au AFTER UPDATE OF dialogue_text ON idx_messages BEGIN INSERT INTO idx_messages_cjk(idx_messages_cjk, rowid, bigrams) VALUES ('delete', old.msg_rowid, cjk_bigrams(old.dialogue_text)); INSERT INTO idx_messages_cjk(rowid, bigrams) VALUES (new.msg_rowid, cjk_bigrams(new.dialogue_text)); END;
CREATE VIEW IF NOT EXISTS idx_doc_sections_cjk_src AS SELECT sec_rowid, cjk_bigrams(heading_path) AS heading_bigrams, cjk_bigrams(content_text) AS content_bigrams FROM idx_doc_sections;
CREATE VIRTUAL TABLE IF NOT EXISTS idx_doc_sections_cjk USING fts5(heading_bigrams, content_bigrams, content='idx_doc_sections_cjk_src', content_rowid='sec_rowid', tokenize='unicode61 remove_diacritics 0', detail='none', columnsize=0);
CREATE TRIGGER IF NOT EXISTS idx_doc_sections_cjk_ai AFTER INSERT ON idx_doc_sections BEGIN INSERT INTO idx_doc_sections_cjk(rowid, heading_bigrams, content_bigrams) VALUES (new.sec_rowid, cjk_bigrams(new.heading_path), cjk_bigrams(new.content_text)); END;
CREATE TRIGGER IF NOT EXISTS idx_doc_sections_cjk_ad AFTER DELETE ON idx_doc_sections BEGIN INSERT INTO idx_doc_sections_cjk(idx_doc_sections_cjk, rowid, heading_bigrams, content_bigrams) VALUES ('delete', old.sec_rowid, cjk_bigrams(old.heading_path), cjk_bigrams(old.content_text)); END;
CREATE TRIGGER IF NOT EXISTS idx_doc_sections_cjk_au AFTER UPDATE OF heading_path, content_text ON idx_doc_sections BEGIN INSERT INTO idx_doc_sections_cjk(idx_doc_sections_cjk, rowid, heading_bigrams, content_bigrams) VALUES ('delete', old.sec_rowid, cjk_bigrams(old.heading_path), cjk_bigrams(old.content_text)); INSERT INTO idx_doc_sections_cjk(rowid, heading_bigrams, content_bigrams) VALUES (new.sec_rowid, cjk_bigrams(new.heading_path), cjk_bigrams(new.content_text)); END;`

type cachedDocLines struct {
	inode, size, mtimeNS int64
	byteLen              int
	lines                []string
}

type cachedReadFile struct {
	inode int64
	fh    *os.File
}

type Store struct {
	db             *sql.DB
	path           string
	mu             sync.Mutex
	cpCache        map[string]FileCheckpoint
	cpDataVer      int64
	cpReady        bool
	lastCanonSeq   int64
	lastCanonDV    int64
	canonReady     bool
	docCache       map[string]cachedDocLines
	docCacheOrder  []string
	docCacheBytes  int
	fileCache      map[string]cachedReadFile
	fileCacheOrder []string
}

type Watermark struct {
	ScopeKey        string `json:"scopeKey"`
	IndexGeneration string `json:"indexGeneration"`
	MaxLastIndexSeq int64  `json:"maxLastIndexSeq"`
	MaxRetractedSeq int64  `json:"maxRetractedSeq"`
	DocumentVersion string `json:"documentVersion,omitempty"`
}

type FileCheckpoint struct {
	FileID, Inode, SizeBytes, MtimeNS, ByteOffset                                         int64
	LineCount, ParserVersion                                                              int
	Agent, Path, FormatKind, TailAnchorDigest, SQLiteWatermark, LifecycleState, LastError string
	DeviceID, StoreID, WorkspaceKey                                                       string
	missingTime, emptyFork, legacyReplies                                                 bool
}

type SessionInput struct {
	SessionUID, Agent, NativeSessionID, ParentSessionUID, ParentRelation, OriginKind string
	Title, ProjectName, CWD, GitBranch, PrimaryModel, Status                         string
	DeviceID, StoreID, WorkspaceKey                                                  string
	Refs, WithdrawnUIDs                                                              []string
	Messages                                                                         []MessageInput
}

type MessageInput struct {
	MessageUID, NativeMsgID, Role, TurnKind, CreatedAt, DialogueText, LocatorKind, SourceLocator string
	Ordinal                                                                                      int
}

type FileBatch struct {
	File            FileCheckpoint
	Sessions        []SessionInput
	FullSessionScan bool
}

type CommitStats struct {
	Generation                                        string
	GlobalSeq                                         int64
	SessionsUpdated, MessagesWritten, MessagesRemoved int
	TouchedCWDs                                       []string
}

type AgentStats struct {
	Agent    string `json:"agent"`
	Files    int    `json:"files"`
	Sessions int    `json:"sessions"`
	Messages int    `json:"messages"`
}

type StatusReport struct {
	SchemaVersion   int          `json:"schemaVersion"`
	DBPath          string       `json:"dbPath"`
	DBSizeBytes     int64        `json:"dbSizeBytes"`
	IndexGeneration string       `json:"indexGeneration"`
	GlobalIndexSeq  int64        `json:"globalIndexSeq"`
	Files           int          `json:"files"`
	Sessions        int          `json:"sessions"`
	Messages        int          `json:"messages"`
	Docs            int          `json:"docs,omitempty"`
	DocSections     int          `json:"docSections,omitempty"`
	RouteStores     int          `json:"routeStores,omitempty"`
	Agents          []AgentStats `json:"agents"`
	Repaired        bool         `json:"repaired,omitempty"`
	FTSIntegrityOK  *bool        `json:"ftsIntegrityOk,omitempty"`
	Formats         any          `json:"formats,omitempty"`
}

func DefaultDBPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".mnemon", "index.db"), nil
}

func resolveStorePath(path string) (string, error) {
	if path != "" {
		return path, nil
	}
	return DefaultDBPath()
}

func sqliteURI(path, rawQuery string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: rawQuery}).String()
}

func Open(path string) (*Store, error) {
	var err error
	if path, err = resolveStorePath(path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("create index dir: %w", err)
	}
	if fi, serr := os.Stat(path); os.IsNotExist(serr) || (serr == nil && fi.Size() == 0) {
		_ = os.Remove(path + "-wal")
		_ = os.Remove(path + "-shm")
	}
	db, err := sql.Open("sqlite", sqliteURI(path, fmt.Sprintf("_txlock=immediate&_pragma=busy_timeout(%d)", defaultBusyTimeout)))
	if err != nil {
		return nil, fmt.Errorf("open index db: %w", err)
	}
	db.SetMaxOpenConns(1)
	pragmas := fmt.Sprintf("PRAGMA busy_timeout=%d; PRAGMA page_size=16384; PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA journal_size_limit=8388608; PRAGMA wal_autocheckpoint=1000; PRAGMA cache_size=-2000; PRAGMA foreign_keys=ON; PRAGMA temp_store=MEMORY;", defaultBusyTimeout)
	s := &Store{db: db, path: path}
	for _, fn := range []func() error{
		func() error { _, e := db.Exec(pragmas); return e },
		func() error { _, e := db.Exec(ddlSchemaV2); return e },
		func() error { return s.ensureMeta(context.Background()) },
		func() error { return s.ensureMigrations(context.Background()) },
	} {
		if err := fn(); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return s, nil
}

func OpenReadOnly(path string) (*Store, error) {
	var err error
	if path, err = resolveStorePath(path); err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open index db ro: %w", err)
	}
	db, err := sql.Open("sqlite", sqliteURI(path, "mode=ro&_pragma=busy_timeout(3000)"))
	if err != nil {
		return nil, fmt.Errorf("open index db ro: %w", err)
	}
	db.SetMaxOpenConns(1)
	_, _ = db.Exec(fmt.Sprintf("PRAGMA busy_timeout=%d; PRAGMA query_only=ON; PRAGMA cache_size=-2000;", defaultBusyTimeout))
	return &Store{db: db, path: path}, nil
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	for k, cf := range s.fileCache {
		if cf.fh != nil {
			_ = cf.fh.Close()
		}
		delete(s.fileCache, k)
	}
	s.fileCacheOrder = nil
	s.docCache = nil
	s.docCacheOrder = nil
	s.docCacheBytes = 0
	s.cpCache = nil
	s.cpReady = false
	s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) invalidateCheckpointCache() {
	s.mu.Lock()
	s.cpReady = false
	s.mu.Unlock()
}

func (s *Store) Path() string { return s.path }
func (s *Store) DB() *sql.DB  { return s.db }

func (s *Store) withTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ensureMeta(ctx context.Context) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, kv := range [][2]string{{"schema_version", strconv.Itoa(SchemaVersion)}, {"index_generation", randomHex(8)}, {"global_index_seq", "0"}, {"inserted_since_merge", "0"}} {
		if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO idx_meta(key,value,updated_at) VALUES (?,?,?)`, kv[0], kv[1], now); err != nil {
			return fmt.Errorf("init idx_meta %s: %w", kv[0], err)
		}
	}
	var gotVer string
	if s.db.QueryRowContext(ctx, `SELECT value FROM idx_meta WHERE key='schema_version'`).Scan(&gotVer) == nil {
		if v, perr := strconv.Atoi(strings.TrimSpace(gotVer)); perr == nil && (v < 2 || v > SchemaVersion) {
			return fmt.Errorf("index schema_version mismatch: db=%d want=%d", v, SchemaVersion)
		}
	}
	return nil
}

func dbTableHasColumn(ctx context.Context, db *sql.DB, schemaPrefix, table, col string) bool {
	q := fmt.Sprintf("PRAGMA table_info(%s)", table)
	if schemaPrefix != "" {
		q = fmt.Sprintf("PRAGMA %s.table_info(%s)", schemaPrefix, table)
	}
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk) == nil && name == col {
			return true
		}
	}
	return false
}

func (s *Store) ensureMigrations(ctx context.Context) error {
	var stmts []string
	addedOrigin := !dbTableHasColumn(ctx, s.db, "", "idx_sessions", "origin_kind")
	addedTurn := !dbTableHasColumn(ctx, s.db, "", "idx_messages", "turn_kind")
	if addedOrigin {
		stmts = append(stmts, `ALTER TABLE idx_sessions ADD COLUMN origin_kind TEXT NOT NULL DEFAULT 'human'`)
	}
	if addedTurn {
		stmts = append(stmts, `ALTER TABLE idx_messages ADD COLUMN turn_kind TEXT NOT NULL DEFAULT 'human'`)
	}
	stmts = append(stmts,
		`CREATE INDEX IF NOT EXISTS idx_sessions_cwd_origin_seq ON idx_sessions(cwd, origin_kind, last_index_seq DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_sess_turn ON idx_messages(session_uid, turn_kind, ordinal)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_sha_turn ON idx_messages(content_sha256, role, turn_kind, msg_rowid DESC)`,
	)
	if addedOrigin {
		stmts = append(stmts, `UPDATE idx_sessions SET origin_kind='subagent' WHERE parent_relation='subagent' AND COALESCE(origin_kind,'human')='human'`)
	}
	if addedTurn {
		stmts = append(stmts,
			`UPDATE idx_messages SET turn_kind='automated' WHERE role='user' AND (dialogue_text LIKE '<heartbeat>%' OR dialogue_text LIKE '<heartbeat %' OR dialogue_text LIKE '<automation_id>%' OR dialogue_text LIKE '<scheduled-task>%' OR dialogue_text LIKE '<scheduled-task %' OR dialogue_text LIKE '<cron-trigger>%' OR dialogue_text LIKE '<cron-trigger %' OR dialogue_text LIKE '<system-reminder>%' OR dialogue_text LIKE '<system-reminder %' OR dialogue_text LIKE '<task-notification>%' OR dialogue_text LIKE '<task-notification %')`,
			`UPDATE idx_messages SET turn_kind='automated' WHERE role='assistant' AND EXISTS (SELECT 1 FROM idx_messages u WHERE u.session_uid=idx_messages.session_uid AND u.role='user' AND u.turn_kind='automated' AND u.ordinal=(SELECT MAX(u2.ordinal) FROM idx_messages u2 WHERE u2.session_uid=idx_messages.session_uid AND u2.role='user' AND u2.ordinal<idx_messages.ordinal))`,
			`UPDATE idx_sessions SET origin_kind='automated' WHERE COALESCE(origin_kind,'human')='human' AND EXISTS (SELECT 1 FROM idx_messages m WHERE m.session_uid=idx_sessions.session_uid AND m.role='user') AND NOT EXISTS (SELECT 1 FROM idx_messages m WHERE m.session_uid=idx_sessions.session_uid AND m.role='user' AND COALESCE(m.turn_kind,'human')='human')`,
		)
	}
	for _, st := range stmts {
		if _, err := s.db.ExecContext(ctx, st); err != nil {
			return err
		}
	}

	v3Cols := [][3]string{
		{"idx_files", "device_id", `TEXT NOT NULL DEFAULT 'local'`},
		{"idx_files", "store_id", `TEXT NOT NULL DEFAULT 'default'`},
		{"idx_files", "workspace_key", `TEXT NOT NULL DEFAULT ''`},
		{"idx_sessions", "device_id", `TEXT NOT NULL DEFAULT 'local'`},
		{"idx_sessions", "store_id", `TEXT NOT NULL DEFAULT 'default'`},
		{"idx_sessions", "workspace_key", `TEXT NOT NULL DEFAULT ''`},
	}
	for _, spec := range v3Cols {
		if !dbTableHasColumn(ctx, s.db, "", spec[0], spec[1]) {
			if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, spec[0], spec[1], spec[2])); err != nil {
				return fmt.Errorf("migrate %s.%s: %w", spec[0], spec[1], err)
			}
		}
	}
	for _, idxStmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_files_dev_store_path ON idx_files(device_id, store_id, path)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_dev_ws_seq ON idx_sessions(device_id, workspace_key, last_index_seq DESC)`,
		ddlSchemaV3Addon,
	} {
		if _, err := s.db.ExecContext(ctx, idxStmt); err != nil {
			return fmt.Errorf("migrate v3 ddl: %w", err)
		}
	}
	v3DocCols := [][3]string{
		{"idx_docs", "uri", `TEXT NOT NULL DEFAULT ''`},
		{"idx_docs", "mime", `TEXT NOT NULL DEFAULT 'text/markdown'`},
		{"idx_docs", "provider", `TEXT NOT NULL DEFAULT ''`},
		{"idx_doc_sections", "anchor", `TEXT NOT NULL DEFAULT ''`},
		{"idx_doc_sections", "meta_json", `TEXT NOT NULL DEFAULT '{}'`},
	}
	for _, spec := range v3DocCols {
		if !dbTableHasColumn(ctx, s.db, "", spec[0], spec[1]) {
			if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, spec[0], spec[1], spec[2])); err != nil {
				return fmt.Errorf("migrate %s.%s: %w", spec[0], spec[1], err)
			}
		}
	}
	var cleanupDone string
	_ = s.db.QueryRowContext(ctx, `SELECT value FROM idx_meta WHERE key='noise_cleanup_v1'`).Scan(&cleanupDone)
	if cleanupDone != "1" {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		cleanupStmts := []string{
			`DELETE FROM idx_messages WHERE dialogue_text LIKE '[external_agent_tool_result]%' OR dialogue_text LIKE '<tool_response>%' OR dialogue_text LIKE '<tool_response %' OR dialogue_text LIKE '<function_response>%' OR dialogue_text LIKE '<tool_output>%'`,
			`UPDATE idx_messages SET turn_kind='automated' WHERE COALESCE(turn_kind,'human')='human' AND (trim(dialogue_text) IN ('NO_REPLY','HEARTBEAT_OK') OR dialogue_text LIKE '<heartbeat>%' OR dialogue_text LIKE '<heartbeat %' OR dialogue_text LIKE '<automation_id>%' OR dialogue_text LIKE '<scheduled-task>%' OR dialogue_text LIKE '<cron-trigger>%' OR dialogue_text LIKE '<recommended_plugins>%' OR dialogue_text LIKE '<recommended_plugins %' OR dialogue_text LIKE '<environment_context>%' OR dialogue_text LIKE '<INSTRUCTIONS>%')`,
			`UPDATE idx_messages SET turn_kind='automated' WHERE role='assistant' AND COALESCE(turn_kind,'human')='human' AND EXISTS (SELECT 1 FROM idx_messages u WHERE u.session_uid=idx_messages.session_uid AND u.role='user' AND u.turn_kind='automated' AND u.ordinal=(SELECT MAX(u2.ordinal) FROM idx_messages u2 WHERE u2.session_uid=idx_messages.session_uid AND u2.role='user' AND u2.ordinal<idx_messages.ordinal))`,
			`UPDATE idx_sessions SET origin_kind='automated' WHERE COALESCE(origin_kind,'human')='human' AND EXISTS (SELECT 1 FROM idx_messages m WHERE m.session_uid=idx_sessions.session_uid AND m.role='user') AND NOT EXISTS (SELECT 1 FROM idx_messages m WHERE m.session_uid=idx_sessions.session_uid AND m.role='user' AND COALESCE(m.turn_kind,'human')='human')`,
			`UPDATE idx_messages SET turn_kind='duplicate' WHERE COALESCE(turn_kind,'human')='human' AND byte_len>=48 AND content_sha256<>'' AND msg_rowid NOT IN (SELECT MAX(m2.msg_rowid) FROM idx_messages m2 JOIN idx_sessions s2 ON s2.session_uid=m2.session_uid WHERE COALESCE(m2.turn_kind,'human')='human' AND m2.byte_len>=48 AND m2.content_sha256<>'' GROUP BY s2.cwd, m2.role, m2.content_sha256)`,
		}
		for _, cs := range cleanupStmts {
			if _, err := s.db.ExecContext(ctx, cs); err != nil {
				return fmt.Errorf("noise_cleanup_v1: %w", err)
			}
		}
		_, _ = s.db.ExecContext(ctx, `INSERT INTO idx_meta(key,value,updated_at) VALUES('noise_cleanup_v1','1',?) ON CONFLICT(key) DO UPDATE SET value='1',updated_at=excluded.updated_at`, now)
	}
	if _, err := s.db.ExecContext(ctx, ddlSchemaCJKBigram); err != nil {
		return fmt.Errorf("migrate cjk bigram ddl: %w", err)
	}
	var cjkDone string
	_ = s.db.QueryRowContext(ctx, `SELECT value FROM idx_meta WHERE key='cjk_bigram_v1'`).Scan(&cjkDone)
	if cjkDone != "1" {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		var hasMsg int
		_ = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM idx_messages LIMIT 1)`).Scan(&hasMsg)
		if hasMsg != 0 {
			if _, err := s.db.ExecContext(ctx, `INSERT INTO idx_messages_cjk(idx_messages_cjk) VALUES ('rebuild')`); err != nil {
				return fmt.Errorf("backfill idx_messages_cjk: %w", err)
			}
		}
		var hasSec int
		_ = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM idx_doc_sections LIMIT 1)`).Scan(&hasSec)
		if hasSec != 0 {
			if _, err := s.db.ExecContext(ctx, `INSERT INTO idx_doc_sections_cjk(idx_doc_sections_cjk) VALUES ('rebuild')`); err != nil {
				return fmt.Errorf("backfill idx_doc_sections_cjk: %w", err)
			}
		}
		_, _ = s.db.ExecContext(ctx, `INSERT INTO idx_meta(key,value,updated_at) VALUES('cjk_bigram_v1','1',?) ON CONFLICT(key) DO UPDATE SET value='1',updated_at=excluded.updated_at`, now)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE idx_meta SET value=?,updated_at=? WHERE key='schema_version'`, strconv.Itoa(SchemaVersion), time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		sum := sha256.Sum256([]byte(time.Now().UTC().Format(time.RFC3339Nano)))
		return hex.EncodeToString(sum[:nBytes])
	}
	return hex.EncodeToString(b)
}

func ContentSHA256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:16])
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func stringsToAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func (s *Store) Generation(ctx context.Context) (string, error) {
	var gen string
	return gen, s.db.QueryRowContext(ctx, `SELECT value FROM idx_meta WHERE key='index_generation'`).Scan(&gen)
}

func (s *Store) ScopeWatermark(ctx context.Context, scope Scope) (Watermark, error) {
	gen, err := s.Generation(ctx)
	if err != nil {
		return Watermark{}, err
	}
	return queryScopeWatermark(ctx, s.db, "", gen, scope, dbTableHasColumn(ctx, s.db, "", "idx_sessions", "origin_kind"))
}

func queryScopeWatermark(ctx context.Context, db *sql.DB, schemaPrefix, gen string, scope Scope, hasOrigin bool) (Watermark, error) {
	wm, _, err := queryScopeWatermarkAndCount(ctx, db, schemaPrefix, scope.Key(), gen, scope, hasOrigin, dbSchemaHasTable(ctx, db, schemaPrefix, "idx_docs"))
	return wm, err
}

func scanFileCheckpoint(scan func(dest ...any) error) (FileCheckpoint, error) {
	var fc FileCheckpoint
	var lastErr sql.NullString
	err := scan(&fc.FileID, &fc.Agent, &fc.Path, &fc.FormatKind, &fc.Inode, &fc.SizeBytes, &fc.MtimeNS, &fc.ByteOffset, &fc.LineCount, &fc.TailAnchorDigest, &fc.SQLiteWatermark, &fc.ParserVersion, &fc.LifecycleState, &lastErr, &fc.missingTime, &fc.emptyFork, &fc.legacyReplies)
	fc.LastError = lastErr.String
	return fc, err
}

func (s *Store) GetFileCheckpoint(ctx context.Context, path string) (FileCheckpoint, bool, error) {
	fc, err := scanFileCheckpoint(s.db.QueryRowContext(ctx, `SELECT `+checkpointCols+` FROM idx_files WHERE path=?`, path).Scan)
	if err == sql.ErrNoRows {
		return FileCheckpoint{}, false, nil
	}
	return fc, err == nil, err
}

func (s *Store) LoadFileCheckpoints(ctx context.Context) (map[string]FileCheckpoint, error) {
	var dv int64
	_ = s.db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&dv)
	s.mu.Lock()
	if s.cpReady && s.cpDataVer == dv {
		cp := make(map[string]FileCheckpoint, len(s.cpCache))
		for k, v := range s.cpCache {
			cp[k] = v
		}
		s.mu.Unlock()
		return cp, nil
	}
	s.mu.Unlock()

	rows, err := s.db.QueryContext(ctx, `SELECT `+checkpointCols+` FROM idx_files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]FileCheckpoint, 256)
	for rows.Next() {
		fc, err := scanFileCheckpoint(rows.Scan)
		if err != nil {
			return nil, err
		}
		out[fc.Path] = fc
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	cacheCopy := make(map[string]FileCheckpoint, len(out))
	for k, v := range out {
		cacheCopy[k] = v
	}
	s.cpCache, s.cpDataVer, s.cpReady = cacheCopy, dv, true
	s.mu.Unlock()
	return out, nil
}

type existingMsgMeta struct {
	hash, turn, locKind, locJSON, createdAt string
	ord                                     int
	srcFID                                  int64
}

func readMetaSeqsTx(ctx context.Context, tx *sql.Tx) (gen string, globalSeq, sinceMerge int64, err error) {
	var seqStr, mergeStr string
	if err = tx.QueryRowContext(ctx, `SELECT value FROM idx_meta WHERE key='index_generation'`).Scan(&gen); err != nil {
		return
	}
	if err = tx.QueryRowContext(ctx, `SELECT value FROM idx_meta WHERE key='global_index_seq'`).Scan(&seqStr); err != nil {
		return
	}
	_ = tx.QueryRowContext(ctx, `SELECT value FROM idx_meta WHERE key='inserted_since_merge'`).Scan(&mergeStr)
	globalSeq, _ = strconv.ParseInt(seqStr, 10, 64)
	sinceMerge, _ = strconv.ParseInt(mergeStr, 10, 64)
	return
}

func (s *Store) CommitFileBatch(ctx context.Context, batch FileBatch) (CommitStats, error) {
	var stats CommitStats
	var sinceMerge int64
	var committedCP FileCheckpoint
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		gen, globalSeq, sm, err := readMetaSeqsTx(ctx, tx)
		if err != nil {
			return err
		}
		fileID, err := upsertFileTx(ctx, tx, batch.File, now)
		if err != nil {
			return err
		}
		committedCP = batch.File
		committedCP.FileID = fileID
		committedCP.LifecycleState = cmp.Or(committedCP.LifecycleState, "active")
		committedCP.ParserVersion = max(committedCP.ParserVersion, 1)
		committedCP.DeviceID = cmp.Or(strings.TrimSpace(committedCP.DeviceID), "local")
		committedCP.StoreID = cmp.Or(strings.TrimSpace(committedCP.StoreID), "default")
		stats = CommitStats{Generation: gen}
		cwdSet, seenSess := map[string]bool{}, map[string]bool{}
		for _, sess := range batch.Sessions {
			if sess.SessionUID == "" || sess.Agent == "" {
				continue
			}
			seenSess[sess.SessionUID] = true
			if err := commitSessionTx(ctx, tx, sess, fileID, batch.FullSessionScan, now, &globalSeq, &sm, &stats, cwdSet); err != nil {
				return err
			}
		}
		if batch.FullSessionScan {
			if err := retractFileSessionsTx(ctx, tx, fileID, seenSess, now, &globalSeq, &stats, cwdSet); err != nil {
				return err
			}
		}
		for _, kv := range [][2]string{{"global_index_seq", strconv.FormatInt(globalSeq, 10)}, {"inserted_since_merge", strconv.FormatInt(sm, 10)}} {
			if _, err := tx.ExecContext(ctx, `UPDATE idx_meta SET value=?,updated_at=? WHERE key=?`, kv[1], now, kv[0]); err != nil {
				return err
			}
		}
		sinceMerge, stats.GlobalSeq, stats.TouchedCWDs = sm, globalSeq, sortedTrueKeys(cwdSet)
		return nil
	})
	if err == nil {
		var dv int64
		_ = s.db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&dv)
		s.mu.Lock()
		if s.cpReady && s.cpDataVer == dv && committedCP.Path != "" {
			s.cpCache[committedCP.Path] = committedCP
		} else {
			s.cpReady = false
		}
		s.mu.Unlock()
		if sinceMerge >= ftsMergeThreshold {
			_ = s.mergeFTS(ctx)
		}
	}
	return stats, err
}

func upsertFileTx(ctx context.Context, tx *sql.Tx, fc FileCheckpoint, now string) (int64, error) {
	fc.LifecycleState = cmp.Or(fc.LifecycleState, "active")
	fc.ParserVersion = max(fc.ParserVersion, 1)
	fc.DeviceID = cmp.Or(strings.TrimSpace(fc.DeviceID), "local")
	fc.StoreID = cmp.Or(strings.TrimSpace(fc.StoreID), "default")
	var lastErrVal any
	if fc.LastError != "" {
		lastErrVal = fc.LastError
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO idx_files (agent,path,format_kind,inode,size_bytes,mtime_ns,byte_offset,line_count,tail_anchor_digest,sqlite_watermark,parser_version,lifecycle_state,last_error,device_id,store_id,workspace_key,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(path) DO UPDATE SET agent=excluded.agent,format_kind=excluded.format_kind,inode=excluded.inode,size_bytes=excluded.size_bytes,mtime_ns=excluded.mtime_ns,byte_offset=excluded.byte_offset,line_count=excluded.line_count,tail_anchor_digest=excluded.tail_anchor_digest,sqlite_watermark=excluded.sqlite_watermark,parser_version=excluded.parser_version,lifecycle_state=excluded.lifecycle_state,last_error=excluded.last_error,device_id=CASE WHEN excluded.device_id<>'' THEN excluded.device_id ELSE idx_files.device_id END,store_id=CASE WHEN excluded.store_id<>'' THEN excluded.store_id ELSE idx_files.store_id END,workspace_key=CASE WHEN excluded.workspace_key<>'' THEN excluded.workspace_key ELSE idx_files.workspace_key END,updated_at=excluded.updated_at`,
		fc.Agent, fc.Path, fc.FormatKind, fc.Inode, fc.SizeBytes, fc.MtimeNS, fc.ByteOffset, fc.LineCount, fc.TailAnchorDigest, fc.SQLiteWatermark, fc.ParserVersion, fc.LifecycleState, lastErrVal, fc.DeviceID, fc.StoreID, fc.WorkspaceKey, now); err != nil {
		return 0, fmt.Errorf("upsert idx_files: %w", err)
	}
	var fileID int64
	return fileID, tx.QueryRowContext(ctx, `SELECT file_id FROM idx_files WHERE path=?`, fc.Path).Scan(&fileID)
}

func commitSessionTx(ctx context.Context, tx *sql.Tx, sess SessionInput, fileID int64, fullScan bool, now string, globalSeq, sinceMerge *int64, stats *CommitStats, cwdSet map[string]bool) error {
	cwd := sess.CWD
	if cwd != "" {
		cwd = filepath.Clean(cwd)
	}
	projectName := sess.ProjectName
	if projectName == "" && cwd != "" {
		if base := filepath.Base(cwd); base != "" && base != "." && base != string(filepath.Separator) {
			projectName = base
		}
	}
	var startedAt, endedAt string
	for _, m := range sess.Messages {
		if m.CreatedAt != "" {
			if startedAt == "" || compareTimestampStrings(m.CreatedAt, startedAt) < 0 {
				startedAt = m.CreatedAt
			}
			if endedAt == "" || compareTimestampStrings(m.CreatedAt, endedAt) > 0 {
				endedAt = m.CreatedAt
			}
		}
	}
	var prevCWD, prevProj, prevTitle, prevBranch, prevModel, prevRefs, prevStart, prevEnd string
	var prevLastSeq, prevRetractSeq int64
	var prevRev int
	existed := true
	if err := tx.QueryRowContext(ctx, `SELECT cwd,project_name,title,git_branch,primary_model,refs_text,started_at,ended_at,last_index_seq,retracted_seq,transcript_revision FROM idx_sessions WHERE session_uid=?`, sess.SessionUID).Scan(&prevCWD, &prevProj, &prevTitle, &prevBranch, &prevModel, &prevRefs, &prevStart, &prevEnd, &prevLastSeq, &prevRetractSeq, &prevRev); err == sql.ErrNoRows {
		existed = false
	} else if err != nil {
		return err
	}
	cwd, projectName = cmp.Or(cwd, prevCWD), cmp.Or(projectName, prevProj)
	refs := sess.Refs
	if prevRefs != "" {
		refs = append(strings.Split(prevRefs, "\n"), sess.Refs...)
	}
	if !fullScan {
		if prevStart != "" && (startedAt == "" || compareTimestampStrings(prevStart, startedAt) < 0) {
			startedAt = prevStart
		}
		if prevEnd != "" && (endedAt == "" || compareTimestampStrings(prevEnd, endedAt) > 0) {
			endedAt = prevEnd
		}
	}
	originKind := strings.TrimSpace(sess.OriginKind)
	if originKind == "" {
		originKind = "human"
		if sess.ParentRelation == "subagent" {
			originKind = "subagent"
		}
	}
	var parentUID, parentRel any
	if sess.ParentSessionUID != "" {
		parentUID = sess.ParentSessionUID
	}
	if sess.ParentRelation != "" {
		parentRel = sess.ParentRelation
	}
	devID := cmp.Or(strings.TrimSpace(sess.DeviceID), "local")
	storeID := cmp.Or(strings.TrimSpace(sess.StoreID), "default")
	wsKey := cmp.Or(strings.TrimSpace(sess.WorkspaceKey), DeriveWorkspaceKey(cwd))
	if _, err := tx.ExecContext(ctx, `INSERT INTO idx_sessions (session_uid,agent,native_session_id,parent_session_uid,parent_relation,origin_kind,title,project_name,cwd,git_branch,primary_model,refs_text,started_at,ended_at,message_count,transcript_revision,last_index_seq,retracted_seq,primary_file_id,status,device_id,store_id,workspace_key,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,1,0,0,?,?,?,?,?,?) ON CONFLICT(session_uid) DO UPDATE SET parent_session_uid=COALESCE(excluded.parent_session_uid,idx_sessions.parent_session_uid),parent_relation=COALESCE(excluded.parent_relation,idx_sessions.parent_relation),origin_kind=CASE WHEN excluded.origin_kind!='human' THEN excluded.origin_kind ELSE idx_sessions.origin_kind END,title=CASE WHEN excluded.title!='' THEN excluded.title ELSE idx_sessions.title END,project_name=CASE WHEN excluded.project_name!='' THEN excluded.project_name ELSE idx_sessions.project_name END,cwd=CASE WHEN excluded.cwd!='' THEN excluded.cwd ELSE idx_sessions.cwd END,git_branch=CASE WHEN excluded.git_branch!='' THEN excluded.git_branch ELSE idx_sessions.git_branch END,primary_model=CASE WHEN excluded.primary_model!='' THEN excluded.primary_model ELSE idx_sessions.primary_model END,refs_text=excluded.refs_text,started_at=excluded.started_at,ended_at=excluded.ended_at,primary_file_id=excluded.primary_file_id,status=excluded.status,device_id=CASE WHEN excluded.device_id<>'' THEN excluded.device_id ELSE idx_sessions.device_id END,store_id=CASE WHEN excluded.store_id<>'' THEN excluded.store_id ELSE idx_sessions.store_id END,workspace_key=CASE WHEN excluded.workspace_key<>'' THEN excluded.workspace_key ELSE idx_sessions.workspace_key END,updated_at=excluded.updated_at`,
		sess.SessionUID, sess.Agent, sess.NativeSessionID, parentUID, parentRel, originKind, cmp.Or(sess.Title, prevTitle), projectName, cwd, cmp.Or(sess.GitBranch, prevBranch), cmp.Or(sess.PrimaryModel, prevModel), strings.Join(dedupStrings(refs), "\n"), startedAt, endedAt, fileID, cmp.Or(sess.Status, "active"), devID, storeID, wsKey, now); err != nil {
		return fmt.Errorf("upsert idx_sessions %s: %w", sess.SessionUID, err)
	}

	existing, existingFromFile, existingByNative, maxOrd := map[string]existingMsgMeta{}, map[string]bool{}, map[string]string{}, 0
	if !fullScan && len(sess.WithdrawnUIDs) == 0 && len(sess.Messages) <= 32 {
		if existed {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(ordinal),0) FROM idx_messages WHERE session_uid=?`, sess.SessionUID).Scan(&maxOrd); err != nil {
				return err
			}
			var qUIDs, qNatives []string
			for _, m := range sess.Messages {
				if m.MessageUID != "" {
					qUIDs = append(qUIDs, m.MessageUID)
				}
				if m.NativeMsgID != "" {
					qNatives = append(qNatives, m.NativeMsgID)
				}
			}
			if len(qUIDs) > 0 || len(qNatives) > 0 {
				var conds []string
				args := []any{sess.SessionUID}
				if len(qUIDs) > 0 {
					conds = append(conds, fmt.Sprintf(`message_uid IN (%s)`, sqlPlaceholders(len(qUIDs))))
					args = append(args, stringsToAny(qUIDs)...)
				}
				if len(qNatives) > 0 {
					conds = append(conds, fmt.Sprintf(`native_msg_id IN (%s)`, sqlPlaceholders(len(qNatives))))
					args = append(args, stringsToAny(qNatives)...)
				}
				q := fmt.Sprintf(`SELECT message_uid,content_sha256,ordinal,role,native_msg_id,COALESCE(turn_kind,'human'),locator_kind,source_locator,COALESCE(source_file_id,0),created_at FROM idx_messages WHERE session_uid=? AND (%s) ORDER BY msg_rowid ASC`, strings.Join(conds, " OR "))
				rows, err := tx.QueryContext(ctx, q, args...)
				if err != nil {
					return err
				}
				for rows.Next() {
					var uid, role, nativeID string
					var em existingMsgMeta
					if err := rows.Scan(&uid, &em.hash, &em.ord, &role, &nativeID, &em.turn, &em.locKind, &em.locJSON, &em.srcFID, &em.createdAt); err != nil {
						rows.Close()
						return err
					}
					existing[uid] = em
					if nativeID != "" {
						existingByNative[role+"\x00"+nativeID] = uid
					}
				}
				rows.Close()
			}
		}
	} else {
		rows, err := tx.QueryContext(ctx, `SELECT message_uid,content_sha256,ordinal,role,native_msg_id,COALESCE(turn_kind,'human'),locator_kind,source_locator,COALESCE(source_file_id,0),created_at FROM idx_messages WHERE session_uid=?`, sess.SessionUID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var uid, role, nativeID string
			var em existingMsgMeta
			if err := rows.Scan(&uid, &em.hash, &em.ord, &role, &nativeID, &em.turn, &em.locKind, &em.locJSON, &em.srcFID, &em.createdAt); err != nil {
				rows.Close()
				return err
			}
			existing[uid] = em
			if em.srcFID == fileID || em.srcFID == 0 {
				existingFromFile[uid] = true
			}
			if nativeID != "" {
				existingByNative[role+"\x00"+nativeID] = uid
			}
			maxOrd = max(maxOrd, em.ord)
		}
		rows.Close()
	}

	sessionChanged, sessionLastSeq, sessionRetractSeq := !existed, prevLastSeq, prevRetractSeq
	seenUIDs, ordOff := map[string]bool{}, 0
	if !fullScan && maxOrd > 0 {
		ordOff = maxOrd
	}
	for _, m := range sess.Messages {
		if m.MessageUID == "" {
			continue
		}
		trimmedText := strings.TrimSpace(m.DialogueText)
		if m.Role == "assistant" && sessioninput.IsAssistantToolFrame(trimmedText) || strings.HasPrefix(trimmedText, "[external_agent_tool_result]") || strings.HasPrefix(trimmedText, "<tool_response>") || strings.HasPrefix(trimmedText, "<function_response>") || strings.HasPrefix(trimmedText, "<tool_output>") {
			continue
		}
		seenUIDs[m.MessageUID] = true
		effOrd, hash := m.Ordinal+ordOff, ContentSHA256(m.DialogueText)
		locKind, locJSON, turnKind := cmp.Or(m.LocatorKind, "opaque"), cmp.Or(m.SourceLocator, "{}"), cmp.Or(strings.TrimSpace(m.TurnKind), "human")
		if turnKind == "human" && (trimmedText == "NO_REPLY" || trimmedText == "HEARTBEAT_OK" || strings.HasPrefix(trimmedText, "<heartbeat>") || strings.HasPrefix(trimmedText, "<heartbeat ") || strings.HasPrefix(trimmedText, "<recommended_plugins>")) {
			turnKind = "automated"
		}
		prev, exists := existing[m.MessageUID]
		if prev.turn == "duplicate" && turnKind == "human" && prev.hash == hash {
			var visibleCopy bool
			query := `SELECT EXISTS (SELECT 1 FROM idx_messages m JOIN idx_sessions s ON s.session_uid=m.session_uid WHERE m.content_sha256=? AND m.role=? AND m.turn_kind='human' AND s.cwd=? AND ` + scopeWhereSQL(Scope{All: true}, "s.", true) + ")"
			err := tx.QueryRowContext(ctx, query, hash, m.Role, cwd).Scan(&visibleCopy)
			if err != nil {
				return err
			}
			if visibleCopy {
				turnKind = "duplicate"
			}
		}
		if exists && prev.hash == hash && prev.createdAt == "" && m.CreatedAt != "" {
			if _, err := restoreMessageTimeTx(ctx, tx, prev.srcFID, sess.SessionUID, m, hash); err != nil {
				return err
			}
		}
		switch {
		case !exists:
			*globalSeq++
			*sinceMerge++
			oldUID := ""
			if m.NativeMsgID != "" {
				if u := existingByNative[m.Role+"\x00"+m.NativeMsgID]; u != "" && u != m.MessageUID {
					oldUID = u
				}
			}
			if oldUID != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE idx_messages SET message_uid=?,ordinal=?,turn_kind=?,created_at=?,dialogue_text=?,byte_len=?,content_sha256=?,index_seq=?,locator_kind=?,source_file_id=?,source_locator=? WHERE message_uid=?`,
					m.MessageUID, effOrd, turnKind, m.CreatedAt, m.DialogueText, len(m.DialogueText), hash, *globalSeq, locKind, fileID, locJSON, oldUID); err != nil {
					return fmt.Errorf("replace idx_messages %s: %w", m.MessageUID, err)
				}
				sessionRetractSeq = *globalSeq
				delete(existing, oldUID)
				delete(existingFromFile, oldUID)
				stats.MessagesRemoved++
			} else if _, err := tx.ExecContext(ctx, `INSERT INTO idx_messages (message_uid,session_uid,ordinal,native_msg_id,role,turn_kind,created_at,dialogue_text,byte_len,content_sha256,index_seq,locator_kind,source_file_id,source_locator) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				m.MessageUID, sess.SessionUID, effOrd, m.NativeMsgID, m.Role, turnKind, m.CreatedAt, m.DialogueText, len(m.DialogueText), hash, *globalSeq, locKind, fileID, locJSON); err != nil {
				return fmt.Errorf("insert idx_messages %s: %w", m.MessageUID, err)
			}
			if m.NativeMsgID != "" {
				existingByNative[m.Role+"\x00"+m.NativeMsgID] = m.MessageUID
			}
			if turnKind == "human" && len(m.DialogueText) >= 48 && hash != "" && (originKind == "human" || originKind == "acp_worker") && sess.ParentRelation != "subagent" {
				if _, err := tx.ExecContext(ctx, `UPDATE idx_messages SET turn_kind='duplicate' WHERE content_sha256=? AND role=? AND turn_kind='human' AND message_uid<>? AND session_uid IN (SELECT session_uid FROM idx_sessions WHERE cwd=?)`, hash, m.Role, m.MessageUID, cwd); err != nil {
					return err
				}
			}
			sessionLastSeq, sessionChanged = *globalSeq, true
			stats.MessagesWritten++
		case prev.hash != hash:
			*globalSeq++
			*sinceMerge++
			if _, err := tx.ExecContext(ctx, `UPDATE idx_messages SET ordinal=?,turn_kind=?,created_at=?,dialogue_text=?,byte_len=?,content_sha256=?,index_seq=?,locator_kind=?,source_file_id=?,source_locator=? WHERE message_uid=?`,
				effOrd, turnKind, m.CreatedAt, m.DialogueText, len(m.DialogueText), hash, *globalSeq, locKind, fileID, locJSON, m.MessageUID); err != nil {
				return fmt.Errorf("update idx_messages %s: %w", m.MessageUID, err)
			}
			sessionLastSeq, sessionChanged = *globalSeq, true
			stats.MessagesWritten++
		case prev.ord != effOrd || prev.turn != turnKind || prev.locKind != locKind || prev.srcFID != fileID || prev.locJSON != locJSON:
			if _, err := tx.ExecContext(ctx, `UPDATE idx_messages SET ordinal=?,turn_kind=?,locator_kind=?,source_file_id=?,source_locator=? WHERE message_uid=?`, effOrd, turnKind, locKind, fileID, locJSON, m.MessageUID); err != nil {
				return err
			}
		}
	}

	toDelete := map[string]bool{}
	for _, wuid := range sess.WithdrawnUIDs {
		if _, ok := existing[wuid]; ok {
			toDelete[wuid] = true
		}
	}
	if fullScan {
		for oldUID := range existingFromFile {
			if !seenUIDs[oldUID] {
				toDelete[oldUID] = true
			}
		}
	}
	for delUID := range toDelete {
		res, err := tx.ExecContext(ctx, `DELETE FROM idx_messages WHERE message_uid=?`, delUID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			*globalSeq++
			sessionRetractSeq, sessionLastSeq, sessionChanged = *globalSeq, *globalSeq, true
			stats.MessagesRemoved++
		}
	}

	if sessionChanged || fullScan {
		nextRev := max(prevRev, 1)
		if existed && sessionChanged {
			nextRev++
		}
		if err := updateSessionAggTx(ctx, tx, sess.SessionUID, nextRev, fullScan, startedAt, endedAt, sessionLastSeq, sessionRetractSeq, now); err != nil {
			return err
		}
	}
	if sessionChanged {
		stats.SessionsUpdated++
		if cwd != "" {
			cwdSet[cwd] = true
		}
	}
	return nil
}

func updateSessionAggTx(ctx context.Context, tx *sql.Tx, suid string, nextRev int, recomputeBounds bool, startedAt, endedAt string, lastSeq, retractSeq int64, now string) error {
	var msgCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM idx_messages WHERE session_uid=?`, suid).Scan(&msgCount); err != nil {
		return err
	}
	if recomputeBounds {
		var err error
		startedAt, endedAt, err = recomputeSessionTimeBoundsTx(ctx, tx, suid)
		if err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE idx_sessions SET message_count=?,transcript_revision=?,started_at=?,ended_at=?,last_index_seq=?,retracted_seq=?,updated_at=? WHERE session_uid=?`, msgCount, nextRev, startedAt, endedAt, lastSeq, retractSeq, now, suid)
	return err
}

func retractFileSessionsTx(ctx context.Context, tx *sql.Tx, fileID int64, keep map[string]bool, now string, globalSeq *int64, stats *CommitStats, cwdSet map[string]bool) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT session_uid FROM idx_messages WHERE source_file_id=?`, fileID)
	if err != nil {
		return err
	}
	var suids []string
	for rows.Next() {
		var u string
		if rows.Scan(&u) == nil && u != "" && !keep[u] {
			suids = append(suids, u)
		}
	}
	rows.Close()
	for _, suid := range suids {
		res, err := tx.ExecContext(ctx, `DELETE FROM idx_messages WHERE session_uid=? AND source_file_id=?`, suid, fileID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			*globalSeq++
			stats.MessagesRemoved += int(n)
			stats.SessionsUpdated++
			var scwd string
			var prevRev int
			_ = tx.QueryRowContext(ctx, `SELECT cwd,transcript_revision FROM idx_sessions WHERE session_uid=?`, suid).Scan(&scwd, &prevRev)
			_ = updateSessionAggTx(ctx, tx, suid, max(prevRev, 1)+1, true, "", "", *globalSeq, *globalSeq, now)
			if scwd != "" {
				cwdSet[scwd] = true
			}
		}
	}
	return nil
}

func (s *Store) mergeFTS(ctx context.Context) error {
	for _, tbl := range []string{"idx_messages_fts", "idx_messages_trigram", "idx_messages_cjk", "idx_doc_sections_fts", "idx_doc_sections_trigram", "idx_doc_sections_cjk"} {
		_, _ = s.db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s(%s,rank) VALUES ('merge',64)`, tbl, tbl))
	}
	_, err := s.db.ExecContext(ctx, `UPDATE idx_meta SET value='0',updated_at=? WHERE key='inserted_since_merge'`, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) Repair(ctx context.Context) (ftsOK bool, err error) {
	ftsOK = true
	for _, tbl := range []string{"idx_messages_fts", "idx_messages_trigram", "idx_messages_cjk", "idx_doc_sections_fts", "idx_doc_sections_trigram", "idx_doc_sections_cjk"} {
		var exists int
		if s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name=?`, tbl).Scan(&exists) != nil || exists == 0 {
			continue
		}
		if _, ierr := s.db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s(%s) VALUES ('integrity-check')`, tbl, tbl)); ierr != nil {
			ftsOK = false
			if _, rerr := s.db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s(%s) VALUES ('rebuild')`, tbl, tbl)); rerr != nil {
				return false, fmt.Errorf("rebuild %s: %w", tbl, rerr)
			}
		}
	}
	_, _ = s.db.ExecContext(ctx, `PRAGMA incremental_vacuum(256); PRAGMA optimize; PRAGMA wal_checkpoint(PASSIVE);`)
	return ftsOK, nil
}

func (s *Store) Status(ctx context.Context, repair bool) (StatusReport, error) {
	rep := StatusReport{SchemaVersion: SchemaVersion, DBPath: s.path, Agents: []AgentStats{}}
	if repair {
		ok, err := s.Repair(ctx)
		if err != nil {
			return rep, err
		}
		rep.Repaired, rep.FTSIntegrityOK = true, &ok
	}
	if fi, err := os.Stat(s.path); err == nil {
		rep.DBSizeBytes = fi.Size()
	}
	rep.IndexGeneration, _ = s.Generation(ctx)
	var seqStr string
	_ = s.db.QueryRowContext(ctx, `SELECT value FROM idx_meta WHERE key='global_index_seq'`).Scan(&seqStr)
	rep.GlobalIndexSeq, _ = strconv.ParseInt(seqStr, 10, 64)
	_ = s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM idx_files),(SELECT COUNT(*) FROM idx_sessions),(SELECT COUNT(*) FROM idx_messages)`).Scan(&rep.Files, &rep.Sessions, &rep.Messages)
	_ = s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM idx_docs WHERE status='active'),(SELECT COUNT(*) FROM idx_doc_sections),(SELECT COUNT(*) FROM idx_route_stores WHERE enabled=1)`).Scan(&rep.Docs, &rep.DocSections, &rep.RouteStores)
	if rows, err := s.db.QueryContext(ctx, `SELECT s.agent,(SELECT COUNT(*) FROM idx_files f WHERE f.agent=s.agent),COUNT(DISTINCT s.session_uid),COALESCE(SUM(s.message_count),0) FROM idx_sessions s GROUP BY s.agent ORDER BY s.agent`); err == nil {
		defer rows.Close()
		for rows.Next() {
			var a AgentStats
			if rows.Scan(&a.Agent, &a.Files, &a.Sessions, &a.Messages) == nil {
				rep.Agents = append(rep.Agents, a)
			}
		}
	}
	return rep, nil
}

func dedupStrings(in []string) []string {
	seen, out := make(map[string]bool, len(in)), make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func sortedTrueKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func encodeLocatorJSON(m map[string]any) string {
	if len(m) > 0 {
		if b, err := json.Marshal(m); err == nil {
			return string(b)
		}
	}
	return "{}"
}

func compareTimestampStrings(a, b string) int {
	if a == b {
		return 0
	}
	if len(a) >= 20 && len(b) >= 20 && a[len(a)-1] == 'Z' && b[len(b)-1] == 'Z' && a[10] == 'T' && b[10] == 'T' {
		return strings.Compare(a, b)
	}
	if ta, okA := parseTimestampUTC(a); okA {
		if tb, okB := parseTimestampUTC(b); okB {
			return ta.Compare(tb)
		}
	}
	return strings.Compare(a, b)
}

func parseTimestampUTC(s string) (time.Time, bool) {
	if s = strings.TrimSpace(s); s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func restoreMessageTimeTx(ctx context.Context, tx *sql.Tx, fileID int64, sessionUID string, msg MessageInput, hash string) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE idx_messages SET created_at=?
		WHERE message_uid=? AND session_uid=? AND content_sha256=? AND created_at='' AND COALESCE(source_file_id,0)=?`,
		msg.CreatedAt, msg.MessageUID, sessionUID, hash, fileID)
	if err != nil {
		return false, fmt.Errorf("restore indexed message timestamp: %w", err)
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (s *Store) restoreLogTimes(ctx context.Context, cp FileCheckpoint, version int, sessions []SessionInput) error {
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, `UPDATE idx_files SET parser_version=?
			WHERE file_id=? AND inode=? AND parser_version=? AND byte_offset=?`,
			version, cp.FileID, cp.Inode, cp.ParserVersion, cp.ByteOffset)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("timestamp repair: stale file checkpoint")
		}
		for _, sess := range sessions {
			changed := false
			for _, m := range sess.Messages {
				if m.CreatedAt == "" {
					continue
				}
				updated, err := restoreMessageTimeTx(ctx, tx, cp.FileID, sess.SessionUID, m, ContentSHA256(m.DialogueText))
				if err != nil {
					return err
				}
				changed = changed || updated
			}
			if !changed {
				continue
			}
			start, end, err := recomputeSessionTimeBoundsTx(ctx, tx, sess.SessionUID)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE idx_sessions SET started_at=?,ended_at=? WHERE session_uid=?`, start, end, sess.SessionUID); err != nil {
				return err
			}
		}
		return nil
	})
	s.invalidateCheckpointCache()
	return err
}

func recomputeSessionTimeBoundsTx(ctx context.Context, tx *sql.Tx, sessionUID string) (startedAt, endedAt string, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT created_at FROM idx_messages WHERE session_uid=? AND created_at<>''`, sessionUID)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	for rows.Next() {
		var ts string
		if err := rows.Scan(&ts); err != nil {
			return "", "", err
		}
		if startedAt == "" || compareTimestampStrings(ts, startedAt) < 0 {
			startedAt = ts
		}
		if endedAt == "" || compareTimestampStrings(ts, endedAt) > 0 {
			endedAt = ts
		}
	}
	return startedAt, endedAt, rows.Err()
}

func (s *Store) CanonicalizeStoredCWDs(ctx context.Context) (int, error) {
	var dv, curSeq int64
	var seqStr string
	_ = s.db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&dv)
	_ = s.db.QueryRowContext(ctx, `SELECT value FROM idx_meta WHERE key='global_index_seq'`).Scan(&seqStr)
	curSeq, _ = strconv.ParseInt(seqStr, 10, 64)
	s.mu.Lock()
	if s.canonReady && s.lastCanonSeq == curSeq && s.lastCanonDV == dv {
		s.mu.Unlock()
		return 0, nil
	}
	s.mu.Unlock()

	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT cwd FROM idx_sessions WHERE cwd<>''`)
	if err != nil {
		return 0, err
	}
	var pairs [][2]string
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) == nil && raw != "" {
			if canon := CanonicalCWD(raw); canon != "" && canon != raw {
				pairs = append(pairs, [2]string{raw, canon})
			}
		}
	}
	rows.Close()
	if len(pairs) == 0 {
		s.mu.Lock()
		s.lastCanonSeq, s.lastCanonDV, s.canonReady = curSeq, dv, true
		s.mu.Unlock()
		return 0, nil
	}
	updated := 0
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for _, p := range pairs {
			res, err := tx.ExecContext(ctx, `UPDATE idx_sessions SET cwd=?,updated_at=? WHERE cwd=?`, p[1], now, p[0])
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				updated += int(n)
			}
		}
		return nil
	})
	if err == nil {
		s.mu.Lock()
		s.lastCanonSeq, s.lastCanonDV, s.canonReady = curSeq, dv, true
		s.mu.Unlock()
	}
	return updated, err
}

func (s *Store) RetractFilesByIDs(ctx context.Context, fileIDs []int64, markMissing bool) (CommitStats, error) {
	if len(fileIDs) == 0 {
		return CommitStats{}, nil
	}
	defer s.invalidateCheckpointCache()
	var stats CommitStats
	return stats, s.withTx(ctx, func(tx *sql.Tx) error {
		gen, globalSeq, _, err := readMetaSeqsTx(ctx, tx)
		if err != nil {
			return err
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		stats = CommitStats{Generation: gen}
		cwdSet := map[string]bool{}
		for _, fid := range fileIDs {
			if err := retractFileSessionsTx(ctx, tx, fid, nil, now, &globalSeq, &stats, cwdSet); err != nil {
				return err
			}
			if markMissing {
				_, _ = tx.ExecContext(ctx, `UPDATE idx_files SET lifecycle_state='missing',byte_offset=0,size_bytes=0,updated_at=? WHERE file_id=?`, now, fid)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE idx_meta SET value=?,updated_at=? WHERE key='global_index_seq'`, strconv.FormatInt(globalSeq, 10), now); err != nil {
			return err
		}
		stats.GlobalSeq, stats.TouchedCWDs = globalSeq, sortedTrueKeys(cwdSet)
		return nil
	})
}
