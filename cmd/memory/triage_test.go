package memory

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mnemon-dev/mnemon/internal/memory/embed"
	"github.com/mnemon-dev/mnemon/internal/memory/model"
	"github.com/mnemon-dev/mnemon/internal/memory/store"
)

func TestTriageStoredExamples(t *testing.T) {
	oldDir, oldStore, oldReadOnly := dataDir, storeName, readOnly
	t.Cleanup(func() { dataDir, storeName, readOnly = oldDir, oldStore, oldReadOnly })
	dataDir, storeName, readOnly = t.TempDir(), "triage", true
	db, err := store.Open(store.StoreDir(dataDir, storeName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for id, v := range map[string][]float64{
		"used": {1, 0, 0}, "skipped": {3, 4, 0}, "extra": {0, 0, 1},
		"a": {10, 1, 0}, "b": {7, 9, 0}, "far": {0, 0, 1},
		"tie": {2, 1, 0}, "close": {2, 0.9, 0}, "wrong": {1, 0},
		"stale": {1, 0, 0}, "deleted": {1, 0, 0}, "empty": nil,
		"parallel": {1, 1, 0}, "scaled": {3, 3, 0}, "copy": {1, 1, 0}, "opposite": {-1, -1, 0},
		"zero": {0, 0, 0}, "nan": {math.NaN(), 0, 0},
	} {
		insertTestInsight(t, db, id, "private body "+id, "test", "2026-01-01T00:00:00Z")
		if v != nil {
			if err := db.UpdateEmbedding(id, embed.SerializeVector(v)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.SoftDeleteInsight("deleted"); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertEdge(&model.Edge{
		SourceID: "a", TargetID: "stale", EdgeType: model.EdgeSupersedes,
		Weight: 1, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(db.Path())
	if err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (string, error) {
		cmd := newTriageCmd()
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(io.Discard)
		cmd.SilenceUsage = true
		cmd.SetArgs(args)
		err := cmd.Execute()
		return stdout.String(), err
	}
	type match struct {
		ID         string
		Similarity float64
	}
	type result struct {
		ID, Decision, Reason string
		Used, Skipped        *match
	}
	decide := func(args ...string) []result {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatal(err)
		}
		var r struct{ Results []result }
		if err := json.Unmarshal([]byte(out), &r); err != nil || strings.Contains(out, "private body") {
			t.Fatalf("unexpected output: %s (%v)", out, err)
		}
		return r.Results
	}
	got := decide("--used", "used", "--skipped", "skipped", "b", "a")
	if len(got) != 2 || got[0].ID != "b" || got[0].Decision != "skip" ||
		got[1].ID != "a" || got[1].Decision != "include" {
		t.Fatalf("wrong decisions or order: %+v", got)
	}
	if a := got[1]; a.Used == nil || a.Skipped == nil || a.Used.ID != "used" ||
		a.Skipped.ID != "skipped" || math.Abs(a.Used.Similarity-10/math.Sqrt(101)) > 1e-6 ||
		math.Abs(a.Skipped.Similarity-34/(5*math.Sqrt(101))) > 1e-6 {
		t.Fatalf("wrong nearest evidence: %+v %+v", a.Used, a.Skipped)
	}
	tie := decide("--used", "parallel", "--skipped", "scaled", "--min-margin", "0", "copy")
	if len(tie) != 1 || tie[0].Decision != "abstain" || tie[0].Reason != "ambiguous" {
		t.Fatalf("parallel examples must tie even at a zero margin: %+v", tie)
	}
	exact := decide("--used", "parallel", "--skipped", "opposite", "--min-similarity", "1", "--min-margin", "2", "copy")
	if len(exact) != 1 || exact[0].Decision != "include" || exact[0].Used.Similarity != 1 || exact[0].Skipped.Similarity != -1 {
		t.Fatalf("exact cosine endpoints must meet inclusive thresholds: %+v", exact)
	}
	flipped := decide("--skipped", "used", "--used", "skipped", "b", "a")
	if len(flipped) != 2 || flipped[0].Decision != "include" || flipped[1].Decision != "skip" {
		t.Fatalf("decisions did not follow the supplied outcomes: %+v", flipped)
	}
	multi := decide("--used", "used", "--used", "extra", "--skipped", "skipped", "far")
	if len(multi) != 1 || multi[0].Decision != "include" || multi[0].Used.ID != "extra" {
		t.Fatalf("second example not used: %+v", multi)
	}
	for id, reason := range map[string]string{
		"far": "no_support", "tie": "ambiguous", "close": "ambiguous",
		"wrong": "dimension_mismatch", "stale": "superseded", "deleted": "unavailable",
		"absent": "unavailable", "empty": "no_embedding", "zero": "invalid_embedding", "nan": "invalid_embedding",
	} {
		rows := decide("--used", "used", "--skipped", "skipped", id)
		if len(rows) != 1 || rows[0].ID != id || rows[0].Decision != "abstain" || rows[0].Reason != reason {
			t.Errorf("%s: expected abstention for %s, got %+v", id, reason, rows)
		}
	}
	for _, args := range [][]string{
		{"--used", "used", "a"},
		{"--used", "used", "--skipped", "used", "b"},
		{"--used", "used", "--skipped", "skipped", "a", "used"},
		{"--used", "used", "--skipped", "skipped", "--min-similarity", "NaN", "b"},
		{"--used", "used", "--skipped", "skipped", "--min-margin", "-1", "b"},
	} {
		if out, err := run(args...); err == nil || out != "" {
			t.Errorf("%v: want error without partial JSON, got %q, %v", args, out, err)
		}
	}
	for _, id := range []string{"deleted", "stale", "empty", "wrong", "nan"} {
		if out, err := run("--used", "used", "--skipped", id, "a"); err == nil || out != "" {
			t.Errorf("accepted invalid example %s: %q, %v", id, out, err)
		}
	}
	after, err := os.ReadFile(db.Path())
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("snapshot changed: %v", err)
	}
}

func TestTriageRejectsInvalidArgumentsBeforeOpeningStore(t *testing.T) {
	oldDir, oldStore, oldReadOnly := dataDir, storeName, readOnly
	t.Cleanup(func() { dataDir, storeName, readOnly = oldDir, oldStore, oldReadOnly })
	dataDir, storeName, readOnly = filepath.Join(t.TempDir(), "absent"), "triage", false
	cmd := newTriageCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--used", "duplicate", "--skipped", "duplicate", "candidate"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("accepted conflicting labels")
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("invalid arguments initialized the data directory: %v", err)
	}
}
