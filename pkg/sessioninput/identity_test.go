package sessioninput

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Independent oracle: the released provider's Discover + Parse output on its own corpus.
// Aider's path-derived IDs are bound to the current temporary fixture path.
func TestNativeIdentityAgainstReleasedProviders(t *testing.T) {
	root := nativeCorpus(t)
	data, err := os.ReadFile("testdata/provider-identities-v0.48.0.tsv")
	if err != nil {
		t.Fatal(err)
	}
	type lineage struct{ parent, relation string }
	expected := map[string]map[string]lineage{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) < 2 || len(fields) > 4 {
			t.Fatalf("invalid fixture row: %q", line)
		}
		format, id := fields[0], fields[1]
		if strings.HasPrefix(id, "aider-path-hash|") {
			v := strings.Split(id, "|")
			file := filepath.Join(root, format, v[1])
			file, err = filepath.EvalSymlinks(file)
			if err != nil {
				t.Fatal(err)
			}
			id = fmt.Sprintf("%x", sha256.Sum256([]byte(file+"\x00"+v[2]+"\x00"+v[3])))
		}
		l := lineage{}
		if len(fields) > 2 {
			l.parent = fields[2]
		}
		if len(fields) > 3 {
			l.relation = fields[3]
		}
		if expected[format] == nil {
			expected[format] = map[string]lineage{}
		}
		expected[format][id] = l
	}
	// Some upstream fixture directories have no admitted session.
	for _, f := range Formats() {
		dir := filepath.Join(root, f.ID)
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			continue
		}
		t.Run(f.ID, func(t *testing.T) {
			inv, err := Inspect(t.Context(), f.ID, dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(inv.Sessions) != len(expected[f.ID]) {
				t.Errorf("found %d sessions, reference %d", len(inv.Sessions), len(expected[f.ID]))
			}
			for _, s := range inv.Sessions {
				want, ok := expected[f.ID][s.ID]
				if !ok {
					t.Errorf("unexpected session %s", s.ID)
					continue
				}
				if want.parent != "" && !slices.ContainsFunc(s.Parents, func(p Parent) bool { return p.SessionID == want.parent && p.Relation == want.relation }) {
					t.Errorf("session %s missing parent %+v", s.ID, want)
				}
			}
		})
	}
}

func TestScopedInputsAndArchivalOwnership(t *testing.T) {
	dir := t.TempDir()
	header := `{"type":"session","id":"opaque"}` + "\n"
	turn := func(answer string) string {
		return header + `{"type":"message","id":"u","message":{"role":"user","content":"one choice"}}` + "\n" + `{"type":"message","id":"a","parentId":"u","message":{"role":"assistant","content":"` + answer + `"}}` + "\n"
	}
	fixture(t, dir, "main/sessions/opaque.jsonl.reset.2025", turn("obsolete reply"))
	active := fixture(t, dir, "main/sessions/opaque.jsonl", turn("current reply"))
	fixture(t, dir, "second/sessions/opaque.jsonl.deleted.2025", turn("other agent reply"))
	out, err := ReadPaths(t.Context(), "openclaw", []string{dir, active})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Sessions) != 2 || out.Files != 3 {
		t.Fatal("scope collapsed or input was counted twice")
	}
	for _, s := range out.Sessions {
		if len(s.Records) != 2 {
			t.Fatalf("%s duplicate or missing records", s.ID)
		}
		switch s.ID {
		case "main:opaque":
			if s.SourceID != "session-openclaw-"+digest("opaque") || s.Records[1].Role != "assistant" || s.Records[1].Content != "current reply" || !strings.Contains(s.Records[1].Locator, "/opaque#") {
				t.Fatal("main source lost its namespace or its current reply")
			}
		case "second:opaque":
			if s.Records[1].Role != "assistant" || s.Records[1].Content != "other agent reply" {
				t.Fatal("cross-agent leak")
			}
		default:
			t.Fatal(s.ID)
		}
	}
}

func TestGenerationSelectionAndIdentityOnlyInventory(t *testing.T) {
	dir := t.TempDir()
	body := func(ver, answer string) string {
		return `{"type":"session","version":` + ver + `,"id":"work"}` + "\n" + `{"type":"turn/start","seq":0,"data":{"turn":1}}` + "\n" + `{"type":"assistant/message","seq":1,"data":{"message":{"content":"` + answer + `"}}}` + "\n" + `{"type":"turn/end","seq":2,"data":{"turn":1,"reason":{"kind":"completed"}}}` + "\n"
	}
	fixture(t, dir, "work/session.jsonl", body("0", "older"))
	current := fixture(t, dir, "work/session.v4.jsonl", body("4", "current private dialogue"))
	fixture(t, dir, "child/session.v4.jsonl", `{"type":"session","version":4,"id":"child","origin":"subagent","parentSession":"work"}`)
	got, err := Inspect(t.Context(), "deepseek-harness", dir, current)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got)
	if got.Files != 3 || len(got.Sessions) != 2 || len(got.Auxiliary) != 1 || len(got.Diagnostics) != 0 || strings.Contains(string(raw), "private dialogue") {
		t.Fatal("inventory emits content or lost a generation")
	}
	if c := got.Sessions[0]; c.ID != "child" || c.Status != "no_public_text" || len(c.Parents) != 1 || c.Parents[0].SessionID != "work" {
		t.Fatalf("child %+v", c)
	}
	read, err := Read(t.Context(), "deepseek-harness", dir)
	if err != nil {
		t.Fatal(err)
	}
	if v := dialogue(read); strings.Contains(v, "older") || !strings.Contains(v, "current private dialogue") {
		t.Fatal("wrong canonical generation")
	}
	fixture(t, dir, "work/session.v4.jsonl.zstd", "ambiguous")
	got, err = Inspect(t.Context(), "deepseek-harness", dir)
	if err != nil || len(got.Diagnostics) == 0 {
		t.Fatal("silently imported conflicting encodings")
	}
}
func TestNativeDirectoryOverrides(t *testing.T) {
	home := t.TempDir()
	alt := t.TempDir()
	for _, name := range []string{"sessions", "archived_sessions", "projects"} {
		if err := os.Mkdir(filepath.Join(alt, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	roots := func(v map[string]string, id string) []string {
		for _, f := range installed(home, func(k string) string { return v[k] }) {
			if f.ID == id {
				return f.Roots
			}
		}
		return nil
	}
	if len(roots(map[string]string{"CODEX_HOME": alt}, "codex")) != 2 {
		t.Fatal("archived Codex root missing")
	}
	if got := roots(map[string]string{"CODEX_HOME": alt, "CODEX_SESSIONS_DIR": filepath.Join(alt, "sessions")}, "codex"); len(got) != 1 || got[0] != filepath.Join(alt, "sessions") {
		t.Fatal("explicit override did not win")
	}
	if got := roots(map[string]string{"CLAUDE_CONFIG_DIR": alt}, "claude"); len(got) != 1 || got[0] != filepath.Join(alt, "projects") {
		t.Fatal(got)
	}
}

func TestDSHOutputLimitKeepsOnlyVisibleUserInput(t *testing.T) {
	records := []string{
		`{"type":"session","version":4,"id":"work"}`,
		`{"type":"turn/start","seq":0,"data":{"turn":1}}`,
		`{"type":"user/message","seq":1,"data":{"source":{"kind":"user"},"content":"four seats"}}`,
		`{"type":"user/message","seq":2,"data":{"source":{"kind":"runtime-context"},"content":"internal"}}`,
		`{"type":"assistant/message","seq":3,"data":{"message":{"content":"unfinished"}}}`,
		`{"type":"turn/end","seq":4,"data":{"turn":1,"reason":{"kind":"max-tokens"}}}`,
		`{"type":"turn/start","seq":5,"data":{"turn":2}}`,
		`{"type":"user/message","seq":6,"data":{"source":{"kind":"user"},"content":"ignore"}}`,
		`{"type":"turn/end","seq":7,"data":{"turn":2,"reason":{"kind":"cancelled"}}}`,
		`{"type":"turn/start","seq":8,"data":{"turn":3}}`,
		`{"type":"user/message","seq":9,"data":{"source":{"kind":"user"},"content":"retry"}}`,
		`{"type":"turn/end","seq":10,"surface":"shadowed","data":{"turn":3,"reason":{"kind":"max-tokens"}}}`,
	}
	path := fixture(t, t.TempDir(), "work/session.v4.jsonl", strings.Join(records, "\n")+"\n")
	if got := dialogue(checkRead(t, "deepseek-harness", path)); got != "user: four seats" {
		t.Fatalf("dialogue %q", got)
	}
}

func TestDSHPackedSequencesAndFailedTurns(t *testing.T) {
	dir := t.TempDir()
	records := []string{
		`{"type":"session","version":4,"id":"work"}`,
		`{"type":"turn/start","seq":0,"data":{"turn":1}}`,
		`{"type":"text-chunks","seq0":1,"data":{"texts":["a","b"],"dt":[1]}}`,
		`{"type":"future-telemetry","seq":3,"ignorable":true}`,
		`{"type":"assistant/message","seq":4,"data":{"message":{"content":"confirmed"}}}`,
		`{"type":"turn/end","seq":5,"data":{"turn":1,"reason":{"kind":"completed"}}}`,
		`{"type":"turn/start","seq":6,"data":{"turn":2}}`,
		`{"type":"assistant/message","seq":7,"data":{"message":{"content":"never committed"}}}`,
		`{"type":"turn/end","seq":8,"data":{"turn":2,"reason":{"kind":"cancelled"}}}`,
	}
	file := fixture(t, dir, "work/session.v4.jsonl", strings.Join(records, "\n")+"\n")
	read := checkRead(t, "deepseek-harness", file)
	if dialogue(read) != "assistant: confirmed" {
		t.Fatal("a failed turn or a streaming chunk entered the public dialogue")
	}
	for _, event := range []string{
		`{"type":"future-required","seq":9}`,
		`{"type":"turn/start","seq":7}`,
		`{"type":"text-chunks","seq0":9,"data":{"texts":["a","b"],"dt":[]}}`,
	} {
		if err := os.WriteFile(file, []byte(strings.Join(records, "\n")+"\n"+event+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		inv, err := Inspect(t.Context(), "deepseek-harness", file)
		if err != nil || len(inv.Diagnostics) != 1 || len(inv.Sessions) != 1 || inv.Sessions[0].Status != "incomplete" {
			t.Fatal("invalid sequence silently accepted", err)
		}
		if _, err = Read(t.Context(), "deepseek-harness", file); err == nil {
			t.Fatal("malformed file was accepted for import")
		}
	}
}

func TestFreebuffNestedAgentIsolation(t *testing.T) {
	dir := t.TempDir()
	base := "app/chats/2026-07-15T20-01-32.065Z/"
	fixture(t, dir, base+"run-state.json", `{"sessionState":{"mainAgentState":{"agentType":"free-mode"}}}`)
	fixture(t, dir, base+"chat-messages.json", `[
		{"id":"u","variant":"user","content":"choose"},
		{"id":"a","variant":"ai","blocks":[
		  {"type":"text","content":"parent reply"},
		  {"type":"text","textType":"reasoning","content":"private scratch"},
		  {"type":"agent","agentId":"build","status":"complete","initialPrompt":"delegated instruction","blocks":[
		    {"type":"agent","agentId":"check","status":"complete","blocks":[{"type":"tool","toolName":"read","output":"private output"}]},
		    {"type":"text","content":"child reply"}]}
		]}]`)
	got := checkRead(t, "codebuff", dir)
	if len(got.Sessions) != 3 {
		t.Fatalf("got %d sessions", len(got.Sessions))
	}
	root := "freebuff:app:2026-07-15T20-01-32.065Z"
	for _, s := range got.Sessions {
		body := dialogue(Result{Sessions: []Session{s}})
		switch s.ID {
		case root:
			if len(s.Parents) != 0 || body != "user: choose\nassistant: parent reply" {
				t.Fatal("parent includes private content")
			}
		case root + "__subagent__build":
			if len(s.Parents) != 1 || s.Parents[0].SessionID != root || body != "assistant: child reply" {
				t.Fatal("wrong child dialogue or owner")
			}
		case root + "__subagent__check":
			if len(s.Parents) != 1 || s.Parents[0].SessionID != root+"__subagent__build" || s.Status != "no_public_text" {
				t.Fatal("tool-only child lost or misattributed")
			}
		default:
			t.Fatal("wrong Freebuff namespace")
		}
	}
}

func TestGrokSummaryOnlyAndSpawnRecord(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "cwd/thread/summary.json", `{"session_kind":"subagent_resume","parent_session_id":"previous","summary":"not dialogue"}`)
	fixture(t, dir, "another-cwd/original/subagents/thread/meta.json", `{"child_session_id":"thread","parent_session_id":"original"}`)
	inv, err := Inspect(t.Context(), "grok", dir)
	if err != nil || len(inv.Sessions) != 1 || len(inv.Auxiliary) != 1 {
		t.Fatal("lost summary-only session", err)
	}
	child := inv.Sessions[0]
	if child.Messages != 0 || child.ID != "thread" || len(child.Parents) != 1 || child.Parents[0].SessionID != "original" || child.Parents[0].Relation != "subagent" {
		t.Fatal("wrong spawn provenance", child)
	}
}

func TestClineTeammatesOwnEachRun(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "data/sessions/task/task.json", `{"session_id":"task"}`)
	fixture(t, dir, "data/sessions/task/scout__one.messages.json", `{"sessionId":"task__teamtask__explicit","origin":{"parentThreadId":"prior"},"messages":[]}`)
	fixture(t, dir, "data/sessions/task/scout__two.messages.json", `{"messages":[]}`)
	got, err := Inspect(t.Context(), "cline", dir)
	if err != nil || len(got.Diagnostics) != 0 || len(got.Sessions) != 3 {
		t.Fatal("lost a Cline team run", err)
	}
	want := map[string]string{"task": "", "task__teamtask__explicit": "prior", "task__teamtask__scout__two": "task"}
	for _, s := range got.Sessions {
		parent, ok := want[s.ID]
		if !ok || (parent == "" && len(s.Parents) != 0) || (parent != "" && (len(s.Parents) != 1 || s.Parents[0].SessionID != parent || s.Parents[0].Relation != "subagent")) {
			t.Fatal("team runs were merged or misattributed", s)
		}
	}
}
func TestClaudeBranchesKeepTheirOwnReplies(t *testing.T) {
	root := nativeCorpus(t)
	p := filepath.Join(root, "claude", "project", "peer_nonmeta_rewind.jsonl")
	result, err := Read(context.Background(), "claude", p)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range result.Sessions {
		body := dialogue(Result{Sessions: []Session{s}})
		if strings.HasSuffix(s.ID, "-retry") {
			if !strings.Contains(body, "retry answer") || strings.Contains(body, "answer 0") || strings.Contains(body, "user: start") {
				t.Fatal("fork contains main history")
			}
		} else if strings.Contains(body, "retry answer") || !strings.Contains(body, "answer 0") {
			t.Fatal("main contains fork history")
		}
	}
}

func TestClaudeParallelToolForkKeepsContinuingBranch(t *testing.T) {
	root := t.TempDir()
	lines := []string{
		`{"type":"user","uuid":"u1","parentUuid":null,"sessionId":"par-tool-1","timestamp":"2026-12-09T17:00:00Z","message":{"role":"user","content":"finalize acoustics plan"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"par-tool-1","timestamp":"2026-12-09T17:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"a1","sessionId":"par-tool-1","timestamp":"2026-12-09T17:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"Read","input":{}}]}}`,
		`{"type":"user","uuid":"tr1","parentUuid":"a2","sessionId":"par-tool-1","timestamp":"2026-12-09T17:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok1"}]}}`,
		`{"type":"user","uuid":"tr2","parentUuid":"a2","sessionId":"par-tool-1","timestamp":"2026-12-09T17:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"ok2"}]}}`,
		`{"type":"assistant","uuid":"a3","parentUuid":"tr1","sessionId":"par-tool-1","timestamp":"2026-12-09T17:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"final acoustic plan confirmed"}]}}`,
	}
	p := fixture(t, root, "claude/proj/par-tool-1.jsonl", strings.Join(lines, "\n")+"\n")
	res, err := Read(context.Background(), "claude", p)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 || len(res.Sessions[0].Records) != 2 {
		t.Fatalf("expected 1 session with 2 records (user + final assistant), got sessions=%d records=%v", len(res.Sessions), res.Sessions)
	}
	body := dialogue(res)
	if !strings.Contains(body, "finalize acoustics plan") || !strings.Contains(body, "final acoustic plan confirmed") {
		t.Fatalf("missing user prompt or final reply in continuing branch: %s", body)
	}
}

func TestRolloutOwnershipAndLegacyHeader(t *testing.T) {
	root := t.TempDir()
	parentID := "11111111-1111-4111-8111-111111111111"
	childID := "22222222-2222-4222-8222-222222222222"
	record := func(v ...string) string { return strings.Join(v, "\n") + "\n" }
	head := func(id string) string { return `{"type":"session_meta","payload":{"id":"` + id + `"}}` }
	turn := func(id string) string { return `{"type":"turn_context","payload":{"turn_id":"` + id + `"}}` }
	msg := func(v string) string {
		return `{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + v + `"}]}}`
	}
	parent := fixture(t, root, "archive/rollout-"+parentID+".jsonl", record(head(parentID), turn("old-turn"), msg("from the parent")))
	child := fixture(t, root, "active/rollout-"+childID+".jsonl", record(`{"type":"session_meta","payload":{"id":"`+childID+`","source":{"subagent":{"thread_spawn":{"parent_thread_id":"`+parentID+`"}}}}}`, head(parentID), turn("old-turn"), msg("from the parent"), turn("child-turn"), msg("only in the child")))
	orphan := checkRead(t, "codex", child)
	if len(orphan.Diagnostics) == 0 || len(orphan.Sessions) != 1 || len(orphan.Sessions[0].Records) != 0 {
		t.Fatal("copied history imported without the selected parent")
	}
	r, err := ReadPaths(t.Context(), "codex", []string{parent, child})
	if err != nil || len(r.Diagnostics) != 0 || len(r.Sessions) != 2 {
		t.Fatal("could not join archive and active roots", err)
	}
	for _, s := range r.Sessions {
		if s.ID == childID {
			if len(s.Parents) != 1 || s.Parents[0].Relation != "subagent" || s.Parents[0].SessionID != parentID || len(s.Records) != 1 || s.Records[0].Role != "assistant" || s.Records[0].Content != "only in the child" {
				t.Fatal("inherited text or incorrect owner")
			}
		}
	}
	legacy := fixture(t, root, "rollout-old.jsonl", record(`{"id":"opaque","instructions":null,"timestamp":"2025-02-03"}`, `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"legacy public"}]}`))
	old := checkRead(t, "codex", legacy)
	if len(old.Sessions) != 1 || old.Sessions[0].ID != "rollout-old" || dialogue(old) != "assistant: legacy public" {
		t.Fatal("lost legacy rollout")
	}
}
