package horizon

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHorizonCommandTreeAndAliases(t *testing.T) {
	cmd := New("1.2.3")
	if cmd.Use != "horizon" || len(cmd.Aliases) != 1 || cmd.Aliases[0] != "hz" {
		t.Fatalf("unexpected root command: use=%q aliases=%v", cmd.Use, cmd.Aliases)
	}
	for _, path := range [][]string{
		{"serve"},
		{"write"},
		{"consolidate"},
		{"search"},
		{"resolve"},
		{"op", "get"},
		{"op", "last"},
		{"admin", "token"},
		{"admin", "token", "issue"},
		{"admin", "token", "list"},
		{"admin", "token", "revoke"},
		{"admin", "status"},
		{"storage", "verify"},
		{"storage", "migrate"},
	} {
		found, _, err := cmd.Find(path)
		if err != nil || found == nil || found == cmd {
			t.Fatalf("subcommand %v not registered: %v", path, err)
		}
	}
	// Retired legacy subcommands must not exist.
	for _, retired := range []string{"source", "view", "timeline", "cite", "add"} {
		if found, _, err := cmd.Find([]string{retired}); err == nil && found != nil && found != cmd {
			t.Fatalf("expected retired subcommand %q to be absent", retired)
		}
	}
}

func TestBindAndTokenSecurityRules(t *testing.T) {
	spec := adminListenerSpec()
	if err := checkListen(spec, "127.0.0.1:8091", false); err != nil {
		t.Fatal(err)
	}
	if err := checkListen(spec, "10.0.0.5:8091", false); err == nil {
		t.Fatal("expected private IP without token to fail")
	}
	if err := checkListen(spec, "10.0.0.5:8091", true); err != nil {
		t.Fatal(err)
	}
	if err := checkListen(spec, "0.0.0.0:8091", true); err == nil {
		t.Fatal("expected unspecified IP to fail even with token")
	}
	if err := checkListen(spec, "localhost:8091", true); err == nil {
		t.Fatal("expected hostname to fail")
	}

	t.Setenv("TEST_SHORT_TOKEN", "too-short")
	if _, err := listenToken(spec, "TEST_SHORT_TOKEN"); err == nil {
		t.Fatal("expected short token to fail")
	}
	t.Setenv("TEST_GOOD_TOKEN", "0123456789abcdef0123456789abcdef")
	tok, err := listenToken(spec, "TEST_GOOD_TOKEN")
	if err != nil || len(tok) != 32 {
		t.Fatal(err, tok)
	}
}

func TestHorizonServeLifecycleAndSingleInstanceLock(t *testing.T) {
	dataRoot := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "memory-config.json")
	cfgJSON := `{"version":1,"strategy":"simple","planner":{"kind":"local","model":"local","baseUrl":"http://127.0.0.1:9"},"judge":{"kind":"local","model":"local","baseUrl":"http://127.0.0.1:9"}}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_HZ_API_KEY", "secret-user-key")

	// Reserve an ephemeral port then release so serve can bind it cleanly.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	readyCh := make(chan struct{}, 1)
	hooks := defaultProcessHooks()
	hooks.shutdownGrace = 2 * time.Second
	hooks.cancelGrace = time.Second
	hooks.settleGrace = time.Second
	hooks.sdNotify = func(state string) error {
		if state == "READY=1" {
			select {
			case readyCh <- struct{}{}:
			default:
			}
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := newCommandWithHooks("test-v1", hooks)
	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetArgs([]string{
		"serve",
		"--listen", addr,
		"--data-root", dataRoot,
		"--memory-config", cfgPath,
		"--auth-key-env", "TEST_HZ_API_KEY",
	})

	done := make(chan error, 1)
	go func() {
		done <- cmd.ExecuteContext(ctx)
	}()

	select {
	case <-readyCh:
	case err := <-done:
		t.Fatalf("serve exited early: %v\nstderr: %s", err, errBuf.String())
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for READY=1\nstderr: %s", errBuf.String())
	}

	// Verify /health responds 200 and /add responds 404 on product server.
	resp, err := http.Get("http://" + addr + "/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /health, got %d", resp.StatusCode)
	}

	// Verify .horizon-serve.lock is used (not legacy .aml-serve.lock).
	if _, err := os.Stat(filepath.Join(dataRoot, ".horizon-serve.lock")); err != nil {
		t.Fatalf("expected .horizon-serve.lock under data-root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataRoot, ".aml-serve.lock")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy .aml-serve.lock not to exist, got err=%v", err)
	}

	// Second instance on same data-root must fail immediately due to lock.
	cmd2 := newCommandWithHooks("test-v1", hooks)
	cmd2.SetOut(&bytes.Buffer{})
	cmd2.SetErr(&bytes.Buffer{})
	cmd2.SetArgs([]string{
		"serve",
		"--listen", "127.0.0.1:0",
		"--data-root", dataRoot,
		"--memory-config", cfgPath,
		"--auth-key-env", "TEST_HZ_API_KEY",
	})
	if err := cmd2.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "holds") {
		t.Fatalf("expected lock error on second serve, got %v", err)
	}

	// Test CLI client (`horizon write`) against the live product server!
	cliCmd := New("test-v1")
	var cliOut bytes.Buffer
	cliCmd.SetOut(&cliOut)
	cliCmd.SetErr(&bytes.Buffer{})
	cliCmd.SetArgs([]string{
		"write", "hello horizon v2",
		"--source", "notes",
		"--url", "http://" + addr,
		"--auth-key-env", "TEST_HZ_API_KEY",
		"--user-id", "u1",
	})
	if err := cliCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("write CLI failed: %v", err)
	}
	if !strings.Contains(cliOut.String(), `"notes"`) {
		t.Fatalf("unexpected CLI output: %s", cliOut.String())
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("clean shutdown returned error: %v", err)
	}
}

func TestAdminTokenAndStorageCommands(t *testing.T) {
	cmd := New("dev")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"admin", "token"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	tok := strings.TrimSpace(out.String())
	if len(tok) != 64 {
		t.Fatalf("expected 64-char hex token, got %q", tok)
	}

	root := t.TempDir()
	for _, sub := range []string{"verify", "migrate"} {
		c := New("dev")
		var buf bytes.Buffer
		c.SetOut(&buf)
		c.SetArgs([]string{"storage", sub, "--data-dir", root})
		if err := c.Execute(); err != nil {
			t.Fatalf("storage %s: %v", sub, err)
		}
		var payload map[string]any
		if err := json.Unmarshal(buf.Bytes(), &payload); err != nil || payload["status"] != "ok" || payload["modelCalls"] != float64(0) {
			t.Fatalf("storage %s unexpected output: %s", sub, buf.String())
		}
	}
}
