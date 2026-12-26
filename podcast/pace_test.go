package podcast_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/podcast"
	"github.com/colespringer/waxbin/source"
	"github.com/colespringer/waxbin/waxerr"
)

// audioBody is n bytes an enclosure gate takes for audio.
func audioBody(n int) []byte {
	return append(bytes.Clone(fakeAudio), make([]byte, n-len(fakeAudio))...)
}

// manualEpisode adds a show with no feed and one episode at url.
func manualEpisode(t *testing.T, svc *podcast.Service, url string) model.PID {
	t.Helper()
	ctx := context.Background()
	show, err := svc.AddManual(ctx, "By Hand", podcast.ManualOptions{})
	if err != nil {
		t.Fatalf("add show: %v", err)
	}
	ep, err := svc.AddEpisode(ctx, show.PID, model.FeedEpisode{Title: "One", EnclosureURL: url}, true)
	if err != nil {
		t.Fatalf("add episode: %v", err)
	}
	return ep.EpisodePID
}

// filesUnder lists the files below dir.
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, filepath.Base(p))
		}
		return err
	}); err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return out
}

// pacedService is a service over dir whose built-in downloads go through pace.
func pacedService(t *testing.T, cfg podcast.Config) *podcast.Service {
	t.Helper()
	return podcast.New(newTestStore(t), meta.NewReader(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// TestEnclosurePaceCountsEveryByte: the hook hears of every byte of a download, in
// stretches of at most 32 KiB.
func TestEnclosurePaceCountsEveryByte(t *testing.T) {
	t.Parallel()
	const size = 150_001
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(audioBody(size))
	}))
	t.Cleanup(srv.Close)
	var mu sync.Mutex
	total, longest := 0, 0
	svc := pacedService(t, podcast.Config{Dir: t.TempDir(), EnclosurePace: func(_ context.Context, n int) error {
		mu.Lock()
		defer mu.Unlock()
		total, longest = total+n, max(longest, n)
		return nil
	}})
	res, err := svc.Download(context.Background(), manualEpisode(t, svc, srv.URL+"/1.mp3"))
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if res.Bytes != size || total != size || longest > 32<<10 {
		t.Fatalf("downloaded %d bytes, the hook heard of %d, %d at most at once; want %d of each and 32 KiB at most",
			res.Bytes, total, longest, size)
	}
}

// TestTimeInTheEnclosurePaceIsNotSilence: a hook that holds the download longer than the
// service waits out a silent host does not end it.
func TestTimeInTheEnclosurePaceIsNotSilence(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(audioBody(4096))
	}))
	t.Cleanup(srv.Close)
	held := false
	svc := pacedService(t, podcast.Config{Dir: t.TempDir(), Timeout: 300 * time.Millisecond,
		EnclosurePace: func(context.Context, int) error {
			if !held {
				held = true
				time.Sleep(700 * time.Millisecond)
			}
			return nil
		}})
	res, err := svc.Download(context.Background(), manualEpisode(t, svc, srv.URL+"/1.mp3"))
	if err != nil || res.Bytes != 4096 {
		t.Fatalf("download = %+v (err %v), want all 4096 bytes past a hook that held it", res, err)
	}
}

// TestEnclosurePaceErrorEndsTheDownload: the hook's error is the host's own, never a
// failure of the provider, and leaves no file; a context's end is a cancellation.
func TestEnclosurePaceErrorEndsTheDownload(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(audioBody(100_000))
	}))
	t.Cleanup(srv.Close)
	closing := errors.New("the host is closing")
	for _, c := range []struct {
		name  string
		err   error
		class waxerr.Code
	}{
		{"the host's own", closing, waxerr.CodeIO},
		{"one with a class", waxerr.New(waxerr.CodeConflict, "host", "busy"), waxerr.CodeConflict},
		{"a deadline", context.DeadlineExceeded, waxerr.CodeCanceled},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			svc := pacedService(t, podcast.Config{Dir: dir, EnclosurePace: func(context.Context, int) error { return c.err }})
			_, err := svc.Download(context.Background(), manualEpisode(t, svc, srv.URL+"/1.mp3"))
			if !errors.Is(err, c.err) || waxerr.CodeOf(err) != c.class || source.IsProviderError(err) {
				t.Fatalf("download = %v (class %s, provider's %t), want the hook's error as class %s",
					err, waxerr.CodeOf(err), source.IsProviderError(err), c.class)
			}
			if left := filesUnder(t, dir); len(left) != 0 {
				t.Errorf("the ended download left %v", left)
			}
		})
	}
}

// TestInjectedProviderIsNotPaced: a provider the host supplied paces itself.
func TestInjectedProviderIsNotPaced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	yt := &source.Mock{Type: model.SourceYouTube, IdentityKey: "youtube:channel:c1",
		Feed:    &model.Feed{Title: "Chan", Episodes: []model.FeedEpisode{{Title: "One", GUID: "youtube:video:v1", EnclosureURL: "yt://v1"}}},
		Payload: audioBody(100_000)}
	svc := pacedService(t, podcast.Config{Dir: t.TempDir(), Providers: []source.Provider{yt},
		EnclosurePace: func(context.Context, int) error { return errors.New("asked about an injected provider's bytes") }})
	pod, err := svc.AddSource(ctx, "yt://c1", model.SourceYouTube, podcast.AddOptions{})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := svc.Download(ctx, episode(t, svc, pod.PID).PID); err != nil {
		t.Fatalf("download: %v", err)
	}
}
