package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/pkg/internal/fileidentity"
	"github.com/mnemon-dev/mnemon/pkg/sessioninput"
)

type ResolveRequest struct {
	MessageUID     string `json:"messageUid"`
	StartByte      int    `json:"startByte,omitempty"`
	EndByte        int    `json:"endByte,omitempty"`
	ExpectedSHA256 string `json:"expectedSha256,omitempty"`
	ContextLines   int    `json:"contextLines,omitempty"`
}

type ContextMessage struct {
	MessageUID string `json:"messageUid"`
	Ordinal    int    `json:"ordinal"`
	Role       string `json:"role"`
	CreatedAt  string `json:"createdAt,omitempty"`
	Text       string `json:"text"`
}

type ResolveResult struct {
	SchemaVersion int              `json:"schemaVersion"`
	MessageUID    string           `json:"messageUid"`
	SourceKind    string           `json:"sourceKind,omitempty"`
	StoreID       string           `json:"storeId,omitempty"`
	DeviceID      string           `json:"deviceId,omitempty"`
	SessionUID    string           `json:"sessionUid,omitempty"`
	Agent         string           `json:"agent,omitempty"`
	CWD           string           `json:"cwd,omitempty"`
	Role          string           `json:"role,omitempty"`
	HeadingPath   string           `json:"headingPath,omitempty"`
	StartLine     int              `json:"startLine,omitempty"`
	EndLine       int              `json:"endLine,omitempty"`
	CreatedAt     string           `json:"createdAt,omitempty"`
	SourcePath    string           `json:"sourcePath,omitempty"`
	URI           string           `json:"uri,omitempty"`
	MIME          string           `json:"mime,omitempty"`
	Anchor        string           `json:"anchor,omitempty"`
	Title         string           `json:"title,omitempty"`
	LocatorKind   string           `json:"locatorKind,omitempty"`
	SourceLocator map[string]any   `json:"sourceLocator,omitempty"`
	Quote         string           `json:"quote,omitempty"`
	FullText      string           `json:"fullText,omitempty"`
	StartByte     int              `json:"startByte,omitempty"`
	EndByte       int              `json:"endByte,omitempty"`
	ByteLen       int              `json:"byteLen,omitempty"`
	ContentSHA256 string           `json:"contentSha256,omitempty"`
	Status        string           `json:"status"`
	HashVerified  bool             `json:"hashVerified"`
	RawSourceLine string           `json:"rawSourceLine,omitempty"`
	ContextBefore []ContextMessage `json:"contextBefore,omitempty"`
	ContextAfter  []ContextMessage `json:"contextAfter,omitempty"`
}

func (s *Store) Resolve(ctx context.Context, req ResolveRequest) (ResolveResult, error) {
	res := ResolveResult{SchemaVersion: SchemaVersion, MessageUID: req.MessageUID, Status: "missing"}
	if strings.TrimSpace(req.MessageUID) == "" {
		return res, fmt.Errorf("resolve: message_uid is required")
	}
	if strings.HasPrefix(req.MessageUID, "docsec:") {
		if docRes, ok, derr := s.resolveDocSection(ctx, req); derr != nil {
			return res, derr
		} else if ok {
			return docRes, nil
		}
	}
	var locJSON, nativeID string
	var srcPath sql.NullString
	var ord int
	err := s.db.QueryRowContext(ctx, `SELECT m.session_uid,s.agent,s.cwd,s.device_id,s.store_id,m.ordinal,m.native_msg_id,m.role,m.created_at,m.dialogue_text,m.byte_len,m.content_sha256,m.locator_kind,m.source_locator,f.path FROM idx_messages m JOIN idx_sessions s ON s.session_uid=m.session_uid LEFT JOIN idx_files f ON f.file_id=m.source_file_id WHERE m.message_uid=?`, req.MessageUID).Scan(
		&res.SessionUID, &res.Agent, &res.CWD, &res.DeviceID, &res.StoreID, &ord, &nativeID, &res.Role, &res.CreatedAt, &res.FullText, &res.ByteLen, &res.ContentSHA256, &res.LocatorKind, &locJSON, &srcPath)
	if err == sql.ErrNoRows {
		if !strings.HasPrefix(req.MessageUID, "docsec:") {
			if docRes, ok, derr := s.resolveDocSection(ctx, req); derr != nil {
				return res, derr
			} else if ok {
				return docRes, nil
			}
		}
		return res, nil
	}
	if err != nil {
		return res, err
	}
	res.SourceKind = "chat"
	res.SourcePath = srcPath.String
	isVirtualEdge := strings.HasPrefix(res.SourcePath, "edge://")
	if res.SourcePath != "" {
		if isVirtualEdge {
			res.URI = res.SourcePath
		} else {
			res.URI = filePathToURI(res.SourcePath)
		}
	}
	res.MIME = "application/vnd.mnemon.session"
	var locMap map[string]any
	if json.Unmarshal([]byte(locJSON), &locMap) == nil {
		res.SourceLocator = locMap
	}
	eb := req.EndByte
	if eb <= 0 || eb > len(res.FullText) {
		eb = len(res.FullText)
	}
	sb := min(max(req.StartByte, 0), eb)
	res.StartByte, res.EndByte, res.Quote = sb, eb, sliceBytesUTF8Safe(res.FullText, sb, eb)

	verified, missingFile := req.ExpectedSHA256 == "" || strings.EqualFold(req.ExpectedSHA256, res.ContentSHA256), false
	if res.LocatorKind == "jsonl_offset" && res.SourcePath != "" && !isVirtualEdge && locMap != nil {
		rawLine, ok, missing := s.readCachedJSONLByteRange(res.SourcePath, locMap)
		if missing {
			verified, missingFile = false, true
		} else if ok {
			line, matches := verifyJSONLQuote(rawLine, nativeID, &res)
			res.RawSourceLine = line
			verified = verified && matches
		} else {
			verified = false
		}
	}
	res.HashVerified = verified
	switch {
	case verified:
		res.Status = "verified"
	case missingFile:
		res.Status = "missing"
	default:
		res.Status = "modified"
	}
	if req.ContextLines > 0 {
		res.ContextBefore = s.fetchNeighborContext(ctx, res.SessionUID, ord-req.ContextLines, ord-1)
		res.ContextAfter = s.fetchNeighborContext(ctx, res.SessionUID, ord+1, ord+req.ContextLines)
	}
	return res, nil
}

func (s *Store) resolveDocSection(ctx context.Context, req ResolveRequest) (ResolveResult, bool, error) {
	res := ResolveResult{SchemaVersion: SchemaVersion, MessageUID: req.MessageUID, SourceKind: "wiki_md", LocatorKind: "md_heading", Status: "missing"}
	var docID, uri, mimeType, provider, title, updatedAt, anchor, metaJSON string
	var ord int
	err := s.db.QueryRowContext(ctx, `SELECT d.doc_id,d.store_id,d.device_id,d.path,d.uri,d.mime,d.provider,d.workspace_key,d.title,d.updated_at,sec.ordinal,sec.heading_path,sec.start_line,sec.end_line,sec.anchor,sec.meta_json,sec.content_text,sec.content_sha256
		FROM idx_doc_sections sec JOIN idx_docs d ON d.doc_id=sec.doc_id WHERE sec.section_uid=?`, req.MessageUID).Scan(
		&docID, &res.StoreID, &res.DeviceID, &res.SourcePath, &uri, &mimeType, &provider, &res.CWD, &title, &updatedAt, &ord, &res.HeadingPath, &res.StartLine, &res.EndLine, &anchor, &metaJSON, &res.FullText, &res.ContentSHA256)
	if err == sql.ErrNoRows {
		return res, false, nil
	}
	if err != nil {
		return res, false, nil
	}
	res.SessionUID = docID
	res.URI = uri
	if res.URI == "" && res.SourcePath != "" {
		res.URI = filePathToURI(res.SourcePath)
	}
	res.MIME = mimeType
	if res.MIME == "" {
		res.MIME = detectLocalMIME(res.SourcePath)
	}
	res.Title = title
	res.Anchor = anchor
	res.Agent = provider
	if res.Agent == "" {
		res.Agent = "markdown"
		if res.MIME == "application/pdf" {
			res.Agent = "PDF"
		} else if strings.HasPrefix(res.MIME, "image/") {
			res.Agent = "Image"
		} else if res.MIME == "application/vnd.sqlite3" {
			res.Agent = "SQLite"
		}
	}
	switch {
	case res.MIME == "application/pdf":
		res.SourceKind, res.LocatorKind = "local_pdf", "pdf_page"
	case strings.HasPrefix(res.MIME, "image/"):
		res.SourceKind, res.LocatorKind = "local_image", "image_ocr"
	case res.MIME == "application/vnd.sqlite3":
		res.SourceKind, res.LocatorKind = "ext_sqlite", "sqlite_row"
	default:
		res.SourceKind, res.LocatorKind = "wiki_md", "md_heading"
	}
	res.Role = "document"
	res.CreatedAt = updatedAt
	res.ByteLen = len(res.FullText)
	res.SourceLocator = map[string]any{"docId": docID, "title": title, "uri": res.URI, "mime": res.MIME, "anchor": res.Anchor, "headingPath": res.HeadingPath, "startLine": res.StartLine, "endLine": res.EndLine}
	if metaJSON != "" && metaJSON != "{}" {
		var m map[string]any
		if json.Unmarshal([]byte(metaJSON), &m) == nil {
			res.SourceLocator["meta"] = m
		}
	}
	eb := req.EndByte
	if eb <= 0 || eb > len(res.FullText) {
		eb = len(res.FullText)
	}
	sb := min(max(req.StartByte, 0), eb)
	res.StartByte, res.EndByte, res.Quote = sb, eb, sliceBytesUTF8Safe(res.FullText, sb, eb)

	verified := req.ExpectedSHA256 == "" || strings.EqualFold(req.ExpectedSHA256, res.ContentSHA256)
	if res.SourcePath != "" {
		if res.MIME == "text/markdown" || res.MIME == "text/plain" {
			lines, missing, rerr := s.readCachedDocLines(res.SourcePath)
			if rerr != nil {
				if missing {
					res.Status = "missing"
					res.HashVerified = false
					return res, true, nil
				}
				verified = false
			} else {
				if res.StartLine >= 1 && res.StartLine <= len(lines) {
					end := min(max(res.EndLine, res.StartLine), len(lines))
					slice := strings.TrimSpace(strings.Join(lines[res.StartLine-1:end], "\n"))
					res.RawSourceLine = slice
					verified = verified && strings.EqualFold(ContentSHA256(slice), res.ContentSHA256)
				} else {
					verified = false
				}
			}
		} else {
			if _, serr := os.Stat(res.SourcePath); os.IsNotExist(serr) {
				res.Status = "missing"
				res.HashVerified = false
				return res, true, nil
			}
		}
	}
	res.HashVerified = verified
	if verified {
		res.Status = "verified"
	} else {
		res.Status = "modified"
	}
	if req.ContextLines > 0 && ord > 0 {
		res.ContextBefore = s.fetchNeighborDocSections(ctx, docID, ord-req.ContextLines, ord-1)
		res.ContextAfter = s.fetchNeighborDocSections(ctx, docID, ord+1, ord+req.ContextLines)
	}
	return res, true, nil
}

func (s *Store) fetchNeighborDocSections(ctx context.Context, docID string, fromOrd, toOrd int) []ContextMessage {
	if toOrd < fromOrd || toOrd <= 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT section_uid,ordinal,content_text FROM idx_doc_sections WHERE doc_id=? AND ordinal BETWEEN ? AND ? ORDER BY ordinal ASC`, docID, fromOrd, toOrd)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []ContextMessage
	for rows.Next() {
		var cm ContextMessage
		if rows.Scan(&cm.MessageUID, &cm.Ordinal, &cm.Text) == nil {
			cm.Role = "document"
			out = append(out, cm)
		}
	}
	return out
}

func (s *Store) fetchNeighborContext(ctx context.Context, sessionUID string, fromOrd, toOrd int) []ContextMessage {
	if toOrd < fromOrd || toOrd <= 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT message_uid,ordinal,role,created_at,dialogue_text FROM idx_messages WHERE session_uid=? AND ordinal BETWEEN ? AND ? ORDER BY ordinal ASC`, sessionUID, fromOrd, toOrd)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []ContextMessage
	for rows.Next() {
		var cm ContextMessage
		if rows.Scan(&cm.MessageUID, &cm.Ordinal, &cm.Role, &cm.CreatedAt, &cm.Text) == nil {
			out = append(out, cm)
		}
	}
	return out
}

func sliceBytesUTF8Safe(s string, start, end int) string {
	if start <= 0 && end >= len(s) {
		return s
	}
	for start > 0 && start < len(s) && !utf8.RuneStart(s[start]) {
		start--
	}
	for end < len(s) && !utf8.RuneStart(s[end]) {
		end++
	}
	if start >= end {
		return ""
	}
	return s[start:end]
}

func (s *Store) evictCachedFileLocked(path string) {
	if s.fileCache == nil {
		return
	}
	if cf, ok := s.fileCache[path]; ok {
		if cf.fh != nil {
			_ = cf.fh.Close()
		}
		delete(s.fileCache, path)
		for i, p := range s.fileCacheOrder {
			if p == path {
				s.fileCacheOrder = append(s.fileCacheOrder[:i], s.fileCacheOrder[i+1:]...)
				break
			}
		}
	}
}

func (s *Store) readCachedJSONLByteRange(path string, loc map[string]any) (string, bool, bool) {
	fi, statErr := os.Stat(path)
	if statErr != nil {
		s.mu.Lock()
		s.evictCachedFileLocked(path)
		s.mu.Unlock()
		return "", false, os.IsNotExist(statErr)
	}
	offVal, ok1 := loc["byteOffset"].(float64)
	lenVal, ok2 := loc["byteLen"].(float64)
	if !ok1 || !ok2 || lenVal <= 0 || lenVal > 4<<20 {
		return "", false, false
	}
	ino := fileidentity.Inode(path, fi)
	buf := make([]byte, int(lenVal))
	s.mu.Lock()
	if s.fileCache == nil {
		s.fileCache = make(map[string]cachedReadFile, 16)
	}
	cf, ok := s.fileCache[path]
	if !ok || cf.fh == nil || (ino != 0 && cf.inode != ino) {
		if ok {
			s.evictCachedFileLocked(path)
		}
		for len(s.fileCacheOrder) >= 16 {
			s.evictCachedFileLocked(s.fileCacheOrder[0])
		}
		fh, err := os.Open(path)
		if err != nil {
			s.mu.Unlock()
			return "", false, os.IsNotExist(err)
		}
		cf = cachedReadFile{inode: ino, fh: fh}
		s.fileCache[path] = cf
		s.fileCacheOrder = append(s.fileCacheOrder, path)
	}
	n, err := cf.fh.ReadAt(buf, int64(offVal))
	s.mu.Unlock()
	return strings.TrimSpace(string(buf[:n])), n > 0 && (err == nil || err == io.EOF), false
}

func (s *Store) evictCachedDocLocked(path string) {
	if s.docCache == nil {
		return
	}
	if ent, ok := s.docCache[path]; ok {
		s.docCacheBytes -= ent.byteLen
		delete(s.docCache, path)
		for i, p := range s.docCacheOrder {
			if p == path {
				s.docCacheOrder = append(s.docCacheOrder[:i], s.docCacheOrder[i+1:]...)
				break
			}
		}
	}
}

func (s *Store) readCachedDocLines(path string) ([]string, bool, error) {
	fi, serr := os.Stat(path)
	if serr != nil {
		s.mu.Lock()
		s.evictCachedDocLocked(path)
		s.mu.Unlock()
		return nil, os.IsNotExist(serr), serr
	}
	ino, sz, mt := fileidentity.Inode(path, fi), fi.Size(), fi.ModTime().UnixNano()
	s.mu.Lock()
	if ent, ok := s.docCache[path]; ok && ent.size == sz && ent.mtimeNS == mt && (ino == 0 || ent.inode == ino) {
		lines := ent.lines
		s.mu.Unlock()
		return lines, false, nil
	}
	s.mu.Unlock()

	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		s.mu.Lock()
		s.evictCachedDocLocked(path)
		s.mu.Unlock()
		return nil, os.IsNotExist(rerr), rerr
	}
	text := string(raw)
	if strings.ContainsRune(text, '\r') {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	lines := strings.Split(text, "\n")
	if len(raw) <= 2<<20 {
		s.mu.Lock()
		if s.docCache == nil {
			s.docCache = make(map[string]cachedDocLines, 16)
		}
		s.evictCachedDocLocked(path)
		for len(s.docCacheOrder) >= 16 || (s.docCacheBytes+len(raw) > 4<<20 && len(s.docCacheOrder) > 0) {
			s.evictCachedDocLocked(s.docCacheOrder[0])
		}
		s.docCache[path] = cachedDocLines{inode: ino, size: sz, mtimeNS: mt, byteLen: len(raw), lines: lines}
		s.docCacheOrder = append(s.docCacheOrder, path)
		s.docCacheBytes += len(raw)
		s.mu.Unlock()
	}
	return lines, false, nil
}

func readJSONLByteRange(path string, loc map[string]any) (string, bool) {
	offVal, ok1 := loc["byteOffset"].(float64)
	lenVal, ok2 := loc["byteLen"].(float64)
	if !ok1 || !ok2 || lenVal <= 0 || lenVal > 4<<20 {
		return "", false
	}
	fh, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer fh.Close()
	buf := make([]byte, int(lenVal))
	n, err := fh.ReadAt(buf, int64(offVal))
	return strings.TrimSpace(string(buf[:n])), n > 0 && (err == nil || err == io.EOF)
}

func verifyJSONLQuote(rawLine, nativeID string, res *ResolveResult) (string, bool) {
	quote := res.Quote
	var parsed any
	if json.Unmarshal([]byte(rawLine), &parsed) != nil {
		return "", false
	}
	var values []string
	var collect func(any)
	collect = func(v any) {
		switch x := v.(type) {
		case string:
			text := sessioninput.IndexedMessageText(x)
			if text != x {
				rawLine = ""
			}
			values = append(values, text)
		case []any:
			for _, item := range x {
				collect(item)
			}
		case map[string]any:
			for _, item := range x {
				collect(item)
			}
		}
	}
	collect(parsed)
	if res.StartByte == 0 && res.EndByte == len(res.FullText) {
		line, _ := parsed.(map[string]any)
		position, _ := res.SourceLocator["lineRecord"].(float64)
		want := sessioninput.Record{NativeMsgID: nativeID, Role: res.Role, Content: quote}
		if matches, supported := sessioninput.MatchIndexedJSONLMessage(res.Agent, line, want, int(position)); supported {
			return rawLine, matches
		}
	}
	contains := func(part string) bool {
		for _, text := range values {
			if strings.Contains(text, part) {
				return true
			}
		}
		return false
	}
	if quote == "" || contains(quote) {
		return rawLine, true
	}
	if !strings.Contains(quote, "\n") {
		return rawLine, false
	}
	matched := false
	for _, part := range strings.Split(quote, "\n") {
		if p := strings.TrimSpace(part); p != "" {
			if !contains(p) {
				return rawLine, false
			}
			matched = true
		}
	}
	return rawLine, matched
}
