package index

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStructuralSQLGuardBracketLexPragmaAndReplaceFunction(t *testing.T) {
	if err := ValidateReadOnlySQL(`SELECT REPLACE(dialogue_text, 'a', 'b') AS txt FROM messages LIMIT 5`); err != nil {
		t.Fatalf("expected REPLACE() scalar function allowed, got: %v", err)
	}
	if err := ValidateReadOnlySQL(`SELECT [col--name] FROM messages LIMIT 1`); err != nil {
		t.Fatalf("expected bracketed identifier with -- allowed, got: %v", err)
	}
	for _, blocked := range []string{
		`SELECT * FROM pragma_table_info('messages')`,
		`SELECT * FROM main.pragma_database_list`,
		`REPLACE INTO messages(message_uid) VALUES ('x')`,
		`SELECT [x--]; DROP TABLE messages`,
		`ATTACH DATABASE '/tmp/pwn.db' AS pwn`,
	} {
		if err := ValidateReadOnlySQL(blocked); err == nil {
			t.Fatalf("expected SQL rejected: %s", blocked)
		}
	}
	if got := CanonicalCWD("/"); got != "/" {
		t.Fatalf("expected CanonicalCWD(\"/\") == \"/\", got %q", got)
	}
}

func TestStructuralIncrementalJSONLPartialLineOrdinalAndRetraction(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "proj-inc")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	sessDir := filepath.Join(tmp, "codex-sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir sess: %v", err)
	}
	jsonlPath := filepath.Join(sessDir, "rollout-inc.jsonl")
	line1 := fmt.Sprintf(`{"timestamp":"2026-12-06T09:00:00Z","type":"session_meta","payload":{"id":"s-inc-1","cwd":%q}}`, ws) + "\n"
	line2 := `{"timestamp":"2026-12-06T09:01:00Z","type":"response_item","payload":{"type":"message","role":"user","id":"m1","content":[{"type":"input_text","text":"FIRST_LINE_MSG"}]}}` + "\n"
	line3 := `{"timestamp":"2026-12-06T09:02:00Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"m2","content":[{"type":"output_text","text":"SECOND_LINE_MSG"}]}}` + "\n"
	halfLine4 := `{"timestamp":"2026-12-06T09:03:00Z","type":"response_item","payload":{"type":"message","role":"user","id":"m3","content":[{"type":"input_text","text":"THIRD_HALF_`
	if err := os.WriteFile(jsonlPath, []byte(line1+line2+line3+halfLine4), 0o600); err != nil {
		t.Fatalf("write partial jsonl: %v", err)
	}

	dbPath := filepath.Join(tmp, "index.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	ev1, err := Sync(ctx, store, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{sessDir}}},
	})
	if err != nil {
		t.Fatalf("sync 1: %v", err)
	}
	if ev1.MessagesWritten != 2 {
		t.Fatalf("expected 2 complete messages written on first sync, got %+v", ev1)
	}

	restOfLine4 := `COMPLETED_MSG"}]}}` + "\n"
	line5 := `{"timestamp":"2026-12-06T09:04:00Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"m4","content":[{"type":"output_text","text":"FOURTH_LINE_MSG"}]}}` + "\n"
	f, err := os.OpenFile(jsonlPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	_, _ = f.WriteString(restOfLine4 + line5)
	_ = f.Close()

	ev2, err := Sync(ctx, store, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{sessDir}}},
	})
	if err != nil {
		t.Fatalf("sync 2: %v", err)
	}
	if ev2.MessagesWritten != 2 {
		t.Fatalf("expected 2 appended messages written on second sync, got %+v", ev2)
	}

	guard := NewGuard(dbPath, "")
	defer guard.Close()
	qRes, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT message_uid, ordinal, dialogue_text FROM messages ORDER BY ordinal ASC`,
		Scope: Scope{CWD: ws},
	})
	if err != nil {
		t.Fatalf("query messages: %v", err)
	}
	if len(qRes.Rows) != 4 {
		t.Fatalf("expected 4 ordered messages, got %d: %+v", len(qRes.Rows), qRes.Rows)
	}
	for i, row := range qRes.Rows {
		if ord, _ := row["ordinal"].(int64); int(ord) != i+1 {
			t.Fatalf("expected strictly monotonic ordinal %d, got %v in row %+v", i+1, row["ordinal"], row)
		}
	}
	firstUID, _ := qRes.Rows[0]["message_uid"].(string)

	if err := os.Remove(jsonlPath); err != nil {
		t.Fatalf("remove jsonl: %v", err)
	}
	resMissing, err := store.Resolve(ctx, ResolveRequest{MessageUID: firstUID})
	if err != nil {
		t.Fatalf("resolve missing: %v", err)
	}
	if resMissing.Status != "missing" || resMissing.HashVerified {
		t.Fatalf("expected status=missing hashVerified=false for deleted source file, got %+v", resMissing)
	}

	ev3, err := Sync(ctx, store, SyncOptions{
		Sources: []SourceRoot{{Agent: "codex", Roots: []string{sessDir}}},
	})
	if err != nil {
		t.Fatalf("sync 3 after delete: %v", err)
	}
	if ev3.MessagesRemoved < 4 || ev3.RetractedSeq == 0 {
		t.Fatalf("expected deleted file messages retracted and retracted_seq advanced, got %+v", ev3)
	}

	qAfter, err := guard.Query(ctx, QueryRequest{
		SQL:   `SELECT COUNT(*) AS n FROM messages`,
		Scope: Scope{CWD: ws},
	})
	if err != nil {
		t.Fatalf("query after delete: %v", err)
	}
	if n, _ := qAfter.Rows[0]["n"].(int64); n != 0 {
		t.Fatalf("expected 0 messages after file deletion retraction, got %d", n)
	}
}

func TestStructuralGuardZeroScopeRejectedAndCorruptHorizonReturnsError(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_ = store.Close()

	badHz := filepath.Join(tmp, "corrupt-horizon.db")
	if err := os.WriteFile(badHz, []byte("NOT_A_VALID_SQLITE_FILE"), 0o600); err != nil {
		t.Fatalf("write bad horizon db: %v", err)
	}
	guard := NewGuard(dbPath, badHz)
	defer guard.Close()

	if _, err := guard.Query(ctx, QueryRequest{SQL: `SELECT 1`, Scope: Scope{}}); err == nil {
		t.Fatalf("expected zero-value Scope{} rejected")
	}
	if _, err := guard.Query(ctx, QueryRequest{SQL: `SELECT COUNT(*) FROM hz_records`, Scope: Scope{CWD: tmp}}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "horizon") {
		t.Fatalf("expected corrupt horizon.db attach failure to return error, got: %v", err)
	}
}
