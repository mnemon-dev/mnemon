package memory

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/memory/setup"
	"github.com/mnemon-dev/mnemon/internal/memory/setup/assets"
	"github.com/mnemon-dev/mnemon/internal/memory/store"
)

func isolateSetupEnv(t *testing.T) (homeDir, dataDirPath, workDir string) {
	t.Helper()
	homeDir = t.TempDir()
	dataDirPath = t.TempDir()
	workDir = t.TempDir()
	localAppData := t.TempDir()

	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("LOCALAPPDATA", localAppData)
	t.Setenv("MNEMON_DATA_DIR", dataDirPath)
	t.Setenv("PATH", t.TempDir())
	t.Chdir(workDir)

	return homeDir, dataDirPath, workDir
}

func runSetupCLI(t *testing.T, dataDirPath string, args ...string) error {
	t.Helper()

	oldDataDir := dataDir
	oldTarget := setupTarget
	oldEject := setupEject
	oldYes := setupYes
	oldGlobal := setupGlobal
	oldSilenceUsage := rootCmd.SilenceUsage
	oldSilenceErrors := rootCmd.SilenceErrors

	t.Cleanup(func() {
		dataDir = oldDataDir
		setupTarget = oldTarget
		setupEject = oldEject
		setupYes = oldYes
		setupGlobal = oldGlobal
		rootCmd.SilenceUsage = oldSilenceUsage
		rootCmd.SilenceErrors = oldSilenceErrors
		rootCmd.SetArgs(nil)
	})

	// Reset setup flags so prior invocations cannot bleed into this call.
	setupTarget = ""
	setupEject = false
	setupYes = false
	setupGlobal = false
	rootCmd.SilenceUsage = true
	rootCmd.SilenceErrors = true

	fullArgs := append([]string{"--data-dir", dataDirPath, "setup"}, args...)
	rootCmd.SetArgs(fullArgs)
	return rootCmd.Execute()
}

func TestValidSetupTargetsMatchesDetectEnvironments(t *testing.T) {
	isolateSetupEnv(t)

	seenValid := make(map[string]bool, len(validSetupTargets))
	for _, target := range validSetupTargets {
		if seenValid[target] {
			t.Fatalf("duplicate target %q in validSetupTargets", target)
		}
		seenValid[target] = true
	}

	for _, global := range []bool{false, true} {
		envs := setup.DetectEnvironments(global)
		detectedNames := make(map[string]bool, len(envs))
		for _, env := range envs {
			if !isValidSetupTarget(env.Name) {
				t.Fatalf("DetectEnvironments(%v) returned %q which is rejected by isValidSetupTarget", global, env.Name)
			}
			detectedNames[env.Name] = true
		}
		for _, target := range validSetupTargets {
			if !detectedNames[target] {
				t.Fatalf("validSetupTargets contains %q which is missing from DetectEnvironments(%v)", target, global)
			}
		}
	}
}

func TestSetupAntigravityLocalInstallAndEject(t *testing.T) {
	_, dataDirPath, workDir := isolateSetupEnv(t)

	// AGENTS.md must remain untouched by Antigravity install and eject.
	agentsMDPath := filepath.Join(workDir, "AGENTS.md")
	agentsMDOriginal := []byte("# Custom AGENTS\n<!-- mnemon:start -->\nkeep\n<!-- mnemon:end -->\n")
	if err := os.WriteFile(agentsMDPath, agentsMDOriginal, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runSetupCLI(t, dataDirPath, "--target", "antigravity", "--yes"); err != nil {
		t.Fatalf("local setup failed: %v", err)
	}

	configDir := filepath.Join(workDir, ".agents")
	assertAntigravityInstalledArtifacts(t, configDir, dataDirPath)

	if !store.StoreExists(dataDirPath, store.DefaultStoreName) {
		t.Fatalf("default store should be initialized in %s", dataDirPath)
	}

	// Add unrelated custom artifacts to confirm eject only removes Mnemon entries.
	customSkill := filepath.Join(configDir, "skills", "custom", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(customSkill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customSkill, []byte("custom skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(configDir, "hooks.json")
	hooksData, err := setup.ReadJSONFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	hooksData["other"] = map[string]interface{}{"enabled": true}
	if err := setup.WriteJSONFile(hooksPath, hooksData); err != nil {
		t.Fatal(err)
	}

	if err := runSetupCLI(t, dataDirPath, "--eject", "--target", "antigravity", "--yes"); err != nil {
		t.Fatalf("local eject failed: %v", err)
	}

	for _, removed := range []string{
		filepath.Join(configDir, "skills", "mnemon"),
		filepath.Join(configDir, "hooks", "mnemon"),
	} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed after eject, err=%v", removed, err)
		}
	}
	if _, err := os.Stat(customSkill); err != nil {
		t.Fatalf("custom skill should be preserved: %v", err)
	}

	afterHooks, err := setup.ReadJSONFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json after eject: %v", err)
	}
	if _, ok := afterHooks["mnemon"]; ok {
		t.Fatalf("mnemon hook should be removed from hooks.json: %#v", afterHooks)
	}
	if _, ok := afterHooks["other"]; !ok {
		t.Fatalf("unrelated hook should remain in hooks.json: %#v", afterHooks)
	}

	gotAgentsMD, err := os.ReadFile(agentsMDPath)
	if err != nil || !bytes.Equal(gotAgentsMD, agentsMDOriginal) {
		t.Fatalf("AGENTS.md should not be modified by antigravity eject: err=%v", err)
	}
}

func TestSetupAntigravityGlobalInstallAndEject(t *testing.T) {
	homeDir, dataDirPath, workDir := isolateSetupEnv(t)

	if err := runSetupCLI(t, dataDirPath, "--target", "antigravity", "--global", "--yes"); err != nil {
		t.Fatalf("global setup failed: %v", err)
	}

	globalConfigDir := filepath.Join(homeDir, ".gemini", "config")
	assertAntigravityInstalledArtifacts(t, globalConfigDir, dataDirPath)

	if _, err := os.Stat(filepath.Join(workDir, ".agents")); !os.IsNotExist(err) {
		t.Fatalf("global install must not create project-local .agents dir, err=%v", err)
	}

	if err := runSetupCLI(t, dataDirPath, "--eject", "--target", "antigravity", "--global", "--yes"); err != nil {
		t.Fatalf("global eject failed: %v", err)
	}

	for _, removed := range []string{
		filepath.Join(globalConfigDir, "skills", "mnemon"),
		filepath.Join(globalConfigDir, "hooks", "mnemon"),
		filepath.Join(globalConfigDir, "hooks.json"),
	} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed after global eject, err=%v", removed, err)
		}
	}
}

func TestSetupRejectsInvalidTarget(t *testing.T) {
	_, dataDirPath, _ := isolateSetupEnv(t)

	err := runSetupCLI(t, dataDirPath, "--target", "nonexistent", "--yes")
	if err == nil {
		t.Fatal("expected error for invalid target")
	}
	if !strings.Contains(err.Error(), `invalid target "nonexistent"`) {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(err.Error(), "antigravity") {
		t.Fatalf("invalid target error should mention antigravity: %v", err)
	}
}

func assertAntigravityInstalledArtifacts(t *testing.T, configDir, dataDirPath string) {
	t.Helper()

	skillPath := filepath.Join(configDir, "skills", "mnemon", "SKILL.md")
	skillBody, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("read skill %s: %v", skillPath, err)
	}
	if !bytes.Equal(skillBody, assets.AntigravitySkill) {
		t.Fatalf("installed skill content differs from embedded asset")
	}

	expectedHooks := map[string][]byte{
		"prime.sh":  assets.AntigravityPrimeHook,
		"remind.sh": assets.AntigravityRemindHook,
		"stop.sh":   assets.AntigravityStopHook,
	}
	if runtime.GOOS == "windows" {
		expectedHooks = map[string][]byte{
			"prime.ps1":  assets.AntigravityPrimeHookPowerShell,
			"remind.ps1": assets.AntigravityRemindHookPowerShell,
			"stop.ps1":   assets.AntigravityStopHookPowerShell,
		}
	}
	for filename, want := range expectedHooks {
		hookPath := filepath.Join(configDir, "hooks", "mnemon", filename)
		got, err := os.ReadFile(hookPath)
		if err != nil {
			t.Fatalf("read hook %s: %v", hookPath, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("hook %s content differs from embedded asset", filename)
		}
	}

	hooksPath := filepath.Join(configDir, "hooks.json")
	data, err := setup.ReadJSONFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json: %v", err)
	}
	mnemon, ok := data["mnemon"].(map[string]interface{})
	if !ok || mnemon["enabled"] != true {
		t.Fatalf("hooks.json missing enabled mnemon entry: %#v", data)
	}
	for _, event := range []string{"SessionStart", "PreInvocation", "Stop"} {
		if arr, ok := mnemon[event].([]interface{}); !ok || len(arr) != 1 {
			t.Fatalf("hooks.json missing %s handler: %#v", event, mnemon)
		}
	}

	for name, want := range map[string][]byte{
		"guide.md": assets.AntigravityGuide,
		"skill.md": assets.AntigravitySkill,
	} {
		promptFile := filepath.Join(dataDirPath, "prompt", "antigravity", name)
		got, err := os.ReadFile(promptFile)
		if err != nil {
			t.Fatalf("read prompt %s: %v", promptFile, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("prompt %s differs from embedded asset", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dataDirPath, "prompt", "guide.md")); !os.IsNotExist(err) {
		t.Fatalf("Antigravity setup must not overwrite shared prompt/guide.md, err=%v", err)
	}
}
