package index

import (
	"bufio"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

const ddlSchemaV3Addon = `
CREATE TABLE IF NOT EXISTS idx_docs (
	doc_id TEXT PRIMARY KEY,
	device_id TEXT NOT NULL DEFAULT 'local',
	store_id TEXT NOT NULL DEFAULT 'default',
	path TEXT NOT NULL,
	uri TEXT NOT NULL DEFAULT '',
	mime TEXT NOT NULL DEFAULT 'text/markdown',
	provider TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	frontmatter_json TEXT NOT NULL DEFAULT '{}',
	tags_text TEXT NOT NULL DEFAULT '',
	workspace_key TEXT NOT NULL DEFAULT '',
	content_sha256 TEXT NOT NULL DEFAULT '',
	mtime_ns INTEGER NOT NULL DEFAULT 0,
	size_bytes INTEGER NOT NULL DEFAULT 0,
	section_count INTEGER NOT NULL DEFAULT 0,
	index_seq INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','archived','deleted')),
	updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_docs_dev_store_path ON idx_docs(device_id, store_id, path);
CREATE INDEX IF NOT EXISTS idx_docs_ws_seq ON idx_docs(workspace_key, index_seq DESC);

CREATE TABLE IF NOT EXISTS idx_doc_sections (
	sec_rowid INTEGER PRIMARY KEY AUTOINCREMENT,
	section_uid TEXT NOT NULL UNIQUE,
	doc_id TEXT NOT NULL REFERENCES idx_docs(doc_id) ON DELETE CASCADE,
	ordinal INTEGER NOT NULL,
	heading_path TEXT NOT NULL DEFAULT '',
	heading_level INTEGER NOT NULL DEFAULT 0,
	start_line INTEGER NOT NULL DEFAULT 1,
	end_line INTEGER NOT NULL DEFAULT 1,
	anchor TEXT NOT NULL DEFAULT '',
	meta_json TEXT NOT NULL DEFAULT '{}',
	content_text TEXT NOT NULL,
	content_sha256 TEXT NOT NULL,
	index_seq INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_doc_sections_doc_ord ON idx_doc_sections(doc_id, ordinal);
CREATE INDEX IF NOT EXISTS idx_doc_sections_seq ON idx_doc_sections(index_seq DESC);
CREATE VIRTUAL TABLE IF NOT EXISTS idx_doc_sections_fts USING fts5(heading_path, content_text, content='idx_doc_sections', content_rowid='sec_rowid', tokenize='porter unicode61');
CREATE VIRTUAL TABLE IF NOT EXISTS idx_doc_sections_trigram USING fts5(heading_path, content_text, content='idx_doc_sections', content_rowid='sec_rowid', tokenize='trigram', detail='none', columnsize=0);
CREATE TRIGGER IF NOT EXISTS idx_doc_sections_ai AFTER INSERT ON idx_doc_sections BEGIN
	INSERT INTO idx_doc_sections_fts(rowid, heading_path, content_text) VALUES (new.sec_rowid, new.heading_path, new.content_text);
	INSERT INTO idx_doc_sections_trigram(rowid, heading_path, content_text) VALUES (new.sec_rowid, new.heading_path, new.content_text);
END;
CREATE TRIGGER IF NOT EXISTS idx_doc_sections_ad AFTER DELETE ON idx_doc_sections BEGIN
	INSERT INTO idx_doc_sections_fts(idx_doc_sections_fts, rowid, heading_path, content_text) VALUES ('delete', old.sec_rowid, old.heading_path, old.content_text);
	INSERT INTO idx_doc_sections_trigram(idx_doc_sections_trigram, rowid, heading_path, content_text) VALUES ('delete', old.sec_rowid, old.heading_path, old.content_text);
END;
CREATE TRIGGER IF NOT EXISTS idx_doc_sections_au AFTER UPDATE OF heading_path, content_text ON idx_doc_sections BEGIN
	INSERT INTO idx_doc_sections_fts(idx_doc_sections_fts, rowid, heading_path, content_text) VALUES ('delete', old.sec_rowid, old.heading_path, old.content_text);
	INSERT INTO idx_doc_sections_trigram(idx_doc_sections_trigram, rowid, heading_path, content_text) VALUES ('delete', old.sec_rowid, old.heading_path, old.content_text);
	INSERT INTO idx_doc_sections_fts(rowid, heading_path, content_text) VALUES (new.sec_rowid, new.heading_path, new.content_text);
	INSERT INTO idx_doc_sections_trigram(rowid, heading_path, content_text) VALUES (new.sec_rowid, new.heading_path, new.content_text);
END;

CREATE TABLE IF NOT EXISTS idx_route_stores (
	store_id TEXT PRIMARY KEY,
	kind TEXT NOT NULL CHECK (kind IN ('jsonl_agent','markdown_dir','sqlite_ro','parquet_cold','mcp_ro')),
	name TEXT NOT NULL DEFAULT '',
	device_id TEXT NOT NULL DEFAULT 'local',
	uri TEXT NOT NULL DEFAULT '',
	workspace_key TEXT NOT NULL DEFAULT '',
	access_mode TEXT NOT NULL DEFAULT '',
	trust_level TEXT NOT NULL DEFAULT 'ground_truth' CHECK (trust_level IN ('ground_truth','secondary_clue')),
	config_json TEXT NOT NULL DEFAULT '{}',
	enabled INTEGER NOT NULL DEFAULT 1,
	status TEXT NOT NULL DEFAULT 'active',
	item_count INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_route_stores_kind_enabled ON idx_route_stores(kind, enabled);

CREATE TABLE IF NOT EXISTS idx_route_catalog (
	catalog_id TEXT PRIMARY KEY,
	store_id TEXT NOT NULL REFERENCES idx_route_stores(store_id) ON DELETE CASCADE,
	item_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	device_id TEXT NOT NULL DEFAULT 'local',
	workspace_key TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	tags_text TEXT NOT NULL DEFAULT '',
	time_min TEXT NOT NULL DEFAULT '',
	time_max TEXT NOT NULL DEFAULT '',
	trust_level TEXT NOT NULL DEFAULT 'ground_truth',
	locator_json TEXT NOT NULL DEFAULT '{}',
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_route_catalog_store_kind ON idx_route_catalog(store_id, kind);
CREATE INDEX IF NOT EXISTS idx_route_catalog_ws_time ON idx_route_catalog(workspace_key, time_max DESC);
CREATE INDEX IF NOT EXISTS idx_route_catalog_dev_kind ON idx_route_catalog(device_id, kind);
`

type RouteStore struct {
	StoreID      string         `json:"storeId"`
	Kind         string         `json:"kind"`
	Name         string         `json:"name,omitempty"`
	DeviceID     string         `json:"deviceId,omitempty"`
	URI          string         `json:"uri,omitempty"`
	WorkspaceKey string         `json:"workspaceKey,omitempty"`
	AccessMode   string         `json:"accessMode,omitempty"`
	TrustLevel   string         `json:"trustLevel,omitempty"`
	Config       map[string]any `json:"config,omitempty"`
	Enabled      bool           `json:"enabled"`
	Status       string         `json:"status,omitempty"`
	ItemCount    int            `json:"itemCount,omitempty"`
	UpdatedAt    string         `json:"updatedAt,omitempty"`
}

type RouteCatalogEntry struct {
	CatalogID    string         `json:"catalogId"`
	StoreID      string         `json:"storeId"`
	ItemID       string         `json:"itemId"`
	Kind         string         `json:"kind"`
	DeviceID     string         `json:"deviceId,omitempty"`
	WorkspaceKey string         `json:"workspaceKey,omitempty"`
	Title        string         `json:"title,omitempty"`
	TagsText     string         `json:"tagsText,omitempty"`
	TimeMin      string         `json:"timeMin,omitempty"`
	TimeMax      string         `json:"timeMax,omitempty"`
	TrustLevel   string         `json:"trustLevel,omitempty"`
	Locator      map[string]any `json:"locator,omitempty"`
	UpdatedAt    string         `json:"updatedAt,omitempty"`
}

type DocumentSectionInput struct {
	SectionUID    string `json:"sectionUid,omitempty"`
	Ordinal       int    `json:"ordinal"`
	HeadingPath   string `json:"headingPath"`
	HeadingLevel  int    `json:"headingLevel"`
	StartLine     int    `json:"startLine"`
	EndLine       int    `json:"endLine"`
	Anchor        string `json:"anchor,omitempty"`
	MetaJSON      string `json:"metaJson,omitempty"`
	ContentText   string `json:"contentText"`
	ContentSHA256 string `json:"contentSha256,omitempty"`
}

type DocumentInput struct {
	DocID           string                 `json:"docId,omitempty"`
	DeviceID        string                 `json:"deviceId,omitempty"`
	StoreID         string                 `json:"storeId,omitempty"`
	StoreKind       string                 `json:"storeKind,omitempty"`
	Path            string                 `json:"path"`
	URI             string                 `json:"uri,omitempty"`
	MIME            string                 `json:"mime,omitempty"`
	Provider        string                 `json:"provider,omitempty"`
	Title           string                 `json:"title,omitempty"`
	FrontmatterJSON string                 `json:"frontmatterJson,omitempty"`
	TagsText        string                 `json:"tagsText,omitempty"`
	WorkspaceKey    string                 `json:"workspaceKey,omitempty"`
	ContentSHA256   string                 `json:"contentSha256,omitempty"`
	MtimeNS         int64                  `json:"mtimeNs,omitempty"`
	SizeBytes       int64                  `json:"sizeBytes,omitempty"`
	RawMarkdown     string                 `json:"rawMarkdown,omitempty"`
	Sections        []DocumentSectionInput `json:"sections,omitempty"`
	Deleted         bool                   `json:"deleted,omitempty"`
	MovedFromPath   string                 `json:"movedFromPath,omitempty"`
}

type IngestBatch struct {
	DeviceID        string          `json:"deviceId,omitempty"`
	StoreID         string          `json:"storeId,omitempty"`
	WorkspaceKey    string          `json:"workspaceKey,omitempty"`
	Stores          []RouteStore    `json:"stores,omitempty"`
	Sessions        []SessionInput  `json:"sessions,omitempty"`
	Documents       []DocumentInput `json:"documents,omitempty"`
	FullSessionScan bool            `json:"fullSessionScan,omitempty"`
}

type IngestResult struct {
	SchemaVersion   int      `json:"schemaVersion"`
	IndexGeneration string   `json:"indexGeneration"`
	MaxSeq          int64    `json:"maxSeq"`
	StoresUpserted  int      `json:"storesUpserted"`
	SessionsUpdated int      `json:"sessionsUpdated"`
	MessagesWritten int      `json:"messagesWritten"`
	MessagesRemoved int      `json:"messagesRemoved,omitempty"`
	DocsWritten     int      `json:"docsWritten"`
	DocsDeleted     int      `json:"docsDeleted,omitempty"`
	DocsMoved       int      `json:"docsMoved,omitempty"`
	SectionsWritten int      `json:"sectionsWritten"`
	TouchedCWDs     []string `json:"touchedCwds,omitempty"`
}

type ColdArchiveOptions struct {
	ArchiveDir string `json:"archiveDir"`
	BeforeTime string `json:"beforeTime"`
	BeforeDays int    `json:"beforeDays"`
	PruneHot   bool   `json:"pruneHot"`
	DeviceID   string `json:"deviceId,omitempty"`
}

type ColdArchiveResult struct {
	SchemaVersion   int    `json:"schemaVersion"`
	PartitionID     string `json:"partitionId"`
	ArchivePath     string `json:"archivePath"`
	ArchivedCount   int    `json:"archivedCount"`
	PrunedCount     int    `json:"prunedCount"`
	TimeMin         string `json:"timeMin,omitempty"`
	TimeMax         string `json:"timeMax,omitempty"`
	CompressedBytes int64  `json:"compressedBytes"`
}

func defaultAccessModeForKind(kind string) string {
	switch kind {
	case "jsonl_agent":
		return "stream_index"
	case "markdown_dir", "local_dir":
		return "derived_fts"
	case "sqlite_ro":
		return "attach_ro"
	case "parquet_cold":
		return "cold_scan"
	case "mcp_ro":
		return "mcp_q_invoke"
	default:
		return "stream_index"
	}
}

func defaultTrustLevelForKind(kind string) string {
	if kind == "mcp_ro" {
		return "secondary_clue"
	}
	return "ground_truth"
}

func normalizeRouteStore(rs RouteStore) (RouteStore, error) {
	rs.StoreID = strings.TrimSpace(rs.StoreID)
	rs.Kind = strings.ToLower(strings.TrimSpace(rs.Kind))
	if rs.StoreID == "" {
		return rs, errors.New("route store: storeId is required")
	}
	switch rs.Kind {
	case "local_dir":
		rs.Kind = "markdown_dir"
	case "jsonl_agent", "markdown_dir", "sqlite_ro", "parquet_cold", "mcp_ro":
	default:
		return rs, fmt.Errorf("route store: unsupported kind %q", rs.Kind)
	}
	rs.Name = cmp.Or(strings.TrimSpace(rs.Name), rs.StoreID)
	rs.DeviceID = cmp.Or(strings.TrimSpace(rs.DeviceID), "local")
	rs.AccessMode = cmp.Or(strings.TrimSpace(rs.AccessMode), defaultAccessModeForKind(rs.Kind))
	rs.TrustLevel = cmp.Or(strings.TrimSpace(rs.TrustLevel), defaultTrustLevelForKind(rs.Kind))
	if rs.TrustLevel != "ground_truth" && rs.TrustLevel != "secondary_clue" {
		rs.TrustLevel = defaultTrustLevelForKind(rs.Kind)
	}
	rs.Status = cmp.Or(strings.TrimSpace(rs.Status), "active")
	return rs, nil
}

func (s *Store) UpsertRouteStore(ctx context.Context, rs RouteStore) (RouteStore, error) {
	norm, err := normalizeRouteStore(rs)
	if err != nil {
		return RouteStore{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	norm.UpdatedAt = now
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		return upsertRouteStoreTx(ctx, tx, norm, now)
	})
	return norm, err
}

func upsertRouteStoreTx(ctx context.Context, tx *sql.Tx, rs RouteStore, now string) error {
	cfgJSON := "{}"
	if len(rs.Config) > 0 {
		if b, err := json.Marshal(rs.Config); err == nil {
			cfgJSON = string(b)
		}
	}
	enabledInt := 0
	if rs.Enabled {
		enabledInt = 1
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO idx_route_stores (store_id,kind,name,device_id,uri,workspace_key,access_mode,trust_level,config_json,enabled,status,item_count,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(store_id) DO UPDATE SET
			kind=excluded.kind,
			name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE idx_route_stores.name END,
			device_id=CASE WHEN excluded.device_id<>'' THEN excluded.device_id ELSE idx_route_stores.device_id END,
			uri=CASE WHEN excluded.uri<>'' THEN excluded.uri ELSE idx_route_stores.uri END,
			workspace_key=CASE WHEN excluded.workspace_key<>'' THEN excluded.workspace_key ELSE idx_route_stores.workspace_key END,
			access_mode=excluded.access_mode,
			trust_level=excluded.trust_level,
			config_json=CASE WHEN excluded.config_json<>'{}' THEN excluded.config_json ELSE idx_route_stores.config_json END,
			enabled=excluded.enabled,
			status=excluded.status,
			item_count=CASE WHEN excluded.item_count>0 THEN excluded.item_count ELSE idx_route_stores.item_count END,
			updated_at=excluded.updated_at`,
		rs.StoreID, rs.Kind, rs.Name, rs.DeviceID, rs.URI, rs.WorkspaceKey, rs.AccessMode, rs.TrustLevel, cfgJSON, enabledInt, rs.Status, rs.ItemCount, now)
	return err
}

func (s *Store) ListRouteStores(ctx context.Context, kind string, onlyEnabled bool) ([]RouteStore, error) {
	q := `SELECT store_id,kind,name,device_id,uri,workspace_key,access_mode,trust_level,config_json,enabled,status,item_count,updated_at FROM idx_route_stores WHERE 1=1`
	var args []any
	if k := strings.TrimSpace(kind); k != "" {
		q += ` AND kind=?`
		args = append(args, k)
	}
	if onlyEnabled {
		q += ` AND enabled=1`
	}
	q += ` ORDER BY kind, store_id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RouteStore{}
	for rows.Next() {
		var rs RouteStore
		var cfgStr string
		var en int
		if err := rows.Scan(&rs.StoreID, &rs.Kind, &rs.Name, &rs.DeviceID, &rs.URI, &rs.WorkspaceKey, &rs.AccessMode, &rs.TrustLevel, &cfgStr, &en, &rs.Status, &rs.ItemCount, &rs.UpdatedAt); err != nil {
			return nil, err
		}
		rs.Enabled = en != 0
		if cfgStr != "" && cfgStr != "{}" {
			_ = json.Unmarshal([]byte(cfgStr), &rs.Config)
		}
		out = append(out, rs)
	}
	return out, rows.Err()
}

func (s *Store) DeleteRouteStore(ctx context.Context, storeID string) error {
	storeID = strings.TrimSpace(storeID)
	if storeID == "" {
		return errors.New("storeId is required")
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM idx_route_stores WHERE store_id=?`, storeID)
		return err
	})
}

func (s *Store) QueryRouteCatalog(ctx context.Context, workspaceKey, kind, query string, limit int) ([]RouteCatalogEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT c.catalog_id,c.store_id,c.item_id,c.kind,c.device_id,c.workspace_key,c.title,c.tags_text,c.time_min,c.time_max,c.trust_level,c.locator_json,c.updated_at
		FROM idx_route_catalog c JOIN idx_route_stores s ON s.store_id=c.store_id WHERE s.enabled=1`
	var args []any
	if ws := strings.TrimSpace(workspaceKey); ws != "" {
		q += ` AND (c.workspace_key=? OR c.workspace_key='')`
		args = append(args, ws)
	}
	if k := strings.TrimSpace(kind); k != "" {
		q += ` AND c.kind=?`
		args = append(args, k)
	}
	if kw := strings.TrimSpace(query); kw != "" {
		like := "%" + kw + "%"
		q += ` AND (c.title LIKE ? OR c.tags_text LIKE ? OR c.item_id LIKE ?)`
		args = append(args, like, like, like)
	}
	q += ` ORDER BY c.time_max DESC, c.updated_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RouteCatalogEntry{}
	for rows.Next() {
		var e RouteCatalogEntry
		var locStr string
		if err := rows.Scan(&e.CatalogID, &e.StoreID, &e.ItemID, &e.Kind, &e.DeviceID, &e.WorkspaceKey, &e.Title, &e.TagsText, &e.TimeMin, &e.TimeMax, &e.TrustLevel, &locStr, &e.UpdatedAt); err != nil {
			return nil, err
		}
		if locStr != "" && locStr != "{}" {
			_ = json.Unmarshal([]byte(locStr), &e.Locator)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func ParseMarkdownSections(path, content string) (title, frontmatterJSON, tagsText string, sections []DocumentSectionInput) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	startIdx := 0
	fm := map[string]any{}
	var tags []string

	if len(lines) >= 3 && strings.TrimSpace(lines[0]) == "---" {
		endFM := -1
		for i := 1; i < len(lines) && i < 120; i++ {
			if t := strings.TrimSpace(lines[i]); t == "---" || t == "..." {
				endFM = i
				break
			}
		}
		if endFM > 0 {
			inTagsList := false
			for i := 1; i < endFM; i++ {
				line := lines[i]
				trim := strings.TrimSpace(line)
				if trim == "" || strings.HasPrefix(trim, "#") {
					continue
				}
				if inTagsList && (strings.HasPrefix(trim, "- ") || strings.HasPrefix(trim, "* ")) {
					tag := strings.Trim(strings.TrimSpace(trim[2:]), "\"'")
					if tag != "" {
						tags = append(tags, tag)
					}
					continue
				}
				inTagsList = false
				if k, v, ok := strings.Cut(trim, ":"); ok {
					k = strings.ToLower(strings.TrimSpace(k))
					v = strings.TrimSpace(v)
					if k == "tags" || k == "tag" || k == "keywords" {
						if v == "" {
							inTagsList = true
						} else {
							vClean := strings.Trim(v, "[]")
							for _, part := range strings.Split(vClean, ",") {
								if tag := strings.Trim(strings.TrimSpace(part), "\"'"); tag != "" {
									tags = append(tags, tag)
								}
							}
						}
					} else if v != "" {
						cleanV := strings.Trim(v, "\"'")
						fm[k] = cleanV
						if k == "title" && title == "" {
							title = cleanV
						}
					}
				}
			}
			if len(tags) > 0 {
				fm["tags"] = dedupStrings(tags)
			}
			startIdx = endFM + 1
		}
	}

	type headingFrame struct {
		level int
		text  string
	}
	var stack []headingFrame
	var curLines []string
	curStartLine := startIdx + 1
	curLevel := 0
	curHeadingPath := ""
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	flush := func(endLine int) {
		body := strings.TrimSpace(strings.Join(curLines, "\n"))
		if body == "" {
			return
		}
		hp := curHeadingPath
		if hp == "" {
			hp = cmp.Or(title, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
		}
		sections = append(sections, DocumentSectionInput{
			Ordinal:       len(sections) + 1,
			HeadingPath:   hp,
			HeadingLevel:  curLevel,
			StartLine:     curStartLine,
			EndLine:       max(curStartLine, endLine),
			ContentText:   body,
			ContentSHA256: ContentSHA256(body),
		})
	}

	for i := startIdx; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)

		if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
			ch := trimmed[0]
			cnt := 0
			for cnt < len(trimmed) && trimmed[cnt] == ch {
				cnt++
			}
			if cnt >= 3 {
				if !inFence {
					inFence, fenceChar, fenceLen = true, ch, cnt
				} else if ch == fenceChar && cnt >= fenceLen && strings.TrimSpace(trimmed[cnt:]) == "" {
					inFence = false
				}
				curLines = append(curLines, line)
				continue
			}
		}

		if !inFence {
			if lvl, hText, ok := parseATXHeading(line); ok {
				flush(i)
				if lvl == 1 && title == "" {
					title = hText
				}
				for len(stack) > 0 && stack[len(stack)-1].level >= lvl {
					stack = stack[:len(stack)-1]
				}
				stack = append(stack, headingFrame{level: lvl, text: hText})
				parts := make([]string, len(stack))
				for idx, f := range stack {
					parts[idx] = f.text
				}
				curHeadingPath = strings.Join(parts, " > ")
				curLevel = lvl
				curStartLine = i + 1
				curLines = []string{line}
				continue
			}
		}
		curLines = append(curLines, line)
	}
	flush(len(lines))

	if title == "" {
		title = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	if len(sections) == 0 && strings.TrimSpace(normalized) != "" {
		body := strings.TrimSpace(normalized)
		sections = append(sections, DocumentSectionInput{
			Ordinal:       1,
			HeadingPath:   title,
			HeadingLevel:  0,
			StartLine:     1,
			EndLine:       len(lines),
			ContentText:   body,
			ContentSHA256: ContentSHA256(body),
		})
	}
	frontmatterJSON = "{}"
	if len(fm) > 0 {
		if b, err := json.Marshal(fm); err == nil {
			frontmatterJSON = string(b)
		}
	}
	tagsText = strings.Join(dedupStrings(tags), ",")
	return title, frontmatterJSON, tagsText, sections
}

func parseATXHeading(line string) (int, string, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 2 || trimmed[0] != '#' {
		return 0, "", false
	}
	lvl := 0
	for lvl < len(trimmed) && lvl < 6 && trimmed[lvl] == '#' {
		lvl++
	}
	if lvl == 0 || lvl >= len(trimmed) || (trimmed[lvl] != ' ' && trimmed[lvl] != '\t') {
		return 0, "", false
	}
	text := strings.TrimSpace(strings.TrimRight(trimmed[lvl:], "# \t"))
	if text == "" {
		return 0, "", false
	}
	return lvl, text, true
}

func makeDocID(deviceID, storeID, path string) string {
	return "doc:" + ContentSHA256(deviceID+"\x00"+storeID+"\x00"+filepath.ToSlash(path))
}

func makeSectionUID(docID string, ordinal int, headingPath string) string {
	return fmt.Sprintf("docsec:%s:%d:%s", strings.TrimPrefix(docID, "doc:"), ordinal, ContentSHA256(headingPath)[:8])
}

func (s *Store) SyncMarkdownDirectory(ctx context.Context, storeID, deviceID, rootDir, workspaceKey string) (IngestResult, error) {
	return s.SyncLocalDirectory(ctx, storeID, deviceID, rootDir, workspaceKey, nil)
}

func (s *Store) routeStoresUnchanged(ctx context.Context, stores []RouteStore, defaultDev string) (bool, string, int64, bool) {
	for _, rs := range stores {
		if rs.DeviceID == "" {
			rs.DeviceID = defaultDev
		}
		norm, err := normalizeRouteStore(rs)
		if err != nil {
			return false, "", 0, false
		}
		cfgJSON := "{}"
		if len(norm.Config) > 0 {
			if b, merr := json.Marshal(norm.Config); merr == nil {
				cfgJSON = string(b)
			}
		}
		wantEn := 0
		if norm.Enabled {
			wantEn = 1
		}
		var curKind, curName, curDev, curURI, curWS, curAccess, curTrust, curCfg, curStatus string
		var curEn, curCount int
		err = s.db.QueryRowContext(ctx, `SELECT kind,name,device_id,uri,workspace_key,access_mode,trust_level,config_json,enabled,status,item_count FROM idx_route_stores WHERE store_id=?`, norm.StoreID).Scan(
			&curKind, &curName, &curDev, &curURI, &curWS, &curAccess, &curTrust, &curCfg, &curEn, &curStatus, &curCount)
		if err != nil {
			return false, "", 0, true
		}
		if curKind != norm.Kind ||
			(norm.Name != "" && curName != norm.Name) ||
			(norm.DeviceID != "" && curDev != norm.DeviceID) ||
			(norm.URI != "" && curURI != norm.URI) ||
			(norm.WorkspaceKey != "" && curWS != norm.WorkspaceKey) ||
			curAccess != norm.AccessMode ||
			curTrust != norm.TrustLevel ||
			(cfgJSON != "{}" && curCfg != cfgJSON) ||
			curEn != wantEn ||
			curStatus != norm.Status ||
			(norm.ItemCount > 0 && curCount != norm.ItemCount) {
			return false, "", 0, true
		}
	}
	var gen, seqStr string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM idx_meta WHERE key='index_generation'`).Scan(&gen); err != nil {
		return false, "", 0, true
	}
	_ = s.db.QueryRowContext(ctx, `SELECT value FROM idx_meta WHERE key='global_index_seq'`).Scan(&seqStr)
	curSeq, _ := strconv.ParseInt(seqStr, 10, 64)
	return true, gen, curSeq, true
}

func (s *Store) CommitIngest(ctx context.Context, batch IngestBatch) (IngestResult, error) {
	res := IngestResult{SchemaVersion: SchemaVersion}
	defaultDev := cmp.Or(strings.TrimSpace(batch.DeviceID), "local")
	defaultStore := cmp.Or(strings.TrimSpace(batch.StoreID), "default")
	if len(batch.Sessions) == 0 && len(batch.Documents) == 0 {
		if unchanged, gen, curSeq, ok := s.routeStoresUnchanged(ctx, batch.Stores, defaultDev); ok && unchanged {
			res.IndexGeneration = gen
			res.MaxSeq = curSeq
			res.StoresUpserted = len(batch.Stores)
			return res, nil
		}
	}
	var sinceMerge int64

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		gen, globalSeq, sm, err := readMetaSeqsTx(ctx, tx)
		if err != nil {
			return err
		}
		origSeq, origSM := globalSeq, sm
		res.IndexGeneration = gen
		cwdSet := map[string]bool{}
		touchedStores := map[string]bool{}

		for _, rs := range batch.Stores {
			if rs.DeviceID == "" {
				rs.DeviceID = defaultDev
			}
			norm, nerr := normalizeRouteStore(rs)
			if nerr != nil {
				return nerr
			}
			if err := upsertRouteStoreTx(ctx, tx, norm, now); err != nil {
				return err
			}
			touchedStores[norm.StoreID] = true
			res.StoresUpserted++
		}

		ensureStoreTx := func(storeID, kind, devID, wsKey string) error {
			storeID = cmp.Or(strings.TrimSpace(storeID), defaultStore)
			touchedStores[storeID] = true
			var exists int
			if tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM idx_route_stores WHERE store_id=?`, storeID).Scan(&exists) == nil && exists > 0 {
				return nil
			}
			norm, nerr := normalizeRouteStore(RouteStore{
				StoreID:      storeID,
				Kind:         kind,
				Name:         storeID,
				DeviceID:     cmp.Or(devID, defaultDev),
				WorkspaceKey: wsKey,
				Enabled:      true,
				Status:       "active",
			})
			if nerr != nil {
				return nerr
			}
			return upsertRouteStoreTx(ctx, tx, norm, now)
		}

		if len(batch.Sessions) > 0 {
			for _, sess := range batch.Sessions {
				if sess.SessionUID == "" || sess.Agent == "" {
					continue
				}
				devID := cmp.Or(strings.TrimSpace(sess.DeviceID), defaultDev)
				stID := cmp.Or(strings.TrimSpace(sess.StoreID), defaultStore)
				wsKey := cmp.Or(strings.TrimSpace(sess.WorkspaceKey), batch.WorkspaceKey, CanonicalCWD(sess.CWD))
				sess.DeviceID, sess.StoreID, sess.WorkspaceKey = devID, stID, wsKey
				if err := ensureStoreTx(stID, "jsonl_agent", devID, wsKey); err != nil {
					return err
				}

				vPath := fmt.Sprintf("edge://%s/%s/%s", devID, sess.Agent, sess.SessionUID)
				fileID, err := upsertFileTx(ctx, tx, FileCheckpoint{
					DeviceID:       devID,
					StoreID:        stID,
					WorkspaceKey:   wsKey,
					Agent:          sess.Agent,
					Path:           vPath,
					FormatKind:     "jsonl",
					LifecycleState: "active",
				}, now)
				if err != nil {
					return err
				}
				cStats := CommitStats{Generation: gen}
				if err := commitSessionTx(ctx, tx, sess, fileID, batch.FullSessionScan, now, &globalSeq, &sm, &cStats, cwdSet); err != nil {
					return err
				}
				res.SessionsUpdated += cStats.SessionsUpdated
				res.MessagesWritten += cStats.MessagesWritten
				res.MessagesRemoved += cStats.MessagesRemoved

				var tMin, tMax, title string
				_ = tx.QueryRowContext(ctx, `SELECT started_at,ended_at,title FROM idx_sessions WHERE session_uid=?`, sess.SessionUID).Scan(&tMin, &tMax, &title)
				catID := "cat:sess:" + sess.SessionUID
				locJSON := encodeLocatorJSON(map[string]any{"sessionUid": sess.SessionUID, "agent": sess.Agent, "cwd": sess.CWD})
				_, _ = tx.ExecContext(ctx, `INSERT INTO idx_route_catalog (catalog_id,store_id,item_id,kind,device_id,workspace_key,title,tags_text,time_min,time_max,trust_level,locator_json,updated_at)
					VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
					ON CONFLICT(catalog_id) DO UPDATE SET
						store_id=excluded.store_id,device_id=excluded.device_id,workspace_key=excluded.workspace_key,
						title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE idx_route_catalog.title END,
						time_min=excluded.time_min,time_max=excluded.time_max,locator_json=excluded.locator_json,updated_at=excluded.updated_at`,
					catID, stID, sess.SessionUID, "jsonl_agent", devID, wsKey, cmp.Or(title, sess.SessionUID), sess.Agent, tMin, tMax, "ground_truth", locJSON, now)
			}
		}

		for _, doc := range batch.Documents {
			doc.Path = strings.TrimSpace(doc.Path)
			if doc.Path == "" {
				continue
			}
			devID := cmp.Or(strings.TrimSpace(doc.DeviceID), defaultDev)
			stID := cmp.Or(strings.TrimSpace(doc.StoreID), defaultStore)
			wsKey := cmp.Or(strings.TrimSpace(doc.WorkspaceKey), batch.WorkspaceKey, CanonicalCWD(filepath.Dir(doc.Path)))
			docID := strings.TrimSpace(doc.DocID)
			if docID == "" {
				var existingID string
				if tx.QueryRowContext(ctx, `SELECT doc_id FROM idx_docs WHERE device_id=? AND store_id=? AND path=?`, devID, stID, doc.Path).Scan(&existingID) == nil && existingID != "" {
					docID = existingID
				} else {
					docID = makeDocID(devID, stID, doc.Path)
				}
			}
			stKind := cmp.Or(strings.TrimSpace(doc.StoreKind), "markdown_dir")
			if err := ensureStoreTx(stID, stKind, devID, wsKey); err != nil {
				return err
			}

			if doc.Deleted {
				r, derr := tx.ExecContext(ctx, `DELETE FROM idx_docs WHERE doc_id=?`, docID)
				if derr != nil {
					return derr
				}
				_, _ = tx.ExecContext(ctx, `DELETE FROM idx_route_catalog WHERE catalog_id=?`, "cat:doc:"+docID)
				if n, _ := r.RowsAffected(); n > 0 {
					globalSeq++
					res.DocsDeleted++
					if wsKey != "" {
						cwdSet[wsKey] = true
					}
				}
				continue
			}

			if movedFrom := strings.TrimSpace(doc.MovedFromPath); movedFrom != "" && movedFrom != doc.Path {
				var oldDocID, oldTitle, oldTags string
				var oldSecs int
				if tx.QueryRowContext(ctx, `SELECT doc_id,title,tags_text,section_count FROM idx_docs WHERE device_id=? AND store_id=? AND path=? AND status='active'`, devID, stID, movedFrom).Scan(&oldDocID, &oldTitle, &oldTags, &oldSecs) == nil && oldDocID != "" {
					docURI := cmp.Or(strings.TrimSpace(doc.URI), filePathToURI(doc.Path))
					docMIME := cmp.Or(strings.TrimSpace(doc.MIME), detectLocalMIME(doc.Path))
					newTitle := cmp.Or(strings.TrimSpace(doc.Title), oldTitle, strings.TrimSuffix(filepath.Base(doc.Path), filepath.Ext(doc.Path)))
					newTags := cmp.Or(strings.TrimSpace(doc.TagsText), oldTags)
					globalSeq++
					if _, uerr := tx.ExecContext(ctx, `UPDATE idx_docs SET path=?,uri=?,mime=?,title=?,tags_text=?,workspace_key=?,mtime_ns=?,size_bytes=?,index_seq=?,status='active',updated_at=? WHERE doc_id=?`,
						doc.Path, docURI, docMIME, newTitle, newTags, wsKey, doc.MtimeNS, doc.SizeBytes, globalSeq, now, oldDocID); uerr != nil {
						return fmt.Errorf("move idx_docs %s -> %s: %w", movedFrom, doc.Path, uerr)
					}
					catID := "cat:doc:" + oldDocID
					locJSON := encodeLocatorJSON(map[string]any{"docId": oldDocID, "path": doc.Path, "uri": docURI, "mime": docMIME, "sections": oldSecs})
					_, _ = tx.ExecContext(ctx, `INSERT INTO idx_route_catalog (catalog_id,store_id,item_id,kind,device_id,workspace_key,title,tags_text,time_min,time_max,trust_level,locator_json,updated_at)
						VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
						ON CONFLICT(catalog_id) DO UPDATE SET
							title=excluded.title,tags_text=excluded.tags_text,workspace_key=excluded.workspace_key,
							time_max=excluded.time_max,locator_json=excluded.locator_json,updated_at=excluded.updated_at`,
						catID, stID, oldDocID, stKind, devID, wsKey, newTitle, newTags, now, now, "ground_truth", locJSON, now)
					res.DocsMoved++
					if wsKey != "" {
						cwdSet[wsKey] = true
					}
					continue
				}
			}

			sections := doc.Sections
			title, fmJSON, tags := doc.Title, doc.FrontmatterJSON, doc.TagsText
			if len(sections) == 0 && doc.RawMarkdown != "" {
				pTitle, pFM, pTags, pSecs := ParseMarkdownSections(doc.Path, doc.RawMarkdown)
				title = cmp.Or(strings.TrimSpace(title), pTitle)
				fmJSON = cmp.Or(strings.TrimSpace(fmJSON), pFM)
				tags = cmp.Or(strings.TrimSpace(tags), pTags)
				sections = pSecs
			}
			title = cmp.Or(strings.TrimSpace(title), strings.TrimSuffix(filepath.Base(doc.Path), filepath.Ext(doc.Path)))
			fmJSON = cmp.Or(strings.TrimSpace(fmJSON), "{}")
			docSHA := doc.ContentSHA256
			if docSHA == "" {
				if doc.RawMarkdown != "" {
					docSHA = ContentSHA256(doc.RawMarkdown)
				} else {
					var sb strings.Builder
					for _, sec := range sections {
						sb.WriteString(sec.HeadingPath)
						sb.WriteByte('\n')
						sb.WriteString(sec.ContentText)
						sb.WriteByte('\n')
					}
					docSHA = ContentSHA256(sb.String())
				}
			}

			docURI := cmp.Or(strings.TrimSpace(doc.URI), filePathToURI(doc.Path))
			docMIME := cmp.Or(strings.TrimSpace(doc.MIME), detectLocalMIME(doc.Path))
			docProvider := strings.TrimSpace(doc.Provider)

			globalSeq++
			docSeq := globalSeq
			if _, err := tx.ExecContext(ctx, `INSERT INTO idx_docs (doc_id,device_id,store_id,path,uri,mime,provider,title,frontmatter_json,tags_text,workspace_key,content_sha256,mtime_ns,size_bytes,section_count,index_seq,status,updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'active',?)
				ON CONFLICT(doc_id) DO UPDATE SET
					uri=excluded.uri,mime=excluded.mime,provider=excluded.provider,
					title=excluded.title,frontmatter_json=excluded.frontmatter_json,tags_text=excluded.tags_text,
					workspace_key=excluded.workspace_key,content_sha256=excluded.content_sha256,
					mtime_ns=excluded.mtime_ns,size_bytes=excluded.size_bytes,section_count=excluded.section_count,
					index_seq=excluded.index_seq,status='active',updated_at=excluded.updated_at`,
				docID, devID, stID, doc.Path, docURI, docMIME, docProvider, title, fmJSON, tags, wsKey, docSHA, doc.MtimeNS, doc.SizeBytes, len(sections), docSeq, now); err != nil {
				return fmt.Errorf("upsert idx_docs %s: %w", doc.Path, err)
			}

			if _, err := tx.ExecContext(ctx, `DELETE FROM idx_doc_sections WHERE doc_id=?`, docID); err != nil {
				return fmt.Errorf("clear idx_doc_sections %s: %w", docID, err)
			}
			for i, sec := range sections {
				ord := sec.Ordinal
				if ord <= 0 {
					ord = i + 1
				}
				secUID := cmp.Or(strings.TrimSpace(sec.SectionUID), makeSectionUID(docID, ord, sec.HeadingPath))
				secSHA := cmp.Or(strings.TrimSpace(sec.ContentSHA256), ContentSHA256(sec.ContentText))
				sLine := max(sec.StartLine, 1)
				eLine := max(sec.EndLine, sLine)
				secAnchor := strings.TrimSpace(sec.Anchor)
				if secAnchor == "" && (docMIME == "text/markdown" || docMIME == "text/plain") {
					if eLine > sLine {
						secAnchor = fmt.Sprintf("line=%d-%d", sLine, eLine)
					} else {
						secAnchor = fmt.Sprintf("line=%d", sLine)
					}
				}
				secMeta := cmp.Or(strings.TrimSpace(sec.MetaJSON), "{}")
				globalSeq++
				sm++
				if _, err := tx.ExecContext(ctx, `INSERT INTO idx_doc_sections (section_uid,doc_id,ordinal,heading_path,heading_level,start_line,end_line,anchor,meta_json,content_text,content_sha256,index_seq)
					VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
					secUID, docID, ord, sec.HeadingPath, sec.HeadingLevel, sLine, eLine, secAnchor, secMeta, sec.ContentText, secSHA, globalSeq); err != nil {
					return fmt.Errorf("insert idx_doc_sections %s: %w", secUID, err)
				}
				res.SectionsWritten++
			}
			res.DocsWritten++
			if wsKey != "" {
				cwdSet[wsKey] = true
			}

			catID := "cat:doc:" + docID
			locJSON := encodeLocatorJSON(map[string]any{"docId": docID, "path": doc.Path, "uri": docURI, "mime": docMIME, "sections": len(sections)})
			_, _ = tx.ExecContext(ctx, `INSERT INTO idx_route_catalog (catalog_id,store_id,item_id,kind,device_id,workspace_key,title,tags_text,time_min,time_max,trust_level,locator_json,updated_at)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT(catalog_id) DO UPDATE SET
					title=excluded.title,tags_text=excluded.tags_text,workspace_key=excluded.workspace_key,
					time_max=excluded.time_max,locator_json=excluded.locator_json,updated_at=excluded.updated_at`,
				catID, stID, docID, stKind, devID, wsKey, title, tags, now, now, "ground_truth", locJSON, now)
		}

		if len(touchedStores) > 0 && (len(batch.Sessions) > 0 || len(batch.Documents) > 0) {
			stList := sortedTrueKeys(touchedStores)
			ph := sqlPlaceholders(len(stList))
			stArgs := stringsToAny(stList)
			_, _ = tx.ExecContext(ctx, fmt.Sprintf(`UPDATE idx_route_stores SET item_count=(SELECT COUNT(*) FROM idx_route_catalog c WHERE c.store_id=idx_route_stores.store_id) WHERE store_id IN (%s) AND kind IN ('jsonl_agent','markdown_dir','parquet_cold')`, ph), stArgs...)
			_, _ = tx.ExecContext(ctx, fmt.Sprintf(`UPDATE idx_route_stores SET item_count=(SELECT COUNT(*) FROM idx_doc_sections s JOIN idx_docs d ON d.doc_id=s.doc_id WHERE d.store_id=idx_route_stores.store_id AND d.status='active') WHERE store_id IN (%s) AND kind='sqlite_ro'`, ph), stArgs...)
		}

		if globalSeq != origSeq {
			if _, err := tx.ExecContext(ctx, `UPDATE idx_meta SET value=?,updated_at=? WHERE key='global_index_seq'`, strconv.FormatInt(globalSeq, 10), now); err != nil {
				return err
			}
		}
		if sm != origSM {
			if _, err := tx.ExecContext(ctx, `UPDATE idx_meta SET value=?,updated_at=? WHERE key='inserted_since_merge'`, strconv.FormatInt(sm, 10), now); err != nil {
				return err
			}
		}
		sinceMerge, res.MaxSeq, res.TouchedCWDs = sm, globalSeq, sortedTrueKeys(cwdSet)
		return nil
	})
	if err == nil {
		if len(batch.Sessions) > 0 {
			s.invalidateCheckpointCache()
		}
		if sinceMerge >= ftsMergeThreshold {
			_ = s.mergeFTS(ctx)
		}
	}
	return res, err
}

func (s *Store) ArchiveColdMessages(ctx context.Context, opts ColdArchiveOptions) (ColdArchiveResult, error) {
	cutoff := strings.TrimSpace(opts.BeforeTime)
	if cutoff == "" {
		days := opts.BeforeDays
		if days <= 0 {
			days = 180
		}
		cutoff = time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)
	}
	archiveDir := strings.TrimSpace(opts.ArchiveDir)
	if archiveDir == "" {
		archiveDir = filepath.Join(filepath.Dir(s.path), "cold-archives")
	}
	if err := os.MkdirAll(archiveDir, 0o700); err != nil {
		return ColdArchiveResult{}, fmt.Errorf("create archive dir: %w", err)
	}

	type archivedRow struct {
		MessageUID    string `json:"messageUid"`
		SessionUID    string `json:"sessionUid"`
		Agent         string `json:"agent"`
		CWD           string `json:"cwd"`
		DeviceID      string `json:"deviceId"`
		Ordinal       int    `json:"ordinal"`
		Role          string `json:"role"`
		TurnKind      string `json:"turnKind"`
		CreatedAt     string `json:"createdAt"`
		DialogueText  string `json:"dialogueText"`
		ContentSHA256 string `json:"contentSha256"`
		LocatorKind   string `json:"locatorKind"`
		SourceLocator string `json:"sourceLocator"`
	}
	rows, err := s.db.QueryContext(ctx, `SELECT m.message_uid,m.session_uid,s.agent,s.cwd,COALESCE(s.device_id,'local'),m.ordinal,m.role,m.turn_kind,m.created_at,m.dialogue_text,m.content_sha256,m.locator_kind,m.source_locator
		FROM idx_messages m JOIN idx_sessions s ON s.session_uid=m.session_uid
		WHERE m.created_at<>'' AND m.created_at<? ORDER BY m.created_at ASC, m.msg_rowid ASC`, cutoff)
	if err != nil {
		return ColdArchiveResult{}, err
	}
	var toArchive []archivedRow
	var msgUIDs []string
	var timeMin, timeMax string
	wsSet := map[string]bool{}
	for rows.Next() {
		var r archivedRow
		if err := rows.Scan(&r.MessageUID, &r.SessionUID, &r.Agent, &r.CWD, &r.DeviceID, &r.Ordinal, &r.Role, &r.TurnKind, &r.CreatedAt, &r.DialogueText, &r.ContentSHA256, &r.LocatorKind, &r.SourceLocator); err != nil {
			rows.Close()
			return ColdArchiveResult{}, err
		}
		if timeMin == "" || compareTimestampStrings(r.CreatedAt, timeMin) < 0 {
			timeMin = r.CreatedAt
		}
		if timeMax == "" || compareTimestampStrings(r.CreatedAt, timeMax) > 0 {
			timeMax = r.CreatedAt
		}
		if r.CWD != "" {
			wsSet[r.CWD] = true
		}
		toArchive = append(toArchive, r)
		msgUIDs = append(msgUIDs, r.MessageUID)
	}
	rows.Close()
	if len(toArchive) == 0 {
		return ColdArchiveResult{SchemaVersion: SchemaVersion}, nil
	}

	partID := "cold-" + time.Now().UTC().Format("20060102-150405") + "-" + randomHex(3)
	outPath := filepath.Join(archiveDir, partID+".jsonl.zst")
	fh, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return ColdArchiveResult{}, err
	}
	zw, err := zstd.NewWriter(fh, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		_ = fh.Close()
		return ColdArchiveResult{}, err
	}
	bw := bufio.NewWriter(zw)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	for _, r := range toArchive {
		if err := enc.Encode(r); err != nil {
			_ = zw.Close()
			_ = fh.Close()
			_ = os.Remove(outPath)
			return ColdArchiveResult{}, err
		}
	}
	if err := bw.Flush(); err != nil {
		_ = zw.Close()
		_ = fh.Close()
		return ColdArchiveResult{}, err
	}
	if err := zw.Close(); err != nil {
		_ = fh.Close()
		return ColdArchiveResult{}, err
	}
	if err := fh.Close(); err != nil {
		return ColdArchiveResult{}, err
	}
	fi, _ := os.Stat(outPath)
	var compBytes int64
	if fi != nil {
		compBytes = fi.Size()
	}

	pruned := 0
	now := time.Now().UTC().Format(time.RFC3339Nano)
	devID := cmp.Or(strings.TrimSpace(opts.DeviceID), "local")
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		storeID := "cold-archive"
		norm, _ := normalizeRouteStore(RouteStore{
			StoreID:    storeID,
			Kind:       "parquet_cold",
			Name:       "Cold Archive Store",
			DeviceID:   devID,
			URI:        archiveDir,
			AccessMode: "cold_scan",
			TrustLevel: "ground_truth",
			Enabled:    true,
			Status:     "active",
		})
		if err := upsertRouteStoreTx(ctx, tx, norm, now); err != nil {
			return err
		}
		locJSON := encodeLocatorJSON(map[string]any{"archivePath": outPath, "count": len(toArchive), "compressedBytes": compBytes, "format": "jsonl.zst"})
		wsList := sortedTrueKeys(wsSet)
		wsKey := ""
		if len(wsList) == 1 {
			wsKey = wsList[0]
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO idx_route_catalog (catalog_id,store_id,item_id,kind,device_id,workspace_key,title,tags_text,time_min,time_max,trust_level,locator_json,updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			"cat:cold:"+partID, storeID, partID, "parquet_cold", devID, wsKey,
			fmt.Sprintf("Cold archive %s (%d msgs)", partID, len(toArchive)),
			strings.Join(wsList, ","), timeMin, timeMax, "ground_truth", locJSON, now); err != nil {
			return err
		}
		if opts.PruneHot {
			for i := 0; i < len(msgUIDs); i += 200 {
				chunk := msgUIDs[i:min(i+200, len(msgUIDs))]
				r, derr := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM idx_messages WHERE message_uid IN (%s)`, sqlPlaceholders(len(chunk))), stringsToAny(chunk)...)
				if derr != nil {
					return derr
				}
				if n, _ := r.RowsAffected(); n > 0 {
					pruned += int(n)
				}
			}
			_, _ = tx.ExecContext(ctx, `UPDATE idx_sessions SET message_count=(SELECT COUNT(*) FROM idx_messages m WHERE m.session_uid=idx_sessions.session_uid)`)
		}
		_, _ = tx.ExecContext(ctx, `UPDATE idx_route_stores SET item_count=(SELECT COUNT(*) FROM idx_route_catalog c WHERE c.store_id=idx_route_stores.store_id) WHERE store_id=?`, storeID)
		return nil
	})
	if err != nil {
		return ColdArchiveResult{}, err
	}
	if opts.PruneHot && pruned > 0 {
		_, _ = s.db.ExecContext(ctx, `PRAGMA incremental_vacuum(256); PRAGMA optimize;`)
	}
	return ColdArchiveResult{
		SchemaVersion:   SchemaVersion,
		PartitionID:     partID,
		ArchivePath:     outPath,
		ArchivedCount:   len(toArchive),
		PrunedCount:     pruned,
		TimeMin:         timeMin,
		TimeMax:         timeMax,
		CompressedBytes: compBytes,
	}, nil
}

func DeriveWorkspaceKey(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return ""
	}
	clean := filepath.ToSlash(filepath.Clean(cwd))
	parts := strings.Split(strings.Trim(clean, "/"), "/")
	if len(parts) >= 2 {
		return strings.ToLower(parts[len(parts)-2] + "/" + parts[len(parts)-1])
	}
	if len(parts) == 1 {
		return strings.ToLower(parts[0])
	}
	return ""
}

var _ = slices.Contains[[]string, string]
