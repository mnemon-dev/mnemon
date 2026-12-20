package store

import (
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
	"slices"
	"strconv"
	"time"
)

// TenantStorageSummary reports domain counts and digests for one verified/migrated tenant.
type TenantStorageSummary struct {
	Dir               string `json:"dir"`
	Layout            string `json:"layout"`
	SchemaVersion     int    `json:"schemaVersion,omitempty"`
	OverlayFile       string `json:"overlayFile,omitempty"`
	Revision          string `json:"revision"`
	RecordVersions    int    `json:"recordVersions"`
	ReplacedRecords   int    `json:"replacedRecords"`
	LexicalDocuments  int    `json:"lexicalDocuments"`
	DerivedMetadata   int    `json:"derivedMetadata"`
	Embeddings        int    `json:"embeddings"`
	Overlays          int    `json:"overlays"`
	Timelines         int    `json:"timelines"`
	TimelineWatermark int64  `json:"timelineWatermark"`
	Views             int    `json:"views"`
	UnbuiltViews      int    `json:"unbuiltViews,omitempty"`
	Operations        int    `json:"operations"`
	OperationSteps    int    `json:"operationSteps"`
	SourceStreams     int    `json:"sourceStreams,omitempty"`
	WriteReceipts     int    `json:"writeReceipts,omitempty"`
	SourceAttachments int    `json:"sourceAttachments,omitempty"`
	ViewVersions      int    `json:"viewVersions,omitempty"`
	AlreadyInTarget   bool   `json:"alreadyInTarget,omitempty"`
}

// StorageReport is the deterministic report returned by MigrateStorage,
// VerifyStorage, and RollbackExportStorage (ModelCalls is strictly 0).
type StorageReport struct {
	Status     string                 `json:"status"`
	Action     string                 `json:"action"`
	DataDir    string                 `json:"dataDir"`
	Tenants    []TenantStorageSummary `json:"tenants"`
	ModelCalls int                    `json:"modelCalls"`
}

func discoverTenantDirs(dataDir string) ([]string, string, error) {
	if dataDir == "" {
		return nil, "", errors.New("data directory is required")
	}
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, "", err
	}
	seen := map[string]bool{}
	var dirs []string
	addIfTenant := func(d string) {
		if seen[d] {
			return
		}
		if exists(filepath.Join(d, HorizonDBName)) ||
			exists(filepath.Join(d, RecordsDBName)) ||
			exists(filepath.Join(d, StorageManifestName)) {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	addIfTenant(absDir)
	usersDir := filepath.Join(absDir, "users")
	if entries, err := os.ReadDir(usersDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				addIfTenant(filepath.Join(usersDir, entry.Name()))
			}
		}
	}
	slices.Sort(dirs)
	return dirs, absDir, nil
}

func openMigrationSQLite(path string, readonly bool) (*sql.DB, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(ON)")
	if readonly {
		q.Set("mode", "ro")
	} else {
		q.Add("_pragma", "synchronous(NORMAL)")
	}
	db, err := sql.Open("sqlite", SQLiteURI(path, q))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func checkpointSQLiteFile(path string) error {
	if !exists(path) {
		return nil
	}
	w, err := walFile(path)
	if err != nil || (!w && !exists(path+"-wal")) {
		return err
	}
	db, err := openMigrationSQLite(path, false)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`)
	return err
}

func sqliteTableExists(ctx context.Context, q reader, table string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type IN ('table','view') AND name = ?`, table).Scan(&n)
	return n > 0, err
}

func sqliteTableColumns(ctx context.Context, q reader, table string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, fmt.Sprintf(`SELECT name FROM pragma_table_info('%s')`, table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func removeSQLiteFiles(path string) {
	_ = os.Remove(path)
	_ = os.Remove(path + "-wal")
	_ = os.Remove(path + "-shm")
}

func archiveSQLiteFile(srcPath, suffix string) error {
	if !exists(srcPath) {
		return nil
	}
	if err := checkpointSQLiteFile(srcPath); err != nil {
		return err
	}
	dstPath := srcPath + suffix
	removeSQLiteFiles(dstPath)
	if err := os.Rename(srcPath, dstPath); err != nil {
		return err
	}
	_ = os.Remove(srcPath + "-wal")
	_ = os.Remove(srcPath + "-shm")
	_ = os.Chmod(dstPath, 0o600)
	return nil
}

func computeReadOnlyDigest(ctx context.Context, q reader, rev int64) (string, error) {
	h := sha256.New()
	h.Write([]byte("["))
	first := true
	err := streamCurrentRecords(ctx, q, rev, func(raw string) error {
		if !first {
			h.Write([]byte(","))
		}
		h.Write([]byte(raw))
		first = false
		return nil
	})
	if err != nil {
		return "", err
	}
	h.Write([]byte("]"))
	return hex.EncodeToString(h.Sum(nil)), nil
}

func initUnifiedFile(path string) (*sql.DB, error) {
	removeSQLiteFiles(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	db, err := openMigrationSQLite(path, false)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, path: path, unified: true}
	if err := s.initializeUnified(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM meta;`); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func copyRecordsDomain(ctx context.Context, src *sql.DB, dstTx *sql.Tx) error {
	// 1. meta
	metaRows, err := src.QueryContext(ctx, `SELECT key, value FROM meta ORDER BY key`)
	if err != nil {
		return fmt.Errorf("read meta: %w", err)
	}
	for metaRows.Next() {
		var k, v string
		if err := metaRows.Scan(&k, &v); err != nil {
			metaRows.Close()
			return err
		}
		if _, err := dstTx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES(?, ?)`, k, v); err != nil {
			metaRows.Close()
			return fmt.Errorf("insert meta %q: %w", k, err)
		}
	}
	if err := metaRows.Err(); err != nil {
		metaRows.Close()
		return err
	}
	metaRows.Close()

	// 2. record_versions WITH EXPLICIT rowid so Head.Version, TimelineState.Watermark,
	// SourceProgress.Version, and lexical_documents.version_id remain 100% identical!
	rvRows, err := src.QueryContext(ctx,
		`SELECT rowid, id, seq, rev_from, rev_to, record_json, search_text, vector_text,
		        kind, scope, workspace_id, session_id, date, state, status_json, created_at
		 FROM record_versions ORDER BY rowid ASC`)
	if err != nil {
		return fmt.Errorf("read record_versions: %w", err)
	}
	stmtRV, err := dstTx.PrepareContext(ctx,
		`INSERT INTO record_versions(rowid, id, seq, rev_from, rev_to, record_json, search_text, vector_text,
		                             kind, scope, workspace_id, session_id, date, state, status_json, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		rvRows.Close()
		return err
	}
	defer stmtRV.Close()
	for rvRows.Next() {
		var (
			rowid, seq, revFrom int64
			revTo               sql.NullInt64
			id, recJSON         string
			searchTxt, vecTxt   string
			kind, scope         string
			wsID, sessID, date  sql.NullString
			state               string
			statusJSON          sql.NullString
			createdAt           string
		)
		if err := rvRows.Scan(
			&rowid, &id, &seq, &revFrom, &revTo, &recJSON, &searchTxt, &vecTxt,
			&kind, &scope, &wsID, &sessID, &date, &state, &statusJSON, &createdAt,
		); err != nil {
			rvRows.Close()
			return err
		}
		if _, err := stmtRV.ExecContext(ctx,
			rowid, id, seq, revFrom, revTo, recJSON, searchTxt, vecTxt,
			kind, scope, wsID, sessID, date, state, statusJSON, createdAt,
		); err != nil {
			rvRows.Close()
			return fmt.Errorf("insert record_version rowid=%d: %w", rowid, err)
		}
	}
	if err := rvRows.Err(); err != nil {
		rvRows.Close()
		return err
	}
	rvRows.Close()

	// 3. embeddings
	if hasEmb, err := sqliteTableExists(ctx, src, "embeddings"); err != nil {
		return err
	} else if hasEmb {
		rows, err := src.QueryContext(ctx, `SELECT text_hash, model, prefix, vector FROM embeddings ORDER BY text_hash, model, prefix`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var th, model, prefix string
			var vec []byte
			if err := rows.Scan(&th, &model, &prefix, &vec); err != nil {
				rows.Close()
				return err
			}
			if _, err := dstTx.ExecContext(ctx, `INSERT INTO embeddings(text_hash, model, prefix, vector) VALUES(?, ?, ?, ?)`, th, model, prefix, vec); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	// 4. derived_metadata
	if hasDerived, err := sqliteTableExists(ctx, src, "derived_metadata"); err != nil {
		return err
	} else if hasDerived {
		rows, err := src.QueryContext(ctx, `SELECT source, id, version, meta FROM derived_metadata ORDER BY source, id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var source, id, meta string
			var version int64
			if err := rows.Scan(&source, &id, &version, &meta); err != nil {
				rows.Close()
				return err
			}
			if _, err := dstTx.ExecContext(ctx, `INSERT INTO derived_metadata(source, id, version, meta) VALUES(?, ?, ?, ?)`, source, id, version, meta); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	// 5. lexical_documents + FTS5 deterministic mechanical rebuild (0 model calls)
	if hasLex, err := sqliteTableExists(ctx, src, "lexical_documents"); err != nil {
		return err
	} else if hasLex {
		rows, err := src.QueryContext(ctx, `SELECT version_id, tokens, token_count FROM lexical_documents ORDER BY version_id ASC`)
		if err != nil {
			return err
		}
		stmtLex, err := dstTx.PrepareContext(ctx, `INSERT INTO lexical_documents(version_id, tokens, token_count) VALUES(?, ?, ?)`)
		if err != nil {
			rows.Close()
			return err
		}
		defer stmtLex.Close()
		count := 0
		for rows.Next() {
			var versionID int64
			var tokens string
			var tokenCount int
			if err := rows.Scan(&versionID, &tokens, &tokenCount); err != nil {
				rows.Close()
				return err
			}
			if _, err := stmtLex.ExecContext(ctx, versionID, tokens, tokenCount); err != nil {
				rows.Close()
				return err
			}
			count++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if count > 0 {
			if _, err := dstTx.ExecContext(ctx, `INSERT INTO lexical_fts(lexical_fts) VALUES('rebuild')`); err != nil {
				return fmt.Errorf("rebuild lexical_fts: %w", err)
			}
		}
	}

	// 6. source_streams
	if hasStreams, err := sqliteTableExists(ctx, src, "source_streams"); err != nil {
		return err
	} else if hasStreams {
		rows, err := src.QueryContext(ctx,
			`SELECT source_id, stream_id, committed_bytes, prefix_digest, next_seq, latest_version, updated_at
			 FROM source_streams ORDER BY source_id, stream_id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sid, stID, pfx, latest, upd string
			var committed, nextSeq int64
			if err := rows.Scan(&sid, &stID, &committed, &pfx, &nextSeq, &latest, &upd); err != nil {
				rows.Close()
				return err
			}
			if _, err := dstTx.ExecContext(ctx,
				`INSERT INTO source_streams(source_id, stream_id, committed_bytes, prefix_digest, next_seq, latest_version, updated_at)
				 VALUES(?, ?, ?, ?, ?, ?, ?)`,
				sid, stID, committed, pfx, nextSeq, latest, upd,
			); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	// 7. write_receipts
	if hasWr, err := sqliteTableExists(ctx, src, "write_receipts"); err != nil {
		return err
	} else if hasWr {
		rows, err := src.QueryContext(ctx,
			`SELECT receipt_id, op_id, action, source_id, request_digest, revision, response_json, created_at
			 FROM write_receipts ORDER BY rowid ASC`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var rID, action, sid, reqDig, rev, respJSON, createdAt string
			var opID sql.NullString
			if err := rows.Scan(&rID, &opID, &action, &sid, &reqDig, &rev, &respJSON, &createdAt); err != nil {
				rows.Close()
				return err
			}
			if _, err := dstTx.ExecContext(ctx,
				`INSERT INTO write_receipts(receipt_id, op_id, action, source_id, request_digest, revision, response_json, created_at)
				 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
				rID, opID, action, sid, reqDig, rev, respJSON, createdAt,
			); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	// 8. source_attachments
	if hasAtt, err := sqliteTableExists(ctx, src, "source_attachments"); err != nil {
		return err
	} else if hasAtt {
		rows, err := src.QueryContext(ctx,
			`SELECT attachment_id, target_source_id, origin_source_id, record_id, record_version, record_hash, mandatory, supersedes_id, revoked_at, created_at
			 FROM source_attachments ORDER BY rowid ASC`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var attID, tgtID, origID, recID, recHash, supID, revAt, createdAt string
			var recVer, mandatory int64
			if err := rows.Scan(&attID, &tgtID, &origID, &recID, &recVer, &recHash, &mandatory, &supID, &revAt, &createdAt); err != nil {
				rows.Close()
				return err
			}
			if _, err := dstTx.ExecContext(ctx,
				`INSERT INTO source_attachments(attachment_id, target_source_id, origin_source_id, record_id, record_version, record_hash, mandatory, supersedes_id, revoked_at, created_at)
				 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				attID, tgtID, origID, recID, recVer, recHash, mandatory, supID, revAt, createdAt,
			); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	return nil
}

func copyOverlayDomain(ctx context.Context, src *sql.DB, dstTx *sql.Tx, ignoreDuplicates bool) error {
	insertVerb := "INSERT"
	if ignoreDuplicates {
		insertVerb = "INSERT OR IGNORE"
	}
	if hasOverlays, err := sqliteTableExists(ctx, src, "overlays"); err != nil {
		return err
	} else if hasOverlays {
		rows, err := src.QueryContext(ctx, `SELECT scope, token, payload FROM overlays ORDER BY scope`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var scope, token, payload string
			if err := rows.Scan(&scope, &token, &payload); err != nil {
				rows.Close()
				return err
			}
			if token != reference("index", payload).Hash {
				rows.Close()
				return fmt.Errorf("overlay scope %s token digest mismatch", scope)
			}
			if _, err := dstTx.ExecContext(ctx, insertVerb+` INTO overlays(scope, token, payload) VALUES(?, ?, ?)`, scope, token, payload); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	if hasTimelines, err := sqliteTableExists(ctx, src, "timelines"); err != nil {
		return err
	} else if hasTimelines {
		rows, err := src.QueryContext(ctx, `SELECT scope, token, payload FROM timelines ORDER BY scope`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var scope, token, payload string
			if err := rows.Scan(&scope, &token, &payload); err != nil {
				rows.Close()
				return err
			}
			if token != reference("timelines", payload).Hash {
				rows.Close()
				return fmt.Errorf("timelines scope %s token digest mismatch", scope)
			}
			var ts TimelineState
			if err := json.Unmarshal([]byte(payload), &ts); err != nil {
				rows.Close()
				return fmt.Errorf("timelines scope %s invalid JSON: %w", scope, err)
			}
			if err := ts.Normalize(); err != nil {
				rows.Close()
				return fmt.Errorf("timelines scope %s invalid state: %w", scope, err)
			}
			if _, err := dstTx.ExecContext(ctx, insertVerb+` INTO timelines(scope, token, payload) VALUES(?, ?, ?)`, scope, token, payload); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	return nil
}

func copyViewsAuxDomain(ctx context.Context, src *sql.DB, dstTx *sql.Tx, forRollback bool) error {
	if hasViews, err := sqliteTableExists(ctx, src, "views"); err != nil {
		return err
	} else if hasViews {
		rows, err := src.QueryContext(ctx, `SELECT id, scope, token, payload FROM views ORDER BY id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, scope, token, payload string
			if err := rows.Scan(&id, &scope, &token, &payload); err != nil {
				rows.Close()
				return err
			}
			if token != reference("view", payload).Hash {
				rows.Close()
				return fmt.Errorf("view %q token digest mismatch", id)
			}
			if _, err := dstTx.ExecContext(ctx, `INSERT INTO views(id, scope, token, payload) VALUES(?, ?, ?, ?)`, id, scope, token, payload); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	if hasOps, err := sqliteTableExists(ctx, src, "operations"); err != nil {
		return err
	} else if hasOps {
		cols, err := sqliteTableColumns(ctx, src, "operations")
		if err != nil {
			return err
		}
		wrExpr := "''"
		if cols["write_receipt_id"] {
			wrExpr = "write_receipt_id"
		}
		rows, err := src.QueryContext(ctx,
			`SELECT op_id, target_kind, target_id, request_digest, state, result_version, `+wrExpr+`, result_json, settled_watermarks_json, error, created_at, updated_at
			 FROM operations ORDER BY rowid ASC`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var opID, tKind, tID, reqDig, state, resVer, wrID, resJSON, wmJSON, errText, createdAt, updatedAt string
			if err := rows.Scan(&opID, &tKind, &tID, &reqDig, &state, &resVer, &wrID, &resJSON, &wmJSON, &errText, &createdAt, &updatedAt); err != nil {
				rows.Close()
				return err
			}
			if _, err := dstTx.ExecContext(ctx,
				`INSERT INTO operations(op_id, target_kind, target_id, request_digest, state, result_version, write_receipt_id, result_json, settled_watermarks_json, error, created_at, updated_at)
				 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				opID, tKind, tID, reqDig, state, resVer, wrID, resJSON, wmJSON, errText, createdAt, updatedAt,
			); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	if hasSteps, err := sqliteTableExists(ctx, src, "ops_steps"); err != nil {
		return err
	} else if hasSteps {
		cols, err := sqliteTableColumns(ctx, src, "ops_steps")
		if err != nil {
			return err
		}
		pkExpr, ctExpr := "''", "''"
		if cols["provider_kind"] {
			pkExpr = "provider_kind"
		}
		if cols["call_type"] {
			ctExpr = "call_type"
		}
		rows, err := src.QueryContext(ctx,
			`SELECT op_id, step_index, step_kind, state, reserved_cost, settled_cost, currency, budget_hold_id, watermark, `+pkExpr+`, `+ctExpr+`, updated_at
			 FROM ops_steps ORDER BY op_id ASC, step_index ASC`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var opID, kind, state, currency, holdID, watermark, provKind, callType, updatedAt string
			var idx int
			var reserved, settled float64
			if err := rows.Scan(&opID, &idx, &kind, &state, &reserved, &settled, &currency, &holdID, &watermark, &provKind, &callType, &updatedAt); err != nil {
				rows.Close()
				return err
			}
			if _, err := dstTx.ExecContext(ctx,
				`INSERT INTO ops_steps(op_id, step_index, step_kind, state, reserved_cost, settled_cost, currency, budget_hold_id, watermark, provider_kind, call_type, updated_at)
				 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				opID, idx, kind, state, reserved, settled, currency, holdID, watermark, provKind, callType, updatedAt,
			); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	if hasVV, err := sqliteTableExists(ctx, src, "view_versions"); err != nil {
		return err
	} else if hasVV {
		vvCols, err := sqliteTableColumns(ctx, src, "view_versions")
		if err != nil {
			return err
		}
		rawRevExpr := `COALESCE(NULLIF(json_extract(dependency_manifest_json, '$.rawRevision'), ''), NULLIF(json_extract(snapshot_json, '$.rawRevision'), ''), '')`
		if vvCols["raw_revision"] {
			rawRevExpr = `COALESCE(NULLIF(raw_revision, ''), ` + rawRevExpr + `)`
		}
		rows, err := src.QueryContext(ctx,
			`SELECT view_id, scope, generation, result_version, `+rawRevExpr+`, spec_version, spec_json, snapshot_json, dependency_manifest_json, retained, published_op_id, created_at
			 FROM view_versions ORDER BY rowid ASC`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var vID, scope, resVer, rawRev, specJSON, snapJSON, manJSON, pubOpID, createdAt string
			var gen, specVer, retained int64
			if err := rows.Scan(&vID, &scope, &gen, &resVer, &rawRev, &specVer, &specJSON, &snapJSON, &manJSON, &retained, &pubOpID, &createdAt); err != nil {
				rows.Close()
				return err
			}
			if _, err := dstTx.ExecContext(ctx,
				`INSERT INTO view_versions(view_id, scope, generation, result_version, raw_revision, spec_version, spec_json, snapshot_json, dependency_manifest_json, retained, published_op_id, created_at)
				 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				vID, scope, gen, resVer, rawRev, specVer, specJSON, snapJSON, manJSON, retained, pubOpID, createdAt,
			); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	if hasSeq, err := sqliteTableExists(ctx, src, "view_generation_seq"); err != nil {
		return err
	} else if hasSeq {
		rows, err := src.QueryContext(ctx, `SELECT view_id, scope, max_generation FROM view_generation_seq ORDER BY view_id, scope`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var vID, scope string
			var maxGen int64
			if err := rows.Scan(&vID, &scope, &maxGen); err != nil {
				rows.Close()
				return err
			}
			if _, err := dstTx.ExecContext(ctx,
				`INSERT OR REPLACE INTO view_generation_seq(view_id, scope, max_generation) VALUES(?, ?, ?)`,
				vID, scope, maxGen,
			); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	if hasExt, err := sqliteTableExists(ctx, src, "horizon_extractions"); err != nil {
		return err
	} else if hasExt {
		rows, err := src.QueryContext(ctx,
			`SELECT cache_key, source_id, model_sig, records_json, payload_json, created_at
			 FROM horizon_extractions ORDER BY rowid ASC`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var ck, sid, msig, recs, payload, cat string
			if err := rows.Scan(&ck, &sid, &msig, &recs, &payload, &cat); err != nil {
				rows.Close()
				return err
			}
			if _, err := dstTx.ExecContext(ctx,
				`INSERT OR REPLACE INTO horizon_extractions(cache_key, source_id, model_sig, records_json, payload_json, created_at)
				 VALUES(?, ?, ?, ?, ?, ?)`,
				ck, sid, msig, recs, payload, cat,
			); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	if hasBF, err := sqliteTableExists(ctx, src, "horizon_link_backfills"); err != nil {
		return err
	} else if hasBF {
		bfCols, err := sqliteTableColumns(ctx, src, "horizon_link_backfills")
		if err != nil {
			return err
		}
		scopeJSONExpr := "''"
		if bfCols["scope_json"] {
			scopeJSONExpr = "COALESCE(scope_json, '')"
		}
		rows, err := src.QueryContext(ctx,
			`SELECT scope_key, COALESCE(NULLIF(extraction_key, ''), backfill_id), backfill_id, `+scopeJSONExpr+`, source_id, records_json, batch_memory_json, status, reason, created_at, verified_at
			 FROM horizon_link_backfills ORDER BY rowid ASC`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sk, ek, bid, sj, sid, recs, bm, st, reason, cat, vat string
			if err := rows.Scan(&sk, &ek, &bid, &sj, &sid, &recs, &bm, &st, &reason, &cat, &vat); err != nil {
				rows.Close()
				return err
			}
			if _, err := dstTx.ExecContext(ctx,
				`INSERT OR REPLACE INTO horizon_link_backfills(scope_key, extraction_key, backfill_id, scope_json, source_id, records_json, batch_memory_json, status, reason, created_at, verified_at)
				 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				sk, ek, bid, sj, sid, recs, bm, st, reason, cat, vat,
			); err != nil {
				rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if err := reconcileLinkBackfillScopesTx(ctx, dstTx); err != nil {
			return err
		}
	}
	return nil
}

func summarizeAndVerifyHandles(ctx context.Context, dir, layout, overlayFile string, recDB, ovDB, viewDB *sql.DB) (TenantStorageSummary, error) {
	sum := TenantStorageSummary{
		Dir:         dir,
		Layout:      layout,
		OverlayFile: overlayFile,
	}

	var revStr, storedDigest string
	if err := recDB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'revision'`).Scan(&revStr); err != nil {
		return sum, fmt.Errorf("read meta revision: %w", err)
	}
	if err := recDB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'digest'`).Scan(&storedDigest); err != nil {
		return sum, fmt.Errorf("read meta digest: %w", err)
	}
	revNum, err := strconv.ParseInt(revStr, 10, 64)
	if err != nil {
		return sum, fmt.Errorf("invalid meta revision %q: %w", revStr, err)
	}
	computedDigest, err := computeReadOnlyDigest(ctx, recDB, revNum)
	if err != nil {
		return sum, fmt.Errorf("recompute streaming SHA-256 digest: %w", err)
	}
	if computedDigest != storedDigest {
		return sum, fmt.Errorf("records digest mismatch: stored=%s computed=%s", storedDigest, computedDigest)
	}
	sum.Revision = storedDigest

	if err := recDB.QueryRowContext(ctx, `SELECT count(*) FROM record_versions`).Scan(&sum.RecordVersions); err != nil {
		return sum, err
	}
	if err := recDB.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT id FROM record_versions GROUP BY id HAVING count(*) > 1)`).Scan(&sum.ReplacedRecords); err != nil {
		return sum, err
	}
	if ok, err := sqliteTableExists(ctx, recDB, "lexical_documents"); err != nil {
		return sum, err
	} else if ok {
		if err := recDB.QueryRowContext(ctx, `SELECT count(*) FROM lexical_documents`).Scan(&sum.LexicalDocuments); err != nil {
			return sum, err
		}
	}
	if ok, err := sqliteTableExists(ctx, recDB, "derived_metadata"); err != nil {
		return sum, err
	} else if ok {
		if err := recDB.QueryRowContext(ctx, `SELECT count(*) FROM derived_metadata`).Scan(&sum.DerivedMetadata); err != nil {
			return sum, err
		}
	}
	if ok, err := sqliteTableExists(ctx, recDB, "embeddings"); err != nil {
		return sum, err
	} else if ok {
		if err := recDB.QueryRowContext(ctx, `SELECT count(*) FROM embeddings`).Scan(&sum.Embeddings); err != nil {
			return sum, err
		}
	}
	if ok, err := sqliteTableExists(ctx, recDB, "source_streams"); err != nil {
		return sum, err
	} else if ok {
		if err := recDB.QueryRowContext(ctx, `SELECT count(*) FROM source_streams`).Scan(&sum.SourceStreams); err != nil {
			return sum, err
		}
	}
	if ok, err := sqliteTableExists(ctx, recDB, "write_receipts"); err != nil {
		return sum, err
	} else if ok {
		if err := recDB.QueryRowContext(ctx, `SELECT count(*) FROM write_receipts`).Scan(&sum.WriteReceipts); err != nil {
			return sum, err
		}
	}
	if ok, err := sqliteTableExists(ctx, recDB, "source_attachments"); err != nil {
		return sum, err
	} else if ok {
		if err := recDB.QueryRowContext(ctx, `SELECT count(*) FROM source_attachments`).Scan(&sum.SourceAttachments); err != nil {
			return sum, err
		}
	}

	if ovDB != nil {
		if ok, err := sqliteTableExists(ctx, ovDB, "overlays"); err != nil {
			return sum, err
		} else if ok {
			rows, err := ovDB.QueryContext(ctx, `SELECT scope, token, payload FROM overlays`)
			if err != nil {
				return sum, err
			}
			for rows.Next() {
				var sc, tok, pay string
				if err := rows.Scan(&sc, &tok, &pay); err != nil {
					rows.Close()
					return sum, err
				}
				if tok != reference("index", pay).Hash {
					rows.Close()
					return sum, fmt.Errorf("verify overlay %s: digest mismatch", sc)
				}
				sum.Overlays++
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return sum, err
			}
			rows.Close()
		}

		if ok, err := sqliteTableExists(ctx, ovDB, "timelines"); err != nil {
			return sum, err
		} else if ok {
			rows, err := ovDB.QueryContext(ctx, `SELECT scope, token, payload FROM timelines`)
			if err != nil {
				return sum, err
			}
			for rows.Next() {
				var sc, tok, pay string
				if err := rows.Scan(&sc, &tok, &pay); err != nil {
					rows.Close()
					return sum, err
				}
				if tok != reference("timelines", pay).Hash {
					rows.Close()
					return sum, fmt.Errorf("verify timelines %s: digest mismatch", sc)
				}
				var ts TimelineState
				if err := json.Unmarshal([]byte(pay), &ts); err != nil {
					rows.Close()
					return sum, fmt.Errorf("verify timelines %s JSON: %w", sc, err)
				}
				if err := ts.Normalize(); err != nil {
					rows.Close()
					return sum, fmt.Errorf("verify timelines %s normalize: %w", sc, err)
				}
				if ts.Watermark > sum.TimelineWatermark {
					sum.TimelineWatermark = ts.Watermark
				}
				sum.Timelines++
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return sum, err
			}
			rows.Close()
		}
	}

	if viewDB != nil {
		if ok, err := sqliteTableExists(ctx, viewDB, "views"); err != nil {
			return sum, err
		} else if ok {
			rows, err := viewDB.QueryContext(ctx, `SELECT id, token, payload FROM views`)
			if err != nil {
				return sum, err
			}
			for rows.Next() {
				var id, tok, pay string
				if err := rows.Scan(&id, &tok, &pay); err != nil {
					rows.Close()
					return sum, err
				}
				if tok != reference("view", pay).Hash {
					rows.Close()
					return sum, fmt.Errorf("verify view %q: token digest mismatch", id)
				}
				if !json.Valid([]byte(pay)) {
					rows.Close()
					return sum, fmt.Errorf("verify view %q: invalid JSON payload", id)
				}
				sum.Views++
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return sum, err
			}
			rows.Close()
		}

		if ok, err := sqliteTableExists(ctx, viewDB, "operations"); err != nil {
			return sum, err
		} else if ok {
			rows, err := viewDB.QueryContext(ctx, `SELECT op_id, state, settled_watermarks_json FROM operations`)
			if err != nil {
				return sum, err
			}
			validOps := map[string]bool{}
			for rows.Next() {
				var opID, st, wm string
				if err := rows.Scan(&opID, &st, &wm); err != nil {
					rows.Close()
					return sum, err
				}
				switch st {
				case OpStateRunning, OpStateSucceeded, OpStateFailed, OpStateUnknown:
				default:
					rows.Close()
					return sum, fmt.Errorf("verify operation %q: invalid state %q", opID, st)
				}
				if wm != "" && !json.Valid([]byte(wm)) {
					rows.Close()
					return sum, fmt.Errorf("verify operation %q: invalid settled_watermarks_json", opID)
				}
				validOps[opID] = true
				sum.Operations++
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return sum, err
			}
			rows.Close()

			if okSteps, err := sqliteTableExists(ctx, viewDB, "ops_steps"); err != nil {
				return sum, err
			} else if okSteps {
				sRows, err := viewDB.QueryContext(ctx, `SELECT op_id, step_index, state FROM ops_steps`)
				if err != nil {
					return sum, err
				}
				for sRows.Next() {
					var opID, st string
					var idx int
					if err := sRows.Scan(&opID, &idx, &st); err != nil {
						sRows.Close()
						return sum, err
					}
					if !validOps[opID] {
						sRows.Close()
						return sum, fmt.Errorf("verify ops_step (%q,%d): orphan step", opID, idx)
					}
					switch st {
					case StepStatePrepared, StepStateSucceeded, StepStateFailed, StepStateUnknown:
					default:
						sRows.Close()
						return sum, fmt.Errorf("verify ops_step (%q,%d): invalid state %q", opID, idx, st)
					}
					sum.OperationSteps++
				}
				if err := sRows.Err(); err != nil {
					sRows.Close()
					return sum, err
				}
				sRows.Close()
			}
		}

		if ok, err := sqliteTableExists(ctx, viewDB, "view_versions"); err != nil {
			return sum, err
		} else if ok {
			vvRows, err := viewDB.QueryContext(ctx, `SELECT result_version, spec_json, snapshot_json FROM view_versions`)
			if err != nil {
				return sum, err
			}
			for vvRows.Next() {
				var rv, sj, pj string
				if err := vvRows.Scan(&rv, &sj, &pj); err != nil {
					vvRows.Close()
					return sum, err
				}
				if !json.Valid([]byte(sj)) || !json.Valid([]byte(pj)) {
					vvRows.Close()
					return sum, fmt.Errorf("verify view_version %q: invalid JSON", rv)
				}
				sum.ViewVersions++
			}
			if err := vvRows.Err(); err != nil {
				vvRows.Close()
				return sum, err
			}
			vvRows.Close()
		}
	}
	if viewDB != nil {
		if sv, sErr := BusinessSchemaVersion(ctx, viewDB); sErr == nil && sv > sum.SchemaVersion {
			sum.SchemaVersion = sv
		}
	}
	if sum.SchemaVersion == 0 {
		if sv, sErr := BusinessSchemaVersion(ctx, recDB); sErr == nil && sv > sum.SchemaVersion {
			sum.SchemaVersion = sv
		}
	}
	return sum, nil
}

func assertParity(a, b TenantStorageSummary) error {
	if a.Revision != b.Revision ||
		a.RecordVersions != b.RecordVersions ||
		a.ReplacedRecords != b.ReplacedRecords ||
		a.LexicalDocuments != b.LexicalDocuments ||
		a.DerivedMetadata != b.DerivedMetadata ||
		a.Embeddings != b.Embeddings ||
		a.Overlays != b.Overlays ||
		a.Timelines != b.Timelines ||
		a.TimelineWatermark != b.TimelineWatermark ||
		(a.Views+a.UnbuiltViews) != (b.Views+b.UnbuiltViews) ||
		a.Operations != b.Operations ||
		a.OperationSteps != b.OperationSteps ||
		a.SourceStreams != b.SourceStreams ||
		a.WriteReceipts != b.WriteReceipts ||
		a.SourceAttachments != b.SourceAttachments ||
		a.ViewVersions != b.ViewVersions {
		return fmt.Errorf("storage parity mismatch: source=%+v target=%+v", a, b)
	}
	return nil
}

func verifyTenantDir(ctx context.Context, tdir string) (TenantStorageSummary, error) {
	if IsUnifiedDir(tdir) {
		hPath := filepath.Join(tdir, HorizonDBName)
		db, _, err := OpenReaderDB(hPath)
		if err != nil {
			return TenantStorageSummary{}, err
		}
		defer db.Close()
		overlayFile := ""
		if m, ok, err := readStorageManifest(tdir); err == nil && ok {
			overlayFile = m.OverlayFile
		}
		return summarizeAndVerifyHandles(ctx, tdir, LayoutUnified, overlayFile, db, db, db)
	}

	recPath := filepath.Join(tdir, RecordsDBName)
	recDB, _, err := OpenReaderDB(recPath)
	if err != nil {
		return TenantStorageSummary{}, err
	}
	defer recDB.Close()

	ovPath := OverlayPath(tdir)
	var ovDB *sql.DB
	if exists(ovPath) {
		ovDB, _, err = OpenReaderDB(ovPath)
		if err != nil {
			return TenantStorageSummary{}, err
		}
		defer ovDB.Close()
	}

	viewsPath := filepath.Join(tdir, ViewsDBName)
	var viewDB *sql.DB
	if exists(viewsPath) {
		viewDB, _, err = OpenReaderDB(viewsPath)
		if err != nil {
			return TenantStorageSummary{}, err
		}
		defer viewDB.Close()
	}

	return summarizeAndVerifyHandles(ctx, tdir, LayoutSplit, filepath.Base(ovPath), recDB, ovDB, viewDB)
}

// VerifyStorage deterministically verifies all 5 tenant domains in dataDir (0 model calls).
func VerifyStorage(ctx context.Context, dataDir string) (StorageReport, error) {
	dirs, absDir, err := discoverTenantDirs(dataDir)
	if err != nil {
		return StorageReport{}, err
	}
	report := StorageReport{
		Status:     "ok",
		Action:     "verify",
		DataDir:    absDir,
		Tenants:    make([]TenantStorageSummary, 0, len(dirs)),
		ModelCalls: 0,
	}
	for _, tdir := range dirs {
		sum, err := verifyTenantDir(ctx, tdir)
		if err != nil {
			return report, fmt.Errorf("verify %s: %w", tdir, err)
		}
		report.Tenants = append(report.Tenants, sum)
	}
	return report, nil
}

// MigrateStorage deterministically migrates 3-DB tenants in dataDir into unified
// single-tenant WAL horizon.db files (0 model calls), archiving legacy 3-DB files
// and leaving standalone budget.db completely untouched.
func MigrateStorage(ctx context.Context, dataDir string) (StorageReport, error) {
	dirs, absDir, err := discoverTenantDirs(dataDir)
	if err != nil {
		return StorageReport{}, err
	}
	report := StorageReport{
		Status:     "ok",
		Action:     "migrate",
		DataDir:    absDir,
		Tenants:    make([]TenantStorageSummary, 0, len(dirs)),
		ModelCalls: 0,
	}
	for _, tdir := range dirs {
		if IsUnifiedDir(tdir) {
			sum, err := verifyTenantDir(ctx, tdir)
			if err != nil {
				return report, fmt.Errorf("verify unified %s: %w", tdir, err)
			}
			sum.AlreadyInTarget = true
			report.Tenants = append(report.Tenants, sum)
			continue
		}

		recPath := filepath.Join(tdir, RecordsDBName)
		if !exists(recPath) {
			return report, fmt.Errorf("migrate %s: %s does not exist", tdir, RecordsDBName)
		}

		// Checkpoint any WAL sidecars on legacy 3-DB files before reading.
		for _, p := range []string{
			recPath,
			filepath.Join(tdir, OverlayDBName),
			filepath.Join(tdir, AltOverlayDBName),
			filepath.Join(tdir, ViewsDBName),
		} {
			if err := checkpointSQLiteFile(p); err != nil {
				return report, fmt.Errorf("checkpoint %s: %w", p, err)
			}
		}

		beforeSum, err := verifyTenantDir(ctx, tdir)
		if err != nil {
			return report, fmt.Errorf("pre-migrate verify %s: %w", tdir, err)
		}

		overlayFile := OverlayDBName
		if exists(filepath.Join(tdir, AltOverlayDBName)) && !exists(filepath.Join(tdir, OverlayDBName)) {
			overlayFile = AltOverlayDBName
		}

		tmpPath := filepath.Join(tdir, HorizonDBName+".migrate.tmp")
		dstDB, err := initUnifiedFile(tmpPath)
		if err != nil {
			return report, fmt.Errorf("init %s: %w", tmpPath, err)
		}

		copyErr := func() error {
			tx, err := dstDB.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()

			recDB, err := openMigrationSQLite(recPath, true)
			if err != nil {
				return err
			}
			err = copyRecordsDomain(ctx, recDB, tx)
			_ = recDB.Close()
			if err != nil {
				return err
			}

			primaryOvPath := filepath.Join(tdir, overlayFile)
			if exists(primaryOvPath) {
				ovDB, err := openMigrationSQLite(primaryOvPath, true)
				if err != nil {
					return err
				}
				err = copyOverlayDomain(ctx, ovDB, tx, false)
				_ = ovDB.Close()
				if err != nil {
					return err
				}
			}
			secondaryOvFile := AltOverlayDBName
			if overlayFile == AltOverlayDBName {
				secondaryOvFile = OverlayDBName
			}
			secondaryOvPath := filepath.Join(tdir, secondaryOvFile)
			if exists(secondaryOvPath) {
				ovDB2, err := openMigrationSQLite(secondaryOvPath, true)
				if err != nil {
					return err
				}
				err = copyOverlayDomain(ctx, ovDB2, tx, true)
				_ = ovDB2.Close()
				if err != nil {
					return err
				}
			}

			viewsPath := filepath.Join(tdir, ViewsDBName)
			if exists(viewsPath) {
				vDB, err := openMigrationSQLite(viewsPath, true)
				if err != nil {
					return err
				}
				err = copyViewsAuxDomain(ctx, vDB, tx, false)
				_ = vDB.Close()
				if err != nil {
					return err
				}
			}

			return tx.Commit()
		}()
		if copyErr != nil {
			_ = dstDB.Close()
			removeSQLiteFiles(tmpPath)
			return report, fmt.Errorf("migrate %s: %w", tdir, copyErr)
		}

		_, ckErr := dstDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`)
		_ = dstDB.Close()
		if ckErr != nil {
			removeSQLiteFiles(tmpPath)
			return report, fmt.Errorf("checkpoint migrated %s: %w", tmpPath, ckErr)
		}
		_ = os.Remove(tmpPath + "-wal")
		_ = os.Remove(tmpPath + "-shm")

		// Verify parity against beforeSum prior to cutover.
		verifyTmpDB, _, err := OpenReaderDB(tmpPath)
		if err != nil {
			removeSQLiteFiles(tmpPath)
			return report, err
		}
		tmpSum, vErr := summarizeAndVerifyHandles(ctx, tdir, LayoutUnified, overlayFile, verifyTmpDB, verifyTmpDB, verifyTmpDB)
		_ = verifyTmpDB.Close()
		if vErr != nil {
			removeSQLiteFiles(tmpPath)
			return report, vErr
		}
		if secondaryExists := exists(filepath.Join(tdir, OverlayDBName)) && exists(filepath.Join(tdir, AltOverlayDBName)); !secondaryExists {
			if err := assertParity(beforeSum, tmpSum); err != nil {
				removeSQLiteFiles(tmpPath)
				return report, err
			}
		}

		finalPath := filepath.Join(tdir, HorizonDBName)
		removeSQLiteFiles(finalPath)
		if err := os.Rename(tmpPath, finalPath); err != nil {
			removeSQLiteFiles(tmpPath)
			return report, err
		}
		_ = os.Chmod(finalPath, 0o600)

		for _, legacy := range []string{
			recPath,
			filepath.Join(tdir, OverlayDBName),
			filepath.Join(tdir, AltOverlayDBName),
			filepath.Join(tdir, ViewsDBName),
		} {
			if err := archiveSQLiteFile(legacy, ".pre-horizon.bak"); err != nil {
				return report, fmt.Errorf("archive %s: %w", legacy, err)
			}
		}

		if err := writeStorageManifest(tdir, StorageManifest{
			SchemaVersion: CurrentBusinessSchemaVersion,
			Layout:        LayoutUnified,
			OverlayFile:   overlayFile,
			MigratedAt:    time.Now().UTC().Format(time.RFC3339Nano),
		}); err != nil {
			return report, err
		}

		afterSum, err := verifyTenantDir(ctx, tdir)
		if err != nil {
			return report, err
		}
		report.Tenants = append(report.Tenants, afterSum)
	}
	return report, nil
}
