package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
)

// seenAt is a TLS server that answers every request with reply and keeps
// what each one asked: its method, path and credential.
type seenAt struct {
	*httptest.Server
	mu   sync.Mutex
	seen []string
}

func newSeenAt(t *testing.T, reply string) *seenAt {
	s := &seenAt{}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.seen = append(s.seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		s.mu.Unlock()
		w.Write([]byte(reply))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *seenAt) last() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.seen) == 0 {
		return ""
	}
	return s.seen[len(s.seen)-1]
}

func TestValidBaseURL(t *testing.T) {
	for raw, valid := range map[string]bool{
		"https://api.openai.com/v1": true, "https://relay.example.com/openai/v1/": true, "http://127.0.0.1:8000/v1": true,
		"http://localhost/v1": true, "http://api.example.com/v1": false, "https://user:secret@api.example.com/v1": false,
		"https://api.example.com/v1?x=1": false, "https://api.example.com/v1#x": false, "api.example.com/v1": false,
		"": false, "https:///v1": false, "https://api.example.com/v 1": false, "https://a.example.com/" + string(make([]byte, 600)): false,
	} {
		if ValidBaseURL(raw) != valid {
			t.Errorf("ValidBaseURL(%q) = %v", raw, !valid)
		}
	}
}

func TestAccountBaseURLRules(t *testing.T) {
	keys := NewProviderKeys(Config{
		Planner: &ModelConfig{Kind: "openai", Model: "gpt-6-astra", BaseURL: "https://api.openai.com/v1", KeyEnv: "UNIT_OPENAI_CREDENTIAL"},
		Judge:   &ModelConfig{Kind: "jev", Model: "jev-1.13.0", KeyEnv: "UNIT_JEV_CREDENTIAL"},
	})
	account := map[string]string{"openai": "sk-account-0001", "jev": "jev-account-0001"}
	for name, bases := range map[string]map[string]string{
		"a kind without base URLs":   {"jev": "https://relay.example.com/v1"},
		"a base URL without its key": {"openai": "https://relay.example.com/v1"},
		"an invalid base URL":        {"openai": "http://relay.example.com/v1"},
	} {
		given := account
		if name == "a base URL without its key" {
			given = map[string]string{"jev": "jev-account-0001"}
		}
		if err := keys.SetAccountWith(given, bases); err == nil {
			t.Fatal("accepted", name)
		}
	}
	if got := keys.Status()["openai"].BaseURL; got != "https://api.openai.com/v1" {
		t.Fatal("without an account base URL the status must show the configured one", got)
	}
	if err := keys.SetAccountWith(account, map[string]string{"openai": "https://relay.example.com/v1"}); err != nil {
		t.Fatal(err)
	}
	status := keys.Status()
	if status["openai"].BaseURL != "https://relay.example.com/v1" || status["openai"].Source != KeySourceAccount || status["jev"].BaseURL != "" {
		t.Fatal("the status does not show the account's base URL", status)
	}
	if got := keys.AccountBaseURLs(); got["openai"] != "https://relay.example.com/v1" || len(got) != 1 {
		t.Fatal(got)
	}
	if err := keys.SetAccount(account); err != nil || keys.baseURL("openai") != "" {
		t.Fatal("keys set without base URLs must drop the account's base URL", err)
	}
}

func TestAccountBaseURLRoutesTheCalls(t *testing.T) {
	const reply = `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`
	configured, relay := newSeenAt(t, reply), newSeenAt(t, reply)
	budget, err := OpenBudget(filepath.Join(t.TempDir(), "budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer budget.Close()
	t.Setenv("UNIT_OPENAI_CREDENTIAL", "sk-host-0001")
	model := ModelConfig{Kind: "openai", Model: "gpt-6-astra", BaseURL: configured.URL + "/v1", KeyEnv: "UNIT_OPENAI_CREDENTIAL", API: "responses", ReasoningEffort: "high", PriceIn: 10, PriceOut: 50}
	keys := NewProviderKeys(Config{Planner: &model})
	p, err := newProvider(model, budget, keys)
	if err != nil {
		t.Fatal(err)
	}
	p.client.Transport = configured.Client().Transport // the test servers share one certificate
	if _, _, err := p.Complete(context.Background(), "system", "prompt"); err != nil || configured.last() != "POST /v1/responses Bearer sk-host-0001" {
		t.Fatal("the host's call did not go to the configured endpoint", configured.last(), err)
	}
	if err := keys.SetAccountWith(map[string]string{"openai": "sk-account-0001"}, map[string]string{"openai": relay.URL + "/relay/v1/"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Complete(context.Background(), "system", "prompt"); err != nil || relay.last() != "POST /relay/v1/responses Bearer sk-account-0001" {
		t.Fatal("the account's call did not go to its base URL", relay.last(), err)
	}
	if _, err := p.CheckKeyAt(context.Background(), "sk-candidate-0001", relay.URL+"/other/v1"); err != nil || relay.last() != "GET /other/v1/models Bearer sk-candidate-0001" {
		t.Fatal("the key check did not go to the base URL the key comes with", relay.last(), err)
	}
	if err := keys.SetAccount(map[string]string{"openai": "sk-account-0001"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Complete(context.Background(), "system", "prompt"); err != nil || configured.last() != "POST /v1/responses Bearer sk-account-0001" {
		t.Fatal("without a base URL the account's call must go to the configured endpoint", configured.last(), err)
	}
}
