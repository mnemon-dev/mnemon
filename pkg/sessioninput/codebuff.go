package sessioninput

import (
	"fmt"
	"regexp"
	"strings"
)

var codebuffAgentKey = regexp.MustCompile("^[A-Za-z0-9._-]+$")

func (s *scan) codebuffMessages(root *transcript, rows []any) error {
	if rows == nil {
		return fmt.Errorf("missing Codebuff message array")
	}
	root.identified = true
	for _, row := range rows {
		m := object(row)
		if hidden(m) {
			continue
		}
		mid := str(m, "id")
		role := roleOf(str(m, "variant"))
		blocks := list(m["blocks"])
		if role != "assistant" || len(blocks) == 0 {
			emit(root, m, m, role, mid, m["content"])
			continue
		}
		body, err := s.codebuffBlocks(root.id, root, blocks, eventTime(m))
		if err != nil {
			return err
		}
		emit(root, m, m, role, mid, body)
	}
	return nil
}

// A nested agent shares a physical file with its caller. Its instruction and
// the caller's copy of its tool result are not user-authored dialogue.
func (s *scan) codebuffBlocks(root string, owner *transcript, blocks []any, at string) (string, error) {
	var text []string
	for _, b := range blocks {
		if hidden(b) {
			continue
		}
		switch str(b, "type") {
		case "text":
			body := str(b, "content")
			if body != "" && str(b, "textType") != "reasoning" && !boolAt(b, "thought") {
				text = append(text, body)
			}
		case "agent":
			children := list(field(b, "blocks"))
			if len(children) == 0 && strings.TrimSpace(str(b, "initialPrompt")) == "" {
				continue
			}
			key := str(b, "agentId")
			if key == "" {
				return "", fmt.Errorf("missing nested Codebuff agentId")
			}
			if !codebuffAgentKey.MatchString(key) {
				key = "h" + digest(key)[:16]
			}
			child := s.stream(root + "__subagent__" + key)
			child.identified = true
			child.link(owner.id, "subagent")
			reply, err := s.codebuffBlocks(root, child, children, at)
			if err != nil {
				return "", err
			}
			status := str(b, "status")
			child.public("reply", "assistant", reply, at, status == "complete" || status == "completed")
		}
	}
	return strings.Join(text, "\n"), nil
}
