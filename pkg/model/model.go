package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// LLM defines the interface for any local language model backend.
// Implementations can be MLX, Ollama, or any OpenAI-compatible API.
type LLM interface {
	// Chat sends a conversation and returns the assistant's reply.
	Chat(messages []Message, opts *ChatOptions) (string, error)

	// Available checks if the backend is reachable and ready.
	Available() bool

	// ModelName returns the current model identifier.
	ModelName() string

	// Backend returns the backend type (e.g., "mlx", "ollama", "openai-compatible").
	Backend() string
}

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ChatOptions struct {
	MaxTokens   int     `json:"max_tokens,omitempty"`
	Temperature float64 `json:"temperature,omitempty"`
}

// --- OpenAI-Compatible Client (works with MLX, Ollama, LM Studio, vLLM, etc.) ---

type OpenAIClient struct {
	endpoint string
	model    string
	backend  string
	apiKey   string // empty for unauthenticated local servers (LM Studio, Ollama, ...)
	client   *http.Client
	// dialTimeout is what newOpenAITransport was built with, kept so
	// tests can check the default without dialing anything.
	dialTimeout time.Duration
}

type OpenAIClientConfig struct {
	Endpoint string // e.g., "http://localhost:8080"
	Model    string // e.g., "mlx-community/Qwen2.5-3B-Instruct-4bit"
	Backend  string // e.g., "mlx", "ollama", "lm-studio"
	// APIKey is optional and sent as "Authorization: Bearer <key>" when
	// set. Local backends (LM Studio, Ollama, vLLM on a private network)
	// typically don't need one; a real cloud OpenAI-compatible endpoint
	// (OpenAI itself, a LiteLLM proxy, Gemini's OpenAI-compatibility
	// layer at generativelanguage.googleapis.com/v1beta/openai) does.
	APIKey string
	// Timeout bounds a whole request, reply included (a local reasoning
	// model can legitimately take minutes).
	Timeout time.Duration
	// DialTimeout bounds only the TCP connect; 0 means
	// DefaultOpenAIDialTimeout. It's what makes a powered-off local model
	// host fail in seconds — and the summarizer move on to a fallback or
	// the cloud — instead of waiting out the whole Timeout.
	DialTimeout time.Duration
}

// DefaultOpenAIDialTimeout is OpenAIClientConfig.DialTimeout's default.
// Connecting to a server on the local network takes milliseconds; five
// seconds is generous for a slow ARP/SYN retry without holding an alert
// for the full request timeout when the host is simply gone.
const DefaultOpenAIDialTimeout = 5 * time.Second

// newOpenAITransport is http.DefaultTransport (so proxy-from-environment,
// TLS handshake timeout, HTTP/2 and idle-connection settings stay as they
// were) with the connect step bounded by dialTimeout.
func newOpenAITransport(dialTimeout time.Duration) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext
	return t
}

func NewOpenAIClient(cfg OpenAIClientConfig) *OpenAIClient {
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	dialTimeout := cfg.DialTimeout
	if dialTimeout == 0 {
		dialTimeout = DefaultOpenAIDialTimeout
	}

	backend := cfg.Backend
	if backend == "" {
		backend = "openai-compatible"
	}

	return &OpenAIClient{
		endpoint: cfg.Endpoint,
		model:    cfg.Model,
		backend:  backend,
		apiKey:   cfg.APIKey,
		client:   &http.Client{Timeout: timeout, Transport: newOpenAITransport(dialTimeout)},

		dialTimeout: dialTimeout,
	}
}

// newRequest builds an HTTP request against this client's endpoint,
// attaching the Authorization header when apiKey is set. Both Chat and
// Available need this, so it's shared rather than duplicated.
func (c *OpenAIClient) newRequest(method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequest(method, c.endpoint+path, body)
	if err != nil {
		return nil, err
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (c *OpenAIClient) Chat(messages []Message, opts *ChatOptions) (string, error) {
	maxTokens := 1024
	temperature := 0.1
	if opts != nil {
		if opts.MaxTokens > 0 {
			maxTokens = opts.MaxTokens
		}
		if opts.Temperature > 0 {
			temperature = opts.Temperature
		}
	}

	reqBody := openAIRequest{
		Model:       c.model,
		Messages:    messages,
		MaxTokens:   maxTokens,
		Temperature: temperature,
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("marshal request: %w", err)
	}

	req, err := c.newRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build request to %s: %w", c.backend, err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("request to %s failed: %w", c.backend, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		respBody, _ := io.ReadAll(resp.Body)
		return "", &HTTPStatusError{Backend: c.backend, StatusCode: resp.StatusCode, Body: string(respBody)}
	}

	var result openAIResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	if len(result.Choices) == 0 {
		return "", fmt.Errorf("%s returned no choices", c.backend)
	}

	return result.Choices[0].Message.Content, nil
}

// Available reports whether Probe succeeds, with no deadline beyond the
// client's own Timeout. Callers that need a short bound (the summarizer's
// pre-chat health check) use Probe with a context instead.
func (c *OpenAIClient) Available() bool {
	return c.Probe(context.Background()) == nil
}

// probeBodyLimit caps how much of a /v1/models reply Probe reads: enough
// to drain a normal model list so the connection can be reused, and to
// quote an error body, without letting a misbehaving server stream
// forever into a health check.
const probeBodyLimit = 64 << 10

// Probe does GET /v1/models, bounded by ctx as well as the client's
// Timeout, and returns nil on any 2xx. A non-2xx answer comes back as an
// *HTTPStatusError (the same type Chat uses, so callers can tell 5xx/429
// from a 404 on a server that simply doesn't implement the endpoint); a
// dial failure, reset or ctx deadline comes back as the transport error.
//
// It exists for the case a connect timeout can't catch: a host that is
// asleep or wedged still accepts the TCP connection but never sends a
// response header, so a chat call would sit there for the whole Timeout.
func (c *OpenAIClient) Probe(ctx context.Context) error {
	req, err := c.newRequest(http.MethodGet, "/v1/models", nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("probe %s: %w", c.backend, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, probeBodyLimit))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &HTTPStatusError{Backend: c.backend, StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	return nil
}

func (c *OpenAIClient) ModelName() string {
	return c.model
}

func (c *OpenAIClient) Backend() string {
	return c.backend
}

// HTTPStatusError is returned by OpenAIClient.Chat when the server
// answers with a non-200 status. Its text is exactly what Chat returned
// before this type existed ("<backend> returned <code>: <body>"), so log
// lines don't change; callers that need to tell "server is down/overloaded"
// (5xx, 429) apart from "our request or credentials are wrong" (other
// 4xx) can errors.As it and look at StatusCode.
type HTTPStatusError struct {
	Backend    string
	StatusCode int
	Body       string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("%s returned %d: %s", e.Backend, e.StatusCode, e.Body)
}

// --- Request/Response types ---

type openAIRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	MaxTokens   int       `json:"max_tokens"`
	Temperature float64   `json:"temperature"`
}

type openAIResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

// --- Anthropic Client (cloud escalation target) ---

// AnthropicClient speaks the Anthropic Messages API. It exists so the
// triage path (see pkg/aiops) can escalate a hard-to-diagnose alert from
// the local model to a stronger cloud model without the caller needing to
// know which one it's talking to — both satisfy the same LLM interface.
type AnthropicClient struct {
	endpoint string
	apiKey   string
	model    string
	client   *http.Client
	// noTemperature latches once the model rejects the temperature
	// parameter (newer Claude models do), so later calls skip it instead
	// of paying for a failed request first. See rejectsTemperature.
	noTemperature atomic.Bool
}

type AnthropicClientConfig struct {
	Endpoint string // defaults to "https://api.anthropic.com" if empty
	APIKey   string
	Model    string // e.g. "claude-haiku-4-5"
	Timeout  time.Duration
}

const anthropicAPIVersion = "2023-06-01"

func NewAnthropicClient(cfg AnthropicClientConfig) *AnthropicClient {
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	endpoint := cfg.Endpoint
	if endpoint == "" {
		endpoint = "https://api.anthropic.com"
	}
	return &AnthropicClient{
		endpoint: endpoint,
		apiKey:   cfg.APIKey,
		model:    cfg.Model,
		client:   &http.Client{Timeout: timeout},
	}
}

// splitSystemMessage pulls any role="system" messages out of a
// conversation and concatenates them into a single string, returning the
// remaining messages unchanged. It exists because several cloud providers
// (Anthropic, and Anthropic-family models served through other clouds
// like Bedrock) take the system prompt as a separate top-level request
// field rather than a message with role "system" — Gemini has the same
// shape but with a structured (not plain-string) system field, so it
// doesn't share this helper.
func splitSystemMessage(messages []Message) (system string, rest []Message) {
	rest = make([]Message, 0, len(messages))
	for _, m := range messages {
		if m.Role == "system" {
			// Only one system prompt is meaningful downstream; later ones
			// (there shouldn't be more than one in practice) get appended
			// rather than silently dropped.
			if system == "" {
				system = m.Content
			} else {
				system += "\n\n" + m.Content
			}
			continue
		}
		rest = append(rest, m)
	}
	return system, rest
}

// Chat maps the shared Message/ChatOptions shape onto Anthropic's Messages
// API. Anthropic takes the system prompt as a separate top-level field
// rather than a message with role "system", so any such messages are
// pulled out of the list rather than sent through as-is.
func (c *AnthropicClient) Chat(messages []Message, opts *ChatOptions) (string, error) {
	maxTokens := 1024
	temperature := 0.1
	if opts != nil {
		if opts.MaxTokens > 0 {
			maxTokens = opts.MaxTokens
		}
		if opts.Temperature > 0 {
			temperature = opts.Temperature
		}
	}

	system, chatMessages := splitSystemMessage(messages)

	text, status, respBody, err := c.send(system, chatMessages, maxTokens, temperature, !c.noTemperature.Load())
	if err == nil {
		return text, nil
	}
	if status == http.StatusBadRequest && !c.noTemperature.Load() && rejectsTemperature(respBody) {
		// Retry once without temperature and remember the model needs that.
		c.noTemperature.Store(true)
		text, _, _, err = c.send(system, chatMessages, maxTokens, temperature, false)
	}
	return text, err
}

// send performs one Messages API call. It returns the HTTP status and raw
// error body alongside the error so Chat can decide whether a retry
// without temperature is worthwhile.
func (c *AnthropicClient) send(system string, chatMessages []Message, maxTokens int, temperature float64, withTemperature bool) (string, int, []byte, error) {
	reqBody := anthropicRequest{
		Model:     c.model,
		System:    system,
		Messages:  chatMessages,
		MaxTokens: maxTokens,
	}
	if withTemperature {
		reqBody.Temperature = &temperature
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", 0, nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, c.endpoint+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return "", 0, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("anthropic-version", anthropicAPIVersion)

	resp, err := c.client.Do(req)
	if err != nil {
		return "", 0, nil, fmt.Errorf("request to anthropic failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		respBody, _ := io.ReadAll(resp.Body)
		return "", resp.StatusCode, respBody, fmt.Errorf("anthropic returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result anthropicResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", resp.StatusCode, nil, fmt.Errorf("decode response: %w", err)
	}

	for _, block := range result.Content {
		if block.Type == "text" && block.Text != "" {
			return block.Text, resp.StatusCode, nil, nil
		}
	}
	return "", resp.StatusCode, nil, fmt.Errorf("anthropic returned no text content block")
}

// rejectsTemperature reports whether an API error body says the model does
// not accept the temperature parameter. Newer Claude models answer a
// request carrying it with 400 invalid_request_error ("`temperature` is
// deprecated for this model"); matching on the parameter name rather than
// the exact wording keeps this working if the message text changes.
func rejectsTemperature(body []byte) bool {
	return strings.Contains(strings.ToLower(string(body)), "temperature")
}

// Available does a lightweight reachability check. Anthropic has no
// unauthenticated health endpoint, so this sends a minimal (1-token)
// real request — any response that isn't a network-level failure counts
// as "available", including an auth error, since that still confirms the
// endpoint itself is reachable and it's the caller's config that's wrong.
func (c *AnthropicClient) Available() bool {
	req, err := http.NewRequest(http.MethodPost, c.endpoint+"/v1/messages", bytes.NewReader([]byte(
		`{"model":"`+c.model+`","max_tokens":1,"messages":[{"role":"user","content":"ping"}]}`,
	)))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("anthropic-version", anthropicAPIVersion)

	resp, err := c.client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return true
}

func (c *AnthropicClient) ModelName() string {
	return c.model
}

func (c *AnthropicClient) Backend() string {
	return "anthropic"
}

type anthropicRequest struct {
	Model       string    `json:"model"`
	System      string    `json:"system,omitempty"`
	Messages    []Message `json:"messages"`
	MaxTokens   int       `json:"max_tokens"`
	Temperature *float64  `json:"temperature,omitempty"`
}

type anthropicResponse struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// --- Gemini Client (default cloud escalation target) ---

// GeminiClient speaks the Google Gemini generateContent API. It's the
// default cloud escalation target — chosen over Anthropic because a
// home-lab operator often already has a Gemini API key for other tools,
// and reusing it reduces how many separate API keys/billing accounts
// they have to manage for one small service.
type GeminiClient struct {
	endpoint string
	apiKey   string
	model    string
	client   *http.Client
}

type GeminiClientConfig struct {
	Endpoint string // defaults to "https://generativelanguage.googleapis.com" if empty
	APIKey   string
	Model    string // e.g. "gemini-2.5-flash"
	Timeout  time.Duration
}

func NewGeminiClient(cfg GeminiClientConfig) *GeminiClient {
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	endpoint := cfg.Endpoint
	if endpoint == "" {
		endpoint = "https://generativelanguage.googleapis.com"
	}
	return &GeminiClient{
		endpoint: endpoint,
		apiKey:   cfg.APIKey,
		model:    cfg.Model,
		client:   &http.Client{Timeout: timeout},
	}
}

// Chat maps the shared Message/ChatOptions shape onto Gemini's
// generateContent request. Like Anthropic, Gemini takes the system
// prompt as a separate top-level field (systemInstruction) rather than a
// message in the conversation list, and uses "model" rather than
// "assistant" as the role for the model's own turns — this codebase
// never sends an assistant-role message back in, but the mapping is
// still correct if that ever changes.
func (c *GeminiClient) Chat(messages []Message, opts *ChatOptions) (string, error) {
	maxTokens := 1024
	temperature := 0.1
	if opts != nil {
		if opts.MaxTokens > 0 {
			maxTokens = opts.MaxTokens
		}
		if opts.Temperature > 0 {
			temperature = opts.Temperature
		}
	}

	system, contents := toGeminiContents(messages)

	reqBody := geminiRequest{
		Contents:          contents,
		SystemInstruction: system,
		GenerationConfig: geminiGenerationConfig{
			MaxOutputTokens: maxTokens,
			Temperature:     temperature,
		},
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("marshal request: %w", err)
	}

	url := fmt.Sprintf("%s/v1beta/models/%s:generateContent", c.endpoint, c.model)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("request to gemini failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		respBody, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("gemini returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result geminiResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	if len(result.Candidates) == 0 || len(result.Candidates[0].Content.Parts) == 0 {
		return "", fmt.Errorf("gemini returned no content")
	}
	var text string
	for _, p := range result.Candidates[0].Content.Parts {
		text += p.Text
	}
	if text == "" {
		return "", fmt.Errorf("gemini returned no text content")
	}
	return text, nil
}

// Available lists models with the configured key — a cheap, free call
// (unlike a real generateContent request) that still confirms both the
// endpoint and the key are working.
func (c *GeminiClient) Available() bool {
	req, err := http.NewRequest(http.MethodGet, c.endpoint+"/v1beta/models", nil)
	if err != nil {
		return false
	}
	req.Header.Set("x-goog-api-key", c.apiKey)

	resp, err := c.client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode == 200
}

func (c *GeminiClient) ModelName() string {
	return c.model
}

func (c *GeminiClient) Backend() string {
	return "gemini"
}

// toGeminiContents splits a conversation into Gemini's separate
// systemInstruction and contents list, renaming "assistant" to "model".
// Shared by GeminiClient (API key, generativelanguage.googleapis.com) and
// VertexAIClient (ADC, aiplatform.googleapis.com), which speak the same
// generateContent request shape.
func toGeminiContents(messages []Message) (system *geminiContent, contents []geminiContent) {
	contents = make([]geminiContent, 0, len(messages))
	for _, m := range messages {
		if m.Role == "system" {
			if system == nil {
				system = &geminiContent{Parts: []geminiPart{{Text: m.Content}}}
			} else {
				system.Parts = append(system.Parts, geminiPart{Text: "\n\n" + m.Content})
			}
			continue
		}
		role := m.Role
		if role == "assistant" {
			role = "model"
		}
		contents = append(contents, geminiContent{Role: role, Parts: []geminiPart{{Text: m.Content}}})
	}
	return system, contents
}

type geminiPart struct {
	Text string `json:"text"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiGenerationConfig struct {
	MaxOutputTokens int     `json:"maxOutputTokens,omitempty"`
	Temperature     float64 `json:"temperature,omitempty"`
}

type geminiRequest struct {
	Contents          []geminiContent        `json:"contents"`
	SystemInstruction *geminiContent         `json:"systemInstruction,omitempty"`
	GenerationConfig  geminiGenerationConfig `json:"generationConfig"`
}

type geminiResponse struct {
	Candidates []struct {
		Content geminiContent `json:"content"`
	} `json:"candidates"`
}

// sleepCtx waits for d or until ctx is done, whichever comes first, and
// returns ctx.Err() in the second case. Unlike a select on time.After, the
// timer is stopped as soon as ctx wins instead of lingering until d has
// passed.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
