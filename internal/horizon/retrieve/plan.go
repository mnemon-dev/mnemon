package retrieve

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
)

const (
	cuePlanTokens  = 400
	needPlanTokens = 200
	rewriteTokens  = 200
)

type cue struct {
	Text, Kind string
}

const (
	jsSpace = `[\t\n\v\f\r \x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]`
	jsDot   = `[^\n\r\x{2028}\x{2029}]`
)

var (
	dateLine = regexp.MustCompile(`(?i)^` + jsSpace + `*(?:current` + jsSpace + `+)?(?:date|time)\b([^:\n]*):[^\n]*\n`)
	listMark = regexp.MustCompile(`^(?:[-*•]|\d+[.)])` + jsSpace + `*`)
	needLine = regexp.MustCompile(`(?i)^` + jsSpace + `*(?:[-*•]` + jsSpace + `*)?(NEED|ALL)` + jsSpace + `*:` + jsSpace + `*(` + jsDot + `+)$`)
)

func lastMessage(dialogue []Message) string {
	text := ""
	for i := len(dialogue) - 1; i >= 0; i-- {
		if dialogue[i].Role == "user" {
			text = dialogue[i].Text
			break
		}
	}
	if m := dateLine.FindStringSubmatchIndex(text); m != nil && safety.JSLen(text[m[2]:m[3]]) <= 20 {
		text = text[m[1]:]
	}
	return strings.TrimFunc(text, safety.IsJSSpace)
}

func conversationText(dialogue []Message) string {
	lines := []string{}
	for _, message := range dialogue[max(0, len(dialogue)-6):] {
		lines = append(lines, message.Role+": "+safety.JSSlice(message.Text, 0, 600))
	}
	return strings.Join(lines, "\n")
}

func (r *simpleRun) plan(ctx context.Context) ([]cue, error) {
	if r.agent.config.View.SearchMode == SearchModeGrounded {
		return r.planJoint(ctx)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var cues []cue
	var needs []Need
	var needless bool
	var cueErr, needErr error
	var work sync.WaitGroup
	work.Add(2)
	go func() {
		defer work.Done()
		if cueErr = safety.Recovered(func() (err error) { cues, err = r.planCues(ctx); return err }); cueErr != nil {
			cancel()
		}
	}()
	go func() {
		defer work.Done()
		if needErr = safety.Recovered(func() (err error) { needs, needless, err = r.planNeeds(ctx); return err }); needErr != nil {
			cancel()
		}
	}()
	work.Wait()
	if errors.Is(cueErr, context.Canceled) && needErr != nil {
		return nil, needErr
	}
	if cueErr != nil {
		return nil, cueErr
	}
	if needErr != nil {
		return nil, needErr
	}
	r.needs, r.needless = needs, needless
	r.tried = []string{}
	for _, c := range cues {
		r.tried = append(r.tried, c.Text)
	}
	return cues, nil
}

func (r *simpleRun) planCues(ctx context.Context) ([]cue, error) {
	cues := []cue{}
	if last := lastMessage(r.dialogue); last != "" {
		cues = append(cues, cue{Text: safety.JSSlice(last, 0, 1000), Kind: "message"})
	}
	texts := r.agent.prompts()
	count := texts.Number("planner.cues.count")
	task := texts.Text("planner.cues.task", "count", strconv.Itoa(count))
	text, err := r.complete(ctx, texts.Text("planner.cues.system"), "CONVERSATION:\n"+conversationText(r.dialogue)+"\n\n"+task, cuePlanTokens)
	if err != nil {
		return nil, err
	}
	lines := []string{}
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimFunc(line, safety.IsJSSpace); line != "" {
			lines = append(lines, line)
		}
	}
	for _, line := range lines {
		if prefix := foldPrefix(line, "NOTE:", "MEMORY:"); prefix != "" {
			if note := strings.TrimFunc(line[len(prefix):], safety.IsJSSpace); note != "" {
				cues = append(cues, cue{Text: safety.JSSlice(note, 0, 300), Kind: "note"})
			}
			break
		}
	}
	searches := 0
	for _, line := range lines {
		if searches == count {
			break
		}
		if foldPrefix(line, "NOTE:", "MEMORY:", "KIND:") != "" {
			continue
		}
		if word := searchText(line); safety.JSLen(word) >= 2 && safety.JSLen(word) <= 120 {
			cues = append(cues, cue{Text: word, Kind: "search"})
			searches++
		}
	}
	return cues, nil
}

func (r *simpleRun) planNeeds(ctx context.Context) ([]Need, bool, error) {
	texts := r.agent.prompts()
	count := texts.Number("planner.needs.count")
	task := texts.Text("planner.needs.task", "count", llm.CountWord(count))
	text, err := r.complete(ctx, texts.Text("planner.needs.system"), "CONVERSATION:\n"+conversationText(r.dialogue)+"\n\n"+task, needPlanTokens)
	if err != nil {
		return nil, false, err
	}
	needs := []Need{}
	for _, line := range strings.Split(text, "\n") {
		if m := needLine.FindStringSubmatch(line); m != nil && len(needs) < count {
			needs = append(needs, Need{Text: safety.JSSlice(strings.TrimFunc(m[2], safety.IsJSSpace), 0, 200), All: strings.EqualFold(m[1], "ALL")})
		}
	}
	if len(needs) == 0 {
		return []Need{{Text: safety.JSSlice(lastMessage(r.dialogue), 0, 200)}}, true, nil
	}
	return needs, false, nil
}

func (r *simpleRun) rewrite(ctx context.Context, lost []Need) ([]cue, error) {
	tried, missing := []string{}, []string{}
	for _, text := range r.tried {
		tried = append(tried, "- "+safety.JSSlice(text, 0, 200))
	}
	for _, need := range lost {
		missing = append(missing, "- "+need.Text)
	}
	texts := r.agent.prompts()
	prompt := "CONVERSATION:\n" + conversationText(r.dialogue) + "\n\nSEARCHES ALREADY RUN:\n" + strings.Join(tried, "\n") + "\n\nNOT FOUND YET:\n" + strings.Join(missing, "\n") + "\n\n" + texts.Text("planner.rewrite.task")
	text, err := r.complete(ctx, texts.Text("planner.rewrite.system"), prompt, rewriteTokens)
	if err != nil {
		return nil, err
	}
	cues := []cue{}
	for _, line := range strings.Split(text, "\n") {
		word := searchText(strings.TrimFunc(line, safety.IsJSSpace))
		if n := safety.JSLen(word); n >= 2 && n <= 120 && foldPrefix(word, "NOT FOUND", "SEARCHES") == "" && len(cues) < len(lost) {
			cues = append(cues, cue{Text: word, Kind: "search"})
			r.tried = append(r.tried, word)
		}
	}
	return cues, nil
}

func searchText(line string) string {
	if m := listMark.FindStringIndex(line); m != nil {
		line = line[m[1]:]
	}
	if r, size := utf8.DecodeRuneInString(line); size > 0 && strings.ContainsRune(`"“'`, r) {
		line = line[size:]
	}
	if r, size := utf8.DecodeLastRuneInString(line); size > 0 && strings.ContainsRune(`"”'`, r) {
		line = line[:len(line)-size]
	}
	return strings.TrimFunc(line, safety.IsJSSpace)
}

func foldPrefix(s string, prefixes ...string) string {
	for _, prefix := range prefixes {
		if len(s) >= len(prefix) && asciiEqualFold(s[:len(prefix)], prefix) {
			return prefix
		}
	}
	return ""
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}
