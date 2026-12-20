package index

import (
	"bytes"
	"cmp"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/pkg/internal/fileidentity"
)

type ContentScanner interface {
	Name() string
	Match(path, mime string) bool
	Extract(ctx context.Context, path, mime string, raw []byte) (title, tagsText, provider string, sections []DocumentSectionInput, err error)
}

var defaultLocalScanners = []ContentScanner{
	markdownTextScanner{},
	pdfContentScanner{},
	imageContentScanner{},
}

func filePathToURI(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	low := strings.ToLower(p)
	for _, prefix := range []string{"file://", "http://", "https://", "mcp://", "mnemon://", "mailto:"} {
		if strings.HasPrefix(low, prefix) {
			return p
		}
	}
	return fileidentity.URI(p, "")
}

func detectLocalMIME(path string) string {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(path)))
	switch ext {
	case ".md", ".markdown", ".mdx":
		return "text/markdown"
	case ".txt", ".log":
		return "text/plain"
	case ".pdf":
		return "application/pdf"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".heic":
		return "image/heic"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".wav":
		return "audio/wav"
	case ".db", ".sqlite", ".sqlite3":
		return "application/vnd.sqlite3"
	case ".json":
		return "application/json"
	default:
		return "application/octet-stream"
	}
}

func findLocalScanner(path, mime string) ContentScanner {
	for _, sc := range defaultLocalScanners {
		if sc.Match(path, mime) {
			return sc
		}
	}
	return nil
}

type markdownTextScanner struct{}

func (markdownTextScanner) Name() string { return "markdown_text" }

func (markdownTextScanner) Match(path, mime string) bool {
	return mime == "text/markdown" || mime == "text/plain"
}

var sha256HashPool = sync.Pool{
	New: func() any {
		return sha256.New()
	},
}

func fastContentSHA256(text string) string {
	var sum [32]byte
	if len(text) <= 512 {
		var in [512]byte
		n := copy(in[:], text)
		sum = sha256.Sum256(in[:n])
	} else {
		h := sha256HashPool.Get().(hash.Hash)
		h.Reset()
		_, _ = io.WriteString(h, text)
		_ = h.Sum(sum[:0])
		sha256HashPool.Put(h)
	}
	var out [32]byte
	hex.Encode(out[:], sum[:16])
	return string(out[:])
}

func fastBytesSHA256(raw []byte) string {
	sum := sha256.Sum256(raw)
	var out [32]byte
	hex.Encode(out[:], sum[:16])
	return string(out[:])
}

func formatLineAnchor(startLine, endLine int) string {
	var buf [32]byte
	b := append(buf[:0], "line="...)
	if endLine > startLine {
		b = strconv.AppendInt(b, int64(startLine), 10)
		b = append(b, '-')
		b = strconv.AppendInt(b, int64(endLine), 10)
	} else {
		b = strconv.AppendInt(b, int64(max(startLine, 1)), 10)
	}
	return string(b)
}

func extractMarkdownFast(path string, raw []byte) (title, tagsText string, sections []DocumentSectionInput) {
	text := string(raw)
	normalized := text
	if strings.Index(text, "\r\n") >= 0 {
		normalized = strings.ReplaceAll(text, "\r\n", "\n")
	}

	var tags []string
	bodyPos := 0
	startIdx := 0

	if nl0 := strings.IndexByte(normalized, '\n'); nl0 >= 0 && strings.TrimSpace(normalized[:nl0]) == "---" {
		pos := nl0 + 1
		endFM := -1
		endFMAtLast := false
		afterEndFMPos := 0
		for i := 1; i < 120; i++ {
			nl := strings.IndexByte(normalized[pos:], '\n')
			var line string
			atLast := false
			var nextPos int
			if nl >= 0 {
				line = normalized[pos : pos+nl]
				nextPos = pos + nl + 1
			} else {
				line = normalized[pos:]
				nextPos = len(normalized)
				atLast = true
			}
			if t := strings.TrimSpace(line); t == "---" || t == "..." {
				endFM = i
				endFMAtLast = atLast
				afterEndFMPos = nextPos
				break
			}
			if atLast {
				break
			}
			pos = nextPos
		}
		if endFM > 0 && (endFM >= 2 || !endFMAtLast) {
			inTagsList := false
			fPos := nl0 + 1
			for i := 1; i < endFM; i++ {
				nl := strings.IndexByte(normalized[fPos:], '\n')
				line := normalized[fPos : fPos+nl]
				fPos += nl + 1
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
							for len(vClean) > 0 {
								var part string
								if comma := strings.IndexByte(vClean, ','); comma >= 0 {
									part = vClean[:comma]
									vClean = vClean[comma+1:]
								} else {
									part = vClean
									vClean = ""
								}
								if tag := strings.Trim(strings.TrimSpace(part), "\"'"); tag != "" {
									tags = append(tags, tag)
								}
							}
						}
					} else if v != "" && k == "title" && title == "" {
						title = strings.Trim(v, "\"'")
					}
				}
			}
			startIdx = endFM + 1
			bodyPos = afterEndFMPos
			if endFMAtLast {
				bodyPos = -1
			}
		}
	}

	type headingFrame struct {
		level int
		text  string
	}
	var stackArr [8]headingFrame
	stack := stackArr[:0]
	fallbackTitle := ""
	getFallbackTitle := func() string {
		if fallbackTitle == "" {
			fallbackTitle = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		}
		return fallbackTitle
	}

	sections = make([]DocumentSectionInput, 0, 8)
	curStartLine := startIdx + 1
	curLevel := 0
	curHeadingPath := ""
	curHasLines := false
	curStartByte := 0
	curEndByte := 0
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	flush := func(endLine int) {
		if !curHasLines {
			return
		}
		body := strings.TrimSpace(normalized[curStartByte:curEndByte])
		if body == "" {
			return
		}
		hp := curHeadingPath
		if hp == "" {
			if title != "" {
				hp = title
			} else {
				hp = getFallbackTitle()
			}
		}
		eLine := max(curStartLine, endLine)
		sections = append(sections, DocumentSectionInput{
			Ordinal:       len(sections) + 1,
			HeadingPath:   hp,
			HeadingLevel:  curLevel,
			StartLine:     curStartLine,
			EndLine:       eLine,
			Anchor:        formatLineAnchor(curStartLine, eLine),
			ContentText:   body,
			ContentSHA256: fastContentSHA256(body),
		})
	}

	totalLines := startIdx
	if bodyPos >= 0 {
		pos := bodyPos
		for i := startIdx; ; i++ {
			totalLines = i + 1
			nl := strings.IndexByte(normalized[pos:], '\n')
			var lineStart, lineEnd, nextPos int
			atLast := false
			if nl >= 0 {
				lineStart = pos
				lineEnd = pos + nl
				nextPos = lineEnd + 1
			} else {
				lineStart = pos
				lineEnd = len(normalized)
				atLast = true
			}
			line := normalized[lineStart:lineEnd]

			firstIdx := 0
			for firstIdx < len(line) && (line[firstIdx] == ' ' || line[firstIdx] == '\t') {
				firstIdx++
			}
			needsCheck := false
			if firstIdx < len(line) {
				ch0 := line[firstIdx]
				if ch0 == '`' || ch0 == '~' || ch0 == '#' || ch0 <= ' ' || ch0 >= 0x80 {
					needsCheck = true
				}
			}

			handled := false
			if needsCheck {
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
						if !curHasLines {
							curStartByte = lineStart
							curHasLines = true
						}
						curEndByte = lineEnd
						handled = true
					}
				}
				if !handled && !inFence {
					if lvl, hText, ok := parseATXHeading(line); ok {
						flush(i)
						if lvl == 1 && title == "" {
							title = hText
						}
						for len(stack) > 0 && stack[len(stack)-1].level >= lvl {
							stack = stack[:len(stack)-1]
						}
						stack = append(stack, headingFrame{level: lvl, text: hText})
						if len(stack) == 1 {
							curHeadingPath = hText
						} else {
							var hpSB strings.Builder
							totalLen := (len(stack) - 1) * 3
							for _, f := range stack {
								totalLen += len(f.text)
							}
							hpSB.Grow(totalLen)
							for idx, f := range stack {
								if idx > 0 {
									hpSB.WriteString(" > ")
								}
								hpSB.WriteString(f.text)
							}
							curHeadingPath = hpSB.String()
						}
						curLevel = lvl
						curStartLine = i + 1
						curStartByte = lineStart
						curEndByte = lineEnd
						curHasLines = true
						handled = true
					}
				}
			}
			if !handled {
				if !curHasLines {
					curStartByte = lineStart
					curHasLines = true
				}
				curEndByte = lineEnd
			}
			if atLast {
				break
			}
			pos = nextPos
		}
	}
	flush(totalLines)

	if title == "" {
		title = getFallbackTitle()
	}
	if len(sections) == 0 && strings.TrimSpace(normalized) != "" {
		body := strings.TrimSpace(normalized)
		eLine := max(totalLines, 1)
		sections = append(sections, DocumentSectionInput{
			Ordinal:       1,
			HeadingPath:   title,
			HeadingLevel:  0,
			StartLine:     1,
			EndLine:       eLine,
			Anchor:        formatLineAnchor(1, eLine),
			ContentText:   body,
			ContentSHA256: fastContentSHA256(body),
		})
	}
	if len(tags) > 0 {
		tagsText = strings.Join(dedupStrings(tags), ",")
	}
	return title, tagsText, sections
}

func (markdownTextScanner) Extract(_ context.Context, path, mime string, raw []byte) (string, string, string, []DocumentSectionInput, error) {
	if mime == "text/markdown" {
		title, tags, secs := extractMarkdownFast(path, raw)
		return title, tags, "Markdown", secs, nil
	}
	text := string(raw)
	normalized := text
	if strings.Index(text, "\r\n") >= 0 {
		normalized = strings.ReplaceAll(text, "\r\n", "\n")
	}
	title := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	const chunkLines = 40
	secs := make([]DocumentSectionInput, 0, max(len(normalized)/2048, 4))
	pos := 0
	lineIdx := 0
	done := false
	for !done {
		chunkStartByte := pos
		startLine := lineIdx + 1
		count := 0
		chunkEndByte := len(normalized)
		for count < chunkLines {
			nl := strings.IndexByte(normalized[pos:], '\n')
			count++
			lineIdx++
			if nl < 0 {
				chunkEndByte = len(normalized)
				done = true
				break
			}
			chunkEndByte = pos + nl
			pos = chunkEndByte + 1
		}
		endLine := lineIdx
		body := strings.TrimSpace(normalized[chunkStartByte:chunkEndByte])
		if body != "" {
			var abuf [32]byte
			ab := append(abuf[:0], "line="...)
			ab = strconv.AppendInt(ab, int64(startLine), 10)
			ab = append(ab, '-')
			ab = strconv.AppendInt(ab, int64(endLine), 10)
			secs = append(secs, DocumentSectionInput{
				Ordinal:       len(secs) + 1,
				HeadingPath:   title,
				StartLine:     startLine,
				EndLine:       endLine,
				Anchor:        string(ab),
				ContentText:   body,
				ContentSHA256: fastContentSHA256(body),
			})
		}
	}
	return title, "", "文本", secs, nil
}

type pdfContentScanner struct{}

func (pdfContentScanner) Name() string { return "pdf" }

func (pdfContentScanner) Match(_ string, mime string) bool { return mime == "application/pdf" }

const pdfTextVersion = 2

type pdfSectionMeta struct {
	MIME        string `json:"mime"`
	Page        int    `json:"page"`
	TextVersion int    `json:"textVersion"`
	EmptyText   bool   `json:"emptyText,omitempty"`
}

func pdfMetadata(page int, empty bool) string {
	raw, _ := json.Marshal(pdfSectionMeta{MIME: "application/pdf", Page: page, TextVersion: pdfTextVersion, EmptyText: empty})
	return string(raw)
}

func oldPDFDecoder(meta string) bool {
	var src pdfSectionMeta
	return json.Unmarshal([]byte(meta), &src) != nil || src.TextVersion < pdfTextVersion
}

func decodePDFText(ctx context.Context, raw []byte) ([]byte, error) {
	if runtime.GOOS != "windows" {
		cmd := exec.CommandContext(ctx, "pdftotext", "-enc", "UTF-8", "-", "-")
		cmd.Stdin = bytes.NewReader(raw)
		return cmd.Output()
	}
	dir, err := os.MkdirTemp("", "mnemon-pdf-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	src, dst := filepath.Join(dir, "input.pdf"), filepath.Join(dir, "output.txt")
	if err := os.WriteFile(src, raw, 0600); err != nil {
		return nil, err
	}
	if err := exec.CommandContext(ctx, "pdftotext", "-enc", "UTF-8", src, dst).Run(); err != nil {
		return nil, err
	}
	return os.ReadFile(dst)
}

func localPDFPages(ctx context.Context, raw []byte) []string {
	if bytes.Contains(raw, []byte("/ToUnicode")) || bytes.Contains(raw, []byte("/Identity-H")) || bytes.Contains(raw, []byte("/Identity-V")) {
		if runtime.GOOS == "darwin" {
			return extractPDFPagesDarwinPDFKit(ctx, raw)
		}
		tctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		text, err := decodePDFText(tctx, raw)
		if err != nil {
			return nil
		}
		return strings.Split(strings.TrimPrefix(string(text), "\ufeff"), "\f")
	}
	pages := extractPDFPagesPureGo(raw)
	if runtime.GOOS == "darwin" && localOCRFallbackEnabled() && !slices.ContainsFunc(pages, func(p string) bool { return len(strings.TrimSpace(p)) >= 6 }) {
		if macPages := extractPDFPagesDarwinPDFKit(ctx, raw); len(macPages) > 0 {
			return macPages
		}
	}
	return pages
}

func (pdfContentScanner) Extract(ctx context.Context, path, _ string, raw []byte) (string, string, string, []DocumentSectionInput, error) {
	title := filepath.Base(path)
	pages := localPDFPages(ctx, raw)
	var secs []DocumentSectionInput
	for i, pageText := range pages {
		clean := strings.TrimSpace(pageText)
		if clean == "" {
			continue
		}
		if len(clean) > 8000 {
			end := 8000
			for !utf8.RuneStart(clean[end]) {
				end--
			}
			clean = clean[:end]
		}
		pageNo := i + 1
		pageStr := strconv.Itoa(pageNo)
		secs = append(secs, DocumentSectionInput{
			Ordinal:       len(secs) + 1,
			HeadingPath:   title + " · 第 " + pageStr + " 页",
			StartLine:     pageNo,
			EndLine:       pageNo,
			Anchor:        "page=" + pageStr,
			MetaJSON:      pdfMetadata(pageNo, false),
			ContentText:   clean,
			ContentSHA256: fastContentSHA256(clean),
		})
	}
	if len(secs) == 0 {
		fallback := "PDF 文档：" + title
		secs = append(secs, DocumentSectionInput{
			Ordinal:       1,
			HeadingPath:   title,
			StartLine:     1,
			EndLine:       1,
			Anchor:        "page=1",
			MetaJSON:      pdfMetadata(1, true),
			ContentText:   fallback,
			ContentSHA256: fastContentSHA256(fallback),
		})
	}
	return title, "pdf", "PDF", secs, nil
}

var (
	pdfStreamTag   = []byte("stream")
	pdfNLEndStream = []byte("\nendstream")
	pdfBTMarker    = []byte("BT")
	pdfETMarker    = []byte("ET")
)

type pooledZlibSlot struct {
	zr  io.ReadCloser
	buf []byte
}

var pdfZlibPool = sync.Pool{}

func hasValidZlibHeader(data []byte) bool {
	if len(data) < 2 {
		return false
	}
	cmf := data[0]
	if cmf&0x0F != 8 || cmf>>4 > 7 {
		return false
	}
	return (uint16(cmf)<<8|uint16(data[1]))%31 == 0
}

func tryDecompressPDFZlib(data []byte) ([]byte, *pooledZlibSlot) {
	if !hasValidZlibHeader(data) {
		return data, nil
	}
	var slot *pooledZlibSlot
	if pv := pdfZlibPool.Get(); pv != nil {
		slot = pv.(*pooledZlibSlot)
		if err := slot.zr.(zlib.Resetter).Reset(bytes.NewReader(data), nil); err != nil {
			return data, slot
		}
	} else {
		zr, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return data, nil
		}
		slot = &pooledZlibSlot{zr: zr, buf: make([]byte, 0, 16384)}
	}
	buf := slot.buf[:0]
	rem := 2 << 20
	for rem > 0 {
		if len(buf) == cap(buf) {
			grow := max(cap(buf), 8192)
			next := make([]byte, len(buf), min(cap(buf)+grow, (2<<20)+1024))
			copy(next, buf)
			buf = next
		}
		avail := min(cap(buf)-len(buf), rem)
		n, err := slot.zr.Read(buf[len(buf) : len(buf)+avail])
		if n > 0 {
			buf = buf[:len(buf)+n]
			rem -= n
		}
		if err != nil {
			if err == io.EOF && len(buf) > 0 {
				_ = slot.zr.Close()
				if cap(buf) <= 256<<10 {
					slot.buf = buf
				}
				return buf, slot
			}
			_ = slot.zr.Close()
			if cap(buf) <= 256<<10 {
				slot.buf = buf[:0]
			}
			return data, slot
		}
	}
	_ = slot.zr.Close()
	if len(buf) > 0 {
		if cap(buf) <= 256<<10 {
			slot.buf = buf
		}
		return buf, slot
	}
	return data, slot
}

func isPDFWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isPDFRE2Space(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

func isPDFHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func scanPDFLiteralSpan(b []byte, start int) (int, bool) {
	j := start + 1
	for j < len(b) {
		c := b[j]
		if c == '\\' {
			if j+1 >= len(b) || b[j+1] == '\n' {
				return 0, false
			}
			if b[j+1] < 0x80 {
				j += 2
			} else {
				_, w := utf8.DecodeRune(b[j+1:])
				j += 1 + w
			}
			continue
		}
		if c == ')' {
			return j + 1, true
		}
		if c == '(' {
			return 0, false
		}
		j++
	}
	return 0, false
}

func scanPDFHexSpan(b []byte, start int) (int, bool) {
	j := start + 1
	for j < len(b) && (isPDFHexByte(b[j]) || isPDFRE2Space(b[j])) {
		j++
	}
	if j > start+1 && j < len(b) && b[j] == '>' {
		return j + 1, true
	}
	return 0, false
}

func matchPDFSingleTjOp(b []byte, afterTok int) (int, bool) {
	k := afterTok
	for k < len(b) && isPDFRE2Space(b[k]) {
		k++
	}
	if k >= len(b) {
		return 0, false
	}
	if b[k] == '\'' || b[k] == '"' {
		return k + 1, true
	}
	if k+1 < len(b) && b[k] == 'T' && b[k+1] == 'j' {
		return k + 2, true
	}
	return 0, false
}

func extractPDFBlockOps(block []byte, sb *strings.Builder) {
	i := 0
	for i < len(block) {
		switch block[i] {
		case '(':
			if tokEnd, ok := scanPDFLiteralSpan(block, i); ok {
				if opEnd, okOp := matchPDFSingleTjOp(block, tokEnd); okOp {
					writeDecodedPDFToken(sb, block[i:tokEnd])
					sb.WriteByte(' ')
					i = opEnd
					continue
				}
			}
		case '<':
			if tokEnd, ok := scanPDFHexSpan(block, i); ok {
				if opEnd, okOp := matchPDFSingleTjOp(block, tokEnd); okOp {
					writeDecodedPDFToken(sb, block[i:tokEnd])
					sb.WriteByte(' ')
					i = opEnd
					continue
				}
			}
		case '[':
			j := i + 1
			closed := -1
			for j < len(block) {
				if block[j] == ']' {
					closed = j
					break
				}
				if block[j] == '[' {
					break
				}
				if block[j] == '(' {
					if litEnd, ok := scanPDFLiteralSpan(block, j); ok {
						j = litEnd
						continue
					}
				}
				j++
			}
			if closed >= 0 {
				k := closed + 1
				for k < len(block) && isPDFRE2Space(block[k]) {
					k++
				}
				if k+1 < len(block) && block[k] == 'T' && block[k+1] == 'J' {
					arr := block[i+1 : closed]
					p := 0
					for p < len(arr) {
						if arr[p] == '(' {
							if end, ok := scanPDFLiteralSpan(arr, p); ok {
								writeDecodedPDFToken(sb, arr[p:end])
								p = end
								continue
							}
						} else if arr[p] == '<' {
							if end, ok := scanPDFHexSpan(arr, p); ok {
								writeDecodedPDFToken(sb, arr[p:end])
								p = end
								continue
							}
						}
						p++
					}
					sb.WriteByte(' ')
					i = k + 2
					continue
				}
			}
		}
		i++
	}
}

func extractPDFStreamPage(data []byte, sb *strings.Builder) (string, bool) {
	foundBlock := false
	pos := 0
	for pos < len(data) {
		btRel := bytes.Index(data[pos:], pdfBTMarker)
		if btRel < 0 {
			break
		}
		btPos := pos + btRel
		blockStart := btPos + 2
		if blockStart < len(data) && isPDFWordByte(data[blockStart]) {
			pos = blockStart
			continue
		}
		searchET := blockStart
		etFound := -1
		for searchET < len(data) {
			etRel := bytes.Index(data[searchET:], pdfETMarker)
			if etRel < 0 {
				break
			}
			cand := searchET + etRel
			if cand > 0 && !isPDFWordByte(data[cand-1]) {
				etFound = cand
				break
			}
			searchET = cand + 2
		}
		if etFound < 0 {
			break
		}
		if !foundBlock {
			sb.Reset()
			foundBlock = true
		}
		extractPDFBlockOps(data[blockStart:etFound], sb)
		sb.WriteByte('\n')
		pos = etFound + 2
	}
	if !foundBlock {
		return "", false
	}
	txt := cleanPDFText(sb.String())
	return txt, txt != ""
}

func extractPDFPagesPureGo(raw []byte) []string {
	var pages []string
	var sb strings.Builder
	cursor := 0
	for cursor < len(raw) {
		idx := bytes.Index(raw[cursor:], pdfStreamTag)
		if idx < 0 {
			break
		}
		sPos := cursor + idx
		after := sPos + 6
		dataStart := -1
		if after < len(raw) && raw[after] == '\n' {
			dataStart = after + 1
		} else if after+1 < len(raw) && raw[after] == '\r' && raw[after+1] == '\n' {
			dataStart = after + 2
		}
		if dataStart < 0 {
			cursor = after
			continue
		}
		rel := bytes.Index(raw[dataStart:], pdfNLEndStream)
		if rel < 0 {
			break
		}
		endNL := dataStart + rel
		dataEnd := endNL
		if dataEnd > dataStart && raw[dataEnd-1] == '\r' {
			dataEnd--
		}
		cursor = endNL + len(pdfNLEndStream)

		data, zslot := tryDecompressPDFZlib(raw[dataStart:dataEnd])
		if txt, ok := extractPDFStreamPage(data, &sb); ok {
			pages = append(pages, txt)
		}
		if zslot != nil {
			if cap(zslot.buf) > 256<<10 {
				zslot.buf = make([]byte, 0, 16384)
			} else {
				zslot.buf = zslot.buf[:0]
			}
			pdfZlibPool.Put(zslot)
		}
	}
	return pages
}

func hexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func writeDecodedPDFBytes(sb *strings.Builder, b []byte) {
	if len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF {
		nPairs := (len(b) - 2) / 2
		var stackU16 [64]uint16
		var u16 []uint16
		if nPairs <= len(stackU16) {
			u16 = stackU16[:0]
		} else {
			u16 = make([]uint16, 0, nPairs)
		}
		for i := 2; i+1 < len(b); i += 2 {
			u16 = append(u16, uint16(b[i])<<8|uint16(b[i+1]))
		}
		for _, r := range utf16.Decode(u16) {
			sb.WriteRune(r)
		}
		return
	}
	if utf8.Valid(b) {
		sb.Write(b)
	}
}

func writeDecodedPDFToken(sb *strings.Builder, tok []byte) {
	if len(tok) < 2 {
		return
	}
	if tok[0] == '(' && tok[len(tok)-1] == ')' {
		inner := tok[1 : len(tok)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			writeDecodedPDFBytes(sb, inner)
			return
		}
		var stackBuf [256]byte
		var out []byte
		if len(inner) <= len(stackBuf) {
			out = stackBuf[:0]
		} else {
			out = make([]byte, 0, len(inner))
		}
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) {
				i++
				switch inner[i] {
				case 'n':
					out = append(out, '\n')
				case 'r':
					out = append(out, '\r')
				case 't':
					out = append(out, '\t')
				default:
					out = append(out, inner[i])
				}
				continue
			}
			out = append(out, inner[i])
		}
		writeDecodedPDFBytes(sb, out)
		return
	}
	if tok[0] == '<' && tok[len(tok)-1] == '>' {
		inner := tok[1 : len(tok)-1]
		var stackBuf [128]byte
		var out []byte
		maxBytes := (len(inner) + 1) / 2
		if maxBytes <= len(stackBuf) {
			out = stackBuf[:0]
		} else {
			out = make([]byte, 0, maxBytes)
		}
		var hi byte
		haveHi := false
		for i := 0; i < len(inner); i++ {
			nib, ok := hexNibble(inner[i])
			if !ok {
				continue
			}
			if !haveHi {
				hi = nib
				haveHi = true
			} else {
				out = append(out, (hi<<4)|nib)
				haveHi = false
			}
		}
		if haveHi {
			out = append(out, hi<<4)
		}
		writeDecodedPDFBytes(sb, out)
	}
}

func decodePDFToken(tok []byte) string {
	var sb strings.Builder
	writeDecodedPDFToken(&sb, tok)
	return sb.String()
}

func decodePDFBytes(b []byte) string {
	var sb strings.Builder
	writeDecodedPDFBytes(&sb, b)
	return sb.String()
}

func cleanPDFText(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	pos := 0
	wroteLine := false
	for pos < len(s) {
		nl := strings.IndexByte(s[pos:], '\n')
		var ln string
		if nl >= 0 {
			ln = s[pos : pos+nl]
			pos += nl + 1
		} else {
			ln = s[pos:]
			pos = len(s)
		}
		i := 0
		wroteWord := false
		for i < len(ln) {
			for i < len(ln) && (ln[i] == ' ' || ln[i] == '\t' || ln[i] == '\r' || ln[i] == '\v' || ln[i] == '\f') {
				if ln[i] >= 0x80 {
					break
				}
				i++
			}
			if i < len(ln) && ln[i] >= 0x80 {
				lnClean := strings.Join(strings.Fields(ln), " ")
				if lnClean != "" {
					if wroteLine && !wroteWord {
						out.WriteByte('\n')
					}
					if wroteWord {
						out.Reset()
						return fallbackCleanPDFText(s)
					}
					out.WriteString(lnClean)
					wroteLine = true
				}
				wroteWord = false
				break
			}
			if i >= len(ln) {
				break
			}
			wStart := i
			for i < len(ln) && ln[i] != ' ' && ln[i] != '\t' && ln[i] != '\r' && ln[i] != '\v' && ln[i] != '\f' {
				if ln[i] >= 0x80 {
					return fallbackCleanPDFText(s)
				}
				i++
			}
			if !wroteWord {
				if wroteLine {
					out.WriteByte('\n')
				}
				wroteLine = true
				wroteWord = true
			} else {
				out.WriteByte(' ')
			}
			out.WriteString(ln[wStart:i])
		}
	}
	return out.String()
}

func fallbackCleanPDFText(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	for _, ln := range lines {
		ln = strings.Join(strings.Fields(ln), " ")
		if ln != "" {
			out = append(out, ln)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func localOCRFallbackEnabled() bool {
	if os.Getenv("MNEMON_DISABLE_OCR") == "1" {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(os.Getenv("MNEMON_LOCAL_OCR_FALLBACK")))
	return v == "1" || v == "true" || v == "yes"
}

func vlmEndpointConfigured() (baseURL, model, apiKey string) {
	baseURL = strings.TrimRight(strings.TrimSpace(os.Getenv("MNEMON_VLM_URL")), "/")
	model = strings.TrimSpace(os.Getenv("MNEMON_VLM_MODEL"))
	apiKey = strings.TrimSpace(os.Getenv("MNEMON_VLM_KEY"))
	return
}

func extractPDFPagesDarwinPDFKit(ctx context.Context, raw []byte) []string {
	tctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	const script = `ObjC.import("Foundation");
ObjC.import("PDFKit");
function run() {
  var data = $.NSFileHandle.fileHandleWithStandardInput.readDataToEndOfFile;
  var doc = $.PDFDocument.alloc.initWithData(data);
  if (!doc || doc.isNil()) return "[]";
  var n = doc.pageCount;
  var out = [];
  for (var i = 0; i < n; i++) {
    var p = doc.pageAtIndex(i);
    out.push(p && !p.isNil() ? (ObjC.unwrap(p.string) || "").slice(0,8000) : "");
  }
  return JSON.stringify(out);
}`
	cmd := exec.CommandContext(tctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", script)
	cmd.Stdin = bytes.NewReader(raw)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var pages []string
	if json.Unmarshal(bytes.TrimSpace(out), &pages) != nil {
		return nil
	}
	return pages
}

type imageContentScanner struct{}

func (imageContentScanner) Name() string { return "image" }

func (imageContentScanner) Match(_ string, mime string) bool {
	return strings.HasPrefix(mime, "image/")
}

func (imageContentScanner) Extract(ctx context.Context, path, mime string, raw []byte) (string, string, string, []DocumentSectionInput, error) {
	title := filepath.Base(path)
	var width, height int
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(raw)); err == nil {
		width, height = cfg.Width, cfg.Height
	}
	provider := "图片"
	meta := map[string]any{"mime": mime, "mode": "metadata"}
	if width > 0 && height > 0 {
		meta["width"] = width
		meta["height"] = height
	}
	body := ""
	vlmURL, vlmModel, vlmKey := vlmEndpointConfigured()
	if vlmURL != "" && vlmModel != "" {
		if vlmText := runPortableVLMAnalyze(ctx, vlmURL, vlmModel, vlmKey, mime, raw); vlmText != "" {
			body = vlmText
			provider = "VLM"
			meta["mode"] = "vlm"
			meta["hasVlm"] = true
			meta["vlmModel"] = vlmModel
		}
	}
	if body == "" && localOCRFallbackEnabled() {
		if ocrText, engine := runLocalPlatformOCR(ctx, path); ocrText != "" {
			body = ocrText
			meta["mode"] = "local_ocr"
			meta["hasOcr"] = true
			if engine != "" {
				meta["ocrEngine"] = engine
			}
		}
	}
	if body == "" {
		if width > 0 && height > 0 {
			body = fmt.Sprintf("图片：%s (%d×%d)", title, width, height)
		} else {
			body = fmt.Sprintf("图片：%s", title)
		}
	}
	metaB, _ := json.Marshal(meta)
	sec := DocumentSectionInput{
		Ordinal:       1,
		HeadingPath:   title,
		StartLine:     0,
		EndLine:       0,
		Anchor:        "",
		MetaJSON:      string(metaB),
		ContentText:   body,
		ContentSHA256: ContentSHA256(body),
	}
	return title, "image", provider, []DocumentSectionInput{sec}, nil
}

func runPortableVLMAnalyze(ctx context.Context, baseURL, model, apiKey, mime string, raw []byte) string {
	if len(raw) == 0 || len(raw) > 12<<20 {
		return ""
	}
	endpoint := strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}
	dataURI := "data:" + cmp.Or(strings.TrimSpace(mime), "image/png") + ";base64," + base64.StdEncoding.EncodeToString(raw)
	langTail := "Reply concisely in the image's primary language."
	switch strings.ToLower(strings.TrimSpace(cmp.Or(os.Getenv("MNEMON_OUTPUT_LANGUAGE"), os.Getenv("MNEMON_HORIZON_OUTPUT_LANGUAGE")))) {
	case "zh", "zh-cn", "zh-hans":
		langTail = "Reply concisely in Simplified Chinese (keep code, IDs, and proper nouns as-is)."
	case "zh-hant", "zh-tw", "zh-hk":
		langTail = "Reply concisely in Traditional Chinese (keep code, IDs, and proper nouns as-is)."
	case "en", "en-us", "en-gb":
		langTail = "Reply concisely in English (keep code, IDs, and proper nouns as-is)."
	case "ja", "ja-jp":
		langTail = "Reply concisely in Japanese (keep code, IDs, and proper nouns as-is)."
	case "ko", "ko-kr":
		langTail = "Reply concisely in Korean (keep code, IDs, and proper nouns as-is)."
	}
	payload := map[string]any{
		"model":      model,
		"max_tokens": 512,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{
						"type": "text",
						"text": "Extract key visible text and briefly describe the visual content, layout, or diagram relationships in this image for search indexing. " + langTail,
					},
					{
						"type":      "image_url",
						"image_url": map[string]any{"url": dataURI},
					},
				},
			},
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	tctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(tctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := (&http.Client{Timeout: 25 * time.Second}).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	var parsed struct {
		Choices []struct {
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(rawResp, &parsed) != nil || len(parsed.Choices) == 0 {
		return ""
	}
	switch c := parsed.Choices[0].Message.Content.(type) {
	case string:
		return strings.TrimSpace(c)
	case []any:
		var parts []string
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok && strings.TrimSpace(t) != "" {
					parts = append(parts, strings.TrimSpace(t))
				}
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	default:
		return ""
	}
}

func runLocalPlatformOCR(ctx context.Context, path string) (string, string) {
	if runtime.GOOS == "darwin" {
		tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		const script = `ObjC.import("Foundation");
ObjC.import("Vision");
function run(argv) {
  if (!argv || argv.length === 0) return "";
  var url = $.NSURL.fileURLWithPath(argv[0]);
  var req = $.VNRecognizeTextRequest.alloc.init;
  req.recognitionLanguages = $(["zh-Hans", "en-US"]);
  req.recognitionLevel = 0;
  req.usesLanguageCorrection = false;
  var handler = $.VNImageRequestHandler.alloc.initWithURLOptions(url, $({}));
  handler.performRequestsError($([req]), Ref());
  var res = req.results;
  var lines = [];
  if (res) {
    for (var i = 0; i < res.count; i++) {
      var cands = res.objectAtIndex(i).topCandidates(1);
      if (cands && cands.count > 0) lines.push(ObjC.unwrap(cands.objectAtIndex(0).string));
    }
  }
  return lines.join("\n");
}`
		cmd := exec.CommandContext(tctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", script, path)
		if out, err := cmd.Output(); err == nil {
			if txt := strings.TrimSpace(string(out)); txt != "" {
				return txt, "macOS Apple Vision"
			}
		}
		return "", ""
	}
	if bin, err := exec.LookPath("tesseract"); err == nil && bin != "" {
		tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		for _, lang := range []string{"chi_sim+eng", "eng"} {
			cmd := exec.CommandContext(tctx, bin, path, "stdout", "-l", lang)
			if out, cerr := cmd.Output(); cerr == nil {
				if txt := strings.TrimSpace(string(out)); txt != "" {
					return txt, "Tesseract OCR"
				}
			}
		}
	}
	return "", ""
}

func allowedExtensionsFromConfig(cfg map[string]any) map[string]bool {
	if len(cfg) == 0 {
		return nil
	}
	raw, ok := cfg["extensions"]
	if !ok || raw == nil {
		return nil
	}
	out := map[string]bool{}
	switch arr := raw.(type) {
	case []string:
		for _, e := range arr {
			if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
				if !strings.HasPrefix(e, ".") {
					e = "." + e
				}
				out[e] = true
			}
		}
	case []any:
		for _, item := range arr {
			if s, ok := item.(string); ok {
				if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
					if !strings.HasPrefix(s, ".") {
						s = "." + s
					}
					out[s] = true
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func expandUserHomePath(raw string) string {
	p := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "file://"))
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func (s *Store) SyncLocalDirectory(ctx context.Context, storeID, deviceID, rootDir, workspaceKey string, cfg map[string]any) (IngestResult, error) {
	rootDir = expandUserHomePath(rootDir)
	if rootDir == "" {
		return IngestResult{}, errors.New("local rootDir is required")
	}
	if abs, err := filepath.Abs(rootDir); err == nil {
		rootDir = abs
	}
	deviceID = cmp.Or(strings.TrimSpace(deviceID), "local")
	storeID = cmp.Or(strings.TrimSpace(storeID), "dir:"+ContentSHA256(rootDir)[:10])
	scopePolicy := ""
	if cfg != nil {
		if raw, ok := cfg["scopePolicy"].(string); ok {
			scopePolicy = strings.ToLower(strings.TrimSpace(raw))
		}
	}
	workspaceKey = strings.TrimSpace(workspaceKey)
	switch scopePolicy {
	case "global":
		workspaceKey = ""
	case "workspace":
		workspaceKey = cmp.Or(workspaceKey, CanonicalCWD(rootDir))
	case "isolated":
		workspaceKey = "store:" + storeID
	default:
		if workspaceKey != "" {
			workspaceKey = CanonicalCWD(workspaceKey)
		}
	}
	allowedExt := allowedExtensionsFromConfig(cfg)

	existing := map[string]struct {
		docID    string
		mtimeNS  int64
		size     int64
		sha      string
		provider string
		meta     string
	}{}
	if rows, err := s.db.QueryContext(ctx, `SELECT d.doc_id,d.path,d.mtime_ns,d.size_bytes,d.content_sha256,d.provider,CASE WHEN d.mime LIKE 'image/%' OR d.mime='application/pdf' THEN COALESCE((SELECT sec.meta_json FROM idx_doc_sections sec WHERE sec.doc_id=d.doc_id ORDER BY sec.ordinal ASC LIMIT 1),'') ELSE '' END FROM idx_docs d WHERE d.device_id=? AND d.store_id=? AND d.status='active'`, deviceID, storeID); err == nil {
		for rows.Next() {
			var did, p, sha, prov, meta string
			var mt, sz int64
			if rows.Scan(&did, &p, &mt, &sz, &sha, &prov, &meta) == nil {
				existing[p] = struct {
					docID    string
					mtimeNS  int64
					size     int64
					sha      string
					provider string
					meta     string
				}{docID: did, mtimeNS: mt, size: sz, sha: sha, provider: prov, meta: meta}
			}
		}
		rows.Close()
	}

	vlmURL, vlmModel, _ := vlmEndpointConfigured()
	vlmActive := vlmURL != "" && vlmModel != ""
	localFallbackActive := localOCRFallbackEnabled()
	seenPaths := map[string]bool{}
	var docs []DocumentInput
	walkErr := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(name, ".") || name == "node_modules" || name == "target" || name == "dist" || name == "vendor" {
				if p != rootDir {
					return filepath.SkipDir
				}
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		if allowedExt != nil && !allowedExt[ext] {
			return nil
		}
		mimeType := detectLocalMIME(name)
		scanner := findLocalScanner(name, mimeType)
		if scanner == nil {
			return nil
		}
		info, ierr := d.Info()
		maxBytes := int64(24 << 20)
		if mimeType == "text/markdown" || mimeType == "text/plain" {
			maxBytes = 8 << 20
		}
		if ierr != nil || info.Size() == 0 || info.Size() > maxBytes {
			return nil
		}
		seenPaths[p] = true
		prev, hasPrev := existing[p]
		forceVisionUpgrade := strings.HasPrefix(mimeType, "image/") && ((vlmActive && prev.provider != "VLM") ||
			(localFallbackActive && !strings.Contains(prev.meta, `"hasVlm":true`) && !strings.Contains(prev.meta, `"hasOcr":true`)))
		refresh := forceVisionUpgrade || (mimeType == "application/pdf" && hasPrev && oldPDFDecoder(prev.meta))
		if hasPrev && !refresh && prev.mtimeNS == info.ModTime().UnixNano() && prev.size == info.Size() {
			return nil
		}
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil
		}
		sha := fastBytesSHA256(raw)
		if hasPrev && !refresh && prev.sha == sha {
			return nil
		}
		title, tagsText, provider, secs, xerr := scanner.Extract(ctx, p, mimeType, raw)
		if xerr != nil || len(secs) == 0 {
			return nil
		}
		docs = append(docs, DocumentInput{
			DeviceID:      deviceID,
			StoreID:       storeID,
			StoreKind:     "markdown_dir",
			Path:          p,
			URI:           filePathToURI(p),
			MIME:          mimeType,
			Provider:      provider,
			Title:         title,
			TagsText:      tagsText,
			WorkspaceKey:  workspaceKey,
			ContentSHA256: sha,
			MtimeNS:       info.ModTime().UnixNano(),
			SizeBytes:     info.Size(),
			Sections:      secs,
		})
		return nil
	})
	if walkErr != nil {
		return IngestResult{}, walkErr
	}
	missingBySHA := map[string][]string{}
	for oldPath, prev := range existing {
		if !seenPaths[oldPath] && prev.sha != "" {
			missingBySHA[prev.sha] = append(missingBySHA[prev.sha], oldPath)
		}
	}
	newBySHA := map[string][]int{}
	for i, d := range docs {
		if _, had := existing[d.Path]; !had && d.ContentSHA256 != "" {
			newBySHA[d.ContentSHA256] = append(newBySHA[d.ContentSHA256], i)
		}
	}
	movedOld := map[string]bool{}
	for sha, oldPaths := range missingBySHA {
		if len(oldPaths) == 1 && len(newBySHA[sha]) == 1 {
			oldP := oldPaths[0]
			idx := newBySHA[sha][0]
			docs[idx].MovedFromPath = oldP
			docs[idx].DocID = existing[oldP].docID
			movedOld[oldP] = true
		}
	}
	for oldPath, prev := range existing {
		if !seenPaths[oldPath] && !movedOld[oldPath] {
			docs = append(docs, DocumentInput{
				DocID:        prev.docID,
				DeviceID:     deviceID,
				StoreID:      storeID,
				StoreKind:    "markdown_dir",
				Path:         oldPath,
				WorkspaceKey: workspaceKey,
				Deleted:      true,
			})
		}
	}

	storeName := filepath.Base(rootDir)
	var existingName string
	if err := s.db.QueryRowContext(ctx, `SELECT name FROM idx_route_stores WHERE store_id=?`, storeID).Scan(&existingName); err == nil && strings.TrimSpace(existingName) != "" {
		storeName = strings.TrimSpace(existingName)
	}
	batch := IngestBatch{
		DeviceID:     deviceID,
		StoreID:      storeID,
		WorkspaceKey: workspaceKey,
		Stores: []RouteStore{{
			StoreID:      storeID,
			Kind:         "markdown_dir",
			Name:         storeName,
			DeviceID:     deviceID,
			URI:          rootDir,
			WorkspaceKey: workspaceKey,
			AccessMode:   "derived_fts",
			TrustLevel:   "ground_truth",
			Config:       cfg,
			Enabled:      true,
			Status:       "active",
			ItemCount:    len(seenPaths),
		}},
		Documents: docs,
	}
	return s.CommitIngest(ctx, batch)
}

func isSafeReadOnlySelectSQL(q string) bool {
	s := strings.TrimSpace(q)
	if s == "" || strings.Contains(s, ";") {
		return false
	}
	up := strings.ToUpper(s)
	if !strings.HasPrefix(up, "SELECT ") && !strings.HasPrefix(up, "WITH ") {
		return false
	}
	for _, bad := range []string{"INSERT ", "UPDATE ", "DELETE ", "DROP ", "ALTER ", "ATTACH ", "DETACH ", "PRAGMA ", "CREATE ", "REPLACE ", "VACUUM"} {
		if strings.Contains(up, bad) {
			return false
		}
	}
	return true
}

func (s *Store) SyncSQLiteROStore(ctx context.Context, rs RouteStore) (IngestResult, error) {
	dbPath := expandUserHomePath(rs.URI)
	if dbPath == "" {
		return IngestResult{}, errors.New("sqlite_ro uri is required")
	}
	if abs, err := filepath.Abs(dbPath); err == nil {
		dbPath = abs
	}
	devID := cmp.Or(strings.TrimSpace(rs.DeviceID), "local")
	storeID := cmp.Or(strings.TrimSpace(rs.StoreID), "sqlite:"+ContentSHA256(dbPath)[:10])
	wsKey := cmp.Or(strings.TrimSpace(rs.WorkspaceKey), CanonicalCWD(filepath.Dir(dbPath)))
	fi, err := os.Stat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			if pfi, perr := os.Stat(filepath.Dir(dbPath)); perr == nil && pfi.IsDir() {
				var existingDocID string
				if s.db.QueryRowContext(ctx, `SELECT doc_id FROM idx_docs WHERE device_id=? AND store_id=? AND path=? AND status='active'`, devID, storeID, dbPath).Scan(&existingDocID) == nil && existingDocID != "" {
					res, cerr := s.CommitIngest(ctx, IngestBatch{
						DeviceID:     devID,
						StoreID:      storeID,
						WorkspaceKey: wsKey,
						Stores: []RouteStore{{
							StoreID:      storeID,
							Kind:         "sqlite_ro",
							Name:         cmp.Or(strings.TrimSpace(rs.Name), filepath.Base(dbPath)),
							DeviceID:     devID,
							URI:          dbPath,
							WorkspaceKey: wsKey,
							AccessMode:   "attach_ro",
							TrustLevel:   cmp.Or(strings.TrimSpace(rs.TrustLevel), "ground_truth"),
							Config:       rs.Config,
							Enabled:      rs.Enabled,
							Status:       "missing",
							ItemCount:    0,
						}},
						Documents: []DocumentInput{{
							DocID:        existingDocID,
							DeviceID:     devID,
							StoreID:      storeID,
							StoreKind:    "sqlite_ro",
							Path:         dbPath,
							WorkspaceKey: wsKey,
							Deleted:      true,
						}},
					})
					return res, cerr
				}
			}
		}
		return IngestResult{}, err
	}
	if fi.IsDir() {
		return IngestResult{}, errors.New("sqlite_ro path must be a file")
	}
	wm := computeSQLiteWatermark(dbPath, fi.Size(), fi.ModTime().UnixNano())
	wmSHA := ContentSHA256(wm)

	var prevSHA string
	if s.db.QueryRowContext(ctx, `SELECT content_sha256 FROM idx_docs WHERE device_id=? AND store_id=? AND path=? AND status='active'`, devID, storeID, dbPath).Scan(&prevSHA) == nil && prevSHA == wmSHA {
		return IngestResult{SchemaVersion: SchemaVersion}, nil
	}

	openAndExtract := func(dsn string) (string, []DocumentSectionInput, error) {
		extDB, oerr := sql.Open("sqlite", dsn)
		if oerr != nil {
			return "", nil, oerr
		}
		defer extDB.Close()
		extDB.SetMaxOpenConns(1)
		return extractSQLiteROMemorySections(ctx, extDB, dbPath, rs.Config)
	}
	dsn := sqliteURI(dbPath, "mode=ro&_pragma=busy_timeout(1500)&_pragma=query_only(ON)")
	preset, sections, err := openAndExtract(dsn)
	if err != nil {
		if _, walErr := os.Stat(dbPath + "-wal"); os.IsNotExist(walErr) {
			immDSN := sqliteURI(dbPath, "mode=ro&immutable=1&_pragma=query_only(ON)")
			if p2, s2, e2 := openAndExtract(immDSN); e2 == nil {
				preset, sections, err = p2, s2, nil
			}
		}
	}
	if err != nil {
		return IngestResult{}, err
	}
	provider := cmp.Or(strings.TrimSpace(rs.Name), preset, "SQLite")
	doc := DocumentInput{
		DeviceID:      devID,
		StoreID:       storeID,
		StoreKind:     "sqlite_ro",
		Path:          dbPath,
		URI:           filePathToURI(dbPath),
		MIME:          "application/vnd.sqlite3",
		Provider:      provider,
		Title:         cmp.Or(strings.TrimSpace(rs.Name), filepath.Base(dbPath)),
		TagsText:      strings.ToLower(cmp.Or(preset, "sqlite")),
		WorkspaceKey:  wsKey,
		ContentSHA256: wmSHA,
		MtimeNS:       fi.ModTime().UnixNano(),
		SizeBytes:     fi.Size(),
		Sections:      sections,
	}
	batch := IngestBatch{
		DeviceID:     devID,
		StoreID:      storeID,
		WorkspaceKey: wsKey,
		Stores: []RouteStore{{
			StoreID:      storeID,
			Kind:         "sqlite_ro",
			Name:         provider,
			DeviceID:     devID,
			URI:          dbPath,
			WorkspaceKey: wsKey,
			AccessMode:   "attach_ro",
			TrustLevel:   cmp.Or(rs.TrustLevel, "ground_truth"),
			Config:       rs.Config,
			Enabled:      true,
			Status:       "active",
			ItemCount:    len(sections),
		}},
		Documents: []DocumentInput{doc},
	}
	return s.CommitIngest(ctx, batch)
}

func extractSQLiteROMemorySections(ctx context.Context, db *sql.DB, dbPath string, cfg map[string]any) (string, []DocumentSectionInput, error) {
	if customQ, ok := cfg["query"].(string); ok && strings.TrimSpace(customQ) != "" {
		if !isSafeReadOnlySelectSQL(customQ) {
			return "", nil, errors.New("sqlite_ro custom query must be a single read-only SELECT")
		}
		secs, err := scanSQLiteQuery(ctx, db, "custom", customQ)
		return "SQLite", secs, err
	}
	tables := map[string][]string{}
	tRows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return "", nil, err
	}
	var tableNames []string
	for tRows.Next() {
		var name string
		if tRows.Scan(&name) == nil {
			low := strings.ToLower(name)
			if strings.Contains(low, "_fts") || strings.Contains(low, "_trigram") || strings.HasPrefix(low, "idx_") {
				continue
			}
			tableNames = append(tableNames, name)
		}
	}
	tRows.Close()

	for _, tbl := range tableNames {
		cRows, cerr := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%q)`, tbl))
		if cerr != nil {
			continue
		}
		var cols []string
		for cRows.Next() {
			var cid int
			var cname, ctype string
			var notnull, pk int
			var dflt any
			if cRows.Scan(&cid, &cname, &ctype, &notnull, &dflt, &pk) == nil {
				cols = append(cols, strings.ToLower(cname))
			}
		}
		cRows.Close()
		tables[strings.ToLower(tbl)] = cols
	}

	hasCols := func(tbl string, want ...string) bool {
		cols, ok := tables[tbl]
		if !ok {
			return false
		}
		for _, w := range want {
			if !slices.Contains(cols, w) {
				return false
			}
		}
		return true
	}

	if hasCols("insights", "content") {
		secs, err := scanSQLiteTablePreset(ctx, db, "insights", "Mnemon", tables["insights"])
		return "Mnemon", secs, err
	}
	if hasCols("history", "memory_id", "new_value") {
		secs, err := scanSQLiteTablePreset(ctx, db, "history", "Mem0", tables["history"])
		return "Mem0", secs, err
	}
	if hasCols("facts", "value") || hasCols("facts", "content") || hasCols("facts", "object") {
		secs, err := scanSQLiteTablePreset(ctx, db, "facts", "Holographic", tables["facts"])
		return "Holographic", secs, err
	}
	if hasCols("memories", "content") || hasCols("memories", "text") || hasCols("memories", "memory") {
		secs, err := scanSQLiteTablePreset(ctx, db, "memories", "MemoryDB", tables["memories"])
		return "MemoryDB", secs, err
	}

	var all []DocumentSectionInput
	for _, tbl := range tableNames {
		cols := tables[strings.ToLower(tbl)]
		if !containsAnyCol(cols, "content", "text", "body", "summary", "value", "note", "memo", "description", "message", "fact") {
			continue
		}
		secs, serr := scanSQLiteTablePreset(ctx, db, tbl, filepath.Base(dbPath), cols)
		if serr == nil {
			all = append(all, secs...)
			if len(all) >= 2000 {
				break
			}
		}
	}
	return "SQLite", all, nil
}

func containsAnyCol(cols []string, candidates ...string) bool {
	for _, c := range candidates {
		if slices.Contains(cols, c) {
			return true
		}
	}
	return false
}

func pickFirstCol(cols []string, candidates ...string) string {
	for _, c := range candidates {
		if slices.Contains(cols, c) {
			return c
		}
	}
	return ""
}

func needsJSONEscape(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b == '"' || b == '\\' || b == '<' || b == '>' || b == '&' {
			return true
		}
		if b == 0xE2 && i+2 < len(s) && s[i+1] == 0x80 && (s[i+2] == 0xA8 || s[i+2] == 0xA9) {
			return true
		}
	}
	return false
}

func writeJSONQuotedString(sb *strings.Builder, s string) {
	if !needsJSONEscape(s) {
		sb.WriteByte('"')
		sb.WriteString(s)
		sb.WriteByte('"')
		return
	}
	b, _ := json.Marshal(s)
	sb.Write(b)
}

func scanSQLiteTablePreset(ctx context.Context, db *sql.DB, tbl, label string, cols []string) ([]DocumentSectionInput, error) {
	idCol := pickFirstCol(cols, "id", "fact_id", "memory_id", "insight_id", "uid")
	titleCol := pickFirstCol(cols, "key", "subject", "title", "category", "topic", "entity")
	valCol := pickFirstCol(cols, "new_value", "content", "value", "text", "body", "summary", "memory", "note", "memo", "description", "message", "fact", "object")
	if valCol == "" {
		return nil, nil
	}
	timeCol := pickFirstCol(cols, "updated_at", "created_at", "timestamp")
	selectParts := []string{"rowid"}
	if idCol != "" {
		selectParts = append(selectParts, fmt.Sprintf(`COALESCE(CAST(%q AS TEXT),'')`, idCol))
	} else {
		selectParts = append(selectParts, `CAST(rowid AS TEXT)`)
	}
	if titleCol != "" && titleCol != valCol {
		selectParts = append(selectParts, fmt.Sprintf(`COALESCE(CAST(%q AS TEXT),'')`, titleCol))
	} else {
		selectParts = append(selectParts, `''`)
	}
	selectParts = append(selectParts, fmt.Sprintf(`COALESCE(CAST(%q AS TEXT),'')`, valCol))
	if timeCol != "" {
		selectParts = append(selectParts, fmt.Sprintf(`COALESCE(CAST(%q AS TEXT),'')`, timeCol))
	} else {
		selectParts = append(selectParts, `''`)
	}
	whereClause := ""
	if slices.Contains(cols, "deleted_at") {
		whereClause = " WHERE deleted_at IS NULL OR deleted_at=''"
	} else if slices.Contains(cols, "event") {
		whereClause = " WHERE UPPER(COALESCE(event,'')) <> 'DELETE'"
	}
	orderClause := " ORDER BY rowid DESC"
	if timeCol != "" {
		orderClause = fmt.Sprintf(" ORDER BY %q DESC, rowid DESC", timeCol)
	}
	q := fmt.Sprintf(`SELECT %s FROM %q%s%s LIMIT 1000`, strings.Join(selectParts, ","), tbl, whereClause, orderClause)
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DocumentSectionInput, 0, 32)
	var metaSB strings.Builder
	var rowBuf [24]byte
	for rows.Next() {
		var rowID int64
		var extID, keyTxt, valTxt, atTxt string
		if rows.Scan(&rowID, &extID, &keyTxt, &valTxt, &atTxt) != nil {
			continue
		}
		valTxt = strings.TrimSpace(valTxt)
		if valTxt == "" {
			continue
		}
		keyTxt = strings.TrimSpace(keyTxt)
		body := valTxt
		if keyTxt != "" {
			body = keyTxt + "：" + valTxt
		}
		rowKey := strings.TrimSpace(extID)
		if rowKey == "" {
			rowKey = string(strconv.AppendInt(rowBuf[:0], rowID, 10))
		}
		headingPath := keyTxt
		if headingPath == "" {
			headingPath = label + " · " + tbl + " #" + rowKey
		}
		metaSB.Reset()
		metaSB.Grow(128 + len(tbl)*2 + len(rowKey) + len(label) + len(keyTxt) + len(atTxt)*2)
		metaSB.WriteString(`{"at":`)
		writeJSONQuotedString(&metaSB, atTxt)
		metaSB.WriteString(`,"fields":[{"k":"数据表","v":`)
		writeJSONQuotedString(&metaSB, tbl)
		metaSB.WriteByte('}')
		if keyTxt != "" {
			metaSB.WriteString(`,{"k":"条目","v":`)
			writeJSONQuotedString(&metaSB, keyTxt)
			metaSB.WriteByte('}')
		}
		if atTxt != "" {
			metaSB.WriteString(`,{"k":"时间","v":`)
			writeJSONQuotedString(&metaSB, atTxt)
			metaSB.WriteByte('}')
		}
		metaSB.WriteString(`],"preset":`)
		writeJSONQuotedString(&metaSB, label)
		metaSB.WriteString(`,"row":`)
		writeJSONQuotedString(&metaSB, rowKey)
		metaSB.WriteString(`,"table":`)
		writeJSONQuotedString(&metaSB, tbl)
		metaSB.WriteByte('}')
		out = append(out, DocumentSectionInput{
			Ordinal:       len(out) + 1,
			HeadingPath:   headingPath,
			StartLine:     int(rowID),
			EndLine:       int(rowID),
			Anchor:        "table=" + tbl + "&row=" + rowKey,
			MetaJSON:      metaSB.String(),
			ContentText:   body,
			ContentSHA256: fastContentSHA256(body),
		})
	}
	return out, rows.Err()
}

func scanSQLiteQuery(ctx context.Context, db *sql.DB, tbl, q string) ([]DocumentSectionInput, error) {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil || len(cols) == 0 {
		return nil, err
	}
	out := make([]DocumentSectionInput, 0, 32)
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var bodySB strings.Builder
	var metaSB strings.Builder
	for rows.Next() && len(out) < 1000 {
		clear(vals)
		if rows.Scan(ptrs...) != nil {
			continue
		}
		bodySB.Reset()
		metaSB.Reset()
		metaSB.WriteString(`{"fields":[`)
		fieldCount := 0
		partCount := 0
		for i, c := range cols {
			if vals[i] == nil {
				continue
			}
			var s string
			switch tv := vals[i].(type) {
			case string:
				s = strings.TrimSpace(tv)
			case []byte:
				s = strings.TrimSpace(string(tv))
			case int64:
				s = strconv.FormatInt(tv, 10)
			default:
				s = strings.TrimSpace(fmt.Sprint(tv))
			}
			if s == "" || s == "<nil>" {
				continue
			}
			if partCount > 0 {
				bodySB.WriteString(" | ")
			}
			bodySB.WriteString(c)
			bodySB.WriteString(": ")
			bodySB.WriteString(s)
			partCount++
			if fieldCount < 6 {
				if fieldCount > 0 {
					metaSB.WriteByte(',')
				}
				metaSB.WriteString(`{"k":`)
				writeJSONQuotedString(&metaSB, c)
				metaSB.WriteString(`,"v":`)
				writeJSONQuotedString(&metaSB, s)
				metaSB.WriteByte('}')
				fieldCount++
			}
		}
		if partCount == 0 {
			continue
		}
		body := bodySB.String()
		ord := len(out) + 1
		ordStr := strconv.Itoa(ord)
		metaSB.WriteString(`],"row":`)
		writeJSONQuotedString(&metaSB, ordStr)
		metaSB.WriteString(`,"table":`)
		writeJSONQuotedString(&metaSB, tbl)
		metaSB.WriteByte('}')
		out = append(out, DocumentSectionInput{
			Ordinal:       ord,
			HeadingPath:   "SQLite #" + ordStr,
			StartLine:     ord,
			EndLine:       ord,
			Anchor:        "table=" + tbl + "&row=" + ordStr,
			MetaJSON:      metaSB.String(),
			ContentText:   body,
			ContentSHA256: fastContentSHA256(body),
		})
	}
	return out, rows.Err()
}
