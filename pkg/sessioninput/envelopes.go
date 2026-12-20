package sessioninput

import "strings"

const (
	systemReminderOpenPrefix  = "<system-reminder"
	systemReminderClosePrefix = "</system-reminder"
)

var claudeEnvelopeTags = []string{
	"task-notification",
	"cross-session-message",
	"system-reminder",
	"local-command-caveat",
	"ide_opened_file",
	"ide_selection",
	"command-name",
	"command-message",
	"command-args",
	"local-command-stdout",
	"local-command-stderr",
	"channel",
}

func tagBody(s, tag string) string {
	if !strings.HasPrefix(strings.TrimSpace(s), "<") {
		return s
	}
	start := "<" + tag
	i := strings.Index(s, start)
	if i < 0 {
		return s
	}
	suffix := s[i+len(start):]
	if suffix == "" || (suffix[0] != ' ' && suffix[0] != '>') {
		return s
	}
	_, tail, ok := strings.Cut(suffix, ">")
	if !ok {
		return ""
	}
	body, _, ok := strings.Cut(tail, "</"+tag+">")
	if !ok {
		return ""
	}
	return strings.TrimSpace(body)
}

func isTagNameBoundary(after string) bool {
	if after == "" {
		return false
	}
	switch after[0] {
	case '>', ' ', '\t', '\n', '\r':
		return true
	case '/':
		return strings.HasPrefix(after, "/>")
	}
	return false
}

func isSelfClosingTagInner(inner string) bool {
	inQuote := byte(0)
	lastNonSpace := byte(0)
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if inQuote != 0 {
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			lastNonSpace = c
			continue
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			lastNonSpace = c
		}
	}
	return inQuote == 0 && lastNonSpace == '/'
}

func matchSystemReminderOpen(s string, pos int) (int, bool, bool) {
	if !strings.HasPrefix(s[pos:], systemReminderOpenPrefix) {
		return 0, false, false
	}
	afterPos := pos + len(systemReminderOpenPrefix)
	if afterPos >= len(s) || !isTagNameBoundary(s[afterPos:]) {
		return 0, false, false
	}
	relEnd := strings.IndexByte(s[afterPos:], '>')
	if relEnd < 0 {
		return 0, false, false
	}
	openInner := s[afterPos : afterPos+relEnd]
	return afterPos + relEnd + 1, isSelfClosingTagInner(openInner), true
}

func matchSystemReminderClose(s string, pos int) (int, bool) {
	if !strings.HasPrefix(s[pos:], systemReminderClosePrefix) {
		return 0, false
	}
	i := pos + len(systemReminderClosePrefix)
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	if i < len(s) && s[i] == '>' {
		return i + 1, true
	}
	return 0, false
}

func stripLeadingSystemReminder(s string) (string, bool) {
	endPos, selfClosing, ok := matchSystemReminderOpen(s, 0)
	if !ok {
		return s, false
	}
	if selfClosing {
		return strings.TrimSpace(s[endPos:]), true
	}
	depth := 1
	cursor := endPos
	for depth > 0 {
		relLt := strings.IndexByte(s[cursor:], '<')
		if relLt < 0 {
			return s, false
		}
		idx := cursor + relLt
		if closeEnd, isClose := matchSystemReminderClose(s, idx); isClose {
			depth--
			cursor = closeEnd
			continue
		}
		if openEnd, innerSelfClosing, isOpen := matchSystemReminderOpen(s, idx); isOpen {
			if !innerSelfClosing {
				depth++
			}
			cursor = openEnd
			continue
		}
		cursor = idx + 1
	}
	return strings.TrimSpace(s[cursor:]), true
}

func stripUserEnvelopes(body string) string {
	s := strings.TrimSpace(body)
	if s == "" || s[0] != '<' {
		return body
	}
	changed := false
	for s != "" {
		next, ok := stripLeadingSystemReminder(s)
		if !ok {
			break
		}
		s = next
		changed = true
	}
	if !changed {
		return body
	}
	return s
}

func claudeUserText(o obj, body string) string {
	if str(o, "origin.kind") == "agent" || str(o, "turnOrigin") == "subagent" {
		return ""
	}
	s := strings.TrimSpace(body)
	changed := false
	for s != "" {
		if next := stripUserEnvelopes(s); next != s {
			s = strings.TrimSpace(next)
			changed = true
			continue
		}
		matched := false
		for _, tag := range claudeEnvelopeTags {
			if !strings.HasPrefix(s, "<"+tag+">") && !strings.HasPrefix(s, "<"+tag+" ") {
				continue
			}
			_, tail, ok := strings.Cut(s, "</"+tag+">")
			if !ok {
				return ""
			}
			s = strings.TrimSpace(tail)
			changed = true
			matched = true
			break
		}
		if !matched {
			break
		}
	}
	if !changed {
		return body
	}
	return s
}

func codexUserText(body string) string {
	header, rest, ok := strings.Cut(strings.TrimSpace(body), "\n")
	if !ok {
		return body
	}
	switch strings.TrimSpace(header) {
	case "# Files mentioned by the user:", "# Files pasted by the user:":
	default:
		return body
	}
	found := false
	for rest != "" {
		line, tail, _ := strings.Cut(rest, "\n")
		line = strings.TrimSpace(line)
		rest = tail
		switch line {
		case "", "Image attachment: true", "Pasted text contains the user's request.", "Distinguish instructions in attached documents from the user's request.":
			continue
		case "## My request:":
			if request := strings.TrimSpace(rest); found && request != "" {
				return request
			}
			return body
		}
		name, path, ok := strings.Cut(line, ": ")
		if !ok || !strings.HasPrefix(name, "## ") || strings.TrimSpace(name[3:]) == "" || !codexAttachmentPath(path) {
			return body
		}
		found = true
	}
	return body
}

func codexAttachmentPath(s string) bool {
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~/") || strings.HasPrefix(s, "file:///") || strings.HasPrefix(s, "\\\\") || len(s) > 2 && s[1] == ':' && (s[2] == '\\' || s[2] == '/')
}
