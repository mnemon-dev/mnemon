package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"github.com/mnemon-dev/mnemon/pkg/internal/fileidentity"
)

const (
	defaultQueryTimeout = 3 * time.Second
	defaultMaxRows      = 200
	maxROPoolSize       = 4
	maxExternalAttached = 5
)

type Scope struct {
	Workspaces       *WorkspaceFilter `json:"workspaces,omitempty"`
	CWD              string           `json:"cwd,omitempty"`
	SessionUIDs      []string         `json:"sessionUids,omitempty"`
	All              bool             `json:"all,omitempty"`
	IncludeAutomated bool             `json:"includeAutomated,omitempty"`
}

type cwdCacheEntry struct {
	canon    string
	variants []string
	expNano  int64
}

var (
	cwdCacheMu sync.RWMutex
	cwdCache   = map[string]cwdCacheEntry{}
)

const cwdCacheTTL = int64(250 * time.Millisecond)

func computeCanonicalCWD(p string) string {
	if p = strings.TrimSpace(p); p == "" {
		return ""
	}
	if fileidentity.ImportedPOSIX(p) {
		return fileidentity.CleanWorkspace(p)
	}
	if !filepath.IsAbs(p) {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
	}
	trim := func(s string) string {
		if s = filepath.Clean(s); s == string(filepath.Separator) {
			return s
		}
		return strings.TrimRight(s, "/")
	}
	cleaned := filepath.Clean(p)
	if cleaned == string(filepath.Separator) {
		return cleaned
	}
	if r, err := filepath.EvalSymlinks(cleaned); err == nil && r != "" {
		return trim(r)
	}
	var tail []string
	for cur := cleaned; ; {
		parent := filepath.Dir(cur)
		if parent == cur {
			return trim(cleaned)
		}
		tail, cur = append(tail, filepath.Base(cur)), parent
		if r, err := filepath.EvalSymlinks(cur); err == nil && r != "" {
			slices.Reverse(tail)
			return trim(filepath.Join(append([]string{r}, tail...)...))
		}
	}
}

func CanonicalCWD(p string) string {
	raw := strings.TrimSpace(p)
	if raw == "" {
		return ""
	}
	now := time.Now().UnixNano()
	cwdCacheMu.RLock()
	if ent, ok := cwdCache[raw]; ok && now < ent.expNano {
		c := ent.canon
		cwdCacheMu.RUnlock()
		return c
	}
	cwdCacheMu.RUnlock()

	canon := computeCanonicalCWD(raw)
	variants := computeCWDVariantsWithCanon(raw, canon)
	cwdCacheMu.Lock()
	if len(cwdCache) >= 512 {
		cwdCache = make(map[string]cwdCacheEntry, 64)
	}
	cwdCache[raw] = cwdCacheEntry{canon: canon, variants: variants, expNano: now + cwdCacheTTL}
	cwdCacheMu.Unlock()
	return canon
}

func computeCWDVariantsWithCanon(p, canon string) []string {
	cleaned := strings.TrimRight(fileidentity.CleanWorkspace(strings.TrimSpace(p)), "/")
	if cleaned == "" || cleaned == "." {
		return nil
	}
	var out []string
	add := func(v string) {
		if v = strings.TrimRight(fileidentity.CleanWorkspace(v), "/"); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	add(canon)
	add(cleaned)
	for _, base := range []string{canon, cleaned} {
		for _, pre := range []string{"/var/", "/tmp/", "/etc/"} {
			if strings.HasPrefix(base, "/private"+pre) {
				add("/" + strings.TrimPrefix(base, "/private/"))
			} else if strings.HasPrefix(base, pre) {
				add("/private" + base)
			}
		}
	}
	return out
}

func cwdVariants(p string) []string {
	raw := strings.TrimSpace(p)
	if raw == "" {
		return nil
	}
	now := time.Now().UnixNano()
	cwdCacheMu.RLock()
	if ent, ok := cwdCache[raw]; ok && now < ent.expNano {
		v := ent.variants
		cwdCacheMu.RUnlock()
		if len(v) == 0 {
			return nil
		}
		return v[:len(v):len(v)]
	}
	cwdCacheMu.RUnlock()

	canon := computeCanonicalCWD(raw)
	variants := computeCWDVariantsWithCanon(raw, canon)
	cwdCacheMu.Lock()
	if len(cwdCache) >= 512 {
		cwdCache = make(map[string]cwdCacheEntry, 64)
	}
	cwdCache[raw] = cwdCacheEntry{canon: canon, variants: variants, expNano: now + cwdCacheTTL}
	cwdCacheMu.Unlock()
	if len(variants) == 0 {
		return nil
	}
	return variants[:len(variants):len(variants)]
}

func (sc Scope) Key() string {
	suf := ""
	if sc.IncludeAutomated {
		suf = ":auto"
	}
	switch {
	case sc.Workspaces != nil:
		return sc.Workspaces.key() + suf
	case sc.All:
		return "all" + suf
	case sc.CWD != "":
		return "cwd:" + CanonicalCWD(sc.CWD) + suf
	case len(sc.SessionUIDs) > 0:
		cp := slices.Clone(sc.SessionUIDs)
		slices.Sort(cp)
		return "sessions:" + strings.Join(cp, ",") + suf
	default:
		return "all" + suf
	}
}

type QueryRequest struct {
	SQL            string
	Scope          Scope
	MaxRows        int
	Timeout        time.Duration
	HorizonDB      string
	LazyProjection bool
}

type SearchRequest struct {
	Query      string        `json:"query"`
	Scope      Scope         `json:"scope"`
	SessionUID string        `json:"sessionUid,omitempty"`
	MinSeq     int64         `json:"minSeq,omitempty"`
	Limit      int           `json:"limit,omitempty"`
	Mode       string        `json:"mode,omitempty"`
	Timeout    time.Duration `json:"-"`
}

type QueryResult struct {
	SchemaVersion int              `json:"schemaVersion"`
	Columns       []string         `json:"columns"`
	Rows          []map[string]any `json:"rows"`
	RowCount      int              `json:"rowCount"`
	Truncated     bool             `json:"truncated"`
	Watermark     Watermark        `json:"watermark"`
	CacheHit      bool             `json:"cacheHit"`
	DurationMs    float64          `json:"durationMs"`
}

type extAttachedDB struct {
	alias, storeID, name, path, statSig string
}

type extRouteRow struct {
	storeID, name, uri string
}

type scopedWatermarkInfo struct {
	wm       Watermark
	msgCount int64
}

type roHandle struct {
	db                                                    *sql.DB
	idxInode                                              int64
	idxAlias, hzAlias, hzPath, hzStat                     string
	hzAttached, hasHzRecords, hasOrigin, hasTurn          bool
	hasHzConsolidated, hasHzDirectives                    bool
	hasDeviceCols, hasV3Docs, hasDocMetaCols, hasV3Routes bool
	hasMsgCJK, hasDocCJK                                  bool
	extAttached                                           map[string]extAttachedDB
	activeExtSig                                          string
	forbidden                                             map[string]bool
	activeScopeKey, activeHzSig, activeGen                string
	staticViewsGen, installedExtViewSig                   string
	installedExtView, installedEmptyHz                    bool
	cachedIdxSig, cachedGen                               string
	wmCache                                               map[string]scopedWatermarkInfo
	extRouteScope                                         string
	extRouteRows                                          []extRouteRow
	ftsReady                                              bool
	ftsFullSig                                            string
}

func (h *roHandle) close() {
	if h != nil && h.db != nil {
		_ = h.db.Close()
		h.db = nil
	}
}

type Guard struct {
	indexDBPath, horizonDBPath string
	mu                         sync.Mutex
	idle                       []*roHandle
	closed                     bool
}

func NewGuard(indexDBPath, horizonDBPath string) *Guard {
	return &Guard{indexDBPath: indexDBPath, horizonDBPath: horizonDBPath}
}

func (g *Guard) Close() error {
	g.mu.Lock()
	idle := g.idle
	g.closed, g.idle = true, nil
	g.mu.Unlock()
	for _, h := range idle {
		h.close()
	}
	return nil
}

func (g *Guard) acquireHandle(ctx context.Context) (*roHandle, error) {
	curInode := pathInode(g.indexDBPath)
	g.mu.Lock()
	for len(g.idle) > 0 {
		h := g.idle[len(g.idle)-1]
		g.idle = g.idle[:len(g.idle)-1]
		if curInode != 0 && h.idxInode == curInode && h.db != nil {
			g.mu.Unlock()
			return h, nil
		}
		h.close()
	}
	g.mu.Unlock()
	if _, err := os.Stat(g.indexDBPath); err != nil {
		return nil, fmt.Errorf("index db missing: %w", err)
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	idxAlias := "_i_" + randomHex(4)
	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout=1000; PRAGMA temp_store=MEMORY; PRAGMA cache_size=-2000; PRAGMA mmap_size=0;`); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`ATTACH DATABASE ? AS %s`, idxAlias), sqliteURI(g.indexDBPath, "mode=ro")); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("attach index ro: %w", err)
	}
	h := &roHandle{
		db: db, idxInode: pathInode(g.indexDBPath), idxAlias: idxAlias, hzAlias: "_h_" + randomHex(4),
		hasOrigin:      dbTableHasColumn(ctx, db, idxAlias, "idx_sessions", "origin_kind"),
		hasTurn:        dbTableHasColumn(ctx, db, idxAlias, "idx_messages", "turn_kind"),
		hasDeviceCols:  dbTableHasColumn(ctx, db, idxAlias, "idx_sessions", "device_id"),
		hasV3Docs:      dbSchemaHasTable(ctx, db, idxAlias, "idx_docs") && dbSchemaHasTable(ctx, db, idxAlias, "idx_doc_sections"),
		hasDocMetaCols: dbTableHasColumn(ctx, db, idxAlias, "idx_docs", "mime"),
		hasV3Routes:    dbSchemaHasTable(ctx, db, idxAlias, "idx_route_stores") && dbSchemaHasTable(ctx, db, idxAlias, "idx_route_catalog"),
		hasMsgCJK:      dbSchemaHasTable(ctx, db, idxAlias, "idx_messages_cjk"),
		hasDocCJK:      dbSchemaHasTable(ctx, db, idxAlias, "idx_doc_sections_cjk"),
		extAttached:    map[string]extAttachedDB{},
		wmCache:        map[string]scopedWatermarkInfo{},
		forbidden:      map[string]bool{strings.ToUpper(idxAlias): true},
	}
	if err := h.collectSchemaForbidden(ctx, idxAlias, false); err != nil {
		h.close()
		return nil, fmt.Errorf("inspect index schema: %w", err)
	}
	return h, nil
}

func (g *Guard) releaseHandle(h *roHandle, broken bool) {
	if h == nil || broken {
		h.close()
		return
	}
	g.mu.Lock()
	if g.closed || len(g.idle) >= maxROPoolSize {
		g.mu.Unlock()
		h.close()
		return
	}
	g.idle = append(g.idle, h)
	g.mu.Unlock()
}

var allowedShadowHz = map[string]bool{"HZ_RECORDS": true, "HZ_CHUNKS": true, "HZ_THREADS": true, "HZ_EVENTS": true, "HZ_FACTS": true, "HZ_DIRECTIVES": true, "HZ_EVIDENCE": true}

func (h *roHandle) collectSchemaForbidden(ctx context.Context, alias string, skipHz bool) error {
	rows, err := h.db.QueryContext(ctx, fmt.Sprintf(`SELECT name FROM %s.sqlite_master`, alias))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil && name != "" {
			if up := strings.ToUpper(name); !(skipHz && allowedShadowHz[up]) {
				h.forbidden[up] = true
			}
		}
	}
	return rows.Err()
}

func (h *roHandle) detachHorizon(ctx context.Context) {
	if h.hzAttached {
		_, _ = h.db.ExecContext(ctx, `PRAGMA query_only=OFF;`)
		_, _ = h.db.ExecContext(ctx, fmt.Sprintf(`DETACH DATABASE %s`, h.hzAlias))
		h.hzAttached, h.hasHzRecords, h.hzPath, h.hzStat, h.activeHzSig = false, false, "", "", ""
	}
}

func (h *roHandle) ensureHorizonAttached(ctx context.Context, horizonPath string) (string, error) {
	statSig := fileStatSig(horizonPath)
	if horizonPath == "" || statSig == "" {
		h.detachHorizon(ctx)
		return "", nil
	}
	if h.hzAttached && h.hzPath == horizonPath && h.hzStat == statSig {
		return horizonPath + "|" + statSig, nil
	}
	h.detachHorizon(ctx)
	_, _ = h.db.ExecContext(ctx, `PRAGMA query_only=OFF;`)
	if _, err := h.db.ExecContext(ctx, fmt.Sprintf(`ATTACH DATABASE ? AS %s`, h.hzAlias), sqliteURI(horizonPath, "mode=ro")); err != nil {
		return "", fmt.Errorf("attach horizon db: %w", err)
	}
	if err := h.collectSchemaForbidden(ctx, h.hzAlias, true); err != nil {
		_, _ = h.db.ExecContext(ctx, fmt.Sprintf(`DETACH DATABASE %s`, h.hzAlias))
		return "", fmt.Errorf("inspect horizon db: %w", err)
	}
	h.forbidden[strings.ToUpper(h.hzAlias)] = true
	h.hasHzRecords = dbSchemaHasTable(ctx, h.db, h.hzAlias, "hz_records")
	h.hasHzConsolidated = dbTableHasColumn(ctx, h.db, h.hzAlias, "hz_records", "consolidated")
	h.hasHzDirectives = dbTableHasColumn(ctx, h.db, h.hzAlias, "hz_directives", "directive_id")
	h.hzAttached, h.hzPath, h.hzStat = true, horizonPath, statSig
	return horizonPath + "|" + statSig, nil
}

func dbSchemaHasTable(ctx context.Context, db *sql.DB, schemaPrefix, table string) bool {
	q := `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`
	if schemaPrefix != "" {
		q = fmt.Sprintf(`SELECT COUNT(*) FROM %s.sqlite_master WHERE type='table' AND name=?`, schemaPrefix)
	}
	var cnt int
	return db.QueryRowContext(ctx, q, table).Scan(&cnt) == nil && cnt > 0
}

func sanitizeExtSchemaAlias(storeID string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(storeID)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			sb.WriteRune(r)
		} else if r == '-' || r == '.' || r == ':' || r == '/' {
			sb.WriteByte('_')
		}
	}
	core := strings.Trim(sb.String(), "_")
	if core == "" {
		core = "db"
	}
	if len(core) > 28 {
		core = core[:28]
	}
	if strings.HasPrefix(core, "ext_") {
		return core
	}
	return "ext_" + core
}

func (h *roHandle) ensureExternalSQLiteAttached(ctx context.Context, scope Scope) (string, error) {
	if !h.hasV3Routes {
		return "", nil
	}
	if key := scope.Key(); h.extRouteScope != key {
		rows, err := h.db.QueryContext(ctx, fmt.Sprintf(`SELECT store_id,name,uri FROM %s.idx_route_stores WHERE kind='sqlite_ro' AND enabled=1 AND %s ORDER BY store_id LIMIT %d`, h.idxAlias, scope.workspacePredicate("workspace_key"), maxExternalAttached))
		if err != nil {
			return "", err
		}
		var routeRows []extRouteRow
		for rows.Next() {
			var sid, name, uri string
			if rows.Scan(&sid, &name, &uri) == nil {
				uri = strings.TrimSpace(uri)
				if uri != "" {
					routeRows = append(routeRows, extRouteRow{storeID: sid, name: name, uri: uri})
				}
			}
		}
		rows.Close()
		h.extRouteRows = routeRows
		h.extRouteScope = key
	}
	if len(h.extRouteRows) == 0 && len(h.extAttached) == 0 {
		h.activeExtSig = ""
		return "", nil
	}
	type wantExt struct{ alias, storeID, name, path, statSig string }
	desired := map[string]wantExt{}
	var sigParts []string
	for _, rr := range h.extRouteRows {
		statSig := fileStatSig(rr.uri)
		if statSig == "" {
			continue
		}
		alias := sanitizeExtSchemaAlias(rr.storeID)
		if _, dup := desired[alias]; dup {
			alias = alias + "_" + ContentSHA256(rr.storeID)[:4]
		}
		desired[alias] = wantExt{alias: alias, storeID: rr.storeID, name: rr.name, path: rr.uri, statSig: statSig}
		sigParts = append(sigParts, alias+"="+rr.uri+"|"+statSig)
	}
	slices.Sort(sigParts)
	sig := strings.Join(sigParts, ";")
	if sig == h.activeExtSig {
		return sig, nil
	}
	_, _ = h.db.ExecContext(ctx, `PRAGMA query_only=OFF;`)
	for alias, cur := range h.extAttached {
		w, keep := desired[alias]
		if !keep || w.path != cur.path || w.statSig != cur.statSig {
			_, _ = h.db.ExecContext(ctx, fmt.Sprintf(`DETACH DATABASE %s`, alias))
			delete(h.extAttached, alias)
		}
	}
	for alias, w := range desired {
		if _, already := h.extAttached[alias]; already {
			continue
		}
		if _, aerr := h.db.ExecContext(ctx, fmt.Sprintf(`ATTACH DATABASE ? AS %s`, alias), sqliteURI(w.path, "mode=ro")); aerr != nil {
			continue
		}
		h.extAttached[alias] = extAttachedDB{alias: alias, storeID: w.storeID, name: w.name, path: w.path, statSig: w.statSig}
	}
	h.activeExtSig = sig
	return sig, nil
}

type sqlLexKind int

const (
	lexIdent sqlLexKind = iota
	lexString
	lexPunct
	lexOther
)

type sqlLexToken struct {
	text, raw  string
	kind       sqlLexKind
	quoted     bool
	start, end int
}

var forbiddenSQLKeywords = map[string]bool{
	"ATTACH": true, "DETACH": true, "PRAGMA": true, "INSERT": true, "UPDATE": true, "DELETE": true,
	"DROP": true, "ALTER": true, "CREATE": true, "VACUUM": true, "REINDEX": true,
	"BEGIN": true, "COMMIT": true, "ROLLBACK": true, "SAVEPOINT": true, "RELEASE": true, "LOAD_EXTENSION": true,
	"DBSTAT": true, "SQLITE_DBSTAT": true, "SQLITE_DBPAGE": true, "SQLITE_STMT": true, "SQLITE_BYTECODE": true,
	"BYTECODE": true, "TABLES_USED": true, "SQLITE_MEMSTAT": true, "SQLITE_TEMP_MASTER": true, "SQLITE_TEMP_SCHEMA": true,
}

func ValidateReadOnlySQL(raw string) error {
	_, err := validateAndLexSQL(raw, nil)
	return err
}

func validateAndLexSQL(raw string, extraForbidden map[string]bool) ([]sqlLexToken, error) {
	if strings.ContainsRune(raw, '\x00') {
		return nil, errors.New("sqlguard: NUL byte is forbidden")
	}
	toks, err := lexSQLTokensDetailed(raw)
	if err != nil {
		return nil, err
	}
	if len(toks) > 0 && toks[len(toks)-1].kind == lexPunct && toks[len(toks)-1].text == ";" {
		toks = toks[:len(toks)-1]
	}
	if len(toks) == 0 {
		return nil, errors.New("sqlguard: empty SQL query")
	}
	for _, tok := range toks {
		if tok.kind == lexPunct && tok.text == ";" {
			return nil, errors.New("sqlguard: multiple SQL statements are forbidden")
		}
	}
	if toks[0].kind != lexIdent || toks[0].quoted || (toks[0].text != "SELECT" && toks[0].text != "WITH") {
		return nil, fmt.Errorf("sqlguard: only SELECT or WITH queries are allowed (got %s)", toks[0].text)
	}
	cteNames := map[string]bool{}
	for i, tok := range toks {
		if tok.kind != lexIdent {
			continue
		}
		prevKW := ""
		if i > 0 && toks[i-1].kind == lexIdent && !toks[i-1].quoted {
			prevKW = toks[i-1].text
		}
		if (prevKW == "WITH" || prevKW == "RECURSIVE") && i+1 < len(toks) && toks[i+1].kind == lexIdent && !toks[i+1].quoted && toks[i+1].text == "AS" {
			cteNames[tok.text] = true
		}
		if strings.HasPrefix(tok.text, "PRAGMA_") {
			return nil, fmt.Errorf("sqlguard: forbidden pragma table function %q", tok.text)
		}
		if !tok.quoted && tok.text == "REPLACE" {
			if i+1 < len(toks) && toks[i+1].kind == lexPunct && toks[i+1].text == "(" {
				continue
			}
			return nil, fmt.Errorf("sqlguard: forbidden keyword %q", tok.text)
		}
		if forbiddenSQLKeywords[tok.text] || strings.HasPrefix(tok.text, "IDX_") {
			return nil, fmt.Errorf("sqlguard: forbidden keyword/table %q", tok.text)
		}
		if extraForbidden != nil && extraForbidden[tok.text] && !cteNames[tok.text] && prevKW != "AS" {
			return nil, fmt.Errorf("sqlguard: forbidden object %q", tok.text)
		}
	}
	return toks, nil
}

func scanQuotedSQL(s string, i int, quote byte) (string, int, bool) {
	var sb strings.Builder
	for i++; i < len(s); i++ {
		if s[i] == quote {
			if i+1 < len(s) && s[i+1] == quote {
				sb.WriteByte(quote)
				i++
				continue
			}
			return sb.String(), i + 1, true
		}
		sb.WriteByte(s[i])
	}
	return "", i, false
}

func isASCIIIdent(c byte, allowDigit bool) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (allowDigit && c >= '0' && c <= '9')
}

func lexSQLTokensDetailed(s string) ([]sqlLexToken, error) {
	var out []sqlLexToken
	for i, n := 0, len(s); i < n; {
		switch c := s[i]; {
		case c < utf8.RuneSelf && unicode.IsSpace(rune(c)):
			i++
		case c == '-' && i+1 < n && s[i+1] == '-':
			for i += 2; i < n && s[i] != '\n'; i++ {
			}
		case c == '/' && i+1 < n && s[i+1] == '*':
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return nil, errors.New("sqlguard: unterminated block comment")
			}
			i += end + 4
		case c == '\'' || c == '"' || c == '`':
			start := i
			val, next, ok := scanQuotedSQL(s, i, c)
			if !ok {
				return nil, errors.New("sqlguard: unterminated quoted token")
			}
			if c == '\'' {
				out = append(out, sqlLexToken{text: "STR", raw: val, kind: lexString, quoted: true, start: start, end: next})
			} else {
				out = append(out, sqlLexToken{text: strings.ToUpper(val), kind: lexIdent, quoted: true, start: start, end: next})
			}
			i = next
		case c == '[':
			start := i
			end := strings.IndexByte(s[i+1:], ']')
			if end < 0 {
				return nil, errors.New("sqlguard: unterminated bracket identifier")
			}
			out, i = append(out, sqlLexToken{text: strings.ToUpper(s[i+1 : i+1+end]), kind: lexIdent, quoted: true, start: start, end: i + end + 2}), i+end+2
		case c == ';' || c == '(' || c == ')' || c == '.' || c == ',':
			out, i = append(out, sqlLexToken{text: string(c), kind: lexPunct, start: i, end: i + 1}), i+1
		case isASCIIIdent(c, false):
			start := i
			for i++; i < n && isASCIIIdent(s[i], true); i++ {
			}
			out = append(out, sqlLexToken{text: strings.ToUpper(s[start:i]), kind: lexIdent, start: start, end: i})
		case c >= '0' && c <= '9':
			start := i
			for i++; i < n && s[i] >= '0' && s[i] <= '9'; i++ {
			}
			out = append(out, sqlLexToken{text: s[start:i], kind: lexOther, start: start, end: i})
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(r) {
				i += size
				continue
			}
			out = append(out, sqlLexToken{text: s[i : i+size], kind: lexOther, start: i, end: i + size})
			i += size
		}
	}
	return out, nil
}

func sqlInList(vals []string) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
	}
	return strings.Join(parts, ",")
}

func scopeWhereSQL(scope Scope, alias string, hasOrigin bool) string {
	var preds []string
	if scope.Workspaces != nil || !scope.All && scope.CWD != "" {
		preds = append(preds, scope.workspacePredicate(alias+"cwd"))
	} else if !scope.All && len(scope.SessionUIDs) > 0 {
		preds = append(preds, fmt.Sprintf("%ssession_uid IN (%s)", alias, sqlInList(scope.SessionUIDs)))
	}
	if !scope.IncludeAutomated {
		if hasOrigin {
			preds = append(preds, fmt.Sprintf("COALESCE(%sorigin_kind,'human') IN ('human','acp_worker') AND COALESCE(%sparent_relation,'')<>'subagent'", alias, alias))
		} else {
			preds = append(preds, fmt.Sprintf("COALESCE(%sparent_relation,'')<>'subagent'", alias))
		}
	}
	if len(preds) == 0 {
		return "1=1"
	}
	return strings.Join(preds, " AND ")
}

func turnWhereSQL(scope Scope, alias string, hasTurn bool) string {
	if scope.IncludeAutomated || !hasTurn {
		return "1=1"
	}
	return fmt.Sprintf("COALESCE(%sturn_kind,'human') IN ('human','invoke','worker_reply')", alias)
}

func (h *roHandle) installScopeViews(ctx context.Context, scope Scope, hzSig, extSig, gen string) (bool, error) {
	scopeKey := scope.Key()
	if h.activeScopeKey == scopeKey && h.activeHzSig == hzSig && h.activeGen == gen && h.installedExtViewSig == extSig {
		return true, nil
	}
	_, _ = h.db.ExecContext(ctx, `PRAGMA query_only=OFF;`)
	idx := h.idxAlias
	originCol, turnCol := "'human' AS origin_kind", "'human' AS turn_kind"
	if h.hasOrigin {
		originCol = "origin_kind"
	}
	if h.hasTurn {
		turnCol = "m.turn_kind"
	}
	devCols := "'local' AS device_id,'default' AS store_id,'' AS workspace_key"
	if h.hasDeviceCols {
		devCols = "COALESCE(device_id,'local') AS device_id,COALESCE(store_id,'default') AS store_id,COALESCE(workspace_key,'') AS workspace_key"
	}
	var stmts []string
	for _, v := range []string{"sessions", "messages", "messages_trigram", "docs", "doc_sections"} {
		stmts = append(stmts, "DROP VIEW IF EXISTS temp."+v)
	}
	scopeSessPred := scopeWhereSQL(scope, "", h.hasOrigin)
	scopeAliasPred := scopeWhereSQL(scope, "s.", h.hasOrigin)
	turnPred := turnWhereSQL(scope, "m.", h.hasTurn)
	stmts = append(stmts,
		fmt.Sprintf(`CREATE TEMP VIEW sessions AS SELECT session_uid,agent,native_session_id,parent_session_uid,parent_relation,%s,title,project_name,cwd,git_branch,primary_model,refs_text,started_at,ended_at,message_count,transcript_revision,last_index_seq,retracted_seq,status,%s,updated_at FROM %s.idx_sessions WHERE %s`, originCol, devCols, idx, scopeSessPred),
		fmt.Sprintf(`CREATE TEMP VIEW messages AS SELECT m.msg_rowid,m.message_uid,m.session_uid,m.ordinal,m.native_msg_id,m.role,%s,m.created_at,m.dialogue_text,m.byte_len,m.content_sha256,m.index_seq,m.locator_kind,COALESCE(f.path,'') AS source_path,m.source_locator FROM %s.idx_messages m LEFT JOIN %s.idx_files f ON f.file_id=m.source_file_id WHERE %s AND m.session_uid IN (SELECT session_uid FROM temp.sessions)`, turnCol, idx, idx, turnPred),
		fmt.Sprintf(`CREATE TEMP VIEW messages_trigram AS SELECT t.rowid,t.dialogue_text FROM %s.idx_messages_trigram t WHERE EXISTS (SELECT 1 FROM %s.idx_messages m JOIN %s.idx_sessions s ON s.session_uid=m.session_uid WHERE m.msg_rowid=+t.rowid AND %s AND %s)`, idx, idx, idx, scopeAliasPred, turnPred),
	)
	if h.hasV3Docs {
		docPred := "status='active' AND " + scope.docPredicate("")
		docMetaCols := "'' AS uri,'text/markdown' AS mime,'' AS provider"
		if h.hasDocMetaCols {
			docMetaCols = "uri,mime,provider"
		}
		stmts = append(stmts,
			fmt.Sprintf(`CREATE TEMP VIEW docs AS SELECT doc_id,device_id,store_id,path,%s,title,frontmatter_json,tags_text,workspace_key,content_sha256,section_count,index_seq,status,updated_at FROM %s.idx_docs WHERE %s`, docMetaCols, idx, docPred),
			fmt.Sprintf(`CREATE TEMP VIEW doc_sections AS SELECT sec.sec_rowid,sec.section_uid,sec.doc_id,d.store_id,d.device_id,d.path,d.uri,d.mime,d.provider,d.title,sec.heading_path,sec.heading_level,sec.start_line,sec.end_line,sec.content_text,sec.content_sha256,sec.index_seq FROM %s.idx_doc_sections sec JOIN temp.docs d ON d.doc_id=sec.doc_id`, idx),
		)
	} else {
		stmts = append(stmts,
			`CREATE TEMP VIEW docs AS SELECT '' AS doc_id,'' AS device_id,'' AS store_id,'' AS path,'' AS uri,'text/markdown' AS mime,'' AS provider,'' AS title,'{}' AS frontmatter_json,'' AS tags_text,'' AS workspace_key,'' AS content_sha256,0 AS section_count,0 AS index_seq,'active' AS status,'' AS updated_at WHERE 0`,
			`CREATE TEMP VIEW doc_sections AS SELECT 0 AS sec_rowid,'' AS section_uid,'' AS doc_id,'' AS store_id,'' AS device_id,'' AS path,'' AS uri,'text/markdown' AS mime,'' AS provider,'' AS title,'' AS heading_path,0 AS heading_level,1 AS start_line,1 AS end_line,'' AS content_text,'' AS content_sha256,0 AS index_seq WHERE 0`,
		)
	}
	needStatic := h.staticViewsGen != gen || h.activeScopeKey != scopeKey
	if needStatic {
		stmts = append(stmts, "DROP VIEW IF EXISTS temp.route_stores", "DROP VIEW IF EXISTS temp.route_catalog")
		if h.hasV3Routes {
			stmts = append(stmts,
				fmt.Sprintf(`CREATE TEMP VIEW route_stores AS SELECT store_id,kind,name,device_id,CASE WHEN kind='mcp_ro' THEN '' ELSE uri END AS uri,workspace_key,access_mode,trust_level,enabled,status,item_count,updated_at FROM %s.idx_route_stores WHERE enabled=1 AND %s`, idx, scope.workspacePredicate("workspace_key")),
				fmt.Sprintf(`CREATE TEMP VIEW route_catalog AS SELECT c.catalog_id,c.store_id,c.item_id,c.kind,c.device_id,c.workspace_key,c.title,c.tags_text,c.time_min,c.time_max,c.trust_level,c.locator_json,c.updated_at FROM %s.idx_route_catalog c JOIN %s.idx_route_stores s ON s.store_id=c.store_id WHERE s.enabled=1 AND %s`, idx, idx, scope.workspacePredicate("c.workspace_key")),
			)
		} else {
			stmts = append(stmts,
				`CREATE TEMP VIEW route_stores AS SELECT '' AS store_id,'' AS kind,'' AS name,'' AS device_id,'' AS uri,'' AS workspace_key,'' AS access_mode,'' AS trust_level,0 AS enabled,'' AS status,0 AS item_count,'' AS updated_at WHERE 0`,
				`CREATE TEMP VIEW route_catalog AS SELECT '' AS catalog_id,'' AS store_id,'' AS item_id,'' AS kind,'' AS device_id,'' AS workspace_key,'' AS title,'' AS tags_text,'' AS time_min,'' AS time_max,'' AS trust_level,'{}' AS locator_json,'' AS updated_at WHERE 0`,
			)
		}
	}
	needExtView := !h.installedExtView || h.installedExtViewSig != extSig
	if needExtView {
		stmts = append(stmts, "DROP VIEW IF EXISTS temp.ext_schemas")
		if len(h.extAttached) == 0 {
			stmts = append(stmts, `CREATE TEMP VIEW ext_schemas AS SELECT '' AS schema_alias,'' AS store_id,'' AS store_name,'' AS table_name,'' AS columns WHERE 0`)
		} else {
			var extSelects []string
			aliases := make([]string, 0, len(h.extAttached))
			for a := range h.extAttached {
				aliases = append(aliases, a)
			}
			slices.Sort(aliases)
			for _, alias := range aliases {
				ed := h.extAttached[alias]
				tRows, terr := h.db.QueryContext(ctx, fmt.Sprintf(`SELECT name, type FROM %s.sqlite_master WHERE type IN ('table','view') AND name NOT LIKE 'sqlite_%%' ORDER BY name`, alias))
				if terr != nil {
					continue
				}
				var tblNames []string
				for tRows.Next() {
					var tn, tt string
					if tRows.Scan(&tn, &tt) == nil && tn != "" {
						tblNames = append(tblNames, tn)
					}
				}
				tRows.Close()
				for _, tn := range tblNames {
					var colNames []string
					cRows, cerr := h.db.QueryContext(ctx, fmt.Sprintf(`PRAGMA %s.table_info("%s")`, alias, strings.ReplaceAll(tn, `"`, `""`)))
					if cerr != nil {
						continue
					}
					for cRows.Next() {
						var cid, nn, pk int
						var cn, ct string
						var df sql.NullString
						if cRows.Scan(&cid, &cn, &ct, &nn, &df, &pk) == nil && cn != "" {
							colNames = append(colNames, cn)
						}
					}
					cRows.Close()
					if len(colNames) == 0 {
						continue
					}
					esc := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
					extSelects = append(extSelects, fmt.Sprintf(`SELECT %s AS schema_alias,%s AS store_id,%s AS store_name,%s AS table_name,%s AS columns`,
						esc(alias), esc(ed.storeID), esc(ed.name), esc(tn), esc(strings.Join(colNames, ","))))
				}
			}
			if len(extSelects) == 0 {
				stmts = append(stmts, `CREATE TEMP VIEW ext_schemas AS SELECT '' AS schema_alias,'' AS store_id,'' AS store_name,'' AS table_name,'' AS columns WHERE 0`)
			} else {
				stmts = append(stmts, `CREATE TEMP VIEW ext_schemas AS `+strings.Join(extSelects, ` UNION ALL `))
			}
		}
	}
	hasHz := h.hzAttached && h.hasHzRecords
	if !hasHz {
		if !h.installedEmptyHz {
			for _, v := range []string{"hz_records", "hz_chunks", "hz_evidence", "hz_facts", "hz_threads", "hz_events", "hz_directives"} {
				stmts = append(stmts, "DROP VIEW IF EXISTS temp."+v)
			}
			stmts = append(stmts,
				`CREATE TEMP VIEW hz_records AS SELECT '' AS record_id,'' AS workspace_id,'' AS source_id,'' AS locator,'' AS content_hash,'' AS role,'' AS created_at,0 AS rev,0 AS consolidated WHERE 0`,
				`CREATE TEMP VIEW hz_chunks AS SELECT '' AS chunk_id,'' AS record_id,0 AS start_byte,0 AS end_byte,'' AS content_preview WHERE 0`,
				`CREATE TEMP VIEW hz_threads AS SELECT '' AS thread_id,'' AS workspace_id,'' AS title,'' AS status,'' AS updated_at WHERE 0`,
				`CREATE TEMP VIEW hz_events AS SELECT '' AS event_id,'' AS thread_id,'' AS event_date,'' AS summary WHERE 0`,
				`CREATE TEMP VIEW hz_facts AS SELECT '' AS fact_id,'' AS workspace_id,'' AS key,'' AS value,'' AS status,'' AS supersedes_fact_id,'' AS updated_at WHERE 0`,
				`CREATE TEMP VIEW hz_directives AS SELECT '' AS directive_id,'' AS workspace_id,'' AS thread_id,'' AS text,'' AS date,'' AS updated_at WHERE 0`,
				`CREATE TEMP VIEW hz_evidence AS SELECT '' AS target_kind,'' AS target_id,'' AS chunk_id WHERE 0`,
			)
		}
	} else {
		for _, v := range []string{"hz_records", "hz_chunks", "hz_evidence", "hz_facts", "hz_threads", "hz_events", "hz_directives"} {
			stmts = append(stmts, "DROP VIEW IF EXISTS temp."+v)
		}
		hz := h.hzAlias
		consCol := fmt.Sprintf(`CASE WHEN EXISTS (SELECT 1 FROM %s.hz_chunks c JOIN %s.hz_evidence e ON e.chunk_id=c.chunk_id WHERE c.record_id=r.record_id) THEN 1 ELSE 0 END AS consolidated`, hz, hz)
		if h.hasHzConsolidated {
			consCol = `r.consolidated`
		}
		if scope.All && scope.Workspaces == nil {
			stmts = append(stmts,
				fmt.Sprintf(`CREATE TEMP VIEW hz_records AS SELECT r.record_id,r.workspace_id,r.source_id,r.locator,r.content_hash,r.role,r.created_at,r.rev,%s FROM %s.hz_records r`, consCol, hz),
				fmt.Sprintf(`CREATE TEMP VIEW hz_chunks AS SELECT chunk_id,record_id,start_byte,end_byte,content_preview FROM %s.hz_chunks`, hz),
				fmt.Sprintf(`CREATE TEMP VIEW hz_evidence AS SELECT target_kind,target_id,chunk_id FROM %s.hz_evidence`, hz),
				fmt.Sprintf(`CREATE TEMP VIEW hz_facts AS SELECT fact_id,workspace_id,key,value,status,supersedes_fact_id,updated_at FROM %s.hz_facts`, hz),
				fmt.Sprintf(`CREATE TEMP VIEW hz_threads AS SELECT thread_id,workspace_id,title,status,updated_at FROM %s.hz_threads`, hz),
				fmt.Sprintf(`CREATE TEMP VIEW hz_events AS SELECT event_id,thread_id,event_date,summary FROM %s.hz_events`, hz),
			)
			if h.hasHzDirectives {
				stmts = append(stmts, fmt.Sprintf(`CREATE TEMP VIEW hz_directives AS SELECT directive_id,workspace_id,thread_id,text,date,updated_at FROM %s.hz_directives`, hz))
			} else {
				stmts = append(stmts, `CREATE TEMP VIEW hz_directives AS SELECT '' AS directive_id,'' AS workspace_id,'' AS thread_id,'' AS text,'' AS date,'' AS updated_at WHERE 0`)
			}
		} else {
			cwdPred := scope.workspacePredicate
			evidenceUIDs := "SELECT message_uid FROM temp.messages"
			if h.hasTurn && !scope.IncludeAutomated {
				evidenceUIDs = fmt.Sprintf(`SELECT m.message_uid FROM %s.idx_messages m WHERE m.session_uid IN (SELECT session_uid FROM temp.sessions) AND (%s OR m.turn_kind='duplicate')`, idx, turnPred)
			}
			stmts = append(stmts,
				fmt.Sprintf(`CREATE TEMP VIEW hz_records AS SELECT r.record_id,r.workspace_id,r.source_id,r.locator,r.content_hash,r.role,r.created_at,r.rev,%s FROM %s.hz_records r WHERE r.locator IN (%s) OR (%s)`, consCol, hz, evidenceUIDs, cwdPred("r.workspace_id")),
				fmt.Sprintf(`CREATE TEMP VIEW hz_chunks AS SELECT c.chunk_id,c.record_id,c.start_byte,c.end_byte,c.content_preview FROM %s.hz_chunks c WHERE c.record_id IN (SELECT record_id FROM temp.hz_records)`, hz),
				fmt.Sprintf(`CREATE TEMP VIEW hz_evidence AS SELECT e.target_kind,e.target_id,e.chunk_id FROM %s.hz_evidence e WHERE e.chunk_id IN (SELECT chunk_id FROM temp.hz_chunks) OR e.chunk_id IN (SELECT record_id FROM temp.hz_records)`, hz),
				fmt.Sprintf(`CREATE TEMP VIEW hz_facts AS SELECT f.fact_id,f.workspace_id,f.key,f.value,f.status,f.supersedes_fact_id,f.updated_at FROM %s.hz_facts f WHERE f.fact_id IN (SELECT target_id FROM temp.hz_evidence WHERE target_kind='fact') OR (f.workspace_id<>'' AND (f.workspace_id,f.key) IN (SELECT f2.workspace_id,f2.key FROM %s.hz_facts f2 WHERE f2.workspace_id<>'' AND f2.fact_id IN (SELECT target_id FROM temp.hz_evidence WHERE target_kind='fact'))) OR (%s)`, hz, hz, cwdPred("f.workspace_id")),
				fmt.Sprintf(`CREATE TEMP VIEW hz_threads AS SELECT t.thread_id,t.workspace_id,t.title,t.status,t.updated_at FROM %s.hz_threads t WHERE t.thread_id IN (SELECT target_id FROM temp.hz_evidence WHERE target_kind='thread') OR t.thread_id IN (SELECT DISTINCT ev.thread_id FROM %s.hz_events ev WHERE ev.event_id IN (SELECT target_id FROM temp.hz_evidence WHERE target_kind='event')) OR (%s)`, hz, hz, cwdPred("t.workspace_id")),
				fmt.Sprintf(`CREATE TEMP VIEW hz_events AS SELECT ev.event_id,ev.thread_id,ev.event_date,ev.summary FROM %s.hz_events ev WHERE ev.thread_id IN (SELECT thread_id FROM temp.hz_threads) OR ev.event_id IN (SELECT target_id FROM temp.hz_evidence WHERE target_kind='event')`, hz),
			)
			if h.hasHzDirectives {
				stmts = append(stmts, fmt.Sprintf(`CREATE TEMP VIEW hz_directives AS SELECT d.directive_id,d.workspace_id,d.thread_id,d.text,d.date,d.updated_at FROM %s.hz_directives d WHERE d.directive_id IN (SELECT target_id FROM temp.hz_evidence WHERE target_kind='directive') OR (%s)`, hz, cwdPred("d.workspace_id")))
			} else {
				stmts = append(stmts, `CREATE TEMP VIEW hz_directives AS SELECT '' AS directive_id,'' AS workspace_id,'' AS thread_id,'' AS text,'' AS date,'' AS updated_at WHERE 0`)
			}
		}
	}
	if _, err := h.db.ExecContext(ctx, strings.Join(stmts, ";\n")); err != nil {
		return false, fmt.Errorf("install scope views: %w", err)
	}
	h.activeScopeKey, h.activeHzSig, h.activeGen = scopeKey, hzSig, gen
	h.staticViewsGen = gen
	h.installedExtView, h.installedExtViewSig = true, extSig
	h.installedEmptyHz = !hasHz
	return false, nil
}

func (h *roHandle) ensureScopedFullTempFTS(ctx context.Context, scope Scope, wm Watermark) error {
	wmSig := fmt.Sprintf("%s|%s|%d|%d", wm.ScopeKey, wm.IndexGeneration, wm.MaxLastIndexSeq, wm.MaxRetractedSeq)
	if h.ftsReady && h.ftsFullSig == wmSig {
		return nil
	}
	_, _ = h.db.ExecContext(ctx, `PRAGMA query_only=OFF;`)
	if !h.ftsReady {
		if _, err := h.db.ExecContext(ctx, `CREATE VIRTUAL TABLE IF NOT EXISTS temp.messages_fts USING fts5(dialogue_text, tokenize='porter unicode61')`); err != nil {
			return err
		}
		h.ftsReady = true
	} else {
		if _, err := h.db.ExecContext(ctx, `DELETE FROM temp.messages_fts`); err != nil {
			return err
		}
	}
	idx := h.idxAlias
	q := fmt.Sprintf(`INSERT INTO temp.messages_fts(rowid,dialogue_text) SELECT m.msg_rowid,m.dialogue_text FROM %s.idx_sessions s CROSS JOIN %s.idx_messages m ON m.session_uid=s.session_uid WHERE %s AND %s`,
		idx, idx, scopeWhereSQL(scope, "s.", h.hasOrigin), turnWhereSQL(scope, "m.", h.hasTurn))
	if _, err := h.db.ExecContext(ctx, q); err != nil {
		return err
	}
	h.ftsFullSig = wmSig
	return nil
}

func (h *roHandle) ensureTempFTS(ctx context.Context, scope Scope, wm Watermark, scopeMsgCount int64, toks []sqlLexToken) error {
	if !scope.All && scopeMsgCount <= 300 {
		return h.ensureScopedFullTempFTS(ctx, scope, wm)
	}
	_, _ = h.db.ExecContext(ctx, `PRAGMA query_only=OFF;`)
	if !h.ftsReady {
		if _, err := h.db.ExecContext(ctx, `CREATE VIRTUAL TABLE IF NOT EXISTS temp.messages_fts USING fts5(dialogue_text, tokenize='porter unicode61')`); err != nil {
			return err
		}
		h.ftsReady = true
	}
	wmSig := fmt.Sprintf("%s|%s|%d|%d", wm.ScopeKey, wm.IndexGeneration, wm.MaxLastIndexSeq, wm.MaxRetractedSeq)
	if h.ftsFullSig == wmSig {
		return nil
	}
	var matchExprs []string
	hasLimit, hasOrder := false, false
	for i, t := range toks {
		if t.kind == lexIdent && !t.quoted {
			if t.text == "MATCH" && i+1 < len(toks) && toks[i+1].kind == lexString {
				if expr := strings.TrimSpace(toks[i+1].raw); expr != "" {
					matchExprs = append(matchExprs, expr)
				}
			} else if t.text == "LIMIT" {
				hasLimit = true
			} else if t.text == "ORDER" {
				hasOrder = true
			}
		}
	}
	if _, err := h.db.ExecContext(ctx, `DELETE FROM temp.messages_fts`); err != nil {
		return err
	}
	if len(matchExprs) > 0 {
		idx, lim := h.idxAlias, ""
		if hasLimit && !hasOrder {
			lim = " LIMIT 400"
		}
		q := fmt.Sprintf(`INSERT OR IGNORE INTO temp.messages_fts(rowid,dialogue_text) SELECT m.msg_rowid,m.dialogue_text FROM %s.idx_messages_fts f CROSS JOIN %s.idx_messages m ON m.msg_rowid=f.rowid CROSS JOIN %s.idx_sessions s ON s.session_uid=m.session_uid WHERE f.idx_messages_fts MATCH ? AND %s AND %s%s`,
			idx, idx, idx, scopeWhereSQL(scope, "s.", h.hasOrigin), turnWhereSQL(scope, "m.", h.hasTurn), lim)
		if _, err := h.db.ExecContext(ctx, q, strings.Join(matchExprs, " OR ")); err == nil {
			h.ftsFullSig = ""
			return nil
		}
		_, _ = h.db.ExecContext(ctx, `DELETE FROM temp.messages_fts`)
	}
	if _, err := h.db.ExecContext(ctx, `INSERT INTO temp.messages_fts(rowid,dialogue_text) SELECT msg_rowid,dialogue_text FROM temp.messages`); err != nil {
		return err
	}
	h.ftsFullSig = wmSig
	return nil
}

func queryScopeWatermarkAndCount(ctx context.Context, db *sql.DB, schemaPrefix, scopeKey, gen string, scope Scope, hasOrigin, hasDocs bool) (Watermark, int64, error) {
	wm := Watermark{ScopeKey: scopeKey, IndexGeneration: gen}
	if !scope.history() && scope.CWD == "" && len(scope.SessionUIDs) == 0 {
		return wm, 0, nil
	}
	if schemaPrefix != "" {
		schemaPrefix += "."
	}
	version := "''"
	if hasDocs {
		version = `(SELECT CASE WHEN COUNT(*)=0 THEN '' ELSE MAX(index_seq)||':'||COUNT(*) END FROM ` + schemaPrefix + `idx_docs WHERE status='active' AND ` + scope.docPredicate("") + `)`
	}
	q := `SELECT COALESCE(MAX(last_index_seq),0), COALESCE(MAX(retracted_seq),0), COALESCE(SUM(message_count),0), ` + version + ` FROM ` + schemaPrefix + `idx_sessions WHERE ` + scopeWhereSQL(scope, "", hasOrigin)
	var msgCount int64
	err := db.QueryRowContext(ctx, q).Scan(&wm.MaxLastIndexSeq, &wm.MaxRetractedSeq, &msgCount, &wm.DocumentVersion)
	return wm, msgCount, err
}

func (g *Guard) openScopedHandle(ctx context.Context, scope Scope, timeout time.Duration) (context.Context, context.CancelFunc, *roHandle, Watermark, int64, string, error) {
	if !scope.All && strings.TrimSpace(scope.CWD) == "" && len(scope.SessionUIDs) == 0 {
		return nil, nil, nil, Watermark{}, 0, "", errors.New("sqlguard: scope must specify cwd, sessions, or all")
	}
	if timeout <= 0 {
		timeout = defaultQueryTimeout
	}
	qctx, cancel := context.WithTimeout(ctx, timeout)
	h, err := g.acquireHandle(qctx)
	if err != nil {
		cancel()
		return nil, nil, nil, Watermark{}, 0, "", err
	}
	var dv int64
	_ = h.db.QueryRowContext(qctx, fmt.Sprintf(`PRAGMA %s.data_version`, h.idxAlias)).Scan(&dv)
	curSig := fmt.Sprintf("%d|%s", dv, fileStatSig(g.indexDBPath))
	if curSig != h.cachedIdxSig || h.cachedGen == "" {
		var gen string
		if err := h.db.QueryRowContext(qctx, fmt.Sprintf(`SELECT value FROM %s.idx_meta WHERE key='index_generation'`, h.idxAlias)).Scan(&gen); err != nil {
			g.releaseHandle(h, true)
			cancel()
			return nil, nil, nil, Watermark{}, 0, "", fmt.Errorf("sqlguard watermark: %w", err)
		}
		h.cachedIdxSig = curSig
		h.cachedGen = gen
		h.wmCache = map[string]scopedWatermarkInfo{}
		h.extRouteScope = ""
	}
	gen := h.cachedGen
	scopeKey := scope.Key()
	if info, ok := h.wmCache[scopeKey]; ok {
		return qctx, cancel, h, info.wm, info.msgCount, gen, nil
	}
	wm, msgCount, err := queryScopeWatermarkAndCount(qctx, h.db, h.idxAlias, scopeKey, gen, scope, h.hasOrigin, h.hasV3Docs)
	if err != nil {
		g.releaseHandle(h, false)
		cancel()
		return nil, nil, nil, Watermark{}, 0, "", fmt.Errorf("sqlguard watermark: %w", err)
	}
	if len(h.wmCache) >= 64 {
		h.wmCache = map[string]scopedWatermarkInfo{}
	}
	h.wmCache[scopeKey] = scopedWatermarkInfo{wm: wm, msgCount: msgCount}
	return qctx, cancel, h, wm, msgCount, gen, nil
}

var ftsClauseStopKW = map[string]bool{
	"WHERE": true, "JOIN": true, "INNER": true, "LEFT": true, "RIGHT": true, "FULL": true,
	"CROSS": true, "NATURAL": true, "OUTER": true, "ON": true, "USING": true,
	"GROUP": true, "ORDER": true, "LIMIT": true, "HAVING": true, "WINDOW": true,
	"OFFSET": true, "UNION": true, "INTERSECT": true, "EXCEPT": true, "SET": true,
}

var ftsPostWhereKW = map[string]bool{
	"GROUP": true, "ORDER": true, "LIMIT": true, "HAVING": true, "WINDOW": true, "OFFSET": true,
}

type sqlTextEdit struct {
	start, end int
	repl       string
}

func rewriteScopedMessagesFTS(rawSQL, idxAlias string, toks []sqlLexToken, scope Scope, hasOrigin, hasTurn bool) (string, bool) {
	if len(toks) == 0 {
		return "", false
	}
	depths := make([]int, len(toks))
	d := 0
	for i, t := range toks {
		if t.kind == lexPunct && t.text == ")" {
			d--
		}
		depths[i] = d
		if t.kind == lexPunct && t.text == "(" {
			d++
		}
	}
	if d != 0 {
		return "", false
	}

	type ftsBlock struct {
		selIdx, endIdx int
		depth          int
		fromTokIdx     int
		alias          string
		whereIdx       int
		postWhereIdx   int
	}

	findBlockEnd := func(selIdx, depth int) int {
		for j := selIdx + 1; j < len(toks); j++ {
			if depths[j] < depth {
				return j
			}
		}
		return len(toks)
	}

	var blocks []ftsBlock
	for i, t := range toks {
		if t.kind != lexIdent || t.quoted || t.text != "SELECT" {
			continue
		}
		bd := depths[i]
		endIdx := findBlockEnd(i, bd)
		fromTokIdx, ftsDeclCount := -1, 0
		alias := ""
		whereIdx, postWhereIdx := -1, -1
		hasCompound := false
		for j := i + 1; j < endIdx; j++ {
			if depths[j] != bd {
				continue
			}
			tj := toks[j]
			if tj.kind == lexIdent && !tj.quoted {
				if tj.text == "UNION" || tj.text == "INTERSECT" || tj.text == "EXCEPT" {
					hasCompound = true
				}
				if tj.text == "WHERE" && whereIdx < 0 {
					whereIdx = j
				} else if ftsPostWhereKW[tj.text] && postWhereIdx < 0 {
					postWhereIdx = j
				}
				if (tj.text == "FROM" || tj.text == "JOIN") && j+1 < endIdx && depths[j+1] == bd && toks[j+1].kind == lexIdent && toks[j+1].text == "MESSAGES_FTS" {
					ftsDeclCount++
					fromTokIdx = j + 1
					k := j + 2
					if k < endIdx && depths[k] == bd && toks[k].kind == lexIdent && !toks[k].quoted && toks[k].text == "AS" {
						k++
					}
					if k < endIdx && depths[k] == bd && toks[k].kind == lexIdent && (toks[k].quoted || !ftsClauseStopKW[toks[k].text]) {
						alias = rawSQL[toks[k].start:toks[k].end]
					}
				}
			}
		}
		if ftsDeclCount == 0 {
			continue
		}
		if ftsDeclCount > 1 || hasCompound {
			return "", false
		}
		blocks = append(blocks, ftsBlock{
			selIdx: i, endIdx: endIdx, depth: bd,
			fromTokIdx: fromTokIdx, alias: alias,
			whereIdx: whereIdx, postWhereIdx: postWhereIdx,
		})
	}
	if len(blocks) == 0 {
		return "", false
	}

	coveredTok := make([]bool, len(toks))
	scopePred := scopeWhereSQL(scope, "_sc_s.", hasOrigin)
	turnPred := turnWhereSQL(scope, "_sc_m.", hasTurn)
	var edits []sqlTextEdit

	for _, b := range blocks {
		ref := "idx_messages_fts"
		if b.alias != "" {
			ref = b.alias
		}
		scopeCheck := fmt.Sprintf("EXISTS (SELECT 1 FROM %s.idx_messages _sc_m JOIN %s.idx_sessions _sc_s ON _sc_s.session_uid=_sc_m.session_uid WHERE _sc_m.msg_rowid=%s.rowid AND %s AND %s)",
			idxAlias, idxAlias, ref, scopePred, turnPred)

		edits = append(edits, sqlTextEdit{
			start: toks[b.fromTokIdx].start,
			end:   toks[b.fromTokIdx].end,
			repl:  idxAlias + ".idx_messages_fts",
		})
		coveredTok[b.fromTokIdx] = true

		if b.fromTokIdx > b.selIdx && toks[b.fromTokIdx-1].kind == lexIdent && !toks[b.fromTokIdx-1].quoted && toks[b.fromTokIdx-1].text == "FROM" {
			joinEnd := b.endIdx
			if b.whereIdx >= 0 {
				joinEnd = b.whereIdx
			} else if b.postWhereIdx >= 0 {
				joinEnd = b.postWhereIdx
			}
			for j := b.fromTokIdx + 1; j < joinEnd; j++ {
				if depths[j] != b.depth {
					continue
				}
				tj := toks[j]
				if tj.kind != lexIdent || tj.quoted || tj.text != "JOIN" {
					continue
				}
				prevKW := ""
				if j > b.fromTokIdx && depths[j-1] == b.depth && toks[j-1].kind == lexIdent && !toks[j-1].quoted {
					prevKW = toks[j-1].text
				}
				switch prevKW {
				case "LEFT", "RIGHT", "FULL", "OUTER", "CROSS", "NATURAL":
				case "INNER":
					edits = append(edits, sqlTextEdit{start: toks[j-1].start, end: toks[j-1].end, repl: "CROSS"})
				default:
					edits = append(edits, sqlTextEdit{start: tj.start, end: tj.end, repl: "CROSS JOIN"})
				}
			}
		}

		skipSubDepth := -1
		for j := b.selIdx + 1; j < b.endIdx; j++ {
			if skipSubDepth >= 0 {
				if depths[j] < skipSubDepth {
					skipSubDepth = -1
				} else {
					continue
				}
			}
			tj := toks[j]
			if depths[j] > b.depth && tj.kind == lexIdent && !tj.quoted && tj.text == "SELECT" {
				skipSubDepth = depths[j]
				continue
			}
			if j == b.fromTokIdx {
				continue
			}
			if tj.kind != lexIdent || tj.text != "MESSAGES_FTS" {
				continue
			}
			coveredTok[j] = true
			if j >= b.selIdx+3 && j+1 < b.endIdx &&
				toks[j-2].kind == lexIdent && !toks[j-2].quoted && toks[j-2].text == "BM25" &&
				toks[j-1].kind == lexPunct && toks[j-1].text == "(" &&
				toks[j+1].kind == lexPunct && toks[j+1].text == ")" {
				edits = append(edits, sqlTextEdit{start: toks[j-2].start, end: toks[j+1].end, repl: ref + ".rank"})
				continue
			}
			isDot := j+1 < b.endIdx && toks[j+1].kind == lexPunct && toks[j+1].text == "."
			isMatch := j+1 < b.endIdx && toks[j+1].kind == lexIdent && !toks[j+1].quoted && toks[j+1].text == "MATCH"
			repl := "idx_messages_fts"
			if isDot && b.alias != "" {
				repl = b.alias
			} else if isMatch && b.alias != "" {
				repl = b.alias + ".idx_messages_fts"
			}
			edits = append(edits, sqlTextEdit{start: tj.start, end: tj.end, repl: repl})
		}

		clauseEndPos := len(rawSQL)
		if b.postWhereIdx >= 0 {
			clauseEndPos = toks[b.postWhereIdx].start
		} else if b.endIdx < len(toks) {
			clauseEndPos = toks[b.endIdx].start
		} else if toks[len(toks)-1].end < len(rawSQL) {
			clauseEndPos = toks[len(toks)-1].end
		}

		if b.whereIdx >= 0 {
			whereExprStart := toks[b.whereIdx].end
			edits = append(edits, sqlTextEdit{start: whereExprStart, end: whereExprStart, repl: " ("})
			edits = append(edits, sqlTextEdit{start: clauseEndPos, end: clauseEndPos, repl: ") AND " + scopeCheck + " "})
		} else {
			edits = append(edits, sqlTextEdit{start: clauseEndPos, end: clauseEndPos, repl: " WHERE " + scopeCheck + " "})
		}
	}

	for i, t := range toks {
		if t.kind == lexIdent && t.text == "MESSAGES_FTS" && !coveredTok[i] {
			return "", false
		}
	}

	slices.SortFunc(edits, func(a, b sqlTextEdit) int {
		if a.start != b.start {
			if a.start > b.start {
				return -1
			}
			return 1
		}
		if a.end > b.end {
			return -1
		}
		if a.end < b.end {
			return 1
		}
		return 0
	})

	buf := rawSQL
	for _, e := range edits {
		buf = buf[:e.start] + e.repl + buf[e.end:]
	}
	return buf, true
}

func (g *Guard) Watermark(ctx context.Context, scope Scope, timeout time.Duration) (Watermark, error) {
	qctx, cancel, h, wm, _, _, err := g.openScopedHandle(ctx, scope, timeout)
	if err != nil {
		return Watermark{}, err
	}
	_ = qctx
	cancel()
	g.releaseHandle(h, false)
	return wm, nil
}

func (g *Guard) Query(ctx context.Context, req QueryRequest) (QueryResult, error) {
	start := time.Now()
	if req.MaxRows <= 0 {
		req.MaxRows = defaultMaxRows
	}
	qctx, cancel, h, wm, scopeMsgCount, gen, err := g.openScopedHandle(ctx, req.Scope, req.Timeout)
	if err != nil {
		return QueryResult{}, err
	}
	defer cancel()
	broken := false
	defer func() { g.releaseHandle(h, broken) }()

	hzPath := g.horizonDBPath
	if req.HorizonDB != "" {
		hzPath = req.HorizonDB
	}
	hzSig, err := h.ensureHorizonAttached(qctx, hzPath)
	if err != nil {
		return QueryResult{}, err
	}
	extSig, err := h.ensureExternalSQLiteAttached(qctx, req.Scope)
	if err != nil {
		return QueryResult{}, err
	}
	toks, err := validateAndLexSQL(req.SQL, h.forbidden)
	if err != nil {
		return QueryResult{}, err
	}
	cacheHit, err := h.installScopeViews(qctx, req.Scope, hzSig, extSig, gen)
	if err != nil {
		broken = true
		return QueryResult{}, err
	}
	execSQL := req.SQL
	needsFTS := slices.ContainsFunc(toks, func(t sqlLexToken) bool { return t.kind == lexIdent && t.text == "MESSAGES_FTS" })
	usedTempFTS := false
	if needsFTS {
		preferTempFTS := !req.Scope.All && scopeMsgCount <= 300
		if !preferTempFTS {
			if rewritten, ok := rewriteScopedMessagesFTS(req.SQL, h.idxAlias, toks, req.Scope, h.hasOrigin, h.hasTurn); ok {
				execSQL = rewritten
			} else {
				preferTempFTS = true
			}
		}
		if preferTempFTS {
			if err := h.ensureTempFTS(qctx, req.Scope, wm, scopeMsgCount, toks); err != nil {
				broken = true
				return QueryResult{}, fmt.Errorf("sqlguard fts: %w", err)
			}
			usedTempFTS = true
		}
	}
	if _, err := h.db.ExecContext(qctx, `PRAGMA query_only=ON;`); err != nil {
		broken = true
		return QueryResult{}, err
	}
	cols, outRows, truncated, err := scanQueryRows(qctx, h.db, execSQL, nil, req.MaxRows)
	if usedTempFTS && h.ftsFullSig == "" {
		_, _ = h.db.ExecContext(qctx, `PRAGMA query_only=OFF; DELETE FROM temp.messages_fts; PRAGMA shrink_memory; PRAGMA query_only=ON;`)
	}
	if err != nil {
		return QueryResult{}, fmt.Errorf("sqlguard exec: %w", err)
	}
	return QueryResult{SchemaVersion: SchemaVersion, Columns: cols, Rows: outRows, RowCount: len(outRows), Truncated: truncated, Watermark: wm, CacheHit: cacheHit, DurationMs: float64(time.Since(start).Microseconds()) / 1000.0}, nil
}

func searchWorkspaceRank(scope Scope, column string) (string, string) {
	if !scope.history() || scope.CWD == "" {
		return "", ""
	}
	if column == "d.workspace_key" {
		return "," + (Scope{CWD: scope.CWD}).docPredicate("d.") + " AS current_workspace", "current_workspace DESC,"
	}
	paths := cwdVariants(scope.CWD)
	if len(paths) == 0 {
		return "", ""
	}
	return fmt.Sprintf(",%s IN (%s) AS current_workspace", column, sqlInList(paths)), "current_workspace DESC,"
}

func (g *Guard) Search(ctx context.Context, req SearchRequest) (QueryResult, error) {
	start := time.Now()
	query := strings.TrimSpace(req.Query)
	if query == "" || len(query) > 4000 {
		return QueryResult{}, errors.New("sqlguard search: invalid query length")
	}
	limit := 20
	if req.Limit > 0 {
		limit = min(req.Limit, 200)
	}
	qctx, cancel, h, wm, scopeMsgCount, _, err := g.openScopedHandle(ctx, req.Scope, req.Timeout)
	if err != nil {
		return QueryResult{}, err
	}
	defer cancel()
	defer g.releaseHandle(h, false)
	if !req.Scope.All && req.Scope.CWD != "" && len(cwdVariants(req.Scope.CWD)) == 0 {
		return QueryResult{SchemaVersion: SchemaVersion, Watermark: wm}, nil
	}

	idx := h.idxAlias
	scopePreds := []string{scopeWhereSQL(req.Scope, "s.", h.hasOrigin), turnWhereSQL(req.Scope, "m.", h.hasTurn)}
	var scopeArgs []any
	if sid := strings.TrimSpace(req.SessionUID); sid != "" {
		scopePreds, scopeArgs = append(scopePreds, `m.session_uid=?`), append(scopeArgs, sid)
	}
	if req.MinSeq > 0 {
		scopePreds, scopeArgs = append(scopePreds, `m.index_seq>?`), append(scopeArgs, req.MinSeq)
	}

	useSmallScopeTempFTS := false
	if !req.Scope.history() && scopeMsgCount > 0 && scopeMsgCount <= 300 && !strings.EqualFold(req.Mode, "docs") {
		useSmallScopeTempFTS = true
	}

	execPass := func(enToks, substringToks []string) ([]string, []map[string]any, bool, error) {
		var candParts, matchParts, scoreParts, anchorParts []string
		var candArgs, matchArgs, scoreArgs, anchorArgs []any
		allIndexed := true
		smallScopedEN := useSmallScopeTempFTS && len(enToks) > 0
		if smallScopedEN {
			if err := h.ensureScopedFullTempFTS(qctx, req.Scope, wm); err != nil {
				smallScopedEN = false
			} else {
				_, _ = h.db.ExecContext(qctx, `PRAGMA query_only=ON;`)
			}
		}
		if len(enToks) > 0 {
			ftsParts := make([]string, len(enToks))
			for i, tok := range enToks {
				ftsParts[i] = `"` + strings.ReplaceAll(tok, `"`, `""`) + `"`
				low := strings.ToLower(tok)
				scoreParts, scoreArgs = append(scoreParts, `(CASE WHEN lower(m.dialogue_text) LIKE ? THEN 2 ELSE 0 END)`), append(scoreArgs, "%"+low+"%")
				anchorParts, anchorArgs = append(anchorParts, `NULLIF(instr(lower(m.dialogue_text),?),0)`), append(anchorArgs, low)
			}
			ftsExpr := strings.Join(ftsParts, " OR ")
			sub := fmt.Sprintf(`SELECT rowid FROM %s.idx_messages_fts WHERE idx_messages_fts MATCH ?`, idx)
			if smallScopedEN {
				sub = `SELECT rowid FROM temp.messages_fts WHERE messages_fts MATCH ?`
			}
			candParts, candArgs = append(candParts, sub), append(candArgs, ftsExpr)
			matchParts, matchArgs = append(matchParts, `m.msg_rowid IN (`+sub+`)`), append(matchArgs, ftsExpr)
		}
		var cjk2FTSParts []string
		for _, cn := range substringToks {
			rlen := len([]rune(cn))
			switch {
			case rlen >= 3:
				sub := fmt.Sprintf(`SELECT rowid FROM %s.idx_messages_trigram WHERE dialogue_text LIKE ?`, idx)
				candParts, candArgs = append(candParts, sub), append(candArgs, "%"+cn+"%")
				matchParts, matchArgs = append(matchParts, `m.msg_rowid IN (`+sub+`)`), append(matchArgs, "%"+cn+"%")
			case rlen == 2 && h.hasMsgCJK:
				cjk2FTSParts = append(cjk2FTSParts, `"`+strings.ReplaceAll(cn, `"`, `""`)+`"`)
			default:
				allIndexed = false
				matchParts, matchArgs = append(matchParts, `m.dialogue_text LIKE ?`), append(matchArgs, "%"+cn+"%")
			}
			scoreParts, scoreArgs = append(scoreParts, `(CASE WHEN m.dialogue_text LIKE ? THEN 2 ELSE 0 END)`), append(scoreArgs, "%"+cn+"%")
			anchor := "NULLIF(instr(m.dialogue_text,?),0)"
			if isASCIIIdentifier(cn) {
				anchor = "NULLIF(instr(lower(m.dialogue_text),?),0)"
			}
			anchorParts, anchorArgs = append(anchorParts, anchor), append(anchorArgs, cn)
		}
		if len(cjk2FTSParts) > 0 {
			cjk2Expr := strings.Join(cjk2FTSParts, " OR ")
			sub := fmt.Sprintf(`SELECT rowid FROM %s.idx_messages_cjk WHERE idx_messages_cjk MATCH ?`, idx)
			candParts, candArgs = append(candParts, sub), append(candArgs, cjk2Expr)
			matchParts, matchArgs = append(matchParts, `m.msg_rowid IN (`+sub+`)`), append(matchArgs, cjk2Expr)
		}
		if len(matchParts) == 0 {
			allIndexed = false
			matchParts, matchArgs = append(matchParts, `m.dialogue_text LIKE ?`), append(matchArgs, "%"+query+"%")
			scoreParts, scoreArgs = append(scoreParts, `(CASE WHEN m.dialogue_text LIKE ? THEN 2 ELSE 0 END)`), append(scoreArgs, "%"+query+"%")
			anchorParts, anchorArgs = append(anchorParts, `NULLIF(instr(m.dialogue_text,?),0)`), append(anchorArgs, query)
		}
		scoreParts, scoreArgs = append(scoreParts, `(CASE WHEN m.dialogue_text LIKE ? THEN 4 ELSE 0 END)`), append(scoreArgs, "%"+query+"%")
		scoreExpr := strings.Join(scoreParts, " + ")

		anchorExpr := "1"
		if len(anchorParts) > 0 {
			anchorExpr = fmt.Sprintf("COALESCE(%s,1)", strings.Join(anchorParts, ","))
		}
		headArgs := append(append([]any{}, anchorArgs...), scoreArgs...)
		selectCols := fmt.Sprintf(`m.message_uid,m.session_uid,m.ordinal,s.agent,s.title AS session_title,m.role,m.created_at,m.dialogue_text,m.byte_len,m.content_sha256,m.index_seq,substr(m.dialogue_text,MAX(1,(%s)-80),360) AS snippet,(%s) AS match_score`, anchorExpr, scoreExpr)
		dedupInternalCol := ""
		if !strings.EqualFold(req.Mode, "messages") {
			selectCols = fmt.Sprintf(`m.session_uid,m.message_uid,m.ordinal,m.role,m.created_at,s.agent,m.byte_len,substr(m.dialogue_text,MAX(1,(%s)-80),360) AS snippet,(%s) AS match_score,m.content_sha256 AS __dedup_sha`, anchorExpr, scoreExpr)
			dedupInternalCol = "__dedup_sha"
		}
		local, tie := searchWorkspaceRank(req.Scope, "s.cwd")
		if local != "" {
			selectCols += local + ",s.cwd"
		}
		fetchLimit := min(max(limit*4, limit+16), 400)
		var sqlStr string
		var finalArgs []any
		if allIndexed && len(candParts) == 1 && len(enToks) > 0 && len(substringToks) == 0 && !smallScopedEN {
			candCap := max(fetchLimit*2, 400)
			sqlStr = fmt.Sprintf(`WITH cand(rid) AS MATERIALIZED (SELECT f.rowid FROM %s.idx_messages_fts f CROSS JOIN %s.idx_messages m ON m.msg_rowid=f.rowid CROSS JOIN %s.idx_sessions s ON s.session_uid=m.session_uid WHERE f.idx_messages_fts MATCH ? AND %s ORDER BY f.rank LIMIT ?) SELECT %s FROM cand CROSS JOIN %s.idx_messages AS m ON m.msg_rowid=cand.rid CROSS JOIN %s.idx_sessions AS s ON s.session_uid=m.session_uid ORDER BY match_score DESC,%sm.created_at DESC,m.index_seq DESC LIMIT ?`,
				idx, idx, idx, strings.Join(scopePreds, " AND "), selectCols, idx, idx, tie)
			finalArgs = append(append(append(append(append(finalArgs, candArgs...), scopeArgs...), candCap), headArgs...), fetchLimit)
		} else if allIndexed && len(candParts) > 0 {
			sqlStr = fmt.Sprintf(`WITH cand(rid) AS MATERIALIZED (%s) SELECT %s FROM cand CROSS JOIN %s.idx_messages AS m ON m.msg_rowid=cand.rid CROSS JOIN %s.idx_sessions AS s ON s.session_uid=m.session_uid WHERE %s ORDER BY match_score DESC,%sm.created_at DESC,m.index_seq DESC LIMIT ?`,
				strings.Join(candParts, " UNION "), selectCols, idx, idx, strings.Join(scopePreds, " AND "), tie)
			finalArgs = append(append(append(append(finalArgs, candArgs...), headArgs...), scopeArgs...), fetchLimit)
		} else {
			whereSQL := strings.Join(append([]string{"(" + strings.Join(matchParts, " OR ") + ")"}, scopePreds...), " AND ")
			sqlStr = fmt.Sprintf(`SELECT %s FROM %s.idx_messages AS m JOIN %s.idx_sessions AS s ON s.session_uid=m.session_uid WHERE %s ORDER BY match_score DESC,%sm.created_at DESC,m.index_seq DESC LIMIT ?`, selectCols, idx, idx, whereSQL, tie)
			finalArgs = append(append(append(append(finalArgs, headArgs...), matchArgs...), scopeArgs...), fetchLimit)
		}
		return scanDedupQueryRows(qctx, h.db, sqlStr, finalArgs, limit, dedupInternalCol)
	}

	enTokens, cjkTokens := splitSearchTokens(query)
	if strings.EqualFold(req.Mode, "docs") {
		cols, outRows, truncated, derr := g.searchDocs(qctx, h, req, query, enTokens, cjkTokens, limit)
		if derr != nil {
			return QueryResult{}, fmt.Errorf("sqlguard doc search exec: %w", derr)
		}
		return QueryResult{SchemaVersion: SchemaVersion, Columns: cols, Rows: outRows, RowCount: len(outRows), Truncated: truncated, Watermark: wm, CacheHit: true, DurationMs: float64(time.Since(start).Microseconds()) / 1000.0}, nil
	}
	cols, outRows, truncated, err := execPass(enTokens, cjkTokens)
	if err == nil && len(outRows) == 0 && len(enTokens) == 1 && strings.EqualFold(query, enTokens[0]) && isASCIIIdentifier(enTokens[0]) {
		scopePreds = append(scopePreds, "(' ' || lower(m.dialogue_text) || ' ') GLOB ?")
		scopeArgs = append(scopeArgs, "*[^a-z0-9_]"+enTokens[0]+"[^a-z0-9_]*")
		cols, outRows, truncated, err = execPass(nil, enTokens)
	}
	localGap := req.Scope.history() && req.Scope.CWD != "" && req.SessionUID == "" && len(outRows) < limit &&
		!slices.ContainsFunc(outRows, func(r map[string]any) bool { return r["current_workspace"] == int64(1) })
	if err == nil && (len(outRows) == 0 || localGap) {
		if bigrams := splitSearchCJKFallbackBigrams(query); len(bigrams) > 0 {
			if len(outRows) == 0 {
				cols, outRows, truncated, err = execPass(enTokens, bigrams)
			} else {
				scopePreds = append(scopePreds, scopeWhereSQL(Scope{CWD: req.Scope.CWD, IncludeAutomated: true}, "s.", h.hasOrigin))
				_, more, clipped, e := execPass(enTokens, bigrams)
				if e == nil {
					truncated = truncated || clipped || len(outRows)+len(more) > limit
					outRows = append(outRows, more[:min(len(more), limit-len(outRows))]...)
				}
			}
		}
	}
	if err != nil {
		return QueryResult{}, fmt.Errorf("sqlguard search exec: %w", err)
	}
	if strings.EqualFold(req.Mode, "all") && h.hasV3Docs && len(outRows) < limit {
		if _, docRows, _, derr := g.searchDocs(qctx, h, req, query, enTokens, cjkTokens, limit-len(outRows)); derr == nil && len(docRows) > 0 {
			for _, dr := range docRows {
				srcKind, _ := dr["source_kind"].(string)
				if strings.TrimSpace(srcKind) == "" {
					srcKind = "wiki_md"
				}
				agentLbl, _ := dr["provider"].(string)
				if strings.TrimSpace(agentLbl) == "" {
					switch srcKind {
					case "local_pdf":
						agentLbl = "PDF"
					case "local_image":
						agentLbl = "Image"
					case "ext_sqlite":
						agentLbl = "SQLite"
					default:
						agentLbl = "local_doc"
					}
				}
				outRows = append(outRows, map[string]any{
					"session_uid":       dr["doc_id"],
					"message_uid":       dr["section_uid"],
					"ordinal":           dr["start_line"],
					"role":              "document",
					"created_at":        dr["updated_at"],
					"agent":             agentLbl,
					"byte_len":          dr["byte_len"],
					"snippet":           fmt.Sprintf("[%s] %s", dr["heading_path"], dr["snippet"]),
					"match_score":       dr["match_score"],
					"current_workspace": dr["current_workspace"],
					"source_kind":       srcKind,
					"store_id":          dr["store_id"],
					"device_id":         dr["device_id"],
					"source_path":       dr["path"],
					"path":              dr["path"],
					"uri":               dr["uri"],
					"mime":              dr["mime"],
					"title":             dr["title"],
					"heading_path":      dr["heading_path"],
					"start_line":        dr["start_line"],
					"end_line":          dr["end_line"],
				})
			}
		}
	}
	return QueryResult{SchemaVersion: SchemaVersion, Columns: cols, Rows: outRows, RowCount: len(outRows), Truncated: truncated, Watermark: wm, CacheHit: true, DurationMs: float64(time.Since(start).Microseconds()) / 1000.0}, nil
}

func (g *Guard) searchDocs(ctx context.Context, h *roHandle, req SearchRequest, query string, enToks, cjkToks []string, limit int) ([]string, []map[string]any, bool, error) {
	if !h.hasV3Docs {
		return nil, nil, false, nil
	}
	idx := h.idxAlias
	var candParts, matchParts, scoreParts []string
	var candArgs, matchArgs, scoreArgs []any
	allIndexed := true
	if len(enToks) > 0 {
		ftsParts := make([]string, len(enToks))
		for i, tok := range enToks {
			ftsParts[i] = `"` + strings.ReplaceAll(tok, `"`, `""`) + `"`
			low := strings.ToLower(tok)
			scoreParts, scoreArgs = append(scoreParts, `(CASE WHEN lower(sec.content_text) LIKE ? OR lower(sec.heading_path) LIKE ? THEN 2 ELSE 0 END)`), append(scoreArgs, "%"+low+"%", "%"+low+"%")
		}
		ftsExpr := strings.Join(ftsParts, " OR ")
		sub := fmt.Sprintf(`SELECT rowid FROM %s.idx_doc_sections_fts WHERE idx_doc_sections_fts MATCH ?`, idx)
		candParts, candArgs = append(candParts, sub), append(candArgs, ftsExpr)
		matchParts, matchArgs = append(matchParts, `sec.sec_rowid IN (`+sub+`)`), append(matchArgs, ftsExpr)
	}
	var cjk2FTSParts []string
	for _, cn := range cjkToks {
		rlen := len([]rune(cn))
		switch {
		case rlen >= 3:
			sub := fmt.Sprintf(`SELECT rowid FROM %s.idx_doc_sections_trigram WHERE content_text LIKE ? OR heading_path LIKE ?`, idx)
			candParts, candArgs = append(candParts, sub), append(candArgs, "%"+cn+"%", "%"+cn+"%")
			matchParts, matchArgs = append(matchParts, `sec.sec_rowid IN (`+sub+`)`), append(matchArgs, "%"+cn+"%", "%"+cn+"%")
		case rlen == 2 && h.hasDocCJK:
			cjk2FTSParts = append(cjk2FTSParts, `"`+strings.ReplaceAll(cn, `"`, `""`)+`"`)
		default:
			allIndexed = false
			matchParts, matchArgs = append(matchParts, `(sec.content_text LIKE ? OR sec.heading_path LIKE ?)`), append(matchArgs, "%"+cn+"%", "%"+cn+"%")
		}
		scoreParts, scoreArgs = append(scoreParts, `(CASE WHEN sec.content_text LIKE ? OR sec.heading_path LIKE ? THEN 2 ELSE 0 END)`), append(scoreArgs, "%"+cn+"%", "%"+cn+"%")
	}
	if len(cjk2FTSParts) > 0 {
		cjk2Expr := strings.Join(cjk2FTSParts, " OR ")
		sub := fmt.Sprintf(`SELECT rowid FROM %s.idx_doc_sections_cjk WHERE idx_doc_sections_cjk MATCH ?`, idx)
		candParts, candArgs = append(candParts, sub), append(candArgs, cjk2Expr)
		matchParts, matchArgs = append(matchParts, `sec.sec_rowid IN (`+sub+`)`), append(matchArgs, cjk2Expr)
	}
	if len(matchParts) == 0 {
		allIndexed = false
		matchParts, matchArgs = append(matchParts, `(sec.content_text LIKE ? OR sec.heading_path LIKE ?)`), append(matchArgs, "%"+query+"%", "%"+query+"%")
		scoreParts, scoreArgs = append(scoreParts, `(CASE WHEN sec.content_text LIKE ? OR sec.heading_path LIKE ? THEN 2 ELSE 0 END)`), append(scoreArgs, "%"+query+"%", "%"+query+"%")
	}
	scoreParts, scoreArgs = append(scoreParts, `(CASE WHEN sec.content_text LIKE ? OR sec.heading_path LIKE ? THEN 4 ELSE 0 END)`), append(scoreArgs, "%"+query+"%", "%"+query+"%")

	scopePreds := []string{"d.status='active'", req.Scope.docPredicate("d.")}
	local, tie := searchWorkspaceRank(req.Scope, "d.workspace_key")
	uriCol, mimeCol, provCol, kindExpr := "'' AS uri", "'text/markdown' AS mime", "'' AS provider", "'wiki_md'"
	if h.hasDocMetaCols {
		uriCol, mimeCol, provCol = "d.uri", "d.mime", "d.provider"
		kindExpr = "(CASE WHEN d.mime='application/pdf' THEN 'local_pdf' WHEN d.mime LIKE 'image/%' THEN 'local_image' WHEN d.mime='application/vnd.sqlite3' THEN 'ext_sqlite' ELSE 'wiki_md' END)"
	}
	var sqlStr string
	var args []any
	if allIndexed && len(candParts) > 0 {
		sqlStr = fmt.Sprintf(`WITH cand(rid) AS MATERIALIZED (%s) SELECT sec.section_uid,sec.doc_id,d.store_id,d.device_id,d.path,%s,%s,%s,d.title,sec.heading_path,sec.start_line,sec.end_line,length(sec.content_text) AS byte_len,substr(sec.content_text,1,360) AS snippet,sec.content_sha256,d.updated_at,(%s) AS match_score,%s AS source_kind%s
			FROM cand CROSS JOIN %s.idx_doc_sections sec ON sec.sec_rowid=cand.rid CROSS JOIN %s.idx_docs d ON d.doc_id=sec.doc_id
			WHERE %s ORDER BY match_score DESC,%ssec.index_seq DESC LIMIT ?`,
			strings.Join(candParts, " UNION "), uriCol, mimeCol, provCol, strings.Join(scoreParts, " + "), kindExpr, local, idx, idx, strings.Join(scopePreds, " AND "), tie)
		args = append(append(append(args, candArgs...), scoreArgs...), limit+1)
	} else {
		preds := append(scopePreds, "("+strings.Join(matchParts, " OR ")+")")
		sqlStr = fmt.Sprintf(`SELECT sec.section_uid,sec.doc_id,d.store_id,d.device_id,d.path,%s,%s,%s,d.title,sec.heading_path,sec.start_line,sec.end_line,length(sec.content_text) AS byte_len,substr(sec.content_text,1,360) AS snippet,sec.content_sha256,d.updated_at,(%s) AS match_score,%s AS source_kind%s
			FROM %s.idx_doc_sections sec JOIN %s.idx_docs d ON d.doc_id=sec.doc_id
			WHERE %s ORDER BY match_score DESC,%ssec.index_seq DESC LIMIT ?`,
			uriCol, mimeCol, provCol, strings.Join(scoreParts, " + "), kindExpr, local, idx, idx, strings.Join(preds, " AND "), tie)
		args = append(append(args, scoreArgs...), matchArgs...)
		args = append(args, limit+1)
	}
	return scanQueryRows(ctx, h.db, sqlStr, args, limit)
}

func scanQueryRows(ctx context.Context, db *sql.DB, sqlStr string, args []any, limit int) ([]string, []map[string]any, bool, error) {
	rows, err := db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, nil, false, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, nil, false, err
	}
	outRows, truncated := make([]map[string]any, 0, min(limit, 32)), false
	vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
	for rows.Next() {
		if len(outRows) >= limit {
			truncated = true
			break
		}
		for i := range vals {
			vals[i], ptrs[i] = nil, &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, false, err
		}
		rowMap := make(map[string]any, len(cols))
		for i, col := range cols {
			if b, ok := vals[i].([]byte); ok {
				rowMap[col] = string(b)
			} else {
				rowMap[col] = vals[i]
			}
		}
		outRows = append(outRows, rowMap)
	}
	return cols, outRows, truncated, rows.Err()
}

func scanDedupQueryRows(ctx context.Context, db *sql.DB, sqlStr string, args []any, limit int, stripCol string) ([]string, []map[string]any, bool, error) {
	rows, err := db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, nil, false, err
	}
	defer rows.Close()
	rawCols, err := rows.Columns()
	if err != nil {
		return nil, nil, false, err
	}
	cols := make([]string, 0, len(rawCols))
	for _, c := range rawCols {
		if stripCol != "" && c == stripCol {
			continue
		}
		cols = append(cols, c)
	}
	shaKey := "content_sha256"
	if stripCol != "" {
		shaKey = stripCol
	}
	seen := make(map[string]bool, limit)
	outRows, truncated := make([]map[string]any, 0, min(limit, 32)), false
	vals, ptrs := make([]any, len(rawCols)), make([]any, len(rawCols))
	for rows.Next() {
		for i := range vals {
			vals[i], ptrs[i] = nil, &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, false, err
		}
		rowMap := make(map[string]any, len(cols))
		var roleVal, shaVal string
		for i, col := range rawCols {
			var v any = vals[i]
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			if col == "role" {
				roleVal = fmt.Sprint(v)
			}
			if col == shaKey {
				shaVal = strings.TrimSpace(fmt.Sprint(v))
			}
			if stripCol != "" && col == stripCol {
				continue
			}
			rowMap[col] = v
		}
		if shaVal != "" && shaVal != "<nil>" {
			dk := roleVal + ":" + shaVal
			if seen[dk] {
				continue
			}
			seen[dk] = true
		}
		if len(outRows) >= limit {
			truncated = true
			break
		}
		outRows = append(outRows, rowMap)
	}
	return cols, outRows, truncated, rows.Err()
}

func isASCIIIdentifier(s string) bool {
	if len(s) < 3 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func splitSearchTokens(q string) (enTokens, cjkTokens []string) {
	seenEn, seenCJK := map[string]bool{}, map[string]bool{}
	var curEn, curCJK []rune
	add := func(m map[string]bool, dst *[]string, tok string) {
		if len([]rune(tok)) >= 2 && !m[tok] && len(*dst) < 8 {
			m[tok] = true
			*dst = append(*dst, tok)
		}
	}
	flush := func() {
		if len(curEn) >= 2 {
			add(seenEn, &enTokens, strings.ToLower(string(curEn)))
		}
		curEn = curEn[:0]
		switch n := len(curCJK); {
		case n >= 2 && n <= 3:
			add(seenCJK, &cjkTokens, string(curCJK))
		case n == 4:
			add(seenCJK, &cjkTokens, string(curCJK))
			add(seenCJK, &cjkTokens, string(curCJK[:3]))
			add(seenCJK, &cjkTokens, string(curCJK[1:]))
		case n > 4:
			for i := 0; i < n; i += 2 {
				end := min(i+3, n)
				add(seenCJK, &cjkTokens, string(curCJK[i:end]))
				if end == n {
					break
				}
			}
		}
		curCJK = curCJK[:0]
	}
	for _, r := range q {
		switch {
		case unicode.Is(unicode.Han, r):
			if len(curEn) > 0 {
				flush()
			}
			curCJK = append(curCJK, r)
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			if len(curCJK) > 0 {
				flush()
			}
			curEn = append(curEn, r)
		default:
			flush()
		}
	}
	flush()
	return enTokens, cjkTokens
}

func splitSearchCJKFallbackBigrams(q string) []string {
	seen, out := map[string]bool{}, []string(nil)
	var cur []rune
	flush := func() {
		for i := 0; len(cur) >= 4 && i+2 <= len(cur) && len(out) < 6; i += 2 {
			if tok := string(cur[i : i+2]); !seen[tok] {
				seen[tok] = true
				out = append(out, tok)
			}
		}
		cur = cur[:0]
	}
	for _, r := range q {
		if unicode.Is(unicode.Han, r) {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func createEmptyHorizonTables(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS hz_records (record_id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL, source_id TEXT NOT NULL, locator TEXT NOT NULL, content_hash TEXT NOT NULL, role TEXT NOT NULL, created_at TEXT NOT NULL, rev INTEGER NOT NULL DEFAULT 1, consolidated INTEGER NOT NULL DEFAULT 0); CREATE TABLE IF NOT EXISTS hz_chunks (chunk_id TEXT PRIMARY KEY, record_id TEXT NOT NULL, start_byte INTEGER NOT NULL, end_byte INTEGER NOT NULL, content_preview TEXT NOT NULL); CREATE TABLE IF NOT EXISTS hz_threads (thread_id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL, title TEXT NOT NULL, status TEXT NOT NULL, updated_at TEXT NOT NULL); CREATE TABLE IF NOT EXISTS hz_events (event_id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, event_date TEXT NOT NULL, summary TEXT NOT NULL); CREATE TABLE IF NOT EXISTS hz_facts (fact_id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL, key TEXT NOT NULL, value TEXT NOT NULL, status TEXT NOT NULL, supersedes_fact_id TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL); CREATE TABLE IF NOT EXISTS hz_directives (directive_id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL DEFAULT '', thread_id TEXT NOT NULL DEFAULT '', text TEXT NOT NULL, date TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT ''); CREATE TABLE IF NOT EXISTS hz_evidence (target_kind TEXT NOT NULL, target_id TEXT NOT NULL, chunk_id TEXT NOT NULL);`)
	return err
}

func fileStatSig(path string) string {
	fi, err := os.Stat(path)
	if path == "" || err != nil {
		return ""
	}
	sig := fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixNano())
	for _, suf := range []string{"-wal", "-shm"} {
		if si, serr := os.Stat(path + suf); serr == nil {
			sig += fmt.Sprintf(":%d:%d", si.Size(), si.ModTime().UnixNano())
		}
	}
	return sig
}
