package openai

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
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
	if err == nil {
		t.Fatal("Complete with the server down returned no error")
	}
	const prefix = "openai: no reply from the model server: "
	if !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("error %q does not start with %q", err, prefix)
	}
	// Do's *url.Error quotes the endpoint, of which net/http masks only the password.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		t.Errorf("error wraps a *url.Error, which holds the base URL: %v", err)
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("Complete with the server down: err = %v (%T), want a *net.OpError inside", err, err)
	}
	// The dial names the server's IP, which is the URL's host here but no secret,
	// and the connection is direct: the cause is shown as it is.
	if want := prefix + opErr.Error(); err.Error() != want {
		t.Errorf("error:\n got %q\nwant %q", err, want)
	}
}

// fakeAddr is a net.Addr that prints as a host name and port, as the SOCKS
// dialer's addresses do; a *net.TCPAddr can only hold an IP.
type fakeAddr string

func (a fakeAddr) Network() string { return "tcp" }
func (a fakeAddr) String() string  { return string(a) }

// failWith returns a step that fails with err before any reply, as a transport
// does when it cannot reach the server.
func failWith(err error) roundTripFunc {
	return func(*http.Request) (*http.Response, error) { return nil, err }
}

// Synthetic secrets for each part of a model URL that can hold one; net/http
// masks only the password, and a key pasted as the host reaches DNS, TLS and SOCKS errors.
const (
	urlUser     = "police-USER"
	urlPassword = "sk-SEKRIT"
	urlQuery    = "sk-QUERY"
	urlKeyHost  = "sk-proj-SEKRIT1234567890"
)

func TestCompleteHidesModelURL(t *testing.T) {
	const (
		credURL    = "https://" + urlUser + ":" + urlPassword + "@models.example/v1?key=" + urlQuery
		ipURL      = "http://" + urlUser + ":" + urlPassword + "@192.0.2.7:11434/v1?key=" + urlQuery
		keyHostURL = "https://" + urlKeyHost + "/v1"
		allURL     = "https://" + urlUser + ":" + urlPassword + "@" + urlKeyHost + ":8443/v1?key=" + urlQuery

		prefix = "openai: no reply from the model server: "
		lookup = prefix + "cannot look up the host in the model URL: "
	)
	cred := []string{urlUser, urlPassword, urlQuery}
	all := []string{urlUser, urlPassword, urlQuery, urlKeyHost}
	key := []string{urlKeyHost}

	// A resolver or TLS stack may spell the host in another case than the URL
	// does; it is still the URL's host.
	lowerHost := strings.ToLower(urlKeyHost)
	// HostnameError.Error reads the certificate, so it must not be nil.
	cert := &x509.Certificate{DNSNames: []string{"models.example"}}

	tests := []struct {
		name     string
		baseURL  string
		step     roundTripFunc
		timeout  time.Duration // Config.Timeout; 0 for the default
		want     string        // the whole error message
		hidden   []string      // parts of the base URL that the message must not show
		wantIs   error         // errors.Is must find it; nil to skip
		wantAs   any           // a pointer to a variable of a type errors.As must find; nil to skip
		attempts int
	}{
		{
			name:     "cause without a host",
			baseURL:  credURL,
			step:     failWith(io.ErrUnexpectedEOF),
			want:     prefix + "unexpected EOF",
			hidden:   cred,
			wantIs:   io.ErrUnexpectedEOF,
			attempts: maxAttempts,
		},
		{
			name:    "refused connection to the server's IP",
			baseURL: credURL,
			step: failWith(&net.OpError{Op: "dial", Net: "tcp",
				Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.7"), Port: 443}, Err: errors.New("connect: connection refused")}),
			want:     prefix + "dial tcp 192.0.2.7:443: connect: connection refused",
			hidden:   cred,
			wantAs:   new(*net.OpError),
			attempts: maxAttempts,
		},
		{
			// A direct dial names the IP it tried, here the URL's host; that is no
			// secret, and no proxy is involved.
			name:    "refused connection to a host that is an IP",
			baseURL: ipURL,
			step: failWith(&net.OpError{Op: "dial", Net: "tcp",
				Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.7"), Port: 11434}, Err: errors.New("connect: connection refused")}),
			want:     prefix + "dial tcp 192.0.2.7:11434: connect: connection refused",
			hidden:   cred,
			wantAs:   new(*net.OpError),
			attempts: maxAttempts,
		},
		{
			name:    "key as the host, not found by DNS",
			baseURL: keyHostURL,
			step: failWith(&net.OpError{Op: "dial", Net: "tcp",
				Err: &net.DNSError{Name: lowerHost, Err: "no such host", IsNotFound: true}}),
			want:     lookup + "no such host",
			hidden:   key,
			wantAs:   new(*net.DNSError),
			attempts: maxAttempts,
		},
		{
			// The host to compare is the URL's host name, without its port.
			name:    "key as the host with a port and credentials, not found by DNS",
			baseURL: allURL,
			step: failWith(&net.OpError{Op: "dial", Net: "tcp",
				Err: &net.DNSError{Name: urlKeyHost, Err: "no such host", IsNotFound: true}}),
			want:     lookup + "no such host",
			hidden:   all,
			wantAs:   new(*net.DNSError),
			attempts: maxAttempts,
		},
		{
			name:    "key as the host, certificate for another name",
			baseURL: keyHostURL,
			step: failWith(&tls.CertificateVerificationError{
				Err: x509.HostnameError{Host: lowerHost, Certificate: cert}}),
			want:     prefix + "x509: certificate is valid for models.example, not the host in the model URL",
			hidden:   key,
			wantAs:   new(x509.HostnameError),
			attempts: maxAttempts,
		},
		{
			// With no SANs and a Common Name matching the host, the text names no host but is kept.
			name:    "key as the host, certificate with only a Common Name",
			baseURL: keyHostURL,
			step: failWith(&tls.CertificateVerificationError{Err: x509.HostnameError{Host: lowerHost,
				Certificate: &x509.Certificate{Subject: pkix.Name{CommonName: urlKeyHost}}}}),
			want:     prefix + "x509: certificate relies on legacy Common Name field, use SANs instead",
			hidden:   key,
			wantAs:   new(x509.HostnameError),
			attempts: maxAttempts,
		},
		{
			// A host name of "" is no host: replacing it would garble the text.
			name:    "no host name, certificate error naming none",
			baseURL: "https://" + urlUser + ":" + urlPassword + "@:8443/v1?key=" + urlQuery,
			step: failWith(&tls.CertificateVerificationError{
				Err: x509.HostnameError{Host: "", Certificate: cert}}),
			want:     prefix + "tls: failed to verify certificate: x509: certificate is valid for models.example, not ",
			hidden:   cred,
			wantAs:   new(x509.HostnameError),
			attempts: maxAttempts,
		},
		{
			// The SOCKS dialer's shape: socks connect tcp PROXY->HOST:PORT: cause.
			name:    "key as the host, refused by a SOCKS proxy",
			baseURL: allURL,
			step: failWith(&net.OpError{Op: "socks connect", Net: "tcp",
				Source: fakeAddr("192.0.2.10:1080"), Addr: fakeAddr(lowerHost + ":8443"), Err: errors.New("host unreachable")}),
			want:     prefix + "cannot connect to the host in the model URL through the proxy: host unreachable",
			hidden:   all,
			wantAs:   new(*net.OpError),
			attempts: maxAttempts,
		},
		{
			// OpError.Error would panic on the nil reason, so none is shown.
			name:    "key as the host, SOCKS error with no reason",
			baseURL: allURL,
			step: failWith(&net.OpError{Op: "socks connect", Net: "tcp",
				Source: fakeAddr("192.0.2.10:1080"), Addr: fakeAddr(lowerHost + ":8443")}),
			want:     prefix + "cannot connect to the host in the model URL through the proxy",
			hidden:   all,
			wantAs:   new(*net.OpError),
			attempts: maxAttempts,
		},
		{
			name:    "SOCKS error naming another host",
			baseURL: allURL,
			step: failWith(&net.OpError{Op: "socks connect", Net: "tcp",
				Source: fakeAddr("192.0.2.10:1080"), Addr: fakeAddr("other.example:443"), Err: errors.New("host unreachable")}),
			want:     prefix + "socks connect tcp 192.0.2.10:1080->other.example:443: host unreachable",
			hidden:   all,
			wantAs:   new(*net.OpError),
			attempts: maxAttempts,
		},
		{
			// The proxy's name comes from the proxy settings, not the model URL.
			name:    "proxy not found by DNS",
			baseURL: allURL,
			step: failWith(&net.OpError{Op: "proxyconnect", Net: "tcp", Err: &net.OpError{Op: "dial", Net: "tcp",
				Err: &net.DNSError{Name: "proxy.example", Err: "no such host", IsNotFound: true}}}),
			want:     prefix + "proxyconnect tcp: dial tcp: lookup proxy.example: no such host",
			hidden:   all,
			wantAs:   new(*net.DNSError),
			attempts: maxAttempts,
		},
		{
			name:    "proxy's certificate for another name",
			baseURL: allURL,
			step: failWith(&net.OpError{Op: "proxyconnect", Net: "tcp", Err: &tls.CertificateVerificationError{
				Err: x509.HostnameError{Host: "proxy.example", Certificate: cert}}}),
			want: prefix + "proxyconnect tcp: tls: failed to verify certificate: " +
				"x509: certificate is valid for models.example, not proxy.example",
			hidden:   all,
			wantAs:   new(x509.HostnameError),
			attempts: maxAttempts,
		},
		{
			// The lookup's own timeout, not the attempt's: retried as before.
			name:    "key as the host, DNS lookup timed out",
			baseURL: keyHostURL,
			step: failWith(&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{
				Name: lowerHost, Err: "i/o timeout", IsTimeout: true, UnwrapErr: context.DeadlineExceeded}}),
			want:     lookup + "i/o timeout",
			hidden:   key,
			wantIs:   context.DeadlineExceeded,
			wantAs:   new(*net.DNSError),
			attempts: maxAttempts,
		},
		{
			name:    "key as the host, attempt timed out during the lookup",
			baseURL: keyHostURL,
			step: func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{
					Name: lowerHost, Err: "i/o timeout", IsTimeout: true, UnwrapErr: r.Context().Err()}}
			},
			timeout:  time.Minute,
			want:     lookup + "i/o timeout (attempt timeout 1m0s)",
			hidden:   key,
			wantIs:   context.DeadlineExceeded,
			wantAs:   new(*net.DNSError),
			attempts: 1,
		},
		{
			name:     "attempt timed out, credentials in the URL",
			baseURL:  credURL,
			step:     hang,
			timeout:  time.Minute,
			want:     prefix + "context deadline exceeded (attempt timeout 1m0s)",
			hidden:   cred,
			wantIs:   context.DeadlineExceeded,
			attempts: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Fake time, so that the timeout rows take no real time.
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					return tt.step(r)
				})
				c, err := New(Config{BaseURL: tt.baseURL, Model: "m", Timeout: tt.timeout,
					HTTPClient: &http.Client{Transport: transport}})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				c.retryWait = 0

				_, err = c.Complete(t.Context(), userSays("hi"))
				if err == nil {
					t.Fatal("Complete returned no error")
				}
				msg := err.Error()
				if msg != tt.want {
					t.Errorf("error:\n got %q\nwant %q", msg, tt.want)
				}
				// Any case: a resolver may lowercase the host it names.
				for _, hidden := range tt.hidden {
					if strings.Contains(strings.ToLower(msg), strings.ToLower(hidden)) {
						t.Errorf("error %q shows %q from the base URL", msg, hidden)
					}
				}
				var urlErr *url.Error
				if errors.As(err, &urlErr) {
					t.Errorf("error wraps a *url.Error, which holds the base URL: %v", err)
				}
				if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
					t.Errorf("err = %v, want %v inside", err, tt.wantIs)
				}
				if tt.wantAs != nil && !errors.As(err, tt.wantAs) {
					t.Errorf("err = %v, want a %T inside", err, tt.wantAs)
				}
				if calls != tt.attempts {
					t.Errorf("%d attempts, want %d", calls, tt.attempts)
				}
			})
		})
	}
}

func TestCompleteCanceledHidesModelURL(t *testing.T) {
	const baseURL = "https://" + urlUser + ":" + urlPassword + "@" + urlKeyHost + "/v1?key=" + urlQuery
	tests := []struct {
		name  string
		cause func(ctxErr error) error // what the transport returns once the call is canceled
		want  string
	}{
		{
			name:  "while sending",
			cause: func(ctxErr error) error { return ctxErr },
			want:  "openai: no reply from the model server: context canceled",
		},
		{
			// The resolver reports a canceled lookup as a DNSError that unwraps to
			// the context's error.
			name: "while looking up the host",
			cause: func(ctxErr error) error {
				return &net.OpError{Op: "dial", Net: "tcp",
					Err: &net.DNSError{Name: urlKeyHost, Err: "operation was canceled", UnwrapErr: ctxErr}}
			},
			want: "openai: no reply from the model server: cannot look up the host in the model URL: operation was canceled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				cancel() // the caller gives up while the request is under way
				<-r.Context().Done()
				return nil, tt.cause(r.Context().Err())
			})
			c, err := New(Config{BaseURL: baseURL, Model: "m", HTTPClient: &http.Client{Transport: transport}})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			c.retryWait = 0

			_, err = c.Complete(ctx, userSays("hi"))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled inside", err)
			}
			// The caller's cancel is not the attempt's timeout, and is not retried.
			if msg := err.Error(); msg != tt.want {
				t.Errorf("error:\n got %q\nwant %q", msg, tt.want)
			}
			for _, hidden := range []string{urlUser, urlPassword, urlQuery, urlKeyHost} {
				if strings.Contains(strings.ToLower(err.Error()), strings.ToLower(hidden)) {
					t.Errorf("error %q shows %q from the base URL", err, hidden)
				}
			}
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				t.Errorf("error wraps a *url.Error, which holds the base URL: %v", err)
			}
			if calls != 1 {
				t.Errorf("%d attempts, want 1", calls)
			}
		})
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
	c.endpoint = "http://" + urlUser + ":" + urlPassword + "@[::1/v1/chat/completions?key=" + urlQuery
	_, err := c.Complete(t.Context(), userSays("hi"))
	// url.Parse's error quotes the whole URL, so it is neither shown nor wrapped.
	const want = "openai: cannot build the request to the model server"
	if err == nil || err.Error() != want {
		t.Fatalf("Complete with a bad endpoint: err = %v, want %q", err, want)
	}
	if errors.Unwrap(err) != nil {
		t.Errorf("error wraps %v, which may quote the endpoint", errors.Unwrap(err))
	}
}
