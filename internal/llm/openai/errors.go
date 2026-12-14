package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// snippetSize is how many bytes of a response body an error quotes.
const snippetSize = 200

// APIError is the error Complete returns when the server replies with a
// status other than 200 OK. Find it with errors.As, through any wrapping:
//
//	var apiErr *openai.APIError
//	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
//		// no such model at the server: pull it first
//	}
type APIError struct {
	StatusCode int
	Status     string

	// Message is the server's own explanation, from a body in the OpenAI
	// shape: {"error":{"message":"..."}}. Empty if the body has none.
	Message string
	Body    string // start of the body, for when there is no Message
}

// Error returns the status and the server's message, or the status and the
// start of the body if there is no message.
func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("openai: server replied %s: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("openai: server replied %s (body: %q)", e.Status, e.Body)
}

// errorReply is the body an OpenAI-compatible server sends with an error
// status. Only the message is read: the other fields differ between servers.
type errorReply struct {
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// newAPIError returns the error for a reply with an error status.
func newAPIError(resp *http.Response, body []byte) *APIError {
	e := &APIError{
		StatusCode: resp.StatusCode,
		Status:     resp.Status,
		Body:       snippet(body),
	}
	// When the body isn't an errorReply (it isn't JSON, or its "error" is a
	// plain string), Unmarshal fails and Message stays empty.
	var er errorReply
	if err := json.Unmarshal(body, &er); err == nil {
		e.Message = strings.TrimSpace(er.Error.Message)
	}
	return e
}

// snippet returns body trimmed and cut to snippetSize bytes at a character boundary, for quoting in errors.
func snippet(body []byte) string {
	body = bytes.TrimSpace(body)
	if len(body) <= snippetSize {
		return string(body)
	}
	// body[n] is the first byte left out. If it is inside a character rather
	// than at its start, step back to the start, so the whole character goes.
	n := snippetSize
	for n > 0 && !utf8.RuneStart(body[n]) {
		n--
	}
	return string(body[:n]) + "..."
}
