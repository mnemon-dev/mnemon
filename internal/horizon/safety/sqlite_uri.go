package safety

import (
	"net/url"
	"runtime"
	"strings"
)

// SQLiteURI returns the file: URI under which SQLite opens path with query
// parameters across POSIX and Windows hosts.
func SQLiteURI(path string, query url.Values) string {
	return SQLiteURIForHost(path, runtime.GOOS == "windows", query)
}

// SQLiteURIForHost builds the file: URI for Windows or POSIX path syntax.
func SQLiteURIForHost(path string, windows bool, query url.Values) string {
	if windows {
		path = strings.ReplaceAll(path, `\`, "/")
		if hasDrive(path) {
			path = "/" + path
		}
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}
	return u.String()
}

func hasDrive(path string) bool {
	return len(path) >= 2 && path[1] == ':' && (path[0] >= 'a' && path[0] <= 'z' || path[0] >= 'A' && path[0] <= 'Z')
}
