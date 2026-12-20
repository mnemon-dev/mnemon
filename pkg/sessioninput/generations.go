package sessioninput

import (
	"path/filepath"
	"strconv"
	"strings"
)

func dshVersion(path string) (int, bool) {
	name := plainName(path)
	if name == "session.jsonl" {
		return 0, true
	}
	n, ok := strings.CutPrefix(name, "session.v")
	if !ok {
		return 0, false
	}
	n, ok = strings.CutSuffix(n, ".jsonl")
	if !ok || len(n) == 0 || n[0] == '0' {
		return 0, false
	}
	v, err := strconv.Atoi(n)
	return v, err == nil && v > 0
}

// Old generations can use different sequence numbers for the very same turn.
// Report them as alternate artifacts without applying them on top of the new one.
func (s *scan) selectGenerations() {
	if s.format.ID != "deepseek-harness" {
		return
	}
	highest := map[string]int{}
	for _, f := range s.inputs {
		v, ok := dshVersion(f.path)
		dir := filepath.Dir(f.path)
		if ok && v <= 4 && v > highest[dir] {
			highest[dir] = v
		}
	}
	for _, f := range s.inputs {
		v, ok := dshVersion(f.path)
		if !ok {
			continue
		}
		if v > 4 {
			s.auxiliary[f.path] = true
			s.diagnostics = append(s.diagnostics, Diagnostic{Path: f.path, Reason: "unsupported DSH storage generation"})
			continue
		}
		if v < highest[filepath.Dir(f.path)] {
			s.auxiliary[f.path] = true
			continue
		}
		stem := plainName(f.path)
		base := filepath.Join(filepath.Dir(f.path), stem)
		var copies int
		for _, suffix := range []string{"", ".zst", ".zstd"} {
			if s.selected[base+suffix] {
				copies++
			}
		}
		if copies > 1 {
			s.auxiliary[f.path] = true
			s.diagnostics = append(s.diagnostics, Diagnostic{Path: f.path, Reason: "conflicting encodings of the same DSH generation; select one verified file"})
		}
	}
}

func inputRank(f Format, p string) int {
	// Full native snapshots written before a reset can share a session ID with
	// the active transcript. Apply older observations before the active owner.
	if clawFormat(f.ID) && strings.HasSuffix(plainName(p), ".jsonl") {
		return 1
	}
	return 0
}

// Known required events in DSH generations 0 through 4, plus the Horizon surface edit.
var dshEvents = map[string]struct{}{
	"agent-preset/selected":                  {},
	"agent/inbox/spliced":                    {},
	"approval/asked":                         {},
	"approval/decided":                       {},
	"approval/policy":                        {},
	"assistant/attempt":                      {},
	"assistant/chunk":                        {},
	"assistant/message":                      {},
	"command/done":                           {},
	"command/run":                            {},
	"compaction/end":                         {},
	"compaction/prune":                       {},
	"compaction/start":                       {},
	"compaction/summary":                     {},
	"deliverables/presented":                 {},
	"developer/message":                      {},
	"feedback/message-delete":                {},
	"feedback/message-put":                   {},
	"feedback/record":                        {},
	"goal/change":                            {},
	"hook/invoked":                           {},
	"hook/result":                            {},
	"image/offload":                          {},
	"job/registered":                         {},
	"job/settled":                            {},
	"llm/retry":                              {},
	"llm/retry-started":                      {},
	"model/selection":                        {},
	"permission/preset":                      {},
	"plan/mode":                              {},
	"request/context":                        {},
	"request/header":                         {},
	"sandbox/mode":                           {},
	"schedule/change":                        {},
	"session-log-deepseek/delivery-accepted": {},
	"session/end-seed":                       {},
	"session/title":                          {},
	"session/title-llm-request":              {},
	"step/end":                               {},
	"step/start":                             {},
	"subagent/catalog":                       {},
	"subagent/descriptor":                    {},
	"subagent/model-selection-policy":        {},
	"surface/change":                         {},
	"system/message":                         {},
	"team/member":                            {},
	"team/message/delivered":                 {},
	"team/message/queued":                    {},
	"team/task":                              {},
	"todo/write":                             {},
	"tool-workflow/agent-end":                {},
	"tool-workflow/agent-start":              {},
	"tool-workflow/run-end":                  {},
	"tool-workflow/run-start":                {},
	"tool/call":                              {},
	"tool/code-dispatch":                     {},
	"tool/code-dispatch-start":               {},
	"tool/ptc-dispatch":                      {},
	"tool/ptc-dispatch-start":                {},
	"tool/result":                            {},
	"turn/end":                               {},
	"turn/start":                             {},
	"user/message":                           {},
	"web/deepseek-search-llm-request":        {},
	"working-directory/change":               {},
	"workspace/changes":                      {},
}
