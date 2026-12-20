package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mnemon-dev/mnemon/pkg/index"
	"github.com/mnemon-dev/mnemon/pkg/sessioninput"
)

var version = "dev"

func tuneIndexMemory() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(35)
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(48 << 20)
	}
}

func main() {
	tuneIndexMemory()
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	return runWithIO(args, os.Stdin, stdout, stderr)
}

func runWithIO(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := dispatch(ctx, args, stdin, stdout); err != nil {
		writeJSON(stderr, map[string]any{"error": err.Error()})
		return 1
	}
	return 0
}

func dispatch(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-v") {
		_, err := fmt.Fprintf(stdout, "mnemon-index version %s\n", version)
		return err
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(stdout, "mnemon-index — unified multi-format local/hub SQLite index (Layer 3, Schema v3)\nCommands: sync | query | search | resolve | status | discover | export | ingest | stores | archive")
		fmt.Fprintln(stdout, "  -v, --version  Print the build version")
		return nil
	}
	switch args[0] {
	case "sync":
		return runSync(ctx, args[1:], stdin, stdout)
	case "query":
		return runQuery(ctx, args[1:], stdin, stdout)
	case "search":
		return runSearch(ctx, args[1:], stdout)
	case "resolve":
		return runResolve(ctx, args[1:], stdout)
	case "status":
		return runStatus(ctx, args[1:], stdout)
	case "discover":
		return runDiscover(ctx, args[1:], stdout)
	case "export":
		return runExport(ctx, args[1:], stdin, stdout)
	case "ingest":
		return runIngest(ctx, args[1:], stdin, stdout)
	case "stores":
		return runStores(ctx, args[1:], stdin, stdout)
	case "archive":
		return runArchive(ctx, args[1:], stdout)
	default:
		return fmt.Errorf("unknown subcommand %q (expected sync, query, search, resolve, status, discover, export, ingest, stores, archive)", args[0])
	}
}

func newFS(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func resolveDBPath(dbPath string) (string, error) {
	if dbPath != "" {
		return dbPath, nil
	}
	return index.DefaultDBPath()
}

type scopeFlags struct {
	cwd, sessions, scopeMode string
	includeAutomated         bool
}

func (sf *scopeFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&sf.cwd, "cwd", "", "")
	fs.StringVar(&sf.sessions, "sessions", "", "")
	fs.StringVar(&sf.scopeMode, "scope", "", "")
	fs.BoolVar(&sf.includeAutomated, "include-automated", false, "")
}

func (sf scopeFlags) toScope() index.Scope {
	sc := index.Scope{CWD: sf.cwd, All: strings.EqualFold(sf.scopeMode, "all"), IncludeAutomated: sf.includeAutomated}
	for _, s := range strings.Split(sf.sessions, ",") {
		if s = strings.TrimSpace(s); s != "" {
			sc.SessionUIDs = append(sc.SessionUIDs, s)
		}
	}
	return sc
}

func runSync(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := newFS("sync")
	var dbPath, priorityCWD, agentsFlag, sourcesJSON, homeDir string
	var watch, rebuild, exitOnStdinEOF, emitProgress bool
	var intervalMs int
	fs.StringVar(&dbPath, "db", "", "")
	fs.StringVar(&priorityCWD, "priority-cwd", "", "")
	fs.StringVar(&agentsFlag, "agent", "", "")
	fs.StringVar(&sourcesJSON, "sources-json", "", "")
	fs.StringVar(&homeDir, "home", "", "")
	fs.BoolVar(&watch, "watch", false, "")
	fs.BoolVar(&rebuild, "rebuild", false, "")
	fs.BoolVar(&exitOnStdinEOF, "exit-on-stdin-eof", false, "")
	fs.BoolVar(&emitProgress, "progress", false, "")
	fs.IntVar(&intervalMs, "watch-interval-ms", 1500, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if exitOnStdinEOF && stdin != nil {
		var cancelEOF context.CancelFunc
		ctx, cancelEOF = context.WithCancel(ctx)
		defer cancelEOF()
		go func() {
			_, _ = io.Copy(io.Discard, stdin)
			cancelEOF()
		}()
	}
	openFn := index.Open
	if rebuild {
		openFn = index.RebuildStore
	}
	store, err := openFn(dbPath)
	if err != nil {
		return err
	}
	defer store.Close()

	opts := index.SyncOptions{PriorityCWD: priorityCWD, HomeDir: homeDir, Rebuild: rebuild, Watch: watch, EmitProgress: !watch && emitProgress, WatchInterval: time.Duration(intervalMs) * time.Millisecond}
	for _, a := range strings.Split(agentsFlag, ",") {
		if a = strings.TrimSpace(a); a != "" {
			opts.Agents = append(opts.Agents, a)
		}
	}
	if strings.TrimSpace(sourcesJSON) != "" {
		if err := json.Unmarshal([]byte(sourcesJSON), &opts.Sources); err != nil {
			return fmt.Errorf("parse --sources-json: %w", err)
		}
	}
	if watch {
		opts.OnEvent = func(ev index.SyncEvent) { writeJSON(stdout, ev) }
		_, err = index.Sync(ctx, store, opts)
		return err
	}
	if emitProgress {
		opts.OnEvent = func(ev index.SyncEvent) { writeJSON(stdout, ev) }
	}
	ev, err := index.Sync(ctx, store, opts)
	if err == nil {
		writeJSON(stdout, ev)
	}
	return err
}

func runQuery(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := newFS("query")
	var dbPath, sqlStr, horizonDB string
	var sf scopeFlags
	var maxRows, timeoutMs int
	var serveStdio, concurrent bool
	fs.StringVar(&dbPath, "db", "", "")
	fs.StringVar(&sqlStr, "sql", "", "")
	fs.StringVar(&horizonDB, "horizon-db", "", "")
	fs.IntVar(&maxRows, "max-rows", 200, "")
	fs.IntVar(&timeoutMs, "timeout-ms", 3000, "")
	fs.BoolVar(&serveStdio, "serve-stdio", false, "")
	fs.BoolVar(&concurrent, "concurrent", false, "")
	sf.bind(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	var err error
	if dbPath, err = resolveDBPath(dbPath); err != nil {
		return err
	}
	if serveStdio {
		return runQueryServeStdio(ctx, dbPath, horizonDB, maxRows, timeoutMs, concurrent, stdin, stdout)
	}
	if strings.TrimSpace(sqlStr) == "" && fs.NArg() > 0 {
		sqlStr = strings.Join(fs.Args(), " ")
	}
	if strings.TrimSpace(sqlStr) == "" {
		return errors.New("query: --sql is required")
	}
	guard := index.NewGuard(dbPath, horizonDB)
	defer guard.Close()
	res, err := guard.Query(ctx, index.QueryRequest{SQL: sqlStr, Scope: sf.toScope(), MaxRows: maxRows, Timeout: time.Duration(timeoutMs) * time.Millisecond, HorizonDB: horizonDB, LazyProjection: true})
	if err == nil {
		writeJSON(stdout, res)
	}
	return err
}

func runSearch(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFS("search")
	var dbPath, queryStr, sessionUID, mode string
	var sf scopeFlags
	var minSeq int64
	var limit, timeoutMs int
	fs.StringVar(&dbPath, "db", "", "")
	fs.StringVar(&queryStr, "query", "", "")
	fs.StringVar(&sessionUID, "session", "", "")
	fs.Int64Var(&minSeq, "min-seq", 0, "")
	fs.IntVar(&limit, "limit", 20, "")
	fs.StringVar(&mode, "mode", "log", "")
	fs.IntVar(&timeoutMs, "timeout-ms", 3000, "")
	sf.bind(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	var err error
	if dbPath, err = resolveDBPath(dbPath); err != nil {
		return err
	}
	guard := index.NewGuard(dbPath, "")
	defer guard.Close()
	res, err := guard.Search(ctx, index.SearchRequest{Query: queryStr, Scope: sf.toScope(), SessionUID: sessionUID, MinSeq: minSeq, Limit: limit, Mode: mode, Timeout: time.Duration(timeoutMs) * time.Millisecond})
	if err == nil {
		writeJSON(stdout, res)
	}
	return err
}

type stdioSearchSpec struct {
	Query      string `json:"query"`
	SessionUID string `json:"sessionUid,omitempty"`
	MinSeq     int64  `json:"minSeq,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	Mode       string `json:"mode,omitempty"`
}

type stdioQueryRequest struct {
	Workspaces       *index.WorkspaceFilter `json:"workspaces,omitempty"`
	ID               string                 `json:"id,omitempty"`
	Op               string                 `json:"op,omitempty"`
	SQL              string                 `json:"sql,omitempty"`
	Search           *stdioSearchSpec       `json:"search,omitempty"`
	CWD              string                 `json:"cwd,omitempty"`
	Sessions         []string               `json:"sessions,omitempty"`
	Scope            string                 `json:"scope,omitempty"`
	IncludeAutomated bool                   `json:"includeAutomated,omitempty"`
	HorizonDB        string                 `json:"horizonDb,omitempty"`
	MaxRows          int                    `json:"maxRows,omitempty"`
	TimeoutMs        int                    `json:"timeoutMs,omitempty"`
	LazyProjection   *bool                  `json:"lazyProjection,omitempty"`
}

type stdioQueryResponse struct {
	ID     string             `json:"id,omitempty"`
	Result *index.QueryResult `json:"result,omitempty"`
	Error  string             `json:"error,omitempty"`
}

func runQueryServeStdio(ctx context.Context, dbPath, defaultHorizonDB string, defaultMaxRows, defaultTimeoutMs int, concurrent bool, stdin io.Reader, stdout io.Writer) error {
	guard := index.NewGuard(dbPath, defaultHorizonDB)
	defer guard.Close()
	var outMu sync.Mutex
	emit := func(id string, res *index.QueryResult, err error) {
		resp := stdioQueryResponse{ID: id, Result: res}
		if err != nil {
			resp.Result, resp.Error = nil, err.Error()
		}
		outMu.Lock()
		writeJSON(stdout, resp)
		outMu.Unlock()
	}
	handle := func(r stdioQueryRequest) {
		scope := index.Scope{CWD: r.CWD, SessionUIDs: r.Sessions, Workspaces: r.Workspaces, All: r.Workspaces == nil && strings.EqualFold(r.Scope, "all"), IncludeAutomated: r.IncludeAutomated}
		timeout := time.Duration(cmp.Or(r.TimeoutMs, defaultTimeoutMs)) * time.Millisecond
		if strings.EqualFold(strings.TrimSpace(r.Op), "watermark") {
			wm, err := guard.Watermark(ctx, scope, timeout)
			if err != nil {
				emit(r.ID, nil, err)
				return
			}
			emit(r.ID, &index.QueryResult{SchemaVersion: index.SchemaVersion, Watermark: wm}, nil)
			return
		}
		if strings.EqualFold(strings.TrimSpace(r.Op), "search") || r.Search != nil {
			if r.Search == nil || strings.TrimSpace(r.Search.Query) == "" {
				emit(r.ID, nil, errors.New("search.query is required"))
				return
			}
			res, err := guard.Search(ctx, index.SearchRequest{Query: r.Search.Query, Scope: scope, SessionUID: r.Search.SessionUID, MinSeq: r.Search.MinSeq, Limit: r.Search.Limit, Mode: r.Search.Mode, Timeout: timeout})
			emit(r.ID, &res, err)
			return
		}
		if strings.TrimSpace(r.SQL) == "" {
			emit(r.ID, nil, errors.New("sql is required"))
			return
		}
		res, err := guard.Query(ctx, index.QueryRequest{SQL: r.SQL, Scope: scope, MaxRows: cmp.Or(r.MaxRows, defaultMaxRows), Timeout: timeout, HorizonDB: cmp.Or(strings.TrimSpace(r.HorizonDB), defaultHorizonDB), LazyProjection: r.LazyProjection == nil || *r.LazyProjection})
		emit(r.ID, &res, err)
	}
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	sc := bufio.NewScanner(stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() && ctx.Err() == nil {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req stdioQueryRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			emit("", nil, fmt.Errorf("invalid request json: %w", err))
			continue
		}
		if !concurrent {
			handle(req)
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(r stdioQueryRequest) { defer func() { <-sem; wg.Done() }(); handle(r) }(req)
	}
	wg.Wait()
	return sc.Err()
}

func runResolve(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFS("resolve")
	var dbPath, uid, expectedSHA string
	var startByte, endByte, contextLines int
	fs.StringVar(&dbPath, "db", "", "")
	fs.StringVar(&uid, "uid", "", "")
	fs.IntVar(&startByte, "start", 0, "")
	fs.IntVar(&endByte, "end", 0, "")
	fs.StringVar(&expectedSHA, "sha256", "", "")
	fs.IntVar(&contextLines, "context", 2, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := index.OpenReadOnly(dbPath)
	if err != nil {
		return err
	}
	defer store.Close()
	res, err := store.Resolve(ctx, index.ResolveRequest{MessageUID: uid, StartByte: startByte, EndByte: endByte, ExpectedSHA256: expectedSHA, ContextLines: contextLines})
	if err == nil {
		writeJSON(stdout, res)
	}
	return err
}

func runStatus(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFS("status")
	var dbPath, homeDir string
	var repair, listFormats bool
	fs.StringVar(&dbPath, "db", "", "")
	fs.StringVar(&homeDir, "home", "", "")
	fs.BoolVar(&repair, "repair", false, "")
	fs.BoolVar(&listFormats, "formats", false, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	openFn := index.OpenReadOnly
	if repair {
		openFn = index.Open
	}
	store, err := openFn(dbPath)
	if err != nil {
		return err
	}
	defer store.Close()
	rep, err := store.Status(ctx, repair)
	if err != nil {
		return err
	}
	if listFormats {
		if homeDir != "" {
			rep.Formats = sessioninput.Installed(homeDir)
		} else if formats, ferr := sessioninput.LocalFormats(); ferr == nil {
			rep.Formats = formats
		}
	}
	writeJSON(stdout, rep)
	return nil
}

type discoverCatalogEntry struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Family       string   `json:"family"`
	DefaultRoots []string `json:"defaultRoots,omitempty"`
	Files        []string `json:"files,omitempty"`
	ExportOnly   bool     `json:"exportOnly,omitempty"`
}

type discoverDetectedEntry struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Family           string   `json:"family"`
	Roots            []string `json:"roots"`
	MatchedFiles     int      `json:"matchedFiles"`
	PermissionDenied bool     `json:"permissionDenied,omitempty"`
	PermissionPath   string   `json:"permissionPath,omitempty"`
}

type discoverReport struct {
	Catalog  []discoverCatalogEntry  `json:"catalog"`
	Detected []discoverDetectedEntry `json:"detected"`
	Indexed  []index.AgentStats      `json:"indexed,omitempty"`
}

var discoverSkipAntigravity = map[string]bool{
	"annotations": true, "bin": true, "browser_recordings": true, "builtin": true,
	"chapter_titles": true, "code_tracker": true, "daemon": true, "global_workflows": true,
	"knowledge": true, "lib": true, "log": true, "mcp": true, "plugin_data": true,
	"presence": true, "scratch": true, "sidecar_data": true, "skills": true,
}

var discoverSkipGemini = map[string]bool{
	"antigravity": true, "antigravity-ide": true, "antigravity-cli": true, "config": true,
}

func scanDiscoverRoots(ctx context.Context, agentID string, roots []string) (int, bool, string) {
	matched, permDenied, permPath := 0, false, ""
	seen := map[string]bool{}
	for _, root := range roots {
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		info, err := os.Lstat(abs)
		if err != nil {
			if os.IsPermission(err) && !permDenied {
				permDenied, permPath = true, abs
			}
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if !info.IsDir() {
			if !seen[abs] && sessioninput.MatchesFile(agentID, filepath.ToSlash(abs)) {
				seen[abs] = true
				matched++
			}
			continue
		}
		_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if walkErr != nil {
				if os.IsPermission(walkErr) && !permDenied {
					permDenied, permPath = true, p
				}
				return nil
			}
			if d.IsDir() {
				if p != abs {
					name := d.Name()
					if name == ".git" || name == "node_modules" || name == "browser_sandbox" || name == "cache" || name == "crashes" || (filepath.Base(filepath.Dir(p)) == ".system_generated" && name != "logs") || ((agentID == "antigravity" || agentID == "antigravity-cli") && (name == "scratch" || name == ".user_uploaded" || name == "browser_recordings" || (filepath.Dir(p) == abs && discoverSkipAntigravity[name]) || (filepath.Base(filepath.Dir(filepath.Dir(p))) == "brain" && name != ".system_generated"))) || (agentID == "gemini" && filepath.Dir(p) == abs && discoverSkipGemini[name]) {
						return fs.SkipDir
					}
				}
				return nil
			}
			if d.Type().IsRegular() && !seen[p] && sessioninput.MatchesFile(agentID, filepath.ToSlash(p)) {
				seen[p] = true
				matched++
			}
			return nil
		})
	}
	return matched, permDenied, permPath
}

func runDiscover(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFS("discover")
	var dbPath, homeDir string
	var scan bool
	fs.StringVar(&dbPath, "db", "", "")
	fs.StringVar(&homeDir, "home", "", "")
	fs.BoolVar(&scan, "scan", true, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	allFormats := sessioninput.Formats()
	rep := discoverReport{
		Catalog:  make([]discoverCatalogEntry, 0, len(allFormats)),
		Detected: []discoverDetectedEntry{},
	}
	for _, f := range allFormats {
		rep.Catalog = append(rep.Catalog, discoverCatalogEntry{
			ID:           f.ID,
			Name:         f.Name,
			Family:       f.Family,
			DefaultRoots: f.Roots,
			Files:        f.Files,
			ExportOnly:   len(f.Roots) == 0,
		})
	}
	var installed []sessioninput.Format
	var err error
	if strings.TrimSpace(homeDir) != "" {
		installed = sessioninput.Installed(homeDir)
	} else {
		installed, err = sessioninput.LocalFormats()
		if err != nil {
			return err
		}
	}
	rep.Detected = make([]discoverDetectedEntry, len(installed))
	if !scan || len(installed) <= 1 {
		for i, f := range installed {
			entry := discoverDetectedEntry{ID: f.ID, Name: f.Name, Family: f.Family, Roots: f.Roots}
			if scan {
				entry.MatchedFiles, entry.PermissionDenied, entry.PermissionPath = scanDiscoverRoots(ctx, f.ID, f.Roots)
			}
			rep.Detected[i] = entry
		}
	} else {
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		for i, f := range installed {
			wg.Add(1)
			go func(idx int, fm sessioninput.Format) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				m, pd, pp := scanDiscoverRoots(ctx, fm.ID, fm.Roots)
				rep.Detected[idx] = discoverDetectedEntry{
					ID: fm.ID, Name: fm.Name, Family: fm.Family, Roots: fm.Roots,
					MatchedFiles: m, PermissionDenied: pd, PermissionPath: pp,
				}
			}(i, f)
		}
		wg.Wait()
	}
	if strings.TrimSpace(dbPath) != "" {
		if store, serr := index.OpenReadOnly(dbPath); serr == nil {
			if statusRep, rerr := store.Status(ctx, false); rerr == nil {
				rep.Indexed = statusRep.Agents
			}
			_ = store.Close()
		}
	}
	writeJSON(stdout, rep)
	return nil
}

func runExport(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := newFS("export")
	format := fs.String("format", "", "")
	changes := fs.Bool("changes", false, "export changed sessions from source roots and checkpoints")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *changes {
		var req index.ExportRequest
		if *format != "" || fs.NArg() != 0 || json.NewDecoder(io.LimitReader(stdin, 64<<20)).Decode(&req) != nil || len(req.Sources) == 0 {
			return errors.New("export --changes requires sources and optional checkpoints on stdin")
		}
		result, err := index.ExportChanges(ctx, req)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(result)
	}
	var paths []string
	raw, err := io.ReadAll(io.LimitReader(stdin, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(raw) > 1<<20 || json.Unmarshal(raw, &paths) != nil || len(paths) == 0 || *format == "" {
		return errors.New("export requires --format and a non-empty array of paths on stdin")
	}
	sessions, err := index.ExportSessions(ctx, *format, paths)
	if err != nil {
		return fmt.Errorf("export sessions: %w", err)
	}
	return json.NewEncoder(stdout).Encode(sessions)
}

func runIngest(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := newFS("ingest")
	var dbPath string
	fs.StringVar(&dbPath, "db", "", "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, 64<<20))
	if err != nil {
		return err
	}
	var batch index.IngestBatch
	if err := json.Unmarshal(raw, &batch); err != nil {
		return fmt.Errorf("ingest: invalid JSON batch: %w", err)
	}
	store, err := index.Open(dbPath)
	if err != nil {
		return err
	}
	defer store.Close()
	res, err := store.CommitIngest(ctx, batch)
	if err == nil {
		writeJSON(stdout, res)
	}
	return err
}

func runStores(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := newFS("stores")
	var dbPath, action, kind, storeID, workspace, query string
	var onlyEnabled bool
	var limit int
	fs.StringVar(&dbPath, "db", "", "")
	fs.StringVar(&action, "action", "list", "")
	fs.StringVar(&kind, "kind", "", "")
	fs.StringVar(&storeID, "store-id", "", "")
	fs.StringVar(&workspace, "workspace", "", "")
	fs.StringVar(&query, "query", "", "")
	fs.BoolVar(&onlyEnabled, "enabled", false, "")
	fs.IntVar(&limit, "limit", 50, "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "list":
		store, err := index.Open(dbPath)
		if err != nil {
			return err
		}
		defer store.Close()
		list, err := store.ListRouteStores(ctx, kind, onlyEnabled)
		if err == nil {
			writeJSON(stdout, map[string]any{"stores": list})
		}
		return err
	case "catalog":
		store, err := index.Open(dbPath)
		if err != nil {
			return err
		}
		defer store.Close()
		entries, err := store.QueryRouteCatalog(ctx, workspace, kind, query, limit)
		if err == nil {
			writeJSON(stdout, map[string]any{"entries": entries})
		}
		return err
	case "upsert":
		raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
		if err != nil {
			return err
		}
		var rs index.RouteStore
		if err := json.Unmarshal(raw, &rs); err != nil {
			return fmt.Errorf("stores upsert: invalid JSON: %w", err)
		}
		store, err := index.Open(dbPath)
		if err != nil {
			return err
		}
		defer store.Close()
		saved, err := store.UpsertRouteStore(ctx, rs)
		if err == nil {
			writeJSON(stdout, saved)
		}
		return err
	case "delete":
		store, err := index.Open(dbPath)
		if err != nil {
			return err
		}
		defer store.Close()
		if err := store.DeleteRouteStore(ctx, storeID); err != nil {
			return err
		}
		writeJSON(stdout, map[string]any{"ok": true, "storeId": storeID})
		return nil
	default:
		return fmt.Errorf("stores: unknown action %q (expected list, catalog, upsert, delete)", action)
	}
}

func runArchive(ctx context.Context, args []string, stdout io.Writer) error {
	fs := newFS("archive")
	var dbPath, archiveDir, beforeTime, deviceID string
	var beforeDays int
	var pruneHot bool
	fs.StringVar(&dbPath, "db", "", "")
	fs.StringVar(&archiveDir, "archive-dir", "", "")
	fs.StringVar(&beforeTime, "before", "", "")
	fs.IntVar(&beforeDays, "before-days", 180, "")
	fs.BoolVar(&pruneHot, "prune-hot", false, "")
	fs.StringVar(&deviceID, "device-id", "", "")
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := index.Open(dbPath)
	if err != nil {
		return err
	}
	defer store.Close()
	res, err := store.ArchiveColdMessages(ctx, index.ColdArchiveOptions{
		ArchiveDir: archiveDir,
		BeforeTime: beforeTime,
		BeforeDays: beforeDays,
		PruneHot:   pruneHot,
		DeviceID:   deviceID,
	})
	if err == nil {
		writeJSON(stdout, res)
	}
	return err
}

func writeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
