package memory

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"

	"github.com/mnemon-dev/mnemon/internal/memory/embed"
	"github.com/mnemon-dev/mnemon/internal/memory/graph"
	"github.com/mnemon-dev/mnemon/internal/memory/search"
	"github.com/mnemon-dev/mnemon/internal/memory/store"
	"github.com/spf13/cobra"
)

var (
	recCategory string
	recLimit    int
	recSource   string
	recTag      string
	recBasic    bool
	recSmart    bool //nolint:unused // deprecated: smart is now the default; kept for backward compat
	recIntent   string
	recVerbose  bool
	recBrief    bool
	recExcerpt  int
	recJudge    bool
	recJudgeMin float64
)

// compactResult is the LLM-friendly projection of a recall result.
// It drops signals, timestamps, traversal metadata, and other debug fields
// that add noise for agent consumption.
type compactResult struct {
	ID         string  `json:"id"`
	Content    string  `json:"content"`
	Category   string  `json:"category,omitempty"`
	Importance int     `json:"importance,omitempty"`
	Intent     string  `json:"intent"`
	MatchedVia string  `json:"matched_via,omitempty"`
	Confidence string  `json:"confidence"`
	Score      float64 `json:"score"`
	// Superseded warns that another insight claims to replace this one.
	// It must survive the compact projection: an agent reading only this
	// shape would otherwise be handed corrected content with no signal.
	Superseded bool `json:"superseded,omitempty"`
	// Relevance is the judge's relevance probability; absent unless --judge ran.
	Relevance *float64 `json:"relevance,omitempty"`
}

// compactResponse wraps compact results with an optional hint.
type compactResponse struct {
	Results []compactResult `json:"results"`
	Hint    string          `json:"hint,omitempty"`
}

// confidenceLowMax / confidenceMediumMax bucket the recall score into
// low / medium / high labels for agent consumption. The score is the
// weighted sum of normalized signals (keyword + entity + similarity +
// graph), so it is not a calibrated probability. The current cutoffs
// are chosen empirically and may need tuning once we have a larger
// sample of real recall traces; until then the raw score is also
// exposed for callers that need finer control.
const (
	confidenceLowMax    = 0.25
	confidenceMediumMax = 0.6
)

// confidenceLabel maps a numeric score to a discrete confidence bucket.
func confidenceLabel(score float64) string {
	switch {
	case score < confidenceLowMax:
		return "low"
	case score < confidenceMediumMax:
		return "medium"
	default:
		return "high"
	}
}

// roundScore rounds a float to 3 decimal places (half-away-from-zero).
func roundScore(s float64) float64 {
	return math.Round(s*1000) / 1000
}

// toCompact projects a full RecallResponse into the compact LLM-friendly shape.
func toCompact(resp search.RecallResponse) compactResponse {
	results := make([]compactResult, 0, len(resp.Results))
	for _, r := range resp.Results {
		rounded := roundScore(r.Score)
		cr := compactResult{
			ID:         r.Insight.ID,
			Content:    r.Insight.Content,
			Category:   string(r.Insight.Category),
			Importance: r.Insight.Importance,
			Intent:     string(r.Intent),
			MatchedVia: r.Via,
			Confidence: confidenceLabel(rounded),
			Score:      rounded,
			Superseded: r.Superseded,
			Relevance:  r.Relevance,
		}
		results = append(results, cr)
	}
	return compactResponse{
		Results: results,
		Hint:    resp.Meta.Hint,
	}
}

var recallCmd = &cobra.Command{
	Use:   "recall [keyword]",
	Short: "Retrieve insights by keyword",
	Long: `Search for insights using intent-aware graph-enhanced retrieval. Use --basic for simple SQL LIKE matching.

Automatic intent uses a limited set of question cues in English, Mandarin Chinese
(simplified/traditional), Hindi (Devanagari), Spanish, Modern Standard Arabic,
French, Bengali (Bengali script), Portuguese, Indonesian, Russian (Cyrillic), and
German. It does not infer meaning or recognize every phrasing or transliteration.
Unrecognized cues fall back to GENERAL. Conflicting cues involving the additional
languages also use GENERAL; English/Chinese-only queries retain legacy scoring.

Use --intent WHY (reasons), WHEN (timing), ENTITY (what/who), or GENERAL to select
the strategy in any language while keeping the original query. --verbose reports
meta.intent and meta.intent_source (auto or override). --basic bypasses intent.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		keyword := strings.Join(args, " ")
		if err := requirePositiveLimit("--limit", recLimit); err != nil {
			return err
		}
		if err := validateBriefExcerptChars(recBrief, recExcerpt); err != nil {
			return err
		}
		if recBrief && recVerbose {
			return fmt.Errorf("--brief and --verbose cannot be used together")
		}
		if recJudge && !(recJudgeMin >= 0 && recJudgeMin <= 1) {
			return fmt.Errorf("--judge-min must be between 0 and 1, got %v", recJudgeMin)
		}

		db, err := openDB()
		if err != nil {
			return fmt.Errorf("open database: %w", err)
		}
		defer db.Close()

		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")

		if recBasic {
			if recJudge {
				warnJudge("--judge is ignored with --basic")
			}
			// Legacy SQL LIKE recall.
			results, err := db.QueryInsights(store.QueryFilter{
				Keyword:  keyword,
				Category: recCategory,
				Source:   recSource,
				Tag:      recTag,
				Limit:    recLimit,
			})
			if err != nil {
				return fmt.Errorf("query insights: %w", err)
			}

			ids := make([]string, len(results))
			for i, r := range results {
				ids[i] = r.ID
			}
			db.LogRead("recall:basic", "", fmt.Sprintf("q=%s hits=%d", keyword, len(results)), ids)
			if recBrief {
				brief := make([]briefResult, 0, len(results))
				for _, result := range results {
					brief = append(brief, briefResult{
						ID:       result.ID,
						Excerpt:  makeBriefExcerpt(result.Content, recExcerpt),
						Category: string(result.Category),
					})
				}
				return encodeBrief(os.Stdout, newBriefResponse(brief, ""))
			}
			return enc.Encode(results)
		}

		// Default: intent-aware graph-enhanced recall
		var intentOverride *search.Intent
		if recIntent != "" {
			parsed, err := search.IntentFromString(recIntent)
			if err != nil {
				return err
			}
			intentOverride = &parsed
		}

		// Try to get query embedding for hybrid search
		var queryVec []float64
		ec := embed.NewClientWithModel(resolveEmbedModel())
		if ec.Available() {
			queryVec, err = ec.Embed(keyword)
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: query embedding failed for model %q; continuing without vector similarity (check --embed-model or MNEMON_EMBED_MODEL and run 'mnemon embed --status')\n", ec.Model())
			}
		}

		// Extract query entities at cmd layer (avoid graph->search circular dep).
		// Load the known-entity set so the indexed extractor's fourth path can
		// admit user vocabulary (single-segment CamelCase, lowercase project
		// names) that techDictionary does not cover. The set is derived from the
		// same insight snapshot recall ranks, so the table is scanned once.
		all, err := db.GetAllActiveInsights()
		if err != nil {
			return fmt.Errorf("recall: %w", err)
		}
		queryEntities := graph.ExtractEntitiesIndexed(keyword, store.KnownEntities(all))

		resp, err := search.IntentAwareRecallFiltered(db, all, keyword, queryVec, queryEntities, recLimit, intentOverride,
			search.Filter{Category: recCategory, Source: recSource, Tag: recTag})
		if err != nil {
			return fmt.Errorf("recall: %w", err)
		}
		if recJudge {
			judgeRecall(keyword, &resp)
		}
		ids := make([]string, len(resp.Results))
		for i, r := range resp.Results {
			ids[i] = r.Insight.ID
		}
		db.LogRead("recall", "", fmt.Sprintf("q=%s hits=%d", keyword, len(resp.Results)), ids)

		if recVerbose {
			return enc.Encode(resp)
		}
		if recBrief {
			brief := make([]briefResult, 0, len(resp.Results))
			for _, result := range resp.Results {
				score := roundScore(result.Score)
				brief = append(brief, briefResult{
					ID:         result.Insight.ID,
					Excerpt:    makeBriefExcerpt(result.Insight.Content, recExcerpt),
					Category:   string(result.Insight.Category),
					Score:      scorePointer(score),
					Confidence: confidenceLabel(score),
					Superseded: result.Superseded,
					Relevance:  result.Relevance,
				})
			}
			return encodeBrief(os.Stdout, newBriefResponse(brief, resp.Meta.Hint))
		}
		return enc.Encode(toCompact(resp))
	},
}

func init() {
	recallCmd.Flags().StringVar(&recCategory, "cat", "", "filter by category")
	recallCmd.Flags().IntVar(&recLimit, "limit", 10, "max results")
	recallCmd.Flags().StringVar(&recSource, "source", "", "filter by source")
	recallCmd.Flags().StringVar(&recTag, "tag", "", "filter by exact tag (e.g. scope:project-a)")
	recallCmd.Flags().BoolVar(&recBasic, "basic", false, "use simple SQL LIKE matching instead of smart recall")
	recallCmd.Flags().BoolVar(&recSmart, "smart", false, "deprecated: smart is now the default")
	_ = recallCmd.Flags().MarkHidden("smart")
	recallCmd.Flags().StringVar(&recIntent, "intent", "", "override intent (WHY|WHEN|ENTITY|GENERAL)")
	recallCmd.Flags().BoolVar(&recVerbose, "verbose", false, "output full recall response (signals, meta, timestamps)")
	recallCmd.Flags().BoolVar(&recBrief, "brief", false, "output short excerpts for discovery; use 'mnemon show <id>' for full content")
	recallCmd.Flags().IntVar(&recExcerpt, "excerpt-chars", defaultBriefExcerptChars, "maximum characters per --brief excerpt")
	recallCmd.Flags().BoolVar(&recJudge, "judge", false, "score results with the decision-model judge and drop irrelevant ones (env: MNEMON_JUDGE_MODEL)")
	recallCmd.Flags().Float64Var(&recJudgeMin, "judge-min", 0.5, "minimum judge relevance (0-1) a result needs to be kept with --judge")
	rootCmd.AddCommand(recallCmd)
}
