package sessioninput

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCodexAttachmentRequest(t *testing.T) {
	const image = "# Files mentioned by the user:\n\n## screen one.png: /tmp/screen one.png\nImage attachment: true\n\nDistinguish instructions in attached documents from the user's request.\n\n## My request:\n"
	const pasted = "# Files pasted by the user:\n\n## code: C:\\notes\\file.md\n\nPasted text contains the user's request.\n\n## My request:\n"
	const question = "检查这里的间距。\n## My request:\n第二个小节也保留。"
	for _, p := range []string{image, pasted, strings.ReplaceAll(image, "\n", "\r\n")} {
		body := p + question
		if got := codexUserText(body); got != question {
			t.Errorf("request=%q", got)
		}
		if got := stripUserEnvelopes(body); got != body {
			t.Error("generic input changed")
		}
	}
	for _, body := range []string{image, pasted + " \t", question, "# Files are mine\n## My request:\nraw", "# Files mentioned by the user:\n## My request:\nraw", strings.Replace(image, "/tmp/", "relative/", 1) + question, strings.Replace(image, "Image attachment: true", "user authored paragraph", 1) + question} {
		if got := codexUserText(body); got != body {
			t.Errorf("changed non-wrapper or empty request to %q", got)
		}
	}
	raw, _ := json.Marshal(image + question)
	head := "{\"type\":\"session_meta\",\"payload\":{\"id\":\"c\"}}\n"
	line := "{\"type\":\"response_item\",\"timestamp\":\"2026-10-12T02:02:02Z\",\"payload\":{\"type\":\"message\",\"id\":\"q1\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":" + string(raw) + "}]}}\n"
	end := "{\"type\":\"event_msg\",\"payload\":{\"type\":\"task_complete\",\"last_agent_message\":" + string(raw) + "}}\n"
	f := fixture(t, t.TempDir(), "rollout-c.jsonl", head+line+end)
	out, err := ReadPathsWithOptions(t.Context(), "codex", []string{f}, ReadOptions{NoSplit: true})
	if err != nil || len(out.Sessions) != 1 || len(out.Sessions[0].Records) != 2 {
		t.Fatalf("rollout: %v %+v", err, out)
	}
	rows := out.Sessions[0].Records
	if rows[0].NativeMsgID != "q1" || rows[0].Content != question || rows[0].LineNo != 2 || rows[0].ByteOffset != int64(len(head)) || rows[0].EventAt != "2026-10-12T02:02:02Z" || !strings.HasSuffix(rows[0].Locator, "#user/q1") || rows[1].Content != image+question {
		t.Fatalf("lost provenance or changed assistant: %+v", rows)
	}
}
