package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// anchorSong is a song of an album titled Album in the folder its path names.
func anchorSong(path, artist string) trackSpec {
	name := strings.TrimSuffix(filepath.Base(path), ".flac")
	return trackSpec{path: path, essence: "e-" + path, content: "c-" + path, title: name, artist: artist, album: "Album"}
}

// albumsBy lists the albums that hold songs, each as its title and who its group is by.
func albumsBy(t *testing.T, st *Store) []string {
	t.Helper()
	rows, err := st.rdb().Query(`SELECT al.title || ' by ' || COALESCE(a.name, '-') || ' of ' || COUNT(*) FROM track t ` + liveMembers + ` JOIN album al ON al.id = t.album_id
		LEFT JOIN release_group rg ON rg.id = al.release_group_id LEFT JOIN artist a ON a.id = rg.primary_artist_id GROUP BY al.id ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantAlbums(t *testing.T, st *Store, step string, want ...string) {
	t.Helper()
	if got := albumsBy(t, st); !slices.Equal(got, want) {
		t.Errorf("%s: albums %q, want %q", step, got, want)
	}
	rep, err := st.VerifyDerived(context.Background())
	if err != nil || !rep.Consistent() {
		t.Errorf("%s: db verify: %+v, %v", step, rep, err)
	}
}

// TestAGuestPartsNoAlbum: songs of one title in one folder, none stating an album artist, are one
// album under the first artist each credits, however the guests on some of them are written.
func TestAGuestPartsNoAlbum(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		second func(s *trackSpec)
		want   []string
	}{
		{"feat.", func(s *trackSpec) { s.artist = "A feat. B" }, []string{"Album by A of 2"}},
		{"in brackets", func(s *trackSpec) { s.artist = "A (feat. B)" }, []string{"Album by A of 2"}},
		{"in square brackets", func(s *trackSpec) { s.artist = "A [ft. B]" }, []string{"Album by A of 2"}},
		{"semicolon", func(s *trackSpec) { s.artist = "A; B" }, []string{"Album by A of 2"}},
		{"an id each", func(s *trackSpec) { s.artist, s.mbArtists = "A feat. B", []string{"id-a", "id-b"} }, []string{"Album by A of 2"}},
		{"repeated values", func(s *trackSpec) { s.artist, s.artists = "A, B", []string{"A", "B"} }, []string{"Album by A of 2"}},
		{"one id for both", func(s *trackSpec) { s.artist, s.mbArtists = "A feat. B", []string{"id-ab"} }, []string{"Album by A feat. B of 1", "Album by A of 1"}},
		{"a stated album artist", func(s *trackSpec) { s.artist, s.albumArt = "A feat. B", "A feat. B" }, []string{"Album by A of 1", "Album by A of 1"}},
		{"another artist", func(s *trackSpec) { s.artist = "B feat. A" }, []string{"Album by A of 1", "Album by B of 1"}},
	} {
		for _, guestFirst := range []bool{false, true} {
			st, lib := entityFixture(t)
			songs := []trackSpec{anchorSong("/lib/x/one.flac", "A"), anchorSong("/lib/x/two.flac", "A")}
			c.second(&songs[1])
			if guestFirst {
				slices.Reverse(songs)
			}
			for _, s := range songs {
				putTrack(t, st, lib.ID, s)
			}
			wantAlbums(t, st, c.name, c.want...)
		}
	}
}

// TestACompilationWithNoAlbumArtistIsOneAlbum: iTunes writes the compilation flag and leaves the
// album artist blank. The songs are one album under Various Artists, and go on stating none.
func TestACompilationWithNoAlbumArtistIsOneAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	var pids []model.PID
	for _, artist := range []string{"A", "B feat. C", "C"} {
		s := anchorSong("/lib/x/"+artist+".flac", artist)
		s.compilation = true
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	wantAlbums(t, st, "scan", "Album by Various Artists of 3")
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM track WHERE album_artist <> ''"); n != 0 {
		t.Errorf("%d songs state an album artist, want none", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM item_contributor WHERE role = 'album_artist'"); n != 0 {
		t.Errorf("%d album artists credited, want none", n)
	}
	// The flag decides who the album is by, so an edit of it files the song again.
	if _, err := st.EditManyFields(ctx, pids, map[string]string{"compilation": "false"}, userAttr, model.LockOn.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	wantAlbums(t, st, "flag off", "Album by A of 1", "Album by B of 1", "Album by C of 1")
	if _, err := st.EditManyFields(ctx, pids, map[string]string{"compilation": "true"}, userAttr, model.LockOn.By(nil), model.ForceAll, false); err != nil {
		t.Fatal(err)
	}
	wantAlbums(t, st, "flag on", "Album by Various Artists of 3")
	for _, name := range []string{"A", "B", "C", "Various Artists"} {
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name = ?", name); n != 1 {
			t.Errorf("%d artists called %s after the edits, want 1", n, name)
		}
	}
}

// TestARenameOfVariousArtistsTakesItsFlaggedSongs: songs filed there by the flag alone spell the
// name nowhere, and are no reason to refuse its rename.
func TestARenameOfVariousArtistsTakesItsFlaggedSongs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	stated := anchorSong("/lib/y/two.flac", "B")
	stated.compilation, stated.albumArt, stated.album = true, "Various Artists", "Other"
	putTrack(t, st, lib.ID, flaggedSong("/lib/x/one.flac", "A"))
	putTrack(t, st, lib.ID, flaggedSong("/lib/x/four.flac", "B"))
	putTrack(t, st, lib.ID, stated)
	if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Various Artists"), map[string]string{"name": "Diverse"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("rename: %v", err)
	}
	wantAlbums(t, st, "renamed", "Album by Diverse of 2", "Other by Diverse of 1")
	putTrack(t, st, lib.ID, flaggedSong("/lib/x/three.flac", "C"))
	wantAlbums(t, st, "a song read after it", "Album by Diverse of 3", "Other by Diverse of 1")
}

// TestAnEditFilesASongAsAScanDoes: each way of giving a song its artist ends on the album a scan of
// the same credit files it on.
func TestAnEditFilesASongAsAScanDoes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, change := range map[string]func(st *Store, item model.PID) error{
		"edit": func(st *Store, item model.PID) error {
			return st.EditItemFields(ctx, item, map[string]string{"artist": "A (feat. C)"}, userAttr, model.LockOn.By(nil), model.ForceNone)
		},
		"credit": func(st *Store, item model.PID) error {
			_, _, err := st.SetItemCredits(ctx, item, model.RoleArtist, []string{"A", "C"}, userAttr, model.LockOn.By(nil), model.ForceNone, false)
			return err
		},
		"rename": func(st *Store, item model.PID) error {
			_, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "B"), map[string]string{"name": "A"}, userAttr, model.LockOn.By(nil), model.ForceNone)
			return err
		},
	} {
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, anchorSong("/lib/x/one.flac", "A"))
		item := putTrack(t, st, lib.ID, anchorSong("/lib/x/two.flac", "B (feat. C)")).ItemPID
		wantAlbums(t, st, name+", before", "Album by A of 1", "Album by B of 1")
		if err := change(st, item); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		wantAlbums(t, st, name, "Album by A of 2")
	}
	// A rename keeps the guest's brackets as they are written.
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, anchorSong("/lib/x/two.flac", "B (feat. C)"))
	if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "C"), map[string]string{"name": "D"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got := scalarStr(t, st, "SELECT artist FROM track"); got != "B (feat. D)" {
		t.Errorf("the credit reads %q after its guest was renamed, want B (feat. D)", got)
	}
}

// TestNamesOfSymbolsAreNames: Ed Sheeran's albums and the band "!!!" have no letter or digit in
// their names, and are albums and an artist like any other.
func TestNamesOfSymbolsAreNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	titles := []string{"+", "\u00d7", "\u00f7", "-", "+ (Deluxe)", "\u00f7 (Deluxe)"}
	var want []string
	for _, title := range titles {
		s := anchorSong("/lib/sheeran/"+title+".flac", "Ed Sheeran")
		s.album, s.albumArt = title, "Ed Sheeran"
		putTrack(t, st, lib.ID, s)
		want = append(want, title+" by Ed Sheeran of 1")
	}
	band := anchorSong("/lib/chk/one.flac", "!!!")
	guest := anchorSong("/lib/chk/two.flac", "!!! feat. Mates of State")
	putTrack(t, st, lib.ID, band)
	item := putTrack(t, st, lib.ID, guest).ItemPID
	nobody := anchorSong("/lib/rip/one.flac", "-")
	putTrack(t, st, lib.ID, nobody)
	want = append(want, "Album by !!! of 2")
	slices.Sort(want)
	wantAlbums(t, st, "scan", want...)
	if n := scalarInt(t, st, "SELECT COUNT(DISTINCT release_group_id) FROM album"); n != len(titles)+1 {
		t.Errorf("%d release groups, want %d", n, len(titles)+1)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name = '-'"); n != 0 {
		t.Error("an artist tag of \"-\" made an artist")
	}
	credits, err := st.ItemCredits(ctx, item)
	if err != nil || len(credits) != 2 || credits[0].Name != "!!!" || credits[1].Name != "Mates of State" {
		t.Errorf("credited %+v, %v", credits, err)
	}
	// Named by its symbols, the band is renamed and merged as any artist is.
	if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "!!!"), map[string]string{"name": "Chk Chk Chk"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got := scalarStr(t, st, "SELECT artist FROM track t JOIN playable_item pi ON pi.id = t.item_id WHERE pi.title = 'two'"); got != "Chk Chk Chk feat. Mates of State" {
		t.Errorf("the credit reads %q after the rename", got)
	}
}

// TestAnOldKeyIsCarriedOntoTheNewOne: a catalog built before a guest stopped parting an album has
// two of them. Read again, the songs are on one, the album whose key the rule changed.
func TestAnOldKeyIsCarriedOntoTheNewOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	songs := []trackSpec{anchorSong("/lib/x/one.flac", "A"), anchorSong("/lib/x/two.flac", "A feat. B")}
	putTrack(t, st, lib.ID, songs[1])
	// The keys the older rule made: the album was the whole credit's.
	for _, q := range []string{
		"UPDATE album SET match_key = replace(match_key, 'rg:a' || char(31), 'rg:a feat b' || char(31))",
		"UPDATE release_group SET match_key = replace(match_key, 'rg:a' || char(31), 'rg:a feat b' || char(31))",
	} {
		if _, err := st.wdb().ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	putTrack(t, st, lib.ID, songs[0])
	wantAlbums(t, st, "as it was built", "Album by A of 1", "Album by A of 1")
	kept := albumPIDByItem(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'two'")))
	for i := range songs {
		in := trackSpecInput(lib.ID, songs[i])
		in.ReResolve = true
		if _, err := st.PutScannedTrack(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	wantAlbums(t, st, "read again", "Album by A of 2")
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM track t JOIN album al ON al.id = t.album_id WHERE al.pid = ?", string(kept)); n != 2 {
		t.Errorf("%d of the songs are on the album whose key changed, want 2", n)
	}
}

// TestASongOfOneIDStaysByItsWholeCredit: one id beside "A feat. B" says that is one artist. The
// catalog keeps no such id on the song, and an edit or a put that says nothing of it files the
// song where the read of its file did.
func TestASongOfOneIDStaysByItsWholeCredit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	duo := anchorSong("/lib/x/two.flac", "A feat. B")
	duo.mbArtists = []string{"id-ab"}
	putTrack(t, st, lib.ID, anchorSong("/lib/x/one.flac", "A"))
	item := putTrack(t, st, lib.ID, duo).ItemPID
	album := albumPIDByItem(t, st, item)
	for _, edits := range []map[string]string{{"genre": "Rock"}, {"artist": "A feat. B", "album": "Album"}, {"compilation": "true"}, {"compilation": "false"}} {
		if err := st.EditItemFields(ctx, item, edits, userAttr, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
			t.Fatal(err)
		}
	}
	wantAlbums(t, st, "edited", "Album by A feat. B of 1", "Album by A of 1")
	if got := albumPIDByItem(t, st, item); got != album {
		t.Errorf("the song is on album %s, want %s, the one it was on", got, album)
	}
}

// TestAnArtistWithAGuestInTheNameIsRenamed: a file listing one id for "A (feat. B)" makes that one
// artist, as every such credit was before the splitter knew the brackets. The whole of it gives way
// to the new name, the closing bracket too.
func TestAnArtistWithAGuestInTheNameIsRenamed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for credit, want := range map[string]string{"A (feat. B)": "Duo", "A [ft. B (UK)]": "Duo", "A (feat. B": "Duo"} {
		st, lib := entityFixture(t)
		s := anchorSong("/lib/x/one.flac", credit)
		s.mbArtists = []string{"id-ab"}
		putTrack(t, st, lib.ID, s)
		if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", credit), map[string]string{"name": "Duo"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		if got := scalarStr(t, st, "SELECT artist FROM track"); got != want {
			t.Errorf("%s renamed reads %q, want %q", credit, got, want)
		}
		wantAlbums(t, st, credit, "Album by Duo of 1")
	}
}

// TestMangledNamesAreNobodys: letters saved in a character set without them read as question
// marks, those of one artist like those of any other.
func TestMangledNamesAreNobodys(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	for _, artist := range []string{"????", "?? ??", "???? & ???"} {
		putTrack(t, st, lib.ID, anchorSong("/lib/"+strings.ReplaceAll(artist, "?", "q")+"/one.flac", artist))
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist"); n != 0 {
		t.Errorf("%d artists, want none", n)
	}
	wantAlbums(t, st, "scan")
}

// TestTheCompilationFlagRenamesNobody: taking the flag off all that Various Artists has says whose
// the albums are, and not that Various Artists is called that now.
func TestTheCompilationFlagRenamesNobody(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	items := []model.PID{putTrack(t, st, lib.ID, flaggedSong("/lib/x/one.flac", "A")).ItemPID, putTrack(t, st, lib.ID, flaggedSong("/lib/x/two.flac", "B")).ItemPID}
	various := entityPID(t, st, "artist", "Various Artists")
	if _, err := st.EditManyFields(ctx, items, map[string]string{"compilation": "false"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	wantAlbums(t, st, "flag off", "Album by A of 1", "Album by B of 1")
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE pid = ?", string(various)); n != 1 {
		t.Error("Various Artists was merged into the song's artist")
	}
}

// TestASongJoinsAnIdentifiedAlbumByItsNames: an album keyed on a release id answers to no names,
// and a song given its title goes there by the names of the songs on it, a title of symbols and a
// compilation's included.
func TestASongJoinsAnIdentifiedAlbumByItsNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, title := range []string{"Night", "\u00f7 (Deluxe)"} {
		st, lib := entityFixture(t)
		for i, name := range []string{"one", "two"} {
			s := anchorSong("/lib/x/"+name+".flac", "A")
			s.album, s.mbRelease, s.compilation = title, "e0000000-0000-4000-8000-000000000002", i == 1
			putTrack(t, st, lib.ID, s)
		}
		for _, compilation := range []bool{false, true} {
			s := anchorSong(fmt.Sprintf("/lib/x/new-%v.flac", compilation), "A")
			s.album, s.compilation = "Other", compilation
			item := putTrack(t, st, lib.ID, s).ItemPID
			if err := st.EditItemFields(ctx, item, map[string]string{"album": title}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		}
		if n := scalarInt(t, st, "SELECT COUNT(DISTINCT album_id) FROM track"); n != 1 {
			t.Errorf("%s: the songs are on %d albums, want 1", title, n)
		}
	}
}

// TestAFolderSaysAnArtistOfSymbols: a folder named for a band whose name is symbols, or articles
// alone, says that band.
func TestAFolderSaysAnArtistOfSymbols(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		folder, name string
		want         bool
	}{
		{"!!!", "!!!", true}, {"!!!", "???", false}, {"The The", "The The", true}, {"The", "The The", false},
		{"Beatles, The", "The Beatles", true}, {"-", "-", false},
	} {
		if got := saysArtist(c.folder, c.name); got != c.want {
			t.Errorf("saysArtist(%q, %q) = %v", c.folder, c.name, got)
		}
	}
}

// TestASongRetaggedOffAMergedAlbumTakesNobodyAlong: a compilation's songs with the flag and without it
// are filed apart, so one of each has to answer for the rest when a song leaves their merged album.
func TestASongRetaggedOffAMergedAlbumTakesNobodyAlong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	songs := []trackSpec{anchorSong("/lib/x/one.flac", "Queen"), flaggedSong("/lib/x/two.flac", "Queen"), flaggedSong("/lib/x/three.flac", "Queen"),
		flaggedSong("/lib/x/four.flac", "Abba")}
	var pids []model.PID
	for _, s := range songs {
		pids = append(pids, putTrack(t, st, lib.ID, s).ItemPID)
	}
	wantAlbums(t, st, "scan", "Album by Queen of 1", "Album by Various Artists of 3")
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, albumPIDByItem(t, st, pids[1]), albumPIDByItem(t, st, pids[0])); err != nil {
		t.Fatal(err)
	}
	songs[2].album, songs[2].content = "Other", "retagged"
	putTrack(t, st, lib.ID, songs[2])
	if a, b := albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, pids[2]); a == b {
		t.Error("the songs that stayed went along with the one retagged")
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM track t JOIN album al ON al.id = t.album_id WHERE al.title = 'Album'"); n != 3 {
		t.Errorf("%d songs are on Album, want 3", n)
	}
}

// TestVariousArtistsOfFlaggedSongsAloneIsRenamed: in an iTunes library no compilation states an
// album artist, and the name is still the catalog's to change.
func TestVariousArtistsOfFlaggedSongsAloneIsRenamed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, flaggedSong("/lib/x/one.flac", "A"))
	putTrack(t, st, lib.ID, flaggedSong("/lib/x/two.flac", "B"))
	various := entityPID(t, st, "artist", "Various Artists")
	if _, err := st.RenameEntity(ctx, model.MergeArtist, various, map[string]string{"name": "Diverse"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if got := entityPID(t, st, "artist", "Diverse"); got != various {
		t.Errorf("Diverse is %s, want %s", got, various)
	}
	wantAlbums(t, st, "renamed", "Album by Diverse of 2")
	putTrack(t, st, lib.ID, flaggedSong("/lib/x/three.flac", "C"))
	wantAlbums(t, st, "a song read after it", "Album by Diverse of 3")
}

// TestAFolderOfFlaggedSongsIsItsArtists: a picture in an artist's folder is that artist's though
// the only album there is a best-of flagged as a compilation, and Various Artists' own folder is
// still theirs. The paths are native, as a scan's are, since a folder's prefix ends in the OS
// separator.
func TestAFolderOfFlaggedSongsIsItsArtists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	nat := filepath.FromSlash
	put := func(dir, artist, album string) {
		s := anchorSong(nat("/lib/"+dir+"/"+artist+".flac"), artist)
		s.album, s.compilation = album, true
		putTrack(t, st, lib.ID, s)
	}
	put("Queen/Greatest Hits", "Queen", "Greatest Hits")
	put("Q/Greatest Hits", "Queen", "Greatest Hits")
	put("Various Artists/Hits", "Abba", "Hits")
	put("Various Artists/Hits", "Blur", "Hits")
	for folder, want := range map[string]string{"Queen": "Queen", "Q": "Queen", "Various Artists": "Various Artists"} {
		own, err := st.ArtistFolderOwner(ctx, lib.ID, nat("/lib"), nat("/lib/"+folder))
		if err != nil {
			t.Fatal(err)
		}
		id := int64(scalarInt(t, st, "SELECT id FROM artist WHERE name = ?", want))
		if own.ArtistID != id {
			t.Errorf("%s is the folder of artist %d, want %s (%d)", folder, own.ArtistID, want, id)
		}
		if dirs, err := st.ArtistFolders(ctx, lib.ID, id); err != nil || !slices.ContainsFunc(dirs, func(d string) bool { return strings.HasPrefix(d, nat("/lib/"+folder+"/")) }) {
			t.Errorf("%s has albums in %q (%v), want one in %s", want, dirs, err, folder)
		}
	}
}

// TestAMixedCompilationFlagIsReported: a flag on some songs of a compilation with no album artist
// makes two of it, which the audit says of both. One artist's best-of stays one, and is reported once.
func TestAMixedCompilationFlagIsReported(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	for i, artist := range []string{"Queen", "Queen", "Abba"} {
		s := anchorSong(fmt.Sprintf("/lib/x/%d.flac", i), artist)
		s.trackNo, s.compilation = i+1, i > 0
		putTrack(t, st, lib.ID, s)
		s = anchorSong(fmt.Sprintf("/lib/best/%d.flac", i), "Queen")
		s.album, s.trackNo, s.compilation = "Best", i+1, i > 0
		putTrack(t, st, lib.ID, s)
	}
	for i, artist := range []string{"Queen", "Abba"} {
		s := anchorSong(fmt.Sprintf("/lib/apart%d/%s.flac", i, artist), artist)
		s.album, s.compilation = "Apart", i > 0
		putTrack(t, st, lib.ID, s)
	}
	issues, err := st.InconsistentAlbums(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, is := range issues {
		titles = append(titles, is.Title)
		if is.Problem != "mixed compilation flag" {
			t.Errorf("issue = %+v", is)
		}
	}
	if !slices.Equal(titles, []string{"Album", "Album", "Best"}) {
		t.Errorf("issues of %q, want one for each half of Album and one for Best", titles)
	}
}

// TestAFillerAlbumArtistIsNone: a dash in the album artist, as in the artist, is a field filled for
// the sake of it.
func TestAFillerAlbumArtistIsNone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	plain, filler := anchorSong("/lib/x/one.flac", "Queen"), anchorSong("/lib/x/two.flac", "Queen feat. Abba")
	filler.albumArt = "-"
	putTrack(t, st, lib.ID, plain)
	putTrack(t, st, lib.ID, filler)
	for _, artist := range []string{"Queen", "Abba"} {
		flagged := flaggedSong("/lib/y/"+artist+".flac", artist)
		flagged.album, flagged.albumArt = "Hits", "-"
		putTrack(t, st, lib.ID, flagged)
	}
	wantAlbums(t, st, "scan", "Album by Queen of 2", "Hits by Various Artists of 2")
	for from, to := range map[string]string{"Queen": "Q", "Various Artists": "Diverse"} {
		if _, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", from), map[string]string{"name": to}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Errorf("rename %s: %v", from, err)
		}
	}
	wantAlbums(t, st, "renamed", "Album by Q of 2", "Hits by Diverse of 2")
}

// TestAFillerAlbumTitleIsNone: radio rips fill the album with a separator. A dash is a title where
// the file names an album artist, as a store's copy of Ed Sheeran's does.
func TestAFillerAlbumTitleIsNone(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	for i, title := range []string{"-", "_", ".", "--", "...", "?????? ?????"} {
		s := anchorSong(fmt.Sprintf("/lib/%d/one.flac", i), "Queen")
		s.album = title
		putTrack(t, st, lib.ID, s)
	}
	s := anchorSong("/lib/sheeran/one.flac", "Ed Sheeran")
	s.album, s.albumArt = "-", "Ed Sheeran"
	putTrack(t, st, lib.ID, s)
	wantAlbums(t, st, "scan", "- by Ed Sheeran of 1")
}

// TestABracketedNameIsTheNameItSpells: words in brackets after symbols say how the name is read,
// and in a title they can name an edition instead.
func TestABracketedNameIsTheNameItSpells(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	for i, s := range [][2]string{{"Crosses", "Blackstar"}, {"\u2020\u2020\u2020 (Crosses)", "\u2605 (Blackstar)"}, {"Crosses", "+ (Deluxe)"}, {"Crosses", "\u00f7 (Deluxe)"}} {
		song := anchorSong(fmt.Sprintf("/lib/%d/one.flac", i), s[0])
		song.album = s[1]
		putTrack(t, st, lib.ID, song)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist"); n != 1 {
		t.Errorf("%d artists, want 1", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM release_group"); n != 3 {
		t.Errorf("%d release groups, want Blackstar and the two deluxe editions", n)
	}
}
