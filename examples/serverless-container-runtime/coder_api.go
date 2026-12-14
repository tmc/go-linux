package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	llama "github.com/goccy/go-llama"
)

// Coder generates app source code from a multi-turn conversation.
// Both the local go-llama *coder and *APICoder satisfy Coder.
type Coder interface {
	loaded() bool
	load() error
	unload() error
	write(ctx context.Context, conversation []llama.Message, seed uint32, onPiece func(string)) (string, error)
}

var (
	_ Coder = (*coder)(nil)
	_ Coder = (*APICoder)(nil)
)

const (
	defaultAPITimeout    = 5 * time.Minute
	maxAPIResponseBytes  = 4 << 20 // 4 MiB
	maxAPIErrorBodyBytes = 512
)

// APICoderConfig configures an OpenAI-compatible /chat/completions backend.
type APICoderConfig struct {
	// BaseURL is the API base URL, such as "https://api.openai.com/v1" or
	// "http://localhost:11434/v1". If it does not already end in
	// "/chat/completions", that path is appended.
	BaseURL string

	// Model is the model identifier sent in the request payload
	// (for example "gpt-4o-mini", "gemini-2.5-flash", or "qwen2.5-coder:7b").
	Model string

	// APIKey is an optional Bearer token sent in the Authorization header.
	// When empty, no Authorization header is sent.
	APIKey string

	// HTTPClient is the HTTP client used for API requests.
	// If nil, a client with a 5-minute timeout is used.
	HTTPClient *http.Client
}

// ResolveAPICoderConfig builds an APICoderConfig from CLI flag values with
// environment variable fallbacks:
//   - BaseURL: baseURL, else LLM_BASE_URL, else OPENAI_BASE_URL
//   - Model:   model, else LLM_MODEL, else OPENAI_MODEL
//   - APIKey:  apiKey, else LLM_API_KEY, else OPENAI_API_KEY
//
// It returns ok=false when no BaseURL is configured, signaling that the
// caller should fall back to the local go-llama coder.
func ResolveAPICoderConfig(baseURL, model, apiKey string) (cfg APICoderConfig, ok bool) {
	baseURL = firstNonEmpty(baseURL, os.Getenv("LLM_BASE_URL"), os.Getenv("OPENAI_BASE_URL"))
	if baseURL == "" {
		return APICoderConfig{}, false
	}
	return APICoderConfig{
		BaseURL: baseURL,
		Model:   firstNonEmpty(model, os.Getenv("LLM_MODEL"), os.Getenv("OPENAI_MODEL")),
		APIKey:  firstNonEmpty(apiKey, os.Getenv("LLM_API_KEY"), os.Getenv("OPENAI_API_KEY")),
	}, true
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// APIError is returned when the LLM API responds with a non-2xx HTTP status.
type APIError struct {
	StatusCode int
	Message    string
	Body       string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("api coder: http %d: %s", e.StatusCode, e.Message)
	}
	if e.Body != "" {
		return fmt.Sprintf("api coder: http %d: %s", e.StatusCode, e.Body)
	}
	return fmt.Sprintf("api coder: http %d", e.StatusCode)
}

// APICoder writes app programs using an OpenAI-compatible HTTP
// /chat/completions endpoint (OpenAI, Gemini OpenAI-compat, Anthropic
// proxies, local Ollama, vLLM, etc.).
type APICoder struct {
	endpoint string
	model    string
	apiKey   string
	client   *http.Client
}

// NewAPICoder constructs an APICoder from cfg.
func NewAPICoder(cfg APICoderConfig) (*APICoder, error) {
	rawURL := strings.TrimSpace(cfg.BaseURL)
	if rawURL == "" {
		return nil, errors.New("api coder: base URL is required")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("api coder: parse base URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("api coder: base URL must be http or https with a host: %q", rawURL)
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, errors.New("api coder: model is required")
	}
	path := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(path, "/chat/completions") {
		path += "/chat/completions"
	}
	u.Path = path
	endpoint := u.String()
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultAPITimeout}
	}
	return &APICoder{
		endpoint: endpoint,
		model:    model,
		apiKey:   strings.TrimSpace(cfg.APIKey),
		client:   client,
	}, nil
}

// loaded reports true because an API backend holds no local model weights.
func (c *APICoder) loaded() bool { return true }

// load is a no-op for an API backend.
func (c *APICoder) load() error { return nil }

// unload is a no-op for an API backend.
func (c *APICoder) unload() error { return nil }

type apiChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type apiChatRequest struct {
	Model       string           `json:"model"`
	Messages    []apiChatMessage `json:"messages"`
	Temperature float64          `json:"temperature"`
	TopP        float64          `json:"top_p,omitempty"`
	MaxTokens   int              `json:"max_tokens,omitempty"`
	Seed        *uint32          `json:"seed,omitempty"`
}

type apiErrorEnvelope struct {
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

type apiChatResponse struct {
	Choices []struct {
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

// write sends systemPrompt followed by conversation to the configured
// /chat/completions endpoint and extracts the fenced code block from the
// reply. Any build-failure diagnostics appended to conversation by the
// builder are forwarded verbatim as subsequent user/assistant turns.
func (c *APICoder) write(ctx context.Context, conversation []llama.Message, seed uint32, onPiece func(string)) (string, error) {
	messages := make([]apiChatMessage, 0, 1+len(conversation))
	messages = append(messages, apiChatMessage{Role: "system", Content: systemPrompt})
	for _, m := range conversation {
		messages = append(messages, apiChatMessage{Role: m.Role, Content: m.Content})
	}

	reqBody := apiChatRequest{
		Model:       c.model,
		Messages:    messages,
		Temperature: 0.2,
		TopP:        0.9,
		MaxTokens:   3000,
	}
	if seed != 0 {
		reqBody.Seed = &seed
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("api coder: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("api coder: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return "", c.redactError("api coder: request failed", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("api coder: read response: %w", err)
	}
	if len(body) > maxAPIResponseBytes {
		return "", fmt.Errorf("api coder: response exceeded %d bytes", maxAPIResponseBytes)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", c.parseAPIError(resp.StatusCode, body)
	}

	var parsed apiChatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("api coder: decode response: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return "", &APIError{StatusCode: resp.StatusCode, Message: c.redact(parsed.Error.Message)}
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("api coder: response contained no choices")
	}

	choice := parsed.Choices[0]
	content := choice.Message.Content
	if strings.TrimSpace(content) == "" {
		return "", errors.New("api coder: response contained empty content")
	}
	if onPiece != nil {
		onPiece(content)
	}

	program, ok := codeBlock(content)
	if !ok {
		return "", fmt.Errorf("api coder: the model wrote no code block (finish_reason=%q)", choice.FinishReason)
	}
	return program, nil
}

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

func (c *APICoder) redact(s string) string {
	if c.apiKey == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, c.apiKey, "[REDACTED]")
}

func (c *APICoder) redactError(prefix string, err error) error {
	if c.apiKey != "" && strings.Contains(err.Error(), c.apiKey) {
		return &redactedError{
			msg:   prefix + ": " + c.redact(err.Error()),
			cause: err,
		}
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

func (c *APICoder) parseAPIError(status int, body []byte) *APIError {
	apiErr := &APIError{StatusCode: status}
	var env apiErrorEnvelope
	if json.Unmarshal(body, &env) == nil && env.Error != nil && strings.TrimSpace(env.Error.Message) != "" {
		apiErr.Message = c.redact(strings.TrimSpace(env.Error.Message))
	}
	trimmed := c.redact(strings.TrimSpace(string(body)))
	if len(trimmed) > maxAPIErrorBodyBytes {
		trimmed = trimmed[:maxAPIErrorBodyBytes] + "..."
	}
	apiErr.Body = trimmed
	return apiErr
}
