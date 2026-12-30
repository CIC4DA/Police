// Package queue runs merge request reviews on a fixed pool of workers. It keeps
// at most one waiting job per merge request, never runs two reviews of one merge
// request at once, and cancels a running review when a newer push arrives.
package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/CIC4DA/police/internal/review"
)

// Job asks for a review of one merge request.
type Job struct {
	Ref   review.MRRef
	Head  string // last_commit.id; "" if unknown
	Force bool   // review even a draft
	Why   string // "push", "opened", "reopened", "ready", "command": for logs
}

// RunFunc reviews j. Its ctx is cancelled with the cause review.ErrSuperseded
// when a newer head arrives, and ErrShutdown when the pool shuts down.
type RunFunc func(ctx context.Context, j Job) error

// Config sets up a Pool.
type Config struct {
	Workers  int          // reviews run at once; at least 1
	Capacity int          // merge requests that may wait; at least 1
	Run      RunFunc      // required
	Log      *slog.Logger // nil discards
}

// ErrShutdown is the cause of a running review's cancelled ctx once Shutdown
// is called.
var ErrShutdown = errors.New("queue: shutting down")

// errPanicked marks a run that panicked, so its outcome isn't logged twice.
var errPanicked = errors.New("queue: review panicked")

// slot is a merge request under review.
type slot struct {
	head       string
	force      bool
	cancel     context.CancelCauseFunc
	superseded bool // already cancelled, so a later head doesn't log it again
}

// A Pool reviews queued merge requests on a fixed number of workers. Its
// methods are safe for concurrent use.
type Pool struct {
	run      RunFunc
	log      *slog.Logger
	capacity int
	base     context.Context // parent of every job's ctx, so Shutdown reaches them all
	stop     context.CancelCauseFunc
	done     chan struct{} // closed when the last worker returns

	mu      sync.Mutex
	cond    *sync.Cond // signalled when a job may have become ready, or the pool closed
	pending map[review.MRRef]*Job
	order   []review.MRRef // the keys of pending, oldest first
	running map[review.MRRef]*slot
	workers int // workers that haven't returned
	closed  bool
}

// New starts a pool of cfg.Workers workers. It returns an error if cfg is
// invalid.
func New(cfg Config) (*Pool, error) {
	if cfg.Workers < 1 {
		return nil, fmt.Errorf("queue: Workers is %d; it must be at least 1", cfg.Workers)
	}
	if cfg.Capacity < 1 {
		return nil, fmt.Errorf("queue: Capacity is %d; it must be at least 1", cfg.Capacity)
	}
	if cfg.Run == nil {
		return nil, errors.New("queue: no Run function given")
	}
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	base, stop := context.WithCancelCause(context.Background())
	p := &Pool{
		run:      cfg.Run,
		log:      log,
		capacity: cfg.Capacity,
		base:     base,
		stop:     stop,
		done:     make(chan struct{}),
		pending:  make(map[review.MRRef]*Job),
		running:  make(map[review.MRRef]*slot),
		workers:  cfg.Workers,
	}
	p.cond = sync.NewCond(&p.mu)
	for range cfg.Workers {
		go p.work()
	}
	return p, nil
}

// Enqueue queues j without blocking. A job for a merge request that is already
// waiting is merged into it: a known head replaces the old one and Force is
// ORed, though a redelivered head under review leaves the head and Why alone.
// A job for the head under review is dropped as a redelivery, unless it is
// forced and that review isn't, so a forced review of a draft isn't lost.
// A new head cancels the running review with review.ErrSuperseded. Enqueue
// returns false when the pool is closed, or when a new merge request would
// exceed Capacity.
func (p *Pool) Enqueue(j Job) bool {
	p.mu.Lock()
	ok, note, stale := p.add(j)
	p.mu.Unlock()

	// Logged after Unlock, so a slow log sink holds up neither callers nor workers.
	log := p.log.With("mr", j.Ref.String(), "head", j.Head, "why", j.Why)
	if stale != nil {
		log.Info("superseding the running review", "running_head", *stale)
	}
	if note != "" {
		log.Debug(note)
	}
	return ok
}

// add does Enqueue's work under p.mu. note says what it did, and stale is the
// head of the running review it cancelled, or nil.
func (p *Pool) add(j Job) (ok bool, note string, stale *string) {
	if p.closed {
		return false, "", nil
	}
	if w, waiting := p.pending[j.Ref]; waiting {
		w.Force = w.Force || j.Force
		if s, running := p.running[j.Ref]; running && j.Head != "" && j.Head == s.head {
			// That head is under review or already superseded, so it mustn't undo a newer one.
			return true, "merged a redelivery into the waiting job", nil
		}
		if j.Head != "" {
			w.Head = j.Head
		}
		w.Why = j.Why
		return true, "merged into the waiting job", p.supersede(j)
	}
	if s, running := p.running[j.Ref]; running && j.Head != "" && j.Head == s.head && (!j.Force || s.force) {
		return true, "dropped: that head is under review", nil
	}
	if len(p.pending) >= p.capacity {
		// Refused before cancelling, so the running review still posts its findings.
		return false, "", nil
	}
	stale = p.supersede(j)
	p.pending[j.Ref] = &j
	p.order = append(p.order, j.Ref)
	p.cond.Signal()
	return true, "queued", stale
}

// supersede cancels the running review of j.Ref if j names a different head,
// and returns that review's head, or nil. The caller holds p.mu.
func (p *Pool) supersede(j Job) *string {
	s, ok := p.running[j.Ref]
	if !ok || j.Head == "" || j.Head == s.head || s.superseded {
		return nil
	}
	s.superseded = true
	s.cancel(review.ErrSuperseded)
	head := s.head
	return &head
}

// Shutdown closes the pool, drops the waiting jobs, and cancels the running
// reviews with the cause ErrShutdown, so they can still post what they found.
// It waits for them until ctx is done; if any is still running then, it
// returns an error wrapping ctx.Err(). Calling it again waits again.
func (p *Pool) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	var dropped []Job
	if !p.closed {
		p.closed = true
		for _, ref := range p.order {
			dropped = append(dropped, *p.pending[ref])
		}
		clear(p.pending)
		p.order = nil
	}
	p.cond.Broadcast()
	p.mu.Unlock()
	p.stop(ErrShutdown)
	for _, j := range dropped {
		p.log.Info("dropped a waiting review: shutting down", "mr", j.Ref.String(), "head", j.Head, "why", j.Why)
	}

	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
	}
	p.mu.Lock()
	n := len(p.running)
	p.mu.Unlock()
	if n == 0 {
		// With no review running, the workers need only the mutex to return.
		<-p.done
		return nil
	}
	return fmt.Errorf("queue: waiting for running reviews (%d left): %w", n, ctx.Err())
}

// work runs jobs until the pool closes.
func (p *Pool) work() {
	for {
		j, ctx, cancel, ok := p.next()
		if !ok {
			return
		}
		p.runJob(ctx, j)
		cancel(nil)

		p.mu.Lock()
		delete(p.running, j.Ref)
		// A job waiting for this merge request is now ready for any worker.
		p.cond.Broadcast()
		p.mu.Unlock()
	}
}

// next waits for the oldest job whose merge request isn't under review, and
// registers it as running. ok is false once the pool closes.
func (p *Pool) next() (j Job, ctx context.Context, cancel context.CancelCauseFunc, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if p.closed {
			if p.workers--; p.workers == 0 {
				close(p.done)
			}
			return Job{}, nil, nil, false
		}
		i := slices.IndexFunc(p.order, func(ref review.MRRef) bool {
			_, busy := p.running[ref]
			return !busy
		})
		if i >= 0 {
			ref := p.order[i]
			j = *p.pending[ref]
			delete(p.pending, ref)
			p.order = slices.Delete(p.order, i, i+1)
			ctx, cancel = context.WithCancelCause(p.base)
			p.running[ref] = &slot{head: j.Head, force: j.Force, cancel: cancel}
			return j, ctx, cancel, true
		}
		p.cond.Wait()
	}
}

// runJob runs j and logs how it ended.
func (p *Pool) runJob(ctx context.Context, j Job) {
	log := p.log.With("mr", j.Ref.String(), "head", j.Head, "why", j.Why)
	log.Debug("review started", "force", j.Force)
	start := time.Now()
	err := p.call(ctx, log, j)
	took := time.Since(start).Round(time.Millisecond)

	cause := context.Cause(ctx)
	switch {
	case errors.Is(err, errPanicked):
		// Already logged by call, with the stack.
	case err == nil:
		log.Info("review finished", "duration", took)
	case errors.Is(cause, review.ErrSuperseded), errors.Is(cause, ErrShutdown):
		log.Info("review stopped", "reason", cause, "error", err, "duration", took)
	default:
		log.Warn("review failed", "error", err, "duration", took)
	}
}

// call runs j, turning a panic into errPanicked so the worker keeps going.
func (p *Pool) call(ctx context.Context, log *slog.Logger, j Job) (err error) {
	defer func() {
		if v := recover(); v != nil {
			log.Error("review panicked", "panic", v, "stack", string(debug.Stack()))
			err = errPanicked
		}
	}()
	return p.run(ctx, j)
}
