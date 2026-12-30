package setup

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/memory/setup/assets"
)

func noBinaryLookPath(string) (string, error) {
	return "", exec.ErrNotFound
}

func TestAntigravityGlobalDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	want := filepath.Join(home, ".gemini", "config")
	if got := AntigravityGlobalDir(); got != want {
		t.Fatalf("AntigravityGlobalDir() = %q, want %q", got, want)
	}
}

func TestAntigravityPromptsPreserveOtherHostsInEitherSetupOrder(t *testing.T) {
	for _, tc := range []struct {
		name             string
		antigravityFirst bool
	}{
		{"Antigravity then Claude", true},
		{"Claude then Antigravity", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := t.TempDir()
			t.Setenv("MNEMON_DATA_DIR", data)

			writers := []func() (string, error){WritePromptFiles, AntigravityWritePromptFiles}
			if tc.antigravityFirst {
				writers[0], writers[1] = writers[1], writers[0]
			}
			for _, write := range writers {
				if _, err := write(); err != nil {
					t.Fatal(err)
				}
			}

			for rel, want := range map[string][]byte{
				"guide.md":             assets.ClaudeGuide,
				"skill.md":             assets.ClaudeSkill,
				"antigravity/guide.md": assets.AntigravityGuide,
				"antigravity/skill.md": assets.AntigravitySkill,
			} {
				got, err := os.ReadFile(filepath.Join(data, "prompt", filepath.FromSlash(rel)))
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("%s changed across host setup: err=%v", rel, err)
				}
			}
		})
	}
}

func TestAntigravityPromptsDefaultToHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MNEMON_DATA_DIR", "")

	got, err := AntigravityWritePromptFiles()
	want := filepath.Join(home, ".mnemon", "prompt", "antigravity")
	if err != nil || got != want {
		t.Fatalf("AntigravityWritePromptFiles() = %q, err=%v; want %q", got, err, want)
	}
	for name, wantBody := range map[string][]byte{
		"guide.md": assets.AntigravityGuide,
		"skill.md": assets.AntigravitySkill,
	} {
		body, err := os.ReadFile(filepath.Join(want, name))
		if err != nil || !bytes.Equal(body, wantBody) {
			t.Fatalf("prompt/%s mismatch: err=%v", name, err)
		}
	}
}

func TestDetectAntigravityBareGeminiDirNoFalsePositive(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	t.Chdir(work)

	geminiDir := filepath.Join(home, ".gemini")
	if err := os.MkdirAll(geminiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(geminiDir, "settings.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, goos := range []string{"linux", "darwin", "windows"} {
		for _, global := range []bool{false, true} {
			env := detectAntigravityWith(antigravityProbe{
				home:          home,
				localAppData:  t.TempDir(),
				systemAppsDir: t.TempDir(),
				goos:          goos,
				lookPath:      noBinaryLookPath,
			}, global)
			if env.Detected || env.Installed || env.BinPath != "" {
				t.Fatalf("bare ~/.gemini falsely detected on %s (global=%v): %+v", goos, global, env)
			}
			wantDir := ".agents"
			if global {
				wantDir = filepath.Join(home, ".gemini", "config")
			}
			if env.ConfigDir != wantDir {
				t.Fatalf("ConfigDir = %q, want %q", env.ConfigDir, wantDir)
			}
		}
	}
}

func TestDetectAntigravityStateDirs(t *testing.T) {
	for _, sub := range []string{"config", "antigravity", "antigravity-cli", "antigravity-ide"} {
		t.Run(sub, func(t *testing.T) {
			home := t.TempDir()
			t.Chdir(t.TempDir())
			if err := os.MkdirAll(filepath.Join(home, ".gemini", sub), 0o755); err != nil {
				t.Fatal(err)
			}
			env := detectAntigravityWith(antigravityProbe{
				home:          home,
				localAppData:  t.TempDir(),
				systemAppsDir: t.TempDir(),
				goos:          "linux",
				lookPath:      noBinaryLookPath,
			}, false)
			if !env.Detected {
				t.Fatalf("expected ~/.gemini/%s to detect Antigravity: %+v", sub, env)
			}
			if env.BinPath != "" {
				t.Fatalf("state dir detection must not set BinPath: %q", env.BinPath)
			}
			if env.Installed {
				t.Fatalf("empty state dir must not mark Installed: %+v", env)
			}
		})
	}
}

func TestDetectAntigravityDesktopApps(t *testing.T) {
	t.Run("windows desktop app", func(t *testing.T) {
		t.Chdir(t.TempDir())
		localAppData := t.TempDir()
		exe := filepath.Join(localAppData, "Programs", "antigravity", "Antigravity.exe")
		if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(exe, []byte("stub"), 0o644); err != nil {
			t.Fatal(err)
		}
		env := detectAntigravityWith(antigravityProbe{
			home:         t.TempDir(),
			localAppData: localAppData,
			goos:         "windows",
			lookPath:     noBinaryLookPath,
		}, false)
		if !env.Detected {
			t.Fatalf("expected Windows Antigravity.exe to detect: %+v", env)
		}
		if env.BinPath != "" {
			t.Fatalf("Electron desktop app must not set BinPath: %q", env.BinPath)
		}
	})

	t.Run("darwin system app", func(t *testing.T) {
		t.Chdir(t.TempDir())
		appsDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(appsDir, "Antigravity.app"), 0o755); err != nil {
			t.Fatal(err)
		}
		env := detectAntigravityWith(antigravityProbe{
			home:          t.TempDir(),
			systemAppsDir: appsDir,
			goos:          "darwin",
			lookPath:      noBinaryLookPath,
		}, false)
		if !env.Detected || env.BinPath != "" {
			t.Fatalf("expected macOS /Applications/Antigravity.app detection without BinPath: %+v", env)
		}
	})

	t.Run("darwin user app", func(t *testing.T) {
		t.Chdir(t.TempDir())
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, "Applications", "Antigravity.app"), 0o755); err != nil {
			t.Fatal(err)
		}
		env := detectAntigravityWith(antigravityProbe{
			home:          home,
			systemAppsDir: t.TempDir(),
			goos:          "darwin",
			lookPath:      noBinaryLookPath,
		}, false)
		if !env.Detected || env.BinPath != "" {
			t.Fatalf("expected macOS ~/Applications/Antigravity.app detection without BinPath: %+v", env)
		}
	})

	t.Run("linux desktop app", func(t *testing.T) {
		t.Chdir(t.TempDir())
		env := detectAntigravityWith(antigravityProbe{
			home: t.TempDir(),
			goos: "linux",
			lookPath: func(name string) (string, error) {
				if name == "antigravity-app" {
					return "/usr/bin/antigravity-app", nil
				}
				return "", exec.ErrNotFound
			},
		}, false)
		if !env.Detected || env.BinPath != "" {
			t.Fatalf("expected Linux antigravity-app detection without BinPath: %+v", env)
		}
	})
}

func TestDetectAntigravityCLI(t *testing.T) {
	t.Run("PATH agy", func(t *testing.T) {
		t.Chdir(t.TempDir())
		env := detectAntigravityWith(antigravityProbe{
			home: t.TempDir(),
			goos: "linux",
			lookPath: func(name string) (string, error) {
				if name == "agy" {
					return "/usr/local/bin/agy", nil
				}
				return "", exec.ErrNotFound
			},
		}, false)
		if !env.Detected || env.BinPath != "/usr/local/bin/agy" {
			t.Fatalf("expected PATH agy detection: %+v", env)
		}
	})

	t.Run("windows fallback agy.exe", func(t *testing.T) {
		t.Chdir(t.TempDir())
		localAppData := t.TempDir()
		bin := filepath.Join(localAppData, "agy", "bin", "agy.exe")
		if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, []byte("stub"), 0o644); err != nil {
			t.Fatal(err)
		}
		env := detectAntigravityWith(antigravityProbe{
			home:         t.TempDir(),
			localAppData: localAppData,
			goos:         "windows",
			lookPath:     noBinaryLookPath,
		}, false)
		if !env.Detected || env.BinPath != bin {
			t.Fatalf("expected Windows fallback agy.exe detection: %+v", env)
		}
	})

	t.Run("unix fallback agy", func(t *testing.T) {
		t.Chdir(t.TempDir())
		home := t.TempDir()
		bin := filepath.Join(home, ".local", "bin", "agy")
		if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		env := detectAntigravityWith(antigravityProbe{
			home:     home,
			goos:     "linux",
			lookPath: noBinaryLookPath,
		}, false)
		if !env.Detected || env.BinPath != bin {
			t.Fatalf("expected Unix fallback ~/.local/bin/agy detection: %+v", env)
		}
	})
}

func TestDetectAntigravityInstalled(t *testing.T) {
	t.Run("local skill marks installed and detected", func(t *testing.T) {
		work := t.TempDir()
		t.Chdir(work)
		if _, err := AntigravityWriteSkill(".agents"); err != nil {
			t.Fatal(err)
		}
		env := detectAntigravityWith(antigravityProbe{
			home:          t.TempDir(),
			localAppData:  t.TempDir(),
			systemAppsDir: t.TempDir(),
			goos:          "linux",
			lookPath:      noBinaryLookPath,
		}, false)
		if !env.Installed || !env.Detected {
			t.Fatalf("expected installed local skill to set Installed and Detected: %+v", env)
		}
	})

	t.Run("local hooks.json mnemon key marks installed and detected", func(t *testing.T) {
		work := t.TempDir()
		t.Chdir(work)
		if _, err := antigravityRegisterHooks(".agents", HookSelection{}, "linux"); err != nil {
			t.Fatal(err)
		}
		env := detectAntigravityWith(antigravityProbe{
			home:          t.TempDir(),
			localAppData:  t.TempDir(),
			systemAppsDir: t.TempDir(),
			goos:          "linux",
			lookPath:      noBinaryLookPath,
		}, false)
		if !env.Installed || !env.Detected {
			t.Fatalf("expected hooks.json mnemon entry to set Installed and Detected: %+v", env)
		}
	})

	t.Run("unrelated hooks.json does not mark installed", func(t *testing.T) {
		work := t.TempDir()
		t.Chdir(work)
		if err := WriteJSONFile(filepath.Join(".agents", "hooks.json"), map[string]interface{}{
			"linter": map[string]interface{}{"enabled": true},
		}); err != nil {
			t.Fatal(err)
		}
		env := detectAntigravityWith(antigravityProbe{
			home:          t.TempDir(),
			localAppData:  t.TempDir(),
			systemAppsDir: t.TempDir(),
			goos:          "linux",
			lookPath:      noBinaryLookPath,
		}, false)
		if env.Installed || env.Detected {
			t.Fatalf("unrelated hooks.json must not mark installed/detected: %+v", env)
		}
	})

	t.Run("global hooks.json mnemon key marks installed", func(t *testing.T) {
		home := t.TempDir()
		t.Chdir(t.TempDir())
		globalDir := filepath.Join(home, ".gemini", "config")
		if _, err := antigravityRegisterHooks(globalDir, HookSelection{Remind: true}, "linux"); err != nil {
			t.Fatal(err)
		}
		env := detectAntigravityWith(antigravityProbe{
			home:          home,
			localAppData:  t.TempDir(),
			systemAppsDir: t.TempDir(),
			goos:          "linux",
			lookPath:      noBinaryLookPath,
		}, true)
		if !env.Installed || !env.Detected || env.ConfigDir != globalDir {
			t.Fatalf("expected global hooks.json detection: %+v", env)
		}
	})
}

func TestAntigravityRegisterHooksPreservesUnrelatedAndIdempotentlyUpdates(t *testing.T) {
	dir := t.TempDir()
	hooksPath := filepath.Join(dir, "hooks.json")
	if err := os.WriteFile(hooksPath, []byte(`{
  // Unrelated named hook with trailing commas
  "linter": {
    "enabled": true,
    "Stop": [
      {
        "type": "command",
        "command": "sh ./hooks/lint.sh",
        "timeout": 15,
      },
    ],
  },
  "mnemon": {
    "enabled": false,
    "SessionStart": [
      {"type": "command", "command": "sh ./hooks/mnemon/old.sh"},
    ],
  },
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := antigravityRegisterHooks(dir, HookSelection{Remind: true, Nudge: true}, "linux"); err != nil {
		t.Fatalf("register hooks: %v", err)
	}

	data, err := ReadJSONFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json: %v", err)
	}
	if _, ok := data["version"]; ok {
		t.Fatalf("Antigravity hooks.json must not include top-level version: %#v", data)
	}
	if _, ok := data["linter"]; !ok {
		t.Fatalf("unrelated top-level hook should be preserved: %#v", data)
	}

	mnemon, ok := data["mnemon"].(map[string]interface{})
	if !ok {
		t.Fatalf("missing mnemon hook spec: %#v", data)
	}
	if mnemon["enabled"] != true {
		t.Fatalf("mnemon.enabled = %#v, want true", mnemon["enabled"])
	}

	wantCmds := map[string]string{
		"SessionStart":  "sh ./hooks/mnemon/prime.sh",
		"PreInvocation": "sh ./hooks/mnemon/remind.sh",
		"Stop":          "sh ./hooks/mnemon/stop.sh",
	}
	for event, wantCmd := range wantCmds {
		assertAntigravityFlatHandler(t, mnemon, event, wantCmd)
	}

	// Re-run with optional hooks deselected: PreInvocation and Stop must be removed.
	if _, err := antigravityRegisterHooks(dir, HookSelection{Remind: false, Nudge: false}, "linux"); err != nil {
		t.Fatalf("re-register hooks: %v", err)
	}
	data, err = ReadJSONFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json after update: %v", err)
	}
	if _, ok := data["linter"]; !ok {
		t.Fatalf("unrelated hook lost on re-register: %#v", data)
	}
	mnemon = data["mnemon"].(map[string]interface{})
	assertAntigravityFlatHandler(t, mnemon, "SessionStart", "sh ./hooks/mnemon/prime.sh")
	for _, removed := range []string{"PreInvocation", "Stop"} {
		if _, ok := mnemon[removed]; ok {
			t.Fatalf("%s should be removed when deselected: %#v", removed, mnemon)
		}
	}
}

func TestAntigravityRegisterHooksWindowsPowerShell(t *testing.T) {
	dir := t.TempDir()
	if _, err := antigravityRegisterHooks(dir, HookSelection{Remind: true, Nudge: true}, "windows"); err != nil {
		t.Fatalf("register windows hooks: %v", err)
	}

	data, err := ReadJSONFile(filepath.Join(dir, "hooks.json"))
	if err != nil {
		t.Fatalf("read hooks.json: %v", err)
	}
	mnemon := data["mnemon"].(map[string]interface{})
	wantCmds := map[string]string{
		"SessionStart":  "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File ./hooks/mnemon/prime.ps1",
		"PreInvocation": "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File ./hooks/mnemon/remind.ps1",
		"Stop":          "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File ./hooks/mnemon/stop.ps1",
	}
	for event, wantCmd := range wantCmds {
		assertAntigravityFlatHandler(t, mnemon, event, wantCmd)
	}
}

func assertAntigravityFlatHandler(t *testing.T, spec map[string]interface{}, event, wantCmd string) {
	t.Helper()
	arr, ok := spec[event].([]interface{})
	if !ok || len(arr) != 1 {
		t.Fatalf("%s = %#v, want 1-element array", event, spec[event])
	}
	handler, ok := arr[0].(map[string]interface{})
	if !ok {
		t.Fatalf("%s[0] = %#v, want object", event, arr[0])
	}
	if len(handler) != 3 {
		t.Fatalf("%s[0] must be flat handler with exactly 3 keys (type, command, timeout), got %#v", event, handler)
	}
	for _, forbidden := range []string{"matcher", "hooks", "loop_limit", "version"} {
		if _, exists := handler[forbidden]; exists {
			t.Fatalf("%s[0] must not contain %q: %#v", event, forbidden, handler)
		}
	}
	if handler["type"] != "command" || handler["command"] != wantCmd || handler["timeout"] != float64(30) {
		t.Fatalf("%s[0] = %#v, want command=%q timeout=30", event, handler, wantCmd)
	}
}

func TestAntigravityEjectPreservesUnrelatedFilesAndHooks(t *testing.T) {
	dir := t.TempDir()
	if _, err := AntigravityWriteSkill(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := AntigravityWriteHook(dir, "prime.sh", []byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(dir, "hooks.json")
	if err := WriteJSONFile(hooksPath, map[string]interface{}{
		"custom": map[string]interface{}{
			"enabled": true,
			"Stop": []interface{}{
				map[string]interface{}{"type": "command", "command": "sh ./hooks/custom/check.sh", "timeout": 10},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := antigravityRegisterHooks(dir, HookSelection{Remind: true, Nudge: true}, "linux"); err != nil {
		t.Fatal(err)
	}

	customSkill := filepath.Join(dir, "skills", "custom", "SKILL.md")
	customHook := filepath.Join(dir, "hooks", "custom", "check.sh")
	for _, p := range []string{customSkill, customHook} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("keep\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if errs := AntigravityEject(dir); len(errs) > 0 {
		t.Fatalf("AntigravityEject errors: %v", errs)
	}

	for _, removed := range []string{
		filepath.Join(dir, "skills", "mnemon"),
		filepath.Join(dir, "hooks", "mnemon"),
	} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("%s should be removed, err=%v", removed, err)
		}
	}
	for _, kept := range []string{customSkill, customHook, dir} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("%s should be preserved: %v", kept, err)
		}
	}

	data, err := ReadJSONFile(hooksPath)
	if err != nil {
		t.Fatalf("read hooks.json after eject: %v", err)
	}
	if _, ok := data["mnemon"]; ok {
		t.Fatalf("mnemon key should be removed from hooks.json: %#v", data)
	}
	if _, ok := data["custom"]; !ok {
		t.Fatalf("custom key should be preserved in hooks.json: %#v", data)
	}
}

func TestAntigravityEjectDeletesHooksJSONWhenOnlyMnemonPresent(t *testing.T) {
	t.Run("non-empty configDir preserved", func(t *testing.T) {
		base := t.TempDir()
		configDir := filepath.Join(base, ".agents")
		if _, err := AntigravityWriteSkill(configDir); err != nil {
			t.Fatal(err)
		}
		if _, err := AntigravityWriteHook(configDir, "prime.sh", []byte("#!/bin/sh\n")); err != nil {
			t.Fatal(err)
		}
		if _, err := antigravityRegisterHooks(configDir, HookSelection{Remind: true, Nudge: true}, "linux"); err != nil {
			t.Fatal(err)
		}
		unrelated := filepath.Join(configDir, "other.json")
		if err := os.WriteFile(unrelated, []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}

		if errs := AntigravityEject(configDir); len(errs) > 0 {
			t.Fatalf("AntigravityEject errors: %v", errs)
		}
		if _, err := os.Stat(filepath.Join(configDir, "hooks.json")); !os.IsNotExist(err) {
			t.Fatalf("hooks.json should be deleted when empty, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(configDir, "hooks")); !os.IsNotExist(err) {
			t.Fatalf("empty hooks dir should be removed, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(configDir, "skills")); !os.IsNotExist(err) {
			t.Fatalf("empty skills dir should be removed, err=%v", err)
		}
		if _, err := os.Stat(unrelated); err != nil {
			t.Fatalf("non-empty configDir contents must be preserved: %v", err)
		}
	})

	t.Run("empty configDir cleaned up", func(t *testing.T) {
		base := t.TempDir()
		configDir := filepath.Join(base, ".agents")
		if _, err := AntigravityWriteSkill(configDir); err != nil {
			t.Fatal(err)
		}
		if _, err := antigravityRegisterHooks(configDir, HookSelection{}, "linux"); err != nil {
			t.Fatal(err)
		}

		if errs := AntigravityEject(configDir); len(errs) > 0 {
			t.Fatalf("AntigravityEject errors: %v", errs)
		}
		if _, err := os.Stat(filepath.Join(configDir, "hooks.json")); !os.IsNotExist(err) {
			t.Fatalf("hooks.json should be deleted, err=%v", err)
		}
		if _, err := os.Stat(configDir); !os.IsNotExist(err) {
			t.Fatalf("empty configDir should be removed, err=%v", err)
		}
	})
}
