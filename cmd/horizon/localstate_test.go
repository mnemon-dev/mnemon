package horizon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestUnit3CLIServeModeFlagsAndNewCommands(t *testing.T) {
	cmd := New("v2.0.0-test")
	for _, path := range [][]string{
		{"write"},
		{"consolidate"},
		{"search"},
		{"resolve"},
		{"op", "last"},
		{"op", "get"},
	} {
		found, _, err := cmd.Find(path)
		if err != nil || found == nil || found == cmd {
			t.Fatalf("subcommand %v missing: %v", path, err)
		}
	}

	dataRoot := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "mem.json")
	cfgJSON := `{"version":1,"strategy":"simple","mode":"full","planner":{"kind":"local","model":"local","baseUrl":"http://127.0.0.1:9"},"judge":{"kind":"local","model":"local","baseUrl":"http://127.0.0.1:9"}}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_LITE_FLAG_KEY", "unit3-flag-key-0123456789")

	for _, badArgs := range [][]string{
		{"serve", "--lite", "--mode", "full", "--data-root", dataRoot, "--memory-config", cfgPath, "--auth-key-env", "TEST_LITE_FLAG_KEY"},
		{"serve", "--mode", "invalid-mode", "--data-root", dataRoot, "--memory-config", cfgPath, "--auth-key-env", "TEST_LITE_FLAG_KEY"},
		{"serve", "--mode", "lite", "--data-root", dataRoot, "--memory-config", cfgPath, "--auth-key-env", "TEST_LITE_FLAG_KEY"},
	} {
		root := New("v2.0.0-test")
		root.SetArgs(badArgs)
		root.SetOut(&bytes.Buffer{})
		root.SetErr(&bytes.Buffer{})
		if err := root.Execute(); err == nil {
			t.Fatalf("expected error for args %v, got nil", badArgs)
		}
	}
}

func TestUnit3CLILocalJournalRecovery(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("MNEMON_HORIZON_STATE_DIR", stateDir)
	t.Setenv("TEST_CLI_SECRET", "super-secret-bearer-token-999")

	const rawDocText = "TOP_SECRET_RAW_PAYLOAD_MUST_NOT_BE_IN_JOURNAL"
	var mu sync.Mutex
	var recordedOpID string
	dropResponseAfterCommit := false
	committedServerReceipts := map[string]map[string]any{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/write":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			opID, _ := body["opId"].(string)
			if opID == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			recordedOpID = opID
			committedServerReceipts[opID] = map[string]any{
				"opId":           opID,
				"targetKind":     "write",
				"targetId":       "cli-notes",
				"state":          "succeeded",
				"resultVersion":  "rev-42",
				"writeReceiptId": "wrcpt_simulated",
			}
			drop := dropResponseAfterCommit
			mu.Unlock()
			if drop {
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"opId": opID, "sourceId": "cli-notes"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/operations/"):
			opID := strings.TrimPrefix(r.URL.Path, "/v1/operations/")
			mu.Lock()
			rec, ok := committedServerReceipts[opID]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(rec)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mu.Lock()
	dropResponseAfterCommit = true
	mu.Unlock()
	cmdWrite := New("test")
	cmdWrite.SetOut(&bytes.Buffer{})
	cmdWrite.SetErr(&bytes.Buffer{})
	cmdWrite.SetArgs([]string{
		"write", rawDocText,
		"--url", srv.URL,
		"--auth-key-env", "TEST_CLI_SECRET",
		"--user-id", "u-cli",
		"--source", "cli-notes",
	})
	if err := cmdWrite.Execute(); err == nil {
		t.Fatal("expected TCP drop error from dropped response")
	}
	mu.Lock()
	gotOpID := recordedOpID
	mu.Unlock()
	if gotOpID == "" {
		t.Fatal("expected write to send auto-generated opId")
	}

	jPath := filepath.Join(stateDir, opsJournalFileName)
	jInfo, err := os.Stat(jPath)
	if err != nil {
		t.Fatalf("stat %s: %v", jPath, err)
	}
	if !jInfo.Mode().IsRegular() {
		t.Fatalf("unexpected journal type: %v", jInfo.Mode())
	}
	// Windows exposes the read-only attribute through FileMode, not POSIX permissions.
	if runtime.GOOS != "windows" && jInfo.Mode().Perm() != 0o600 {
		t.Fatalf("journal permissions = %v, want 0600", jInfo.Mode().Perm())
	}
	jBytes, _ := os.ReadFile(jPath)
	jStr := string(jBytes)
	if !strings.Contains(jStr, gotOpID) {
		t.Fatalf("journal missing opId %s: %s", gotOpID, jStr)
	}
	if strings.Contains(jStr, "super-secret-bearer-token-999") || strings.Contains(jStr, rawDocText) {
		t.Fatalf("journal must NOT leak credentials or raw text: %s", jStr)
	}

	cmdLast := New("test")
	var lastOut bytes.Buffer
	cmdLast.SetOut(&lastOut)
	cmdLast.SetArgs([]string{
		"op", "last",
		"--url", srv.URL,
		"--auth-key-env", "TEST_CLI_SECRET",
		"--user-id", "u-cli",
		"--action", "write",
	})
	if err := cmdLast.Execute(); err != nil {
		t.Fatalf("hz op last failed: %v", err)
	}
	if !strings.Contains(lastOut.String(), gotOpID) || !strings.Contains(lastOut.String(), "wrcpt_simulated") {
		t.Fatalf("expected op last to recover server receipt %s, got: %s", gotOpID, lastOut.String())
	}
}
