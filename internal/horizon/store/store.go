package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

var ErrConflict = errors.New("Record revision changed; refresh before saving")

const (
	emptyRevision = "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"
	EmptyRevision = emptyRevision
)

type Upsert struct {
	RecordJSON string `json:"recordJSON"`
	SearchText string `json:"searchText"`
	VectorText string `json:"vectorText"`
}

type PutRequest struct {
	pendingDocuments []string
	ExpectedRevision *string                                                 `json:"expectedRevision"`
	Upsert           []Upsert                                                `json:"upsert"`
	Delete           []string                                                `json:"delete"`
	OnTxCommit       func(ctx context.Context, tx *sql.Tx, rev string) error `json:"-"`
}

type GetRequest struct {
	Revision string   `json:"revision,omitempty"`
	IDs      []string `json:"ids,omitempty"`
}

type Snapshot struct {
	Revision string   `json:"revision"`
	Records  []string `json:"records"`
}

type record struct {
	ID                          string                     `json:"id"`
	Kind                        string                     `json:"kind"`
	Scope                       string                     `json:"scope"`
	Content                     string                     `json:"content"`
	WorkspaceID                 *string                    `json:"workspaceId"`
	SessionID                   *string                    `json:"sessionId"`
	Date                        *string                    `json:"date"`
	State                       string                     `json:"state"`
	CreatedAt                   string                     `json:"createdAt"`
	Data                        map[string]json.RawMessage `json:"data"`
	Raw, SearchText, VectorText string                     `json:"-"`
	SearchLower                 string                     `json:"-"`
	Seq                         int64                      `json:"-"`
	VersionID                   int64                      `json:"-"`
	WriteRevision               int64                      `json:"-"`
	TokenCount                  int                        `json:"-"`
	HasContent                  bool                       `json:"-"`
}

func trimRawJSONSpace(raw json.RawMessage) json.RawMessage {
	s := 0
	e := len(raw)
	for s < e && (raw[s] == ' ' || raw[s] == '\t' || raw[s] == '\n' || raw[s] == '\r') {
		s++
	}
	for e > s && (raw[e-1] == ' ' || raw[e-1] == '\t' || raw[e-1] == '\n' || raw[e-1] == '\r') {
		e--
	}
	return raw[s:e]
}

func unmarshalFastJSONString(raw json.RawMessage, dst *string) error {
	trimmed := trimRawJSONSpace(raw)
	if len(trimmed) == 4 && string(trimmed) == "null" {
		*dst = ""
		return nil
	}
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		inner := trimmed[1 : len(trimmed)-1]
		if bytes.IndexByte(inner, '\\') < 0 && bytes.IndexByte(inner, '"') < 0 && utf8.Valid(inner) {
			hasCtrl := false
			for i := 0; i < len(inner); i++ {
				if inner[i] < 0x20 {
					hasCtrl = true
					break
				}
			}
			if !hasCtrl {
				*dst = string(inner)
				return nil
			}
		}
	}
	return json.Unmarshal(trimmed, dst)
}

func unmarshalFastJSONOptString(raw json.RawMessage, dst **string) error {
	trimmed := trimRawJSONSpace(raw)
	if len(trimmed) == 4 && string(trimmed) == "null" {
		*dst = nil
		return nil
	}
	var s string
	if err := unmarshalFastJSONString(trimmed, &s); err != nil {
		return err
	}
	*dst = &s
	return nil
}

func (r *record) decode(raw string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return err
	}
	if v, ok := fields["id"]; ok {
		if err := unmarshalFastJSONString(v, &r.ID); err != nil {
			return err
		}
	}
	if v, ok := fields["kind"]; ok {
		if err := unmarshalFastJSONString(v, &r.Kind); err != nil {
			return err
		}
	}
	if v, ok := fields["scope"]; ok {
		if err := unmarshalFastJSONString(v, &r.Scope); err != nil {
			return err
		}
	}
	if v, ok := fields["content"]; ok {
		if err := unmarshalFastJSONString(v, &r.Content); err != nil {
			return err
		}
		r.HasContent = true
	}
	if v, ok := fields["workspaceId"]; ok {
		if err := unmarshalFastJSONOptString(v, &r.WorkspaceID); err != nil {
			return err
		}
	}
	if v, ok := fields["sessionId"]; ok {
		if err := unmarshalFastJSONOptString(v, &r.SessionID); err != nil {
			return err
		}
	}
	if v, ok := fields["date"]; ok {
		if err := unmarshalFastJSONOptString(v, &r.Date); err != nil {
			return err
		}
	}
	if v, ok := fields["state"]; ok {
		if err := unmarshalFastJSONString(v, &r.State); err != nil {
			return err
		}
	}
	if v, ok := fields["createdAt"]; ok {
		if err := unmarshalFastJSONString(v, &r.CreatedAt); err != nil {
			return err
		}
	}
	if v, ok := fields["data"]; ok {
		if err := json.Unmarshal(v, &r.Data); err != nil {
			return err
		}
	}
	return nil
}

type Store struct {
	db                *sql.DB
	readers           *sql.DB
	unifiedReaders    *sql.DB
	dir               string
	path              string
	readonly          bool
	unified           bool
	auxMu             sync.Mutex
	auxDB             *sql.DB
	auxReaders        *sql.DB
	cache             *queryCache
	fts               bool
	running           atomic.Bool
	logf              atomic.Pointer[func(format string, args ...any)]
	sessionCache      sessionCache
	sessionBuilds     atomic.Int64
	unchanged         func() error
	hasAttachments    atomic.Bool
	hasAnyAttachments atomic.Bool
	extractionsMu     sync.Mutex
	extractionsReady  atomic.Bool
}

func (s *Store) HasAnyAttachments() bool {
	return s != nil && s.hasAnyAttachments.Load()
}

func (s *Store) refreshAttachmentFlag() {
	if s == nil || s.db == nil {
		return
	}
	var count int
	if err := s.readDB().QueryRow(
		`SELECT count(*) FROM source_attachments WHERE revoked_at = '' AND record_id != ''`,
	).Scan(&count); err == nil {
		s.hasAttachments.Store(count > 0)
	}
	var total int
	if err := s.readDB().QueryRow(
		`SELECT count(*) FROM source_attachments`,
	).Scan(&total); err == nil {
		s.hasAnyAttachments.Store(total > 0)
	}
}

func (s *Store) ReadOnly() bool { return s.readonly }

func Open(directory string, readonly bool) (*Store, error) {
	if IsUnifiedDir(directory) {
		return OpenUnified(directory, readonly)
	}
	if !readonly {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, err
		}
	}
	path, err := filepath.Abs(filepath.Join(directory, "records.db"))
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", sqliteDSN(path, readonly))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, dir: filepath.Dir(path), path: path, readonly: readonly}
	if err = db.Ping(); err == nil && !readonly {
		err = s.initialize()
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	var tables int
	if err = db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name IN ('lexical_documents','lexical_terms')").Scan(&tables); err != nil {
		db.Close()
		return nil, err
	}
	s.fts = tables == 2
	s.refreshAttachmentFlag()
	return s, nil
}

func sqliteDSN(path string, readonly bool) string {
	q := url.Values{}
	q.Set("_pragma", "busy_timeout(10000)")
	q.Set("_txlock", "immediate")
	if readonly {
		q.Set("mode", "ro")
	}
	return SQLiteURI(path, q)
}

func (s *Store) readDB() *sql.DB {
	if s.readers != nil {
		return s.readers
	}
	if s.unifiedReaders != nil {
		return s.unifiedReaders
	}
	return s.db
}

func (s *Store) initialize() error {
	_, err := s.db.Exec(`PRAGMA journal_mode=WAL;
PRAGMA journal_size_limit=2097152;
PRAGMA wal_autocheckpoint=200;
PRAGMA cache_size=-1000;
CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS record_versions(
 id TEXT NOT NULL, seq INTEGER NOT NULL, rev_from INTEGER NOT NULL, rev_to INTEGER,
 record_json TEXT NOT NULL, search_text TEXT NOT NULL, vector_text TEXT NOT NULL,
 kind TEXT NOT NULL, scope TEXT NOT NULL, workspace_id TEXT, session_id TEXT,
 date TEXT, state TEXT NOT NULL, status_json TEXT, created_at TEXT NOT NULL,
 PRIMARY KEY(id,rev_from));
CREATE INDEX IF NOT EXISTS record_versions_revision ON record_versions(rev_from,rev_to,seq);
CREATE UNIQUE INDEX IF NOT EXISTS record_versions_current ON record_versions(id) WHERE rev_to IS NULL;
CREATE TABLE IF NOT EXISTS embeddings(text_hash TEXT NOT NULL, model TEXT NOT NULL, prefix TEXT NOT NULL,
 vector BLOB NOT NULL, PRIMARY KEY(text_hash,model,prefix));
CREATE TABLE IF NOT EXISTS lexical_documents(version_id INTEGER PRIMARY KEY, tokens TEXT NOT NULL, token_count INTEGER NOT NULL);
CREATE VIRTUAL TABLE IF NOT EXISTS lexical_fts USING fts5(tokens, content='lexical_documents', content_rowid='version_id',
 tokenize="unicode61 remove_diacritics 0 categories 'L* N* M* S* Co Cn' tokenchars '-_:'");
CREATE VIRTUAL TABLE IF NOT EXISTS lexical_terms USING fts5vocab(lexical_fts, 'instance');
` + derivedSchema + `
INSERT OR IGNORE INTO meta VALUES('schema','1'),('tokenizer','ts-v1'),('revision','0'),('seq','0'),
 ('digest','` + emptyRevision + `'),('revision/` + emptyRevision + `','0');`)
	if err != nil {
		return err
	}
	return migrateRecordsSchema(s.db)
}

func (s *Store) Close() error {
	if s.unifiedReaders != nil {
		_ = s.unifiedReaders.Close()
		s.unifiedReaders = nil
	}
	s.auxMu.Lock()
	if s.auxReaders != nil {
		_ = s.auxReaders.Close()
		s.auxReaders = nil
	}
	if s.auxDB != nil {
		_ = s.auxDB.Close()
		s.auxDB = nil
	}
	s.auxMu.Unlock()
	return s.db.Close()
}

type reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func revision(ctx context.Context, db reader, requested string) (int64, string, error) {
	var number string
	if requested == "" {
		var numNull sql.NullString
		err := db.QueryRowContext(
			ctx,
			"SELECT d.value, r.value FROM meta d LEFT JOIN meta r ON r.key = 'revision/' || d.value WHERE d.key = 'digest'",
		).Scan(&requested, &numNull)
		if err != nil {
			return 0, "", err
		}
		if !numNull.Valid {
			return 0, "", errors.New("Unknown record revision")
		}
		number = numNull.String
	} else {
		err := db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key=?", "revision/"+requested).Scan(&number)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", errors.New("Unknown record revision")
		}
		if err != nil {
			return 0, "", err
		}
	}
	n, err := strconv.ParseInt(number, 10, 64)
	return n, requested, err
}

func load(ctx context.Context, db reader, rev int64) ([]record, error) {
	rows, err := db.QueryContext(ctx, `SELECT record_json,search_text,vector_text,seq FROM record_versions
WHERE rev_from<=? AND (rev_to IS NULL OR rev_to>?) ORDER BY seq`, rev, rev)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []record{}
	for rows.Next() {
		var r record
		if err := rows.Scan(&r.Raw, &r.SearchText, &r.VectorText, &r.Seq); err != nil {
			return nil, err
		}
		if err := r.decode(r.Raw); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func streamCurrentRecords(ctx context.Context, db reader, rev int64, visit func(raw string) error) error {
	rows, err := db.QueryContext(ctx, `SELECT record_json FROM record_versions
WHERE rev_from<=? AND (rev_to IS NULL OR rev_to>?) ORDER BY seq`, rev, rev)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		if err := visit(raw); err != nil {
			return err
		}
	}
	return rows.Err()
}

var streamCurrent = streamCurrentRecords

func (s *Store) Get(ctx context.Context, req GetRequest) (Snapshot, error) {
	rev, hash, err := revision(ctx, s.readDB(), req.Revision)
	if err != nil {
		return Snapshot{}, err
	}
	return s.readRecords(ctx, rev, hash, req.IDs)
}

func parseUpserts(values []Upsert) ([]record, error) {
	out := make([]record, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		var r record
		if err := r.decode(value.RecordJSON); err != nil {
			return nil, fmt.Errorf("invalid record JSON: %w", err)
		}
		if r.ID == "" || r.Kind == "" || r.Scope == "" || r.State == "" || r.CreatedAt == "" || seen[r.ID] {
			return nil, errors.New("Invalid or duplicate record")
		}
		seen[r.ID] = true
		r.Raw, r.SearchText, r.VectorText = value.RecordJSON, value.SearchText, value.VectorText
		out = append(out, r)
	}
	return out, nil
}

func (s *Store) Put(ctx context.Context, req PutRequest) (string, error) {
	if s.readonly {
		return "", errors.New("records put is unavailable with --readonly")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	hash, err := s.putInTx(ctx, tx, req)
	if err != nil {
		return "", err
	}
	if req.OnTxCommit != nil {
		if err := req.OnTxCommit(ctx, tx, hash); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	s.wakeLexical()
	return hash, nil
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	if n == 1 {
		return "?"
	}
	var b strings.Builder
	b.Grow(2*n - 1)
	b.WriteByte('?')
	for i := 1; i < n; i++ {
		b.WriteString(",?")
	}
	return b.String()
}

func (s *Store) putInTx(ctx context.Context, tx *sql.Tx, req PutRequest) (string, error) {
	values, err := parseUpserts(req.Upsert)
	if err != nil {
		return "", err
	}
	rev, hash, err := revision(ctx, tx, "")
	if err != nil {
		return "", err
	}
	if req.ExpectedRevision != nil && *req.ExpectedRevision != hash {
		return "", ErrConflict
	}
	if err := checkPendingDocuments(ctx, tx, req.pendingDocuments); err != nil {
		return "", err
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, "SELECT value FROM meta WHERE key='seq'").Scan(&seq); err != nil {
		return "", err
	}
	nextRev := rev + 1
	for start := 0; start < len(req.Delete); start += 400 {
		batch := req.Delete[start:min(start+400, len(req.Delete))]
		args := make([]any, 0, len(batch)+1)
		args = append(args, nextRev)
		for _, id := range batch {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE record_versions SET rev_to=? WHERE rev_to IS NULL AND id IN ("+sqlPlaceholders(len(batch))+")", args...); err != nil {
			return "", err
		}
	}

	appendOnly := len(req.Delete) == 0
	if len(values) > 0 {
		existingSeq := make(map[string]int64)
		for start := 0; start < len(values); start += 400 {
			batch := values[start:min(start+400, len(values))]
			args := make([]any, len(batch))
			for i, r := range batch {
				args[i] = r.ID
			}
			rows, qErr := tx.QueryContext(ctx, "SELECT id, seq FROM record_versions WHERE rev_to IS NULL AND id IN ("+sqlPlaceholders(len(batch))+")", args...)
			if qErr != nil {
				return "", qErr
			}
			for rows.Next() {
				var id string
				var oldSeq int64
				if sErr := rows.Scan(&id, &oldSeq); sErr != nil {
					rows.Close()
					return "", sErr
				}
				existingSeq[id] = oldSeq
			}
			if rErr := rows.Err(); rErr != nil {
				rows.Close()
				return "", rErr
			}
			rows.Close()
		}

		if len(existingSeq) > 0 {
			appendOnly = false
			replacedIDs := make([]string, 0, len(existingSeq))
			for _, r := range values {
				if _, ok := existingSeq[r.ID]; ok {
					replacedIDs = append(replacedIDs, r.ID)
				}
			}
			for start := 0; start < len(replacedIDs); start += 400 {
				batch := replacedIDs[start:min(start+400, len(replacedIDs))]
				args := make([]any, 0, len(batch)+1)
				args = append(args, nextRev)
				for _, id := range batch {
					args = append(args, id)
				}
				if _, err := tx.ExecContext(ctx, "UPDATE record_versions SET rev_to=? WHERE rev_to IS NULL AND id IN ("+sqlPlaceholders(len(batch))+")", args...); err != nil {
					return "", err
				}
			}
		}

		for i := range values {
			if oldSeq, ok := existingSeq[values[i].ID]; ok {
				values[i].Seq = oldSeq
			} else {
				seq++
				values[i].Seq = seq
			}
		}

		const insertBatchSize = 60
		var qBuilder strings.Builder
		args := make([]any, 0, insertBatchSize*14)
		for start := 0; start < len(values); start += insertBatchSize {
			batch := values[start:min(start+insertBatchSize, len(values))]
			qBuilder.Reset()
			qBuilder.Grow(36 + len(batch)*38)
			qBuilder.WriteString("INSERT INTO record_versions VALUES")
			args = args[:0]
			for i, r := range batch {
				if i > 0 {
					qBuilder.WriteByte(',')
				}
				qBuilder.WriteString("(?,?,?,NULL,?,?,?,?,?,?,?,?,?,?,?)")
				var status any
				if v, ok := r.Data["status"]; ok {
					status = string(v)
				}
				args = append(args,
					r.ID, r.Seq, nextRev, r.Raw, r.SearchText, r.VectorText,
					r.Kind, r.Scope, r.WorkspaceID, r.SessionID, r.Date, r.State, status, r.CreatedAt,
				)
			}
			if _, err := tx.ExecContext(ctx, qBuilder.String(), args...); err != nil {
				return "", err
			}
		}
	}

	hash, err = nextDigest(ctx, tx, rev, hash, appendOnly, values)
	if err != nil {
		return "", err
	}
	nextRevStr := strconv.FormatInt(nextRev, 10)
	seqStr := strconv.FormatInt(seq, 10)
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO meta VALUES(?,?),(?,?),(?,?),(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
		"revision", nextRevStr,
		"seq", seqStr,
		"digest", hash,
		"revision/"+hash, nextRevStr,
	); err != nil {
		return "", err
	}
	if err := projectRecordsToHzInTx(ctx, tx, values, req.Delete, nextRev); err != nil {
		return "", err
	}
	return hash, nil
}

func textHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func scalarEqual(a, b json.RawMessage) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return false
	}
	switch av.(type) {
	case map[string]any, []any:
		return false
	}
	switch bv.(type) {
	case map[string]any, []any:
		return false
	}
	return av == bv
}

func lower(text string) string {
	if strings.IndexByte(text, 0xC4) >= 0 {
		return strings.ToLower(strings.ReplaceAll(text, "İ", "i\u0307"))
	}
	return strings.ToLower(text)
}
