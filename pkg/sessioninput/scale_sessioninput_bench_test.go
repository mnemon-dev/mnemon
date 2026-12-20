package sessioninput

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

var (
	refCardPattern     = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	refSSNPattern      = regexp.MustCompile(`\b(\d{3})-(\d{2})-(\d{4})\b`)
	refIBANPattern     = regexp.MustCompile(`\b[A-Z]{2}\d{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,4})?\b`)
	refSecretPattern   = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}|\bAKIA[0-9A-Z]{16}\b|\bgh[pousr]_[A-Za-z0-9]{36,}\b|\bxox[abprs]-\d+-[A-Za-z0-9-]{10,}|\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}|-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
	refPasswordPattern = regexp.MustCompile(`(?i)\b(password|passwd|passcode|pin(?: code)?)(\s*(?:is|:|=)\s*)([^\s"'.,;\[\]<>{}()]{4,})`)
	refPasswordValue   = regexp.MustCompile(`[0-9!@#$%^&*+=?~-]`)
	refEmailPattern    = regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b`)
	refPhonePattern    = regexp.MustCompile(`(?:\+\d{1,3}[ .-]?)?(?:\(\d{3}\)|\b\d{3})[ .-]\d{3}[ .-]\d{4}\b`)
	refAccountPattern  = regexp.MustCompile(`(?i)(\b(?:bank\s+)?(?:account|acct)(?:\s+(?:number|no\.?|#))?\s*(?:is\s+|:\s*|=\s*|#\s*)?)(\d(?:[ -]?\d){7,16})\b`)
	refPassportPattern = regexp.MustCompile(`(?i)(\bpassport(?:\s+(?:number|no\.?|#))?\s*(?:is\s+|:\s*|=\s*|#\s*)?)([A-Z0-9]{6,15})\b`)
	refLicensePattern  = regexp.MustCompile(`(?i)(\b(?:driver'?s?\s+)?licen[cs]e(?:\s+(?:number|no\.?|#))?\s*(?:is\s+|:\s*|=\s*|#\s*)?)([A-Z0-9][A-Z0-9-]{4,19})\b`)
	refHasDigit        = regexp.MustCompile(`\d`)
	refNonDigit        = regexp.MustCompile(`\D`)
)

func referenceMaskSensitive(text string) string {
	text = refSecretPattern.ReplaceAllString(text, "[secret]")
	text = refPasswordPattern.ReplaceAllStringFunc(text, func(match string) string {
		parts := refPasswordPattern.FindStringSubmatch(match)
		if !refPasswordValue.MatchString(parts[3]) {
			return match
		}
		return parts[1] + parts[2] + "[hidden]"
	})
	text = refIBANPattern.ReplaceAllStringFunc(text, func(match string) string {
		compact := strings.ReplaceAll(match, " ", "")
		if !ibanValid(compact) {
			return match
		}
		return "[IBAN ending " + compact[len(compact)-4:] + "]"
	})
	text = refSSNPattern.ReplaceAllStringFunc(text, func(match string) string {
		parts := refSSNPattern.FindStringSubmatch(match)
		area, group, serial := parts[1], parts[2], parts[3]
		if area == "000" || area == "666" || area[0] == '9' || group == "00" || serial == "0000" {
			return match
		}
		return "[SSN ending " + serial + "]"
	})
	text = refEmailPattern.ReplaceAllString(text, "[email]")
	for _, rule := range []struct {
		kind    string
		pattern *regexp.Regexp
	}{{"account", refAccountPattern}, {"passport", refPassportPattern}, {"license", refLicensePattern}} {
		text = rule.pattern.ReplaceAllStringFunc(text, func(match string) string {
			parts := rule.pattern.FindStringSubmatch(match)
			if len(parts) < 3 {
				return match
			}
			value := strings.NewReplacer(" ", "", "-", "").Replace(parts[2])
			if !refHasDigit.MatchString(value) || len(value) < 4 {
				return match
			}
			return parts[1] + "[" + rule.kind + " ending " + value[len(value)-4:] + "]"
		})
	}
	text = refCardPattern.ReplaceAllStringFunc(text, func(match string) string {
		digits := strings.NewReplacer(" ", "", "-", "").Replace(match)
		if !luhnValid(digits) || (strings.Contains(match, " ") && strings.Contains(match, "-")) {
			return match
		}
		return "[card ending " + digits[len(digits)-4:] + "]"
	})
	text = refPhonePattern.ReplaceAllStringFunc(text, func(match string) string {
		digits := refNonDigit.ReplaceAllString(match, "")
		return "[phone ending " + digits[len(digits)-4:] + "]"
	})
	return text
}

func buildCleanProseCJKBatch(count int) []string {
	templates := []string{
		"我们需要优化本地会话读取器在增量同步时的字符串拷贝开销，确保在高并发场景下零数据竞争。",
		"Refactored transcript tree lineage resolution so active leaf walks avoid extra slice allocations.",
		"请检查 SQLite WAL 模式下的只读快照游标，确认多宿主增量拉取顺序与水位线一致。",
		"When parsing nested content blocks in assistant replies, skip private thought blocks and keep markdown text intact.",
		"前端星座视图中的卡片悬停态已经按簇收敛，不再触发全量 DOM 重排，交互帧率稳定。",
		"Verified byte-for-byte locator compatibility across v3 unified document sections and session message chunks.",
		"在这个模块里，我们将正则匹配前置了单遍字节特征扫描，纯文本中文对话可以直接零分配返回。",
		"Updated the Horizon store transaction batching path so index sequence updates happen once per commit.",
		"支持多种本地智能体日志格式，包括分支回滚、子智能体派生关系以及流式增量尾部锚点校验。",
		"Ensure every reader closes file descriptors promptly and respects context cancellation during directory walks.",
	}
	out := make([]string, count)
	for i := range out {
		out[i] = templates[i%len(templates)] + " (" + string(rune('A'+(i%26))) + ")"
	}
	return out
}

func buildCleanCodeWithDigitsBatch(count int) []string {
	templates := []string{
		"2026-12-11T16:45:09Z INFO sync completed in 142ms across 88 agent formats on port 59028",
		"commit 9f8e7d6c5b4a updated pkg/sessioninput/lines.go:381 maxRecordBytes = 67108864",
		"Benchmark result: 128450 ns/op, 32768 B/op, 412 allocs/op on darwin/arm64 Go 1.24.6",
		"订单批次 #20261211-0042 状态已更新，延迟 P99 从 1850us 降至 240us，吞吐提升 7.7x。",
		"UUID 01a1740e-fc6e-7cd2-b193-52b195109142 indexed 2104 messages from local rollout log.",
		"SELECT session_uid, message_count FROM idx_sessions WHERE last_index_seq > 1048576 LIMIT 50",
		"invalid SSN-like 000-12-3456 and 666-99-0000 and non-Luhn 4532015112830367 should remain untouched",
		"ライセンス設定 license_mode = MIT and passport_strategy = oauth2 without digits in value",
		"pin = abcd and password: purelettersonly have no digits or symbols so rule preserves them",
		"HTTP/2 stream 1024 window update 65535 bytes on 127.0.0.1:8080/api/v1/state",
	}
	out := make([]string, count)
	for i := range out {
		out[i] = fmt.Sprintf("[%d] %s", i%99, templates[i%len(templates)])
	}
	return out
}

func buildMixedSecretsPIIBatch(count int) []string {
	clean := buildCleanProseCJKBatch(10)
	dirty := []string{
		"OpenAI key sk-proj_AbCdEfGhIjKlMnOpQrStUvWxYz012345 and user dev.ops+alert@mnemon.io leaked in env",
		"AWS key AKIAIOSFODNN7EXAMPLE with Password: Tr0ub4dor&3_prod! and phone +1 (415) 555-2671",
		"GitHub token ghp_" + strings.Repeat("X", 38) + " and Slack xoxb-0000000000-" + strings.Repeat("X", 15),
		"JWT bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c",
		"Wire transfer to IBAN DE89 3704 0044 0532 0130 00 or bank account number: 9876-5432-1098",
		"Applicant SSN 123-45-6789, passport no. K8291047B, Driver's License: D402-9182-7364",
		" Test card 4532 0151 1283 0366 billed; contact 415.555.0199 or PIN code = 9042",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA75+secret+material\n-----END RSA PRIVATE KEY-----",
	}
	out := make([]string, count)
	for i := range out {
		if i%5 == 0 {
			out[i] = dirty[(i/5)%len(dirty)]
		} else {
			out[i] = clean[i%len(clean)]
		}
	}
	return out
}

func TestScaleMaskSensitiveDifferentialParity(t *testing.T) {
	corpus := []string{
		"",
		"plain ascii without numbers or symbols",
		"纯中文技术讨论：没有数字、没有邮箱、也没有密钥前缀的普通消息。",
		"short numbers 1 22 333 and year 2026",
		"sk-12345678901234567890",
		"sk-1234567890123456789",
		"prefix_sk-12345678901234567890_not_word_boundary",
		"AKIA0123456789ABCDEF",
		"AKIA0123456789ABCDE",
		"akia0123456789abcdef",
		"ghp_" + strings.Repeat("X", 36),
		"gho_" + strings.Repeat("X", 36),
		"ghu_" + strings.Repeat("X", 36),
		"ghs_" + strings.Repeat("X", 36),
		"ghr_" + strings.Repeat("X", 36),
		"ghx_" + strings.Repeat("X", 36),
		"xoxa-42-0123456789",
		"xoxb-987654-abcde12345-xyz",
		"xoxp-1-abcdefghij",
		"xoxr-1-abcdefghij",
		"xoxs-1-abcdefghij",
		"eyJhbGciOiJI.eyJzdWIiOiIx.c2lnbmF0dXJl",
		"eyJhbGci.eyJzdWIi.short",
		"-----BEGIN PRIVATE KEY-----\nabc123\n-----END PRIVATE KEY-----",
		"-----BEGIN EC PRIVATE KEY-----\nunterminated_to_eof_abc",
		"password: MyS3cret!",
		"PASSWD = hunter2",
		"Passcode is 9988!",
		"pin: 1234",
		"PIN code is 7788",
		"password: nodigitshere",
		"pin = abc",
		"DE89 3704 0044 0532 0130 00",
		"GB82WEST12345698765432",
		"IT60 X054 2811 1010 0000 0123 456",
		"PL61 1090 1014 0000 0712 1981 2874",
		"DE00 3704 0044 0532 0130 00",
		"123-45-6789",
		"000-45-6789",
		"666-45-6789",
		"912-45-6789",
		"123-00-6789",
		"123-45-0000",
		"user.name+tag@sub-domain.example.org",
		"bad@domain.c",
		"中文前缀alice@example.com中文后缀",
		"bank account number: 1234 5678 9012",
		"Acct #12345678",
		"account is 1234-5678",
		"account: 1234567",
		"passport number is AB123456",
		"passport #ABCDEFGH",
		"driver's license: CA-9988-7766",
		"drivers licence no. X12345",
		"license: ABCDEFG",
		"license: A1234-_",
		"licenceA1234-_",
		"4532 0151 1283 0366",
		"4532-0151-1283-0366",
		"4532015112830366",
		"4532 0151-1283 0366",
		"4532 0151 1283 0367",
		"+1 (415) 555-2671",
		"(800) 555-0199",
		"415-555-2671",
		"415.555.2671",
		"+44 207 946 0958",
		"Combo: sk-abcdefghijklmnopqrstuvwx Password=p@ss9 IBAN GB82WEST12345698765432 SSN 123-45-6789 a@b.co acct #12345678 passport A123456 license L-12345 card 4532015112830366 tel 415-555-0100",
	}
	corpus = append(corpus, buildCleanProseCJKBatch(40)...)
	corpus = append(corpus, buildCleanCodeWithDigitsBatch(40)...)
	corpus = append(corpus, buildMixedSecretsPIIBatch(40)...)

	for i, input := range corpus {
		got := maskSensitive(input)
		want := referenceMaskSensitive(input)
		if got != want {
			t.Fatalf("corpus[%d] mismatch:\ninput: %q\ngot:   %q\nwant:  %q", i, input, got, want)
		}
	}

	rng := rand.New(rand.NewSource(20261211))
	fragments := []string{
		" ", "\n", ":", "=", "-", "_", "@", ".", "#", "(", ")", "+",
		"password", "PIN code", "passwd", "acct", "bank account", "passport", "driver's license", "licence",
		"sk-", "AKIA", "ghp_", "xoxb-", "eyJ", "-----BEGIN PRIVATE KEY-----", "-----END PRIVATE KEY-----",
		"DE89370400440532013000", "4532015112830366", "123-45-6789", "415-555-2671", "dev@mnemon.ai",
		"9876543210", "A1B2C3D4", "P@ssw0rd99", "中文段落", "结构体字段", "000-11-2222", "2026", "abcde",
	}
	for trial := 0; trial < 2000; trial++ {
		var sb strings.Builder
		parts := 2 + rng.Intn(10)
		for p := 0; p < parts; p++ {
			sb.WriteString(fragments[rng.Intn(len(fragments))])
		}
		s := sb.String()
		got := maskSensitive(s)
		want := referenceMaskSensitive(s)
		if got != want {
			t.Fatalf("random trial %d mismatch:\ninput: %q\ngot:   %q\nwant:  %q", trial, s, got, want)
		}
	}
}

func FuzzScaleMaskSensitiveParity(f *testing.F) {
	for _, seed := range []string{
		"hello world 中文",
		"sk-1234567890abcdefghij",
		"password: Test1234!",
		"DE89 3704 0044 0532 0130 00",
		"123-45-6789",
		"test@example.com",
		"4532 0151 1283 0366",
		"+1 (415) 555-2671",
		"bank account # 12345678",
		"passport: A1234567",
		"driver's license: D123-4567",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		got := maskSensitive(input)
		want := referenceMaskSensitive(input)
		if got != want {
			t.Fatalf("fuzz mismatch:\ninput: %q\ngot:   %q\nwant:  %q", input, got, want)
		}
	})
}

func writeCodexFixtureDir(tb testing.TB, n int) (dir string, firstPath string) {
	tb.Helper()
	dir = tb.TempDir()
	for sIdx := 0; sIdx < n; sIdx++ {
		p := filepath.Join(dir, fmt.Sprintf("rollout-2026-12-11-%03d.jsonl", sIdx))
		if sIdx == 0 {
			firstPath = p
		}
		var sb strings.Builder
		ws := fmt.Sprintf("/workspace/proj-%02d", sIdx%10)
		sb.WriteString(fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-11T00:00:00Z","payload":{"id":"codex-sess-%03d","cwd":%q,"git":{"branch":"main"},"model":"gpt-5"}}`+"\n", sIdx, ws))
		for turn := 0; turn < 24; turn++ {
			tsU := fmt.Sprintf("2026-12-11T01:%02d:00Z", turn)
			tsA := fmt.Sprintf("2026-12-11T01:%02d:05Z", turn)
			sb.WriteString(fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"task_started"}}`+"\n", tsU))
			sb.WriteString(fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"user_message","id":"u-%03d-%02d","message":"请分析批次 %d 轮次 %d 的索引吞吐与内存分配曲线，定位潜在瓶颈。"}}`+"\n", tsU, sIdx, turn, sIdx, turn))
			sb.WriteString(fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"agent_message","id":"a-%03d-%02d","message":"已完成批次 %d 轮次 %d 的剖析：单遍扫描替代多遍 NFA 后分配显著下降。"}}`+"\n", tsA, sIdx, turn, sIdx, turn))
			sb.WriteString(fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"task_complete"}}`+"\n", tsA))
		}
		for pad := 0; pad < 3; pad++ {
			sb.WriteString(`{"type":"event_msg","timestamp":"2026-12-11T02:00:00Z","payload":{"type":"token_count","total":1024}}` + "\n")
		}
		if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
			tb.Fatal(err)
		}
	}
	return dir, firstPath
}

func writeSingleLongCodexFile(tb testing.TB, totalLines int) (path string, baseOffset int64, baseLines int) {
	tb.Helper()
	dir := tb.TempDir()
	path = filepath.Join(dir, "rollout-long.jsonl")
	var sb strings.Builder
	sb.WriteString(`{"type":"session_meta","timestamp":"2026-12-11T00:00:00Z","payload":{"id":"codex-long","cwd":"/workspace/long","git":{"branch":"main"}}}` + "\n")
	turns := max((totalLines-1)/4, 1)
	for turn := 0; turn < turns; turn++ {
		ts := fmt.Sprintf("2026-12-11T03:%02d:%02dZ", (turn/60)%24, turn%60)
		sb.WriteString(fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"task_started"}}`+"\n", ts))
		sb.WriteString(fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"user_message","id":"lu-%d","message":"Turn %d user request checking tail offset reader scaling."}}`+"\n", ts, turn, turn))
		sb.WriteString(fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"agent_message","id":"la-%d","message":"Turn %d assistant reply confirming constant-time tail read."}}`+"\n", ts, turn, turn))
		sb.WriteString(fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"task_complete"}}`+"\n", ts))
	}
	baseContent := sb.String()
	baseOffset = int64(len(baseContent))
	baseLines = strings.Count(baseContent, "\n")

	tail := `{"type":"event_msg","timestamp":"2026-12-11T23:59:00Z","payload":{"type":"task_started"}}` + "\n" +
		`{"type":"event_msg","timestamp":"2026-12-11T23:59:01Z","payload":{"type":"user_message","id":"tail-u","message":"Appended tail user turn with CJK 增量同步校验."}}` + "\n" +
		`{"type":"event_msg","timestamp":"2026-12-11T23:59:02Z","payload":{"type":"agent_message","id":"tail-a","message":"Appended tail assistant response verified."}}` + "\n" +
		`{"type":"event_msg","timestamp":"2026-12-11T23:59:03Z","payload":{"type":"task_complete"}}` + "\n"
	if err := os.WriteFile(path, []byte(baseContent+tail), 0o600); err != nil {
		tb.Fatal(err)
	}
	return path, baseOffset, baseLines
}

func writeClaudeTreeFile(tb testing.TB, totalLines int) string {
	tb.Helper()
	dir := tb.TempDir()
	p := filepath.Join(dir, "claude-session.jsonl")
	var sb strings.Builder
	prev := ""
	for i := 0; i < totalLines; i++ {
		id := fmt.Sprintf("msg-%05d", i)
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		ts := fmt.Sprintf("2026-12-11T04:%02d:%02dZ", (i/60)%24, i%60)
		if role == "user" {
			sb.WriteString(fmt.Sprintf(`{"type":"user","uuid":%q,"parentUuid":%q,"sessionId":"claude-scale","cwd":"/workspace/claude","gitBranch":"feat/perf","timestamp":%q,"message":{"role":"user","content":"Claude turn %d: 检查消息树节点父子链表回溯复杂度。"}}`+"\n", id, prev, ts, i))
		} else {
			sb.WriteString(fmt.Sprintf(`{"type":"assistant","uuid":%q,"parentUuid":%q,"sessionId":"claude-scale","timestamp":%q,"message":{"model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"thinking","text":"internal"},{"type":"text","text":"Claude reply %d: 活跃分支节点解析正常。"}]}}`+"\n", id, prev, ts, i))
		}
		prev = id
	}
	if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
		tb.Fatal(err)
	}
	return p
}

func buildZstdEventBlobs(tb testing.TB, count int) [][]byte {
	tb.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		tb.Fatal(err)
	}
	defer enc.Close()
	blobs := make([][]byte, count)
	for i := 0; i < count; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		raw := fmt.Sprintf(`{"type":"message","id":"ev-%04d","timestamp":"2026-12-11T05:%02d:%02dZ","message":{"role":%q,"content":[{"type":"text","text":"OpenClaw zstd event %d: 压缩事件流反序列化与解码池复用验证。"}]}}`, i, (i/60)%24, i%60, role, i)
		blobs[i] = enc.EncodeAll([]byte(raw), nil)
	}
	return blobs
}

func writeOpenClawZstdDB(tb testing.TB, sessions int) string {
	tb.Helper()
	dir := tb.TempDir()
	dbPath := filepath.Join(dir, "main-agent.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE transcript_events (session_id TEXT, seq INTEGER, event_json TEXT, event_zstd BLOB)`); err != nil {
		tb.Fatal(err)
	}
	blobs := buildZstdEventBlobs(tb, sessions*10)
	tx, err := db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	idx := 0
	for s := 0; s < sessions; s++ {
		sid := fmt.Sprintf("claw-sess-%03d", s)
		for seq := 0; seq < 10; seq++ {
			if _, err := tx.Exec(`INSERT INTO transcript_events(session_id,seq,event_json,event_zstd) VALUES (?,?,?,?)`, sid, seq, "", blobs[idx]); err != nil {
				tb.Fatal(err)
			}
			idx++
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return dbPath
}

func writeOpenCodeDB(tb testing.TB, sessions int) string {
	tb.Helper()
	dir := tb.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE session (id TEXT PRIMARY KEY); CREATE TABLE session_message (session_id TEXT, seq INTEGER, id TEXT, type TEXT, time_created INTEGER, data TEXT)`); err != nil {
		tb.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	for s := 0; s < sessions; s++ {
		sid := fmt.Sprintf("oc-sess-%03d", s)
		if _, err := tx.Exec(`INSERT INTO session(id) VALUES (?)`, sid); err != nil {
			tb.Fatal(err)
		}
		for seq := 0; seq < 10; seq++ {
			typ := "user"
			data := fmt.Sprintf(`{"content":[{"type":"text","text":"OpenCode session %d msg %d: 读取结构化会话消息。"}]}`, s, seq)
			if seq%2 == 1 {
				typ = "assistant"
				data = fmt.Sprintf(`{"finish":"stop","time":{"completed":1765450000},"content":[{"type":"text","text":"OpenCode reply %d-%d: 状态正常。"}]}`, s, seq)
			}
			if _, err := tx.Exec(`INSERT INTO session_message(session_id,seq,id,type,time_created,data) VALUES (?,?,?,?,?,?)`,
				sid, seq, fmt.Sprintf("ocm-%03d-%02d", s, seq), typ, 1765450000+int64(seq), data); err != nil {
				tb.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return dbPath
}

func writeGooseMessagesDB(tb testing.TB, sessions int) string {
	tb.Helper()
	dir := tb.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE sessions (id TEXT PRIMARY KEY, parent_session_id TEXT); CREATE TABLE messages (session_id TEXT, id TEXT, role TEXT, created_timestamp INTEGER, content_json TEXT, metadata_json TEXT)`); err != nil {
		tb.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	for s := 0; s < sessions; s++ {
		sid := fmt.Sprintf("goose-sess-%03d", s)
		if _, err := tx.Exec(`INSERT INTO sessions(id,parent_session_id) VALUES (?,NULL)`, sid); err != nil {
			tb.Fatal(err)
		}
		for seq := 0; seq < 10; seq++ {
			role := "user"
			if seq%2 == 1 {
				role = "assistant"
			}
			cjson := fmt.Sprintf(`[{"type":"text","text":"Goose session %d message %d: 本地 SQLite 会话读取验证。"}]`, s, seq)
			if _, err := tx.Exec(`INSERT INTO messages(session_id,id,role,created_timestamp,content_json,metadata_json) VALUES (?,?,?,?,?,?)`,
				sid, fmt.Sprintf("gm-%03d-%02d", s, seq), role, 1765460000+int64(seq), cjson, `{"userVisible":true}`); err != nil {
				tb.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return dbPath
}

func TestScaleSessionInputByteExactParity(t *testing.T) {
	ctx := context.Background()

	codexDir, _ := writeCodexFixtureDir(t, 2)
	codexRes, err := ReadPathsWithOptions(ctx, "codex", []string{codexDir}, ReadOptions{NoSplit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(codexRes.Sessions) != 2 || len(codexRes.Sessions[0].Records) != 48 {
		t.Fatalf("unexpected codex sessions/records: sessions=%d records=%d", len(codexRes.Sessions), len(codexRes.Sessions[0].Records))
	}
	r0 := codexRes.Sessions[0].Records[0]
	if r0.ByteOffset <= 0 || r0.ByteLen <= 0 || r0.LineNo != 3 || r0.Role != "user" {
		t.Fatalf("unexpected codex record metadata: %+v", r0)
	}

	longPath, baseOff, baseLines := writeSingleLongCodexFile(t, 100)
	offRes, err := ReadFromOffset(ctx, "codex", longPath, baseOff, baseLines, ReadOptions{NoSplit: true})
	if err != nil {
		t.Fatal(err)
	}
	if offRes.FellBackFull || len(offRes.Result.Sessions) != 1 || len(offRes.Result.Sessions[0].Records) != 2 {
		t.Fatalf("unexpected ReadFromOffset delta: %+v", offRes)
	}
	if offRes.Result.Sessions[0].Records[0].ByteOffset <= baseOff || offRes.LineCount != baseLines+4 {
		t.Fatalf("unexpected tail offset/lineCount: rec=%+v lineCount=%d want=%d", offRes.Result.Sessions[0].Records[0], offRes.LineCount, baseLines+4)
	}

	claudePath := writeClaudeTreeFile(t, 20)
	claudeRes1, err := ReadPathsWithOptions(ctx, "claude", []string{claudePath}, ReadOptions{NoSplit: true})
	if err != nil {
		t.Fatal(err)
	}
	claudeRes2, err := ReadPathsWithOptions(ctx, "claude", []string{claudePath}, ReadOptions{NoSplit: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(claudeRes1, claudeRes2) || len(claudeRes1.Sessions[0].Records) != 20 {
		t.Fatalf("claude parity check failed: len=%d", len(claudeRes1.Sessions[0].Records))
	}

	clawDB := writeOpenClawZstdDB(t, 3)
	clawRes, err := ReadPathsWithOptions(ctx, "openclaw", []string{clawDB}, ReadOptions{NoSplit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(clawRes.Sessions) != 3 || len(clawRes.Sessions[0].Records) != 10 {
		t.Fatalf("openclaw zstd parity failed: sessions=%d", len(clawRes.Sessions))
	}

	ocDB := writeOpenCodeDB(t, 3)
	ocRes, err := ReadPathsWithOptions(ctx, "opencode", []string{ocDB}, ReadOptions{NoSplit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(ocRes.Sessions) != 3 || len(ocRes.Sessions[0].Records) != 10 {
		t.Fatalf("opencode parity failed: sessions=%d", len(ocRes.Sessions))
	}

	gooseDB := writeGooseMessagesDB(t, 3)
	gooseRes, err := ReadPathsWithOptions(ctx, "goose", []string{gooseDB}, ReadOptions{NoSplit: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(gooseRes.Sessions) != 3 || len(gooseRes.Sessions[0].Records) != 10 {
		t.Fatalf("goose parity failed: sessions=%d", len(gooseRes.Sessions))
	}
}

var benchMaskSink string

func BenchmarkScaleMaskSensitive(b *testing.B) {
	for _, n := range []int{1, 10, 100} {
		count := 10 * n
		b.Run(fmt.Sprintf("CleanProseCJK/n=%d", n), func(b *testing.B) {
			batch := buildCleanProseCJKBatch(count)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var last string
				for _, msg := range batch {
					last = maskSensitive(msg)
				}
				benchMaskSink = last
			}
		})
		b.Run(fmt.Sprintf("CleanCodeWithDigits/n=%d", n), func(b *testing.B) {
			batch := buildCleanCodeWithDigitsBatch(count)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var last string
				for _, msg := range batch {
					last = maskSensitive(msg)
				}
				benchMaskSink = last
			}
		})
		b.Run(fmt.Sprintf("MixedSecretsPII/n=%d", n), func(b *testing.B) {
			batch := buildMixedSecretsPIIBatch(count)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var last string
				for _, msg := range batch {
					last = maskSensitive(msg)
				}
				benchMaskSink = last
			}
		})
	}
}

func BenchmarkScaleReadJSONL(b *testing.B) {
	ctx := context.Background()
	opts := ReadOptions{NoSplit: true}
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("CodexSessions/n=%d", n), func(b *testing.B) {
			dir, _ := writeCodexFixtureDir(b, n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := ReadPathsWithOptions(ctx, "codex", []string{dir}, opts)
				if err != nil || len(res.Sessions) != n {
					b.Fatalf("err=%v sessions=%d", err, len(res.Sessions))
				}
			}
		})
		b.Run(fmt.Sprintf("ClaudeTreeLines/n=%d", n), func(b *testing.B) {
			p := writeClaudeTreeFile(b, 100*n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := ReadPathsWithOptions(ctx, "claude", []string{p}, opts)
				if err != nil || len(res.Sessions) != 1 || len(res.Sessions[0].Records) != 100*n {
					b.Fatalf("err=%v sessions=%d", err, len(res.Sessions))
				}
			}
		})
		b.Run(fmt.Sprintf("ReadFromOffsetTail/n=%d", n), func(b *testing.B) {
			p, baseOff, baseLines := writeSingleLongCodexFile(b, 100*n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := ReadFromOffset(ctx, "codex", p, baseOff, baseLines, opts)
				if err != nil || res.FellBackFull || len(res.Result.Sessions) != 1 {
					b.Fatalf("err=%v res=%+v", err, res)
				}
			}
		})
	}
}

func BenchmarkScaleReadSQLite(b *testing.B) {
	ctx := context.Background()
	opts := ReadOptions{NoSplit: true}
	for _, n := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("CompressedJSON_ZstdRows/n=%d", n), func(b *testing.B) {
			blobs := buildZstdEventBlobs(b, 10*n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for _, blob := range blobs {
					v, err := compressedJSON(blob)
					if err != nil || v == nil {
						b.Fatalf("err=%v", err)
					}
				}
			}
		})
		b.Run(fmt.Sprintf("OpenClawZstdDB/n=%d", n), func(b *testing.B) {
			dbPath := writeOpenClawZstdDB(b, n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := ReadPathsWithOptions(ctx, "openclaw", []string{dbPath}, opts)
				if err != nil || len(res.Sessions) != n {
					b.Fatalf("err=%v sessions=%d", err, len(res.Sessions))
				}
			}
		})
		b.Run(fmt.Sprintf("OpenCodeDB/n=%d", n), func(b *testing.B) {
			dbPath := writeOpenCodeDB(b, n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := ReadPathsWithOptions(ctx, "opencode", []string{dbPath}, opts)
				if err != nil || len(res.Sessions) != n {
					b.Fatalf("err=%v sessions=%d", err, len(res.Sessions))
				}
			}
		})
		b.Run(fmt.Sprintf("GooseMessagesDB/n=%d", n), func(b *testing.B) {
			dbPath := writeGooseMessagesDB(b, n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := ReadPathsWithOptions(ctx, "goose", []string{dbPath}, opts)
				if err != nil || len(res.Sessions) != n {
					b.Fatalf("err=%v sessions=%d", err, len(res.Sessions))
				}
			}
		})
	}
}
