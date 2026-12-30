package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Protocol identifies the wire protocol used to reach the embedding server.
type Protocol string

const (
	// ProtocolOllama is the Ollama /api/embed protocol (default).
	ProtocolOllama Protocol = "ollama"
	// ProtocolOpenAI is the OpenAI-compatible /v1/embeddings protocol
	// (e.g. oMLX, llama.cpp server, vLLM, LM Studio).
	ProtocolOpenAI Protocol = "openai"
	// ProtocolNVIDIA is the OpenAI-compatible NVIDIA API Catalog embeddings
	// protocol. Every request must carry an input_type: "query" for recall
	// queries and "passage" for stored text.
	ProtocolNVIDIA Protocol = "nvidia"
)

const (
	nvidiaInputTypeQuery   = "query"
	nvidiaInputTypePassage = "passage"
)

// DefaultModel is the default Ollama embedding model.
const DefaultModel = "nomic-embed-text"

// DefaultEndpoint is the default Ollama API endpoint.
const DefaultEndpoint = "http://localhost:11434"

// DefaultKeepAlive is how long Ollama keeps the embedding model loaded after
// a request. Ollama's own five-minute default lets a large embedding model
// unload between agent turns, and reloading it costs seconds on a cold recall.
const DefaultKeepAlive = "30m"

// Client communicates with an embedding server (an Ollama instance or an
// OpenAI-compatible server) for embedding generation.
type Client struct {
	endpoint  string
	model     string
	dims      int // 0 means use native dimensions
	apiKey    string
	keepAlive string
	protocol  Protocol
	http      *http.Client
}

// NewClient creates an embedding client.
// It checks MNEMON_EMBED_ENDPOINT, MNEMON_EMBED_MODEL,
// MNEMON_EMBED_DIMENSIONS, MNEMON_EMBED_API_KEY, MNEMON_EMBED_KEEP_ALIVE,
// and MNEMON_EMBED_PROTOCOL env vars.
func NewClient() *Client {
	return NewClientWithModel("")
}

// NewClientWithModel creates an embedding client with an explicit model
// override. Resolution order for the model: explicit argument >
// MNEMON_EMBED_MODEL env var > DefaultModel. The endpoint, dimensions,
// API key, and protocol continue to be resolved from environment vars.
//
// Protocol resolution: MNEMON_EMBED_PROTOCOL ("ollama" | "openai" | "nvidia")
// wins when set; otherwise the protocol is auto-detected — an endpoint whose
// URL path ends in /v1 is assumed to be an OpenAI-compatible server. The
// NVIDIA API Catalog host uses the nvidia protocol whenever the
// OpenAI-compatible protocol would otherwise apply, so its required
// input_type is always sent.
func NewClientWithModel(model string) *Client {
	endpoint := os.Getenv("MNEMON_EMBED_ENDPOINT")
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	if model == "" {
		model = os.Getenv("MNEMON_EMBED_MODEL")
	}
	if model == "" {
		model = DefaultModel
	}
	dims := 0
	if d := os.Getenv("MNEMON_EMBED_DIMENSIONS"); d != "" {
		if v, err := strconv.Atoi(d); err == nil && v > 0 {
			dims = v
		}
	}
	keepAlive := os.Getenv("MNEMON_EMBED_KEEP_ALIVE")
	if keepAlive == "" {
		keepAlive = DefaultKeepAlive
	}
	protocol := ProtocolOllama
	explicit := false
	if p := os.Getenv("MNEMON_EMBED_PROTOCOL"); p != "" {
		switch Protocol(strings.ToLower(p)) {
		case ProtocolOllama, ProtocolOpenAI, ProtocolNVIDIA:
			protocol = Protocol(strings.ToLower(p))
			explicit = true
		default:
			fmt.Fprintf(os.Stderr, "warning: invalid MNEMON_EMBED_PROTOCOL %q, falling back to auto-detect\n", p)
		}
	}
	if !explicit {
		// Auto-detect: OpenAI-compatible servers conventionally serve the
		// API under a /v1 path prefix.
		if u, err := url.Parse(endpoint); err == nil {
			trimmed := strings.TrimRight(u.Path, "/")
			if strings.HasSuffix(trimmed, "/v1") {
				protocol = ProtocolOpenAI
			}
		}
	}
	// NVIDIA API Catalog endpoints are OpenAI-compatible but require an
	// input_type on every embedding request. Select the NVIDIA protocol for
	// that host even when the OpenAI-compatible protocol was chosen, so
	// existing OpenAI-compatible configurations work unchanged.
	if protocol == ProtocolOpenAI && isNVIDIAAPIEndpoint(endpoint) {
		protocol = ProtocolNVIDIA
	}
	return &Client{
		endpoint:  endpoint,
		model:     model,
		dims:      dims,
		apiKey:    os.Getenv("MNEMON_EMBED_API_KEY"),
		keepAlive: keepAlive,
		protocol:  protocol,
		http: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				// Honor proxy env for remote endpoints (credential
				// gateways inject auth at the proxy boundary); bypass
				// it for localhost/loopback servers, where a stray
				// HTTPS_PROXY would only get in the way.
				Proxy: proxyFunc(endpoint),
				DialContext: (&net.Dialer{
					Timeout:   5 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
			},
		},
	}
}

// proxyFunc returns an HTTP proxy resolver for the embedding endpoint.
// Loopback endpoints never use a proxy; everything else follows the
// standard HTTPS_PROXY/HTTP_PROXY/NO_PROXY environment resolution.
func proxyFunc(endpoint string) func(*http.Request) (*url.URL, error) {
	if u, err := url.Parse(endpoint); err == nil {
		if host := u.Hostname(); host == "localhost" || net.ParseIP(host).IsLoopback() {
			// Never proxy the loopback: return an explicit no-proxy
			// resolver rather than nil (a nil Proxy panics when invoked).
			return func(*http.Request) (*url.URL, error) { return nil, nil }
		}
	}
	return http.ProxyFromEnvironment
}

// openAICompatible reports whether the active protocol uses the
// OpenAI-compatible /v1/embeddings route, authentication, and response shape.
func (c *Client) openAICompatible() bool {
	return c.protocol == ProtocolOpenAI || c.protocol == ProtocolNVIDIA
}

// isNVIDIAAPIEndpoint reports whether endpoint is the NVIDIA API Catalog
// embeddings host. The API is OpenAI-compatible except that every request
// must include an input_type (query or passage).
func isNVIDIAAPIEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), "integrate.api.nvidia.com")
}

// Protocol returns the active wire protocol.
func (c *Client) Protocol() Protocol {
	return c.protocol
}

// endpointURL resolves a provider route relative to the configured endpoint.
// url.JoinPath keeps both /v1 and /v1/ endpoint forms equivalent while
// preserving any path prefix used by an OpenAI-compatible server.
func (c *Client) endpointURL(route string) (string, error) {
	endpointURL, err := url.JoinPath(c.endpoint, route)
	if err != nil {
		return "", fmt.Errorf("join embedding endpoint: %w", err)
	}
	return endpointURL, nil
}

// Available returns true if the embedding server responds successfully.
// Bounds discovery to 2 seconds to avoid blocking the CLI on unresponsive servers.
//
// OpenAI-compatible servers are probed via GET <endpoint>/models, the
// conventional discovery route. Some compatible providers do not serve
// that route at all (e.g. Voyage AI returns 404 while /embeddings works);
// when the models route is missing (404/405/501) the probe falls back to
// a single embedding round-trip with its own 10-second timeout, so
// availability reflects the endpoint the client actually depends on.
func (c *Client) Available() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var route string
	switch c.protocol {
	case ProtocolOpenAI, ProtocolNVIDIA:
		route = "models"
	default:
		route = "api/tags"
	}
	status, ok := c.probeStatus(ctx, route)
	if ok {
		return true
	}
	if c.openAICompatible() && (status == 404 || status == 405 || status == 501) {
		embedCtx, cancelEmbed := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelEmbed()
		return c.probeEmbed(embedCtx)
	}
	return false
}

// probeStatus issues a GET against a discovery route and reports the
// HTTP status code. Transport errors yield status 0, ok false.
func (c *Client) probeStatus(ctx context.Context, route string) (status int, ok bool) {
	endpointURL, err := c.endpointURL(route)
	if err != nil {
		return 0, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL, nil)
	if err != nil {
		return 0, false
	}
	c.applyAuth(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	return resp.StatusCode, resp.StatusCode == http.StatusOK
}

// probeEmbed verifies availability with a real embedding round-trip and
// discards the vector. Only reached when the OpenAI models route does not
// exist, so auth or quota failures still report unavailable.
func (c *Client) probeEmbed(ctx context.Context) bool {
	vec, err := c.embedWithContext(ctx, "availability probe", false)
	if err != nil {
		return false
	}
	return len(vec) > 0
}

// embedWithContext is Embed (or EmbedQuery when query is true) with a
// caller-supplied context so the availability probe can enforce its deadline.
func (c *Client) embedWithContext(ctx context.Context, text string, query bool) ([]float64, error) {
	req := embedRequest{Model: c.model, Input: text}
	if c.dims > 0 {
		req.Dimensions = c.dims
	}
	if c.protocol == ProtocolOllama {
		req.KeepAlive = c.keepAlive
	}
	if c.protocol == ProtocolNVIDIA {
		if query {
			req.InputType = nvidiaInputTypeQuery
		} else {
			req.InputType = nvidiaInputTypePassage
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	endpointURL, err := c.endpointURL(c.embedRequestRoute())
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	c.applyAuth(httpReq)

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("embed request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embedding provider returned status %d", resp.StatusCode)
	}

	return c.decodeEmbedResponse(resp)
}

// Model returns the configured model name.
func (c *Client) Model() string {
	return c.model
}

// Endpoint returns the configured embedding endpoint URL.
func (c *Client) Endpoint() string {
	return c.endpoint
}

// applyAuth attaches the Bearer token for OpenAI-compatible servers.
// Ollama requires no authentication.
func (c *Client) applyAuth(req *http.Request) {
	if c.openAICompatible() && c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
}

type embedRequest struct {
	Model      string `json:"model"`
	Input      string `json:"input"`
	InputType  string `json:"input_type,omitempty"`
	Dimensions int    `json:"dimensions,omitempty"`
	KeepAlive  string `json:"keep_alive,omitempty"`
}

type ollamaEmbedResponse struct {
	Embeddings [][]float64 `json:"embeddings"`
}

type openaiEmbedResponse struct {
	Data []struct {
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
}

// embedRequestRoute returns the protocol-specific embeddings route.
func (c *Client) embedRequestRoute() string {
	if c.openAICompatible() {
		return "embeddings"
	}
	return "api/embed"
}

// Embed generates a document (passage) embedding vector for the given text.
// Protocols share model, input, and optional dimensions in the request body;
// Ollama adds keep_alive and the NVIDIA protocol adds input_type. The endpoint
// path and response shape differ between Ollama and OpenAI-compatible servers.
func (c *Client) Embed(text string) ([]float64, error) {
	return c.embedWithContext(context.Background(), text, false)
}

// EmbedQuery generates a query embedding vector for the given text. The
// NVIDIA protocol sends input_type "query" here and "passage" from Embed;
// other protocols treat the two alike.
func (c *Client) EmbedQuery(text string) ([]float64, error) {
	return c.embedWithContext(context.Background(), text, true)
}

// decodeEmbedResponse parses a successful embeddings response under the
// active protocol. Shared between Embed and the OpenAI availability
// fallback so the probe and the real call cannot drift apart.
func (c *Client) decodeEmbedResponse(resp *http.Response) ([]float64, error) {
	switch c.protocol {
	case ProtocolOpenAI, ProtocolNVIDIA:
		var result openaiEmbedResponse
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return nil, fmt.Errorf("decode response: %w", err)
		}
		if len(result.Data) == 0 || len(result.Data[0].Embedding) == 0 {
			return nil, fmt.Errorf("empty embedding returned")
		}
		return result.Data[0].Embedding, nil
	default:
		var result ollamaEmbedResponse
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return nil, fmt.Errorf("decode response: %w", err)
		}
		if len(result.Embeddings) == 0 || len(result.Embeddings[0]) == 0 {
			return nil, fmt.Errorf("empty embedding returned")
		}
		return result.Embeddings[0], nil
	}
}
