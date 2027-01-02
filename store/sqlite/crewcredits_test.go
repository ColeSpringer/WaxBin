package sqlite

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
)

// creditsOf lists an item's credits as "role: name", a performer with what they play.
func creditsOf(t *testing.T, st *Store, pid model.PID) []string {
	t.Helper()
	cs, err := st.ItemCredits(context.Background(), pid)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, c := range cs {
		out = append(out, string(c.Role)+": "+c.Credited())
	}
	return out
}

func wantCredits(t *testing.T, st *Store, pid model.PID, when string, want ...string) {
	t.Helper()
	if got := creditsOf(t, st, pid); !slices.Equal(got, want) {
		t.Errorf("%s: credits\n got %q\nwant %q", when, got, want)
	}
}

func setCredit(t *testing.T, st *Store, pid model.PID, role model.ContributorRole, source model.ProvenanceSource, lock model.LockChange, names ...string) []string {
	t.Helper()
	by := model.Attribution{Source: source}
	if source == model.SourceEnrichment {
		by.Provider = "musicbrainz"
	}
	stored, _, err := st.SetItemCredits(context.Background(), pid, role, names, by, lock.By(nil), model.ForceAll, false)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func provenanceOf(t *testing.T, st *Store, pid model.PID) map[string]model.FieldProvenance {
	t.Helper()
	ps, err := st.FieldProvenance(context.Background(), pid)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]model.FieldProvenance{}
	for _, p := range ps {
		out[p.Field] = p
	}
	return out
}

func headSeq(t *testing.T, st *Store) int64 {
	t.Helper()
	seq, err := st.LatestChangeSeq(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

func changedSince(t *testing.T, st *Store, seq int64) []string {
	t.Helper()
	cs, err := st.ChangesSince(context.Background(), seq)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, c := range cs {
		out = append(out, c.EntityType+" "+string(c.Op))
	}
	return out
}

func wantConsistent(t *testing.T, st *Store) {
	t.Helper()
	if r, err := st.VerifyDerived(context.Background()); err != nil || !r.Consistent() {
		t.Errorf("verify: %+v (err %v)", r, err)
	}
}

type crew = map[model.ContributorRole][]string

func crewSpec() trackSpec {
	return trackSpec{path: "/lib/a/1.flac", essence: "e1", content: "c1", title: "Song", artist: "The Band", albumArt: "The Band",
		album: "Record", durationMS: 100, preserveLocks: true, credits: crew{
			model.RoleProducer:  {"Pro Ducer", "Second Producer"},
			model.RoleLyricist:  {"The Band"},
			model.RolePerformer: {"Gui Tarist (guitar, lead vocals)", "Drum Mer"},
		}}
}

// TestAScanCreditsThePeopleBehindATrack: the people a file names in the tag of each role are the
// item's credits, by the file's word, and a file read again unchanged says nothing new.
func TestAScanCreditsThePeopleBehindATrack(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	spec := crewSpec()
	res := putTrack(t, st, lib.ID, spec)
	want := []string{"album_artist: The Band", "artist: The Band", "lyricist: The Band",
		"performer: Gui Tarist (guitar, lead vocals)", "performer: Drum Mer", "producer: Pro Ducer", "producer: Second Producer"}
	wantCredits(t, st, res.ItemPID, "scanned", want...)
	if p := provenanceOf(t, st, res.ItemPID); len(p) != 0 {
		t.Errorf("provenance = %v, want none, which is the file's word", p)
	}
	cs, err := st.ItemCredits(ctx, res.ItemPID)
	if err != nil {
		t.Fatal(err)
	}
	if cs[1].ArtistPID == "" || cs[1].ArtistPID != cs[2].ArtistPID {
		t.Errorf("the band and its lyricist are %q and %q, want one artist", cs[1].ArtistPID, cs[2].ArtistPID)
	}
	wantConsistent(t, st)

	seq := headSeq(t, st)
	if again := putTrack(t, st, lib.ID, spec); again.MetadataChanged {
		t.Error("an unchanged file changed the item")
	}
	if got := changedSince(t, st, seq); len(got) != 0 {
		t.Errorf("changes = %v, want none", got)
	}

	// A catalog from before a scan read them has none, until its files are read again.
	if _, err := st.wdb().ExecContext(ctx, "DELETE FROM item_contributor WHERE role IN ('producer','lyricist','performer')"); err != nil {
		t.Fatal(err)
	}
	if again := putTrack(t, st, lib.ID, spec); !again.MetadataChanged {
		t.Error("the credits an older scan left out did not change the item")
	}
	wantCredits(t, st, res.ItemPID, "read again", want...)
}

// TestACreditFollowsTheFile: a credit goes by the rules a field does. The file's word stands over an
// unlocked edit, a lock over the file's, and what enrichment filled stays until the file says.
func TestACreditFollowsTheFile(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	spec := crewSpec()
	res := putTrack(t, st, lib.ID, spec)
	setCredit(t, st, res.ItemPID, model.RoleProducer, model.SourceUser, model.LockUnchanged, "Unlocked Edit")
	setCredit(t, st, res.ItemPID, model.RoleLyricist, model.SourceUser, model.LockOn, "Locked Edit")
	setCredit(t, st, res.ItemPID, model.RoleArranger, model.SourceEnrichment, model.LockUnchanged, "Filled In")
	setCredit(t, st, res.ItemPID, model.RoleMixer, model.SourceEnrichment, model.LockUnchanged, "Filled Too")
	setCredit(t, st, res.ItemPID, model.RoleEngineer, model.SourceUser, model.LockUnchanged, "Never Written")

	spec.content = "c2"
	spec.credits = crew{model.RoleProducer: {"Pro Ducer"}, model.RoleLyricist: {"The Band"}, model.RoleMixer: {"Mix Er"}}
	putTrack(t, st, lib.ID, spec)
	want := []string{"album_artist: The Band", "arranger: Filled In", "artist: The Band", "lyricist: Locked Edit",
		"mixer: Mix Er", "producer: Pro Ducer"}
	wantCredits(t, st, res.ItemPID, "retagged", want...)
	got := slices.Sorted(func(yield func(string) bool) {
		for f, p := range provenanceOf(t, st, res.ItemPID) {
			if !yield(fmt.Sprintf("%s %s %v", f, p.Source, p.Locked)) {
				return
			}
		}
	})
	if want := []string{"credit.arranger enrichment false", "credit.lyricist user true"}; !slices.Equal(got, want) {
		t.Errorf("provenance = %q, want %q", got, want)
	}

	// Told to take the files' word over a lock, it does, and the lock stays on it.
	spec.preserveLocks = false
	putTrack(t, st, lib.ID, spec)
	want[3] = "lyricist: The Band"
	wantCredits(t, st, res.ItemPID, "locks ignored", want...)
	if p := provenanceOf(t, st, res.ItemPID)["credit.lyricist"]; !p.Locked || p.Source != model.SourceTag {
		t.Errorf("the lyricist's provenance = %+v, want the file's under the lock", p)
	}
	wantConsistent(t, st)
}

// TestACreditOfAMergedArtistIsNoChange: a file goes on naming an artist the catalog merged into
// another, and a fill that names one stays.
func TestACreditOfAMergedArtistIsNoChange(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	spec := crewSpec()
	spec.credits = crew{model.RoleProducer: {"R. Rubin"}, model.RolePerformer: {"R. Rubin (triangle)"}}
	spec.composer = "Rick Rubin; Tom Petty; R. Rubin" // one person once they are merged
	res := putTrack(t, st, lib.ID, spec)
	setCredit(t, st, res.ItemPID, model.RoleMixer, model.SourceEnrichment, model.LockUnchanged, "R. Rubin")
	setCredit(t, st, res.ItemPID, model.RoleEngineer, model.SourceUser, model.LockUnchanged, "Rick Rubin")
	pid := func(name string) model.PID {
		return model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = '"+name+"'"))
	}
	if _, err := st.MergeEntities(ctx, model.MergeArtist, pid("Rick Rubin"), []model.PID{pid("R. Rubin")}); err != nil {
		t.Fatal(err)
	}
	spec.credits[model.RoleEngineer] = []string{"Rick Rubin"}
	putTrack(t, st, lib.ID, spec) // the engineer comes to be the file's word
	want := []string{"album_artist: The Band", "artist: The Band", "composer: Rick Rubin", "composer: Tom Petty", "engineer: Rick Rubin",
		"mixer: Rick Rubin", "performer: Rick Rubin (triangle)", "producer: Rick Rubin"}
	wantCredits(t, st, res.ItemPID, "merged", want...)

	seq := headSeq(t, st)
	if again := putTrack(t, st, lib.ID, spec); again.MetadataChanged {
		t.Error("a file naming the merged artist changed the item")
	}
	if got := changedSince(t, st, seq); len(got) != 0 {
		t.Errorf("changes = %v, want none", got)
	}
	wantCredits(t, st, res.ItemPID, "read again", want...)
	if p := provenanceOf(t, st, res.ItemPID)["credit.mixer"]; p.Source != model.SourceEnrichment {
		t.Errorf("the mixer's provenance = %+v, want enrichment's still", p)
	}
}

// TestAFileOwesACreditUntilItNamesIt: a credit edited in the catalog alone is owed to the file, until
// a read finds the file naming the same people, and one somebody locked is owed by a file that
// comes to say otherwise.
func TestAFileOwesACreditUntilItNamesIt(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	spec := crewSpec()
	res := putTrack(t, st, lib.ID, spec)
	owes := func(when string, want ...string) {
		t.Helper()
		got, err := owedKeysOf(ctx, st, res.FilePID)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Errorf("%s: the file owes %q, want %q", when, got, want)
		}
	}
	setCredit(t, st, res.ItemPID, model.RoleProducer, model.SourceUser, model.LockOn, "Set Producer")
	setCredit(t, st, res.ItemPID, model.RolePerformer, model.SourceUser, model.LockOn, "Gui Tarist (banjo)")
	owes("edited", "credit.performer", "credit.producer")
	spec.content = "c2"
	spec.credits[model.RoleProducer] = []string{"SET PRODUCER"}
	spec.credits[model.RolePerformer] = []string{"Gui Tarist (banjo)"}
	putTrack(t, st, lib.ID, spec)
	owes("once the file names them")
	spec.content = "c3"
	spec.credits[model.RoleProducer] = []string{"Pro Ducer"}
	spec.credits[model.RolePerformer] = []string{"Gui Tarist (guitar)"}
	putTrack(t, st, lib.ID, spec)
	owes("once it names others", "credit.performer", "credit.producer")
	wantCredits(t, st, res.ItemPID, "locked", "album_artist: The Band", "artist: The Band", "lyricist: The Band",
		"performer: Gui Tarist (banjo)", "producer: Set Producer")
}

// TestLockedCreditsPassToTheTrackOfNewAudio: a file whose audio is replaced makes another track, which
// takes on what the old one had locked, what a performer plays included.
func TestLockedCreditsPassToTheTrackOfNewAudio(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	spec := crewSpec()
	was := putTrack(t, st, lib.ID, spec)
	setCredit(t, st, was.ItemPID, model.RolePerformer, model.SourceUser, model.LockOn, "Gui Tarist (banjo)")
	setCredit(t, st, was.ItemPID, model.RoleMixer, model.SourceEnrichment, model.LockUnchanged, "Filled In")
	spec.essence, spec.content = "e2", "c2"
	is := putTrack(t, st, lib.ID, spec)
	if is.ItemPID == was.ItemPID {
		t.Fatal("new audio is the same track")
	}
	wantCredits(t, st, is.ItemPID, "replaced", "album_artist: The Band", "artist: The Band", "lyricist: The Band", "mixer: Filled In",
		"performer: Gui Tarist (banjo)", "producer: Pro Ducer", "producer: Second Producer")
	p := provenanceOf(t, st, is.ItemPID)
	if !p["credit.performer"].Locked || p["credit.mixer"].Source != model.SourceEnrichment {
		t.Errorf("provenance = %+v, want the lock and the fill", p)
	}
	if got := scalarStr(t, st, "SELECT group_concat(name, '|') FROM (SELECT name FROM artist ORDER BY name)"); !strings.Contains(got, "Filled In") {
		t.Errorf("artists = %s", got)
	}
}

// TestAPerformerEditSaysWhatEachPlays: an edit names a performer as the tag does, and one it names
// alone goes on playing what the item said, as a list of names saved again does.
func TestAPerformerEditSaysWhatEachPlays(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	res := putTrack(t, st, lib.ID, crewSpec())
	performers := func(when string, stored []string, want ...string) {
		t.Helper()
		if !slices.Equal(stored, want) {
			t.Errorf("%s: stored %q, want %q", when, stored, want)
		}
		var held []string
		for _, c := range creditsOf(t, st, res.ItemPID) {
			if name, ok := strings.CutPrefix(c, "performer: "); ok {
				held = append(held, name)
			}
		}
		if !slices.Equal(held, want) {
			t.Errorf("%s: performers %q, want %q", when, held, want)
		}
	}
	set := func(names ...string) []string {
		return setCredit(t, st, res.ItemPID, model.RolePerformer, model.SourceUser, model.LockUnchanged, names...)
	}
	performers("one more", set("Drum Mer", "Gui Tarist (guitar, lead vocals)", "New Comer (sitar)"),
		"Drum Mer", "Gui Tarist (guitar, lead vocals)", "New Comer (sitar)")
	performers("an instrument taken off", set("Drum Mer", "Gui Tarist (guitar)", "New Comer"), "Drum Mer", "Gui Tarist (guitar)", "New Comer")
	performers("an instrument each", set("Gui Tarist (banjo)", "Drum Mer (drums (drum set))", "Gui Tarist (Banjo)", "gui tarist (lute)"),
		"Gui Tarist (banjo, lute)", "Drum Mer (drums (drum set))")
	if got := provenanceOf(t, st, res.ItemPID)["credit.performer"].Value; got != "Gui Tarist (banjo, lute); Drum Mer (drums (drum set))" {
		t.Errorf("recorded %q", got)
	}
	performers("cleared", set())
	performers("set after a clear", set("Gui Tarist"), "Gui Tarist")
	set("Gui Tarist (guitar)")
	performers("set back", set("Gui Tarist"), "Gui Tarist")
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE name LIKE '%(%'"); n != 0 {
		t.Errorf("%d artists are named with what they play", n)
	}
	wantConsistent(t, st)
}

// TestAPerformerKeepsTheirInstruments through a rename of the artist and a merge with another who
// plays on the same track.
func TestAPerformerKeepsTheirInstruments(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	spec := crewSpec()
	spec.credits = crew{model.RolePerformer: {"Ann (guitar)", "Bo", "Annie (lute, Guitar)"}}
	res := putTrack(t, st, lib.ID, spec)
	pid := func(name string) model.PID { return entityPID(t, st, "artist", name) }
	if _, err := st.RenameEntity(ctx, model.MergeArtist, pid("Ann"), map[string]string{"name": "Anna"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	wantCredits(t, st, res.ItemPID, "renamed", "album_artist: The Band", "artist: The Band",
		"performer: Anna (guitar)", "performer: Bo", "performer: Annie (lute, Guitar)")
	if _, err := st.MergeEntities(ctx, model.MergeArtist, pid("Anna"), []model.PID{pid("Annie")}); err != nil {
		t.Fatal(err)
	}
	want := []string{"album_artist: The Band", "artist: The Band", "performer: Anna (guitar, lute)", "performer: Bo"}
	wantCredits(t, st, res.ItemPID, "merged", want...)

	spec.credits = crew{model.RolePerformer: {"Anna (lute)", "Bo", "Annie (guitar)"}}
	putTrack(t, st, lib.ID, spec)
	seq := headSeq(t, st)
	if again := putTrack(t, st, lib.ID, spec); again.MetadataChanged || len(changedSince(t, st, seq)) != 0 {
		t.Error("a file naming the two as they were changed the item")
	}
	wantCredits(t, st, res.ItemPID, "read again", want...)

	// A rename onto a name somebody beside them has makes one of the two.
	if _, err := st.RenameEntity(ctx, model.MergeArtist, pid("Bo"), map[string]string{"name": "Anna"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	wantCredits(t, st, res.ItemPID, "renamed onto another", want[:3]...)
	wantConsistent(t, st)
}

// TestAnArtistIsSpelledAsTheirOwnSongsSpellThem: a lyricist's tag does not decide what an artist is
// called once an item is by them, and what an item by them says stands from then on.
func TestAnArtistIsSpelledAsTheirOwnSongsSpellThem(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	names := func(when string, want ...string) {
		t.Helper()
		got := scalarStr(t, st, "SELECT group_concat(name || ' ' || sort_key, '|') FROM (SELECT name, sort_key FROM artist WHERE match_key IN ('bjork', 'le guin') ORDER BY name)")
		if got != strings.Join(want, "|") {
			t.Errorf("%s: artists %q, want %q", when, got, want)
		}
	}
	spec := crewSpec()
	spec.credits = crew{model.RoleLyricist: {"bjork"}, model.RoleProducer: {"le guin"}}
	putTrack(t, st, lib.ID, spec)
	names("behind a song", "bjork "+model.SortKey("bjork"), "le guin "+model.SortKey("le guin"))
	seq := headSeq(t, st)
	own := trackSpec{path: "/lib/b/1.flac", essence: "e2", content: "c2", title: "Own", artist: "Björk", albumArt: "Björk", album: "Debut",
		durationMS: 100, credits: crew{model.RoleLyricist: {"BJORK"}}}
	putTrack(t, st, lib.ID, own)
	names("with a song of her own", "Björk "+model.SortKey("Björk"), "le guin "+model.SortKey("le guin"))
	if got := changedSince(t, st, seq); !slices.Contains(got, "artist update") {
		t.Errorf("changes = %v, want the artist's", got)
	}
	own.path, own.essence, own.content, own.artist, own.albumArt = "/lib/b/2.flac", "e3", "c3", "BJORK", "BJORK"
	putTrack(t, st, lib.ID, own)
	names("with another spelled otherwise", "Björk "+model.SortKey("Björk"), "le guin "+model.SortKey("le guin"))
	putBook(t, st, lib.ID, bookSpec{path: "/lib/books/1.m4b", essence: "b1", content: "b1", title: "Book", author: "Le Guin"})
	names("with a book of hers", "Björk "+model.SortKey("Björk"), "Le Guin "+model.SortKey("Le Guin"))
	wantConsistent(t, st)
}

// TestAnEditSpellsAnArtistATagForTheWordsNamed: a song credited to somebody by hand spells them as one
// scanned does, whichever way the edit goes, and a spelling somebody chose for a producer outlasts the
// songs by them.
func TestAnEditSpellsAnArtistATagForTheWordsNamed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rename := func(st *Store, from, to string) error {
		_, err := st.RenameEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", from), map[string]string{"name": to}, userAttr, model.LockOn.By(nil), model.ForceNone)
		return err
	}
	for _, c := range []struct {
		way  string
		edit func(st *Store, song, book model.PID) error
	}{
		{"a credit", func(st *Store, song, _ model.PID) error {
			_, _, err := st.SetItemCredits(ctx, song, model.RoleArtist, []string{"Björk"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		}},
		{"a book's author", func(st *Store, _, book model.PID) error {
			_, _, err := st.SetItemCredits(ctx, book, model.RoleAuthor, []string{"Björk"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false)
			return err
		}},
		{"the fields of all their old artist has", func(st *Store, song, _ model.PID) error {
			return st.EditItemFields(ctx, song, map[string]string{"artist": "Björk", "album_artist": "Björk"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
		}},
		{"a rename", func(st *Store, _, _ model.PID) error { return rename(st, "Unknown Artist", "Björk") }},
	} {
		t.Run(c.way, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			spec := crewSpec()
			spec.credits = crew{model.RoleLyricist: {"bjork"}}
			behind := putTrack(t, st, lib.ID, spec)
			song := putTrack(t, st, lib.ID, trackSpec{path: "/lib/b/1.flac", essence: "e2", content: "c2", title: "Own", artist: "Unknown Artist",
				albumArt: "Unknown Artist", album: "Debut", durationMS: 100})
			book := putBook(t, st, lib.ID, bookSpec{path: "/lib/books/1.m4b", essence: "b1", content: "b1", title: "Book", author: "Nobody"})
			if err := c.edit(st, song.ItemPID, book.ItemPID); err != nil {
				t.Fatal(err)
			}
			wantCredits(t, st, behind.ItemPID, "after the edit", "album_artist: The Band", "artist: The Band", "lyricist: Björk")
			wantConsistent(t, st)
		})
	}

	st, lib := entityFixture(t)
	spec := crewSpec()
	spec.credits = crew{model.RoleProducer: {"jimmy jam"}}
	behind := putTrack(t, st, lib.ID, spec)
	if err := rename(st, "jimmy jam", "Jimmy Jam"); err != nil {
		t.Fatal(err)
	}
	own := putTrack(t, st, lib.ID, trackSpec{path: "/lib/b/1.flac", essence: "e2", content: "c2", title: "Own", artist: "JIMMY JAM", album: "Solo", durationMS: 100})
	wantCredits(t, st, behind.ItemPID, "chosen by hand", "album_artist: The Band", "artist: The Band", "producer: Jimmy Jam")
	wantCredits(t, st, own.ItemPID, "his own song", "artist: Jimmy Jam")
}

// TestATypoPutRightKeepsTheArtist: an artist whose name an edit puts right on every song by them is the
// artist they were, though the songs' own tags name them by the old spelling for the words and the
// production. Those credits say what the files do.
func TestATypoPutRightKeepsTheArtist(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	var songs []model.PID
	for i := range 3 {
		songs = append(songs, putTrack(t, st, lib.ID, trackSpec{path: fmt.Sprintf("/lib/a/%d.flac", i), essence: fmt.Sprint("e", i), content: fmt.Sprint("c", i),
			title: fmt.Sprint("Song ", i), artist: "Bob Dylann", albumArt: "Bob Dylann", album: "Desire", durationMS: 100,
			credits: crew{model.RoleLyricist: {"Bob Dylann", "Jacques Levy"}, model.RolePerformer: {"Bob Dylann (harmonica)"}}}).ItemPID)
	}
	was := entityPID(t, st, "artist", "Bob Dylann")
	if _, err := st.SetEntityStar(ctx, "", model.MergeArtist, was, true, nil); err != nil {
		t.Fatal(err)
	}
	// A form can send the performers along as the item has them.
	if _, err := st.SetItemCreditsBatch(ctx, []model.ItemCreditEdit{
		{ItemPID: songs[0], Role: model.RoleArtist, Names: []string{"Bob Dylan"}}, {ItemPID: songs[0], Role: model.RoleAlbumArtist, Names: []string{"Bob Dylan"}},
		{ItemPID: songs[0], Role: model.RolePerformer, Names: []string{"Bob Dylann (harmonica)"}},
		{ItemPID: songs[1], Role: model.RoleArtist, Names: []string{"Bob Dylan"}}, {ItemPID: songs[1], Role: model.RoleAlbumArtist, Names: []string{"Bob Dylan"}},
		{ItemPID: songs[1], Role: model.RolePerformer, Names: []string{"Somebody Else"}},
		{ItemPID: songs[2], Role: model.RoleArtist, Names: []string{"Bob Dylan"}}, {ItemPID: songs[2], Role: model.RoleAlbumArtist, Names: []string{"Bob Dylan"}},
	}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	if got := entityPID(t, st, "artist", "Bob Dylan"); got != was {
		t.Errorf("the artist is %s, want %s as before", got, was)
	}
	words := []string{"lyricist: Bob Dylann", "lyricist: Jacques Levy"}
	for i, plays := range []string{"Bob Dylann (harmonica)", "Somebody Else", "Bob Dylann (harmonica)"} {
		want := append(append([]string{"album_artist: Bob Dylan", "artist: Bob Dylan"}, words...), "performer: "+plays)
		wantCredits(t, st, songs[i], fmt.Sprint("song ", i), want...)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist WHERE match_key LIKE 'bob dylan%'"); n != 2 {
		t.Errorf("%d artists are called so, want the singer and the name in the files", n)
	}
	wantConsistent(t, st)
}

// TestAnArtistKeepsWhoTheyAreThroughARename: an edit of all an artist's songs renames them, with their
// star, whoever else is credited with their name behind a track: they are on their own songs and on
// another's, before the edit and after it, and are who they were once it is undone.
func TestAnArtistKeepsWhoTheyAreThroughARename(t *testing.T) {
	t.Parallel()
	const mbid = "72c536dc-7137-4477-a521-567eeb840fa8"
	ctx := context.Background()
	fixture := func(t *testing.T, own, others crew) (*Store, []model.PID, model.PID, model.PID) {
		st, lib := entityFixture(t)
		song := func(n int, artist string, credits crew) model.PID {
			return putTrack(t, st, lib.ID, trackSpec{path: fmt.Sprintf("/lib/%s/%d.flac", artist, n), essence: fmt.Sprint("e", n), content: fmt.Sprint("c", n),
				title: fmt.Sprint("Song ", n), artist: artist, albumArt: artist, album: "By " + artist, durationMS: 100, credits: credits}).ItemPID
		}
		songs := []model.PID{song(1, "Kanye West", own), song(2, "Kanye West", own)}
		other := song(3, "Jay-Z", others)
		pid := entityPID(t, st, "artist", "Kanye West")
		if _, err := st.SetEntityStar(ctx, "", model.MergeArtist, pid, true, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := st.wdb().ExecContext(ctx, "UPDATE artist SET mbid = ? WHERE pid = ?", mbid, string(pid)); err != nil {
			t.Fatal(err)
		}
		return st, songs, other, pid
	}
	credit := func(t *testing.T, st *Store, songs []model.PID, name string) {
		t.Helper()
		var edits []model.ItemFieldEdit
		for _, p := range songs {
			edits = append(edits, model.ItemFieldEdit{ItemPID: p, Fields: map[string]string{"artist": name, "album_artist": name}})
		}
		if _, err := st.EditItemsFields(ctx, edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
			t.Fatal(err)
		}
		wantConsistent(t, st)
		if n, err := st.RebuildSearchIndex(ctx); err != nil || n != 0 {
			t.Errorf("credited to %s: a rebuild wrote %d search rows (err %v)", name, n, err)
		}
	}
	is := func(t *testing.T, st *Store, name string, want model.PID, id string) {
		t.Helper()
		got := scalarStr(t, st, `SELECT a.pid || ' ' || COALESCE(a.mbid, '') || ' starred ' || EXISTS (SELECT 1 FROM entity_play_state s
			WHERE s.entity_type = 'artist' AND s.entity_id = a.id AND s.starred_at IS NOT NULL) FROM artist a WHERE a.name = '`+name+`'`)
		if got != string(want)+" "+id+" starred 1" {
			t.Errorf("%s is %s, want %s with the star and the id %q", name, got, want, id)
		}
	}
	for name, c := range map[string]struct{ own, others crew }{
		"nowhere else":             {},
		"on their own songs":       {own: crew{model.RoleLyricist: {"Kanye West"}, model.RoleProducer: {"Kanye West", "No I.D."}}},
		"on another's":             {others: crew{model.RoleProducer: {"Kanye West"}}},
		"on both":                  {crew{model.RoleLyricist: {"Kanye West"}}, crew{model.RoleProducer: {"Kanye West"}, model.RolePerformer: {"Kanye West (rap)"}}},
		"by the new name":          {own: crew{model.RoleLyricist: {"Ye"}}},
		"by the new name, another": {others: crew{model.RoleProducer: {"ye"}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, songs, other, pid := fixture(t, c.own, c.others)
			was := [][]string{creditsOf(t, st, songs[0]), creditsOf(t, st, other)}
			credit(t, st, songs, "Ye")
			is(t, st, "Ye", pid, "")
			if got := creditsOf(t, st, other); name != "by the new name, another" && !slices.Equal(got, was[1]) {
				t.Errorf("the other's song credits %q, want %q as before", got, was[1])
			}
			credit(t, st, songs, "Kanye West")
			is(t, st, "Kanye West", pid, mbid)
			if got := creditsOf(t, st, songs[0]); !slices.Contains(c.own[model.RoleLyricist], "Ye") && !slices.Equal(got, was[0]) {
				t.Errorf("undone, the song credits %q, want %q", got, was[0])
			}
			if n := scalarInt(t, st, "SELECT COUNT(*) FROM artist_alias al JOIN artist a ON a.id = al.artist_id WHERE lower(al.name) = lower(a.name)"); n != 0 {
				t.Errorf("%d artists have their own name for another", n)
			}
		})
	}

	// The artist renamed keeps their row for the same reason, and the report says who joined them.
	st, _, _, pid := fixture(t, crew{model.RoleLyricist: {"ye"}}, nil)
	joins := entityPID(t, st, "artist", "ye")
	rep, err := st.RenameEntity(ctx, model.MergeArtist, pid, map[string]string{"name": "Ye"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Outcome != model.EntityRenamed || len(rep.Merges) != 1 || rep.Merges[0].Survivor != pid || rep.Merges[0].Loser != joins {
		t.Errorf("report = %+v, want %s renamed and %s merged into it", rep, pid, joins)
	}
	is(t, st, "Ye", pid, mbid)
	if got := scalarStr(t, st, "SELECT COALESCE(group_concat(name), '') FROM artist_alias"); got != "Kanye West" {
		t.Errorf("kept the spellings %q, want the one they left", got)
	}
	wantConsistent(t, st)
}

// TestASingerTakesTheNameAWriterGivesUp: one save can put the singer's name right and credit the words
// to somebody else, while the row of that name was only the words'.
func TestASingerTakesTheNameAWriterGivesUp(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	spec := crewSpec()
	spec.artist, spec.albumArt, spec.credits = "Bob Dylann", "Bob Dylann", crew{model.RoleLyricist: {"Bob Dylan"}}
	song := putTrack(t, st, lib.ID, spec).ItemPID
	was := entityPID(t, st, "artist", "Bob Dylann")
	if _, err := st.SetItemCreditsBatch(context.Background(), []model.ItemCreditEdit{
		{ItemPID: song, Role: model.RoleArtist, Names: []string{"Bob Dylan"}}, {ItemPID: song, Role: model.RoleAlbumArtist, Names: []string{"Bob Dylan"}},
		{ItemPID: song, Role: model.RoleLyricist, Names: []string{"Jacques Levy"}},
	}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	wantCredits(t, st, song, "saved", "album_artist: Bob Dylan", "artist: Bob Dylan", "lyricist: Jacques Levy")
	if got := entityPID(t, st, "artist", "Bob Dylan"); got != was {
		t.Errorf("the singer is %s, want %s as before", got, was)
	}
	wantConsistent(t, st)
}

// TestAReplacedProducerIsWhoTheyWere: a song's producer credited to somebody else is no new name for
// the producer where the song goes on crediting them for another part of the work.
func TestAReplacedProducerIsWhoTheyWere(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	spec := crewSpec()
	spec.credits = crew{model.RoleProducer: {"Rick Rubin"}, model.RoleEngineer: {"Rick Rubin"}}
	res := putTrack(t, st, lib.ID, spec)
	was := entityPID(t, st, "artist", "Rick Rubin")
	if _, err := st.SetEntityStar(ctx, "", model.MergeArtist, was, true, nil); err != nil {
		t.Fatal(err)
	}
	setCredit(t, st, res.ItemPID, model.RoleProducer, model.SourceUser, model.LockUnchanged, "George Drakoulias")
	wantCredits(t, st, res.ItemPID, "after the edit", "album_artist: The Band", "artist: The Band", "engineer: Rick Rubin", "producer: George Drakoulias")
	if got := entityPID(t, st, "artist", "Rick Rubin"); got != was {
		t.Errorf("the engineer is %s, want %s, who has the star", got, was)
	}
	wantConsistent(t, st)
}

// TestOnlyWhomItemsAreByAreListedAndLookedUp: the producers and lyricists of a tagged library are no
// entries of its artist index, and no lookups of an enrichment pass, which has a name to go by for them
// and nothing else. Each is one once an item is by them, and a pass asked for one looks them up.
func TestOnlyWhomItemsAreByAreListedAndLookedUp(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	spec := crewSpec()
	spec.artist, spec.artists = "The Band feat. A Guest", nil
	res := putTrack(t, st, lib.ID, spec)
	setCredit(t, st, res.ItemPID, model.RoleComposer, model.SourceUser, model.LockUnchanged, "Com Poser")
	for i, artist := range []string{"Else", "The Band"} {
		n := strconv.Itoa(i + 1)
		putTrack(t, st, lib.ID, trackSpec{path: "/lib/b/" + n + ".flac", essence: "eb" + n, content: "cb" + n, title: "Flagged " + n, artist: artist, album: "Hits",
			compilation: true, durationMS: 100})
	}
	putBook(t, st, lib.ID, bookSpec{path: "/lib/books/1.m4b", essence: "b1", content: "b1", title: "Book", author: "Au Thor", narrators: []string{"Nar Rator"}})
	check := func(when string, want ...string) {
		t.Helper()
		var listed, asked []string
		page, err := st.EntityPage(ctx, "artist", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range page.Entities {
			listed = append(listed, e.Name)
		}
		due, err := st.ArtistsNeedingEnrichment(ctx, model.EnrichQueueOptions{}, 0, 100, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range due {
			asked = append(asked, d.Name)
		}
		slices.Sort(listed)
		slices.Sort(asked)
		if !slices.Equal(listed, want) || !slices.Equal(asked, want) {
			t.Errorf("%s: listed %q and looked up %q, want %q", when, listed, asked, want)
		}
	}
	check("tagged", "A Guest", "Au Thor", "Else", "Nar Rator", "The Band", "Various Artists")
	spec.content, spec.credits = "c1b", crew{model.RoleProducer: {"Pro Ducer"}}
	putTrack(t, st, lib.ID, spec)
	check("with most of the credits taken off again", "A Guest", "Au Thor", "Else", "Nar Rator", "The Band", "Various Artists")
	cov, err := st.EnrichmentCoverage(ctx, nil)
	if err != nil || cov.ArtistsTotal != 6 {
		t.Errorf("coverage = %+v (err %v), want 6 artists to look up", cov, err)
	}

	producer := int64(scalarInt(t, st, "SELECT id FROM artist WHERE name = 'Pro Ducer'"))
	due, err := st.ArtistsNeedingEnrichment(ctx, model.EnrichQueueOptions{}, 0, 100, []int64{producer})
	if err != nil || len(due) != 1 || due[0].Name != "Pro Ducer" {
		t.Errorf("a pass asked for the producer looks up %+v (err %v)", due, err)
	}
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/c/1.flac", essence: "e3", content: "c3", title: "Own", artist: "Pro Ducer", albumArt: "Pro Ducer",
		album: "Solo", durationMS: 100})
	check("with a song of his own", "A Guest", "Au Thor", "Else", "Nar Rator", "Pro Ducer", "The Band", "Various Artists")
}

// TestASearchFindsWhomATrackCredits: somebody behind a track is found by a part of their name, after
// the artists that match it as well, and a word of a title lists none of them.
func TestASearchFindsWhomATrackCredits(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	for i, s := range []struct {
		title, artist string
		credits       crew
	}{
		{"Rick's Song", "Some Band", crew{model.RoleProducer: {"Rick Rubin", "Patrick Leonard"}, model.RoleEngineer: {"Rickard One"}}},
		{"Another", "Rick Astley", crew{model.RoleMixer: {"Rickard Two"}, model.RolePerformer: {"Björn Rickfors (bass)"}}},
		{"Third", "Else", crew{model.RoleLyricist: {"Rick Astley"}, model.RoleWriter: {"松本 隆"}, model.RoleArranger: {"Ｒｉｃｋ Wide"}}},
		{"Refugee", "Tom Petty and the Heartbreakers", crew{model.RoleLyricist: {"Tom Petty"}, model.RoleProducer: {"Jimmy Iovine"}}},
	} {
		putTrack(t, st, lib.ID, trackSpec{path: fmt.Sprintf("/lib/%d.flac", i), essence: fmt.Sprint("e", i), content: fmt.Sprint("c", i),
			title: s.title, artist: s.artist, albumArt: s.artist, album: "Al" + s.artist, durationMS: 100, credits: s.credits})
	}
	for _, q := range []struct {
		query string
		want  []string
	}{
		{"rick", []string{"Rick Astley", "Rick Rubin", "Rickard One", "Rickard Two", "Björn Rickfors", "Ｒｉｃｋ Wide", "Some Band", "Else"}},
		{"rick rub", []string{"Rick Rubin", "Some Band"}},
		{"rick rubin", []string{"Rick Rubin", "Some Band"}},
		{"song", []string{"Some Band"}},
		{"松本", []string{"松本 隆", "Else"}},
		{"bjorn", []string{"Björn Rickfors", "Rick Astley"}},
		// A name inside the artist's is not one of the row's credits (creditText).
		{"petty", []string{"Tom Petty and the Heartbreakers", "Tom Petty"}},
		{"tom pet", []string{"Tom Petty and the Heartbreakers", "Tom Petty"}},
		{"iovi", []string{"Jimmy Iovine", "Tom Petty and the Heartbreakers"}},
	} {
		for _, opt := range []read.SearchOptions{{}, {MaxCandidates: 50}} {
			res, err := st.Search(ctx, q.query, opt)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, h := range res.Artists {
				got = append(got, h.Title)
				if h.Kind != "artist" || h.PID == "" {
					t.Errorf("%s: hit %+v", q.query, h)
				}
			}
			sorted, want := slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(q.want))
			if !slices.Equal(sorted, want) || got[0] != q.want[0] {
				t.Errorf("%q within %d finds the artists %q, want %q", q.query, opt.MaxCandidates, got, q.want)
			}
		}
	}
}

// TestARespellingReachesWhatElseCreditsTheArtist: a song that spells an artist better than a tag for
// the production did is found by, and so is the one whose tag that was, by the name it shows now.
func TestARespellingReachesWhatElseCreditsTheArtist(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	find := func(when, query string, want ...string) {
		t.Helper()
		res, err := st.Search(ctx, query, read.SearchOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Sorted(slices.Values(hitTitles(res.Tracks))); !slices.Equal(got, want) {
			t.Errorf("%s: %q finds the songs %q, want %q", when, query, got, want)
		}
	}
	song := func(n int, artist string, credits crew) model.PID {
		return putTrack(t, st, lib.ID, trackSpec{path: fmt.Sprintf("/lib/%d.flac", n), essence: fmt.Sprint("e", n), content: fmt.Sprint("c", n),
			title: fmt.Sprint("Song ", n), artist: artist, albumArt: artist, album: "By " + artist, durationMS: 100, credits: credits}).ItemPID
	}
	song(1, "Somebody", crew{model.RoleProducer: {"Jay Z"}})
	own := song(2, "Jay-Z", nil)
	find("scanned", "jayz", "Song 1", "Song 2")
	if err := st.EditItemFields(ctx, own, map[string]string{"artist": "Jay.Z", "album_artist": "Jay.Z"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if n, err := st.RebuildSearchIndex(ctx); err != nil || n != 0 {
		t.Errorf("a rebuild wrote %d search rows (err %v), want none left behind", n, err)
	}
	wantConsistent(t, st)
}

// TestARuleAsksOfWhoeverARoleCredits: each role behind a track is a field, asked of every name of the
// credit under the key the catalog files it by, as the composer is.
func TestARuleAsksOfWhoeverARoleCredits(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	for i, c := range []crew{
		{model.RoleProducer: {"Rick Rubin", "Jimmy Jam & Terry Lewis"}, model.RolePerformer: {"Ann (guitar)", "Bo"}},
		{model.RoleProducer: {"R. Rubin"}},
		{model.RoleEngineer: {"Rick Rubin"}, model.RoleWriter: {"AC/DC", "Mutt Lange"}, model.RoleMixer: {"AC", "DC"}},
		nil,
	} {
		putTrack(t, st, lib.ID, trackSpec{path: fmt.Sprintf("/lib/%d.flac", i), essence: fmt.Sprint("e", i), content: fmt.Sprint("c", i),
			title: string(rune('a' + i)), artist: "The Band", albumArt: "The Band", album: "Record", durationMS: 100, credits: c})
	}
	putBook(t, st, lib.ID, bookSpec{path: "/lib/books/1.m4b", essence: "b1", content: "b1", title: "book", author: "Rick Rubin"})
	if _, err := st.MergeEntities(ctx, model.MergeArtist, entityPID(t, st, "artist", "Rick Rubin"), []model.PID{entityPID(t, st, "artist", "R. Rubin")}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		field string
		op    query.Op
		value string
		want  string
	}{
		{"producer", query.OpIs, "rick rubin", "a b"}, {"producer", query.OpIs, "R. Rubin", "a b"},
		{"producer", query.OpIs, "Jimmy Jam & Terry Lewis", "a"}, {"producer", query.OpIs, "Terry Lewis", ""},
		{"producer", query.OpIs, "Rick Rubin; Jimmy Jam & Terry Lewis", "a"},
		{"producer", query.OpIsNot, "Rick Rubin", "book c d"},
		{"producer", query.OpContains, "lewis", "a"}, {"producer", query.OpStartsWith, "Rick", "a b"},
		{"engineer", query.OpIs, "Rick Rubin", "c"},
		{"writer", query.OpIs, "AC/DC", "c"}, {"mixer", query.OpIs, "AC/DC", "c"}, {"writer", query.OpIs, "AC", ""},
		{"writer", query.OpIs, "Mutt Lange; AC/DC", "c"}, {"writer", query.OpIs, "AC/DC; Mutt Lange", "c"},
		{"performer", query.OpIs, "Ann", "a"}, {"performer", query.OpContains, "guitar", ""},
		{"producer", query.OpIsMissing, "", "book c d"}, {"performer", query.OpIsPresent, "", "a"},
	} {
		if got := ruled(t, st, ruleOn(c.field, c.op, c.value)); got != c.want {
			t.Errorf("%s %s %q matches %q, want %q", c.field, c.op, c.value, got, c.want)
		}
	}
	items, err := st.QueryItems(ctx, query.New(query.EntityTracks).OrderBy("producer", true).Build(), "")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(titlesOf(items)[:2], " "); got != "a b" { // "Rick Rubin; Jimmy..." and "Rick Rubin", backwards
		t.Errorf("the producers, last first, begin at %q", got)
	}
}
