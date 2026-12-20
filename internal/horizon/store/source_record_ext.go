package store

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"go.yaml.in/yaml/v3"
)

func toCanonicalData(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if json.Unmarshal(raw, &out) != nil {
		return v
	}
	return out
}

func normalizeSupersedesList(items []string, selfID string) ([]string, bool) {
	if len(items) == 0 {
		return nil, true
	}
	if len(items) > 50 {
		return nil, false
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, raw := range items {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if !safety.ViewString(s, 512) || s == selfID {
			return nil, false
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, true
	}
	return out, true
}

type chunkSpan struct {
	start   int
	end     int
	heading string
	anchor  string
	role    string
}

type markdownInspection struct {
	fmTitle      string
	fmEventAt    string
	fmSupersedes []string
	lexicalTerms []string
	wikiRefs     []string
	spans        []chunkSpan
}

var mediaExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".svg": true, ".webp": true, ".bmp": true, ".ico": true,
	".mp3": true, ".mp4": true, ".wav": true, ".mov": true, ".pdf": true,
}

// inspectRecordContent extracts internal indexing metadata (optional YAML frontmatter
// title/date/supersedes, bounded lexical-only tags/aliases, point-to-point [[wikilinks]],
// and ATX heading byte-exact chunk spans) without mutating verbatim content.
func inspectRecordContent(content, role string) markdownInspection {
	if len(content) == 0 {
		return markdownInspection{}
	}
	var insp markdownInspection
	bodyStart := 0

	// Only attempt YAML frontmatter parsing on non-dialogue records (`role == ""`)
	// whose opening `---` block closes within the first 8 KB and parses as a YAML mapping.
	if role == "" {
		if rawYAML, fmEnd, ok := splitLeadingFrontmatter(content, 8192); ok {
			var fm map[string]any
			if yaml.Unmarshal([]byte(rawYAML), &fm) == nil && len(fm) > 0 {
				bodyStart = fmEnd
				applyInternalFrontmatter(&insp, fm)
			}
		}
	}

	insp.wikiRefs = scanBodyWikiLinks(content[bodyStart:], 32)
	insp.spans = buildMarkdownOrPlainSpans(content, bodyStart, role)
	return insp
}

func splitLeadingFrontmatter(content string, maxBytes int) (rawYAML string, bodyStart int, ok bool) {
	var openLen int
	switch {
	case strings.HasPrefix(content, "---\n"):
		openLen = 4
	case strings.HasPrefix(content, "---\r\n"):
		openLen = 5
	default:
		return "", 0, false
	}
	limit := min(len(content), maxBytes)
	pos := openLen
	for pos < limit {
		lineEnd := pos
		for lineEnd < len(content) && content[lineEnd] != '\n' {
			lineEnd++
		}
		if lineEnd > limit {
			return "", 0, false
		}
		nextPos := lineEnd
		if nextPos < len(content) && content[nextPos] == '\n' {
			nextPos++
		}
		trimmed := strings.TrimRight(content[pos:lineEnd], "\r ")
		if trimmed == "---" || trimmed == "..." {
			return content[openLen:pos], nextPos, true
		}
		pos = nextPos
	}
	return "", 0, false
}

func applyInternalFrontmatter(insp *markdownInspection, fm map[string]any) {
	keys := make([]string, 0, len(fm))
	for k := range fm {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var dateCand, createdCand, updatedCand string
	var rawLexical []string

	for _, key := range keys {
		val := fm[key]
		if val == nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "title":
			if s := cleanSingleLine(fmScalarString(val), 512); s != "" {
				insp.fmTitle = s
			}
		case "eventat", "event_at":
			if ts := parseFrontmatterISO(val); ts != "" {
				insp.fmEventAt = ts
			}
		case "date":
			if ts := parseFrontmatterISO(val); ts != "" {
				dateCand = ts
			}
		case "created", "created_at", "createdat":
			if ts := parseFrontmatterISO(val); ts != "" {
				createdCand = ts
			}
		case "updated", "updated_at", "updatedat":
			if ts := parseFrontmatterISO(val); ts != "" {
				updatedCand = ts
			}
		case "supersedes", "replaces":
			for _, s := range fmStringSlice(val, false) {
				if clean := cleanSingleLine(s, 512); clean != "" {
					insp.fmSupersedes = append(insp.fmSupersedes, clean)
				}
			}
		case "aliases", "alias":
			// Aliases take priority in the bounded lexical-only term budget.
			for _, s := range fmStringSlice(val, false) {
				if clean := cleanSingleLine(s, 128); clean != "" {
					rawLexical = append([]string{clean}, rawLexical...)
				}
			}
		case "tags", "tag":
			for _, s := range fmStringSlice(val, true) {
				s = strings.TrimPrefix(s, "#")
				if clean := cleanSingleLine(s, 96); clean != "" {
					rawLexical = append(rawLexical, clean)
				}
			}
		}
	}

	if insp.fmEventAt == "" {
		switch {
		case dateCand != "":
			insp.fmEventAt = dateCand
		case createdCand != "":
			insp.fmEventAt = createdCand
		case updatedCand != "":
			insp.fmEventAt = updatedCand
		}
	}

	// Keep at most 10 unique short lexical terms strictly for BM25 SearchText
	// (never injected into index.entities, avoiding hub-node graph pollution).
	if len(rawLexical) > 0 {
		seen := map[string]bool{}
		for _, term := range rawLexical {
			lower := strings.ToLower(term)
			if seen[lower] {
				continue
			}
			seen[lower] = true
			insp.lexicalTerms = append(insp.lexicalTerms, term)
			if len(insp.lexicalTerms) == 10 {
				break
			}
		}
	}
}

func fmScalarString(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	case time.Time:
		if val.IsZero() {
			return ""
		}
		return val.UTC().Format(time.RFC3339Nano)
	default:
		return ""
	}
}

func parseFrontmatterISO(v any) string {
	if t, ok := v.(time.Time); ok {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339Nano)
	}
	s := fmScalarString(v)
	if s == "" {
		return ""
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
		"2006/01/02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339Nano)
		}
	}
	return ""
}

func fmStringSlice(v any, splitCommas bool) []string {
	switch val := v.(type) {
	case string:
		if splitCommas && strings.Contains(val, ",") {
			parts := strings.Split(val, ",")
			out := make([]string, 0, len(parts))
			for _, p := range parts {
				if s := strings.TrimSpace(p); s != "" {
					out = append(out, s)
				}
			}
			return out
		}
		if s := strings.TrimSpace(val); s != "" {
			return []string{s}
		}
	case []any:
		out := make([]string, 0, len(val))
		for _, elem := range val {
			if s := fmScalarString(elem); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return slices.Clone(val)
	}
	return nil
}

func cleanSingleLine(s string, maxBytes int) string {
	var b strings.Builder
	lastSpace := false
	for _, r := range strings.TrimSpace(s) {
		if r == '\n' || r == '\r' || r == '\t' || unicode.IsControl(r) {
			if b.Len() > 0 && !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		lastSpace = r == ' '
		if b.Len()+utf8.RuneLen(r) > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func buildMarkdownOrPlainSpans(content string, bodyStart int, role string) []chunkSpan {
	if bodyStart >= len(content) || strings.TrimSpace(content[bodyStart:]) == "" {
		// Document contains only frontmatter -> index full content cleanly.
		bodyStart = 0
	}

	type headingMarker struct {
		offset int
		level  int
		title  string
	}

	var markers []headingMarker
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for pos := bodyStart; pos < len(content); {
		lineEnd := pos
		for lineEnd < len(content) && content[lineEnd] != '\n' {
			lineEnd++
		}
		nextPos := lineEnd
		if nextPos < len(content) && content[nextPos] == '\n' {
			nextPos++
		}
		line := strings.TrimRight(content[pos:lineEnd], "\r")
		trimmedLeft := strings.TrimLeft(line, " \t")
		indent := len(line) - len(trimmedLeft)

		if indent <= 3 {
			if ch, count, ok := parseMarkdownFence(trimmedLeft); ok {
				if !inFence {
					inFence = true
					fenceChar = ch
					fenceLen = count
				} else if ch == fenceChar && count >= fenceLen && strings.TrimSpace(trimmedLeft[count:]) == "" {
					inFence = false
				}
				pos = nextPos
				continue
			}
		}
		if !inFence && indent <= 3 {
			if lvl, title, ok := parseATXHeading(trimmedLeft); ok {
				markers = append(markers, headingMarker{offset: pos, level: lvl, title: title})
			}
		}
		pos = nextPos
	}

	if len(markers) == 0 {
		return appendBoundedSubSpans(nil, content, bodyStart, len(content), "", "", role, 600)
	}

	var out []chunkSpan
	if bodyStart < markers[0].offset && strings.TrimSpace(content[bodyStart:markers[0].offset]) != "" {
		out = appendBoundedSubSpans(out, content, bodyStart, markers[0].offset, "", "", role, 600)
	}

	var stack [6]string
	slugCounts := map[string]int{}
	for i, m := range markers {
		secEnd := len(content)
		if i+1 < len(markers) {
			secEnd = markers[i+1].offset
		}
		stack[m.level-1] = m.title
		for k := m.level; k < 6; k++ {
			stack[k] = ""
		}
		var parts []string
		for k := 0; k < m.level; k++ {
			if stack[k] != "" {
				parts = append(parts, stack[k])
			}
		}
		breadcrumb := cleanSingleLine(strings.Join(parts, " > "), 1000)
		baseSlug := slugifyAnchor(m.title)
		anchor := ""
		if baseSlug != "" {
			n := slugCounts[baseSlug]
			slugCounts[baseSlug] = n + 1
			if n == 0 {
				anchor = "#" + baseSlug
			} else {
				anchor = fmt.Sprintf("#%s-%d", baseSlug, n)
			}
			anchor = cleanSingleLine(anchor, 500)
		}
		out = appendBoundedSubSpans(out, content, m.offset, secEnd, breadcrumb, anchor, role, 600)
	}
	return out
}

func appendBoundedSubSpans(dst []chunkSpan, content string, start, end int, heading, anchor, role string, maxRunes int) []chunkSpan {
	for cur := start; cur < end; {
		limitEnd := min(end, runeEnd(content, cur, maxRunes))
		if limitEnd < end {
			minBreak := min(limitEnd, runeEnd(content, cur, maxRunes/2))
			window := content[minBreak:limitEnd]
			if idx := strings.LastIndex(window, "\n\n"); idx >= 0 {
				limitEnd = minBreak + idx + 2
			} else if idx := strings.LastIndexByte(window, '\n'); idx >= 0 {
				limitEnd = minBreak + idx + 1
			}
		}
		if strings.TrimSpace(content[cur:limitEnd]) != "" {
			dst = append(dst, chunkSpan{
				start:   cur,
				end:     limitEnd,
				heading: heading,
				anchor:  anchor,
				role:    role,
			})
		}
		cur = limitEnd
	}
	return dst
}

func parseMarkdownFence(s string) (byte, int, bool) {
	if len(s) < 3 {
		return 0, 0, false
	}
	ch := s[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.ContainsRune(s[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func parseATXHeading(s string) (int, string, bool) {
	lvl := 0
	for lvl < len(s) && lvl < 7 && s[lvl] == '#' {
		lvl++
	}
	if lvl == 0 || lvl > 6 {
		return 0, "", false
	}
	rest := s[lvl:]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return 0, "", false
	}
	title := strings.TrimSpace(rest)
	if trimmedHashes := strings.TrimRight(title, "#"); trimmedHashes != title {
		if trimmedHashes == "" || trimmedHashes[len(trimmedHashes)-1] == ' ' || trimmedHashes[len(trimmedHashes)-1] == '\t' {
			title = strings.TrimSpace(trimmedHashes)
		}
	}
	if title == "" {
		return 0, "", false
	}
	return lvl, title, true
}

func slugifyAnchor(title string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(title)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || unicode.IsSpace(r):
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

func scanBodyWikiLinks(body string, maxCount int) []string {
	var out []string
	seen := map[string]bool{}
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for pos := 0; pos < len(body) && len(out) < maxCount; {
		lineEnd := pos
		for lineEnd < len(body) && body[lineEnd] != '\n' {
			lineEnd++
		}
		nextPos := lineEnd
		if nextPos < len(body) && body[nextPos] == '\n' {
			nextPos++
		}
		line := strings.TrimRight(body[pos:lineEnd], "\r")
		trimmedLeft := strings.TrimLeft(line, " \t")
		indent := len(line) - len(trimmedLeft)

		if indent <= 3 {
			if ch, count, ok := parseMarkdownFence(trimmedLeft); ok {
				if !inFence {
					inFence = true
					fenceChar = ch
					fenceLen = count
				} else if ch == fenceChar && count >= fenceLen && strings.TrimSpace(trimmedLeft[count:]) == "" {
					inFence = false
				}
				pos = nextPos
				continue
			}
		}
		if !inFence {
			for _, ref := range extractInlineWikiLinks(line) {
				if !seen[ref] {
					seen[ref] = true
					out = append(out, ref)
					if len(out) >= maxCount {
						break
					}
				}
			}
		}
		pos = nextPos
	}
	return out
}

func extractInlineWikiLinks(line string) []string {
	var out []string
	inCode := false
	for i := 0; i < len(line); i++ {
		if line[i] == '`' {
			inCode = !inCode
			continue
		}
		if inCode {
			continue
		}
		if i+1 < len(line) && line[i] == '[' && line[i+1] == '[' {
			closeIdx := strings.Index(line[i+2:], "]]")
			if closeIdx < 0 {
				break
			}
			inner := strings.TrimSpace(line[i+2 : i+2+closeIdx])
			i = i + 2 + closeIdx + 1
			if inner == "" {
				continue
			}
			if pipe := strings.IndexByte(inner, '|'); pipe >= 0 {
				inner = strings.TrimSpace(inner[:pipe])
			}
			if hash := strings.IndexByte(inner, '#'); hash >= 0 {
				inner = strings.TrimSpace(inner[:hash])
			}
			inner = strings.TrimSpace(strings.ReplaceAll(inner, "\\", "/"))
			if inner == "" || mediaExts[strings.ToLower(path.Ext(inner))] {
				continue
			}
			if clean := cleanSingleLine(inner, 512); clean != "" {
				out = append(out, clean)
			}
		}
	}
	return out
}

func buildChunkSearchText(docTitle, heading string, lexicalTerms []string, chunkContent string) string {
	var headerParts []string
	addIfMissing := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || strings.Contains(chunkContent, s) {
			return
		}
		if !slices.Contains(headerParts, s) {
			headerParts = append(headerParts, s)
		}
	}
	addIfMissing(docTitle)
	addIfMissing(heading)
	for _, term := range lexicalTerms {
		addIfMissing(term)
	}
	if len(headerParts) == 0 {
		return chunkContent
	}
	return strings.Join(headerParts, " | ") + "\n" + chunkContent
}
