package fileidentity

import (
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
)

// URI returns an escaped file URL for a local path and an already encoded query.
func URI(name, rawQuery string) string {
	if abs, err := filepath.Abs(name); err == nil {
		name = abs
	}
	return fileURI(name, rawQuery, runtime.GOOS == "windows")
}

func fileURI(name, rawQuery string, windows bool) string {
	if windows {
		name = strings.ReplaceAll(name, `\`, "/")
		// Keep the drive in the path. SQLite treats file://D:/... as an
		// invalid authority rather than the local file on drive D.
		if len(name) >= 2 && name[1] == ':' {
			name = "/" + name
		}
	}
	return (&url.URL{Scheme: "file", Path: name, RawQuery: rawQuery}).String()
}
