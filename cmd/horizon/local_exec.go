package horizon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/mnemon-dev/mnemon/internal/horizon/api"
	"github.com/mnemon-dev/mnemon/internal/horizon/workspace"
	"github.com/spf13/cobra"
)

const EnvHorizonURL = "MNEMON_HORIZON_URL"

type inMemoryResponseRecorder struct {
	header    http.Header
	body      bytes.Buffer
	status    int
	wroteHead bool
}

func newInMemoryResponseRecorder() *inMemoryResponseRecorder {
	return &inMemoryResponseRecorder{
		header: make(http.Header),
		status: http.StatusOK,
	}
}

func (r *inMemoryResponseRecorder) Header() http.Header {
	return r.header
}

func (r *inMemoryResponseRecorder) WriteHeader(code int) {
	if !r.wroteHead {
		r.status = code
		r.wroteHead = true
	}
}

func (r *inMemoryResponseRecorder) Write(p []byte) (int, error) {
	if !r.wroteHead {
		r.WriteHeader(http.StatusOK)
	}
	return r.body.Write(p)
}

func flagChanged(cmd *cobra.Command, name string) bool {
	if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
		return true
	}
	if f := cmd.InheritedFlags().Lookup(name); f != nil && f.Changed {
		return true
	}
	return false
}

func boolFlag(cmd *cobra.Command, name string) bool {
	if f := cmd.Flags().Lookup(name); f != nil {
		v, _ := cmd.Flags().GetBool(name)
		return v
	}
	v, _ := cmd.InheritedFlags().GetBool(name)
	return v
}

func resolveClientDataRoot(cmd *cobra.Command) (string, error) {
	if explicit := strings.TrimSpace(stringFlag(cmd, "data-root")); explicit != "" {
		return filepath.Abs(explicit)
	}
	return workspace.DefaultDataRoot()
}

func probeLocalServe(ctx context.Context, baseURL string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/health", nil)
	if err != nil {
		return false
	}
	client := &http.Client{Timeout: 80 * time.Millisecond}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func resolveTargetMode(ctx context.Context, cmd *cobra.Command, tokenEnvFlag string) (useLocal bool, absDataRoot string, baseURL string, err error) {
	baseURL = strings.TrimSpace(stringFlag(cmd, "url"))
	localFlag := boolFlag(cmd, "local")
	urlChanged := flagChanged(cmd, "url")
	if localFlag && urlChanged {
		return false, "", "", errors.New("cannot combine --local with explicit --url")
	}

	localExplicit := localFlag || flagChanged(cmd, "data-root") || flagChanged(cmd, "memory-config")
	if tokenEnvFlag == "admin-token-env" {
		if localExplicit {
			dr, dErr := resolveClientDataRoot(cmd)
			return true, dr, "", dErr
		}
		return false, "", baseURL, nil
	}

	if localExplicit {
		dr, dErr := resolveClientDataRoot(cmd)
		return true, dr, "", dErr
	}
	if urlChanged {
		return false, "", baseURL, nil
	}
	if envURL := strings.TrimSpace(os.Getenv(EnvHorizonURL)); envURL != "" {
		return false, "", envURL, nil
	}

	// Default zero-ceremony behavior:
	// If a local 'serve' daemon is reachable AND caller holds its API key, talk to it so
	// warm caches and SSE subscribers stay live; otherwise execute directly in-process against horizon.db!
	envName := stringFlag(cmd, tokenEnvFlag)
	if envName != "" && strings.TrimSpace(os.Getenv(envName)) != "" && probeLocalServe(ctx, baseURL) {
		return false, "", baseURL, nil
	}
	dr, dErr := resolveClientDataRoot(cmd)
	if dErr != nil {
		return false, "", "", dErr
	}
	return true, dr, "", nil
}

func effectiveTargetJournalURL(useLocal bool, absDataRoot, baseURL string) string {
	if useLocal {
		return "local://" + filepath.Clean(absDataRoot)
	}
	return strings.TrimRight(strings.TrimSpace(baseURL), "/")
}

func randomEphemeralHex(bytesLen int) string {
	buf := make([]byte, bytesLen)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func isReadOnlyLocalRoute(method, route string) bool {
	if method == http.MethodGet {
		return true
	}
	if method != http.MethodPost {
		return false
	}
	switch route {
	case "/v1/operations/get", "/v1/resolve":
		return true
	default:
		return false
	}
}

func executeInProcessHorizon(
	ctx context.Context,
	cmd *cobra.Command,
	absDataRoot string,
	method, route string,
	bodyReader io.Reader,
	hasBody bool,
	tokenEnvFlag string,
) ([]byte, error) {
	readOnly := isReadOnlyLocalRoute(method, route)
	disableRecovery := true

	if readOnly {
		if st, sErr := os.Stat(absDataRoot); sErr == nil && st.IsDir() {
			lock := flock.New(filepath.Join(absDataRoot, dataRootLockName))
			if locked, lErr := lock.TryLock(); lErr == nil && locked {
				defer func() { _ = lock.Unlock() }()
				disableRecovery = false
			}
		}
	} else {
		if err := os.MkdirAll(absDataRoot, 0o700); err != nil {
			return nil, err
		}
		lock := flock.New(filepath.Join(absDataRoot, dataRootLockName))
		lockCtx, cancelLock := context.WithTimeout(ctx, 2*time.Second)
		locked, lErr := lock.TryLockContext(lockCtx, 25*time.Millisecond)
		cancelLock()
		if lErr != nil || !locked {
			return nil, fmt.Errorf("data root %s is owned by a running mnemon-horizon serve (%s); omit --local or pass --url to route writes through the active server", absDataRoot, lock.Path())
		}
		defer func() { _ = lock.Unlock() }()
		disableRecovery = false
	}

	memCfgPath := stringFlag(cmd, "memory-config")
	memCfg, err := workspace.ResolveMemoryConfig(memCfgPath, absDataRoot, true)
	if err != nil {
		return nil, err
	}

	ephemeralAuth := "inproc-auth-" + randomEphemeralHex(20)
	ephemeralAdmin := ""
	if strings.HasPrefix(route, "/v1/admin") {
		ephemeralAdmin = "inproc-admin-" + randomEphemeralHex(24)
	}

	srv, err := api.NewServer(workspace.ServerConfig{
		DataRoot:        absDataRoot,
		MemoryConfig:    memCfg,
		AuthKey:         ephemeralAuth,
		AdminToken:      ephemeralAdmin,
		Consolidation:   workspace.ConsolidationOff,
		MaxOpenStores:   4,
		SearchTimeout:   10 * time.Minute,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		RuntimeMode:     "full",
		DisableRecovery: disableRecovery,
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.CloseWithin(closeCtx)
		cancel()
	}()

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, "http://inprocess.local"+route, bodyReader)
	if err != nil {
		return nil, err
	}
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}

	bearer := ephemeralAuth
	if ephemeralAdmin != "" {
		bearer = ephemeralAdmin
	} else if envName := stringFlag(cmd, tokenEnvFlag); envName != "" {
		if envTok := strings.TrimSpace(os.Getenv(envName)); strings.HasPrefix(envTok, "hz_u1_") {
			bearer = envTok
		}
	}
	req.Header.Set("Authorization", "Bearer "+bearer)

	rec := newInMemoryResponseRecorder()
	srv.Handler().ServeHTTP(rec, req)
	respBody := rec.body.Bytes()
	if rec.status >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", rec.status, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}
