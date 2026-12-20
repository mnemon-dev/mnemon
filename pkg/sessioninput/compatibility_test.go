package sessioninput

import (
	"archive/zip"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These are semantic witnesses from the native fixtures, not serialization
// digests produced by our decoder. Each registered format must recover the
// named public statement in the specified role through normal directory discovery.
const witnesses = `
aider|user: make the timeout configurable
alma|assistant: Friday is confirmed.
amp|user: Add a created_at column
antigravity|assistant: Put it on Friday.
antigravity-cli|assistant: Put it on Friday.
augure-code|user: Summarize the provider facade.
augure-desktop|user: List the parser files.
chatgpt|assistant: Friday is confirmed.
claude|assistant: Review done.
claude-ai|assistant: Friday is confirmed.
cline|user: Calibrate orbital telescope spectrometer frequency
codebuddy|user: Please inspect the code.
codebuff|user: Add input validation
codex|assistant: fork answer
codex-cloud|assistant: Fixed.
commandcode|user: Inspect server logs
copilot|user: Read the config file
cortex|assistant: It sums order totals per month.
cowork|assistant: hi back
crush|assistant: Friday is confirmed.
cursor|assistant: The repository is ready for inspection.
cursor-ide|user: give me an overview
deepseek-harness|assistant: answer
deepseek-tui|assistant: It is a Go file.
devin|assistant: Friday is confirmed.
direct-api|assistant: Friday is confirmed.
evener|assistant: Hello
factory|user: Add exponential backoff
forge|assistant: Added Forge support.
freebuff|user: Add input validation
freebuff-desktop|assistant: Friday is confirmed.
fx|user: Review widget.go
gemini|user: Fix the login bug
gemini-apps|user: Hold Friday
goose|user: Inspect the authentication flow.
gptme|user: Write a hello world program
grok|assistant: Compatibility checked.
grok-web|assistant: Friday is confirmed.
hermes|user: Fix the flaky date parsing test
icodemate|assistant: beta parser check
iflow|user: 启动app时确保环境变量
junie|assistant: Finished
kilo|assistant: beta parser check
kilo-legacy|user: Review the new parser implementation
kimi|assistant: Found the files.
kimi-work|assistant: Done.
kiro|assistant: Kiro answer
kiro-ide|assistant: New IDE answer
mimocode|assistant: beta parser check
muse|user: Fix the failing login test
muse-personal|user: Please check the synthetic widget inventory
omnigent|user: do the thing
omo|assistant: Looks good!
omp|assistant: Looks good!
open-interpreter|assistant: The directory holds README.md
openclaude|assistant: Applied the fix.
openclaw|assistant: Friday is confirmed.
opencode|user: Plan the change
opencodereview|assistant: I'll review the changes
openhands|assistant: The panic happens during startup.
pi|assistant: Looks good!
piebald|assistant: main first answer
poolside|user: Read the file
posit-assistant|user: How do I load the sales data?
positron|assistant: Use read.csv() function.
prime-agent|assistant: I found the issue.
qclaw|assistant: Friday is confirmed.
qoder|assistant: done
qoderwork|assistant: Friday is confirmed.
qwen|user: Calculate .089
qwenpaw|user: 看下文件
reasonix|assistant: Friday is confirmed.
roocode|user: Fix the bug in main.go
shelley|user: Add a Shelley parser
stepcode|assistant: Looks good!
tau|user: add ruff ty to pyproject.toml
trae|assistant: fallback
traework|assistant: Friday is confirmed.
traex|assistant: The parser files are codex.go and traex.go.
vibe|user: Read the README file
visualstudio-copilot|user: Inspect the project and run tests.
vscode-copilot|user: Read the file
warp|user: Fix the JSON parsing bug
windsurf|assistant: Done
workbuddy|assistant: hi
zcode|assistant: Friday is confirmed.
zed|assistant: Done
zencoder|user: Fix the off-by-one error in pagination.
`

func nativeCorpus(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	z, err := zip.OpenReader("testdata/native-v0.48.0.zip")
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	for _, entry := range z.File {
		if !filepath.IsLocal(entry.Name) {
			t.Fatal("invalid test fixture")
		}
		f, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := bounded(f, 8<<20)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		fixture(t, root, entry.Name, string(b))
	}
	return root
}
func writeExtraFixtures(t *testing.T, root string) {
	t.Helper()
	store := func(kind, name, body string) { fixture(t, root, "supplement/"+kind+"/"+name, body) }
	turns := `{"type":"session","version":3,"id":"friday"}
{"type":"message","id":"u","message":{"role":"user","content":[{"type":"text","text":"Hold Friday"}]}}
{"type":"message","id":"a","parentId":"u","message":{"role":"assistant","content":[{"type":"thinking","thinking":"NEVER-IMPORT"},{"type":"text","text":"Friday is confirmed."}],"stopReason":"stop"}}`
	for _, id := range []string{"direct-api", "openclaw", "qclaw"} {
		store(id, "main/sessions/friday.jsonl", turns)
	}
	store("reasonix", "projects/sample/sessions/friday.jsonl", `{"role":"user","content":"Hold Friday"}
{"role":"assistant","content":"Friday is confirmed."}`)
	store("qoderwork", "proj/11111111-1111-4111-8111-111111111111.jsonl", `{"type":"user","uuid":"u1","message":{"role":"user","content":"Hold Friday"}}
{"type":"assistant","uuid":"a1","parentUuid":"u1","message":{"role":"assistant","content":[{"type":"thinking","thinking":"NEVER-IMPORT"},{"type":"text","text":"Friday is confirmed."}]}}`)
	store("traework", "sess/friday.jsonl", `{"role":"user","content":"Hold Friday"}
{"role":"assistant","content":"Friday is confirmed."}`)
	store("freebuff", "proj/runs/run-1/chat-messages.json", `[{"id":"u1","variant":"user","content":"Add input validation"},{"id":"a1","variant":"ai","blocks":[{"type":"text","content":"Done."}]}]`)
	for _, spec := range []struct {
		id, rel, ddl string
	}{
		{"freebuff-desktop", "proj/desktop-v2.db", `CREATE TABLE threads(id TEXT PRIMARY KEY, project_path TEXT); CREATE TABLE messages(thread_id TEXT, seq INTEGER, role TEXT, parts_json TEXT, ts INTEGER); INSERT INTO threads VALUES('t1','/repo'); INSERT INTO messages VALUES('t1',1,'user','[{"kind":"text","text":"Hold Friday"}]',1700000000000); INSERT INTO messages VALUES('t1',2,'assistant','[{"kind":"thinking","text":"NEVER-IMPORT"},{"kind":"text","text":"Friday is confirmed."}]',1700000001000);`},
		{"alma", "chat_threads.db", `CREATE TABLE chat_messages(id TEXT PRIMARY KEY, thread_id TEXT, role TEXT, message TEXT, created_at INTEGER); INSERT INTO chat_messages VALUES('m1','t1','user','{"role":"user","parts":[{"type":"text","text":"Hold Friday"}]}',1700000000000); INSERT INTO chat_messages VALUES('m2','t1','assistant','{"role":"assistant","parts":[{"type":"reasoning","text":"NEVER-IMPORT"},{"type":"text","text":"Friday is confirmed."}]}',1700000001000);`},
	} {
		dbPath := filepath.Join(root, "supplement", spec.id, spec.rel)
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(spec.ddl); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
	}
	for _, id := range []string{"antigravity", "antigravity-cli"} {
		store(id, "brain/task/.system_generated/logs/transcript.jsonl", `{"step_index":1,"status":"DONE","source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>Move it</USER_REQUEST><ADDITIONAL_METADATA>NEVER-IMPORT"}
{"step_index":2,"status":"DONE","source":"MODEL","type":"PLANNER_RESPONSE","content":"Put it on Friday.","thinking":"NEVER-IMPORT"}`)
	}
	store("devin", "cli/transcripts/friday.json", `{"steps":[{"source":"user","step_id":1,"message":"Hold Friday"},{"source":"agent","step_id":2,"message":[{"type":"thinking","thinking":"NEVER-IMPORT"},{"type":"text","text":"Friday is confirmed."}]}]}`)
	store("chatgpt", "conversations.json", `[{"id":"g","current_node":"a","mapping":{"u":{"id":"u","message":{"id":"u","author":{"role":"user"},"content":{"content_type":"text","parts":["Hold Friday"]}}},"old":{"parent":"u","message":{"author":{"role":"assistant"},"content":{"content_type":"text","parts":["NEVER-IMPORT"]}}},"a":{"parent":"u","message":{"id":"a","author":{"role":"assistant"},"content":{"content_type":"text","parts":["Friday is confirmed."]}}}}}]`)
	store("claude-ai", "conversations.json", `[{"uuid":"c","current_leaf_message_uuid":"a","chat_messages":[{"uuid":"u","sender":"human","text":"Hold Friday"},{"uuid":"old","parent_message_uuid":"u","sender":"assistant","text":"NEVER-IMPORT"},{"uuid":"a","parent_message_uuid":"u","sender":"assistant","content":[{"type":"thinking","thinking":"NEVER-IMPORT"},{"type":"text","text":"Friday is confirmed."}]}]}]`)
	store("grok-web", "responses.json", `{"responses":[{"responseId":"u","sender":"human","message":"Hold Friday","createTime":"2026-01-01T00:00:00Z"},{"responseId":"old","parentResponseId":"u","sender":"assistant","message":"NEVER-IMPORT","partial":true},{"responseId":"a","parentResponseId":"u","sender":"ASSISTANT","message":"Friday is confirmed.","createTime":"2026-01-01T00:00:02Z"}]}`)
	store("gemini-apps", "Takeout/Gemini Apps/MyActivity.html", `<html><head><title>My Activity History</title></head><body><div class="outer-cell"><div class="header-cell"><h3>Gemini Apps</h3><p>Prompted</p><p>Jan 2, 2025, 3:04:05 PM EDT</p></div><div class="content-cell"><p>Hold Friday</p><script>NEVER-IMPORT</script></div></div></body></html>`)
	for _, id := range []string{"crush", "zcode"} {
		dbpath := map[string]string{"crush": "crush.db", "zcode": "db/db.sqlite"}[id]
		src := filepath.Join(root, id, dbpath)
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		path := fixture(t, root, "supplement/"+id+"/"+dbpath, string(b))
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		var statement string
		if id == "crush" {
			statement = `INSERT INTO messages(id,session_id,role,parts,created_at,updated_at,finished_at) VALUES('a','friday','assistant','[{"type":"text","data":{"text":"Friday is confirmed."}}]',1,1,1)`
		} else {
			statement = `INSERT INTO message VALUES('a','friday','2026-01-01','{"role":"assistant"}'); INSERT INTO part VALUES('p','a','friday','2026-01-01','{"type":"text","text":"Friday is confirmed."}')`
		}
		_, err = db.Exec(statement)
		db.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
}
func TestAgentsViewProviderCoverage(t *testing.T) {
	root := nativeCorpus(t)
	writeExtraFixtures(t, root)
	expected := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(witnesses), "\n") {
		id, phrase, ok := strings.Cut(line, "|")
		if !ok || expected[id] != "" {
			t.Fatal(line)
		}
		expected[id] = phrase
	}
	if len(expected) != len(origins) || len(expected) != len(Formats()) {
		t.Fatalf("inventory=%d readers=%d expectations=%d", len(origins), len(Formats()), len(expected))
	}
	for _, f := range Formats() {
		t.Run(f.ID, func(t *testing.T) {
			if _, ok := origins[f.ID]; !ok || expected[f.ID] == "" {
				t.Fatal("missing provider witness")
			}
			var outputs []string
			for _, dir := range []string{filepath.Join(root, f.ID), filepath.Join(root, "supplement", f.ID)} {
				if _, err := os.Stat(dir); os.IsNotExist(err) {
					continue
				}
				result := checkRead(t, f.ID, dir)
				outputs = append(outputs, dialogue(result))
			}
			body := strings.Join(outputs, "\n")
			if !strings.Contains(body, expected[f.ID]) {
				t.Fatalf("missing %q in %s", expected[f.ID], body)
			}
			if strings.Contains(body, "NEVER-IMPORT") {
				t.Fatal("private field or discarded branch entered public text")
			}
			if f.ID == "goose" && strings.Contains(body, "internal context") {
				t.Fatal("model-only row admitted")
			}
		})
	}
}
