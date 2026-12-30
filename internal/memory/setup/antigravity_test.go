package setup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/memory/setup/assets"
)

func TestAntigravityWriteSkill(t *testing.T) {
	dir := t.TempDir()

	skillPath, err := AntigravityWriteSkill(dir)
	if err != nil {
		t.Fatalf("write skill: %v", err)
	}
	wantPath := filepath.Join(dir, "skills", "mnemon", "SKILL.md")
	if skillPath != wantPath {
		t.Fatalf("skill path = %q, want %q", skillPath, wantPath)
	}
	written, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("read skill: %v", err)
	}
	if !bytes.Equal(written, assets.AntigravitySkill) {
		t.Fatal("skill content differs from embedded asset")
	}
}

func TestAntigravityRegisterHooksPreservesUserHooksAndIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	hooksPath := filepath.Join(dir, "hooks.json")
	userHooks := `{
  "my-linter": {
    "PostToolUse": [
      {"matcher": "run_command", "hooks": [{"type": "command", "command": "./scripts/lint.sh", "timeout": 10}]}
    ]
  }
}
`
	if err := os.WriteFile(hooksPath, []byte(userHooks), 0o644); err != nil {
		t.Fatalf("seed hooks.json: %v", err)
	}

	for i := 0; i < 2; i++ {
		if _, err := antigravityRegisterHooks(dir, "linux"); err != nil {
			t.Fatalf("register hooks (run %d): %v", i+1, err)
		}
	}

	data, err := ReadJSONFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json: %v", err)
	}
	if _, ok := data["my-linter"]; !ok {
		t.Fatal("user hook definition was dropped")
	}
	entry, ok := data["mnemon"].(map[string]interface{})
	if !ok {
		t.Fatalf("mnemon hook definition missing or wrong type: %T", data["mnemon"])
	}
	for event, script := range map[string]string{
		"SessionStart":  "prime.sh",
		"PreInvocation": "remind.sh",
		"Stop":          "stop.sh",
	} {
		handlers, ok := entry[event].([]interface{})
		if !ok || len(handlers) != 1 {
			t.Fatalf("%s handlers = %v, want exactly one after re-registering", event, entry[event])
		}
		handler, ok := handlers[0].(map[string]interface{})
		if !ok {
			t.Fatalf("%s handler has wrong type %T", event, handlers[0])
		}
		command, _ := handler["command"].(string)
		if !strings.Contains(command, filepath.Join("hooks", "mnemon", script)) {
			t.Fatalf("%s command = %q, want it to reference %s", event, command, script)
		}
	}
}

func TestAntigravityRegisterHooksWindowsUsesPowerShell(t *testing.T) {
	dir := t.TempDir()
	if _, err := antigravityRegisterHooks(dir, "windows"); err != nil {
		t.Fatalf("register hooks: %v", err)
	}
	data, err := ReadJSONFile(filepath.Join(dir, "hooks.json"))
	if err != nil {
		t.Fatalf("read hooks.json: %v", err)
	}
	entry := data["mnemon"].(map[string]interface{})
	handlers := entry["SessionStart"].([]interface{})
	command := handlers[0].(map[string]interface{})["command"].(string)
	if !strings.HasPrefix(command, "powershell.exe ") || !strings.Contains(command, "prime.ps1") {
		t.Fatalf("windows command = %q, want PowerShell running prime.ps1", command)
	}
}

func TestAntigravityEjectPreservesUserHooksAndSkills(t *testing.T) {
	dir := t.TempDir()
	if _, err := AntigravityWriteSkill(dir); err != nil {
		t.Fatalf("write skill: %v", err)
	}
	if _, err := AntigravityWriteHook(dir, "prime.sh", assets.AntigravityPrimeHook); err != nil {
		t.Fatalf("write hook: %v", err)
	}
	hooksPath := filepath.Join(dir, "hooks.json")
	userHooks := `{"my-linter": {"PostToolUse": [{"matcher": "run_command", "hooks": [{"command": "./lint.sh"}]}]}}`
	if err := os.WriteFile(hooksPath, []byte(userHooks), 0o644); err != nil {
		t.Fatalf("seed hooks.json: %v", err)
	}
	if _, err := antigravityRegisterHooks(dir, "linux"); err != nil {
		t.Fatalf("register hooks: %v", err)
	}
	customSkill := filepath.Join(dir, "skills", "custom", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(customSkill), 0o755); err != nil {
		t.Fatalf("create custom skill dir: %v", err)
	}
	if err := os.WriteFile(customSkill, []byte("custom"), 0o644); err != nil {
		t.Fatalf("write custom skill: %v", err)
	}

	if errs := AntigravityEject(dir); len(errs) > 0 {
		t.Fatalf("eject errors: %v", errs)
	}

	if _, err := os.Stat(filepath.Join(dir, "skills", "mnemon")); !os.IsNotExist(err) {
		t.Fatalf("mnemon skill should be removed, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hooks", "mnemon")); !os.IsNotExist(err) {
		t.Fatalf("mnemon hooks should be removed, err=%v", err)
	}
	if _, err := os.Stat(customSkill); err != nil {
		t.Fatalf("custom skill should be preserved: %v", err)
	}
	data, err := ReadJSONFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json after eject: %v", err)
	}
	if _, ok := data["mnemon"]; ok {
		t.Fatal("mnemon hook definition should be removed")
	}
	if _, ok := data["my-linter"]; !ok {
		t.Fatal("user hook definition should be preserved")
	}
}

func TestAntigravityEjectKeepsUnrelatedMnemonNamedDefinition(t *testing.T) {
	dir := t.TempDir()
	hooksPath := filepath.Join(dir, "hooks.json")
	// A user definition that happens to be named "mnemon" but does not point
	// at mnemon hook scripts must survive eject.
	content := `{"mnemon": {"Stop": [{"type": "command", "command": "./my-own-script.sh"}]}}`
	if err := os.WriteFile(hooksPath, []byte(content), 0o644); err != nil {
		t.Fatalf("seed hooks.json: %v", err)
	}

	if errs := AntigravityEject(dir); len(errs) > 0 {
		t.Fatalf("eject errors: %v", errs)
	}
	data, err := ReadJSONFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json after eject: %v", err)
	}
	if _, ok := data["mnemon"]; !ok {
		t.Fatal("unrelated user definition named mnemon should be preserved")
	}
}

func TestDetectAntigravity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Keep agy off PATH so detection comes from the config dir alone.
	t.Setenv("PATH", t.TempDir())

	env := detectAntigravity(true)
	if env.Detected {
		t.Fatal("Antigravity should not be detected in an empty home")
	}
	if want := filepath.Join(home, ".gemini", "config"); env.ConfigDir != want {
		t.Fatalf("global config dir = %q, want %q", env.ConfigDir, want)
	}
	if env := detectAntigravity(false); env.ConfigDir != ".agents" {
		t.Fatalf("local config dir = %q, want .agents", env.ConfigDir)
	}

	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o755); err != nil {
		t.Fatalf("create cli data dir: %v", err)
	}
	if env := detectAntigravity(true); !env.Detected {
		t.Fatal("Antigravity should be detected from ~/.gemini/antigravity-cli")
	}
}
