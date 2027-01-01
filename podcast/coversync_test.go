package podcast_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/internal/testimage"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/podcast"
	"github.com/colespringer/waxbin/source"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
	"golang.org/x/image/bmp"
)

// testPNGBytes encodes a PNG of the given size, so a user cover is distinguishable
// from the feed's by content hash.
func testPNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{uint8(x * 8), uint8(y * 8), 90, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

// coverFixture serves a one-episode feed plus its channel image, counting requests to
// the image path. source.Mock cannot drive any of this: fetchImage goes through the
// netsafe client podcast.New builds internally, which no mock hook sees. The service runs
// on the fixture's clock, which stands still until a test moves it.
type coverFixture struct {
	svc     *podcast.Service
	store   *sqlite.Store
	logs    *syncBuffer
	feed    string
	mu      sync.Mutex
	now     time.Time
	hits    int
	status  int
	body    []byte
	mimeStr string
	art     string // the path of the feed's image, none when empty
	etag    string // the feed's validator, answered 304 when it comes back; none when empty
	guid    string // the feed's <podcast:guid>, none when empty
	onImage func() // runs as the image is asked for, when set
}

func newCoverFixture(t *testing.T) *coverFixture {
	t.Helper()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, sqlite.OpenOptions{
		Path: testcatalog.Seed(t, filepath.Join(t.TempDir(), "catalog.db")), Owner: "test",
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	f := &coverFixture{store: st, status: http.StatusOK, body: tinyPNG(t), mimeStr: "image/png", art: "/art/1.png",
		logs: &syncBuffer{}, now: time.Unix(1_700_000_000, 0)}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/feed.xml", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		guid, img, etag := "", "", f.etag
		if f.guid != "" {
			guid = "<podcast:guid>" + f.guid + "</podcast:guid>"
		}
		if f.art != "" {
			img = `<itunes:image href="` + srv.URL + f.art + `"/>`
		}
		f.mu.Unlock()
		if etag != "" {
			w.Header().Set("ETag", etag)
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = io.WriteString(w, fmt.Sprintf(`<?xml version="1.0"?>
<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"
     xmlns:podcast="https://podcastindex.org/namespace/1.0">
  <channel>
    <title>Cover Cast</title>%s
    %s
    <item>
      <title>Only Episode</title>
      <guid>ep-1</guid>
      <enclosure url="%s/1.mp3" length="9" type="audio/mpeg"/>
    </item>
  </channel>
</rss>`, guid, img, srv.URL))
	})
	mux.HandleFunc("/art/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits++
		status, body, mimeStr, onImage := f.status, f.body, f.mimeStr, f.onImage
		f.mu.Unlock()
		if onImage != nil {
			onImage()
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", mimeStr)
		_, _ = w.Write(body)
	})

	f.feed = srv.URL + "/feed.xml"
	f.restart(t)
	return f
}

// restart puts a new service over the store, as another process is.
func (f *coverFixture) restart(t *testing.T) {
	t.Helper()
	f.svc = podcast.New(f.store, meta.NewReader(), podcast.Config{Dir: t.TempDir()},
		slog.New(slog.NewTextHandler(f.logs, nil)))
	podcast.SetClock(f.svc, func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.now
	})
}

// later moves the fixture's clock on.
func (f *coverFixture) later(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// publish changes the feed: the path of its image and its validator.
func (f *coverFixture) publish(art, etag string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.art, f.etag = art, etag
}

// sync syncs the show, asserting how many image requests have been made in all.
func (f *coverFixture) sync(t *testing.T, pid model.PID, step string, hits int) {
	t.Helper()
	if _, err := f.svc.Sync(context.Background(), pid); err != nil {
		t.Fatalf("%s: sync: %v", step, err)
	}
	if got := f.imageHits(); got != hits {
		t.Fatalf("%s: %d image requests in all, want %d", step, got, hits)
	}
}

func (f *coverFixture) imageHits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits
}

// setImage replaces what the channel image URL serves, so a test can publish a picture
// no decoder here recognizes under the media type that names it.
func (f *coverFixture) setImage(body []byte, mimeStr string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body, f.mimeStr = body, mimeStr
}

func (f *coverFixture) setStatus(code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = code
}

func (f *coverFixture) subscribe(t *testing.T) model.PID {
	t.Helper()
	pod, err := f.svc.Add(context.Background(), f.feed, podcast.AddOptions{})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	return pod.PID
}

func (f *coverFixture) coverHash(t *testing.T, pid model.PID) string {
	t.Helper()
	blob, err := f.store.ResolveArt(context.Background(),
		model.EntityRef{Type: model.ArtPodcast, PID: pid}, model.ArtRoleFront, 0)
	if err != nil {
		return ""
	}
	return blob.SourceHash
}

// The deferred scenario: a locked cover must cost no fetch at all, and unlocking must
// let the feed refill it even though the feed's image URL never changed. That last half
// is what the old compare got wrong, since podcast.image_url had already advanced to
// the feed's URL while the lock skipped the attach.
func TestSyncSkipsFetchWhileCoverLocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	pid := f.subscribe(t)
	if f.imageHits() != 1 {
		t.Fatalf("subscribe made %d image requests, want 1", f.imageHits())
	}

	// A user cover, locked. Nothing about the feed changes from here on.
	user := testPNGBytes(t, 8, 8)
	if _, err := f.store.SetEntityArt(ctx, model.ArtPodcast, pid, model.ArtRoleFront, user, "", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceAll); err != nil {
		t.Fatalf("set user cover: %v", err)
	}
	locked := f.coverHash(t, pid)

	for i := range 2 {
		if _, err := f.svc.Sync(ctx, pid); err != nil {
			t.Fatalf("sync %d: %v", i+1, err)
		}
	}
	if got := f.imageHits(); got != 1 {
		t.Errorf("two syncs under a lock made %d image requests total, want the 1 from subscribe", got)
	}
	if f.coverHash(t, pid) != locked {
		t.Errorf("locked cover changed under sync")
	}

	// Unlocking releases it, and the very next sync refills from the feed.
	if _, err := f.store.SetArtLock(ctx, model.ArtPodcast, pid, model.ArtRoleFront, false, model.Attribution{}); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if _, err := f.svc.Sync(ctx, pid); err != nil {
		t.Fatalf("sync after unlock: %v", err)
	}
	if got := f.imageHits(); got != 2 {
		t.Fatalf("sync after unlock made %d image requests total, want 2", got)
	}
	if h := f.coverHash(t, pid); h == locked || h == "" {
		t.Errorf("cover after unlock = %q, want the feed's image back", h)
	}
}

// A cleared cover leaves no art_map row, so the compare reads empty and the next sync
// refills it. This is the hole in the rejected design (reinterpreting podcast.image_url
// as "where the cover came from"): nothing resets that column on a clear, so it would
// compare A against A forever and the show would stay coverless.
func TestSyncRefillsClearedCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	pid := f.subscribe(t)
	fromFeed := f.coverHash(t, pid)
	if fromFeed == "" {
		t.Fatal("subscribe attached no cover")
	}

	// Cleared without a lock, so nothing but the compare decides what happens next.
	if _, err := f.store.SetEntityArt(ctx, model.ArtPodcast, pid, model.ArtRoleFront, nil, "", model.Attribution{Source: model.SourceUser}, model.LockOf(false).By(nil), model.ForceAll); err != nil {
		t.Fatalf("clear cover: %v", err)
	}
	if f.coverHash(t, pid) != "" {
		t.Fatal("cover survived the clear")
	}

	if _, err := f.svc.Sync(ctx, pid); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := f.imageHits(); got != 2 {
		t.Errorf("sync after a clear made %d image requests total, want 2", got)
	}
	if f.coverHash(t, pid) != fromFeed {
		t.Errorf("cover after sync = %q, want the feed's %q back", f.coverHash(t, pid), fromFeed)
	}
}

// A failed fetch attaches nothing, so source_url stays as it was and a later sync tries
// again rather than deciding the cover is current.
func TestSyncRetriesAfterFailedCoverFetch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	f.setStatus(http.StatusInternalServerError)
	pid := f.subscribe(t)
	if f.imageHits() != 1 {
		t.Fatalf("subscribe made %d image requests, want 1", f.imageHits())
	}
	if f.coverHash(t, pid) != "" {
		t.Fatal("a 500 attached a cover")
	}

	f.setStatus(http.StatusOK)
	f.later(time.Hour)
	if _, err := f.svc.Sync(ctx, pid); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := f.imageHits(); got != 2 {
		t.Errorf("sync after a failed fetch made %d image requests total, want 2 (it gave up)", got)
	}
	if f.coverHash(t, pid) == "" {
		t.Error("retry attached no cover")
	}

	// And once it lands, the compare goes quiet again.
	if _, err := f.svc.Sync(ctx, pid); err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if got := f.imageHits(); got != 2 {
		t.Errorf("sync with the cover current made %d image requests total, want 2", got)
	}
}

// Re-adding a subscribed feed is a sync, and OPML import routes every entry through
// Add. A show whose cover the user locked must not pay for a full image download that
// the store then discards.
func TestReAddSkipsFetchWhileCoverLocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	pid := f.subscribe(t)
	if f.imageHits() != 1 {
		t.Fatalf("subscribe made %d image requests, want 1", f.imageHits())
	}

	user := testPNGBytes(t, 8, 8)
	if _, err := f.store.SetEntityArt(ctx, model.ArtPodcast, pid, model.ArtRoleFront, user, "", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceAll); err != nil {
		t.Fatalf("set user cover: %v", err)
	}
	locked := f.coverHash(t, pid)

	if _, err := f.svc.Add(ctx, f.feed, podcast.AddOptions{}); err != nil {
		t.Fatalf("re-add: %v", err)
	}
	if got := f.imageHits(); got != 1 {
		t.Errorf("re-add under a lock made %d image requests total, want the 1 from subscribe", got)
	}
	if f.coverHash(t, pid) != locked {
		t.Error("re-add replaced the locked cover")
	}
}

// A feed that has since published a <podcast:guid> moves its show to a new identity key
// on the re-add, so the read has to find the show by its feed URL, or a locked cover
// costs a download the store then discards. A feed declaring the Podcasting 2.0
// namespace at its old address reads a guid for the first time the same way.
func TestReAddUnderANewGUIDSkipsFetchWhileCoverLocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	pid := f.subscribe(t)
	user := testPNGBytes(t, 8, 8)
	if _, err := f.store.SetEntityArt(ctx, model.ArtPodcast, pid, model.ArtRoleFront, user, "", model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceAll); err != nil {
		t.Fatalf("set user cover: %v", err)
	}

	f.mu.Lock()
	f.guid = "cover-cast-guid"
	f.mu.Unlock()
	pod, err := f.svc.Add(ctx, f.feed, podcast.AddOptions{})
	if err != nil {
		t.Fatalf("re-add: %v", err)
	}
	if pod.PID != pid {
		t.Fatalf("re-add landed on %s, want the subscribed show %s", pod.PID, pid)
	}
	if got := f.imageHits(); got != 1 {
		t.Errorf("re-add under a new guid made %d image requests total, want the 1 from subscribe", got)
	}
}

// The same read also means a re-add whose cover is already current costs no download.
func TestReAddSkipsFetchWhenCoverCurrent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	f.subscribe(t)
	if _, err := f.svc.Add(ctx, f.feed, podcast.AddOptions{}); err != nil {
		t.Fatalf("re-add: %v", err)
	}
	if got := f.imageHits(); got != 1 {
		t.Errorf("re-add with the cover current made %d image requests total, want 1", got)
	}
}

// bmpBytes encodes a real BMP, the format a feed most often publishes a channel image
// in that the standard decoders alone would not read.
func bmpBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 9, G: 9, B: 9, A: 255})
	var buf bytes.Buffer
	if err := bmp.Encode(&buf, img); err != nil {
		t.Fatalf("bmp encode: %v", err)
	}
	return buf.Bytes()
}

// A BMP channel image used to attach nothing, and since the sync compares against the
// cover it holds rather than the URL the feed advertises, every later sync re-downloaded
// the same picture forever. It decodes now, with the dimensions that only a decoder can
// give, and the compare goes quiet.
func TestSyncAttachesBMPChannelImage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	f.setImage(bmpBytes(t, 24, 18), "image/bmp")

	pid := f.subscribe(t)
	if f.imageHits() != 1 {
		t.Fatalf("subscribe made %d image requests, want 1", f.imageHits())
	}
	attached := f.coverHash(t, pid)
	if attached == "" {
		t.Fatal("a BMP channel image attached no cover")
	}
	roles, err := f.store.ArtRoles(ctx, model.EntityRef{Type: model.ArtPodcast, PID: pid})
	if err != nil || len(roles) != 1 || roles[0].Format != "bmp" ||
		roles[0].Width != 24 || roles[0].Height != 18 {
		t.Fatalf("art roles = %+v (err %v), want one front slot, bmp 24x18", roles, err)
	}

	if _, err := f.svc.Sync(ctx, pid); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := f.imageHits(); got != 1 {
		t.Errorf("sync with the BMP cover attached made %d image requests total, want 1", got)
	}
	if f.coverHash(t, pid) != attached {
		t.Errorf("cover changed under a no-op sync")
	}
}

// What a feed says its bytes are carries no weight here, unlike a cover a person sets by
// hand with --format. A server answering image/bmp over something that is not one gets
// nothing attached, so a later sync fetches again and the show heals itself once the
// host fixes it. Trusting the header would attach the broken cover and then skip the
// fetch forever, since upsert compares the advertised URL against the one on file.
func TestSyncDiscardsMisdeclaredImage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	f.setImage(append([]byte("BM"), make([]byte, 60)...), "image/bmp")

	pid := f.subscribe(t)
	if f.coverHash(t, pid) != "" {
		t.Fatal("bytes that are not a BMP attached a cover on the feed's say-so")
	}

	f.setImage(bmpBytes(t, 12, 12), "image/bmp")
	f.later(time.Hour)
	if _, err := f.svc.Sync(ctx, pid); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := f.imageHits(); got != 2 {
		t.Errorf("sync after a discarded image made %d image requests total, want 2", got)
	}
	if f.coverHash(t, pid) == "" {
		t.Error("the show did not heal once the host served a real image")
	}
}

// TestSyncBoundsAnOversizedChannelImage: a channel image over art.MaxSourceDim is stored
// fitted to it, and the next sync, seeing the same URL, fetches nothing.
func TestSyncBoundsAnOversizedChannelImage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	f.setImage(testimage.TexturedPNG(t, art.MaxSourceDim+200, (art.MaxSourceDim+200)/20, 1), "image/png")

	pid := f.subscribe(t)
	roles, err := f.store.ArtRoles(ctx, model.EntityRef{Type: model.ArtPodcast, PID: pid})
	if err != nil || len(roles) != 1 || roles[0].Width != art.MaxSourceDim || roles[0].Height != art.MaxSourceDim/20 {
		t.Fatalf("art roles = %+v (err %v), want one front %dx%d", roles, err, art.MaxSourceDim, art.MaxSourceDim/20)
	}
	if _, err := f.svc.Sync(ctx, pid); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := f.imageHits(); got != 1 {
		t.Errorf("image requests after a no-op sync = %d, want 1", got)
	}
}

// userCover sets a picture of the user's own on the show, locked or not, and returns its
// hash.
func (f *coverFixture) userCover(t *testing.T, pid model.PID, lock bool) string {
	t.Helper()
	if _, err := f.store.SetEntityArt(context.Background(), model.ArtPodcast, pid, model.ArtRoleFront, testPNGBytes(t, 8, 8), "",
		model.Attribution{Source: model.SourceUser}, model.LockOf(lock).By(nil), model.ForceAll); err != nil {
		t.Fatalf("set a cover: %v", err)
	}
	return f.coverHash(t, pid)
}

// clearCover takes the show's cover away without locking the slot.
func (f *coverFixture) clearCover(t *testing.T, pid model.PID) {
	t.Helper()
	if _, err := f.store.SetEntityArt(context.Background(), model.ArtPodcast, pid, model.ArtRoleFront, nil, "",
		model.Attribution{Source: model.SourceUser}, model.LockOf(false).By(nil), model.ForceAll); err != nil {
		t.Fatalf("clear the cover: %v", err)
	}
}

// TestNotModifiedSyncFillsABareShow: a show whose image could not be had when it was
// subscribed gets it from a later sync though the feed never changes again, and the change
// feed says so.
func TestNotModifiedSyncFillsABareShow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	f.publish("/art/1.png", `"v1"`)
	f.setStatus(http.StatusBadGateway)
	pid := f.subscribe(t)
	f.setStatus(http.StatusOK)
	f.later(time.Hour)
	since, err := f.store.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.sync(t, pid, "an hour on", 2)
	if f.coverHash(t, pid) == "" {
		t.Fatal("the show is still bare")
	}
	changes, err := f.store.ChangesSince(ctx, since)
	if err != nil || len(changes) != 1 || changes[0].EntityType != "podcast" || changes[0].EntityPID != pid {
		t.Errorf("changes = %+v (err %v), want the show's own", changes, err)
	}
	pod, err := f.svc.Get(ctx, pid)
	if err != nil || pod.LastFetchedAt != f.now.UnixNano() || pod.ETag != `"v1"` {
		t.Errorf("the show reads as fetched at %d with %s (err %v), want %d and its validator", pod.LastFetchedAt, pod.ETag, err, f.now.UnixNano())
	}
	f.sync(t, pid, "once it is there", 2)
}

// TestNotModifiedSyncTakesAChangedImageThatFailed: the feed named another image, which
// could not be had; the old cover stands until a later sync, answered 304, brings it.
func TestNotModifiedSyncTakesAChangedImageThatFailed(t *testing.T) {
	t.Parallel()
	f := newCoverFixture(t)
	f.publish("/art/1.png", `"v1"`)
	pid := f.subscribe(t)
	old := f.coverHash(t, pid)
	f.publish("/art/2.png", `"v2"`)
	f.setImage(testPNGBytes(t, 9, 9), "image/png")
	f.setStatus(http.StatusNotFound)
	f.sync(t, pid, "the changed feed", 2)
	if f.coverHash(t, pid) != old {
		t.Fatal("an image that could not be had took the old cover away")
	}
	f.setStatus(http.StatusOK)
	f.later(time.Hour)
	f.sync(t, pid, "the 304 after it", 3)
	if got := f.coverHash(t, pid); got == old || got == "" {
		t.Errorf("cover = %q, want the image the feed names now", got)
	}
}

// TestNotModifiedSyncLeavesALockedCover: a cover the user locked is owed nothing, though it
// did not come from the feed; unlocked, it is.
func TestNotModifiedSyncLeavesALockedCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	f.publish("/art/1.png", `"v1"`)
	pid := f.subscribe(t)
	mine := f.userCover(t, pid, true)
	f.sync(t, pid, "locked", 1)
	if f.coverHash(t, pid) != mine {
		t.Fatal("the locked cover changed")
	}
	if _, err := f.store.SetArtLock(ctx, model.ArtPodcast, pid, model.ArtRoleFront, false, model.Attribution{}); err != nil {
		t.Fatal(err)
	}
	f.sync(t, pid, "unlocked", 2)
	if f.coverHash(t, pid) == mine {
		t.Error("the unlocked cover never gave way to the feed's")
	}
}

// TestSyncSpacesOutADeadImage: an image that cannot be had is asked for again after an
// hour, then twice as long each time up to a day, whether the feed changed or not, and is
// logged once. Another image is asked for at once.
func TestSyncSpacesOutADeadImage(t *testing.T) {
	t.Parallel()
	for _, etag := range []string{"", `"v1"`} {
		t.Run("etag "+etag, func(t *testing.T) {
			t.Parallel()
			f := newCoverFixture(t)
			f.publish("/art/1.png", etag)
			f.setStatus(http.StatusNotFound)
			pid := f.subscribe(t)
			hits := 1
			for _, hours := range []int{1, 2, 4, 8, 16, 24, 24} {
				f.later(time.Duration(hours)*time.Hour - time.Second)
				f.sync(t, pid, fmt.Sprintf("short of %d hours", hours), hits)
				f.later(time.Second)
				hits++
				f.sync(t, pid, fmt.Sprintf("%d hours on", hours), hits)
			}
			if got := strings.Count(f.logs.String(), "level=WARN"); got != 1 {
				t.Errorf("%d warnings for one dead image, want 1:\n%s", got, f.logs)
			}
			f.publish("/art/2.png", `"v2"`)
			hits++
			f.sync(t, pid, "another image", hits)
			if got := strings.Count(f.logs.String(), "level=WARN"); got != 2 {
				t.Errorf("%d warnings for two dead images, want 2", got)
			}
			f.later(time.Hour)
			f.setStatus(http.StatusOK)
			f.sync(t, pid, "the other image an hour on", hits+1)
			if f.coverHash(t, pid) == "" {
				t.Error("the show is still bare")
			}
			// Once had, an image lost again starts over.
			f.clearCover(t, pid)
			f.setStatus(http.StatusNotFound)
			f.sync(t, pid, "gone again", hits+2)
			f.later(time.Hour)
			f.sync(t, pid, "an hour after it went", hits+3)
			if got := strings.Count(f.logs.String(), "level=WARN"); got != 3 {
				t.Errorf("%d warnings once the image went again, want 3", got)
			}
		})
	}
}

// TestRefreshCover: the show's image is fetched on demand, whatever the wait and though the
// cover came from the same address, and the answer says whether the cover changed.
func TestRefreshCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newCoverFixture(t)
	f.publish("/art/1.png", `"v1"`)
	f.setStatus(http.StatusNotFound)
	pid := f.subscribe(t)
	refresh := func(step string, changed bool, hits int) {
		t.Helper()
		got, err := f.svc.RefreshCover(ctx, pid)
		if err != nil || got != changed || f.imageHits() != hits {
			t.Fatalf("%s: changed %t (err %v) after %d image requests, want %t after %d", step, got, err, f.imageHits(), changed, hits)
		}
	}
	_, err := f.svc.RefreshCover(ctx, pid)
	var pe *source.ProviderError
	if !errors.As(err, &pe) || pe.Status != http.StatusNotFound || f.imageHits() != 2 {
		t.Fatalf("a dead image = %v after %d requests, want the host's 404", err, f.imageHits())
	}
	f.setStatus(http.StatusOK)
	refresh("inside the wait", true, 3)
	first := f.coverHash(t, pid)
	f.clearCover(t, pid)
	f.sync(t, pid, "cleared once it was had", 4)
	refresh("the same picture", false, 5)
	f.setImage(testPNGBytes(t, 9, 9), "image/png")
	refresh("another picture at the same address", true, 6)
	second := f.coverHash(t, pid)
	if first == "" || second == first {
		t.Fatalf("covers %q then %q, want two pictures", first, second)
	}

	f.setImage([]byte("not a picture"), "image/png")
	if _, err := f.svc.RefreshCover(ctx, pid); !source.IsProviderError(err) || f.coverHash(t, pid) != second {
		t.Fatalf("bytes that are no picture = %v, want the host's failure and the cover left", err)
	}

	mine := f.userCover(t, pid, true)
	before := f.imageHits()
	if _, err := f.svc.RefreshCover(ctx, pid); !waxerr.Is(err, waxerr.CodeLocked) || f.coverHash(t, pid) != mine || f.imageHits() != before {
		t.Fatalf("a locked cover = %v, want CodeLocked with nothing fetched", err)
	}
	if _, err := f.svc.RefreshCover(ctx, model.NewPID()); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("no such show = %v, want CodeNotFound", err)
	}
	bare, err := f.svc.AddManual(ctx, "By Hand", podcast.ManualOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RefreshCover(ctx, bare.PID); !waxerr.Is(err, waxerr.CodeInvalid) || source.IsProviderError(err) {
		t.Errorf("a show that names no image = %v, want CodeInvalid", err)
	}
}

// TestACoverLockedDuringItsFetchStands: a lock that lands while the feed's image is on its
// way keeps the user's cover, which a sync takes in stride and a refresh by hand reports.
func TestACoverLockedDuringItsFetchStands(t *testing.T) {
	t.Parallel()
	f := newCoverFixture(t)
	f.publish("/art/1.png", `"v1"`)
	f.setStatus(http.StatusNotFound)
	pid := f.subscribe(t)
	f.setStatus(http.StatusOK)
	f.later(time.Hour)
	var mine string
	f.mu.Lock()
	f.onImage = func() { mine = f.userCover(t, pid, true) }
	f.mu.Unlock()
	f.sync(t, pid, "locked meanwhile", 2)
	if got := f.coverHash(t, pid); got != mine {
		t.Fatalf("cover after the sync = %q, want the user's %q", got, mine)
	}
	if _, err := f.store.SetArtLock(context.Background(), model.ArtPodcast, pid, model.ArtRoleFront, false, model.Attribution{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RefreshCover(context.Background(), pid); !waxerr.Is(err, waxerr.CodeLocked) || f.coverHash(t, pid) != mine {
		t.Fatalf("a refresh locked meanwhile = %v, want CodeLocked and the user's cover", err)
	}
	f.mu.Lock()
	f.onImage = nil
	f.mu.Unlock()
	f.sync(t, pid, "still locked", 3)
	if _, err := f.store.SetArtLock(context.Background(), model.ArtPodcast, pid, model.ArtRoleFront, false, model.Attribution{}); err != nil {
		t.Fatal(err)
	}
	f.sync(t, pid, "unlocked", 4)
	if f.coverHash(t, pid) == mine {
		t.Error("the unlocked cover never gave way to the feed's")
	}
}

// TestACanceledSyncSaysNothingOfTheImage: a sync called off while the image is on its way
// holds nothing against it.
func TestACanceledSyncSaysNothingOfTheImage(t *testing.T) {
	t.Parallel()
	f := newCoverFixture(t)
	f.publish("/art/1.png", `"v1"`)
	pid := f.subscribe(t)
	f.clearCover(t, pid)
	ctx, cancel := context.WithCancel(context.Background())
	f.mu.Lock()
	f.onImage = cancel
	f.mu.Unlock()
	if _, err := f.svc.Sync(ctx, pid); err == nil {
		t.Fatal("the canceled sync reported no error")
	}
	if strings.Contains(f.logs.String(), "level=WARN") {
		t.Errorf("the canceled sync warned:\n%s", f.logs)
	}
	f.sync(t, pid, "the next sync", 3)
	if f.coverHash(t, pid) == "" {
		t.Error("the show is still bare")
	}
}

// TestTheFeedsOwnPictureSetByHandIsFetchedOnce: a cover the user saved from the feed and set
// without a lock is theirs and the picture the feed names, so a sync that finds so has
// nothing to ask for until the show holds another, or none.
func TestTheFeedsOwnPictureSetByHandIsFetchedOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, etag := range []string{"", `"v1"`} {
		t.Run("etag "+etag, func(t *testing.T) {
			t.Parallel()
			f := newCoverFixture(t)
			f.publish("/art/1.png", etag)
			pid := f.subscribe(t)
			fromFeed := f.coverHash(t, pid)
			if _, err := f.store.SetEntityArt(ctx, model.ArtPodcast, pid, model.ArtRoleFront, f.body, "", model.Attribution{Source: model.SourceUser}, model.LockOff.By(nil), model.ForceAll); err != nil {
				t.Fatal(err)
			}
			f.sync(t, pid, "the first sync", 2)
			for range 4 {
				f.later(48 * time.Hour)
				f.sync(t, pid, "a later sync", 2)
			}
			if strings.Contains(f.logs.String(), "level=WARN") {
				t.Errorf("a picture that was had is warned about:\n%s", f.logs)
			}
			f.clearCover(t, pid)
			f.sync(t, pid, "cleared", 3)
			if f.coverHash(t, pid) != fromFeed {
				t.Error("the cleared cover did not come back from the feed")
			}
		})
	}
}

// TestTheWaitForADeadImageOutlivesTheProcess: a command run from a timer is a process a
// sync, and one asks for a dead image, and warns of it, no more often than a server does.
func TestTheWaitForADeadImageOutlivesTheProcess(t *testing.T) {
	t.Parallel()
	f := newCoverFixture(t)
	f.publish("/art/1.png", `"v1"`)
	f.setStatus(http.StatusNotFound)
	pid := f.subscribe(t)
	hits := 1
	for _, hours := range []int{1, 2, 4} {
		f.restart(t)
		f.later(time.Duration(hours)*time.Hour - time.Second)
		f.sync(t, pid, fmt.Sprintf("short of %d hours", hours), hits)
		f.restart(t)
		f.later(time.Second)
		hits++
		f.sync(t, pid, fmt.Sprintf("%d hours on", hours), hits)
	}
	if got := strings.Count(f.logs.String(), "level=WARN"); got != 1 {
		t.Errorf("%d warnings for one dead image, want 1:\n%s", got, f.logs)
	}
	// A clock set back does not hold the image off until it catches up.
	f.later(-1000 * time.Hour)
	f.sync(t, pid, "the clock set back", hits+1)
}
