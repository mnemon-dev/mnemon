package search

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/mnemon-dev/mnemon/internal/memory/embed"
	"github.com/mnemon-dev/mnemon/internal/memory/store"
)

// TriageOptions describes one task's explicit examples. A recall hit by itself
// says nothing about whether the caller used it.
type TriageOptions struct {
	Used, Skipped            []string
	MinSimilarity, MinMargin float64
}

// TriageMatch identifies a supporting example. Similarity is cosine, not a probability.
type TriageMatch struct {
	ID         string  `json:"id"`
	Similarity float64 `json:"similarity"`
}

// TriageResult is advisory: abstain leaves the decision with the caller.
type TriageResult struct {
	ID       string       `json:"id"`
	Decision string       `json:"decision"`
	Reason   string       `json:"reason,omitempty"`
	Used     *TriageMatch `json:"used,omitempty"`
	Skipped  *TriageMatch `json:"skipped,omitempty"`
}

// Validate checks the full request before the CLI opens or migrates a store.
func (opts TriageOptions) Validate(candidates []string) error {
	// Bound both the SQLite parameter count and the pairwise comparisons.
	if len(candidates) == 0 || len(candidates) > 128 {
		return fmt.Errorf("triage requires 1 to 128 candidates")
	}
	if len(opts.Used) == 0 || len(opts.Skipped) == 0 || len(opts.Used)+len(opts.Skipped) > 128 {
		return fmt.Errorf("provide both --used and --skipped examples (128 total at most)")
	}
	if !(opts.MinSimilarity > 0 && opts.MinSimilarity <= 1) {
		return fmt.Errorf("--min-similarity must be in (0, 1]")
	}
	if !(opts.MinMargin >= 0 && opts.MinMargin <= 2) {
		return fmt.Errorf("--min-margin must be in [0, 2]")
	}
	ids := slices.Concat(opts.Used, opts.Skipped, candidates)
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || seen[id] {
			return fmt.Errorf("examples and candidates must have nonempty, distinct IDs")
		}
		seen[id] = true
	}
	return nil
}

// Cosines are dimensionless and bounded. Ignore roundoff for ties and
// inclusive thresholds, even with --min-margin 0 or --min-similarity 1.
const triageEpsilon = 1e-12

func nearestTriageMatch(v []float64, group []string, examples map[string][]float64) *TriageMatch {
	var best TriageMatch
	for i, id := range group {
		sim := embed.CosineSimilarity(v, examples[id])
		if math.Abs(sim) >= 1-triageEpsilon {
			sim = math.Copysign(1, sim)
		}
		if i == 0 || sim > best.Similarity {
			best = TriageMatch{ID: id, Similarity: sim}
		}
	}
	return &best
}

// Triage compares candidates to the nearest example on each side. All IDs
// must come from one embedding space; the store does not record model identity.
func Triage(db *store.DB, candidates []string, opts TriageOptions) ([]TriageResult, error) {
	if err := opts.Validate(candidates); err != nil {
		return nil, err
	}
	ids := slices.Concat(opts.Used, opts.Skipped, candidates)
	var blobs map[string][]byte
	var superseded map[string]bool
	err := db.InTransaction(func() error {
		var err error
		blobs, err = db.GetActiveEmbeddings(ids)
		if err != nil {
			return err
		}
		superseded, err = db.GetSupersededIDs(ids)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("read triage snapshot: %w", err)
	}

	dimensions := 0
	vector := func(id string) ([]float64, string) {
		blob, found := blobs[id]
		switch {
		case !found:
			return nil, "unavailable"
		case superseded[id]:
			return nil, "superseded"
		case blob == nil:
			return nil, "no_embedding"
		}
		v := embed.DeserializeVector(blob)
		var norm float64
		for _, x := range v {
			norm += x * x
		}
		if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
			return nil, "invalid_embedding"
		}
		if dimensions != 0 && len(v) != dimensions {
			return nil, "dimension_mismatch"
		}
		return v, ""
	}

	// Never discard a bad example silently: losing one side biases every result.
	examples := make(map[string][]float64)
	for _, id := range ids[:len(ids)-len(candidates)] {
		v, reason := vector(id)
		if reason != "" {
			return nil, fmt.Errorf("invalid triage example %q: %s", id, reason)
		}
		dimensions = len(v)
		examples[id] = v
	}
	results := make([]TriageResult, len(candidates))
	for i, id := range candidates {
		v, reason := vector(id)
		r := &results[i]
		r.ID, r.Decision, r.Reason = id, "abstain", reason
		if reason != "" {
			continue
		}
		r.Used, r.Skipped = nearestTriageMatch(v, opts.Used, examples), nearestTriageMatch(v, opts.Skipped, examples)
		used, skipped := r.Used.Similarity, r.Skipped.Similarity
		gap := math.Abs(used - skipped)
		switch {
		case max(used, skipped) < opts.MinSimilarity*(1-triageEpsilon):
			r.Reason = "no_support"
		case gap <= triageEpsilon || gap+triageEpsilon < opts.MinMargin:
			r.Reason = "ambiguous"
		case used > skipped:
			r.Decision = "include"
		default:
			r.Decision = "skip"
		}
	}
	return results, nil
}
