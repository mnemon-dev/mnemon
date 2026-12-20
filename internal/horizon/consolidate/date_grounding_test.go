package consolidate

import (
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func TestConsolidateEventAtPromptAndDateGrounding(t *testing.T) {
	batch := []store.PendingRecord{
		{
			ID:              "loc-reports-1",
			Header:          "",
			Text:            "建议保留 reports/ 目录，便于后续实验复核和横向对比。",
			EventAt:         "2026-10-14T14:31:37.749Z",
			ExplicitEventAt: true,
		},
		{
			ID:              "loc-hist-2",
			Header:          "release-log",
			Text:            "回顾我们在 2024-03-15 发布了初代版本，当时没有自动汇总。",
			EventAt:         "2026-10-14T14:35:00.000Z",
			ExplicitEventAt: true,
		},
		{
			ID:              "legacy-session-3",
			Header:          "2023/05/08 (session 1)",
			Text:            "User asked about hiking plans.",
			EventAt:         "2026-12-05T00:00:00Z",
			ExplicitEventAt: false,
		},
	}

	section := batchSection("New records:", batch)
	if !strings.Contains(section, "[r0] 2026-10-14T14:31:37.749Z\n") {
		t.Fatalf("expected explicit eventAt rendered in batchSection for empty header, got:\n%s", section)
	}
	if !strings.Contains(section, "[r1] release-log | 2026-10-14T14:35:00.000Z\n") {
		t.Fatalf("expected explicit eventAt appended to non-dated header, got:\n%s", section)
	}
	if !strings.Contains(section, "[r2] 2023/05/08 (session 1)\n") || strings.Contains(section, "2026-12-05T00:00:00Z") {
		t.Fatalf("expected legacy non-explicit record header preserved verbatim, got:\n%s", section)
	}

	reply := `{
		"events": [
			{"thread": "new:报告目录保留", "date": "2025/10/15", "text": "建议保留 reports/ 目录以便复核", "records": ["r0"]},
			{"thread": "new:历史版本", "date": "2024/03/15", "text": "初代版本于 2024-03-15 发布", "records": ["r1"]},
			{"thread": "new:徒步", "date": "2023/05/08", "text": "讨论徒步计划", "records": ["r2"]}
		],
		"facts": [
			{"key": "reports_retention", "value": "keep reports/", "date": "2025/10/15", "records": ["r0"]}
		],
		"directives": [
			{"text": "保留 reports/ 目录", "date": "2025/10/15", "records": ["r0"]}
		]
	}`

	var mem store.TimelineMemory
	if err := applyReplyWith(&mem, batch, reply, false, "untitled"); err != nil {
		t.Fatalf("applyReplyWith: %v", err)
	}
	if len(mem.Events) != 3 {
		t.Fatalf("expected 3 events, got %d", len(mem.Events))
	}
	if mem.Events[0].Date != "2026-10-14" {
		t.Fatalf("expected hallucinated 2025/10/15 event date grounded to 2026-10-14, got %q", mem.Events[0].Date)
	}
	if mem.Events[1].Date != "2024-03-15" {
		t.Fatalf("expected explicitly mentioned historical date 2024-03-15 preserved, got %q", mem.Events[1].Date)
	}
	if mem.Events[2].Date != "2023/05/08" {
		t.Fatalf("expected legacy non-explicit event date preserved, got %q", mem.Events[2].Date)
	}
	fvs := mem.Facts["reports_retention"]
	if len(fvs) != 1 || fvs[0].Date != "2026-10-14" {
		t.Fatalf("expected hallucinated fact date grounded to 2026-10-14, got %+v", fvs)
	}
	if len(mem.Directives) != 1 || mem.Directives[0].Date != "2026-10-14" {
		t.Fatalf("expected hallucinated directive date grounded to 2026-10-14, got %+v", mem.Directives)
	}
}

func TestRequireSourceForDatesWithoutMessageTime(t *testing.T) {
	batch := []store.PendingRecord{{ID: "a", EventAt: "2026-12-14T16:17:33Z", Text: "定一个小版本。"}}
	var mem store.TimelineMemory
	reply := `{"events":[{"thread":"new:小版本","date":"2026/01/01","text":"定版","records":["r0"]}],"facts":[{"key":"version","value":"0.3","date":"2025/07/14","records":["r0"]}],"directives":[{"text":"收敛","date":"2026/01/01","records":["r0"]}]}`
	if err := applyReplyWith(&mem, batch, reply, false, "untitled"); err != nil {
		t.Fatal(err)
	}
	if mem.Events[0].Date != "" || mem.Facts["version"][0].Date != "" || mem.Directives[0].Date != "" {
		t.Fatalf("unsupported date accepted: %+v", mem)
	}
	batch[0].Text = "2026年1月1日启动。2026-02-30 不是合法日期。"
	if got := groundExtractedDate("2026/01/01", batch); got != "2026-01-01" {
		t.Fatalf("explicit date lost %q", got)
	}
	if got := groundExtractedDate("2026-02-30", batch); got != "" {
		t.Fatalf("invalid day %q", got)
	}
	if got := groundExtractedDate("2026/01/01", nil); got != "" {
		t.Fatalf("no cited record %q", got)
	}
	batch[0].Text = "确认定版"
	batch[0].ExplicitEventAt = true
	batch[0].EventAt = "2026-12-12T01:55:39.263392Z"
	if got := groundExtractedDate("2026/01/01", batch); got != "2026-12-12" {
		t.Fatalf("did not use source timestamp: %q", got)
	}
}
