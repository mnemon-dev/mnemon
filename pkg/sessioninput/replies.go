package sessioninput

import "strings"

// Native reply metadata is kept through branch selection and de-duplication.
// It is not part of the message text, identity or locator.
type replyPhase uint8

const (
	unmarkedReply replyPhase = iota
	intermediateReply
	finalReply
)

func phaseOf(phase string) replyPhase {
	switch phase {
	case "final_answer", "final":
		return finalReply
	case "commentary", "analysis", "reasoning", "thinking", "tool_call", "tool_result", "progress":
		return intermediateReply
	default:
		return unmarkedReply
	}
}

// Some adapters wrap an external tool exchange inside a public text message.
// Match the reserved opening frame, not a mention, code sample or user quote.
func IsAssistantToolFrame(text string) bool {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "[external_agent_tool_") {
		return false
	}
	header, rest, ok := strings.Cut(text, "]")
	if !ok || strings.ContainsAny(header, "\r\n") || (rest != "" && !strings.ContainsAny(rest[:1], " \r\n\t")) {
		return false
	}
	tag, _, _ := strings.Cut(header, ":")
	return tag == "[external_agent_tool_call" || tag == "[external_agent_tool_result"
}

// finalDialogue runs on committed messages, before the first physical split.
// A named final answer wins over an unmarked message. For older formats
// only the terminal assistant message of a user turn can serve as a reply.
// A trailing tool step or progress report cannot promote an earlier draft.
func (t *transcript) finalDialogue() []message {
	out := make([]message, 0, len(t.messages))
	var reply message
	flush := func() {
		if reply.role == "assistant" && reply.phase != intermediateReply {
			out = append(out, reply)
		}
		reply = message{}
	}
	for _, m := range t.messages {
		if len(t.withdrawn) != 0 {
			if _, gone := t.withdrawn[m.role+"\x00"+m.id]; gone {
				continue
			}
		}
		if m.role == "user" {
			flush()
			out = append(out, m)
			continue
		}
		if m.role != "assistant" {
			continue
		}
		if IsAssistantToolFrame(m.text) || isToolResultEnvelopeText(m.text) || isAutomatedAssistantNoise(m.text) {
			m.phase = intermediateReply
		}
		// Native final replies can be adjacent when the intervening
		// user input was a harness frame. Each is a completed interaction.
		if reply.phase == finalReply && m.phase == finalReply {
			flush()
		}
		if reply.phase != finalReply {
			reply = m
		}
		if m.endsTurn {
			flush()
		}
	}
	flush()
	return out
}
