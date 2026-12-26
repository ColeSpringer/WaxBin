package enrich_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testfpcalc"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/store/sqlite"
)

// A MusicBrainz that is busy, unreachable or refuses the client answers nothing about the
// target it was asked for. These hold a pass to that: it asks a busy one again, leaves what
// went unanswered as it was, and goes on without one that keeps failing.

// refusing is m behind a gate: refuse sees each request with its number, from 1, and answers
// it itself when it returns true.
func refusing(t *testing.T, m *mbMock, refuse func(n int, w http.ResponseWriter, r *http.Request) bool) *httptest.Server {
	t.Helper()
	n := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if !refuse(n, w, r) {
			m.server.Config.Handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// status refuses a request with one, naming a wait when after is not empty.
func status(w http.ResponseWriter, code int, after string) bool {
	if after != "" {
		w.Header().Set("Retry-After", after)
	}
	w.WriteHeader(code)
	return true
}

func busyService(st enrich.Store, mbURL string, patience time.Duration, log *slog.Logger, providers ...enrich.Provider) *enrich.Service {
	svc := enrich.New(st, enrich.Config{
		Contact: "test@example.com", MatchReleases: true, MinRequestInterval: time.Millisecond,
		RetryMissesAfter: retryWindow, MusicBrainzBaseURL: mbURL, Providers: providers,
	}, log)
	enrich.SetBusyPatience(svc, patience)
	return svc
}

// seedReleaseBook persists an audiobook tagged with a MusicBrainz release id.
func seedReleaseBook(t *testing.T, st *sqlite.Store, libID int64, title, mbid string) {
	t.Helper()
	path := "/lib/books/" + title + ".m4b"
	if _, err := st.PutScannedBook(context.Background(), model.PutScannedBookInput{
		LibraryID: libID,
		File: model.File{
			Path: []byte(path), DisplayPath: path, RelPath: []byte(filepath.Base(path)),
			Kind: model.FileAudio, Size: 100, MTimeNS: 1, DurationMS: 600000,
			ContentHash: "c-" + title, EssenceHash: "e-" + title, ScanState: model.ScanIndexed,
		},
		Item: model.PlayableItem{Kind: model.KindBook, State: model.StatePresent, Title: title, IdentityKey: "essence:e-" + title},
		Book: model.Book{Author: "Author", AuthorSort: "author", Authors: []string{"Author"}, MBID: mbid},
	}); err != nil {
		t.Fatalf("put %s: %v", title, err)
	}
}

// identityMarkers counts the markers the MusicBrainz phases left.
func identityMarkers(t *testing.T, dbPath string) int {
	t.Helper()
	return scalarInt(t, roDB(t, dbPath), "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type IN ('artist', 'release_group', 'album', 'book')")
}

// TestABusyMusicBrainzIsAskedAgain: a lookup turned away for coming too often is asked again
// once the wait its answer named is over, or at the usual pace when it named none.
func TestABusyMusicBrainzIsAskedAgain(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		code  int
		after string
		wait  time.Duration
	}{
		{"a 503 naming a wait", http.StatusServiceUnavailable, "1", time.Second},
		{"a 429 naming none", http.StatusTooManyRequests, "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, _, lib := openStore(t)
			seedTracks(t, st, lib.ID, 1)
			var refused, again time.Time
			mb := refusing(t, manyNamesMB(t), func(n int, w http.ResponseWriter, r *http.Request) bool {
				switch n {
				case 1:
					refused = time.Now()
					return status(w, c.code, c.after)
				case 2:
					again = time.Now()
				}
				return false
			})
			res, err := busyService(st, mb.URL, 20*time.Second, nil).Run(context.Background(),
				enrich.RunOptions{Phases: []model.EnrichPhase{model.EnrichPhaseArtist}}, nil)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.ArtistsMatched != 1 || res.Unanswered != 0 {
				t.Errorf("result = %+v, want the artist matched on the second ask", res)
			}
			if waited := again.Sub(refused); waited < c.wait {
				t.Errorf("asked again after %v, want at least %v", waited, c.wait)
			}
		})
	}
}

// TestALongWaitIsNotWaitedOut: an answer asking for more time than a lookup has ends that
// lookup at once. The artist keeps no marker, so the next pass asks about it first.
func TestALongWaitIsNotWaitedOut(t *testing.T) {
	t.Parallel()
	st, dbPath, lib := openStore(t)
	seedTracks(t, st, lib.ID, 1)
	asks := 0
	mb := refusing(t, manyNamesMB(t), func(n int, w http.ResponseWriter, r *http.Request) bool {
		asks = n
		return status(w, http.StatusServiceUnavailable, "3600")
	})
	svc := enrich.New(st, enrich.Config{Contact: "test@example.com", MinRequestInterval: time.Millisecond, MusicBrainzBaseURL: mb.URL}, nil)
	start := time.Now()
	res, err := svc.Run(context.Background(), enrich.RunOptions{Phases: []model.EnrichPhase{model.EnrichPhaseArtist}}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if took := time.Since(start); asks != 1 || took > 10*time.Second {
		t.Errorf("asked %d times over %v, want once and no waiting", asks, took)
	}
	if res.Unanswered != 1 || res.ArtistsEnriched != 0 || identityMarkers(t, dbPath) != 0 {
		t.Errorf("result = %+v with %d markers, want one artist unanswered and unmarked", res, identityMarkers(t, dbPath))
	}
}

// TestAPassGetsThroughAnOverloadedMusicBrainz: one turning away two requests in three, as it
// does on a busy evening, slows a pass and takes nothing from it.
func TestAPassGetsThroughAnOverloadedMusicBrainz(t *testing.T) {
	t.Parallel()
	st, _, lib := openStore(t)
	seedTracks(t, st, lib.ID, 6)
	mb := refusing(t, manyNamesMB(t), func(n int, w http.ResponseWriter, r *http.Request) bool {
		return n%3 != 0 && status(w, http.StatusServiceUnavailable, "")
	})
	res, err := busyService(st, mb.URL, 20*time.Second, nil).Run(context.Background(), enrich.RunOptions{}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ArtistsMatched != 6 || res.ReleaseGroupsMatched != 6 || res.Unanswered != 0 || len(res.Stalled) != 0 {
		t.Errorf("result = %+v, want six artists and six groups matched and nothing left", res)
	}
}

// TestAMusicBrainzThatGivesNoAnswerStallsItsPhases: whatever keeps MusicBrainz from answering,
// three lookups in a row without one put it out of the pass. Its four phases stall with nothing
// marked, the lyrics phase runs, the run succeeds, and the next one finds everything still to
// ask. Only a busy one is asked again within a lookup.
func TestAMusicBrainzThatGivesNoAnswerStallsItsPhases(t *testing.T) {
	t.Parallel()
	page := func(contentType, body string) func(http.ResponseWriter) bool {
		return func(w http.ResponseWriter) bool {
			w.Header().Set("Content-Type", contentType)
			io(w, body)
			return true
		}
	}
	code := func(c int) func(http.ResponseWriter) bool {
		return func(w http.ResponseWriter) bool { return status(w, c, "") }
	}
	for _, c := range []struct {
		name  string
		serve func(http.ResponseWriter) bool
		busy  bool
	}{
		{"busy throughout", code(http.StatusServiceUnavailable), true},
		{"broken", code(http.StatusInternalServerError), false},
		{"refusing the client", code(http.StatusForbidden), false},
		{"behind a proxy wanting a login", code(http.StatusProxyAuthRequired), false},
		{"not at that address", code(http.StatusNotFound), false},
		{"behind a sign-in page", page("text/html", "<html>sign in</html>"), false},
		{"garbled", page("application/octet-stream", "this is not json"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			st, dbPath, lib := openStore(t)
			seedTracks(t, st, lib.ID, 4)
			seedAlbumWithIdentifiers(t, st, lib.ID, "ess-al", relBarcode, "", relRGMBID)
			seedReleaseBook(t, st, lib.ID, "Book", relOneMBID)
			m, asks := manyNamesMB(t), 0
			down := true
			mb := refusing(t, m, func(n int, w http.ResponseWriter, r *http.Request) bool {
				asks = n
				return down && c.serve(w)
			})
			calls := 0
			svc := busyService(st, mb.URL, 500*time.Millisecond, nil, scriptedLyrics([]bool{true}, &calls))
			var beats []string
			start := time.Now()
			res, err := svc.Run(ctx, enrich.RunOptions{}, func(_ float64, msg string) error {
				beats = append(beats, msg)
				return nil
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if took := time.Since(start); took > 20*time.Second {
				t.Errorf("the run took %v, want a busy server given up on after its half second", took)
			}
			if said := "stalled artist: musicbrainz out of this pass"; !slices.Contains(beats, said) {
				t.Errorf("heartbeats = %q, want %q among them", beats, said)
			}
			stalled := []model.EnrichPhase{model.EnrichPhaseArtist, model.EnrichPhaseReleaseGroup, model.EnrichPhaseAlbumRelease, model.EnrichPhaseBook}
			if res.Unanswered != 3 || !slices.Equal(res.Stalled, stalled) {
				t.Errorf("unanswered %d, stalled %v; want 3 and %v", res.Unanswered, res.Stalled, stalled)
			}
			if n := identityMarkers(t, dbPath); n != 0 || res.ArtistsEnriched != 0 {
				t.Errorf("%d targets marked and %d artists counted, want none", n, res.ArtistsEnriched)
			}
			if res.LyricsMatched != 5 {
				t.Errorf("lyrics matched = %d, want every track's while MusicBrainz is out", res.LyricsMatched)
			}
			if c.busy != (asks > 3) {
				t.Errorf("requests = %d, want more than one a lookup only of a busy server", asks)
			}

			down = false
			if res, err = svc.Run(ctx, enrich.RunOptions{}, nil); err != nil {
				t.Fatalf("next Run: %v", err)
			}
			if res.ArtistsMatched != 6 || res.ReleaseGroupsEnriched != 5 || res.BooksEnriched != 1 || res.Unanswered != 0 || len(res.Stalled) != 0 {
				t.Errorf("the next run = %+v, want everything asked again and answered", res)
			}
		})
	}
}

// TestAnAnswerBetweenFailuresKeepsMusicBrainzIn: it drops out on three failures in a row and
// not on three in all. The artists without an answer are left for the next pass, which their
// absence from the counts shows, and each is said to the job.
func TestAnAnswerBetweenFailuresKeepsMusicBrainzIn(t *testing.T) {
	t.Parallel()
	st, dbPath, lib := openStore(t)
	seedTracks(t, st, lib.ID, 9)
	mb := refusing(t, manyNamesMB(t), func(n int, w http.ResponseWriter, r *http.Request) bool {
		q := r.URL.Query().Get("query")
		return q != "" && !strings.Contains(q, "3") && !strings.Contains(q, "6") && !strings.Contains(q, "9") &&
			status(w, http.StatusInternalServerError, "")
	})
	var beats []string
	var last float64
	res, err := busyService(st, mb.URL, time.Second, nil).Run(context.Background(), enrich.RunOptions{Phases: []model.EnrichPhase{model.EnrichPhaseArtist}},
		func(p float64, msg string) error {
			if p < last {
				t.Errorf("progress went back from %v to %v at %q", last, p, msg)
			}
			beats, last = append(beats, msg), p
			return nil
		})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ArtistsMatched != 3 || res.ArtistsEnriched != 3 || res.Unanswered != 6 || len(res.Stalled) != 0 || identityMarkers(t, dbPath) != 3 {
		t.Errorf("result = %+v with %d markers, want 3 matched, 6 unanswered and no stall", res, identityMarkers(t, dbPath))
	}
	if len(beats) != 10 || beats[0] != "unanswered artist Artist 1" || beats[2] != "enriched artist Artist 3" || beats[9] != "enriched 3 entities" {
		t.Errorf("heartbeats = %q, want each artist's and the three enriched", beats)
	}
}

// TestACachedAnswerIsNotMusicBrainzs: two artists go unanswered, the groups after them are
// answered from the cache, and the next lookup fails as well. That is three in a row, since the
// cache says nothing of the server.
func TestACachedAnswerIsNotMusicBrainzs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	for i := 1; i <= 3; i++ {
		k := strconv.Itoa(i)
		seedTrack(t, st, lib.ID, "/lib/"+k+".mp3", "ess-"+k, "Song "+k, "Nobody "+k, "Album "+k)
	}
	down := false
	mb := refusing(t, manyNamesMB(t), func(n int, w http.ResponseWriter, r *http.Request) bool {
		if down {
			return status(w, http.StatusInternalServerError, "")
		}
		if r.URL.Path == "/artist" {
			w.Header().Set("Content-Type", "application/json")
			io(w, `{"artists":[]}`)
			return true
		}
		return false
	})
	genres := &enrich.Mock{ProviderName: "tags", Caps: enrich.CapGenres, Err: errors.New("401: api key revoked")}
	svc := busyService(st, mb.URL, time.Second, nil, genres)
	if res, err := svc.Run(ctx, enrich.RunOptions{}, nil); err != nil || res.ArtistsEnriched != 3 || res.Deferred != 3 {
		t.Fatalf("first run = %+v (err %v), want three artist misses and three groups owed their genres", res, err)
	}
	backdateMisses(t, dbPath, retryAge)
	for i := 4; i <= 5; i++ {
		k := strconv.Itoa(i)
		seedTrack(t, st, lib.ID, "/lib/"+k+".mp3", "ess-"+k, "Song "+k, "Artist "+k, "")
	}
	down = true
	res, err := svc.Run(ctx, enrich.RunOptions{}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ReleaseGroupsEnriched != 3 || res.Unanswered != 3 || !slices.Equal(res.Stalled, []model.EnrichPhase{model.EnrichPhaseArtist}) {
		t.Errorf("result = %+v, want the groups walked from the cache and the artists stalled at the third failure", res)
	}
}

// TestAMalformedLookupIsAMiss: a 400 says that one lookup cannot be made, whoever asks, so its
// target settles as a miss with a warning naming the lookup, and the pass goes on.
func TestAMalformedLookupIsAMiss(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, path, query string
		marker            string
	}{
		{"an artist search", "/artist", "Artist 2", "artist"},
		{"a group search", "/release-group", "Album 2", "release_group"},
		{"a release search", "/release", "barcode", "album"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, dbPath, lib := openStore(t)
			seedTracks(t, st, lib.ID, 3)
			seedAlbumWithIdentifiers(t, st, lib.ID, "ess-al", relBarcode, "", relRGMBID)
			mb := refusing(t, manyNamesMB(t), func(n int, w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/release-group/"+relRGMBID {
					w.Header().Set("Content-Type", "application/json")
					io(w, `{"id":"`+relRGMBID+`","title":"Wish You Were Here"}`)
					return true
				}
				return r.URL.Path == c.path && strings.Contains(r.URL.Query().Get("query"), c.query) && status(w, http.StatusBadRequest, "")
			})
			var logs warnings
			res, err := busyService(st, mb.URL, time.Second, slog.New(&logs)).Run(context.Background(), enrich.RunOptions{}, nil)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.Unanswered != 0 || res.Deferred != 0 || len(res.Stalled) != 0 || res.ArtistsEnriched != 4 || res.ReleaseGroupsEnriched != 4 || res.AlbumsSearched != 1 {
				t.Errorf("result = %+v, want every target walked and answered", res)
			}
			if n := scalarInt(t, roDB(t, dbPath), "SELECT COUNT(*) FROM entity_enrichment WHERE matched = 0 AND owed = 0 AND entity_type = ?", c.marker); n != 1 {
				t.Errorf("%s misses = %d, want the refused one alone", c.marker, n)
			}
			if len(logs.msgs) != 1 || !strings.Contains(logs.msgs[0], "malformed") {
				t.Errorf("warnings = %q, want one saying the lookup was malformed", logs.msgs)
			}
		})
	}
}

// TestAMalformedStoredIDIsNotSent: a tag can hold anything where a MusicBrainz id goes. An
// artist or a group with such an id is searched for by name, and a book, which is only ever
// looked up by its id, is a miss.
func TestAMalformedStoredIDIsNotSent(t *testing.T) {
	t.Parallel()
	const bad = "see-musicbrainz-org"
	st, dbPath, lib := openStore(t)
	seedTrackWith(t, st, lib.ID, "/lib/1.mp3", "ess-1", "Song", model.Track{Artist: "Artist", AlbumArtist: "Artist", Album: "Album", TrackNo: 1,
		MBArtistIDs: []string{bad}, MBAlbumArtistIDs: []string{bad}, MBReleaseGroupID: bad})
	seedReleaseBook(t, st, lib.ID, "Book", bad)
	var sent []string
	mb := refusing(t, manyNamesMB(t), func(n int, w http.ResponseWriter, r *http.Request) bool {
		sent = append(sent, r.URL.Path+" "+r.URL.RawQuery)
		return false
	})
	res, err := busyService(st, mb.URL, time.Second, nil).Run(context.Background(), enrich.RunOptions{}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if slices.ContainsFunc(sent, func(s string) bool { return strings.Contains(s, bad) }) {
		t.Errorf("sent %q, want no lookup of %s", sent, bad)
	}
	if res.ArtistsMatched != 2 || res.ReleaseGroupsMatched != 1 || res.BooksEnriched != 1 || res.BooksMatched != 0 || settledMarkers(t, dbPath, "book") != 1 {
		t.Errorf("result = %+v, want the artist, the author and the group found by name and the book a miss", res)
	}
}

// TestUnansweredTargetsCountAgainstTheLimit: each spent a request, and up to half a minute of
// a busy server, so a capped run stops at its cap whether or not they were answered.
func TestUnansweredTargetsCountAgainstTheLimit(t *testing.T) {
	t.Parallel()
	st, _, lib := openStore(t)
	seedTracks(t, st, lib.ID, 5)
	asks := 0
	mb := refusing(t, manyNamesMB(t), func(n int, w http.ResponseWriter, r *http.Request) bool {
		asks = n
		return status(w, http.StatusInternalServerError, "")
	})
	res, err := busyService(st, mb.URL, time.Second, nil).Run(context.Background(), enrich.RunOptions{Limit: 2}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if asks != 2 || res.Unanswered != 2 || len(res.Stalled) != 0 {
		t.Errorf("asked %d times with %+v, want the two the limit allows", asks, res)
	}
}

// TestACancelDuringALookupEndsTheRun: a run canceled while a lookup waits out a busy server, or
// for its answer, ends there, with the target unmarked and nothing held against MusicBrainz.
func TestACancelDuringALookupEndsTheRun(t *testing.T) {
	t.Parallel()
	for _, waiting := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		st, dbPath, lib := openStore(t)
		seedTracks(t, st, lib.ID, 1)
		mb := refusing(t, manyNamesMB(t), func(n int, w http.ResponseWriter, r *http.Request) bool {
			if waiting {
				time.AfterFunc(50*time.Millisecond, cancel)
				return status(w, http.StatusServiceUnavailable, "15")
			}
			cancel()
			<-r.Context().Done()
			return true
		})
		var logs warnings
		start := time.Now()
		res, err := busyService(st, mb.URL, 20*time.Second, slog.New(&logs)).Run(ctx, enrich.RunOptions{}, nil)
		if !errors.Is(err, context.Canceled) || time.Since(start) > 10*time.Second {
			t.Errorf("waiting %v: Run = %v after %v, want it canceled at once", waiting, err, time.Since(start))
		}
		if res.Unanswered != 0 || identityMarkers(t, dbPath) != 0 || len(logs.msgs) != 0 {
			t.Errorf("waiting %v: result = %+v with warnings %q, want nothing counted, marked or said", waiting, res, logs.msgs)
		}
	}
}

// TestAFailedAcoustIDLeavesItsGroupsOwed: groups MusicBrainz finds nothing for by name are
// looked up by fingerprint. A failing AcoustID is asked once and then left alone for the pass,
// and every group it would have been asked about stays owed, so the next pass asks again rather
// than a month later. The one asked twice in vain is settled as a miss.
func TestAFailedAcoustIDLeavesItsGroupsOwed(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the fpcalc stand-in is a shell script")
	}
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	seedTracks(t, st, lib.ID, 3)
	searches := 0
	mb := refusing(t, manyNamesMB(t), func(n int, w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/release-group":
			searches++
			io(w, `{"release-groups":[]}`)
			return true
		case "/release-group/" + relRGMBID:
			io(w, `{"id":"`+relRGMBID+`","title":"Found","primary-type":"Album"}`)
			return true
		}
		return false
	})
	down, asked := true, 0
	aid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		w.Header().Set("Content-Type", "application/json")
		if down {
			status(w, http.StatusBadGateway, "")
			return
		}
		io(w, `{"status":"ok","results":[{"id":"aid","score":0.95,"recordings":[{"id":"`+relOneMBID+`","releasegroups":[{"id":"`+relRGMBID+`"}]}]}]}`)
	}))
	t.Cleanup(aid.Close)
	svc := enrich.New(st, enrich.Config{
		Contact: "test@example.com", MinRequestInterval: time.Millisecond, MusicBrainzBaseURL: mb.URL,
		AcoustIDKey: "k", AcoustIDBaseURL: aid.URL, FpcalcPath: testfpcalc.Write(t, `{"duration": 300.0, "fingerprint": [1, 2, 3, 4]}`, "", 0),
	}, nil)
	groups := enrich.RunOptions{Phases: []model.EnrichPhase{model.EnrichPhaseReleaseGroup}}
	for _, c := range []struct {
		pass                                 string
		asked, deferred, matched, owed, miss int
	}{
		{"AcoustID down", 1, 3, 0, 3, 0},
		{"still down", 1, 2, 0, 2, 1},
		{"back up", 2, 0, 2, 0, 1},
	} {
		asked, down = 0, c.pass != "back up"
		res, err := svc.Run(ctx, groups, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.pass, err)
		}
		miss := scalarInt(t, roDB(t, dbPath), "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type = 'release_group' AND owed = 0 AND matched = 0")
		if asked != c.asked || res.Deferred != c.deferred || res.ReleaseGroupsMatched != c.matched || owedMarkers(t, dbPath, "release_group") != c.owed || miss != c.miss {
			t.Errorf("%s: asked %d, deferred %d, matched %d, %d owed, %d missed; want %+v", c.pass, asked, res.Deferred, res.ReleaseGroupsMatched,
				owedMarkers(t, dbPath, "release_group"), miss, c)
		}
		// A group still owed its fingerprint has not been looked up yet.
		cov, err := st.EnrichmentCoverage(ctx, nil)
		if err != nil || cov.ReleaseGroups != 3-c.owed || cov.ReleaseGroupsTotal != 3 {
			t.Errorf("%s: coverage = %+v (err %v), want %d of 3 groups looked up", c.pass, cov, err, 3-c.owed)
		}
	}
	if searches != 3 {
		t.Errorf("group searches = %d, want one a group, the later passes reading the cache", searches)
	}
}

// TestAnOutageHoldsBackNoFields: with MusicBrainz out, the fields phases ask their providers
// without the ids its phases would have brought, and find nothing. Once those ids land the same
// providers are asked again in that pass, not a retry window later.
func TestAnOutageHoldsBackNoFields(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	seedTracks(t, st, lib.ID, 3) // the artists the outage is noticed on
	seedAlbumWithIdentifiers(t, st, lib.ID, "ess-al", relBarcode, "", relRGMBID)
	seedReleaseBook(t, st, lib.ID, "Book", relTwoMBID)
	down := true
	rel := newRelMock(t, "["+releaseDoc(relOneMBID, relBarcode, "")+"]")
	mb := refusing(t, manyNamesMB(t), func(n int, w http.ResponseWriter, r *http.Request) bool {
		switch {
		case down:
			return status(w, http.StatusBadGateway, "")
		case r.URL.Path == "/release/"+relTwoMBID:
			w.Header().Set("Content-Type", "application/json")
			io(w, `{"id":"`+relTwoMBID+`","title":"Book","asin":"B000000001"}`)
			return true
		case r.URL.Path == "/release", r.URL.Path == "/release-group/"+relRGMBID:
			rel.server.Config.Handler.ServeHTTP(w, r)
			return true
		}
		return false
	})
	byID := &enrich.Mock{ProviderName: "store", Caps: enrich.CapFields | enrich.CapBookMeta,
		EnrichFunc: func(_ context.Context, req enrich.Request) (*enrich.Candidate, error) {
			switch {
			case req.Type == enrich.TargetRelease && req.MBID == relOneMBID:
				return &enrich.Candidate{Fields: map[string]string{"label": "Harvest"}}, nil
			case req.Type == enrich.TargetBook && req.ASIN != "":
				return &enrich.Candidate{Fields: map[string]string{"publisher": "House"}}, nil
			}
			return nil, nil
		}}
	svc := busyService(st, mb.URL, time.Second, nil, byID)
	for _, c := range []struct {
		down             bool
		label, publisher string
	}{{true, "", ""}, {false, "Harvest", "House"}} {
		down = c.down
		res, err := svc.Run(ctx, enrich.RunOptions{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		db := roDB(t, dbPath)
		label := scalarStr(t, db, "SELECT COALESCE(label, '') FROM album WHERE title = 'Wish You Were Here'")
		publisher := scalarStr(t, db, "SELECT COALESCE(publisher, '') FROM book")
		if label != c.label || publisher != c.publisher {
			t.Errorf("MusicBrainz down %v: label %q and publisher %q, want %q and %q (%+v)", c.down, label, publisher, c.label, c.publisher, res)
		}
	}
}

// TestAHitMusicBrainzNoLongerHasIsPassedOver: MusicBrainz's search index runs behind its
// database, so a search can name an entity removed since. That hit is no match: the next one of
// the name is taken, a target with no other is a miss, and the pass goes on either way.
func TestAHitMusicBrainzNoLongerHasIsPassedOver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const artist, group = "22222222-2222-2222-2222-222222222222", "33333333-3333-3333-3333-333333333333"
	st, dbPath, lib := openStore(t)
	seedTracks(t, st, lib.ID, 3)
	mb := refusing(t, manyNamesMB(t), func(_ int, w http.ResponseWriter, r *http.Request) bool {
		q := r.URL.Query().Get("query")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/artist/ar-artist-1", r.URL.Path == "/release-group/rg-album-1", strings.HasSuffix(r.URL.Path, "/gone"):
			http.NotFound(w, r)
		case r.URL.Path == "/artist" && strings.Contains(q, "Artist 2"):
			io(w, `{"artists":[{"id":"gone","name":"Artist 2","score":100},{"id":"`+artist+`","name":"Artist 2","score":95}]}`)
		case r.URL.Path == "/artist/"+artist:
			io(w, `{"id":"`+artist+`","name":"Artist 2"}`)
		case r.URL.Path == "/release-group" && strings.Contains(q, "Album 2"):
			io(w, `{"release-groups":[{"id":"gone","title":"Album 2","score":100,"artist-credit":[{"artist":{"name":"Artist 2"}}]},
				{"id":"`+group+`","title":"Album 2","score":95,"artist-credit":[{"artist":{"name":"Artist 2"}}]}]}`)
		case r.URL.Path == "/release-group/"+group:
			io(w, `{"id":"`+group+`","title":"Album 2","primary-type":"Album"}`)
		default:
			return false
		}
		return true
	})
	svc := busyService(st, mb.URL, time.Second, nil)
	res, err := svc.Run(ctx, enrich.RunOptions{}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ArtistsEnriched != 3 || res.ArtistsMatched != 2 || res.ReleaseGroupsEnriched != 3 || res.ReleaseGroupsMatched != 2 || res.Unanswered != 0 {
		t.Errorf("result = %+v, want three artists and three groups looked up and two of each matched", res)
	}
	db := roDB(t, dbPath)
	if a, g := scalarStr(t, db, "SELECT COALESCE(mbid, '') FROM artist WHERE name = 'Artist 2'"),
		scalarStr(t, db, "SELECT COALESCE(mbid, '') FROM release_group WHERE title = 'Album 2'"); a != artist || g != group {
		t.Errorf("ids = %q and %q, want those of the hits that stand", a, g)
	}
	if res, err = svc.Run(ctx, enrich.RunOptions{}, nil); err != nil || res.ArtistsEnriched != 0 || res.ReleaseGroupsEnriched != 0 {
		t.Errorf("the next run = %+v (err %v), want nothing left to ask", res, err)
	}
}
