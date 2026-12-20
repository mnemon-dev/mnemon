package horizon

import (
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/mnemon-dev/mnemon/internal/horizon/workspace"
	"github.com/spf13/cobra"
)

func newStorageCommand() *cobra.Command {
	group := &cobra.Command{
		Use:   "storage",
		Short: "Offline lossless migration and verification for unified horizon.db tenant stores",
	}
	addDataDirFlags := func(cmd *cobra.Command) {
		cmd.Flags().String("data-dir", "", "Absolute directory holding Horizon user stores (required)")
		cmd.Flags().String("data-root", "", "Alias for --data-dir")
	}
	resolveDataDir := func(cmd *cobra.Command) (string, error) {
		dir, _ := cmd.Flags().GetString("data-dir")
		if dir == "" {
			dir, _ = cmd.Flags().GetString("data-root")
		}
		if !filepath.IsAbs(dir) {
			return "", errors.New("storage command requires an absolute --data-dir (or --data-root)")
		}
		return filepath.Clean(dir), nil
	}

	verifyCmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify tenant storage integrity and parity across horizon.db / 3-DB stores (0 model calls)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := resolveDataDir(cmd)
			if err != nil {
				return err
			}
			report, err := workspace.VerifyStorage(cmd.Context(), root)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		},
	}
	addDataDirFlags(verifyCmd)

	migrateCmd := &cobra.Command{
		Use:   "migrate",
		Short: "Migrate legacy 3-DB tenant stores to unified single-file WAL horizon.db (0 model calls)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := resolveDataDir(cmd)
			if err != nil {
				return err
			}
			lock, err := lockDataRoot(root, "horizon storage migrate")
			if err != nil {
				return err
			}
			defer lock.Unlock()
			report, err := workspace.MigrateStorage(cmd.Context(), root)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		},
	}
	addDataDirFlags(migrateCmd)

	group.AddCommand(verifyCmd, migrateCmd)
	return group
}
