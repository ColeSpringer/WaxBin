package enrich_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/model"
)

// TestAFlaggedBestOfIsLookedUpByItsArtist: iTunes flags one artist's best-of as a compilation, so
// it is filed under Various Artists with no album artist to say whose it is. The songs say, and a
// collection of the same title by several artists is not it.
func TestAFlaggedBestOfIsLookedUpByItsArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	for i, tr := range []model.Track{
		{Artist: "Queen", Album: "Greatest Hits", Compilation: true},
		{Artist: "Queen feat. David Bowie", Album: "Greatest Hits", Compilation: true},
		{Artist: "Abba", Album: "Party", Compilation: true},
		{Artist: "Blur", Album: "Party", Compilation: true},
	} {
		n := string(rune('a' + i))
		seedTrackWith(t, st, lib.ID, "/lib/"+strings.ToLower(tr.Album)+"/"+n+".mp3", "ess-"+n, "Song "+n, tr)
	}
	mb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		group := func(id, title, artist string) string {
			return `{"id":"` + id + `","title":"` + title + `","primary-type":"Album","score":100,"genres":[],"artist-credit":[{"artist":{"id":"` + artist + `","name":"` + artist + `"}}]}`
		}
		id, single := strings.CutPrefix(r.URL.Path, "/release-group/")
		switch {
		case r.URL.Path == "/artist":
			io(w, `{"artists":[]}`)
		case r.URL.Path == "/release-group":
			io(w, `{"release-groups":[`+group("various-hits", "Greatest Hits", "Various Artists")+`,`+group("queen-hits", "Greatest Hits", "Queen")+`,`+group("various-party", "Party", "Various Artists")+`]}`)
		case single && strings.HasSuffix(id, "party"):
			io(w, group(id, "Party", "Various Artists"))
		case single:
			io(w, group(id, "Greatest Hits", "Queen"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mb.Close)
	svc := enrich.New(st, enrich.Config{Contact: "t@e.com", MinRequestInterval: time.Millisecond,
		MusicBrainzBaseURL: mb.URL, ListenBrainzBaseURL: deadURL(t)}, nil)
	if _, err := svc.Run(ctx, enrich.RunOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	for title, want := range map[string]string{"Greatest Hits": "queen-hits", "Party": "various-party"} {
		if got := scalarStr(t, roDB(t, dbPath), "SELECT COALESCE(mbid, '') FROM release_group WHERE title = ?", title); got != want {
			t.Errorf("%s has the id %q, want %q", title, got, want)
		}
	}
}
