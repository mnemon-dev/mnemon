// not Bend: check upstream Mnemon's Go adapter against real filesystem entries.

package setup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFreehandDetection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", "")
	t.Setenv("FREEHAND_HOME", "")
	t.Chdir(t.TempDir())
	profile := filepath.Join(home, ".freehand")
	if env := detectFreehand(true); env.Detected || env.Installed || env.ConfigDir != profile {
		t.Fatalf("absent profile: %+v", env)
	}
	if err := os.Mkdir(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	local := detectFreehand(false)
	if !local.Detected || local.Installed || local.ConfigDir != ".freehand" {
		t.Fatalf("local detection: %+v", local)
	}
	if _, err := FreehandWriteSkill(local.ConfigDir); err != nil {
		t.Fatal(err)
	}
	if !detectFreehand(false).Installed || detectFreehand(true).Installed {
		t.Fatal("local skill should only count for project scope")
	}
	t.Setenv("FREEHAND_HOME", filepath.Join(home, "another profile"))
	if detectFreehand(true).Detected {
		t.Fatal("isolated profile inherited default profile detection")
	}
}

func TestFreehandPreservesCustomFiles(t *testing.T) {
	dir := t.TempDir()
	path, err := FreehandWriteSkill(dir)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(path), "notes.md")
	if err := os.WriteFile(other, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := FreehandEject(dir); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != "mine" {
		t.Fatalf("sibling file lost: %v", err)
	}
	if err := os.WriteFile(path, []byte("custom skill"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := FreehandWriteSkill(dir); err == nil {
		t.Fatal("accepted replacement of a different skill")
	}
	if err := FreehandEject(dir); err == nil {
		t.Fatal("accepted removal of a different skill")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "custom skill" {
		t.Fatalf("custom skill lost: %v", err)
	}
}

func TestFreehandLocalCannotModifyProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("FREEHAND_HOME", "")
	t.Chdir(home)
	if _, err := FreehandWriteSkill(".freehand"); err == nil {
		t.Fatal("project setup in the home directory would install globally")
	}
	profile := FreehandGlobalDir()
	path, err := FreehandWriteSkill(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := FreehandEject(".freehand"); err == nil {
		t.Fatal("project eject in the home directory would remove the global skill")
	}
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(profile, "skills"), filepath.Join(dir, "skills")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := FreehandEject(dir); err == nil {
		t.Fatal("eject followed a shared skills symlink")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}
