package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVersion(t *testing.T) {
	for _, arg := range []string{"--version", "-v"} {
		var out, errBuf bytes.Buffer
		code := run([]string{arg}, &out, &errBuf)
		if code != 0 || errBuf.Len() != 0 || out.String() != "mnemon-index version "+version+"\n" {
			t.Fatalf("%s: code=%d stdout=%q stderr=%q", arg, code, out.String(), errBuf.String())
		}
	}
}

func TestCLIAllFourVerbs(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	ws := filepath.Join(tmp, "proj-cli")
	logDir := filepath.Join(tmp, "codex")
	if err := os.MkdirAll(logDir, 0700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "rollout-cli.jsonl")
	content := strings.Join([]string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-04T10:00:00Z","payload":{"id":"cli-s1","cwd":%q}}`, ws),
		`{"type":"event_msg","timestamp":"2026-12-04T10:01:00Z","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","timestamp":"2026-12-04T10:01:05Z","payload":{"type":"user_message","id":"m1","message":"CLI test: 灰度 10% verified"}}`,
		`{"type":"event_msg","timestamp":"2026-12-04T10:01:10Z","payload":{"type":"agent_message","id":"m2","message":"Confirmed 10%."}}`,
		`{"type":"event_msg","timestamp":"2026-12-04T10:01:15Z","payload":{"type":"task_complete"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	sourcesJSON, _ := json.Marshal([]map[string]any{{"agent": "codex", "roots": []string{logDir}}})

	var out, errBuf bytes.Buffer
	if code := run([]string{"sync", "--db", dbPath, "--priority-cwd", ws, "--sources-json", string(sourcesJSON)}, &out, &errBuf); code != 0 {
		t.Fatalf("sync failed code=%d stderr=%s", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"query", "--db", dbPath, "--cwd", ws, "--sql", "SELECT message_uid, dialogue_text FROM messages WHERE role='user'"}, &out, &errBuf); code != 0 {
		t.Fatalf("query failed code=%d stderr=%s", code, errBuf.String())
	}
	var qRes map[string]any
	if err := json.Unmarshal(out.Bytes(), &qRes); err != nil {
		t.Fatalf("query json decode: %v raw=%s", err, out.String())
	}
	if int(qRes["rowCount"].(float64)) != 1 {
		t.Fatalf("expected 1 row, got %+v", qRes)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"resolve", "--db", dbPath, "--uid", "session://codex/cli-s1#user/m1", "--context", "1"}, &out, &errBuf); code != 0 {
		t.Fatalf("resolve failed code=%d stderr=%s", code, errBuf.String())
	}
	var rRes map[string]any
	if err := json.Unmarshal(out.Bytes(), &rRes); err != nil || rRes["status"] != "verified" {
		t.Fatalf("resolve unexpected: err=%v res=%+v", err, rRes)
	}

	out.Reset()
	errBuf.Reset()
	if code := run([]string{"status", "--db", dbPath, "--repair", "--formats", "--home", tmp}, &out, &errBuf); code != 0 {
		t.Fatalf("status failed code=%d stderr=%s", code, errBuf.String())
	}
	var sRes map[string]any
	if err := json.Unmarshal(out.Bytes(), &sRes); err != nil || int(sRes["messages"].(float64)) != 2 {
		t.Fatalf("status unexpected: err=%v res=%+v", err, sRes)
	}
}

func TestCLIQueryServeStdioCacheReuse(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	ws := filepath.Join(tmp, "proj-stdio")
	logDir := filepath.Join(tmp, "codex")
	if err := os.MkdirAll(logDir, 0700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "rollout-stdio.jsonl")
	content := strings.Join([]string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-04T10:00:00Z","payload":{"id":"stdio-s1","cwd":%q}}`, ws),
		`{"type":"event_msg","timestamp":"2026-12-04T10:01:05Z","payload":{"type":"user_message","id":"m1","message":"Persistent worker test: 10% canary rollout"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	sourcesJSON, _ := json.Marshal([]map[string]any{{"agent": "codex", "roots": []string{logDir}}})

	var syncOut, syncErr bytes.Buffer
	if code := run([]string{"sync", "--db", dbPath, "--priority-cwd", ws, "--sources-json", string(sourcesJSON)}, &syncOut, &syncErr); code != 0 {
		t.Fatalf("sync failed: %s", syncErr.String())
	}

	req1, _ := json.Marshal(map[string]any{"id": "q1", "cwd": ws, "sql": "SELECT COUNT(*) AS n FROM messages"})
	req2, _ := json.Marshal(map[string]any{"id": "q2", "cwd": ws, "sql": "SELECT message_uid FROM messages"})
	req3, _ := json.Marshal(map[string]any{"id": "q3", "cwd": ws, "sql": "DELETE FROM messages"})
	stdin := bytes.NewBufferString(string(req1) + "\n" + string(req2) + "\n" + string(req3) + "\n")

	var out, errBuf bytes.Buffer
	if code := runWithIO([]string{"query", "--serve-stdio", "--db", dbPath}, stdin, &out, &errBuf); code != 0 {
		t.Fatalf("serve-stdio failed code=%d stderr=%s", code, errBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 NDJSON response lines, got %d:\n%s", len(lines), out.String())
	}
	var r1, r2, r3 stdioQueryResponse
	if err := json.Unmarshal([]byte(lines[0]), &r1); err != nil || r1.Error != "" || r1.Result == nil {
		t.Fatalf("r1 unexpected: %+v err=%v", r1, err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &r2); err != nil || r2.Error != "" || r2.Result == nil {
		t.Fatalf("r2 unexpected: %+v err=%v", r2, err)
	}
	if !r2.Result.CacheHit {
		t.Fatalf("expected 2nd query on same workspace to hit warm :memory: cache, got cacheHit=false")
	}
	if err := json.Unmarshal([]byte(lines[2]), &r3); err != nil || r3.Error == "" {
		t.Fatalf("expected DELETE rejected by sqlguard lexical gate, got %+v", r3)
	}
}

func TestCLIDiscoverCatalogAndSkipGeminiAntigravityCollision(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex", "sessions")
	dshDir := filepath.Join(home, ".dsh", "sessions", "ws-1")
	agyFixture := filepath.Join(home, ".gemini", "antigravity", "brain", "abc", "scratch", "tmp", "proj", "chats")
	for _, d := range []string{codexDir, dshDir, agyFixture} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(codexDir, "rollout-1.jsonl"), []byte("{}\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dshDir, "session.v4.jsonl.zstd"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(agyFixture, "session-fake.json"), []byte("{}"), 0o600)

	var out, errBuf bytes.Buffer
	if code := run([]string{"discover", "--home", home, "--scan"}, &out, &errBuf); code != 0 {
		t.Fatalf("discover failed code=%d stderr=%s", code, errBuf.String())
	}
	var rep discoverReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode discover: %v raw=%s", err, out.String())
	}
	if len(rep.Catalog) < 80 {
		t.Fatalf("expected >=80 catalog formats, got %d", len(rep.Catalog))
	}
	byID := map[string]discoverDetectedEntry{}
	for _, d := range rep.Detected {
		byID[d.ID] = d
	}
	if byID["codex"].MatchedFiles != 1 {
		t.Fatalf("expected codex matchedFiles=1, got %+v", byID["codex"])
	}
	if byID["deepseek-harness"].MatchedFiles != 1 {
		t.Fatalf("expected deepseek-harness matchedFiles=1, got %+v", byID["deepseek-harness"])
	}
	if byID["gemini"].MatchedFiles != 0 {
		t.Fatalf("expected gemini to skip .gemini/antigravity subtree, got %+v", byID["gemini"])
	}
}
