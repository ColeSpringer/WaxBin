package jobs

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// memStore keeps leases and job states in memory as the catalog does, and refuses the
// writes queued in refuse, by method, before it takes them, as a catalog on a full disk
// does.
type memStore struct {
	model.JobStore
	mu     sync.Mutex
	leases map[string]string // scope to holder
	states map[model.PID]model.JobState
	refuse map[string][]error
	calls  map[string]int
}

func newMemStore(refuse map[string][]error) *memStore {
	return &memStore{leases: map[string]string{}, states: map[model.PID]model.JobState{}, refuse: refuse, calls: map[string]int{}}
}

// refused counts a call to method and returns the refusal queued for it, if any. The
// caller holds mu.
func (s *memStore) refused(method string) error {
	s.calls[method]++
	q := s.refuse[method]
	if len(q) == 0 {
		return nil
	}
	s.refuse[method] = q[1:]
	return q[0]
}

func (s *memStore) AcquireLease(_ context.Context, scope, holder string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, held := s.leases[scope]; held {
		return false, nil
	}
	s.leases[scope] = holder
	return true, nil
}

func (s *memStore) ReleaseLease(_ context.Context, scope, holder string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refused("release"); err != nil {
		return err
	}
	if s.leases[scope] == holder {
		delete(s.leases, scope)
	}
	return nil
}

func (s *memStore) CreateJob(_ context.Context, j *model.Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refused("create"); err != nil {
		return err
	}
	s.states[j.PID] = j.State
	return nil
}

func (s *memStore) FinishJob(_ context.Context, j *model.Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refused("finish"); err != nil {
		return err
	}
	if s.states[j.PID] != model.JobRunning {
		return nil
	}
	s.states[j.PID] = j.State
	if s.leases[j.Scope] == string(j.PID) {
		delete(s.leases, j.Scope)
	}
	return nil
}

func (s *memStore) state(pid model.PID) model.JobState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.states[pid]
}

func (s *memStore) held(scope string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.leases[scope]
	return ok
}

func (s *memStore) count(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[method]
}

var (
	diskFull    = waxerr.New(waxerr.CodeIO, "store", "database or disk is full")
	storeClosed = waxerr.New(waxerr.CodeUnsupported, "store.writeTx", "store is closed")
	noWork      = func(context.Context, *Handle) error { return nil }
	scan        = Spec{Kind: "scan", Scope: "fs-mutate"}
	organize    = Spec{Kind: "organize", Scope: "fs-mutate"}
)

func memManager(st *memStore) *Manager {
	return NewManager(st, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// TestARefusedEndLandsOnceTheCatalogTakesIt: a job whose end the catalog refuses keeps its
// scope and stays cancelable here while the end is made again, and lets go of both once
// it lands, with no restart.
func TestARefusedEndLandsOnceTheCatalogTakesIt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := newMemStore(map[string][]error{"finish": {diskFull, diskFull, diskFull}})
		m := memManager(st)
		job, err := m.Run(ctx, scan, noWork)
		if err != nil || job.State != model.JobDone {
			t.Fatalf("Run = %+v, %v; want the work's own outcome", job, err)
		}
		if _, err := m.Run(ctx, organize, noWork); !IsLeaseHeld(err) {
			t.Errorf("next job = %v, want it refused while the first job's end is unwritten", err)
		}
		if !m.Cancel(job.PID) {
			t.Error("Cancel = false while the job's end is being made")
		}
		time.Sleep(retryMax)
		synctest.Wait()
		if st.state(job.PID) != model.JobDone || st.held("fs-mutate") || st.count("finish") != 4 {
			t.Fatalf("after the retries: %s, held %v, %d writes; want it done and free at the fourth",
				st.state(job.PID), st.held("fs-mutate"), st.count("finish"))
		}
		if m.Cancel(job.PID) {
			t.Error("Cancel = true once the job's end landed")
		}
		if _, err := m.Run(ctx, organize, noWork); err != nil {
			t.Fatalf("next job = %v, want it run", err)
		}
	})
}

// TestARefusedEndStopsWhenTheStoreCloses: an end is not made again once the store is
// closed, whose next open reclaims the job.
func TestARefusedEndStopsWhenTheStoreCloses(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		st := newMemStore(map[string][]error{"finish": {diskFull, storeClosed, diskFull}})
		m := memManager(st)
		job, _ := m.Run(context.Background(), scan, noWork)
		time.Sleep(retryMax)
		synctest.Wait()
		if n := st.count("finish"); n != 2 {
			t.Fatalf("%d writes, want none after the store closed", n)
		}
		if m.Cancel(job.PID) {
			t.Error("Cancel = true after the store closed")
		}
	})
}

// TestARefusedReleaseLandsOnceTheCatalogTakesIt: a job whose row the catalog refuses, and
// then its lease's release too, does not hold its scope until the next open: the release
// is made again until it lands.
func TestARefusedReleaseLandsOnceTheCatalogTakesIt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := newMemStore(map[string][]error{"create": {diskFull}, "release": {diskFull, diskFull}})
		m := memManager(st)
		if job, err := m.Run(ctx, scan, noWork); job != nil || err != diskFull {
			t.Errorf("Run = %+v, %v; want the refused row's error", job, err)
		}
		if !st.held("fs-mutate") {
			t.Error("scope free before its release landed")
		}
		time.Sleep(retryMax)
		synctest.Wait()
		if st.held("fs-mutate") || st.count("release") != 3 {
			t.Fatalf("after the retries: held %v, %d releases; want it free at the third", st.held("fs-mutate"), st.count("release"))
		}
		if _, err := m.Run(ctx, organize, noWork); err != nil {
			t.Fatalf("next job = %v, want it run", err)
		}
	})
}

// TestFlushMakesARefusedEndAtOnce: a caller about to close the store gets a refused end
// written now rather than left for the next open to reclaim as crashed, and the retry
// that follows changes nothing.
func TestFlushMakesARefusedEndAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := newMemStore(map[string][]error{"finish": {diskFull}})
		m := memManager(st)
		job, _ := m.Run(ctx, scan, noWork)
		m.Flush(ctx)
		if st.state(job.PID) != model.JobDone || st.held("fs-mutate") {
			t.Errorf("after the flush: %s, held %v; want it done and free", st.state(job.PID), st.held("fs-mutate"))
		}
		time.Sleep(retryMax)
		synctest.Wait()
		if st.state(job.PID) != model.JobDone || m.Cancel(job.PID) {
			t.Fatalf("after the retry: %s, cancelable %v; want it done and forgotten", st.state(job.PID), m.Cancel(job.PID))
		}
	})
}
