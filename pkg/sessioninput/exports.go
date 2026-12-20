package sessioninput

import (
	"archive/zip"
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

func eachLine(r io.Reader, fn func(obj) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 65536), maxRecordBytes)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		v, err := decode(sc.Bytes())
		if err != nil {
			return err
		}
		if err = fn(object(v)); err != nil {
			return err
		}
	}
	return sc.Err()
}
func (s *scan) archive() error {
	z, err := zip.OpenReader(s.path)
	if err != nil {
		return err
	}
	defer z.Close()
	defer func() { s.member = "" }()
	used := 0
	size := uint64(0)
	for _, entry := range z.File {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		name := path.Base(entry.Name)
		lower := strings.ToLower(name)
		jsonMatch := strings.HasSuffix(lower, ".json") && (lower == "conversations.json" || strings.HasPrefix(lower, "conversations-") || s.format.ID == "grok-web" && strings.Contains(lower, "responses"))
		htmlMatch := s.format.ID == "gemini-apps" && strings.HasSuffix(lower, ".html") && strings.Contains(strings.ToLower(entry.Name), "gemini")
		if !jsonMatch && !htmlMatch {
			continue
		}
		if !entry.Mode().IsRegular() || !filepath.IsLocal(filepath.FromSlash(entry.Name)) {
			continue
		}
		if entry.UncompressedSize64 > maxSnapshotBytes || size+entry.UncompressedSize64 > 2<<30 {
			return errors.New("oversize conversation export")
		}
		size += entry.UncompressedSize64
		f, err := entry.Open()
		if err != nil {
			return err
		}
		b, err := bounded(f, maxSnapshotBytes)
		f.Close()
		if err != nil {
			return err
		}
		s.member = entry.Name
		if htmlMatch {
			err = s.takeout(b)
		} else {
			var v any
			v, err = decode(b)
			if err == nil {
				err = s.export(v)
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		used++
	}
	if used == 0 {
		return errors.New("archive has no matching conversation export")
	}
	return nil
}
func (s *scan) export(v any) error {
	if rows, ok := v.([]any); ok {
		for _, conv := range rows {
			if err := s.ctx.Err(); err != nil {
				return err
			}
			if err := s.export(conv); err != nil {
				return err
			}
		}
		return nil
	}
	o := object(v)
	t := s.stream(str(o, "uuid", "conversation_id", "conversationId", "id"))
	switch s.format.ID {
	case "chatgpt":
		nodes := object(o["mapping"])
		if nodes == nil {
			return errors.New("missing ChatGPT message mapping")
		}
		leaf := str(o, "current_node")
		if leaf == "" {
			return errors.New("ChatGPT export has no selected node")
		}
		chain, err := ancestors(nodes, leaf, "parent", false)
		if err != nil {
			return err
		}
		for _, other := range nodes {
			m := field(other, "message")
			t.retract(message{id: str(m, "id"), role: roleOf(str(m, "author.role"))})
		}
		for _, v := range chain {
			m := object(v["message"])
			if m == nil || hidden(m) {
				continue
			}
			if x := str(m, "recipient"); x != "" && x != "all" {
				continue
			}
			if ch := str(m, "channel"); ch != "" && ch != "final" {
				continue
			}
			if status := str(m, "status"); status != "" && status != "finished_successfully" {
				continue
			}
			kind := str(m, "content.content_type")
			if kind != "text" && kind != "multimodal_text" {
				continue
			}
			role := roleOf(str(m, "author.role"))
			t.say(str(m, "id"), role, visible(field(m, "content.parts")), eventTime(m))
			t.commit()
		}
	case "claude-ai":
		rows, ok := o["chat_messages"].([]any)
		if !ok {
			return errors.New("missing Claude.ai chat_messages")
		}
		ordered := make([]obj, 0, len(rows))
		idx := map[string]any{}
		for _, x := range rows {
			m := object(x)
			ordered = append(ordered, m)
			idx[str(m, "uuid")] = m
		}
		if leaf := str(o, "current_leaf_message_uuid"); leaf != "" {
			var err error
			for _, other := range ordered {
				t.retract(message{id: str(other, "uuid"), role: roleOf(str(other, "sender"))})
			}
			ordered, err = ancestors(idx, leaf, "parent_message_uuid", false)
			if err != nil {
				return err
			}
		}
		for _, m := range ordered {
			if hidden(m) {
				continue
			}
			body := visible(m["content"])
			if len(list(m["content"])) == 0 {
				body = str(m, "text")
			}
			t.say(str(m, "uuid"), roleOf(str(m, "sender")), body, eventTime(m))
			t.commit()
		}
	case "grok-web":
		rows := list(o["responses"])
		if rows == nil {
			rows = list(field(o, "responses.responses"))
		}
		if rows == nil {
			return errors.New("missing Grok responses")
		}
		idx := map[string]any{}
		leaf := ""
		latest := ""
		for _, v := range rows {
			id := str(v, "responseId")
			idx[id] = v
			t.retract(message{id: id, role: roleOf(str(v, "sender"))})
			if !boolAt(v, "partial") && str(v, "message") != "" && str(v, "createTime") >= latest {
				latest = str(v, "createTime")
				leaf = id
			}
		}
		chain, err := ancestors(idx, leaf, "parentResponseId", true)
		if err != nil {
			return err
		}
		for _, m := range chain {
			if !boolAt(m, "partial") {
				t.say(str(m, "responseId"), roleOf(str(m, "sender")), str(m, "message"), stamp(m["createTime"]))
				t.commit()
			}
		}
	case "gemini-apps":
		pages, ok := o["turns"].([]any)
		if !ok {
			return errors.New("expected a Gemini Apps conversation or Takeout HTML")
		}
		var turns []any
		for _, p := range pages {
			turns = append(turns, list(p)...)
		}
		slices.Reverse(turns)
		for _, v := range turns {
			id := stringValue(index(index(v, 0), 1))
			prompt := stringValue(index(index(index(v, 2), 0), 0))
			replies := index(v, 3)
			sel := stringValue(index(replies, 3))
			choices := list(index(replies, 0))
			t.say(id, "user", prompt, "")
			for i, c := range choices {
				if stringValue(index(c, 0)) == sel || sel == "" && i == 0 {
					t.say(id, "assistant", visible(index(c, 1)), "")
					break
				}
			}
			t.commit()
		}
	}
	return nil
}
func ancestors(nodes map[string]any, leaf, parent string, allowMissingRoot bool) ([]obj, error) {
	var chain []obj
	seen := map[string]bool{}
	for leaf != "" && leaf != "00000000-0000-4000-8000-000000000000" && leaf != "00000000-0000-0000-0000-000000000000" {
		if seen[leaf] {
			return nil, errors.New("cyclic conversation branch")
		}
		seen[leaf] = true
		v, ok := nodes[leaf]
		if !ok {
			if allowMissingRoot && len(chain) > 0 {
				break
			}
			return nil, errors.New("incomplete selected conversation branch")
		}
		n := object(v)
		chain = append(chain, n)
		leaf = str(n, parent)
	}
	slices.Reverse(chain)
	return chain, nil
}
func index(v any, i int) any {
	a := list(v)
	if i >= 0 && i < len(a) {
		return a[i]
	}
	return nil
}
func (s *scan) textFile(ext string, b []byte) error {
	if s.format.ID == "gemini-apps" && ext == ".html" {
		return s.takeout(b)
	}
	if s.format.ID != "aider" && s.format.ID != "cursor" {
		return errors.New("unrecognized text transcript")
	}
	var t *transcript
	role := ""
	var lines []string
	flush := func() {
		if t != nil && role != "" {
			body := strings.TrimSpace(strings.Join(lines, "\n"))
			if s.format.ID == "cursor" && role == "user" {
				body = tagBody(body, "user_query")
			}
			t.public("", role, body, "", true)
		}
		lines = nil
	}
	counts := map[string]int{}
	fence := false
	for _, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		if s.format.ID == "aider" {
			if !fence && strings.HasPrefix(line, "# aider chat started at ") {
				flush()
				ts := strings.TrimSpace(strings.TrimPrefix(line, "# aider chat started at "))
				t = s.stream(sha256Text([]byte(s.path + "\x00" + ts + "\x00" + strconv.Itoa(counts[ts]))))
				counts[ts]++
				role = ""
				continue
			}
			if !fence && strings.HasPrefix(line, "#### ") {
				flush()
				role = "user"
				lines = []string{strings.TrimPrefix(line, "#### ")}
				continue
			}
			if !fence && strings.HasPrefix(line, "> ") {
				continue
			}
			if role == "user" && strings.TrimSpace(line) != "" {
				flush()
				role = "assistant"
			}
		} else {
			if t == nil {
				t = s.stream(s.nativeLineID())
			}
			switch strings.TrimSpace(line) {
			case "user:", "assistant:":
				if !fence {
					flush()
					role = strings.TrimSuffix(strings.TrimSpace(line), ":")
					continue
				}
			}
			if !fence && (strings.HasPrefix(line, "[Tool call]") || strings.HasPrefix(line, "[Tool result]") || strings.HasPrefix(line, "[Thinking]")) {
				flush()
				role = ""
				continue
			}
		}
		if strings.HasPrefix(strings.TrimSpace(line), "\x60\x60\x60") {
			fence = !fence
		}
		lines = append(lines, line)
	}
	flush()
	return nil
}

// Activity timestamps also delimit the user prompt from the explicitly
// displayed reply in newer Takeout exports. Unknown zones remain unknown.
func takeoutStamp(line string) (string, bool) {
	words := strings.Fields(line)
	if len(words) < 5 {
		return "", false
	}
	clock := strings.Join(words[:5], " ")
	local, err := time.Parse("Jan 2, 2006, 3:04:05 PM", clock)
	if err != nil {
		return "", false
	}
	if len(words) != 6 {
		return "", len(words) == 5
	}
	zone := words[5]
	offset, ok := map[string]int{"GMT": 0, "UTC": 0, "PST": -8, "PDT": -7, "MST": -7, "MDT": -6, "CST": -6, "CDT": -5, "EST": -5, "EDT": -4}[zone]
	if ok {
		return local.Add(-time.Duration(offset) * time.Hour).Format(time.RFC3339), true
	}
	if strings.HasPrefix(zone, "GMT") {
		parsed, err := time.Parse("Jan 2, 2006, 3:04:05 PM -07:00", clock+" "+strings.TrimPrefix(zone, "GMT"))
		if err == nil {
			return parsed.UTC().Format(time.RFC3339), true
		}
	}
	return "", true
}
func (s *scan) takeout(b []byte) error {
	doc, err := html.Parse(bytes.NewReader(b))
	if err != nil {
		return err
	}
	var walk func(*html.Node) error
	count := 0
	walk = func(n *html.Node) error {
		if !hasClass(n, "outer-cell") {
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if err := walk(c); err != nil {
					return err
				}
			}
			return nil
		}
		h, body := findClass(n, "header-cell"), findClass(n, "content-cell")
		if h == nil || body == nil {
			return nil
		}
		header, lines := elementText(h), elementText(body)
		if !slices.Contains(header, "Gemini Apps") || len(lines) == 0 {
			return nil
		}
		var prompt, reply, at, clock string
		if slices.Contains(header, "Prompted") {
			// Legacy activity frames lack an unambiguous reply boundary.
			prompt = lines[0]
			for _, line := range header {
				if value, ok := takeoutStamp(line); ok {
					at, clock = value, line
					break
				}
			}
		} else {
			head := strings.Fields(lines[0])
			if len(head) == 0 || head[0] != "Prompted" {
				return nil
			}
			lines[0] = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[0]), "Prompted"))
			cut := -1
			for i, line := range lines {
				if value, ok := takeoutStamp(line); ok {
					if cut >= 0 {
						return errors.New("ambiguous Gemini activity timestamp")
					}
					cut, at, clock = i, value, line
				}
			}
			if cut < 0 {
				return errors.New("Gemini activity lacks a prompt/reply boundary")
			}
			prompt = strings.TrimSpace(strings.Join(lines[:cut], "\n"))
			reply = strings.Join(lines[cut+1:], "\n")
		}
		if prompt == "" {
			return errors.New("Gemini activity lacks a public prompt")
		}
		t := s.stream("activity-" + digest(clock+"\x00"+prompt))
		t.say("prompt", "user", prompt, at)
		t.say("reply", "assistant", reply, at)
		t.commit()
		count++
		return nil
	}
	if err = walk(doc); err != nil {
		return err
	}
	if count == 0 {
		return errors.New("no Gemini Apps Prompted activities")
	}
	return nil
}
func hasClass(n *html.Node, name string) bool {
	for _, a := range n.Attr {
		if a.Key == "class" && slices.Contains(strings.Fields(a.Val), name) {
			return true
		}
	}
	return false
}
func findClass(n *html.Node, name string) *html.Node {
	if hasClass(n, name) {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if v := findClass(c, name); v != nil {
			return v
		}
	}
	return nil
}
func elementText(n *html.Node) []string {
	var lines []string
	var content strings.Builder
	flush := func() {
		if s := strings.TrimSpace(content.String()); s != "" {
			lines = append(lines, s)
		}
		content.Reset()
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			content.WriteString(n.Data)
			return
		}
		switch n.Data {
		case "script", "style", "template", "noscript":
			return
		case "br", "p", "h3", "div", "li", "pre":
			flush()
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		switch n.Data {
		case "p", "h3", "div", "li", "pre":
			flush()
		}
	}
	walk(n)
	flush()
	return lines
}
