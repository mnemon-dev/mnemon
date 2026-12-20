package index

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceFilterMatchesSearchSQLAndWatermark(t *testing.T) {
	g, s, w := workspaceScopeFixture(t)
	check := func(sc Scope, count int) Watermark {
		t.Helper()
		r, err := g.Query(t.Context(), QueryRequest{Scope: sc, SQL: "SELECT (SELECT COUNT(*) FROM messages) AS m,(SELECT COUNT(*) FROM docs) AS d"})
		if err != nil || len(r.Rows) != 1 || fmt.Sprint(r.Rows[0]["m"]) != fmt.Sprint(count) || fmt.Sprint(r.Rows[0]["d"]) != fmt.Sprint(count) {
			t.Fatalf("query %v %v", r.Rows, err)
		}
		wm, err := s.ScopeWatermark(t.Context(), sc)
		if err != nil || wm != r.Watermark || !strings.HasPrefix(wm.ScopeKey, "workspaces:") {
			t.Fatalf("store %+v query %+v %v", wm, r.Watermark, err)
		}
		for _, mode := range []string{"docs", "messages"} {
			out, err := g.Search(t.Context(), SearchRequest{Scope: sc, Mode: mode, Query: "cobalt"})
			if err != nil || len(out.Rows) != count || out.Watermark != wm {
				t.Fatalf("%s got %d want %d %v", mode, len(out.Rows), count, err)
			}
		}
		return wm
	}
	root := Scope{CWD: w[0], Workspaces: &WorkspaceFilter{Include: []string{w[0]}, Exclude: []string{filepath.Join(w[0], "private")}}}
	a := check(root, 2)
	b := check(Scope{CWD: w[0], Workspaces: &WorkspaceFilter{Include: []string{w[0], w[2]}, Exclude: root.Workspaces.Exclude}}, 3)
	if a.ScopeKey == b.ScopeKey || a.MaxLastIndexSeq >= b.MaxLastIndexSeq {
		t.Fatalf("subset reuse %+v %+v", a, b)
	}
	check(Scope{CWD: w[0], Workspaces: &WorkspaceFilter{Exclude: root.Workspaces.Exclude}}, 3)
	if wm := check(root, 2); wm != a {
		t.Fatal("scope drift")
	}
}

func workspaceScopeFixture(t *testing.T) (*Guard, *Store, []string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "team's_area")
	dirs := []string{root, filepath.Join(root, "sub"), root + "-other", filepath.Join(root, "private", "sub")}
	s, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for i, ws := range dirs {
		key := fmt.Sprint(i)
		_, err := s.CommitIngest(t.Context(), IngestBatch{
			DeviceID: "desk", StoreID: "local", Sessions: []SessionInput{{SessionUID: "s" + key, NativeSessionID: "s" + key, Agent: "codex", CWD: ws, Messages: []MessageInput{{MessageUID: "m" + key, NativeMsgID: key, Ordinal: 1, Role: "user", CreatedAt: "2026-01-0" + fmt.Sprint(i+1) + "T11:00:00Z", DialogueText: "cobalt 信箱 " + key}}}},
			Documents: []DocumentInput{{Path: filepath.Join(ws, "brief.md"), WorkspaceKey: DeriveWorkspaceKey(ws), RawMarkdown: "# cobalt\n信箱 " + key}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	g := NewGuard(s.Path(), "")
	t.Cleanup(func() { g.Close() })
	return g, s, dirs
}

func TestSameNamedDirectoriesKeepDocumentScopesDistinct(t *testing.T) {
	g, s, _ := workspaceScopeFixture(t)
	base := t.TempDir()
	here, there := filepath.Join(base, "first", "team", "site"), filepath.Join(base, "second", "team", "site")
	for _, root := range []string{here, there} {
		if _, err := s.CommitIngest(t.Context(), IngestBatch{DeviceID: "desk", StoreID: "local", Documents: []DocumentInput{{
			Path: filepath.Join(root, "overview.md"), WorkspaceKey: DeriveWorkspaceKey(root), RawMarkdown: "# juniper",
		}}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, sc := range []Scope{
		{CWD: here},
		{CWD: here, Workspaces: &WorkspaceFilter{Include: []string{here}}},
		{CWD: here, Workspaces: &WorkspaceFilter{Exclude: []string{there}}},
	} {
		res, err := g.Query(t.Context(), QueryRequest{Scope: sc, SQL: "SELECT path FROM docs WHERE path LIKE '%overview.md'"})
		if err != nil || len(res.Rows) != 1 || res.Rows[0]["path"] != filepath.Join(here, "overview.md") {
			t.Errorf("SQL %+v: %v %v", sc, res.Rows, err)
		}
		out, err := g.Search(t.Context(), SearchRequest{Scope: sc, Mode: "docs", Query: "juniper"})
		if err != nil || len(out.Rows) != 1 || out.Rows[0]["path"] != filepath.Join(here, "overview.md") || out.Watermark != res.Watermark {
			t.Errorf("search %+v: %d rows, %v", sc, len(out.Rows), err)
		}
	}
	all, err := g.Search(t.Context(), SearchRequest{Scope: Scope{All: true, CWD: here}, Mode: "docs", Query: "juniper"})
	if err != nil || len(all.Rows) != 2 || all.Rows[0]["path"] != filepath.Join(here, "overview.md") || all.Rows[1]["current_workspace"] != int64(0) {
		t.Fatalf("wrong current workspace for same-named documents: %v %v", all.Rows, err)
	}
}

func TestGlobalMatchDoesNotHideLocalSplitPhrase(t *testing.T) {
	g, store, w := workspaceScopeFixture(t)
	for i, text := range []string{"春季在林下做花展", "春季花展在城南"} {
		key := fmt.Sprintf("fair%d", i)
		if _, err := store.CommitIngest(t.Context(), IngestBatch{DeviceID: "desk", StoreID: "local", Sessions: []SessionInput{{SessionUID: key, Agent: "codex", NativeSessionID: key, CWD: w[i], Messages: []MessageInput{{MessageUID: key, NativeMsgID: key, Ordinal: 1, Role: "user", DialogueText: text}}}}}); err != nil {
			t.Fatal(err)
		}
	}
	r, err := g.Search(t.Context(), SearchRequest{Scope: Scope{CWD: w[0], All: true}, Mode: "messages", Query: "春季花展", Limit: 3})
	if err != nil || len(r.Rows) != 2 || fmt.Sprint(r.Rows[0]["current_workspace"]) != "0" || fmt.Sprint(r.Rows[1]["current_workspace"]) != "1" {
		t.Fatalf("split phrase: %+v %v", r.Rows, err)
	}
}

func TestWorkspaceWatermarkFollowsVisibleRecords(t *testing.T) {
	g, s, w := workspaceScopeFixture(t)
	ctx := t.Context()
	all := Scope{CWD: w[0], All: true}
	local := Scope{CWD: w[0]}
	team := Scope{CWD: w[0], Workspaces: &WorkspaceFilter{Include: []string{w[0], w[2]}, Exclude: []string{filepath.Join(w[0], "private")}}}
	read := func(sc Scope) Watermark {
		t.Helper()
		wm, err := g.Watermark(ctx, sc, 0)
		if err != nil {
			t.Fatal(err)
		}
		if other, err := s.ScopeWatermark(ctx, sc); err != nil || other != wm {
			t.Fatalf("inconsistent scope versions: %+v / %+v, %v", wm, other, err)
		}
		return wm
	}
	check := func(name string, b IngestBatch, want [3]bool) {
		t.Helper()
		scopes := []Scope{all, local, team}
		before := []Watermark{read(all), read(local), read(team)}
		b.DeviceID, b.StoreID = "desk", "local"
		if _, err := s.CommitIngest(ctx, b); err != nil {
			t.Fatal(err)
		}
		for i, sc := range scopes {
			if got := read(sc); (got != before[i]) != want[i] {
				t.Errorf("%s scope %d: old=%+v new=%+v", name, i, before[i], got)
			}
		}
	}
	doc := func(dir, content string) IngestBatch {
		return IngestBatch{Documents: []DocumentInput{{Path: filepath.Join(dir, "brief.md"), WorkspaceKey: DeriveWorkspaceKey(dir), RawMarkdown: content, Deleted: content == ""}}}
	}
	check("edit", doc(w[2], "# moved"), [3]bool{true, false, true})
	check("isolated", doc(w[3], "# separate"), [3]bool{true, false, false})
	check("delete older", doc(w[0], ""), [3]bool{true, true, true})
	check("worker", IngestBatch{Sessions: []SessionInput{{SessionUID: "work", NativeSessionID: "work", Agent: "acp", OriginKind: "acp_worker", CWD: w[2], Messages: []MessageInput{{MessageUID: "job", NativeMsgID: "job", Ordinal: 1, Role: "assistant", TurnKind: "worker_reply", DialogueText: "done"}}}}}, [3]bool{true, false, true})
}

func TestRegisteredSourceFollowsWorkspaceSelection(t *testing.T) {
	g, s, w := workspaceScopeFixture(t)
	file := filepath.Join(t.TempDir(), "ledger.db")
	db, err := sql.Open("sqlite", sqliteURI(file, ""))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE receipts (total INTEGER)")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.UpsertRouteStore(t.Context(), RouteStore{StoreID: "ledger", Kind: "sqlite_ro", Name: "Ledger", URI: file, WorkspaceKey: w[2], Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	check := func(sc Scope, want int) {
		t.Helper()
		res, err := g.Query(t.Context(), QueryRequest{Scope: sc, SQL: "SELECT (SELECT COUNT(*) FROM route_stores WHERE store_id='ledger') AS stores, (SELECT COUNT(*) FROM ext_schemas WHERE store_id='ledger') AS schemas"})
		if err != nil || len(res.Rows) != 1 || res.Rows[0]["stores"] != int64(want) || res.Rows[0]["schemas"] != int64(want) {
			t.Errorf("scope %s: %v %v, want %d", sc.Key(), res.Rows, err, want)
		}
	}
	check(Scope{All: true}, 1)
	check(Scope{CWD: w[0]}, 0)
	check(Scope{CWD: w[2]}, 1)
	check(Scope{CWD: w[0], Workspaces: &WorkspaceFilter{Include: []string{w[0]}}}, 0)
	check(Scope{CWD: w[0], Workspaces: &WorkspaceFilter{Include: []string{w[0], w[2]}}}, 1)
	check(Scope{CWD: w[0], Workspaces: &WorkspaceFilter{Exclude: []string{w[2]}}}, 0)
	check(Scope{All: true}, 1)
}

func TestSearchAllPrefersCurrentWorkspaceOnlyOnTies(t *testing.T) {
	g, _, w := workspaceScopeFixture(t)
	for _, i := range []int{0, 2, 0} {
		scope := Scope{All: true, CWD: w[i]}
		for _, mode := range []string{"messages", "docs", "all"} {
			for _, q := range []string{"cobalt", "信箱"} {
				got, err := g.Search(t.Context(), SearchRequest{Scope: scope, Mode: mode, Query: q, Limit: 2})
				if err != nil || len(got.Rows) != 2 || fmt.Sprint(got.Rows[0]["current_workspace"]) != "1" || fmt.Sprint(got.Rows[1]["current_workspace"]) != "0" || got.Watermark.ScopeKey != "all" {
					t.Fatalf("dir %d %s %s: %+v, %v", i, mode, q, got.Rows, err)
				}
			}
		}
		got, err := g.Search(t.Context(), SearchRequest{Scope: scope, Mode: "messages", Query: "信箱 3", Limit: 1})
		if err != nil || len(got.Rows) != 1 || got.Rows[0]["dialogue_text"] != "cobalt 信箱 3" {
			t.Fatalf("stronger match: %+v %v", got.Rows, err)
		}
	}
}

func TestScopedEvidenceRetainsDuplicateSource(t *testing.T) {
	_, s, w := workspaceScopeFixture(t)
	ctx := t.Context()
	if _, err := s.db.ExecContext(ctx, `UPDATE idx_messages SET turn_kind=CASE message_uid WHEN 'm1' THEN 'automated' ELSE 'duplicate' END`); err != nil {
		t.Fatal(err)
	}
	hz := filepath.Join(t.TempDir(), "horizon.db")
	var records []sqlStmt
	for i := range w {
		key := fmt.Sprint(i)
		records = append(records, sqlStmt{`INSERT INTO hz_records VALUES (?,'','source',?,'h','user','',1,1)`, []any{"rec" + key, "m" + key}})
	}
	seedFakeHorizonDB(t, hz, records...)
	g := NewGuard(s.Path(), hz)
	defer g.Close()
	scope := Scope{CWD: w[0], Workspaces: &WorkspaceFilter{Include: []string{w[0]}, Exclude: []string{filepath.Join(w[0], "private")}}}
	check := func(want string) {
		t.Helper()
		res, err := g.Query(ctx, QueryRequest{Scope: scope, SQL: `SELECT locator,(SELECT count(*) FROM messages) AS listed FROM hz_records ORDER BY locator`})
		if err != nil {
			t.Fatal(err)
		}
		if want == "" && len(res.Rows) == 0 {
			return
		}
		if want == "" || len(res.Rows) != 1 || res.Rows[0]["locator"] != want || fmt.Sprint(res.Rows[0]["listed"]) != "0" {
			t.Fatalf("scoped evidence %q: %v", want, res.Rows)
		}
	}
	check("m0")
	scope = Scope{SessionUIDs: []string{"s2"}}
	check("m2")
	scope = Scope{SessionUIDs: []string{"s1"}}
	check("")
}

func TestImportedPOSIXWorkspaceScope(t *testing.T) {
	if got := CanonicalCWD("/work/team/../project"); got != "/work/project" {
		t.Fatalf("imported workspace acquired a local prefix: %q", got)
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	filter := WorkspaceFilter{Include: []string{"/work/project"}, Exclude: []string{"/work/project/private"}}
	predicate := filter.predicate("cwd", "")
	for cwd, want := range map[string]bool{
		"/work/project":               true,
		"/work/project/child":         true,
		"/work/project/private/child": false,
		"/work/project-other":         false,
		`D:\work\project`:             false,
	} {
		var match bool
		if err := db.QueryRow("SELECT "+predicate+" FROM (SELECT ? AS cwd)", cwd).Scan(&match); err != nil || match != want {
			t.Fatalf("scope for %q = %v, want %v (%v)", cwd, match, want, err)
		}
	}
}
