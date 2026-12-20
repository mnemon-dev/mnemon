package consolidate

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func TestViewPromptKeepsOptionalBindingAndRecordContract(t *testing.T) {
	engine := &Engine{Config: &Config{}}
	spec := engine.extractionFold()
	template := spec.system
	start := strings.Index(template, `{"events":`)
	if start < 0 || !json.Valid([]byte(template[start:])) || strings.Contains(template, "{cut}") {
		t.Fatalf("missing JSON contract or unresolved cut marker: %s", template)
	}
	batch := []store.PendingRecord{{ID: "first"}, {ID: "second"}, {ID: "third"}}
	reply := `{"events":[{"thread":"new: sketch","goal":"","text":"unassigned","records":["r0"]},{"thread":"new: route","goal":"Summer trip","text":"arrival","records":["r1"]},{"thread":"new: route","text":"departure","records":["r2"]}],"facts":[{"key":"city · name","value":"York","records":["r1"]}],"directives":[]}`
	var m store.TimelineMemory
	if err := applyReplyWith(&m, batch, reply, spec.entities, spec.untitled); err != nil {
		t.Fatal(err)
	}
	if len(m.Threads) != 2 || len(m.Events) != 3 || m.Events[1].Thread != m.Events[2].Thread {
		t.Fatalf("unexpected binding: %+v", m)
	}
	if strings.Contains(template, `"goal"`) {
		t.Fatal("unexpected View classification in event schema")
	}
}

func TestLinkPromptsKeepIndependentRelations(t *testing.T) {
	texts := llm.NewPromptSet()
	for _, tc := range []struct {
		pair linkPair
		keys []string
	}{
		{linkPair{kind: linkThread}, []string{"t0"}},
		{linkPair{kind: linkKey}, []string{"i0", "x0"}},
		{linkPair{kind: linkExact}, []string{"x0"}},
	} {
		qs := pairQuestions(texts, &tc.pair, "n11", "T77", 0)
		if len(qs) != len(tc.keys) {
			t.Fatalf("unexpected questions: %v", qs)
		}
		seen := map[string]bool{}
		for _, key := range tc.keys {
			q := qs[key]
			if seen[q.Instructions] || !strings.Contains(q.Instructions, "n11") || !strings.Contains(q.Instructions, "T77") || q.Criteria["true"] == "" || q.Criteria["false"] == "" || q.Criteria["true"] == q.Criteria["false"] {
				t.Fatalf("%s: %+v", key, q)
			}
			seen[q.Instructions] = true
		}
	}
}

func TestLinkContextPreservesQuestionAndNewestEvidence(t *testing.T) {
	l := (&Engine{Config: &Config{}}).newLinker()
	th := store.Thread{Title: "plan"}
	m := store.TimelineMemory{Events: []store.Event{{Date: "D1", Text: "opening"}, {Date: "D2", Text: "middle"}, {Date: "D3", Text: "third"}, {Date: "D4", Text: "fourth"}, {Date: "D5", Text: "fifth"}}}
	if got := l.linkContext(th, m, []int{0}, "original"); got != "Thread: plan\nOpening: D1 opening" {
		t.Fatal(got)
	}
	th.Title = "step"
	if got := l.linkContext(th, m, []int{0, 1, 2, 3, 4}, "original"); got != "Thread: step\nOpening: D1 opening\nLatest: D5 fifth" {
		t.Fatal(got)
	}
	if l.linkContext(store.Thread{}, m, []int{0}, "legacy") != "legacy" {
		t.Fatal("unexpected goal on legacy thread")
	}
	m.Events[0].Text = strings.Repeat("中", 800)
	if got := l.linkContext(th, m, []int{0}, ""); len([]rune(got)) > 600 {
		t.Fatal("context exceeds packet budget")
	}
	l.texts = llm.NewPromptSet(map[string]any{"judge.topic.text": "custom"})
	if l.linkContext(th, m, []int{0}, "custom") != "custom" {
		t.Fatal("ignored custom topic rendering")
	}
}

func TestThreadAliasesAreLocalToEachRequest(t *testing.T) {
	texts := llm.NewPromptSet()
	news := []linkItem{{ID: "n1"}, {ID: "n2"}}
	cands := []linkItem{{ID: "T2", Text: "first"}, {ID: "T45", Text: "second"}, {ID: "K2", Text: "key"}}
	pairs := []*linkPair{
		{kind: linkThread, candidate: 0},
		{kind: linkKey, item: 1, candidate: 2},
		{kind: linkThread, candidate: 0},
		{kind: linkThread, candidate: 1},
		{kind: linkThread, candidate: 1},
	}
	calls := packLinks(texts, news, cands, pairs, 5)
	if len(calls) != 2 || len(calls[0].state.Candidates) != 3 || len(calls[1].state.Candidates) != 1 {
		t.Fatalf("bad packing: %+v", calls)
	}
	for _, tc := range []struct {
		call, index int
		q, label    string
	}{
		{0, 0, "t0", "TA"}, {0, 1, "i1", "K2"}, {0, 0, "t2", "TA"}, {0, 2, "t3", "TB"}, {1, 0, "t0", "TA"},
	} {
		c := calls[tc.call]
		if c.state.Candidates[tc.index].ID != tc.label || !strings.Contains(c.questions[tc.q].Instructions, tc.label) {
			t.Fatal(tc, c.questions)
		}
	}
	if cands[0].ID != "T2" || calls[1].pairs[0].candidate != 1 || threadAlias(27) != "TAA" {
		t.Fatal("candidate identity drift")
	}
}
