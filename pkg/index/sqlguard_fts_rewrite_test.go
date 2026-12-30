package index

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestSQLGuardFTSRewritePreservesTrailingLiteralsAndScope(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	wsA := filepath.Join(t.TempDir(), "ws-a")
	wsB := filepath.Join(t.TempDir(), "ws-b")

	if _, err := store.CommitIngest(ctx, IngestBatch{
		DeviceID: "desk",
		StoreID:  "local",
		Sessions: []SessionInput{
			{
				SessionUID:      "human-a",
				NativeSessionID: "human-a",
				Agent:           "codex",
				CWD:             wsA,
				OriginKind:      "human",
				Messages: []MessageInput{
					{MessageUID: "m1", NativeMsgID: "1", Role: "user", Ordinal: 1, DialogueText: "alpha secret"},
					{MessageUID: "m2", NativeMsgID: "2", Role: "assistant", Ordinal: 2, DialogueText: "beta hello"},
				},
			},
			{
				SessionUID:      "subagent-b",
				NativeSessionID: "subagent-b",
				Agent:           "codex",
				CWD:             wsB,
				OriginKind:      "subagent",
				ParentRelation:  "subagent",
				Messages: []MessageInput{
					{MessageUID: "m3", NativeMsgID: "3", Role: "assistant", Ordinal: 1, DialogueText: "alpha secret"},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	guard := NewGuard(store.Path(), "")
	defer guard.Close()

	allHuman := Scope{All: true}

	cases := []struct {
		name     string
		sql      string
		wantRows []int64
	}{
		{
			name:     "trailing_lt_number_must_not_bypass_subagent_scope",
			sql:      "SELECT rowid FROM messages_fts WHERE messages_fts MATCH 'secret' AND rowid < 999999",
			wantRows: []int64{1},
		},
		{
			name:     "trailing_lt_number_with_semicolon_and_comment",
			sql:      "SELECT rowid FROM messages_fts WHERE messages_fts MATCH 'secret' AND rowid < 999999; -- trailing comment",
			wantRows: []int64{1},
		},
		{
			name:     "trailing_gt_number_must_not_drop_matching_row",
			sql:      "SELECT rowid FROM messages_fts WHERE messages_fts MATCH 'hello' AND rowid > 1",
			wantRows: []int64{2},
		},
		{
			name:     "trailing_numeric_equality_must_not_fail_syntax",
			sql:      "SELECT rowid FROM messages_fts WHERE messages_fts MATCH 'hello' AND 1 = 1",
			wantRows: []int64{2},
		},
		{
			name:     "trailing_hex_literal_must_keep_scope",
			sql:      "SELECT rowid FROM messages_fts WHERE messages_fts MATCH 'secret' AND rowid < 0xFF",
			wantRows: []int64{1},
		},
		{
			name:     "left_join_on_trailing_number_without_where_must_keep_scope",
			sql:      "SELECT f.rowid FROM messages_fts f LEFT JOIN messages m ON m.msg_rowid = f.rowid AND f.rowid < 999999",
			wantRows: []int64{1, 2},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := guard.Query(ctx, QueryRequest{Scope: allHuman, SQL: tc.sql})
			if err != nil {
				t.Fatalf("Query(%q) error: %v", tc.sql, err)
			}
			if len(res.Rows) != len(tc.wantRows) {
				t.Fatalf("Query(%q) returned %d rows (%v), want %d (%v)", tc.sql, len(res.Rows), res.Rows, len(tc.wantRows), tc.wantRows)
			}
			for i, want := range tc.wantRows {
				got := fmt.Sprint(res.Rows[i]["rowid"])
				if got != fmt.Sprint(want) {
					t.Fatalf("row %d: rowid = %s, want %d (all rows: %v)", i, got, want, res.Rows)
				}
			}
		})
	}
}

func TestSQLGuardFTSRewriteDoesNotLeakOtherWorkspaceAbove300Messages(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	wsA := filepath.Join(t.TempDir(), "ws-a")
	wsB := filepath.Join(t.TempDir(), "ws-b")

	msgsA := make([]MessageInput, 0, 305)
	msgsA = append(msgsA, MessageInput{
		MessageUID: "a-secret", NativeMsgID: "0", Role: "user", Ordinal: 1, DialogueText: "cobalt secret token",
	})
	for i := 1; i < 305; i++ {
		msgsA = append(msgsA, MessageInput{
			MessageUID:   fmt.Sprintf("a-%d", i),
			NativeMsgID:  fmt.Sprintf("%d", i),
			Role:         "user",
			Ordinal:      i + 1,
			DialogueText: fmt.Sprintf("workspace filler message %d", i),
		})
	}

	if _, err := store.CommitIngest(ctx, IngestBatch{
		DeviceID: "desk",
		StoreID:  "local",
		Sessions: []SessionInput{
			{SessionUID: "sess-a", NativeSessionID: "sess-a", Agent: "codex", CWD: wsA, OriginKind: "human", Messages: msgsA},
			{
				SessionUID: "sess-b", NativeSessionID: "sess-b", Agent: "codex", CWD: wsB, OriginKind: "human",
				Messages: []MessageInput{
					{MessageUID: "b-secret", NativeMsgID: "b1", Role: "user", Ordinal: 1, DialogueText: "cobalt secret token"},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	guard := NewGuard(store.Path(), "")
	defer guard.Close()

	res, err := guard.Query(ctx, QueryRequest{
		Scope: Scope{CWD: wsA},
		SQL:   "SELECT rowid FROM messages_fts WHERE messages_fts MATCH 'cobalt' AND rowid < 999999",
	})
	if err != nil {
		t.Fatalf("workspace FTS query error: %v", err)
	}
	if len(res.Rows) != 1 {
		t.Fatalf("workspace FTS query leaked out-of-scope rows: got %d (%v), want 1", len(res.Rows), res.Rows)
	}
}

func TestValidateReadOnlySQLRejectsLeadingNonKeywordTokens(t *testing.T) {
	for _, sql := range []string{
		"+= SELECT 1",
		"1 SELECT 1",
		"< SELECT 1",
	} {
		if err := ValidateReadOnlySQL(sql); err == nil {
			t.Errorf("ValidateReadOnlySQL(%q) succeeded, want error", sql)
		}
	}
}
