// Run this file inside a temporary clone of AgentsView v0.48.0 to invoke its
// own discovery and parsers. Only identity and provenance enter the output.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

type selected struct {
	ID           string              `json:"id"`
	Roots        []string            `json:"roots"`
	MetadataDirs map[string][]string `json:"metadata_dirs,omitempty"`
}

type identity struct{ ID, File, Parent, Relation string }

type result struct {
	Format      string
	Sources     int
	ParseErrors int
	Sessions    []identity
}

// Scope is derived by the upstream configuration loader independently of
// Horizon. Emit only existing local storage locations for the offline audit.
func configuredRoots() error {
	cfg, err := config.LoadReadOnly()
	if err != nil {
		return fmt.Errorf("could not read AgentsView source configuration")
	}
	formats := []selected{}
	for _, def := range parser.Registry {
		f := selected{ID: string(def.Type), MetadataDirs: cfg.ProviderMetadata[def.Type]}
		seen := map[string]bool{}
		for _, root := range cfg.AgentDirs[def.Type] {
			if !filepath.IsAbs(root) || seen[root] {
				continue
			}
			stat, err := os.Stat(root)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("could not inspect a configured root for %s", def.Type)
			}
			if stat.IsDir() || stat.Mode().IsRegular() {
				f.Roots = append(f.Roots, root)
				seen[root] = true
			}
		}
		if len(f.Roots) != 0 {
			sort.Strings(f.Roots)
			formats = append(formats, f)
		}
	}
	sort.Slice(formats, func(i, j int) bool { return formats[i].ID < formats[j].ID })
	return json.NewEncoder(os.Stdout).Encode(formats)
}

func run() error {
	if len(os.Args) != 2 {
		return fmt.Errorf("provide a selected roots JSON file or --configured-roots")
	}
	if os.Args[1] == "--configured-roots" {
		return configuredRoots()
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		return err
	}
	var formats []selected
	if err := json.Unmarshal(data, &formats); err != nil {
		return err
	}
	ctx := context.Background()
	for _, f := range formats {
		found := false
		for _, def := range parser.Registry {
			if string(def.Type) != f.ID {
				continue
			}
			found = true
			provider, ok := parser.NewProvider(def.Type, parser.ProviderConfig{Roots: f.Roots, MetadataDirs: f.MetadataDirs, Machine: "local"})
			if !ok {
				return fmt.Errorf("provider unavailable: %s", f.ID)
			}
			row := result{Format: f.ID}
			sources, err := provider.Discover(ctx)
			if err != nil {
				return fmt.Errorf("discovery failed for %s", f.ID)
			}
			row.Sources = len(sources)
			for _, src := range sources {
				parsed, err := provider.Parse(ctx, parser.ParseRequest{Source: src, Machine: "local", ForceParse: true})
				if err != nil {
					row.ParseErrors++
					continue
				}
				row.ParseErrors += len(parsed.SourceErrors)
				for _, entry := range parsed.Results {
					s := entry.Result.Session
					row.Sessions = append(row.Sessions, identity{
						ID: strings.TrimPrefix(s.ID, def.IDPrefix), File: s.File.Path,
						Parent: strings.TrimPrefix(s.ParentSessionID, def.IDPrefix), Relation: string(s.RelationshipType),
					})
				}
			}
			sort.Slice(row.Sessions, func(i, j int) bool {
				a, b := row.Sessions[i], row.Sessions[j]
				if a.ID == b.ID {
					return a.File < b.File
				}
				return a.ID < b.ID
			})
			if err := json.NewEncoder(os.Stdout).Encode(row); err != nil {
				return err
			}
			break
		}
		if !found {
			return fmt.Errorf("unknown registered provider: %s", f.ID)
		}
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
