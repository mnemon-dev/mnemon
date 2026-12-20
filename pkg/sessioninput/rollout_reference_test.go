package sessioninput

import (
	"strings"
	"testing"
)

func TestPaginatedForkWithoutParentOnlyReadsVerifiedSuffix(t *testing.T) {
	root := t.TempDir()
	header := `{"type":"session_meta","ordinal":100,"payload":{"id":"child","history_mode":"paginated","forked_from_id":"parent","forked_from_ordinal_exclusive":100,"history_base":{"thread_id":"parent","end_ordinal_exclusive":100}}}`
	message := `{"type":"response_item","ordinal":101,"payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"new decision"}]}}`
	for name, h := range map[string]string{
		"verified": header,
		"ordinal":  strings.Replace(header, `"ordinal":100`, `"ordinal":1`, 1),
		"parent":   strings.Replace(header, `"thread_id":"parent"`, `"thread_id":"elsewhere"`, 1),
		"boundary": strings.Replace(header, `"end_ordinal_exclusive":100`, `"end_ordinal_exclusive":99`, 1),
		"legacy":   strings.Replace(header, "paginated", "copied", 1),
	} {
		t.Run(name, func(t *testing.T) {
			f := fixture(t, root, name+"/rollout-child.jsonl", h+"\n"+message+"\n"+`{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"noted"}}`+"\n")
			r, err := ReadPaths(t.Context(), "codex", []string{f})
			if err != nil {
				t.Fatal(err)
			}
			if name == "verified" {
				if len(r.Sessions) != 1 || len(r.Diagnostics) > 0 || len(r.Sessions[0].Parents) != 1 || r.Sessions[0].Parents[0].SessionID != "parent" || !strings.Contains(dialogue(r), "user: new decision") {
					t.Fatalf("omitted referenced fork: %+v", r)
				}
			} else if dialogue(r) != "" || len(r.Diagnostics) == 0 {
				t.Fatal("ambiguous history admitted")
			}
		})
	}
}

func TestSelectedParentOnlySuppliesLegacyTurnBoundary(t *testing.T) {
	dir := t.TempDir()
	shared := `{"type":"turn_context","payload":{"turn_id":"parent-turn"}}
{"type":"response_item","payload":{"role":"assistant","type":"message","content":"parent-only"}}
`
	parent := fixture(t, dir, "rollout-parent.jsonl", `{"type":"session_meta","payload":{"id":"parent"}}
`+shared)
	child := fixture(t, dir, "rollout-child.jsonl", `{"type":"session_meta","payload":{"id":"child","forked_from_id":"parent"}}
`+shared+`{"type":"turn_context","payload":{"turn_id":"unique-turn"}}
{"type":"response_item","payload":{"role":"assistant","type":"message","content":"child-only"}}
`)
	read := func(set *RolloutSet) Result {
		t.Helper()
		r, err := ReadPathsWithOptions(t.Context(), "codex", []string{child}, ReadOptions{NoSplit: true, SelectedRollouts: set})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if got := read(NewRolloutSet([]string{child})); len(got.Diagnostics) == 0 || dialogue(got) != "" {
		t.Fatal("borrowed unselected parent")
	}
	if got := read(NewRolloutSet([]string{child, parent})); len(got.Diagnostics) > 0 || len(got.Sessions) != 1 || dialogue(got) != "assistant: child-only" {
		t.Fatalf("wrong boundary %q", dialogue(got))
	}
}
