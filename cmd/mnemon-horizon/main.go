package main

import (
	"context"
	"os"
	"runtime/debug"

	"github.com/mnemon-dev/mnemon/cmd/horizon"
)

var version = "dev"

func main() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(40)
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(48 << 20)
	}
	exitCode := horizon.ExecuteStandalone(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr, version)
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}
