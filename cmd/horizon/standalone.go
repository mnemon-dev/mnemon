package horizon

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

// NewStandalone builds the standalone `mnemon-horizon` root command tree.
func NewStandalone(buildVersion string) *cobra.Command {
	root := newCommandWithHooks(buildVersion, defaultProcessHooks())
	root.Use = "mnemon-horizon"
	root.Aliases = nil
	root.SetVersionTemplate("mnemon-horizon version {{.Version}}\n")
	return root
}

// ExecuteStandalone runs one standalone `mnemon-horizon` command.
func ExecuteStandalone(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, buildVersion string) int {
	if ctx == nil || stdin == nil || stdout == nil || stderr == nil {
		return 1
	}
	root := NewStandalone(buildVersion)
	root.SilenceErrors = true
	root.SilenceUsage = true
	root.SetArgs(args)
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)
	if _, err := root.ExecuteContextC(ctx); err != nil {
		if err.Error() != "" {
			_, _ = fmt.Fprintln(stderr, err)
		}
		return 1
	}
	return 0
}
