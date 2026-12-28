package sqlite

import (
	"context"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

var (
	serviceAttr = model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}
	otherAttr   = model.Attribution{Source: model.SourceEnrichment, Provider: "discogs"}
)

// fieldRow is an item field's provenance as curationOf gives an entity's.
func fieldRow(t *testing.T, st *Store, item model.PID, field string) string {
	t.Helper()
	rows, err := st.FieldProvenance(context.Background(), item)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Field != field {
			continue
		}
		s := r.Value + " by " + nameOf(r.Source, r.Provider)
		if r.Locked {
			return s + ", locked by " + nameOf(r.LockSource, r.LockProvider)
		}
		if r.LockSource != "" || r.LockProvider != "" {
			t.Errorf("%s is unlocked and names %s as its lock's", field, nameOf(r.LockSource, r.LockProvider))
		}
		return s
	}
	return "none"
}

// TestALockSaysWhoSetIt: an item's field and an entity's record whose lock they hold, apart from who
// gave the value, through every write that can change it. A step that moves nothing announces
// nothing.
func TestALockSaysWhoSetIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, on := range []string{"item", "entity"} {
		t.Run(on, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			res := putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
			album := albumPIDByItem(t, st, res.ItemPID)
			edit := func(v string, attr model.Attribution, lock model.LockWrite) func() error {
				return func() error {
					if on == "item" {
						return st.EditItemField(ctx, res.ItemPID, "comment", v, attr, lock, true)
					}
					_, err := st.EditEntityFields(ctx, model.MergeAlbum, album, map[string]string{"label": v}, attr, lock, true)
					return err
				}
			}
			lock := func(by model.Attribution) func() error {
				return func() error {
					if on == "item" {
						return st.LockFields(ctx, res.ItemPID, by, "comment")
					}
					return st.LockEntityFields(ctx, model.MergeAlbum, album, by, "label")
				}
			}
			unlock := func() error {
				if on == "item" {
					return st.UnlockFields(ctx, res.ItemPID, "comment")
				}
				return st.UnlockEntityFields(ctx, model.MergeAlbum, album, "label")
			}
			for _, step := range []struct {
				name string
				do   func() error
				want string
				told bool // a change is announced
			}{
				{"a lock on a field the files gave", lock(model.Attribution{}), " by tag, locked by user", true},
				{"the same lock again", lock(userAttr), " by tag, locked by user", false},
				{"another's lock", lock(serviceAttr), " by tag, locked by enrichment/musicbrainz", true},
				{"another service's", lock(otherAttr), " by tag, locked by enrichment/discogs", true},
				{"an unlock", unlock, "none", true},
				{"an unlock again", unlock, "none", false},
				{"an approved edit", edit("a", serviceAttr, model.LockOn.By(nil)), "a by enrichment/musicbrainz, locked by enrichment/musicbrainz", true},
				{"a person's lock on it", lock(model.Attribution{}), "a by enrichment/musicbrainz, locked by user", true},
				{"an edit leaving the lock", edit("b", serviceAttr, model.LockUnchanged.By(nil)), "b by enrichment/musicbrainz, locked by user", true},
				{"an edit leaving the lock, naming somebody", edit("c", userAttr, model.LockUnchanged.By(&otherAttr)), "c by user, locked by user", true},
				{"an edit locked as another's", edit("d", userAttr, model.LockOn.By(&serviceAttr)), "d by user, locked by enrichment/musicbrainz", true},
				{"an edit locked as nobody's in particular", edit("e", serviceAttr, model.LockOn.By(&model.Attribution{})), "e by enrichment/musicbrainz, locked by user", true},
				{"an edit that unlocks", edit("f", userAttr, model.LockOff.By(nil)), "f by user", true},
				{"a lock on an edited field", lock(serviceAttr), "f by user, locked by enrichment/musicbrainz", true},
				{"an unlock of an edited field", unlock, "f by user", true},
			} {
				seq := latestSeq(t, st)
				if err := step.do(); err != nil {
					t.Fatalf("%s: %v", step.name, err)
				}
				got := curationOf(t, st, model.MergeAlbum, album, "label")
				if on == "item" {
					got = fieldRow(t, st, res.ItemPID, "comment")
				}
				if got != step.want {
					t.Errorf("%s: the field is %q, want %q", step.name, got, step.want)
				}
				if told := latestSeq(t, st) > seq; told != step.told {
					t.Errorf("%s: a change announced = %v, want %v", step.name, told, step.told)
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestALockNamesSomebodyItCan: a lock's holder is refused as an edit's source is, and a URL has no
// place on it.
func TestALockNamesSomebodyItCan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	res := putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	artist := entityPID(t, st, "artist", "Alpha")
	for _, by := range []model.Attribution{
		{Source: model.SourceEnrichment}, {Source: model.SourceUser, Provider: "musicbrainz"}, {Source: "nobody"},
		{Source: model.SourceEnrichment, Provider: "musicbrainz", SourceURL: "https://example.org"},
	} {
		_, editErr := st.EditEntityFields(ctx, model.MergeArtist, artist, map[string]string{"sort": "A"}, userAttr, model.LockOn.By(&by), false)
		_, artErr := st.SetArtLock(ctx, model.ArtArtist, artist, model.ArtRoleFront, true, by)
		for what, err := range map[string]error{
			"an edit":        st.EditItemField(ctx, res.ItemPID, "title", "T", userAttr, model.LockOn.By(&by), false),
			"a lock":         st.LockFields(ctx, res.ItemPID, by, "title"),
			"an entity edit": editErr,
			"an entity lock": st.LockEntityFields(ctx, model.MergeArtist, artist, by, "sort"),
			"an art lock":    artErr,
		} {
			if !waxerr.Is(err, waxerr.CodeInvalid) {
				t.Errorf("%s held by %+v: err = %v, want invalid", what, by, err)
			}
		}
	}
	if n := scalarInt(t, st, "SELECT (SELECT COUNT(*) FROM field_provenance) + (SELECT COUNT(*) FROM entity_curation)"); n != 0 {
		t.Errorf("%d rows were written, want none", n)
	}
}

// TestALockOfSeveralFieldsIsOne: one that names a field the item or the entity does not have locks
// none of them, and one of several is one change.
func TestALockOfSeveralFieldsIsOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	res := putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	album := albumPIDByItem(t, st, res.ItemPID)
	if err := st.LockFields(ctx, res.ItemPID, userAttr, "title", "titel"); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("a field no item has: err = %v, want invalid", err)
	}
	for _, f := range []string{"titel", "type", "art"} {
		if err := st.LockEntityFields(ctx, model.MergeAlbum, album, userAttr, "label", f); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("an album's %s: err = %v, want invalid", f, err)
		}
		if err := st.UnlockEntityFields(ctx, model.MergeAlbum, album, "label", f); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("an album's %s unlocked: err = %v, want invalid", f, err)
		}
	}
	if err := st.LockEntityFields(ctx, model.MergeGenre, album, userAttr, "sort"); !waxerr.Is(err, waxerr.CodeUnsupported) {
		t.Errorf("a genre: err = %v, want unsupported", err)
	}
	if err := st.LockEntityFields(ctx, model.MergeAlbum, "nobody", userAttr, "label"); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("no such album: err = %v, want not found", err)
	}
	if n := scalarInt(t, st, "SELECT (SELECT COUNT(*) FROM field_provenance) + (SELECT COUNT(*) FROM entity_curation)"); n != 0 {
		t.Fatalf("%d rows were written, want none", n)
	}
	seq := latestSeq(t, st)
	if err := st.LockFields(ctx, res.ItemPID, userAttr, "title", "artist"); err != nil {
		t.Fatal(err)
	}
	if err := st.LockEntityFields(ctx, model.MergeAlbum, album, userAttr, "label", "mbid"); err != nil {
		t.Fatal(err)
	}
	if n := latestSeq(t, st) - seq; n != 2 {
		t.Errorf("two locks of two fields announced %d changes, want one each", n)
	}
}

// TestALockMovesWithItsRecord: a field and the credit that fills it hold one lock. Set through
// either it is recorded on whichever holds it, and an edit through the other takes it along, a
// person's where both were locked.
func TestALockMovesWithItsRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const field, credit = "artist", "credit.artist"
	type step func(st *Store, item model.PID) error
	edit := func(f, name string, attr model.Attribution, lock model.LockChange) step {
		return func(st *Store, item model.PID) error {
			if f == field {
				return st.EditItemField(ctx, item, field, name, attr, lock.By(nil), true)
			}
			_, _, err := st.SetItemCredits(ctx, item, model.RoleArtist, []string{name}, attr, lock.By(nil), true, false)
			return err
		}
	}
	lock := func(f string, by model.Attribution) step {
		return func(st *Store, item model.PID) error { return st.LockFields(ctx, item, by, f) }
	}
	for _, c := range []struct {
		name          string
		steps         []step
		field, credit string
	}{
		{"locked through the other", []step{edit(credit, "Beta", serviceAttr, model.LockOn), lock(field, userAttr)},
			"none", "Beta by enrichment/musicbrainz, locked by user"},
		{"locked through the other, the other way", []step{edit(field, "Beta", serviceAttr, model.LockOn), lock(credit, userAttr)},
			"Beta by enrichment/musicbrainz, locked by user", "none"},
		{"moved by an edit", []step{edit(credit, "Beta", serviceAttr, model.LockOn), edit(field, "Gamma", userAttr, model.LockUnchanged)},
			"Gamma by user, locked by enrichment/musicbrainz", "none"},
		{"moved by a credit edit", []step{edit(field, "Beta", serviceAttr, model.LockOn), edit(credit, "Gamma", userAttr, model.LockUnchanged)},
			"none", "Gamma by user, locked by enrichment/musicbrainz"},
		{"both locked, moved onto a person's", []step{edit(credit, "Beta", serviceAttr, model.LockOn), edit(field, "Beta", userAttr, model.LockOn),
			lock(credit, serviceAttr), lock(field, userAttr), edit(field, "Gamma", serviceAttr, model.LockUnchanged)},
			"Gamma by enrichment/musicbrainz, locked by user", "none"},
		{"an edit's lock over the other's", []step{edit(credit, "Beta", serviceAttr, model.LockOn), edit(field, "Gamma", userAttr, model.LockOn)},
			"Gamma by user, locked by user", "none"},
		{"an edit's lock beside one that stays", []step{edit(credit, "Beta", serviceAttr, model.LockOn), edit(field, "Beta", userAttr, model.LockOn)},
			"Beta by user, locked by user", "Beta by enrichment/musicbrainz, locked by user"},
		{"unlocked through the other", []step{edit(credit, "Beta", serviceAttr, model.LockOn), edit(field, "Beta", userAttr, model.LockOff)},
			"Beta by user", "Beta by enrichment/musicbrainz"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			item := putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1")).ItemPID
			for i, do := range c.steps {
				if err := do(st, item); err != nil {
					t.Fatalf("step %d: %v", i+1, err)
				}
			}
			if got := fieldRow(t, st, item, field); got != c.field {
				t.Errorf("the field is %q, want %q", got, c.field)
			}
			if got := fieldRow(t, st, item, credit); got != c.credit {
				t.Errorf("the credit is %q, want %q", got, c.credit)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAPicturesLockSaysWhoSetIt: a picture's row, and the words', give where they came from and
// beside it whose lock holds them. A lock with no picture behind it names nobody as a source.
func TestAPicturesLockSaysWhoSetIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	res := putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	item, artist := res.ItemPID, entityPID(t, st, "artist", "Alpha")
	role := func(et model.ArtEntity, pid model.PID, r model.ArtRole) string {
		t.Helper()
		roles, err := st.ArtRoles(ctx, model.EntityRef{Type: et, PID: pid})
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range roles {
			if i.Role != r {
				continue
			}
			s := nameOf(i.Source, i.Provider)
			if i.Locked {
				s += ", locked by " + nameOf(i.LockSource, i.LockProvider)
			} else if i.LockSource != "" {
				t.Errorf("%s is unlocked and names a lock's source", r)
			}
			return s
		}
		return "none"
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []struct {
		et  model.ArtEntity
		pid model.PID
	}{{model.ArtTrack, item}, {model.ArtArtist, artist}} {
		want := func(step string, r model.ArtRole, w string) {
			t.Helper()
			if got := role(e.et, e.pid, r); got != w {
				t.Errorf("%s, %s: the %s is %q, want %q", e.et, step, r, got, w)
			}
		}
		change, err := st.SetArtLock(ctx, e.et, e.pid, model.ArtRoleFront, true, model.Attribution{})
		must(err)
		if !change.Changed {
			t.Errorf("%s: the lock says it changed nothing", e.et)
		}
		want("locked with no picture", model.ArtRoleFront, "tag, locked by user")
		seq := latestSeq(t, st)
		if change, err = st.SetArtLock(ctx, e.et, e.pid, model.ArtRoleFront, true, userAttr); err != nil || change.Changed || latestSeq(t, st) != seq {
			t.Errorf("%s: the same lock again = %+v (err %v), want nothing changed", e.et, change, err)
		}
		if change, err = st.SetArtLock(ctx, e.et, e.pid, model.ArtRoleFront, true, serviceAttr); err != nil || !change.Changed || latestSeq(t, st) == seq {
			t.Errorf("%s: another's lock = %+v (err %v), want it recorded", e.et, change, err)
		}
		want("locked by another", model.ArtRoleFront, "tag, locked by enrichment/musicbrainz")
		caa := model.Attribution{Source: model.SourceEnrichment, Provider: "coverartarchive", SourceURL: "https://example.org/front"}
		_, err = st.SetEntityArt(ctx, e.et, e.pid, model.ArtRoleFront, tinyPNG(t), "", caa, model.LockOn.By(nil), true)
		must(err)
		want("a fetched cover", model.ArtRoleFront, "enrichment/coverartarchive, locked by enrichment/coverartarchive")
		_, err = st.SetEntityArt(ctx, e.et, e.pid, model.ArtRoleBack, tinyPNG(t), "", caa, model.LockUnchanged.By(nil), true)
		must(err)
		want("a back cover under the whole lock", model.ArtRoleBack, "enrichment/coverartarchive, locked by enrichment/coverartarchive")
		_, err = st.SetArtLock(ctx, e.et, e.pid, model.ArtRoleBack, true, model.Attribution{})
		must(err)
		want("the back locked itself", model.ArtRoleBack, "enrichment/coverartarchive, locked by user")
		want("the front beside it", model.ArtRoleFront, "enrichment/coverartarchive, locked by enrichment/coverartarchive")
		_, err = st.SetArtLock(ctx, e.et, e.pid, model.ArtRoleFront, false, model.Attribution{})
		must(err)
		want("unlocked", model.ArtRoleFront, "enrichment/coverartarchive")
	}
	must(st.LockFields(ctx, item, model.Attribution{}, "art"))
	if got := fieldRow(t, st, item, "art"); got != " by enrichment/coverartarchive, locked by user" {
		t.Errorf("the item's art is %q", got)
	}
	must(st.SetItemLyrics(ctx, item, &model.Lyrics{Unsynced: "la", Source: model.SourceEnrichment, Provider: "lrclib"}, model.LockOn.By(nil), false))
	if got := fieldRow(t, st, item, "lyrics"); got != " by enrichment/lrclib, locked by enrichment/lrclib" {
		t.Errorf("the lyrics are %q", got)
	}
	must(st.LockFields(ctx, item, model.Attribution{}, "lyrics"))
	if got := fieldRow(t, st, item, "lyrics"); got != " by enrichment/lrclib, locked by user" {
		t.Errorf("the lyrics, locked by hand, are %q", got)
	}
	must(st.SetAcquisition(ctx, item, model.AcquisitionInput{SourceType: model.SourceManual}, model.LockOn.By(&serviceAttr), false))
	if got := fieldRow(t, st, item, "acquisition"); got != " by user, locked by enrichment/musicbrainz" {
		t.Errorf("the acquisition is %q", got)
	}
	// A clear repeated is done already, and its lock is still the last one asked for.
	for _, by := range []*model.Attribution{&serviceAttr, nil} {
		must(st.ClearAcquisition(ctx, item, model.LockOn.By(by), by != nil))
	}
	if got := fieldRow(t, st, item, "acquisition"); got != " by user, locked by user" {
		t.Errorf("the acquisition cleared twice is %q", got)
	}
}

// TestAMergeTakesAPersonsArtLock: where both sides hold the front, a person's lock is the one
// recorded.
func TestAMergeTakesAPersonsArtLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	putTrack(t, st, lib.ID, xTrack("Alfa", "Two", "2"))
	survivor, loser := entityPID(t, st, "artist", "Alpha"), entityPID(t, st, "artist", "Alfa")
	for pid, by := range map[model.PID]model.Attribution{survivor: serviceAttr, loser: userAttr} {
		if _, err := st.SetArtLock(ctx, model.ArtArtist, pid, model.ArtRoleFront, true, by); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.MergeEntity(ctx, model.MergeArtist, survivor, loser); err != nil {
		t.Fatal(err)
	}
	if got := curationOf(t, st, model.MergeArtist, survivor, "art"); got != " by tag, locked by user" {
		t.Errorf("the survivor's art is %q, want the person's lock", got)
	}
}

// TestUnlockingAnEmptyValueAsksAgain: an artist's id a person cleared and locked is asked for and
// refused. Unlocked, the next pass asks again and lands it. A value that stands is not looked up
// anew.
func TestUnlockingAnEmptyValueAsksAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	res := putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	artist, album := entityPID(t, st, "artist", "Alpha"), albumPIDByItem(t, st, res.ItemPID)
	group := entityPIDByCol(t, st, "release_group", "title", "One")
	markers := func(typ string) int {
		return scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type = ?", typ)
	}
	editEntity(t, st, model.MergeArtist, artist, "mbid", "", userAttr, model.LockOn.By(nil))
	editEntity(t, st, model.MergeAlbum, album, "label", "", userAttr, model.LockOn.By(nil))
	findArtistID(t, st, "Alpha", alphaID)
	findLabel(t, st, album, "Harvest")
	findGroup(t, st, "One", gammaID, "ep")
	if markers("artist") != 1 || markers(enrichEntityAlbumFields) != 1 || scalarStr(t, st, "SELECT COALESCE(mbid, '') FROM artist WHERE name = 'Alpha'") != "" {
		t.Fatal("the lookups should have settled and landed nothing")
	}
	if err := st.UnlockEntityFields(ctx, model.MergeArtist, artist, "mbid"); err != nil {
		t.Fatal(err)
	}
	if err := st.UnlockEntityFields(ctx, model.MergeAlbum, album, "label"); err != nil {
		t.Fatal(err)
	}
	if markers("artist") != 0 {
		t.Error("the artist is not asked about again")
	}
	if markers(enrichEntityAlbumFields) != 0 {
		t.Error("the album's label is not asked about again")
	}
	if err := st.LockEntityFields(ctx, model.MergeReleaseGroup, group, userAttr, "mbid", "type"); err != nil {
		t.Fatal(err)
	}
	if err := st.UnlockEntityFields(ctx, model.MergeReleaseGroup, group, "mbid", "type"); err != nil {
		t.Fatal(err)
	}
	if markers("release_group") != 1 {
		t.Error("the group's id and type stand, and it is asked about again")
	}
}

// TestALockedEntityFieldKeepsItsValue: a field locked with no edit of it keeps out the pass and an
// unforced edit, whether it holds a value or none.
func TestALockedEntityFieldKeepsItsValue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	artist, group := entityPID(t, st, "artist", "Alpha"), entityPIDByCol(t, st, "release_group", "title", "One")
	if err := st.LockEntityFields(ctx, model.MergeArtist, artist, userAttr, "mbid", "sort"); err != nil {
		t.Fatal(err)
	}
	if err := st.LockEntityFields(ctx, model.MergeReleaseGroup, group, userAttr, "type"); err != nil {
		t.Fatal(err)
	}
	findArtistID(t, st, "Alpha", alphaID)
	findGroup(t, st, "One", "", "ep")
	if got := scalarStr(t, st, "SELECT COALESCE((SELECT mbid FROM artist WHERE name = 'Alpha'), '') || '|' || (SELECT type FROM release_group)"); got != "|album" {
		t.Errorf("the id and the type = %q, want none and album", got)
	}
	if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, group, map[string]string{"type": "ep"}, userAttr, model.LockUnchanged.By(nil), false); !waxerr.Is(err, waxerr.CodeLocked) {
		t.Errorf("an unforced edit: err = %v, want locked", err)
	}
	if got := scalarStr(t, st, "SELECT sort_key FROM artist WHERE name = 'Alpha'"); got != model.SortKey("Alpha") {
		t.Errorf("sort key = %q, want the name's", got)
	}
	assertVerifyClean(t, st)
}
