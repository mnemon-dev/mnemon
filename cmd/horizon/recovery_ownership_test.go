package horizon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestCrossProcessRecoveryOwnershipAndExitTakeover reproduces and guards against
// the FR11 cross-instance counterexample:
//   1. A running 'mnemon-horizon serve' starts consolidation while a local LLM stub holds the response.
//   2. Querying via HTTP reports state="running".
//   3. Running 'op get --local' (and 'timeline --local') against the SAME data-root
//      observes state="running" WITHOUT clobbering it to "unknown".
//   4. Mutating '--local' commands refuse cleanly while 'serve' holds .horizon-serve.lock.
//   5. Once 'serve' exits and releases .horizon-serve.lock, a subsequent '--local'
//      query legitimately assumes recovery ownership and transitions an interrupted
//      prepared operation to "unknown".
func TestCrossProcessRecoveryOwnershipAndExitTakeover(t *testing.T) {
	var (
		mu        sync.Mutex
		holdCh    = make(chan struct{})
		enteredCh = make(chan struct{}, 4)
	)

	llmStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case enteredCh <- struct{}{}:
		default:
		}
		mu.Lock()
		ch := holdCh
		mu.Unlock()
		select {
		case <-ch:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-stub",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "local-stub",
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": `{"events":[],"facts":[],"directives":[]}`,
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer llmStub.Close()

	dataRoot := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("MNEMON_HORIZON_STATE_DIR", stateDir)
	t.Setenv("MNEMON_HORIZON_LOCAL_BASE_URL", llmStub.URL+"/v1")
	t.Setenv("HORIZON_API_KEY", "ownership-secret-key")

	startServe := func() (addr string, cancel context.CancelFunc, done <-chan error) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr = ln.Addr().String()
		_ = ln.Close()

		readyCh := make(chan struct{}, 1)
		hooks := defaultProcessHooks()
		hooks.shutdownGrace = 300 * time.Millisecond
		hooks.cancelGrace = 200 * time.Millisecond
		hooks.settleGrace = 200 * time.Millisecond
		hooks.sdNotify = func(state string) error {
			if state == "READY=1" {
				select {
				case readyCh <- struct{}{}:
				default:
				}
			}
			return nil
		}

		ctx, cancelFn := context.WithCancel(context.Background())
		serveCmd := newCommandWithHooks("test-ownership", hooks)
		serveCmd.SetOut(io.Discard)
		serveCmd.SetErr(io.Discard)
		serveCmd.SetArgs([]string{
			"serve",
			"--listen", addr,
			"--data-root", dataRoot,
		})
		doneCh := make(chan error, 1)
		go func() {
			doneCh <- serveCmd.ExecuteContext(ctx)
		}()
		select {
		case <-readyCh:
		case err := <-doneCh:
			t.Fatalf("serve exited early: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for serve READY=1")
		}
		return addr, cancelFn, doneCh
	}

	runCLI := func(args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		code := ExecuteStandalone(context.Background(), args, strings.NewReader(""), &stdout, &stderr, "test")
		if code != 0 {
			return stdout.String(), &cliExitErr{code: code, msg: strings.TrimSpace(stderr.String())}
		}
		return stdout.String(), nil
	}

	addr, cancelServe, serveDone := startServe()
	baseURL := "http://" + addr

	// Seed a record into 'notes' via the running serve daemon.
	if out, err := runCLI("write", "杭州周末预算上限 900 元", "--source", "notes", "--url", baseURL); err != nil {
		t.Fatalf("seed write failed: %v (%s)", err, out)
	}

	// Start consolidation asynchronously so it blocks inside llmStub with a prepared step!
	consolidateDone := make(chan error, 1)
	go func() {
		_, err := runCLI("consolidate", "--source", "notes", "--op-id", "op_live_1", "--url", baseURL)
		consolidateDone <- err
	}()

	select {
	case <-enteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for consolidation to enter LLM stub")
	}

	// 1. Live server reports state == "running".
	opHTTP1, err := runCLI("op", "get", "op_live_1", "--url", baseURL)
	if err != nil || !strings.Contains(opHTTP1, `"state":"running"`) && !strings.Contains(opHTTP1, `"state": "running"`) {
		t.Fatalf("expected running on HTTP op get, err=%v out=%s", err, opHTTP1)
	}

	// 2. Concurrent '--local' read-only observer against the SAME dataRoot MUST also see "running" (never "unknown"!).
	opLocal1, err := runCLI("op", "get", "op_live_1", "--local", "--data-root", dataRoot)
	if err != nil || !strings.Contains(opLocal1, `"running"`) {
		t.Fatalf("expected local observer op get to preserve running state, err=%v out=%s", err, opLocal1)
	}

	// 3. Re-query live server while LLM stub STILL holds: MUST still be "running"!
	opHTTP2, err := runCLI("op", "get", "op_live_1", "--url", baseURL)
	if err != nil || !strings.Contains(opHTTP2, `"running"`) {
		t.Fatalf("expected HTTP op get after local observer to remain running, err=%v out=%s", err, opHTTP2)
	}

	// 4. Mutating '--local' command while 'serve' holds .horizon-serve.lock is rejected cleanly.
	if _, rogueErr := runCLI("add", "不应绕过守护进程直接写库", "--source", "notes", "--local", "--data-root", dataRoot); rogueErr == nil {
		t.Fatal("expected mutating --local add to fail while serve holds .horizon-serve.lock")
	}

	// Release LLM stub -> consolidation completes as "succeeded"!
	close(holdCh)
	if cErr := <-consolidateDone; cErr != nil {
		t.Fatalf("consolidation failed after releasing stub: %v", cErr)
	}
	opAfter, err := runCLI("op", "get", "op_live_1", "--url", baseURL)
	if err != nil || !strings.Contains(opAfter, `"succeeded"`) {
		t.Fatalf("expected succeeded after stub release, err=%v out=%s", err, opAfter)
	}

	// 5. Post-exit orphan recovery: hold LLM stub again, start a second consolidation,
	//    then stop 'serve' while the LLM call is in flight; once .horizon-serve.lock is
	//    released, 'op get --local' becomes recovery owner and marks it "unknown"!
	mu.Lock()
	holdCh = make(chan struct{})
	mu.Unlock()
	drainEntered := func() {
		for {
			select {
			case <-enteredCh:
			default:
				return
			}
		}
	}
	drainEntered()

	if _, err := runCLI("write", "第二批待整理的新增事实记录", "--source", "notes", "--url", baseURL); err != nil {
		t.Fatalf("second write failed: %v", err)
	}
	go func() {
		_, _ = runCLI("consolidate", "--source", "notes", "--op-id", "op_orphan_2", "--url", baseURL)
	}()
	select {
	case <-enteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second consolidation to enter LLM stub")
	}

	// Stop 'serve' while op_orphan_2 is mid-flight, then unblock stub cleanup.
	cancelServe()
	_ = <-serveDone
	mu.Lock()
	close(holdCh)
	mu.Unlock()

	opRecovered, err := runCLI("op", "get", "op_orphan_2", "--local", "--data-root", dataRoot)
	if err != nil || !strings.Contains(opRecovered, `"unknown"`) {
		t.Fatalf("expected post-exit local op get to recover orphaned prepared op to unknown, err=%v out=%s", err, opRecovered)
	}
}

type cliExitErr struct {
	code int
	msg  string
}

func (e *cliExitErr) Error() string { return e.msg }
