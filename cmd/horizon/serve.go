package horizon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/coreos/go-systemd/v22/daemon"
	"github.com/mnemon-dev/mnemon/internal/horizon/api"
	"github.com/mnemon-dev/mnemon/internal/horizon/workspace"
	"github.com/spf13/cobra"
)

type tokenListener struct {
	listen, port, tokenEnv, token, exposes string
}

func adminListenerSpec() tokenListener {
	return tokenListener{
		listen:   "--admin-listen",
		port:     "8091",
		tokenEnv: "--admin-token-env",
		token:    "admin token",
		exposes:  "profile the process and read its state",
	}
}

type serveOptions struct {
	name                                                           string
	listen, adminListen, dataRoot, memoryConfig, keyEnv, logFormat string
	adminToken, logDir                                             string
	mode                                                           string
	modeExplicit                                                   bool
	consolidation                                                  workspace.ConsolidationMode
	workers, maxOpenStores, maxAdds, maxSearches                   int
	searchTimeout                                                  time.Duration
	optionalAuthKey                                                bool
	exitOnStdinEOF                                                 bool
}

func addServeFlags(cmd *cobra.Command, defaultKeyEnv string) {
	flags := cmd.Flags()
	flags.String("listen", "127.0.0.1:8090", "TCP address to listen on")
	flags.String("data-root", "", "Directory holding per-user stores (default $MNEMON_HORIZON_DATA_ROOT or ~/.local/share/mnemon-horizon)")
	flags.String("memory-config", "", "Optional path to memory-config.json (defaults to ~/.config/mnemon-horizon/memory-config.json, env auto-wire, or model-free mode)")
	flags.String("auth-key-env", defaultKeyEnv, "Environment variable holding the API key clients must send")
	flags.String("consolidate", "off", "When to consolidate: off, on-add, or background")
	flags.Int("consolidation-workers", 4, "Users --consolidate background folds at once")
	flags.String("admin-listen", "", "IP address and port of the admin listener (loopback, or private with --admin-token-env)")
	flags.String("admin-token-env", "", "Environment variable holding the admin bearer token (>=32 bytes)")
	flags.Int("max-concurrent-adds", 0, "Most writes served at once, 0 for no limit")
	flags.Int("max-concurrent-searches", 0, "Most searches served at once, 0 for no limit")
	flags.String("log-format", "text", "Log format: text or json")
	flags.Int("max-open-stores", 64, "Most user stores kept open at once")
	flags.Duration("search-timeout", 10*time.Minute, "Longest memory read before timeout/fallback (5s to 60m)")
	flags.String("log-dir", "", "Absolute directory of hourly log files, outside the data root")
	flags.Bool("optional-auth-key", false, "Allow running without a user API key when --admin-token-env is configured")
	flags.String("mode", "", "Runtime mode: full (default) or lite")
	flags.Bool("lite", false, "Shorthand for --mode lite")
	flags.Bool("exit-on-stdin-eof", false, "Shut down cleanly when stdin closes (for managed parent supervision)")
}

func newProductServeCommand(buildVersion string, hooks processHooks) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the Mnemon Horizon Memory Engine HTTP API (/v1/sources/*, /v1/views/*, /v1/workspace/*, /v1/events)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServe(cmd, "mnemon-horizon serve", buildVersion, hooks)
		},
	}
	addServeFlags(cmd, "HORIZON_API_KEY")
	return cmd
}

func parseServeFlags(cmd *cobra.Command, name string) (serveOptions, error) {
	flags := cmd.Flags()
	o := serveOptions{name: name}
	o.listen, _ = flags.GetString("listen")
	o.adminListen, _ = flags.GetString("admin-listen")
	o.dataRoot, _ = flags.GetString("data-root")
	o.memoryConfig, _ = flags.GetString("memory-config")
	o.keyEnv, _ = flags.GetString("auth-key-env")
	o.logFormat, _ = flags.GetString("log-format")
	o.workers, _ = flags.GetInt("consolidation-workers")
	o.maxOpenStores, _ = flags.GetInt("max-open-stores")
	o.maxAdds, _ = flags.GetInt("max-concurrent-adds")
	o.maxSearches, _ = flags.GetInt("max-concurrent-searches")
	o.searchTimeout, _ = flags.GetDuration("search-timeout")
	o.logDir, _ = flags.GetString("log-dir")
	o.optionalAuthKey, _ = flags.GetBool("optional-auth-key")
	o.exitOnStdinEOF, _ = flags.GetBool("exit-on-stdin-eof")

	modeVal, _ := flags.GetString("mode")
	modeChanged := flags.Changed("mode")
	liteFlag, _ := flags.GetBool("lite")
	liteChanged := flags.Changed("lite")
	modeVal = strings.TrimSpace(modeVal)
	if modeVal != "" && modeVal != "full" && modeVal != "lite" {
		return o, fmt.Errorf("--mode must be full or lite, not %q", modeVal)
	}
	if liteFlag && modeVal == "full" {
		return o, errors.New("contradictory flags: cannot set both --lite and --mode full")
	}
	if liteChanged && !liteFlag && modeVal == "lite" {
		return o, errors.New("contradictory flags: cannot set --lite=false with --mode lite")
	}
	if liteFlag {
		o.mode = "lite"
		o.modeExplicit = true
	} else if modeChanged {
		o.mode = modeVal
		o.modeExplicit = true
	}

	var err error
	if strings.TrimSpace(o.dataRoot) == "" {
		if o.dataRoot, err = workspace.DefaultDataRoot(); err != nil {
			return o, err
		}
	} else if !filepath.IsAbs(o.dataRoot) {
		if o.dataRoot, err = filepath.Abs(o.dataRoot); err != nil {
			return o, err
		}
	}
	if o.consolidation, err = parseConsolidation(cmd); err != nil {
		return o, err
	}
	switch {
	case o.maxOpenStores < 1:
		return o, errors.New("--max-open-stores must be at least 1")
	case o.searchTimeout < 5*time.Second || o.searchTimeout > 60*time.Minute:
		return o, errors.New("--search-timeout must be between 5s and 60m")
	case o.keyEnv == "" && !o.optionalAuthKey:
		return o, errors.New("--auth-key-env must name an environment variable")
	case o.workers < 1:
		return o, errors.New("--consolidation-workers must be at least 1")
	case o.maxAdds < 0:
		return o, errors.New("--max-concurrent-adds must not be negative")
	case o.maxSearches < 0:
		return o, errors.New("--max-concurrent-searches must not be negative")
	case o.logFormat != "text" && o.logFormat != "json":
		return o, fmt.Errorf("--log-format must be text or json, not %q", o.logFormat)
	case o.logDir != "" && !filepath.IsAbs(o.logDir):
		return o, errors.New("--log-dir must be an absolute path")
	}
	tokenEnv, _ := flags.GetString("admin-token-env")
	if tokenEnv != "" && tokenEnv == o.keyEnv {
		return o, fmt.Errorf("--admin-token-env names $%s, which --auth-key-env names too: the admin token and the API key must be two secrets, in two variables", tokenEnv)
	}
	if o.adminToken, err = listenToken(adminListenerSpec(), tokenEnv); err != nil {
		return o, err
	}
	if err := checkListen(adminListenerSpec(), o.adminListen, o.adminToken != ""); err != nil {
		return o, err
	}
	return o, nil
}

func listenToken(l tokenListener, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	token := os.Getenv(name)
	switch {
	case token == "":
		return "", fmt.Errorf("%s names $%s, which is unset or empty: it must hold the %s, %d bytes at least", l.tokenEnv, name, l.token, workspace.MinAdminTokenLength)
	case len(token) < workspace.MinAdminTokenLength:
		return "", fmt.Errorf("%s names $%s, which holds fewer than %d bytes: the %s must hold %d bytes at least", l.tokenEnv, name, workspace.MinAdminTokenLength, l.token, workspace.MinAdminTokenLength)
	}
	return token, nil
}

func parseConsolidation(cmd *cobra.Command) (workspace.ConsolidationMode, error) {
	switch value, _ := cmd.Flags().GetString("consolidate"); value {
	case "off":
		return workspace.ConsolidationOff, nil
	case "on-add":
		return workspace.ConsolidationOnAdd, nil
	case "background":
		return workspace.ConsolidationBackground, nil
	default:
		return "", fmt.Errorf("--consolidate must be off, on-add or background, not %q", value)
	}
}

func checkListen(l tokenListener, addr string, tokenSet bool) error {
	if addr == "" {
		return nil
	}
	ip, ok := adminIP(addr)
	if !ok {
		return fmt.Errorf("%s must be an IP address and a port, such as 127.0.0.1:%s or 10.0.0.5:%s; a host name is not accepted, not %q", l.listen, l.port, l.port, addr)
	}
	switch {
	case ip.IsLoopback():
		return nil
	case ip.IsPrivate() && tokenSet:
		return nil
	case ip.IsPrivate():
		return fmt.Errorf("%s %q is a private address, which needs %s", l.listen, addr, l.tokenEnv)
	}
	return fmt.Errorf("%s must be a loopback IP address, or a private one with %s; not %q", l.listen, l.tokenEnv, addr)
}

func adminIP(addr string) (netip.Addr, bool) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return netip.Addr{}, false
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return netip.Addr{}, false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}

func horizonLogger(format string, w io.Writer) *slog.Logger {
	if format == "json" {
		return slog.New(slog.NewJSONHandler(w, nil))
	}
	return slog.New(slog.NewTextHandler(w, nil))
}

func runServe(cmd *cobra.Command, name string, buildVersion string, hooks processHooks) error {
	if ro, _ := cmd.InheritedFlags().GetBool("readonly"); ro {
		return fmt.Errorf("%s writes user stores and cannot run with --readonly", name)
	}
	options, err := parseServeFlags(cmd, name)
	if err != nil {
		return err
	}
	key := ""
	if options.keyEnv != "" {
		key = os.Getenv(options.keyEnv)
	}
	if key == "" && !(options.optionalAuthKey && options.adminToken != "") {
		return fmt.Errorf("%s requires a nonempty API key in $%s", name, options.keyEnv)
	}
	config, err := workspace.ResolveMemoryConfig(options.memoryConfig, options.dataRoot, options.consolidation != workspace.ConsolidationBackground)
	if err != nil {
		return err
	}
	resolvedMode := options.mode
	cfgMode := strings.TrimSpace(config.Mode)
	if cfgMode != "" && cfgMode != "full" && cfgMode != "lite" {
		return fmt.Errorf("invalid memory config mode %q (expected full or lite)", cfgMode)
	}
	if options.modeExplicit && cfgMode != "" && resolvedMode != "" && resolvedMode != cfgMode {
		return fmt.Errorf("conflicting runtime mode: flags selected %q while memory config sets %q", resolvedMode, cfgMode)
	}
	if resolvedMode == "" {
		resolvedMode = cfgMode
	}
	if resolvedMode == "" {
		resolvedMode = "full"
	}
	watchdog, err := daemon.SdWatchdogEnabled(false)
	if err != nil {
		return fmt.Errorf("systemd watchdog: %w", err)
	}
	if watchdog > 0 && watchdog < minWatchdogInterval {
		return fmt.Errorf("systemd's watchdog interval %s is below %s: set WatchdogSec to at least %s", watchdog, minWatchdogInterval, minWatchdogInterval)
	}
	log := horizonLogger(options.logFormat, cmd.ErrOrStderr())
	parent := cmd.Context()
	if parent == nil {
		parent = cmd.Root().Context()
	}
	ctx, stopSignals := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	ctx, cancelEOF := context.WithCancel(ctx)
	defer cancelEOF()
	if options.exitOnStdinEOF {
		stdinReader := cmd.InOrStdin()
		go func() {
			_, _ = io.Copy(io.Discard, stdinReader)
			log.Info(fmt.Sprintf("%s: parent stdin closed; shutting down", name))
			cancelEOF()
		}()
	}

	lock, err := lockDataRoot(options.dataRoot, name)
	if err != nil {
		return err
	}
	defer lock.Unlock()

	srv, err := api.NewServer(workspace.ServerConfig{
		DataRoot:              options.dataRoot,
		MemoryConfig:          config,
		AuthKey:               key,
		OptionalAuthKey:       options.optionalAuthKey,
		Consolidation:         options.consolidation,
		ConsolidationWorkers:  options.workers,
		MaxOpenStores:         options.maxOpenStores,
		SearchTimeout:         options.searchTimeout,
		MaxConcurrentAdds:     options.maxAdds,
		MaxConcurrentSearches: options.maxSearches,
		Logger:                log,
		AdminToken:            options.adminToken,
		Version:               buildVersion,
		LogDir:                options.logDir,
		RuntimeMode:           resolvedMode,
	})
	if err != nil {
		return err
	}
	if err := srv.SettleHolds(ctx); err != nil {
		log.Error(fmt.Sprintf("%s: %v; it stays held until a start settles it", name, err))
	}
	process, err := newServerProcess(srv, options, log, watchdog, hooks)
	if err != nil {
		closeCtx, cancel := context.WithTimeout(ctx, hooks.settleGrace)
		_ = srv.CloseWithin(closeCtx)
		cancel()
		return err
	}
	return process.serve(ctx, stopSignals)
}
