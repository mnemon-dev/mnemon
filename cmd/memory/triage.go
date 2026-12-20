package memory

import (
	"encoding/json"
	"fmt"

	"github.com/mnemon-dev/mnemon/internal/memory/search"
	"github.com/spf13/cobra"
)

func newTriageCmd() *cobra.Command {
	var opts search.TriageOptions
	cmd := &cobra.Command{
		Use:   "triage --used ID --skipped ID ID [ID...]",
		Short: "Suggest which recalled insights to include from labeled examples",
		Long: `Compare candidate IDs with examples you used or deliberately skipped
for the same task. Use full, distinct IDs from one store embedded with the
same model and settings. Each side needs at least one example.

This experimental step uses stored vectors only. It returns include, skip or
abstain in input order, without recording access or changing recall rankings.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.Validate(args); err != nil {
				return err
			}
			db, err := openDB()
			if err != nil {
				return fmt.Errorf("open database: %w", err)
			}
			defer db.Close()
			results, err := search.Triage(db, args, opts)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Results []search.TriageResult `json:"results"`
			}{results})
		},
	}
	cmd.Flags().StringArrayVar(&opts.Used, "used", nil, "ID of a useful example (repeatable)")
	cmd.Flags().StringArrayVar(&opts.Skipped, "skipped", nil, "ID of a rejected example (repeatable)")
	cmd.Flags().Float64Var(&opts.MinSimilarity, "min-similarity", 0.85, "minimum cosine similarity to the winning example")
	cmd.Flags().Float64Var(&opts.MinMargin, "min-margin", 0.05, "minimum gap between the two similarities (ties always abstain)")
	return cmd
}

func init() {
	rootCmd.AddCommand(newTriageCmd())
}
