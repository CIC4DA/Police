package gitlab

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

// snippetSize is how many bytes of a message or body an error quotes.
const snippetSize = 200

// APIError is the error a Client returns when GitLab replies with a status
// outside 2xx. Find it with errors.As, through any wrapping:
//
//	var apiErr *gitlab.APIError
//	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
//		// no such project or merge request, or the token can't see it
//	}
type APIError struct {
	StatusCode   int
	Method, Path string // Path is the API path, with no host and no token
	Message      string // GitLab's "message" or "error" field, or a short body snippet
}

// Error returns the request, the status and GitLab's message, with a hint
// for the statuses a wrong setting causes.
func (e *APIError) Error() string {
	s := fmt.Sprintf("gitlab: %s %s: %d", e.Method, e.Path, e.StatusCode)
	if text := http.StatusText(e.StatusCode); text != "" {
		s += " " + text
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	switch {
	case e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden:
		s += " (check POLICE_GITLAB_TOKEN: it must be a personal, project or group access token" +
			" with the api scope, whose user can comment on the project)"
	case e.StatusCode >= 300 && e.StatusCode < 400:
		s += " (GitLab redirected the request: set POLICE_GITLAB_URL to the address it redirects to)"
	}
	return s
}

// errorReply holds the fields GitLab explains an error in: "message", which
// is a string or an object of field errors, or OAuth's "error" and
// "error_description".
type errorReply struct {
	Message          json.RawMessage `json:"message"`
	Error            string          `json:"error"`
	ErrorDescription string          `json:"error_description"`
}

// newAPIError returns the error for a reply with an error status. token is
// cut out of the message, in case a proxy echoes the request headers.
func newAPIError(method, path string, resp *http.Response, body []byte, token string) *APIError {
	e := &APIError{StatusCode: resp.StatusCode, Method: method, Path: path}

	var er errorReply
	if json.Unmarshal(body, &er) == nil {
		var msg string
		switch {
		case json.Unmarshal(er.Message, &msg) == nil && msg != "":
			e.Message = msg
		case len(er.Message) > 0 && string(er.Message) != "null":
			e.Message = string(er.Message) // field errors, such as {"note":["can't be blank"]}
		case er.Error != "":
			e.Message = er.Error
			if er.ErrorDescription != "" {
				e.Message += ": " + er.ErrorDescription
			}
		}
	}
	if e.Message == "" {
		if loc := resp.Header.Get("Location"); loc != "" && resp.StatusCode >= 300 && resp.StatusCode < 400 {
			e.Message = "redirected to " + loc
		} else {
			e.Message = string(body)
		}
	}
	e.Message = clean(e.Message, token)
	return e
}

// clean makes s safe to log: the token is cut out, control characters, which
// could break a CI log line, become spaces, and it is cut to snippetSize.
func clean(s, token string) string {
	// A token this short is never real, and cutting it would garble the text.
	if len(token) >= 8 {
		s = strings.ReplaceAll(s, token, "[token]")
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	return snippet([]byte(s))
}

// snippet returns body trimmed and cut to snippetSize bytes at a character boundary, for quoting in errors.
func snippet(body []byte) string {
	body = bytes.TrimSpace(body)
	if len(body) <= snippetSize {
		return string(body)
	}
	// body[n] is the first byte left out; step back to the start of its character.
	n := snippetSize
	for n > 0 && !utf8.RuneStart(body[n]) {
		n--
	}
	return string(body[:n]) + "..."
}
