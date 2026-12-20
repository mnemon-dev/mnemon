package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/mnemon-dev/mnemon/pkg/index"
)

func TestExportDSHSnapshotRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.v4.jsonl.zstd")
	zw, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer zw.Close()
	runJSON := func(args []string, input, dst any) {
		t.Helper()
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		var out, errs bytes.Buffer
		if code := runWithIO(args, bytes.NewReader(raw), &out, &errs); code != 0 {
			t.Fatalf("failed %s: %s", args[0], errs.String())
		}
		if err := json.Unmarshal(out.Bytes(), dst); err != nil {
			t.Fatal(err)
		}
	}
	db := filepath.Join(dir, "hub.db")
	write := func(fact string) {
		t.Helper()
		lines := []string{
			"{\"type\":\"session\",\"version\":4,\"id\":\"paper\",\"cwd\":\"/work\"}",
			"{\"type\":\"turn/start\",\"seq\":0,\"data\":{\"turn\":1}}",
			"{\"type\":\"user/message\",\"seq\":1,\"data\":{\"id\":\"" + fact + "\",\"role\":\"user\",\"source\":{\"kind\":\"user\"},\"content\":\"" + fact + "\"}}",
			"{\"type\":\"user/message\",\"seq\":2,\"data\":{\"role\":\"user\",\"source\":{\"kind\":\"memory-hook\"},\"content\":\"hidden memory\"}}",
			"{\"type\":\"assistant/message\",\"seq\":3,\"data\":{\"message\":{\"id\":\"a1\",\"role\":\"assistant\",\"source\":{\"kind\":\"model\"},\"content\":\"done\"}}}",
			"{\"type\":\"turn/end\",\"seq\":4,\"data\":{\"turn\":1}}",
			"{\"type\":\"turn/start\",\"seq\":5,\"data\":{\"turn\":2}}",
			"{\"type\":\"user/message\",\"seq\":6,\"data\":{\"role\":\"user\",\"source\":{\"kind\":\"user\"},\"content\":\"uncommitted\"}}",
		}
		buf := zw.EncodeAll([]byte(strings.Join(lines[:2], "\n")+"\n"), nil)
		buf = zw.EncodeAll([]byte(strings.Join(lines[2:], "\n")+"\n"), buf)
		if err := os.WriteFile(path, buf, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ingest := func(fact string) index.IngestResult {
		t.Helper()
		var sessions []index.SessionInput
		runJSON([]string{"export", "--format", "deepseek-harness"}, []string{path}, &sessions)
		if len(sessions) != 1 || sessions[0].CWD != "/work" || sessions[0].NativeSessionID != "paper" || len(sessions[0].Messages) != 2 {
			t.Fatalf("unexpected committed surface: %+v", sessions)
		}
		m := sessions[0].Messages[0]
		if m.LocatorKind != "zst_line" || m.DialogueText != fact || m.NativeMsgID != fact || m.Ordinal != 1 {
			t.Fatalf("wrong message: %+v", m)
		}
		var res index.IngestResult
		runJSON([]string{"ingest", "--db", db}, index.IngestBatch{DeviceID: "east", StoreID: "device", Sessions: sessions, FullSessionScan: true}, &res)
		return res
	}
	write("morning")
	for name, body := range map[string]string{
		"session.v3.jsonl": "not selected",
		"unrelated.jsonl":  "private",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	req := index.ExportRequest{Sources: []index.SourceRoot{{Agent: "deepseek-harness", Roots: []string{dir}}}}
	var changed index.SessionChanges
	runJSON([]string{"export", "--changes"}, req, &changed)
	if changed.Failed != 0 || len(changed.Checkpoints) != 1 || len(changed.Snapshots) != 1 || len(changed.Snapshots[0].Messages) != 2 {
		t.Fatalf("group export: %+v", changed)
	}
	req.Checkpoints = changed.Checkpoints
	var quiet index.SessionChanges
	runJSON([]string{"export", "--changes"}, req, &quiet)
	if len(quiet.Snapshots)+len(quiet.Appends)+len(quiet.Checkpoints)+quiet.Failed != 0 {
		t.Fatal(quiet)
	}
	if r := ingest("morning"); r.MessagesWritten != 2 {
		t.Fatal(r)
	}
	if r := ingest("morning"); r.MessagesWritten != 0 || r.MessagesRemoved != 0 {
		t.Fatal(r)
	}
	write("evening")
	var updated index.SessionChanges
	runJSON([]string{"export", "--changes"}, req, &updated)
	if updated.Failed != 0 || len(updated.Snapshots) != 1 || updated.Snapshots[0].Messages[0].DialogueText != "evening" {
		t.Fatal(updated)
	}
	if r := ingest("evening"); r.MessagesRemoved != 1 || r.MessagesWritten != 1 {
		t.Fatal(r)
	}
}
