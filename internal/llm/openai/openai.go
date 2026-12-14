// Package openai is a model client for servers with an OpenAI-compatible chat
// completions API: Ollama, vLLM, LM Studio, OpenRouter and OpenAI itself.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/CIC4DA/police/internal/llm"
)

// maxResponseSize caps how much of a response body Complete reads. A review
// reply is a few KB; a body this large means the server is misbehaving.
const maxResponseSize = 8 << 20 // 8 MiB

// Config says which server and model a Client talks to.
type Config struct {
	// BaseURL is the API's base URL, including its version path: for a local
	// Ollama, http://localhost:11434/v1. Requests go to BaseURL/chat/completions.
	BaseURL string

	// Model is the model's name at that server, such as qwen2.5-coder:7b.
	Model string

	// APIKey is sent as a bearer token when set. Local servers don't need one.
	APIKey string

	// HTTPClient sends the requests. Nil means http.DefaultClient; set it to
	// use a proxy or custom CA certificates.
	HTTPClient *http.Client
}

// Client calls one model at one server. It is safe for concurrent use.
type Client struct {
	endpoint   string // BaseURL + "/chat/completions"
	model      string
	apiKey     string
	httpClient *http.Client
}

// New checks cfg and returns a Client for it.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("openai: base URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("openai: base URL %q must start with http:// or https:// and name a host", cfg.BaseURL)
	}
	if cfg.Model == "" {
		// errors.New because there is nothing to format in or wrap here
		return nil, errors.New("openai: no model given")
	}

	c := &Client{
		endpoint:   u.JoinPath("chat/completions").String(),
		model:      cfg.Model,
		apiKey:     cfg.APIKey,
		httpClient: cfg.HTTPClient,
	}
	if c.httpClient == nil {
		c.httpClient = http.DefaultClient
	}
	return c, nil
}

// chatRequest is the JSON body of a chat completion request.
type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`

	// A pointer, so that nil is left out but a temperature of 0 is still sent.
	// With a plain float64, omitempty would drop 0 as well.
	Temperature    *float64        `json:"temperature,omitempty"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`

	// Always false: one JSON reply, not a stream of chunks.
	Stream bool `json:"stream"`
}

// chatMessage has the same fields as llm.Message, plus the JSON tags the API
// needs, so one converts to the other with chatMessage(m).
type chatMessage struct {
	Role    llm.Role `json:"role"`
	Content string   `json:"content"`
}

type responseFormat struct {
	Type string `json:"type"`
}

// chatResponse holds the parts of a chat completions reply that Police uses.
// encoding/json ignores the other fields.
type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// newChatRequest turns req into the JSON body for model.
func newChatRequest(model string, req llm.Request) chatRequest {
	cr := chatRequest{
		Model:       model,
		Messages:    make([]chatMessage, len(req.Messages)),
		Temperature: req.Temperature,
	}
	for i, m := range req.Messages {
		cr.Messages[i] = chatMessage(m) // allowed: same fields, and conversion ignores tags
	}
	if req.JSON {
		cr.ResponseFormat = &responseFormat{Type: "json_object"}
	}
	return cr
}

// Complete sends req to the model and returns its reply.
func (c *Client) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if len(req.Messages) == 0 {
		return llm.Response{}, errors.New("openai: request has no messages")
	}

	body, err := json.Marshal(newChatRequest(c.model, req))
	if err != nil {
		return llm.Response{}, fmt.Errorf("openai: encode request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return llm.Response{}, fmt.Errorf("openai: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return llm.Response{}, fmt.Errorf("openai: %w", err)
	}
	defer resp.Body.Close()

	// Read one byte past the limit, so a body of exactly the limit still fits
	// and anything longer is caught.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return llm.Response{}, fmt.Errorf("openai: read response: %w", err)
	}

	// Check the status before the size, so that an error status always comes
	// back as an *APIError, whatever its body.
	if resp.StatusCode != http.StatusOK {
		return llm.Response{}, newAPIError(resp, data)
	}
	if len(data) > maxResponseSize {
		return llm.Response{}, fmt.Errorf("openai: response is over %d bytes", maxResponseSize)
	}

	var cr chatResponse
	if err := json.Unmarshal(data, &cr); err != nil {
		return llm.Response{}, fmt.Errorf("openai: decode response: %w (body: %q)", err, snippet(data))
	}
	if len(cr.Choices) == 0 {
		// Quote the body: a server that puts an error in a 200 reply
		// ({"error":{...}}) ends up here, and its message is in the body.
		return llm.Response{}, fmt.Errorf("openai: response has no choices (body: %q)", snippet(data))
	}

	choice := cr.Choices[0]
	return llm.Response{
		Text:             choice.Message.Content,
		FinishReason:     choice.FinishReason,
		PromptTokens:     cr.Usage.PromptTokens,
		CompletionTokens: cr.Usage.CompletionTokens,
	}, nil
}
