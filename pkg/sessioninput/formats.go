package sessioninput

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Format describes a local artifact reader. One provider can have several
// storage generations; file names select the reader inside its family.
type Format struct {
	Name   string   `json:"name"`
	Roots  []string `json:"roots,omitempty"`
	ID     string   `json:"id"`
	Family string   `json:"family"`
	Files  []string `json:"files"`
}

func catalog() map[string]Format {
	m := map[string]Format{}
	add := func(family, ids, patterns string) {
		for _, id := range strings.Fields(ids) {
			m[id] = Format{ID: id, Name: origins[id].Name, Roots: origins[id].Roots, Family: family, Files: strings.Fields(patterns)}
		}
	}
	add("claude", "claude openclaude cowork iflow qoder qoderwork", "*.jsonl")
	add("rollout", "codex traex augure-code open-interpreter", "rollout-*.jsonl")
	add("pi", "pi omp omo prime-agent stepcode direct-api", "*.jsonl")
	add("pi", "openclaw qclaw", "*.jsonl *.jsonl.deleted.* *.jsonl.reset.* *.jsonl.full.bak *-agent.sqlite")
	add("pi", "muse-personal", "*.jsonl *.sqlite *.db")
	add("pi", "tau", "*.jsonl")
	add("pi", "factory", "*.jsonl")
	add("copilot", "copilot", "events.jsonl *.jsonl")
	add("gemini", "gemini", "tmp/*/chats/session-*.json tmp/*/chats/session-*.jsonl")
	for _, id := range []string{"opencode", "mimocode", "kilo", "icodemate"} {
		patterns := id + ".db " + id + "-*.db */message/*/*.json"
		if id == "icodemate" {
			patterns += " *.jsonl"
		}
		add("opencode", id, patterns)
	}
	add("review", "opencodereview", "*.jsonl")
	add("roo", "kilo-legacy roocode", "ui_messages.json")
	add("openhands", "openhands", "events/event-*.json")
	add("cursor", "cursor", "agent-transcripts/*.jsonl agent-transcripts/*/*.jsonl agent-transcripts/*.txt agent-transcripts/*/*.txt")
	add("cursor-db", "cursor-ide", "state.vscdb")
	add("messages", "amp", "*.json")
	add("junie", "junie", "events.jsonl")
	add("lines", "zencoder commandcode hermes", "*.jsonl state.db")
	add("ide", "vscode-copilot positron", "chatSessions/*.json chatSessions/*.jsonl")
	add("state-db", "windsurf trae", "state.vscdb")
	add("state-db", "traework", "state.vscdb *.jsonl")
	add("otel", "visualstudio-copilot", "*.jsonl")
	add("fx", "fx", "events.jsonl")
	add("claude", "qwen", "*.jsonl")
	add("messages", "deepseek-tui", "*.json")
	add("dsh", "deepseek-harness", "session*.jsonl")
	add("codex-cloud", "codex-cloud", "*.jsonl")
	add("kimi", "kimi kimi-work", "wire.jsonl context.jsonl")
	add("export", "chatgpt claude-ai", "conversations.json conversations-*.json *.zip")
	add("export", "grok-web", "responses.json *responses*.json *.zip")
	add("export", "gemini-apps", "MyActivity.json MyActivity.html *.zip")
	add("kiro", "kiro", "*.jsonl *.sqlite3")
	add("kiro-ide", "kiro-ide", "*.chat workspace-sessions/*/*.json")
	add("messages", "cortex", "*.json")
	add("database", "augure-desktop", "state.db")
	add("grok", "grok", "chat_history.jsonl summary.json subagents/*/meta.json")
	add("workbuddy", "workbuddy", "*.jsonl")
	add("codebuddy", "codebuddy", "index.json *.jsonl")
	add("database", "goose", "sessions.db")
	add("database", "forge", ".forge.db forge.db")
	add("database", "devin", "sessions.db transcripts/*.json")
	add("database", "piebald", "app.db")
	add("database", "warp", "warp.sqlite")
	add("posit", "posit-assistant", "conversation.json")
	add("database", "zcode", "db.sqlite")
	add("database", "zed", "threads.db")
	add("antigravity", "antigravity antigravity-cli", "conversations/*.db conversations/*.pb implicit/*.pb conversation_summaries.db transcript.jsonl transcript_full.jsonl trajectory.json conversations/*.trajectory.json")
	add("qwenpaw", "qwenpaw", "sessions/*.json sessions/*/*.json")
	add("lines", "gptme", "conversation.jsonl")
	add("database", "shelley", "shelley.db")
	add("lines", "vibe", "messages.jsonl unified/*/CURRENT")
	add("aider", "aider", ".aider.chat.history.md")
	add("evener", "evener", "*.transcript.jsonl")
	add("lines", "reasonix", "*.jsonl")
	add("messages", "cline", "*.messages.json api_conversation_history.json sessions/*/*.json")
	add("poolside", "poolside", "trajectory-*.ndjson")
	add("database", "omnigent", "chat.db")
	add("codebuff", "codebuff freebuff", "chat-messages.json")
	add("database", "freebuff-desktop", "desktop-v2.db")
	add("database", "alma", "chat_threads.db")
	add("database", "crush", "crush.db")
	add("muse", "muse", "session.jsonl")
	return m
}

var registry = catalog()

func Formats() []Format {
	out := make([]Format, 0, len(registry))
	for _, f := range registry {
		f.Roots = slices.Clone(f.Roots)
		f.Files = slices.Clone(f.Files)
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b Format) int { return strings.Compare(a.ID, b.ID) })
	return out
}
func (f Format) matches(file string) bool {
	file = strings.TrimSuffix(strings.TrimSuffix(file, ".zstd"), ".zst")
	base := path.Base(file)
	if f.ID == "cline" && !strings.HasSuffix(base, ".messages.json") && base != "api_conversation_history.json" {
		dir := path.Dir(file)
		sid := path.Base(dir)
		return path.Base(path.Dir(dir)) == "sessions" && validClineID(sid) && base == sid+".json"
	}
	if f.ID == "grok" && base == "summary.json" {
		return grokSessionName.MatchString(path.Base(path.Dir(file)))
	}
	if clawFormat(f.ID) && strings.Contains(base, ".jsonl") {
		_, ok := clawFile(base)
		return ok && path.Base(path.Dir(file)) == "sessions"
	}
	if strings.Contains(file, "/subagents/") && (f.ID == "claude" || f.ID == "openclaude" || f.ID == "icodemate" || f.ID == "codebuddy") {
		id, _ := claudeCompanion(file)
		return id != ""
	}
	for _, g := range f.Files {
		parts := strings.Split(file, "/")
		n := strings.Count(g, "/") + 1
		if len(parts) >= n {
			ok, _ := path.Match(g, strings.Join(parts[len(parts)-n:], "/"))
			if ok {
				return true
			}
		}
	}
	return false
}

// Installed inspects a supplied home without mixing in the caller's environment.
func Installed(home string) []Format { return installed(home, func(string) string { return "" }) }
func LocalFormats() ([]Format, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return installed(home, os.Getenv), nil
}
func installed(home string, lookup func(string) string) []Format {
	var out []Format
	for _, f := range Formats() {
		rule := rootRules[f.ID]
		paths := make([]string, 0, len(f.Roots))
		root := lookup(rule.home)
		for _, rel := range f.Roots {
			if root == "" {
				paths = append(paths, filepath.Join(home, filepath.FromSlash(rel)))
				continue
			}
			tail := ""
			if rule.strip != "" {
				tail = strings.TrimPrefix(rel, strings.TrimSuffix(rule.strip, "/")+"/")
			} else {
				_, tail, _ = strings.Cut(rel, "/")
			}
			paths = append(paths, filepath.Join(root, filepath.FromSlash(tail)))
		}
		if f.ID == "hermes" && root == "" {
			paths = append(paths, filepath.Join(home, ".hermes", "profiles"))
		}
		if f.ID == "evener" && filepath.IsAbs(lookup("XDG_STATE_HOME")) {
			paths = []string{filepath.Join(lookup("XDG_STATE_HOME"), "evener")}
		}
		if f.ID == "crush" && root == "" {
			if p := lookup("CRUSH_GLOBAL_DATA"); filepath.IsAbs(p) {
				paths = []string{p}
			} else if p := lookup("XDG_DATA_HOME"); filepath.IsAbs(p) {
				paths = []string{filepath.Join(p, "crush")}
			}
		}
		direct := strings.TrimSpace(lookup(rule.direct))
		if direct == "" {
			direct = strings.TrimSpace(lookup(rule.native))
		}
		if direct != "" {
			if f.ID == "goose" {
				direct = filepath.Join(direct, "data", "sessions")
			}
			paths = []string{direct}
		}
		var roots []string
		for _, p := range paths {
			p = filepath.Clean(p)
			if !filepath.IsAbs(p) || slices.Contains(roots, p) {
				continue
			}
			if v, e := os.Stat(p); e == nil && (v.IsDir() || v.Mode().IsRegular()) {
				roots = append(roots, p)
			}
		}
		if len(roots) > 0 {
			f.Roots = roots
			out = append(out, f)
		}
	}
	return out
}
