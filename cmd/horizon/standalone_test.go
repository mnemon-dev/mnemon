package horizon_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/cmd/horizon"
)

func TestExecuteStandaloneHelpAndVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := horizon.ExecuteStandalone(context.Background(), []string{"--version"}, strings.NewReader(""), &stdout, &stderr, "1.0.0")
	if code != 0 || stdout.String() != "mnemon-horizon version 1.0.0\n" || stderr.Len() != 0 {
		t.Fatalf("version: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = horizon.ExecuteStandalone(context.Background(), []string{"--help"}, strings.NewReader(""), &stdout, &stderr, "1.0.0")
	if code != 0 || !strings.Contains(stdout.String(), "mnemon-horizon") || !strings.Contains(stdout.String(), "serve") {
		t.Fatalf("help: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = horizon.ExecuteStandalone(context.Background(), []string{"serve", "--data-root", "relative", "--memory-config", "relative.json"}, strings.NewReader(""), &stdout, &stderr, "1.0.0")
	if code != 1 || stdout.Len() != 0 || strings.Contains(stderr.String(), "Usage:") {
		t.Fatalf("bare error: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}
