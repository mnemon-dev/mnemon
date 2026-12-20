package index

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mnemon-dev/mnemon/pkg/internal/fileidentity"
)

type WorkspaceFilter struct {
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

func (s Scope) history() bool {
	return s.All || s.Workspaces != nil
}

func (s Scope) workspacePredicate(column string) string {
	if s.Workspaces != nil {
		return s.Workspaces.predicate(column, "")
	}
	if s.All {
		return "1"
	}
	if roots := cwdVariants(s.CWD); len(roots) > 0 {
		return fmt.Sprintf("%s IN (%s)", column, sqlInList(roots))
	}
	return "0"
}

func (f WorkspaceFilter) key() string {
	roots := func(raw []string) string {
		v := slices.Clone(raw)
		slices.Sort(v)
		return strings.Join(slices.Compact(v), "\x00")
	}
	return fmt.Sprintf("workspaces:%x", sha256.Sum256([]byte(roots(f.Include)+"\x00\x00"+roots(f.Exclude))))
}

func underRoot(column, root string) string {
	sep := string(filepath.Separator)
	if fileidentity.ImportedPOSIX(root) {
		sep = "/"
	}
	prefix := strings.TrimRight(root, sep) + sep
	return fmt.Sprintf("instr(%s,%s)=1", column, sqlInList([]string{prefix}))
}

func (f WorkspaceFilter) predicate(cwd, docPath string) string {
	match := func(roots []string) string {
		var parts, keys []string
		for _, root := range roots {
			if !filepath.IsAbs(root) && !fileidentity.ImportedPOSIX(root) {
				continue
			}
			for _, path := range cwdVariants(root) {
				keys = append(keys, path)
				parts = append(parts, underRoot(cwd, path))
				if docPath != "" {
					parts = append(parts, underRoot(docPath, path))
				}
			}
		}
		if len(keys) == 0 {
			return "0"
		}
		parts = append(parts, cwd+" IN ("+sqlInList(keys)+")")
		return "(" + strings.Join(parts, " OR ") + ")"
	}
	if len(f.Include) == 0 && len(f.Exclude) == 0 {
		return "0"
	}
	condition := "1"
	if len(f.Include) > 0 {
		condition = match(f.Include)
	}
	if len(f.Exclude) > 0 {
		condition += " AND NOT " + match(f.Exclude)
	}
	return condition
}

func (s Scope) docPredicate(alias string) string {
	key := alias + "workspace_key"
	if s.Workspaces != nil {
		return s.Workspaces.predicate(key, alias+"path")
	}
	if !s.All && s.CWD != "" {
		roots := cwdVariants(s.CWD)
		var paths []string
		for _, root := range roots {
			paths = append(paths, underRoot(alias+"path", root))
		}
		if len(paths) == 0 {
			return "0"
		}
		return fmt.Sprintf("(%s IN (%s) OR (%s IN (%s) AND (%s)))", key, sqlInList(roots), key, sqlInList([]string{"", DeriveWorkspaceKey(s.CWD)}), strings.Join(paths, " OR "))
	}
	return "1"
}
