// Inventory uses the same discovery, event projection and lineage as import.
// It keeps message identities, never message bodies, after each file is parsed.
package sessioninput

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type Parent struct {
	SessionID string `json:"sessionId"`
	SourceID  string `json:"sourceId"`
	Relation  string `json:"relation"`
}

type InventorySession struct {
	ID        string   `json:"sessionId"`
	SourceID  string   `json:"sourceId"`
	Status    string   `json:"status"`
	Messages  int      `json:"publicMessages"`
	Pending   int      `json:"pendingMessages,omitempty"`
	Withdrawn int      `json:"withdrawnMessages,omitempty"`
	Parents   []Parent `json:"parents,omitempty"`
	Artifacts []string `json:"artifacts"`
}

type Inventory struct {
	Format       string             `json:"format"`
	Files        int                `json:"files"`
	Sessions     []InventorySession `json:"sessions"`
	Auxiliary    []string           `json:"auxiliaryArtifacts,omitempty"`
	Unidentified []string           `json:"unidentifiedArtifacts,omitempty"`
	Diagnostics  []Diagnostic       `json:"diagnostics,omitempty"`
}

func sourceKey(format, id string) string {
	// Preserve the original main-agent Source and message locators. Other agents
	// have their own namespace even when two own the same native session UUID.
	if format == "openclaw" || format == "qclaw" {
		if suffix, ok := strings.CutPrefix(id, "main:"); ok {
			return suffix
		}
		if strings.Contains(id, ":") {
			return "\x00scoped\x00" + id
		}
	}
	return id
}

func sourceID(format, id string) string {
	return "session-" + format + "-" + digest(sourceKey(format, id))
}

func (t *transcript) link(parent, relation string) {
	if parent == "" || parent == t.id {
		return
	}
	if t.parents == nil {
		t.parents = map[string]string{}
	}
	t.parents[parent] = relation
}

func (t *transcript) summary(format string) InventorySession {
	out := InventorySession{ID: t.id, SourceID: sourceID(format, t.id), Pending: len(t.pending), Withdrawn: len(t.withdrawn)}
	for _, m := range t.messages {
		if _, withdrawn := t.withdrawn[m.role+"\x00"+m.id]; !withdrawn {
			out.Messages++
		}
	}
	switch {
	case out.Messages > 0:
		out.Status = "ready"
	case out.Withdrawn > 0:
		out.Status = "withdrawals_only"
	case out.Pending > 0:
		out.Status = "pending"
	case t.opaque && !t.decoded:
		out.Status = "encrypted_identity_only"
	default:
		out.Status = "no_public_text"
	}
	for path := range t.artifacts {
		out.Artifacts = append(out.Artifacts, path)
	}
	slices.Sort(out.Artifacts)
	for id, rel := range t.parents {
		out.Parents = append(out.Parents, Parent{id, sourceID(format, id), rel})
	}
	slices.SortFunc(out.Parents, func(a, b Parent) int { return strings.Compare(a.SessionID, b.SessionID) })
	return out
}

func (t *transcript) represented() bool {
	return t.identified || len(t.messages)+len(t.pending)+len(t.withdrawn) > 0
}

// Inspect reads each selected native artifact locally, including header-only
// sessions. An inaccessible or malformed member is reported independently.
func Inspect(ctx context.Context, format string, targets ...string) (Inventory, error) {
	s, err := scanInputs(ctx, format, targets, true, nil)
	if err != nil {
		return Inventory{}, err
	}
	out := Inventory{Format: format, Files: s.files, Diagnostics: s.diagnostics, Sessions: []InventorySession{}}
	failed := map[string]bool{}
	for _, d := range s.diagnostics {
		failed[d.Path] = true
	}
	claimed := map[string]bool{}
	for _, t := range s.streams {
		if !t.represented() {
			continue
		}
		m := t.summary(format)
		for _, a := range m.Artifacts {
			file, _, _ := strings.Cut(a, "!/")
			claimed[file] = true
			if failed[file] {
				m.Status = "incomplete"
			}
		}
		out.Sessions = append(out.Sessions, m)
	}
	for _, a := range s.inputs {
		if s.auxiliary[a.path] || (format == "antigravity" || format == "antigravity-cli") && filepath.Base(a.path) == "conversation_summaries.db" {
			out.Auxiliary = append(out.Auxiliary, a.path)
			continue
		}
		if !claimed[a.path] {
			out.Unidentified = append(out.Unidentified, a.path)
		}
	}
	slices.SortFunc(out.Sessions, func(a, b InventorySession) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

type inputFile struct{ path, root string }

func scanInputs(ctx context.Context, format string, targets []string, inventory bool, selectedRollouts *RolloutSet) (*scan, error) {
	f, ok := registry[format]
	if !ok {
		return nil, fmt.Errorf("unknown session format %q", format)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("a local session input is required")
	}
	s := &scan{ctx: ctx, format: f, streams: map[string]*transcript{}, inventory: inventory}
	seen := map[string]bool{}
	s.selected = seen
	report := func(path string, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !inventory {
			return err
		}
		s.diagnostics = append(s.diagnostics, Diagnostic{Path: path, Reason: err.Error()})
		return nil
	}
	for _, target := range targets {
		root, err := filepath.Abs(target)
		if err != nil {
			return nil, err
		}
		info, err := os.Lstat(root)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			err = fmt.Errorf("session input must be a regular file or directory")
		}
		if err != nil {
			if e := report(root, err); e != nil {
				return nil, e
			}
			continue
		}
		root, err = filepath.EvalSymlinks(root)
		if err != nil {
			if e := report(target, err); e != nil {
				return nil, e
			}
			continue
		}
		selected := ""
		if info.IsDir() {
			selected = root
		}
		err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return report(p, err)
			}
			if err = ctx.Err(); err != nil {
				return err
			}
			if e.IsDir() {
				if p != root && (e.Name() == ".git" || e.Name() == "node_modules") {
					return fs.SkipDir
				}
				return nil
			}
			if !e.Type().IsRegular() || (info.IsDir() && !f.matches(filepath.ToSlash(p))) || seen[p] {
				return nil
			}
			seen[p] = true
			s.inputs = append(s.inputs, inputFile{p, selected})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(s.inputs, func(a, b inputFile) int {
		if rank := inputRank(f, a.path) - inputRank(f, b.path); rank != 0 {
			return rank
		}
		return strings.Compare(a.path, b.path)
	})
	s.auxiliary = map[string]bool{}
	s.selectGenerations()
	if f.Family == "antigravity" {
		for _, v := range s.inputs {
			if filepath.Base(v.path) == "transcript_full.jsonl" && seen[filepath.Join(filepath.Dir(v.path), "transcript.jsonl")] {
				s.auxiliary[v.path] = true
			}
		}
	}
	s.prepareInputs(selectedRollouts)
	for _, file := range s.inputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.path, s.root = file.path, file.root
		s.files++
		if s.auxiliary[file.path] {
			continue
		}
		if err := s.file(); err != nil {
			if e := report(file.path, fmt.Errorf("%s: %w", format, err)); e != nil {
				return nil, fmt.Errorf("%s: %w", file.path, e)
			}
		}
	}
	for id, parent := range s.spawnParents {
		if t := s.streams[id]; t != nil {
			if format == "grok" {
				// A spawn record takes precedence over the fork origin in a summary.
				t.parents = nil
			}
			t.link(parent, "subagent")
		}
	}
	return s, nil
}
