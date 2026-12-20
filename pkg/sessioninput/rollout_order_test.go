package sessioninput

import (
	"fmt"
	"strings"
	"testing"
)

func TestRolloutTurnBoundaries(t *testing.T) {
	for _, tt := range []struct{ events, want string }{
		{"SUAVBE", "UAVB"},  // a follow-up before the single completion
		{"SUCVBE", "UCVB"},  // a user interrupts assistant commentary
		{"SUASVBE", "UAVB"}, // missing completion, final reply already present
		{"UASVBE", "UAVB"},
		{"SUCSVBE", "VB"}, // commentary alone is not a final reply
		{"SUAXSVBE", "VB"},
		{"SUASVBER", "UA"},
		{"SUAVSBE", "UAB"}, // an unfinished follow-up cannot be recovered as a completed turn
		{"SUAVBER", ""},
		{"SUAVB", ""},
		{"UAVB", "UAVB"},
	} {
		t.Run(tt.events, func(t *testing.T) {
			lines := []string{`{"type":"session_meta","payload":{"id":"example"}}`}
			for _, c := range tt.events {
				if kind := map[rune]string{'S': "task_started", 'E': "task_complete", 'X': "turn_aborted", 'R': "session_rolled_back"}[c]; kind != "" {
					lines = append(lines, fmt.Sprintf(`{"type":"event_msg","payload":{"type":"%s","num_turns":1}}`, kind))
					continue
				}
				role, phase := "user", ""
				if c == 'A' || c == 'B' || c == 'C' {
					role = "assistant"
					phase = "final_answer"
					if c == 'C' {
						phase = "commentary"
					}
				}
				lines = append(lines, fmt.Sprintf(`{"type":"response_item","payload":{"type":"message","role":"%s","content":"%c","id":"%c","phase":"%s"}}`, role, c, c, phase))
			}
			got := checkRead(t, "codex", fixture(t, t.TempDir(), "rollout-test.jsonl", strings.Join(lines, "\n")))
			if text := strings.NewReplacer("assistant: ", "", "user: ", "", "\n", "").Replace(dialogue(got)); text != tt.want {
				t.Fatalf("got %q, want %q", text, tt.want)
			}
		})
	}
}
