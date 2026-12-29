package tests

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/playlist"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
)

// ruleTitles lists the titles a rule matches, by title.
func ruleTitles(t *testing.T, ctx context.Context, lib *waxbin.Library, q query.Query) string {
	t.Helper()
	q.Sorts = []query.Sort{{Field: "title"}}
	items, err := lib.Query(ctx, q, "")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, it := range items {
		out = append(out, it.Title)
	}
	return strings.Join(out, " ")
}

// TestAnImportedRuleFindsWhatItFindsInNavidrome: a smart playlist of one genre, artist, album artist
// or composer, over files that name several, as Picard and downloads tag them.
func TestAnImportedRuleFindsWhatItFindsInNavidrome(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	for i, s := range []struct {
		title string
		tags  [][]string
	}{
		{"guest", [][]string{{"ARTIST", "Queen feat. David Bowie"}, {"ALBUM", "Hot Space"}, {"GENRE", "Rock", "Dub"}, {"COMPOSER", "Freddie Mercury", "David Bowie"}}},
		{"listed", [][]string{{"ARTIST", "David Bowie", "Queen"}, {"ALBUMARTIST", "David Bowie"}, {"ALBUM", "Best"}, {"GENRE", "Punk Rock"}}},
		{"solo", [][]string{{"ARTIST", "Queen"}, {"ALBUMARTIST", "Queen"}, {"ALBUM", "Jazz"}, {"GENRE", "hip hop"}, {"COMPOSER", "Brian May"}}},
		{"other", [][]string{{"ARTIST", "Somebody"}, {"ALBUM", "Else"}, {"GENRE", "Hip-Hop"}}},
	} {
		path := filepath.Join(root, s.title, "1.mp3")
		writeFile(t, path, testaudio.AudioWithSeed(byte(i+1)))
		tagFile(t, ctx, path, append(s.tags, []string{"TITLE", s.title}))
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	check := func(when string) {
		t.Helper()
		for rule, want := range map[string]string{
			`{"is":{"genre":"Rock"}}`:                  "guest",
			`{"isNot":{"genre":"Rock"}}`:               "listed other solo",
			`{"is":{"genre":"Hip Hop"}}`:               "other solo",
			`{"contains":{"genre":"rock"}}`:            "guest listed",
			`{"is":{"artist":"Queen"}}`:                "guest listed solo",
			`{"is":{"artist":"queen ft David Bowie"}}`: "guest listed",
			`{"is":{"albumartist":"Queen"}}`:           "guest solo",
			`{"is":{"composer":"David Bowie"}}`:        "guest",
			`{"notContains":{"composer":"Bowie"}}`:     "listed other solo",
		} {
			im, err := playlist.ImportNSP([]byte(`{"all":[` + rule + `]}`))
			if err != nil {
				t.Fatalf("%s: %v", rule, err)
			}
			if got := ruleTitles(t, ctx, lib, im.Rule); got != want {
				t.Errorf("%s: %s finds %q, want %q", when, rule, got, want)
			}
		}
		verifyClean(t, ctx, lib)
	}
	check("scanned")
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	check("read again")
}

// TestAnImportedYearIsTheOriginals: over a file of one date, one with the original's beside it, and
// one with the release's too, where Navidrome's year is the file's own date.
func TestAnImportedYearIsTheOriginals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	for i, s := range []struct {
		title string
		dates [][]string
	}{
		{"one", [][]string{{"DATE", "1973"}}},
		{"remaster", [][]string{{"DATE", "2011"}, {"ORIGINALDATE", "1973-03-01"}}},
		{"late", [][]string{{"DATE", "2011"}}},
		{"three", [][]string{{"DATE", "1974"}, {"ORIGINALDATE", "1973"}, {"RELEASEDATE", "2011"}}},
	} {
		path := filepath.Join(root, s.title, "1.mp3")
		writeFile(t, path, id3v24(testaudio.AudioWithSeed(byte(i+1))))
		tagFile(t, ctx, path, append(s.dates, []string{"TITLE", s.title}, []string{"ARTIST", "Pink Floyd"}, []string{"ALBUM", "Album " + s.title}))
	}
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	im, err := playlist.ImportNSP([]byte(`{"all":[{"is":{"year":1973}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := ruleTitles(t, ctx, lib, im.Rule); got != "one remaster three" {
		t.Errorf("Navidrome's year 1973 finds %q, want one, remaster and three", got)
	}
}

// TestAListOfAlbumsNeedsNoSecondRead: an album's bucket and its page say who it is by and when it came,
// and names or an id lead to it, through a host's calls.
func TestAListOfAlbumsNeedsNoSecondRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	const release = "c0000000-0000-4000-8000-000000000001"
	paths := editionSongs(t, ctx, root, [][]string{{"DATE", "2011"}, {"ORIGINALDATE", "1973-03-01"}, {"ALBUMARTIST", "Pink Floyd feat. Clare Torry"}, {"MUSICBRAINZ_ALBUMID", release}})
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	res, err := lib.Facet(ctx, query.New(query.EntityItems).Build(), read.GroupAlbum, "", 0, "")
	if err != nil || len(res.Buckets) != 1 || res.Buckets[0].Album == nil {
		t.Fatalf("facet = %+v (err %v), want the one album", res, err)
	}
	b := res.Buckets[0]
	info, err := lib.EntityByPID(ctx, read.EntityAlbum, b.EntityPID)
	if err != nil {
		t.Fatal(err)
	}
	if a := b.Album; a.AddedNS == 0 || a.Year != 2011 || a.OriginalDate != "1973-03-01" || a.AlbumArtist != "Pink Floyd feat. Clare Torry" ||
		len(a.AlbumArtists) != 2 || a.AlbumArtists[1].Name != "Clare Torry" {
		t.Errorf("the bucket carries %+v", a)
	}
	if info.AlbumArtist != b.Album.AlbumArtist || !slices.Equal(info.AlbumArtists, b.Album.AlbumArtists) {
		t.Errorf("the album's page is by %q %+v, its bucket by %+v", info.AlbumArtist, info.AlbumArtists, b.Album)
	}
	refs := []read.AlbumRef{{ReleaseID: release}, {AlbumArtist: "pink floyd", Title: "dark side"}, {AlbumArtist: "Pink Floyd feat. Clare Torry", Title: "Dark Side"}, {AlbumArtist: "Clare Torry", Title: "Dark Side"}}
	want := [][]model.PID{{b.EntityPID}, {b.EntityPID}, {b.EntityPID}, nil}
	asked := func(when string) {
		t.Helper()
		got, err := lib.FindAlbums(ctx, refs)
		if err != nil || !slices.EqualFunc(got, want, slices.Equal[[]model.PID]) {
			t.Errorf("%s: found %v (err %v), want %v", when, got, err, want)
		}
	}
	asked("scanned")
	// Deleted, the album is held still, and says that nothing of it is left.
	var pids []model.PID
	for i := range paths {
		pids = append(pids, itemPIDByTitle(t, ctx, lib, "Song "+strconv.Itoa(i+1)))
	}
	plan, err := lib.PlanDeletePIDs(ctx, pids, model.DeleteTrash)
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := lib.ApplyDelete(ctx, plan); err != nil || rep.Trashed != len(pids) {
		t.Fatalf("delete = %+v (err %v)", rep, err)
	}
	asked("deleted")
	if info, err := lib.EntityByPID(ctx, read.EntityAlbum, b.EntityPID); err != nil || info.ItemCount != 0 {
		t.Errorf("the deleted album = %+v (err %v), want no items", info, err)
	}
	verifyClean(t, ctx, lib)
}
