package llm

import (
	"context"
	"fmt"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
)

// Test-only package-local aliases matching internal/memoryagent test fixtures.
type Config = ModelsConfig

type completeFunc func(context.Context, string, string) (string, Usage, error)

func (f completeFunc) Complete(ctx context.Context, system, prompt string) (string, Usage, error) {
	return f(ctx, system, prompt)
}

const (
	timelineMaxTokens = 8192
	judgeSource       = "journal"
)

type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

type judgeCandidate struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Text   string `json:"text"`
}

type batchState struct {
	Dialogue   []Message        `json:"dialogue"`
	Candidates []judgeCandidate `json:"candidates"`
}

func batchRequest(texts *PromptSet, dialogue []Message, candidates []judgeCandidate) (batchState, map[string]Question) {
	state := batchState{Dialogue: []Message{}, Candidates: []judgeCandidate{}}
	for _, m := range dialogue[max(0, len(dialogue)-6):] {
		state.Dialogue = append(state.Dialogue, Message{Role: m.Role, Text: safety.AuthorExcerpt(m.Text, safety.SimpleListing)})
	}
	questions := map[string]Question{}
	neededYes, neededNo := texts.Text("judge.needed.yes"), texts.Text("judge.needed.no")
	supersededYes, supersededNo := texts.Text("judge.superseded.yes"), texts.Text("judge.superseded.no")
	for i, c := range candidates {
		id := fmt.Sprintf("c%d", i)
		ref := texts.Text("judge.ref", "candidate", id)
		state.Candidates = append(state.Candidates, judgeCandidate{ID: id, Source: c.Source, Text: safety.AuthorExcerpt(c.Text, safety.SimpleListing)})
		questions[fmt.Sprintf("n%d", i)] = Question{Type: "noul", Instructions: texts.Text("judge.needed.question", "ref", ref), Criteria: map[string]string{"true": neededYes, "false": neededNo}}
		questions[fmt.Sprintf("s%d", i)] = Question{Type: "noul", Instructions: texts.Text("judge.superseded.question", "ref", ref), Criteria: map[string]string{"true": supersededYes, "false": supersededNo}}
	}
	return state, questions
}

func jsLen(s string) int { return safety.JSLen(s) }

func binary(instructions string) Question {
	return Question{Type: "noul", Instructions: instructions}
}

func closeModelFiles(b *Budget, c *ModelCache) {
	CloseModelFiles(b, c)
}
