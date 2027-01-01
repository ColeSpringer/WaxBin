package sqlite

import (
	"context"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// TestAForcePassesTheLocksItNames: every write a lock can refuse, against a lock a person holds and one a
// service does. No force passes neither, one for services passes the service's alone, and one for all
// both. The refusal says who holds the lock, in its text and, for a person, in its reason.
func TestAForcePassesTheLocksItNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	unchanged := model.LockUnchanged.By(nil)
	type catalog struct {
		st                        *Store
		song, book, album, artist model.PID
		skipped                   bool
		force                     model.Force
		lockItem                  func(item model.PID, field string)
		lockEntity                func(et model.MergeEntity, pid model.PID, field string)
		lockArt                   func(et model.ArtEntity, pid model.PID, role model.ArtRole)
	}
	for _, c := range []struct {
		name string
		lock func(c *catalog)
		do   func(c *catalog) error
	}{
		{"an item edit", func(c *catalog) { c.lockItem(c.song, "album") }, func(c *catalog) error {
			return c.st.EditItemField(ctx, c.song, "album", "Two", userAttr, unchanged, c.force)
		}},
		{"an item edit over the twin's lock", func(c *catalog) { c.lockItem(c.song, "credit.composer") }, func(c *catalog) error {
			return c.st.EditItemField(ctx, c.song, "composer", "Cee", userAttr, unchanged, c.force)
		}},
		{"a batch", func(c *catalog) { c.lockItem(c.song, "album") }, func(c *catalog) error {
			_, err := c.st.EditManyFields(ctx, []model.PID{c.song}, map[string]string{"album": "Two"}, userAttr, unchanged, c.force, false)
			return err
		}},
		{"a batch that skips", func(c *catalog) { c.lockItem(c.song, "album") }, func(c *catalog) error {
			res, err := c.st.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: c.song, Fields: map[string]string{"album": "Two"}}}, userAttr, unchanged, c.force, true)
			c.skipped = len(res.Skipped) == 1
			return err
		}},
		{"a credit", func(c *catalog) { c.lockItem(c.song, "credit.artist") }, func(c *catalog) error {
			_, _, err := c.st.SetItemCredits(ctx, c.song, model.RoleArtist, []string{"Beta"}, userAttr, unchanged, c.force, false)
			return err
		}},
		{"a credit that skips", func(c *catalog) { c.lockItem(c.song, "artist") }, func(c *catalog) error {
			_, skipped, err := c.st.SetItemCredits(ctx, c.song, model.RoleArtist, []string{"Beta"}, userAttr, unchanged, c.force, true)
			c.skipped = skipped
			return err
		}},
		{"a rename over a member's field", func(c *catalog) { c.lockItem(c.song, "album") }, func(c *catalog) error {
			_, err := c.st.RenameEntity(ctx, model.MergeAlbum, c.album, map[string]string{"album": "Two"}, userAttr, unchanged, c.force)
			return err
		}},
		{"a rename over a member's credit", func(c *catalog) { c.lockItem(c.song, "credit.lyricist") }, func(c *catalog) error {
			_, err := c.st.RenameEntity(ctx, model.MergeArtist, entityPID(t, c.st, "artist", "Words"), map[string]string{"name": "Wordz"}, userAttr, unchanged, c.force)
			return err
		}},
		{"an entity edit", func(c *catalog) { c.lockEntity(model.MergeArtist, c.artist, "sort") }, func(c *catalog) error {
			_, err := c.st.EditEntityFields(ctx, model.MergeArtist, c.artist, map[string]string{"sort": "Alfa, A"}, userAttr, unchanged, c.force)
			return err
		}},
		{"an item's picture", func(c *catalog) { c.lockArt(model.ArtTrack, c.song, model.ArtRoleFront) }, func(c *catalog) error {
			_, err := c.st.SetItemArt(ctx, c.song, model.ArtRoleFront, tinyPNG(t), "", userAttr, unchanged, c.force)
			return err
		}},
		{"an entity's picture", func(c *catalog) { c.lockArt(model.ArtAlbum, c.album, model.ArtRoleBack) }, func(c *catalog) error {
			_, err := c.st.SetEntityArt(ctx, model.ArtAlbum, c.album, model.ArtRoleBack, tinyPNG(t), "", userAttr, unchanged, c.force)
			return err
		}},
		{"a custom tag", func(c *catalog) { c.lockItem(c.song, model.TagLockField("MOOD2")) }, func(c *catalog) error {
			_, err := c.st.SetItemTags(ctx, c.song, []model.TagEdit{{Key: "MOOD2", Values: []string{"calm"}}}, userAttr, unchanged, c.force)
			return err
		}},
		{"the lyrics", func(c *catalog) { c.lockItem(c.song, "lyrics") }, func(c *catalog) error {
			return c.st.SetItemLyrics(ctx, c.song, &model.Lyrics{Unsynced: "la"}, unchanged, c.force)
		}},
		{"the chapters", func(c *catalog) { c.lockItem(c.book, "chapters") }, func(c *catalog) error {
			return c.st.SetItemChapters(ctx, c.book, []model.Chapter{{Title: "One", StartMS: 0}}, unchanged, c.force)
		}},
		{"the acquisition", func(c *catalog) { c.lockItem(c.song, "acquisition") }, func(c *catalog) error {
			return c.st.SetAcquisition(ctx, c.song, model.AcquisitionInput{SourceType: model.SourceManual}, unchanged, c.force)
		}},
		{"the acquisition cleared", func(c *catalog) {
			if err := c.st.SetAcquisition(ctx, c.song, model.AcquisitionInput{SourceType: model.SourceManual}, unchanged, model.ForceNone); err != nil {
				t.Fatal(err)
			}
			c.lockItem(c.song, "acquisition")
		}, func(c *catalog) error { return c.st.ClearAcquisition(ctx, c.song, unchanged, c.force) }},
	} {
		for _, by := range []model.Attribution{userAttr, serviceAttr} {
			for _, force := range []model.Force{model.ForceNone, model.ForceServices, model.ForceAll} {
				t.Run(c.name+", a lock by "+string(by.Source)+", force "+string(force), func(t *testing.T) {
					t.Parallel()
					st, lib := entityFixture(t)
					s := xTrack("Alfa", "One", "1")
					s.durationMS = 60_000
					s.credits = map[model.ContributorRole][]string{model.RoleLyricist: {"Words"}}
					k := &catalog{st: st, force: force, song: putTrack(t, st, lib.ID, s).ItemPID}
					k.book = putBook(t, st, lib.ID, bookSpec{path: "/lib/b/b.m4b", essence: "be", content: "bc", title: "Book", author: "Auth"}).ItemPID
					k.album, k.artist = albumPIDByItem(t, st, k.song), entityPID(t, st, "artist", "Alfa")
					must := func(err error) {
						t.Helper()
						if err != nil {
							t.Fatal(err)
						}
					}
					k.lockItem = func(item model.PID, field string) { must(st.LockFields(ctx, item, by, field)) }
					k.lockEntity = func(et model.MergeEntity, pid model.PID, field string) {
						must(st.LockEntityFields(ctx, et, pid, by, field))
					}
					k.lockArt = func(et model.ArtEntity, pid model.PID, role model.ArtRole) {
						_, err := st.SetArtLock(ctx, et, pid, role, true, by)
						must(err)
					}
					c.lock(k)
					err := c.do(k)
					refused := force == model.ForceNone || force == model.ForceServices && by.Source == model.SourceUser
					if strings.Contains(c.name, "skips") {
						if err != nil || k.skipped != refused {
							t.Errorf("skipped %v (err %v), want %v", k.skipped, err, refused)
						}
						return
					}
					if !refused {
						if err != nil {
							t.Errorf("refused: %v", err)
						}
						return
					}
					reason, holder := waxerr.Reason(""), by.Provider
					if by.Source == model.SourceUser {
						reason, holder = model.ReasonUserLock, "a person"
					}
					if !waxerr.Is(err, waxerr.CodeLocked) || waxerr.ReasonOf(err) != reason || !strings.Contains(err.Error(), "locked by ") || !strings.Contains(err.Error(), holder) {
						t.Errorf("err = %v with reason %q, want it locked by %s with %q", err, waxerr.ReasonOf(err), holder, reason)
					}
				})
			}
		}
	}
}

// TestAnUnknownForceIsRefused: a force outside the three is no force of none.
func TestAnUnknownForceIsRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	song := putTrack(t, st, lib.ID, xTrack("Alfa", "One", "1")).ItemPID
	if err := st.EditItemField(ctx, song, "album", "Two", userAttr, model.LockUnchanged.By(nil), "service"); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("an item edit: %v, want it invalid", err)
	}
	if _, err := st.EditEntityFields(ctx, model.MergeAlbum, albumPIDByItem(t, st, song), map[string]string{"label": "EMI"}, userAttr, model.LockUnchanged.By(nil), "true"); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("an entity edit: %v, want it invalid", err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeAlbum, albumPIDByItem(t, st, song), map[string]string{"album": "Two"}, userAttr, model.LockUnchanged.By(nil), "service"); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("a rename: %v, want it invalid", err)
	}
}

// TestAPersonsLockOnATwinIsTheOneMet: a service locked a track's artist and a person, after it, the credit
// that fills it. The lock is the person's for a write of either.
func TestAPersonsLockOnATwinIsTheOneMet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	song := putTrack(t, st, lib.ID, xTrack("Alfa", "One", "1")).ItemPID
	if err := st.LockFields(ctx, song, serviceAttr, "artist"); err != nil {
		t.Fatal(err)
	}
	if err := st.LockFields(ctx, song, userAttr, "credit.artist"); err != nil {
		t.Fatal(err)
	}
	err := st.EditItemField(ctx, song, "artist", "Beta", userAttr, model.LockUnchanged.By(nil), model.ForceServices)
	if waxerr.ReasonOf(err) != model.ReasonUserLock {
		t.Errorf("the field: %v, want the person's lock to refuse it", err)
	}
	_, _, err = st.SetItemCredits(ctx, song, model.RoleArtist, []string{"Beta"}, userAttr, model.LockUnchanged.By(nil), model.ForceServices, false)
	if waxerr.ReasonOf(err) != model.ReasonUserLock {
		t.Errorf("the credit: %v, want the person's lock to refuse it", err)
	}
}
