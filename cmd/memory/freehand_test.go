// not Bend: exercise upstream Mnemon's Go CLI dispatch and real filesystem.

package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/memory/setup"
	"github.com/mnemon-dev/mnemon/internal/memory/store"
)

func TestSetupTargetNames(t *testing.T) {
	t.Setenv("PATH", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	t.Chdir(t.TempDir())
	envs := setup.DetectEnvironments(false)
	if len(envs) != len(setupTargets) {
		t.Fatalf("%d environment detectors for %d targets", len(envs), len(setupTargets))
	}
	seen := map[string]bool{}
	for i, env := range envs {
		if seen[env.Name] || env.Name != setupTargets[i] {
			t.Fatalf("duplicate or mismatched target %q at position %d, want %q", env.Name, i, setupTargets[i])
		}
		seen[env.Name] = true
	}
}

func TestFreehandSetup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", "")
	t.Chdir(t.TempDir())
	profile := filepath.Join(home, "test profile")
	t.Setenv("FREEHAND_HOME", profile)
	previousTarget, previousYes, previousGlobal, previousEject, previousData := setupTarget, setupYes, setupGlobal, setupEject, dataDir
	t.Cleanup(func() {
		setupTarget, setupYes, setupGlobal, setupEject, dataDir = previousTarget, previousYes, previousGlobal, previousEject, previousData
	})
	setupTarget, setupYes, dataDir = "freehand", true, t.TempDir()
	run := func(global, eject bool) {
		t.Helper()
		setupGlobal, setupEject = global, eject
		if err := runSetup(setupCmd, nil); err != nil {
			t.Fatalf("global=%t eject=%t: %v", global, eject, err)
		}
	}
	const instructions = "<!-- mnemon:start -->shared<!-- mnemon:end -->"
	if err := os.WriteFile("AGENTS.md", []byte(instructions), 0o600); err != nil {
		t.Fatal(err)
	}
	run(false, false)
	run(false, false)
	if !store.StoreExists(dataDir, store.DefaultStoreName) {
		t.Fatal("setup did not initialize the default memory store")
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatalf("local setup touched the user profile: %v", err)
	}
	run(true, false)
	run(false, true)
	run(false, true)
	if _, err := os.Stat(filepath.Join(".freehand", "skills", "mnemon", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("local skill after eject: %v", err)
	}
	path := filepath.Join(profile, "skills", "mnemon", "SKILL.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Git can check out the embedded Markdown with CRLF on Windows.
	skill := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if !strings.HasPrefix(skill, "---\nname: mnemon\ndescription: ") || !strings.Contains(skill, "mnemon recall") {
		t.Fatal("expected a discoverable Freehand skill with recall guidance")
	}
	run(true, true)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("global skill after eject: %v", err)
	}
	if got, err := os.ReadFile("AGENTS.md"); err != nil || string(got) != instructions {
		t.Fatalf("setup changed shared instructions: %v", err)
	}
}
