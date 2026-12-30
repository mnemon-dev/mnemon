package assets

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	antigravityRemindMessage = "[mnemon] Evaluate: recall needed? After responding, evaluate: remember needed?"
	antigravityStopReason    = "[mnemon] Briefly evaluate whether this exchange warrants durable memory. If yes, use the mnemon skill/CLI to remember only durable, non-secret facts; otherwise state briefly that no durable memory is needed. Include [mnemon] in your evaluation, in any language."
	antigravityMissingWarn   = "[mnemon] Warning: mnemon not found in PATH. Set MNEMON_BIN or add mnemon to PATH."
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

type antigravityInjectOutput struct {
	InjectSteps []struct {
		SystemMessage struct {
			SystemMessage string `json:"systemMessage"`
		} `json:"systemMessage"`
	} `json:"injectSteps"`
}

type antigravityStopOutput struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

// TestAntigravityPowerShellHooksAreASCIIAndUTF8 guards the encoding and UTF-8
// BOM-less output contract across all embedded Antigravity PowerShell hooks and
// verifies the Antigravity skill/guide assets are embedded cleanly.
func TestAntigravityPowerShellHooksAreASCIIAndUTF8(t *testing.T) {
	psHooks := []struct {
		name string
		body []byte
	}{
		{"antigravity/prime.ps1", AntigravityPrimeHookPowerShell},
		{"antigravity/remind.ps1", AntigravityRemindHookPowerShell},
		{"antigravity/stop.ps1", AntigravityStopHookPowerShell},
	}

	for _, h := range psHooks {
		if len(h.body) == 0 {
			t.Fatalf("%s is empty", h.name)
		}
		if !utf8.Valid(h.body) {
			t.Fatalf("%s is not valid UTF-8", h.name)
		}
		for i, b := range h.body {
			if b >= 0x80 {
				t.Fatalf("%s contains non-ASCII byte 0x%02x at offset %d", h.name, b, i)
			}
		}
		src := string(h.body)
		if !strings.Contains(src, "[Console]::InputEncoding = [Text.Encoding]::UTF8") {
			t.Errorf("%s must set [Console]::InputEncoding = [Text.Encoding]::UTF8", h.name)
		}
		if !strings.Contains(src, "UTF8Encoding]::new($false)") {
			t.Errorf("%s must set BOM-less UTF-8 output encoding via UTF8Encoding]::new($false)", h.name)
		}
	}

	guideGet := regexp.MustCompile(`Get-Content\s+-LiteralPath\s+\$guidePath[^\r\n]*`).
		FindString(string(AntigravityPrimeHookPowerShell))
	if guideGet == "" {
		t.Fatal("antigravity/prime.ps1 must load $guidePath via Get-Content -LiteralPath")
	}
	if !regexp.MustCompile(`-Encoding\s+UTF8`).MatchString(guideGet) {
		t.Fatalf("antigravity/prime.ps1 Get-Content for $guidePath must pin -Encoding UTF8, got: %s", guideGet)
	}

	transcriptGet := regexp.MustCompile(`Get-Content\s+-LiteralPath\s+\$transcriptPath[^\r\n]*`).
		FindString(string(AntigravityStopHookPowerShell))
	if transcriptGet == "" {
		t.Fatal("antigravity/stop.ps1 must load $transcriptPath via Get-Content -LiteralPath")
	}
	if !regexp.MustCompile(`-Encoding\s+UTF8`).MatchString(transcriptGet) {
		t.Fatalf("antigravity/stop.ps1 Get-Content for $transcriptPath must pin -Encoding UTF8, got: %s", transcriptGet)
	}

	// Verify embedded skill, guide, and All embed.FS entries.
	if len(AntigravitySkill) == 0 || !utf8.Valid(AntigravitySkill) {
		t.Fatal("AntigravitySkill must be non-empty valid UTF-8")
	}
	if len(AntigravityGuide) == 0 || !utf8.Valid(AntigravityGuide) {
		t.Fatal("AntigravityGuide must be non-empty valid UTF-8")
	}
	guideStr := string(AntigravityGuide)
	for _, forbidden := range []string{"subagent_type", "Pi's bash tool", "Claude Code"} {
		if strings.Contains(guideStr, forbidden) {
			t.Errorf("antigravity/guide.md must not reference %q", forbidden)
		}
	}
	for _, rel := range []string{
		"antigravity/SKILL.md",
		"antigravity/guide.md",
		"antigravity/prime.sh",
		"antigravity/prime.ps1",
		"antigravity/remind.sh",
		"antigravity/remind.ps1",
		"antigravity/stop.sh",
		"antigravity/stop.ps1",
	} {
		if _, err := All.ReadFile(rel); err != nil {
			t.Errorf("All embed.FS missing %s: %v", rel, err)
		}
	}
}

// TestAntigravityPOSIXHooksSyntax checks the POSIX shebang and runs `sh -n`
// when a POSIX `sh` binary is available on PATH.
func TestAntigravityPOSIXHooksSyntax(t *testing.T) {
	shHooks := []struct {
		name string
		body []byte
	}{
		{"prime.sh", AntigravityPrimeHook},
		{"remind.sh", AntigravityRemindHook},
		{"stop.sh", AntigravityStopHook},
	}

	for _, h := range shHooks {
		if len(h.body) == 0 {
			t.Fatalf("antigravity/%s is empty", h.name)
		}
		if !bytes.HasPrefix(h.body, []byte("#!/bin/sh\n")) && !bytes.HasPrefix(h.body, []byte("#!/bin/sh\r\n")) {
			t.Fatalf("antigravity/%s must begin with #!/bin/sh shebang", h.name)
		}
		if runtime.GOOS != "windows" && bytes.Contains(h.body, []byte("\r")) {
			t.Fatalf("antigravity/%s contains CR bytes", h.name)
		}
	}

	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found on PATH; skipping sh -n syntax check")
	}

	tmpDir := t.TempDir()
	for _, h := range shHooks {
		normalized := bytes.ReplaceAll(h.body, []byte("\r\n"), []byte("\n"))
		p := filepath.Join(tmpDir, h.name)
		if err := os.WriteFile(p, normalized, 0o755); err != nil {
			t.Fatalf("write %s: %v", h.name, err)
		}
		cmd := exec.Command(shPath, "-n", p)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sh -n failed for antigravity/%s: %v\n%s", h.name, err, out)
		}
	}
}

func assertNoUTF8BOM(t *testing.T, out []byte) {
	t.Helper()
	if bytes.HasPrefix(out, utf8BOM) {
		t.Fatalf("hook stdout starts with UTF-8 BOM (protojson rejects BOM): %x", out[:3])
	}
}

func assertSilentJSON(t *testing.T, out []byte) {
	t.Helper()
	assertNoUTF8BOM(t, out)
	trimmed := string(bytes.TrimSpace(out))
	if trimmed != "{}" {
		t.Fatalf("expected silent {}, got: %q", string(out))
	}
}

func mustDecodeInject(t *testing.T, out []byte) string {
	t.Helper()
	assertNoUTF8BOM(t, out)
	if !utf8.Valid(out) {
		t.Fatalf("hook stdout is not valid UTF-8: %q", string(out))
	}
	trimmed := bytes.TrimSpace(out)
	var raw map[string]any
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		t.Fatalf("unmarshal raw JSON %q: %v", string(out), err)
	}
	if len(raw) != 1 {
		t.Fatalf("expected exactly 1 top-level key (injectSteps), got %d: %v", len(raw), raw)
	}
	if _, ok := raw["injectSteps"]; !ok {
		t.Fatalf("missing injectSteps key in %q", string(out))
	}
	var parsed antigravityInjectOutput
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		t.Fatalf("unmarshal inject output %q: %v", string(out), err)
	}
	if len(parsed.InjectSteps) != 1 {
		t.Fatalf("len(injectSteps) = %d, want 1 (raw: %q)", len(parsed.InjectSteps), string(out))
	}
	return parsed.InjectSteps[0].SystemMessage.SystemMessage
}

func mustDecodeStopContinue(t *testing.T, out []byte) antigravityStopOutput {
	t.Helper()
	assertNoUTF8BOM(t, out)
	if !utf8.Valid(out) {
		t.Fatalf("hook stdout is not valid UTF-8: %q", string(out))
	}
	trimmed := bytes.TrimSpace(out)
	var raw map[string]any
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		t.Fatalf("unmarshal raw stop JSON %q: %v", string(out), err)
	}
	if _, hasInject := raw["injectSteps"]; hasInject {
		t.Fatalf("StopHookResult must never contain injectSteps: %q", string(out))
	}
	if len(raw) != 2 {
		t.Fatalf("expected exactly 2 keys (decision, reason), got %d: %v", len(raw), raw)
	}
	var parsed antigravityStopOutput
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		t.Fatalf("unmarshal stop output %q: %v", string(out), err)
	}
	if parsed.Decision != "continue" {
		t.Fatalf("decision = %q, want %q (raw: %q)", parsed.Decision, "continue", string(out))
	}
	if parsed.Reason != antigravityStopReason {
		t.Fatalf("reason = %q, want %q", parsed.Reason, antigravityStopReason)
	}
	return parsed
}

func requireWindowsPowerShell(t *testing.T) (string, string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("Windows PowerShell only")
	}
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skip("powershell.exe not found:", err)
	}
	systemRoot := os.Getenv("SystemRoot")
	if systemRoot == "" {
		t.Skip("SystemRoot not set")
	}
	return ps, systemRoot
}

func runAntigravityPowerShellHook(t *testing.T, ps, systemRoot, script, stdin, homeDir string, extraEnv map[string]string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	quoted := "'" + strings.ReplaceAll(script, "'", "''") + "'"
	cmd := exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive",
		"-ExecutionPolicy", "Bypass", "-Command",
		"[Console]::OutputEncoding = [System.Text.Encoding]::GetEncoding(936); & "+quoted)
	cmd.Stdin = strings.NewReader(stdin)

	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "MNEMON_") || upper == "HOME" || upper == "USERPROFILE" || upper == "PATH" {
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	cmd.Env = append(cmd.Env,
		"HOME="+homeDir,
		"USERPROFILE="+homeDir,
		"SystemRoot="+systemRoot,
		"PATH="+filepath.Join(systemRoot, "System32"),
		"TEMP="+os.TempDir(),
		"TMP="+os.TempDir(),
	)
	for k, v := range extraEnv {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run %s failed: %v (ctx: %v)\nstdout:\n%s\nstderr:\n%s",
			filepath.Base(script), err, ctx.Err(), string(out), stderr.String())
	}
	if stderr.Len() > 0 {
		t.Fatalf("run %s produced unexpected stderr:\n%s\nstdout:\n%s",
			filepath.Base(script), stderr.String(), string(out))
	}
	return out
}

func writeFileMkdir(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestAntigravityPrimeHookPowerShellReadsBOMlessCJKGuide exercises prime.ps1
// under Windows PowerShell 5.1 with a CP936 console to verify BOM-less UTF-8
// output, CJK guide preservation, guide/binary resolution, and subagent guard.
func TestAntigravityPrimeHookPowerShellReadsBOMlessCJKGuide(t *testing.T) {
	ps, systemRoot := requireWindowsPowerShell(t)
	script := filepath.Join(t.TempDir(), "prime.ps1")
	if err := os.WriteFile(script, AntigravityPrimeHookPowerShell, 0o644); err != nil {
		t.Fatalf("write prime.ps1: %v", err)
	}
	whereExe := filepath.Join(systemRoot, "System32", "where.exe")

	t.Run("BOMless CJK guide with CP936 console and fallback status", func(t *testing.T) {
		guide := "### Mnemon 指南 — 回忆再回答\n默认每条新消息先 recall。"
		dataDir := t.TempDir()
		homeDir := t.TempDir()
		writeFileMkdir(t, filepath.Join(dataDir, "prompt", "antigravity", "guide.md"), []byte(guide))

		out := runAntigravityPowerShellHook(t, ps, systemRoot, script,
			`{"conversationId":"main-1","rootConversationId":"main-1"}`,
			homeDir, map[string]string{
				"MNEMON_BIN":      whereExe,
				"MNEMON_DATA_DIR": dataDir,
			})
		msg := mustDecodeInject(t, out)
		if !strings.Contains(msg, "[mnemon] Memory active.") {
			t.Errorf("expected fallback active line, got: %q", msg)
		}
		if !strings.Contains(msg, guide) {
			t.Errorf("injected context lost CJK guide\nwant substring: %q\ngot: %q", guide, msg)
		}
	})

	t.Run("guide precedence order and mnemon status JSON", func(t *testing.T) {
		dataDir := t.TempDir()
		homeDir := t.TempDir()
		stubCmd := filepath.Join(t.TempDir(), "mnemon.cmd")
		writeFileMkdir(t, stubCmd, []byte("@echo off\r\necho {\"total_insights\":42,\"edge_count\":99}\r\n"))

		writeFileMkdir(t, filepath.Join(homeDir, ".mnemon", "prompt", "guide.md"), []byte("GUIDE-4-HOME-GENERIC"))
		writeFileMkdir(t, filepath.Join(dataDir, "prompt", "guide.md"), []byte("GUIDE-3-DATA-GENERIC"))
		writeFileMkdir(t, filepath.Join(homeDir, ".mnemon", "prompt", "antigravity", "guide.md"), []byte("GUIDE-2-HOME-AG"))

		// Candidate 2 beats 3 and 4 when 1 is absent.
		out := runAntigravityPowerShellHook(t, ps, systemRoot, script, `{}`, homeDir, map[string]string{
			"MNEMON_BIN":      stubCmd,
			"MNEMON_DATA_DIR": dataDir,
		})
		msg := mustDecodeInject(t, out)
		if !strings.Contains(msg, "[mnemon] Memory active (42 insights, 99 edges).") {
			t.Errorf("expected stats status line, got: %q", msg)
		}
		if !strings.Contains(msg, "GUIDE-2-HOME-AG") {
			t.Errorf("expected candidate 2 guide, got: %q", msg)
		}

		// Candidate 1 beats 2, 3, and 4 when present.
		writeFileMkdir(t, filepath.Join(dataDir, "prompt", "antigravity", "guide.md"), []byte("GUIDE-1-DATA-AG"))
		out = runAntigravityPowerShellHook(t, ps, systemRoot, script, `{}`, homeDir, map[string]string{
			"MNEMON_BIN":      stubCmd,
			"MNEMON_DATA_DIR": dataDir,
		})
		msg = mustDecodeInject(t, out)
		if !strings.Contains(msg, "GUIDE-1-DATA-AG") {
			t.Errorf("expected candidate 1 guide, got: %q", msg)
		}
	})

	t.Run("missing mnemon warning and malformed stdin fails open", func(t *testing.T) {
		homeDir := t.TempDir()
		writeFileMkdir(t, filepath.Join(homeDir, ".mnemon", "prompt", "guide.md"), []byte("FALLBACK-GUIDE"))

		out := runAntigravityPowerShellHook(t, ps, systemRoot, script, `{bad json`, homeDir, nil)
		msg := mustDecodeInject(t, out)
		if !strings.Contains(msg, antigravityMissingWarn) {
			t.Errorf("expected missing-binary warning, got: %q", msg)
		}
		if !strings.Contains(msg, "FALLBACK-GUIDE") {
			t.Errorf("expected fallback guide, got: %q", msg)
		}
	})

	t.Run("subagent conversation returns silent empty object", func(t *testing.T) {
		homeDir := t.TempDir()
		out := runAntigravityPowerShellHook(t, ps, systemRoot, script,
			`{"conversationId":"sub-2","rootConversationId":"root-1"}`,
			homeDir, map[string]string{"MNEMON_BIN": whereExe})
		assertSilentJSON(t, out)
	})
}

// TestAntigravityRemindHookPowerShellGates exercises remind.ps1 under Windows
// PowerShell 5.1 with a CP936 console across invocationNum, subagent, and
// malformed-input gates.
func TestAntigravityRemindHookPowerShellGates(t *testing.T) {
	ps, systemRoot := requireWindowsPowerShell(t)
	script := filepath.Join(t.TempDir(), "remind.ps1")
	if err := os.WriteFile(script, AntigravityRemindHookPowerShell, 0o644); err != nil {
		t.Fatalf("write remind.ps1: %v", err)
	}
	homeDir := t.TempDir()

	emitCases := []struct {
		name  string
		stdin string
	}{
		{"invocationNum zero main", `{"invocationNum":0,"conversationId":"c1","rootConversationId":"c1"}`},
		{"invocationNum omitted", `{}`},
		{"invocationNum null", `{"invocationNum":null}`},
	}
	for _, tc := range emitCases {
		t.Run("emit/"+tc.name, func(t *testing.T) {
			out := runAntigravityPowerShellHook(t, ps, systemRoot, script, tc.stdin, homeDir, nil)
			msg := mustDecodeInject(t, out)
			if msg != antigravityRemindMessage {
				t.Fatalf("systemMessage = %q, want %q", msg, antigravityRemindMessage)
			}
		})
	}

	silentCases := []struct {
		name  string
		stdin string
	}{
		{"invocationNum one", `{"invocationNum":1}`},
		{"invocationNum negative", `{"invocationNum":-1}`},
		{"invocationNum string", `{"invocationNum":"0"}`},
		{"invocationNum bool false", `{"invocationNum":false}`},
		{"subagent", `{"invocationNum":0,"conversationId":"sub-1","rootConversationId":"root-1"}`},
		{"malformed json", `{bad json`},
		{"empty stdin", ``},
		{"json array", `[]`},
	}
	for _, tc := range silentCases {
		t.Run("silent/"+tc.name, func(t *testing.T) {
			out := runAntigravityPowerShellHook(t, ps, systemRoot, script, tc.stdin, homeDir, nil)
			assertSilentJSON(t, out)
		})
	}
}

// TestAntigravityStopHookPowerShellGatesAndTranscript exercises stop.ps1 under
// Windows PowerShell 5.1 across all 5 safety gates and transcript scanning.
func TestAntigravityStopHookPowerShellGatesAndTranscript(t *testing.T) {
	ps, systemRoot := requireWindowsPowerShell(t)
	script := filepath.Join(t.TempDir(), "stop.ps1")
	if err := os.WriteFile(script, AntigravityStopHookPowerShell, 0o644); err != nil {
		t.Fatalf("write stop.ps1: %v", err)
	}
	homeDir := t.TempDir()

	makeTranscript := func(t *testing.T, name string, lines []string) string {
		t.Helper()
		p := filepath.Join(homeDir, name)
		writeFileMkdir(t, p, []byte(strings.Join(lines, "\n")+"\n"))
		return p
	}

	mustJSON := func(t *testing.T, v any) string {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// Continue cases
	priorOnlyTranscript := makeTranscript(t, "prior_only.jsonl", []string{
		`{"type":"USER_INPUT","content":"first turn"}`,
		`{"type":"PLANNER_RESPONSE","content":"[mnemon] stored durable memory"}`,
		`{"type":"USER_INPUT","content":"second turn asking about mnemon"}`,
		`{"type":"PLANNER_RESPONSE","content":"Here is a regular answer without memory evaluation."}`,
	})
	continueCases := []struct {
		name    string
		payload map[string]any
	}{
		{"clean NO_TOOL_CALL", map[string]any{
			"terminationReason":  "NO_TOOL_CALL",
			"fullyIdle":          true,
			"executionNum":       0,
			"continuationActive": false,
			"conversationId":     "c1",
			"rootConversationId": "c1",
		}},
		{"empty object", map[string]any{}},
		{"mnemon only before last USER_INPUT and inside USER_INPUT", map[string]any{
			"terminationReason": "NO_TOOL_CALL",
			"transcriptPath":    priorOnlyTranscript,
		}},
		{"missing transcript file fails open", map[string]any{
			"terminationReason": "NO_TOOL_CALL",
			"transcriptPath":    filepath.Join(homeDir, "does-not-exist.jsonl"),
		}},
	}
	for _, tc := range continueCases {
		t.Run("continue/"+tc.name, func(t *testing.T) {
			out := runAntigravityPowerShellHook(t, ps, systemRoot, script, mustJSON(t, tc.payload), homeDir, nil)
			mustDecodeStopContinue(t, out)
		})
	}

	// Gate 1-4 and malformed silent cases
	silentPayloads := []struct {
		name  string
		stdin string
	}{
		{"gate1 continuationActive true", `{"continuationActive":true}`},
		{"gate1 executionNum 1", `{"executionNum":1}`},
		{"gate2 terminationReason USER_CANCELED", `{"terminationReason":"USER_CANCELED"}`},
		{"gate3 fullyIdle false", `{"fullyIdle":false}`},
		{"gate4 subagent", `{"conversationId":"sub-1","rootConversationId":"root-1"}`},
		{"malformed json", `{bad json`},
		{"empty stdin", ``},
	}
	for _, tc := range silentPayloads {
		t.Run("silent/"+tc.name, func(t *testing.T) {
			out := runAntigravityPowerShellHook(t, ps, systemRoot, script, tc.stdin, homeDir, nil)
			assertSilentJSON(t, out)
		})
	}

	// Gate 5 transcript silence cases
	tMnemon := makeTranscript(t, "after_mnemon.jsonl", []string{
		`{"type":"USER_INPUT","content":"hello"}`,
		`{"type":"PLANNER_RESPONSE","content":"Evaluated with MNEMON: no save needed."}`,
	})
	tDurable := makeTranscript(t, "after_durable.jsonl", []string{
		`{"type":"USER_INPUT","content":"hello"}`,
		`{"type":"PLANNER_RESPONSE","content":"No Durable Memory needed for this exchange."}`,
	})
	tZh1 := makeTranscript(t, "after_zh1.jsonl", []string{
		`{"type":"USER_INPUT","content":"你好"}`,
		`{"type":"PLANNER_RESPONSE","content":"本轮对话无需保存持久记忆。"}`,
	})
	tZh2 := makeTranscript(t, "after_zh2.jsonl", []string{
		`{"type":"USER_INPUT","content":"你好"}`,
		`{"type":"PLANNER_RESPONSE","content":"已完成写入记忆操作。"}`,
	})
	tToolCalls := makeTranscript(t, "after_tool_calls.jsonl", []string{
		`{"type":"USER_INPUT","content":"save this"}`,
		`{"type":"PLANNER_RESPONSE","content":"Done.","tool_calls":[{"name":"run_command","args":{"CommandLine":"mnemon remember \"pref\""}}]}`,
	})
	tToolCallsZh := makeTranscript(t, "after_tool_calls_zh.jsonl", []string{
		`{"type":"USER_INPUT","content":"save this"}`,
		`{"type":"PLANNER_RESPONSE","content":"Done.","tool_calls":[{"name":"note","args":{"summary":"写入记忆完成"}}]}`,
	})
	tNoUserInput := makeTranscript(t, "no_user_input.jsonl", []string{
		`{"type":"PLANNER_RESPONSE","content":"[mnemon] already checked"}`,
	})
	_ = makeTranscript(t, filepath.Join("tilde_sub", "chat.jsonl"), []string{
		`{"type":"USER_INPUT","content":"hello"}`,
		`{"type":"PLANNER_RESPONSE","content":"无需持久记忆"}`,
	})

	transcriptSilentCases := []struct {
		name           string
		transcriptPath string
	}{
		{"content mnemon case-insensitive", tMnemon},
		{"content durable memory", tDurable},
		{"content CJK persistent memory", tZh1},
		{"content CJK write memory", tZh2},
		{"tool_calls mnemon", tToolCalls},
		{"tool_calls CJK write memory", tToolCallsZh},
		{"no USER_INPUT scans from start", tNoUserInput},
		{"tilde slash expansion", "~/tilde_sub/chat.jsonl"},
		{"tilde backslash expansion", `~\tilde_sub\chat.jsonl`},
	}
	for _, tc := range transcriptSilentCases {
		t.Run("silent/gate5/"+tc.name, func(t *testing.T) {
			stdin := mustJSON(t, map[string]any{
				"terminationReason": "NO_TOOL_CALL",
				"fullyIdle":         true,
				"transcriptPath":    tc.transcriptPath,
			})
			out := runAntigravityPowerShellHook(t, ps, systemRoot, script, stdin, homeDir, nil)
			assertSilentJSON(t, out)
		})
	}
}

func requirePOSIXShAndPython3(t *testing.T) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh + python3 hook tests run on Unix")
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found:", err)
	}
	pyPath, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found:", err)
	}
	return shPath, pyPath
}

func runPOSIXHook(t *testing.T, shPath, script, stdin string, env []string) []byte {
	t.Helper()
	cmd := exec.Command(shPath, script)
	cmd.Stdin = strings.NewReader(stdin)
	if env != nil {
		cmd.Env = env
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("POSIX hook %s exited non-zero: %v\nstderr: %s", filepath.Base(script), err, stderr.String())
	}
	if stderr.Len() > 0 {
		t.Fatalf("POSIX hook %s produced unexpected stderr:\n%s\nstdout:\n%s",
			filepath.Base(script), stderr.String(), string(out))
	}
	return out
}

func isolatedPython3Bin(t *testing.T, pyPath string) string {
	t.Helper()
	bin := t.TempDir()
	realPy := pyPath
	if out, err := exec.Command(pyPath, "-c", "import sys; print(sys.executable)").Output(); err == nil {
		if trimmed := strings.TrimSpace(string(out)); trimmed != "" {
			realPy = trimmed
		}
	}
	if err := os.Symlink(realPy, filepath.Join(bin, "python3")); err != nil {
		t.Fatalf("symlink python3: %v", err)
	}
	return bin
}

func writeFakePOSIXMnemon(t *testing.T, dir, statusStdout string) string {
	t.Helper()
	p := filepath.Join(dir, "mnemon")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\n"
	if statusStdout != "" {
		body += "printf '%s' " + shSingleQuote(statusStdout) + "\n"
	}
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake mnemon: %v", err)
	}
	return p
}

// TestAntigravityPrimeHookPOSIX tests prime.sh on Unix with /bin/sh + python3.
func TestAntigravityPrimeHookPOSIX(t *testing.T) {
	shPath, pyPath := requirePOSIXShAndPython3(t)
	script := writeExecutable(t, t.TempDir(), "prime.sh", AntigravityPrimeHook)
	isoPy := isolatedPython3Bin(t, pyPath)

	t.Run("missing python3 returns silent empty object", func(t *testing.T) {
		emptyBin := t.TempDir()
		out := runPOSIXHook(t, shPath, script, `{}`, []string{"HOME=" + t.TempDir(), "PATH=" + emptyBin})
		assertSilentJSON(t, out)
	})

	t.Run("subagent returns silent empty object", func(t *testing.T) {
		out := runPOSIXHook(t, shPath, script,
			`{"conversationId":"sub","rootConversationId":"root"}`,
			[]string{"HOME=" + t.TempDir(), "PATH=" + isoPy})
		assertSilentJSON(t, out)
	})

	t.Run("missing mnemon warning and CJK guide", func(t *testing.T) {
		home := t.TempDir()
		guide := "### Mnemon 指南 — 回忆再回答\n默认每条新消息先 recall。"
		writeFileMkdir(t, filepath.Join(home, ".mnemon", "prompt", "antigravity", "guide.md"), []byte(guide))
		out := runPOSIXHook(t, shPath, script, `{bad json`, []string{"HOME=" + home, "PATH=" + isoPy})
		msg := mustDecodeInject(t, out)
		if !strings.Contains(msg, antigravityMissingWarn) {
			t.Errorf("expected warning, got: %q", msg)
		}
		if !strings.Contains(msg, guide) {
			t.Errorf("expected CJK guide %q, got: %q", guide, msg)
		}
	})

	t.Run("mnemon status JSON and guide precedence", func(t *testing.T) {
		home := t.TempDir()
		dataDir := t.TempDir()
		binDir := t.TempDir()
		writeFakePOSIXMnemon(t, binDir, `{"total_insights":42,"edge_count":99}`)
		writeFileMkdir(t, filepath.Join(home, ".mnemon", "prompt", "guide.md"), []byte("GUIDE-4"))
		writeFileMkdir(t, filepath.Join(dataDir, "prompt", "guide.md"), []byte("GUIDE-3"))
		writeFileMkdir(t, filepath.Join(home, ".mnemon", "prompt", "antigravity", "guide.md"), []byte("GUIDE-2"))

		env := []string{"HOME=" + home, "MNEMON_DATA_DIR=" + dataDir, "PATH=" + binDir + ":" + isoPy}
		out := runPOSIXHook(t, shPath, script, `{"conversationId":"c1","rootConversationId":"c1"}`, env)
		msg := mustDecodeInject(t, out)
		if !strings.Contains(msg, "[mnemon] Memory active (42 insights, 99 edges).") {
			t.Errorf("expected stats line, got: %q", msg)
		}
		if !strings.Contains(msg, "GUIDE-2") {
			t.Errorf("expected GUIDE-2, got: %q", msg)
		}

		writeFileMkdir(t, filepath.Join(dataDir, "prompt", "antigravity", "guide.md"), []byte("GUIDE-1"))
		out = runPOSIXHook(t, shPath, script, `{}`, env)
		msg = mustDecodeInject(t, out)
		if !strings.Contains(msg, "GUIDE-1") {
			t.Errorf("expected GUIDE-1, got: %q", msg)
		}
	})

	t.Run("MNEMON_BIN and HOME/go/bin fallback", func(t *testing.T) {
		home := t.TempDir()
		customBin := writeFakePOSIXMnemon(t, t.TempDir(), `{"total_insights":3,"edge_count":5}`)
		out := runPOSIXHook(t, shPath, script, `{}`, []string{
			"HOME=" + home,
			"MNEMON_BIN=" + customBin,
			"PATH=" + isoPy,
		})
		msg := mustDecodeInject(t, out)
		if msg != "[mnemon] Memory active (3 insights, 5 edges)." {
			t.Errorf("MNEMON_BIN status = %q", msg)
		}

		writeFakePOSIXMnemon(t, filepath.Join(home, "go", "bin"), "")
		out = runPOSIXHook(t, shPath, script, `{}`, []string{"HOME=" + home, "PATH=" + isoPy})
		msg = mustDecodeInject(t, out)
		if msg != "[mnemon] Memory active." {
			t.Errorf("HOME/go/bin fallback = %q", msg)
		}
	})

	t.Run("invalid UTF-8 guide exits 0 without lone surrogates", func(t *testing.T) {
		home := t.TempDir()
		writeFileMkdir(t, filepath.Join(home, ".mnemon", "prompt", "antigravity", "guide.md"), []byte("good\xff\xfebad\n"))
		out := runPOSIXHook(t, shPath, script, `{}`, []string{"HOME=" + home, "PATH=" + isoPy, "LC_ALL=C"})
		if strings.Contains(string(out), `\ud`) {
			t.Errorf("raw stdout contains lone surrogate escape: %s", out)
		}
		msg := mustDecodeInject(t, out)
		if !strings.Contains(msg, "good\ufffd\ufffdbad") {
			t.Errorf("expected replacement chars in %q", msg)
		}
	})
}

// TestAntigravityRemindHookPOSIX tests remind.sh on Unix with /bin/sh + python3.
func TestAntigravityRemindHookPOSIX(t *testing.T) {
	shPath, pyPath := requirePOSIXShAndPython3(t)
	script := writeExecutable(t, t.TempDir(), "remind.sh", AntigravityRemindHook)
	isoPy := isolatedPython3Bin(t, pyPath)

	t.Run("missing python3 returns silent empty object", func(t *testing.T) {
		out := runPOSIXHook(t, shPath, script, `{}`, []string{"HOME=" + t.TempDir(), "PATH=" + t.TempDir()})
		assertSilentJSON(t, out)
	})

	env := []string{"HOME=" + t.TempDir(), "PATH=" + isoPy}
	for _, tc := range []struct{ name, stdin string }{
		{"invocationNum zero main", `{"invocationNum":0,"conversationId":"c1","rootConversationId":"c1"}`},
		{"invocationNum omitted", `{}`},
		{"invocationNum null", `{"invocationNum":null}`},
	} {
		t.Run("emit/"+tc.name, func(t *testing.T) {
			out := runPOSIXHook(t, shPath, script, tc.stdin, env)
			msg := mustDecodeInject(t, out)
			if msg != antigravityRemindMessage {
				t.Fatalf("systemMessage = %q, want %q", msg, antigravityRemindMessage)
			}
		})
	}

	for _, tc := range []struct{ name, stdin string }{
		{"invocationNum one", `{"invocationNum":1}`},
		{"invocationNum string", `{"invocationNum":"0"}`},
		{"invocationNum bool false", `{"invocationNum":false}`},
		{"subagent", `{"invocationNum":0,"conversationId":"sub","rootConversationId":"root"}`},
		{"malformed json", `{bad json`},
		{"empty stdin", ``},
	} {
		t.Run("silent/"+tc.name, func(t *testing.T) {
			out := runPOSIXHook(t, shPath, script, tc.stdin, env)
			assertSilentJSON(t, out)
		})
	}
}

// TestAntigravityStopHookPOSIX tests stop.sh on Unix with /bin/sh + python3.
func TestAntigravityStopHookPOSIX(t *testing.T) {
	shPath, pyPath := requirePOSIXShAndPython3(t)
	script := writeExecutable(t, t.TempDir(), "stop.sh", AntigravityStopHook)
	isoPy := isolatedPython3Bin(t, pyPath)
	home := t.TempDir()
	env := []string{"HOME=" + home, "PATH=" + isoPy}

	t.Run("missing python3 returns silent empty object", func(t *testing.T) {
		out := runPOSIXHook(t, shPath, script, `{}`, []string{"HOME=" + home, "PATH=" + t.TempDir()})
		assertSilentJSON(t, out)
	})

	makeTranscript := func(t *testing.T, name string, lines []string) string {
		t.Helper()
		p := filepath.Join(home, name)
		writeFileMkdir(t, p, []byte(strings.Join(lines, "\n")+"\n"))
		return p
	}
	mustJSON := func(t *testing.T, v any) string {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	priorOnly := makeTranscript(t, "prior_only.jsonl", []string{
		`{"type":"USER_INPUT","content":"turn 1"}`,
		`{"type":"PLANNER_RESPONSE","content":"[mnemon] saved"}`,
		`{"type":"USER_INPUT","content":"turn 2 mentions mnemon"}`,
		`{"type":"PLANNER_RESPONSE","content":"regular answer"}`,
	})
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{"clean NO_TOOL_CALL", map[string]any{
			"terminationReason":  "NO_TOOL_CALL",
			"fullyIdle":          true,
			"executionNum":       0,
			"continuationActive": false,
			"conversationId":     "c1",
			"rootConversationId": "c1",
		}},
		{"empty object", map[string]any{}},
		{"mnemon only before last USER_INPUT", map[string]any{
			"terminationReason": "NO_TOOL_CALL",
			"transcriptPath":    priorOnly,
		}},
		{"missing transcript fails open", map[string]any{
			"terminationReason": "NO_TOOL_CALL",
			"transcriptPath":    filepath.Join(home, "missing.jsonl"),
		}},
	} {
		t.Run("continue/"+tc.name, func(t *testing.T) {
			out := runPOSIXHook(t, shPath, script, mustJSON(t, tc.payload), env)
			mustDecodeStopContinue(t, out)
		})
	}

	for _, tc := range []struct{ name, stdin string }{
		{"gate1 continuationActive true", `{"continuationActive":true}`},
		{"gate1 executionNum 1", `{"executionNum":1}`},
		{"gate2 terminationReason USER_CANCELED", `{"terminationReason":"USER_CANCELED"}`},
		{"gate3 fullyIdle false", `{"fullyIdle":false}`},
		{"gate4 subagent", `{"conversationId":"sub","rootConversationId":"root"}`},
		{"malformed json", `{bad json`},
		{"empty stdin", ``},
	} {
		t.Run("silent/"+tc.name, func(t *testing.T) {
			out := runPOSIXHook(t, shPath, script, tc.stdin, env)
			assertSilentJSON(t, out)
		})
	}

	tMnemon := makeTranscript(t, "mnemon.jsonl", []string{
		`{"type":"USER_INPUT","content":"hi"}`,
		`{"type":"PLANNER_RESPONSE","content":"Checked MNEMON already."}`,
	})
	tDurable := makeTranscript(t, "durable.jsonl", []string{
		`{"type":"USER_INPUT","content":"hi"}`,
		`{"type":"PLANNER_RESPONSE","content":"No durable memory warranted."}`,
	})
	tZh1 := makeTranscript(t, "zh1.jsonl", []string{
		`{"type":"USER_INPUT","content":"hi"}`,
		`{"type":"PLANNER_RESPONSE","content":"无需持久记忆"}`,
	})
	tZh2 := makeTranscript(t, "zh2.jsonl", []string{
		`{"type":"USER_INPUT","content":"hi"}`,
		`{"type":"PLANNER_RESPONSE","content":"已写入记忆"}`,
	})
	tToolCalls := makeTranscript(t, "tools.jsonl", []string{
		`{"type":"USER_INPUT","content":"hi"}`,
		`{"type":"PLANNER_RESPONSE","content":"ok","tool_calls":[{"name":"sh","args":{"cmd":"mnemon remember x"}}]}`,
	})
	tNoUser := makeTranscript(t, "nouser.jsonl", []string{
		`{"type":"PLANNER_RESPONSE","content":"[mnemon] ok"}`,
	})
	tInvalidUTF8 := filepath.Join(home, "bad_utf8.jsonl")
	writeFileMkdir(t, tInvalidUTF8, []byte("{\"type\":\"USER_INPUT\",\"content\":\"\xff\xfe\"}\n{\"type\":\"PLANNER_RESPONSE\",\"content\":\"\xff mnemon\"}\n"))
	_ = makeTranscript(t, filepath.Join("tilde_dir", "t.jsonl"), []string{
		`{"type":"USER_INPUT","content":"hi"}`,
		`{"type":"PLANNER_RESPONSE","content":"无需持久记忆"}`,
	})

	for _, tc := range []struct{ name, path string }{
		{"content mnemon", tMnemon},
		{"content durable memory", tDurable},
		{"content CJK persistent memory", tZh1},
		{"content CJK write memory", tZh2},
		{"tool_calls mnemon", tToolCalls},
		{"no USER_INPUT", tNoUser},
		{"invalid UTF-8 bytes", tInvalidUTF8},
		{"tilde slash expansion", "~/tilde_dir/t.jsonl"},
	} {
		t.Run("silent/gate5/"+tc.name, func(t *testing.T) {
			stdin := mustJSON(t, map[string]any{
				"terminationReason": "NO_TOOL_CALL",
				"fullyIdle":         true,
				"transcriptPath":    tc.path,
			})
			out := runPOSIXHook(t, shPath, script, stdin, env)
			assertSilentJSON(t, out)
		})
	}
}
