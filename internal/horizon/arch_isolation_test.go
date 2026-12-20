package horizon_test

import (
	"bytes"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const rootModulePath = "github.com/mnemon-dev/mnemon"

// TestArchIsolation enforces the Mnemon Horizon unidirectional DAG and strict
// domain isolation across cmd/memory, cmd/agency, cmd/horizon, and internal/horizon/...
func TestArchIsolation(t *testing.T) {
	repoRoot := findRepoRoot(t)
	importsByPkg := parseModuleImports(t, repoRoot)

	// 1. Retired packages must remain deleted.
	for _, retired := range []string{
		"internal/records",
		"internal/retrieval",
		"internal/safety",
		"internal/memoryagent",
		"internal/aml",
		"cmd/agency",
		"internal/agency",
		"internal/daemon",
		"cmd/mnemon-import",
		"pkg/markdowninput",
		"internal/horizon/aml",
	} {
		if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(retired))); !os.IsNotExist(err) {
			t.Errorf("retired package %q still exists on disk", retired)
		}
	}

	isHorizonPkg := func(pkg string) bool {
		return pkg == "cmd/horizon" || strings.HasPrefix(pkg, "cmd/horizon/") ||
			pkg == "cmd/mnemon-horizon" || strings.HasPrefix(pkg, "cmd/mnemon-horizon/") ||
			pkg == "internal/horizon" || strings.HasPrefix(pkg, "internal/horizon/")
	}
	isMemoryPkg := func(pkg string) bool {
		for _, prefix := range []string{"cmd/memory", "internal/memory"} {
			if pkg == prefix || strings.HasPrefix(pkg, prefix+"/") {
				return true
			}
		}
		return false
	}

	// 2. Mutual isolation between classic Memory and Horizon.
	for pkg, deps := range importsByPkg {
		if isMemoryPkg(pkg) {
			for _, dep := range deps {
				if isHorizonPkg(dep) {
					t.Errorf("domain leak: %q must NEVER import Horizon package %q", pkg, dep)
				}
			}
		}
		if isHorizonPkg(pkg) {
			for _, dep := range deps {
				if isMemoryPkg(dep) {
					t.Errorf("domain leak: Horizon package %q must NEVER import Memory package %q", pkg, dep)
				}
			}
		}
	}

	// 3. Storage, Views, index engine, and public session parsers must remain independent of LLM providers,
	// and pkg/{sessioninput,index} + cmd/mnemon-index must NEVER import internal/* packages.
	for _, zeroModelPkg := range []string{"internal/horizon/store", "internal/horizon/view", "pkg/sessioninput", "pkg/index", "cmd/mnemon-index"} {
		for _, dep := range importsByPkg[zeroModelPkg] {
			if dep == "internal/horizon/llm" || strings.HasPrefix(dep, "internal/horizon/llm/") {
				t.Errorf("zero-model violation: %q must NEVER import %q", zeroModelPkg, dep)
			}
		}
	}
	for _, connectorPkg := range []string{"pkg/sessioninput", "pkg/index", "cmd/mnemon-index"} {
		for _, dep := range importsByPkg[connectorPkg] {
			if strings.HasPrefix(dep, "internal/") || strings.HasPrefix(dep, "cmd/horizon") || strings.HasPrefix(dep, "cmd/mnemon-horizon") {
				t.Errorf("index isolation violation: %q must NEVER import engine internal/CLI package %q", connectorPkg, dep)
			}
		}
	}
	for _, connectorLib := range []string{"pkg/sessioninput", "pkg/index"} {
		if slices.Contains(importsByPkg["cmd/horizon"], connectorLib) {
			t.Errorf("engine decoupling violation: cmd/horizon must NEVER import %s", connectorLib)
		}
	}
	for pkg, deps := range importsByPkg {
		if isHorizonPkg(pkg) {
			for _, dep := range deps {
				if dep == "pkg/index" || strings.HasPrefix(dep, "pkg/index/") {
					t.Errorf("module boundary violation: Horizon package %q must NEVER import %q", pkg, dep)
				}
			}
		}
	}

	// 4. cmd/horizon must NEVER import internal/horizon/store directly.
	for _, dep := range importsByPkg["cmd/horizon"] {
		if dep == "internal/horizon/store" || strings.HasPrefix(dep, "internal/horizon/store/") {
			t.Errorf("CLI layer violation: cmd/horizon must NEVER import %q directly", dep)
		}
	}

	// 5. Strict unidirectional DAG ranks across Horizon packages (no cycles or upward imports).
	dagRank := map[string]int{
		"internal/localrpc":            0,
		"pkg/sessioninput":             0,
		"internal/horizon/safety":      1,
		"internal/horizon/llm":         2,
		"internal/horizon/store":       2,
		"internal/horizon/view":        3,
		"internal/horizon/consolidate": 4,
		"internal/horizon/retrieve":    5,
		"internal/horizon/workspace":   6,
		"internal/horizon/api":         7,
		"cmd/horizon":                  8,
		"cmd/mnemon-horizon":           9,
	}
	for pkg, rank := range dagRank {
		if pkg == "internal/localrpc" || pkg == "pkg/sessioninput" {
			continue
		}
		deps, ok := importsByPkg[pkg]
		if !ok {
			t.Errorf("expected Horizon DAG package %q not found", pkg)
			continue
		}
		for _, dep := range deps {
			depRank, known := dagRank[dep]
			if !known {
				t.Errorf("Horizon package %q imports unexpected internal package %q", pkg, dep)
				continue
			}
			if depRank >= rank {
				t.Errorf("DAG violation (upward/same-rank or cycle): %q (rank %d) imports %q (rank %d)", pkg, rank, dep, depRank)
			}
		}
	}

	// 7. Full module cycle detection via DFS over all internal/cmd packages.
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	state := map[string]int{}
	var stack []string
	var visit func(pkg string)
	visit = func(pkg string) {
		state[pkg] = visiting
		stack = append(stack, pkg)
		for _, dep := range importsByPkg[pkg] {
			switch state[dep] {
			case visiting:
				idx := slices.Index(stack, dep)
				cycle := append(slices.Clone(stack[idx:]), dep)
				t.Errorf("import cycle detected: %s", strings.Join(cycle, " -> "))
			case unvisited:
				visit(dep)
			}
		}
		stack = stack[:len(stack)-1]
		state[pkg] = visited
	}
	allPkgs := make([]string, 0, len(importsByPkg))
	for pkg := range importsByPkg {
		allPkgs = append(allPkgs, pkg)
	}
	slices.Sort(allPkgs)
	for _, pkg := range allPkgs {
		if state[pkg] == unvisited {
			visit(pkg)
		}
	}
}

func parseModuleImports(t *testing.T, repoRoot string) map[string][]string {
	t.Helper()
	fset := token.NewFileSet()
	sets := map[string]map[string]struct{}{}

	for _, top := range []string{"cmd", "internal", "pkg"} {
		base := filepath.Join(repoRoot, top)
		err := filepath.WalkDir(base, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				if entry.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				return nil
			}
			relDir, err := filepath.Rel(repoRoot, filepath.Dir(path))
			if err != nil {
				return err
			}
			pkg := filepath.ToSlash(relDir)
			if sets[pkg] == nil {
				sets[pkg] = map[string]struct{}{}
			}
			file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			prefix := rootModulePath + "/"
			for _, imp := range file.Imports {
				impPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					return err
				}
				if strings.HasPrefix(impPath, prefix) {
					dep := strings.TrimPrefix(impPath, prefix)
					if dep != pkg {
						sets[pkg][dep] = struct{}{}
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", base, err)
		}
	}

	out := make(map[string][]string, len(sets))
	for pkg, depSet := range sets {
		deps := make([]string, 0, len(depSet))
		for dep := range depSet {
			deps = append(deps, dep)
		}
		slices.Sort(deps)
		out[pkg] = deps
	}
	return out
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	_, src, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	for dir := filepath.Dir(src); ; dir = filepath.Dir(dir) {
		raw, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil && bytes.Contains(raw, []byte("module "+rootModulePath+"\n")) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("go.mod root not found from %s", src)
		}
	}
}
