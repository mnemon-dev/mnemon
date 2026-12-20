package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CurrentBusinessSchemaVersion tracks the ordered SQLite business schema
// independently from the file layout version ("unified" vs "split").
const CurrentBusinessSchemaVersion = 4

const schemaMigrationsTable = `
CREATE TABLE IF NOT EXISTS schema_migrations(
 version INTEGER PRIMARY KEY,
 name TEXT NOT NULL,
 applied_at TEXT NOT NULL
);`

const (
	sourceStreamsSchema = `
CREATE TABLE IF NOT EXISTS source_streams(
 source_id TEXT NOT NULL,
 stream_id TEXT NOT NULL,
 committed_bytes INTEGER NOT NULL DEFAULT 0,
 prefix_digest TEXT NOT NULL DEFAULT '',
 next_seq INTEGER NOT NULL DEFAULT 0,
 latest_version TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL,
 PRIMARY KEY(source_id, stream_id)
);`

	writeReceiptsSchema = `
CREATE TABLE IF NOT EXISTS write_receipts(
 receipt_id TEXT PRIMARY KEY,
 op_id TEXT UNIQUE,
 action TEXT NOT NULL,
 source_id TEXT NOT NULL,
 request_digest TEXT NOT NULL,
 revision TEXT NOT NULL,
 response_json TEXT NOT NULL,
 created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS write_receipts_source_idx ON write_receipts(source_id, created_at DESC);`

	sourceAttachmentsSchema = `
CREATE TABLE IF NOT EXISTS source_attachments(
 attachment_id TEXT PRIMARY KEY,
 target_source_id TEXT NOT NULL,
 origin_source_id TEXT NOT NULL,
 record_id TEXT NOT NULL,
 record_version INTEGER NOT NULL DEFAULT 0,
 record_hash TEXT NOT NULL DEFAULT '',
 mandatory INTEGER NOT NULL DEFAULT 0,
 supersedes_id TEXT NOT NULL DEFAULT '',
 revoked_at TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS source_attachments_target_idx ON source_attachments(target_source_id, created_at ASC);`

	viewVersionsSchema = `
CREATE TABLE IF NOT EXISTS view_versions(
 view_id TEXT NOT NULL,
 scope TEXT NOT NULL,
 generation INTEGER NOT NULL,
 result_version TEXT NOT NULL,
 raw_revision TEXT NOT NULL DEFAULT '',
 spec_version INTEGER NOT NULL DEFAULT 1,
 spec_json TEXT NOT NULL,
 snapshot_json TEXT NOT NULL,
 dependency_manifest_json TEXT NOT NULL,
 retained INTEGER NOT NULL DEFAULT 0,
 published_op_id TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 PRIMARY KEY(view_id, scope, generation)
);
CREATE INDEX IF NOT EXISTS view_versions_resver_idx ON view_versions(view_id, scope, result_version, generation DESC);`

	viewGenerationSeqSchema = `
CREATE TABLE IF NOT EXISTS view_generation_seq(
 view_id TEXT NOT NULL,
 scope TEXT NOT NULL,
 max_generation INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(view_id, scope)
);`
)

type schemaStep struct {
	version int
	name    string
	apply   func(context.Context, *sql.Tx) error
}

func runOrderedMigrations(ctx context.Context, db *sql.DB, domain string, steps []schemaStep) error {
	if db == nil {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, schemaMigrationsTable); err != nil {
		return fmt.Errorf("init schema_migrations (%s): %w", domain, err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, step := range steps {
		var existsCount int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = ? AND name = ?`, step.version, domain+":"+step.name).Scan(&existsCount); err != nil {
			return fmt.Errorf("check schema migration %d (%s): %w", step.version, domain, err)
		}
		if err := step.apply(ctx, tx); err != nil {
			return fmt.Errorf("apply schema migration %d (%s): %w", step.version, domain, err)
		}
		if existsCount == 0 {
			if _, err := tx.ExecContext(ctx,
				`INSERT OR REPLACE INTO schema_migrations(version, name, applied_at) VALUES(?, ?, ?)`,
				step.version, domain+":"+step.name, now,
			); err != nil {
				return fmt.Errorf("record schema migration %d (%s): %w", step.version, domain, err)
			}
		}
	}
	return tx.Commit()
}

func ensureTableColumns(ctx context.Context, tx *sql.Tx, table string, defs []string) error {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT name FROM pragma_table_info('%s')`, table))
	if err != nil {
		return err
	}
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		cols[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, colDef := range defs {
		name, _, _ := strings.Cut(colDef, " ")
		if cols[name] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+colDef); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
			return err
		}
	}
	return nil
}

func migrateRecordsSchema(db *sql.DB) error {
	return runOrderedMigrations(context.Background(), db, "records", []schemaStep{
		{
			version: 1,
			name:    "records_v1_baseline",
			apply: func(_ context.Context, _ *sql.Tx) error {
				return nil
			},
		},
		{
			version: 2,
			name:    "records_v2_streams_receipts_attachments",
			apply: func(ctx context.Context, tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, sourceStreamsSchema); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, writeReceiptsSchema); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, sourceAttachmentsSchema); err != nil {
					return err
				}
				return nil
			},
		},
		{
			version: 3,
			name:    "records_v3_hz_views",
			apply:   ensureHzViewsSchemaTx,
		},
		{
			version: 4,
			name:    "records_v4_hz_directives",
			apply:   ensureHzViewsSchemaTx,
		},
	})
}

func migrateOverlaySchema(db *sql.DB) error {
	return runOrderedMigrations(context.Background(), db, "overlay", []schemaStep{
		{
			version: 1,
			name:    "overlay_v1_baseline",
			apply: func(_ context.Context, _ *sql.Tx) error {
				return nil
			},
		},
		{
			version: 2,
			name:    "overlay_v2_hz_views",
			apply:   ensureHzViewsSchemaTx,
		},
		{
			version: 3,
			name:    "overlay_v3_hz_directives",
			apply:   backfillHzDirectivesFromTimelinesTx,
		},
	})
}

func migrateAuxSchema(db *sql.DB) error {
	return runOrderedMigrations(context.Background(), db, "aux", []schemaStep{
		{
			version: 1,
			name:    "aux_v1_baseline",
			apply: func(_ context.Context, _ *sql.Tx) error {
				return nil
			},
		},
		{
			version: 2,
			name:    "aux_v2_versions_subscriptions",
			apply: func(ctx context.Context, tx *sql.Tx) error {
				if err := ensureTableColumns(ctx, tx, "operations", []string{
					"write_receipt_id TEXT NOT NULL DEFAULT ''",
				}); err != nil {
					return err
				}
				if err := ensureTableColumns(ctx, tx, "ops_steps", []string{
					"provider_kind TEXT NOT NULL DEFAULT ''",
					"call_type TEXT NOT NULL DEFAULT ''",
				}); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, viewVersionsSchema); err != nil {
					return err
				}
				return nil
			},
		},
		{
			version: 3,
			name:    "aux_v3_publish_generation",
			apply: func(ctx context.Context, tx *sql.Tx) error {
				if err := migrateViewVersionsPKToGenerationTx(ctx, tx); err != nil {
					return err
				}
				if err := migrateLinkBackfillsSchemaTx(ctx, tx); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, viewGenerationSeqSchema); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO view_generation_seq(view_id, scope, max_generation)
					SELECT view_id, scope, MAX(generation) FROM view_versions
					GROUP BY view_id, scope
					ON CONFLICT(view_id, scope) DO UPDATE SET
						max_generation = CASE WHEN excluded.max_generation > view_generation_seq.max_generation THEN excluded.max_generation ELSE view_generation_seq.max_generation END`); err != nil {
					return err
				}
				// Drop retired subscription/delivery cursor tables now owned by upper product layer.
				if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS view_subscriptions`); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS view_deliveries`); err != nil {
					return err
				}
				return nil
			},
		},
	})
}

func migrateViewVersionsPKToGenerationTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT name, pk FROM pragma_table_info('view_versions')`)
	if err != nil {
		return err
	}
	hasRawRev := false
	genPK := 0
	resVerPK := 0
	colCount := 0
	for rows.Next() {
		var name string
		var pk int
		if err := rows.Scan(&name, &pk); err != nil {
			rows.Close()
			return err
		}
		colCount++
		if name == "raw_revision" {
			hasRawRev = true
		}
		if name == "generation" {
			genPK = pk
		}
		if name == "result_version" {
			resVerPK = pk
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if colCount == 0 {
		_, err := tx.ExecContext(ctx, viewVersionsSchema)
		return err
	}
	if genPK > 0 && resVerPK == 0 && hasRawRev {
		_, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS view_versions_resver_idx ON view_versions(view_id, scope, result_version, generation DESC)`)
		return err
	}
	// Fail fast before rebuilding if legacy view_versions contains duplicate
	// (view_id, scope, generation) rows (which v2 PK (view_id, scope, result_version) permitted).
	// Never silently drop historical publications via INSERT OR REPLACE.
	cRows, err := tx.QueryContext(ctx, `
		SELECT view_id, scope, generation, COUNT(*), GROUP_CONCAT(result_version, ',')
		FROM view_versions
		GROUP BY view_id, scope, generation
		HAVING COUNT(*) > 1
		ORDER BY view_id, scope, generation`)
	if err != nil {
		return err
	}
	var conflicts []string
	for cRows.Next() {
		var vid, sc, vers string
		var gen, cnt int64
		if sErr := cRows.Scan(&vid, &sc, &gen, &cnt, &vers); sErr != nil {
			cRows.Close()
			return sErr
		}
		conflicts = append(conflicts, fmt.Sprintf("(view_id=%s, scope=%s, generation=%d, count=%d, versions=[%s])", vid, sc, gen, cnt, vers))
	}
	cRows.Close()
	if err := cRows.Err(); err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("%w: duplicate (view_id, scope, generation) rows in legacy view_versions: %s", ErrViewVersionMigrationConflict, strings.Join(conflicts, "; "))
	}

	rawRevExpr := `COALESCE(NULLIF(json_extract(dependency_manifest_json, '$.rawRevision'), ''), NULLIF(json_extract(snapshot_json, '$.rawRevision'), ''), '')`
	if hasRawRev {
		rawRevExpr = `COALESCE(NULLIF(raw_revision, ''), ` + rawRevExpr + `)`
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS view_versions_v3_mig`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
CREATE TABLE view_versions_v3_mig(
 view_id TEXT NOT NULL,
 scope TEXT NOT NULL,
 generation INTEGER NOT NULL,
 result_version TEXT NOT NULL,
 raw_revision TEXT NOT NULL DEFAULT '',
 spec_version INTEGER NOT NULL DEFAULT 1,
 spec_json TEXT NOT NULL,
 snapshot_json TEXT NOT NULL,
 dependency_manifest_json TEXT NOT NULL,
 retained INTEGER NOT NULL DEFAULT 0,
 published_op_id TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 PRIMARY KEY(view_id, scope, generation)
)`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO view_versions_v3_mig(
 view_id, scope, generation, result_version, raw_revision,
 spec_version, spec_json, snapshot_json, dependency_manifest_json, retained, published_op_id, created_at
)
SELECT
 view_id, scope, generation, result_version, `+rawRevExpr+`,
 spec_version, spec_json, snapshot_json, dependency_manifest_json, retained, published_op_id, created_at
FROM view_versions ORDER BY rowid ASC`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE view_versions`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE view_versions_v3_mig RENAME TO view_versions`); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS view_versions_resver_idx ON view_versions(view_id, scope, result_version, generation DESC)`)
	return err
}

// BusinessSchemaVersion returns the highest applied migration version recorded
// on db, or 0 if the schema_migrations table does not yet exist.
func BusinessSchemaVersion(ctx context.Context, db reader) (int, error) {
	if db == nil {
		return 0, errors.New("nil db")
	}
	ok, err := sqliteTableExists(ctx, db, "schema_migrations")
	if err != nil || !ok {
		return 0, err
	}
	var v sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return int(v.Int64), nil
}
