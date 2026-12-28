package enrich_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testfpcalc"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// services answers for all five services the built-in clients ask, telling them apart by
// path. It serves lyrics, genres, a cover and a fingerprint match, and MusicBrainz knows
// every group but the album named Lost, which only AcoustID finds.
type services struct {
	*httptest.Server
	// refuse, when set, sees each request first, with its number from 1, and answers it
	// itself when it returns true.
	refuse func(n int, w http.ResponseWriter, r *http.Request) bool
	mu     sync.Mutex
	asked  []string
}

func newServices(t *testing.T) *services {
	t.Helper()
	s := &services{}
	mb, cover := manyNamesMB(t), pngBytes(t)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.asked = append(s.asked, r.URL.Path)
		n := len(s.asked)
		s.mu.Unlock()
		if s.refuse != nil && s.refuse(n, w, r) {
			return
		}
		body := ""
		switch {
		case strings.HasSuffix(r.URL.Path, "/front-1200"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(cover)
			return
		case r.URL.Path == "/v2/lookup":
			body = `{"status":"ok","results":[{"id":"aid","score":0.95,"recordings":[{"id":"` + relOneMBID + `","releasegroups":[{"id":"` + relRGMBID + `"}]}]}]}`
		case r.URL.Path == "/1/metadata/release_group/":
			id := r.URL.Query().Get("release_group_mbids")
			body = `{"` + id + `":{"tag":{"release_group":[{"tag":"rock","count":3,"genre_mbid":"g"}]}}}`
		case r.URL.Path == "/api/get":
			body = `{"plainLyrics":"la la"}`
		case r.URL.Path == "/release-group" && strings.Contains(r.URL.Query().Get("query"), "Lost"):
			body = `{"release-groups":[]}`
		case r.URL.Path == "/release-group/"+relRGMBID:
			body = `{"id":"` + relRGMBID + `","title":"Lost","primary-type":"Album"}`
		default:
			mb.server.Config.Handler.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

// service is a stock enrichment service over s with every built-in on, AcoustID where its
// stand-in runs. MusicBrainz is asked as localhost and the others as 127.0.0.1, so a hook
// can tell its host from theirs.
func (s *services) service(t *testing.T, st enrich.Store, log *slog.Logger, pace enrich.Pace, providers ...enrich.Provider) *enrich.Service {
	t.Helper()
	cfg := enrich.Config{
		Contact: "test@example.com", MinRequestInterval: time.Millisecond, RetryMissesAfter: retryWindow, Pace: pace, Providers: providers,
		FetchCoverArt: true, FetchCommunityGenres: true, FetchLyrics: true,
		MusicBrainzBaseURL: strings.Replace(s.URL, "127.0.0.1", "localhost", 1),
		CoverArtBaseURL:    s.URL, AcoustIDBaseURL: s.URL, ListenBrainzBaseURL: s.URL, LRCLibBaseURL: s.URL,
	}
	if runtime.GOOS != "windows" { // the fpcalc stand-in is a shell script
		cfg.AcoustIDKey, cfg.FpcalcPath = "k", testfpcalc.Write(t, `{"duration": 300.0, "fingerprint": [1, 2, 3, 4]}`, "", 0)
	}
	return enrich.New(st, cfg, log)
}

// heard is one call of a Pace: a Before, or an After with what it was told.
type heard struct {
	after  bool
	host   string
	status int
	retry  time.Duration
	failed bool
}

// pacer records the calls of a Pace.
type pacer struct{ calls []heard }

func (p *pacer) pace() enrich.Pace {
	return enrich.Pace{
		Before: func(_ context.Context, host string) error {
			p.calls = append(p.calls, heard{host: host})
			return nil
		},
		After: func(host string, status int, retry time.Duration, err error) {
			p.calls = append(p.calls, heard{true, host, status, retry, err != nil})
		},
	}
}

// TestThePaceHearsOfEveryRequest: each request of each built-in client goes between a
// Before and an After naming its host, one asked again as much as one asked once.
func TestThePaceHearsOfEveryRequest(t *testing.T) {
	t.Parallel()
	st, _, lib := openStore(t)
	seedTracks(t, st, lib.ID, 2)
	seedTrack(t, st, lib.ID, "/lib/lost.mp3", "ess-lost", "Song", "Artist", "Lost")
	srv := newServices(t)
	srv.refuse = func(n int, w http.ResponseWriter, _ *http.Request) bool {
		return n == 1 && status(w, http.StatusServiceUnavailable, "1")
	}
	var p pacer
	res, err := srv.service(t, st, nil, p.pace()).Run(context.Background(), enrich.RunOptions{}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ArtistsMatched != 3 || res.LyricsMatched != 3 || res.ArtFetched == 0 || res.Unanswered != 0 {
		t.Errorf("result = %+v, want everything found", res)
	}
	for _, path := range []string{"/artist", "/1/metadata/release_group/", "/api/get", "/release-group/rg-album-1/front-1200"} {
		if !slices.Contains(srv.asked, path) {
			t.Errorf("the pass never asked %s: %q", path, srv.asked)
		}
	}
	if runtime.GOOS != "windows" && !slices.Contains(srv.asked, "/v2/lookup") {
		t.Errorf("the pass never asked AcoustID: %q", srv.asked)
	}
	if len(p.calls) != 2*len(srv.asked) {
		t.Fatalf("the pace heard %d calls for %d requests, want two each", len(p.calls), len(srv.asked))
	}
	for i, path := range srv.asked {
		host := "127.0.0.1"
		if path == "/artist" || strings.HasPrefix(path, "/artist/") || strings.HasPrefix(path, "/release") && !strings.HasSuffix(path, "/front-1200") {
			host = "localhost"
		}
		want := heard{true, host, http.StatusOK, 0, false}
		if i == 0 {
			want = heard{true, host, http.StatusServiceUnavailable, time.Second, true}
		}
		if before, after := p.calls[2*i], p.calls[2*i+1]; before != (heard{host: host}) || after != want {
			t.Errorf("request %d, %s: heard %+v then %+v, want a Before of %s then %+v", i+1, path, before, after, host, want)
		}
	}
}

// TestThePaceHearsHowARequestEnded: After is told the status of an answer the client would
// not take as well as of one it did, and 0 when no answer came.
func TestThePaceHearsHowARequestEnded(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		serve func(w http.ResponseWriter)
		want  heard
	}{
		{"not found", func(w http.ResponseWriter) { status(w, http.StatusNotFound, "") }, heard{status: 404, failed: true}},
		{"too many requests", func(w http.ResponseWriter) { status(w, http.StatusTooManyRequests, "3600") }, heard{status: 429, retry: time.Hour, failed: true}},
		{"a sign-in page", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/html")
			io(w, "<html>sign in</html>")
		}, heard{status: 200, failed: true}},
		{"a dropped connection", func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, heard{failed: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, _, lib := openStore(t)
			seedTracks(t, st, lib.ID, 1)
			srv := newServices(t)
			srv.refuse = func(_ int, w http.ResponseWriter, _ *http.Request) bool { c.serve(w); return true }
			var p pacer
			if _, err := srv.service(t, st, nil, p.pace()).Run(context.Background(),
				enrich.RunOptions{Phases: []model.EnrichPhase{model.EnrichPhaseArtist}}, nil); err != nil {
				t.Fatalf("Run: %v", err)
			}
			c.want.after, c.want.host = true, "localhost"
			if len(p.calls) < 2 || p.calls[1] != c.want {
				t.Errorf("heard %+v, want its After %+v", p.calls, c.want)
			}
		})
	}
}

// TestTimeInThePaceCountsAgainstNoLimit: a hook that holds each request longer than a
// provider has to answer, and longer than a busy MusicBrainz is asked again for, costs the
// pass neither. A provider that is slow of itself is still given up on.
func TestTimeInThePaceCountsAgainstNoLimit(t *testing.T) {
	t.Parallel()
	st, _, lib := openStore(t)
	seedTracks(t, st, lib.ID, 1)
	srv := newServices(t)
	srv.refuse = func(n int, w http.ResponseWriter, _ *http.Request) bool {
		return n <= 2 && status(w, http.StatusServiceUnavailable, "")
	}
	const limit = time.Second
	asks := 0
	svc := srv.service(t, st, nil, enrich.Pace{Before: func(_ context.Context, host string) error {
		switch asks++; {
		case host != "localhost":
			time.Sleep(limit + limit/10)
		case asks <= 3: // the busy lookup's three asks, longer than its patience together
			time.Sleep(limit * 2 / 5)
		}
		return nil
	}})
	enrich.SetBusyPatience(svc, limit)
	enrich.SetLookupTime(svc, limit)
	res, err := svc.Run(context.Background(), enrich.RunOptions{Phases: []model.EnrichPhase{model.EnrichPhaseArtist, model.EnrichPhaseLyrics}}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ArtistsMatched != 1 || res.LyricsMatched != 1 || res.Unanswered != 0 || res.Deferred != 0 {
		t.Errorf("result = %+v, want everything found at the third ask", res)
	}

	seedTrack(t, st, lib.ID, "/lib/slow.mp3", "ess-slow", "Slow", "Artist 1", "Album 1")
	srv.refuse = func(_ int, w http.ResponseWriter, r *http.Request) bool {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
		return false
	}
	var logs warnings
	var ended error
	svc = srv.service(t, st, slog.New(&logs), enrich.Pace{
		Before: func(context.Context, string) error { return nil },
		After:  func(_ string, _ int, _ time.Duration, err error) { ended = err },
	})
	enrich.SetLookupTime(svc, limit)
	start := time.Now()
	res, err = svc.Run(context.Background(), enrich.RunOptions{Phases: []model.EnrichPhase{model.EnrichPhaseLyrics}}, nil)
	if took := time.Since(start); err != nil || res.Deferred != 1 || took > 8*time.Second {
		t.Errorf("a service that hangs: %+v after %v (err %v), want the lookup owed once its time was up", res, took, err)
	}
	if !errors.Is(ended, context.DeadlineExceeded) || errors.Is(ended, context.Canceled) {
		t.Errorf("After heard %v, want a service out of time and not a cancel", ended)
	}
	if len(logs.errs) != 1 || !strings.Contains(logs.errs[0], "no answer within 1s") {
		t.Errorf("warnings = %q, want the time it was given", logs.errs)
	}
}

// TestARequestThePaceRefusesWentUnanswered: the hook's error is a service not answering.
// Three in a row put that service out of the pass, which carries on with the others and
// succeeds; what it was asked for waits for a later pass.
func TestARequestThePaceRefusesWentUnanswered(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// An error with a class of its own is no more an answer than one without.
	declined := waxerr.New(waxerr.CodeNotFound, "host", "no request may go out now")
	refusing := func(refused string, asked *int) enrich.Pace {
		return enrich.Pace{
			Before: func(_ context.Context, host string) error {
				if host == refused {
					*asked++
					return declined
				}
				return nil
			},
			After: func(host string, _ int, _ time.Duration, _ error) {
				if host == refused {
					t.Errorf("After heard of a request to %s that was never sent", host)
				}
			},
		}
	}

	st, dbPath, lib := openStore(t)
	seedTracks(t, st, lib.ID, 5)
	srv, asked := newServices(t), 0
	res, err := srv.service(t, st, nil, refusing("localhost", &asked)).Run(ctx, enrich.RunOptions{}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if asked != 3 || res.Unanswered != 3 || !slices.Contains(res.Stalled, model.EnrichPhaseArtist) || res.LyricsMatched != 5 || identityMarkers(t, dbPath) != 0 {
		t.Errorf("MusicBrainz refused: %+v after %d asks, want its phases stalled at three and the lyrics found", res, asked)
	}

	st, dbPath, lib = openStore(t)
	seedTracks(t, st, lib.ID, 5)
	srv, asked = newServices(t), 0
	res, err = srv.service(t, st, nil, refusing("127.0.0.1", &asked)).Run(ctx, enrich.RunOptions{Phases: []model.EnrichPhase{model.EnrichPhaseLyrics}}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if asked != 3 || res.Deferred != 3 || owedMarkers(t, dbPath, "lyrics") != 3 || settledMarkers(t, dbPath, "lyrics") != 0 {
		t.Errorf("LRCLIB refused: %+v after %d asks with %d owed, want three lookups owed and the rest untouched",
			res, asked, owedMarkers(t, dbPath, "lyrics"))
	}
}

// TestALookupThePaceRefusesTwiceIsStillOwed: a lookup is settled on its second failure, but
// one that never went out has not failed. It stays owed for as many passes as the hook
// refuses it, and is found on the first that lets it through.
func TestALookupThePaceRefusesTwiceIsStillOwed(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the fpcalc stand-in is a shell script")
	}
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	seedTracks(t, st, lib.ID, 1)
	seedTrack(t, st, lib.ID, "/lib/lost.mp3", "ess-lost", "Song", "Artist 1", "Lost")
	closed := true
	svc := newServices(t).service(t, st, nil, enrich.Pace{Before: func(_ context.Context, host string) error {
		if closed && host != "localhost" {
			return errors.New("no request may go out now")
		}
		return nil
	}})
	for pass := 1; pass <= 3; pass++ {
		if _, err := svc.Run(ctx, enrich.RunOptions{}, nil); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		db := roDB(t, dbPath)
		// The archive has nothing to be asked about a group with no id yet, which is an answer.
		if n := scalarInt(t, db, `SELECT COUNT(*) FROM entity_enrichment ee WHERE owed = 0 AND matched = 0
			AND NOT EXISTS (SELECT 1 FROM release_group rg WHERE ee.entity_type = 'group_front' AND rg.id = ee.entity_id AND rg.mbid IS NULL)`); n != 0 {
			t.Errorf("pass %d settled %d lookups as finding nothing, want none", pass, n)
		}
		if groups, lyrics := owedMarkers(t, dbPath, "release_group"), owedMarkers(t, dbPath, "lyrics"); groups != 2 || lyrics != 2 {
			t.Errorf("pass %d left %d groups and %d lyrics owed, want two of each", pass, groups, lyrics)
		}
	}
	closed = false
	res, err := svc.Run(ctx, enrich.RunOptions{}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.LyricsMatched != 2 || res.ReleaseGroupsMatched != 2 || res.Deferred != 0 {
		t.Errorf("result = %+v, want the lyrics and the groups found", res)
	}
	// The group found this late in the pass is new to the archive on the next.
	if _, err := svc.Run(ctx, enrich.RunOptions{}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	db := roDB(t, dbPath)
	if n := scalarInt(t, db, "SELECT COUNT(*) FROM art_map WHERE entity_type = 'release_group' AND role = 'front'"); n != 2 {
		t.Errorf("%d groups have a cover, want both", n)
	}
	if n := scalarInt(t, db, "SELECT COUNT(DISTINCT item_id) FROM item_genre"); n != 2 {
		t.Errorf("%d tracks have a genre, want both", n)
	}
	if n := scalarInt(t, db, "SELECT COUNT(*) FROM entity_enrichment WHERE owed = 1"); n != 0 {
		t.Errorf("%d lookups still owed, want none", n)
	}
}

// TestARefusalExcusesNoOtherLookup: a lookup the hook refused is owed for as long as it takes,
// and one the service failed twice is settled, though the two are asked in one pass.
func TestARefusalExcusesNoOtherLookup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	seedTracks(t, st, lib.ID, 2)
	srv := newServices(t)
	srv.refuse = func(_ int, w http.ResponseWriter, _ *http.Request) bool { return status(w, http.StatusBadGateway, "") }
	asks := 0
	svc := srv.service(t, st, nil, enrich.Pace{Before: func(context.Context, string) error {
		if asks++; asks == 3 {
			return errors.New("no request may go out now")
		}
		return nil
	}})
	for pass := 1; pass <= 2; pass++ {
		if _, err := svc.Run(ctx, enrich.RunOptions{Phases: []model.EnrichPhase{model.EnrichPhaseLyrics}}, nil); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	if owed, settled := owedMarkers(t, dbPath, "lyrics"), settledMarkers(t, dbPath, "lyrics"); asks != 4 || owed != 1 || settled != 1 {
		t.Errorf("after %d asks %d lookups are owed and %d settled, want the refused one owed and the failed one settled", asks, owed, settled)
	}
}

// TestACancelInThePaceIsACancel: a run canceled while the hook holds a request ends as
// canceled, whatever the hook returns, and blames no service.
func TestACancelInThePaceIsACancel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, path string // the last request to go out before the cancel
		acoust     bool
	}{
		{"asking MusicBrainz", "", false},
		{"asking a provider", "/release-group/rg-album-1", false},
		{"asking AcoustID", "/release-group", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if c.acoust && runtime.GOOS == "windows" {
				t.Skip("the fpcalc stand-in is a shell script")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			st, _, lib := openStore(t)
			album := "Album 1"
			if c.acoust {
				album = "Lost"
			}
			seedTrack(t, st, lib.ID, "/lib/1.mp3", "ess-1", "Song", "Artist 1", album)
			srv := newServices(t)
			var logs warnings
			pace := enrich.Pace{Before: func(ctx context.Context, _ string) error {
				if n := len(srv.asked); c.path == "" || n > 0 && srv.asked[n-1] == c.path {
					cancel()
					<-ctx.Done()
					return errors.New("the limiter was closed")
				}
				return nil
			}}
			res, err := srv.service(t, st, slog.New(&logs), pace).Run(ctx, enrich.RunOptions{}, nil)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Run = %v, want it canceled", err)
			}
			if res.Unanswered != 0 || len(logs.msgs) != 0 {
				t.Errorf("result = %+v with warnings %q, want nothing counted or said", res, logs.msgs)
			}
		})
	}
}

// TestARequestLetThroughAsTheRunEndsIsAnswered: After hears of every request Before let
// through, one the run was canceled under included, so a host that takes a place in its
// queue in the one gives it back in the other.
func TestARequestLetThroughAsTheRunEndsIsAnswered(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, _, lib := openStore(t)
	seedTracks(t, st, lib.ID, 1)
	srv := newServices(t)
	held := 0
	var ended []error
	pace := enrich.Pace{
		Before: func(context.Context, string) error { held++; cancel(); return nil },
		After: func(_ string, status int, _ time.Duration, err error) {
			held--
			if status != 0 {
				t.Errorf("After heard status %d of a request that never went out", status)
			}
			ended = append(ended, err)
		},
	}
	if _, err := srv.service(t, st, nil, pace).Run(ctx, enrich.RunOptions{}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want it canceled", err)
	}
	if held != 0 || len(ended) != 1 || !errors.Is(ended[0], context.Canceled) || len(srv.asked) != 0 {
		t.Errorf("%d places still held, After heard %v, the services %q; want one canceled request and nothing held", held, ended, srv.asked)
	}
}

// TestARefusedCoverExcusesNoBackCover: the halves of an art lookup settle apart, so a cover
// the hook keeps back stays owed while the other half's provider, failing twice, settles its
// own.
func TestARefusedCoverExcusesNoBackCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	seedTracks(t, st, lib.ID, 1)
	fanart := &enrich.Mock{ProviderName: "fanart", Caps: enrich.CapAuxArt, Err: errors.New("fanart is down"),
		CapsAt: map[enrich.TargetType]enrich.Capability{enrich.TargetReleaseGroup: enrich.CapAuxArt}}
	svc := newServices(t).service(t, st, nil, enrich.Pace{Before: func(_ context.Context, host string) error {
		if host != "localhost" {
			return errors.New("no request may go out now")
		}
		return nil
	}}, fanart)
	for pass := 1; pass <= 2; pass++ {
		if _, err := svc.Run(ctx, enrich.RunOptions{Phases: []model.EnrichPhase{model.EnrichPhaseReleaseGroup, model.EnrichPhaseGroupArt}}, nil); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		front, back := owedMarkers(t, dbPath, "group_front"), owedMarkers(t, dbPath, "group_art")
		if front != 1 || back != 2-pass {
			t.Errorf("pass %d: %d covers and %d back covers owed, want the cover owed and the other settled on its second failure", pass, front, back)
		}
	}
}

// TestAnInjectedEnrichmentProviderIsNotPaced: a provider the host supplied paces itself,
// under the time a provider has.
func TestAnInjectedEnrichmentProviderIsNotPaced(t *testing.T) {
	t.Parallel()
	st, _, lib := openStore(t)
	seedTracks(t, st, lib.ID, 1)
	limited := false
	lyrics := &enrich.Mock{ProviderName: "mine", Caps: enrich.CapLyrics,
		EnrichFunc: func(ctx context.Context, _ enrich.Request) (*enrich.Candidate, error) {
			_, limited = ctx.Deadline()
			return &enrich.Candidate{Lyrics: &model.Lyrics{Unsynced: "la la"}}, nil
		}}
	pace := enrich.Pace{Before: func(_ context.Context, host string) error {
		t.Errorf("the pace heard of a request to %s, want none for an injected provider", host)
		return nil
	}}
	res, err := newServices(t).service(t, st, nil, pace, lyrics).Run(context.Background(),
		enrich.RunOptions{Phases: []model.EnrichPhase{model.EnrichPhaseLyrics}}, nil)
	if err != nil || res.LyricsMatched != 1 || !limited {
		t.Errorf("Run = %+v (err %v), want the injected provider's lyrics, its call under a deadline (%t)", res, err, limited)
	}
}
