package sessioninput

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const uuidPattern = "[[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12}"

var hexName = regexp.MustCompile("^[[:xdigit:]]{32}$")
var uuidName = regexp.MustCompile("^" + uuidPattern + "$")
var grokSessionName = regexp.MustCompile("^[a-zA-Z0-9_-]+$")
var rolloutName = regexp.MustCompile("(?:^|-)(" + uuidPattern + ")(?:_(" + uuidPattern + "))?$")

func plainName(path string) string {
	return strings.TrimSuffix(strings.TrimSuffix(filepath.Base(path), ".zstd"), ".zst")
}

// SnapshotGroup identifies artifacts that must be interpreted together. An
// empty group means the file can be read independently, including by offset.
func (f Format) SnapshotGroup(file string) string {
	switch f.Family {
	case "dsh", "kimi", "openhands", "antigravity":
		return filepath.Dir(file)
	case "opencode":
		if strings.HasSuffix(plainName(file), ".json") {
			return filepath.Dir(file)
		}
	}
	if clawFormat(f.ID) {
		if stem, ok := clawFile(plainName(file)); ok {
			return filepath.Join(filepath.Dir(file), stem)
		}
	}
	return ""
}

func clawFormat(id string) bool { return id == "openclaw" || id == "qclaw" }

func clawFile(name string) (string, bool) {
	base, tail, found := strings.Cut(name, ".jsonl")
	if !found || base == "" {
		return "", false
	}
	return base, tail == "" || tail == ".full.bak" || strings.HasPrefix(tail, ".deleted.") || strings.HasPrefix(tail, ".reset.")
}

func clawScope(path string) string {
	dir := filepath.Dir(path)
	if filepath.Base(dir) == "sessions" {
		return filepath.Base(filepath.Dir(dir))
	}
	if filepath.Base(path) == "openclaw-agent.sqlite" || filepath.Base(path) == "qclaw-agent.sqlite" {
		return filepath.Base(dir)
	}
	return ""
}
func clawID(path, native string) string {
	if scope := clawScope(path); scope != "" {
		return scope + ":" + native
	}
	return native
}

// A child's rows commonly repeat its parent's sessionId. Only a native
// companion filename is authoritative for a Claude sidechain.
func claudeCompanion(path string) (id, parent string) {
	stem, ok := strings.CutSuffix(plainName(path), ".jsonl")
	if !ok || !strings.HasPrefix(stem, "agent-") || len(stem) == len("agent-") {
		return "", ""
	}
	for d := filepath.Dir(path); d != filepath.Dir(d); d = filepath.Dir(d) {
		if filepath.Base(d) == "subagents" {
			return stem, filepath.Base(filepath.Dir(d))
		}
	}
	return stem, ""
}

func (r *lineReader) declare(id string) {
	if id != "" {
		r.selectID(id)
		r.t.identified = true
	}
}

// nativeLineID follows the storage owner's namespace. An event ID can name a
// message, a parent session or a workspace rather than the containing session.
func (s *scan) nativeLineID() string {
	name := plainName(s.path)
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	switch s.format.ID {
	case "claude", "openclaude", "cursor", "reasonix":
		return stem
	case "hermes":
		return strings.TrimPrefix(stem, "session_")
	case "iflow":
		return strings.TrimPrefix(stem, "session-")
	case "tau":
		if stem == "default" {
			root := s.root
			if root == "" {
				root = filepath.Dir(filepath.Dir(s.path))
			}
			return fmt.Sprintf("default-%x-%s", s.folder(1), digest(filepath.Clean(root)))
		}
		return stem
	case "fx", "gptme", "grok", "junie":
		return s.folder(1)
	case "kimi", "kimi-work":
		if s.folder(2) == "agents" {
			return s.folder(4) + ":" + s.folder(1) + ":" + s.folder(3)
		}
		return s.folder(2) + ":" + s.folder(1)
	case "poolside":
		return strings.TrimPrefix(stem, "trajectory-")
	}
	return ""
}

func (r *lineReader) prepare() error {
	s := r.s
	r.fixedID = s.nativeLineID()
	switch s.format.ID {
	case "claude", "openclaude", "cowork", "icodemate", "codebuddy":
		if id, parent := claudeCompanion(s.path); id != "" {
			r.fixedID, r.childParent = id, parent
		}
	case "openclaw", "qclaw":
		r.fallbackID, _ = clawFile(plainName(s.path))
	case "qoder", "qoderwork":
		if stem := strings.TrimSuffix(plainName(s.path), ".jsonl"); uuidName.MatchString(stem) {
			r.fixedID = stem
		}
	case "kiro":
		r.fallbackID = strings.TrimSuffix(plainName(s.path), ".jsonl")
	case "evener":
		r.fallbackID = strings.TrimSuffix(plainName(s.path), ".transcript.jsonl")
	}
	var sidecar string
	switch s.format.ID {
	case "vibe":
		sidecar = "meta.json"
	case "fx":
		sidecar = filepath.Join("subagent", "owner.json")
	case "grok":
		sidecar = "summary.json"
	}
	if sidecar != "" {
		meta, err := readSibling(s.path, sidecar)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil {
			switch s.format.ID {
			case "vibe":
				r.fixedID = str(meta, "session_id")
				r.childParent = str(meta, "parent_session_id")
			case "fx":
				r.childParent = str(meta, "parent_id")
			case "grok":
				r.declare(r.fixedID)
				grokSummaryParent(r.t, meta)
			}
		}
	}
	if r.childParent != "" {
		r.declare(r.fixedID)
		r.t.link(r.childParent, "subagent")
	}
	return nil
}

func grokSummaryParent(t *transcript, meta any) {
	parent := str(meta, "parent_session_id")
	switch str(meta, "session_kind", "producer_session_kind", "info.producerSessionKind") {
	case "subagent", "subagent_resume":
		// These kinds identify their spawning parent in the separate spawn record.
	case "subagent_fork":
		t.link(parent, "subagent")
	default:
		t.link(parent, "fork")
	}
}

func validClineID(id string) bool {
	return safeBase(id) && !strings.HasPrefix(id, ".") && !strings.HasPrefix(id, "_") && !strings.Contains(id, ":")
}

// A teammate filename identifies one run. The same agent can run more than
// once, and two parent sessions may contain teammates with identical names.
func clineIdentity(owner, stem string, data obj) (string, string, error) {
	agent, nonce, teammate := strings.Cut(stem, "__")
	if stem == owner || !teammate {
		return stem, "", nil
	}
	if origin := str(data, "origin.subagent"); origin != "" {
		agent = origin
	}
	if !validClineID(owner) || !validClineID(stem) || !validClineID(agent) || strings.Contains(agent, "__") || nonce == "" || strings.HasSuffix(stem, "__") {
		return "", "", fmt.Errorf("invalid Cline teammate identity")
	}
	prefix := owner + "__teamtask__"
	id := prefix + stem
	if candidate := str(data, "sessionId", "origin.sessionId"); validClineID(candidate) {
		if rest, ok := strings.CutPrefix(candidate, prefix); ok && rest != "" && !strings.HasPrefix(rest, ".") {
			id = candidate
		}
	}
	parent := str(data, "origin.parentThreadId")
	if parent == "" {
		parent = owner
	}
	return id, parent, nil
}
