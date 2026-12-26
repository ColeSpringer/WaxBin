package podcast_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/podcast"
	"github.com/colespringer/waxbin/source"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
)

// heldEnclosure serves an enclosure whose second half waits for release, counting the
// requests that asked for it and the ones the client hung up on.
type heldEnclosure struct {
	url           string
	body          []byte
	release       chan struct{}
	asked, hungUp atomic.Int32
}

func newHeldEnclosure(t *testing.T) *heldEnclosure {
	t.Helper()
	h := &heldEnclosure{body: audioBody(200_000), release: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.asked.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(h.body[:len(h.body)/2])
		w.(http.Flusher).Flush()
		select {
		case <-h.release:
			_, _ = w.Write(h.body[len(h.body)/2:])
		case <-r.Context().Done():
			h.hungUp.Add(1)
		}
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL + "/1.mp3"
	return h
}

type downloaded struct {
	res *podcast.DownloadResult
	err error
}

// startDownload downloads the episode in the background, returning once it is one of
// waiting callers.
func startDownload(t *testing.T, ctx context.Context, svc *podcast.Service, ep model.PID, waiting int) <-chan downloaded {
	t.Helper()
	out := make(chan downloaded, 1)
	go func() {
		res, err := svc.Download(ctx, ep)
		out <- downloaded{res, err}
	}()
	waitWaiters(t, svc, ep, waiting)
	return out
}

func waitWaiters(t *testing.T, svc *podcast.Service, ep model.PID, n int) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); podcast.DownloadWaiters(svc, ep) != n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d callers wait for the download, want %d", podcast.DownloadWaiters(svc, ep), n)
		}
	}
}

// receive waits for a download started in the background.
func receive(t *testing.T, step string, ch <-chan downloaded) downloaded {
	t.Helper()
	select {
	case d := <-ch:
		return d
	case <-time.After(20 * time.Second):
		t.Fatalf("%s never returned", step)
		return downloaded{}
	}
}

// wantWhole asserts the download brought in the whole body as the only file under dir.
func wantWhole(t *testing.T, h *heldEnclosure, dir string, d downloaded) {
	t.Helper()
	if d.err != nil {
		t.Fatalf("download: %v", d.err)
	}
	got, err := os.ReadFile(d.res.Path)
	if err != nil || !slices.Equal(got, h.body) || d.res.Bytes != int64(len(h.body)) {
		t.Fatalf("the file holds %d bytes (reported %d, err %v), want the %d served", len(got), d.res.Bytes, err, len(h.body))
	}
	if files := filesUnder(t, dir); len(files) != 1 {
		t.Errorf("files after the download = %v, want the episode alone", files)
	}
}

// TestTwoDownloadsOfAnEpisodeAreOne: a second caller waits for the download already
// running, and both get its answer.
func TestTwoDownloadsOfAnEpisodeAreOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHeldEnclosure(t)
	svc, _, dir := newTestService(t)
	ep := manualEpisode(t, svc, h.url)
	first := startDownload(t, ctx, svc, ep, 1)
	second := startDownload(t, ctx, svc, ep, 2)
	close(h.release)
	a, b := receive(t, "the first", first), receive(t, "the second", second)
	wantWhole(t, h, dir, a)
	wantWhole(t, h, dir, b)
	if a.res.FilePID != b.res.FilePID || a.res == b.res || h.asked.Load() != 1 {
		t.Errorf("answers %+v and %+v after %d requests, want one download told to each", a.res, b.res, h.asked.Load())
	}
	// Once it is over, an ask is a download of its own.
	if d := receive(t, "the third", startDownload(t, ctx, svc, ep, 0)); d.err != nil || h.asked.Load() != 2 {
		t.Errorf("a later download made %d requests in all (err %v), want 2", h.asked.Load(), d.err)
	}
}

// TestALeavingCallerDoesNotEndTheDownload: whoever stops waiting returns at once, the one
// who asked first included, and the download goes on for the other.
func TestALeavingCallerDoesNotEndTheDownload(t *testing.T) {
	t.Parallel()
	for _, leaves := range []string{"first", "second"} {
		t.Run(leaves, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			h := newHeldEnclosure(t)
			svc, _, dir := newTestService(t)
			ep := manualEpisode(t, svc, h.url)
			gone, cancel := context.WithCancel(ctx)
			defer cancel()
			ctxs := map[string]context.Context{"first": ctx, "second": ctx}
			ctxs[leaves] = gone
			calls := map[string]<-chan downloaded{"first": startDownload(t, ctxs["first"], svc, ep, 1)}
			calls["second"] = startDownload(t, ctxs["second"], svc, ep, 2)
			cancel()
			if d := receive(t, "the canceled call", calls[leaves]); !waxerr.Is(d.err, waxerr.CodeCanceled) || source.IsProviderError(d.err) {
				t.Fatalf("the canceled call = %+v (err %v), want a cancellation", d.res, d.err)
			}
			close(h.release)
			delete(calls, leaves)
			for _, ch := range calls {
				wantWhole(t, h, dir, receive(t, "the call still waiting", ch))
			}
			if h.asked.Load() != 1 || h.hungUp.Load() != 0 {
				t.Errorf("%d requests, %d cut, want the one, whole", h.asked.Load(), h.hungUp.Load())
			}
		})
	}
}

// TestADownloadEndsWithItsLastCaller: once nobody waits, the download stops, its partial
// file is gone by the time the last call returns, and the next ask starts afresh.
func TestADownloadEndsWithItsLastCaller(t *testing.T) {
	t.Parallel()
	h := newHeldEnclosure(t)
	svc, _, dir := newTestService(t)
	ep := manualEpisode(t, svc, h.url)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Hour))
	defer cancel()
	first := startDownload(t, ctx, svc, ep, 1)
	second := startDownload(t, ctx, svc, ep, 2)
	cancel()
	for _, ch := range []<-chan downloaded{first, second} {
		if d := receive(t, "a canceled call", ch); !waxerr.Is(d.err, waxerr.CodeCanceled) {
			t.Fatalf("a canceled call = %+v (err %v), want a cancellation", d.res, d.err)
		}
	}
	if left := filesUnder(t, dir); len(left) != 0 {
		t.Errorf("the canceled download left %v", left)
	}
	close(h.release)
	wantWhole(t, h, dir, receive(t, "the next download", startDownload(t, context.Background(), svc, ep, 0)))
}

// TestAnEndingDownloadIsNotJoined: a caller who comes while a called-off download is still
// winding down gets one of their own.
func TestAnEndingDownloadIsNotJoined(t *testing.T) {
	t.Parallel()
	slow := make(chan struct{})
	var asked atomic.Int32
	yt := &source.Mock{Type: model.SourceYouTube, IdentityKey: "youtube:channel:c1",
		Feed:    &model.Feed{Title: "Chan", Episodes: []model.FeedEpisode{{Title: "One", GUID: "youtube:video:v1", EnclosureURL: "yt://v1"}}},
		Payload: audioBody(1000)}
	yt.FetchFunc = func(ctx context.Context, req source.FetchRequest, w io.Writer) (*source.FetchResult, error) {
		if asked.Add(1) == 1 {
			<-slow // a tool that takes its time to stop
			return nil, ctx.Err()
		}
		return (&source.Mock{Payload: yt.Payload}).Fetch(ctx, req, w)
	}
	svc, _, dir := newTestService(t, yt)
	pod, err := svc.AddSource(context.Background(), "yt://c1", model.SourceYouTube, podcast.AddOptions{})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	ep := episode(t, svc, pod.PID).PID
	ctx, cancel := context.WithCancel(context.Background())
	first := startDownload(t, ctx, svc, ep, 1)
	for asked.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	waitWaiters(t, svc, ep, 0)
	second := receive(t, "the second", startDownload(t, context.Background(), svc, ep, 0))
	close(slow)
	if d := receive(t, "the first", first); !waxerr.Is(d.err, waxerr.CodeCanceled) {
		t.Errorf("the called-off download = %+v (err %v), want a cancellation", d.res, d.err)
	}
	if second.err != nil || second.res.Bytes != 1000 {
		t.Fatalf("the second download = %+v (err %v), want its own 1000 bytes", second.res, second.err)
	}
	if files := filesUnder(t, dir); len(files) != 1 {
		t.Errorf("files = %v, want the episode alone", files)
	}
}

// TestADownloadClearsWhatAKilledOneLeft: the partial files of downloads cut off with their
// process are removed by the show's next download, once they are old enough that no process
// can still be writing them. What is no partial file of a download's is left.
func TestADownloadClearsWhatAKilledOneLeft(t *testing.T) {
	t.Parallel()
	h := newHeldEnclosure(t)
	close(h.release)
	svc, _, dir := newTestService(t)
	ep := manualEpisode(t, svc, h.url)
	show := filepath.Join(dir, "By Hand")
	if err := os.MkdirAll(show, 0o755); err != nil {
		t.Fatal(err)
	}
	other := string(model.NewPID())
	partial := func(ep string) string { return ep + "-1.mp3." + string(model.NewPID()) + ".part" }
	fresh, foreign, kept := partial(string(ep)), "notes.part", other+"-my.song.part"
	for name, age := range map[string]time.Duration{
		partial(string(ep)): 2 * time.Hour, partial(other): 2 * time.Hour,
		fresh: time.Minute, foreign: 2 * time.Hour, kept: 2 * time.Hour,
	} {
		path := filepath.Join(show, name)
		if err := os.WriteFile(path, []byte("cut off"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, time.Now().Add(-age), time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	res, err := svc.Download(context.Background(), ep)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	left := filesUnder(t, dir)
	want := []string{filepath.Base(res.Path), fresh, foreign, kept}
	slices.Sort(left)
	slices.Sort(want)
	if !slices.Equal(left, want) {
		t.Errorf("files after the download = %v, want %v", left, want)
	}
	if info, err := os.Stat(res.Path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm()&0o044 == 0) {
		t.Errorf("the episode's file is %v (err %v), want one others can read", info.Mode(), err)
	}
}

// TestAPanickingProviderEndsTheDownload: a provider that panics fails the download, for
// everybody waiting, and does not hold up the next one.
func TestAPanickingProviderEndsTheDownload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	yt := &source.Mock{Type: model.SourceYouTube, IdentityKey: "youtube:channel:c1",
		Feed:    &model.Feed{Title: "Chan", Episodes: []model.FeedEpisode{{Title: "One", GUID: "youtube:video:v1", EnclosureURL: "yt://v1"}}},
		Payload: []byte("audio")}
	yt.FetchFunc = func(context.Context, source.FetchRequest, io.Writer) (*source.FetchResult, error) { panic("lost") }
	svc, _, dir := newTestService(t, yt)
	pod, err := svc.AddSource(ctx, "yt://c1", model.SourceYouTube, podcast.AddOptions{})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	ep := episode(t, svc, pod.PID).PID
	if _, err := svc.Download(ctx, ep); !waxerr.Is(err, waxerr.CodeInternal) {
		t.Fatalf("a panicking provider = %v, want an internal error", err)
	}
	if left := filesUnder(t, dir); len(left) != 0 {
		t.Errorf("the panic left %v", left)
	}
	if open := openUnder(dir); len(open) != 0 {
		t.Errorf("the panic left %v open", open)
	}
	yt.FetchFunc = nil
	if _, err := svc.Download(ctx, ep); err != nil {
		t.Fatalf("the download after it: %v", err)
	}
}

// openUnder lists the files below dir this process holds open, where the system says.
func openUnder(dir string) []string {
	var out []string
	fds, _ := os.ReadDir("/proc/self/fd")
	for _, fd := range fds {
		if at, err := os.Readlink("/proc/self/fd/" + fd.Name()); err == nil && strings.HasPrefix(at, dir) {
			out = append(out, at)
		}
	}
	return out
}

// TestAPausedDownloadKeepsItsPartialFile: a download that writes nothing for hours, held by
// a host's pace or a source slow to answer, is no leftover to another download of the show.
func TestAPausedDownloadKeepsItsPartialFile(t *testing.T) {
	t.Parallel()
	db, dir := filepath.Join(t.TempDir(), "catalog.db"), t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st, err := sqlite.Open(ctx, sqlite.OpenOptions{Path: testcatalog.Seed(t, db), Owner: "test"})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer st.Close()
		yt := &source.Mock{Type: model.SourceYouTube, IdentityKey: "youtube:channel:c1", Payload: audioBody(1000),
			Feed: &model.Feed{Title: "Chan", Episodes: []model.FeedEpisode{
				{Title: "Slow", GUID: "youtube:video:v1", EnclosureURL: "yt://slow"}, {Title: "Quick", GUID: "youtube:video:v2", EnclosureURL: "yt://quick"}}}}
		began := make(chan struct{})
		yt.FetchFunc = func(ctx context.Context, req source.FetchRequest, w io.Writer) (*source.FetchResult, error) {
			if req.URL == "yt://slow" {
				close(began)
				time.Sleep(5 * time.Hour)
			}
			return (&source.Mock{Payload: yt.Payload}).Fetch(ctx, req, w)
		}
		svc := podcast.New(st, meta.NewReader(), podcast.Config{Dir: dir, Providers: []source.Provider{yt}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		pod, err := svc.AddSource(ctx, "yt://c1", model.SourceYouTube, podcast.AddOptions{})
		if err != nil {
			t.Fatalf("add: %v", err)
		}
		eps, err := svc.Episodes(ctx, pod.PID, 0)
		if err != nil || len(eps) != 2 {
			t.Fatalf("episodes = %d (err %v)", len(eps), err)
		}
		if eps[0].Title != "Slow" {
			eps[0], eps[1] = eps[1], eps[0]
		}
		slow := make(chan downloaded, 1)
		go func() {
			res, err := svc.Download(ctx, eps[0].PID)
			slow <- downloaded{res, err}
		}()
		<-began
		// The file carries the machine's time; put it on the test's.
		for _, name := range filesUnder(t, dir) {
			if err := os.Chtimes(filepath.Join(dir, "Chan", name), time.Now(), time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(3 * time.Hour)
		if _, err := svc.Download(ctx, eps[1].PID); err != nil {
			t.Fatalf("the other episode: %v", err)
		}
		if d := <-slow; d.err != nil {
			t.Fatalf("the paused download: %v", d.err)
		}
	})
}

// leavePartial writes a partial file an episode's download left two hours ago.
func leavePartial(t *testing.T, folder string, ep model.PID) string {
	t.Helper()
	path := filepath.Join(folder, string(ep)+"-1.mp3."+string(model.NewPID())+".part")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("cut off"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestASyncClearsWhatAKilledDownloadLeft: a show nobody downloads from any more gives up its
// partial files at a sync, a show with no feed included.
func TestASyncClearsWhatAKilledDownloadLeft(t *testing.T) {
	t.Parallel()
	svc, _, dir := newTestService(t)
	leavePartial(t, filepath.Join(dir, "By Hand"), manualEpisode(t, svc, "http://example.invalid/1.mp3"))
	if _, err := svc.SyncAll(context.Background()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if left := filesUnder(t, dir); len(left) != 0 {
		t.Errorf("the sync left %v", left)
	}
}

// TestRemovingAShowTakesItsPartialFiles: unsubscribing removes the partial files of the
// show's own episodes, however new, and the folder, but nothing of another show that files
// under the same title.
func TestRemovingAShowTakesItsPartialFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc, _, dir := newTestService(t)
	folder := filepath.Join(dir, "By Hand")
	gone, kept := manualEpisode(t, svc, "http://example.invalid/1.mp3"), manualEpisode(t, svc, "http://example.invalid/2.mp3")
	leavePartial(t, folder, gone)
	other := leavePartial(t, folder, kept)
	show := func(ep model.PID) model.PID {
		t.Helper()
		d, err := svc.Episode(ctx, ep)
		if err != nil {
			t.Fatal(err)
		}
		return d.Episode.PodcastPID
	}
	if err := svc.Remove(ctx, show(gone)); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if left := filesUnder(t, dir); !slices.Equal(left, []string{filepath.Base(other)}) {
		t.Errorf("files left = %v, want the other show's alone", left)
	}
	if err := svc.Remove(ctx, show(kept)); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Errorf("the emptied folder still stands (err %v)", err)
	}
}
