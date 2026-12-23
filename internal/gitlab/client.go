// Package gitlab is Police's GitLab adapter: a review.Platform that reads a
// merge request, its diff and its .police.yml, and posts inline comments and
// one summary note, through the REST API v4 of gitlab.com or a self-managed
// instance.
//
// It is a hand-written client over net/http rather than a GitLab SDK: Police
// uses eight endpoints, and the standard library keeps it free of dependencies.
//
// Notes are sanitised against quick actions, mentions and #1, !1 and &1
// references, but a link to an issue or a commit SHA is left as it is, so
// GitLab may still add a "mentioned in" note to its target.
package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/CIC4DA/police/internal/review"
)

// DefaultTimeout limits one request when Config.Timeout is 0.
const DefaultTimeout = 30 * time.Second

const (
	maxAttempts    = 3
	firstRetryWait = time.Second // doubled before the second retry
	maxRetryAfter  = time.Minute // a longer Retry-After would outlast the CI job

	perPage  = 100  // GitLab's largest page
	maxPages = 1000 // stops a server whose X-Next-Page never ends

	userAgent = "police"
)

// Response size caps. A body over its cap is an error, not a truncation,
// which could silently drop files or notes.
const (
	maxResponseSize = 8 << 20  // 8 MiB
	maxPageSize     = 32 << 20 // one page of up to 100 file diffs or discussions
	maxFileSize     = 1 << 20  // a .police.yml is a few hundred bytes
)

// Config says which GitLab a Client talks to, and with which token.
type Config struct {
	// BaseURL is the instance's root, such as https://gitlab.com or
	// https://example.com/gitlab. The client adds /api/v4.
	BaseURL string

	// Token is sent in the PRIVATE-TOKEN header. It needs the api scope: a CI
	// job token can't post notes. It never appears in an error.
	Token string

	// HTTPClient sends the requests; set it to use a proxy or custom CA
	// certificates. Nil means a plain http.Client. Redirects are never
	// followed, so the token is never sent on to another host.
	HTTPClient *http.Client

	// Timeout limits each request, from sending it to reading the whole
	// reply. 0 means DefaultTimeout.
	Timeout time.Duration
}

// Client calls one GitLab instance's API with one token. It is safe for
// concurrent use.
type Client struct {
	api        string // BaseURL + "/api/v4", with no trailing slash
	token      string
	httpClient *http.Client
	timeout    time.Duration // per attempt

	mu     sync.Mutex
	userID int // the token's user, once known; 0 before
}

// Client is the code host the merge request review runs against.
var _ review.Platform = (*Client)(nil)

// New checks cfg and returns a Client for it.
func New(cfg Config) (*Client, error) {
	// A token pasted into the URL could be anywhere in it, so errors show at
	// most its scheme, host and path, and never a value shaped like a token.
	if gitlabToken.MatchString(strings.TrimSpace(cfg.BaseURL)) {
		return nil, errors.New("gitlab: POLICE_GITLAB_URL must start with http:// or https://")
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil {
		// Not wrapped: url.Parse's error quotes the URL, or a part such as the port.
		return nil, errors.New("gitlab: base URL is not a valid URL; want one such as https://gitlab.com")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("gitlab: base URL%s must start with http:// or https:// and name a host", shownURL(u))
	}
	// A token as the host would be printed in every connection error.
	if host := u.Hostname(); gitlabToken.MatchString(host) && !strings.Contains(host, ".") && len(host) >= 20 {
		return nil, errors.New("gitlab: POLICE_GITLAB_URL must name the GitLab host; it seems to hold a token")
	}
	if u.User != nil {
		return nil, fmt.Errorf("gitlab: base URL%s has a user name or password, which is not shown; the token goes in its own setting", shownURL(u))
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("gitlab: base URL%s has a query or fragment, which is not shown; remove it", shownURL(u))
	}
	token := strings.TrimSpace(cfg.Token) // a variable read from a file often ends in a newline
	if token == "" {
		return nil, errors.New("gitlab: no token given")
	}
	if strings.ContainsFunc(token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, errors.New("gitlab: the token holds a space or a control character")
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("gitlab: timeout %v is negative", cfg.Timeout)
	}

	// Accept the API's own URL too, a common slip.
	path := strings.TrimSuffix(strings.TrimRight(u.EscapedPath(), "/"), "/api/v4")

	// A copy, so turning redirects off doesn't change the caller's client.
	hc := &http.Client{}
	if cfg.HTTPClient != nil {
		copied := *cfg.HTTPClient
		hc = &copied
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	c := &Client{
		api:        u.Scheme + "://" + u.Host + path + "/api/v4",
		token:      token,
		httpClient: hc,
		timeout:    cfg.Timeout,
	}
	if c.timeout == 0 {
		c.timeout = DefaultTimeout
	}
	return c, nil
}

// gitlabToken matches the start of a GitLab token, by GitLab's own prefixes,
// so a token set as the URL by mistake is never echoed.
var gitlabToken = regexp.MustCompile(`^(glpat|gldt|glrt|gloas|glptt|glcbt|glft|glimt|glagent|glsoat|glffct|glwt)-`)

// shownURL returns " " and u quoted, without its user info, query and
// fragment, for an error. With no host, u is unparsed text, so it returns ""
// if that text has a place a secret could sit, as in "token@host" or "host:token".
func shownURL(u *url.URL) string {
	if u.Host == "" && (u.Opaque != "" || strings.ContainsAny(u.Path, "@:")) {
		return ""
	}
	shown := *u
	shown.User, shown.RawQuery, shown.ForceQuery, shown.Fragment, shown.RawFragment = nil, "", false, "", ""
	return " " + strconv.Quote(shown.String())
}

// projectPath returns the API path of ref's project. The project's full path
// is one URL segment, its slashes escaped as %2F.
func projectPath(ref review.MRRef) (string, error) {
	if ref.Project == "" || ref.IID <= 0 {
		return "", fmt.Errorf("gitlab: merge request %q needs a project path and a positive number", ref.String())
	}
	return "/projects/" + url.PathEscape(ref.Project), nil
}

// mrPath returns the API path of the merge request ref.
func mrPath(ref review.MRRef) (string, error) {
	p, err := projectPath(ref)
	return p + "/merge_requests/" + strconv.Itoa(ref.IID), err
}

// request is one API call.
type request struct {
	method string
	path   string     // escaped, after /api/v4, such as "/user"
	query  url.Values // nil for none
	body   any        // sent as JSON when not nil
	limit  int64      // the largest response body accepted
}

// do sends r and returns the reply's body and headers, or an *APIError for an
// error status.
//
// A GET is retried on a 429, a 5xx or a broken connection, up to maxAttempts
// times. A POST or PUT is retried only on a 429, which GitLab sends before
// doing anything: after a 5xx or a broken connection the note may exist.
func (c *Client) do(ctx context.Context, r request) ([]byte, http.Header, error) {
	if ctx == nil { // context.WithTimeout would panic
		return nil, nil, errors.New("gitlab: nil context")
	}
	var body []byte
	if r.body != nil {
		var err error
		if body, err = json.Marshal(r.body); err != nil {
			return nil, nil, fmt.Errorf("gitlab: %s %s: encode request: %w", r.method, r.path, err)
		}
	}

	for attempt := 1; ; attempt++ {
		data, header, again, wait, err := c.send(ctx, r, body)
		if err == nil {
			return data, header, nil
		}
		if !again || attempt == maxAttempts {
			return nil, nil, err
		}
		if wait == 0 {
			wait = time.Duration(attempt) * firstRetryWait
		}
		if werr := sleep(ctx, wait); werr != nil {
			return nil, nil, fmt.Errorf("gitlab: %w while waiting to retry after: %w", werr, err)
		}
	}
}

// send makes one attempt at r. again says whether a failure is worth another
// attempt, and wait is how long the server asked to be left alone, or 0.
func (c *Client) send(ctx context.Context, r request, body []byte) (data []byte, header http.Header, again bool, wait time.Duration, err error) {
	attemptCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	// A new reader each attempt: the last one was read to the end.
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(attemptCtx, r.method, c.endpoint(r), rd)
	if err != nil {
		return nil, nil, false, 0, fmt.Errorf("gitlab: %s %s: %w", r.method, r.path, err)
	}
	req.Header.Set("PRIVATE-TOKEN", c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		again, err := c.transportError(ctx, attemptCtx, r, err)
		return nil, nil, again, 0, err
	}
	defer resp.Body.Close()

	// One byte past the limit, so a body of exactly the limit still fits.
	data, err = io.ReadAll(io.LimitReader(resp.Body, r.limit+1))
	if err != nil {
		again, err := c.transportError(ctx, attemptCtx, r, fmt.Errorf("read response: %w", err))
		return nil, nil, again, 0, err
	}

	// The status before the size, so an error status always gives an *APIError.
	if code := resp.StatusCode; code < 200 || code > 299 {
		again = code == http.StatusTooManyRequests || (code >= 500 && r.method == http.MethodGet)
		if code == http.StatusTooManyRequests {
			wait = retryAfter(resp.Header)
		}
		return nil, nil, again, wait, newAPIError(r.method, r.path, resp, data, c.token)
	}
	if int64(len(data)) > r.limit {
		return nil, nil, false, 0, fmt.Errorf("gitlab: %s %s: the response is over %d bytes", r.method, r.path, r.limit)
	}
	return data, resp.Header, false, 0, nil
}

// endpoint returns r's URL. The path is already escaped, so the project's
// %2F reaches GitLab as it is.
func (c *Client) endpoint(r request) string {
	u := c.api + r.path
	if len(r.query) > 0 {
		u += "?" + r.query.Encode()
	}
	return u
}

// transportError says whether a failure to get a reply is worth retrying, and
// returns err with the request named.
func (c *Client) transportError(ctx, attemptCtx context.Context, r request, err error) (bool, error) {
	// url.Error repeats the whole URL, which the request already names.
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	err = fmt.Errorf("gitlab: %s %s: %w", r.method, r.path, err)
	if ctx.Err() != nil {
		return false, err // the caller gave up
	}
	if attemptCtx.Err() != nil {
		err = fmt.Errorf("%w (attempt timeout %v)", err, c.timeout)
	}
	return r.method == http.MethodGet, err
}

// retryAfter reads a Retry-After header, in seconds or as a date, capped at
// maxRetryAfter. It returns 0 when there is none.
func retryAfter(h http.Header) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		// Capped before multiplying, which could overflow.
		return time.Duration(min(secs, int(maxRetryAfter/time.Second))) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return min(max(time.Until(t), 0), maxRetryAfter)
	}
	return 0
}

// sleep waits for d, or until ctx is done, when it returns ctx's error.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// getAll GETs every page of the list at path and returns its items in order.
// limit caps each page's body.
func getAll[T any](ctx context.Context, c *Client, path string, limit int64) ([]T, error) {
	var all []T
	for page := 1; ; {
		q := url.Values{"per_page": {strconv.Itoa(perPage)}, "page": {strconv.Itoa(page)}}
		data, header, err := c.do(ctx, request{method: http.MethodGet, path: path, query: q, limit: limit})
		if err != nil {
			return nil, err
		}
		var items []T
		if err := json.Unmarshal(data, &items); err != nil {
			return nil, fmt.Errorf("gitlab: GET %s page %d: decode response: %w (body: %q)", path, page, err, snippet(data))
		}
		all = append(all, items...)

		next, err := nextPage(header, page, len(items))
		switch {
		case err != nil:
			return nil, fmt.Errorf("gitlab: GET %s: %w", path, err)
		case next == 0:
			return all, nil
		case next > maxPages:
			return nil, fmt.Errorf("gitlab: GET %s: more than %d pages", path, maxPages)
		}
		page = next
	}
}

// nextPage reads the X-Next-Page header after page, which held n items. It
// returns 0 after the last page.
func nextPage(h http.Header, page, n int) (int, error) {
	v, ok := h["X-Next-Page"]
	if !ok {
		// A proxy may drop the header; then only a short page is surely the last.
		if n == perPage {
			return page + 1, nil
		}
		return 0, nil
	}
	s := ""
	if len(v) > 0 {
		s = strings.TrimSpace(v[0])
	}
	if s == "" {
		return 0, nil
	}
	next, err := strconv.Atoi(s)
	if err != nil || next <= page { // a page that doesn't move on would loop forever
		return 0, fmt.Errorf("X-Next-Page %q after page %d is not a later page", s, page)
	}
	return next, nil
}
