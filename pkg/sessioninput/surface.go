package sessioninput

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type surfaceEvent struct {
	seq       int
	typ, turn string
	msg       message
	hidden    bool
	inputOnly bool
}

// Packed deltas occupy one native sequence number per chunk, even though
// only confirmed assistant/message records can enter the public document.
func (r *lineReader) dshSequence(o obj, typ string) (int, error) {
	seqField := "seq"
	count := 1
	switch typ {
	case "text-chunks", "reasoning-chunks", "tool-call-chunks":
		seqField = "seq0"
		items := val(o, "data.texts", "data.args")
		count = len(list(items))
		if count == 0 || len(list(field(o, "data.dt"))) != count-1 {
			return 0, errors.New("invalid packed DSH sequence")
		}
	default:
		if _, known := dshEvents[typ]; !known && !boolAt(o, "ignorable") {
			return 0, errors.New("unsupported required DSH event")
		}
	}
	seq := r.nextDSHSeq
	if raw := str(o, seqField); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n != seq {
			return 0, fmt.Errorf("DSH sequence discontinuity: expected %d", seq)
		}
	} else if r.strictDSH {
		return 0, errors.New("missing DSH sequence number")
	}
	r.nextDSHSeq += count
	return seq, nil
}

func (r *lineReader) dsh(o obj) error {
	typ := str(o, "type")
	if typ == "session" {
		if v := str(o, "version"); v != "" {
			r.strictDSH = true
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > 4 {
				return fmt.Errorf("unsupported DSH session version %q", v)
			}
		}
		r.declare(str(o, "id"))
		r.seeded = boolAt(o, "isSeeded")
		if raw := str(o, "seedLength"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 {
				return fmt.Errorf("invalid DSH seedLength")
			}
			r.seedLength = n
		}
		relation := "fork"
		origin := strings.ToLower(str(o, "origin"))
		if origin == "subagent" || (str(o, "delegationDepth") != "" && str(o, "delegationDepth") != "0") {
			relation = "subagent"
			if r.t != nil {
				r.t.originKind = "subagent"
			}
		} else if origin == "cron" || origin == "scheduled" || origin == "automation" || origin == "headless" || origin == "heartbeat" {
			if r.t != nil {
				r.t.originKind = "automated"
			}
		}
		r.t.link(str(o, "parentSession"), relation)
		return nil
	}
	seq, err := r.dshSequence(o, typ)
	if err != nil {
		return err
	}
	if seq < r.seedLength {
		return nil
	}
	if r.seeded && typ == "session/end-seed" && boolAt(o, "data.inherited") {
		r.surface = nil
		return nil
	}
	op := object(o["surfaceOp"])
	if str(op, "op") == "replace" && !isDSHCompactionSurfaceEvent(typ, object(o["data"])) {
		lo, e1 := strconv.Atoi(str(op, "startSeq", "start"))
		hi, e2 := strconv.Atoi(str(op, "endSeq", "end"))
		if e1 != nil || e2 != nil {
			return errors.New("invalid surface replacement")
		}
		if lo > hi {
			lo, hi = hi, lo
		}
		for i := range r.surface {
			if r.surface[i].seq >= lo && r.surface[i].seq <= hi && r.surface[i].seq < seq {
				r.surface[i].hidden = true
			}
		}
	}
	e := surfaceEvent{seq: seq, typ: typ, turn: str(o, "data.turn"), hidden: str(o, "surface") == "shadowed"}
	d := object(o["data"])
	m := object(d["message"])
	if m == nil {
		m = d
	}
	switch typ {
	case "turn/start":
	case "turn/end":
		switch str(d, "reason.kind") {
		case "", "completed":
		case "max-tokens":
			e.inputOnly = true
		default:
			e.hidden = true
		}
	case "user/message", "assistant/message":
		role := strings.TrimSuffix(typ, "/message")
		if given := str(m, "role"); given != "" && given != role {
			return nil
		}
		source := val(d, "source", "message.source")
		kind := str(source, "kind")
		if str(source, "plugin") == "dsh-mnemon" || role == "user" && kind != "user" || role == "assistant" && kind != "" && kind != "model" && kind != "assistant" {
			return nil
		}
		content := val(d, "content", "message.content")
		phase := phaseOf(str(d, "message.phase", "phase"))
		body, literal := content.(string)
		if !literal {
			var parts []string
			for _, part := range list(content) {
				if isToolCallPartType(str(part, "type")) {
					phase = intermediateReply
				}
				if str(part, "type") == "text" && !boolAt(part, "thought") && !hidden(part) {
					if text := strings.TrimSpace(str(part, "text")); text != "" {
						parts = append(parts, text)
					}
				}
			}
			body = strings.Join(parts, "\n\n")
		}
		key := str(m, "id")
		if key == "" {
			key = strconv.Itoa(seq)
		}
		if len(list(val(d, "message.toolCalls", "toolCalls", "message.tool_calls", "tool_calls"))) != 0 ||
			isOngoingFinishReason(str(d, "message.finishReason", "finishReason", "message.finish_reason", "finish_reason")) {
			phase = intermediateReply
		}
		e.msg = message{
			phase:      phase,
			id:         key,
			role:       role,
			text:       body,
			at:         eventTime(o),
			byteOffset: r.s.curOffset,
			byteLen:    r.s.curLen,
			lineNo:     r.s.curLine,
		}
	default:
		return nil
	}
	r.surface = append(r.surface, e)
	return nil
}
func (r *lineReader) applySurface() error {
	r.t.explicit = true
	active := ""
	opened := false
	for _, e := range r.surface {
		switch e.typ {
		case "turn/start":
			active = e.turn
			opened = !e.hidden
			r.t.pending = nil
		case "turn/end":
			if opened && !e.hidden && (e.turn == "" || active == "" || e.turn == active) {
				if e.inputOnly {
					r.t.pending = slices.DeleteFunc(r.t.pending, func(m message) bool { return m.role != "user" })
				}
				r.t.commit()
			} else {
				r.t.pending = nil
			}
			opened = false
		default:
			if e.hidden {
				r.t.retract(e.msg)
			} else if opened {
				m := e.msg
				r.t.curByteOffset, r.t.curByteLen, r.t.curLineNo = m.byteOffset, m.byteLen, m.lineNo
				if m.role == "assistant" && m.phase == intermediateReply && strings.TrimSpace(m.text) == "" && len(r.t.pending) > 0 {
					last := &r.t.pending[len(r.t.pending)-1]
					if last.role == "assistant" && last.phase == unmarkedReply {
						last.phase = intermediateReply
					}
				}
				r.t.sayPhase(m.id, m.role, m.text, m.at, m.phase)
			}
		}
	}
	return nil
}

func (r *lineReader) idePatch(o obj) error {
	kind := str(o, "kind")
	if kind == "0" {
		r.snapshot = o["v"]
		return nil
	}
	if r.snapshot == nil {
		return errors.New("chat patch without initial state")
	}
	path := list(o["k"])
	if len(path) == 0 || len(path) > 64 {
		return errors.New("invalid chat patch path")
	}
	next, err := patchValue(r.snapshot, path, kind, o)
	if err == nil {
		r.snapshot = next
	}
	return err
}
func patchValue(cur any, keys []any, kind string, op obj) (any, error) {
	if len(keys) == 0 {
		switch kind {
		case "1":
			return op["v"], nil
		case "2":
			old := list(cur)
			if at := str(op, "i"); at != "" {
				n, e := strconv.Atoi(at)
				if e != nil || n < 0 || n > len(old) {
					return nil, errors.New("bad splice index")
				}
				old = old[:n]
			}
			return append(old, list(op["v"])...), nil
		case "3":
			return nil, nil
		}
		return nil, fmt.Errorf("unknown chat patch operation %q", kind)
	}
	key := keys[0]
	switch c := cur.(type) {
	case map[string]any:
		k, ok := key.(string)
		if !ok {
			return nil, errors.New("non-string chat property")
		}
		if len(keys) == 1 && kind == "3" {
			delete(c, k)
			return c, nil
		}
		n, err := patchValue(c[k], keys[1:], kind, op)
		if err != nil {
			return nil, err
		}
		c[k] = n
		return c, nil
	case []any:
		i, err := strconv.Atoi(stringValue(key))
		if err != nil || i < 0 || i >= len(c) {
			return nil, errors.New("bad chat array index")
		}
		if len(keys) == 1 && kind == "3" {
			return slices.Delete(c, i, i+1), nil
		}
		n, err := patchValue(c[i], keys[1:], kind, op)
		if err != nil {
			return nil, err
		}
		c[i] = n
		return c, nil
	}
	return nil, errors.New("invalid chat patch target")
}

// isDSHCompactionSurfaceEvent distinguishes context-window compaction events
// (sliding older settled turns out of the LLM prompt window, which MUST remain
// preserved in long-term raw records R) from genuine user turn rewinds/edits.
func isDSHCompactionSurfaceEvent(typ string, data obj) bool {
	low := strings.ToLower(strings.TrimSpace(typ))
	if strings.HasPrefix(low, "compaction/") || low == "session/compact" || low == "context/compact" || low == "surface/compact" {
		return true
	}
	if data == nil {
		return false
	}
	reason := strings.ToLower(str(data, "reason", "reason.kind", "kind"))
	if reason == "compaction" || reason == "compact" {
		return true
	}
	src := val(data, "source", "message.source")
	srcKind := strings.ToLower(str(src, "kind"))
	return srcKind == "compaction" || srcKind == "compact"
}
