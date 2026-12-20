// Package horizon provides the standalone CLI (`mnemon-horizon`) for the
// converged Mnemon Horizon v2 Memory Kernel (4 native primitives + runtime).
package horizon

import (
	"github.com/spf13/cobra"
)

// New builds a fresh, isolated `horizon` (`hz`) command tree.
func New(buildVersion string) *cobra.Command {
	return newCommandWithHooks(buildVersion, defaultProcessHooks())
}

func newCommandWithHooks(buildVersion string, hooks processHooks) *cobra.Command {
	if buildVersion == "" {
		buildVersion = "dev"
	}
	root := &cobra.Command{
		Use:     "horizon",
		Aliases: []string{"hz"},
		Short:   "Serve and operate the Mnemon Horizon Memory Kernel",
		Long:    "Mnemon Horizon provides the 4 converged native memory primitives (write, consolidate, search, resolve), SSE events, operations, and read-only hz_* projections.",
		Version: buildVersion,
	}
	root.SetVersionTemplate("mnemon horizon version {{.Version}}\n")

	root.AddCommand(
		newProductServeCommand(buildVersion, hooks),
		newWriteCommand(),
		newConsolidateCommand(),
		newSearchCommand(),
		newResolveCommand(),
		newOpCommand(),
		newAdminCommand(),
		newStorageCommand(),
	)
	return root
}
