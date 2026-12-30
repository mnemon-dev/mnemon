package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/mnemon-dev/mnemon/internal/memory/setup/assets"
)

// AntigravityGlobalDir returns the user-global Antigravity configuration directory.
func AntigravityGlobalDir() string {
	return filepath.Join(HomeDir(), ".gemini", "config")
}

// AntigravityWritePromptFiles writes Antigravity's guide.md and skill.md under
// a dedicated prompt subdirectory so installing Antigravity never overwrites
// Claude Code's shared prompt files.
func AntigravityWritePromptFiles() (string, error) {
	dir, err := promptDir()
	if err != nil {
		return "", fmt.Errorf("resolve prompt dir: %w", err)
	}
	return writePromptFiles(filepath.Join(dir, "antigravity"), assets.AntigravityGuide, assets.AntigravitySkill)
}

// AntigravityWriteSkill writes the mnemon skill to the Antigravity skills directory.
func AntigravityWriteSkill(configDir string) (string, error) {
	skillDir := filepath.Join(configDir, "skills", "mnemon")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return "", fmt.Errorf("create antigravity skill dir: %w", err)
	}
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, assets.AntigravitySkill, 0o644); err != nil {
		return "", fmt.Errorf("write antigravity skill: %w", err)
	}
	return skillPath, nil
}

// AntigravityWriteHook writes an executable hook script to the Antigravity hooks directory.
func AntigravityWriteHook(configDir, filename string, content []byte) (string, error) {
	hooksDir := filepath.Join(configDir, "hooks", "mnemon")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return "", fmt.Errorf("create antigravity hooks dir: %w", err)
	}
	hookPath := filepath.Join(hooksDir, filename)
	if err := writeExecutableFile(hookPath, content); err != nil {
		return "", fmt.Errorf("write antigravity hook %s: %w", filename, err)
	}
	return hookPath, nil
}

// AntigravityRegisterHooks registers Mnemon lifecycle hooks in Antigravity hooks.json.
func AntigravityRegisterHooks(configDir string, sel HookSelection) (string, error) {
	return antigravityRegisterHooks(configDir, sel, runtime.GOOS)
}

func antigravityRegisterHooks(configDir string, sel HookSelection, goos string) (string, error) {
	hooksPath := filepath.Join(configDir, "hooks.json")
	data, err := ReadJSONFile(hooksPath)
	if err != nil {
		return "", fmt.Errorf("read antigravity hooks config: %w", err)
	}
	addAntigravityHooks(data, sel, goos)
	if err := WriteJSONFile(hooksPath, data); err != nil {
		return "", fmt.Errorf("write antigravity hooks config: %w", err)
	}
	return hooksPath, nil
}

func addAntigravityHooks(data map[string]interface{}, sel HookSelection, goos string) {
	spec := map[string]interface{}{
		"enabled": true,
		"SessionStart": []interface{}{
			antigravityCommandHook("prime", goos),
		},
	}
	if sel.Remind {
		spec["PreInvocation"] = []interface{}{antigravityCommandHook("remind", goos)}
	}
	if sel.Nudge {
		spec["Stop"] = []interface{}{antigravityCommandHook("stop", goos)}
	}
	data["mnemon"] = spec
}

// antigravityCommandHook returns a flat Antigravity command handler entry.
// Antigravity executes hook commands with CWD set to the directory containing
// hooks.json, so relative ASCII paths avoid quoting issues and stay portable.
func antigravityCommandHook(base, goos string) map[string]interface{} {
	cmd := "sh ./hooks/mnemon/" + base + ".sh"
	if goos == "windows" {
		cmd = "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File ./hooks/mnemon/" + base + ".ps1"
	}
	return map[string]interface{}{
		"type":    "command",
		"command": cmd,
		"timeout": 30,
	}
}

func removeAntigravityHooks(data map[string]interface{}) {
	delete(data, "mnemon")
}

// AntigravityEject removes mnemon hooks and skill from the given Antigravity config dir.
func AntigravityEject(configDir string) []error {
	var errs []error

	fmt.Printf("\nRemoving Antigravity integration (%s)...\n", configDir)

	hooksDir := filepath.Join(configDir, "hooks", "mnemon")
	if err := os.RemoveAll(hooksDir); err != nil {
		StatusError(1, 3, "Hooks", err)
		errs = append(errs, fmt.Errorf("remove antigravity hooks: %w", err))
	} else {
		StatusOK(1, 3, "Hooks", hooksDir+" removed")
	}
	removeIfEmpty(filepath.Join(configDir, "hooks"))

	hooksPath := filepath.Join(configDir, "hooks.json")
	data, err := ReadJSONFile(hooksPath)
	if err != nil {
		StatusError(2, 3, "Hooks config", err)
		errs = append(errs, fmt.Errorf("read antigravity hooks config: %w", err))
	} else {
		removeAntigravityHooks(data)
		if err := WriteOrRemoveJSONFile(hooksPath, data); err != nil {
			StatusError(2, 3, "Hooks config", err)
			errs = append(errs, fmt.Errorf("update antigravity hooks config: %w", err))
		} else {
			StatusOK(2, 3, "Hooks config", hooksPath+" cleaned")
		}
	}

	skillDir := filepath.Join(configDir, "skills", "mnemon")
	if err := os.RemoveAll(skillDir); err != nil {
		StatusError(3, 3, "Skill", err)
		errs = append(errs, fmt.Errorf("remove antigravity skill: %w", err))
	} else {
		StatusOK(3, 3, "Skill", skillDir+" removed")
	}
	removeIfEmpty(filepath.Join(configDir, "skills"))
	removeIfEmpty(configDir)

	return errs
}
