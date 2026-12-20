package fileidentity

import (
	"path"
	"path/filepath"
	"strings"
)

// ImportedPOSIX reports an absolute POSIX session path on Windows. UNC
// paths start with two slashes and retain the host's native handling.
func ImportedPOSIX(name string) bool {
	return filepath.Separator != '/' && strings.HasPrefix(name, "/") && !strings.HasPrefix(name, "//")
}

// CleanWorkspace preserves the path syntax of a session imported from
// another host so parsing, ingestion and scoped lookup agree.
func CleanWorkspace(name string) string {
	if ImportedPOSIX(name) {
		return path.Clean(name)
	}
	return filepath.Clean(name)
}
