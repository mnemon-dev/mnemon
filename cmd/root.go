// Package cmd composes the classic Mnemon memory CLI command.
package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/mnemon-dev/mnemon/cmd/memory"
	"github.com/spf13/cobra"
)

var version = "dev"

// Execute runs one classic Mnemon Memory command.
func Execute(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if ctx == nil || stdin == nil || stdout == nil || stderr == nil {
		return 1
	}
	root := productRoot()
	quietProductRequest := false
	command, _, findErr := root.Find(args)
	if findErr == nil {
		quietProductRequest = belongsToQuietProductCommand(command)
		if quietProductRequest {
			root.SilenceErrors = true
		}
	}
	root.SilenceUsage = true
	root.SetArgs(args)
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)
	executed, err := root.ExecuteContextC(ctx)
	if err == nil {
		return 0
	}
	if findErr == nil && !quietProductRequest && executed != nil {
		_, _ = fmt.Fprintln(stderr, executed.UsageString())
	}
	if err.Error() != "" {
		_, _ = fmt.Fprintln(stderr, err)
	}
	return 1
}

var quietProductCommands = []string{"update"}

func belongsToQuietProductCommand(command *cobra.Command) bool {
	for _, name := range quietProductCommands {
		if belongsToCommand(command, name) {
			return true
		}
	}
	return false
}

func belongsToCommand(command *cobra.Command, name string) bool {
	for current := command; current != nil; current = current.Parent() {
		if current.Name() == name {
			return true
		}
	}
	return false
}

func productRoot() *cobra.Command {
	root := memory.New(version)
	root.Short = "Persistent memory for LLM agents"
	root.Long = "Mnemon gives LLM agents persistent local memory and graph recall."
	root.SilenceErrors = false
	root.SilenceUsage = false
	for _, child := range root.Commands() {
		if child.Name() == "update" {
			root.RemoveCommand(child)
		}
	}
	root.AddCommand(updateCommand())
	return root
}
