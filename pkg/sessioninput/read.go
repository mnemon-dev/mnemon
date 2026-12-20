package sessioninput

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

const maxRecordBytes = 64 << 20
const maxSnapshotBytes = 256 << 20

type Diagnostic struct {
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}
type Result struct {
	Diagnostics []Diagnostic `json:"diagnostics,omitempty"`
	Files       int          `json:"files"`
	Sessions    []Session    `json:"sessions"`
}
type scan struct {
	selected     map[string]bool
	auxiliary    map[string]bool
	spawnParents map[string]string
	inventory    bool
	inputs       []inputFile
	rollouts     *rolloutIndex
	diagnostics  []Diagnostic
	ctx          context.Context
	format       Format
	member       string
	root         string
	path         string
	streams      map[string]*transcript
	files        int
	curOffset    int64
	curLen       int
	curLine      int
}

func (s *scan) stream(id string) *transcript {
	artifact := filepath.ToSlash(s.path)
	if s.member != "" {
		artifact += "!/" + s.member
	}
	if id == "" {
		id = "file-" + digest(artifact)
	}
	t := s.streams[id]
	if t == nil {
		t = &transcript{id: id, inventory: s.inventory}
		t.artifacts = map[string]bool{}
		s.streams[id] = t
	}
	if t.lastArtifact != artifact && t.lastArtifact != "" && (clawFormat(s.format.ID) || s.format.Family == "rollout" || s.format.ID == "claude") {
		// A second physical copy cannot finish an open turn in the first.
		t.pending = nil
		t.explicit = false
		t.seq = 0
	}
	t.lastArtifact = artifact
	t.artifacts[artifact] = true
	return t
}
func (s *scan) folder(level int) string {
	path := s.path
	for range level {
		path = filepath.Dir(path)
	}
	return filepath.Base(path)
}
func (s *scan) folderKey(level int) string {
	path := s.path
	for range level {
		path = filepath.Dir(path)
	}
	return "folder-" + digest(filepath.ToSlash(path))
}

// Read visits only the supplied path and never follows a symlink discovered in it.
func Read(ctx context.Context, format, target string) (Result, error) {
	return ReadPaths(ctx, format, []string{target})
}

func ReadPaths(ctx context.Context, format string, targets []string) (Result, error) {
	s, err := scanInputs(ctx, format, targets, false, nil)
	if err != nil {
		return Result{}, err
	}
	if s.files == 0 {
		return Result{}, errors.New("no matching session artifacts in selected path")
	}
	out := Result{Files: s.files, Diagnostics: s.diagnostics, Sessions: []Session{}}
	for _, t := range s.streams {
		if t.represented() {
			out.Sessions = append(out.Sessions, t.session(format, s.path))
		}
	}
	slices.SortFunc(out.Sessions, func(a, b Session) int { return strings.Compare(a.SourceID, b.SourceID) })
	return out, nil
}

type jsonSlotReader struct {
	b        []byte
	s        string
	useStr   bool
	pos      int
	totalFed int64
}

func (r *jsonSlotReader) length() int {
	if r.useStr {
		return len(r.s)
	}
	return len(r.b)
}

func (r *jsonSlotReader) Read(p []byte) (int, error) {
	n := r.length()
	if r.pos < n {
		var copied int
		if r.useStr {
			copied = copy(p, r.s[r.pos:])
		} else {
			copied = copy(p, r.b[r.pos:])
		}
		r.pos += copied
		r.totalFed += int64(copied)
		if copied < len(p) && r.pos == n {
			p[copied] = '\n'
			r.pos++
			r.totalFed++
			copied++
		}
		return copied, nil
	}
	if r.pos == n {
		if len(p) == 0 {
			return 0, nil
		}
		p[0] = '\n'
		r.pos++
		r.totalFed++
		return 1, nil
	}
	return 0, io.EOF
}

type pooledJSONDecoder struct {
	slot jsonSlotReader
	dec  *json.Decoder
}

var jsonDecoderPool = sync.Pool{
	New: func() any {
		p := &pooledJSONDecoder{}
		p.dec = json.NewDecoder(&p.slot)
		p.dec.UseNumber()
		return p
	},
}

var lineReaderBufPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, 65536)
	},
}

func isOnlyJSONSpaceBytes(b []byte) bool {
	for _, c := range b {
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return false
		}
	}
	return true
}

func isOnlyJSONSpaceString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return false
		}
	}
	return true
}

func decode(b []byte) (any, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("invalid UTF-8")
	}
	p := jsonDecoderPool.Get().(*pooledJSONDecoder)
	p.slot.b = b
	p.slot.s = ""
	p.slot.useStr = false
	p.slot.pos = 0
	startOffset := p.slot.totalFed
	var v any
	err := p.dec.Decode(&v)
	p.slot.b = nil
	if err != nil {
		return nil, err
	}
	consumed := p.dec.InputOffset() - startOffset
	n := int64(len(b))
	if consumed < 0 {
		return nil, errors.New("invalid JSON offset")
	}
	if consumed < n && !isOnlyJSONSpaceBytes(b[consumed:]) {
		return nil, errors.New("trailing JSON data")
	}
	if p.slot.pos == len(b)+1 && len(b) <= 256<<10 && p.slot.totalFed < 1<<60 {
		jsonDecoderPool.Put(p)
	}
	return v, nil
}

func decodeString(s string) (any, error) {
	if !utf8.ValidString(s) {
		return nil, errors.New("invalid UTF-8")
	}
	p := jsonDecoderPool.Get().(*pooledJSONDecoder)
	p.slot.b = nil
	p.slot.s = s
	p.slot.useStr = true
	p.slot.pos = 0
	startOffset := p.slot.totalFed
	var v any
	err := p.dec.Decode(&v)
	p.slot.s = ""
	if err != nil {
		return nil, err
	}
	consumed := p.dec.InputOffset() - startOffset
	n := int64(len(s))
	if consumed < 0 {
		return nil, errors.New("invalid JSON offset")
	}
	if consumed < n && !isOnlyJSONSpaceString(s[consumed:]) {
		return nil, errors.New("trailing JSON data")
	}
	if p.slot.pos == len(s)+1 && len(s) <= 256<<10 && p.slot.totalFed < 1<<60 {
		jsonDecoderPool.Put(p)
	}
	return v, nil
}
func bounded(r io.Reader, maxBytes int) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, int64(maxBytes)+1))
	if len(b) > maxBytes {
		return nil, fmt.Errorf("snapshot exceeds %d bytes", maxBytes)
	}
	return b, err
}
func jsonFile(path string) (any, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := bounded(f, maxSnapshotBytes)
	if err != nil {
		return nil, err
	}
	return decode(data)
}
func (s *scan) file() error {
	if s.format.ID == "vibe" && filepath.Base(s.path) == "CURRENT" {
		return s.vibeUnified()
	}
	name := strings.ToLower(filepath.Base(s.path))
	ext := filepath.Ext(name)
	if ext == ".db" || ext == ".sqlite" || ext == ".sqlite3" || ext == ".vscdb" {
		return s.database()
	}
	if ext == ".pb" && (s.format.ID == "antigravity" || s.format.ID == "antigravity-cli") {
		id := strings.TrimSuffix(filepath.Base(s.path), ".pb")
		if s.folder(1) == "implicit" {
			id = "implicit-" + id
		}
		t := s.stream(id)
		t.identified = true
		t.opaque = true
		return nil
	}
	if ext == ".zip" {
		return s.archive()
	}
	return withTranscriptReader(s.path, func(r io.Reader, name string) error {
		ext := filepath.Ext(name)
		if clawFormat(s.format.ID) {
			if _, ok := clawFile(name); ok {
				ext = ".jsonl"
			}
		}
		if ext == ".md" || ext == ".txt" || ext == ".html" {
			b, err := bounded(r, maxSnapshotBytes)
			if err != nil {
				return err
			}
			return s.textFile(ext, b)
		}
		if ext == ".jsonl" || ext == ".ndjson" {
			return s.lines(r)
		}
		b, err := bounded(r, maxSnapshotBytes)
		if err != nil {
			return err
		}
		v, err := decode(b)
		if err != nil {
			return err
		}
		return s.snapshot(v)
	})
}
func withTranscriptReader(path string, fn func(io.Reader, string) error) error {
	name := filepath.Base(path)
	ext := filepath.Ext(name)
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if ext == ".zst" || ext == ".zstd" {
		z, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(256<<20))
		if err != nil {
			return err
		}
		defer z.Close()
		r = z
		name = strings.TrimSuffix(name, ext)
	}
	return fn(r, name)
}
func (s *scan) lines(r io.Reader) error {
	return s.linesFromOffset(r, 0, 0, nil)
}

func (s *scan) linesFromOffset(r io.Reader, baseOffset int64, baseLine int, seeded *lineReader) error {
	br := lineReaderBufPool.Get().(*bufio.Reader)
	br.Reset(r)
	defer func() {
		br.Reset(nil)
		lineReaderBufPool.Put(br)
	}()
	var state lineReader
	if seeded != nil {
		state = *seeded
	} else {
		state = lineReader{s: s}
		if err := state.prepare(); err != nil {
			return err
		}
	}
	n := baseLine
	offset := baseOffset
	var longLine []byte
	for {
		chunk, readErr := br.ReadSlice('\n')
		var lineBytes []byte
		if errors.Is(readErr, bufio.ErrBufferFull) {
			if len(chunk) > maxRecordBytes {
				return fmt.Errorf("line exceeds %d bytes", maxRecordBytes)
			}
			longLine = append(longLine[:0], chunk...)
			for errors.Is(readErr, bufio.ErrBufferFull) {
				chunk, readErr = br.ReadSlice('\n')
				if len(longLine)+len(chunk) > maxRecordBytes {
					return fmt.Errorf("line exceeds %d bytes", maxRecordBytes)
				}
				longLine = append(longLine, chunk...)
			}
			lineBytes = longLine
		} else {
			if len(chunk) > maxRecordBytes {
				return fmt.Errorf("line exceeds %d bytes", maxRecordBytes)
			}
			lineBytes = chunk
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		if len(lineBytes) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		lineOffset := offset
		lineLen := len(lineBytes)
		offset += int64(lineLen)
		n++
		if err := s.ctx.Err(); err != nil {
			return err
		}
		b := bytes.TrimSpace(lineBytes)
		if len(b) == 0 {
			if errors.Is(readErr, io.EOF) {
				break
			}
			continue
		}
		v, err := decode(b)
		if err != nil {
			s.diagnostics = append(s.diagnostics, Diagnostic{s.path, n, "malformed JSON; showing only the verified prefix"})
			break
		}
		o := object(v)
		if o == nil {
			return fmt.Errorf("expected object at line %d", n)
		}
		s.curOffset, s.curLen, s.curLine = lineOffset, lineLen, n
		if state.t != nil {
			state.t.curByteOffset, state.t.curByteLen, state.t.curLineNo = lineOffset, lineLen, n
		}
		if err = state.accept(o); err != nil {
			return fmt.Errorf("line %d: %w", n, err)
		}
		if state.t != nil {
			harvestMetadata(state.t, o)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	return state.finish()
}
