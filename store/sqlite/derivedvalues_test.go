package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// moonTrack is track n of one album in one folder, retag rev of it, changed by set.
func moonTrack(n, rev int, set func(*trackSpec)) trackSpec {
	s := strconv.Itoa(n)
	spec := trackSpec{path: "/lib/PF/Moon/" + s + ".flac", essence: "moon-" + s, content: "moon-" + s + "-" + strconv.Itoa(rev),
		title: "Moon " + s, artist: "Pink Floyd", albumArt: "Pink Floyd", album: "Moon", trackNo: n, preserveLocks: true}
	if set != nil {
		set(&spec)
	}
	return spec
}

func labelled(label string) func(*trackSpec) { return func(s *trackSpec) { s.label = label } }

func firstOut(date string) func(*trackSpec) { return func(s *trackSpec) { s.originalDate = date } }

// moonAlbum is the pid of the one album the tests build, and moonGroup its release group's.
func moonAlbum(t *testing.T, st *Store) model.PID {
	t.Helper()
	return entityPIDByCol(t, st, "album", "title", "Moon")
}

func moonGroup(t *testing.T, st *Store) model.PID {
	t.Helper()
	return entityPIDByCol(t, st, "release_group", "title", "Moon")
}

func albumValue(t *testing.T, st *Store, field string) string {
	t.Helper()
	return scalarStr(t, st, "SELECT COALESCE("+field+", '') FROM album WHERE title = 'Moon'")
}

func originalDate(t *testing.T, st *Store) string {
	t.Helper()
	return scalarStr(t, st, "SELECT COALESCE(original_date, '') FROM release_group WHERE title = 'Moon'")
}

func findDate(t *testing.T, st *Store, id, date string) {
	t.Helper()
	if err := st.ApplyReleaseGroupEnrichment(context.Background(), model.ReleaseGroupEnrichment{
		ReleaseGroupID: entityIDByCol(t, st, "release_group", "title", "Moon"), PID: moonGroup(t, st), Matched: true, MBID: id, OriginalDate: date,
	}); err != nil {
		t.Fatal(err)
	}
}

func owedOf(t *testing.T, st *Store, file model.PID) []string {
	t.Helper()
	owed, err := owedKeysOf(context.Background(), st, file)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(owed)
	return owed
}

// TestAnAlbumsValueIsWhatMostOfItsFilesState: a value is counted whole, a list included, and one
// as many state goes to the first of them in disc order.
func TestAnAlbumsValueIsWhatMostOfItsFilesState(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		labels []string // by track, the last on disc one ahead of the rest where disc says so
		disc   []int
		want   string
	}{
		{"none", []string{"", ""}, nil, ""},
		{"one states it", []string{"", "Harvest", ""}, nil, "Harvest"},
		{"most", []string{"Capitol", "Harvest", "Harvest"}, nil, "Harvest"},
		{"a tie goes to the first track", []string{"Capitol", "Harvest"}, nil, "Capitol"},
		{"by disc", []string{"Capitol", "Harvest"}, []int{2, 1}, "Harvest"},
		{"no disc is the first", []string{"Capitol", "Harvest"}, []int{2, 0}, "Harvest"},
		{"a list is one value", []string{"Harvest", "Harvest; Capitol", "Harvest; Capitol"}, nil, "Harvest; Capitol"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			for i, l := range c.labels {
				putTrack(t, st, lib.ID, moonTrack(i+1, 0, func(s *trackSpec) {
					s.label = l
					if c.disc != nil {
						s.discNo = c.disc[i]
					}
				}))
			}
			if got := albumValue(t, st, "label"); got != c.want {
				t.Errorf("label = %q, want %q", got, c.want)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestRenumberingATrackMovesATie: the value as many tracks state goes to the first of them, which
// an edit of a number changes.
func TestRenumberingATrackMovesATie(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	one := putTrack(t, st, lib.ID, moonTrack(1, 0, labelled("Capitol")))
	putTrack(t, st, lib.ID, moonTrack(2, 0, labelled("Harvest")))
	if err := st.EditItemField(context.Background(), one.ItemPID, "track_no", "3", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got := albumValue(t, st, "label"); got != "Harvest" {
		t.Errorf("label = %q once the other track comes first, want Harvest", got)
	}
	assertVerifyClean(t, st)
}

// TestAnAlbumHasEachMediumOnce: a set of a CD and a DVD says both, in disc order.
func TestAnAlbumHasEachMediumOnce(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	on := func(disc int, media string) func(*trackSpec) {
		return func(s *trackSpec) { s.discNo, s.media = disc, media }
	}
	bonus := putTrack(t, st, lib.ID, moonTrack(1, 0, on(2, "DVD")))
	putTrack(t, st, lib.ID, moonTrack(2, 0, on(1, "CD")))
	putTrack(t, st, lib.ID, moonTrack(3, 0, on(1, "CD")))
	if got := albumValue(t, st, "media"); got != "CD; DVD" {
		t.Fatalf("media = %q, want CD; DVD", got)
	}
	// A track's own medium and disc are its fields.
	edit := func(field, value string, lock model.LockChange) {
		t.Helper()
		if err := st.EditItemField(ctx, bonus.ItemPID, field, value, userAttr, lock.By(nil), model.ForceAll); err != nil {
			t.Fatal(err)
		}
		assertVerifyClean(t, st)
	}
	edit("media", "Blu-ray", model.LockOn)
	if got := albumValue(t, st, "media"); got != "CD; Blu-ray" {
		t.Errorf("media = %q after the bonus disc's was edited, want CD; Blu-ray", got)
	}
	if owed := owedOf(t, st, bonus.FilePID); !slices.Equal(owed, []string{"media"}) {
		t.Errorf("the edited track's file owes %v, want its medium", owed)
	}
	putTrack(t, st, lib.ID, moonTrack(1, 1, on(2, "DVD")))
	if got := albumValue(t, st, "media"); got != "CD; Blu-ray" {
		t.Errorf("media = %q after a retag under the lock, want CD; Blu-ray", got)
	}
	edit("disc_no", "0", model.LockUnchanged)
	if got := albumValue(t, st, "media"); got != "Blu-ray; CD" {
		t.Errorf("media = %q once the track is on no disc of its own, want Blu-ray; CD", got)
	}
	edit("media", "", model.LockOff)
	if got := albumValue(t, st, "media"); got != "CD" {
		t.Errorf("media = %q after the track's was cleared, want CD", got)
	}
}

// TestAnEditStandsOverTheFilesAndTheFilesOverWhatWasFound takes one album's label through each.
func TestAnEditStandsOverTheFilesAndTheFilesOverWhatWasFound(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	one := putTrack(t, st, lib.ID, moonTrack(1, 0, nil))
	album := moonAlbum(t, st)
	rev := 0
	retag := func(label string) {
		t.Helper()
		rev++
		putTrack(t, st, lib.ID, moonTrack(1, rev, labelled(label)))
	}
	want := func(what, value, row string, owed ...string) {
		t.Helper()
		if got := albumValue(t, st, "label"); got != value {
			t.Errorf("%s: label = %q, want %q", what, got, value)
		}
		if got := curationOf(t, st, model.MergeAlbum, album, "label"); got != row {
			t.Errorf("%s: the row is %s, want %s", what, got, row)
		}
		if got := owedOf(t, st, one.FilePID); !slices.Equal(got, owed) {
			t.Errorf("%s: the file owes %v, want %v", what, got, owed)
		}
		assertVerifyClean(t, st)
	}
	edit := func(value string, lock model.LockChange) {
		t.Helper()
		editEntity(t, st, model.MergeAlbum, album, "label", value, userAttr, lock.By(nil))
	}
	findLabel(t, st, album, "Found")
	want("found", "Found", "Found by enrichment/musicbrainz")
	retag("Tagged")
	want("tagged", "Tagged", "none")
	edit("Edited", model.LockUnchanged)
	want("edited", "Edited", "Edited by user", "album.label")
	retag("Retagged")
	want("edited, then retagged", "Edited", "Edited by user", "album.label")
	retag("Edited")
	want("the file caught up", "Edited", "Edited by user")
	edit("", model.LockUnchanged)
	want("cleared, unlocked", "Edited", "none")
	edit("", model.LockOn)
	want("cleared and locked", "", " by user, locked by user", "album.label")
	retag("Tagged")
	want("locked empty, then retagged", "", " by user, locked by user", "album.label")
	if err := st.UnlockEntityFields(context.Background(), model.MergeAlbum, album, "label"); err != nil {
		t.Fatal(err)
	}
	if got := albumValue(t, st, "label"); got != "Tagged" {
		t.Errorf("label = %q once unlocked, want the files'", got)
	}
}

// TestALockHoldsAValueTheFilesGave: locked without an edit, a value outlasts the files that gave
// it, and unlocked it is theirs again.
func TestALockHoldsAValueTheFilesGave(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	set := func(label, date string) func(*trackSpec) {
		return func(s *trackSpec) { s.label, s.originalDate = label, date }
	}
	putTrack(t, st, lib.ID, moonTrack(1, 0, set("Harvest", "1973-03-01")))
	for _, step := range []struct {
		change func(model.MergeEntity, model.PID, string) error
		rev    int
		want   string
	}{
		{func(et model.MergeEntity, pid model.PID, f string) error {
			return st.LockEntityFields(ctx, et, pid, userAttr, f)
		}, 1, "Harvest 1973-03-01"},
		{func(et model.MergeEntity, pid model.PID, f string) error {
			return st.UnlockEntityFields(ctx, et, pid, f)
		}, 2, "Capitol 2003"},
	} {
		if err := step.change(model.MergeAlbum, moonAlbum(t, st), "label"); err != nil {
			t.Fatal(err)
		}
		if err := step.change(model.MergeReleaseGroup, moonGroup(t, st), "original_date"); err != nil {
			t.Fatal(err)
		}
		if step.rev == 1 {
			putTrack(t, st, lib.ID, moonTrack(1, step.rev, set("Capitol", "2003")))
		}
		if got := albumValue(t, st, "label") + " " + originalDate(t, st); got != step.want {
			t.Errorf("label and original date = %q, want %q", got, step.want)
		}
		assertVerifyClean(t, st)
	}
}

// TestALabelIsLookedForAgainOnceNothingGivesOne: what the pass found goes when the files state a
// label, so when they stop the pass has to ask again.
func TestALabelIsLookedForAgainOnceNothingGivesOne(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, moonTrack(1, 0, nil))
	findLabel(t, st, moonAlbum(t, st), "Found")
	queued := func() int {
		t.Helper()
		targets, err := st.AlbumsNeedingFields(context.Background(), model.EnrichQueueOptions{}, 0, 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		return len(targets)
	}
	putTrack(t, st, lib.ID, moonTrack(1, 1, labelled("Tagged")))
	if n := queued(); n != 0 {
		t.Fatalf("%d albums queued while the file states a label, want none", n)
	}
	putTrack(t, st, lib.ID, moonTrack(1, 2, nil))
	if got, n := albumValue(t, st, "label"), queued(); got != "" || n != 1 {
		t.Errorf("label %q with %d albums queued, want none and the album asked about", got, n)
	}
}

// TestATrackHeldOnAnAlbumHasNoSayInIt: until every track of it is one.
func TestATrackHeldOnAnAlbumHasNoSayInIt(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	say := func(label, date string, year int) func(*trackSpec) {
		return func(s *trackSpec) { s.label, s.originalDate, s.year, s.albumSort = label, date, year, "Sort "+label }
	}
	putTrack(t, st, lib.ID, moonTrack(1, 0, say("Harvest", "1973", 1973)))
	for n := 2; n <= 3; n++ {
		putTrack(t, st, lib.ID, moonTrack(n, 0, say("Capitol", "1981", 1981)))
	}
	hold := func(titles string) string {
		t.Helper()
		if _, err := st.wdb().ExecContext(ctx, "UPDATE track SET album_held = 1 WHERE item_id IN (SELECT id FROM playable_item WHERE title IN ("+titles+"))"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.RefreshRollups(ctx); err != nil {
			t.Fatal(err)
		}
		assertVerifyClean(t, st)
		return scalarStr(t, st, "SELECT al.label || ' ' || al.year || ' ' || al.title_sort || ' ' || rg.original_date FROM album al JOIN release_group rg ON rg.id = al.release_group_id")
	}
	if got := hold("'none'"); got != "Capitol 1981 Sort Capitol 1981" {
		t.Fatalf("the album says %q with no track held, want what most of them do", got)
	}
	if got := hold("'Moon 2', 'Moon 3'"); got != "Harvest 1973 Sort Harvest 1973" {
		t.Errorf("the album says %q, want what its own track does", got)
	}
	if got := hold("'Moon 1'"); got != "Capitol 1981 Sort Capitol 1981" {
		t.Errorf("the album says %q with every track held, want what most of them do", got)
	}
}

// TestATrashedTrackHasNoSay: and has one again once it is restored.
func TestATrashedTrackHasNoSay(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	res := putTrack(t, st, lib.ID, moonTrack(1, 0, func(s *trackSpec) { s.label, s.originalDate = "Harvest", "1973" }))
	putTrack(t, st, lib.ID, moonTrack(2, 0, nil))
	if _, err := st.TrashFile(context.Background(), model.TrashFileInput{FilePID: res.FilePID, TrashPath: []byte("/trash/1.flac"), TrashDisplay: "/trash/1.flac"}); err != nil {
		t.Fatal(err)
	}
	if got := albumValue(t, st, "label") + originalDate(t, st); got != "" {
		t.Errorf("the album says %q after the one track that did was trashed, want nothing", got)
	}
	assertVerifyClean(t, st)
	putTrack(t, st, lib.ID, moonTrack(1, 0, func(s *trackSpec) { s.label, s.originalDate = "Harvest", "1973" }))
	if got := albumValue(t, st, "label") + originalDate(t, st); got != "Harvest1973" {
		t.Errorf("the album says %q once the track is back, want Harvest1973", got)
	}
}

// TestAnAlbumEditOwesTheFilesThatSayAnother: a file that states the value already owes nothing,
// and one that never got what the pass found owes it once a person takes it over.
func TestAnAlbumEditOwesTheFilesThatSayAnother(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	one := putTrack(t, st, lib.ID, moonTrack(1, 0, labelled("Harvest")))
	two := putTrack(t, st, lib.ID, moonTrack(2, 0, nil))
	editEntity(t, st, model.MergeAlbum, moonAlbum(t, st), "label", "harvest;EMI", userAttr, model.LockUnchanged.By(nil))
	if got := albumValue(t, st, "label"); got != "harvest; EMI" {
		t.Errorf("label = %q, want both joined as they are read", got)
	}
	editEntity(t, st, model.MergeAlbum, moonAlbum(t, st), "label", "Harvest", userAttr, model.LockOn.By(nil))
	if a, b := owedOf(t, st, one.FilePID), owedOf(t, st, two.FilePID); len(a) != 0 || !slices.Equal(b, []string{"album.label"}) {
		t.Errorf("the files owe %v and %v, want the second alone to owe the label", a, b)
	}
	findDate(t, st, alphaID, "1973-03-01")
	if owed := owedOf(t, st, two.FilePID); !slices.Equal(owed, []string{"album.label"}) {
		t.Errorf("a found date left the file owing %v, want nothing of it", owed)
	}
	editEntity(t, st, model.MergeReleaseGroup, moonGroup(t, st), "original_date", "1973-03-01", userAttr, model.LockOn.By(nil))
	if owed := owedOf(t, st, two.FilePID); !slices.Equal(owed, []string{"album.label", "release_group.original_date"}) {
		t.Errorf("the file owes %v once a person took over the date the pass had found, want the date too", owed)
	}
}

// TestAReleaseGroupsOriginalDate takes a group's date through the files, an edit, a clear, the
// pass and a change of the id the pass went by. Every item of the group shows it, so each is
// named when it moves.
func TestAReleaseGroupsOriginalDate(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	one := putTrack(t, st, lib.ID, moonTrack(1, 0, firstOut("1973")))
	two := putTrack(t, st, lib.ID, moonTrack(2, 0, nil))
	group := moonGroup(t, st)
	shown := func(what, want string) {
		t.Helper()
		if got := originalDate(t, st); got != want {
			t.Errorf("%s: the group's date = %q, want %q", what, got, want)
		}
		v, err := st.ItemByPID(ctx, two.ItemPID)
		if err != nil {
			t.Fatal(err)
		}
		if v.OriginalDate != want {
			t.Errorf("%s: the item shows %q, want %q", what, v.OriginalDate, want)
		}
		assertVerifyClean(t, st)
	}
	shown("tagged", "1973")
	seq, _ := st.LatestChangeSeq(ctx)
	putTrack(t, st, lib.ID, moonTrack(1, 1, firstOut("1973-03-01")))
	shown("retagged", "1973-03-01")
	if n := changeCountFor(t, st, seq, "item", string(two.ItemPID), model.OpUpdate); n != 1 {
		t.Errorf("the other item was named %d times when the date moved, want once", n)
	}
	findDate(t, st, alphaID, "1970")
	shown("found beside the files'", "1973-03-01")
	for _, bad := range []string{"1973-13", "March 1973", "73"} {
		if _, err := st.EditEntityFields(ctx, model.MergeReleaseGroup, group, map[string]string{"original_date": bad}, userAttr, model.LockOn.By(nil), model.ForceNone); err == nil {
			t.Errorf("the date %q was taken", bad)
		}
	}
	editEntity(t, st, model.MergeReleaseGroup, group, "original_date", "1972-05", userAttr, model.LockOn.By(nil))
	shown("edited", "1972-05")
	if a, b := owedOf(t, st, one.FilePID), owedOf(t, st, two.FilePID); !slices.Equal(a, b) || !slices.Contains(a, "release_group.original_date") {
		t.Errorf("the files owe %v and %v, want the date on both", a, b)
	}
	editEntity(t, st, model.MergeReleaseGroup, group, "original_date", "", userAttr, model.LockOff.By(nil))
	shown("cleared", "1973-03-01")
	putTrack(t, st, lib.ID, moonTrack(1, 2, nil))
	shown("no file states one", "")
	findDate(t, st, alphaID, "1970")
	shown("found", "1970")
	findDate(t, st, alphaID, "1970-06")
	shown("found again", "1970-06")
	editEntity(t, st, model.MergeReleaseGroup, group, "mbid", betaID, userAttr, model.LockUnchanged.By(nil))
	shown("found under an id the group has no more", "")
}

// TestALockedAlbumKeepsItsValuesThroughAnotherReleasesTags: another program retags every file of
// an album locked to its release as another one. What they say is that release's.
func TestALockedAlbumKeepsItsValuesThroughAnotherReleasesTags(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	as := func(release, label, date string) func(*trackSpec) {
		return func(s *trackSpec) { s.mbRelease, s.label, s.originalDate = release, label, date }
	}
	for n := 1; n <= 2; n++ {
		putTrack(t, st, lib.ID, moonTrack(n, 0, as(alphaID, "Harvest", "1973")))
	}
	if err := st.LockEntityFields(context.Background(), model.MergeAlbum, moonAlbum(t, st), userAttr, "mbid"); err != nil {
		t.Fatal(err)
	}
	putTrack(t, st, lib.ID, moonTrack(1, 1, as(betaID, "Capitol", "2003")))
	putTrack(t, st, lib.ID, moonTrack(2, 1, as(betaID, "Capitol", "2003")))
	if got := albumValue(t, st, "label") + " " + originalDate(t, st); got != "Harvest 1973" {
		t.Errorf("label and original date = %q, want those of the release it is locked to", got)
	}
	putTrack(t, st, lib.ID, moonTrack(2, 2, as(alphaID, "EMI", "1974")))
	if got := albumValue(t, st, "label") + " " + originalDate(t, st); got != "EMI 1974" {
		t.Errorf("label and original date = %q, want what the one file of its release says", got)
	}
	assertVerifyClean(t, st)
}

// TestAWrittenFilesTrackSaysWhatTheFileDoes: a write-back leaves the track with what a scan would
// read, the date too where the original date is all the file has to give one.
func TestAWrittenFilesTrackSaysWhatTheFileDoes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		date    string // the track's before
		was, is string // the file's
		lock    string
		want    string
		owes    string
	}{
		{"a date of its own", "2011-09-26", "2011-09-26", "2011-09-26", "", "2011-09-26", ""},
		{"the original date's", "1973", "1973", "1972-05", "", "1972-05", ""},
		{"the original date's, with its year locked", "1973", "1973", "1972-05", "year", "1973", "year"},
		{"a day of the locked year", "1973", "1973", "1973-03-01", "year", "1973-03-01", ""},
		{"the original date's, locked", "1973", "1973", "1973-03-01", "date", "1973", "date"},
		{"edited in the catalog alone", "1999", "1973", "1972-05", "", "1999", "date"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			ctx := context.Background()
			res := putTrack(t, st, lib.ID, moonTrack(1, 0, func(s *trackSpec) { s.date, s.originalDate = c.was, "1973" }))
			if c.date != c.was {
				if err := st.EditItemFields(ctx, res.ItemPID, map[string]string{"date": c.date}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
					t.Fatal(err)
				}
			}
			if c.lock != "" {
				if err := st.LockFields(ctx, res.ItemPID, userAttr, c.lock); err != nil {
					t.Fatal(err)
				}
			}
			f, err := st.FileByPID(ctx, res.FilePID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.UpdateFileStateIfUnchanged(ctx, model.FileStateUpdate{FilePID: f.PID, ExpectedSize: f.Size, ExpectedMTimeNS: f.MTimeNS,
				NewSize: f.Size, NewMTimeNS: f.MTimeNS + 1, NewContentHash: "written",
				Edition: &model.FileEdition{Label: "Harvest; EMI", OriginalDate: "1972-05"}, Date: &c.is}); err != nil {
				t.Fatal(err)
			}
			v, err := st.ItemByPID(ctx, res.ItemPID)
			if err != nil {
				t.Fatal(err)
			}
			if v.Date != c.want || v.Year != model.DateYear(c.want) || v.OriginalDate != "1972-05" || albumValue(t, st, "label") != "Harvest; EMI" {
				t.Errorf("date %q, original date %q, label %q, want %q, 1972-05 and Harvest; EMI", v.Date, v.OriginalDate, albumValue(t, st, "label"), c.want)
			}
			owed := slices.DeleteFunc(owedOf(t, st, res.FilePID), func(k string) bool { return k != "year" && k != "date" })
			if strings.Join(owed, " ") != c.owes {
				t.Errorf("the file owes %q of its date, want %q", owed, c.owes)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestVerifyCountsAndRepairsDriftedValues: `db verify` counts an album and a group that say
// something else than their files, and the repair puts both right.
func TestVerifyCountsAndRepairsDriftedValues(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, moonTrack(1, 0, func(s *trackSpec) { s.label, s.originalDate = "Harvest", "1973" }))
	for _, q := range []string{"UPDATE album SET label = 'Stale', country = 'GB'", "UPDATE release_group SET original_date = NULL"} {
		if _, err := st.wdb().ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := st.VerifyDerived(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.AlbumValueDrift != 1 || rep.OriginalDateDrift != 1 || rep.AlbumYearDrift != 0 || rep.Consistent() {
		t.Errorf("drift = %d albums, %d dates, %d years, want 1, 1 and none", rep.AlbumValueDrift, rep.OriginalDateDrift, rep.AlbumYearDrift)
	}
	fixed, err := st.RefreshRollups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fixed.AlbumValues != 1 || fixed.OriginalDates != 1 {
		t.Errorf("repaired %d albums and %d dates, want one of each", fixed.AlbumValues, fixed.OriginalDates)
	}
	if got := albumValue(t, st, "label") + originalDate(t, st) + albumValue(t, st, "country"); got != "Harvest1973" {
		t.Errorf("the album says %q after the repair, want Harvest1973", got)
	}
	assertVerifyClean(t, st)
}

// TestAMergedGroupKeepsTheDateAPersonGave: the other's files owe it, and what the pass found for
// the group merged away gives way to the files.
func TestAMergedGroupKeepsTheDateAPersonGave(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, how, tagged, want, row string
		owed                         []string
	}{
		{"a person's", "edit", "1973", "1970", "1970 by user", []string{"release_group.original_date"}},
		{"the pass's", "find", "1973", "1973", "none", nil},
		{"the pass's onto none", "find", "", "1970", "1970 by enrichment/musicbrainz", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			mine := putTrack(t, st, lib.ID, moonTrack(1, 0, firstOut(c.tagged)))
			other := moonTrack(2, 0, nil)
			other.album, other.path = "Moon (Live)", "/lib/PF/Live/2.flac"
			putTrack(t, st, lib.ID, other)
			live := entityPIDByCol(t, st, "release_group", "title", "Moon (Live)")
			if c.how == "edit" {
				editEntity(t, st, model.MergeReleaseGroup, live, "original_date", "1970", userAttr, model.LockUnchanged.By(nil))
			} else if err := st.ApplyReleaseGroupEnrichment(context.Background(), model.ReleaseGroupEnrichment{
				ReleaseGroupID: entityIDByCol(t, st, "release_group", "title", "Moon (Live)"), PID: live, Matched: true, MBID: alphaID, OriginalDate: "1970"}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.MergeEntity(context.Background(), model.MergeReleaseGroup, moonGroup(t, st), live); err != nil {
				t.Fatal(err)
			}
			if got := originalDate(t, st); got != c.want {
				t.Errorf("the date = %q, want %q", got, c.want)
			}
			if got := curationOf(t, st, model.MergeReleaseGroup, moonGroup(t, st), "original_date"); got != c.row {
				t.Errorf("the row is %s, want %s", got, c.row)
			}
			owed := slices.DeleteFunc(owedOf(t, st, mine.FilePID), func(k string) bool { return k != "release_group.original_date" })
			if !slices.Equal(owed, c.owed) {
				t.Errorf("the survivor's file owes %v, want %v", owed, c.owed)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestASongThatLeavesAGroupOwesItNoDate: by an edit of its album, by a merge of the album into
// one of another group, and with the album when the group's id is cleared. Nothing could pay it.
func TestASongThatLeavesAGroupOwesItNoDate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, leave := range map[string]func(t *testing.T, st *Store, song, other *model.ScanItemResult){
		"an edit": func(t *testing.T, st *Store, song, _ *model.ScanItemResult) {
			if err := st.EditItemField(ctx, song.ItemPID, "album", "Live", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		},
		"an album merge": func(t *testing.T, st *Store, song, other *model.ScanItemResult) {
			if _, err := st.MergeEntity(ctx, model.MergeAlbum, albumPIDByItem(t, st, other.ItemPID), albumPIDByItem(t, st, song.ItemPID)); err != nil {
				t.Fatal(err)
			}
		},
		"a clear of the group's id": func(t *testing.T, st *Store, song, _ *model.ScanItemResult) {
			group := model.PID(scalarStr(t, st, "SELECT rg.pid FROM release_group rg WHERE rg.mbid = ?", alphaID))
			editEntity(t, st, model.MergeReleaseGroup, group, "mbid", "", userAttr, model.LockUnchanged.By(nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			group := ""
			if name == "a clear of the group's id" {
				group = alphaID
			}
			grouped := func(s *trackSpec) { s.mbReleaseGroup = group }
			stays := putTrack(t, st, lib.ID, moonTrack(1, 0, grouped))
			moved := moonTrack(2, 0, grouped)
			if name != "an edit" {
				moved.path = "/lib/PF/Moon 2/2.flac"
			}
			if group != "" {
				moved.album = "Moon (Deluxe)"
			}
			song := putTrack(t, st, lib.ID, moved)
			live := moonTrack(3, 0, nil)
			live.album, live.path = "Live", "/lib/PF/Live/3.flac"
			other := putTrack(t, st, lib.ID, live)
			editEntity(t, st, model.MergeReleaseGroup, model.PID(scalarStr(t, st, `SELECT rg.pid FROM release_group rg JOIN album al ON al.release_group_id = rg.id
				JOIN track t ON t.album_id = al.id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(song.ItemPID))), "original_date", "1973", userAttr, model.LockUnchanged.By(nil))
			date := []string{"release_group.original_date"}
			if a, b := owedOf(t, st, stays.FilePID), owedOf(t, st, song.FilePID); !slices.Equal(a, date) || !slices.Equal(b, date) {
				t.Fatalf("the files owe %v and %v, want the date on both", a, b)
			}
			leave(t, st, song, other)
			keeps, left := owedOf(t, st, stays.FilePID), owedOf(t, st, song.FilePID)
			if !slices.Contains(keeps, date[0]) || slices.Contains(left, date[0]) {
				t.Errorf("the file that stayed owes %v and the one that left %v, want the date on the first alone", keeps, left)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAnAlbumsValuesFollowALockOnItsRelease: a lock on the release's id decides which files have a
// say, so the values move with the lock, with the id under it, and with the id a write leaves in a
// file. A lock on the group's id does the same for its date.
func TestAnAlbumsValuesFollowALockOnItsRelease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name string
		do   func(t *testing.T, st *Store, files []*model.ScanItemResult)
		want string
	}{
		{"locked", func(*testing.T, *Store, []*model.ScanItemResult) {}, "Harvest 1973"},
		{"unlocked", func(t *testing.T, st *Store, _ []*model.ScanItemResult) {
			if err := st.UnlockEntityFields(ctx, model.MergeAlbum, moonAlbum(t, st), "mbid"); err != nil {
				t.Fatal(err)
			}
		}, "Capitol 2003"},
		{"locked to the other release", func(t *testing.T, st *Store, _ []*model.ScanItemResult) {
			editEntity(t, st, model.MergeAlbum, moonAlbum(t, st), "mbid", betaID, userAttr, model.LockOn.By(nil))
		}, "Capitol 2003"},
		{"the id written into the files", func(t *testing.T, st *Store, files []*model.ScanItemResult) {
			for _, res := range files[1:] {
				f, err := st.FileByPID(ctx, res.FilePID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.UpdateFileStateIfUnchanged(ctx, model.FileStateUpdate{FilePID: f.PID, ExpectedSize: f.Size, ExpectedMTimeNS: f.MTimeNS,
					NewSize: f.Size, NewMTimeNS: f.MTimeNS + 1, NewContentHash: "written " + string(f.PID), ReleaseIDs: &model.ReleaseIDs{Release: alphaID}}); err != nil {
					t.Fatal(err)
				}
			}
		}, "Capitol 2003"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			as := func(release, label, date string) func(*trackSpec) {
				return func(s *trackSpec) { s.mbRelease, s.label, s.originalDate = release, label, date }
			}
			var files []*model.ScanItemResult
			for n := 1; n <= 3; n++ {
				files = append(files, putTrack(t, st, lib.ID, moonTrack(n, 0, as(alphaID, "Harvest", "1973"))))
			}
			if err := st.LockEntityFields(ctx, model.MergeAlbum, moonAlbum(t, st), userAttr, "mbid"); err != nil {
				t.Fatal(err)
			}
			for n := 2; n <= 3; n++ {
				putTrack(t, st, lib.ID, moonTrack(n, 1, as(betaID, "Capitol", "2003")))
			}
			assertVerifyClean(t, st)
			c.do(t, st, files)
			if got := albumValue(t, st, "label") + " " + originalDate(t, st); got != c.want {
				t.Errorf("label and original date = %q, want %q", got, c.want)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestLockingAGroupsIDSettlesItsDate: one file of the group names another.
func TestLockingAGroupsIDSettlesItsDate(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, moonTrack(1, 0, func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup, s.originalDate = alphaID, alphaID, "1973" }))
	for n := 2; n <= 3; n++ {
		putTrack(t, st, lib.ID, moonTrack(n, 0, func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup, s.originalDate = alphaID, betaID, "2003" }))
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 || originalDate(t, st) != "2003" {
		t.Fatalf("%d albums, date %q; the test's premise is gone", n, originalDate(t, st))
	}
	group := moonGroup(t, st)
	for _, step := range []struct {
		do   func() error
		want string
	}{
		{func() error { return st.LockEntityFields(ctx, model.MergeReleaseGroup, group, userAttr, "mbid") }, "1973"},
		{func() error { return st.UnlockEntityFields(ctx, model.MergeReleaseGroup, group, "mbid") }, "2003"},
	} {
		if err := step.do(); err != nil {
			t.Fatal(err)
		}
		if got := originalDate(t, st); got != step.want {
			t.Errorf("the date = %q, want %q", got, step.want)
		}
		assertVerifyClean(t, st)
	}
}

// TestAFileOwesNoValueNobodyGives: once an unlock or a merge leaves an album or a group with what
// its files say, no file of it owes the value somebody had set, and one still set goes on being
// owed beside it.
func TestAFileOwesNoValueNobodyGives(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, let := range map[string]func(t *testing.T, st *Store, lib int64){
		"unlocked": func(t *testing.T, st *Store, _ int64) {
			if err := st.UnlockEntityFields(ctx, model.MergeAlbum, moonAlbum(t, st), "label"); err != nil {
				t.Fatal(err)
			}
			if err := st.UnlockEntityFields(ctx, model.MergeReleaseGroup, moonGroup(t, st), "original_date"); err != nil {
				t.Fatal(err)
			}
		},
		"merged into one locked at what its files say": func(t *testing.T, st *Store, lib int64) {
			other := moonTrack(2, 0, func(s *trackSpec) { s.label, s.originalDate = "EMI", "1974" })
			other.album, other.path = "Moon (Live)", "/lib/PF/Live/2.flac"
			putTrack(t, st, lib, other)
			for et, field := range map[model.MergeEntity]string{model.MergeAlbum: "label", model.MergeReleaseGroup: "original_date"} {
				live := entityPIDByCol(t, st, string(et), "title", "Moon (Live)")
				if err := st.LockEntityFields(ctx, et, live, userAttr, field); err != nil {
					t.Fatal(err)
				}
			}
			for _, et := range []model.MergeEntity{model.MergeReleaseGroup, model.MergeAlbum} {
				if _, err := st.MergeEntity(ctx, et, entityPIDByCol(t, st, string(et), "title", "Moon (Live)"), entityPIDByCol(t, st, string(et), "title", "Moon")); err != nil {
					t.Fatal(err)
				}
			}
		},
		"merged into one the files speak for": func(t *testing.T, st *Store, lib int64) {
			other := moonTrack(2, 0, func(s *trackSpec) { s.label, s.originalDate = "EMI", "1974" })
			other.album, other.path = "Moon (Live)", "/lib/PF/Live/2.flac"
			putTrack(t, st, lib, other)
			for _, et := range []model.MergeEntity{model.MergeReleaseGroup, model.MergeAlbum} {
				if _, err := st.MergeEntity(ctx, et, entityPIDByCol(t, st, string(et), "title", "Moon (Live)"), entityPIDByCol(t, st, string(et), "title", "Moon")); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			res := putTrack(t, st, lib.ID, moonTrack(1, 0, func(s *trackSpec) { s.label, s.originalDate = "Harvest", "1973" }))
			editEntity(t, st, model.MergeAlbum, moonAlbum(t, st), "label", "", userAttr, model.LockOn.By(nil))
			editEntity(t, st, model.MergeReleaseGroup, moonGroup(t, st), "original_date", "", userAttr, model.LockOn.By(nil))
			editEntity(t, st, model.MergeAlbum, moonAlbum(t, st), "country", "GB", userAttr, model.LockUnchanged.By(nil))
			if owed := owedOf(t, st, res.FilePID); !slices.Equal(owed, []string{"album.country", "album.label", "release_group.original_date"}) {
				t.Fatalf("the file owes %v after two clears and an edit, want all three", owed)
			}
			let(t, st, lib.ID)
			if owed := owedOf(t, st, res.FilePID); !slices.Equal(owed, []string{"album.country"}) {
				t.Errorf("the file owes %v, want the country alone", owed)
			}
			assertVerifyClean(t, st)
		})
	}
}

// countingConnector opens connections that count the statements run on them.
type countingConnector struct {
	drv driver.Driver
	dsn string
	n   *int
}

func (c countingConnector) Driver() driver.Driver { return c.drv }

func (c countingConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return countingConn{conn, c.n}, nil
}

type countingConn struct {
	driver.Conn
	n *int
}

func (c countingConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	*c.n++
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (c countingConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	*c.n++
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

// TestSettlingWhatNobodyGaveIsOneRead: a put settles what the files of its album and release group
// owe, unless it defers its rollups and created neither. Where nobody gave either a value, one read
// finds that out, and a put that touches neither, as a book's does, reads nothing.
func TestSettlingWhatNobodyGaveIsOneRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, moonTrack(1, 0, labelled("Harvest")))
	album, group := int64(scalarInt(t, st, "SELECT id FROM album")), int64(scalarInt(t, st, "SELECT id FROM release_group"))

	n := 0
	db := sql.OpenDB(countingConnector{st.rdb().Driver(), FileURI(scalarStr(t, st, "SELECT file FROM pragma_database_list WHERE name = 'main'")), &n})
	t.Cleanup(func() { _ = db.Close() })
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	for _, c := range []struct {
		name string
		run  func() error
		want int
	}{
		{"an album", func() error { return settleOwedValuesTx(ctx, tx, model.MergeAlbum, []int64{album}) }, 1},
		{"a release group", func() error { return settleOwedValuesTx(ctx, tx, model.MergeReleaseGroup, []int64{group}) }, 1},
		{"no album", func() error { _, err := deriveAlbumsTx(ctx, tx, nil); return err }, 0},
		{"no release group", func() error { _, err := deriveGroupsTx(ctx, tx, nil); return err }, 0},
	} {
		n = 0
		if err := c.run(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if n != c.want {
			t.Errorf("%s ran %d statements, want %d", c.name, n, c.want)
		}
	}
}
