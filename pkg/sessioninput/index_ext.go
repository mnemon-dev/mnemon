package sessioninput

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mnemon-dev/mnemon/pkg/internal/fileidentity"
)

const defaultMaxIndexMessageBytes = 2 << 20

type ReadOptions struct {
	FinalRepliesOnly bool
	SelectedRollouts *RolloutSet
	NoSplit          bool

	MaxMessageBytes int
}

type OffsetReadResult struct {
	Result           Result
	NewOffset        int64
	LineCount        int
	TailAnchorDigest string
	FellBackFull     bool
}

type SQLiteSnapshot struct {
	Path      string
	Immutable bool
	Check     func() error
	Close     func()
}

func FormatByID(id string) (Format, bool) {
	f, ok := registry[id]
	if !ok {
		return Format{}, false
	}
	f.Roots = slices.Clone(f.Roots)
	f.Files = slices.Clone(f.Files)
	return f, true
}

func ParserVersion(id, kind string) int {
	if _, known := registry[id]; known {
		return 3
	}
	return 1
}

func IndexedMessageText(text string) string {
	return maskSensitive(strings.ReplaceAll(text, "\x00", "\ufffd"))
}

func MatchesFile(formatID, slashPath string) bool {
	f, ok := registry[formatID]
	if !ok {
		return false
	}
	return f.matches(filepath.ToSlash(slashPath))
}

func OpenSQLiteReadOnly(path string) (SQLiteSnapshot, error) {
	in, err := openSQLiteInput(path)
	if err != nil {
		return SQLiteSnapshot{}, err
	}
	return SQLiteSnapshot{
		Path:      in.path,
		Immutable: in.immutable,
		Check:     in.check,
		Close:     in.close,
	}, nil
}

func ReadPathsWithOptions(ctx context.Context, format string, targets []string, opts ReadOptions) (Result, error) {
	s, err := scanInputs(ctx, format, targets, false, opts.SelectedRollouts)
	if err != nil {
		return Result{}, err
	}
	if s.files == 0 {
		return Result{}, errors.New("no matching session artifacts in selected path")
	}
	out := Result{Files: s.files, Diagnostics: s.diagnostics, Sessions: []Session{}}
	for _, t := range s.streams {
		if t.represented() {
			out.Sessions = append(out.Sessions, t.sessionWithOptions(format, s.path, opts))
		}
	}
	slices.SortFunc(out.Sessions, func(a, b Session) int { return strings.Compare(a.SourceID, b.SourceID) })
	return out, nil
}

func (s *scan) pendingOnly() bool {
	pending := false
	for _, t := range s.streams {
		if len(t.messages) != 0 || len(t.withdrawn) != 0 {
			return false
		}
		pending = pending || len(t.pending) > 0
	}
	return pending && len(s.diagnostics) == 0
}

func ReadFromOffset(ctx context.Context, format, path string, startOffset int64, prevLines int, opts ReadOptions) (OffsetReadResult, error) {
	f, ok := registry[format]
	if !ok {
		return OffsetReadResult{}, fmt.Errorf("unknown session format %q", format)
	}
	info, err := os.Stat(path)
	if err != nil {
		return OffsetReadResult{}, err
	}
	size := info.Size()
	tailDigest, _ := computeTailAnchor(path, size)
	ext := strings.ToLower(filepath.Ext(path))
	isPlainLines := ext == ".jsonl" || ext == ".ndjson"
	if clawFormat(format) {
		if _, ok := clawFile(filepath.Base(path)); ok && ext != ".zst" && ext != ".zstd" {
			isPlainLines = true
		}
	}

	canTail := isPlainLines && startOffset > 0 && startOffset <= size
	if canTail && startOffset == size {
		return OffsetReadResult{
			Result:           Result{Files: 1, Sessions: []Session{}},
			NewOffset:        size,
			LineCount:        prevLines,
			TailAnchorDigest: tailDigest,
			FellBackFull:     false,
		}, nil
	}

	if canTail {

		fh, err := os.Open(path)
		if err == nil {
			deltaLen := size - startOffset
			if deltaLen > 0 && deltaLen <= maxSnapshotBytes {
				if _, seekErr := fh.Seek(startOffset, io.SeekStart); seekErr == nil {
					deltaBytes, readErr := io.ReadAll(io.LimitReader(fh, deltaLen))
					_ = fh.Close()
					if readErr == nil {
						lastNL := bytes.LastIndexByte(deltaBytes, '\n')
						if lastNL < 0 {
							prevDigest, _ := computeTailAnchor(path, startOffset)
							return OffsetReadResult{
								Result:           Result{Files: 1, Sessions: []Session{}},
								NewOffset:        startOffset,
								LineCount:        prevLines,
								TailAnchorDigest: prevDigest,
								FellBackFull:     false,
							}, nil
						}
						completeDelta := deltaBytes[:lastNL+1]
						safeEndOffset := startOffset + int64(len(completeDelta))
						if !deltaRequiresFullReparse(format, completeDelta) {
							sc := &scan{
								ctx:     ctx,
								format:  f,
								path:    path,
								streams: map[string]*transcript{},
								files:   1,
							}

							sc.prepareInputs(opts.SelectedRollouts)
							seededLR := seedHeader(sc, path)
							if err := sc.linesFromOffset(bytes.NewReader(completeDelta), startOffset, prevLines, seededLR); err == nil {
								if sc.pendingOnly() {
									anchor, err := computeTailAnchor(path, startOffset)
									return OffsetReadResult{Result: Result{Files: 1, Sessions: []Session{}}, NewOffset: startOffset, LineCount: prevLines, TailAnchorDigest: anchor}, err
								}
								hasPendingOrSynthetic := false
								out := Result{Files: 1, Diagnostics: sc.diagnostics, Sessions: []Session{}}
								if len(sc.diagnostics) > 0 {
									hasPendingOrSynthetic = true
								}
								for _, t := range sc.streams {
									if len(t.pending) > 0 {
										hasPendingOrSynthetic = true
										break
									}
									if t.represented() {
										sess := t.sessionWithOptions(format, path, opts)
										if opts.FinalRepliesOnly && len(sess.Records) > 0 && sess.Records[0].Role == "assistant" {
											hasPendingOrSynthetic = true
											break
										}
										for _, rec := range sess.Records {
											if strings.HasPrefix(rec.NativeMsgID, "ordinal-") || strings.HasPrefix(rec.ID, "ordinal-") {
												hasPendingOrSynthetic = true
												break
											}
										}
										if hasPendingOrSynthetic {
											break
										}
										out.Sessions = append(out.Sessions, sess)
									}
								}
								if !hasPendingOrSynthetic {
									slices.SortFunc(out.Sessions, func(a, b Session) int { return strings.Compare(a.SourceID, b.SourceID) })
									safeDigest, _ := computeTailAnchor(path, safeEndOffset)
									return OffsetReadResult{
										Result:           out,
										NewOffset:        safeEndOffset,
										LineCount:        prevLines + bytes.Count(completeDelta, []byte{'\n'}),
										TailAnchorDigest: safeDigest,
										FellBackFull:     false,
									}, nil
								}
							}
						}
					}
				} else {
					_ = fh.Close()
				}
			} else {
				_ = fh.Close()
			}
		}
	}

	res, err := ReadPathsWithOptions(ctx, format, []string{path}, opts)
	if err != nil {
		return OffsetReadResult{}, err
	}
	safeOffset := size
	lineCount := prevLines
	if isPlainLines {
		safeOffset = LastCompleteLineOffset(path, size)
		if slices.ContainsFunc(res.Sessions, func(s Session) bool { return s.Pending > 0 }) {
			safeOffset = 0
		}
		lineCount = countFileLinesUpTo(path, safeOffset)
		tailDigest, _ = computeTailAnchor(path, safeOffset)
	}
	return OffsetReadResult{
		Result:           res,
		NewOffset:        safeOffset,
		LineCount:        lineCount,
		TailAnchorDigest: tailDigest,
		FellBackFull:     true,
	}, nil
}

func LastCompleteLineOffset(path string, maxOffset int64) int64 {
	if maxOffset <= 0 {
		return 0
	}
	fh, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer fh.Close()
	const chunkSize = 4096
	buf := make([]byte, chunkSize)
	pos := maxOffset
	for pos > 0 {
		readStart := pos - chunkSize
		if readStart < 0 {
			readStart = 0
		}
		n, err := fh.ReadAt(buf[:pos-readStart], readStart)
		if n > 0 {
			if idx := bytes.LastIndexByte(buf[:n], '\n'); idx >= 0 {
				return readStart + int64(idx) + 1
			}
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0
		}
		pos = readStart
	}
	return 0
}

func countFileLinesUpTo(path string, limit int64) int {
	if limit <= 0 {
		return 0
	}
	fh, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer fh.Close()
	r := io.LimitReader(fh, limit)
	buf := make([]byte, 32*1024)
	count := 0
	for {
		n, err := r.Read(buf)
		if n > 0 {
			count += bytes.Count(buf[:n], []byte{'\n'})
		}
		if err != nil {
			break
		}
	}
	return count
}

func deltaRequiresFullReparse(format string, delta []byte) bool {

	for _, marker := range [][]byte{
		[]byte(`"surfaceOp"`),
		[]byte(`"session_rolled_back"`),
		[]byte(`"UserMessagesDroppedFromHistory"`),
		[]byte(`"UserMessagesFailedInHistory"`),
		[]byte(`"type":"leaf"`),
		[]byte(`"type": "leaf"`),
		[]byte(`"parentUuid"`),
		[]byte(`"parentId"`),
		[]byte(`"parent_id"`),
	} {
		if bytes.Contains(delta, marker) {
			return true
		}
	}

	switch format {
	case "deepseek-harness", "vscode-copilot", "positron", "claude", "openclaude", "pi", "omp", "omo":
		return true
	}
	return false
}

func seedHeader(sc *scan, path string) *lineReader {
	fh, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer fh.Close()
	br := bufio.NewReaderSize(fh, 32768)
	line, err := readLineBounded(br, 1<<20)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	v, err := decode(bytes.TrimSpace(line))
	if err != nil {
		return nil
	}
	o := object(v)
	if o == nil {
		return nil
	}
	lr := &lineReader{s: sc}
	if err := lr.prepare(); err != nil {
		return nil
	}
	_ = lr.accept(o)
	lr.tree, lr.rolloutItems, lr.surface = nil, nil, nil
	if lr.t != nil {
		harvestMetadata(lr.t, o)
		lr.t.messages = nil
		lr.t.pending = nil
		lr.t.positions = nil
	}
	return lr
}

func computeTailAnchor(path string, size int64) (string, error) {
	if size <= 0 {
		return "", nil
	}
	fh, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	start := size - 512
	if start < 0 {
		start = 0
	}
	if _, err := fh.Seek(start, io.SeekStart); err != nil {
		return "", err
	}
	buf := make([]byte, size-start)
	n, err := io.ReadFull(fh, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	sum := sha256.Sum256(buf[:n])
	return hex.EncodeToString(sum[:16]), nil
}

func TailAnchorDigest(path string, offset int64) (string, error) {
	return computeTailAnchor(path, offset)
}

func countFileLines(path string) int {
	fh, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer fh.Close()
	buf := make([]byte, 32*1024)
	count := 0
	for {
		n, err := fh.Read(buf)
		count += bytes.Count(buf[:n], []byte{'\n'})
		if err != nil {
			break
		}
	}
	return count
}

func readLineBounded(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var out []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(out)+len(chunk) > maxBytes {
			return nil, fmt.Errorf("line exceeds %d bytes", maxBytes)
		}
		out = append(out, chunk...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return out, err
		}
	}
}

func summarizeTitle(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	runes := []rune(s)
	if len(runes) > 80 {
		return strings.TrimSpace(string(runes[:80]))
	}
	return s
}

func (t *transcript) addRef(ref string) {
	ref = strings.TrimSpace(ref)
	if ref == "" || len(ref) > 260 || strings.ContainsAny(ref, "\r\n\x00") {
		return
	}
	if len(t.refs) >= 256 {
		return
	}
	if t.refSet == nil {
		t.refSet = map[string]bool{}
	}
	if t.refSet[ref] {
		return
	}
	t.refSet[ref] = true
	t.refs = append(t.refs, ref)
}

func harvestMetadata(t *transcript, o obj) {
	if t == nil || o == nil {
		return
	}
	if t.cwd == "" {
		if c := str(o, "cwd", "payload.cwd", "data.cwd", "session.cwd", "working_directory", "workingDirectory", "workspace", "projectPath", "metadata.cwd"); c != "" {
			t.cwd = fileidentity.CleanWorkspace(c)
		}
	}
	if t.projectName == "" {
		if p := str(o, "projectName", "project_name", "payload.projectName", "payload.project_name"); p != "" {
			t.projectName = p
		}
	}
	if t.gitBranch == "" {
		if b := str(o, "gitBranch", "git_branch", "payload.git.branch", "git.branch", "payload.git_branch", "data.gitBranch"); b != "" {
			t.gitBranch = b
		}
	}
	if t.primaryModel == "" {
		if m := str(o, "message.model", "model", "payload.model", "data.model", "model_name", "payload.info.model"); m != "" {
			t.primaryModel = m
		}
	}
	if t.title == "" {
		if ttl := str(o, "title", "summary", "session_title", "payload.title", "data.title"); ttl != "" {
			t.title = summarizeTitle(ttl)
		}
	}

	harvestToolRefs(t, o)
}

func harvestToolRefs(t *transcript, o obj) {

	if msg := object(o["message"]); msg != nil {
		for _, part := range list(msg["content"]) {
			po := object(part)
			if po == nil {
				continue
			}
			pt := str(po, "type")
			if pt == "tool_use" || pt == "tool-call" || pt == "toolCall" {
				extractInputRefs(t, object(po["input"]))
				extractInputRefs(t, object(po["arguments"]))
			}
		}
		for _, tc := range list(msg["tool_calls"]) {
			tco := object(tc)
			if tco != nil {
				extractInputRefs(t, object(field(tco, "function.arguments")))
				extractInputRefs(t, object(tco["input"]))
			}
		}
	}

	if p := object(o["payload"]); p != nil {
		pt := str(p, "type")
		if pt == "function_call" || pt == "custom_tool_call" {
			if rawArgs := str(p, "arguments", "input"); rawArgs != "" && strings.HasPrefix(strings.TrimSpace(rawArgs), "{") {
				if v, err := decode([]byte(rawArgs)); err == nil {
					extractInputRefs(t, object(v))
				}
			}
		}
	}
}

func extractInputRefs(t *transcript, in obj) {
	if in == nil {
		return
	}
	for _, k := range []string{"file_path", "path", "target_file", "TargetFile", "AbsolutePath", "filePath", "filename", "directory", "cwd", "commit", "sha"} {
		if v := str(in, k); v != "" {
			t.addRef(maskSensitive(v))
		}
	}
	for _, k := range []string{"paths", "files"} {
		for _, item := range list(in[k]) {
			if s := stringValue(item); s != "" {
				t.addRef(maskSensitive(s))
			}
		}
	}
}
