package index

import (
	"bytes"
	"compress/zlib"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

var (
	refPDFStreamRe   = regexp.MustCompile(`(?s)stream\r?\n(.*?)\r?\nendstream`)
	refPDFBTBlockRe  = regexp.MustCompile(`(?s)BT\b(.*?)\bET`)
	refPDFTextOpRe   = regexp.MustCompile(`(\((?:\\.|[^\\()])*\)|<[0-9A-Fa-f\s]+>)\s*(?:Tj|'|\")|\[((?:[^\[\]]|\((?:\\.|[^\\()])*\))*)\]\s*TJ`)
	refPDFArrayStrRe = regexp.MustCompile(`\((?:\\.|[^\\()])*\)|<[0-9A-Fa-f\s]+>`)
)

func referenceExtractPDFPagesPureGo(raw []byte) []string {
	matches := refPDFStreamRe.FindAllSubmatch(raw, -1)
	var pages []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		data := m[1]
		if zr, err := zlib.NewReader(bytes.NewReader(data)); err == nil {
			if uncomp, rerr := io.ReadAll(io.LimitReader(zr, 2<<20)); rerr == nil && len(uncomp) > 0 {
				data = uncomp
			}
			_ = zr.Close()
		}
		blocks := refPDFBTBlockRe.FindAllSubmatch(data, -1)
		if len(blocks) == 0 {
			continue
		}
		var sb strings.Builder
		for _, b := range blocks {
			ops := refPDFTextOpRe.FindAllSubmatch(b[1], -1)
			for _, op := range ops {
				if len(op[1]) > 0 {
					sb.WriteString(referenceDecodePDFToken(op[1]))
				} else if len(op[2]) > 0 {
					for _, tok := range refPDFArrayStrRe.FindAll(op[2], -1) {
						sb.WriteString(referenceDecodePDFToken(tok))
					}
				}
				sb.WriteByte(' ')
			}
			sb.WriteByte('\n')
		}
		if txt := referenceCleanPDFText(sb.String()); txt != "" {
			pages = append(pages, txt)
		}
	}
	return pages
}

func referenceDecodePDFToken(tok []byte) string {
	if len(tok) < 2 {
		return ""
	}
	if tok[0] == '(' && tok[len(tok)-1] == ')' {
		inner := tok[1 : len(tok)-1]
		var out bytes.Buffer
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) {
				i++
				switch inner[i] {
				case 'n':
					out.WriteByte('\n')
				case 'r':
					out.WriteByte('\r')
				case 't':
					out.WriteByte('\t')
				case '(', ')', '\\':
					out.WriteByte(inner[i])
				default:
					out.WriteByte(inner[i])
				}
				continue
			}
			out.WriteByte(inner[i])
		}
		return referenceDecodePDFBytes(out.Bytes())
	}
	if tok[0] == '<' && tok[len(tok)-1] == '>' {
		hexStr := strings.Map(func(r rune) rune {
			if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
				return r
			}
			return -1
		}, string(tok[1:len(tok)-1]))
		if len(hexStr)%2 == 1 {
			hexStr += "0"
		}
		if b, err := hex.DecodeString(hexStr); err == nil {
			return referenceDecodePDFBytes(b)
		}
	}
	return ""
}

func referenceDecodePDFBytes(b []byte) string {
	if len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF {
		u16 := make([]uint16, 0, (len(b)-2)/2)
		for i := 2; i+1 < len(b); i += 2 {
			u16 = append(u16, uint16(b[i])<<8|uint16(b[i+1]))
		}
		return string(utf16.Decode(u16))
	}
	if utf8.Valid(b) {
		return string(b)
	}
	return ""
}

func referenceCleanPDFText(s string) string {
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

func referenceMarkdownExtract(path string, raw []byte) (string, string, string, []DocumentSectionInput) {
	title, _, tags, secs := ParseMarkdownSections(path, string(raw))
	if secs == nil {
		secs = []DocumentSectionInput{}
	}
	for i := range secs {
		if secs[i].EndLine > secs[i].StartLine {
			secs[i].Anchor = fmt.Sprintf("line=%d-%d", secs[i].StartLine, secs[i].EndLine)
		} else {
			secs[i].Anchor = fmt.Sprintf("line=%d", max(secs[i].StartLine, 1))
		}
	}
	return title, tags, "Markdown", secs
}

func referencePlainTextExtract(path string, raw []byte) (string, string, string, []DocumentSectionInput) {
	text := string(raw)
	title := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var secs []DocumentSectionInput
	const chunkLines = 40
	for start := 0; start < len(lines); start += chunkLines {
		end := min(start+chunkLines, len(lines))
		body := strings.TrimSpace(strings.Join(lines[start:end], "\n"))
		if body == "" {
			continue
		}
		secs = append(secs, DocumentSectionInput{
			Ordinal:       len(secs) + 1,
			HeadingPath:   title,
			StartLine:     start + 1,
			EndLine:       end,
			Anchor:        fmt.Sprintf("line=%d-%d", start+1, end),
			ContentText:   body,
			ContentSHA256: ContentSHA256(body),
		})
	}
	return title, "", "文本", secs
}

func buildRealisticMarkdownCorpus(count int) [][]byte {
	out := make([][]byte, count)
	for d := 0; d < count; d++ {
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("---\ntitle: 架构设计规范 %03d\ntags: [architecture, storage, index]\n---\n\n", d))
		sb.WriteString(fmt.Sprintf("# 架构设计规范 %03d\n\n本文件描述多源本地记忆索引在阶段 %d 的增量收敛规则。\n\n", d, d))
		for sec := 0; sec < 12; sec++ {
			sb.WriteString(fmt.Sprintf("## 模块 %02d：增量扫描与定位器\n\n", sec))
			sb.WriteString(fmt.Sprintf("### 子项 %02d.1：字节偏移与哈希校验\n\n", sec))
			for p := 0; p < 5; p++ {
				sb.WriteString(fmt.Sprintf("- 条目 %d-%d-%d：保持跨宿主消息与本地文档章节的一致性定位 (offset=%d)。\n", d, sec, p, (sec+1)*(p+1)*128))
			}
			sb.WriteString("\n```go\nfunc verifyChunk() bool {\n\t# inside code fence is not a heading\n\treturn true\n}\n```\n\n")
		}
		out[d] = []byte(sb.String())
	}
	return out
}

func buildRealisticPlainTextCorpus(count int) [][]byte {
	out := make([][]byte, count)
	for d := 0; d < count; d++ {
		var sb strings.Builder
		for ln := 0; ln < 125; ln++ {
			sb.WriteString(fmt.Sprintf("2026-12-11T10:%02d:%02dZ [doc-%03d] 本地运行日志行 %03d：同步检查点延迟稳定，无丢包。\n", (ln/60)%24, ln%60, d, ln))
		}
		out[d] = []byte(sb.String())
	}
	return out
}

func buildRealisticPDF(docIdx int) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	for obj := 0; obj < 6; obj++ {
		buf.WriteString(fmt.Sprintf("%d 0 obj\n<< /Length 64 /Subtype /Image >>\nstream\n", obj+1))
		for k := 0; k < 64; k++ {
			buf.WriteByte(byte(0x80 + ((docIdx + obj + k) & 0x3F)))
		}
		buf.WriteString("\nendstream\nendobj\n")
	}
	for page := 0; page < 4; page++ {
		content := fmt.Sprintf("BT\n/F1 12 Tf\n72 720 Td\n(Document %03d Page %d \\(Architecture\\)) Tj\n0 -18 Td\n[(Section ) -120 (Alpha-Beta ) <496E646578> ( ) <FEFF4E2D658768C07D22>] TJ\n0 -18 Td\n(Throughput steady at %d ops/sec\\tverified) '\nET", docIdx, page+1, (docIdx+1)*(page+1)*100)
		buf.WriteString(fmt.Sprintf("%d 0 obj\n<< /Length %d >>\nstream\n", 10+page, len(content)))
		if page%2 == 1 {
			var zbuf bytes.Buffer
			zw := zlib.NewWriter(&zbuf)
			_, _ = zw.Write([]byte(content))
			_ = zw.Close()
			buf.Write(zbuf.Bytes())
		} else {
			buf.WriteString(content)
		}
		buf.WriteString("\nendstream\nendobj\n")
	}
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

func buildRealisticPDFCorpus(count int) [][]byte {
	out := make([][]byte, count)
	for i := 0; i < count; i++ {
		out[i] = buildRealisticPDF(i)
	}
	return out
}

func writeSQLiteROFixtureDB(tb testing.TB, dir string, rows int) string {
	tb.Helper()
	dbPath := filepath.Join(dir, fmt.Sprintf("ext_facts_%d.db", rows))
	db, err := sql.Open("sqlite", sqliteURI(dbPath, ""))
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE facts (fact_id TEXT PRIMARY KEY, key TEXT, value TEXT, updated_at TEXT)`); err != nil {
		tb.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	for i := 0; i < rows; i++ {
		ts := fmt.Sprintf("2026-12-11T12:%02d:%02dZ", (i/60)%24, i%60)
		if _, err := tx.Exec(`INSERT INTO facts(fact_id,key,value,updated_at) VALUES (?,?,?,?)`,
			fmt.Sprintf("fact-%04d", i),
			fmt.Sprintf("规则条目-%04d", i),
			fmt.Sprintf("外部只读 SQLite 记忆事实 #%04d：索引吞吐与局部性验证。", i),
			ts); err != nil {
			tb.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return dbPath
}

func TestScaleScannersByteExactParity(t *testing.T) {
	t.Setenv("MNEMON_DISABLE_OCR", "1")
	ctx := context.Background()

	pdfs := buildRealisticPDFCorpus(5)
	pdfs = append(pdfs,
		buildMinimalTestPDF("Simple Page One", "Second Page (escaped) and \\n newline"),
		[]byte("%PDF-1.4\n1 0 obj\nstream\r\nBT (<48 65 6C 6C 6F>) Tj [<414> ( world)] TJ ET\r\nendstream\n%%EOF"),
		[]byte("%PDF-1.4\n1 0 obj\nstream\nnot a text stream at all\nendstream\n%%EOF"),
	)
	for i, raw := range pdfs {
		got := extractPDFPagesPureGo(raw)
		want := referenceExtractPDFPagesPureGo(raw)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("pdf[%d] mismatch:\ngot:  %#v\nwant: %#v", i, got, want)
		}
	}
	rng := rand.New(rand.NewSource(20261212))
	pdfFrags := []string{
		"stream\n", "\nendstream\n", "stream\r\n", "\r\nendstream\n",
		"BT ", " ET ", "BTX", "XET", "BT\n", "\nET",
		"(hello world) Tj ", "(escaped \\( \\[ \\] \\) \\n \\t) ' ", "(quote) \" ",
		"<48656C6C6F> Tj ", "<FEFF4E2D6587> Tj ", "<41 42 4> ' ",
		"[(arr1) -50 <4F4B> ( [bracket] ) (unclosed ] TJ ",
		"[(a) (b)] TJ ", "(not_an_op) ", "[not_tj] ",
	}
	for trial := 0; trial < 500; trial++ {
		var sb strings.Builder
		sb.WriteString("%PDF-1.4\n")
		for k := 0; k < 14; k++ {
			sb.WriteString(pdfFrags[rng.Intn(len(pdfFrags))])
		}
		raw := []byte(sb.String())
		got := extractPDFPagesPureGo(raw)
		want := referenceExtractPDFPagesPureGo(raw)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("random pdf trial %d mismatch:\nraw:  %q\ngot:  %#v\nwant: %#v", trial, string(raw), got, want)
		}
	}

	plainSamples := append(buildRealisticPlainTextCorpus(3),
		[]byte("single line without newline"),
		[]byte("line1\r\nline2\r\n\r\nline4\r\n"),
		[]byte(strings.Repeat("\n", 85)+"after empty chunk\n"),
	)
	sc := markdownTextScanner{}
	for i, raw := range plainSamples {
		p := fmt.Sprintf("/tmp/sample-%d.txt", i)
		gotTitle, gotTags, gotProv, gotSecs, err := sc.Extract(ctx, p, "text/plain", raw)
		if err != nil {
			t.Fatal(err)
		}
		wantTitle, wantTags, wantProv, wantSecs := referencePlainTextExtract(p, raw)
		if gotTitle != wantTitle || gotTags != wantTags || gotProv != wantProv || !reflect.DeepEqual(gotSecs, wantSecs) {
			t.Fatalf("plain[%d] mismatch:\ngot:  %q %q %q %+v\nwant: %q %q %q %+v", i, gotTitle, gotTags, gotProv, gotSecs, wantTitle, wantTags, wantProv, wantSecs)
		}
	}

	mdSamples := append(buildRealisticMarkdownCorpus(2),
		[]byte("---\ntitle: Only Frontmatter\ntags:\n  - alpha\n  - beta\n---\n"),
		[]byte("---\n---"),
		[]byte("Plain paragraph without headings\r\nSecond line\r\n"),
		[]byte("# Single Heading"),
		[]byte(""),
	)
	for i, raw := range mdSamples {
		p := fmt.Sprintf("/tmp/spec-%d.md", i)
		title, tags, prov, secs, err := sc.Extract(ctx, p, "text/markdown", raw)
		if err != nil {
			t.Fatal(err)
		}
		if secs == nil {
			secs = []DocumentSectionInput{}
		}
		wTitle, wTags, wProv, wSecs := referenceMarkdownExtract(p, raw)
		if title != wTitle || tags != wTags || prov != wProv || !reflect.DeepEqual(secs, wSecs) {
			t.Fatalf("markdown[%d] parity mismatch:\ngot:  %q %q %q %+v\nwant: %q %q %q %+v", i, title, tags, prov, secs, wTitle, wTags, wProv, wSecs)
		}
	}

	tmp := t.TempDir()
	dbPath := writeSQLiteROFixtureDB(t, tmp, 25)
	store, err := Open(filepath.Join(tmp, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	rs := RouteStore{StoreID: "parity-ro", Kind: "sqlite_ro", URI: dbPath, Enabled: true}
	res, err := store.SyncSQLiteROStore(ctx, rs)
	if err != nil {
		t.Fatal(err)
	}
	if res.DocsWritten != 1 || res.SectionsWritten != 25 {
		t.Fatalf("unexpected SyncSQLiteROStore result: %+v", res)
	}
	var sampleMeta string
	if err := store.db.QueryRowContext(ctx, `SELECT sec.meta_json FROM idx_doc_sections sec JOIN idx_docs d ON d.doc_id=sec.doc_id WHERE d.store_id='parity-ro' ORDER BY sec.ordinal ASC LIMIT 1`).Scan(&sampleMeta); err != nil {
		t.Fatal(err)
	}
	var parsedMeta map[string]any
	if err := json.Unmarshal([]byte(sampleMeta), &parsedMeta); err != nil {
		t.Fatalf("invalid preset MetaJSON %q: %v", sampleMeta, err)
	}
	remarshaled, _ := json.Marshal(parsedMeta)
	if sampleMeta != string(remarshaled) {
		t.Fatalf("preset MetaJSON canonical mismatch:\ngot:  %s\nwant: %s", sampleMeta, string(remarshaled))
	}

	customRS := RouteStore{
		StoreID: "parity-custom",
		Kind:    "sqlite_ro",
		URI:     dbPath,
		Enabled: true,
		Config:  map[string]any{"query": "SELECT fact_id, key, value FROM facts ORDER BY fact_id ASC LIMIT 10"},
	}
	resCustom, err := store.SyncSQLiteROStore(ctx, customRS)
	if err != nil {
		t.Fatal(err)
	}
	if resCustom.DocsWritten != 1 || resCustom.SectionsWritten != 10 {
		t.Fatalf("unexpected custom SyncSQLiteROStore result: %+v", resCustom)
	}
}

func BenchmarkScaleScannerMarkdown(b *testing.B) {
	ctx := context.Background()
	sc := markdownTextScanner{}
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("MarkdownExtract/n=%d", n), func(b *testing.B) {
			docs := buildRealisticMarkdownCorpus(n)
			paths := make([]string, n)
			for i := range paths {
				paths[i] = fmt.Sprintf("/workspace/docs/spec-%03d.md", i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for j, raw := range docs {
					_, _, _, secs, err := sc.Extract(ctx, paths[j], "text/markdown", raw)
					if err != nil || len(secs) == 0 {
						b.Fatalf("err=%v secs=%d", err, len(secs))
					}
				}
			}
		})
		b.Run(fmt.Sprintf("PlainTextExtract/n=%d", n), func(b *testing.B) {
			docs := buildRealisticPlainTextCorpus(n)
			paths := make([]string, n)
			for i := range paths {
				paths[i] = fmt.Sprintf("/workspace/logs/run-%03d.txt", i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for j, raw := range docs {
					_, _, _, secs, err := sc.Extract(ctx, paths[j], "text/plain", raw)
					if err != nil || len(secs) == 0 {
						b.Fatalf("err=%v secs=%d", err, len(secs))
					}
				}
			}
		})
		b.Run(fmt.Sprintf("SyncLocalDirectory_Unchanged/n=%d", n), func(b *testing.B) {
			dir := b.TempDir()
			docsDir := filepath.Join(dir, "docs")
			if err := os.MkdirAll(docsDir, 0o755); err != nil {
				b.Fatal(err)
			}
			docs := buildRealisticMarkdownCorpus(n)
			for j, raw := range docs {
				if err := os.WriteFile(filepath.Join(docsDir, fmt.Sprintf("spec-%03d.md", j)), raw, 0o644); err != nil {
					b.Fatal(err)
				}
			}
			store, err := Open(filepath.Join(dir, "index.db"))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = store.Close() })
			if _, err := store.SyncLocalDirectory(ctx, "bench-md", "local", docsDir, "", nil); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := store.SyncLocalDirectory(ctx, "bench-md", "local", docsDir, "", nil)
				if err != nil || res.DocsWritten != 0 {
					b.Fatalf("err=%v written=%d", err, res.DocsWritten)
				}
			}
		})
	}
}

func BenchmarkScaleScannerPDF(b *testing.B) {
	b.Setenv("MNEMON_DISABLE_OCR", "1")
	ctx := context.Background()
	sc := pdfContentScanner{}
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("PDFExtractPureGo/n=%d", n), func(b *testing.B) {
			pdfs := buildRealisticPDFCorpus(n)
			paths := make([]string, n)
			for i := range paths {
				paths[i] = fmt.Sprintf("/workspace/pdfs/report-%03d.pdf", i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for j, raw := range pdfs {
					_, _, _, secs, err := sc.Extract(ctx, paths[j], "application/pdf", raw)
					if err != nil || len(secs) != 4 {
						b.Fatalf("err=%v secs=%d", err, len(secs))
					}
				}
			}
		})
	}
}

func BenchmarkScaleScannerSQLiteRO(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{1, 10, 100} {
		rows := 10 * n
		b.Run(fmt.Sprintf("ExtractSections/n=%d", n), func(b *testing.B) {
			dir := b.TempDir()
			extPath := writeSQLiteROFixtureDB(b, dir, rows)
			dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(1500)&_pragma=query_only(ON)", extPath)
			extDB, err := sql.Open("sqlite", dsn)
			if err != nil {
				b.Fatal(err)
			}
			extDB.SetMaxOpenConns(1)
			b.Cleanup(func() { _ = extDB.Close() })
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_, secs, err := extractSQLiteROMemorySections(ctx, extDB, extPath, nil)
				if err != nil || len(secs) != rows {
					b.Fatalf("err=%v secs=%d", err, len(secs))
				}
			}
		})
		b.Run(fmt.Sprintf("SyncSQLiteROStore_Ingest/n=%d", n), func(b *testing.B) {
			dir := b.TempDir()
			extPath := writeSQLiteROFixtureDB(b, dir, rows)
			store, err := Open(filepath.Join(dir, "index.db"))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = store.Close() })
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rs := RouteStore{
					StoreID: fmt.Sprintf("ro-%d", i),
					Kind:    "sqlite_ro",
					Name:    "BenchFacts",
					URI:     extPath,
					Enabled: true,
				}
				res, err := store.SyncSQLiteROStore(ctx, rs)
				if err != nil || res.SectionsWritten != rows {
					b.Fatalf("err=%v res=%+v", err, res)
				}
			}
		})
	}
}
