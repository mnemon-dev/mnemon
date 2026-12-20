package sessioninput

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"strconv"
	"strings"
)

type parentHistory struct {
	turns  map[string]bool
	legacy [][32]byte
}

type rolloutIndex struct {
	files map[string][]string
	turns map[string]*parentHistory
}

// RolloutSet restricts ancestry checks to files explicitly selected in the
// same scan. A child read never emits any of the parent's records.
type RolloutSet struct{ files map[string][]string }

func NewRolloutSet(paths []string) *RolloutSet {
	idx := &RolloutSet{files: map[string][]string{}}
	for _, path := range paths {
		stem := strings.TrimSuffix(plainName(path), ".jsonl")
		m := rolloutName.FindStringSubmatch(stem)
		if len(m) > 0 {
			idx.files[m[1]] = append(idx.files[m[1]], path)
		} else if id, ok := strings.CutPrefix(stem, "rollout-"); ok && id != "" {
			idx.files[id] = append(idx.files[id], path)
		}
	}
	return idx
}

func (s *scan) prepareInputs(selected *RolloutSet) {
	if s.format.Family != "rollout" {
		return
	}
	if selected == nil {
		paths := make([]string, len(s.inputs))
		for i, f := range s.inputs {
			paths[i] = f.path
		}
		selected = NewRolloutSet(paths)
	}
	s.rollouts = &rolloutIndex{files: selected.files, turns: map[string]*parentHistory{}}
}

// Resolve only from the explicitly selected roots. A file that contains a
// copied parent header cannot itself be the evidence for its own replay cutoff.
func recordDigest(kind string, p obj) [32]byte {
	b, _ := json.Marshal([]any{kind, p})
	return sha256.Sum256(b)
}
func (x *rolloutIndex) parentTurns(ctx context.Context, id, child string) (*parentHistory, bool) {
	if x == nil {
		return nil, false
	}
	if h, ok := x.turns[id]; ok {
		return h, h != nil
	}
	h := &parentHistory{turns: map[string]bool{}}
	original := false
	for _, p := range x.files[id] {
		if p == child {
			continue
		}
		stem := strings.TrimSuffix(plainName(p), ".jsonl")
		base := !strings.Contains(stem, "_")
		err := withTranscriptReader(p, func(in io.Reader, _ string) error {
			sc := bufio.NewScanner(in)
			sc.Buffer(make([]byte, 65536), maxRecordBytes)
			for sc.Scan() {
				if err := ctx.Err(); err != nil {
					return err
				}
				b := bytes.TrimSpace(sc.Bytes())
				if len(b) == 0 || (len(h.turns) > 0 && !bytes.Contains(b, []byte(`"turn_context"`))) {
					continue
				}
				var ev struct {
					Type    string
					Payload json.RawMessage
				}
				if err := json.Unmarshal(b, &ev); err != nil {
					return err
				}
				if ev.Type == "turn_context" {
					var turn struct {
						ID string `json:"turn_id"`
					}
					if err := json.Unmarshal(ev.Payload, &turn); err != nil {
						return err
					}
					if turn.ID != "" {
						h.turns[turn.ID] = true
						h.legacy = nil
					}
				} else if len(h.turns) == 0 && base && ev.Type != "session_meta" && len(ev.Payload) > 0 {
					v, err := decode(ev.Payload)
					if err != nil {
						return err
					}
					h.legacy = append(h.legacy, recordDigest(ev.Type, object(v)))
				}
			}
			return sc.Err()
		})
		if err != nil {
			x.turns[id] = nil
			return nil, false
		}
		original = original || base
	}
	if !original {
		h = nil
	}
	x.turns[id] = h
	return h, h != nil
}

type rolloutLineage struct {
	owner, parent   string
	history         *parentHistory
	legacyPos       int
	replay, blocked bool
}

func (r *lineReader) beginReplay(parent string) {
	g := &r.lineage
	if parent == "" || g.replay || g.blocked {
		return
	}
	set, ok := r.s.rollouts.parentTurns(r.s.ctx, parent, r.s.path)
	if !ok {
		g.blocked = true
		r.s.diagnostics = append(r.s.diagnostics, Diagnostic{Path: r.s.path, Reason: "cannot isolate replayed Codex history; select the parent rollout together with its child"})
		return
	}
	g.history, g.replay = set, true
}

// In a paginated fork the parent is a reference. Its contents are not
// repeated in the child file. Require the declared cutoff, the history
// reference and the physical header ordinal to agree before skipping replay.
func referencedFork(p obj, ordinal string) bool {
	fork, owner, base := str(p, "forked_from_id"), str(p, "id", "session_id"), str(p, "history_base.thread_id")
	// In a chain of forks the logical origin and physical base can differ.
	// In that case require an explicit base byte boundary as well.
	if base != fork {
		offset, err := strconv.ParseUint(str(p, "history_base.end_byte_offset"), 10, 64)
		if err != nil || offset == 0 || str(p, "session_id") != owner {
			return false
		}
	}
	end, err := strconv.ParseUint(ordinal, 10, 64)
	return err == nil && end > 0 && str(p, "history_mode") == "paginated" &&
		fork != "" && base != "" && base != owner && fork != owner &&
		ordinal == str(p, "forked_from_ordinal_exclusive") && ordinal == str(p, "history_base.end_ordinal_exclusive")
}

func (r *lineReader) rolloutMeta(p obj, ordinal string) {
	g := &r.lineage
	id := str(p, "id", "session_id")
	if id == "" {
		return
	}
	if g.owner != "" {
		if id == g.parent {
			r.beginReplay(id)
		}
		return
	}
	g.owner = id
	sub := field(p, "source.subagent") != nil || str(p, "thread_source") == "subagent"
	parent := str(p, "source.subagent.thread_spawn.parent_thread_id")
	if sub && parent == "" {
		parent = str(p, "parent_thread_id")
	}
	fork := str(p, "forked_from_id")
	if fork != "" && parent == "" {
		parent = fork
	}
	g.parent = parent
	m := rolloutName.FindStringSubmatch(strings.TrimSuffix(plainName(r.s.path), ".jsonl"))
	if len(m) > 0 && m[2] != "" && (m[1] == id || (m[1] == str(p, "session_id") && m[2] == id)) {
		g.owner = m[1] + "_" + m[2]
		r.declare(g.owner)
		base := str(p, "history_base.rollout_id")
		prev := m[1]
		if base != "" && base != m[1] {
			prev = m[1] + "_" + base
		}
		if fork != "" && (base == fork || (str(p, "forked_from_ordinal_exclusive") != "" && str(p, "forked_from_ordinal_exclusive") == str(p, "history_base.end_ordinal_exclusive"))) {
			prev = fork
		}
		r.t.link(prev, "continuation")
	} else {
		r.declare(id)
		if sub {
			r.t.link(parent, "subagent")
		} else if fork != "" {
			r.t.link(fork, "fork")
		}
	}
	if r.t != nil {
		subOther := strings.ToLower(str(p, "source.subagent.other"))
		agentRole := strings.ToLower(str(p, "agent_role"))
		srcStr := strings.ToLower(str(p, "source"))
		origLower := strings.ToLower(str(p, "originator"))
		switch {
		case subOther == "guardian" || subOther == "reviewer" || field(p, "source.subagent.review") != nil || agentRole == "guardian" || agentRole == "reviewer":
			r.t.originKind = "reviewer"
		case sub:
			r.t.originKind = "subagent"
		case srcStr == "exec" || srcStr == "automation" || srcStr == "cron" || strings.Contains(origLower, "automation") || strings.Contains(origLower, "cron"):
			r.t.originKind = "automated"
		}
	}
	if fork != "" && !referencedFork(p, ordinal) {
		r.beginReplay(fork)
	}
}
func (g *rolloutLineage) suppress(typ string, p obj) bool {
	if g.blocked {
		return true
	}
	if !g.replay {
		return false
	}
	id := str(p, "turn_id")
	if len(g.history.turns) == 0 {
		if g.legacyPos < len(g.history.legacy) && recordDigest(typ, p) == g.history.legacy[g.legacyPos] {
			g.legacyPos++
			return true
		}
		g.replay = false
		return false
	}
	if typ != "turn_context" || id == "" || g.history.turns[id] {
		return true
	}
	g.replay = false
	return false
}
