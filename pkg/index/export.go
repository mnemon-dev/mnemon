package index

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mnemon-dev/mnemon/pkg/sessioninput"
)

type ExportRequest struct {
	Sources     []SourceRoot                `json:"sources"`
	Checkpoints map[string]ExportCheckpoint `json:"checkpoints,omitempty"`
}

type ExportCheckpoint struct {
	Version  string            `json:"version"`
	Inode    int64             `json:"inode,omitempty"`
	Offset   int64             `json:"offset,omitempty"`
	Lines    int               `json:"lines,omitempty"`
	Anchor   string            `json:"anchor,omitempty"`
	Sessions map[string]string `json:"sessions,omitempty"`
}

type SessionChanges struct {
	Snapshots   []SessionInput              `json:"snapshots,omitempty"`
	Appends     []SessionInput              `json:"appends,omitempty"`
	Checkpoints map[string]ExportCheckpoint `json:"checkpoints,omitempty"`
	Failed      int                         `json:"failed,omitempty"`
}

type exportGroup struct {
	key   string
	files []candidateFile
	tail  bool
}

func exportGroups(ctx context.Context, src SourceRoot, f sessioninput.Format) []exportGroup {
	files, _ := walkSourceRoot(ctx, src, 0, "", "", nil)
	var groups []exportGroup
	byID := map[string]int{}
	for _, file := range files {
		if file.size == 0 || !sessioninput.MatchesFile(f.ID, filepath.ToSlash(file.path)) {
			continue
		}
		shared := f.SnapshotGroup(file.path)
		name := shared
		if name == "" {
			name = file.path
		}
		i, ok := byID[name]
		if !ok {
			i = len(groups)
			byID[name] = i
			groups = append(groups, exportGroup{key: ContentSHA256(f.ID + "\x00" + name), tail: shared == "" && file.formatKind == "jsonl"})
		}
		groups[i].files = append(groups[i].files, file)
	}
	return groups
}

func (g exportGroup) version() string {
	var b strings.Builder
	for _, cf := range g.files {
		fmt.Fprintf(&b, "%s\x00%d:%d:%d", cf.path, cf.inode, cf.size, cf.mtimeNS)
		if cf.formatKind == "sqlite" {
			b.WriteString(computeSQLiteWatermark(cf.path, cf.size, cf.mtimeNS))
		}
		b.WriteByte(0)
	}
	return ContentSHA256(b.String())
}

func (g exportGroup) read(ctx context.Context, prev ExportCheckpoint, next *ExportCheckpoint) ([]SessionInput, bool, error) {
	file := g.files[0]
	if g.tail {
		next.Inode = file.inode
		delta, err := readSessionLog(ctx, file, prev.Inode, prev.Offset, prev.Lines, prev.Anchor)
		if err != nil {
			return nil, false, err
		}
		next.Offset, next.Lines, next.Anchor = delta.NewOffset, delta.LineCount, delta.TailAnchorDigest
		sessions, err := projectExport(delta.Result)
		return sessions, delta.FellBackFull, err
	}
	paths := make([]string, len(g.files))
	for i, f := range g.files {
		paths[i] = f.path
	}
	sessions, err := ExportSessions(ctx, file.agent, paths)
	if err != nil {
		return nil, false, err
	}
	if file.formatKind == "sqlite" {
		next.Sessions = make(map[string]string, len(sessions))
		changed := sessions[:0]
		for _, s := range sessions {
			raw, err := json.Marshal(s)
			if err != nil {
				return nil, false, err
			}
			hash := ContentSHA256(string(raw))
			next.Sessions[s.SessionUID] = hash
			if hash != prev.Sessions[s.SessionUID] {
				changed = append(changed, s)
			}
		}
		sessions = changed
	}
	return sessions, true, nil
}

func ExportChanges(ctx context.Context, req ExportRequest) (SessionChanges, error) {
	out := SessionChanges{Checkpoints: make(map[string]ExportCheckpoint)}
	for _, src := range req.Sources {
		f, ok := sessioninput.FormatByID(src.Agent)
		if !ok {
			out.Failed++
			continue
		}
		for _, g := range exportGroups(ctx, src, f) {
			if err := ctx.Err(); err != nil {
				return SessionChanges{}, err
			}
			slices.SortFunc(g.files, func(a, b candidateFile) int { return strings.Compare(a.path, b.path) })
			prev := req.Checkpoints[g.key]
			next := ExportCheckpoint{Version: g.version()}
			if next.Version == prev.Version {
				continue
			}
			sessions, full, err := g.read(ctx, prev, &next)
			if err != nil {
				out.Failed++
				continue
			}
			out.Checkpoints[g.key] = next
			if full {
				out.Snapshots = append(out.Snapshots, sessions...)
			} else {
				out.Appends = append(out.Appends, sessions...)
			}
			if len(out.Snapshots)+len(out.Appends) >= 50 {
				return out, ctx.Err()
			}
		}
	}
	return out, ctx.Err()
}
