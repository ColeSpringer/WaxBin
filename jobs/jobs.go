// Package jobs runs mutating background work under a scoped advisory lease and a
// tracked job row. A lease guarantees at most one mutating job per scope;
// heartbeats prove liveness; flock-based reclaim on Open (in store/sqlite) turns
// jobs orphaned by a crash into "crashed" without any PID check.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// Manager creates and supervises jobs for a single write owner.
type Manager struct {
	store model.JobStore
	owner string
	log   *slog.Logger

	// mu guards running, the cancel of each job Run is running, by pid, and refused, the
	// writes letting go of a scope that letGo is making again.
	mu      sync.Mutex
	running map[model.PID]context.CancelCauseFunc
	refused map[*refusedWrite]struct{}
}

// NewManager builds a job manager bound to a store and owner identity.
func NewManager(store model.JobStore, owner string, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{store: store, owner: owner, log: log,
		running: map[model.PID]context.CancelCauseFunc{}, refused: map[*refusedWrite]struct{}{}}
}

// ErrCancelRequested is the cause on the context of a job Cancel ended.
var ErrCancelRequested = errors.New("canceled on request")

// Cancel cancels the job with this pid if Run is running it here, or still writing its
// end, and reports whether it was. The job's work sees its context end with
// ErrCancelRequested as the cause; Run waits for the work to return before it records the
// ending.
func (m *Manager) Cancel(pid model.PID) bool {
	m.mu.Lock()
	cancel, ok := m.running[pid]
	m.mu.Unlock()
	if ok {
		cancel(ErrCancelRequested)
	}
	return ok
}

// Handle is the live job context passed to a job function for progress updates.
type Handle struct {
	mgr *Manager
	job *model.Job
}

// JobPID is the public id of the running job.
func (h *Handle) JobPID() model.PID { return h.job.PID }

// Heartbeat records progress (0..1) and a status message, proving liveness.
func (h *Handle) Heartbeat(ctx context.Context, progress float64, msg string) error {
	h.job.Progress = progress
	h.job.Message = msg
	h.job.HeartbeatAt = time.Now().UnixNano()
	return h.mgr.store.Heartbeat(ctx, h.job.ID, h.job.HeartbeatAt, progress, msg)
}

// SetResult attaches a JSON result summary to the job, persisted when the job is
// finalized. A server-run job records its result here so a client tailing the job
// row (which did not run the work in-process) can render the same outcome a local
// run prints. It is set in memory; Run's finalize writes it out with the terminal
// state.
func (h *Handle) SetResult(result string) { h.job.Result = result }

// SetParams writes what the job was asked to do to its row, as JSON, once the job knows it
// (a kind change resolves its targets under its lease), with no change row.
func (h *Handle) SetParams(ctx context.Context, params any) error {
	b, err := json.Marshal(params)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeInternal, "jobs.SetParams", err)
	}
	h.job.Params = string(b)
	return h.mgr.store.SaveJobParams(ctx, h.job.PID, b)
}

// Checkpoint writes the job's result so far to its row at once (SetResult waits for the
// end), so a job reclaimed after a crash still says what it did: its last checkpoint is
// its result. The job finishes with it unless SetResult replaces it. A cumulative result
// grows with the job, so a caller checkpoints on a cadence, never per unit of work.
func (h *Handle) Checkpoint(ctx context.Context, result any) error {
	b, err := json.Marshal(result)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeInternal, "jobs.Checkpoint", err)
	}
	h.job.Result = string(b)
	return h.mgr.store.SaveJobResult(ctx, h.job.PID, b)
}

// Spec names a job: its kind, the lease scope it runs under, what it targeted (see
// model.Job.TargetType; both target fields are empty for a whole-catalog pass), and what it
// was asked to do, which its row holds as JSON from its first write (model.Job.Params), nil
// for a job that records none or learns it under its lease (Handle.SetParams).
type Spec struct {
	Kind, Scope string
	TargetType  string
	TargetPID   model.PID
	Params      any
}

// Run acquires the lease for spec.Scope, creates a running job, invokes fn, then
// records the job's end and releases the lease in one write, so a job read as ended
// holds no scope and the next job in it can start at once. It returns CodeConflict if
// the scope is already leased. A run ends done, or canceled when its context was
// canceled and fn returned that cancel (CodeCanceled, or the context's own error), else
// failed. A cancel by Cancel is recorded as canceled on request, and Run then returns a
// CodeCanceled error with ReasonCancelRequested around fn's, so a caller can tell it
// from its own context ending. A panic from fn is recovered, recorded as a failed job,
// and returned as a CodeInternal error rather than propagating to the caller. The end is
// written under a cancel-free context so a canceled or panicked run still records it. An
// end the catalog does not take (a full disk) is written again in the background until
// it lands, and the job keeps its scope until then.
func (m *Manager) Run(ctx context.Context, spec Spec, fn func(context.Context, *Handle) error) (job *model.Job, err error) {
	kind := spec.Kind
	params := ""
	if spec.Params != nil {
		b, merr := json.Marshal(spec.Params)
		if merr != nil {
			return nil, waxerr.Wrap(waxerr.CodeInternal, "jobs.Run", merr)
		}
		params = string(b)
	}
	// The job holds its lease under its pid, which its end (FinishJob) lets go of.
	pid := model.NewPID()
	release, aerr := m.acquire(ctx, spec.Scope, string(pid), "jobs.Run")
	if aerr != nil {
		return nil, aerr
	}

	cleanup := context.WithoutCancel(ctx)
	jctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	now := time.Now().UnixNano()
	job = &model.Job{
		PID: pid, Kind: kind, Scope: spec.Scope, State: model.JobRunning, Owner: m.owner,
		TargetType: spec.TargetType, TargetPID: spec.TargetPID, Params: params,
		StartedAt: now, HeartbeatAt: now,
	}
	// Registered before the row is written and dropped once its end is, so a reader who
	// finds the row running can cancel the job, and one who cannot finds it finished.
	// The pid is held apart from job, which a refused row returns as nil.
	m.mu.Lock()
	m.running[pid] = cancel
	m.mu.Unlock()
	// A job with no row lets go of its registration and lease here; once the row is
	// written, its end lets go of both (finalize).
	written := false
	defer func() {
		if !written {
			m.forget(pid)
			release()
		}
	}()
	if cerr := m.store.CreateJob(ctx, job); cerr != nil {
		return nil, cerr
	}
	written = true

	// Recover a panic from fn into a returned error (and a failed job) instead of
	// letting it crash the caller.
	defer func() {
		if r := recover(); r != nil {
			err = waxerr.New(waxerr.CodeInternal, "jobs.Run", fmt.Sprintf("panic: %v", r))
			m.finalize(cleanup, job, kind, model.JobFailed, err.Error(), err)
		}
	}()

	runErr := fn(jctx, &Handle{mgr: m, job: job})
	switch {
	case runErr == nil:
		m.finalize(cleanup, job, kind, model.JobDone, "", nil)
	case jctx.Err() != nil && (waxerr.Is(runErr, waxerr.CodeCanceled) ||
		errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded)):
		if errors.Is(context.Cause(jctx), ErrCancelRequested) {
			requested := &waxerr.Error{Code: waxerr.CodeCanceled, Op: "jobs.Run", Msg: ErrCancelRequested.Error(),
				Err: runErr, Reason: ReasonCancelRequested}
			m.finalize(cleanup, job, kind, model.JobCanceled, ErrCancelRequested.Error(), requested)
			return job, requested
		}
		m.finalize(cleanup, job, kind, model.JobCanceled, "interrupted before it finished", waxerr.New(waxerr.CodeCanceled, "jobs.Run", ""))
	default:
		m.finalize(cleanup, job, kind, model.JobFailed, runErr.Error(), runErr)
	}
	return job, runErr
}

// RunLeased runs fn holding scope's lease with no job row, returning CodeConflict if
// the scope is already leased. It is Run's preamble without the tracking: a verb that
// is one step inside a user action wants the mutual exclusion but not a row in
// `waxbin jobs`, and a bulk pass calling a per-item verb would otherwise push a row
// per item through the job log.
//
// A batch pass worth showing in the log uses Run instead. The lease is released on
// every path, including a panic, which propagates rather than being converted the way
// Run converts it: there is no job row to record it against.
func (m *Manager) RunLeased(ctx context.Context, scope string, fn func(context.Context) error) error {
	release, err := m.acquire(ctx, scope, string(model.NewPID()), "jobs.RunLeased")
	if err != nil {
		return err
	}
	defer release()
	return fn(ctx)
}

// leaseWaitStep and leaseWaitTries bound RunLeasedWait's retry, at about 30s. Sized
// against the podcast scope's slowest holders, which are bulk unlink passes over a
// subscription set rather than the brief per-episode verbs; a pass larger than the
// budget still loses, which RunLeasedWait's doc states rather than pretending away.
const (
	leaseWaitStep  = 250 * time.Millisecond
	leaseWaitTries = 120
)

// RunLeasedWait is RunLeased with a bounded retry on a busy scope, for the one caller
// whose work is already paid for by the time it needs the lease (a finished download's
// commit tail) and would otherwise be discarded. Only a held lease is retried; any other
// failure to take it comes back at once.
//
// The bound is real: a holder that outlasts it still yields the held-lease conflict and
// the caller still loses its work. That is the trade against hanging behind a pass
// whose own duration is unbounded.
//
// It is unsuitable for a scope whose holders run for minutes, such as fs-mutate, where
// the backoff would only add latency before the same CodeConflict.
func (m *Manager) RunLeasedWait(ctx context.Context, scope string, fn func(context.Context) error) error {
	holder := string(model.NewPID())
	for try := 1; ; try++ {
		release, err := m.acquire(ctx, scope, holder, "jobs.RunLeasedWait")
		if err == nil {
			defer release()
			return fn(ctx)
		}
		// The last try's conflict is the answer, with no wait after it.
		if !IsLeaseHeld(err) || try == leaseWaitTries {
			return err
		}
		select {
		case <-ctx.Done():
			return waxerr.FromContext("jobs.RunLeasedWait", ctx.Err(), waxerr.CodeIO)
		case <-time.After(leaseWaitStep):
		}
	}
}

// ReasonLeaseHeld is the reason on the CodeConflict a runner returns when another job
// holds its scope.
const ReasonLeaseHeld waxerr.Reason = "lease_held"

// ReasonCancelRequested is the reason on the CodeCanceled error Run returns, and on the
// row it records, for a job Cancel ended.
const ReasonCancelRequested waxerr.Reason = "cancel_requested"

// LeaseHeldError is the cause of a held-lease conflict, naming the scope. It stays in
// process; a proxied conflict carries ReasonLeaseHeld alone.
type LeaseHeldError struct{ Scope string }

func (e *LeaseHeldError) Error() string { return "another job holds scope " + e.Scope }

// IsLeaseHeld reports whether err is a held-lease conflict, in process or proxied.
func IsLeaseHeld(err error) bool { return waxerr.ReasonOf(err) == ReasonLeaseHeld }

// acquire takes scope's lease for holder and returns the release func, or CodeConflict.
// The one lease-taking path, shared by all three runners, so the acquire/release pairing
// and the cancel-free release context cannot drift between them. Run releases through it
// only while its job has no row; after that the job's end (FinishJob) drops the lease.
func (m *Manager) acquire(ctx context.Context, scope, holder, op string) (func(), error) {
	ok, err := m.store.AcquireLease(ctx, scope, holder)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &waxerr.Error{Code: waxerr.CodeConflict, Op: op, Err: &LeaseHeldError{Scope: scope}, Reason: ReasonLeaseHeld}
	}
	cleanup := context.WithoutCancel(ctx)
	return func() {
		m.letGo(cleanup, func(ctx context.Context) error { return m.store.ReleaseLease(ctx, scope, holder) }, nil,
			"lease release", "scope", scope)
	}, nil
}

// finalize stamps a job's terminal state, with the class and reason of the error that
// ended it, if any, writes it with the release of the job's lease (letGo), and then drops
// the job's registration. A job that did not finish keeps the progress it reached.
func (m *Manager) finalize(ctx context.Context, job *model.Job, kind string, state model.JobState, errMsg string, cause error) {
	fin := time.Now().UnixNano()
	job.HeartbeatAt, job.FinishedAt = fin, fin
	if state == model.JobDone {
		job.Progress = 1
	}
	job.State, job.Error = state, errMsg
	job.ErrorCode, job.ErrorReason = "", ""
	if cause != nil {
		job.ErrorCode, job.ErrorReason = waxerr.CodeOf(cause), waxerr.ReasonOf(cause)
	}
	final := *job
	m.letGo(ctx, func(ctx context.Context) error { return m.store.FinishJob(ctx, &final) },
		func() { m.forget(final.PID) }, "job end", "kind", kind)
}

// retryStep is the wait before a refused write is made again, doubled after each refusal
// up to retryMax.
const (
	retryStep = time.Second
	retryMax  = time.Minute
)

// refusedWrite is a write letting go of a scope that the catalog refused.
type refusedWrite struct{ write func(context.Context) error }

// letGo makes write, which lets go of a scope (a job's end or a lease release), then runs
// done, if any. A write the catalog refuses (a full disk) is made again in the background
// until it lands, so the scope comes free once the catalog takes writes again rather than
// at its next open, and done waits for it; it is given up once the store is closed, whose
// next open reclaims what it held. Such a write changes nothing once it has landed, so
// the retry and Flush may both make it.
func (m *Manager) letGo(ctx context.Context, write func(context.Context) error, done func(), what string, args ...any) {
	log := m.log.With(args...)
	end := func() {
		if done != nil {
			done()
		}
	}
	err := write(ctx)
	if err == nil || waxerr.Is(err, waxerr.CodeUnsupported) {
		if err != nil {
			log.Warn(what+" refused", "err", err)
		}
		end()
		return
	}
	log.Warn(what+" refused; making it again until it lands", "err", err)
	w := &refusedWrite{write: write}
	m.mu.Lock()
	m.refused[w] = struct{}{}
	m.mu.Unlock()
	go func() {
		defer end()
		defer func() {
			m.mu.Lock()
			delete(m.refused, w)
			m.mu.Unlock()
		}()
		for try, wait := 1, retryStep; ; try, wait = try+1, min(2*wait, retryMax) {
			time.Sleep(wait)
			switch err := write(ctx); {
			case err == nil:
				log.Info(what + " landed after a retry")
				return
			case waxerr.Is(err, waxerr.CodeUnsupported):
				return
			case try%10 == 0:
				log.Warn(what+" still refused", "tries", try, "err", err)
			}
		}
	}()
}

// Flush makes once more each write letting go of a scope that the catalog refused, for a
// caller about to close the store, so a job's end that can land now is not left for the
// next open to reclaim as crashed.
func (m *Manager) Flush(ctx context.Context) {
	m.mu.Lock()
	writes := make([]*refusedWrite, 0, len(m.refused))
	for w := range m.refused {
		writes = append(writes, w)
	}
	m.mu.Unlock()
	for _, w := range writes {
		_ = w.write(ctx)
	}
}

// forget drops a job's registration with Cancel.
func (m *Manager) forget(pid model.PID) {
	m.mu.Lock()
	delete(m.running, pid)
	m.mu.Unlock()
}

// List returns recent jobs, newest first.
func (m *Manager) List(ctx context.Context, limit int) ([]*model.Job, error) {
	return m.store.ListJobs(ctx, limit)
}
