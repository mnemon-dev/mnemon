package index

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func buildMinimalTestPDF(pageTexts ...string) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	for i, txt := range pageTexts {
		stream := "BT /F1 12 Tf 72 720 Td (" + strings.ReplaceAll(txt, ")", "\\)") + ") Tj ET"
		buf.WriteString("% page\n")
		buf.WriteString(strings.Repeat(" ", i))
		buf.WriteString("stream\n")
		buf.WriteString(stream)
		buf.WriteString("\nendstream\n")
	}
	buf.WriteString("%%EOF\n")
	return buf.Bytes()
}

func buildMinimalTestPNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 245, G: 242, B: 235, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func TestLocalDirectoryMultimodalScanners(t *testing.T) {
	t.Setenv("MNEMON_DISABLE_OCR", "1")
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := Open(filepath.Join(tmp, "index.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	dir := filepath.Join(tmp, "docs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mdPath := filepath.Join(dir, "kyoto.md")
	pdfPath := filepath.Join(dir, "kikunoi-confirm.pdf")
	imgPath := filepath.Join(dir, "jr-ticket.png")

	if err := os.WriteFile(mdPath, []byte("# Kyoto Plan\n\n## Morning\nVisit Tofukuji at 07:10.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pdfPath, buildMinimalTestPDF("Booking Reference KKN-1115", "No shellfish kaiseki matsutake duck menu confirmed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imgPath, buildMinimalTestPNG(64, 32), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := store.SyncLocalDirectory(ctx, "dir-kyoto", "dev-1", dir, "", nil)
	if err != nil {
		t.Fatalf("SyncLocalDirectory failed: %v", err)
	}
	if res.DocsWritten != 3 {
		t.Fatalf("expected 3 docs (md+pdf+png), got %d (sections=%d)", res.DocsWritten, res.SectionsWritten)
	}

	var pdfSecUID string
	if err := store.db.QueryRowContext(ctx, `SELECT sec.section_uid FROM idx_doc_sections sec JOIN idx_docs d ON d.doc_id=sec.doc_id WHERE d.mime='application/pdf' AND sec.anchor='page=2'`).Scan(&pdfSecUID); err != nil {
		t.Fatalf("expected pdf page=2 section: %v", err)
	}
	pdfRes, err := store.Resolve(ctx, ResolveRequest{MessageUID: pdfSecUID, ContextLines: 1})
	if err != nil {
		t.Fatalf("resolve pdf section: %v", err)
	}
	if pdfRes.MIME != "application/pdf" || pdfRes.Anchor != "page=2" || !strings.HasPrefix(pdfRes.URI, "file://") || pdfRes.Status != "verified" {
		t.Fatalf("unexpected pdf resolve result: %+v", pdfRes)
	}
	if !strings.Contains(pdfRes.Quote, "matsutake") || len(pdfRes.ContextBefore) != 1 {
		t.Fatalf("expected matsutake quote and 1 before page, got quote=%q before=%d", pdfRes.Quote, len(pdfRes.ContextBefore))
	}

	var imgSecUID string
	if err := store.db.QueryRowContext(ctx, `SELECT sec.section_uid FROM idx_doc_sections sec JOIN idx_docs d ON d.doc_id=sec.doc_id WHERE d.mime='image/png'`).Scan(&imgSecUID); err != nil {
		t.Fatalf("expected png section: %v", err)
	}
	imgRes, err := store.Resolve(ctx, ResolveRequest{MessageUID: imgSecUID})
	if err != nil {
		t.Fatalf("resolve image section: %v", err)
	}
	if imgRes.MIME != "image/png" || imgRes.Status != "verified" || !strings.Contains(imgRes.Quote, "64×32") {
		t.Fatalf("unexpected image resolve result: %+v", imgRes)
	}

	res2, err := store.SyncLocalDirectory(ctx, "dir-kyoto", "dev-1", dir, "", nil)
	if err != nil {
		t.Fatalf("second sync failed: %v", err)
	}
	if res2.DocsWritten != 0 {
		t.Fatalf("expected 0 docs written on unchanged dir, got %d", res2.DocsWritten)
	}
}

func TestSQLiteROMemoryDBPresetsAndSafety(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := Open(filepath.Join(tmp, "index.db"))
	if err != nil {
		t.Fatalf("open index store: %v", err)
	}
	defer store.Close()

	mnemonDBPath := filepath.Join(tmp, "mnemon.db")
	mdb, err := sql.Open("sqlite", mnemonDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = mdb.Exec(`CREATE TABLE insights (id TEXT PRIMARY KEY, content TEXT, category TEXT, updated_at TEXT);
		INSERT INTO insights VALUES ('ins-1', 'Prefer quiet early morning temple walks in Kyoto', 'travel', '2026-12-01T08:00:00Z');`)
	if err != nil {
		t.Fatal(err)
	}
	_ = mdb.Close()

	holoDBPath := filepath.Join(tmp, "holographic.db")
	hdb, err := sql.Open("sqlite", holoDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = hdb.Exec(`CREATE TABLE facts (fact_id TEXT PRIMARY KEY, key TEXT, value TEXT, updated_at TEXT);
		INSERT INTO facts VALUES ('f-1', 'Allergy', 'No shellfish in Japanese kaiseki meals', '2026-12-02T09:00:00Z');`)
	if err != nil {
		t.Fatal(err)
	}
	_ = hdb.Close()

	mem0DBPath := filepath.Join(tmp, "history.db")
	zdb, err := sql.Open("sqlite", mem0DBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = zdb.Exec(`CREATE TABLE history (id TEXT PRIMARY KEY, memory_id TEXT, prev_value TEXT, new_value TEXT, event TEXT, updated_at TEXT);
		INSERT INTO history VALUES ('h-1', 'mem-9', '6 days', '8 days Kansai trip with Kumano Kodo', 'UPDATE', '2026-12-03T10:00:00Z');
		INSERT INTO history VALUES ('h-2', 'mem-old', 'old', 'should skip deleted', 'DELETE', '2026-12-03T11:00:00Z');`)
	if err != nil {
		t.Fatal(err)
	}
	_ = zdb.Close()

	for _, tc := range []struct {
		id, path, wantProvider, wantAnchorSub string
		wantSections                          int
	}{
		{"st-mnemon", mnemonDBPath, "Mnemon", "table=insights&row=ins-1", 1},
		{"st-holo", holoDBPath, "Holographic", "table=facts&row=f-1", 1},
		{"st-mem0", mem0DBPath, "Mem0", "table=history&row=h-1", 1},
	} {
		rs := RouteStore{StoreID: tc.id, Kind: "sqlite_ro", URI: tc.path, Enabled: true}
		ir, serr := store.SyncSQLiteROStore(ctx, rs)
		if serr != nil {
			t.Fatalf("SyncSQLiteROStore(%s) failed: %v", tc.id, serr)
		}
		if ir.SectionsWritten != tc.wantSections {
			t.Fatalf("%s: expected %d section, got %d", tc.id, tc.wantSections, ir.SectionsWritten)
		}
		var secUID, provider, anchor string
		if err := store.db.QueryRowContext(ctx, `SELECT sec.section_uid, d.provider, sec.anchor FROM idx_doc_sections sec JOIN idx_docs d ON d.doc_id=sec.doc_id WHERE d.store_id=?`, tc.id).Scan(&secUID, &provider, &anchor); err != nil {
			t.Fatalf("%s: query indexed section: %v", tc.id, err)
		}
		if provider != tc.wantProvider || anchor != tc.wantAnchorSub {
			t.Fatalf("%s: got provider=%q anchor=%q, want %q / %q", tc.id, provider, anchor, tc.wantProvider, tc.wantAnchorSub)
		}
		res, rerr := store.Resolve(ctx, ResolveRequest{MessageUID: secUID})
		if rerr != nil || res.MIME != "application/vnd.sqlite3" || res.Status != "verified" {
			t.Fatalf("%s: resolve failed: err=%v res=%+v", tc.id, rerr, res)
		}
	}

	irSkip, err := store.SyncSQLiteROStore(ctx, RouteStore{StoreID: "st-mnemon", Kind: "sqlite_ro", URI: mnemonDBPath, Enabled: true})
	if err != nil || irSkip.DocsWritten != 0 {
		t.Fatalf("expected unchanged sqlite_ro skip (0 docs), got err=%v docs=%d", err, irSkip.DocsWritten)
	}

	if _, err := store.SyncSQLiteROStore(ctx, RouteStore{
		StoreID: "st-bad", Kind: "sqlite_ro", URI: mnemonDBPath, Enabled: true,
		Config: map[string]any{"query": "DELETE FROM insights"},
	}); err == nil {
		t.Fatalf("expected mutating custom query to be rejected")
	}
}

func TestPortableVLMImageIndexing(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := Open(filepath.Join(tmp, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	docsDir := filepath.Join(tmp, "img_docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 24, 16))
	img.Set(1, 1, color.RGBA{R: 120, G: 200, B: 80, A: 255})
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, img)
	if err := os.WriteFile(filepath.Join(docsDir, "diagram.png"), pngBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MNEMON_VLM_URL", "")
	t.Setenv("MNEMON_VLM_MODEL", "")
	t.Setenv("MNEMON_LOCAL_OCR_FALLBACK", "0")
	if _, err := store.SyncLocalDirectory(ctx, "st-img", "dev-1", docsDir, "", nil); err != nil {
		t.Fatal(err)
	}
	var provider1, content1 string
	if err := store.db.QueryRowContext(ctx, `SELECT d.provider, s.content_text FROM idx_doc_sections s JOIN idx_docs d ON d.doc_id=s.doc_id WHERE d.store_id='st-img'`).Scan(&provider1, &content1); err != nil {
		t.Fatal(err)
	}
	if provider1 != "图片" || !strings.Contains(content1, "24×16") {
		t.Fatalf("expected portable metadata first, got provider=%q content=%q", provider1, content1)
	}

	var sawImageURL bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		if strings.Contains(string(raw), "data:image/png;base64,") {
			sawImageURL = true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": "架构图：Mnemon 联邦来源协议，连接本机索引与标准 MCP。"}},
			},
		})
	}))
	defer srv.Close()

	t.Setenv("MNEMON_VLM_URL", srv.URL)
	t.Setenv("MNEMON_VLM_MODEL", "deepseek-ai/DeepSeek-OCR")
	t.Setenv("MNEMON_VLM_KEY", "test-vlm-key")
	if _, err := store.SyncLocalDirectory(ctx, "st-img", "dev-1", docsDir, "", nil); err != nil {
		t.Fatal(err)
	}
	if !sawImageURL {
		t.Fatalf("expected portable VLM request to include base64 image_url payload")
	}
	var provider2, content2 string
	if err := store.db.QueryRowContext(ctx, `SELECT d.provider, s.content_text FROM idx_doc_sections s JOIN idx_docs d ON d.doc_id=s.doc_id WHERE d.store_id='st-img'`).Scan(&provider2, &content2); err != nil {
		t.Fatal(err)
	}
	if provider2 != "VLM" || !strings.Contains(content2, "联邦来源协议") {
		t.Fatalf("expected upgraded VLM content, got provider=%q content=%q", provider2, content2)
	}
}

func TestSyncLocalDirectoryMoveModifyDeleteAndResolve(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := Open(filepath.Join(tmp, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	docsDir := filepath.Join(tmp, "docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	origPath := filepath.Join(docsDir, "spec.md")
	origBody := "# Architecture Spec\n\nPrimary transport is gRPC with HTTP/2.\n"
	if err := os.WriteFile(origPath, []byte(origBody), 0o644); err != nil {
		t.Fatal(err)
	}
	res1, err := store.SyncLocalDirectory(ctx, "st-docs", "dev-1", docsDir, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res1.DocsWritten != 1 {
		t.Fatalf("expected 1 doc written, got %+v", res1)
	}
	var origDocID, secUID string
	if err := store.db.QueryRowContext(ctx, `SELECT d.doc_id, s.section_uid FROM idx_doc_sections s JOIN idx_docs d ON d.doc_id=s.doc_id WHERE d.store_id='st-docs'`).Scan(&origDocID, &secUID); err != nil {
		t.Fatal(err)
	}

	movedPath := filepath.Join(docsDir, "architecture-v2.md")
	if err := os.Rename(origPath, movedPath); err != nil {
		t.Fatal(err)
	}
	resMove, err := store.SyncLocalDirectory(ctx, "st-docs", "dev-1", docsDir, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resMove.DocsMoved != 1 || resMove.DocsDeleted != 0 {
		t.Fatalf("expected 1 moved / 0 deleted, got %+v", resMove)
	}
	var afterMoveDocID, afterMovePath string
	if err := store.db.QueryRowContext(ctx, `SELECT doc_id, path FROM idx_docs WHERE store_id='st-docs'`).Scan(&afterMoveDocID, &afterMovePath); err != nil {
		t.Fatal(err)
	}
	if afterMoveDocID != origDocID || afterMovePath != movedPath {
		t.Fatalf("expected doc_id preserved (%s) and path=%s, got doc_id=%s path=%s", origDocID, movedPath, afterMoveDocID, afterMovePath)
	}
	resolvedMoved, err := store.Resolve(ctx, ResolveRequest{MessageUID: secUID})
	if err != nil {
		t.Fatal(err)
	}
	if resolvedMoved.Status != "verified" || resolvedMoved.SourcePath != movedPath {
		t.Fatalf("expected verified resolve at moved path, got status=%s path=%s", resolvedMoved.Status, resolvedMoved.SourcePath)
	}

	modBody := "# Architecture Spec\n\nPrimary transport switched to QUIC over HTTP/3.\n"
	if err := os.WriteFile(movedPath, []byte(modBody), 0o644); err != nil {
		t.Fatal(err)
	}
	resolvedDrift, err := store.Resolve(ctx, ResolveRequest{MessageUID: secUID})
	if err != nil {
		t.Fatal(err)
	}
	if resolvedDrift.Status != "modified" {
		t.Fatalf("expected modified status before resync, got %+v", resolvedDrift)
	}
	resMod, err := store.SyncLocalDirectory(ctx, "st-docs", "dev-1", docsDir, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resMod.DocsWritten != 1 {
		t.Fatalf("expected 1 doc updated after modify, got %+v", resMod)
	}

	if err := os.Remove(movedPath); err != nil {
		t.Fatal(err)
	}
	resolvedGone, err := store.Resolve(ctx, ResolveRequest{MessageUID: secUID})
	if err != nil {
		t.Fatal(err)
	}
	if resolvedGone.Status != "missing" {
		t.Fatalf("expected missing status for deleted markdown before resync, got %+v", resolvedGone)
	}
	resDel, err := store.SyncLocalDirectory(ctx, "st-docs", "dev-1", docsDir, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resDel.DocsDeleted != 1 {
		t.Fatalf("expected 1 doc deleted, got %+v", resDel)
	}
	var cnt int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM idx_doc_sections WHERE doc_id=?`, origDocID).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("expected 0 remaining doc sections after delete, got %d", cnt)
	}
}

func TestSyncSQLiteROStoreDeletedPurgesIndex(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := Open(filepath.Join(tmp, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	extDir := filepath.Join(tmp, "ext")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extDBPath := filepath.Join(extDir, "mem0.db")
	extDB, err := sql.Open("sqlite", extDBPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := extDB.Exec(`CREATE TABLE memories (id TEXT PRIMARY KEY, memory TEXT); INSERT INTO memories VALUES ('m1','Always use strict JSON schemas');`); err != nil {
		t.Fatal(err)
	}
	_ = extDB.Close()

	rs := RouteStore{StoreID: "sq-mem0", Kind: "sqlite_ro", Name: "Mem0", DeviceID: "dev-1", URI: extDBPath, Enabled: true}
	res1, err := store.SyncSQLiteROStore(ctx, rs)
	if err != nil {
		t.Fatal(err)
	}
	if res1.DocsWritten != 1 || res1.SectionsWritten < 1 {
		t.Fatalf("expected sqlite doc indexed, got %+v", res1)
	}
	if err := os.Remove(extDBPath); err != nil {
		t.Fatal(err)
	}
	resDel, err := store.SyncSQLiteROStore(ctx, rs)
	if err != nil {
		t.Fatal(err)
	}
	if resDel.DocsDeleted != 1 {
		t.Fatalf("expected 1 sqlite doc deleted, got %+v", resDel)
	}
	var secCnt int
	var stStatus string
	_ = store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM idx_doc_sections`).Scan(&secCnt)
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM idx_route_stores WHERE store_id='sq-mem0'`).Scan(&stStatus)
	if secCnt != 0 || stStatus != "missing" {
		t.Fatalf("expected 0 sections and store status=missing, got secCnt=%d status=%q", secCnt, stStatus)
	}
}

func TestResolveVirtualEdgeSessionSkipsLocalStat(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := Open(filepath.Join(tmp, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	_, err = store.CommitIngest(ctx, IngestBatch{
		DeviceID: "dev-shanghai",
		StoreID:  "edge-dev-shanghai",
		Sessions: []SessionInput{{
			SessionUID:      "claude:dev-shanghai:s1",
			Agent:           "claude",
			NativeSessionID: "s1.jsonl",
			CWD:             "/workspace/nebula-db",
			Messages: []MessageInput{{
				MessageUID:    "edge:abc:1:def",
				NativeMsgID:   "m1",
				Role:          "user",
				TurnKind:      "human",
				CreatedAt:     "2026-12-10T01:00:00Z",
				DialogueText:  "NebulaDB uses Multi-Raft and zstd level 3 WAL compression.",
				Ordinal:       1,
				LocatorKind:   "jsonl_offset",
				SourceLocator: `{"byteOffset":0,"byteLen":128}`,
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := store.Resolve(ctx, ResolveRequest{MessageUID: "edge:abc:1:def"})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeviceID != "dev-shanghai" || res.StoreID != "edge-dev-shanghai" {
		t.Fatalf("resolved wrong origin: device=%q store=%q", res.DeviceID, res.StoreID)
	}
	if res.Status != "verified" || !strings.HasPrefix(res.URI, "edge://") {
		t.Fatalf("expected verified virtual edge session with edge:// URI, got status=%q uri=%q", res.Status, res.URI)
	}
}

func mappedFontPDF() []byte {
	const cmap = `/CIDInit /ProcSet findresource begin
12 dict begin begincmap
/CIDSystemInfo << /Registry (Adobe) /Ordering (UCS) /Supplement 0 >> def
/CMapName /Adobe-Identity-UCS def /CMapType 2 def
1 begincodespacerange <0000> <FFFF> endcodespacerange
4 beginbfchar <0041> <5929> <0042> <6C14> <0043> <6674> <0044> <6717> endbfchar
endcmap CMapName currentdict /CMap defineresource pop end end`
	stream := func(s string) string { return fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(s), s) }
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 400] /Resources << /Font << /F1 4 0 R >> >> /Contents 6 0 R >>",
		"<< /Type /Font /Subtype /Type0 /BaseFont /Example /Encoding /Identity-H /DescendantFonts [5 0 R] /ToUnicode 7 0 R >>",
		"<< /Type /Font /Subtype /CIDFontType2 /BaseFont /Example /CIDSystemInfo << /Registry (Adobe) /Ordering (Identity) /Supplement 0 >> /FontDescriptor 8 0 R /CIDToGIDMap /Identity /DW 1000 >>",
		stream("BT /F1 12 Tf 30 250 Td <0041004200430044> Tj ET"), stream(cmap),
		"<< /Type /FontDescriptor /FontName /Example /Flags 4 /FontBBox [0 -200 1000 800] /ItalicAngle 0 /Ascent 800 /Descent -200 /CapHeight 710 /StemV 90 >>",
	}
	var doc, xref bytes.Buffer
	doc.WriteString("%PDF-1.5\n")
	fmt.Fprintf(&xref, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i, obj := range objects {
		fmt.Fprintf(&xref, "%010d 00000 n \n", doc.Len())
		fmt.Fprintf(&doc, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	offset := doc.Len()
	doc.Write(xref.Bytes())
	fmt.Fprintf(&doc, "trailer\n<< /Root 1 0 R /Size %d >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, offset)
	return doc.Bytes()
}

func TestPDFTextLayerIsIndependentOfImageOCR(t *testing.T) {
	t.Setenv("MNEMON_DISABLE_OCR", "1")
	dir := t.TempDir()
	path := filepath.Join(dir, "notes.pdf")
	if err := os.WriteFile(path, mappedFontPDF(), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	syncDir := func(writes int) {
		t.Helper()
		got, err := db.SyncLocalDirectory(t.Context(), "library", "desk", dir, "", nil)
		if err != nil || int(got.DocsWritten) != writes {
			t.Fatal(got, err)
		}
	}
	syncDir(1)
	var text string
	if err := db.db.QueryRow("SELECT content_text FROM idx_doc_sections").Scan(&text); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("pdftotext"); err == nil || runtime.GOOS == "darwin" {
		if strings.Join(strings.Fields(text), "") != "天气晴朗" {
			t.Fatalf("font glyphs used as text: %q", text)
		}
	} else if !strings.Contains(text, "notes.pdf") {
		t.Fatalf("presented glyph codes without a decoder: %q", text)
	}
	syncDir(0)
	if _, err := db.db.Exec(`UPDATE idx_doc_sections SET meta_json='{"page":1,"mime":"application/pdf"}'`); err != nil {
		t.Fatal(err)
	}
	syncDir(1)
	syncDir(0)
}

func TestPDFPageBoundKeepsUTF8(t *testing.T) {
	raw := buildMinimalTestPDF(strings.Repeat("雪", 3000))
	_, _, _, sections, err := (pdfContentScanner{}).Extract(t.Context(), "plain.pdf", "application/pdf", raw)
	if err != nil || len(sections) != 1 || len(sections[0].ContentText) > 8000 || !utf8.ValidString(sections[0].ContentText) {
		t.Fatal("invalid page boundary", err)
	}
}
