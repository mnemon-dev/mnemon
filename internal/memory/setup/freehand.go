// not Bend: filesystem adapter for upstream Mnemon's Go setup package.

package setup

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/mnemon-dev/mnemon/internal/memory/setup/assets"
)

// FreehandGlobalDir matches Freehand's profile, including isolated profiles.
func FreehandGlobalDir() string {
	if dir := os.Getenv("FREEHAND_HOME"); dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return ""
		}
		return abs
	}
	if home := HomeDir(); home != "" {
		return filepath.Join(home, ".freehand")
	}
	return ""
}

func detectFreehand(global bool) Environment {
	profile := FreehandGlobalDir()
	env := Environment{Name: "freehand", Display: "Freehand", ConfigDir: ".freehand"}
	if global {
		env.ConfigDir = profile
	}
	if bin, err := exec.LookPath("freehand"); err == nil {
		env.BinPath = bin
		if out, err := exec.Command(bin, "--version").Output(); err == nil {
			env.Version = cleanVersion(strings.TrimSpace(string(out)))
		}
	}
	info, err := os.Stat(profile)
	env.Detected = env.BinPath != "" || (err == nil && info.IsDir())
	if env.ConfigDir != "" {
		info, err = os.Stat(freehandSkillPath(env.ConfigDir))
		env.Installed = err == nil && info.Mode().IsRegular()
	}
	return env
}

func freehandSkillPath(dir string) string {
	return filepath.Join(dir, "skills", "mnemon", "SKILL.md")
}

// Freehand can share AGENTS.md and skills with other hosts. Never follow a
// link into another installation or replace a skill we don't own.
func checkFreehandSkill(dir string) (path string, installed bool, err error) {
	if dir == "" {
		return "", false, fmt.Errorf("cannot locate Freehand profile; set FREEHAND_HOME")
	}
	if dir == ".freehand" && (canonicalPath(".") == canonicalPath(HomeDir()) || canonicalPath(dir) == canonicalPath(FreehandGlobalDir())) {
		return "", false, fmt.Errorf("not a Freehand project directory; use --global for the user profile")
	}
	path = freehandSkillPath(dir)
	for _, p := range []string{dir, filepath.Join(dir, "skills"), filepath.Dir(path), path} {
		info, err := os.Lstat(p)
		if os.IsNotExist(err) {
			return path, false, nil
		}
		if err != nil {
			return "", false, err
		}
		if info.Mode()&os.ModeSymlink != 0 || (p == path && !info.Mode().IsRegular()) {
			return "", false, fmt.Errorf("refusing to modify Freehand skill through %s", p)
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(len(assets.FreehandSkill))+1))
	if err != nil {
		return "", false, err
	}
	if !bytes.Equal(data, assets.FreehandSkill) {
		return "", false, fmt.Errorf("%s differs from the bundled skill; move it aside first", path)
	}
	return path, true, nil
}

// FreehandWriteSkill installs the bundled skill or accepts an identical copy.
func FreehandWriteSkill(dir string) (string, error) {
	path, installed, err := checkFreehandSkill(dir)
	if err != nil || installed {
		return path, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	_, err = f.Write(assets.FreehandSkill)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

// FreehandEject removes only the unmodified skill, leaving profile data intact.
func FreehandEject(dir string) error {
	path, installed, err := checkFreehandSkill(dir)
	if err != nil || !installed {
		return err
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	removeIfEmpty(filepath.Dir(path))
	removeIfEmpty(filepath.Join(dir, "skills"))
	return nil
}
