package sqlite

import (
	"context"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
)

const creditRelease = "a0000000-0000-4000-8000-00000000c0de"

// creditTrack is track n of one release, whose tracks share an album whatever album artist each
// states.
func creditTrack(n int, albumArtist string) trackSpec {
	s := strconv.Itoa(n)
	return trackSpec{path: "/lib/Hits/" + s + ".flac", essence: "hits-" + s, content: "hits-" + s, title: "Hit " + s,
		artist: "Singer", albumArt: albumArtist, album: "Hits", trackNo: n, mbRelease: creditRelease, preserveLocks: true}
}

// creditOf reads the one album titled Hits, its artists by name, checking the single read against
// the batch and each artist's pid against its row.
func creditOf(t *testing.T, st *Store) (string, []string) {
	t.Helper()
	ctx := context.Background()
	pid := entityPIDByName(t, st, "album", "title", "Hits")
	info, err := st.EntityByPID(ctx, read.EntityAlbum, pid)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := st.EntityByPIDs(ctx, read.EntityAlbum, []model.PID{pid})
	if err != nil || !reflect.DeepEqual(batch[pid], info) {
		t.Errorf("batch %+v (err %v), single %+v", batch[pid], err, info)
	}
	var names []string
	for _, a := range info.AlbumArtists {
		names = append(names, a.Name)
		if want := entityPIDByName(t, st, "artist", "name", a.Name); a.PID != want {
			t.Errorf("%s is %s on the album, want %s", a.Name, a.PID, want)
		}
	}
	return info.AlbumArtist, names
}

func wantCredit(t *testing.T, st *Store, text string, names ...string) {
	t.Helper()
	if got, artists := creditOf(t, st); got != text || !slices.Equal(artists, names) {
		t.Errorf("credited to %q, artists %q, want %q, %q", got, artists, text, names)
	}
	assertVerifyClean(t, st)
}

// TestAnAlbumSaysWhoItIsCreditedTo: the album artist its tracks state and the artists that names,
// in order. Where they disagree it is by the artist most of them name first, then by the text most
// of those have.
func TestAnAlbumSaysWhoItIsCreditedTo(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		state []string // the album artist, by track
		text  string
		names []string
	}{
		{"agreeing", []string{"Queen", "Queen"}, "Queen", []string{"Queen"}},
		{"none stated", []string{"", ""}, "", nil},
		{"a filler is none", []string{"-", ""}, "", nil},
		{"one states it", []string{"", "Queen", ""}, "Queen", []string{"Queen"}},
		{"a joint credit", []string{"Queen feat. David Bowie"}, "Queen feat. David Bowie", []string{"Queen", "David Bowie"}},
		{"the artist most name", []string{"Paul", "Paul", "Queen", "Queen feat. David Bowie", "Queen feat. David Bowie"},
			"Queen feat. David Bowie", []string{"Queen", "David Bowie"}},
		{"a tie goes to the first cataloged", []string{"Paul", "Queen"}, "Paul", []string{"Paul"}},
		{"the first of either, not the last", []string{"Paul", "Queen", "Queen", "Paul"}, "Paul", []string{"Paul"}},
		{"and so does one between texts", []string{"Queen", "Queen feat. David Bowie"}, "Queen", []string{"Queen"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			for i, s := range c.state {
				putTrack(t, st, lib.ID, creditTrack(i+1, s))
			}
			wantCredit(t, st, c.text, c.names...)
		})
	}
}

// TestAListedAlbumArtistIsSeveral: a file repeating the tag names each artist, whatever its text
// would split into.
func TestAListedAlbumArtistIsSeveral(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	s := creditTrack(1, "Simon & Garfunkel, Queen")
	s.albumArtists = []string{"Simon & Garfunkel", "Queen"}
	putTrack(t, st, lib.ID, s)
	wantCredit(t, st, "Simon & Garfunkel, Queen", "Simon & Garfunkel", "Queen")
}

// TestAnAlbumsCreditFollowsItsTracks: through an edit, the trash and back, and the end of the
// track it was read from. Each move names the album in the change log.
func TestAnAlbumsCreditFollowsItsTracks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	var puts []*model.ScanItemResult
	for i, s := range []string{"Queen", "Queen", "Paul"} {
		puts = append(puts, putTrack(t, st, lib.ID, creditTrack(i+1, s)))
	}
	wantCredit(t, st, "Queen", "Queen")
	album := string(entityPIDByName(t, st, "album", "title", "Hits"))
	moved := func(what string, move func()) {
		t.Helper()
		seq := latestSeq(t, st)
		move()
		if changeCountFor(t, st, seq, "album", album, model.OpUpdate) == 0 {
			t.Errorf("%s names the album in no change row", what)
		}
	}
	moved("an edit", func() {
		if err := st.EditItemField(ctx, puts[1].ItemPID, "album_artist", "Queen feat. Paul", userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		if err := st.EditItemField(ctx, puts[0].ItemPID, "album_artist", "Queen feat. Paul", userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
	})
	wantCredit(t, st, "Queen feat. Paul", "Queen", "Paul")
	moved("the trash", func() {
		trashItemFile(t, st, puts[0])
		trashItemFile(t, st, puts[1])
	})
	wantCredit(t, st, "Paul", "Paul")
	putTrack(t, st, lib.ID, creditTrack(1, "Queen feat. Paul"))
	putTrack(t, st, lib.ID, creditTrack(2, "Queen feat. Paul"))
	wantCredit(t, st, "Queen feat. Paul", "Queen", "Paul")
	// The row of the track the artists are read from goes for good.
	moved("a removed file", func() {
		for _, p := range puts[:2] {
			if _, err := st.wdb().ExecContext(ctx, "DELETE FROM file WHERE pid = ?", string(p.FilePID)); err != nil {
				t.Fatal(err)
			}
			if _, err := st.wdb().ExecContext(ctx, "DELETE FROM playable_item WHERE pid = ?", string(p.ItemPID)); err != nil {
				t.Fatal(err)
			}
		}
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM album WHERE credit_item_id IS NULL"); n != 1 {
			t.Errorf("%d albums point at no track once it is gone, want the one", n)
		}
		if rep, err := st.VerifyDerived(ctx); err != nil || rep.AlbumCreditDrift != 1 || rep.Consistent() {
			t.Errorf("verify = %+v (err %v), want one album's credit off", rep, err)
		}
		if rep, err := st.RefreshRollups(ctx); err != nil || rep.AlbumCredits != 1 {
			t.Errorf("repair = %+v (err %v), want one album's credit", rep, err)
		}
	})
	if got, names := creditOf(t, st); got != "Paul" || !slices.Equal(names, []string{"Paul"}) {
		t.Errorf("credited to %q, %q after the repair, want Paul", got, names)
	}
}

// TestAGuestIsNoWordOnTheAlbumsCredit: a song put on the album has none while the album has a song
// of its own.
func TestAGuestIsNoWordOnTheAlbumsCredit(t *testing.T) {
	t.Parallel()
	st, _, album, _ := heldFixture(t)
	if got := scalarStr(t, st, "SELECT album_artist FROM album WHERE id = ?", album); got != "Alpha" {
		t.Errorf("credited to %q beside a guest, want Alpha", got)
	}
	trashItemFile(t, st, &model.ScanItemResult{FilePID: heldFilePID(t, st, "T1"), ItemPID: heldPID(t, st, "T1")})
	trashItemFile(t, st, &model.ScanItemResult{FilePID: heldFilePID(t, st, "T2"), ItemPID: heldPID(t, st, "T2")})
	assertVerifyClean(t, st)
}

// TestAMergedArtistsVotesAreOne: two spellings of an artist, merged, outvote the one that led.
func TestAMergedArtistsVotesAreOne(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	for i, s := range []string{"Paul", "Paul", "Queen", "The Queens"} {
		putTrack(t, st, lib.ID, creditTrack(i+1, s))
	}
	putTrack(t, st, lib.ID, creditTrack(5, "The Queens"))
	wantCredit(t, st, "Paul", "Paul")
	if _, err := st.MergeEntity(context.Background(), model.MergeArtist, entityPID(t, st, "artist", "Queen"), entityPID(t, st, "artist", "The Queens")); err != nil {
		t.Fatal(err)
	}
	wantCredit(t, st, "The Queens", "Queen")
}

// TestANewAlbumsCreditDoesNotWaitForTheSettle: a scan's puts leave the rollups for its next settle,
// and a new album says whose it is before then.
func TestANewAlbumsCreditDoesNotWaitForTheSettle(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	s := creditTrack(1, "Queen")
	s.deferRollups = true
	putTrack(t, st, lib.ID, s)
	if got, names := creditOf(t, st); got != "Queen" || strings.Join(names, "") != "Queen" {
		t.Errorf("credited to %q, %q before the settle, want Queen", got, names)
	}
}

func heldFilePID(t *testing.T, st *Store, title string) model.PID {
	t.Helper()
	return model.PID(scalarStr(t, st, `SELECT f.pid FROM playable_item pi JOIN item_file jf ON jf.item_id = pi.id JOIN file f ON f.id = jf.file_id WHERE pi.title = ?`, title))
}

// TestAnAlbumBucketCarriesWhatAListIsOrderedBy: the latest arrival among the items it counts, and
// the album's own year, first date and credit. The bucket of no album has none, nor does one of
// another dimension.
func TestAnAlbumBucketCarriesWhatAListIsOrderedBy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	other, err := st.EnsureLibrary(ctx, &model.Library{Root: []byte("/other"), DisplayRoot: "/other", Mode: model.ModeManaged, Profile: "waxbin-native"})
	if err != nil {
		t.Fatal(err)
	}
	added := func(item model.PID, ns int64) {
		t.Helper()
		if _, err := st.wdb().ExecContext(ctx, "UPDATE playable_item SET created_at = ? WHERE pid = ?", ns, string(item)); err != nil {
			t.Fatal(err)
		}
	}
	for i, ns := range []int64{300, 100} {
		s := creditTrack(i+1, "Queen feat. David Bowie")
		s.year, s.originalDate, s.genre = 2011, "1981-10-26", "Rock"
		added(putTrack(t, st, lib.ID, s).ItemPID, ns)
	}
	late := creditTrack(3, "Queen feat. David Bowie")
	late.path = "/other/Hits/3.flac"
	added(putTrack(t, st, other.ID, late).ItemPID, 900)
	added(putTrack(t, st, lib.ID, trackSpec{path: "/lib/loose.flac", essence: "loose", content: "loose", title: "Loose", artist: "Singer"}).ItemPID, 700)
	added(putTrack(t, st, lib.ID, trackSpec{path: "/lib/Plain/1.flac", essence: "plain", content: "plain", title: "P", artist: "Singer", album: "Plain"}).ItemPID, 500)

	facet := func(q query.Query, g read.GroupBy) *read.FacetResult {
		t.Helper()
		res, err := st.Facet(ctx, q, g, "", 0, "")
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := facet(query.New(query.EntityItems).Build(), read.GroupAlbum)
	hits, _ := bucketByDisplay(res, "Hits")
	want := &read.AlbumBucket{AddedNS: 900, Year: 2011, OriginalDate: "1981-10-26", AlbumArtist: "Queen feat. David Bowie",
		AlbumArtists: []read.CreditedArtist{{PID: entityPIDByName(t, st, "artist", "name", "Queen"), Name: "Queen"},
			{PID: entityPIDByName(t, st, "artist", "name", "David Bowie"), Name: "David Bowie"}}}
	if !reflect.DeepEqual(hits.Album, want) {
		t.Errorf("the bucket carries %+v, want %+v", hits.Album, want)
	}
	if plain, _ := bucketByDisplay(res, "Plain"); !reflect.DeepEqual(plain.Album, &read.AlbumBucket{AddedNS: 500}) {
		t.Errorf("an album stating nothing carries %+v, want its arrival alone", plain.Album)
	}
	if none, ok := bucketByDisplay(res, read.NonAlbum); !ok || none.Album != nil {
		t.Errorf("the bucket of no album carries %+v, want nothing", none.Album)
	}
	// Kept to one library, it says nothing of the song in the other.
	scoped := facet(query.New(query.EntityItems).Where("library", query.OpIs, string(lib.PID)).Build(), read.GroupAlbum)
	if hits, _ := bucketByDisplay(scoped, "Hits"); hits.Album == nil || hits.Album.AddedNS != 300 || hits.Count != 2 {
		t.Errorf("in one library the bucket is %+v (%+v), want two songs, the latest at 300", hits, hits.Album)
	}
	for _, g := range read.GroupBys() {
		if g == read.GroupAlbum {
			continue
		}
		for _, b := range facet(query.New(query.EntityItems).Build(), g).Buckets {
			if b.Album != nil {
				t.Errorf("a bucket by %s carries %+v, want nothing", g, b.Album)
			}
		}
	}
}

// TestASearchNamesAnAlbumByItsCredit: whichever of its songs found it. An album whose songs state no
// album artist goes by the artist it is filed under, not by a song's guest.
func TestASearchNamesAnAlbumByItsCredit(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	for i, s := range []string{"Paul", "Queen", "Queen"} {
		s := creditTrack(i+1, s)
		s.title = []string{"Prologue", "Middle", "Finale"}[i]
		putTrack(t, st, lib.ID, s)
	}
	for i, artist := range []string{"Gorillaz feat. De La Soul", "Gorillaz"} {
		n := strconv.Itoa(i)
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/Demon/" + n + ".flac", essence: "demon" + n, content: "demon" + n,
			title: []string{"Feelgood", "Dare"}[i], artist: artist, album: "Demon Days"})
	}
	for q, want := range map[string][2]string{
		"prologue": {"Hits", "Queen"}, "finale": {"Hits", "Queen"}, "hits": {"Hits", "Queen"},
		"feelgood": {"Demon Days", "Gorillaz"}, "demon days": {"Demon Days", "Gorillaz"},
	} {
		res := search(t, st, q, read.SearchOptions{})
		if len(res.Albums) != 1 || res.Albums[0].Title != want[0] || res.Albums[0].Subtitle != want[1] {
			t.Errorf("search %q finds the albums %+v, want %s by %s", q, res.Albums, want[0], want[1])
		}
	}
}

// TestAnAlbumsNewArtistIsAnnounced: the artists of a credit can change under the text that names
// them, by a merge, of a guest as of the first, or by a credit taken apart. The album says so.
func TestAnAlbumsNewArtistIsAnnounced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, creditTrack(1, "Hall & Oates feat. Bowie"))
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/x/1.flac", essence: "x", content: "x", title: "X", artist: "David Bowie", album: "X"})
	album := string(entityPIDByName(t, st, "album", "title", "Hits"))
	announced := func(what string, change func() error, names ...string) {
		t.Helper()
		seq := latestSeq(t, st)
		if err := change(); err != nil {
			t.Fatal(err)
		}
		wantCredit(t, st, "Hall & Oates feat. Bowie", names...)
		if n := changeCountFor(t, st, seq, "album", album, model.OpUpdate); n != 1 {
			t.Errorf("%s names the album in %d change rows, want one", what, n)
		}
	}
	announced("a guest's merge", func() error {
		_, err := st.MergeEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "David Bowie"), entityPID(t, st, "artist", "Bowie"))
		return err
	}, "Hall & Oates", "David Bowie")
	one := putTrack(t, st, lib.ID, trackSpec{path: "/lib/s/1.flac", essence: "s", content: "s", title: "S", artist: "Simon & Garfunkel", albumArt: "Simon & Garfunkel", album: "Bookends"})
	bookends := string(entityPIDByName(t, st, "album", "title", "Bookends"))
	seq := latestSeq(t, st)
	if _, _, err := st.SetItemCredits(ctx, one.ItemPID, model.RoleAlbumArtist, []string{"Simon", "Garfunkel"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	info, err := st.EntityByPID(ctx, read.EntityAlbum, model.PID(bookends))
	if err != nil || len(info.AlbumArtists) != 2 {
		t.Fatalf("Bookends = %+v (err %v), want two artists", info, err)
	}
	if n := changeCountFor(t, st, seq, "album", bookends, model.OpUpdate); n == 0 {
		t.Error("a credit taken apart names its album in no change row")
	}
}

// TestACreditPartedUnderItsTextIsAnnounced: one id beside "Alpha feat. Beta" makes it one artist, and
// the second id a tagger adds makes it two, as does a person who takes a credit apart. The album, keyed
// by its release, is otherwise as it was, and says so in the change log, by a scan's settle too.
func TestACreditPartedUnderItsTextIsAnnounced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const first, second = "d0000000-0000-4000-8000-000000000001", "d0000000-0000-4000-8000-000000000002"
	for _, how := range []string{"retag", "retag in a scan", "by hand"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			settle := func() {
				t.Helper()
				if _, err := st.SettleRollups(ctx); err != nil {
					t.Fatal(err)
				}
			}
			text, names := "Alpha feat. Beta", []string{"Alpha", "Beta"}
			if how == "by hand" {
				text, names = "Simon & Garfunkel", []string{"Simon", "Garfunkel"}
			}
			s := creditTrack(1, text)
			s.deferRollups, s.mbAlbumArtists = how == "retag in a scan", []string{first}
			res := putTrack(t, st, lib.ID, s)
			settle()
			wantCredit(t, st, text, text)
			album := string(entityPIDByName(t, st, "album", "title", "Hits"))
			seq := latestSeq(t, st)
			if how == "by hand" {
				if _, _, err := st.SetItemCredits(ctx, res.ItemPID, model.RoleAlbumArtist, names, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
					t.Fatal(err)
				}
			} else {
				s.content, s.mbAlbumArtists = "retagged", []string{first, second}
				putTrack(t, st, lib.ID, s)
			}
			settle()
			wantCredit(t, st, text, names...)
			if changeCountFor(t, st, seq, "album", album, model.OpUpdate) == 0 {
				t.Error("the album's new artists are in no change row")
			}
			// Read again as it is, it has nothing to say.
			seq = latestSeq(t, st)
			s.content = "again"
			putTrack(t, st, lib.ID, s)
			settle()
			if n := changeCountFor(t, st, seq, "album", album, model.OpUpdate); how != "by hand" && n != 0 {
				t.Errorf("a read that changes nothing names the album in %d change rows", n)
			}
		})
	}
}
