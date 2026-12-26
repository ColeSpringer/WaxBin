package podcast

import (
	"context"
	"sync"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// downloads holds the one download each episode can have running, which every caller
// asking for that episode meanwhile waits for.
type downloads struct {
	mu      sync.Mutex
	running map[model.PID]*download
}

// download is one episode's download in progress. res and err are final once done closes.
type download struct {
	waiting int // callers, under downloads.mu
	cancel  context.CancelFunc
	done    chan struct{}
	res     *DownloadResult
	err     error
}

// join returns the episode's running download, starting run when there is none. The
// download runs on a context of its own with ctx's values, so it goes on for as long as
// anybody waits for it.
func (ds *downloads) join(ctx context.Context, episode model.PID, run func(context.Context) (*DownloadResult, error)) *download {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if d := ds.running[episode]; d != nil {
		d.waiting++
		return d
	}
	dctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	d := &download{waiting: 1, cancel: cancel, done: make(chan struct{})}
	if ds.running == nil {
		ds.running = map[model.PID]*download{}
	}
	ds.running[episode] = d
	go func() {
		// Deferred so a run that does not return normally still lets its callers go.
		defer func() {
			if d.res == nil && d.err == nil {
				d.err = waxerr.New(waxerr.CodeInternal, "podcast.Download", "the download did not complete")
			}
			ds.forget(episode, d)
			cancel()
			close(d.done)
		}()
		d.res, d.err = run(dctx)
	}()
	return d
}

// leave gives up one caller's wait and reports whether it was the last, which cancels the
// download. The next ask is then a download of its own.
func (ds *downloads) leave(episode model.PID, d *download) (last bool) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if d.waiting--; d.waiting > 0 {
		return false
	}
	if ds.running[episode] == d {
		delete(ds.running, episode)
	}
	d.cancel()
	return true
}

func (ds *downloads) forget(episode model.PID, d *download) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.running[episode] == d {
		delete(ds.running, episode)
	}
}
