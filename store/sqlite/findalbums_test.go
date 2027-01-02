package sqlite

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
)

const (
	askRelease = "b0000000-0000-4000-8000-000000000001"
	askOther   = "b0000000-0000-4000-8000-000000000002"
	askGroup   = "b0000000-0000-4000-8000-000000000011"
	askGroup2  = "b0000000-0000-4000-8000-000000000012"
)

// heldTrack is the one track of an album in a folder of its own.
func heldTrack(folder, albumArtist, album string, set ...func(*trackSpec)) trackSpec {
	s := trackSpec{path: "/lib/" + folder + "/1.flac", essence: "e" + folder, content: "c" + folder, title: folder,
		artist: albumArtist, albumArt: albumArtist, album: album, trackNo: 1, preserveLocks: true}
	for _, f := range set {
		f(&s)
	}
	return s
}

func onRelease(id string) func(*trackSpec) { return func(s *trackSpec) { s.mbRelease = id } }
func inGroup(id string) func(*trackSpec)   { return func(s *trackSpec) { s.mbReleaseGroup = id } }
func by(artist string) func(*trackSpec) {
	return func(s *trackSpec) { s.artist, s.albumArt = artist, "" }
}
func asCompilation(s *trackSpec) { s.compilation, s.albumArt = true, "" }

// found asks for the refs and names each album by the folder of its first track.
func found(t *testing.T, st *Store, refs ...read.AlbumRef) []string {
	t.Helper()
	got, err := st.FindAlbums(context.Background(), refs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(refs) {
		t.Fatalf("%d answers for %d refs", len(got), len(refs))
	}
	out := make([]string, len(got))
	for i, pids := range got {
		var names []string
		for _, p := range pids {
			names = append(names, scalarStr(t, st, `SELECT pi.title FROM album al JOIN track t ON t.album_id = al.id
				JOIN playable_item pi ON pi.id = t.item_id WHERE al.pid = ? ORDER BY pi.id LIMIT 1`, string(p)))
		}
		out[i] = strings.Join(names, " ")
	}
	return out
}

func asked(artist, title string) read.AlbumRef {
	return read.AlbumRef{AlbumArtist: artist, Title: title}
}

// TestFindAlbumsByReleaseID: the album keyed by the id, one that holds it in its column alone, as a
// match leaves it, and the one it was merged into.
func TestFindAlbumsByReleaseID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	keyed := putTrack(t, st, lib.ID, heldTrack("keyed", "Queen", "Jazz", onRelease(askRelease)))
	matched := putTrack(t, st, lib.ID, heldTrack("matched", "Queen", "Innuendo"))
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albumPIDByItem(t, st, matched.ItemPID), map[string]string{"mbid": askOther},
		userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	byID := func(id string) read.AlbumRef { return read.AlbumRef{ReleaseID: id} }
	if got := found(t, st, byID(askOther), byID(" "+strings.ToUpper(askRelease)), byID(askGroup)); !slices.Equal(got, []string{"matched", "keyed", ""}) {
		t.Errorf("found %q, want matched, keyed and none", got)
	}
	into := putTrack(t, st, lib.ID, heldTrack("into", "Queen", "Jazz (2011)"))
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, albumPIDByItem(t, st, into.ItemPID), albumPIDByItem(t, st, keyed.ItemPID)); err != nil {
		t.Fatal(err)
	}
	// Its title is a name of the survivor's too, though its key was the id.
	if got := found(t, st, asked("Queen", "Jazz"), asked("Queen", "Jazz (2011)"), asked("Paul", "Jazz")); !slices.Equal(got, []string{"keyed", "keyed", ""}) {
		t.Errorf("the names of an identified album merged away find %q, want the one it went into by either", got)
	}
	pids, err := st.FindAlbums(ctx, []read.AlbumRef{byID(askRelease)})
	if err != nil || len(pids[0]) != 1 || pids[0][0] != albumPIDByItem(t, st, into.ItemPID) {
		t.Errorf("the merged album's id finds %v (err %v), want the one it went into", pids, err)
	}
}

// TestFindAlbumsByReleaseGroupID: every edition of the group, however the group holds the id.
func TestFindAlbumsByReleaseGroupID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, heldTrack("cd", "Queen", "Jazz", inGroup(askGroup), onRelease(askRelease)))
	putTrack(t, st, lib.ID, heldTrack("lp", "Queen", "Jazz", inGroup(askGroup)))
	matched := putTrack(t, st, lib.ID, heldTrack("matched", "Queen", "Innuendo"))
	group := func(item model.PID) model.PID {
		return model.PID(scalarStr(t, st, `SELECT rg.pid FROM release_group rg JOIN album al ON al.release_group_id = rg.id WHERE al.pid = ?`,
			string(albumPIDByItem(t, st, item))))
	}
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, group(matched.ItemPID), map[string]string{"mbid": askGroup2},
		userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	of := func(id string) read.AlbumRef { return read.AlbumRef{ReleaseGroupID: id} }
	if got := found(t, st, of(askGroup), of(strings.ToUpper(askGroup2)), of(askRelease)); !slices.Equal(got, []string{"cd lp", "matched", ""}) {
		t.Errorf("found %q, want both editions, matched and none", got)
	}
	into := putTrack(t, st, lib.ID, heldTrack("into", "Queen", "The Works"))
	if _, err := st.MergeEntity(ctx, model.MergeReleaseGroup, group(into.ItemPID), group(matched.ItemPID)); err != nil {
		t.Fatal(err)
	}
	if got := found(t, st, of(askGroup2)); !slices.Equal(got, []string{"matched into"}) {
		t.Errorf("the merged group's id finds %q, want the albums of the one it went into", got)
	}
	// An album of songs naming the group alone, merged into one of another group, answers to it still.
	lp := albumPIDByItem(t, st, heldPID(t, st, "lp"))
	if _, err := st.MergeEntity(ctx, model.MergeAlbum, albumPIDByItem(t, st, into.ItemPID), lp); err != nil {
		t.Fatal(err)
	}
	if got := found(t, st, of(askGroup)); !slices.Equal(got, []string{"cd lp"}) {
		t.Errorf("the group finds %q, want its album and the one the other went into", got)
	}
}

// TestFindAlbumsByNames: as a scan files the names, in any folder.
func TestFindAlbumsByNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	for _, s := range []trackSpec{
		heldTrack("one", "AC/DC", "Back in Black"),
		heldTrack("two", "AC/DC", "Back in Black"),
		heldTrack("id", "AC/DC", "Back in Black", onRelease(askRelease)),
		heldTrack("other", "Somebody", "Back in Black"),
		heldTrack("otherid", "Somebody", "Back in Black", onRelease(askOther)),
		heldTrack("deluxe", "AC/DC", "Back in Black (Deluxe Edition)"),
		heldTrack("unstated", "", "Under Pressure", by("Queen feat. David Bowie")),
		heldTrack("joint", "Queen feat. David Bowie", "Hot Space"),
		heldTrack("jointid", "Queen feat. David Bowie", "Hot Space", onRelease("b0000000-0000-4000-8000-000000000003")),
		heldTrack("hits", "Somebody", "Now 47", asCompilation),
		heldTrack("hits", "Somebody Else", "Now 47", asCompilation, func(s *trackSpec) { s.path, s.essence, s.content = "/lib/hits/2.flac", "ehits2", "chits2" }),
		heldTrack("bestof", "Somebody", "Now 48", asCompilation),
		heldTrack("divide", "Ed Sheeran", "÷"),
		heldTrack("plus", "Ed Sheeran", "+"),
		heldTrack("dash", "Ed Sheeran", "-"),
		heldTrack("merged", "The Queens", "Jazz"),
		heldTrack("mergedid", "The Queens", "Jazz", onRelease("b0000000-0000-4000-8000-000000000004")),
		heldTrack("short", "Prince", "Sign"),
		heldTrack("long", "Prince", "Sign o' the Times"),
		heldTrack("blackstar", "Mos Def", "Blackstar"),
		heldTrack("black star", "Mos Def", "Black Star"),
		heldTrack("flash", "The Queens", "Flash"),
		heldTrack("gordon", "The Queens", "Flash Gordon"),
	} {
		putTrack(t, st, lib.ID, s)
	}
	if _, err := st.MergeEntity(ctx, model.MergeArtist, entityPID(t, st, "artist", "Queen"), entityPID(t, st, "artist", "The Queens")); err != nil {
		t.Fatal(err)
	}
	for into, from := range map[string]string{"long": "short", "gordon": "flash"} {
		if _, err := st.MergeEntity(ctx, model.MergeAlbum, albumPIDByItem(t, st, heldPID(t, st, into)), albumPIDByItem(t, st, heldPID(t, st, from))); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		artist, title, want string
	}{
		{"ac/dc", "back in black", "one two id"},
		{"AC-DC", "Back In Black!", "one two id"},
		{"Somebody", "Back in Black", "other otherid"},
		{"AC/DC", "Black", ""},
		{"Nobody", "Back in Black", ""},
		// The album's songs name a guest and no album artist, so it is filed under Queen.
		{"Queen", "Under Pressure", "unstated"},
		{"Queen feat. David Bowie", "Under Pressure", "unstated"},
		{"David Bowie", "Under Pressure", ""},
		// A credit of two is found by the whole of it and by the artist it is filed under.
		{"Queen feat. David Bowie", "Hot Space", "joint jointid"},
		{"Queen", "Hot Space", "joint jointid"},
		{"Queen feat. Somebody", "Hot Space", ""},
		{"Various Artists", "Now 47", "hits"},
		{"Somebody", "Now 47", ""},
		// One artist's best-of has the flag too.
		{"Somebody", "Now 48", "bestof"},
		{"Various Artists", "Now 48", ""},
		{"Ed Sheeran", "÷", "divide"},
		{"Ed Sheeran", "+", "plus"},
		{"Ed Sheeran", "-", "dash"},
		{"Queen", "Jazz", "merged mergedid"},
		{"The Queens", "Jazz", "merged mergedid"},
		{"Prince", "Sign", "short"},
		{"Prince", "Sign O The Times", "short"},
		// Two titles to a scan, though a search takes them for one.
		{"Mos Def", "Blackstar", "blackstar"},
		{"Mos Def", "Black Star", "black star"},
		// A title merged away, under a spelling merged away.
		{"Queen", "Flash", "flash"},
		{"", "Back in Black", ""},
		{"AC/DC", "", ""},
		{"", "", ""},
	} {
		if got := found(t, st, asked(c.artist, c.title))[0]; got != c.want {
			t.Errorf("%s by %s finds %q, want %q", c.title, c.artist, got, c.want)
		}
	}
	// Asked together they answer in the order asked.
	if got := found(t, st, asked("Ed Sheeran", "+"), read.AlbumRef{ReleaseID: askOther}, asked("Nobody", "X"), asked("AC/DC", "Back in Black")); !slices.Equal(got, []string{"plus", "otherid", "", "one two id"}) {
		t.Errorf("a mixed batch finds %q", got)
	}
}

// TestFindAlbumsAnswersADeletedAlbum: an album all of whose songs are in the trash is held still.
func TestFindAlbumsAnswersADeletedAlbum(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	trashItemFile(t, st, putTrack(t, st, lib.ID, heldTrack("gone", "Queen", "Jazz", onRelease(askRelease), inGroup(askGroup))))
	trashItemFile(t, st, putTrack(t, st, lib.ID, heldTrack("names", "Queen", "Jazz")))
	got := found(t, st, read.AlbumRef{ReleaseID: askRelease}, read.AlbumRef{ReleaseGroupID: askGroup}, asked("Queen", "Jazz"))
	if !slices.Equal(got, []string{"gone", "gone", "gone names"}) {
		t.Errorf("found %q, want the deleted albums", got)
	}
}

// TestFindAlbumsKeepsAJointCreditOnceDeleted: an album credited to a list of artists is filed under
// the first, which is all that is left of the credit once its songs are deleted.
func TestFindAlbumsKeepsAJointCreditOnceDeleted(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	listed := putTrack(t, st, lib.ID, heldTrack("listed", "Alpha, Beta", "Duets", func(s *trackSpec) { s.albumArtists = []string{"Alpha", "Beta"} }))
	joint := putTrack(t, st, lib.ID, heldTrack("joint", "Gamma & Delta", "Duets", func(s *trackSpec) { s.albumArtists = []string{"Gamma", "Delta"} }))
	refs := []read.AlbumRef{asked("Alpha, Beta", "Duets"), asked("Alpha", "Duets"), asked("Gamma & Delta", "Duets"), asked("Beta", "Duets")}
	want := []string{"listed", "listed", "joint", ""}
	if got := found(t, st, refs...); !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
	trashItemFile(t, st, listed)
	trashItemFile(t, st, joint)
	if got := found(t, st, refs...); !slices.Equal(got, want) {
		t.Errorf("once deleted, found %q, want %q", got, want)
	}
}

// TestFindAlbumsRefusesAMalformedID: a page's address in place of its id is a mistake to hear of, and
// not an album the catalog lacks.
func TestFindAlbumsRefusesAMalformedID(t *testing.T) {
	t.Parallel()
	st, _ := entityFixture(t)
	for _, r := range []read.AlbumRef{{ReleaseID: "https://musicbrainz.org/release/" + askRelease}, {ReleaseGroupID: "nope"}} {
		if _, err := st.FindAlbums(context.Background(), []read.AlbumRef{r}); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("%+v: err = %v, want CodeInvalid", r, err)
		}
	}
}

// TestFindAlbumsRefusesARefOfTwoWays: which of the two it asks for cannot be told.
func TestFindAlbumsRefusesARefOfTwoWays(t *testing.T) {
	t.Parallel()
	st, _ := entityFixture(t)
	for _, r := range []read.AlbumRef{
		{ReleaseID: askRelease, ReleaseGroupID: askGroup},
		{ReleaseID: askRelease, Title: "Jazz"},
		{ReleaseGroupID: askGroup, AlbumArtist: "Queen"},
	} {
		if _, err := st.FindAlbums(context.Background(), []read.AlbumRef{{}, r}); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("%+v: err = %v, want CodeInvalid", r, err)
		}
	}
	if got, err := st.FindAlbums(context.Background(), nil); err != nil || len(got) != 0 {
		t.Errorf("no refs answer %v (err %v), want nothing", got, err)
	}
}

// TestFindAlbumsPlans: each way of finding an album seeks an index.
func TestFindAlbumsPlans(t *testing.T) {
	t.Parallel()
	st, _ := entityFixture(t)
	for name, c := range map[string]struct{ stmt, seeks string }{
		"release": {albumsByReleaseQ, "sqlite_autoindex_album_2 (match_key=?)|album_mbid (mbid=?)|sqlite_autoindex_entity_fold_1 (entity_type=? AND key=?)"},
		"group":   {albumsByGroupQ, "release_group_2 (match_key=?)|release_group_mbid (mbid=?)|entity_fold_1 (entity_type=? AND key=?)|entity_fold_1 (entity_type=? AND key>? AND key<?)|album_rg (release_group_id=?)"},
		"names":   {albumsByKeyQ, "sqlite_autoindex_album_2 (match_key>? AND match_key<?)|sqlite_autoindex_entity_fold_1 (entity_type=? AND key>? AND key<?)"},
		"title":   {albumsByTitleQ, "album_title_joined_key (title_joined_key=?)"},
		"folded":  {albumsByFoldedTitleQ, "sqlite_autoindex_entity_fold_1 (entity_type=? AND key>? AND key<?)"},
	} {
		plan := explainPlan(t, st, c.stmt, `["a","b"]`)
		for _, seek := range strings.Split(c.seeks, "|") {
			if !strings.Contains(plan, seek) {
				t.Errorf("%s does not seek %s:\n%s", name, seek, plan)
			}
		}
		for _, scan := range []string{"SCAN al", "SCAN f", "SCAN rg"} {
			if strings.Contains(plan, scan) {
				t.Errorf("%s reads a table whole:\n%s", name, plan)
			}
		}
	}
}
