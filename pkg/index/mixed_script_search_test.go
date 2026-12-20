package index

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSearchIdentifierInsideMixedScript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := t.TempDir()
	for _, s := range []SessionInput{
		{SessionUID: "one", Agent: "codex", NativeSessionID: "one", CWD: workspace, Messages: []MessageInput{
			{MessageUID: "owner", Ordinal: 1, Role: "user", DialogueText: strings.Repeat("测试前的对话：", 82) + "选用VistaWalker做评审。"},
			{MessageUID: "longer", Ordinal: 2, Role: "user", DialogueText: "先前用VistaWalkerLab整理。"},
			{MessageUID: "embedded", Ordinal: 3, Role: "user", DialogueText: "计划予以归档，顺便标记project_vistawalker的修订。"},
		}},
		{SessionUID: "away", Agent: "codex", NativeSessionID: "away", CWD: t.TempDir(), Messages: []MessageInput{
			{MessageUID: "private", Ordinal: 1, Role: "user", DialogueText: "不考虑VistaWalker的旧计划。"},
		}},
	} {
		_, err = st.CommitFileBatch(t.Context(), FileBatch{File: FileCheckpoint{Agent: "codex", Path: filepath.Join(workspace, s.SessionUID+".jsonl"), FormatKind: "jsonl"}, FullSessionScan: true, Sessions: []SessionInput{s}})
		if err != nil {
			t.Fatal(err)
		}
	}
	g := NewGuard(path, "")
	defer g.Close()
	for _, scope := range []Scope{{CWD: workspace}, {All: true}} {
		session := ""
		if scope.All {
			session = "one"
		}
		got, err := g.Search(t.Context(), SearchRequest{Scope: scope, SessionUID: session, Query: "VISTAwalker", Mode: "all"})
		if err != nil || len(got.Rows) != 1 || got.Rows[0]["message_uid"] != "owner" || !strings.Contains(got.Rows[0]["snippet"].(string), "VistaWalker") {
			t.Fatalf("scope=%+v err=%v rows=%+v", scope, err, got.Rows)
		}
	}
}
