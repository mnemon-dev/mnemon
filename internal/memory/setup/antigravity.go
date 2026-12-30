package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/mnemon-dev/mnemon/internal/memory/setup/assets"
)

// AntigravityWriteSkill writes the mnemon skill to the Antigravity skills
// directory. The config dir is ~/.gemini/config for a user-wide install or
// .agents for a workspace install; both surfaces (App and CLI) read
// skills/mnemon/SKILL.md under it.
func AntigravityWriteSkill(configDir string) (string, error) {
	skillDir := filepath.Join(configDir, "skills", "mnemon")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return "", err
	}
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, assets.AntigravitySkill, 0o644); err != nil {
		return "", err
	}
	return skillPath, nil
}

// AntigravityWriteHook writes a hook script to the Antigravity hooks
// directory.
func AntigravityWriteHook(configDir, filename string, content []byte) (string, error) {
	hooksDir := filepath.Join(configDir, "hooks", "mnemon")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return "", err
	}
	hookPath := filepath.Join(hooksDir, filename)
	if err := writeExecutableFile(hookPath, content); err != nil {
		return "", err
	}
	return hookPath, nil
}

// AntigravityRegisterHooks registers the mnemon lifecycle hooks in
// hooks.json under the "mnemon" hook definition, preserving any other hook
// definitions the user already has. Re-running replaces the mnemon entry, so
// registration is idempotent.
func AntigravityRegisterHooks(configDir string) (string, error) {
	return antigravityRegisterHooks(configDir, runtime.GOOS)
}

func antigravityRegisterHooks(configDir, goos string) (string, error) {
	hooksDir := filepath.Join(configDir, "hooks", "mnemon")
	absHooksDir, err := filepath.Abs(hooksDir)
	if err != nil {
		return "", err
	}
	hooksPath := filepath.Join(configDir, "hooks.json")
	data, err := ReadJSONFile(hooksPath)
	if err != nil {
		return "", err
	}
	addAntigravityHooks(data, absHooksDir, goos)
	if err := WriteJSONFile(hooksPath, data); err != nil {
		return "", err
	}
	return hooksPath, nil
}

// AntigravityEject removes the mnemon skill, hook scripts, and the "mnemon"
// hook definition from hooks.json, leaving other skills and hook definitions
// untouched.
func AntigravityEject(configDir string) []error {
	var errs []error

	fmt.Printf("\nRemoving Antigravity integration (%s)...\n", configDir)

	hooksDir := filepath.Join(configDir, "hooks", "mnemon")
	if err := os.RemoveAll(hooksDir); err != nil {
		StatusError(1, 3, "Hooks", err)
		errs = append(errs, err)
	} else {
		StatusOK(1, 3, "Hooks", hooksDir+" removed")
	}
	removeIfEmpty(filepath.Join(configDir, "hooks"))

	hooksPath := filepath.Join(configDir, "hooks.json")
	data, err := ReadJSONFile(hooksPath)
	if err != nil {
		StatusError(2, 3, "Hooks config", err)
		errs = append(errs, err)
	} else {
		removeAntigravityHooks(data)
		if err := WriteOrRemoveJSONFile(hooksPath, data); err != nil {
			StatusError(2, 3, "Hooks config", err)
			errs = append(errs, err)
		} else {
			StatusOK(2, 3, "Hooks config", hooksPath+" cleaned")
		}
	}

	skillDir := filepath.Join(configDir, "skills", "mnemon")
	if err := os.RemoveAll(skillDir); err != nil {
		StatusError(3, 3, "Skill", err)
		errs = append(errs, err)
	} else {
		StatusOK(3, 3, "Skill", skillDir+" removed")
	}
	removeIfEmpty(filepath.Join(configDir, "skills"))
	removeIfEmpty(configDir)

	return errs
}

// addAntigravityHooks writes the "mnemon" hook definition. Antigravity's
// hooks.json maps named definitions to lifecycle events; SessionStart,
// PreInvocation, and Stop list handler objects directly under the event key.
func addAntigravityHooks(data map[string]interface{}, hooksDir, goos string) {
	data["mnemon"] = map[string]interface{}{
		"SessionStart": []interface{}{
			antigravityHookHandler(filepath.Join(hooksDir, antigravityHookFilename("prime", goos)), goos),
		},
		"PreInvocation": []interface{}{
			antigravityHookHandler(filepath.Join(hooksDir, antigravityHookFilename("remind", goos)), goos),
		},
		"Stop": []interface{}{
			antigravityHookHandler(filepath.Join(hooksDir, antigravityHookFilename("stop", goos)), goos),
		},
	}
}

// removeAntigravityHooks deletes the "mnemon" hook definition, but only when
// it actually points at mnemon hook scripts, so a user definition that
// happens to share the name is left alone.
func removeAntigravityHooks(data map[string]interface{}) {
	entry, ok := data["mnemon"]
	if !ok {
		return
	}
	if containsMnemonHookPath(entry) {
		delete(data, "mnemon")
	}
}

// containsMnemonHookPath reports whether any string in v references a mnemon
// hook script path (hooks/mnemon/... with either separator).
func containsMnemonHookPath(v interface{}) bool {
	switch val := v.(type) {
	case string:
		normalized := strings.ReplaceAll(val, "\\", "/")
		return strings.Contains(normalized, "hooks/mnemon/")
	case map[string]interface{}:
		for _, item := range val {
			if containsMnemonHookPath(item) {
				return true
			}
		}
	case []interface{}:
		for _, item := range val {
			if containsMnemonHookPath(item) {
				return true
			}
		}
	}
	return false
}

func antigravityHookFilename(base, goos string) string {
	if goos == "windows" {
		return base + ".ps1"
	}
	return base + ".sh"
}

// antigravityHookHandler builds one command handler. Antigravity runs the
// command through sh on macOS/Linux and cmd.exe on Windows, so the script is
// invoked through bash / PowerShell explicitly with a quoted absolute path.
func antigravityHookHandler(scriptPath, goos string) map[string]interface{} {
	command := "bash " + shellQuote(scriptPath)
	if goos == "windows" {
		command = "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File " + cmdQuote(scriptPath)
	}
	return map[string]interface{}{
		"type":    "command",
		"command": command,
		"timeout": 30,
	}
}

// shellQuote single-quotes s for POSIX sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// cmdQuote double-quotes s for cmd.exe.
func cmdQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}
