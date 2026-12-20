package horizon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runStandaloneCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := ExecuteStandalone(context.Background(), args, strings.NewReader(""), &stdout, &stderr, "test-serverless")
	if code != 0 {
		return stdout.String(), fmt.Errorf("exit %d: %s", code, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func startMockLocalLLM(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		system, prompt := "", ""
		for _, m := range req.Messages {
			if m.Role == "system" {
				system += m.Content + "\n"
			} else {
				prompt += m.Content + "\n"
			}
		}
		reply := `{"needs":[{"text":"杭州酒店预算","all":false,"queries":["杭州","预算","900"],"anchors":[]}]}`
		var decCheck struct {
			Questions map[string]any `json:"questions"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(prompt)), &decCheck) == nil && len(decCheck.Questions) > 0 {
			scores := map[string]float64{}
			for k := range decCheck.Questions {
				if strings.HasPrefix(k, "s") {
					scores[k] = 0.05
				} else {
					scores[k] = 0.95
				}
			}
			b, _ := json.Marshal(scores)
			reply = string(b)
		} else if strings.Contains(system, `"events":[{`) && strings.Contains(system, `"directives":[{`) {
			recID := "r0"
			for _, line := range strings.Split(prompt, "\n") {
				if strings.HasPrefix(line, "[") {
					if end := strings.IndexByte(line, ']'); end > 1 {
						recID = line[1:end]
						break
					}
				}
			}
			reply = `{"events":[{"thread":"new: 杭州酒店预算","date":"2026/12/01","text":"预算调整为 900 元","entities":["杭州","预算"],"records":["` + recID + `"]}],"facts":[{"key":"杭州酒店预算","value":"900 元","date":"2026/12/01","entities":["杭州"],"records":["` + recID + `"],"conflict":false}],"directives":[]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "mock-cmpl",
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestServerlessZeroConfigPrimitivesAndLexicalSearch(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("MNEMON_HORIZON_DATA_ROOT", "")
	t.Setenv("MNEMON_HORIZON_CONFIG", "")
	t.Setenv("MNEMON_HORIZON_URL", "")
	t.Setenv("MNEMON_HORIZON_LOCAL_BASE_URL", "")
	t.Setenv("HORIZON_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("JEV_API_KEY", "")

	// 1. Out-of-the-box 'write' with ZERO config, ZERO daemon!
	wOut, err := runStandaloneCLI(t, "write", "杭州周末西湖酒店初定预算 1500 元/晚", "--source", "trip-notes", "--id", "d1")
	if err != nil {
		t.Fatalf("zero-config write failed: %v", err)
	}
	var wResp map[string]any
	if err := json.Unmarshal([]byte(wOut), &wResp); err != nil || wResp["written"] != float64(1) {
		t.Fatalf("unexpected write response: %s (%v)", wOut, err)
	}

	// Verify single-file horizon.db created automatically.
	defaultRoot := filepath.Join(fakeHome, ".local", "share", "mnemon-horizon")
	usersEntries, err := os.ReadDir(filepath.Join(defaultRoot, "users"))
	if err != nil || len(usersEntries) != 1 {
		t.Fatalf("expected 1 tenant directory under default data root %s, got %v (%v)", defaultRoot, usersEntries, err)
	}
	if _, err := os.Stat(filepath.Join(defaultRoot, "users", usersEntries[0].Name(), "horizon.db")); err != nil {
		t.Fatalf("expected single-file horizon.db: %v", err)
	}

	// Write additional documents via converged 'write'.
	if _, err := runStandaloneCLI(t, "write", "上海出差陆家嘴酒店预算 800 元/晚", "--source", "trip-notes", "--id", "shanghai.md", "--title", "上海出差"); err != nil {
		t.Fatalf("write shanghai: %v", err)
	}
	w2Out, err := runStandaloneCLI(t, "write", "更正：杭州周末西湖酒店预算下调为 1000 元/晚", "--source", "trip-notes", "--id", "plan.md", "--title", "预算修订", "--locator", "session://codex/s1#user/m2")
	if err != nil {
		t.Fatalf("write plan.md: %v", err)
	}
	var w2 struct {
		Records []struct {
			ID     string `json:"id"`
			Chunks []struct {
				ID string `json:"id"`
			} `json:"chunks"`
		} `json:"records"`
	}
	if err := json.Unmarshal([]byte(w2Out), &w2); err != nil || len(w2.Records) == 0 || len(w2.Records[0].Chunks) == 0 {
		t.Fatalf("unexpected write2 output: %s (%v)", w2Out, err)
	}
	chunkID := w2.Records[0].Chunks[0].ID

	// 2. Natural-language query in 0-model lexical-only mode!
	searchOut, err := runStandaloneCLI(t, "search", "请问杭州周末酒店现在的最新预算是多少？", "--source", "trip-notes")
	if err != nil {
		t.Fatalf("zero-config lexical search failed: %v", err)
	}
	if !strings.Contains(searchOut, `"lexical-only"`) || !strings.Contains(searchOut, "1000") {
		t.Fatalf("expected lexical-only match containing 1000, got: %s", searchOut)
	}

	// 3. Zero-model 'resolve' returns verbatim quote & provenance!
	resOut, err := runStandaloneCLI(t, "resolve", chunkID)
	if err != nil {
		t.Fatalf("zero-config resolve failed: %v", err)
	}
	if !strings.Contains(resOut, "1000") || !strings.Contains(resOut, `"sourceId":"trip-notes"`) {
		t.Fatalf("unexpected resolve output: %s", resOut)
	}

	// 4. 'op last' recovers journaled write op!
	opOut, err := runStandaloneCLI(t, "op", "last")
	if err != nil || !strings.Contains(opOut, `"state":"succeeded"`) {
		t.Fatalf("zero-config op last failed: %v (%s)", err, opOut)
	}

	// 5. Model-dependent 'consolidate' fails cleanly with model_not_configured!
	if _, cErr := runStandaloneCLI(t, "consolidate", "--source", "trip-notes"); cErr == nil || !strings.Contains(cErr.Error(), "model_not_configured") {
		t.Fatalf("expected model_not_configured on zero-config consolidate, got %v", cErr)
	}
}

func TestServerlessFullConsolidateAndSearch(t *testing.T) {
	fakeHome := t.TempDir()
	dataRoot := filepath.Join(t.TempDir(), "shared-horizon-data")
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("MNEMON_HORIZON_DATA_ROOT", dataRoot)
	t.Setenv("MNEMON_HORIZON_CONFIG", "")
	t.Setenv("MNEMON_HORIZON_URL", "")
	t.Setenv("HORIZON_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("JEV_API_KEY", "")

	mockLLM := startMockLocalLLM(t)
	t.Setenv("MNEMON_HORIZON_LOCAL_BASE_URL", mockLLM.URL)

	if _, err := runStandaloneCLI(t, "write", "杭州周末西湖民宿最终锁死 900 元/晚。", "--source", "trip-notes", "--id", "d1"); err != nil {
		t.Fatalf("write d1: %v", err)
	}
	consOut, err := runStandaloneCLI(t, "consolidate", "--source", "trip-notes")
	if err != nil || !strings.Contains(consOut, `"state":"succeeded"`) {
		t.Fatalf("serverless consolidate failed: %v (%s)", err, consOut)
	}
	searchOut, err := runStandaloneCLI(t, "search", "杭州酒店预算", "--source", "trip-notes")
	if err != nil || !strings.Contains(searchOut, "900") {
		t.Fatalf("serverless search failed: %v (%s)", err, searchOut)
	}
}
