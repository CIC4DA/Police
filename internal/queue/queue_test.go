package queue_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CIC4DA/police/internal/queue"
	"github.com/CIC4DA/police/internal/review"
)

// mr names a synthetic merge request by its IID.
func mr(iid int) review.MRRef { return review.MRRef{Project: "group/project", IID: iid} }

// job asks for a run of mr(iid) at head, as a push would.
func job(iid int, head string) queue.Job { return queue.Job{Ref: mr(iid), Head: head, Why: "push"} }

// forced is j as the "/police review" command would send it.
func forced(j queue.Job) queue.Job {
	j.Force, j.Why = true, "command"
	return j
}

// iids returns the IID of each job, in order.
func iids(jobs []queue.Job) []int {
	out := make([]int, len(jobs))
	for i, j := range jobs {
		out[i] = j.Ref.IID
	}
	return out
}

var errRun = errors.New("fake run failed")

// run is one call of the fake RunFunc.
type run struct {
	job      queue.Job
	ctx      context.Context
	release  chan struct{}
	released bool
}

// runner is a fake RunFunc. Each run blocks until the test releases it or,
// unless ignoreCtx is set, until its ctx is done.
type runner struct {
	ignoreCtx bool   // keep a cancelled run going until released, like a run slow to notice
	panicHead string // a run of this head panics
	failHead  string // a run of this head returns errRun at once

	mu        sync.Mutex
	runs      []*run // in the order they started
	freed     bool   // every run returns at once
	inFlight  int
	maxFlight int
	perRef    map[review.MRRef]int
	maxPerRef int
}

func (r *runner) run(ctx context.Context, j queue.Job) error {
	rn := &run{job: j, ctx: ctx, release: make(chan struct{})}
	r.mu.Lock()
	if r.freed {
		close(rn.release)
		rn.released = true
	}
	r.runs = append(r.runs, rn)
	r.inFlight++
	r.maxFlight = max(r.maxFlight, r.inFlight)
	if r.perRef == nil {
		r.perRef = make(map[review.MRRef]int)
	}
	r.perRef[j.Ref]++
	r.maxPerRef = max(r.maxPerRef, r.perRef[j.Ref])
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.inFlight--
		r.perRef[j.Ref]--
		r.mu.Unlock()
	}()

	if r.panicHead != "" && j.Head == r.panicHead {
		panic("fake run: " + j.Head)
	}
	if r.failHead != "" && j.Head == r.failHead {
		return errRun
	}
	if r.ignoreCtx {
		<-rn.release
		return nil
	}
	select {
	case <-rn.release:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// jobs returns the job of every run so far, in the order they started.
func (r *runner) jobs() []queue.Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]queue.Job, len(r.runs))
	for i, rn := range r.runs {
		out[i] = rn.job
	}
	return out
}

// last returns the latest run of ref.
func (r *runner) last(t *testing.T, ref review.MRRef) *run {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rn := range slices.Backward(r.runs) {
		if rn.job.Ref == ref {
			return rn
		}
	}
	t.Fatalf("%s never ran", ref)
	return nil
}

// release lets rn return.
func (r *runner) release(rn *run) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !rn.released {
		close(rn.release)
		rn.released = true
	}
}

// free lets every run return, now and from now on.
func (r *runner) free() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.freed = true
	for _, rn := range r.runs {
		if !rn.released {
			close(rn.release)
			rn.released = true
		}
	}
}

// peaks returns the most runs seen at once, in all and for one merge request.
func (r *runner) peaks() (all, perRef int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxFlight, r.maxPerRef
}

// logBuffer collects a pool's log, which its workers write concurrently.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuffer) logger() *slog.Logger { return slog.New(slog.NewTextHandler(l, nil)) }

// lines returns the log lines that contain s.
func (l *logBuffer) lines(s string) []string {
	var out []string
	for line := range strings.Lines(l.String()) {
		if strings.Contains(line, s) {
			out = append(out, line)
		}
	}
	return out
}

// start returns a pool that runs r with cfg's sizes and log. The pool is shut
// down when the test ends, with every run let go first, so none can block it.
func start(t *testing.T, r *runner, cfg queue.Config) *queue.Pool {
	t.Helper()
	cfg.Run = r.run
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	p, err := queue.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		r.free()
		if err := p.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return p
}

func enqueue(t *testing.T, p *queue.Pool, j queue.Job, want bool) {
	t.Helper()
	if got := p.Enqueue(j); got != want {
		t.Errorf("Enqueue(%v) = %t, want %t", j, got, want)
	}
}

func TestNew(t *testing.T) {
	noop := func(context.Context, queue.Job) error { return nil }
	tests := []struct {
		name    string
		cfg     queue.Config
		wantErr bool
	}{
		{"valid, with no log", queue.Config{Workers: 1, Capacity: 1, Run: noop}, false},
		{"no workers", queue.Config{Workers: 0, Capacity: 1, Run: noop}, true},
		{"negative workers", queue.Config{Workers: -1, Capacity: 1, Run: noop}, true},
		{"no capacity", queue.Config{Workers: 1, Capacity: 0, Run: noop}, true},
		{"negative capacity", queue.Config{Workers: 1, Capacity: -1, Run: noop}, true},
		{"no run", queue.Config{Workers: 1, Capacity: 1}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// In a bubble, workers started for a refused config would fail the
			// test as leaked goroutines.
			synctest.Test(t, func(t *testing.T) {
				p, err := queue.New(tt.cfg)
				if (err != nil) != tt.wantErr {
					t.Fatalf("New: error %v, want an error: %t", err, tt.wantErr)
				}
				if err != nil {
					return
				}
				enqueue(t, p, job(1, "a"), true)
				synctest.Wait()
				if err := p.Shutdown(context.Background()); err != nil {
					t.Errorf("Shutdown: %v", err)
				}
			})
		})
	}
}

func TestRunsAtMostWorkersAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &runner{}
		p := start(t, r, queue.Config{Workers: 2, Capacity: 10})
		for iid := 1; iid <= 5; iid++ {
			enqueue(t, p, job(iid, "a"), true)
		}

		// Oldest first, two at a time, each pair once the last has returned.
		started := 0
		for _, batch := range [][]int{{1, 2}, {3, 4}, {5}} {
			synctest.Wait()
			jobs := r.jobs()
			if len(jobs) != started+len(batch) {
				t.Fatalf("%d runs started, want %d", len(jobs), started+len(batch))
			}
			got := iids(jobs[started:])
			slices.Sort(got)
			if !slices.Equal(got, batch) {
				t.Errorf("started %v, want %v", got, batch)
			}
			for _, iid := range got {
				r.release(r.last(t, mr(iid)))
			}
			started = len(jobs)
		}
		synctest.Wait()
		if n := len(r.jobs()); n != 5 {
			t.Errorf("%d runs, want 5", n)
		}
		if all, _ := r.peaks(); all != 2 {
			t.Errorf("%d runs at once, want 2", all)
		}
		// A finished run's ctx is released at once, and not with a cause that
		// would read as superseded or shut down.
		for iid := 1; iid <= 5; iid++ {
			ctx := r.last(t, mr(iid)).ctx
			if ctx.Err() == nil {
				t.Errorf("%s: ctx still live after its run returned", mr(iid))
			}
			if cause := context.Cause(ctx); errors.Is(cause, review.ErrSuperseded) || errors.Is(cause, queue.ErrShutdown) {
				t.Errorf("%s: finished run's cause = %v", mr(iid), cause)
			}
		}
	})
}

func TestNewHeadSupersedesTheRunningJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The run ignores its ctx and a second worker is idle, so a run started
		// early for the new head would overlap the first.
		var log logBuffer
		r := &runner{ignoreCtx: true}
		p := start(t, r, queue.Config{Workers: 2, Capacity: 10, Log: log.logger()})
		enqueue(t, p, job(1, "a"), true)
		synctest.Wait()
		first := r.last(t, mr(1))

		enqueue(t, p, job(1, "b"), true)
		enqueue(t, p, job(1, "c"), true)
		synctest.Wait()
		if cause := context.Cause(first.ctx); !errors.Is(cause, review.ErrSuperseded) {
			t.Errorf("running job's cause = %v, want %v", cause, review.ErrSuperseded)
		}
		if got := log.lines("superseding the running review"); len(got) != 1 {
			t.Errorf("%d superseding lines for one run, want 1:\n%s", len(got), strings.Join(got, ""))
		}
		if n := len(r.jobs()); n != 1 {
			t.Fatalf("%d runs started before the superseded one returned, want 1", n)
		}

		r.release(first)
		synctest.Wait()
		if got, want := r.jobs(), []queue.Job{job(1, "a"), job(1, "c")}; !slices.Equal(got, want) {
			t.Errorf("runs = %v, want %v", got, want)
		}
		if cause := context.Cause(r.last(t, mr(1)).ctx); cause != nil {
			t.Errorf("the newest run's ctx is done: %v", cause)
		}
		if _, perRef := r.peaks(); perRef != 1 {
			t.Errorf("%d runs of one merge request at once, want 1", perRef)
		}
	})
}

func TestEnqueueForARunningMR(t *testing.T) {
	unknown := queue.Job{Ref: mr(1), Why: "ready"} // an event that carries no head
	tests := []struct {
		name       string
		running    queue.Job
		next       []queue.Job
		wantCancel bool
		want       []queue.Job // the runs after the first
	}{
		{"same head is a redelivery", job(1, "a"), []queue.Job{job(1, "a")}, false, nil},
		{"same head forced adds a forced run", job(1, "a"), []queue.Job{forced(job(1, "a"))}, false, []queue.Job{forced(job(1, "a"))}},
		{"same head forced while forced", forced(job(1, "a")), []queue.Job{forced(job(1, "a"))}, false, nil},
		{"same head unforced while forced", forced(job(1, "a")), []queue.Job{job(1, "a")}, false, nil},
		{"unknown head waits without cancelling", job(1, "a"), []queue.Job{unknown}, false, []queue.Job{unknown}},
		{"new head supersedes", job(1, "a"), []queue.Job{job(1, "b")}, true, []queue.Job{job(1, "b")}},
		{"new head after an unknown one supersedes", job(1, "a"), []queue.Job{unknown, job(1, "b")}, true, []queue.Job{job(1, "b")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &runner{}
				// A spare worker, so a missing second run isn't for want of one.
				p := start(t, r, queue.Config{Workers: 2, Capacity: 10})
				enqueue(t, p, tt.running, true)
				synctest.Wait()
				first := r.last(t, mr(1))

				for _, j := range tt.next {
					enqueue(t, p, j, true)
				}
				synctest.Wait()
				cause := context.Cause(first.ctx)
				if tt.wantCancel && !errors.Is(cause, review.ErrSuperseded) {
					t.Errorf("running job's cause = %v, want %v", cause, review.ErrSuperseded)
				}
				if !tt.wantCancel && cause != nil {
					t.Errorf("running job cancelled: %v", cause)
				}

				r.release(first)
				synctest.Wait()
				if got := r.jobs()[1:]; !slices.Equal(got, tt.want) {
					t.Errorf("later runs = %v, want %v", got, tt.want)
				}
				if _, perRef := r.peaks(); perRef != 1 {
					t.Errorf("%d runs of one merge request at once, want 1", perRef)
				}
			})
		})
	}
}

func TestWaitingJobsMerge(t *testing.T) {
	j := func(head string, force bool, why string) queue.Job {
		return queue.Job{Ref: mr(1), Head: head, Force: force, Why: why}
	}
	tests := []struct {
		name string
		jobs []queue.Job
		want queue.Job
	}{
		{"latest known head, Force ORed, last why",
			[]queue.Job{j("a", false, "push"), j("b", true, "command"), j("", false, "ready")}, j("b", true, "ready")},
		{"unknown head filled in later",
			[]queue.Job{j("", false, "opened"), j("a", false, "push")}, j("a", false, "push")},
		{"Force stays off",
			[]queue.Job{j("a", false, "push"), j("b", false, "push"), j("c", false, "push")}, j("c", false, "push")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &runner{}
				p := start(t, r, queue.Config{Workers: 1, Capacity: 10})
				enqueue(t, p, job(9, "x"), true) // keeps the only worker busy
				synctest.Wait()
				for _, j := range tt.jobs {
					enqueue(t, p, j, true)
				}

				r.release(r.last(t, mr(9)))
				synctest.Wait()
				r.release(r.last(t, mr(1)))
				synctest.Wait()
				if got, want := r.jobs(), []queue.Job{job(9, "x"), tt.want}; !slices.Equal(got, want) {
					t.Errorf("runs = %v, want %v", got, want)
				}
			})
		})
	}
}

func TestRedeliveryOfASupersededHead(t *testing.T) {
	newer := queue.Job{Ref: mr(1), Head: "b", Why: "push"}
	tests := []struct {
		name  string
		again queue.Job // a redelivery of the head still running
		want  queue.Job
	}{
		{"keeps the newer head and why", queue.Job{Ref: mr(1), Head: "a", Why: "opened"}, newer},
		{"forced adds only Force", queue.Job{Ref: mr(1), Head: "a", Force: true, Why: "command"},
			queue.Job{Ref: mr(1), Head: "b", Force: true, Why: "push"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The superseded run keeps going, so the redelivery meets both it and
				// the waiting job for the newer head.
				r := &runner{ignoreCtx: true}
				p := start(t, r, queue.Config{Workers: 2, Capacity: 10})
				enqueue(t, p, job(1, "a"), true)
				synctest.Wait()
				first := r.last(t, mr(1))
				enqueue(t, p, newer, true)
				synctest.Wait()
				enqueue(t, p, tt.again, true)
				synctest.Wait()
				if cause := context.Cause(first.ctx); !errors.Is(cause, review.ErrSuperseded) {
					t.Errorf("running job's cause = %v, want %v", cause, review.ErrSuperseded)
				}

				r.release(first)
				synctest.Wait()
				if got, want := r.jobs(), []queue.Job{job(1, "a"), tt.want}; !slices.Equal(got, want) {
					t.Errorf("runs = %v, want %v", got, want)
				}
			})
		})
	}
}

func TestCapacityCountsWaitingMRs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &runner{}
		p := start(t, r, queue.Config{Workers: 1, Capacity: 2})
		enqueue(t, p, job(9, "x"), true)
		synctest.Wait()
		enqueue(t, p, job(1, "a"), true)
		enqueue(t, p, job(2, "a"), true)

		enqueue(t, p, job(3, "a"), false)
		enqueue(t, p, job(1, "b"), true)
		// A new head for the running MR would need a waiting place too. Refused,
		// it must leave the running job alone.
		enqueue(t, p, job(9, "y"), false)
		synctest.Wait()
		running := r.last(t, mr(9))
		if cause := context.Cause(running.ctx); cause != nil {
			t.Errorf("a refused job cancelled the running one: %v", cause)
		}

		// Once MR 1 starts, one place is free again.
		r.release(running)
		synctest.Wait()
		enqueue(t, p, job(3, "a"), true)
		for _, iid := range []int{1, 2, 3} {
			r.release(r.last(t, mr(iid)))
			synctest.Wait()
		}
		want := []queue.Job{job(9, "x"), job(1, "b"), job(2, "a"), job(3, "a")}
		if got := r.jobs(); !slices.Equal(got, want) {
			t.Errorf("runs = %v, want %v", got, want)
		}
	})
}

func TestShutdownCancelsAndDrops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log logBuffer
		r := &runner{}
		p := start(t, r, queue.Config{Workers: 1, Capacity: 10, Log: log.logger()})
		enqueue(t, p, job(1, "a"), true)
		synctest.Wait()
		enqueue(t, p, job(2, "a"), true)
		enqueue(t, p, job(3, "a"), true)
		running := r.last(t, mr(1))
		before := len(log.String())

		if err := p.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if cause := context.Cause(running.ctx); !errors.Is(cause, queue.ErrShutdown) {
			t.Errorf("running job's cause = %v, want %v", cause, queue.ErrShutdown)
		}
		enqueue(t, p, job(4, "a"), false)
		synctest.Wait()
		if got, want := r.jobs(), []queue.Job{job(1, "a")}; !slices.Equal(got, want) {
			t.Errorf("runs = %v, want %v", got, want)
		}
		logged := log.String()[before:]
		for _, ref := range []review.MRRef{mr(2), mr(3)} {
			if !strings.Contains(logged, ref.String()) {
				t.Errorf("log doesn't name the dropped %s:\n%s", ref, logged)
			}
		}
		if err := p.Shutdown(context.Background()); err != nil {
			t.Errorf("second Shutdown: %v", err)
		}
	})
}

func TestShutdownWaitsForRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &runner{ignoreCtx: true}
		p := start(t, r, queue.Config{Workers: 2, Capacity: 10})
		enqueue(t, p, job(1, "a"), true)
		synctest.Wait()
		running := r.last(t, mr(1))

		done := make(chan error, 1)
		go func() { done <- p.Shutdown(context.Background()) }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("Shutdown returned %v while a run was still going", err)
		default:
		}
		if cause := context.Cause(running.ctx); !errors.Is(cause, queue.ErrShutdown) {
			t.Errorf("running job's cause = %v, want %v", cause, queue.ErrShutdown)
		}

		r.release(running)
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Shutdown: %v", err)
			}
		default:
			t.Fatal("Shutdown still waiting after the run returned")
		}
	})
}

func TestShutdownStopsWaitingAtTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &runner{ignoreCtx: true}
		p := start(t, r, queue.Config{Workers: 1, Capacity: 10})
		enqueue(t, p, job(1, "a"), true)
		synctest.Wait()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		begin := time.Now()
		if err := p.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown = %v, want %v", err, context.DeadlineExceeded)
		}
		if took := time.Since(begin); took != 5*time.Second {
			t.Errorf("Shutdown returned after %v, want 5s", took)
		}

		// The run is still going, so a second call waits out its own deadline.
		again, cancelAgain := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelAgain()
		begin = time.Now()
		if err := p.Shutdown(again); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("second Shutdown = %v, want %v", err, context.DeadlineExceeded)
		}
		if took := time.Since(begin); took != 5*time.Second {
			t.Errorf("second Shutdown returned after %v, want 5s", took)
		}

		// Once the run returns the workers exit, and finished workers count for
		// more than the expired ctx.
		r.release(r.last(t, mr(1)))
		synctest.Wait()
		if err := p.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown after the run returned = %v, want nil", err)
		}
	})
}

func TestShutdownOfAnIdlePoolWithADoneCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		// Shutdown may see the done ctx before the workers have exited, or both at
		// once and pick either; fresh pools with several workers take each path.
		for range 20 {
			p := start(t, &runner{}, queue.Config{Workers: 4, Capacity: 1})
			if err := p.Shutdown(ctx); err != nil {
				t.Fatalf("Shutdown of an idle pool = %v, want nil", err)
			}
		}
	})
}

func TestStoppedRunIsLoggedAsStopped(t *testing.T) {
	tests := []struct {
		name string
		stop func(*testing.T, *queue.Pool)
	}{
		{"superseded", func(t *testing.T, p *queue.Pool) { enqueue(t, p, job(1, "b"), true) }},
		{"shut down", func(t *testing.T, p *queue.Pool) {
			if err := p.Shutdown(context.Background()); err != nil {
				t.Errorf("Shutdown: %v", err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log logBuffer
				r := &runner{}
				p := start(t, r, queue.Config{Workers: 1, Capacity: 10, Log: log.logger()})
				enqueue(t, p, job(1, "a"), true)
				synctest.Wait()
				tt.stop(t, p)
				synctest.Wait()

				// A stop the pool asked for is routine, so it must not read as a failure.
				stopped := log.lines("review stopped")
				if len(stopped) != 1 || !strings.Contains(stopped[0], "level=INFO") || !strings.Contains(stopped[0], "head=a") {
					t.Errorf("want one INFO \"review stopped\" line for head a; log:\n%s", log.String())
				}
				if failed := log.lines("review failed"); len(failed) != 0 {
					t.Errorf("stopped run logged as failed:\n%s", strings.Join(failed, ""))
				}
			})
		})
	}
}

func TestPanickingRunIsRecovered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log logBuffer
		r := &runner{panicHead: "bad"}
		// One worker, so the runs after the panic show it survived.
		p := start(t, r, queue.Config{Workers: 1, Capacity: 10, Log: log.logger()})
		enqueue(t, p, job(1, "bad"), true)
		synctest.Wait()
		if got := log.String(); !strings.Contains(got, "panic") {
			t.Errorf("log doesn't mention the panic:\n%s", got)
		}

		enqueue(t, p, job(2, "a"), true)
		synctest.Wait()
		r.release(r.last(t, mr(2)))
		// The MR whose run panicked must not stay marked as running.
		enqueue(t, p, job(1, "b"), true)
		synctest.Wait()
		want := []queue.Job{job(1, "bad"), job(2, "a"), job(1, "b")}
		if got := r.jobs(); !slices.Equal(got, want) {
			t.Errorf("runs = %v, want %v", got, want)
		}
	})
}

func TestFailedRunIsLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log logBuffer
		r := &runner{failHead: "bad"}
		r.free()
		p := start(t, r, queue.Config{Workers: 1, Capacity: 10, Log: log.logger()})
		enqueue(t, p, job(1, "bad"), true)
		synctest.Wait()
		enqueue(t, p, job(1, "a"), true)
		synctest.Wait()
		if got := log.String(); !strings.Contains(got, errRun.Error()) {
			t.Errorf("log doesn't give the run's error:\n%s", got)
		}
		if got, want := r.jobs(), []queue.Job{job(1, "bad"), job(1, "a")}; !slices.Equal(got, want) {
			t.Errorf("runs = %v, want %v", got, want)
		}
	})
}

func TestConcurrentEnqueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &runner{}
		r.free()
		p := start(t, r, queue.Config{Workers: 3, Capacity: 10})
		var wg sync.WaitGroup
		for iid := 1; iid <= 5; iid++ {
			wg.Go(func() {
				for head := range 20 {
					if !p.Enqueue(job(iid, strconv.Itoa(head))) {
						t.Errorf("Enqueue for %s refused", mr(iid))
					}
				}
			})
		}
		wg.Wait()
		synctest.Wait()

		all, perRef := r.peaks()
		if all > 3 {
			t.Errorf("%d runs at once, want at most 3", all)
		}
		if perRef != 1 {
			t.Errorf("%d runs of one merge request at once, want 1", perRef)
		}
		last := make(map[review.MRRef]string)
		for _, j := range r.jobs() {
			last[j.Ref] = j.Head
		}
		for iid := 1; iid <= 5; iid++ {
			if got := last[mr(iid)]; got != "19" {
				t.Errorf("%s last ran head %q, want the latest, \"19\"", mr(iid), got)
			}
		}
	})
}
