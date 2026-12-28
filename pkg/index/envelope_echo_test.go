package index

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/pkg/sessioninput"
)

func TestResolveJSONLMessageOrderBeforeSync(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, role, record, before, after, quote string
	}{
		{
			"multiline", "user",
			`{"type":"event_msg","payload":{"type":"user_message","id":"m1","message":"%s"}}`,
			`verify\npublish`, `publish\nverify`, "verify\npublish",
		},
		{
			"multipart", "user",
			`{"type":"response_item","payload":{"type":"message","role":"user","id":"m1","content":[%s]}}`,
			`{"type":"input_text","text":"verify"},{"type":"input_text","text":"publish"}`,
			`{"type":"input_text","text":"publish"},{"type":"input_text","text":"verify"}`,
			"verify\npublish",
		},
		{
			"assistant multipart", "assistant",
			`{"type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","id":"m1","content":[%s]}}`,
			`{"type":"output_text","text":"checked"},{"type":"output_text","text":"published"}`,
			`{"type":"output_text","text":"published"},{"type":"output_text","text":"checked"}`,
			"checked\npublished",
		},
		{
			"repeated line", "user",
			`{"type":"event_msg","payload":{"type":"user_message","id":"m1","message":"%s"}}`,
			`one\ntwo\none`, `one\ntwo\ntwo`, "one\ntwo\none",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(value string) string {
				user := `{"type":"event_msg","payload":{"type":"user_message","id":"u1","message":"What happened?"}}`
				assistant := `{"type":"event_msg","payload":{"type":"agent_message","id":"m2","message":"OK."}}`
				if tc.role == "assistant" {
					assistant = fmt.Sprintf(tc.record, value)
				} else {
					user = fmt.Sprintf(tc.record, value)
				}
				return writeFixture(t, dir, "rollout-demo.jsonl", strings.Join([]string{
					`{"type":"session_meta","payload":{"id":"demo","cwd":"/demo"}}`,
					`{"type":"event_msg","payload":{"type":"task_started"}}`,
					user,
					assistant,
					`{"type":"event_msg","payload":{"type":"task_complete"}}`,
				}, "\n")+"\n")
			}
			source := write(tc.before)
			s, err := Open(filepath.Join(dir, "index.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err := Sync(ctx, s, SyncOptions{Sources: []SourceRoot{{Agent: "codex", Roots: []string{source}}}}); err != nil {
				t.Fatal(err)
			}
			req := ResolveRequest{MessageUID: "session://codex/demo#" + tc.role + "/m1", ExpectedSHA256: ContentSHA256(tc.quote)}
			got, err := s.Resolve(ctx, req)
			if err != nil || got.Status != "verified" || !got.HashVerified || got.Quote != tc.quote || got.LocatorKind != "jsonl_offset" {
				t.Fatalf("unchanged: %+v, %v", got, err)
			}
			write(tc.after)
			got, err = s.Resolve(ctx, req)
			if err != nil || got.Status != "modified" || got.HashVerified {
				t.Fatalf("edited before sync: %+v, %v", got, err)
			}
		})
	}
}

func TestResolveVerifiesIndexedTextWithoutExposingMaskedSource(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	source := filepath.Join(dir, "brain", "task", ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(source), 0700); err != nil {
		t.Fatal(err)
	}
	log := `{"step_index":1,"status":"DONE","source":"USER_EXPLICIT","type":"USER_INPUT","content":"Contact desk\u0040example.org on Friday.","created_at":"2026-12-04T15:12:27Z"}
{"step_index":2,"status":"DONE","source":"MODEL","type":"PLANNER_RESPONSE","content":"OK."}
`
	if err := os.WriteFile(source, []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := Sync(ctx, s, SyncOptions{Sources: []SourceRoot{{Agent: "antigravity", Roots: []string{source}}}}); err != nil {
		t.Fatal(err)
	}
	var req ResolveRequest
	if err := s.DB().QueryRow("SELECT message_uid,content_sha256 FROM idx_messages WHERE role='user'").Scan(&req.MessageUID, &req.ExpectedSHA256); err != nil {
		t.Fatal(err)
	}
	got, err := s.Resolve(ctx, req)
	if err != nil || !got.HashVerified || got.Quote != "Contact [email] on Friday." || got.RawSourceLine != "" {
		t.Fatalf("masked citation: %s, %v", got.Status, err)
	}
	if err := os.WriteFile(source, []byte(strings.Replace(log, "Friday", "Sunday", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = s.Resolve(ctx, req)
	if err != nil || got.HashVerified || got.Status != "modified" || got.RawSourceLine != "" {
		t.Fatalf("edited citation: %s, %v", got.Status, err)
	}
}

func TestEnvelopeEchoZeroPollutionAcrossAgentsAndFTSResolve(t *testing.T) {
	if gotFormats := len(sessioninput.Formats()); gotFormats < 88 {
		t.Fatalf("expected at least 88 registered agent formats, got %d", gotFormats)
	}

	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	ws := CanonicalCWD(filepath.Join(tmp, "ws-echo"))
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}

	codexDir := filepath.Join(tmp, "codex")
	claudeDir := filepath.Join(tmp, "claude")
	opencodeDir := filepath.Join(tmp, "opencode")
	cursorDir := filepath.Join(tmp, "cursor-ide")
	for _, d := range []string{codexDir, claudeDir, opencodeDir, cursorDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	codexFile := writeFixture(t, codexDir, "rollout-echo.jsonl", strings.Join([]string{
		fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-11T10:00:00Z","payload":{"id":"codex-echo-1","cwd":%q,"git":{"branch":"main"}}}`, ws),
		`{"type":"event_msg","timestamp":"2026-12-11T10:00:01Z","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:00:02Z","payload":{"type":"user_message","id":"u-pure","message":"<system-reminder>\n<system-reminder>\nBound View: #6 (酸种面包) — sourdoughlevainecho 发酵水合率 78%\n</system-reminder>\n</system-reminder>"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:00:03Z","payload":{"type":"agent_message","id":"a-pure","message":"Ack."}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:00:04Z","payload":{"type":"task_complete"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:01:00Z","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:01:01Z","payload":{"type":"user_message","id":"u-nested","message":"<system-reminder>\n<system-reminder>\n! #6 酸种面包: sourdoughlevainecho 鲁邦种石板预热\n</system-reminder>\n</system-reminder>\n\n请优化石英谐振器采样抖动 quartzjittertarget"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:01:02Z","payload":{"type":"agent_message","id":"a-nested","message":"采样参数已收敛并写入寄存器。"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:01:03Z","payload":{"type":"task_complete"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:02:00Z","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:02:01Z","payload":{"type":"user_message","id":"u-coldstart","message":"<system-reminder>\nhook reminder\n</system-reminder>\n<system-reminder>\nYou are a background worker.\nContext: #6 (酸种面包) — sourdoughlevainecho\n</system-reminder>\n\n真实任务：校准脉冲星计时残差 pulsartimingtarget"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:02:02Z","payload":{"type":"agent_message","id":"a-coldstart","message":"脉冲星计时残差校准完毕。"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:02:03Z","payload":{"type":"task_complete"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:03:00Z","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:03:01Z","payload":{"type":"user_message","id":"u-unclosed","message":"<system-reminder> literal unclosed user log paste unclosedliteraltarget"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:03:02Z","payload":{"type":"agent_message","id":"a-unclosed","message":"已分析该未闭合日志行。"}}`,
		`{"type":"event_msg","timestamp":"2026-12-11T10:03:03Z","payload":{"type":"task_complete"}}`,
	}, "\n")+"\n")

	claudeFile := writeFixture(t, claudeDir, "proj/claude-echo.jsonl", strings.Join([]string{
		fmt.Sprintf(`{"type":"user","uuid":"cu-pure","parentUuid":null,"sessionId":"claude-echo-1","cwd":%q,"timestamp":"2026-12-11T11:00:00Z","message":{"role":"user","content":"<system-reminder>\n<system-reminder>\n#6 酸种面包 sourdoughlevainecho\n</system-reminder>\n</system-reminder>"}}`, ws),
		fmt.Sprintf(`{"type":"user","uuid":"cu-1","parentUuid":"cu-pure","sessionId":"claude-echo-1","cwd":%q,"timestamp":"2026-12-11T11:00:05Z","message":{"role":"user","content":"<ide_opened_file>osc.go</ide_opened_file>\n<system-reminder>\n<system-reminder>\n#6 酸种面包 sourdoughlevainecho\n</system-reminder>\n</system-reminder>\n检查泛型比较 Vec<T> && a < b:\n`+"```go\\nif a < b { return }\\n```"+` claudegenerictarget"}}`, ws),
		fmt.Sprintf(`{"type":"assistant","uuid":"ca-1","parentUuid":"cu-1","sessionId":"claude-echo-1","cwd":%q,"timestamp":"2026-12-11T11:00:09Z","message":{"role":"assistant","content":"泛型边界校验正常。"}}`, ws),
	}, "\n")+"\n")

	ocDBPath := filepath.Join(opencodeDir, "opencode.db")
	ocDB, err := sql.Open("sqlite", ocDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ocDB.Exec(`
		CREATE TABLE session (id TEXT PRIMARY KEY);
		CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT);
		CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT);
		INSERT INTO session VALUES ('oc-echo-1');
		INSERT INTO message VALUES
			('om-pure', 'oc-echo-1', 1765450000, '{"role":"user"}'),
			('om-real', 'oc-echo-1', 1765450010, '{"role":"user"}'),
			('om-asst', 'oc-echo-1', 1765450020, '{"role":"assistant"}');
		INSERT INTO part VALUES
			('op-1', 'om-pure', 'oc-echo-1', 1765450000, '{"type":"text","text":"<system-reminder>\n#6 酸种面包 sourdoughlevainecho\n</system-reminder>"}'),
			('op-2', 'om-real', 'oc-echo-1', 1765450010, '{"type":"text","text":"<system-reminder>\n<system-reminder>\n! #6 酸种面包 sourdoughlevainecho\n</system-reminder>\n</system-reminder>\n<system-reminder mode=\"worker\">\nBound View: #6 (酸种面包) — sourdoughlevainecho\n</system-reminder>\n重构棱镜光谱仪驱动 prismspectrometertarget"}'),
			('op-3', 'om-asst', 'oc-echo-1', 1765450020, '{"type":"text","text":"驱动重构已完成。"}');
	`)
	_ = ocDB.Close()
	if err != nil {
		t.Fatal(err)
	}

	curDBPath := filepath.Join(cursorDir, "state.vscdb")
	curDB, err := sql.Open("sqlite", curDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = curDB.Exec(`
		CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value TEXT);
		INSERT INTO cursorDiskKV VALUES ('composerData:cur-echo-1', '{"conversation":[{"bubbleId":"cb-pure","type":1,"text":"<system-reminder>\n#6 酸种面包 sourdoughlevainecho\n</system-reminder>"},{"bubbleId":"cb-real","type":1,"text":"<system-reminder>\n<system-reminder>\nhook turn\n</system-reminder>\n</system-reminder>\n<system-reminder>\nYou are a background worker.\nContext: #6 (酸种面包) — sourdoughlevainecho\n</system-reminder>\n\n排查磁悬浮轴承控制环 maglevbearingtarget"},{"bubbleId":"cb-asst","type":2,"text":"控制环相位裕度已修复。"}]}');
	`)
	_ = curDB.Close()
	if err != nil {
		t.Fatal(err)
	}

	store, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ev, err := Sync(ctx, store, SyncOptions{
		Sources: []SourceRoot{
			{Agent: "codex", Roots: []string{codexDir}},
			{Agent: "claude", Roots: []string{claudeDir}},
			{Agent: "opencode", Roots: []string{opencodeDir}},
			{Agent: "cursor-ide", Roots: []string{cursorDir}},
		},
	})
	if err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	if ev.Errors != 0 || ev.SessionsUpdated != 4 || ev.MessagesWritten != 13 {
		t.Fatalf("unexpected sync event: %+v", ev)
	}

	guard := NewGuard(dbPath, "")
	defer guard.Close()

	for _, pollutedQuery := range []string{
		"酸种面包",
		"鲁邦种",
		"sourdoughlevainecho",
		"Bound View",
		"view-routed ACP worker",
	} {
		for _, sc := range []Scope{{All: true}, {All: true, IncludeAutomated: true}, {CWD: ws}} {
			sRes, serr := guard.Search(ctx, SearchRequest{Query: pollutedQuery, Scope: sc, Limit: 20})
			if serr != nil {
				t.Fatalf("search %q error: %v", pollutedQuery, serr)
			}
			if sRes.RowCount != 0 {
				t.Fatalf("expected 0 false-positive FTS/CJK hits for envelope content %q (scope=%+v), got %d: %+v", pollutedQuery, sc, sRes.RowCount, sRes.Rows)
			}
		}
	}

	rawCheck, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT message_uid, dialogue_text FROM messages WHERE dialogue_text LIKE '%</system-reminder>%' OR dialogue_text LIKE '%酸种面包%' OR dialogue_text LIKE '%sourdoughlevainecho%'`,
		Scope: Scope{All: true, IncludeAutomated: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rawCheck.RowCount != 0 {
		t.Fatalf("polluted envelope text or dangling closing tag leaked into idx_messages: %+v", rawCheck.Rows)
	}

	expectedHits := []struct {
		query            string
		wantSubstr       string
		wantFile         string
		wantVerify       bool
		includeAutomated bool
	}{
		{"quartzjittertarget", "请优化石英谐振器采样抖动", codexFile, true, false},
		{"石英谐振器", "请优化石英谐振器采样抖动", codexFile, true, false},
		{"pulsartimingtarget", "真实任务：校准脉冲星计时残差", codexFile, true, false},
		{"unclosedliteraltarget", "<system-reminder> literal unclosed user log paste", codexFile, true, true},
		{"claudegenerictarget", "Vec<T> && a < b", claudeFile, true, false},
		{"prismspectrometertarget", "重构棱镜光谱仪驱动", ocDBPath, true, false},
		{"maglevbearingtarget", "排查磁悬浮轴承控制环", curDBPath, true, false},
	}

	for _, tc := range expectedHits {
		sRes, serr := guard.Search(ctx, SearchRequest{Query: tc.query, Scope: Scope{All: true, IncludeAutomated: tc.includeAutomated}, Limit: 10})
		if serr != nil {
			t.Fatalf("search %q failed: %v", tc.query, serr)
		}
		if sRes.RowCount != 1 {
			t.Fatalf("search %q expected 1 clean hit, got %d: %+v", tc.query, sRes.RowCount, sRes.Rows)
		}
		uid, _ := sRes.Rows[0]["message_uid"].(string)
		resolved, rerr := store.Resolve(ctx, ResolveRequest{MessageUID: uid})
		if rerr != nil {
			t.Fatalf("resolve %q (%s) failed: %v", tc.query, uid, rerr)
		}
		if !strings.Contains(resolved.FullText, tc.wantSubstr) {
			t.Fatalf("resolve %q fullText=%q missing %q", tc.query, resolved.FullText, tc.wantSubstr)
		}
		if strings.Contains(resolved.FullText, "酸种面包") || strings.Contains(resolved.FullText, "</system-reminder>") {
			t.Fatalf("resolve %q fullText still polluted: %q", tc.query, resolved.FullText)
		}
		if CanonicalCWD(resolved.SourcePath) != CanonicalCWD(tc.wantFile) {
			t.Fatalf("resolve %q sourcePath=%q, want %q", tc.query, resolved.SourcePath, tc.wantFile)
		}
		if tc.wantVerify && (resolved.Status != "verified" || !resolved.HashVerified) {
			t.Fatalf("resolve %q expected verified=true, got status=%s hashVerified=%v loc=%+v", tc.query, resolved.Status, resolved.HashVerified, resolved.SourceLocator)
		}
	}
}

func TestResolveRolloutChecksMessageIdentity(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	write := func(firstID, first, second string) string {
		return writeFixture(t, dir, "rollout-demo.jsonl", strings.Join([]string{
			`{"type":"session_meta","payload":{"id":"demo","cwd":"/demo"}}`,
			`{"type":"event_msg","payload":{"type":"task_started"}}`,
			fmt.Sprintf(`{"type":"history_mutation","payload":{"operation":"append","items":[{"type":"message","role":"user","id":"%s","content":[{"type":"input_text","text":"%s"}]},{"type":"message","role":"user","id":"m2","content":[{"type":"input_text","text":"%s"}]}]}}`, firstID, first, second),
			fmt.Sprintf(`{"type":"history_mutation","payload":{"operation":"append","items":[{"type":"message","role":"user","content":[{"type":"input_text","text":"%s"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"%s"}]}]}}`, first, second),
			`{"type":"event_msg","payload":{"type":"agent_message","message":"Done."}}`,
			`{"type":"event_msg","payload":{"type":"task_complete"}}`,
		}, "\n")+"\n")
	}
	source := write("m1", "verify", "deploy")
	s, err := Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := Sync(ctx, s, SyncOptions{Sources: []SourceRoot{{Agent: "codex", Roots: []string{source}}}}); err != nil {
		t.Fatal(err)
	}
	check := func(suffix, text, status string) {
		t.Helper()
		got, err := s.Resolve(ctx, ResolveRequest{MessageUID: "session://codex/demo#" + suffix, ExpectedSHA256: ContentSHA256(text)})
		if err != nil || got.Status != status || got.HashVerified != (status == "verified") {
			t.Fatalf("%s: want %s, got %+v, %v", suffix, status, got, err)
		}
	}
	check("user/m1", "verify", "verified")
	check("user/m2", "deploy", "verified")
	check("user/ordinal-3", "verify", "verified")
	check("user/ordinal-4", "deploy", "verified")
	check("assistant/ordinal-5", "Done.", "verified")
	write("m1", "deploy", "verify")
	check("user/m1", "verify", "modified")
	check("user/m2", "deploy", "modified")
	check("user/ordinal-3", "verify", "modified")
	check("user/ordinal-4", "deploy", "modified")
	write("m3", "verify", "deploy")
	check("user/m1", "verify", "modified")
	check("user/m2", "deploy", "verified")
}
