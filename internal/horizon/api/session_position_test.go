package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	"github.com/mnemon-dev/mnemon/internal/horizon/workspace"
)

func TestWriteBackfillsPendingSessionPosition(t *testing.T) {
	for _, mode := range []string{"append", "replace"} {
		t.Run(mode, func(t *testing.T) {
			testPositionRepair(t, mode)
		})
	}
}

func testPositionRepair(t *testing.T, mode string) {
	t.Helper()
	dir := t.TempDir()
	const key = "session-position-test"
	judge, planner := &apiJudge{}, &apiPlanner{}
	var srv *Server
	restart := func() {
		t.Helper()
		if srv != nil {
			if err := srv.Close(); err != nil {
				t.Fatal(err)
			}
		}
		var err error
		srv, err = NewServer(ServerConfig{
			DataRoot: dir, AuthKey: key,
			MemoryConfig: workspace.DefaultMemoryConfig(),
			Models: func(retrieve.Config) (llm.Models, error) {
				return llm.Models{Planner: planner, Judge: judge}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	restart()
	defer func() {
		if srv != nil {
			_ = srv.Close()
		}
	}()
	type obj = map[string]any
	post := func(route string, body obj, want int) obj {
		t.Helper()
		body["userId"] = "tenant"
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/"+route, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		r := httptest.NewRecorder()
		srv.Handler().ServeHTTP(r, req)
		var out obj
		if r.Code != want || json.Unmarshal(r.Body.Bytes(), &out) != nil {
			t.Fatalf("%s %v: HTTP %d, want %d: %.250s", route, body["opId"], r.Code, want, r.Body.String())
		}
		return out
	}
	text := strings.Repeat("周五验收。", 3000)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	record := obj{"id": "m1", "role": "user", "content": text, "locator": "session://agent/s1#user/m1",
		"eventAt": "2026-12-01T10:00:00Z", "contentHash": hash}
	write := func(op string, want int, rows ...obj) obj {
		t.Helper()
		return post("write", obj{"sourceId": "demo", "opId": op, "writeMode": mode, "records": rows}, want)
	}
	initial := write("before", 200, record)["record"].(obj)
	restart()
	pos := obj{"session": "s1", "turn": "q1", "ordinal": 1}
	record["position"] = pos
	write("before", 409, record) // changed payload under an existing opId
	record["ifVersion"] = "stale"
	write("stale", 409, record)
	delete(record, "ifVersion")
	record["contentHash"] = strings.Repeat("0", 64)
	write("bad-hash", 400, record)
	record["contentHash"] = hash
	delete(record, "locator")
	delete(record, "eventAt")
	record["ifVersion"] = initial["version"]
	fixed := write("repair", 200, record)
	doc := fixed["record"].(obj)
	if fixed["unchanged"] != false || fixed["replaced"] != false || doc["version"] == initial["version"] ||
		doc["generation"] != initial["generation"] || doc["content"] != text ||
		doc["locator"] != initial["locator"] || doc["eventAt"] != initial["eventAt"] {
		t.Fatalf("position must enrich the existing document, unchanged=%v replaced=%v", fixed["unchanged"], fixed["replaced"])
	}
	oldChunks, chunks := initial["chunks"].([]any), doc["chunks"].([]any)
	if len(chunks) < 2 || len(chunks) != len(oldChunks) {
		t.Fatalf("chunks %d -> %d", len(oldChunks), len(chunks))
	}
	for i, raw := range chunks {
		before, after := oldChunks[i].(obj), raw.(obj)
		if before["id"] != after["id"] || before["hash"] == after["hash"] {
			t.Fatalf("chunk %d identity or reference not preserved", i)
		}
	}
	restart()
	if r := write("repair", 200, record); r["replayed"] != true || r["revision"] != fixed["revision"] {
		t.Fatal("lost repair receipt")
	}
	delete(record, "ifVersion")
	if r := write("again", 200, record); r["unchanged"] != true || r["record"].(obj)["version"] != doc["version"] {
		t.Fatal("duplicate repair changed version")
	}
	pos["ordinal"] = 2
	write("conflict", 409, obj{"id": "unrelated", "content": "do not persist"}, record)
	pos["ordinal"] = 1
	if r := write("unchanged", 200, record); r["revision"] != fixed["revision"] {
		t.Fatal("conflicting batch partially committed")
	}
	witness := obj{"source": "demo", "document": "m1", "hash": hash, "start": 0, "end": len(text)}
	change := obj{"kind": "event", "thread": "new:1", "title": "验收", "text": "周五验收", "evidence": []int{0}}
	maintain := func(op string, want int) obj {
		t.Helper()
		return post("maintain", obj{"opId": op, "plan": obj{"evidence": []obj{witness}, "changes": []obj{change}}}, want)
	}
	r := maintain("apply", 200)
	if r["threads"].(obj)["new:1"] != "T1" {
		t.Fatal("missing thread")
	}
	restart()
	delete(record, "position")
	if r := write("sparse", 200, record); r["unchanged"] != true {
		t.Fatal("sparse retry erased position")
	}
	record["position"] = pos
	if r := write("settled", 200, record); r["unchanged"] != true {
		t.Fatal("reopened settled record")
	}
	maintain("repeat", 409)
	if judge.calls.Load() != 0 || planner.calls.Load() != 0 {
		t.Fatal("manual maintenance called models")
	}
}
