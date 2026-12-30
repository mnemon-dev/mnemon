package service

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/mnemon-dev/mnemon/internal/memory/embed"
	"github.com/mnemon-dev/mnemon/internal/memory/model"
	"github.com/mnemon-dev/mnemon/internal/memory/search"
	"github.com/mnemon-dev/mnemon/internal/memory/store"
)

type fixedEmbedder []float64

func (fixedEmbedder) Available() bool                   { return true }
func (e fixedEmbedder) Embed(string) ([]float64, error) { return e, nil }

func TestNativeRecallHonorsCategoryAndSourceFilters(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	recent := old.AddDate(6, 0, 0)
	add := func(id, content string, category model.Category, source string, createdAt time.Time, vector []float64) {
		if err := db.InsertInsight(&model.Insight{ID: id, Content: content, Category: category, Source: source,
			Importance: 3, Tags: []string{}, Entities: []string{}, CreatedAt: createdAt, UpdatedAt: createdAt}); err != nil {
			t.Fatal(err)
		}
		if vector != nil {
			if err := db.UpdateEmbedding(id, embed.SerializeVector(vector)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// "vector-only" shares no word with the query and is older than twenty other
	// matching rows, so only its vector can select it. The excluded rows all
	// have closer vectors than it does.
	add("vector-only", "session cookies", model.CategoryDecision, "agent", old, []float64{0.5, 0.5})
	matching := []string{"vector-only"}
	// Distinct times and vectors keep every anchor cutoff free of ties.
	for i := range 20 {
		id := fmt.Sprintf("kept-%02d", i)
		add(id, "inventory list", model.CategoryDecision, "agent", recent.Add(time.Duration(i)*time.Second), nil)
		matching = append(matching, id)
	}
	for i := range 25 {
		add(fmt.Sprintf("other-%02d", i), "distractor", model.CategoryFact, "user",
			recent.Add(time.Duration(100+i)*time.Second), []float64{1, float64(i) / 1000})
	}
	slices.Sort(matching)

	service := New(db, fixedEmbedder{1, 0})
	recall := func(fields string) []string {
		t.Helper()
		value, err := service.Dispatch(context.Background(),
			[]byte(`{"operation":"native.recall","query":"zzz","limit":100`+fields+`}`))
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		switch result := value.(type) {
		case search.RecallResponse:
			for _, r := range result.Results {
				ids = append(ids, r.Insight.ID)
			}
		case []*model.Insight:
			for _, r := range result {
				ids = append(ids, r.ID)
			}
		default:
			t.Fatalf("unexpected result type %T", value)
		}
		slices.Sort(ids)
		return ids
	}

	unfiltered := recall("")
	for _, tc := range []struct {
		name, fields string
		want         []string
	}{
		{"category", `,"category":"decision"`, matching},
		{"source", `,"source":"agent"`, matching},
		{"unknown category", `,"category":"nonexistent"`, []string{}},
		{"unknown source", `,"source":"no-such-source"`, []string{}},
		{"conflicting pair", `,"category":"decision","source":"user"`, []string{}},
		{"basic unknown source", `,"basic":true,"source":"no-such-source"`, []string{}},
	} {
		if got := recall(tc.fields); !slices.Equal(got, tc.want) {
			t.Errorf("%s: returned %d result(s) %v, want %d %v", tc.name, len(got), got, len(tc.want), tc.want)
		}
	}
	// A filtered request must not change what the next unfiltered one sees.
	if again := recall(""); !slices.Equal(again, unfiltered) {
		t.Errorf("unfiltered recall changed after filtered requests: %v then %v", unfiltered, again)
	}
}

// TestNativeTagFilter checks the tag field on every native query path, so a
// scope:<id> tag isolates one project's memories the same way the CLI --tag
// flag does.
func TestNativeTagFilter(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	add := func(id, content string, tags []string) {
		t.Helper()
		if err := db.InsertInsight(&model.Insight{ID: id, Content: content,
			Category: model.CategoryDecision, Source: "agent", Importance: 5,
			Tags: tags, Entities: []string{}, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	add("project-a", "error responses use problem details", []string{"scope:project-a"})
	add("project-b", "error responses use the custom envelope", []string{"scope:project-b"})
	add("global", "error responses never leak stack traces", []string{})

	service := New(db, nil)
	ids := func(request string) []string {
		t.Helper()
		value, err := service.Dispatch(context.Background(), []byte(request))
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		switch result := value.(type) {
		case search.RecallResponse:
			for _, r := range result.Results {
				got = append(got, r.Insight.ID)
			}
		case []*model.Insight:
			for _, r := range result {
				got = append(got, r.ID)
			}
		case []search.ScoredInsight:
			for _, r := range result {
				got = append(got, r.Insight.ID)
			}
		default:
			t.Fatalf("unexpected result type %T", value)
		}
		slices.Sort(got)
		return got
	}
	for _, tc := range []struct {
		name, request string
		want          []string
	}{
		{"recall tag", `{"operation":"native.recall","query":"error responses","tag":"scope:project-a"}`, []string{"project-a"}},
		{"basic recall tag", `{"operation":"native.recall","query":"error","basic":true,"tag":"scope:project-b"}`, []string{"project-b"}},
		{"search tag", `{"operation":"native.search","query":"error responses","tag":"scope:project-a"}`, []string{"project-a"}},
		{"unknown tag", `{"operation":"native.recall","query":"error responses","tag":"scope:missing"}`, []string{}},
		{"unfiltered", `{"operation":"native.search","query":"error responses"}`, []string{"global", "project-a", "project-b"}},
	} {
		if got := ids(tc.request); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
