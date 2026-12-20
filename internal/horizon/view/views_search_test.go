package view

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func viewFixture(t *testing.T) (*store.Store, *ViewStore, string) {
	t.Helper()
	dir := t.TempDir()
	raw, err := store.Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	v, err := OpenViews(raw, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v.Close() })
	return raw, v, dir
}

func seedNote(t *testing.T, s *store.Store, id, text string) store.Reference {
	t.Helper()
	v := store.RecordValue{ID: id, Kind: "note", Title: "Note", Content: text, Scope: "global", State: "active", Version: 1, Signals: 1, CreatedAt: "2026-10-19T00:00:00Z", UpdatedAt: "2026-10-19T00:00:00Z", History: []any{}, Data: map[string]any{}}
	upsert := store.EncodeRecord(v, text)
	if _, err := s.Put(context.Background(), store.PutRequest{Upsert: []store.Upsert{upsert}}); err != nil {
		t.Fatal(err)
	}
	return store.MakeReference(id, upsert.RecordJSON)
}

func readView(t *testing.T, v *ViewStore, req ReadViewRequest) ViewPage {
	t.Helper()
	x, err := v.Read(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if x.Stats.ModelCalls != 0 {
		t.Fatal("navigation called a model", x.Stats)
	}
	return x
}

func searchBuilder(ref store.Reference, text string) ViewSearchBuilder {
	return func(context.Context, ViewSpec) (ViewSearchSnapshot, error) {
		return ViewSearchSnapshot{Items: []ViewSearchItem{{ID: "selected-excerpt", Content: text, Score: 1}}, Sources: map[string][]store.Reference{"selected-excerpt": {ref}}}, nil
	}
}

func TestSearchViewLargeSnapshotRestartAndSelectedExpansion(t *testing.T) {
	raw, v, dir := viewFixture(t)
	ref := seedNote(t, raw, "whole-source", "Selected text and UNSELECTED_PARENT_CONTENT.")
	text := strings.Repeat("精确选择。", 15000)
	req := RegisterViewRequest{ViewSpec: ViewSpec{ID: "selected", Task: "task", Source: "search", MaxCharacters: 256}}
	if _, err := v.RegisterSearch(context.Background(), req, searchBuilder(ref, text)); err != nil {
		t.Fatal(err)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenViews(raw, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	page := readView(t, reopened, ReadViewRequest{ID: req.ID})
	if page.Text != text || len(page.SearchItems) != 1 || page.Generation != 1 || len(page.Items) != 0 {
		t.Fatal("snapshot was truncated or expanded")
	}
	if strings.Contains(page.Text, "UNSELECTED_PARENT_CONTENT") {
		t.Fatal("hydrated beyond selection")
	}
	if _, err := reopened.Read(context.Background(), ReadViewRequest{ID: req.ID, Node: ref.ID, Version: page.Version}); !errors.Is(err, ErrViewNotFound) {
		t.Fatal("unselected parent became accessible", err)
	}
	var assembled strings.Builder
	for offset := 0; ; {
		part := readView(t, reopened, ReadViewRequest{ID: req.ID, Node: "selected-excerpt", Offset: offset, Version: page.Version})
		assembled.WriteString(part.Text)
		if part.Next == nil {
			break
		}
		offset = *part.Next
	}
	if assembled.String() != text {
		t.Fatal("pagination lost or added text")
	}
	if list, err := reopened.List(context.Background(), ListViewsRequest{AllScopes: true}); err != nil || len(list.Views) != 1 {
		t.Fatal(list, err)
	}
}

func TestSearchViewFailedOrOversizedBuildKeepsSnapshot(t *testing.T) {
	raw, v, _ := viewFixture(t)
	ref := seedNote(t, raw, "r", "original")
	ctx := context.Background()
	req := RegisterViewRequest{ViewSpec: ViewSpec{ID: "v", Task: "task", Source: "search"}}
	registered, err := v.RegisterSearch(ctx, req, searchBuilder(ref, "original"))
	if err != nil {
		t.Fatal(err)
	}
	for _, build := range []ViewSearchBuilder{
		func(context.Context, ViewSpec) (ViewSearchSnapshot, error) {
			return ViewSearchSnapshot{}, errors.New("provider failed")
		},
		searchBuilder(ref, strings.Repeat("x", maxSearchViewStateBytes)),
	} {
		if _, err := v.RefreshSearch(ctx, RefreshViewRequest{ID: req.ID, ExpectedRevision: registered.Revision}, build); err == nil {
			t.Fatal("invalid refresh succeeded")
		}
		page := readView(t, v, ReadViewRequest{ID: req.ID})
		if page.Text != "original" || page.Revision != registered.Revision || page.Generation != 1 {
			t.Fatal("failed build replaced snapshot")
		}
	}
}

func TestSearchViewConcurrentRefreshHasOneCommit(t *testing.T) {
	raw, v, _ := viewFixture(t)
	ref := seedNote(t, raw, "r", "original")
	ctx := context.Background()
	req := RegisterViewRequest{ViewSpec: ViewSpec{ID: "v", Task: "task", Source: "search"}}
	registered, err := v.RegisterSearch(ctx, req, searchBuilder(ref, "original"))
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	result := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, e := v.RefreshSearch(ctx, RefreshViewRequest{ID: req.ID, ExpectedRevision: registered.Revision}, func(ctx context.Context, spec ViewSpec) (ViewSearchSnapshot, error) {
				ready <- struct{}{}
				<-release
				return searchBuilder(ref, "new")(ctx, spec)
			})
			result <- e
		}()
	}
	<-ready
	<-ready
	close(release)
	wg.Wait()
	close(result)
	succeeded := 0
	for err := range result {
		if err == nil {
			succeeded++
		} else if !errors.Is(err, ErrViewConflict) {
			t.Fatal(err)
		}
	}
	if succeeded != 1 {
		t.Fatal("lost CAS", succeeded)
	}
	if page := readView(t, v, ReadViewRequest{ID: req.ID}); page.Generation != 2 || page.Text != "new" {
		t.Fatal(page)
	}
}

func TestSearchViewDirtyPollingAndDeletedSourceFence(t *testing.T) {
	raw, v, _ := viewFixture(t)
	ref := seedNote(t, raw, "r", "original")
	ctx := context.Background()
	req := RegisterViewRequest{ViewSpec: ViewSpec{ID: "v", Task: "task", Source: "search"}}
	registered, err := v.RegisterSearch(ctx, req, searchBuilder(ref, "selected"))
	if err != nil {
		t.Fatal(err)
	}
	page := readView(t, v, ReadViewRequest{ID: req.ID})
	seedNote(t, raw, "new", "new content")
	poll := readView(t, v, ReadViewRequest{ID: req.ID, IfVersion: page.Version})
	if !poll.NotModified || !poll.NeedsRefresh || poll.Text != "" || poll.Revision != registered.Revision {
		t.Fatal(poll)
	}
	if _, err := raw.Put(ctx, store.PutRequest{Delete: []string{ref.ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Read(ctx, ReadViewRequest{ID: req.ID}); !errors.Is(err, ErrViewStale) {
		t.Fatal("served deleted source", err)
	}
	_, err = v.RefreshSearch(ctx, RefreshViewRequest{ID: req.ID, ExpectedRevision: registered.Revision}, func(context.Context, ViewSpec) (ViewSearchSnapshot, error) { return ViewSearchSnapshot{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	empty := readView(t, v, ReadViewRequest{ID: req.ID})
	if empty.Text != "" || len(empty.SearchItems) != 0 || empty.Generation != 2 || empty.NeedsRefresh {
		t.Fatal(empty)
	}
}

func TestSearchViewNoopRegisterDoesNotBuildOrLoseOrder(t *testing.T) {
	raw, v, _ := viewFixture(t)
	ref := seedNote(t, raw, "r", "original")
	ctx := context.Background()
	req := RegisterViewRequest{ViewSpec: ViewSpec{ID: "v", Task: "task", Source: "search"}}
	build := func(context.Context, ViewSpec) (ViewSearchSnapshot, error) {
		return ViewSearchSnapshot{Items: []ViewSearchItem{{ID: "z", Content: "Z"}, {ID: "a", Content: "A"}}, Sources: map[string][]store.Reference{"z": {ref}, "a": {ref}}}, nil
	}
	first, err := v.RegisterSearch(ctx, req, build)
	if err != nil {
		t.Fatal(err)
	}
	second, err := v.RegisterSearch(ctx, req, func(context.Context, ViewSpec) (ViewSearchSnapshot, error) {
		t.Fatal("retry invoked builder")
		return ViewSearchSnapshot{}, nil
	})
	if err != nil || !reflect.DeepEqual(first, second) {
		t.Fatal(second, err)
	}
	if page := readView(t, v, ReadViewRequest{ID: req.ID}); page.Text != "Z\n\nA" {
		t.Fatal("reordered Search", page.Text)
	}
}

func TestSearchViewCurrentRawVersionSurvivesUnrelatedWrites(t *testing.T) {
	raw, v, _ := viewFixture(t)
	seedNote(t, raw, "r", "old")
	ref := seedNote(t, raw, "r", "current")
	ctx := context.Background()
	req := RegisterViewRequest{ViewSpec: ViewSpec{ID: "v", Task: "task", Source: "search"}}
	if _, err := v.RegisterSearch(ctx, req, searchBuilder(ref, "current")); err != nil {
		t.Fatal(err)
	}
	seedNote(t, raw, "unrelated", "new unrelated material")
	page, err := v.Read(ctx, ReadViewRequest{ID: req.ID})
	if err != nil || page.Text != "current" || !page.NeedsRefresh {
		t.Fatal("old replacement invalidated an exact current hash", err, page)
	}
	seedNote(t, raw, "r", "changed after snapshot")
	if _, err := v.Read(ctx, ReadViewRequest{ID: req.ID}); !errors.Is(err, ErrViewStale) {
		t.Fatal("actual later replacement ignored", err)
	}
}

func TestSearchViewIndexChangesAfterConsumedStateRemainDirty(t *testing.T) {
	raw, v, dir := viewFixture(t)
	ref := seedNote(t, raw, "r", "original")
	ctx := context.Background()
	overlay, err := store.OpenOverlay(filepath.Join(dir, "memory-index.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer overlay.Close()
	state := store.EmptyTimelineState()
	consumed, err := overlay.SaveTimelines(ctx, store.Scope{}, "", state)
	if err != nil {
		t.Fatal(err)
	}
	req := RegisterViewRequest{ViewSpec: ViewSpec{ID: "v", Task: "task", Source: "search"}}
	_, err = v.RegisterSearch(ctx, req, func(ctx context.Context, spec ViewSpec) (ViewSearchSnapshot, error) {
		selection, err := searchBuilder(ref, "selected")(ctx, spec)
		selection.IndexRevision = consumed
		state.Memory.Directives = append(state.Memory.Directives, store.Directive{Text: "Later note", Date: "2026/11/03", Records: []string{ref.ID}})
		_, writeErr := overlay.SaveTimelines(ctx, store.Scope{}, consumed, state)
		if writeErr != nil {
			return ViewSearchSnapshot{}, writeErr
		}
		return selection, err
	})
	if err != nil {
		t.Fatal(err)
	}
	page := readView(t, v, ReadViewRequest{ID: req.ID})
	if !page.NeedsRefresh || page.IndexRevision != consumed {
		t.Fatal("later index state stamped as consumed", page)
	}
}
