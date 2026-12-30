package memory

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mnemon-dev/mnemon/internal/memory/embed"
	"github.com/mnemon-dev/mnemon/internal/memory/model"
	"github.com/mnemon-dev/mnemon/internal/memory/store"
)

// openRecallFilterStore points recallCmd at a fresh store and restores the
// package flag values when the test ends.
func openRecallFilterStore(t *testing.T) *store.DB {
	t.Helper()
	oldDir, oldStore, oldReadOnly, oldModel := dataDir, storeName, readOnly, embedModel
	oldBasic, oldBrief, oldVerbose, oldLimit := recBasic, recBrief, recVerbose, recLimit
	oldCategory, oldSource, oldIntent, oldExcerpt := recCategory, recSource, recIntent, recExcerpt
	oldTag, oldSearchTag := recTag, searchTag
	oldSearchLimit, oldSearchBrief, oldSearchExcerpt := searchLimit, searchBrief, searchExcerpt
	t.Cleanup(func() {
		dataDir, storeName, readOnly, embedModel = oldDir, oldStore, oldReadOnly, oldModel
		recBasic, recBrief, recVerbose, recLimit = oldBasic, oldBrief, oldVerbose, oldLimit
		recCategory, recSource, recIntent, recExcerpt = oldCategory, oldSource, oldIntent, oldExcerpt
		recTag, searchTag = oldTag, oldSearchTag
		searchLimit, searchBrief, searchExcerpt = oldSearchLimit, oldSearchBrief, oldSearchExcerpt
	})
	t.Setenv("MNEMON_EMBED_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("MNEMON_EMBED_PROTOCOL", "ollama")
	t.Setenv("MNEMON_EMBED_DIMENSIONS", "")
	dataDir, storeName, readOnly, embedModel = t.TempDir(), "recall-filter", false, "test-model"
	recBasic, recBrief, recVerbose, recLimit = false, false, false, 10
	recCategory, recSource, recIntent, recExcerpt = "", "", "GENERAL", 240
	recTag, searchTag = "", ""
	searchLimit, searchBrief, searchExcerpt = 10, false, 240
	db, err := store.Open(store.StoreDir(dataDir, storeName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func insertFilterInsight(t *testing.T, db *store.DB, id, content string, category model.Category,
	source string, importance int, createdAt time.Time, vector []float64) {
	t.Helper()
	if err := db.InsertInsight(&model.Insight{
		ID: id, Content: content, Category: category, Source: source, Importance: importance,
		Tags: []string{}, Entities: []string{}, CreatedAt: createdAt, UpdatedAt: createdAt,
	}); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
	if vector != nil {
		if err := db.UpdateEmbedding(id, embed.SerializeVector(vector)); err != nil {
			t.Fatalf("embed %s: %v", id, err)
		}
	}
}

// recalledIDs runs recallCmd with the current flag values and returns the
// sorted result IDs from whichever JSON shape those flags select. It captures
// stdout in a file: captureStdout reads its pipe only after the command returns,
// so a long response can fill the Windows pipe buffer and block the command.
func recalledIDs(t *testing.T, query string) []string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "recall.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	stdout := os.Stdout
	os.Stdout = file
	runErr := recallCmd.RunE(recallCmd, []string{query})
	os.Stdout = stdout
	if runErr != nil {
		t.Fatal(runErr)
	}
	out, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		ID      string `json:"id"`
		Insight *struct {
			ID string `json:"id"`
		} `json:"insight"`
	}
	var rows []row
	if recBasic && !recBrief {
		if err := json.Unmarshal(out, &rows); err != nil {
			t.Fatalf("decode: %v\n%s", err, out)
		}
	} else {
		var response struct{ Results []row }
		if err := json.Unmarshal(out, &response); err != nil {
			t.Fatalf("decode: %v\n%s", err, out)
		}
		rows = response.Results
	}
	ids := []string{}
	for _, r := range rows {
		if r.Insight != nil {
			r.ID = r.Insight.ID
		}
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	return ids
}

func TestRecallHonorsCategoryAndSourceFilters(t *testing.T) {
	db := openRecallFilterStore(t)
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	recent := old.AddDate(6, 0, 0)
	// The rows a filter should keep are older, less important and further from
	// the query vector than the others, so they lose every unscoped cutoff.
	weak := []float64{0.5, 0.5}
	insertFilterInsight(t, db, "both", "auth uses session cookies", model.CategoryDecision, "agent", 3, old, weak)
	insertFilterInsight(t, db, "category-only", "auth tokens were rejected", model.CategoryDecision, "user", 3, old, weak)
	insertFilterInsight(t, db, "source-only", "auth service owns login", model.CategoryFact, "agent", 3, old, weak)
	for i := range 25 {
		insertFilterInsight(t, db, fmt.Sprintf("neither-%02d", i), "auth distractor", model.CategoryFact, "user", 5,
			recent.Add(time.Duration(i)*time.Second), []float64{1, 0})
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	embeddings := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			_, _ = w.Write([]byte(`{"models":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"embeddings":[[1,0]]}`))
	}))
	defer embeddings.Close()

	filters := []struct {
		name, category, source string
		want                   []string
	}{
		{"category", "decision", "", []string{"both", "category-only"}},
		{"source", "", "agent", []string{"both", "source-only"}},
		{"category and source", "decision", "agent", []string{"both"}},
		{"unknown category", "nonexistent", "", []string{}},
		{"unknown source", "", "no-such-source", []string{}},
		{"category is case-sensitive like basic", "Decision", "", []string{}},
	}
	// basic is the reference behaviour; every smart projection must agree.
	modes := []struct {
		name                  string
		basic, brief, verbose bool
	}{
		{name: "basic", basic: true},
		{name: "basic brief", basic: true, brief: true},
		{name: "compact"},
		{name: "brief", brief: true},
		{name: "verbose", verbose: true},
	}
	for _, vectors := range []bool{false, true} {
		for _, mode := range modes {
			for _, filter := range filters {
				t.Run(fmt.Sprintf("vectors=%v/%s/%s", vectors, mode.name, filter.name), func(t *testing.T) {
					if vectors {
						t.Setenv("MNEMON_EMBED_ENDPOINT", embeddings.URL)
					}
					recBasic, recBrief, recVerbose = mode.basic, mode.brief, mode.verbose
					recCategory, recSource = filter.category, filter.source
					if got := recalledIDs(t, "auth"); !slices.Equal(got, filter.want) {
						t.Errorf("--cat %q --source %q returned %d result(s) %v, want %v",
							filter.category, filter.source, len(got), got, filter.want)
					}
				})
			}
		}
	}
}

func TestRecallFilterConfinesGraphTraversal(t *testing.T) {
	db := openRecallFilterStore(t)
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	// "root" is the only keyword match. The linked rows are too old to be
	// recency anchors, so only graph edges decide whether they are recalled.
	add := func(id, content, source string) {
		insertFilterInsight(t, db, id, content, model.CategoryFact, source, 3, old, nil)
	}
	link := func(from, to string, weight float64) {
		if err := db.InsertEdge(&model.Edge{SourceID: from, TargetID: to,
			EdgeType: model.EdgeSemantic, Weight: weight, CreatedAt: old}); err != nil {
			t.Fatal(err)
		}
	}
	add("root", "auth entry point", "agent")
	add("near", "weakly linked note", "agent")
	add("far", "second hop note", "agent")
	add("outside", "another writer's note", "user")
	add("behind-outside", "linked only through that note", "agent")
	link("root", "near", 0.1)
	link("near", "far", 1)
	link("root", "outside", 1)
	link("outside", "behind-outside", 1)
	// Enough stronger excluded neighbours to push "near" out of the beam.
	for i := range 12 {
		id := fmt.Sprintf("crowd-%02d", i)
		add(id, "crowding note", "user")
		link("root", id, 0.9)
	}
	for i := range 20 {
		insertFilterInsight(t, db, fmt.Sprintf("filler-%02d", i), "unrelated inventory", model.CategoryFact,
			"agent", 3, old.AddDate(6, 0, i), nil)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	recSource, recLimit = "agent", 100
	got := recalledIDs(t, "auth")
	if !slices.Contains(got, "far") {
		t.Errorf("excluded neighbours took the beam slots: %q is missing from %v", "far", got)
	}
	if slices.Contains(got, "behind-outside") {
		t.Errorf("traversal crossed an excluded memory to reach %q: %v", "behind-outside", got)
	}
}

// TestRecallAndSearchHonorTagFilter covers the scope convention from #131:
// decisions that only apply inside one project carry a scope:<id> tag, and
// --tag keeps recall and search inside that scope. Matching is exact, like
// --cat and --source.
func TestRecallAndSearchHonorTagFilter(t *testing.T) {
	db := openRecallFilterStore(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	add := func(id, content string, tags []string) {
		t.Helper()
		if err := db.InsertInsight(&model.Insight{
			ID: id, Content: content, Category: model.CategoryDecision, Source: "agent",
			Importance: 5, Tags: tags, Entities: []string{}, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	add("project-a", "API error responses use RFC 7807 problem details", []string{"scope:project-a"})
	add("project-b", "API error responses use the custom error envelope", []string{"scope:project-b"})
	add("global", "API error responses never leak stack traces", []string{})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		tag  string
		want []string
	}{
		{"scope:project-a", []string{"project-a"}},
		{"scope:project-b", []string{"project-b"}},
		{"scope:project", []string{}},
		{"Scope:project-a", []string{}},
		{"", []string{"global", "project-a", "project-b"}},
	} {
		for _, basic := range []bool{false, true} {
			recBasic, recTag = basic, tc.tag
			if got := recalledIDs(t, "error responses"); !slices.Equal(got, tc.want) {
				t.Errorf("recall --basic=%v --tag %q: got %v, want %v", basic, tc.tag, got, tc.want)
			}
		}
		searchTag = tc.tag
		out := captureStdout(t, func() {
			if err := searchCmd.RunE(searchCmd, []string{"error", "responses"}); err != nil {
				t.Fatal(err)
			}
		})
		var rows []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(out), &rows); err != nil {
			t.Fatalf("search --tag %q: decode: %v\n%s", tc.tag, err, out)
		}
		got := []string{}
		for _, r := range rows {
			got = append(got, r.ID)
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("search --tag %q: got %v, want %v", tc.tag, got, tc.want)
		}
	}
}
