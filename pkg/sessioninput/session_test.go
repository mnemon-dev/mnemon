package sessioninput

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

func fixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}
func dialogue(out Result) string {
	var lines []string
	for _, s := range out.Sessions {
		for _, r := range s.Records {
			lines = append(lines, r.Role+": "+r.Content)
		}
	}
	return strings.Join(lines, "\n")
}
func checkRead(t *testing.T, kind, path string) Result {
	t.Helper()
	res, err := Read(t.Context(), kind, path)
	if err != nil {
		t.Fatal(err)
	}
	return res
}
func TestCatalogAndInstalledRoots(t *testing.T) {
	roots := t.TempDir()
	if err := os.MkdirAll(filepath.Join(roots, ".codex", "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := Installed(roots); len(got) != 1 || got[0].ID != "codex" || len(got[0].Roots) != 1 {
		t.Fatalf("installed: %+v", got)
	}
	if len(Formats()) != 88 {
		t.Fatalf("expected 88 provider formats, got %d", len(Formats()))
	}
	for _, f := range Formats() {
		if f.ID == "" || f.Name == "" || len(f.Files) == 0 {
			t.Fatal(f)
		}
	}
}
func TestDSHSurfaceAndUnfinishedTurn(t *testing.T) {
	dir := t.TempDir()
	p := fixture(t, dir, "session.v4.jsonl", strings.Join([]string{
		`{"type":"session","version":4,"id":"demo"}`,
		`{"type":"turn/start","seq":0,"data":{"turn":1}}`,
		`{"type":"user/message","seq":1,"data":{"id":"u1","role":"user","source":{"kind":"user"},"content":[{"type":"text","text":"Monday"}]}}`,
		`{"type":"user/message","seq":2,"surfaceOp":{"op":"replace","startSeq":1,"endSeq":1},"data":{"id":"u2","role":"user","source":{"kind":"user"},"content":[{"type":"text","text":"Friday"}]}}`,
		`{"type":"user/message","seq":3,"data":{"id":"p","role":"user","source":{"kind":"plugin"},"content":"private plugin"}}`,
		`{"type":"assistant/message","seq":4,"data":{"message":{"id":"a","role":"assistant","source":{"kind":"model"},"content":[{"type":"thinking","thinking":"private thought"},{"type":"text","text":"Booked."}]}}}`,
		`{"type":"turn/end","seq":5,"data":{"turn":1}}`,
		`{"type":"turn/start","seq":6,"data":{"turn":2}}`,
		`{"type":"user/message","seq":7,"data":{"role":"user","source":{"kind":"user"},"content":"pending"}}`,
	}, "\n"))
	raw, _ := os.ReadFile(p)
	var compressed bytes.Buffer
	w, err := zstd.NewWriter(&compressed)
	if err != nil {
		t.Fatal(err)
	}
	compressed.Write(w.EncodeAll(raw[:bytes.IndexByte(raw, '\n')+1], nil))
	compressed.Write(w.EncodeAll(raw[bytes.IndexByte(raw, '\n')+1:], nil))
	w.Close()
	p = fixture(t, dir, "other.jsonl.zstd", compressed.String())
	got := checkRead(t, "deepseek-harness", p)
	if dialogue(got) != "user: Friday\nassistant: Booked." || got.Sessions[0].Pending != 1 || len(got.Sessions[0].Withdrawn) != 1 {
		t.Fatalf("%+v", got)
	}
	if r0 := got.Sessions[0].Records[0]; r0.Role != "user" || r0.Content != "Friday" || r0.Title != "" {
		t.Fatalf("expected structured role and clean unprefixed content, got %+v", r0)
	}
}
func TestSelectedBranchAndProviderMarkup(t *testing.T) {
	p := fixture(t, t.TempDir(), "log.jsonl", strings.Join([]string{
		`{"type":"user","uuid":"u","sessionId":"s","message":{"role":"user","content":"<ide_selection>private file</ide_selection>\n\nKeep this code: print(42)"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u","sessionId":"s","message":{"role":"assistant","content":"discarded branch"}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u","sessionId":"s","message":{"role":"assistant","content":[{"type":"thinking","text":"private"},{"type":"text","text":"revised reply"}]}}`,
	}, "\n"))
	got := checkRead(t, "claude", p)
	if dialogue(got) != "user: Keep this code: print(42)\nassistant: revised reply" || len(got.Sessions[0].Withdrawn) != 1 {
		t.Fatalf("%+v", got)
	}
}
func TestUnicodeChunksMaskingAndCancellation(t *testing.T) {
	body := strings.Repeat("中文🙂", 25000) + "\x00 token sk-" + strings.Repeat("x", 30)
	tr := transcript{id: "odd/id"}
	tr.public("unique", "assistant", body, "", true)
	s := tr.session("claude", "file")
	if len(s.Records) < 2 {
		t.Fatal("long message not split")
	}
	var joined strings.Builder
	for _, r := range s.Records {
		if r.Role != "assistant" || len(r.Content) > 100000 || !utf8.ValidString(r.Content) || strings.ContainsRune(r.Content, 0) {
			t.Fatal("invalid Source record")
		}
		joined.WriteString(r.Content)
	}
	if strings.Contains(joined.String(), "sk-") || !strings.HasSuffix(joined.String(), "token [secret]") {
		t.Fatal("secret masking or splitting failed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Read(ctx, "claude", t.TempDir()); err == nil {
		t.Fatal("missing cancellation")
	}
}
func TestMalformedInputIsVisible(t *testing.T) {
	p := fixture(t, t.TempDir(), "session.jsonl", "{\"role\":\"assistant\",\"content\":\"done\"}\n{torn")
	r := checkRead(t, "hermes", p)
	if dialogue(r) != "assistant: done" || len(r.Diagnostics) != 1 || r.Diagnostics[0].Line != 2 {
		t.Fatal(r)
	}
}
