package retrieve

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/internal/horizon/consolidate"
	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
)

const (
	scanChunkItems       = 120
	scanChunkSize        = 24_000
	tableBatch           = 24
	simpleDecisionBudget = 128
	judgeSource          = "journal"
)

var opaqueIDFallback = regexp.MustCompile(`\[?[a-zA-Z-]*:?[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\]?`)

func isASCIIJSSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\v', '\f':
		return true
	default:
		return false
	}
}

func trimJSSpaceFast(s string) string {
	start := 0
	for start < len(s) {
		b := s[start]
		if b < 0x80 {
			if !isASCIIJSSpace(b) {
				break
			}
			start++
			continue
		}
		r, w := utf8.DecodeRuneInString(s[start:])
		if !safety.IsJSSpace(r) {
			break
		}
		start += w
	}
	end := len(s)
	for end > start {
		b := s[end-1]
		if b < 0x80 {
			if !isASCIIJSSpace(b) {
				break
			}
			end--
			continue
		}
		r, w := utf8.DecodeLastRuneInString(s[start:end])
		if !safety.IsJSSpace(r) {
			break
		}
		end -= w
	}
	return s[start:end]
}

func isJSONDataLine(line string) bool {
	trimmed := trimJSSpaceFast(line)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return false
	}
	inner := trimmed[1 : len(trimmed)-1]
	for i := 0; i < len(inner); i++ {
		b := inner[i]
		if b == '\r' {
			return false
		}
		if b == 0xE2 && i+2 < len(inner) && inner[i+1] == 0x80 && (inner[i+2] == 0xA8 || inner[i+2] == 0xA9) {
			return false
		}
	}
	return true
}

func isHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isHexSpan(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isHexByte(s[i]) {
			return false
		}
	}
	return true
}

func isUUID36At(s string, pos int) bool {
	if pos < 0 || pos+36 > len(s) {
		return false
	}
	if s[pos+8] != '-' || s[pos+13] != '-' || s[pos+18] != '-' || s[pos+23] != '-' {
		return false
	}
	return isHexSpan(s[pos:pos+8]) &&
		isHexSpan(s[pos+9:pos+13]) &&
		isHexSpan(s[pos+14:pos+18]) &&
		isHexSpan(s[pos+19:pos+23]) &&
		isHexSpan(s[pos+24:pos+36])
}

func isAlphaOrHyphenByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '-'
}

func stripOpaqueIDsFast(s string) string {
	n := len(s)
	if n < 36 {
		return s
	}
	var b strings.Builder
	copied := 0
	searchFrom := 8
	for searchFrom+28 <= n {
		idx := strings.IndexByte(s[searchFrom:], '-')
		if idx < 0 {
			break
		}
		h := searchFrom + idx
		if h+28 > n {
			break
		}
		uuidStart := h - 8
		if !isUUID36At(s, uuidStart) {
			searchFrom = h + 1
			continue
		}
		uuidEnd := uuidStart + 36
		if uuidEnd < n && (s[uuidEnd] == '-' || isHexByte(s[uuidEnd])) {
			return opaqueIDFallback.ReplaceAllLiteralString(s, "")
		}
		p := uuidStart - 1
		if p >= copied && s[p] == ':' {
			p--
		} else if p >= copied && isAlphaOrHyphenByte(s[p]) && isHexByte(s[p]) {
			return opaqueIDFallback.ReplaceAllLiteralString(s, "")
		}
		for p >= copied && isAlphaOrHyphenByte(s[p]) {
			p--
		}
		matchStart := p + 1
		if matchStart > copied && s[matchStart-1] == '[' {
			matchStart--
		}
		matchEnd := uuidEnd
		if matchEnd < n && s[matchEnd] == ']' {
			matchEnd++
		}
		if b.Cap() == 0 {
			b.Grow(n - 36)
		}
		b.WriteString(s[copied:matchStart])
		copied = matchEnd
		searchFrom = copied + 8
	}
	if copied == 0 {
		return s
	}
	b.WriteString(s[copied:])
	return b.String()
}

func collapseLineBreaksAndTrim(s string) string {
	if s == "" {
		return ""
	}
	if strings.IndexByte(s, '\n') < 0 {
		return trimJSSpaceFast(s)
	}
	var out strings.Builder
	out.Grow(len(s))
	n := len(s)
	i := 0
	for i < n {
		nl := strings.IndexByte(s[i:], '\n')
		if nl < 0 {
			out.WriteString(s[i:])
			break
		}
		nlPos := i + nl
		segEnd := nlPos
		for segEnd > i && (s[segEnd-1] == ' ' || s[segEnd-1] == '\t') {
			segEnd--
		}
		out.WriteString(s[i:segEnd])
		out.WriteString(" / ")
		next := nlPos + 1
		for next < n {
			c := s[next]
			if c < 0x80 {
				if !isASCIIJSSpace(c) {
					break
				}
				next++
				continue
			}
			r, w := utf8.DecodeRuneInString(s[next:])
			if !safety.IsJSSpace(r) {
				break
			}
			next += w
		}
		i = next
	}
	return trimJSSpaceFast(out.String())
}

func recallText(s string) string {
	if s == "" {
		return ""
	}
	filtered := s
	if strings.IndexByte(s, '{') >= 0 {
		if strings.IndexByte(s, '\n') < 0 {
			if isJSONDataLine(s) {
				return ""
			}
		} else {
			var kept strings.Builder
			changed := false
			firstKept := true
			rem := s
			for {
				nl := strings.IndexByte(rem, '\n')
				var line string
				if nl < 0 {
					line = rem
				} else {
					line = rem[:nl]
				}
				if isJSONDataLine(line) {
					if !changed {
						changed = true
						kept.Grow(len(s))
						prefixLen := len(s) - len(rem)
						if prefixLen > 0 {
							kept.WriteString(s[:prefixLen-1])
							firstKept = false
						}
					}
				} else if changed {
					if !firstKept {
						kept.WriteByte('\n')
					}
					kept.WriteString(line)
					firstKept = false
				}
				if nl < 0 {
					break
				}
				rem = rem[nl+1:]
			}
			if changed {
				filtered = kept.String()
			}
		}
	}
	filtered = stripOpaqueIDsFast(filtered)
	return collapseLineBreaksAndTrim(filtered)
}

type judgeMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type judgeCandidate struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Text   string `json:"text"`
}

type judgeRubric struct {
	Question string `json:"question"`
	Yes      string `json:"yes"`
	No       string `json:"no"`
}

type judgeNeed struct {
	ID   string `json:"id"`
	Need string `json:"need"`
	All  bool   `json:"all,omitempty"`
}

type scanState struct {
	Dialogue   []judgeMessage   `json:"dialogue"`
	Needs      []judgeNeed      `json:"needs,omitempty"`
	Candidates []judgeCandidate `json:"candidates"`
	Rubric     judgeRubric      `json:"rubric"`
}

type needState struct {
	Dialogue   []judgeMessage   `json:"dialogue"`
	Needs      []judgeNeed      `json:"needs"`
	Candidates []judgeCandidate `json:"candidates"`
	Rubric     judgeRubric      `json:"rubric"`
}

func judgeDialogue(dialogue []Message, count, limit int) []judgeMessage {
	start := max(0, len(dialogue)-count)
	out := make([]judgeMessage, 0, len(dialogue)-start)
	for _, message := range dialogue[start:] {
		out = append(out, judgeMessage{Role: message.Role, Text: safety.AuthorExcerpt(message.Text, limit)})
	}
	return out
}

func judgeCandidates(items []*simpleItem) []judgeCandidate {
	out := make([]judgeCandidate, len(items))
	for i, item := range items {
		text := item.Evidence.Text
		if item.Evidence.SourceID == "" {
			text = recallText(text)
		}
		out[i] = judgeCandidate{ID: fmt.Sprintf("c%d", i), Source: judgeSource, Text: safety.AuthorExcerpt(text, safety.SimpleListing)}
	}
	return out
}

func (r *simpleRun) decisionsLeft() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return max(0, simpleDecisionBudget-r.stats.DecisionCalls)
}

func (r *simpleRun) decide(ctx context.Context, state any, questions map[string]llm.Question) (map[string]float64, error) {
	r.mu.Lock()
	if r.stats.DecisionCalls >= simpleDecisionBudget {
		r.mu.Unlock()
		return nil, errCallBudget
	}
	r.stats.DecisionCalls++
	r.mu.Unlock()
	start := time.Now()
	answers, usage, err := r.agent.models.Judge.Decide(ctx, state, questions)
	r.mu.Lock()
	r.stats.ModelMS += float64(time.Since(start).Microseconds()) / 1000
	r.stats.Usage.Add(usage)
	r.mu.Unlock()
	if err == nil {
		err = llm.ValidateAnswers(answers, questions)
	}
	return answers, err
}

func scanChunks(items []*simpleItem) [][]*simpleItem {
	chunks, chunk, size := [][]*simpleItem{}, []*simpleItem{}, 0
	for _, item := range items {
		cost := min(safety.JSLen(item.Evidence.Text), safety.SimpleListing) + 40
		if len(chunk) > 0 && (len(chunk) >= scanChunkItems || size+cost > scanChunkSize) {
			chunks, chunk, size = append(chunks, chunk), []*simpleItem{}, 0
		}
		chunk = append(chunk, item)
		size += cost
	}
	if len(chunk) > 0 {
		chunks = append(chunks, chunk)
	}
	return chunks
}

func (r *simpleRun) scan(ctx context.Context, items []*simpleItem) error {
	chunks := scanChunks(items)
	afford := min(len(chunks), r.decisionsLeft())
	texts := r.agent.prompts()
	errs := make([]error, afford)
	var work sync.WaitGroup
	for c, chunk := range chunks[:afford] {
		work.Add(1)
		go func() {
			defer work.Done()
			errs[c] = safety.Recovered(func() error {
				answers, err := r.scanCandidates(ctx, judgeCandidates(chunk), texts)
				if err != nil {
					return err
				}
				for i, item := range chunk {
					item.Screen, item.HasScreen = answers[fmt.Sprintf("n%d", i)], true
				}
				return nil
			})
		}()
	}
	work.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	if afford < len(chunks) {
		return errCallBudget
	}
	return nil
}

func (r *simpleRun) scanCandidates(ctx context.Context, candidates []judgeCandidate, texts *llm.PromptSet) (map[string]float64, error) {
	rubric := judgeRubric{Question: texts.Text("judge.needed.question", "ref", texts.Text("judge.scan.ref")), Yes: texts.Text("judge.needed.yes"), No: texts.Text("judge.needed.no")}
	questions := make(map[string]llm.Question, len(candidates))
	for i, candidate := range candidates {
		questions[fmt.Sprintf("n%d", i)] = llm.Question{Type: "noul", Instructions: texts.Text("judge.scan.instruction", "candidate", candidate.ID)}
	}
	state := scanState{Dialogue: judgeDialogue(r.dialogue, 4, 300), Candidates: candidates, Rubric: rubric}
	return r.decide(ctx, state, questions)
}

func (r *simpleRun) tabled() bool {
	for _, need := range r.needs {
		if need.All {
			return true
		}
	}
	return len(r.needs) > 1
}

func (r *simpleRun) table(ctx context.Context, items []*simpleItem) error {
	if !r.tabled() {
		for _, item := range items {
			r.setRow(item, []float64{item.Screen})
		}
		return nil
	}
	all := make([]int, len(r.needs))
	for k := range all {
		all[k] = k
	}
	return r.askNeeds(ctx, items, all, r.setRow)
}

func (r *simpleRun) askNeeds(ctx context.Context, items []*simpleItem, asked []int, set func(*simpleItem, []float64)) error {
	limit := consolidate.JudgeQuestionLimit(r.agent.models.Judge)
	per := max(1, min(len(asked), limit))
	groups, needs := [][]int{}, [][]judgeNeed{}
	for start := 0; start < len(asked); start += per {
		group := asked[start:min(start+per, len(asked))]
		list := make([]judgeNeed, 0, len(group))
		for _, k := range group {
			list = append(list, judgeNeed{ID: fmt.Sprintf("q%d", k), Need: r.needs[k].Text})
		}
		groups, needs = append(groups, group), append(needs, list)
	}
	batch := max(1, min(tableBatch, limit/per))
	dialogue := judgeDialogue(r.dialogue, 6, safety.SimpleListing)
	texts := r.agent.prompts()
	rubric := judgeRubric{Question: texts.Text("judge.table.question"), Yes: texts.Text("judge.table.yes"), No: texts.Text("judge.table.no")}
	for start := 0; start < len(items); start += batch {
		part := items[start:min(start+batch, len(items))]
		rows := make([][]float64, len(part))
		for i := range part {
			rows[i] = make([]float64, len(r.needs))
		}
		cands := judgeCandidates(part)
		for g, group := range groups {
			questions := make(map[string]llm.Question, len(part)*len(group))
			for i := range part {
				for _, k := range group {
					questions[fmt.Sprintf("c%dq%d", i, k)] = llm.Question{Type: "noul", Instructions: texts.Text("judge.table.instruction", "candidate", fmt.Sprintf("c%d", i), "need", fmt.Sprintf("q%d", k))}
				}
			}
			answers, err := r.decide(ctx, needState{Dialogue: dialogue, Needs: needs[g], Candidates: cands, Rubric: rubric}, questions)
			if err != nil {
				return err
			}
			for i := range part {
				for _, k := range group {
					rows[i][k] = answers[fmt.Sprintf("c%dq%d", i, k)]
				}
			}
		}
		for i, item := range part {
			set(item, rows[i])
		}
	}
	return nil
}

func (r *simpleRun) setRow(item *simpleItem, row []float64) {
	if item.Row == nil {
		r.rows = append(r.rows, item.ID)
	}
	item.Row = row
}
