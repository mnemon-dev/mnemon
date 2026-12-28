package sessioninput

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type lineReader struct {
	nextDSHSeq                       int
	strictDSH                        bool
	fixedID, childParent, fallbackID string
	legacyCodex, parentChecked       bool
	lineage                          rolloutLineage
	seedLength                       int
	seeded                           bool
	s                                *scan
	t                                *transcript
	tree                             []node
	surface                          []surfaceEvent
	turn                             string
	rolloutItems                     []rolloutItem
	history                          []int
	snapshot                         any
	tmp                              transcript
}

func (r *lineReader) selectID(id string) {
	if r.fixedID != "" {
		id = r.fixedID
	}
	if id != "" {
		r.t = r.s.stream(id)
		r.t.curByteOffset, r.t.curByteLen, r.t.curLineNo = r.s.curOffset, r.s.curLen, r.s.curLine
	}
}
func (r *lineReader) accept(o obj) error {
	if r.t == nil {
		r.selectID(r.fixedID)
		if r.t == nil && r.fallbackID != "" && !clawFormat(r.s.format.ID) {
			r.selectID(r.fallbackID)
		}
		if r.t == nil {
			r.t = r.s.stream("")
		}
	}
	r.t.curByteOffset, r.t.curByteLen, r.t.curLineNo = r.s.curOffset, r.s.curLen, r.s.curLine
	if r.fixedID != "" && r.s.format.Family != "claude" && r.s.format.ID != "codebuddy" {
		r.t.identified = true
	} else if r.fallbackID != "" && (r.s.format.ID == "evener" || r.s.format.ID == "kiro") {
		if str(o, "kind") != "header" && str(o, "session_id") == "" {
			r.t.identified = true
		}
	}
	s := r.s
	f := s.format
	typ := str(o, "type")
	id := str(o, "uuid", "id", "message_id", "seq")
	m := object(o["message"])
	switch f.Family {
	case "claude", "pi", "codebuddy":
		return r.treeEvent(o)
	case "rollout":
		return r.rollout(o)
	case "dsh":
		return r.dsh(o)
	case "codex-cloud":
		if str(o, "kind") == "thread" {
			r.selectID(str(o, "data.id"))
			return nil
		}
		if str(o, "kind") != "item" {
			return nil
		}
		x := object(field(o, "data.item"))
		role := ""
		switch str(x, "type") {
		case "userMessage":
			role = "user"
		case "agentMessage":
			role = "assistant"
		}
		if field(o, "data.completedAtMs") == nil {
			return nil
		}
		r.t.publish(str(x, "id"), role, visible(val(x, "content", "text")), stamp(field(o, "data.completedAtMs")), phaseOf(str(x, "phase")))
	case "copilot":
		d := object(o["data"])
		switch typ {
		case "session.start":
			r.selectID(str(d, "sessionId"))
		case "user.message", "assistant.message":
			if str(d, "source") == "system" {
				return nil
			}
			r.t.public(id, strings.TrimSuffix(typ, ".message"), visible(d["content"]), eventTime(o), len(list(d["toolRequests"])) == 0)
		}
	case "cursor":
		emit(r.t, o, m, str(o, "role"), id, m["content"])
	case "gemini", "workbuddy", "grok", "lines", "state-db":
		if f.ID == "zencoder" && str(o, "role") == "" {
			r.selectID(id)
			return nil
		}
		if f.ID == "vibe" && typ == "message" && m != nil {
			o = m
		}
		r.selectID(str(o, "sessionId", "session_id"))
		role := str(o, "role", "type")
		if m != nil && role == "message" {
			role = str(m, "role")
			o = m
		}
		emit(r.t, o, o, role, id, val(o, "content", "parts"))
	case "poolside":
		switch typ {
		case "session.start":
			r.declare(str(o, "session_start.session_id"))
		case "session.input":
			r.t.say(id, "user", str(o, "session_input.prompt"), eventTime(o))
		case "assistant_message.end":
			r.t.public(id, "assistant", str(o, "assistant_message_end.assistant_message"), eventTime(o), true)
		}
	case "evener":
		if str(o, "kind") == "header" {
			r.declare(str(o, "session_id"))
			return nil
		}
		turn := object(o["turn"])
		role := map[string]string{"USER_INPUT": "user", "ASSISTANT": "assistant"}[str(turn, "kind")]
		m := object(turn["message"])
		emit(r.t, turn, m, role, id, m["content"])
	case "review":
		if typ == "session_end" {
			r.t.commit()
			return nil
		}
		r.selectID(str(o, "sessionId"))
		if typ == "llm_response" && str(o, "taskType") != "sub_task" {
			emit(r.t, o, o, "assistant", id, o["content"])
		}
	case "fx":
		e := object(o["event"])
		if u := object(e["user"]); u != nil {
			r.t.say(id, "user", str(u, "text"), eventTime(o))
		}
		if a := object(e["assistant"]); a != nil {
			r.t.say(id, "assistant", str(a, "text"), eventTime(o))
		}
		if e["turn_completed"] != nil {
			r.t.commit()
		}
	case "kimi":
		if typ == "turn.prompt" {
			r.t.pending = nil
			r.t.say(id, "user", visible(o["input"]), eventTime(o))
			return nil
		}
		if typ == "context.append_loop_event" {
			ev := object(o["event"])
			switch str(ev, "type") {
			case "content.part":
				if str(ev, "part.type") == "text" {
					r.t.say(id, "assistant", str(ev, "part.text"), eventTime(o))
				}
			case "step.end":
				if str(ev, "finishReason") == "stop" {
					r.t.commit()
				}
			}
			return nil
		}
		switch str(m, "type") {
		case "TurnBegin":
			r.t.pending = nil
			r.t.say(id, "user", visible(field(m, "payload.user_input")), eventTime(o))
		case "ContentPart":
			if str(m, "payload.type") == "text" {
				r.t.say(id, "assistant", str(m, "payload.text"), eventTime(o))
			}
		case "TurnEnd":
			r.t.commit()
		}
		if typ == "" && m == nil {
			emit(r.t, o, o, str(o, "role"), id, o["content"])
		}
	case "kiro":
		if x := str(o, "session_id"); x != "" {
			r.declare(x)
			return nil
		}
		role := map[string]string{"Prompt": "user", "AssistantMessage": "assistant"}[str(o, "kind")]
		emit(r.t, o, o, role, id, field(o, "data.content"))
	case "junie":
		r.junie(o)
	case "antigravity":
		r.declare(s.folder(3))
		if strings.HasPrefix(filepath.Base(s.path), "transcript_full.") && s.selected[filepath.Join(filepath.Dir(s.path), "transcript.jsonl")] {
			return nil
		}
		if str(o, "status") != "DONE" {
			return nil
		}
		switch str(o, "type") {
		case "USER_INPUT":
			if str(o, "source") == "USER_EXPLICIT" {
				r.t.say(str(o, "step_index"), "user", userRequest(str(o, "content")), eventTime(o))
			}
		case "PLANNER_RESPONSE":
			if str(o, "source") == "MODEL" {
				r.t.public(str(o, "step_index"), "assistant", str(o, "content"), eventTime(o), len(list(o["tool_calls"])) == 0)
			}
		}
	case "otel":
		s.otel(o)
	case "ide":
		return r.idePatch(o)
	case "muse":
		if o["retained_frame"] != nil {
			for _, child := range list(o["children"]) {
				value, err := decodeString(str(child, "record_json"))
				if err != nil || object(value) == nil {
					return fmt.Errorf("invalid retained Muse record")
				}
				r.museRecord(object(value))
			}
		} else {
			r.museRecord(o)
		}
	case "opencode":
		// ICodeMate CLI records use the Claude-style event envelope.
		return r.treeEvent(o)
	default:
		return fmt.Errorf("unsupported line layout for %s", f.ID)
	}
	return nil
}
func (r *lineReader) museRecord(o obj) {
	if str(o, "stream.kind") != "session" || str(o, "payload_type") != "runtime.session" || str(o, "payload.kind") != "run" {
		return
	}
	stream := str(o, "stream.id")
	if stream == "" || stream != r.s.folder(1) {
		return
	}
	if r.turn == "" {
		r.turn = stream
	}
	if r.turn != stream {
		return
	}
	r.selectID(stream)
	if r.s.folder(2) == "subagent" {
		r.t.link(r.s.folder(3), "subagent")
	}
	e := object(field(o, "payload.event"))
	switch str(e, "kind") {
	case "started":
		r.t.say(str(o, "id"), "user", str(e, "prompt"), eventTime(o))
	case "assistant_message_committed":
		r.t.public(str(e, "message_id"), "assistant", str(e, "text"), eventTime(o), true)
	}
}
func (r *lineReader) finish() error {
	if r.t == nil {
		return nil
	}
	if len(r.rolloutItems) > 0 {
		r.finishRollout(false)
	}
	if len(r.tree) > 0 {
		if err := r.applyTree(); err != nil {
			return err
		}
	}
	if len(r.surface) > 0 {
		return r.applySurface()
	}
	if r.snapshot != nil {
		return r.s.snapshot(r.snapshot)
	}
	return nil
}

type node struct {
	key, parent     string
	msg             message
	dropped         bool
	weight, channel bool
}

func (r *lineReader) treeEvent(o obj) error {
	typ := str(o, "type")
	id := str(o, "uuid", "id")
	parent := str(o, "parentUuid", "parentId", "parent_id")
	if typ == "session" || typ == "session_start" || typ == "session_info" && r.s.format.ID == "tau" {
		if clawFormat(r.s.format.ID) && id != "" {
			id = clawID(r.s.path, id)
		}
		r.declare(id)
		if r.s.format.Family == "pi" && r.t != nil {
			parent := str(o, "branchedFrom", "parentSession")
			if parent != "" {
				parent = strings.TrimSuffix(filepath.Base(strings.ReplaceAll(parent, "\\", "/")), ".jsonl")
				rel := "fork"
				if r.s.format.ID == "omp" {
					rel = ""
				}
				r.t.link(parent, rel)
			}
		}
		return nil
	}
	if r.fixedID != "" {
		if typ == "assistant" || typ == "message" || typ == "system" || str(o, "sessionId") != "" {
			r.declare(r.fixedID)
		}
		if r.childParent != "" || strings.HasPrefix(r.fixedID, "agent-") {
			if r.childParent == "" {
				r.t.link(str(o, "sessionId", "session_id"), "subagent")
			}
			delete(o, "isSidechain")
		} else if (r.s.format.ID == "claude" || r.s.format.ID == "iflow") && !r.parentChecked && str(o, "sessionId", "session_id") != "" {
			r.parentChecked = true
			r.t.link(str(o, "sessionId", "session_id"), "continuation")
		}
	} else if clawFormat(r.s.format.ID) {
		if !r.t.identified && r.fallbackID != "" {
			r.declare(clawID(r.s.path, r.fallbackID))
		}
	} else {
		r.declare(str(o, "sessionId", "session_id"))
	}
	if typ == "session_header" {
		r.selectID(str(o, "session_id"))
		return nil
	}
	if typ == "item" && r.s.format.ID == "muse-personal" {
		if str(o, "source") != "runtime" {
			return nil
		}
		m := object(o["item"])
		if str(m, "type") == "message" || str(m, "type") == "message_parts" {
			emit(r.t, o, m, str(m, "role"), str(o, "seq"), val(m, "parts", "text"))
		}
		return nil
	}
	m := object(o["message"])
	channel := str(o, "origin.kind") == "channel" && boolAt(o, "isMeta")
	var rawUserVisible string
	hasRawUserVisible := false
	weight := false
	if typ == "user" && (!boolAt(o, "isMeta") || channel) && !boolAt(o, "isCompactSummary") {
		rawUserVisible = visible(m["content"])
		hasRawUserVisible = true
		rawUser := strings.TrimSpace(rawUserVisible)
		weight = claudeUserText(o, rawUser) != "" || (channel && tagBody(rawUser, "channel") != "")
	}
	if hidden(o) {
		if id != "" {
			r.tree = append(r.tree, node{key: id, parent: parent, weight: weight, channel: channel})
		}
		return nil
	}
	if typ == "leaf" {
		r.turn = str(o, "entry_id")
		return nil
	}
	r.tmp.messages = r.tmp.messages[:0]
	r.tmp.pending = r.tmp.pending[:0]
	clear(r.tmp.positions)
	r.tmp.seq = 0
	r.tmp.explicit = false
	r.tmp.inventory = false
	r.tmp.curByteOffset = r.s.curOffset
	r.tmp.curByteLen = r.s.curLen
	r.tmp.curLineNo = r.s.curLine
	if typ == "message" || typ == "user" || typ == "assistant" {
		role := str(m, "role")
		if role == "" {
			role = typ
		}
		content := val(m, "content", "parts")
		if role == "user" && r.s.format.Family == "claude" {
			if hasRawUserVisible && m["content"] != nil {
				content = claudeUserText(o, rawUserVisible)
			} else {
				content = claudeUserText(o, visible(content))
			}
		}
		emit(&r.tmp, o, m, role, id, content)
	}
	n := node{key: id, parent: parent, weight: weight, channel: channel}
	if len(r.tmp.pending) > 0 {
		n.msg = r.tmp.pending[0]
	} else if len(r.tmp.messages) > 0 {
		n.msg = r.tmp.messages[0]
	}
	if id == "" {
		if n.msg.role != "" {
			r.t.publish("", n.msg.role, n.msg.text, n.msg.at, n.msg.phase)
		}
		return nil
	}
	if n.msg.role != "" || parent != "" || typ == "user" || typ == "message" {
		r.tree = append(r.tree, n)
	}
	return nil
}
func (r *lineReader) applyTree() error {
	nodes := r.tree
	if r.s.format.ID == "claude" && r.turn == "" {
		if handled, err := r.claudeBranches(); err != nil || handled {
			return err
		}
	}
	// Hosts with parent IDs store multiple alternatives in the same log. Select
	// the active leaf; legacy append-only logs without links keep their ordering.
	if r.s.format.Family != "junie" && slices.ContainsFunc(nodes, func(n node) bool { return n.parent != "" }) {
		byID := make(map[string]int, len(nodes))
		for idx := range nodes {
			byID[nodes[idx].key] = idx
		}
		leaf := r.turn
		if leaf == "" {
			leaf = nodes[len(nodes)-1].key
		}
		seen := make(map[string]bool, len(nodes))
		chain := make([]int, 0, len(nodes))
		for leaf != "" {
			idx, ok := byID[leaf]
			if !ok {
				break
			}
			if seen[leaf] {
				return fmt.Errorf("cycle in message lineage")
			}
			seen[leaf] = true
			chain = append(chain, idx)
			leaf = nodes[idx].parent
		}
		if leaf == "" {
			for idx := range r.tree {
				candKey := r.tree[idx].key
				if !seen[candKey] {
					m := r.tree[idx].msg
					m.id = candKey
					r.t.retract(m)
				}
			}
		}
		for i := len(chain) - 1; i >= 0; i-- {
			n := &nodes[chain[i]]
			if !n.dropped && n.msg.role != "" {
				r.t.curByteOffset, r.t.curByteLen, r.t.curLineNo = n.msg.byteOffset, n.msg.byteLen, n.msg.lineNo
				r.t.publish(n.key, n.msg.role, n.msg.text, n.msg.at, n.msg.phase)
			}
		}
		return nil
	}
	for i := range nodes {
		n := &nodes[i]
		if !n.dropped && n.msg.role != "" {
			r.t.curByteOffset, r.t.curByteLen, r.t.curLineNo = n.msg.byteOffset, n.msg.byteLen, n.msg.lineNo
			r.t.publish(n.key, n.msg.role, n.msg.text, n.msg.at, n.msg.phase)
		}
	}
	return nil
}
func (r *lineReader) junie(o obj) {
	kind := str(o, "kind")
	t := eventTime(o)
	switch kind {
	case "UserPromptEvent":
		r.tree = append(r.tree, node{key: str(o, "requestId"), msg: message{role: "user", text: str(o, "presentablePrompt", "prompt"), at: t}})
	case "UserMessagesDroppedFromHistory", "UserMessagesFailedInHistory", "UserMessagesCommittedToHistory":
		for _, v := range list(o["userMessageIds"]) {
			for i := range r.tree {
				if r.tree[i].key == stringValue(v) {
					r.tree[i].dropped = kind != "UserMessagesCommittedToHistory"
				}
			}
		}
	case "SessionA2uxEvent":
		e := field(o, "event.agentEvent")
		if str(e, "kind") == "ResultBlockUpdatedEvent" && !boolAt(e, "cancelled") && str(o, "event.state") != "IN_PROGRESS" {
			r.tree = append(r.tree, node{key: str(e, "stepId"), msg: message{role: "assistant", text: str(e, "result"), at: t, phase: finalReply}})
		}
	}
}

// MatchIndexedJSONLMessage checks a full message against a single decoded line.
// The second result distinguishes unsupported layouts from a changed message.
// lineRecord is the one-based position within a multi-message line, if known.
func MatchIndexedJSONLMessage(format string, line map[string]any, want Record, lineRecord int) (matches, supported bool) {
	f := registry[format]
	if f.Family != "rollout" {
		return false, false
	}
	// Replay only the located record, including pre-session_meta rollouts.
	// A user message normally stays pending until a later turn boundary.
	s := scan{format: f, streams: make(map[string]*transcript)}
	r := lineReader{s: &s, legacyCodex: true}
	if r.accept(line) != nil || r.finish() != nil {
		return false, true
	}
	r.t.commit()
	session := r.t.sessionWithOptions(format, "", ReadOptions{NoSplit: true, FinalRepliesOnly: true})
	// A history mutation can contain several messages with the same role.
	// Match the indexed ID before comparing text. For anonymous messages the
	// reader assigns session-wide ordinals, which restart on single-line replay.
	// For older locators with no position, reject ambiguous matches.
	isOrdinal := func(id string) bool {
		suffix, ok := strings.CutPrefix(id, "ordinal-")
		if !ok {
			return false
		}
		n, err := strconv.Atoi(suffix)
		return err == nil && n > 0 && suffix == strconv.Itoa(n)
	}
	anonymous := isOrdinal(want.NativeMsgID)
	found := false
	for i, record := range session.Records {
		if record.Role != want.Role {
			continue
		}
		if anonymous && isOrdinal(record.NativeMsgID) {
			if lineRecord > 0 && lineRecord != i+1 {
				continue
			}
			if found || record.Content != want.Content {
				return false, true
			}
			found = true
		} else if record.NativeMsgID == want.NativeMsgID {
			return record.Content == want.Content, true
		}
	}
	return found, true
}

// Codex emits several projections of each turn. Prefer completed structured
// items, then response items, then legacy UI events, independently for each
// role. Preserve authored ordering when a legacy file spans several turns.
type rolloutItem struct {
	message
	priority int
}

func (r *lineReader) addRollout(role, id, body, at string, priority int, phase replyPhase) {
	if role != "user" && role != "assistant" || strings.TrimSpace(body) == "" || role == "user" && harnessFrame(body) {
		return
	}
	if role == "assistant" && IsAssistantToolFrame(body) {
		phase = intermediateReply
	}
	r.rolloutItems = append(r.rolloutItems, rolloutItem{
		message: message{
			phase:      phase,
			id:         id,
			role:       role,
			text:       body,
			at:         at,
			byteOffset: r.s.curOffset,
			byteLen:    r.s.curLen,
			lineNo:     r.s.curLine,
		},
		priority: priority,
	})
}

// A completed projection can arrive after the reply it belongs to. When
// projections contain the same number of items, the first copy of each
// ordinal determines dialogue order. Keep the best copy's text and locator.
func orderedRollout(items []rolloutItem) []rolloutItem {
	if len(items) < 2 {
		return items
	}
	slots := make([]int, len(items))
	for _, role := range []string{"user", "assistant"} {
		var copies [4][]int
		best := 0
		for i, m := range items {
			if m.role == role {
				copies[m.priority] = append(copies[m.priority], i)
				best = max(best, m.priority)
			}
		}
		if best == 0 {
			continue
		}
		for j, at := range copies[best] {
			first := at
			for _, indices := range copies[1:best] {
				if len(indices) == len(copies[best]) {
					first = min(first, indices[j])
					other := items[indices[j]]
					if items[at].phase == unmarkedReply && items[at].text == other.text && (items[at].id == "" || other.id == "" || items[at].id == other.id) {
						items[at].phase = other.phase
					}
				}
			}
			slots[first] = at + 1
		}
	}
	out := items[:0]
	for _, at := range slots {
		if at > 0 {
			out = append(out, items[at-1])
		}
	}
	return out
}

func (r *lineReader) finishRollout(closed bool) {
	r.emitRollout(orderedRollout(r.rolloutItems), closed)
	r.rolloutItems = nil
}

func (r *lineReader) emitRollout(items []rolloutItem, closed bool) {
	if closed {
		r.history = append(r.history, len(r.t.messages))
	}
	for _, m := range items {
		r.t.curByteOffset, r.t.curByteLen, r.t.curLineNo = m.byteOffset, m.byteLen, m.lineNo
		r.t.publish(m.id, m.role, m.text, m.at, m.phase)
	}
	if closed {
		r.t.commit()
	}
}

// Some exports omit the completion marker before the next start. Recover
// only the prefix through a final reply. Never publish unfinished work.
func (r *lineReader) startRollout() {
	items := orderedRollout(r.rolloutItems)
	r.rolloutItems = nil
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].role == "assistant" && items[i].phase != intermediateReply {
			r.emitRollout(items[:i+1], true)
			break
		}
	}
	r.t.explicit = true
	r.t.pending = nil
}

func legacyRolloutHeader(o obj) bool {
	_, hasInstructions := o["instructions"]
	return str(o, "id") != "" && hasInstructions && o["payload"] == nil
}

func (r *lineReader) rollout(o obj) error {
	p := object(o["payload"])
	typ := str(p, "type")
	event := str(o, "type")
	// Early Codex JSONL predates session_meta and event envelopes. AgentsView
	// keys this generation by its physical rollout stem, including the date.
	if event == "" && legacyRolloutHeader(o) && r.lineage.owner == "" {
		r.legacyCodex = true
		r.lineage.owner = strings.TrimSuffix(plainName(r.s.path), ".jsonl")
		r.declare(r.lineage.owner)
		return nil
	}
	if r.legacyCodex && event == "message" {
		role := str(o, "role")
		body := visible(o["content"])
		if !hidden(o) && (role != "user" || !harnessFrame(body)) {
			r.t.publish(str(o, "id"), role, body, eventTime(o), phaseOf(str(o, "phase")))
		}
		return nil
	}
	if event == "session_meta" {
		r.rolloutMeta(p, str(o, "ordinal"))
		return nil
	}
	if r.lineage.suppress(event, p) {
		return nil
	}
	switch event {
	case "history_mutation":
		if str(p, "operation") != "append" {
			return fmt.Errorf("unsupported history mutation %q", str(p, "operation"))
		}
		for _, it := range list(p["items"]) {
			if err := r.rollout(obj{"type": "response_item", "timestamp": o["timestamp"], "payload": it}); err != nil {
				return err
			}
		}
	case "response_item":
		if typ != "message" && typ != "" || hidden(p) || boolAt(p, "internal") {
			return nil
		}
		role := str(p, "role")
		r.addRollout(role, str(p, "id"), visible(p["content"]), eventTime(o), 2, phaseOf(str(p, "phase")))
	case "event_msg":
		switch typ {
		case "task_started", "turn_started":
			r.startRollout()
		case "turn_aborted", "task_aborted":
			r.t.pending = nil
			r.rolloutItems = nil
		case "user_message", "agent_message":
			role := "user"
			if typ == "agent_message" {
				role = "assistant"
			}
			r.addRollout(role, str(p, "id"), str(p, "message"), eventTime(o), 1, phaseOf(str(p, "phase")))
		case "item_completed":
			i := object(p["item"])
			role := map[string]string{"UserMessage": "user", "AgentMessage": "assistant", "userMessage": "user", "agentMessage": "assistant"}[str(i, "type")]
			r.addRollout(role, str(i, "id"), visible(val(i, "content", "text", "message")), eventTime(o), 3, phaseOf(str(i, "phase")))
		case "task_complete", "turn_complete":
			if p["error"] != nil {
				r.t.pending = nil
				r.rolloutItems = nil
				return nil
			}
			body := str(p, "last_agent_message")
			if body != "" && !slices.ContainsFunc(r.rolloutItems, func(m rolloutItem) bool {
				return m.role == "assistant" && (m.phase != intermediateReply || strings.TrimSpace(m.text) == strings.TrimSpace(body))
			}) {
				r.addRollout("assistant", "", body, eventTime(o), 3, finalReply)
			}
			r.finishRollout(true)
		case "session_rolled_back":
			n, _ := strconv.Atoi(str(p, "num_turns"))
			if n > 0 && n <= len(r.history) {
				for _, m := range r.t.messages[r.history[len(r.history)-n]:] {
					r.t.retract(m)
				}
				r.t.messages = r.t.messages[:r.history[len(r.history)-n]]
				r.history = r.history[:len(r.history)-n]
				r.t.positions = nil
				for i, m := range r.t.messages {
					if r.t.positions == nil {
						r.t.positions = map[string]int{}
					}
					r.t.positions[m.role+"\x00"+m.id] = i
				}
			}
		}
	}
	return nil
}
func harnessFrame(text string) bool {
	text = strings.TrimSpace(text)
	for _, tag := range []string{"<environment_context>", "<turn_aborted>", "<permissions instructions>", "<INSTRUCTIONS>", "# AGENTS.md instructions for ", "<collaboration_mode>", "<subagent_notification>"} {
		if strings.HasPrefix(text, tag) {
			return true
		}
	}
	return false
}
func userRequest(s string) string {
	if _, tail, ok := strings.Cut(s, "<USER_REQUEST>"); ok {
		if body, _, ok := strings.Cut(tail, "</USER_REQUEST>"); ok {
			return strings.TrimSpace(body)
		}
	}
	body, _, _ := strings.Cut(s, "<ADDITIONAL_METADATA>")
	return strings.TrimSpace(body)
}
