package sessioninput

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestStripUserEnvelopesUnit(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "single_system_reminder_cold_start_pointer",
			in: "<system-reminder>\n" +
				"You are a background worker.\n" +
				"Context: #6 (酸种面包) — load current facts and timeline.\n" +
				"</system-reminder>\n\n" +
				"请问二发折叠间隔改成 45 分钟合理吗？",
			want: "请问二发折叠间隔改成 45 分钟合理吗？",
		},
		{
			name: "stacked_sequential_system_reminders_with_attributes",
			in: "<system-reminder>\nSession hook active\n</system-reminder>\n" +
				"<system-reminder mode=\"turn\">\nBound View: #6 (酸种面包) — 鲁邦种水合率 78%\n</system-reminder>\n\n" +
				"核算 800g 面粉配方克重",
			want: "核算 800g 面粉配方克重",
		},
		{
			name: "nested_double_system_reminder_from_host_cli_hook_wrapper",
			in: "<system-reminder>\n<system-reminder>\n! #6 酸种面包: 水合率 -> 78%\n</system-reminder>\n</system-reminder>\n\n" +
				"Check hydration formula",
			want: "Check hydration formula",
		},
		{
			name: "deeply_nested_and_sibling_system_reminders_plus_stacked",
			in: "<system-reminder>\n" +
				"outer head\n" +
				"<system-reminder source=\"hook\">\n<system-reminder>\ndeepest turn delta\n</system-reminder>\n</system-reminder>\n" +
				"<system-reminder>sibling reminder</system-reminder>\n" +
				"outer tail\n" +
				"</system-reminder>\n" +
				"<system-reminder>\nworker bound view #9\n</system-reminder>\n" +
				"Implement zero-copy parser",
			want: "Implement zero-copy parser",
		},
		{
			name: "self_closing_system_reminder_tags",
			in:   "<system-reminder/>\n<system-reminder mode=\"noop\" />\nRun SQLite benchmark",
			want: "Run SQLite benchmark",
		},
		{
			name: "pure_nested_system_reminder_dropped",
			in:   "  <system-reminder>\n<system-reminder>\nContext: #6 (酸种面包) — load timeline\n</system-reminder>\n</system-reminder>\n  ",
			want: "",
		},
		{
			name: "unclosed_literal_system_reminder_kept_intact",
			in:   "<system-reminder>why did my log show this unclosed line?",
			want: "<system-reminder>why did my log show this unclosed line?",
		},
		{
			name: "unclosed_nested_system_reminder_kept_intact",
			in:   "<system-reminder>\n<system-reminder>\nunbalanced inner\n</system-reminder>\nuser text",
			want: "<system-reminder>\n<system-reminder>\nunbalanced inner\n</system-reminder>\nuser text",
		},
		{
			name: "closed_system_reminder_followed_by_unclosed_literal_preserves_literal",
			in:   "<system-reminder>hook</system-reminder>\n<system-reminder>why did my log show this unclosed line?",
			want: "<system-reminder>why did my log show this unclosed line?",
		},
		{
			name: "prefix_collision_tag_name_untouched",
			in:   "<system-reminder-demo>keep this</system-reminder-demo>",
			want: "<system-reminder-demo>keep this</system-reminder-demo>",
		},
		{
			name: "third_party_tags_untouched_by_universal_stripper",
			in:   "<environment_context>darwin</environment_context>\nKeep per-harness boundary",
			want: "<environment_context>darwin</environment_context>\nKeep per-harness boundary",
		},
		{
			name: "normal_user_bracket_prefix_untouched",
			in:   "[WIP] Fix SQLite WAL checkpoint contention",
			want: "[WIP] Fix SQLite WAL checkpoint contention",
		},
		{
			name: "normal_user_less_than_and_generics_untouched",
			in:   "if latency < 80 && Map<string, Vec<u8>> is used, does it allocate?",
			want: "if latency < 80 && Map<string, Vec<u8>> is used, does it allocate?",
		},
		{
			name: "normal_user_fenced_code_block_with_system_reminder_untouched",
			in:   "Why does `<system-reminder>` work like this?\n```xml\n<system-reminder>\nexample\n</system-reminder>\n```",
			want: "Why does `<system-reminder>` work like this?\n```xml\n<system-reminder>\nexample\n</system-reminder>\n```",
		},
		{
			name: "normal_leading_html_tag_untouched",
			in:   "<div class=\"banner\">Keep raw HTML prompt</div>",
			want: "<div class=\"banner\">Keep raw HTML prompt</div>",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripUserEnvelopes(tc.in); got != tc.want {
				t.Fatalf("stripUserEnvelopes(%q)\ngot:  %q\nwant: %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSystemReminderStrippingAcrossFormatsAnd88Agents(t *testing.T) {
	if gotFormats := len(Formats()); gotFormats < 88 {
		t.Fatalf("expected at least 88 registered agent formats sharing transcript.say choke point, got %d", gotFormats)
	}

	ctx := t.Context()
	tmp := t.TempDir()

	codexLinePure := `{"type":"event_msg","timestamp":"2026-12-11T10:00:02Z","payload":{"type":"user_message","id":"u-pure","message":"<system-reminder>\n<system-reminder>\n#6 酸种面包 鲁邦种秘方\n</system-reminder>\n</system-reminder>"}}`
	codexLineReal := `{"type":"event_msg","timestamp":"2026-12-11T10:01:02Z","payload":{"type":"user_message","id":"u-real","message":"<system-reminder>\n<system-reminder>\n! #6 酸种面包 鲁邦种秘方\n</system-reminder>\n</system-reminder>\n<system-reminder>\nContext: #6 (酸种面包) — load timeline\n</system-reminder>\n\n排查 Raft 日志快照截断延迟"}}`
	codexLines := []string{
		`{"type":"session_meta","timestamp":"2026-12-11T10:00:00Z","payload":{"id":"codex-env-1","cwd":"/work/raft"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:00:01Z","payload":{"type":"task_started"}}`,
		codexLinePure,
		`{"type":"event_msg","timestamp":"2026-12-11T10:00:03Z","payload":{"type":"agent_message","id":"a-1","message":"Ready."}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:00:04Z","payload":{"type":"task_complete"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:01:01Z","payload":{"type":"task_started"}}`,
		codexLineReal,
		`{"type":"event_msg","timestamp":"2026-12-11T10:01:03Z","payload":{"type":"agent_message","id":"a-2","message":"<system-reminder>assistant literal example stays intact</system-reminder>"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:01:04Z","payload":{"type":"task_complete"}}`,
	}
	codexBody := strings.Join(codexLines, "\n") + "\n"
	codexPath := fixture(t, tmp, "codex/rollout-env.jsonl", codexBody)

	codexRes := checkRead(t, "codex", codexPath)
	codexInv, err := Inspect(ctx, "codex", codexPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(codexRes.Sessions) != 1 || len(codexInv.Sessions) != 1 {
		t.Fatalf("unexpected codex sessions: read=%d inv=%d", len(codexRes.Sessions), len(codexInv.Sessions))
	}
	cs := codexRes.Sessions[0]
	if len(cs.Records) != 3 || codexInv.Sessions[0].Messages != 3 {
		t.Fatalf("expected 3 records (pure envelope dropped) in both Read and Inspect, got read=%d inv=%d: %+v", len(cs.Records), codexInv.Sessions[0].Messages, cs.Records)
	}
	if cs.Title != "排查 Raft 日志快照截断延迟" {
		t.Fatalf("expected clean title from stripped user prompt, got %q", cs.Title)
	}
	if cs.Records[1].Role != "user" || cs.Records[1].Content != "排查 Raft 日志快照截断延迟" {
		t.Fatalf("unexpected stripped user record: %+v", cs.Records[1])
	}
	wantOffset := int64(strings.Index(codexBody, codexLineReal))
	if cs.Records[1].ByteOffset != wantOffset || cs.Records[1].ByteLen != len(codexLineReal)+1 || cs.Records[1].LineNo != 7 {
		t.Fatalf("physical locator mutated: got offset=%d len=%d line=%d, want offset=%d len=%d line=7",
			cs.Records[1].ByteOffset, cs.Records[1].ByteLen, cs.Records[1].LineNo, wantOffset, len(codexLineReal)+1)
	}
	if !strings.Contains(cs.Records[2].Content, "<system-reminder>assistant literal example stays intact</system-reminder>") {
		t.Fatalf("assistant text should never have envelopes stripped: %+v", cs.Records[2])
	}

	claudePath := fixture(t, tmp, "claude/proj/env.jsonl", strings.Join([]string{
		`{"type":"user","uuid":"u0","parentUuid":null,"sessionId":"claude-env-1","message":{"role":"user","content":"<system-reminder>\n<system-reminder>\n#6 酸种面包\n</system-reminder>\n</system-reminder>"}}`,
		`{"type":"user","uuid":"u1","parentUuid":"u0","sessionId":"claude-env-1","message":{"role":"user","content":"<ide_opened_file>main.go</ide_opened_file>\n<system-reminder>\n<system-reminder>\nBound View #6 酸种面包\n</system-reminder>\n</system-reminder>\nKeep generics: Box<T> && x < 10"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"claude-env-1","message":{"role":"assistant","content":"Confirmed Box<T>."}}`,
	}, "\n")+"\n")
	claudeRes := checkRead(t, "claude", claudePath)
	claudeInv, err := Inspect(ctx, "claude", claudePath)
	if err != nil {
		t.Fatal(err)
	}
	if dialogue(claudeRes) != "user: Keep generics: Box<T> && x < 10\nassistant: Confirmed Box<T>." {
		t.Fatalf("unexpected claude dialogue: %s", dialogue(claudeRes))
	}
	if claudeInv.Sessions[0].Messages != len(claudeRes.Sessions[0].Records) {
		t.Fatalf("claude inventory mismatch: inv=%d read=%d", claudeInv.Sessions[0].Messages, len(claudeRes.Sessions[0].Records))
	}

	ocPath := filepath.Join(tmp, "opencode", "opencode.db")
	fixture(t, tmp, "opencode/.keep", "")
	ocDB, err := sql.Open("sqlite", ocPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ocDB.Exec(`
		CREATE TABLE session (id TEXT PRIMARY KEY);
		CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT);
		CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT);
		INSERT INTO session VALUES ('oc-1');
		INSERT INTO message VALUES
			('m-pure', 'oc-1', 1700000000, '{"role":"user"}'),
			('m-work', 'oc-1', 1700000001, '{"role":"user"}'),
			('m-asst', 'oc-1', 1700000002, '{"role":"assistant"}');
		INSERT INTO part VALUES
			('p-1', 'm-pure', 'oc-1', 1700000000, '{"type":"text","text":"<system-reminder>\n#6 酸种面包\n</system-reminder>"}'),
			('p-2', 'm-work', 'oc-1', 1700000001, '{"type":"text","text":"<system-reminder>\n<system-reminder>\n! #6 酸种面包 水合率78%\n</system-reminder>\n</system-reminder>\n<system-reminder>\nYou are a background worker.\nContext: #6 (酸种面包) — load timeline\n</system-reminder>\n\n验证 OpenCode SQLite 清洗"}'),
			('p-3', 'm-asst', 'oc-1', 1700000002, '{"type":"text","text":"SQLite 清洗完成。"}');
	`)
	_ = ocDB.Close()
	if err != nil {
		t.Fatal(err)
	}
	ocRes := checkRead(t, "opencode", ocPath)
	ocInv, err := Inspect(ctx, "opencode", ocPath)
	if err != nil {
		t.Fatal(err)
	}
	if dialogue(ocRes) != "user: 验证 OpenCode SQLite 清洗\nassistant: SQLite 清洗完成。" {
		t.Fatalf("unexpected opencode dialogue: %s", dialogue(ocRes))
	}
	if ocInv.Sessions[0].Messages != 2 {
		t.Fatalf("expected 2 public messages in opencode inventory, got %d", ocInv.Sessions[0].Messages)
	}

	curPath := filepath.Join(tmp, "cursor-ide", "state.vscdb")
	fixture(t, tmp, "cursor-ide/.keep", "")
	curDB, err := sql.Open("sqlite", curPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = curDB.Exec(`
		CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value TEXT);
		INSERT INTO cursorDiskKV VALUES ('composerData:cur-1', '{"conversation":[{"bubbleId":"cb-pure","type":1,"text":"<system-reminder>\n#6 酸种面包\n</system-reminder>"},{"bubbleId":"cb-work","type":1,"text":"<system-reminder>\n<system-reminder>\nBound View: #6 (酸种面包)\n</system-reminder>\n</system-reminder>\n\n验证 Cursor state.vscdb 清洗"},{"bubbleId":"cb-asst","type":2,"text":"Cursor 清洗完成。"}]}');
	`)
	_ = curDB.Close()
	if err != nil {
		t.Fatal(err)
	}
	curRes := checkRead(t, "cursor-ide", curPath)
	curInv, err := Inspect(ctx, "cursor-ide", curPath)
	if err != nil {
		t.Fatal(err)
	}
	if dialogue(curRes) != "user: 验证 Cursor state.vscdb 清洗\nassistant: Cursor 清洗完成。" {
		t.Fatalf("unexpected cursor-ide dialogue: %s", dialogue(curRes))
	}
	if curInv.Sessions[0].Messages != 2 {
		t.Fatalf("expected 2 public messages in cursor-ide inventory, got %d", curInv.Sessions[0].Messages)
	}
}
