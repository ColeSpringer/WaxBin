package sqlite

import (
	"context"
	"fmt"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// curationOf is an entity field's row as "value by source/provider", with who locked it, or
// "none".
func curationOf(t *testing.T, st *Store, et model.MergeEntity, pid model.PID, field string) string {
	t.Helper()
	rows, err := st.EntityCuration(context.Background(), et, pid)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Field != field {
			continue
		}
		s := fmt.Sprintf("%s by %s", r.Value, nameOf(r.Source, r.Provider))
		if r.Locked {
			s += ", locked by " + nameOf(r.LockSource, r.LockProvider)
		}
		return s
	}
	return "none"
}

func nameOf(source model.ProvenanceSource, provider string) string {
	if provider != "" {
		return string(source) + "/" + provider
	}
	return string(source)
}

func findArtistID(t *testing.T, st *Store, name, id string) {
	t.Helper()
	if err := st.ApplyArtistEnrichment(context.Background(), model.ArtistEnrichment{
		ArtistID: entityIDByCol(t, st, "artist", "name", name), PID: entityPID(t, st, "artist", name), Matched: true, MBID: id,
	}); err != nil {
		t.Fatal(err)
	}
}

func findGroup(t *testing.T, st *Store, title, id, typ string) {
	t.Helper()
	if err := st.ApplyReleaseGroupEnrichment(context.Background(), model.ReleaseGroupEnrichment{
		ReleaseGroupID: entityIDByCol(t, st, "release_group", "title", title),
		PID:            entityPIDByCol(t, st, "release_group", "title", title), Matched: true, MBID: id, Type: typ,
	}); err != nil {
		t.Fatal(err)
	}
}

func editEntity(t *testing.T, st *Store, et model.MergeEntity, pid model.PID, field, value string, attr model.Attribution, lock model.LockWrite) {
	t.Helper()
	if _, err := st.EditEntityFields(context.Background(), et, pid, map[string]string{field: value}, attr, lock, model.ForceAll); err != nil {
		t.Fatal(err)
	}
}

// TestThePassSaysWhatItFound: an artist's id and a group's type name the pass as an album's and
// a group's id do, over a row a person left unlocked and not over one they locked.
func TestThePassSaysWhatItFound(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name        string
		cleared     bool // a person cleared the artist's id, unlocked
		typ         string
		lock        model.LockChange
		id, typeRow string
		typeWant    string
	}{
		{name: "nothing said", id: alphaID + " by enrichment/musicbrainz", typeRow: "ep by enrichment/musicbrainz", typeWant: "ep"},
		{name: "an unlocked edit", cleared: true, typ: "single", id: alphaID + " by enrichment/musicbrainz",
			typeRow: "ep by enrichment/musicbrainz", typeWant: "ep"},
		{name: "a person's own answer the same", typ: "ep", id: alphaID + " by enrichment/musicbrainz", typeRow: "ep by user", typeWant: "ep"},
		{name: "a locked edit", typ: "single", lock: model.LockOn, id: alphaID + " by enrichment/musicbrainz",
			typeRow: "single by user, locked by user", typeWant: "single"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
			artist, group := entityPID(t, st, "artist", "Alpha"), entityPIDByCol(t, st, "release_group", "title", "One")
			if c.cleared {
				editEntity(t, st, model.MergeArtist, artist, "mbid", "", userAttr, model.LockUnchanged.By(nil))
			}
			if c.typ != "" {
				editEntity(t, st, model.MergeReleaseGroup, group, "type", c.typ, userAttr, c.lock.By(nil))
			}
			findArtistID(t, st, "Alpha", alphaID)
			findGroup(t, st, "One", "", "ep")
			if got := curationOf(t, st, model.MergeArtist, artist, "mbid"); got != c.id {
				t.Errorf("the artist's id is %s, want %s", got, c.id)
			}
			if got := curationOf(t, st, model.MergeReleaseGroup, group, "type"); got != c.typeRow {
				t.Errorf("the group's type is %s, want %s", got, c.typeRow)
			}
			if got := scalarStr(t, st, "SELECT type FROM release_group"); got != c.typeWant {
				t.Errorf("type = %q, want %q", got, c.typeWant)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAFoundArtistIDIsOwedToNoFile: the pass writes an artist's id to no file, so its row owes
// none one, also where a song comes to credit the artist later or a merge or an edit moves the
// songs. The same id set by hand is owed from then on.
func TestAFoundArtistIDIsOwedToNoFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	putTrack(t, st, lib.ID, xTrack("Alfa", "Two", "2"))
	findArtistID(t, st, "Alpha", alphaID)
	alpha := entityPID(t, st, "artist", "Alpha")
	owing := func() int {
		return scalarInt(t, st, "SELECT COUNT(*) FROM file_diagnostic WHERE tag_key = ?", model.OwedArtistMBID)
	}
	later := putTrack(t, st, lib.ID, xTrack("Alpha", "Three", "3"))
	if n := owing(); n != 0 {
		t.Errorf("a later song: %d files owe the id, want none", n)
	}
	if _, err := st.MergeEntity(ctx, model.MergeArtist, alpha, entityPID(t, st, "artist", "Alfa")); err != nil {
		t.Fatal(err)
	}
	if n := owing(); n != 0 {
		t.Errorf("a merge: %d files owe the id, want none", n)
	}
	if _, _, err := st.SetItemCredits(ctx, later.ItemPID, model.RoleArtist, []string{"Alpha", "Beta"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	if n := owing(); n != 0 {
		t.Errorf("a credit edit: %d files owe the id, want none", n)
	}
	editEntity(t, st, model.MergeArtist, alpha, "mbid", alphaID, userAttr, model.LockUnchanged.By(nil))
	if n := owing(); n != 3 {
		t.Errorf("set by hand: %d files owe the id, want the three", n)
	}
}

// TestAFileGivingAClearedValueBackTakesItsRow: an artist's id and an album's label cleared without
// a lock come back from the retagged file, and nobody is said to have cleared them.
func TestAFileGivingAClearedValueBackTakesItsRow(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	s := xTrack("Alpha", "One", "1")
	res := putTrack(t, st, lib.ID, s)
	artist, album := entityPID(t, st, "artist", "Alpha"), albumPIDByItem(t, st, res.ItemPID)
	editEntity(t, st, model.MergeArtist, artist, "mbid", "", userAttr, model.LockUnchanged.By(nil))
	editEntity(t, st, model.MergeAlbum, album, "label", "", userAttr, model.LockUnchanged.By(nil))
	s.content, s.mbArtists, s.label = "retagged", []string{alphaID}, "Harvest"
	putTrack(t, st, lib.ID, s)
	if got := scalarStr(t, st, "SELECT mbid FROM artist WHERE name = 'Alpha'"); got != alphaID {
		t.Fatalf("the artist's id = %q, want the file's", got)
	}
	if got := curationOf(t, st, model.MergeArtist, artist, "mbid"); got != "none" {
		t.Errorf("the artist's id is %s, want no row", got)
	}
	if got := curationOf(t, st, model.MergeAlbum, album, "label"); got != "none" {
		t.Errorf("the album's label is %s, want no row", got)
	}
	assertVerifyClean(t, st)
}
