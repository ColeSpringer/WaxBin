package sqlite

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// jointTrack is track n of an album by a guest whose file states the album artists given in a
// value each, or in one text where there is one.
func jointTrack(album, n string, albumArtists ...string) trackSpec {
	spec := xTrack("Guest", album, n)
	spec.albumArt = identity.JoinCredits(albumArtists)
	if len(albumArtists) > 1 {
		spec.albumArtists = albumArtists
	}
	return spec
}

// wantAlbumCredit checks what a track shows for its album artist, whom it credits, and which
// artist its album is filed under.
func wantAlbumCredit(t *testing.T, st *Store, item model.PID, shown string, credited ...string) {
	t.Helper()
	if _, got := trackCredit(t, st, item); got != shown {
		t.Errorf("album artist reads %q, want %q", got, shown)
	}
	got := scalarStr(t, st, `SELECT COALESCE(GROUP_CONCAT(a.name, '|' ORDER BY ic.position), '') FROM item_contributor ic
		JOIN artist a ON a.id = ic.artist_id JOIN playable_item pi ON pi.id = ic.item_id WHERE pi.pid = ? AND ic.role = 'album_artist'`, string(item))
	if got != strings.Join(credited, "|") {
		t.Errorf("album artists credited = %q, want %q", got, credited)
	}
	filed := scalarStr(t, st, `SELECT a.name FROM track t JOIN playable_item pi ON pi.id = t.item_id JOIN album al ON al.id = t.album_id
		JOIN release_group rg ON rg.id = al.release_group_id JOIN artist a ON a.id = rg.primary_artist_id WHERE pi.pid = ?`, string(item))
	if len(credited) > 0 && filed != credited[0] {
		t.Errorf("the album is filed under %q, want %q", filed, credited[0])
	}
}

// TestALockedAlbumArtistKeepsItsArtists: a locked album artist of two holds against a file
// that names somebody else, both artists and the album with it.
func TestALockedAlbumArtistKeepsItsArtists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, credit := range []bool{false, true} {
		t.Run(map[bool]string{false: "by the field", true: "by the credit"}[credit], func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			pid := putTrack(t, st, lib.ID, jointTrack("One", "1", "Alpha", "Beta")).ItemPID
			album := albumPIDByItem(t, st, pid)
			var err error
			if credit {
				_, _, err = st.SetItemCredits(ctx, pid, model.RoleAlbumArtist, []string{"Alpha", "Beta"}, userAttr, model.LockOn.By(nil), model.ForceNone, false)
			} else {
				err = st.EditItemField(ctx, pid, "album_artist", "Alpha, Beta", userAttr, model.LockOn.By(nil), model.ForceNone)
			}
			if err != nil {
				t.Fatal(err)
			}
			again := jointTrack("One", "1", "Gamma")
			again.content, again.preserveLocks = again.content+"b", true
			putTrack(t, st, lib.ID, again)
			wantAlbumCredit(t, st, pid, "Alpha, Beta", "Alpha", "Beta")
			if got := albumPIDByItem(t, st, pid); got != album {
				t.Errorf("album = %s, want %s kept", got, album)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestRenameAnAlbumArtistInTheSecondPlace: an artist credited second on an album, in a list or
// in one text, is renamed there and nowhere loses their pid, and the album stays where it was.
func TestRenameAnAlbumArtistInTheSecondPlace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, shown, want string
		spec              trackSpec
	}{
		{"a value each", "Alpha, Beta", "Alpha, Delta", jointTrack("One", "1", "Alpha", "Beta")},
		{"one text", "Alpha; Beta", "Alpha; Delta", jointTrack("One", "1", "Alpha; Beta")},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			pid := putTrack(t, st, lib.ID, c.spec).ItemPID
			putTrack(t, st, lib.ID, xTrack("Beta", "Solo", "1"))
			wantAlbumCredit(t, st, pid, c.shown, "Alpha", "Beta")
			album, beta := albumPIDByItem(t, st, pid), entityPID(t, st, "artist", "Beta")
			rep, err := st.RenameEntity(ctx, model.MergeArtist, beta, map[string]string{"name": "Delta"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Outcome != model.EntityRenamed || rep.Members != 2 || rep.Credits != 0 {
				t.Errorf("report = %+v, want both tracks as members", rep)
			}
			wantAlbumCredit(t, st, pid, c.want, "Alpha", "Delta")
			if got := entityPID(t, st, "artist", "Delta"); got != beta {
				t.Errorf("Delta = %s, want Beta's pid %s", got, beta)
			}
			if got := albumPIDByItem(t, st, pid); got != album {
				t.Errorf("album = %s, want %s", got, album)
			}
			wantSearchInStep(t, st)
			assertVerifyClean(t, st)
		})
	}
}

// TestAnAlbumArtistElsewhereKeepsTheirName: crediting all an artist performs to somebody else
// renames nobody while an album names them second among its artists.
func TestAnAlbumArtistElsewhereKeepsTheirName(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	joint := putTrack(t, st, lib.ID, jointTrack("One", "1", "Alpha", "Beta")).ItemPID
	solo := putTrack(t, st, lib.ID, xTrack("Beta", "Solo", "1")).ItemPID
	beta := entityPID(t, st, "artist", "Beta")
	if err := st.EditItemField(context.Background(), solo, "artist", "Gamma", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	wantAlbumCredit(t, st, joint, "Alpha, Beta", "Alpha", "Beta")
	if got := entityPID(t, st, "artist", "Beta"); got != beta || entityPID(t, st, "artist", "Gamma") == beta {
		t.Errorf("Beta = %s, want %s kept and Gamma somebody else", got, beta)
	}
	assertVerifyClean(t, st)
}

// TestABatchEditOfOneAlbumArtistRenamesThem: the album artist of a whole album edited from
// "Alpha, Beta" to another first name renames that artist in place and leaves Beta alone,
// while putting the two the other way round renames nobody.
func TestABatchEditOfOneAlbumArtistRenamesThem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	var pids []model.PID
	for _, n := range []string{"1", "2"} {
		pids = append(pids, putTrack(t, st, lib.ID, jointTrack("One", n, "Alpha", "Beta")).ItemPID)
	}
	album := albumPIDByItem(t, st, pids[0])
	alpha, beta := entityPID(t, st, "artist", "Alpha"), entityPID(t, st, "artist", "Beta")
	send := func(value string) {
		t.Helper()
		if _, err := st.EditManyFields(ctx, pids, map[string]string{"album_artist": value}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
			t.Fatal(err)
		}
	}
	send("Gamma, Beta")
	for _, pid := range pids {
		wantAlbumCredit(t, st, pid, "Gamma, Beta", "Gamma", "Beta")
	}
	if got := entityPID(t, st, "artist", "Gamma"); got != alpha {
		t.Errorf("Gamma = %s, want Alpha renamed in place (%s)", got, alpha)
	}
	send("Beta, Gamma")
	for _, pid := range pids {
		wantAlbumCredit(t, st, pid, "Beta, Gamma", "Beta", "Gamma")
	}
	if g, b := entityPID(t, st, "artist", "Gamma"), entityPID(t, st, "artist", "Beta"); g != alpha || b != beta {
		t.Errorf("Gamma, Beta = %s, %s, want %s, %s: a new order renames nobody", g, b, alpha, beta)
	}
	wantOneAlbum(t, st, album, pids, 1, 1)
}

// TestAWronglySplitAlbumArtistIsMadeOne: a tagger split "Tyler, The Creator" at its comma. The
// text reads right already, so it is the credit that says he is one, on each track or the
// whole album at once, and the album goes with him under its own pid.
func TestAWronglySplitAlbumArtistIsMadeOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, batch := range []bool{false, true} {
		t.Run(map[bool]string{false: "a track at a time", true: "together"}[batch], func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			var pids []model.PID
			var edits []model.ItemCreditEdit
			for _, n := range []string{"1", "2", "3"} {
				pid := putTrack(t, st, lib.ID, jointTrack("Igor", n, "Tyler", "The Creator")).ItemPID
				pids = append(pids, pid)
				edits = append(edits, model.ItemCreditEdit{ItemPID: pid, Role: model.RoleAlbumArtist, Names: []string{"Tyler, The Creator"}})
			}
			album := albumPIDByItem(t, st, pids[0])
			for e := range slices.Chunk(edits, map[bool]int{false: 1, true: 3}[batch]) {
				if _, err := st.SetItemCreditsBatch(ctx, e, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
					t.Fatal(err)
				}
			}
			for _, pid := range pids {
				wantAlbumCredit(t, st, pid, "Tyler, The Creator", "Tyler, The Creator")
			}
			wantOneAlbum(t, st, album, pids, 1, 1)
			wantSearchInStep(t, st)
		})
	}
}

// TestAClearedAlbumArtistFilesUnderTheTracksArtist: a track with no album artist credits its
// album to nobody and files it under its own artist.
func TestAClearedAlbumArtistFilesUnderTheTracksArtist(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	pid := putTrack(t, st, lib.ID, jointTrack("One", "1", "Alpha", "Beta")).ItemPID
	if err := st.EditItemField(context.Background(), pid, "album_artist", "", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	wantAlbumCredit(t, st, pid, "")
	if got := scalarStr(t, st, "SELECT a.name FROM release_group rg JOIN artist a ON a.id = rg.primary_artist_id"); got != "Guest" {
		t.Errorf("the album is filed under %q, want Guest", got)
	}
	assertVerifyClean(t, st)
}

// TestAnArtistCreditTakesTheAlbumItNamesAlong: an album whose files name no album artist is
// filed under its tracks' artist, so crediting them to somebody else files it under them, the
// album keeping its pid, as an edit of the field does. A track naming an album artist stays.
func TestAnArtistCreditTakesTheAlbumItNamesAlong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, batch := range []bool{false, true} {
		t.Run(map[bool]string{false: "a track at a time", true: "together"}[batch], func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			var pids []model.PID
			var edits []model.ItemCreditEdit
			for _, n := range []string{"1", "2"} {
				pid := putTrack(t, st, lib.ID, xTrack("Alpha", "One", n)).ItemPID
				pids = append(pids, pid)
				edits = append(edits, model.ItemCreditEdit{ItemPID: pid, Role: model.RoleArtist, Names: []string{"Beta", "Gamma"}})
			}
			named := putTrack(t, st, lib.ID, jointTrack("Two", "1", "Alpha")).ItemPID
			edits = append(edits, model.ItemCreditEdit{ItemPID: named, Role: model.RoleArtist, Names: []string{"Beta"}})
			one, two := albumPIDByItem(t, st, pids[0]), albumPIDByItem(t, st, named)
			group := func() string {
				return scalarStr(t, st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(one))
			}
			held := group()
			for e := range slices.Chunk(edits, map[bool]int{false: 1, true: 3}[batch]) {
				if _, err := st.SetItemCreditsBatch(ctx, e, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
					t.Fatal(err)
				}
			}
			filed := func(album model.PID) string {
				return scalarStr(t, st, `SELECT a.name FROM album al JOIN release_group rg ON rg.id = al.release_group_id
					JOIN artist a ON a.id = rg.primary_artist_id WHERE al.pid = ?`, string(album))
			}
			for _, pid := range pids {
				if got := albumPIDByItem(t, st, pid); got != one {
					t.Errorf("the album is %s, want %s kept", got, one)
				}
			}
			if got := filed(one); got != "Beta" || group() != held {
				t.Errorf("the album naming no album artist is filed under %q in group %s, want Beta in %s", got, group(), held)
			}
			if got := albumPIDByItem(t, st, named); got != two || filed(two) != "Alpha" {
				t.Errorf("the album by Alpha is %s under %q, want %s under Alpha", got, filed(two), two)
			}
			wantSearchInStep(t, st)
			assertVerifyClean(t, st)
		})
	}
}

// TestACreditBatchFilesATrackByAllItsCredits: a credit editor sends a track's artist and album
// artist together, in either order. The album goes where the two leave it: a track credited to
// Beta on an album by Alpha stays on it, and one left with no album artist is Beta's.
func TestACreditBatchFilesATrackByAllItsCredits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name          string
		stated        string // the album artist the files state
		albumArtist   []string
		filed, joined string
	}{
		{"the album artist named as the artist changes", "", []string{"Alpha"}, "Alpha", "the other song"},
		{"the album artist cleared as the artist changes", "Alpha", nil, "Beta", ""},
	} {
		for _, artistFirst := range []bool{true, false} {
			t.Run(c.name+map[bool]string{true: ", artist first", false: ", artist last"}[artistFirst], func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				var pids []model.PID
				for _, n := range []string{"1", "2"} {
					spec := xTrack("Alpha", "One", n)
					spec.albumArt = c.stated
					pids = append(pids, putTrack(t, st, lib.ID, spec).ItemPID)
				}
				edits := []model.ItemCreditEdit{{ItemPID: pids[0], Role: model.RoleArtist, Names: []string{"Beta"}},
					{ItemPID: pids[0], Role: model.RoleAlbumArtist, Names: c.albumArtist}}
				if !artistFirst {
					slices.Reverse(edits)
				}
				if _, err := st.SetItemCreditsBatch(ctx, edits, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
					t.Fatal(err)
				}
				if got := scalarStr(t, st, `SELECT a.name FROM track t JOIN playable_item pi ON pi.id = t.item_id JOIN album al ON al.id = t.album_id
					JOIN release_group rg ON rg.id = al.release_group_id JOIN artist a ON a.id = rg.primary_artist_id WHERE pi.pid = ?`, string(pids[0])); got != c.filed {
					t.Errorf("the song's album is filed under %q, want %q", got, c.filed)
				}
				if same := albumPIDByItem(t, st, pids[0]) == albumPIDByItem(t, st, pids[1]); same != (c.joined != "") {
					t.Errorf("the two songs share an album: %v, want %v", same, c.joined != "")
				}
				wantSearchInStep(t, st)
				assertVerifyClean(t, st)
			})
		}
	}
}
