package index

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/mnemon-dev/mnemon/pkg/internal/fileidentity"
	"github.com/mnemon-dev/mnemon/pkg/sessioninput"
)

type SourceRoot struct {
	Agent string   `json:"agent"`
	Roots []string `json:"roots"`
}

type SyncOptions struct {
	Agents        []string
	Sources       []SourceRoot
	HomeDir       string
	PriorityCWD   string
	Rebuild       bool
	Watch         bool
	EmitProgress  bool
	WatchInterval time.Duration
	OnEvent       func(SyncEvent)
}

type SyncEvent struct {
	SchemaVersion   int      `json:"schemaVersion"`
	Event           string   `json:"event"`
	Phase           string   `json:"phase,omitempty"`
	IndexGeneration string   `json:"indexGeneration"`
	MaxSeq          int64    `json:"maxSeq"`
	RetractedSeq    int64    `json:"retractedSeq"`
	CWDs            []string `json:"cwds,omitempty"`
	TotalFiles      int      `json:"totalFiles,omitempty"`
	ProcessedFiles  int      `json:"processedFiles,omitempty"`
	FilesScanned    int      `json:"filesScanned"`
	FilesSkipped    int      `json:"filesSkipped"`
	SessionsUpdated int      `json:"sessionsUpdated"`
	MessagesWritten int      `json:"messagesWritten"`
	MessagesRemoved int      `json:"messagesRemoved,omitempty"`
	DocsWritten     int      `json:"docsWritten,omitempty"`
	DocsDeleted     int      `json:"docsDeleted,omitempty"`
	DocsMoved       int      `json:"docsMoved,omitempty"`
	SectionsWritten int      `json:"sectionsWritten,omitempty"`
	CurrentAgent    string   `json:"currentAgent,omitempty"`
	Errors          int      `json:"errors,omitempty"`
	DurationMs      int64    `json:"durationMs"`
}

type candidateFile struct {
	selectedRollouts        *sessioninput.RolloutSet
	agent, path, formatKind string
	inode, size, mtimeNS    int64
	priority, rootIdx       int
}

type watchSyncState struct {
	sources          []SourceRoot
	cooldownUntil    map[string]time.Time
	cachedCandidates []candidateFile
	watchedDirs      map[int]map[string]int64
	lastFullWalk     time.Time
	lastRouteCheck   time.Time
	checkpoints      map[string]FileCheckpoint
	hasCheckpoints   bool
}

const (
	largeNonAppendFileBytes = 2 << 20
	hugeNonAppendFileBytes  = 50 << 20
	slowParseThreshold      = 150 * time.Millisecond
	minLargeFileCooldown    = 15 * time.Second
	maxLargeFileCooldown    = 60 * time.Second
	maxHugeFileCooldown     = 120 * time.Second
	fullWalkInterval        = 5 * time.Minute
	hotFileWindow           = 24 * time.Hour
)

var (
	locatorKindMap     = map[string]string{"jsonl": "jsonl_offset", "zst": "zst_line", "sqlite": "sqlite_row", "json": "json_path"}
	sessionStatusMap   = map[string]string{"encrypted_identity_only": "opaque", "incomplete": "error"}
	skipAntigravityDir = map[string]bool{
		"annotations": true, "bin": true, "browser_recordings": true, "builtin": true,
		"chapter_titles": true, "code_tracker": true, "daemon": true, "global_workflows": true,
		"knowledge": true, "lib": true, "log": true, "mcp": true, "plugin_data": true,
		"presence": true, "scratch": true, "sidecar_data": true, "skills": true,
	}
	skipGeminiDir = map[string]bool{"antigravity": true, "antigravity-ide": true, "antigravity-cli": true, "config": true}
)

func RebuildStore(path string) (*Store, error) {
	var err error
	if path, err = resolveStorePath(path); err != nil {
		return nil, err
	}
	for _, s := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(path + s)
	}
	return Open(path)
}

func Sync(ctx context.Context, store *Store, opts SyncOptions) (SyncEvent, error) {
	if opts.WatchInterval <= 0 {
		opts.WatchInterval = 1500 * time.Millisecond
	}
	openedInode := pathInode(store.Path())
	sources, err := resolveSources(opts)
	if err != nil {
		return SyncEvent{}, err
	}
	ws := &watchSyncState{sources: sources, cooldownUntil: map[string]time.Time{}, watchedDirs: map[int]map[string]int64{}}
	ev, err := syncOnce(ctx, store, opts, true, ws)
	if err != nil || !opts.Watch {
		return ev, err
	}
	if opts.OnEvent != nil {
		opts.OnEvent(ev)
	}
	trimWatchMemory(ctx, store)

	baseInterval := opts.WatchInterval
	maxIdleInterval := max(baseInterval, 10*time.Second)
	curInterval := baseInterval
	idleStreak := 0
	timer := time.NewTimer(curInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ev, nil
		case <-timer.C:
			if curInode := pathInode(store.Path()); openedInode != 0 && curInode != openedInode {
				return ev, fmt.Errorf("index db replaced on disk (inode %d -> %d)", openedInode, curInode)
			}
			if next, werr := syncOnce(ctx, store, opts, false, ws); werr == nil && (next.SessionsUpdated > 0 || next.MessagesWritten > 0 || next.MessagesRemoved > 0 || next.DocsWritten > 0 || next.DocsDeleted > 0 || next.DocsMoved > 0) {
				next.Event, ev = "changed", next
				if opts.OnEvent != nil {
					opts.OnEvent(next)
				}
				trimWatchMemory(ctx, store)
				idleStreak = 0
				curInterval = baseInterval
			} else {
				idleStreak++
				if idleStreak >= 4 && curInterval < maxIdleInterval {
					curInterval = min(curInterval*2, maxIdleInterval)
				}
				if idleStreak == 4 {
					trimWatchMemory(ctx, store)
				}
			}
			timer.Reset(curInterval)
		}
	}
}

func trimWatchMemory(ctx context.Context, store *Store) {
	_, _ = store.db.ExecContext(ctx, `PRAGMA shrink_memory;`)
	debug.FreeOSMemory()
}

func pathInode(path string) int64 {
	if fi, err := os.Stat(path); path != "" && err == nil {
		return fileidentity.Inode(path, fi)
	}
	return 0
}

func syncOnce(ctx context.Context, store *Store, opts SyncOptions, isInitial bool, ws *watchSyncState) (SyncEvent, error) {
	start := time.Now()
	progressEnabled := opts.OnEvent != nil && opts.EmitProgress
	lastProgressAt := time.Time{}
	emitProgress := func(phase, agent string, totalFiles, processed, scanned, skipped, sessUpd, written, docsWritten, errs int, force bool) {
		if !progressEnabled {
			return
		}
		now := time.Now()
		if !force && !lastProgressAt.IsZero() && now.Sub(lastProgressAt) < 300*time.Millisecond {
			return
		}
		lastProgressAt = now
		opts.OnEvent(SyncEvent{
			SchemaVersion: SchemaVersion, Event: "progress", Phase: phase,
			TotalFiles: totalFiles, ProcessedFiles: processed,
			FilesScanned: scanned, FilesSkipped: skipped,
			SessionsUpdated: sessUpd, MessagesWritten: written, DocsWritten: docsWritten,
			CurrentAgent: agent, Errors: errs, DurationMs: now.Sub(start).Milliseconds(),
		})
	}
	if isInitial || opts.Rebuild {
		emitProgress("scanning", "", 0, 0, 0, 0, 0, 0, 0, 0, true)
	}
	if isInitial {
		_, _ = store.CanonicalizeStoredCWDs(ctx)
	}
	if isInitial || !ws.hasCheckpoints {
		cps, err := store.LoadFileCheckpoints(ctx)
		if err != nil {
			return SyncEvent{}, err
		}
		ws.checkpoints, ws.hasCheckpoints = cps, true
	}
	checkpoints := ws.checkpoints

	var candidates []candidateFile
	needFullWalk := isInitial || len(ws.cachedCandidates) == 0 || time.Since(ws.lastFullWalk) >= fullWalkInterval
	dirtyRoots := map[int]bool{}
	if !needFullWalk {
		for idx, dirs := range ws.watchedDirs {
			if watchedDirsChanged(dirs) {
				dirtyRoots[idx] = true
			}
		}
		switch {
		case len(dirtyRoots) > 0:
			candidates = walkRoots(ctx, ws, dirtyRoots, opts.PriorityCWD, store)
		case refreshHotCandidatesInPlace(ws.cachedCandidates):
			needFullWalk = true
		default:
			candidates = ws.cachedCandidates
		}
	}
	if needFullWalk {
		candidates = walkRoots(ctx, ws, nil, opts.PriorityCWD, store)
		ws.lastFullWalk = time.Now()
	}

	var rollouts []string
	for _, c := range candidates {
		if c.agent == "codex" {
			rollouts = append(rollouts, c.path)
		}
	}
	selected := sessioninput.NewRolloutSet(rollouts)
	var priFiles, bgFiles []candidateFile
	for _, c := range candidates {
		if c.agent == "codex" {
			c.selectedRollouts = selected
		}
		if opts.PriorityCWD != "" && c.priority > 0 {
			priFiles = append(priFiles, c)
		} else {
			bgFiles = append(bgFiles, c)
		}
	}

	totalFiles := len(candidates)
	var processed, scanned, skipped, sessUpd, written, removed, docsWritten, docsDeleted, docsMoved, secsWritten, errs int
	if (isInitial || opts.Rebuild) && totalFiles > 0 {
		emitProgress("indexing", "", totalFiles, 0, 0, 0, 0, 0, 0, 0, true)
	}
	cwdSet := map[string]bool{}
	runBatch := func(files []candidateFile) error {
		for _, cf := range files {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !isInitial && time.Now().Before(ws.cooldownUntil[cf.path]) {
				skipped++
				processed++
				continue
			}
			fStart := time.Now()
			prev, existed := checkpoints[cf.path]
			sk, stats, updatedCP, ferr := syncFile(ctx, store, cf, prev, existed)
			if updatedCP != nil {
				checkpoints[cf.path] = *updatedCP
			}
			if dur := time.Since(fStart); !sk && (dur >= slowParseThreshold || (cf.formatKind != "jsonl" && cf.size >= largeNonAppendFileBytes)) {
				maxCD := maxLargeFileCooldown
				if cf.formatKind != "jsonl" && cf.size >= hugeNonAppendFileBytes {
					maxCD = maxHugeFileCooldown
				}
				ws.cooldownUntil[cf.path] = time.Now().Add(min(max(4*dur, minLargeFileCooldown), maxCD))
			}
			processed++
			if ferr != nil {
				errs++
				if isInitial || opts.Rebuild || scanned > 0 {
					emitProgress("indexing", cf.agent, totalFiles, processed, scanned, skipped, sessUpd, written, docsWritten, errs, false)
				}
				continue
			}
			if sk {
				skipped++
				if isInitial || opts.Rebuild {
					emitProgress("indexing", cf.agent, totalFiles, processed, scanned, skipped, sessUpd, written, docsWritten, errs, false)
				}
				continue
			}
			scanned++
			sessUpd, written, removed = sessUpd+stats.SessionsUpdated, written+stats.MessagesWritten, removed+stats.MessagesRemoved
			for _, c := range stats.TouchedCWDs {
				cwdSet[c] = true
			}
			emitProgress("indexing", cf.agent, totalFiles, processed, scanned, skipped, sessUpd, written, docsWritten, errs, false)
		}
		return nil
	}

	makeEvent := func(kind string, wm Watermark, cwds []string) SyncEvent {
		return SyncEvent{SchemaVersion: SchemaVersion, Event: kind, Phase: "done", IndexGeneration: wm.IndexGeneration, MaxSeq: wm.MaxLastIndexSeq, RetractedSeq: wm.MaxRetractedSeq, CWDs: cwds, TotalFiles: totalFiles, ProcessedFiles: processed, FilesScanned: scanned, FilesSkipped: skipped, SessionsUpdated: sessUpd, MessagesWritten: written, MessagesRemoved: removed, DocsWritten: docsWritten, DocsDeleted: docsDeleted, DocsMoved: docsMoved, SectionsWritten: secsWritten, Errors: errs, DurationMs: time.Since(start).Milliseconds()}
	}

	if len(priFiles) > 0 {
		if err := runBatch(priFiles); err != nil {
			return SyncEvent{}, err
		}
		if isInitial && opts.OnEvent != nil {
			wm, _ := store.ScopeWatermark(ctx, Scope{CWD: opts.PriorityCWD})
			opts.OnEvent(makeEvent("ready", wm, []string{CanonicalCWD(opts.PriorityCWD)}))
		}
	}
	if err := runBatch(bgFiles); err != nil {
		return SyncEvent{}, err
	}

	if isInitial || opts.Rebuild || scanned > 0 {
		emitProgress("docs", "", totalFiles, processed, scanned, skipped, sessUpd, written, docsWritten, errs, false)
	}
	mdSeen := map[string]bool{}
	syncDir := func(storeID, devID, rootDir, wsKey string, cfg map[string]any) {
		rootDir = expandUserHomePath(rootDir)
		if rootDir == "" {
			return
		}
		if abs, aerr := filepath.Abs(rootDir); aerr == nil {
			rootDir = abs
		}
		if mdSeen[rootDir] {
			return
		}
		if fi, serr := os.Stat(rootDir); serr != nil || !fi.IsDir() {
			return
		}
		mdSeen[rootDir] = true
		if mdRes, merr := store.SyncLocalDirectory(ctx, storeID, devID, rootDir, wsKey, cfg); merr == nil {
			docsWritten += mdRes.DocsWritten
			docsDeleted += mdRes.DocsDeleted
			docsMoved += mdRes.DocsMoved
			secsWritten += mdRes.SectionsWritten
			for _, c := range mdRes.TouchedCWDs {
				cwdSet[c] = true
			}
		} else {
			errs++
		}
	}
	shouldSyncRoutes := isInitial || opts.Rebuild || scanned > 0 || needFullWalk || len(dirtyRoots) > 0 || time.Since(ws.lastRouteCheck) >= 30*time.Second
	if shouldSyncRoutes {
		ws.lastRouteCheck = time.Now()
		if stores, serr := store.ListRouteStores(ctx, "markdown_dir", true); serr == nil {
			for _, rs := range stores {
				syncDir(rs.StoreID, rs.DeviceID, rs.URI, rs.WorkspaceKey, rs.Config)
			}
		}
		for _, src := range ws.sources {
			low := strings.ToLower(strings.TrimSpace(src.Agent))
			if low == "markdown" || low == "wiki" || low == "markdown_dir" || low == "local_dir" {
				for _, r := range src.Roots {
					syncDir("", "local", r, "", nil)
				}
			}
		}
		if sqliteStores, serr := store.ListRouteStores(ctx, "sqlite_ro", true); serr == nil {
			for _, rs := range sqliteStores {
				if sqRes, sqErr := store.SyncSQLiteROStore(ctx, rs); sqErr == nil {
					docsWritten += sqRes.DocsWritten
					docsDeleted += sqRes.DocsDeleted
					secsWritten += sqRes.SectionsWritten
					for _, c := range sqRes.TouchedCWDs {
						cwdSet[c] = true
					}
				} else {
					errs++
				}
			}
		}
	}
	if needFullWalk || len(dirtyRoots) > 0 {
		if missingIDs := findMissingTrackedFiles(checkpoints, ws.sources, candidates); len(missingIDs) > 0 {
			if rstats, rerr := store.RetractFilesByIDs(ctx, missingIDs, true); rerr == nil {
				sessUpd, removed = sessUpd+rstats.SessionsUpdated, removed+rstats.MessagesRemoved
				for _, c := range rstats.TouchedCWDs {
					cwdSet[c] = true
				}
				ws.hasCheckpoints = false
			}
		}
	}
	if !isInitial && scanned == 0 && sessUpd == 0 && written == 0 && removed == 0 && docsWritten == 0 && docsDeleted == 0 && docsMoved == 0 {
		return makeEvent("synced", Watermark{}, nil), nil
	}
	wm, _ := store.ScopeWatermark(ctx, Scope{All: true})
	return makeEvent("synced", wm, sortedTrueKeys(cwdSet)), nil
}

func resolveSources(opts SyncOptions) ([]SourceRoot, error) {
	if len(opts.Sources) > 0 {
		return opts.Sources, nil
	}
	var formats []sessioninput.Format
	var err error
	if opts.HomeDir != "" {
		formats = sessioninput.Installed(opts.HomeDir)
	} else if formats, err = sessioninput.LocalFormats(); err != nil {
		return nil, err
	}
	allow := map[string]bool{}
	for _, a := range opts.Agents {
		if a = strings.TrimSpace(a); a != "" {
			allow[a] = true
		}
	}
	var out []SourceRoot
	for _, f := range formats {
		if (len(allow) == 0 || allow[f.ID]) && len(f.Roots) > 0 {
			out = append(out, SourceRoot{Agent: f.ID, Roots: f.Roots})
		}
	}
	return out, nil
}

func watchedDirsChanged(dirs map[string]int64) bool {
	if len(dirs) == 0 {
		return true
	}
	for dir, prev := range dirs {
		if fi, err := os.Stat(dir); err != nil || fi.ModTime().UnixNano() != prev {
			return true
		}
	}
	return false
}

func refreshHotCandidatesInPlace(cands []candidateFile) bool {
	cutoff := time.Now().Add(-hotFileWindow).UnixNano()
	for i := range cands {
		cf := &cands[i]
		if cf.mtimeNS < cutoff && cf.formatKind != "sqlite" {
			continue
		}
		fi, err := os.Stat(cf.path)
		if err != nil {
			return true
		}
		cf.inode, cf.size, cf.mtimeNS = fileidentity.Inode(cf.path, fi), fi.Size(), fi.ModTime().UnixNano()
	}
	return false
}

func walkRoots(ctx context.Context, ws *watchSyncState, dirtyRoots map[int]bool, priorityCWD string, store *Store) []candidateFile {
	priClean, knownPri := "", map[string]bool{}
	if priorityCWD != "" {
		priClean = CanonicalCWD(priorityCWD)
		if store != nil {
			if v := cwdVariants(priorityCWD); len(v) > 0 {
				if rows, err := store.db.QueryContext(ctx, fmt.Sprintf(`SELECT f.path FROM idx_sessions s JOIN idx_files f ON f.file_id=s.primary_file_id WHERE s.cwd IN (%s)`, sqlPlaceholders(len(v))), stringsToAny(v)...); err == nil {
					for rows.Next() {
						var p string
						if rows.Scan(&p) == nil {
							knownPri[p] = true
						}
					}
					rows.Close()
				}
			}
		}
	}
	priBase := strings.ToLower(filepath.Base(priClean))
	var out []candidateFile
	if dirtyRoots != nil {
		for _, cf := range ws.cachedCandidates {
			if !dirtyRoots[cf.rootIdx] {
				out = append(out, cf)
			}
		}
	} else {
		ws.watchedDirs = make(map[int]map[string]int64, len(ws.sources))
	}
	for idx, src := range ws.sources {
		if dirtyRoots != nil && !dirtyRoots[idx] {
			continue
		}
		cands, dirs := walkSourceRoot(ctx, src, idx, priClean, priBase, knownPri)
		ws.watchedDirs[idx] = dirs
		out = append(out, cands...)
	}
	slices.SortFunc(out, func(a, b candidateFile) int {
		if c := cmp.Compare(b.priority, a.priority); c != 0 {
			return c
		}
		if c := cmp.Compare(b.mtimeNS, a.mtimeNS); c != 0 {
			return c
		}
		return strings.Compare(a.path, b.path)
	})
	ws.cachedCandidates = out
	return out
}

func walkSourceRoot(ctx context.Context, src SourceRoot, rootIdx int, priClean, priBase string, knownPri map[string]bool) ([]candidateFile, map[string]int64) {
	seen, dirs := map[string]bool{}, map[string]int64{}
	var out []candidateFile
	for _, root := range src.Roots {
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		if canon := CanonicalCWD(abs); canon != "" {
			abs = canon
		}
		info, err := os.Lstat(abs)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		isDir := info.IsDir()
		if isDir {
			dirs[abs] = info.ModTime().UnixNano()
		} else if pfi, perr := os.Stat(filepath.Dir(abs)); perr == nil {
			dirs[filepath.Dir(abs)] = pfi.ModTime().UnixNano()
		}
		_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || ctx.Err() != nil {
				return nil
			}
			if d.IsDir() {
				if p != abs {
					name := d.Name()
					if name == ".git" || name == "node_modules" || name == "browser_sandbox" || name == "cache" || name == "crashes" || (filepath.Base(filepath.Dir(p)) == ".system_generated" && name != "logs") || ((src.Agent == "antigravity" || src.Agent == "antigravity-cli") && (name == "scratch" || name == ".user_uploaded" || name == "browser_recordings" || (filepath.Dir(p) == abs && skipAntigravityDir[name]) || (filepath.Base(filepath.Dir(filepath.Dir(p))) == "brain" && name != ".system_generated"))) || (src.Agent == "gemini" && filepath.Dir(p) == abs && skipGeminiDir[name]) {
						return fs.SkipDir
					}
				}
				if dfi, derr := d.Info(); derr == nil {
					dirs[p] = dfi.ModTime().UnixNano()
				}
				return nil
			}
			if !d.Type().IsRegular() || (isDir && !sessioninput.MatchesFile(src.Agent, filepath.ToSlash(p))) || seen[p] {
				return nil
			}
			seen[p] = true
			fi, err := d.Info()
			if err != nil {
				return nil
			}
			pri := 0
			if priClean != "" {
				if knownPri[p] || (priBase != "" && strings.Contains(strings.ToLower(filepath.ToSlash(p)), priBase)) {
					pri = 2
				} else if time.Since(fi.ModTime()) < hotFileWindow {
					pri = 1
				}
			}
			out = append(out, candidateFile{agent: src.Agent, path: p, formatKind: classifyFormatKind(p), inode: fileidentity.Inode(p, fi), size: fi.Size(), mtimeNS: fi.ModTime().UnixNano(), priority: pri, rootIdx: rootIdx})
			return nil
		})
	}
	return out, dirs
}

func readSessionLog(ctx context.Context, file candidateFile, inode, offset int64, lines int, anchor string) (sessioninput.OffsetReadResult, error) {
	valid := file.inode == inode && offset > 0 && offset < file.size && anchor != ""
	if valid {
		current, err := sessioninput.TailAnchorDigest(file.path, offset)
		valid = err == nil && current == anchor
	}
	if !valid {
		offset, lines = 0, 0
	}
	return sessioninput.ReadFromOffset(ctx, file.agent, file.path, offset, lines, sessioninput.ReadOptions{FinalRepliesOnly: true, NoSplit: true, SelectedRollouts: file.selectedRollouts})
}

func syncFile(ctx context.Context, store *Store, cf candidateFile, prev FileCheckpoint, existed bool) (bool, CommitStats, *FileCheckpoint, error) {
	var sqliteWM string
	parserVersion := sessioninput.ParserVersion(cf.agent, cf.formatKind)
	sameFile := existed && prev.Inode == cf.inode
	unchanged := sameFile && prev.SizeBytes == cf.size && prev.MtimeNS == cf.mtimeNS
	reproject := existed && (prev.emptyFork || prev.legacyReplies) && prev.Agent == cf.agent && prev.ParserVersion < parserVersion
	if reproject {
		unchanged = false
		prev.ByteOffset, prev.LineCount, prev.TailAnchorDigest = 0, 0, ""
	}
	if !reproject && sameFile && cf.formatKind == "jsonl" && prev.Agent == cf.agent && prev.ParserVersion < parserVersion && prev.missingTime && cf.agent != "codex" {
		sessions, err := ExportSessions(ctx, cf.agent, []string{cf.path})
		if err != nil {
			return false, CommitStats{}, nil, err
		}
		if err := store.restoreLogTimes(ctx, prev, parserVersion, sessions); err != nil {
			return false, CommitStats{}, nil, err
		}
		prev.ParserVersion = parserVersion
		if unchanged {
			return false, CommitStats{}, &prev, nil
		}
	}
	if cf.formatKind == "sqlite" {
		sqliteWM = computeSQLiteWatermark(cf.path, cf.size, cf.mtimeNS)
		if sameFile && prev.SQLiteWatermark == sqliteWM && prev.ParserVersion >= parserVersion {
			return true, CommitStats{}, nil, nil
		}
	} else if unchanged {
		return true, CommitStats{}, nil, nil
	}

	var res sessioninput.Result
	newOffset, lineCount, tailAnchor, fullScan := cf.size, 0, "", true
	var err error
	if cf.formatKind == "jsonl" {
		var delta sessioninput.OffsetReadResult
		delta, err = readSessionLog(ctx, cf, prev.Inode, prev.ByteOffset, prev.LineCount, prev.TailAnchorDigest)
		res, newOffset, lineCount, tailAnchor, fullScan = delta.Result, delta.NewOffset, delta.LineCount, delta.TailAnchorDigest, delta.FellBackFull
	} else {
		res, err = sessioninput.ReadPathsWithOptions(ctx, cf.agent, []string{cf.path}, sessioninput.ReadOptions{FinalRepliesOnly: true, NoSplit: true, SelectedRollouts: cf.selectedRollouts})
	}
	if err != nil {
		errCP := FileCheckpoint{FileID: prev.FileID, Agent: cf.agent, Path: cf.path, FormatKind: cf.formatKind, Inode: cf.inode, SizeBytes: cf.size, MtimeNS: cf.mtimeNS, SQLiteWatermark: sqliteWM, LifecycleState: "active", LastError: err.Error()}
		_, _ = store.CommitFileBatch(ctx, FileBatch{File: errCP})
		return false, CommitStats{}, &errCP, err
	}
	locKind, lifeState := cmp.Or(locatorKindMap[cf.formatKind], "opaque"), "active"
	if cf.formatKind == "zst" || cf.formatKind == "zip" {
		lifeState = "archived"
	}
	batch := FileBatch{
		File:            FileCheckpoint{Agent: cf.agent, Path: cf.path, FormatKind: cf.formatKind, Inode: cf.inode, SizeBytes: cf.size, MtimeNS: cf.mtimeNS, ByteOffset: newOffset, LineCount: lineCount, TailAnchorDigest: tailAnchor, SQLiteWatermark: sqliteWM, ParserVersion: parserVersion, LifecycleState: lifeState},
		FullSessionScan: fullScan,
	}
	for _, s := range res.Sessions {
		batch.Sessions = append(batch.Sessions, projectSession(s, locKind, lifeState))
	}
	stats, err := store.CommitFileBatch(ctx, batch)
	if err != nil {
		return false, stats, nil, err
	}
	cp := batch.File
	cp.FileID = prev.FileID
	return false, stats, &cp, nil
}

func projectSession(s sessioninput.Session, locKind, lifeState string) SessionInput {
	si := SessionInput{
		SessionUID: s.Format + ":" + s.ID, Agent: s.Format, NativeSessionID: s.ID, OriginKind: s.OriginKind,
		Title: s.Title, ProjectName: s.ProjectName, CWD: CanonicalCWD(s.CWD), GitBranch: s.GitBranch,
		PrimaryModel: s.PrimaryModel, Refs: s.Refs, Status: cmp.Or(sessionStatusMap[s.Status], lifeState), WithdrawnUIDs: s.Withdrawn,
	}
	if len(s.Parents) > 0 {
		si.ParentSessionUID, si.ParentRelation = s.Format+":"+s.Parents[0].SessionID, s.Parents[0].Relation
	}
	lineStart := 0
	for idx, rec := range s.Records {
		if rec.LineNo != s.Records[lineStart].LineNo {
			lineStart = idx
		}
		var locMap map[string]any
		if rec.ByteOffset > 0 || rec.ByteLen > 0 || rec.LineNo > 0 {
			locMap = map[string]any{}
			if rec.ByteOffset > 0 || rec.ByteLen > 0 {
				locMap["byteOffset"], locMap["byteLen"] = rec.ByteOffset, rec.ByteLen
			}
			if rec.LineNo > 0 {
				locMap["lineNo"] = rec.LineNo
				sharedLine := idx > lineStart || idx+1 < len(s.Records) && s.Records[idx+1].LineNo == rec.LineNo
				if sharedLine && locKind == "jsonl_offset" && strings.HasPrefix(rec.NativeMsgID, "ordinal-") {
					locMap["lineRecord"] = idx - lineStart + 1
				}
			}
		}
		si.Messages = append(si.Messages, MessageInput{
			MessageUID: rec.Locator, Ordinal: idx + 1, NativeMsgID: cmp.Or(rec.NativeMsgID, rec.ID),
			Role: rec.Role, TurnKind: rec.TurnKind, CreatedAt: rec.EventAt, DialogueText: rec.Content,
			LocatorKind: locKind, SourceLocator: encodeLocatorJSON(locMap),
		})
	}
	return si
}

func ExportSessions(ctx context.Context, format string, paths []string) ([]SessionInput, error) {
	result, err := sessioninput.ReadPathsWithOptions(ctx, format, paths, sessioninput.ReadOptions{FinalRepliesOnly: true, NoSplit: true})
	if err != nil {
		return nil, err
	}
	return projectExport(result)
}

func projectExport(result sessioninput.Result) ([]SessionInput, error) {
	if len(result.Diagnostics) != 0 {
		return nil, errors.New("incomplete session snapshot")
	}
	sessions := make([]SessionInput, 0, len(result.Sessions))
	for _, s := range result.Sessions {
		kind := "opaque"
		if len(s.Artifacts) > 0 {
			kind = cmp.Or(locatorKindMap[classifyFormatKind(s.Artifacts[0])], "opaque")
		}
		sessions = append(sessions, projectSession(s, kind, "active"))
	}
	return sessions, nil
}

func classifyFormatKind(path string) string {
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, ".zst") || strings.HasSuffix(lower, ".zstd"):
		return "zst"
	case strings.HasSuffix(lower, ".zip"):
		return "zip"
	case strings.HasSuffix(lower, ".db") || strings.HasSuffix(lower, ".sqlite") || strings.HasSuffix(lower, ".sqlite3") || strings.HasSuffix(lower, ".vscdb"):
		return "sqlite"
	case strings.HasSuffix(lower, ".jsonl") || strings.HasSuffix(lower, ".ndjson") || strings.Contains(filepath.Base(lower), ".jsonl."):
		return "jsonl"
	case strings.HasSuffix(lower, ".json") || strings.HasSuffix(lower, ".chat"):
		return "json"
	case strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".txt") || strings.HasSuffix(lower, ".html"):
		return "text"
	default:
		return "opaque"
	}
}

func computeSQLiteWatermark(path string, size, mtimeNS int64) string {
	var walSize, walMtime int64
	if wi, err := os.Stat(path + "-wal"); err == nil {
		walSize, walMtime = wi.Size(), wi.ModTime().UnixNano()
	}
	return fmt.Sprintf("%d:%d:%d:%d", size, mtimeNS, walSize, walMtime)
}

func findMissingTrackedFiles(checkpoints map[string]FileCheckpoint, sources []SourceRoot, candidates []candidateFile) []int64 {
	livePaths := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		livePaths[c.path] = true
	}
	var rootPrefixes []string
	for _, src := range sources {
		for _, r := range src.Roots {
			if abs, err := filepath.Abs(r); err == nil {
				if canon := CanonicalCWD(abs); canon != "" {
					abs = canon
				}
				if _, rerr := os.Stat(abs); rerr == nil {
					rootPrefixes = append(rootPrefixes, filepath.Clean(abs))
				}
			}
		}
	}
	if len(rootPrefixes) == 0 {
		return nil
	}
	var missing []int64
	for p, cp := range checkpoints {
		if cp.LifecycleState == "missing" || livePaths[p] {
			continue
		}
		cleanP := filepath.Clean(p)
		if slices.ContainsFunc(rootPrefixes, func(rp string) bool {
			return cleanP == rp || strings.HasPrefix(cleanP, rp+string(filepath.Separator))
		}) {
			if _, err := os.Stat(p); os.IsNotExist(err) {
				missing = append(missing, cp.FileID)
			}
		}
	}
	return missing
}
