// Package sessioninput reads explicitly selected local harness artifacts and
// projects public dialogue into the standard records accepted by Horizon Sources.
package sessioninput

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type Record struct {
	ID          string `json:"id"`
	NativeMsgID string `json:"-"`
	Role        string `json:"role,omitempty"`
	TurnKind    string `json:"turnKind,omitempty"`
	Title       string `json:"title,omitempty"`
	Content     string `json:"content"`
	Locator     string `json:"locator"`
	EventAt     string `json:"eventAt,omitempty"`
	ByteOffset  int64  `json:"-"`
	ByteLen     int    `json:"-"`
	LineNo      int    `json:"-"`
}
type Session struct {
	Status        string   `json:"status"`
	Parents       []Parent `json:"parents,omitempty"`
	ownedPrefixes map[string]string
	Withdrawn     []string `json:"withdrawnLocators,omitempty"`
	Artifacts     []string `json:"artifacts"`
	Format        string   `json:"format"`
	ID            string   `json:"sessionId"`
	SourceID      string   `json:"sourceId"`
	OriginKind    string   `json:"originKind,omitempty"`
	Title         string   `json:"title,omitempty"`
	ProjectName   string   `json:"projectName,omitempty"`
	CWD           string   `json:"cwd,omitempty"`
	GitBranch     string   `json:"gitBranch,omitempty"`
	PrimaryModel  string   `json:"primaryModel,omitempty"`
	Refs          []string `json:"refs,omitempty"`
	Records       []Record `json:"records"`
	Pending       int      `json:"pendingMessages,omitempty"`
}
type message struct {
	id, role, text, at string
	phase              replyPhase
	endsTurn           bool
	byteOffset         int64
	byteLen            int
	lineNo             int
}
type transcript struct {
	lastArtifact    string
	opaque, decoded bool
	parents         map[string]string
	identified      bool
	inventory       bool
	artifacts       map[string]bool
	withdrawn       map[string]message
	id              string
	messages        []message
	pending         []message
	positions       map[string]int
	seq             int
	explicit        bool
	curByteOffset   int64
	curByteLen      int
	curLineNo       int
	title           string
	originKind      string
	projectName     string
	cwd             string
	gitBranch       string
	primaryModel    string
	refs            []string
	refSet          map[string]bool
}

func digest(s string) string {
	var sum [32]byte
	if len(s) <= 256 {
		var in [256]byte
		n := copy(in[:], s)
		sum = sha256.Sum256(in[:n])
	} else {
		sum = sha256.Sum256([]byte(s))
	}
	var out [32]byte
	hex.Encode(out[:], sum[:16])
	return string(out[:])
}

func messageID1AndPrefix(m message) (string, string) {
	total := len(m.role) + 1 + len(m.id)
	var sum [32]byte
	if total <= 256 {
		var in [256]byte
		n := copy(in[:], m.role)
		in[n] = 0
		n++
		n += copy(in[n:], m.id)
		sum = sha256.Sum256(in[:n])
	} else {
		buf := make([]byte, total)
		n := copy(buf, m.role)
		buf[n] = 0
		copy(buf[n+1:], m.id)
		sum = sha256.Sum256(buf)
	}
	var out [38]byte
	copy(out[:4], "msg-")
	hex.Encode(out[4:36], sum[:16])
	out[36] = '-'
	out[37] = '1'
	id1 := string(out[:38])
	return id1, id1[:37]
}
func (t *transcript) say(id, role, body, at string) {
	t.sayPhase(id, role, body, at, unmarkedReply)
}

func (t *transcript) sayPhase(id, role, body, at string, phase replyPhase) {
	if role != "user" && role != "assistant" {
		return
	}
	if role == "user" {
		body = stripUserEnvelopes(body)
	}
	if strings.TrimSpace(body) == "" {
		return
	}
	if t.inventory {
		body = ""
	}
	t.seq++
	if id == "" {
		id = fmt.Sprintf("ordinal-%d", t.seq)
	}
	t.pending = append(t.pending, message{
		id:         id,
		role:       role,
		text:       body,
		phase:      phase,
		at:         at,
		byteOffset: t.curByteOffset,
		byteLen:    t.curByteLen,
		lineNo:     t.curLineNo,
	})
}
func (t *transcript) commit() {
	if t.explicit && len(t.pending) > 0 {
		t.pending[len(t.pending)-1].endsTurn = true
	}
	if t.positions == nil {
		t.positions = make(map[string]int)
	}
	for _, m := range t.pending {
		k := m.role + "\x00" + m.id
		if len(t.withdrawn) > 0 {
			delete(t.withdrawn, k)
		}
		if i, ok := t.positions[k]; ok {
			t.messages[i] = m
		} else {
			t.positions[k] = len(t.messages)
			t.messages = append(t.messages, m)
		}
	}
	t.pending = nil
}
func (t *transcript) public(id, role, body, at string, final bool) {
	phase := unmarkedReply
	if !final {
		phase = intermediateReply
	}
	t.publish(id, role, body, at, phase)
}

func (t *transcript) publish(id, role, body, at string, phase replyPhase) {
	t.sayPhase(id, role, body, at, phase)
	if !t.explicit && role == "assistant" && phase != intermediateReply && strings.TrimSpace(body) != "" {
		t.commit()
	}
}
func (t *transcript) retract(m message) {
	if m.role == "" || m.id == "" {
		return
	}
	if t.withdrawn == nil {
		t.withdrawn = map[string]message{}
	}
	t.withdrawn[m.role+"\x00"+m.id] = message{id: m.id, role: m.role}
}
func locatorFor(format, session string, m message) string {
	locator := "session://" + format + "/" + url.PathEscape(session) + "#" + m.role + "/" + url.PathEscape(m.id)
	if len(locator) > 2000 {
		return "session://" + format + "/" + digest(session) + "#" + m.role + "/" + digest(m.id)
	}
	return locator
}

// OwnsChunk reports whether a remote document ID belongs to the native message
// at this locator. Other documents in the same Source can use the same locator.
func (s Session) OwnsChunk(locator, id string) bool {
	prefix, ok := s.ownedPrefixes[locator]
	if !ok {
		return false
	}
	part, ok := strings.CutPrefix(id, prefix)
	n, err := strconv.Atoi(part)
	return ok && err == nil && n > 0 && strconv.Itoa(n) == part
}
func messagePrefix(m message) string { return "msg-" + digest(m.role+"\x00"+m.id) + "-" }
func (t *transcript) session(format, path string) Session {
	return t.sessionWithOptions(format, path, ReadOptions{})
}

func (t *transcript) sessionWithOptions(format, path string, opts ReadOptions) Session {
	if t.id == "" {
		t.id = "file-" + digest(filepath.ToSlash(path))
	}
	source := sourceID(format, t.id)
	identity := t.id
	if (format == "openclaw" || format == "qclaw") && strings.HasPrefix(identity, "main:") {
		identity = strings.TrimPrefix(identity, "main:")
	}
	projectName := t.projectName
	if projectName == "" && t.cwd != "" {
		base := filepath.Base(filepath.Clean(t.cwd))
		if base != "" && base != "." && base != string(filepath.Separator) {
			projectName = base
		}
	}
	s := Session{
		ownedPrefixes: make(map[string]string, len(t.messages)+len(t.withdrawn)),
		Format:        format,
		ID:            t.id,
		SourceID:      source,
		OriginKind:    t.originKind,
		Title:         t.title,
		ProjectName:   projectName,
		CWD:           t.cwd,
		GitBranch:     t.gitBranch,
		PrimaryModel:  t.primaryModel,
		Refs:          slices.Clone(t.refs),
		Records:       make([]Record, 0, len(t.messages)),
		Pending:       len(t.pending),
	}
	summary := t.summary(format)
	s.Artifacts, s.Parents, s.Status = summary.Artifacts, summary.Parents, summary.Status
	if s.OriginKind == "" {
		for _, p := range s.Parents {
			if p.Relation == "subagent" {
				s.OriginKind = "subagent"
				break
			}
		}
	}
	for _, m := range t.withdrawn {
		locator := locatorFor(format, identity, m)
		s.Withdrawn = append(s.Withdrawn, locator)
		s.ownedPrefixes[locator] = messagePrefix(m)
	}
	slices.Sort(s.Withdrawn)
	maxMsgBytes := opts.MaxMessageBytes
	if opts.NoSplit && maxMsgBytes <= 0 {
		maxMsgBytes = defaultMaxIndexMessageBytes
	}
	inAutomatedTurn := false
	userTurnsTotal := 0
	userTurnsAutomated := 0
	locBase := "session://" + format + "/" + url.PathEscape(identity) + "#"
	userLocBase := locBase + "user/"
	asstLocBase := locBase + "assistant/"
	messages := t.messages
	if opts.FinalRepliesOnly {
		messages = t.finalDialogue()
	}
	for _, m := range messages {
		if len(t.withdrawn) > 0 {
			if _, withdrawn := t.withdrawn[m.role+"\x00"+m.id]; withdrawn {
				continue
			}
		}
		body := m.text
		if format == "codex" && m.role == "user" {
			body = codexUserText(body)
		}
		clean := IndexedMessageText(body)
		if isToolResultEnvelopeText(clean) {
			continue
		}
		turnKind := ""
		if m.role == "user" {
			userTurnsTotal++
			if isAutomatedHarnessFrame(clean) {
				inAutomatedTurn = true
				userTurnsAutomated++
				turnKind = "automated"
			} else {
				inAutomatedTurn = false
			}
		} else if inAutomatedTurn || isAutomatedAssistantNoise(clean) {
			turnKind = "automated"
		}
		if s.Title == "" && m.role == "user" && turnKind != "automated" && strings.TrimSpace(clean) != "" {
			s.Title = summarizeTitle(clean)
		}
		var roleLocBase string
		switch m.role {
		case "user":
			roleLocBase = userLocBase
		case "assistant":
			roleLocBase = asstLocBase
		default:
			roleLocBase = locBase + m.role + "/"
		}
		escapedID := url.PathEscape(m.id)
		var locator string
		if len(roleLocBase)+len(escapedID) > 2000 {
			locator = "session://" + format + "/" + digest(identity) + "#" + m.role + "/" + digest(m.id)
		} else {
			locator = roleLocBase + escapedID
		}
		id1, prefix := messageID1AndPrefix(m)
		s.ownedPrefixes[locator] = prefix
		if opts.NoSplit {
			body := clean
			if len(body) > maxMsgBytes {
				size := maxMsgBytes
				for size > 0 && !utf8.RuneStart(body[size]) {
					size--
				}
				body = body[:size]
			}
			s.Records = append(s.Records, Record{
				ID:          id1,
				NativeMsgID: m.id,
				Role:        m.role,
				TurnKind:    turnKind,
				Content:     body,
				Locator:     locator,
				EventAt:     m.at,
				ByteOffset:  m.byteOffset,
				ByteLen:     m.byteLen,
				LineNo:      m.lineNo,
			})
			continue
		}
		for part := 1; len(clean) > 0; part++ {
			size := min(len(clean), 100000)
			for size < len(clean) && !utf8.RuneStart(clean[size]) {
				size--
			}
			id := id1
			if part > 1 {
				id = prefix + strconv.Itoa(part)
			}
			s.Records = append(s.Records, Record{
				ID:          id,
				NativeMsgID: m.id,
				Role:        m.role,
				TurnKind:    turnKind,
				Content:     clean[:size],
				Locator:     locator,
				EventAt:     m.at,
				ByteOffset:  m.byteOffset,
				ByteLen:     m.byteLen,
				LineNo:      m.lineNo,
			})
			clean = clean[size:]
		}
	}
	if s.OriginKind == "" && userTurnsTotal > 0 && userTurnsTotal == userTurnsAutomated {
		s.OriginKind = "automated"
	}
	if s.Title == "" {
		for _, rec := range s.Records {
			if rec.Role == "user" && strings.TrimSpace(rec.Content) != "" {
				s.Title = summarizeTitle(rec.Content)
				break
			}
		}
	}
	return s
}

func isToolResultEnvelopeText(text string) bool {
	trimmed := strings.TrimSpace(text)
	for _, prefix := range []string{
		"[external_agent_tool_result]",
		"<tool_response>",
		"<tool_response ",
		"<function_response>",
		"<function_response ",
		"<tool_output>",
		"<tool_output ",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

func isAutomatedAssistantNoise(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "NO_REPLY" || trimmed == "HEARTBEAT_OK" {
		return true
	}
	return isAutomatedHarnessFrame(trimmed)
}

func isAutomatedHarnessFrame(text string) bool {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "<") {
		return false
	}
	for _, prefix := range []string{
		"<heartbeat>",
		"<heartbeat ",
		"<automation_id>",
		"<scheduled-task>",
		"<scheduled-task ",
		"<cron-trigger>",
		"<cron-trigger ",
		"<system-reminder>",
		"<system-reminder ",
		"<task-notification>",
		"<task-notification ",
		"<recommended_plugins>",
		"<recommended_plugins ",
		"<environment_context>",
		"<INSTRUCTIONS>",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

type obj = map[string]any

func object(v any) obj { o, _ := v.(map[string]any); return o }
func list(v any) []any { a, _ := v.([]any); return a }
func field(v any, path string) any {
	for {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		dot := strings.IndexByte(path, '.')
		if dot < 0 {
			return m[path]
		}
		v = m[path[:dot]]
		path = path[dot+1:]
	}
}
func stringValue(v any) string {
	switch n := v.(type) {
	case string:
		return n
	case json.Number:
		return string(n)
	case int64:
		return strconv.FormatInt(n, 10)
	}
	return ""
}
func str(v any, paths ...string) string {
	for _, p := range paths {
		if s := stringValue(field(v, p)); s != "" {
			return s
		}
	}
	return ""
}
func val(v any, paths ...string) any {
	for _, p := range paths {
		if x := field(v, p); x != nil {
			return x
		}
	}
	return nil
}
func boolAt(v any, p string) bool { b, _ := field(v, p).(bool); return b }
func roleOf(s string) string {
	switch s {
	case "user", "human":
		return "user"
	case "assistant", "agent", "model", "gemini", "ai", "grok", "bot":
		return "assistant"
	case "":
		return ""
	}
	switch strings.ToLower(s) {
	case "user", "human":
		return "user"
	case "assistant", "agent", "model", "gemini", "ai", "grok", "bot":
		return "assistant"
	}
	return ""
}

// Only visit an admitted message's text parts. Never recursively search
// arbitrary objects: tool payloads and private reasoning also contain text.
func visible(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	items := list(v)
	if len(items) == 0 {
		return ""
	}
	var first string
	hasFirst := false
	var sb strings.Builder
	hasMulti := false
	for _, x := range items {
		var part string
		if s, ok := x.(string); ok {
			part = s
		} else {
			o := object(x)
			if o == nil || boolAt(o, "thought") || boolAt(o, "hidden") || boolAt(o, "synthetic") || o["functionCall"] != nil || o["functionResponse"] != nil {
				continue
			}
			switch str(o, "type", "kind") {
			case "", "text", "input_text", "output_text", "Text", "markdown", "text/plain":
				part = str(o, "text", "value", "data", "content")
				if part == "" {
					continue
				}
			default:
				continue
			}
		}
		if !hasFirst {
			first = part
			hasFirst = true
		} else {
			if !hasMulti {
				sb.Grow(len(first) + 1 + len(part))
				sb.WriteString(first)
				hasMulti = true
			}
			sb.WriteByte('\n')
			sb.WriteString(part)
		}
	}
	if hasMulti {
		return sb.String()
	}
	return first
}

func parse2Digits(s string) (int, bool) {
	if s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return 0, false
	}
	return int(s[0]-'0')*10 + int(s[1]-'0'), true
}

func isCanonicalUTCRFC3339Nano(s string) bool {
	n := len(s)
	if n < 20 || n > 30 || s[n-1] != 'Z' || s[4] != '-' || s[7] != '-' || s[10] != 'T' || s[13] != ':' || s[16] != ':' {
		return false
	}
	yHi, ok1 := parse2Digits(s[0:2])
	yLo, ok2 := parse2Digits(s[2:4])
	mon, ok3 := parse2Digits(s[5:7])
	day, ok4 := parse2Digits(s[8:10])
	hr, ok5 := parse2Digits(s[11:13])
	mn, ok6 := parse2Digits(s[14:16])
	sc, ok7 := parse2Digits(s[17:19])
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 {
		return false
	}
	year := yHi*100 + yLo
	if year < 1970 || year > 2200 || mon < 1 || mon > 12 || day < 1 || hr > 23 || mn > 59 || sc > 59 {
		return false
	}
	maxDay := 31
	switch mon {
	case 4, 6, 9, 11:
		maxDay = 30
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			maxDay = 29
		} else {
			maxDay = 28
		}
	}
	if day > maxDay {
		return false
	}
	if n == 20 {
		return true
	}
	if n == 21 || s[19] != '.' || s[n-2] == '0' {
		return false
	}
	for i := 20; i < n-1; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func stamp(v any) string {
	s := stringValue(v)
	if s == "" {
		return ""
	}
	if isCanonicalUTCRFC3339Nano(s) {
		return s
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
		if at, err := time.Parse(layout, s); err == nil {
			return at.UTC().Format(time.RFC3339Nano)
		}
	}
	// Preserve nanoseconds across the common second, millisecond, microsecond
	// and nanosecond encodings without converting the epoch through float64.
	whole, frac, _ := strings.Cut(s, ".")
	n, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || n < 315532800 {
		return ""
	}
	digits := 9
	switch {
	case n > 4102444800000000000:
		return ""
	case n > 4102444800000000:
		digits = 0
	case n > 4102444800000:
		digits = 3
	case n > 4102444800:
		digits = 6
	}
	for _, ch := range frac {
		if ch < '0' || ch > '9' {
			return ""
		}
	}
	if len(frac) > digits {
		frac = frac[:digits]
	}
	var extra int64
	if digits > 0 {
		extra, _ = strconv.ParseInt(frac+strings.Repeat("0", digits-len(frac)), 10, 64)
	}
	switch digits {
	case 9:
		return time.Unix(n, extra).UTC().Format(time.RFC3339Nano)
	case 6:
		return time.UnixMilli(n).Add(time.Duration(extra)).UTC().Format(time.RFC3339Nano)
	case 3:
		return time.UnixMicro(n).Add(time.Duration(extra)).UTC().Format(time.RFC3339Nano)
	default:
		return time.Unix(0, n).UTC().Format(time.RFC3339Nano)
	}
}
func eventTime(o any) string {
	return stamp(val(o, "timestamp", "createdAt", "created_at", "time", "ts", "timestamp_ms", "timestampMs", "recorded_at", "create_time", "time"))
}
func hidden(o any) bool {
	return boolAt(o, "isMeta") || boolAt(o, "isCompactSummary") || boolAt(o, "isSidechain") || boolAt(o, "hidden") || boolAt(o, "hide") || boolAt(o, "partial") || boolAt(o, "synthetic") || boolAt(o, "metadata.is_visually_hidden_from_conversation") || str(o, "synthetic_reason") != "" || str(o, "visibility") == "llm_only"
}
func isOngoingFinishReason(finish string) bool {
	switch finish {
	case "tool_use", "toolUse", "tool_calls", "tool-calls", "function_call", "error", "aborted", "length", "max_tokens":
		return true
	}
	return false
}

func isToolCallPartType(typ string) bool {
	switch typ {
	case "tool_use", "tool-call", "tool_call", "toolCall", "function_call":
		return true
	}
	return false
}

func emit(t *transcript, outer, inner obj, role, id string, content any) {
	if hidden(outer) || hidden(inner) {
		return
	}
	r := roleOf(role)
	if r == "" {
		return
	}
	finish := str(inner, "stop_reason", "stopReason", "finish_reason", "finishReason")
	at := eventTime(outer)
	if at == "" {
		at = eventTime(inner)
	}
	ongoing := isOngoingFinishReason(finish) || len(list(inner["tool_calls"])) > 0 || len(list(inner["toolCalls"])) > 0
	if !ongoing {
		for _, part := range list(content) {
			if isToolCallPartType(str(part, "type")) || field(part, "functionCall") != nil {
				ongoing = true
				break
			}
		}
	}
	phase := phaseOf(str(inner, "phase"))
	if ongoing {
		phase = intermediateReply
	}
	t.publish(id, r, visible(content), at, phase)
}
