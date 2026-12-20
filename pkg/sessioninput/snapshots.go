package sessioninput

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func (s *scan) hasSibling(name string) bool {
	stat, err := os.Lstat(filepath.Join(filepath.Dir(s.path), name))
	return err == nil && stat.Mode().IsRegular()
}
func (s *scan) snapshot(v any) error {
	o := object(v)
	f := s.format
	id := str(o, "sessionId", "session_id", "metadata.id", "id")
	name := plainName(s.path)
	var parent string
	switch f.ID {
	case "grok":
		switch name {
		case "summary.json":
			if !grokSessionName.MatchString(s.folder(1)) || o == nil {
				return fmt.Errorf("invalid Grok session summary")
			}
			t := s.stream(s.folder(1))
			t.identified = true
			grokSummaryParent(t, o)
			return nil
		case "meta.json":
			child, parent := s.folder(1), str(o, "parent_session_id")
			declared := str(o, "child_session_id")
			if s.folder(2) != "subagents" || !grokSessionName.MatchString(parent) || !grokSessionName.MatchString(child) || parent == child || (declared != "" && declared != child) {
				return fmt.Errorf("invalid Grok spawn record")
			}
			if s.spawnParents == nil {
				s.spawnParents = map[string]string{}
			}
			if previous, ok := s.spawnParents[child]; ok && parent != previous {
				return fmt.Errorf("conflicting Grok spawn records")
			}
			s.spawnParents[child] = parent
			s.auxiliary[s.path] = true
			return nil
		}
	case "cline":
		if stem, ok := strings.CutSuffix(name, ".messages.json"); ok {
			var err error
			id, parent, err = clineIdentity(s.folder(1), stem, o)
			if err != nil {
				return err
			}
		} else if name == "api_conversation_history.json" {
			id = s.folder(1)
		} else if name == s.folder(1)+".json" && validClineID(s.folder(1)) {
			sid := s.folder(1)
			if declared := str(o, "session_id", "sessionId"); o == nil || (declared != "" && declared != sid) {
				return fmt.Errorf("invalid Cline session metadata")
			}
			s.stream(sid).identified = true
			return nil
		}
	case "qwenpaw":
		stem := strings.TrimSuffix(name, ".json")
		if s.folder(1) == "sessions" {
			id = s.folder(2) + ":" + stem
		} else if s.folder(2) == "sessions" {
			id = s.folder(3) + ":" + s.folder(1) + ":" + stem
		}
	case "codebuff", "freebuff":
		id = s.folder(3) + ":" + s.folder(1)
		state, err := readSibling(s.path, "run-state.json")
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if f.ID == "freebuff" || strings.Contains(strings.ToLower(str(state, "sessionState.mainAgentState.agentType")), "free") {
			id = "freebuff:" + id
		}
	case "kiro-ide":
		if filepath.Ext(name) == ".chat" {
			id = s.folder(1) + ":" + strings.TrimSuffix(name, ".chat")
		}
	}
	t := s.stream(id)
	if parent != "" {
		t.identified = true
		t.link(parent, "subagent")
	}
	rows := list(v)
	switch f.Family {
	case "messages", "gemini":
		if rows == nil {
			rows = list(val(o, "messages", "history"))
		}
		if rows == nil {
			return fmt.Errorf("missing conversation messages")
		}
		for _, v := range rows {
			m := object(v)
			role := str(m, "role", "type")
			content := val(m, "content", "parts")
			if f.ID == "cline" && role == "user" {
				content = tagBody(visible(content), "user_input")
			}
			emit(t, m, m, role, str(m, "id", "uuid"), content)
		}

	case "qwenpaw":
		for _, pair := range list(field(o, "agent.memory.content")) {
			if a := list(pair); len(a) > 0 {
				m := object(a[0])
				emit(t, m, m, str(m, "role"), str(m, "id"), m["content"])
			}
		}
	case "roo":
		t = s.stream(s.folder(1))
		for i, v := range rows {
			m := object(v)
			if hidden(m) {
				continue
			}
			typ := str(m, "type")
			say := str(m, "say")
			role := ""
			switch {
			case typ == "say" && say == "text" && i == 0, typ == "say" && say == "user_feedback":
				role = "user"
			case typ == "say" && (say == "text" || say == "completion_result"):
				role = "assistant"
			default:
				continue
			}
			t.public(str(m, "ts"), role, str(m, "text"), eventTime(m), true)
		}
	case "openhands":
		if str(o, "kind") == "MessageEvent" {
			m := object(o["llm_message"])
			sid := s.folder(2)
			if hexName.MatchString(sid) {
				sid = sid[:8] + "-" + sid[8:12] + "-" + sid[12:16] + "-" + sid[16:20] + "-" + sid[20:]
			}
			t = s.stream(sid)
			emit(t, o, m, str(m, "role"), str(o, "id"), m["content"])
		}
	case "codebuddy":
		if list(o["messages"]) == nil {
			return nil
		}
		t = s.stream(s.folder(1))
		for _, v := range list(o["messages"]) {
			mid := str(v, "id")
			if !safeBase(mid) {
				return fmt.Errorf("invalid message file id")
			}
			x, err := readSibling(s.path, filepath.Join("messages", mid+".json"))
			if err != nil {
				return err
			}
			outer := object(x)
			inner := object(outer["message"])
			if raw, ok := outer["message"].(string); ok {
				x, err = decode([]byte(raw))
				if err != nil {
					return err
				}
				inner = object(x)
			}
			content := inner["content"]
			if str(inner, "role") == "user" {
				content = tagBody(visible(content), "user_query")
			}
			emit(t, outer, inner, str(inner, "role"), mid, content)
		}
	case "ide":
		return s.ide(o)
	case "kiro-ide":
		if id == "" {
			t = s.stream(str(o, "executionId"))
		}
		for _, v := range list(val(o, "history", "chat")) {
			m := object(v)
			if inner := object(m["message"]); inner != nil {
				m = inner
			}
			emit(t, m, m, str(m, "role"), str(m, "id"), m["content"])
		}
	case "posit":
		return s.posit(o)
	case "codebuff":
		return s.codebuffMessages(t, rows)
	case "antigravity":
		if id == "" {
			id = s.folder(1)
			if stem, ok := strings.CutSuffix(filepath.Base(s.path), ".trajectory.json"); ok {
				id = stem
			}
			t = s.stream(id)
		}
		for i, v := range list(val(o, "steps", "trajectory.steps")) {
			m := object(v)
			sid := str(m, "stepIndex", "id")
			if sid == "" {
				sid = strconv.Itoa(i)
			}
			at := stamp(field(m, "metadata.createdAt"))
			if at == "" {
				at = eventTime(m)
			}
			switch str(m, "type") {
			case "CORTEX_STEP_TYPE_USER_INPUT":
				body := str(m, "userInput.userResponse", "userInput.query")
				if body == "" {
					body = visible(field(m, "userInput.items"))
				}
				t.say(sid, "user", userRequest(body), at)
			case "CORTEX_STEP_TYPE_PLANNER_RESPONSE":
				t.public(sid, "assistant", str(m, "plannerResponse.response", "plannerResponse.modifiedResponse"), at, len(list(field(m, "plannerResponse.toolCalls"))) == 0)
			}
		}
	case "database":
		if f.ID == "devin" {
			t = s.stream(strings.TrimSuffix(filepath.Base(s.path), ".json"))
			for _, v := range list(o["steps"]) {
				m := object(v)
				emit(t, m, m, str(m, "source"), str(m, "step_id"), m["message"])
			}
			return nil
		}
		return fmt.Errorf("expected SQLite input for %s", f.ID)
	case "opencode":
		return s.openCodeJSON(o)
	case "export":
		return s.export(v)
	default:
		return fmt.Errorf("unsupported JSON container for %s", f.ID)
	}
	return nil
}

// Sibling references originate in a local transcript. Never use them as
// arbitrary filesystem paths or follow an archive-provided symlink.
func safeBase(id string) bool {
	return id != "" && id != "." && id != ".." && filepath.Base(id) == id && !strings.ContainsAny(id, "/\\\x00")
}
func readSibling(base, rel string) (any, error) {
	root := filepath.Dir(base)
	path := filepath.Join(root, rel)
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	if resolved != path {
		return nil, fmt.Errorf("symlink in session reference")
	}
	return jsonFile(path)
}
func (s *scan) ide(o obj) error {
	id := str(o, "sessionId", "id")
	t := s.stream(id)
	t.identified = id != "" && list(o["requests"]) != nil
	for _, v := range list(o["requests"]) {
		m := object(v)
		if hidden(m) {
			continue
		}
		id := str(m, "requestId", "id")
		t.say(id, "user", str(m, "message.text"), eventTime(m))
		var parts []string
		for _, v := range list(m["response"]) {
			if kind := str(v, "kind"); kind == "" || kind == "markdownContent" {
				if x := str(v, "value", "content.value"); x != "" {
					parts = append(parts, x)
				}
			}
		}
		if !boolAt(m, "isCanceled") && m["responseErrorDetails"] == nil {
			t.public(id, "assistant", strings.Join(parts, "\n"), eventTime(m), true)
		}
	}
	return nil
}
func (s *scan) posit(o obj) error {
	// Only the active tree's referenced lm-message IDs are public; the same
	// companion log also holds disabled branches, tool traffic and model prompts.
	if !s.hasSibling("lm-messages.jsonl") {
		return nil
	}
	f, err := os.Open(filepath.Join(filepath.Dir(s.path), "lm-messages.jsonl"))
	if err != nil {
		return err
	}
	defer f.Close()
	wanted := map[string]bool{}
	for _, m := range list(o["messages"]) {
		if !boolAt(m, "isActive") {
			continue
		}
		for _, v := range list(field(m, "lmMessageIds")) {
			wanted[stringValue(v)] = true
		}
	}
	t := s.stream(str(o, "root.id"))
	t.link(str(o, "root.metadata.parentTreeId"), "subagent")
	return eachLine(f, func(v obj) error {
		id := str(v, "id")
		if wanted[id] {
			m := object(v["message"])
			emit(t, v, m, str(m, "role"), id, m["content"])
		}
		return nil
	})
}
func (s *scan) openCodeJSON(o obj) error {
	id := str(o, "id")
	sid := str(o, "sessionID", "sessionId")
	if sid == "" || !safeBase(id) {
		return nil
	}
	base := filepath.Dir(filepath.Dir(filepath.Dir(s.path)))
	dir := filepath.Join(base, "part", id)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var parts []any
	for _, e := range entries {
		if !e.Type().IsRegular() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		relative, _ := filepath.Rel(filepath.Dir(s.path), filepath.Join(dir, e.Name()))
		v, err := readSibling(s.path, relative)
		if err != nil {
			return err
		}
		parts = append(parts, v)
	}
	emit(s.stream(sid), o, o, str(o, "role"), id, parts)
	return nil
}
func (s *scan) otel(o obj) {
	for _, resource := range list(o["resourceSpans"]) {
		for _, scope := range list(field(resource, "scopeSpans")) {
			for _, span := range list(field(scope, "spans")) {

				a := map[string]string{}
				for _, v := range list(field(span, "attributes")) {
					a[str(v, "key")] = str(v, "value.stringValue")
				}
				sid := a["gen_ai.conversation.id"]
				if sid == "" {
					continue
				}
				t := s.stream(sid)
				t.identified = true
				if !strings.HasPrefix(str(span, "name"), "chat") {
					continue
				}
				for _, dir := range []string{"input", "output"} {
					v, err := decode([]byte(a["gen_ai."+dir+".messages"]))
					if err != nil {
						continue
					}
					msgs := list(v)
					if dir == "input" {
						i := slices.IndexFunc(backward(msgs), func(m any) bool { return str(m, "role") == "user" })
						if i < 0 {
							continue
						}
						msgs = []any{msgs[len(msgs)-1-i]}
					}
					for _, m := range msgs {
						role := str(m, "role")
						if dir == "output" && role != "assistant" {
							continue
						}
						t.public(str(span, "spanId"), role, visible(field(m, "parts")), stamp(field(span, "startTimeUnixNano")), true)
					}
				}
			}
		}
	}
}
func backward(v []any) []any { r := slices.Clone(v); slices.Reverse(r); return r }
