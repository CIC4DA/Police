package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/CIC4DA/police/internal/queue"
	"github.com/CIC4DA/police/internal/review"
	"github.com/CIC4DA/police/internal/webhook"
)

// serveUsage is printed for "police serve -h", above the flags.
const serveUsage = `Usage: police serve [flags]

Runs a webhook server that reviews GitLab merge requests and posts the
findings on them, as police review --mr does. Point a project webhook at
http://HOST:8080/webhooks/gitlab with the triggers "Merge request events"
and "Comments", and a secret token that is also in POLICE_WEBHOOK_SECRET.

A merge request is reviewed when it is opened, reopened, marked ready or
pushed to, and when someone comments /police review on a line of its own,
which reviews a draft too. A newer push stops the older review from
posting. GET /healthz answers 200 while the server runs.

GitLab is read from POLICE_GITLAB_URL with the token in POLICE_GITLAB_TOKEN,
which needs the api scope. The model is set with the flags or with
POLICE_MODEL_URL and POLICE_MODEL, plus POLICE_MODEL_API_KEY for a hosted
API. POLICE_CA_BUNDLE, HTTP_PROXY, HTTPS_PROXY and NO_PROXY work as for
police review.

SIGTERM or Ctrl-C stops taking events, drops the reviews still waiting and
gives the running ones 65 seconds to post what they found. With Docker, stop
it with docker stop --time 75.

Flags:
`

// serveQueueCapacity is how many merge requests may wait for a worker; an
// event for one more is logged and dropped.
const serveQueueCapacity = 100

// The shutdown graces are vars so tests can shorten them. Two posts of up to
// 30 s each must fit in serveReviewGrace.
var (
	serveHTTPGrace   = 5 * time.Second
	serveReviewGrace = 65 * time.Second
)

// runServe implements "police serve": it receives GitLab webhook events on
// --listen and reviews the merge requests they name until ctx is done. Its
// log goes to stderr.
func runServe(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "", "address to listen on, such as :8080 or 127.0.0.1:8080 (default $POLICE_LISTEN, else :8080)")
	concurrency := fs.String("concurrency", "", "run at most `n` reviews at once (default $POLICE_MODEL_CONCURRENCY, else 1)")
	modelURL := fs.String("model-url", "", "base URL of the model's API, such as http://localhost:11434/v1 (default $POLICE_MODEL_URL)")
	model := fs.String("model", "", "the model's name at that API, such as qwen2.5-coder:7b (default $POLICE_MODEL)")
	timeout := fs.String("timeout", "", "stop each review after this long, such as 25m, and post what was found so far (default $POLICE_TIMEOUT; 0 or unset means no limit)")
	verbose := fs.Bool("verbose", false, "also log ignored events, each dropped finding and the tokens each reply used")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), serveUsage)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return errUsage // the flag package has already said what was wrong
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%w: serve takes no arguments, got %q", errUsage, fs.Args())
	}

	// The secret is read from the environment only, so it stays out of shell
	// history and out of the process list.
	secret := os.Getenv("POLICE_WEBHOOK_SECRET")
	if secret == "" {
		return fmt.Errorf("%w: no webhook secret: set POLICE_WEBHOOK_SECRET to the secret token set on the GitLab webhook", errUsage)
	}
	addr, err := listenAddr(*listen)
	if err != nil {
		return err
	}
	workers, err := workerCount(*concurrency)
	if err != nil {
		return err
	}
	limit, err := parseTimeout(*timeout)
	if err != nil {
		return err
	}
	hc, err := httpClient()
	if err != nil {
		return err
	}
	gl, err := newGitLab(hc)
	if err != nil {
		return err
	}
	client, modelName, err := newModel(*modelURL, *model, hc)
	if err != nil {
		return err
	}

	log := newServeLogger(stderr, *verbose)
	run := func(ctx context.Context, j queue.Job) error {
		// The parent's cause, ErrSuperseded or ErrShutdown, still reaches
		// context.Cause through this child.
		if limit > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, limit)
			defer cancel()
		}
		// A logger per job tells the lines of concurrent reviews apart.
		jobLog := log.With("mr", j.Ref.String())
		m := review.MRReview{
			Reviewer:  &review.Reviewer{Model: client, Log: jobLog},
			Platform:  gl,
			ModelName: modelName,
			Drafts:    j.Force,
		}
		_, err := m.Run(ctx, j.Ref)
		// Only this review's own limit gets the message: the model client's
		// per-attempt timeout also ends in DeadlineExceeded.
		if errors.Is(err, context.DeadlineExceeded) && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			err = fmt.Errorf("the timeout of %s ran out: %w", limit, err)
		}
		return err
	}
	pool, err := queue.New(queue.Config{Workers: workers, Capacity: serveQueueCapacity, Run: run, Log: log})
	if err != nil {
		return err
	}
	// No job has been queued yet on these early returns, so Shutdown returns at once.
	h, err := webhook.New(webhook.Config{Secret: secret, Log: log}, pool)
	if err != nil {
		_ = pool.Shutdown(context.Background())
		return fmt.Errorf("%w: POLICE_WEBHOOK_SECRET: %w", errUsage, err)
	}

	srv := newHTTPServer(newMux(h), log)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		_ = pool.Shutdown(context.Background())
		return fmt.Errorf("serve: %w", err)
	}
	log.Info("listening", "addr", ln.Addr().String())
	return serveOn(ctx, ln, srv, pool, log)
}

// newMux routes webhook deliveries to h and answers health checks; any other
// path or method gets the mux's own 404 or 405.
func newMux(h http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/gitlab", h)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n") // a failed write means the caller has gone
	})
	return mux
}

// newHTTPServer returns the server for h, with limits that stop a slow or
// hostile sender from holding a connection or much memory for long.
func newHTTPServer(h http.Handler, log *slog.Logger) *http.Server {
	fresh := &freshConns{conns: make(map[net.Conn]struct{})}
	// No BaseContext: requests don't inherit ctx, so Shutdown lets those in
	// flight finish rather than cancelling them.
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second, // also bounds draining an unhandled event's body of up to 8 MiB
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		ConnState:         fresh.track,
	}
	srv.RegisterOnShutdown(fresh.closeAll)
	return srv
}

// serveOn serves on ln until ctx is done or Serve fails, then stops srv and
// pool within their graces. It takes the listener so a test can pass one that fails.
func serveOn(ctx context.Context, ln net.Listener, srv *http.Server, pool *queue.Pool, log *slog.Logger) error {
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()

	var serveErr error
	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-served:
		// Serve returns ErrServerClosed only after Shutdown or Close, which haven't been called yet.
		serveErr = fmt.Errorf("serve: %w", err)
	}

	// After a signal ctx is done, so the graces hang off a copy that ignores its cancel.
	httpCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serveHTTPGrace)
	httpErr := srv.Shutdown(httpCtx)
	cancel()
	if httpErr != nil {
		httpErr = errors.Join(fmt.Errorf("serve: stopping the HTTP server: %w", httpErr), srv.Close())
	}
	if serveErr == nil {
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			serveErr = fmt.Errorf("serve: %w", err)
		}
	}

	poolCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serveReviewGrace)
	poolErr := pool.Shutdown(poolCtx)
	cancel()

	log.Info("stopped")
	return errors.Join(serveErr, httpErr, poolErr)
}

// listenAddr returns the --listen flag's value, or POLICE_LISTEN's when the
// flag is empty, or :8080. The error names where a bad value came from, never
// the value.
func listenAddr(flagValue string) (string, error) {
	value := cmp.Or(flagValue, os.Getenv("POLICE_LISTEN"), ":8080")
	name := "POLICE_LISTEN"
	if flagValue != "" {
		name = "--listen"
	}
	// A numeric port is checked here, so a typo exits 2 before anything starts.
	_, port, err := net.SplitHostPort(value)
	if err == nil {
		_, err = strconv.ParseUint(port, 10, 16)
	}
	if err != nil {
		return "", fmt.Errorf("%w: %s must be host:port with a port from 0 to 65535, such as :8080 or 127.0.0.1:8080", errUsage, name)
	}
	return value, nil
}

// workerCount returns the --concurrency flag's value, or
// POLICE_MODEL_CONCURRENCY's when the flag is empty, or 1. The error names
// where a bad value came from, never the value.
func workerCount(flagValue string) (int, error) {
	value := cmp.Or(flagValue, os.Getenv("POLICE_MODEL_CONCURRENCY"), "1")
	name := "POLICE_MODEL_CONCURRENCY"
	if flagValue != "" {
		name = "--concurrency"
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%w: %s must be a whole number of at least 1", errUsage, name)
	}
	return n, nil
}

// freshConns closes, at Shutdown, connections with no whole request header yet,
// which net/http would drop anyway, instead of letting Shutdown wait 5 s for them.
type freshConns struct {
	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	closing bool // closeAll has run
}

// track is the server's ConnState hook: it holds each connection while it is new.
func (f *freshConns) track(c net.Conn, s http.ConnState) {
	f.mu.Lock()
	late := s == http.StateNew && f.closing
	if s == http.StateNew && !f.closing {
		f.conns[c] = struct{}{}
	} else {
		delete(f.conns, c)
	}
	f.mu.Unlock()
	if late {
		_ = c.Close() // accepted just as Shutdown began, after closeAll ran
	}
}

// closeAll is registered with RegisterOnShutdown, which runs it once the
// listeners are closed.
func (f *freshConns) closeAll() {
	f.mu.Lock()
	f.closing = true
	conns := slices.Collect(maps.Keys(f.conns))
	clear(f.conns)
	f.mu.Unlock()
	// Closed after Unlock, so a slow close can't hold up every new connection's hook.
	for _, c := range conns {
		_ = c.Close()
	}
}

// newServeLogger returns a logger that writes "time=... level=INFO msg=..."
// lines to w, at debug level when verbose. Unlike newLogger's, its lines carry
// the time: a server's log is read long after the events.
func newServeLogger(w io.Writer, verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}))
}
