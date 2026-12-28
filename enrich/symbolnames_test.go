package enrich_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/model"
)

// TestNamesOfSymbolsAreMatched: an artist or a title with no letter or digit in it is matched to
// the one MusicBrainz spells with the same symbols, and to no other of the like.
func TestNamesOfSymbolsAreMatched(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	seedTrackWith(t, st, lib.ID, "/lib/a.mp3", "ess-a", "Eyes Closed", model.Track{Artist: "!!!", AlbumArtist: "!!!", Album: "-"})
	mb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		hasQuery := r.URL.Query().Get("query") != ""
		switch {
		case r.URL.Path == "/artist" && hasQuery:
			io(w, `{"artists":[{"id":"other-mbid","name":"\u00a5$","score":100},{"id":"chk-mbid","name":"!!!","score":100}]}`)
		case r.URL.Path == "/artist/chk-mbid":
			io(w, `{"id":"chk-mbid","name":"!!!","sort-name":"!!!","aliases":[{"name":"Chk Chk Chk"},{"name":"\u00a5$"}],"relations":[]}`)
		case r.URL.Path == "/release-group" && hasQuery:
			io(w, `{"release-groups":[
				{"id":"plus-mbid","title":"+","primary-type":"Album","score":100,"artist-credit":[{"artist":{"id":"chk-mbid","name":"!!!"}}]},
				{"id":"minus-mbid","title":"\u2010","primary-type":"Album","score":100,"artist-credit":[{"artist":{"id":"other-mbid","name":"\u00a5$"}}]},
				{"id":"dash-mbid","title":"\u2010","primary-type":"Album","score":100,"artist-credit":[{"artist":{"id":"chk-mbid","name":"!!!"}}]}]}`)
		case r.URL.Path == "/release-group/dash-mbid":
			io(w, `{"id":"dash-mbid","title":"\u2010","primary-type":"Album","artist-credit":[{"artist":{"id":"chk-mbid","name":"!!!"}}],"genres":[]}`)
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
	db := roDB(t, dbPath)
	if got := scalarStr(t, db, "SELECT COALESCE(mbid, '') FROM artist WHERE name = '!!!'"); got != "chk-mbid" {
		t.Errorf("the artist's id is %q, want chk-mbid", got)
	}
	if got := scalarStr(t, db, "SELECT COALESCE(mbid, '') FROM release_group"); got != "dash-mbid" {
		t.Errorf("the release group's id is %q, want dash-mbid", got)
	}
	if got := scalarStr(t, db, "SELECT GROUP_CONCAT(name, '|' ORDER BY name) FROM artist_alias WHERE is_primary = 0"); got != "Chk Chk Chk|\u00a5$" {
		t.Errorf("the artist's aliases are %q", got)
	}
}
