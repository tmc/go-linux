package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	llama "github.com/goccy/go-llama"
)

func TestCoderAPINewValidation(t *testing.T) {
	tests := []struct {
		name         string
		cfg          APICoderConfig
		wantEndpoint string
		wantErr      string
	}{
		{
			name:    "empty base url",
			cfg:     APICoderConfig{Model: "gpt-4o-mini"},
			wantErr: "base URL is required",
		},
		{
			name:    "invalid scheme",
			cfg:     APICoderConfig{BaseURL: "ftp://example.com/v1", Model: "gpt-4o-mini"},
			wantErr: "http or https",
		},
		{
			name:    "missing host",
			cfg:     APICoderConfig{BaseURL: "https:///v1", Model: "gpt-4o-mini"},
			wantErr: "http or https",
		},
		{
			name:    "empty model",
			cfg:     APICoderConfig{BaseURL: "https://api.openai.com/v1"},
			wantErr: "model is required",
		},
		{
			name:         "base url without trailing slash",
			cfg:          APICoderConfig{BaseURL: "http://localhost:11434/v1", Model: "qwen2.5-coder:7b"},
			wantEndpoint: "http://localhost:11434/v1/chat/completions",
		},
		{
			name:         "base url with trailing slash",
			cfg:          APICoderConfig{BaseURL: "https://api.openai.com/v1/", Model: "gpt-4o-mini"},
			wantEndpoint: "https://api.openai.com/v1/chat/completions",
		},
		{
			name:         "explicit chat completions endpoint preserved",
			cfg:          APICoderConfig{BaseURL: "https://proxy.example.com/v1/chat/completions", Model: "claude-sonnet"},
			wantEndpoint: "https://proxy.example.com/v1/chat/completions",
		},
		{
			name:         "base url with query string joins on path",
			cfg:          APICoderConfig{BaseURL: "https://example.openai.azure.com/openai/deployments/gpt4?api-version=2024-06-01", Model: "gpt-4o-mini"},
			wantEndpoint: "https://example.openai.azure.com/openai/deployments/gpt4/chat/completions?api-version=2024-06-01",
		},
		{
			name:         "chat completions url with query string preserved",
			cfg:          APICoderConfig{BaseURL: "https://example.openai.azure.com/openai/deployments/gpt4/chat/completions?api-version=2024-06-01", Model: "gpt-4o-mini"},
			wantEndpoint: "https://example.openai.azure.com/openai/deployments/gpt4/chat/completions?api-version=2024-06-01",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewAPICoder(tc.cfg)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("NewAPICoder() succeeded; want error containing %q", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("NewAPICoder() error = %q; want substring %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewAPICoder() unexpected error: %v", err)
			}
			if c.endpoint != tc.wantEndpoint {
				t.Errorf("endpoint = %q; want %q", c.endpoint, tc.wantEndpoint)
			}
			if !c.loaded() {
				t.Error("loaded() = false; want true")
			}
			if err := c.load(); err != nil {
				t.Errorf("load() = %v; want nil", err)
			}
			if err := c.unload(); err != nil {
				t.Errorf("unload() = %v; want nil", err)
			}
		})
	}
}

func TestCoderAPIResolveConfig(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string
		flagURL   string
		flagModel string
		flagKey   string
		wantOK    bool
		wantCfg   APICoderConfig
	}{
		{
			name:   "unset falls back to local go-llama",
			wantOK: false,
		},
		{
			name: "openai env fallback",
			env: map[string]string{
				"OPENAI_BASE_URL": "https://api.openai.com/v1",
				"OPENAI_MODEL":    "gpt-4o-mini",
				"OPENAI_API_KEY":  "sk-openai",
			},
			wantOK: true,
			wantCfg: APICoderConfig{
				BaseURL: "https://api.openai.com/v1",
				Model:   "gpt-4o-mini",
				APIKey:  "sk-openai",
			},
		},
		{
			name: "llm env takes precedence over openai env",
			env: map[string]string{
				"LLM_BASE_URL":    "http://localhost:11434/v1",
				"OPENAI_BASE_URL": "https://api.openai.com/v1",
				"LLM_MODEL":       "qwen2.5-coder:7b",
				"OPENAI_MODEL":    "gpt-4o-mini",
				"LLM_API_KEY":     "llm-key",
				"OPENAI_API_KEY":  "sk-openai",
			},
			wantOK: true,
			wantCfg: APICoderConfig{
				BaseURL: "http://localhost:11434/v1",
				Model:   "qwen2.5-coder:7b",
				APIKey:  "llm-key",
			},
		},
		{
			name: "flags override env",
			env: map[string]string{
				"LLM_BASE_URL":   "http://localhost:11434/v1",
				"LLM_MODEL":      "qwen2.5-coder:7b",
				"LLM_API_KEY":    "llm-key",
				"OPENAI_API_KEY": "sk-openai",
			},
			flagURL:   "https://generativelanguage.googleapis.com/v1beta/openai",
			flagModel: "gemini-2.5-flash",
			flagKey:   "flag-key",
			wantOK:    true,
			wantCfg: APICoderConfig{
				BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai",
				Model:   "gemini-2.5-flash",
				APIKey:  "flag-key",
			},
		},
	}

	envKeys := []string{
		"LLM_BASE_URL", "OPENAI_BASE_URL",
		"LLM_MODEL", "OPENAI_MODEL",
		"LLM_API_KEY", "OPENAI_API_KEY",
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range envKeys {
				t.Setenv(k, tc.env[k])
			}
			got, ok := ResolveAPICoderConfig(tc.flagURL, tc.flagModel, tc.flagKey)
			if ok != tc.wantOK {
				t.Fatalf("ResolveAPICoderConfig() ok = %v; want %v", ok, tc.wantOK)
			}
			if got != tc.wantCfg {
				t.Errorf("ResolveAPICoderConfig() = %+v; want %+v", got, tc.wantCfg)
			}
		})
	}
}

func TestCoderAPIGenerationAndCodeFence(t *testing.T) {
	tests := []struct {
		name         string
		replyContent string
		finishReason string
		wantProgram  string
		wantErr      string
	}{
		{
			name:         "jsx code fence",
			replyContent: "```jsx\nexport default async function Page() { return <main>Hi</main>; }\n```",
			finishReason: "stop",
			wantProgram:  "export default async function Page() { return <main>Hi</main>; }\n",
		},
		{
			name:         "prose around javascript fence",
			replyContent: "Here is your app:\n\n```javascript\nexport default async function Page() {\n  return <h1>Todos</h1>;\n}\n```\n\nEnjoy!",
			finishReason: "stop",
			wantProgram:  "export default async function Page() {\n  return <h1>Todos</h1>;\n}\n",
		},
		{
			name:         "bare triple backtick fence",
			replyContent: "```\nexport default async function Page() { return <p>OK</p>; }\n```",
			finishReason: "stop",
			wantProgram:  "export default async function Page() { return <p>OK</p>; }\n",
		},
		{
			name:         "multiple fences uses first block",
			replyContent: "```jsx\nconst a = 1;\n```\n```jsx\nconst b = 2;\n```",
			finishReason: "stop",
			wantProgram:  "const a = 1;\n",
		},
		{
			name:         "no code fence returns error",
			replyContent: "export default async function Page() { return <p>No fence</p>; }",
			finishReason: "stop",
			wantErr:      "no code block",
		},
		{
			name:         "unclosed code fence returns error",
			replyContent: "```jsx\nexport default async function Page() {",
			finishReason: "length",
			wantErr:      "no code block",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotReq apiChatRequest
			var gotPath string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
					t.Errorf("decode request: %v", err)
					http.Error(w, "bad json", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{
						{
							"message": map[string]any{
								"role":    "assistant",
								"content": tc.replyContent,
							},
							"finish_reason": tc.finishReason,
						},
					},
				})
			}))
			defer srv.Close()

			c, err := NewAPICoder(APICoderConfig{
				BaseURL:    srv.URL + "/v1",
				Model:      "test-model",
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewAPICoder: %v", err)
			}

			var streamed strings.Builder
			got, err := c.write(context.Background(), []llama.Message{
				{Role: "user", Content: "Build this app: todo list"},
			}, 7, func(piece string) {
				streamed.WriteString(piece)
			})

			if gotPath != "/v1/chat/completions" {
				t.Errorf("request path = %q; want /v1/chat/completions", gotPath)
			}
			if gotReq.Model != "test-model" {
				t.Errorf("request model = %q; want test-model", gotReq.Model)
			}
			if gotReq.Seed == nil || *gotReq.Seed != 7 {
				t.Errorf("request seed = %v; want 7", gotReq.Seed)
			}
			if len(gotReq.Messages) != 2 {
				t.Fatalf("len(messages) = %d; want 2", len(gotReq.Messages))
			}
			if gotReq.Messages[0].Role != "system" || gotReq.Messages[0].Content != systemPrompt {
				t.Errorf("messages[0] role=%q does not match systemPrompt", gotReq.Messages[0].Role)
			}
			if gotReq.Messages[1].Role != "user" || gotReq.Messages[1].Content != "Build this app: todo list" {
				t.Errorf("messages[1] = %+v; unexpected", gotReq.Messages[1])
			}
			if streamed.String() != tc.replyContent {
				t.Errorf("onPiece received %q; want %q", streamed.String(), tc.replyContent)
			}

			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("write() succeeded with %q; want error containing %q", got, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("write() error = %q; want substring %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("write() unexpected error: %v", err)
			}
			if got != tc.wantProgram {
				t.Errorf("write() = %q; want %q", got, tc.wantProgram)
			}
		})
	}
}

func TestCoderAPIRetryWithBuildErrorFeedback(t *testing.T) {
	var attempt int32
	var secondReq apiChatRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempt, 1)
		var req apiChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"role":    "assistant",
							"content": "```jsx\nexport default async function Page() { return missingVar; }\n```",
						},
						"finish_reason": "stop",
					},
				},
			})
			return
		}
		secondReq = req
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"role":    "assistant",
						"content": "```jsx\nexport default async function Page() { return <main>Fixed</main>; }\n```",
					},
					"finish_reason": "stop",
				},
			},
		})
	}))
	defer srv.Close()

	c, err := NewAPICoder(APICoderConfig{
		BaseURL:    srv.URL + "/v1",
		Model:      "gpt-4o-mini",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAPICoder: %v", err)
	}

	first := []llama.Message{{Role: "user", Content: "Build this app: notes"}}
	page1, err := c.write(context.Background(), first, 1, nil)
	if err != nil {
		t.Fatalf("attempt 1 failed: %v", err)
	}
	if !strings.Contains(page1, "missingVar") {
		t.Fatalf("attempt 1 page = %q; want missingVar", page1)
	}

	buildDiagnostic := "ReferenceError: missingVar is not defined"
	retryConv := append(append([]llama.Message(nil), first...),
		llama.Message{Role: "assistant", Content: "```jsx\n" + page1 + "```"},
		llama.Message{Role: "user", Content: "The app failed: " + buildDiagnostic + "\nFix app/page.jsx. Reply with the whole corrected file in one ```jsx block."},
	)
	page2, err := c.write(context.Background(), retryConv, 2, nil)
	if err != nil {
		t.Fatalf("attempt 2 failed: %v", err)
	}
	if !strings.Contains(page2, "Fixed") {
		t.Fatalf("attempt 2 page = %q; want Fixed", page2)
	}

	// Verify the second request carried system + initial user + failed assistant + diagnostic user.
	if len(secondReq.Messages) != 4 {
		t.Fatalf("retry len(messages) = %d; want 4", len(secondReq.Messages))
	}
	if secondReq.Messages[2].Role != "assistant" || !strings.Contains(secondReq.Messages[2].Content, "missingVar") {
		t.Errorf("messages[2] = %+v; want failed assistant code", secondReq.Messages[2])
	}
	if secondReq.Messages[3].Role != "user" || !strings.Contains(secondReq.Messages[3].Content, buildDiagnostic) {
		t.Errorf("messages[3] = %+v; want build diagnostic", secondReq.Messages[3])
	}
	if secondReq.Seed == nil || *secondReq.Seed != 2 {
		t.Errorf("retry seed = %v; want 2", secondReq.Seed)
	}
}

func TestCoderAPIAuthHeader(t *testing.T) {
	tests := []struct {
		name     string
		apiKey   string
		wantAuth string
	}{
		{
			name:     "bearer token sent when configured",
			apiKey:   "sk-test-secret-123",
			wantAuth: "Bearer sk-test-secret-123",
		},
		{
			name:     "no authorization header when key empty",
			apiKey:   "",
			wantAuth: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{
						{
							"message": map[string]any{
								"role":    "assistant",
								"content": "```jsx\nexport default async function Page() { return null; }\n```",
							},
						},
					},
				})
			}))
			defer srv.Close()

			c, err := NewAPICoder(APICoderConfig{
				BaseURL:    srv.URL + "/v1",
				Model:      "test-model",
				APIKey:     tc.apiKey,
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewAPICoder: %v", err)
			}
			if _, err := c.write(context.Background(), []llama.Message{{Role: "user", Content: "hi"}}, 1, nil); err != nil {
				t.Fatalf("write: %v", err)
			}
			if gotAuth != tc.wantAuth {
				t.Errorf("Authorization header = %q; want %q", gotAuth, tc.wantAuth)
			}
		})
	}
}

func TestCoderAPIHTTPErrors(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		wantSubstr string
	}{
		{
			name:       "http 429 rate limit json envelope",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}`,
			wantSubstr: "rate limit exceeded",
		},
		{
			name:       "http 500 internal server error plain text",
			statusCode: http.StatusInternalServerError,
			body:       "upstream model crashed",
			wantSubstr: "upstream model crashed",
		},
		{
			name:       "http 502 bad gateway empty body",
			statusCode: http.StatusBadGateway,
			body:       "",
			wantSubstr: "http 502",
		},
		{
			name:       "http 200 with embedded error object",
			statusCode: http.StatusOK,
			body:       `{"error":{"message":"quota exhausted","type":"insufficient_quota"}}`,
			wantSubstr: "quota exhausted",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := NewAPICoder(APICoderConfig{
				BaseURL:    srv.URL + "/v1",
				Model:      "test-model",
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewAPICoder: %v", err)
			}

			_, err = c.write(context.Background(), []llama.Message{{Role: "user", Content: "hi"}}, 1, nil)
			if err == nil {
				t.Fatalf("write() succeeded; want error")
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error type = %T (%v); want *APIError", err, err)
			}
			if apiErr.StatusCode != tc.statusCode {
				t.Errorf("APIError.StatusCode = %d; want %d", apiErr.StatusCode, tc.statusCode)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("error = %q; want substring %q", err.Error(), tc.wantSubstr)
			}
		})
	}
}

func TestCoderAPIContextCancellation(t *testing.T) {
	t.Run("pre-canceled context", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("server should not be called with pre-canceled context")
		}))
		defer srv.Close()

		c, err := NewAPICoder(APICoderConfig{
			BaseURL:    srv.URL + "/v1",
			Model:      "test-model",
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("NewAPICoder: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err = c.write(ctx, []llama.Message{{Role: "user", Content: "hi"}}, 1, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("write() error = %v; want context.Canceled", err)
		}
	})

	t.Run("timeout while server blocks", func(t *testing.T) {
		unblock := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		defer func() {
			close(unblock)
			srv.Close()
		}()

		c, err := NewAPICoder(APICoderConfig{
			BaseURL:    srv.URL + "/v1",
			Model:      "test-model",
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("NewAPICoder: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		_, err = c.write(ctx, []llama.Message{{Role: "user", Content: "hi"}}, 1, nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("write() error = %v; want context.DeadlineExceeded", err)
		}
	})
}

func TestCoderAPIMalformedAndEmptyResponses(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr string
	}{
		{
			name:    "empty body",
			body:    "",
			wantErr: "decode response",
		},
		{
			name:    "malformed json",
			body:    `{"choices": [not valid json`,
			wantErr: "decode response",
		},
		{
			name:    "no choices",
			body:    `{"choices": []}`,
			wantErr: "no choices",
		},
		{
			name:    "empty message content",
			body:    `{"choices": [{"message": {"role": "assistant", "content": ""}}]}`,
			wantErr: "empty content",
		},
		{
			name:    "whitespace-only message content",
			body:    `{"choices": [{"message": {"role": "assistant", "content": "   \n\t  "}}]}`,
			wantErr: "empty content",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := NewAPICoder(APICoderConfig{
				BaseURL:    srv.URL + "/v1",
				Model:      "test-model",
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewAPICoder: %v", err)
			}

			_, err = c.write(context.Background(), []llama.Message{{Role: "user", Content: "hi"}}, 1, nil)
			if err == nil {
				t.Fatalf("write() succeeded; want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("write() error = %q; want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCoderAPIKeyRedaction(t *testing.T) {
	const secret = "sk-super-secret-token-987654"

	tests := []struct {
		name       string
		statusCode int
		body       string
	}{
		{
			name:       "http 401 json envelope echoing key",
			statusCode: http.StatusUnauthorized,
			body:       `{"error":{"message":"invalid api key: ` + secret + `","type":"invalid_request_error"}}`,
		},
		{
			name:       "http 403 plain text echoing key",
			statusCode: http.StatusForbidden,
			body:       "forbidden for token " + secret,
		},
		{
			name:       "http 200 embedded error echoing key",
			statusCode: http.StatusOK,
			body:       `{"error":{"message":"revoked key ` + secret + `"}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c, err := NewAPICoder(APICoderConfig{
				BaseURL:    srv.URL + "/v1",
				Model:      "test-model",
				APIKey:     secret,
				HTTPClient: srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewAPICoder: %v", err)
			}

			_, err = c.write(context.Background(), []llama.Message{{Role: "user", Content: "hi"}}, 1, nil)
			if err == nil {
				t.Fatal("write() succeeded; want error")
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error type = %T (%v); want *APIError", err, err)
			}
			for _, field := range []string{err.Error(), apiErr.Message, apiErr.Body} {
				if strings.Contains(field, secret) {
					t.Errorf("API key leaked in %q", field)
				}
			}
			if !strings.Contains(err.Error(), "[REDACTED]") {
				t.Errorf("error = %q; want [REDACTED]", err.Error())
			}
		})
	}

	t.Run("transport error redacts key and preserves cause", func(t *testing.T) {
		client := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return nil, errors.Join(errors.New("dial failed with "+secret), context.DeadlineExceeded)
			}),
		}
		c, err := NewAPICoder(APICoderConfig{
			BaseURL:    "https://api.example.com/v1",
			Model:      "test-model",
			APIKey:     secret,
			HTTPClient: client,
		})
		if err != nil {
			t.Fatalf("NewAPICoder: %v", err)
		}
		_, err = c.write(context.Background(), []llama.Message{{Role: "user", Content: "hi"}}, 1, nil)
		if err == nil {
			t.Fatal("write() succeeded; want error")
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("API key leaked in transport error: %q", err.Error())
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Errorf("transport error = %q; want [REDACTED]", err.Error())
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("errors.Is(err, context.DeadlineExceeded) = false; err=%v", err)
		}
	})
}

func TestCoderAPIOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.Repeat("x", maxAPIResponseBytes+1024)))
	}))
	defer srv.Close()

	c, err := NewAPICoder(APICoderConfig{
		BaseURL:    srv.URL + "/v1",
		Model:      "test-model",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAPICoder: %v", err)
	}
	_, err = c.write(context.Background(), []llama.Message{{Role: "user", Content: "hi"}}, 1, nil)
	if err == nil {
		t.Fatal("write() succeeded on oversized response; want error")
	}
	if !strings.Contains(err.Error(), "response exceeded") {
		t.Errorf("write() error = %q; want substring %q", err.Error(), "response exceeded")
	}
}

func TestCoderAPIBuilderFailFastOn4xx(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key: sk-bad-key"}}`))
	}))
	defer srv.Close()

	c, err := NewAPICoder(APICoderConfig{
		BaseURL:    srv.URL + "/v1",
		Model:      "test-model",
		APIKey:     "sk-bad-key",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAPICoder: %v", err)
	}

	b := newBuilder(c, time.Minute)
	s := &space{id: "test-4xx", request: "todo app"}
	err = b.build(context.Background(), buildJob{space: s})
	if err == nil {
		t.Fatal("build() succeeded on HTTP 401; want error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("API calls = %d; want 1 (fail fast on 401)", got)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Errorf("build() error = %T (%v); want *APIError with status 401", err, err)
	}
	if strings.Contains(err.Error(), "sk-bad-key") {
		t.Errorf("API key leaked in builder error: %q", err.Error())
	}
}
