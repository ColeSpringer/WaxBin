package tests

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/podcast"
)

// TestEnclosurePaceReachesTheDownloads: the host's Options.EnclosurePace hears of the bytes
// a download brings in.
func TestEnclosurePaceReachesTheDownloads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	body := append([]byte("\xff\xfb\x90\x64"), make([]byte, 70_000)...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	var heard atomic.Int64
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:        filepath.Join(t.TempDir(), "catalog.db"),
		Podcasts:      config.PodcastConfig{Dir: t.TempDir()},
		EnclosurePace: func(_ context.Context, n int) error { heard.Add(int64(n)); return nil },
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	show, err := lib.Podcasts().AddManual(ctx, "Paced", podcast.ManualOptions{})
	if err != nil {
		t.Fatalf("add show: %v", err)
	}
	ep, err := lib.Podcasts().AddEpisode(ctx, show.PID, model.FeedEpisode{Title: "One", EnclosureURL: srv.URL + "/1.mp3"}, true)
	if err != nil {
		t.Fatalf("add episode: %v", err)
	}
	if _, err := lib.Podcasts().Download(ctx, ep.EpisodePID); err != nil {
		t.Fatalf("download: %v", err)
	}
	if got := heard.Load(); got != int64(len(body)) {
		t.Fatalf("the hook heard of %d bytes, want %d", got, len(body))
	}
}
