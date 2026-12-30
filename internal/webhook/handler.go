// Package webhook receives GitLab webhook events and queues a merge request
// review for those that ask for one: a merge request opened, reopened, pushed
// to or marked ready, and a "/police review" note on an open merge request.
//
// The handler answers at once. Ignored events and refused jobs get 200, since
// GitLab doesn't redeliver and counts failed deliveries towards disabling the
// hook.
package webhook

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/CIC4DA/police/internal/queue"
)

const (
	tokenHeader = "X-Gitlab-Token"
	eventHeader = "X-Gitlab-Event"
	maxBody     = 8 << 20 // bounds the memory one request can take, far above a real event

	maxLoggedEvent = 64 // the event name is request input; logs keep at most this many bytes of it
)

// Queue takes review jobs; *queue.Pool satisfies it.
type Queue interface {
	// Enqueue queues j without blocking, and returns false if it refused it.
	Enqueue(j queue.Job) bool
}

// Config sets up a Handler.
type Config struct {
	Secret string       // the webhook's secret token; required
	Log    *slog.Logger // nil discards
}

// A Handler receives GitLab webhook events and queues the reviews they ask
// for. It is safe for concurrent use.
type Handler struct {
	secret [sha256.Size]byte // a digest, so comparing it hides the secret's length
	queue  Queue
	log    *slog.Logger
}

// New returns a Handler that queues jobs on q. It returns an error if
// cfg.Secret is empty or blank, starts or ends with white space, or q is nil.
func New(cfg Config, q Queue) (*Handler, error) {
	if strings.TrimSpace(cfg.Secret) == "" {
		return nil, errors.New("webhook: no secret token given")
	}
	// Header values arrive trimmed, so such a secret would refuse every delivery.
	if cfg.Secret != strings.TrimSpace(cfg.Secret) {
		return nil, errors.New("webhook: the secret token has spaces or a line break at an end, which no request can match")
	}
	if q == nil {
		return nil, errors.New("webhook: no queue given")
	}
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Handler{secret: sha256.Sum256([]byte(cfg.Secret)), queue: q, log: log}, nil
}

// ServeHTTP checks the X-Gitlab-Token header, reads the event, and queues a
// review if the event asks for one. It answers 202 when it queues a job; 200
// when it ignores the event or the queue refuses the job; 401 for a missing or
// wrong token; and, for an event it handles, 400 for a body that isn't a valid
// event and 413 for a body over 8 MiB. It answers any other event with 200
// without parsing it. No answer contains request input.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := r.Header.Get(tokenHeader)
	got := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(got[:], h.secret[:]) != 1 {
		h.log.Warn("rejected a webhook: missing or wrong token", "missing", token == "", "remote", r.RemoteAddr)
		reply(w, http.StatusUnauthorized, "unauthorized: missing or wrong token\n")
		return
	}

	event := r.Header.Get(eventHeader)
	logEvent := event[:min(len(event), maxLoggedEvent)]
	decide := decider(event)
	if decide == nil {
		// Drained so net/http doesn't reset a slow sender, and never parsed so it can't fail.
		_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxBody))
		h.log.Debug("ignored a webhook", "event", logEvent, "reason", "event not handled")
		reply(w, http.StatusOK, "ignored: event not handled\n")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		h.log.Warn("rejected a webhook: body over 8 MiB", "event", logEvent, "remote", r.RemoteAddr)
		reply(w, http.StatusRequestEntityTooLarge, "request body too large\n")
		return
	case err != nil:
		h.log.Warn("rejected a webhook: reading the body failed", "event", logEvent, "error", err, "remote", r.RemoteAddr)
		reply(w, http.StatusBadRequest, "bad request: could not read the body\n")
		return
	}

	v, err := decide(body)
	if err != nil {
		h.log.Warn("rejected a webhook: bad event", "event", logEvent, "reason", err, "remote", r.RemoteAddr)
		reply(w, http.StatusBadRequest, "bad request: not a valid event\n")
		return
	}
	if v.ignore != "" {
		h.log.Debug("ignored a webhook", "event", logEvent, "action", v.action, "reason", v.ignore)
		reply(w, http.StatusOK, "ignored: "+v.ignore+"\n")
		return
	}

	j := v.job
	log := h.log.With("mr", j.Ref.String(), "why", j.Why, "head", j.Head)
	if !h.queue.Enqueue(j) {
		log.Warn("not queued: queue full or shutting down")
		reply(w, http.StatusOK, "not queued: queue full or shutting down\n")
		return
	}
	log.Info("accepted a review")
	reply(w, http.StatusAccepted, "queued\n")
}

// reply writes a fixed plain-text answer, which never echoes request input.
func reply(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body) // a failed write means the sender has gone; nothing is left to do
}
