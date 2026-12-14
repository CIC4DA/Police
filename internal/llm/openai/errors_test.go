package openai

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// notFound is the reply Ollama's OpenAI-compatible API sends for a model it
// doesn't have.
const notFound = `{"error":{"message":"model \"qwen9:1b\" not found, try pulling it first",` +
	`"type":"api_error","param":null,"code":null}}`

func TestCompleteAPIError(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		want    APIError
		wantErr string // all of err.Error()
	}{
		{
			name:   "model not found",
			status: http.StatusNotFound,
			body:   notFound,
			want: APIError{
				StatusCode: 404,
				Status:     "404 Not Found",
				Message:    `model "qwen9:1b" not found, try pulling it first`,
				Body:       notFound,
			},
			wantErr: `openai: server replied 404 Not Found: model "qwen9:1b" not found, try pulling it first`,
		},
		{
			name:   "code is a number", // as OpenRouter sends it
			status: http.StatusUnauthorized,
			body:   `{"error":{"code":401,"message":"No auth credentials found"}}`,
			want: APIError{
				StatusCode: 401,
				Status:     "401 Unauthorized",
				Message:    "No auth credentials found",
				Body:       `{"error":{"code":401,"message":"No auth credentials found"}}`,
			},
			wantErr: "openai: server replied 401 Unauthorized: No auth credentials found",
		},
		{
			name:   "message trimmed",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":" slow down\n"}}`,
			want: APIError{
				StatusCode: 429,
				Status:     "429 Too Many Requests",
				Message:    "slow down",
				Body:       `{"error":{"message":" slow down\n"}}`,
			},
			wantErr: "openai: server replied 429 Too Many Requests: slow down",
		},
		{
			name:   "empty message",
			status: http.StatusInternalServerError,
			body:   `{"error":{"message":""}}`,
			want: APIError{
				StatusCode: 500,
				Status:     "500 Internal Server Error",
				Body:       `{"error":{"message":""}}`,
			},
			wantErr: `openai: server replied 500 Internal Server Error (body: "{\"error\":{\"message\":\"\"}}")`,
		},
		{
			name:   "error is a string", // the shape of Ollama's own API, not its /v1 one
			status: http.StatusBadRequest,
			body:   `{"error":"invalid model name"}`,
			want: APIError{
				StatusCode: 400,
				Status:     "400 Bad Request",
				Body:       `{"error":"invalid model name"}`,
			},
			wantErr: `openai: server replied 400 Bad Request (body: "{\"error\":\"invalid model name\"}")`,
		},
		{
			name:   "HTML from a proxy",
			status: http.StatusBadGateway,
			body:   "<html>\r\n<head><title>502 Bad Gateway</title></head>\r\n</html>\r\n",
			want: APIError{
				StatusCode: 502,
				Status:     "502 Bad Gateway",
				Body:       "<html>\r\n<head><title>502 Bad Gateway</title></head>\r\n</html>",
			},
			wantErr: `openai: server replied 502 Bad Gateway (body: "<html>\r\n<head><title>502 Bad Gateway</title></head>\r\n</html>")`,
		},
		{
			name:   "empty body",
			status: http.StatusServiceUnavailable,
			want: APIError{
				StatusCode: 503,
				Status:     "503 Service Unavailable",
			},
			wantErr: `openai: server replied 503 Service Unavailable (body: "")`,
		},
		{
			name:   "status beats the size limit",
			status: http.StatusInternalServerError,
			body:   strings.Repeat("x", maxResponseSize+1),
			want: APIError{
				StatusCode: 500,
				Status:     "500 Internal Server Error",
				Body:       strings.Repeat("x", snippetSize) + "...",
			},
			wantErr: `openai: server replied 500 Internal Server Error (body: "` + strings.Repeat("x", snippetSize) + `...")`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, Config{}, reply(tt.status, tt.body))
			_, err := c.Complete(t.Context(), userSays("hi"))

			// errors.As needs a pointer to a variable of the type to find.
			// Error has a pointer receiver, so that type is *APIError, and
			// the argument is a **APIError.
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v (%T), want an *APIError", err, err)
			}
			if *apiErr != tt.want {
				t.Errorf("APIError:\n got %+v\nwant %+v", *apiErr, tt.want)
			}
			if err.Error() != tt.wantErr {
				t.Errorf("Error():\n got %s\nwant %s", err, tt.wantErr)
			}
		})
	}
}

func TestCompleteDecodeErrorWraps(t *testing.T) {
	c := newTestClient(t, Config{}, reply(http.StatusOK, "<html>Bad Gateway</html>"))
	_, err := c.Complete(t.Context(), userSays("hi"))

	// The error quotes the body and still wraps encoding/json's error, so a
	// caller can get at it.
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("err = %v (%T), want a *json.SyntaxError inside", err, err)
	}
	if syntaxErr.Offset != 1 {
		t.Errorf("SyntaxError.Offset = %d, want 1 (the '<')", syntaxErr.Offset)
	}
}

func TestSnippet(t *testing.T) {
	a := func(n int) string { return strings.Repeat("a", n) }

	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "empty", body: "", want: ""},
		{name: "only white space", body: " \r\n\t", want: ""},
		{name: "ends trimmed", body: "  {\"ok\":true}\r\n", want: `{"ok":true}`},
		{name: "inner white space kept", body: "a\n  b", want: "a\n  b"},
		{name: "exactly the size", body: a(snippetSize), want: a(snippetSize)},
		{name: "one byte over", body: a(snippetSize + 1), want: a(snippetSize) + "..."},
		{name: "trimmed before the cut", body: "  " + a(snippetSize) + "\n", want: a(snippetSize)},

		// é is 2 bytes and € is 3. A character the cut goes through is
		// left out whole.
		{name: "cut inside a 2-byte character", body: a(snippetSize-1) + "éb", want: a(snippetSize-1) + "..."},
		{name: "cut inside a 3-byte character", body: a(snippetSize-2) + "€b", want: a(snippetSize-2) + "..."},
		{name: "character just before the cut", body: a(snippetSize-2) + "éb", want: a(snippetSize-2) + "é..."},

		// Bytes 0x80 to 0xBF only ever continue a character, so there is
		// no start to step back to: the snippet is empty, but no panic.
		{name: "not UTF-8", body: strings.Repeat("\x80", snippetSize+1), want: "..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := snippet([]byte(tt.body)); got != tt.want {
				t.Errorf("snippet(%.40q...):\n got %q\nwant %q", tt.body, got, tt.want)
			}
		})
	}
}
