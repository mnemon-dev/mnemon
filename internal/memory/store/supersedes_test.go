package store

import (
	"strings"
	"testing"
	"time"

	"github.com/mnemon-dev/mnemon/internal/memory/model"
)

func TestInsertEdgeRejectsSelfSupersession(t *testing.T) {
	db := testDB(t)
	if err := db.InsertInsight(makeInsight("only", "one current fact", 3)); err != nil {
		t.Fatal(err)
	}
	edge := &model.Edge{
		SourceID: "only", TargetID: "only", EdgeType: model.EdgeSupersedes,
		Weight: 1, CreatedAt: time.Now().UTC(),
	}
	if err := db.InsertEdge(edge); err == nil || !strings.Contains(err.Error(), "distinct insights") {
		t.Fatalf("self supersession must be rejected: %v", err)
	}
	edges, err := db.GetAllEdges()
	if err != nil || len(edges) != 0 {
		t.Fatalf("invalid relation was persisted: edges=%v err=%v", edges, err)
	}
	// Existing edge types keep their previous behavior.
	edge.EdgeType = model.EdgeSemantic
	if err := db.InsertEdge(edge); err != nil {
		t.Fatalf("semantic self edge: %v", err)
	}
}

func insertSupersedes(t *testing.T, db *DB, newer, older, reason string) {
	t.Helper()
	if err := db.InsertEdge(&model.Edge{
		SourceID: newer, TargetID: older, EdgeType: model.EdgeSupersedes, Weight: 1,
		Metadata: map[string]string{"reason": reason}, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRemovingChainMiddleKeepsOldestSuperseded(t *testing.T) {
	tests := []struct {
		name   string
		remove func(db *DB) error
	}{
		{"forget", func(db *DB) error { return db.SoftDeleteInsight("middle") }},
		{"auto-prune", func(db *DB) error {
			_, err := db.AutoPrune(2, nil)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			disableAutoPruneGrace(t)
			db := testDB(t)
			// Only the middle insight is weak enough to be pruned.
			for id, importance := range map[string]int{"oldest": 4, "middle": 1, "newest": 4} {
				if err := db.InsertInsight(makeInsight(id, "departure time", importance)); err != nil {
					t.Fatal(err)
				}
			}
			insertSupersedes(t, db, "middle", "oldest", "first correction")
			insertSupersedes(t, db, "newest", "middle", "second correction")

			if err := tt.remove(db); err != nil {
				t.Fatal(err)
			}

			if _, err := db.GetInsightByID("middle"); err == nil {
				t.Fatal("middle insight is still active")
			}
			got, err := db.GetSupersededIDs([]string{"oldest", "newest"})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || !got["oldest"] {
				t.Fatalf("superseded = %v, want only oldest", got)
			}
		})
	}
}

// The newest insight already supersedes the oldest directly, and the oldest
// contradicts the middle one. Neither may turn into a failed forget, a replaced
// explicit link or an insight that supersedes itself.
func TestForgetChainMiddleKeepsExplicitLinkAndAddsNoSelfEdge(t *testing.T) {
	db := testDB(t)
	for _, id := range []string{"oldest", "middle", "newest"} {
		if err := db.InsertInsight(makeInsight(id, "departure time", 3)); err != nil {
			t.Fatal(err)
		}
	}
	insertSupersedes(t, db, "middle", "oldest", "first correction")
	insertSupersedes(t, db, "oldest", "middle", "contradiction")
	insertSupersedes(t, db, "newest", "middle", "second correction")
	insertSupersedes(t, db, "newest", "oldest", "explicit")

	if err := db.SoftDeleteInsight("middle"); err != nil {
		t.Fatal(err)
	}

	edges, err := db.GetAllEdges()
	if err != nil {
		t.Fatal(err)
	}
	if len(edges) != 1 || edges[0].SourceID != "newest" || edges[0].TargetID != "oldest" || edges[0].Metadata["reason"] != "explicit" {
		t.Fatalf("edges = %+v, want only the explicit newest→oldest link", edges)
	}
}

func TestForgetChainMiddleRollsBackOnEdgeFailure(t *testing.T) {
	for _, failure := range []struct{ name, event string }{
		{"bridge", "INSERT"},
		{"cleanup", "DELETE"},
	} {
		t.Run(failure.name, func(t *testing.T) {
			db := testDB(t)
			for _, id := range []string{"oldest", "middle", "newest"} {
				if err := db.InsertInsight(makeInsight(id, "departure time", 3)); err != nil {
					t.Fatal(err)
				}
			}
			insertSupersedes(t, db, "middle", "oldest", "first correction")
			insertSupersedes(t, db, "newest", "middle", "second correction")
			if _, err := db.Conn().Exec(`CREATE TRIGGER reject_edge BEFORE ` + failure.event + ` ON edges
				BEGIN SELECT RAISE(ABORT, 'edge failure'); END`); err != nil {
				t.Fatal(err)
			}
			if err := db.SoftDeleteInsight("middle"); err == nil || !strings.Contains(err.Error(), "edge failure") {
				t.Fatalf("expected an edge failure, got %v", err)
			}
			if _, err := db.GetInsightByID("middle"); err != nil {
				t.Fatalf("failed deletion hid the middle insight: %v", err)
			}
			edges, err := db.GetAllEdges()
			if err != nil || len(edges) != 2 {
				t.Fatalf("expected the original two edges, got %v, %v", edges, err)
			}
			if _, err := db.Conn().Exec("DROP TRIGGER reject_edge"); err != nil {
				t.Fatal(err)
			}
			if err := db.InTransaction(func() error { return db.SoftDeleteInsight("middle") }); err != nil {
				t.Fatalf("retry in caller transaction: %v", err)
			}
			edges, err = db.GetAllEdges()
			if err != nil || len(edges) != 1 || edges[0].SourceID != "newest" || edges[0].TargetID != "oldest" {
				t.Fatalf("expected only newest→oldest after retry, got %v, %v", edges, err)
			}
		})
	}
}

func TestGetSupersededIDsIgnoresExistingSelfEdges(t *testing.T) {
	db := testDB(t)
	for _, id := range []string{"self", "stale", "fresh"} {
		if err := db.InsertInsight(makeInsight(id, "current fact", 3)); err != nil {
			t.Fatal(err)
		}
	}
	// Older writers and recovered stores can contain self edges. Retain the
	// row for audit, but it cannot assert replacement by another insight.
	if _, err := db.Conn().Exec(`INSERT INTO edges VALUES
		('self','self','supersedes',1,'{}','2026-01-01T00:00:00Z'),
		('fresh','stale','supersedes',1,'{}','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetSupersededIDs([]string{"self", "stale", "fresh"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got["stale"] {
		t.Fatalf("only a distinct replacement can supersede an insight: %v", got)
	}
}

// Stores written before foreign keys were enforced can hold edges to insights
// that no longer exist, and the edge migration keeps them.
func TestRemovingInsightIgnoresDanglingSupersedes(t *testing.T) {
	tests := []struct {
		name           string
		source, target string
	}{
		{"missing older insight", "middle", "gone"},
		{"missing newer insight", "gone", "middle"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := testDB(t)
			for _, id := range []string{"oldest", "middle", "newest"} {
				if err := db.InsertInsight(makeInsight(id, "departure time", 3)); err != nil {
					t.Fatal(err)
				}
			}
			insertSupersedes(t, db, "middle", "oldest", "first correction")
			insertSupersedes(t, db, "newest", "middle", "second correction")
			db.conn.SetMaxOpenConns(1)
			for _, stmt := range []string{
				`PRAGMA foreign_keys=OFF`,
				`INSERT INTO edges (source_id, target_id, edge_type, weight, metadata, created_at)
				 VALUES ('` + tt.source + `', '` + tt.target + `', 'supersedes', 1, '{}', '2026-01-01T00:00:00Z')`,
				`PRAGMA foreign_keys=ON`,
			} {
				if _, err := db.conn.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}

			if err := db.SoftDeleteInsight("middle"); err != nil {
				t.Fatalf("forget: %v", err)
			}

			edges, err := db.GetAllEdges()
			if err != nil {
				t.Fatal(err)
			}
			if len(edges) != 1 || edges[0].SourceID != "newest" || edges[0].TargetID != "oldest" {
				t.Fatalf("edges = %+v, want only newest -> oldest", edges)
			}
		})
	}
}
