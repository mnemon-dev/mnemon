package memory

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"

	"github.com/mnemon-dev/mnemon/internal/memory/setup"
	"github.com/mnemon-dev/mnemon/internal/memory/setup/assets"
	"github.com/mnemon-dev/mnemon/internal/memory/store"
	"github.com/spf13/cobra"
)

var (
	setupTarget string
	setupEject  bool
	setupYes    bool
	setupGlobal bool
)

var validSetupTargets = []string{
	"claude-code",
	"codex",
	"cursor",
	"zcode",
	"minimax-code",
	"trae",
	"qoder",
	"qoderwork",
	"codebuddy",
	"workbuddy",
	"kimi",
	"opencode",
	"openclaw",
	"nanobot",
	"pi",
	"hermes",
	"alma",
	"antigravity",
}

func isValidSetupTarget(target string) bool {
	for _, valid := range validSetupTargets {
		if target == valid {
			return true
		}
	}
	return false
}

func formatValidSetupTargets() string {
	if len(validSetupTargets) <= 1 {
		return strings.Join(validSetupTargets, "")
	}
	return strings.Join(validSetupTargets[:len(validSetupTargets)-1], ", ") + ", or " + validSetupTargets[len(validSetupTargets)-1]
}

var setupCmd = &cobra.Command{
	Use:   "setup",
	Short: "Deploy mnemon into LLM CLI environments",
	Long: `Detect installed LLM CLIs and deploy mnemon integration.

By default, installs to project-local config (.claude/, .codex/, .cursor/, .zcode/, .minimax/, .trae/, .qoder/, .codebuddy/, .workbuddy/, .opencode/, .openclaw/, .nanobot/, .pi/, .agents/).
Use --global to install to user-wide config (~/.claude/, ~/.codex/, ~/.cursor/, ~/.zcode/, ~/.minimax/, ~/.trae/, ~/.qoder/, ~/.codebuddy/, ~/.workbuddy/, ~/.config/opencode/, ~/.openclaw/, ~/.nanobot/workspace/, ~/.pi/agent/, ~/.gemini/config/).
Hermes Agent, QoderWork, Kimi Code, and Alma use native user config at ~/.hermes/, ~/.qoderwork/, ~/.kimi-code/, and ~/.config/alma/.

Supported environments: Claude Code, Codex, Cursor, ZCode, MiniMax Code, Trae, Qoder, QoderWork, CodeBuddy, WorkBuddy, Kimi Code, OpenCode, OpenClaw, Nanobot, Pi, Hermes Agent, Alma, Antigravity.

Examples:
  mnemon setup                              # Interactive: project-local install
  mnemon setup --global                     # Interactive: user-wide install
  mnemon setup --target claude-code         # Non-interactive: Claude Code only
  mnemon setup --target cursor              # Non-interactive: Cursor skill only
  mnemon setup --target zcode --global      # Non-interactive: ZCode skill and user hooks
  mnemon setup --target minimax-code        # Non-interactive: MiniMax Code skill
  mnemon setup --target trae                # Non-interactive: Trae skill and hooks
  mnemon setup --target qoder               # Non-interactive: Qoder skill and hooks
  mnemon setup --target qoderwork           # Non-interactive: QoderWork skill and hooks
  mnemon setup --target codebuddy           # Non-interactive: CodeBuddy skill and hooks
  mnemon setup --target workbuddy           # Non-interactive: WorkBuddy skill and hooks
  mnemon setup --target kimi                # Non-interactive: Kimi Code skill and hooks
  mnemon setup --target opencode            # Non-interactive: OpenCode skill and plugin
  mnemon setup --target hermes              # Non-interactive: Hermes Agent only
  mnemon setup --target alma                # Non-interactive: Alma skill and hook
  mnemon setup --target antigravity         # Non-interactive: Antigravity skill and hooks
  mnemon setup --eject                      # Interactive: remove integrations
  mnemon setup --eject --target claude-code # Non-interactive: remove Claude Code only
  mnemon setup --yes                        # Auto-confirm all prompts`,
	RunE: runSetup,
}

func init() {
	setupCmd.Flags().StringVar(&setupTarget, "target", "", "target environment ("+strings.Join(validSetupTargets, ", ")+")")
	setupCmd.Flags().BoolVar(&setupEject, "eject", false, "remove mnemon integrations")
	setupCmd.Flags().BoolVar(&setupYes, "yes", false, "auto-confirm all prompts (CI-friendly)")
	setupCmd.Flags().BoolVar(&setupGlobal, "global", false, "install to user-wide config instead of project-local config")
	rootCmd.AddCommand(setupCmd)
}

func runSetup(cmd *cobra.Command, args []string) error {
	if setupTarget != "" && !isValidSetupTarget(setupTarget) {
		return fmt.Errorf("invalid target %q (must be %s)", setupTarget, formatValidSetupTargets())
	}

	envs := setup.DetectEnvironments(setupGlobal)

	if setupEject {
		return runEjectFlow(envs)
	}
	return runInstallFlow(envs)
}

func runInstallFlow(envs []setup.Environment) error {
	// Non-interactive with --target: install specific target directly
	if setupTarget != "" {
		for i := range envs {
			if envs[i].Name == setupTarget {
				return installEnv(&envs[i])
			}
		}
		return fmt.Errorf("unknown target %q", setupTarget)
	}

	// Detection display
	fmt.Println("Detecting LLM CLI environments...")
	fmt.Println()

	var detected []setup.Environment
	for _, env := range envs {
		setup.DetectionLine(env.Detected, env.Display, env.Version, env.ConfigDir)
		if env.Detected {
			detected = append(detected, env)
		}
	}

	if len(detected) == 0 {
		fmt.Println("\nNo supported LLM CLI environments detected.")
		fmt.Println("Install Claude Code, Codex, Cursor, ZCode, MiniMax Code, Trae, Qoder, QoderWork, CodeBuddy, WorkBuddy, Kimi Code, OpenCode, OpenClaw, Nanobot, Pi, Hermes Agent, Alma, or Antigravity, then run 'mnemon setup' again.")
		return nil
	}

	// Select environment
	var selected []setup.Environment
	if setupYes {
		selected = detected
	} else if setup.IsInteractive() {
		options := make([]string, len(detected))
		for i, env := range detected {
			options[i] = env.Display
		}
		idx := setup.SelectOne("Select environment", options, 0)
		selected = []setup.Environment{detected[idx]}
	} else {
		selected = detected
	}

	if len(selected) == 0 {
		fmt.Println("\nNo environments selected.")
		return nil
	}

	var errCount int
	for i := range selected {
		if err := installEnv(&selected[i]); err != nil {
			errCount++
		}
	}

	if errCount > 0 {
		return fmt.Errorf("%d error(s) during setup", errCount)
	}
	return nil
}

func installEnv(env *setup.Environment) error {
	var err error
	switch env.Name {
	case "claude-code":
		err = installClaudeCode(env)
	case "codex":
		err = installCodex(env)
	case "cursor":
		err = installCursor(env)
	case "zcode":
		err = installZCode(env)
	case "minimax-code":
		err = installMiniMaxCode(env)
	case "trae":
		err = installTrae(env)
	case "qoder":
		err = installQoder(env)
	case "qoderwork":
		err = installQoderWork(env)
	case "codebuddy":
		err = installCodeBuddy(env)
	case "workbuddy":
		err = installWorkBuddy(env)
	case "kimi":
		err = installKimi(env)
	case "opencode":
		err = installOpenCode(env)
	case "openclaw":
		err = installOpenClaw(env)
	case "nanobot":
		err = installNanobot(env)
	case "pi":
		err = installPi(env)
	case "hermes":
		err = installHermes(env)
	case "alma":
		// Alma's install seeds the MEMORY.md block, which needs a store to read
		// from. Ensure it exists first, then install.
		if err = initDefaultStore(); err != nil {
			return err
		}
		return installAlma(env)
	case "antigravity":
		err = installAntigravity(env)
	}
	if err != nil {
		return err
	}
	return initDefaultStore()
}

// initDefaultStore migrates a legacy DB if present, then ensures the
// default store exists so the data directory is ready to use.
func initDefaultStore() error {
	if err := store.MigrateIfNeeded(dataDir); err != nil {
		fmt.Printf("  Warning: migration failed: %v\n", err)
	}
	if !store.StoreExists(dataDir, store.DefaultStoreName) {
		dir := store.StoreDir(dataDir, store.DefaultStoreName)
		db, err := store.Open(dir)
		if err != nil {
			return fmt.Errorf("init default store: %w", err)
		}
		db.Close()
		fmt.Printf("  Initialized default store at %s\n", dir)
	}
	return nil
}

// ─── Claude Code ────────────────────────────────────────────────────

func installClaudeCode(env *setup.Environment) error {
	configDir := env.ConfigDir

	// Scope selection (only when interactive and --global not explicitly set)
	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".claude"
		globalDir := home + "/.claude"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — this project only (%s/)", localDir),
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
		} else {
			configDir = localDir
		}
	}

	fmt.Printf("\nSetting up Claude Code (%s)...\n", configDir)

	// Phase 1: Skill
	fmt.Println("\n[1/3] Skill")
	if path, err := setup.ClaudeWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	// Phase 2: Prompt files (guide.md + skill.md → PromptDir)
	fmt.Println("\n[2/3] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	if path, err := setup.ClaudeWriteHook(configDir, "prime.sh", assets.ClaudePrimeHook); err != nil {
		setup.StatusError(0, 0, "Hook: prime", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Hook: prime", path)
	}

	// Phase 3: Optional hooks
	fmt.Println("\n[3/3] Optional hooks")
	sel := selectOptionalHooks()

	if sel.Remind {
		if path, err := setup.ClaudeWriteHook(configDir, "user_prompt.sh", assets.ClaudeUserPromptHook); err != nil {
			setup.StatusError(0, 0, "Hook: remind", err)
		} else {
			setup.StatusOK(0, 0, "Hook: remind", path)
		}
	}
	if sel.Nudge {
		if path, err := setup.ClaudeWriteHook(configDir, "stop.sh", assets.ClaudeStopHook); err != nil {
			setup.StatusError(0, 0, "Hook: nudge", err)
		} else {
			setup.StatusOK(0, 0, "Hook: nudge", path)
		}
	}
	if sel.Compact {
		if path, err := setup.ClaudeWriteHook(configDir, "compact.sh", assets.ClaudeCompactHook); err != nil {
			setup.StatusError(0, 0, "Hook: compact", err)
		} else {
			setup.StatusOK(0, 0, "Hook: compact", path)
		}
	}

	// Register hooks
	if path, err := setup.ClaudeRegisterHooks(configDir, sel); err != nil {
		setup.StatusError(0, 0, "Settings", err)
	} else {
		setup.StatusUpdated(0, 0, "Settings", path)
	}

	// Summary
	var hookNames []string
	hookNames = append(hookNames, "prime")
	if sel.Remind {
		hookNames = append(hookNames, "remind")
	}
	if sel.Nudge {
		hookNames = append(hookNames, "nudge")
	}
	if sel.Compact {
		hookNames = append(hookNames, "compact")
	}
	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Hooks   %s\n", strings.Join(hookNames, ", "))
	fmt.Printf("  Prompts %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Start a new Claude Code session to activate.")
	fmt.Printf("Edit %s/guide.md to customize behavior.\n", promptPath)
	fmt.Println("Run 'mnemon setup --eject' to remove.")

	return nil
}

// selectOptionalHooks prompts user for which optional hooks to enable.
func selectOptionalHooks() setup.HookSelection {
	sel := setup.HookSelection{Remind: true, Nudge: true, Compact: false}

	if setupYes || !setup.IsInteractive() {
		return sel
	}

	opts := []string{
		"Remind  — remind agent to recall & remember on each message (recommended)",
		"Nudge   — remind about memory on session end",
		"Compact — save key insights before context compaction",
	}
	defs := []bool{true, true, false}
	choices := setup.SelectMulti("Select hooks to enable", opts, defs)

	sel.Remind = choices[0]
	sel.Nudge = choices[1]
	sel.Compact = choices[2]
	return sel
}

// ─── Codex ──────────────────────────────────────────────────────────

func installCodex(env *setup.Environment) error {
	configDir := env.ConfigDir

	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".codex"
		globalDir := home + "/.codex"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — this project only (%s/)", localDir),
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
		} else {
			configDir = localDir
		}
	}

	fmt.Printf("\nSetting up Codex (%s)...\n", configDir)

	fmt.Println("\n[1/4] Skill")
	if path, err := setup.CodexWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/4] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	fmt.Println("\n[3/4] Hooks")
	if path, err := setup.CodexWriteHook(configDir, "prime.sh", assets.CodexPrimeHook); err != nil {
		setup.StatusError(0, 0, "Hook: prime", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Hook: prime", path)
	}
	if path, err := setup.CodexWriteHook(configDir, "user_prompt.sh", assets.CodexUserPromptHook); err != nil {
		setup.StatusError(0, 0, "Hook: remind", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Hook: remind", path)
	}
	if path, err := setup.CodexWriteHook(configDir, "stop.sh", assets.CodexStopHook); err != nil {
		setup.StatusError(0, 0, "Hook: stop", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Hook: stop", path)
	}

	fmt.Println("\n[4/4] Config")
	if path, err := setup.CodexRegisterHooks(configDir); err != nil {
		setup.StatusError(0, 0, "Hooks config", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Hooks config", path)
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill   %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Hooks   %s/hooks.json (SessionStart, UserPromptSubmit, Stop)\n", configDir)
	fmt.Printf("  Prompts %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Start a new Codex session to activate.")
	fmt.Println("Run 'mnemon setup --eject --target codex' to remove.")

	return nil
}

// ─── Cursor ─────────────────────────────────────────────────────────

func installCursor(env *setup.Environment) error {
	configDir := env.ConfigDir

	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".cursor"
		globalDir := home + "/.cursor"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — this project only (%s/)", localDir),
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
		} else {
			configDir = localDir
		}
	}

	fmt.Printf("\nSetting up Cursor (%s)...\n", configDir)

	fmt.Println("\n[1/4] Skill")
	if path, err := setup.CursorWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/4] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	fmt.Println("\n[3/4] Hooks")
	sel := selectCursorOptionalHooks()
	if path, err := setup.CursorWriteHook(configDir, "prime.sh", assets.CursorPrimeHook); err != nil {
		setup.StatusError(0, 0, "Hook: prime", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Hook: prime", path)
	}
	if sel.Nudge {
		if path, err := setup.CursorWriteHook(configDir, "stop.sh", assets.CursorStopHook); err != nil {
			setup.StatusError(0, 0, "Hook: nudge", err)
			return err
		} else {
			setup.StatusOK(0, 0, "Hook: nudge", path)
		}
	}
	if sel.Compact {
		if path, err := setup.CursorWriteHook(configDir, "compact.sh", assets.CursorCompactHook); err != nil {
			setup.StatusError(0, 0, "Hook: compact", err)
			return err
		} else {
			setup.StatusOK(0, 0, "Hook: compact", path)
		}
	}

	fmt.Println("\n[4/4] Config")
	if path, err := setup.CursorRegisterHooks(configDir, sel); err != nil {
		setup.StatusError(0, 0, "Hooks config", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Hooks config", path)
	}

	hookNames := []string{"prime"}
	if sel.Nudge {
		hookNames = append(hookNames, "nudge")
	}
	if sel.Compact {
		hookNames = append(hookNames, "compact")
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill   %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Hooks   %s/hooks.json (%s)\n", configDir, strings.Join(hookNames, ", "))
	fmt.Printf("  Prompts %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Start a new Cursor agent session to activate the mnemon skill.")
	fmt.Println("Run 'mnemon setup --eject --target cursor' to remove.")

	return nil
}

func selectCursorOptionalHooks() setup.HookSelection {
	sel := setup.HookSelection{Nudge: true, Compact: false}

	if setupYes || !setup.IsInteractive() {
		return sel
	}

	opts := []string{
		"Nudge   — auto-submit a writeback reminder after responses (recommended)",
		"Compact — show a reminder before context compaction",
	}
	defs := []bool{true, false}
	choices := setup.SelectMulti("Select hooks to enable", opts, defs)

	sel.Nudge = choices[0]
	sel.Compact = choices[1]
	return sel
}

// ─── ZCode ─────────────────────────────────────────────────────────

func installZCode(env *setup.Environment) error {
	configDir := env.ConfigDir
	globalInstall := setupGlobal

	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".zcode"
		globalDir := home + "/.zcode"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — skill for this project only (%s/)", localDir),
				fmt.Sprintf("Global — skill and lifecycle hooks (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
			globalInstall = true
		} else {
			configDir = localDir
		}
	}

	totalSteps := 2
	if globalInstall {
		totalSteps = 4
	}
	fmt.Printf("\nSetting up ZCode (%s)...\n", configDir)

	fmt.Printf("\n[1/%d] Skill\n", totalSteps)
	if path, err := setup.ZCodeWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Printf("\n[2/%d] Prompts\n", totalSteps)
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	if !globalInstall {
		fmt.Println()
		fmt.Println("Setup complete!")
		fmt.Printf("  Skill   %s/skills/mnemon/SKILL.md\n", configDir)
		fmt.Printf("  Prompts %s/ (guide.md, skill.md)\n", promptPath)
		fmt.Println()
		fmt.Println("ZCode currently ignores project-level hooks; use '--global' to install lifecycle hooks.")
		fmt.Println("Refresh Settings → Skills or start a new ZCode session to activate.")
		fmt.Println("Run 'mnemon setup --eject --target zcode' to remove.")
		return nil
	}

	fmt.Printf("\n[3/%d] Hooks\n", totalSteps)
	hooks := []struct {
		label, filename string
		content         []byte
	}{
		{label: "Hook: prime", filename: "prime.sh", content: assets.ZCodePrimeHook},
		{label: "Hook: remind", filename: "user_prompt.sh", content: assets.ZCodeUserPromptHook},
		{label: "Hook: nudge", filename: "stop.sh", content: assets.ZCodeStopHook},
	}
	if runtime.GOOS == "windows" {
		hooks = []struct {
			label, filename string
			content         []byte
		}{
			{label: "Hook: prime", filename: "prime.ps1", content: assets.ZCodePrimeHookPowerShell},
			{label: "Hook: remind", filename: "user_prompt.ps1", content: assets.ZCodeUserPromptHookPowerShell},
			{label: "Hook: nudge", filename: "stop.ps1", content: assets.ZCodeStopHookPowerShell},
		}
	}
	for _, hook := range hooks {
		if path, err := setup.ZCodeWriteHook(configDir, hook.filename, hook.content); err != nil {
			setup.StatusError(0, 0, hook.label, err)
			return err
		} else {
			setup.StatusOK(0, 0, hook.label, path)
		}
	}

	fmt.Printf("\n[4/%d] Config\n", totalSteps)
	if path, err := setup.ZCodeRegisterHooks(configDir); err != nil {
		setup.StatusError(0, 0, "Hooks config", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Hooks config", path)
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill   %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Hooks   %s/cli/config.json (SessionStart, UserPromptSubmit, Stop)\n", configDir)
	fmt.Printf("  Prompts %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Start a new ZCode session to activate the mnemon skill and hooks.")
	fmt.Println("Run 'mnemon setup --eject --target zcode --global' to remove.")

	return nil
}

// ─── MiniMax Code ──────────────────────────────────────────────────

func installMiniMaxCode(env *setup.Environment) error {
	configDir := env.ConfigDir
	globalInstall := setupGlobal

	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".minimax"
		globalDir := home + "/.minimax"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — this project only (%s/)", localDir),
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
			globalInstall = true
		} else {
			configDir = localDir
		}
	}

	fmt.Printf("\nSetting up MiniMax Code (%s)...\n", configDir)

	fmt.Println("\n[1/2] Skill")
	if path, err := setup.MiniMaxCodeWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/2] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill   %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Prompts %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Start a new MiniMax Code conversation to activate the mnemon skill.")
	if globalInstall {
		fmt.Println("Run 'mnemon setup --eject --target minimax-code --global' to remove.")
	} else {
		fmt.Println("Run 'mnemon setup --eject --target minimax-code' to remove.")
	}

	return nil
}

// ─── Trae ───────────────────────────────────────────────────────────

func installTrae(env *setup.Environment) error {
	configDir := env.ConfigDir

	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".trae"
		globalDir := home + "/.trae"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — this project only (%s/)", localDir),
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
		} else {
			configDir = localDir
		}
	}

	fmt.Printf("\nSetting up Trae (%s)...\n", configDir)

	fmt.Println("\n[1/3] Skill")
	if path, err := setup.TraeWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/3] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	fmt.Println("\n[3/3] Hooks")
	for _, hook := range []struct {
		label    string
		filename string
		content  []byte
	}{
		{"Hook: prime", "prime.sh", assets.TraePrimeHook},
		{"Hook: remind", "user_prompt.sh", assets.TraeUserPromptHook},
		{"Hook: nudge", "stop.sh", assets.TraeStopHook},
	} {
		if path, err := setup.TraeWriteHook(configDir, hook.filename, hook.content); err != nil {
			setup.StatusError(0, 0, hook.label, err)
			return err
		} else {
			setup.StatusOK(0, 0, hook.label, path)
		}
	}
	if path, err := setup.TraeRegisterHooks(configDir); err != nil {
		setup.StatusError(0, 0, "Hooks config", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Hooks config", path)
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill   %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Hooks   %s/hooks.json (SessionStart, UserPromptSubmit, Stop)\n", configDir)
	fmt.Printf("  Prompts %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Restart Trae to activate the mnemon skill and hooks.")
	fmt.Println("Run 'mnemon setup --eject --target trae' to remove.")

	return nil
}

// ─── Qoder ──────────────────────────────────────────────────────────

func installQoder(env *setup.Environment) error {
	configDir := env.ConfigDir

	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".qoder"
		globalDir := home + "/.qoder"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — this project only (%s/)", localDir),
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
		} else {
			configDir = localDir
		}
	}

	fmt.Printf("\nSetting up Qoder (%s)...\n", configDir)

	return installQoderLike(
		configDir,
		setup.QoderWriteSkill,
		setup.QoderRegisterHooks,
		"Restart Qoder IDE/CLI to activate the mnemon skill and hooks.",
		"Run 'mnemon setup --eject --target qoder' to remove.",
	)
}

// ─── QoderWork ──────────────────────────────────────────────────────

func installQoderWork(env *setup.Environment) error {
	configDir := env.ConfigDir

	fmt.Printf("\nSetting up QoderWork (%s)...\n", configDir)

	return installQoderLike(
		configDir,
		setup.QoderWorkWriteSkill,
		setup.QoderWorkRegisterHooks,
		"Restart QoderWork to activate the mnemon skill and hooks.",
		"Run 'mnemon setup --eject --target qoderwork' to remove.",
	)
}

func installQoderLike(configDir string, writeSkill func(string) (string, error), registerHooks func(string) (string, error), activation, ejectHint string) error {
	fmt.Println("\n[1/3] Skill")
	if path, err := writeSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/3] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	fmt.Println("\n[3/3] Hooks")
	for _, hook := range []struct {
		label    string
		filename string
		content  []byte
	}{
		{"Hook: prime", "prime.sh", assets.QoderPrimeHook},
		{"Hook: remind", "user_prompt.sh", assets.QoderUserPromptHook},
		{"Hook: nudge", "stop.sh", assets.QoderStopHook},
	} {
		if path, err := setup.QoderWriteHook(configDir, hook.filename, hook.content); err != nil {
			setup.StatusError(0, 0, hook.label, err)
			return err
		} else {
			setup.StatusOK(0, 0, hook.label, path)
		}
	}
	if path, err := registerHooks(configDir); err != nil {
		setup.StatusError(0, 0, "Settings", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Settings", path)
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill    %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Hooks    %s/settings.json (SessionStart, UserPromptSubmit, Stop)\n", configDir)
	fmt.Printf("  Prompts  %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println(activation)
	fmt.Println(ejectHint)

	return nil
}

// ─── CodeBuddy ──────────────────────────────────────────────────────

func installCodeBuddy(env *setup.Environment) error {
	configDir := env.ConfigDir

	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".codebuddy"
		globalDir := home + "/.codebuddy"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — this project only (%s/)", localDir),
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
		} else {
			configDir = localDir
		}
	}

	fmt.Printf("\nSetting up CodeBuddy (%s)...\n", configDir)

	fmt.Println("\n[1/3] Skill")
	if path, err := setup.CodeBuddyWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/3] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	fmt.Println("\n[3/3] Hooks")
	for _, hook := range []struct {
		label    string
		filename string
		content  []byte
	}{
		{"Hook: prime", "prime.sh", assets.CodeBuddyPrimeHook},
		{"Hook: remind", "user_prompt.sh", assets.CodeBuddyUserPromptHook},
		{"Hook: nudge", "stop.sh", assets.CodeBuddyStopHook},
	} {
		if path, err := setup.CodeBuddyWriteHook(configDir, hook.filename, hook.content); err != nil {
			setup.StatusError(0, 0, hook.label, err)
			return err
		} else {
			setup.StatusOK(0, 0, hook.label, path)
		}
	}
	if path, err := setup.CodeBuddyRegisterHooks(configDir); err != nil {
		setup.StatusError(0, 0, "Settings", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Settings", path)
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill    %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Hooks    %s/settings.json (SessionStart, UserPromptSubmit, Stop)\n", configDir)
	fmt.Printf("  Prompts  %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Restart CodeBuddy Code to activate the mnemon skill and hooks.")
	fmt.Println("Run 'mnemon setup --eject --target codebuddy' to remove.")

	return nil
}

// ─── WorkBuddy ──────────────────────────────────────────────────────

func installWorkBuddy(env *setup.Environment) error {
	configDir := env.ConfigDir

	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".workbuddy"
		globalDir := home + "/.workbuddy"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — this project only (%s/)", localDir),
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
		} else {
			configDir = localDir
		}
	}

	fmt.Printf("\nSetting up WorkBuddy (%s)...\n", configDir)

	fmt.Println("\n[1/3] Skill")
	if path, err := setup.WorkBuddyWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/3] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	fmt.Println("\n[3/3] Hooks")
	for _, hook := range []struct {
		label    string
		filename string
		content  []byte
	}{
		{"Hook: prime", "prime.sh", assets.WorkBuddyPrimeHook},
		{"Hook: remind", "user_prompt.sh", assets.WorkBuddyUserPromptHook},
		{"Hook: nudge", "stop.sh", assets.WorkBuddyStopHook},
	} {
		if path, err := setup.WorkBuddyWriteHook(configDir, hook.filename, hook.content); err != nil {
			setup.StatusError(0, 0, hook.label, err)
			return err
		} else {
			setup.StatusOK(0, 0, hook.label, path)
		}
	}
	if path, err := setup.WorkBuddyRegisterHooks(configDir); err != nil {
		setup.StatusError(0, 0, "Settings", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Settings", path)
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill    %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Hooks    %s/settings.json (SessionStart, UserPromptSubmit, Stop)\n", configDir)
	fmt.Printf("  Prompts  %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Restart WorkBuddy to activate the mnemon skill and hooks.")
	fmt.Println("Run 'mnemon setup --eject --target workbuddy' to remove.")

	return nil
}

// ─── Kimi Code ──────────────────────────────────────────────────────

func installKimi(env *setup.Environment) error {
	configDir := env.ConfigDir

	fmt.Printf("\nSetting up Kimi Code (%s)...\n", configDir)

	fmt.Println("\n[1/3] Skill")
	if path, err := setup.KimiWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/3] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	fmt.Println("\n[3/3] Hooks")
	for _, hook := range []struct {
		label    string
		filename string
		content  []byte
	}{
		{"Hook: prime", "prime.sh", assets.KimiPrimeHook},
		{"Hook: remind", "user_prompt.sh", assets.KimiUserPromptHook},
		{"Hook: nudge", "stop.sh", assets.KimiStopHook},
	} {
		if path, err := setup.KimiWriteHook(configDir, hook.filename, hook.content); err != nil {
			setup.StatusError(0, 0, hook.label, err)
			return err
		} else {
			setup.StatusOK(0, 0, hook.label, path)
		}
	}
	if path, err := setup.KimiRegisterHooks(configDir); err != nil {
		setup.StatusError(0, 0, "Config", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Config", path)
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill    %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Hooks    %s/config.toml (SessionStart, UserPromptSubmit, Stop)\n", configDir)
	fmt.Printf("  Prompts  %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Restart Kimi Code to activate the mnemon skill and hooks.")
	fmt.Println("Run 'mnemon setup --eject --target kimi' to remove.")

	return nil
}

// ─── OpenCode ───────────────────────────────────────────────────────

func installOpenCode(env *setup.Environment) error {
	configDir := env.ConfigDir

	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".opencode"
		globalDir := home + "/.config/opencode"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — this project only (%s/ + opencode.json)", localDir),
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
		} else {
			configDir = localDir
		}
	}

	fmt.Printf("\nSetting up OpenCode (%s)...\n", configDir)

	fmt.Println("\n[1/3] Skill")
	if path, err := setup.OpenCodeWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/3] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}
	if path, err := setup.OpenCodeRegisterInstructions(configDir, promptPath); err != nil {
		setup.StatusError(0, 0, "Instructions", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Instructions", path)
	}

	fmt.Println("\n[3/3] Plugin")
	if path, err := setup.OpenCodeWritePlugin(configDir); err != nil {
		setup.StatusError(0, 0, "Plugin", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Plugin", path)
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill        %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Plugin       %s/plugins/mnemon.js\n", configDir)
	fmt.Printf("  Instructions %s\n", setup.OpenCodeConfigPath(configDir))
	fmt.Printf("  Prompts      %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Restart OpenCode to activate the mnemon skill, instructions, and plugin.")
	fmt.Println("Run 'mnemon setup --eject --target opencode' to remove.")

	return nil
}

// ─── OpenClaw ───────────────────────────────────────────────────────

func installOpenClaw(env *setup.Environment) error {
	configDir := env.ConfigDir

	// Scope selection: OpenClaw defaults to global (~/.openclaw/) because
	// plugin/hook discovery only reads ~/.openclaw/ by default.
	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".openclaw"
		globalDir := home + "/.openclaw"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
				fmt.Sprintf("Local  — this project only (%s/)", localDir),
			}, 0) // default: Global
		if idx == 1 {
			configDir = localDir
		} else {
			configDir = globalDir
		}
	}

	fmt.Printf("\nSetting up OpenClaw (%s)...\n", configDir)

	// Phase 1: Skill
	fmt.Println("\n[1/4] Skill")
	if path, err := setup.OpenClawWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	// Phase 2: Prompt files (guide.md + skill.md → PromptDir)
	fmt.Println("\n[2/4] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	// Phase 3: Internal hook (agent:bootstrap → inject guide)
	fmt.Println("\n[3/4] Hook")
	if path, err := setup.OpenClawWriteHook(configDir); err != nil {
		setup.StatusError(0, 0, "Hook: prime", err)
	} else {
		setup.StatusOK(0, 0, "Hook: prime", path)
	}

	// Phase 4: Plugin (optional hooks selection + install)
	fmt.Println("\n[4/4] Plugin")
	sel := selectOpenClawOptionalHooks()

	if path, err := setup.OpenClawWritePlugin(configDir, version); err != nil {
		setup.StatusError(0, 0, "Plugin", err)
	} else {
		setup.StatusOK(0, 0, "Plugin", path)
	}

	if path, err := setup.OpenClawRegisterPlugin(configDir, sel); err != nil {
		setup.StatusError(0, 0, "Config", err)
	} else {
		setup.StatusUpdated(0, 0, "Config", path)
	}

	// Summary
	var hookNames []string
	hookNames = append(hookNames, "prime")
	if sel.Remind {
		hookNames = append(hookNames, "remind")
	}
	if sel.Nudge {
		hookNames = append(hookNames, "nudge")
	}
	if sel.Compact {
		hookNames = append(hookNames, "compact")
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill   %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Hook    %s/hooks/mnemon-prime/ (agent:bootstrap)\n", configDir)
	fmt.Printf("  Plugin  %s/extensions/mnemon/ (hooks: %s)\n", configDir, strings.Join(hookNames, ", "))
	fmt.Printf("  Prompts %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Restart the OpenClaw gateway to activate.")
	fmt.Printf("Edit %s/guide.md to customize behavior.\n", promptPath)
	fmt.Println("Run 'mnemon setup --eject' to remove.")

	return nil
}

// selectOpenClawOptionalHooks prompts user for which plugin hooks to enable.
// Remind and Nudge default on; Compact defaults off — mirrors Claude Code behaviour.
func selectOpenClawOptionalHooks() setup.HookSelection {
	sel := setup.HookSelection{Remind: true, Nudge: true, Compact: false}

	if setupYes || !setup.IsInteractive() {
		return sel
	}

	opts := []string{
		"Remind  — recall relevant memories + remind agent on each message (recommended)",
		"Nudge   — suggest remember sub-agent after each reply",
		"Compact — save key insights before context compaction",
	}
	defs := []bool{true, true, false}
	choices := setup.SelectMulti("Select plugin hooks to enable", opts, defs)

	sel.Remind = choices[0]
	sel.Nudge = choices[1]
	sel.Compact = choices[2]
	return sel
}

// ─── Nanobot ────────────────────────────────────────────────────────

func installNanobot(env *setup.Environment) error {
	configDir := env.ConfigDir

	// Scope selection
	if !setupGlobal && !setupYes && setup.IsInteractive() {
		home := setup.HomeDir()
		localDir := ".nanobot"
		globalDir := home + "/.nanobot/workspace"
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
				fmt.Sprintf("Local  — this project only (%s/)", localDir),
			}, 0) // default: Global
		if idx == 1 {
			configDir = localDir
		} else {
			configDir = globalDir
		}
	}

	fmt.Printf("\nSetting up Nanobot (%s)...\n", configDir)

	// Phase 1: Skill
	fmt.Println("\n[1/2] Skill")
	if path, err := setup.NanobotWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	// Phase 2: Prompt files (guide.md + skill.md → PromptDir)
	fmt.Println("\n[2/2] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	// Summary
	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill   %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Prompts %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Restart Nanobot to activate the mnemon skill.")
	fmt.Printf("Edit %s/guide.md to customize behavior.\n", promptPath)
	fmt.Println("Run 'mnemon setup --eject' to remove.")

	return nil
}

// ─── Pi ─────────────────────────────────────────────────────────────

func installPi(env *setup.Environment) error {
	configDir := env.ConfigDir

	if !setupGlobal && !setupYes && setup.IsInteractive() {
		localDir := ".pi"
		globalDir := setup.PiGlobalDir()
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — this project only (%s/)", localDir),
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
		} else {
			configDir = localDir
		}
	}

	fmt.Printf("\nSetting up Pi (%s)...\n", configDir)

	fmt.Println("\n[1/3] Skill")
	if path, err := setup.PiWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/3] Prompts")
	var promptPath string
	if path, err := setup.PiWritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	fmt.Println("\n[3/3] Extension")
	if path, err := setup.PiWriteExtension(configDir); err != nil {
		setup.StatusError(0, 0, "Extension", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Extension", path)
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill     %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Extension %s/extensions/mnemon.ts (resources_discover, before_agent_start, agent_end, session_before_compact)\n", configDir)
	fmt.Printf("  Prompts   %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Start a new Pi session or run /reload to activate.")
	fmt.Println("Run 'mnemon setup --eject --target pi' to remove.")

	return nil
}

// ─── Hermes Agent ───────────────────────────────────────────────────

func installHermes(env *setup.Environment) error {
	configDir := env.ConfigDir

	fmt.Printf("\nSetting up Hermes Agent (%s)...\n", configDir)

	fmt.Println("\n[1/4] Skill")
	if path, err := setup.HermesWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/4] Prompts")
	var promptPath string
	if path, err := setup.WritePromptFiles(); err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Prompts", path)
		promptPath = path
	}

	fmt.Println("\n[3/4] Hooks")
	sel := selectHermesOptionalHooks()
	if path, err := setup.HermesWriteHook(configDir, "prime.sh", assets.HermesPrimeHook); err != nil {
		setup.StatusError(0, 0, "Hook: prime", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Hook: prime", path)
	}
	if sel.Remind {
		if path, err := setup.HermesWriteHook(configDir, "remind.sh", assets.HermesRemindHook); err != nil {
			setup.StatusError(0, 0, "Hook: remind", err)
			return err
		} else {
			setup.StatusOK(0, 0, "Hook: remind", path)
		}
	}
	if sel.Nudge {
		if path, err := setup.HermesWriteHook(configDir, "nudge.sh", assets.HermesNudgeHook); err != nil {
			setup.StatusError(0, 0, "Hook: nudge", err)
			return err
		} else {
			setup.StatusOK(0, 0, "Hook: nudge", path)
		}
	}
	if sel.Compact {
		if path, err := setup.HermesWriteHook(configDir, "compact.sh", assets.HermesCompactHook); err != nil {
			setup.StatusError(0, 0, "Hook: compact", err)
			return err
		} else {
			setup.StatusOK(0, 0, "Hook: compact", path)
		}
	}

	fmt.Println("\n[4/4] Config")
	if path, err := setup.HermesRegisterHooks(configDir, sel); err != nil {
		setup.StatusError(0, 0, "Config", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Config", path)
	}

	var hookNames []string
	hookNames = append(hookNames, "prime")
	if sel.Remind {
		hookNames = append(hookNames, "remind")
	}
	if sel.Nudge {
		hookNames = append(hookNames, "nudge")
	}
	if sel.Compact {
		hookNames = append(hookNames, "compact")
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill   %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Hooks   %s/config.yaml (%s)\n", configDir, strings.Join(hookNames, ", "))
	fmt.Printf("  Prompts %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Start a new Hermes session to activate.")
	fmt.Println("Hermes may prompt once to approve the installed shell hooks.")
	fmt.Println("Run 'mnemon setup --eject --target hermes' to remove.")

	return nil
}

func selectHermesOptionalHooks() setup.HookSelection {
	sel := setup.HookSelection{Remind: true, Nudge: true, Compact: false}

	if setupYes || !setup.IsInteractive() {
		return sel
	}

	opts := []string{
		"Remind  — recall relevant memories before each LLM call (recommended)",
		"Nudge   — queue remember guidance after each LLM response",
		"Compact — queue preservation guidance on session finalization",
	}
	defs := []bool{true, true, false}
	choices := setup.SelectMulti("Select hooks to enable", opts, defs)

	sel.Remind = choices[0]
	sel.Nudge = choices[1]
	sel.Compact = choices[2]
	return sel
}

// ─── Alma ───────────────────────────────────────────────────────────

func installAlma(env *setup.Environment) error {
	configDir := env.ConfigDir

	fmt.Printf("\nSetting up Alma (%s)...\n", configDir)

	fmt.Println("\n[1/4] Skill")
	if path, err := setup.AlmaWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/4] Shim")
	shimPath, err := setup.AlmaWriteShim(configDir)
	if err != nil {
		setup.StatusError(0, 0, "Shim", err)
		return err
	}
	setup.StatusOK(0, 0, "Shim: mem", shimPath)

	fmt.Println("\n[3/4] Hook")
	if path, err := setup.AlmaWriteHook(configDir, "prime.sh", assets.AlmaPrimeHook); err != nil {
		setup.StatusError(0, 0, "Hook: prime", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Hook: prime", path)
	}

	fmt.Println("\n[4/4] Config")
	if path, err := setup.AlmaRegisterHooks(configDir, setup.HookSelection{}); err != nil {
		setup.StatusError(0, 0, "Hooks config", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Hooks config", path)
	}

	// Seed the block now so a fresh install shows memory on the very first
	// turn instead of waiting for the next app start. Best effort: the hook
	// does the same thing and a failure here must not fail the install.
	if out, syncErr := exec.Command(shimPath, "sync").CombinedOutput(); syncErr != nil {
		fmt.Printf("  note      hot index not seeded yet (%v); the app.ready hook will retry\n", syncErr)
		_ = out
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill     %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Shim      %s/mnemon-bridge/mem\n", configDir)
	fmt.Printf("  Hook      %s/mnemon-bridge/prime.sh (app.ready)\n", configDir)
	fmt.Printf("  Hot index %s/MEMORY.md (mnemon block)\n", configDir)
	fmt.Println()
	fmt.Println("Restart Alma to activate the mnemon skill and hot-index hook.")
	fmt.Println("Alma has no project-local hook config; this install is user-global.")
	fmt.Println("Run 'mnemon setup --eject --target alma' to remove.")

	return nil
}

// ─── Antigravity ────────────────────────────────────────────────────

type antigravityHookFile struct {
	label    string
	filename string
	content  []byte
}

func antigravityHookFiles(sel setup.HookSelection, goos string) []antigravityHookFile {
	if goos == "windows" {
		hooks := []antigravityHookFile{
			{label: "Hook: prime", filename: "prime.ps1", content: assets.AntigravityPrimeHookPowerShell},
		}
		if sel.Remind {
			hooks = append(hooks, antigravityHookFile{
				label:    "Hook: remind",
				filename: "remind.ps1",
				content:  assets.AntigravityRemindHookPowerShell,
			})
		}
		if sel.Nudge {
			hooks = append(hooks, antigravityHookFile{
				label:    "Hook: stop",
				filename: "stop.ps1",
				content:  assets.AntigravityStopHookPowerShell,
			})
		}
		return hooks
	}

	hooks := []antigravityHookFile{
		{label: "Hook: prime", filename: "prime.sh", content: assets.AntigravityPrimeHook},
	}
	if sel.Remind {
		hooks = append(hooks, antigravityHookFile{
			label:    "Hook: remind",
			filename: "remind.sh",
			content:  assets.AntigravityRemindHook,
		})
	}
	if sel.Nudge {
		hooks = append(hooks, antigravityHookFile{
			label:    "Hook: stop",
			filename: "stop.sh",
			content:  assets.AntigravityStopHook,
		})
	}
	return hooks
}

func installAntigravity(env *setup.Environment) error {
	configDir := env.ConfigDir
	globalInstall := setupGlobal

	if !setupGlobal && !setupYes && setup.IsInteractive() {
		localDir := ".agents"
		globalDir := setup.AntigravityGlobalDir()
		idx := setup.SelectOne("Install scope",
			[]string{
				fmt.Sprintf("Local — this project only (%s/)", localDir),
				fmt.Sprintf("Global — all projects (%s/)", globalDir),
			}, 0)
		if idx == 1 {
			configDir = globalDir
			globalInstall = true
		} else {
			configDir = localDir
		}
	}

	fmt.Printf("\nSetting up Antigravity (%s)...\n", configDir)

	fmt.Println("\n[1/4] Skill")
	if path, err := setup.AntigravityWriteSkill(configDir); err != nil {
		setup.StatusError(0, 0, "Skill", err)
		return err
	} else {
		setup.StatusOK(0, 0, "Skill", path)
	}

	fmt.Println("\n[2/4] Prompts")
	promptPath, err := setup.AntigravityWritePromptFiles()
	if err != nil {
		setup.StatusError(0, 0, "Prompts", err)
		return err
	}
	setup.StatusOK(0, 0, "Prompts", promptPath)

	fmt.Println("\n[3/4] Hooks")
	sel := selectAntigravityOptionalHooks()
	for _, hook := range antigravityHookFiles(sel, runtime.GOOS) {
		if path, err := setup.AntigravityWriteHook(configDir, hook.filename, hook.content); err != nil {
			setup.StatusError(0, 0, hook.label, err)
			return err
		} else {
			setup.StatusOK(0, 0, hook.label, path)
		}
	}

	fmt.Println("\n[4/4] Config")
	if path, err := setup.AntigravityRegisterHooks(configDir, sel); err != nil {
		setup.StatusError(0, 0, "Hooks config", err)
		return err
	} else {
		setup.StatusUpdated(0, 0, "Hooks config", path)
	}

	printAntigravitySummary(configDir, promptPath, sel, globalInstall)
	return nil
}

func selectAntigravityOptionalHooks() setup.HookSelection {
	sel := setup.HookSelection{Remind: true, Nudge: true}

	if setupYes || !setup.IsInteractive() {
		return sel
	}

	opts := []string{
		"Remind  — recall relevant memories before each turn (recommended)",
		"Nudge   — remind about memory writeback at turn end",
	}
	defs := []bool{true, true}
	choices := setup.SelectMulti("Select hooks to enable", opts, defs)

	sel.Remind = choices[0]
	sel.Nudge = choices[1]
	return sel
}

func printAntigravitySummary(configDir, promptPath string, sel setup.HookSelection, globalInstall bool) {
	hookNames := []string{"SessionStart"}
	if sel.Remind {
		hookNames = append(hookNames, "PreInvocation")
	}
	if sel.Nudge {
		hookNames = append(hookNames, "Stop")
	}

	fmt.Println()
	fmt.Println("Setup complete!")
	fmt.Printf("  Skill   %s/skills/mnemon/SKILL.md\n", configDir)
	fmt.Printf("  Hooks   %s/hooks.json (%s)\n", configDir, strings.Join(hookNames, ", "))
	fmt.Printf("  Prompts %s/ (guide.md, skill.md)\n", promptPath)
	fmt.Println()
	fmt.Println("Start a new Antigravity session to activate the mnemon skill and hooks.")
	if globalInstall {
		fmt.Println("Run 'mnemon setup --eject --target antigravity --global' to remove.")
		return
	}
	fmt.Println("Note: workspace .agents/hooks.json requires trusting the workspace in Antigravity App (or use '--global').")
	fmt.Println("Run 'mnemon setup --eject --target antigravity' to remove.")
}

// ─── Eject ──────────────────────────────────────────────────────────

func runEjectFlow(envs []setup.Environment) error {
	if setupTarget != "" {
		for i := range envs {
			if envs[i].Name == setupTarget {
				return ejectEnv(&envs[i])
			}
		}
		return fmt.Errorf("unknown target %q", setupTarget)
	}

	fmt.Println("Detecting LLM CLI environments...")
	fmt.Println()

	var installed []setup.Environment
	for _, env := range envs {
		setup.DetectionLine(env.Detected, env.Display, env.Version, env.ConfigDir)
		if env.Detected {
			installed = append(installed, env)
		}
	}

	if len(installed) == 0 {
		fmt.Println("\nNo environments detected.")
		return nil
	}

	var selected []setup.Environment
	if setupYes {
		selected = installed
	} else if setup.IsInteractive() {
		options := make([]string, len(installed))
		for i, env := range installed {
			options[i] = env.Display
		}
		idx := setup.SelectOne("Select environment to remove", options, 0)
		selected = []setup.Environment{installed[idx]}
	} else {
		selected = installed
	}

	if len(selected) == 0 {
		fmt.Println("\nNo environments selected.")
		return nil
	}

	var errCount int
	for i := range selected {
		if err := ejectEnv(&selected[i]); err != nil {
			errCount++
		}
	}

	fmt.Println()
	fmt.Println("Done! All selected integrations removed.")

	if errCount > 0 {
		return fmt.Errorf("%d error(s) during eject", errCount)
	}
	return nil
}

func ejectEnv(env *setup.Environment) error {
	switch env.Name {
	case "claude-code":
		errs := setup.ClaudeEject(env.ConfigDir)
		ejectMarkdown("CLAUDE.md", "Remove memory guidance from ./CLAUDE.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "codex":
		errs := setup.CodexEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "cursor":
		errs := setup.CursorEject(env.ConfigDir)
		if len(errs) > 0 {
			return errs[0]
		}

	case "zcode":
		errs := setup.ZCodeEject(env.ConfigDir)
		if len(errs) > 0 {
			return errs[0]
		}

	case "minimax-code":
		errs := setup.MiniMaxCodeEject(env.ConfigDir)
		if len(errs) > 0 {
			return errs[0]
		}

	case "trae":
		errs := setup.TraeEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "qoder":
		errs := setup.QoderEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "qoderwork":
		errs := setup.QoderWorkEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "codebuddy":
		errs := setup.CodeBuddyEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "workbuddy":
		errs := setup.WorkBuddyEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "kimi":
		errs := setup.KimiEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "opencode":
		errs := setup.OpenCodeEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "openclaw":
		errs := setup.OpenClawEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "nanobot":
		errs := setup.NanobotEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "pi":
		errs := setup.PiEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "hermes":
		errs := setup.HermesEject(env.ConfigDir)
		ejectMarkdown("AGENTS.md", "Remove memory guidance from ./AGENTS.md?")
		if len(errs) > 0 {
			return errs[0]
		}

	case "alma":
		errs := setup.AlmaEject(env.ConfigDir)
		if len(errs) > 0 {
			return errs[0]
		}

	case "antigravity":
		errs := setup.AntigravityEject(env.ConfigDir)
		if len(errs) > 0 {
			return errs[0]
		}
	}
	return nil
}

func ejectMarkdown(filePath string, prompt string) {
	if setupYes {
		if changed, err := setup.EjectMemoryBlock(filePath); err != nil {
			fmt.Printf("  Warning: could not clean %s: %v\n", filePath, err)
		} else if changed {
			fmt.Printf("  Memory guidance removed from %s\n", filePath)
		}
	} else if setup.IsInteractive() {
		if setup.Confirm(prompt, true) {
			if changed, err := setup.EjectMemoryBlock(filePath); err != nil {
				fmt.Printf("  Warning: could not clean %s: %v\n", filePath, err)
			} else if changed {
				fmt.Printf("  Memory guidance removed from %s\n", filePath)
			}
		}
	}
}
