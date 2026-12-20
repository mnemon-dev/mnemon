package store

import (
	"net/url"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
)

func SQLiteURI(path string, query url.Values) string {
	return safety.SQLiteURI(path, query)
}

func sqliteURI(path string, windows bool, query url.Values) string {
	return safety.SQLiteURIForHost(path, windows, query)
}
