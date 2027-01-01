package tests

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
)

// sortSongs writes one MP3 per name, each with the tags given for it, scans them and returns the
// library with the folder they are in.
func sortSongs(t *testing.T, ctx context.Context, songs map[string][][]string) (*waxbin.Library, string) {
	t.Helper()
	root := t.TempDir()
	n := byte(0)
	for name, tags := range songs {
		n++
		path := filepath.Join(root, name+".mp3")
		writeFile(t, path, id3v24(testaudio.AudioWithSeed(n)))
		tagFile(t, ctx, path, append([][]string{{"TITLE", name}, {"ALBUM", "Hits"}}, tags...))
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	return lib, root
}

// wantSorts compares ARTISTSORT and ALBUMARTISTSORT of a file, and what the catalog has of its song,
// with want, the two parted by "|".
func wantSorts(t *testing.T, ctx context.Context, lib *waxbin.Library, root, song, want string) {
	t.Helper()
	path := filepath.Join(root, song+".mp3")
	if got := strings.Join(rawTag(t, ctx, path, "ARTISTSORT"), ";") + "|" + strings.Join(rawTag(t, ctx, path, "ALBUMARTISTSORT"), ";"); got != want {
		t.Errorf("%s: the file spells %q, want %q", song, got, want)
	}
	it, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, song))
	if err != nil {
		t.Fatal(err)
	}
	if got := it.ArtistSort + "|" + it.AlbumArtistSort; got != want {
		t.Errorf("%s: the catalog spells %q, want %q", song, got, want)
	}
	if owed := owedOn(t, ctx, lib, it.PID); len(owed) > 0 {
		t.Errorf("%s: the file owes %v, want nothing", song, owed)
	}
}

// TestASongsArtistIsSpelledInItsFile: the two spellings of one song, set, kept through a scan, kept
// beside a new name while locked, dropped with the name otherwise, and cleared.
func TestASongsArtistIsSpelledInItsFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root := sortSongs(t, ctx, map[string][][]string{
		"One": {{"ARTIST", "David Bowie"}, {"ALBUMARTIST", "David Bowie"}},
		"Two": {{"ARTIST", "David Bowie"}, {"ALBUMARTIST", "David Bowie"}},
	})
	one := itemPIDByTitle(t, ctx, lib, "One")
	edit := func(lock model.LockChange, fields ...string) {
		t.Helper()
		edits := map[string]string{}
		for i := 0; i < len(fields); i += 2 {
			edits[fields[i]] = fields[i+1]
		}
		if err := lib.EditFields(ctx, one, edits, waxbin.EditOptions{WriteBack: true, Lock: lock, Force: model.ForceAll}); err != nil {
			t.Fatal(err)
		}
	}
	edit(model.LockUnchanged, "artist_sort", "Bowie, David", "album_artist_sort", "Bowie, D.")
	wantSorts(t, ctx, lib, root, "One", "Bowie, David|Bowie, D.")
	wantSorts(t, ctx, lib, root, "Two", "|")
	artist, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := lib.EntityByPID(ctx, read.EntityArtist, artist.ArtistPID); err != nil || info.SortKey != model.SortKey("Bowie, D.") && info.SortKey != model.SortKey("Bowie, David") {
		t.Errorf("the artist sorts by %q (%v), want a spelling the song gives", info.SortKey, err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	wantSorts(t, ctx, lib, root, "One", "Bowie, David|Bowie, D.")
	// Locked, they outlast the names they were given beside, and a credit edit too.
	edit(model.LockOn, "artist_sort", "Jones, David", "album_artist_sort", "Jones, D.")
	edit(model.LockUnchanged, "artist", "Ziggy Stardust", "album_artist", "Ziggy Stardust")
	wantSorts(t, ctx, lib, root, "One", "Jones, David|Jones, D.")
	if _, _, err := lib.SetCredits(ctx, one, model.RoleArtist, []string{"Aladdin Sane"}, waxbin.CreditEditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	wantSorts(t, ctx, lib, root, "One", "Jones, David|Jones, D.")
	// Unlocked, each goes with its name, and one edited beside it stays.
	edit(model.LockOff, "artist_sort", "Jones, David", "album_artist_sort", "Jones, D.")
	edit(model.LockUnchanged, "artist", "Tin Machine", "album_artist", "Tin Machine", "album_artist_sort", "Machine, Tin")
	wantSorts(t, ctx, lib, root, "One", "|Machine, Tin")
	edit(model.LockUnchanged, "album_artist_sort", "")
	wantSorts(t, ctx, lib, root, "One", "|")
	verifyClean(t, ctx, lib)
}

// TestAnArtistsSortSpellsTheirOwnCredits: an artist's sort goes where a credit names the artist alone,
// under the tag of that credit. A joint credit's tag spells everybody in it, and a song held to a
// spelling of its own keeps it.
func TestAnArtistsSortSpellsTheirOwnCredits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root := sortSongs(t, ctx, map[string][][]string{
		"own":   {{"ARTIST", "David Bowie"}, {"ALBUMARTIST", "David Bowie"}},
		"joint": {{"ARTIST", "David Bowie feat. Queen"}, {"ARTISTSORT", "Bowie, David feat. Queen"}, {"ALBUMARTIST", "David Bowie"}, {"ALBUMARTISTSORT", "Bowie"}},
		"guest": {{"ARTIST", "Queen"}, {"ALBUMARTIST", "David Bowie"}},
		"alone": {{"ARTIST", "David Bowie"}},
		"held":  {{"ARTIST", "David Bowie"}, {"ALBUMARTIST", "David Bowie"}},
	})
	if err := lib.EditFields(ctx, itemPIDByTitle(t, ctx, lib, "held"), map[string]string{"artist_sort": "Ziggy"}, waxbin.EditOptions{WriteBack: true, Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	bowie, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, "own"))
	if err != nil {
		t.Fatal(err)
	}
	sort := func(artist model.PID, spelling string, writeBack bool) {
		t.Helper()
		if _, err := lib.EditEntity(ctx, model.MergeArtist, artist, map[string]string{"sort": spelling}, waxbin.EntityEditOptions{WriteBack: writeBack}); err != nil {
			t.Fatal(err)
		}
	}
	sort(bowie.ArtistPID, "Bowie, David", true)
	for song, want := range map[string]string{
		"own": "Bowie, David|Bowie, David", "joint": "Bowie, David feat. Queen|Bowie, David", "guest": "|Bowie, David", "alone": "Bowie, David|", "held": "Ziggy|Bowie, David",
	} {
		wantSorts(t, ctx, lib, root, song, want)
	}
	// Two artists of one file are owed apart: writing the one leaves the other's owed.
	queen, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, "guest"))
	if err != nil {
		t.Fatal(err)
	}
	sort(queen.ArtistPID, "Queen (band)", false)
	sort(bowie.ArtistPID, "Bowie", true)
	if owed := owedOn(t, ctx, lib, queen.PID); len(owed) != 1 || owed[0] != "artist.sort" {
		t.Errorf("the guest's file owes %v, want the guest's sort still", owed)
	}
	sort(queen.ArtistPID, "Queen (band)", true)
	wantSorts(t, ctx, lib, root, "guest", "Queen (band)|Bowie")
	// The album artist's spelling came from the artist's edit in the end, not from the song's.
	if err := lib.EditFields(ctx, queen.PID, map[string]string{"album_artist_sort": "Jones"}, waxbin.EditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	sort(bowie.ArtistPID, "Bowie (singer)", true)
	rows, err := lib.Provenance(ctx, queen.PID)
	if err != nil || len(rows) != 0 {
		t.Errorf("the song's rows = %+v (%v), want none left of its own spelling", rows, err)
	}
	sort(bowie.ArtistPID, "", true)
	for song, want := range map[string]string{"own": "|", "joint": "Bowie, David feat. Queen|", "guest": "Queen (band)|", "held": "Ziggy|"} {
		wantSorts(t, ctx, lib, root, song, want)
	}
	verifyClean(t, ctx, lib)
}

// TestAnOwedSortGoesWithTheCreditItWasFor: a song owes its artist's sort, and then credits a guest beside
// them, gives its album to somebody else, or is held to a spelling of its own. Its file has no place for that
// sort then and owes it no more. One that still has is owed it.
func TestAnOwedSortGoesWithTheCreditItWasFor(t *testing.T) {
	t.Parallel()
	edit := func(lock model.LockChange, field, value string) func(context.Context, *waxbin.Library, model.PID) error {
		return func(ctx context.Context, lib *waxbin.Library, song model.PID) error {
			return lib.EditFields(ctx, song, map[string]string{field: value}, waxbin.EditOptions{Lock: lock, WriteBack: true})
		}
	}
	for name, c := range map[string]struct {
		albumArtist string
		do          func(context.Context, *waxbin.Library, model.PID) error
		owes        bool
	}{
		"a guest":                {"", edit(model.LockUnchanged, "artist", "Old feat. New"), false},
		"a guest on their album": {"Old", edit(model.LockUnchanged, "artist", "Old feat. New"), true},
		"another album artist's": {"Old", edit(model.LockUnchanged, "album_artist", "DJ"), true},
		"somebody else's song":   {"Old", edit(model.LockUnchanged, "artist", "New"), true},
		"a credit": {"", func(ctx context.Context, lib *waxbin.Library, song model.PID) error {
			_, _, err := lib.SetCredits(ctx, song, model.RoleArtist, []string{"Old", "New"}, waxbin.CreditEditOptions{WriteBack: true})
			return err
		}, false},
		"a spelling of its own": {"", edit(model.LockOn, "artist_sort", "Olde"), false},
		"a lock on the one it has": {"", func(ctx context.Context, lib *waxbin.Library, song model.PID) error {
			return lib.Lock(ctx, song, waxbin.LockOptions{}, "artist_sort")
		}, false},
		"another program's new guest": {"", nil, false},
		"a credit on somebody else's album": {"DJ", func(ctx context.Context, lib *waxbin.Library, song model.PID) error {
			_, _, err := lib.SetCredits(ctx, song, model.RoleArtist, []string{"Old", "New"}, waxbin.CreditEditOptions{WriteBack: true})
			return err
		}, false},
		"a lock that is let go": {"", func(ctx context.Context, lib *waxbin.Library, song model.PID) error {
			if err := lib.Lock(ctx, song, waxbin.LockOptions{}, "artist_sort"); err != nil {
				return err
			}
			return lib.Unlock(ctx, song, "artist_sort")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			tags := [][]string{{"ARTIST", "Old"}}
			if c.albumArtist != "" {
				tags = append(tags, []string{"ALBUMARTIST", c.albumArtist})
			}
			lib, root := sortSongs(t, ctx, map[string][][]string{"Song": tags, "Other": {{"ARTIST", "Old"}}})
			song := itemPIDByTitle(t, ctx, lib, "Song")
			it, err := lib.Get(ctx, song)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lib.EditEntity(ctx, model.MergeArtist, it.ArtistPID, map[string]string{"sort": "Old, The"}, waxbin.EntityEditOptions{}); err != nil {
				t.Fatal(err)
			}
			if c.do == nil {
				tagFile(t, ctx, filepath.Join(root, "Song.mp3"), [][]string{{"ARTIST", "Old feat. New"}})
				scanLib(t, ctx, lib)
			} else if err := c.do(ctx, lib, song); err != nil {
				t.Fatal(err)
			}
			if got := owesAny(t, ctx, lib, song, "artist.sort"); (len(got) > 0) != c.owes {
				t.Errorf("the song owes %v, want the sort owed %v", got, c.owes)
			}
			if got := payAll(t, ctx, lib, song); strings.Contains(got, "left") {
				t.Errorf("paid: %s, want nothing left", got)
			}
			if got := owesAny(t, ctx, lib, itemPIDByTitle(t, ctx, lib, "Other"), "artist.sort"); len(got) == 0 {
				t.Error("their other song owes no sort, want it still")
			}
			verifyClean(t, ctx, lib)
		})
	}
}

// TestACopyOwesASortTheFirstFileHas: another program spelled the artist as the catalog has them in a
// song's first file. The copy has the tags it had, and goes on owing the sort.
func TestACopyOwesASortTheFirstFileHas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := artistIDLibrary{root: t.TempDir(), db: filepath.Join(t.TempDir(), "catalog.db")}
	for _, name := range []string{"first", "second"} {
		writeCreditedSong(t, ctx, l.path(name), "Song", "One", 1, []string{"Alpha"}, nil)
	}
	l.lib = openManaged(t, ctx, l.db, l.root)
	scanLib(t, ctx, l.lib)
	if _, err := l.lib.EditEntity(ctx, model.MergeArtist, artistPIDByName(t, ctx, l.db, "Alpha"), map[string]string{"sort": "Alpha, The"}, waxbin.EntityEditOptions{}); err != nil {
		t.Fatal(err)
	}
	tagFile(t, ctx, l.path("first"), [][]string{{"ARTISTSORT", "Alpha, The"}})
	scanLib(t, ctx, l.lib)
	rep, err := l.lib.PayOwed(ctx, []model.PID{itemPIDByTitle(t, ctx, l.lib, "Song")})
	if err != nil || len(rep.Files) != 1 || rep.Files[0].Path != l.path("second") || len(rep.Files[0].Paid) != 1 {
		t.Errorf("paid %+v (%v), want the copy alone", rep, err)
	}
	if got := strings.Join(rawTag(t, ctx, l.path("second"), "ARTISTSORT"), ";"); got != "Alpha, The" {
		t.Errorf("the copy spells the artist %q, want Alpha, The", got)
	}
}

// TestAnApprovalToAnArtistWithASortOwesNothing: the artist a song is given to has a sort by hand.
func TestAnApprovalToAnArtistWithASortOwesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, _ := sortSongs(t, ctx, map[string][][]string{"Song": {{"ARTIST", "Old"}}, "Other": {{"ARTIST", "New"}}})
	other, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, "Other"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeArtist, other.ArtistPID, map[string]string{"sort": "New, The"}, waxbin.EntityEditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	song := itemPIDByTitle(t, ctx, lib, "Song")
	if err := lib.EditFields(ctx, song, map[string]string{"artist": "New"}, waxbin.EditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if got := owedOn(t, ctx, lib, song); len(got) > 0 {
		t.Errorf("the approved song owes %v, want nothing", got)
	}
}

// TestALockedSortIsNobodysToWrite: an album artist's sort was locked as it stood, which gives none. Paying
// the other artist's sort writes that one alone.
func TestALockedSortIsNobodysToWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root := sortSongs(t, ctx, map[string][][]string{"Song": {{"ARTIST", "Alpha"}, {"ALBUMARTIST", "The Betas"}}})
	song := itemPIDByTitle(t, ctx, lib, "Song")
	it, err := lib.Get(ctx, song)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.LockEntity(ctx, model.MergeArtist, it.AlbumArtistPID, waxbin.LockOptions{}, "sort"); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeArtist, it.ArtistPID, map[string]string{"sort": "Alpha, The"}, waxbin.EntityEditOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := payAll(t, ctx, lib, song); got != "Song.mp3 paid [artist.sort]" {
		t.Errorf("paid: %s", got)
	}
	wantSorts(t, ctx, lib, root, "Song", "Alpha, The|")
	verifyClean(t, ctx, lib)
}

// TestASpellingLetGoOwesTheArtists: a song's own spelling is cleared and unlocked in one edit, and is the
// artist's to give again, as an unlock by itself has it.
func TestASpellingLetGoOwesTheArtists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root := sortSongs(t, ctx, map[string][][]string{"Song": {{"ARTIST", "Old"}}})
	song := itemPIDByTitle(t, ctx, lib, "Song")
	it, err := lib.Get(ctx, song)
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.EditFields(ctx, song, map[string]string{"artist_sort": "Olde"}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeArtist, it.ArtistPID, map[string]string{"sort": "Old, The"}, waxbin.EntityEditOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := lib.EditFields(ctx, song, map[string]string{"artist_sort": ""}, waxbin.EditOptions{Lock: model.LockOff, Force: model.ForceAll}); err != nil {
		t.Fatal(err)
	}
	if got := owedOn(t, ctx, lib, song); !slices.Equal(got, []string{"artist.sort", "artist_sort"}) {
		t.Errorf("the song owes %v, want the clear and the artist's sort", got)
	}
	if got := payAll(t, ctx, lib, song); strings.Contains(got, "left") {
		t.Errorf("paid: %s, want nothing left", got)
	}
	wantSorts(t, ctx, lib, root, "Song", "Old, The|")
	verifyClean(t, ctx, lib)
}
