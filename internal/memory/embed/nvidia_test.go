package embed

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNVIDIAProtocolDetection(t *testing.T) {
	cases := []struct {
		name     string
		endpoint string
		protocol string
		want     Protocol
	}{
		{name: "auto detects NVIDIA host", endpoint: "https://integrate.api.nvidia.com/v1", want: ProtocolNVIDIA},
		{name: "auto keeps other /v1 endpoints OpenAI", endpoint: "http://127.0.0.1:18000/v1", want: ProtocolOpenAI},
		{name: "openai on NVIDIA host selects NVIDIA", endpoint: "https://integrate.api.nvidia.com/v1", protocol: "openai", want: ProtocolNVIDIA},
		{name: "explicit nvidia protocol for another host", endpoint: "http://127.0.0.1:18000/v1", protocol: "nvidia", want: ProtocolNVIDIA},
		{name: "explicit ollama still wins", endpoint: "http://localhost:11434", protocol: "ollama", want: ProtocolOllama},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MNEMON_EMBED_ENDPOINT", tc.endpoint)
			t.Setenv("MNEMON_EMBED_PROTOCOL", tc.protocol)
			if got := NewClient().Protocol(); got != tc.want {
				t.Fatalf("Protocol() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNVIDIAEmbedSendsInputTypeByRole(t *testing.T) {
	t.Setenv("MNEMON_EMBED_MODEL", "nvidia/nemotron-3.5-embed-8b")
	t.Setenv("MNEMON_EMBED_API_KEY", "sk-test")
	t.Setenv("MNEMON_EMBED_PROTOCOL", "nvidia")
	var gotAuth string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("expected /v1/embeddings, got %s", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.25,0.5]}]}`))
	}))
	defer srv.Close()
	t.Setenv("MNEMON_EMBED_ENDPOINT", srv.URL+"/v1")
	c := NewClient()
	if _, err := c.Embed("stored passage"); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if _, err := c.EmbedQuery("recall query"); err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("expected Bearer sk-test, got %q", gotAuth)
	}
	if len(bodies) != 2 {
		t.Fatalf("expected 2 embedding requests, got %d", len(bodies))
	}
	if bodies[0]["input_type"] != "passage" || bodies[0]["input"] != "stored passage" {
		t.Errorf("document request = %v, want input_type=passage", bodies[0])
	}
	if bodies[1]["input_type"] != "query" || bodies[1]["input"] != "recall query" {
		t.Errorf("query request = %v, want input_type=query", bodies[1])
	}
	if bodies[0]["model"] != "nvidia/nemotron-3.5-embed-8b" {
		t.Errorf("expected model in body, got %v", bodies[0]["model"])
	}
}

func TestOpenAIEmbedOmitsInputType(t *testing.T) {
	t.Setenv("MNEMON_EMBED_PROTOCOL", "openai")
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1.0]}]}`))
	}))
	defer srv.Close()
	t.Setenv("MNEMON_EMBED_ENDPOINT", srv.URL+"/v1")
	c := NewClient()
	if _, err := c.Embed("doc"); err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if _, err := c.EmbedQuery("query"); err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	for i, body := range bodies {
		if _, ok := body["input_type"]; ok {
			t.Errorf("request %d unexpectedly included input_type: %v", i, body["input_type"])
		}
	}
}

func TestNVIDIAAvailableUsesModelsRoute(t *testing.T) {
	t.Setenv("MNEMON_EMBED_PROTOCOL", "nvidia")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("expected /v1/models, got %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	t.Setenv("MNEMON_EMBED_ENDPOINT", srv.URL+"/v1")
	if !NewClient().Available() {
		t.Fatal("expected Available() true for NVIDIA protocol with 200 /v1/models")
	}
}

func TestNVIDIAAvailableFallsBackWithoutModelsRoute(t *testing.T) {
	t.Setenv("MNEMON_EMBED_PROTOCOL", "nvidia")
	var embedRequests int
	var gotInputType any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			http.NotFound(w, r)
		case "/v1/embeddings":
			embedRequests++
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode request body: %v", err)
			}
			gotInputType = body["input_type"]
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"embedding":[1.0]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("MNEMON_EMBED_ENDPOINT", srv.URL+"/v1")
	if !NewClient().Available() {
		t.Fatal("expected Available() true when /v1/models is 404 but /v1/embeddings works")
	}
	if embedRequests != 1 {
		t.Fatalf("expected exactly one embedding probe, got %d", embedRequests)
	}
	if gotInputType != "passage" {
		t.Errorf("availability probe input_type = %v, want passage", gotInputType)
	}
}
