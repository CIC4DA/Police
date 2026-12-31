// Package openai is a model client for servers with an OpenAI-compatible chat
// completions API: Ollama, vLLM, LM Studio, OpenRouter and OpenAI itself.
package openai

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/CIC4DA/police/internal/llm"
)

// maxResponseSize caps how much of a response body Complete reads. A review
// reply is a few KB; a body this large means the server is misbehaving.
const maxResponseSize = 8 << 20 // 8 MiB

// DefaultTimeout limits one attempt when Config.Timeout is 0. A 7B model on a
// CPU takes about 40 s per review, so it is minutes, not seconds.
const DefaultTimeout = 5 * time.Minute

const (
	maxAttempts    = 3
	firstRetryWait = time.Second
)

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

	// Timeout limits each attempt, from sending the request to reading the
	// whole reply. 0 means DefaultTimeout.
	Timeout time.Duration
}

// Client calls one model at one server. It is safe for concurrent use.
type Client struct {
	endpoint   string // BaseURL + "/chat/completions"
	host       string // the endpoint's host name, to keep it out of errors
	model      string
	apiKey     string
	httpClient *http.Client
	timeout    time.Duration // per attempt
	retryWait  time.Duration // before the first retry; doubled before the second
}

// New checks cfg and returns a Client for it.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil {
		// Not wrapped: url.Parse's error quotes the URL, password included.
		return nil, errors.New("openai: base URL is not a valid URL; want one such as http://localhost:11434/v1")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		// No part of the URL is shown: it may hold a password, or an API key
		// pasted into the wrong setting.
		return nil, errors.New("openai: base URL must start with http:// or https:// and name a host")
	}
	if cfg.Model == "" {
		// errors.New because there is nothing to format in or wrap here
		return nil, errors.New("openai: no model given")
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("openai: timeout %v is negative", cfg.Timeout)
	}

	c := &Client{
		endpoint:   u.JoinPath("chat/completions").String(),
		host:       u.Hostname(),
		model:      cfg.Model,
		apiKey:     cfg.APIKey,
		httpClient: cfg.HTTPClient,
		timeout:    cfg.Timeout,
		retryWait:  firstRetryWait,
	}
	if c.httpClient == nil {
		c.httpClient = http.DefaultClient
	}
	if c.timeout == 0 {
		c.timeout = DefaultTimeout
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
	MaxTokens      int             `json:"max_tokens,omitempty"`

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
		MaxTokens:   req.MaxTokens,
	}
	for i, m := range req.Messages {
		cr.Messages[i] = chatMessage(m) // allowed: same fields, and conversion ignores tags
	}
	if req.JSON {
		cr.ResponseFormat = &responseFormat{Type: "json_object"}
	}
	return cr
}

// Complete sends req and returns the reply, or an *APIError for an error status.
// A 429, a 5xx or a broken connection is retried twice, after 1 s and then 2 s.
func (c *Client) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if ctx == nil { // context.WithTimeout would panic
		return llm.Response{}, errors.New("openai: nil context")
	}
	if len(req.Messages) == 0 {
		return llm.Response{}, errors.New("openai: request has no messages")
	}

	body, err := json.Marshal(newChatRequest(c.model, req))
	if err != nil {
		return llm.Response{}, fmt.Errorf("openai: encode request: %w", err)
	}

	for attempt := 1; ; attempt++ {
		resp, retry, err := c.send(ctx, body)
		if !retry || attempt == maxAttempts {
			return resp, err
		}

		// time.After's timer is freed once it fires or is dropped
		select {
		case <-ctx.Done():
			return llm.Response{}, fmt.Errorf("openai: %w while waiting to retry after: %w", ctx.Err(), err)
		case <-time.After(time.Duration(attempt) * c.retryWait):
		}
	}
}

// send makes one attempt at the request. retry says whether a failure is worth
// another attempt; it is false on success.
func (c *Client) send(ctx context.Context, body []byte) (resp llm.Response, retry bool, err error) {
	attemptCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	// A new reader each attempt: the last one was read to the end.
	httpReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		// Not wrapped: the error may quote the endpoint, password included.
		return llm.Response{}, false, errors.New("openai: cannot build the request to the model server")
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		retry, err := c.transportError(ctx, attemptCtx, c.requestError(err))
		return llm.Response{}, retry, err
	}
	defer httpResp.Body.Close()

	// Read one byte past the limit, so a body of exactly the limit still fits
	// and anything longer is caught.
	data, err := io.ReadAll(io.LimitReader(httpResp.Body, maxResponseSize+1))
	if err != nil {
		retry, err := c.transportError(ctx, attemptCtx, fmt.Errorf("openai: read response: %w", err))
		return llm.Response{}, retry, err
	}

	// Check the status before the size, so that an error status always comes
	// back as an *APIError, whatever its body.
	if httpResp.StatusCode != http.StatusOK {
		code := httpResp.StatusCode
		return llm.Response{}, code == http.StatusTooManyRequests || code >= 500, newAPIError(httpResp, data)
	}
	if len(data) > maxResponseSize {
		return llm.Response{}, false, fmt.Errorf("openai: response is over %d bytes", maxResponseSize)
	}

	var cr chatResponse
	if err := json.Unmarshal(data, &cr); err != nil {
		return llm.Response{}, false, fmt.Errorf("openai: decode response: %w (body: %q)", err, snippet(data))
	}
	if len(cr.Choices) == 0 {
		// Quote the body: a server that puts an error in a 200 reply
		// ({"error":{...}}) ends up here, and its message is in the body.
		return llm.Response{}, false, fmt.Errorf("openai: response has no choices (body: %q)", snippet(data))
	}

	choice := cr.Choices[0]
	return llm.Response{
		Text:             choice.Message.Content,
		FinishReason:     choice.FinishReason,
		PromptTokens:     cr.Usage.PromptTokens,
		CompletionTokens: cr.Usage.CompletionTokens,
	}, false, nil
}

// noReply starts the message of every error from Do.
const noReply = "openai: no reply from the model server"

// redactedError replaces the text of a cause that names the model URL's host,
// and unwraps to the cause, so errors.Is and errors.As still see through it.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// requestError rewords an error from Do so that it shows no part of the model
// URL: its user name, query or host may hold an API key.
func (c *Client) requestError(err error) error {
	// url.Error quotes the endpoint, and net/http masks only its password.
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok && strings.EqualFold(dnsErr.Name, c.host) {
		return &redactedError{msg: noReply + ": cannot look up the host in the model URL: " + dnsErr.Err, err: err}
	}
	// Only the host is hidden: the rest, such as the certificate's own names, is
	// useful and no secret. With an empty Host, ReplaceAll would insert everywhere.
	if hostErr, ok := errors.AsType[x509.HostnameError](err); ok && hostErr.Host != "" && strings.EqualFold(hostErr.Host, c.host) {
		msg := strings.ReplaceAll(hostErr.Error(), hostErr.Host, "the host in the model URL")
		return &redactedError{msg: noReply + ": " + msg, err: err}
	}
	// A SOCKS proxy is given the host by name, so its error names it. Other Addrs
	// are IPs, which match only a host that is an IP, and an IP is no secret.
	if opErr, ok := errors.AsType[*net.OpError](err); ok && opErr.Addr != nil {
		host, _, splitErr := net.SplitHostPort(opErr.Addr.String())
		_, ipErr := netip.ParseAddr(host)
		if splitErr == nil && ipErr != nil && strings.EqualFold(host, c.host) {
			msg := noReply + ": cannot connect to the host in the model URL through the proxy"
			if opErr.Err != nil { // the proxy's reason never names the host
				msg += ": " + opErr.Err.Error()
			}
			return &redactedError{msg: msg, err: err}
		}
	}
	// A cause that names another host, such as a proxy or a redirect target, stays.
	return fmt.Errorf(noReply+": %w", err)
}

func (c *Client) transportError(ctx, attemptCtx context.Context, err error) (bool, error) {
	if attemptCtx.Err() == nil {
		return true, err
	}
	if ctx.Err() == nil { // the attempt's own timeout, not the caller's context
		err = fmt.Errorf("%w (attempt timeout %v)", err, c.timeout)
	}
	return false, err
}
