package openai

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/CIC4DA/police/internal/llm"
)

// okReply is a chat completions reply in the shape Ollama and OpenAI send.
const okReply = `{"id":"chatcmpl-1","object":"chat.completion","created":1765190000,"model":"test-model",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"looks fine"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}}`

// userSays returns a request with one user message.
func userSays(text string) llm.Request {
	return llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: text}}}
}

// newTestClient starts a test server that runs handler, and returns a Client
// for it made from cfg. The server stops when the test ends.
func newTestClient(t *testing.T, cfg Config, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	cfg.BaseURL = srv.URL + "/v1"
	if cfg.Model == "" {
		cfg.Model = "test-model"
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.retryWait = 0 // these tests run in real time; retry_test.go checks the waits
	return c
}

// reply returns a handler that answers every request with status and body.
func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func TestNew(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		want    string
	}{
		{
			name:    "ollama",
			baseURL: "http://localhost:11434/v1",
			want:    "http://localhost:11434/v1/chat/completions",
		},
		{
			name:    "trailing slash",
			baseURL: "http://localhost:11434/v1/",
			want:    "http://localhost:11434/v1/chat/completions",
		},
		{
			name:    "https behind a path prefix",
			baseURL: "https://gpu-box.internal/llm/v1",
			want:    "https://gpu-box.internal/llm/v1/chat/completions",
		},
		{
			// net/http sends a URL's user and password as basic auth, so they must stay.
			name:    "credentials",
			baseURL: "https://police-USER:sk-SEKRIT@models.example/v1",
			want:    "https://police-USER:sk-SEKRIT@models.example/v1/chat/completions",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := New(Config{BaseURL: tt.baseURL, Model: "m"})
			if err != nil {
				t.Fatalf("New(%q): %v", tt.baseURL, err)
			}
			if c.endpoint != tt.want {
				t.Errorf("endpoint = %q, want %q", c.endpoint, tt.want)
			}
		})
	}
}

func TestNewHTTPClient(t *testing.T) {
	c, err := New(Config{BaseURL: "http://localhost:11434/v1", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if c.httpClient != http.DefaultClient {
		t.Errorf("no HTTPClient given: got %p, want http.DefaultClient", c.httpClient)
	}

	mine := &http.Client{}
	c, err = New(Config{BaseURL: "http://localhost:11434/v1", Model: "m", HTTPClient: mine})
	if err != nil {
		t.Fatal(err)
	}
	if c.httpClient != mine {
		t.Errorf("HTTPClient given: got %p, want %p", c.httpClient, mine)
	}
}

func TestNewErrors(t *testing.T) {
	const badScheme = "must start with http://"
	tests := []struct {
		name    string
		cfg     Config
		wantErr string // part of the error message
		user    string // a user name in the base URL, which the error must not show
		secret  string // a password or key in the base URL, which the error must not show
	}{
		{name: "no base URL", cfg: Config{Model: "m"}, wantErr: badScheme},
		{name: "no scheme", cfg: Config{BaseURL: "localhost:11434/v1", Model: "m"}, wantErr: badScheme},
		{name: "no scheme or port", cfg: Config{BaseURL: "localhost/v1", Model: "m"}, wantErr: badScheme},
		{name: "not http", cfg: Config{BaseURL: "ftp://localhost/v1", Model: "m"}, wantErr: badScheme},
		{name: "no host", cfg: Config{BaseURL: "http:///v1", Model: "m"}, wantErr: badScheme},
		{name: "unparsable", cfg: Config{BaseURL: "http://[::1/v1", Model: "m"}, wantErr: "not a valid URL"},
		{name: "no model", cfg: Config{BaseURL: "http://localhost:11434/v1"}, wantErr: "no model"},
		{
			name:    "negative timeout",
			cfg:     Config{BaseURL: "http://localhost:11434/v1", Model: "m", Timeout: -time.Second},
			wantErr: "negative",
		},

		// POLICE_MODEL_URL can hold a password or a key, and New's error ends up in CI logs.
		{
			name:    "wrong scheme with credentials",
			cfg:     Config{BaseURL: "htps://police-USER:sk-SEKRIT@models.example/v1", Model: "m"},
			wantErr: badScheme,
			user:    "police-USER",
			secret:  "sk-SEKRIT",
		},
		{
			// url.Parse reads "police-USER" as the scheme, lowercased, and the rest as
			// opaque, so URL.Redacted would not hide it.
			name:    "no scheme with credentials",
			cfg:     Config{BaseURL: "police-USER:sk-SEKRIT@models.example/v1", Model: "m"},
			wantErr: badScheme,
			user:    "police-USER",
			secret:  "sk-SEKRIT",
		},
		{
			// url.Parse quotes the whole URL in its error.
			name:    "unparsable with credentials",
			cfg:     Config{BaseURL: "http://police-USER:sk-SEKRIT@[::1/v1", Model: "m"},
			wantErr: "not a valid URL",
			user:    "police-USER",
			secret:  "sk-SEKRIT",
		},
		{
			name:    "API key as the URL",
			cfg:     Config{BaseURL: "sk-proj-SEKRIT1234567890", Model: "m"},
			wantErr: badScheme,
			secret:  "sk-proj-SEKRIT1234567890",
		},
		{
			// A message that names only the host would still show the key.
			name:    "key as the host with a wrong scheme",
			cfg:     Config{BaseURL: "htps://sk-proj-SEKRIT1234567890/v1", Model: "m"},
			wantErr: badScheme,
			secret:  "sk-proj-SEKRIT1234567890",
		},
		{
			// This parses, with an empty host.
			name:    "no host with credentials",
			cfg:     Config{BaseURL: "http://police-USER:sk-SEKRIT@/v1", Model: "m"},
			wantErr: badScheme,
			user:    "police-USER",
			secret:  "sk-SEKRIT",
		},
		{
			name:    "key in the query of an ftp URL",
			cfg:     Config{BaseURL: "ftp://models.example/v1?key=sk-SEKRIT", Model: "m"},
			wantErr: badScheme,
			secret:  "sk-SEKRIT",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := New(tt.cfg)
			if err == nil {
				t.Fatalf("New(%+v) = %+v, want an error", tt.cfg, c)
			}
			if c != nil {
				t.Errorf("New returned a Client as well as the error %v", err)
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, "openai: ") {
				t.Errorf("error %q does not start with %q", msg, "openai: ")
			}
			if !strings.Contains(msg, tt.wantErr) {
				t.Errorf("error %q does not contain %q", msg, tt.wantErr)
			}
			// Any case: url.Parse lowercases the scheme, which may be the user name.
			for _, hidden := range []string{tt.user, tt.secret} {
				if hidden != "" && strings.Contains(strings.ToLower(msg), strings.ToLower(hidden)) {
					t.Errorf("error %q shows %q from the base URL", msg, hidden)
				}
			}
			// A wrapped *url.Error keeps the whole URL in its URL field.
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				t.Errorf("error wraps a *url.Error, which holds the base URL: %v", err)
			}
		})
	}
}

func TestCompleteRequest(t *testing.T) {
	tests := []struct {
		name     string
		apiKey   string
		req      llm.Request
		wantAuth string
		wantBody string
	}{
		{
			name:     "defaults",
			req:      userSays("hi"),
			wantBody: `{"model":"test-model","messages":[{"role":"user","content":"hi"}],"stream":false}`,
		},
		{
			name: "messages keep their order",
			req: llm.Request{Messages: []llm.Message{
				{Role: llm.RoleSystem, Content: "You review code."},
				{Role: llm.RoleUser, Content: "the diff"},
			}},
			wantBody: `{"model":"test-model","messages":[{"role":"system","content":"You review code."},` +
				`{"role":"user","content":"the diff"}],"stream":false}`,
		},
		{
			name:     "temperature 0 is sent",
			req:      llm.Request{Messages: userSays("hi").Messages, Temperature: new(0.0)},
			wantBody: `{"model":"test-model","messages":[{"role":"user","content":"hi"}],"temperature":0,"stream":false}`,
		},
		{
			name: "JSON output",
			req:  llm.Request{Messages: userSays("hi").Messages, JSON: true},
			wantBody: `{"model":"test-model","messages":[{"role":"user","content":"hi"}],` +
				`"response_format":{"type":"json_object"},"stream":false}`,
		},
		{
			name: "reply cap",
			req:  llm.Request{Messages: userSays("hi").Messages, MaxTokens: 1000},
			wantBody: `{"model":"test-model","messages":[{"role":"user","content":"hi"}],` +
				`"max_tokens":1000,"stream":false}`,
		},
		{
			name:     "API key",
			apiKey:   "sk-test",
			req:      userSays("hi"),
			wantAuth: "Bearer sk-test",
			wantBody: `{"model":"test-model","messages":[{"role":"user","content":"hi"}],"stream":false}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, Config{APIKey: tt.apiKey}, func(w http.ResponseWriter, r *http.Request) {
				// The handler runs on the server's goroutine: t.Errorf is safe
				// there, t.Fatalf is not.
				if r.Method != http.MethodPost {
					t.Errorf("method = %s, want POST", r.Method)
				}
				if r.URL.Path != "/v1/chat/completions" {
					t.Errorf("path = %q, want /v1/chat/completions", r.URL.Path)
				}
				if got := r.Header.Get("Content-Type"); got != "application/json" {
					t.Errorf("Content-Type = %q, want application/json", got)
				}
				if got := r.Header.Get("Authorization"); got != tt.wantAuth {
					t.Errorf("Authorization = %q, want %q", got, tt.wantAuth)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("reading the request body: %v", err)
				}
				if string(body) != tt.wantBody {
					t.Errorf("body:\n got %s\nwant %s", body, tt.wantBody)
				}
				reply(http.StatusOK, okReply)(w, r)
			})

			if _, err := c.Complete(t.Context(), tt.req); err != nil {
				t.Fatalf("Complete: %v", err)
			}
		})
	}
}

func TestCompleteResponse(t *testing.T) {
	tests := []struct {
		name string
		body string
		want llm.Response
	}{
		{
			name: "finished",
			body: okReply,
			want: llm.Response{Text: "looks fine", FinishReason: "stop", PromptTokens: 12, CompletionTokens: 3},
		},
		{
			name: "cut short",
			body: `{"choices":[{"message":{"role":"assistant","content":"{\"findings\":["},"finish_reason":"length"}],` +
				`"usage":{"prompt_tokens":4000,"completion_tokens":96}}`,
			want: llm.Response{Text: `{"findings":[`, FinishReason: "length", PromptTokens: 4000, CompletionTokens: 96},
		},
		{
			name: "no usage",
			body: `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`,
			want: llm.Response{Text: "ok", FinishReason: "stop"},
		},
		{
			name: "null content",
			body: `{"choices":[{"message":{"role":"assistant","content":null},"finish_reason":"stop"}]}`,
			want: llm.Response{FinishReason: "stop"},
		},
		{
			name: "exactly the size limit",
			body: okReply + strings.Repeat(" ", maxResponseSize-len(okReply)),
			want: llm.Response{Text: "looks fine", FinishReason: "stop", PromptTokens: 12, CompletionTokens: 3},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, Config{}, reply(http.StatusOK, tt.body))
			got, err := c.Complete(t.Context(), userSays("hi"))
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if got != tt.want {
				t.Errorf("Complete:\n got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestCompleteErrors(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantErr string // part of the error message
	}{
		{
			name:    "not JSON",
			handler: reply(http.StatusOK, "<html>Bad Gateway</html>"),
			wantErr: `decode response: invalid character '<' looking for beginning of value (body: "<html>Bad Gateway</html>")`,
		},
		{
			name:    "JSON cut short",
			handler: reply(http.StatusOK, okReply[:40]),
			wantErr: `decode response: unexpected end of JSON input (body: "{\"id\":\"chatcmpl-1\",`,
		},
		{
			name:    "no choices",
			handler: reply(http.StatusOK, `{"choices":[]}`),
			wantErr: `no choices (body: "{\"choices\":[]}")`,
		},
		{
			name:    "error object with status 200",
			handler: reply(http.StatusOK, `{"error":{"message":"model is still loading"}}`),
			wantErr: `no choices (body: "{\"error\":{\"message\":\"model is still loading\"}}")`,
		},
		{
			name:    "over the size limit",
			handler: reply(http.StatusOK, strings.Repeat(" ", maxResponseSize+1)),
			wantErr: "over 8388608 bytes",
		},
		{
			name: "connection dropped mid-reply",
			handler: func(w http.ResponseWriter, r *http.Request) {
				// Promise 1000 bytes and send 40: the server then closes the
				// connection and the client gets an unexpected EOF.
				w.Header().Set("Content-Length", "1000")
				io.WriteString(w, okReply[:40])
			},
			wantErr: "read response",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, Config{}, tt.handler)
			_, err := c.Complete(t.Context(), userSays("hi"))
			if err == nil {
				t.Fatal("Complete returned no error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err, tt.wantErr)
			}
			// *APIError is only for error statuses, and these replies all
			// had status 200.
			var apiErr *APIError
			if errors.As(err, &apiErr) {
				t.Errorf("got an *APIError for a 200 reply: %v", err)
			}
		})
	}
}

// notCalled is a handler for tests where the request must fail before it is sent.
func notCalled(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t.Error("the server was called")
	}
}

func TestCompleteNoMessages(t *testing.T) {
	c := newTestClient(t, Config{}, notCalled(t))
	_, err := c.Complete(t.Context(), llm.Request{})
	if err == nil || !strings.Contains(err.Error(), "no messages") {
		t.Errorf("Complete with no messages: err = %v, want one about no messages", err)
	}
}

func TestCompleteBadTemperature(t *testing.T) {
	// encoding/json can't write NaN, so the request fails before it is sent.
	c := newTestClient(t, Config{}, notCalled(t))
	req := llm.Request{Messages: userSays("hi").Messages, Temperature: new(math.NaN())}
	_, err := c.Complete(t.Context(), req)
	if err == nil || !strings.Contains(err.Error(), "encode request") {
		t.Errorf("Complete with a NaN temperature: err = %v, want an encode error", err)
	}
}

func TestCompleteCanceled(t *testing.T) {
	c := newTestClient(t, Config{}, notCalled(t))
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // canceled before the call, so nothing is sent

	_, err := c.Complete(ctx, userSays("hi"))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Complete with a canceled context: err = %v, want context.Canceled", err)
	}
}

func TestCompleteServerDown(t *testing.T) {
	srv := httptest.NewServer(reply(http.StatusOK, okReply))
	c, err := New(Config{BaseURL: srv.URL + "/v1", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	c.retryWait = 0
	srv.Close() // nothing is listening now

	_, err = c.Complete(t.Context(), userSays("hi"))
	// Do's errors are *url.Error, which names the method and URL. Complete
	// wraps it with %w, so errors.As still finds it.
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("Complete with the server down: err = %v (%T), want a *url.Error inside", err, err)
	}
	if urlErr.Op != "Post" {
		t.Errorf("url.Error.Op = %q, want Post", urlErr.Op)
	}
}

func TestCompleteNilContext(t *testing.T) {
	// A nil context is a caller's bug. Complete reports it instead of panicking.
	c := newTestClient(t, Config{}, notCalled(t))
	var ctx context.Context
	_, err := c.Complete(ctx, userSays("hi"))
	if err == nil || !strings.Contains(err.Error(), "nil context") {
		t.Errorf("Complete with a nil context: err = %v, want one about the nil context", err)
	}
}

func TestCompleteBadEndpoint(t *testing.T) {
	// New never builds an endpoint like this; Complete should still report it, not panic.
	c := newTestClient(t, Config{}, notCalled(t))
	c.endpoint = "http://[::1/v1/chat/completions"
	_, err := c.Complete(t.Context(), userSays("hi"))
	if err == nil || !strings.Contains(err.Error(), "missing ']'") {
		t.Errorf("Complete with a bad endpoint: err = %v, want a URL parse error", err)
	}
}
