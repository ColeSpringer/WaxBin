package sqlite

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// editBoth saves a value on the album and one on its group, as one form each.
func editBoth(t *testing.T, st *Store, label, date string, lock model.LockChange) {
	t.Helper()
	editEntity(t, st, model.MergeAlbum, moonAlbum(t, st), "label", label, userAttr, lock.By(nil))
	editEntity(t, st, model.MergeReleaseGroup, moonGroup(t, st), "original_date", date, userAttr, lock.By(nil))
}

func bothValues(t *testing.T, st *Store) string {
	t.Helper()
	return albumValue(t, st, "label") + " " + originalDate(t, st)
}

func stating(label, date string) func(*trackSpec) {
	return func(s *trackSpec) { s.label, s.originalDate = label, date }
}

// TestAFormSavedAsItStandsLeavesTheValuesToTheFiles: a host sends every field of its form back. A
// value that is what the album has already is no edit of it, wherever it came from, and one that
// goes back to what the files say leaves it to them. A lock asked for holds it.
func TestAFormSavedAsItStandsLeavesTheValuesToTheFiles(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		saves func(t *testing.T, st *Store)
		want  string
	}{
		{"as it stands", func(t *testing.T, st *Store) { editBoth(t, st, "Harvset", "1937", model.LockUnchanged) }, "Harvest 1973"},
		{"as it stands, unlocking", func(t *testing.T, st *Store) { editBoth(t, st, "Harvset", "1937", model.LockOff) }, "Harvest 1973"},
		{"edited and put back", func(t *testing.T, st *Store) {
			editBoth(t, st, "EMI", "1970", model.LockUnchanged)
			editBoth(t, st, "Harvset", "1937", model.LockUnchanged)
		}, "Harvest 1973"},
		{"locked, then saved unlocking", func(t *testing.T, st *Store) {
			editBoth(t, st, "Harvset", "1937", model.LockOn)
			editBoth(t, st, "Harvset", "1937", model.LockOff)
		}, "Harvest 1973"},
		{"locked", func(t *testing.T, st *Store) { editBoth(t, st, "Harvset", "1937", model.LockOn) }, "Harvset 1937"},
		{"edited", func(t *testing.T, st *Store) { editBoth(t, st, "EMI", "1970", model.LockUnchanged) }, "EMI 1970"},
		{"edited, then saved as it stands", func(t *testing.T, st *Store) {
			editBoth(t, st, "EMI", "1970", model.LockUnchanged)
			editBoth(t, st, "EMI", "1970", model.LockUnchanged)
		}, "EMI 1970"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			putTrack(t, st, lib.ID, moonTrack(1, 0, stating("Harvset", "1937")))
			c.saves(t, st)
			assertVerifyClean(t, st)
			putTrack(t, st, lib.ID, moonTrack(1, 1, stating("Harvest", "1973")))
			if got := bothValues(t, st); got != c.want {
				t.Errorf("label and date after the retag = %q, want %q", got, c.want)
			}
			assertVerifyClean(t, st)
		})
	}
	t.Run("found", func(t *testing.T) {
		t.Parallel()
		st, lib := entityFixture(t)
		putTrack(t, st, lib.ID, moonTrack(1, 0, nil))
		findLabel(t, st, moonAlbum(t, st), "Found")
		editEntity(t, st, model.MergeAlbum, moonAlbum(t, st), "label", "Found", userAttr, model.LockUnchanged.By(nil))
		if got := curationOf(t, st, model.MergeAlbum, moonAlbum(t, st), "label"); got != "Found by enrichment/musicbrainz" {
			t.Errorf("the row is %s, want the pass's still", got)
		}
		putTrack(t, st, lib.ID, moonTrack(1, 1, labelled("Harvest")))
		if got := albumValue(t, st, "label"); got != "Harvest" {
			t.Errorf("label = %q once the file states one, want Harvest", got)
		}
	})
}

// TestAClearedIDLeavesTheValuesToTheFiles: a person clears an album's and its group's wrong id, the
// lock left on, and the files go on naming it. They are of no other release than the album's, which
// has none, so what is corrected in them still counts.
func TestAClearedIDLeavesTheValuesToTheFiles(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	as := func(label, date string) func(*trackSpec) {
		return func(s *trackSpec) {
			s.mbRelease, s.mbReleaseGroup, s.label, s.originalDate = alphaID, betaID, label, date
		}
	}
	putTrack(t, st, lib.ID, moonTrack(1, 0, as("Harvset", "1937")))
	editEntity(t, st, model.MergeAlbum, moonAlbum(t, st), "mbid", "", userAttr, model.LockOn.By(nil))
	editEntity(t, st, model.MergeReleaseGroup, moonGroup(t, st), "mbid", "", userAttr, model.LockOn.By(nil))
	putTrack(t, st, lib.ID, moonTrack(1, 1, as("Harvest", "1973")))
	if got := bothValues(t, st); got != "Harvest 1973" {
		t.Errorf("label and date = %q after the files were corrected, want Harvest 1973", got)
	}
	assertVerifyClean(t, st)
}

// TestAValueClearedOnALockedAlbumIsTheFiles: every file of the album names another release than the
// one it is locked to, so none has a say. A value cleared without a lock is what they say all the
// same, there being nothing else to go back to.
func TestAValueClearedOnALockedAlbumIsTheFiles(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, moonTrack(1, 0, func(s *trackSpec) { s.mbRelease = alphaID }))
	if err := st.LockEntityFields(context.Background(), model.MergeAlbum, moonAlbum(t, st), userAttr, "mbid"); err != nil {
		t.Fatal(err)
	}
	putTrack(t, st, lib.ID, moonTrack(1, 1, func(s *trackSpec) { s.mbRelease, s.label, s.originalDate = betaID, "Harvest", "1973" }))
	if got := bothValues(t, st); got != " " {
		t.Fatalf("label and date = %q, want none of the other release's", got)
	}
	editBoth(t, st, "EMI", "1970", model.LockUnchanged)
	editBoth(t, st, "", "", model.LockUnchanged)
	if got := bothValues(t, st); got != "Harvest 1973" {
		t.Errorf("label and date = %q once cleared, want what the file says", got)
	}
	assertVerifyClean(t, st)
}

// TestAClearThatChangesNothingAsksNothingAgain: the lookups an album had no answer to stay
// answered.
func TestAClearThatChangesNothingAsksNothingAgain(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, moonTrack(1, 0, func(s *trackSpec) { s.barcode = "077774600125" }))
	album := moonAlbum(t, st)
	id := entityIDByCol(t, st, "album", "pid", string(album))
	if err := st.ApplyAlbumReleaseMatch(ctx, model.AlbumReleaseMatch{AlbumID: id, PID: album}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyAlbumArtBackfill(ctx, model.AlbumArtBackfill{AlbumID: id, PID: album, Front: model.ArtHalf{Asked: true}, Aux: model.ArtHalf{Asked: true}}); err != nil {
		t.Fatal(err)
	}
	markers := func() int {
		t.Helper()
		return scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_id = ?", id)
	}
	before := markers()
	editEntity(t, st, model.MergeAlbum, album, "barcode", "", userAttr, model.LockUnchanged.By(nil))
	if after := markers(); before == 0 || after != before || albumValue(t, st, "barcode") != "077774600125" {
		t.Errorf("%d markers and barcode %q after the clear, want the %d there were and the file's", after, albumValue(t, st, "barcode"), before)
	}
}

// TestAMatchALockRefusesBringsNothing: a person clears a group's wrong id and leaves the lock on. The
// next pass finds the same wrong group by name, and what it knows of that one is not this one's.
func TestAMatchALockRefusesBringsNothing(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	res := putTrack(t, st, lib.ID, moonTrack(1, 0, nil))
	match := func(id string) {
		t.Helper()
		if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{
			ReleaseGroupID: entityIDByCol(t, st, "release_group", "title", "Moon"), PID: moonGroup(t, st), Matched: true, MBID: id,
			OriginalDate: "1970", Type: "single", Genres: []string{"Polka"}, GenreProvider: "musicbrainz",
		}); err != nil {
			t.Fatal(err)
		}
	}
	shown := func() string {
		t.Helper()
		v, err := st.ItemByPID(ctx, res.ItemPID)
		if err != nil {
			t.Fatal(err)
		}
		return originalDate(t, st) + "|" + v.OriginalDate + "|" + scalarStr(t, st, "SELECT type FROM release_group WHERE title = 'Moon'") + "|" + v.Genre
	}
	editEntity(t, st, model.MergeReleaseGroup, moonGroup(t, st), "mbid", "", userAttr, model.LockOn.By(nil))
	match(alphaID)
	if got := shown(); got != "||album|" {
		t.Errorf("the refused match left date, item's date, type and genre %q, want none of its own", got)
	}
	// The id the lock holds is the match's.
	editEntity(t, st, model.MergeReleaseGroup, moonGroup(t, st), "mbid", alphaID, userAttr, model.LockOn.By(nil))
	match(alphaID)
	if got := shown(); got != "1970|1970|single|Polka" {
		t.Errorf("the match of the locked id left %q, want all of it", got)
	}
}

// TestAFileOwesAnEditedValueItsTagsContradict: whenever that comes about. A retag after the
// write-back, a song that comes later, and one the album takes in by a merge all lack it.
func TestAFileOwesAnEditedValueItsTagsContradict(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	want := []string{"album.label", "release_group.original_date"}
	one := putTrack(t, st, lib.ID, moonTrack(1, 0, stating("EMI", "1970")))
	editBoth(t, st, "EMI", "1970", model.LockOn)
	owes := func(what string, file model.PID, want []string) {
		t.Helper()
		if got := owedOf(t, st, file); !slices.Equal(got, want) {
			t.Errorf("%s: the file owes %v, want %v", what, got, want)
		}
	}
	owes("stating both", one.FilePID, nil)
	putTrack(t, st, lib.ID, moonTrack(1, 1, stating("Capitol", "2003")))
	owes("retagged", one.FilePID, want)
	putTrack(t, st, lib.ID, moonTrack(1, 2, stating("EMI", "1970")))
	owes("retagged back", one.FilePID, nil)
	two := putTrack(t, st, lib.ID, moonTrack(2, 0, nil))
	owes("come later", two.FilePID, want)
	other := moonTrack(3, 0, stating("EMI", ""))
	other.album, other.path = "Moon (Live)", "/lib/PF/Live/3.flac"
	three := putTrack(t, st, lib.ID, other)
	if _, err := st.MergeEntity(context.Background(), model.MergeAlbum, moonAlbum(t, st), entityPIDByCol(t, st, "album", "title", "Moon (Live)")); err != nil {
		t.Fatal(err)
	}
	owes("merged in", three.FilePID, want[1:])
	owes("there before the merge", one.FilePID, nil)
	// A value only locked was nobody's edit, and one the pass found is not written while locked.
	if err := st.LockEntityFields(context.Background(), model.MergeAlbum, moonAlbum(t, st), userAttr, "catalog_number"); err != nil {
		t.Fatal(err)
	}
	putTrack(t, st, lib.ID, moonTrack(1, 3, func(s *trackSpec) { s.label, s.originalDate, s.catNo = "EMI", "1970", "X 1" }))
	owes("another catalog number than the lock holds", one.FilePID, nil)
}

// TestAMergeOwesAValueToTheFilesWithoutIt: the survivor's file that states it already owes none.
func TestAMergeOwesAValueToTheFilesWithoutIt(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	has := putTrack(t, st, lib.ID, moonTrack(1, 0, labelled("EMI")))
	lacks := putTrack(t, st, lib.ID, moonTrack(2, 0, labelled("Harvest")))
	putTrack(t, st, lib.ID, moonTrack(3, 0, labelled("Harvest")))
	other := moonTrack(4, 0, nil)
	other.album, other.path = "Moon (Live)", "/lib/PF/Live/4.flac"
	putTrack(t, st, lib.ID, other)
	live := entityPIDByCol(t, st, "album", "title", "Moon (Live)")
	editEntity(t, st, model.MergeAlbum, live, "label", "EMI", userAttr, model.LockOn.By(nil))
	if _, err := st.MergeEntity(context.Background(), model.MergeAlbum, moonAlbum(t, st), live); err != nil {
		t.Fatal(err)
	}
	if a, b := owedOf(t, st, has.FilePID), owedOf(t, st, lacks.FilePID); len(a) != 0 || !slices.Equal(b, []string{"album.label"}) {
		t.Errorf("the files owe %v and %v, want the label on the second alone", a, b)
	}
}

// TestAFileThatKeepsADatesYearOwesNoMore: an ID3v2.3 tag has room for the year alone, which a
// write-back found out. The same date saved again is not owed, another year is.
func TestAFileThatKeepsADatesYearOwesNoMore(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	res := putTrack(t, st, lib.ID, moonTrack(1, 0, firstOut("1973")))
	set := func(date string) []string {
		t.Helper()
		editEntity(t, st, model.MergeReleaseGroup, moonGroup(t, st), "original_date", date, userAttr, model.LockOn.By(nil))
		return owedOf(t, st, res.FilePID)
	}
	want := []string{"release_group.original_date"}
	if got := set("1973-03-01"); !slices.Equal(got, want) {
		t.Fatalf("the file owes %v before any write, want the date", got)
	}
	// What a write-back that lands in part leaves.
	if err := st.SettleTagWriteOwed(ctx, res.FilePID, want); err != nil {
		t.Fatal(err)
	}
	if err := st.PutFileDiagnostics(ctx, res.FilePID, model.OriginEdit, []model.FileDiagnostic{
		{Code: model.DiagTagWriteLost, Severity: model.SeverityWarn, TagKey: "ORIGINALDATE", Detail: "stores the year only"}}); err != nil {
		t.Fatal(err)
	}
	putTrack(t, st, lib.ID, moonTrack(1, 1, firstOut("1973")))
	if got := owedOf(t, st, res.FilePID); len(got) != 0 {
		t.Errorf("the file owes %v after a rescan, want nothing it has no room for", got)
	}
	if got := set("1973-03-01"); len(got) != 0 {
		t.Errorf("the file owes %v once the date was saved again, want nothing", got)
	}
	if got := set("1974-03-01"); !slices.Equal(got, want) {
		t.Errorf("the file owes %v once the date is in another year, want the date", got)
	}
}

// TestAFoundYearOutlastsAnOriginalDate: the pass gives an undated track its album's year, and an
// original date then written into the file is no release year. A date of the file's own is.
func TestAFoundYearOutlastsAnOriginalDate(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	res := putTrack(t, st, lib.ID, moonTrack(1, 0, nil))
	album := moonAlbum(t, st)
	if err := st.ApplyAlbumFields(ctx, model.AlbumFieldsEnrichment{AlbumID: entityIDByCol(t, st, "album", "pid", string(album)), PID: album, Matched: true,
		Provider: "discogs", Fields: map[string]string{"year": "2011"}}); err != nil {
		t.Fatal(err)
	}
	put := func(rev int, year int, derived []string) string {
		t.Helper()
		in := trackSpecInput(lib.ID, moonTrack(1, rev, func(s *trackSpec) { s.year, s.originalDate = year, "1973" }))
		in.Derived = derived
		if _, err := st.PutScannedTrack(ctx, in); err != nil {
			t.Fatal(err)
		}
		v, err := st.ItemByPID(ctx, res.ItemPID)
		if err != nil {
			t.Fatal(err)
		}
		return strconv.Itoa(v.Year) + " " + v.OriginalDate + " " + albumYearOf(t, st, "Moon")
	}
	if got := put(1, 1973, []string{"year"}); got != "2011 1973 2011" {
		t.Errorf("track's year, original date and album's year = %q, want the year found beside 1973", got)
	}
	if got := put(2, 1973, nil); got != "1973 1973 1973" {
		t.Errorf("they = %q once the file states 1973 as its date, want 1973 throughout", got)
	}
}

// TestVerifyReadsAScanInProgressAsOne: a scan goes on writing while `db verify` reads. What it has
// yet to settle is pending, whichever of the two came first, and never drift.
func TestVerifyReadsAScanInProgressAsOne(t *testing.T) {
	t.Parallel()
	st, _ := entityFixture(t)
	ctx := context.Background()
	for _, q := range []string{
		"WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 2000) INSERT INTO release_group(id,pid,title,sort_key,match_key,original_date) SELECT i,'g'||i,'G'||i,'g'||i,'g'||i,'1973' FROM n",
		"INSERT INTO album(id,pid,release_group_id,title,sort_key,match_key,label) SELECT id,'a'||id,id,title,sort_key,match_key,'Harvest' FROM release_group",
		"INSERT INTO playable_item(id,pid,kind,state,title,title_sort,sort_key,title_key,identity_key,release_year,created_at,updated_at) SELECT id,'p'||id,'track','present',title,'',sort_key,sort_key,'k'||id,0,1,1 FROM album",
		"INSERT INTO track(item_id,album_id,label,original_date) SELECT id,id,'Harvest','1973' FROM playable_item",
		"INSERT INTO lease(scope,holder) VALUES('" + model.FSMutateScope + "','scan')",
	} {
		if _, err := st.wdb().ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			id := int64(i%2000 + 1)
			err := st.writeTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, "UPDATE track SET label = 'L'||?1, original_date = '19'||(10 + ?1 % 90) WHERE item_id = ?2", i, id); err != nil {
					return err
				}
				if err := markRollupsDirtyTx(ctx, tx, "album", []int64{id}); err != nil {
					return err
				}
				return markRollupsDirtyTx(ctx, tx, "release_group", []int64{id})
			})
			if err != nil {
				done <- err
				return
			}
		}
	}()
	for range 12 {
		rep, err := st.VerifyDerived(ctx)
		if err != nil {
			t.Error(err)
			break
		}
		if rep.AlbumValueDrift != 0 || rep.AlbumYearDrift != 0 || rep.OriginalDateDrift != 0 {
			t.Errorf("drift = %d albums, %d years, %d dates while the scan writes, want none", rep.AlbumValueDrift, rep.AlbumYearDrift, rep.OriginalDateDrift)
			break
		}
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestARuleFindsEachValueOfAnAlbum: an album on two labels is on each of them, and a list sorts and
// is found as it is shown too.
func TestARuleFindsEachValueOfAnAlbum(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	for n, v := range map[int][3]string{1: {"Harvest; Capitol", "SHVL 804; SMAS-11163", "CD"}, 2: {`Capitol "Gold" \ Co`, "B 1", `12" Vinyl`}, 3: {"", "", ""}} {
		s := moonTrack(n, 0, func(s *trackSpec) { s.label, s.catNo, s.media = v[0], v[1], v[2] })
		s.album, s.path = "Album "+strconv.Itoa(n), "/lib/PF/"+strconv.Itoa(n)+"/1.flac"
		putTrack(t, st, lib.ID, s)
	}
	titles := func(q query.Query) []string {
		t.Helper()
		items, err := st.QueryItems(context.Background(), q, "")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, it := range items {
			out = append(out, it.Title)
		}
		return out
	}
	b := func() *query.Builder { return query.New(query.EntityItems) }
	for _, c := range []struct {
		name string
		q    query.Query
		want []string
	}{
		{"the first", b().Where("album_label", query.OpIs, "Harvest").Build(), []string{"Moon 1"}},
		{"the second", b().Where("album_label", query.OpIs, "Capitol").Build(), []string{"Moon 1"}},
		{"both as shown", b().Where("album_label", query.OpIs, "Harvest; Capitol").Build(), []string{"Moon 1"}},
		{"quotes and a backslash", b().Where("album_label", query.OpIs, `Capitol "Gold" \ Co`).Build(), []string{"Moon 2"}},
		{"not one of them", b().Where("album_label", query.OpIsNot, "Capitol").OrderBy("title", false).Build(), []string{"Moon 2", "Moon 3"}},
		{"in", b().WhereValues("album_catalog_number", query.OpIn, "SMAS-11163", "B 1").OrderBy("title", false).Build(), []string{"Moon 1", "Moon 2"}},
		{"not in", b().WhereValues("album_catalog_number", query.OpNotIn, "SMAS-11163", "B 1").Build(), []string{"Moon 3"}},
		{"starts with", b().Where("album_label", query.OpStartsWith, "Cap").OrderBy("title", false).Build(), []string{"Moon 1", "Moon 2"}},
		{"contains", b().Where("album_catalog_number", query.OpContains, "smas").Build(), []string{"Moon 1"}},
		{"a medium", b().Where("album_media", query.OpIs, `12" Vinyl`).Build(), []string{"Moon 2"}},
		{"missing", b().WherePresence("album_label", query.OpIsMissing).Build(), []string{"Moon 3"}},
		{"sorted", b().OrderBy("album_catalog_number", true).Build(), []string{"Moon 1", "Moon 2", "Moon 3"}},
	} {
		if got := titles(c.q); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestAFileOwesALockedEditARetagContradicts: a person's locked edit of a song or a book outlasts
// what another program writes into the file, which then owes it, until the file says it again. A
// lock on what the file said is no edit, nor is a value the pass found.
func TestAFileOwesALockedEditARetagContradicts(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	say := func(title, artist, composer string) func(*trackSpec) {
		return func(s *trackSpec) {
			s.title, s.artist, s.composer, s.isrc, s.genre = title, artist, composer, "GBAYE730000"+strconv.Itoa(len(title)%10), "Rock"
		}
	}
	res := putTrack(t, st, lib.ID, moonTrack(1, 0, say("Time", "Pink Floyd", "Waters")))
	for f, v := range map[string]string{"title": "Time", "artist": "Pink Floyd", "composer": "Waters"} {
		if err := st.EditItemField(ctx, res.ItemPID, f, v, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.LockFields(ctx, res.ItemPID, userAttr, "isrc"); err != nil {
		t.Fatal(err)
	}
	if err := st.EditItemField(ctx, res.ItemPID, "genre", "Rock", model.Attribution{Source: model.SourceEnrichment, Provider: "discogs"}, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	owes := func(what string, file model.PID, want ...string) {
		t.Helper()
		if got := owedOf(t, st, file); !slices.Equal(got, want) {
			t.Errorf("%s: the file owes %v, want %v", what, got, want)
		}
	}
	// A tag write puts YEAR in another field, so no file can be given one of its own.
	if _, err := st.SetItemTags(ctx, res.ItemPID, []model.TagEdit{{Key: "YEAR", Values: []string{"1973"}}, {Key: "MOOD", Values: []string{"Uneasy"}}},
		userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if err := st.SettleTagWriteOwed(ctx, res.FilePID, []string{"tag.MOOD"}); err != nil {
		t.Fatal(err)
	}
	owes("saying all of it", res.FilePID)
	retag := moonTrack(1, 1, say("Time (Remastered)", "Floyd", "Waters"))
	retag.genre = "Prog"
	putTrack(t, st, lib.ID, retag)
	owes("retagged", res.FilePID, "artist", "tag.MOOD", "title")
	putTrack(t, st, lib.ID, moonTrack(1, 2, say("Time", "Pink Floyd", "Waters")))
	owes("retagged back", res.FilePID, "tag.MOOD")

	book := bookSpec{path: "/lib/b.m4b", essence: "b", content: "b0", title: "Emma", author: "Jane Austen"}
	bres := putBook(t, st, lib.ID, book)
	if err := st.EditItemField(ctx, bres.ItemPID, "narrator", "Juliet Stevenson", userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if err := st.SettleTagWriteOwed(ctx, bres.FilePID, []string{"narrator"}); err != nil {
		t.Fatal(err)
	}
	book.content, book.preserveLocks = "b1", true
	putBook(t, st, lib.ID, book)
	owes("a book read without its narrator", bres.FilePID, "narrator")
}

// TestASongsOwnLabelIsNotOwedTheAlbums: a song somebody gave a label of its own is asked for nothing of
// what its album is given, whether by an edit, a merge or a pass, and its copy is not either.
func TestASongsOwnLabelIsNotOwedTheAlbums(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	onDisk := func(name string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Error(err)
		}
		return path
	}
	build := func(t *testing.T) (*Store, *model.Library, *model.ScanItemResult, *model.ScanItemResult, model.PID) {
		st, lib := entityFixture(t)
		put := func(n int) *model.ScanItemResult {
			song := moonTrack(n, 0, labelled("Harvest"))
			song.path = onDisk(strconv.Itoa(n) + ".flac")
			return putTrack(t, st, lib.ID, song)
		}
		rest := put(1)
		put(2)
		own := put(3)
		song := moonTrack(3, 0, labelled("Harvest"))
		song.path, song.content = onDisk("3 copy.flac"), "moon-3-copy"
		putTrack(t, st, lib.ID, song)
		copied := model.PID(scalarStr(t, st, "SELECT f.pid FROM file f JOIN item_file jf ON jf.file_id = f.id WHERE jf.role = 'alternate'"))
		if n := scalarInt(t, st, "SELECT COUNT(DISTINCT album_id) FROM track"); n != 1 {
			t.Fatalf("the songs are on %d albums, want the one", n)
		}
		if err := st.EditItemField(ctx, own.ItemPID, "label", "Capitol", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		for _, f := range []model.PID{own.FilePID, copied} {
			if got := owedOf(t, st, f); !slices.Equal(got, []string{"label"}) {
				t.Errorf("the song's edit owes %v, want its label", got)
			}
			if err := st.SettleTagWriteOwed(ctx, f, []string{"label"}); err != nil {
				t.Fatal(err)
			}
		}
		return st, lib, rest, own, copied
	}
	check := func(t *testing.T, st *Store, rest, own *model.ScanItemResult, copied model.PID) {
		t.Helper()
		if got := owedOf(t, st, rest.FilePID); !slices.Equal(got, []string{"album.label"}) {
			t.Errorf("another song's file owes %v, want the album's label", got)
		}
		for what, f := range map[string]model.PID{"song": own.FilePID, "copy": copied} {
			if got := owedOf(t, st, f); len(got) != 0 {
				t.Errorf("the %s owes %v, want nothing", what, got)
			}
		}
		assertVerifyClean(t, st)
	}
	t.Run("an edit", func(t *testing.T) {
		t.Parallel()
		st, lib, rest, own, copied := build(t)
		editEntity(t, st, model.MergeAlbum, moonAlbum(t, st), "label", "EMI", userAttr, model.LockOn.By(nil))
		check(t, st, rest, own, copied)
		// It is still its own once the file is read again, and no longer once it goes by another.
		again := func(rev int, label string) {
			song := moonTrack(3, rev, labelled(label))
			song.path = onDisk("3.flac")
			putTrack(t, st, lib.ID, song)
		}
		again(1, "Capitol")
		check(t, st, rest, own, copied)
		again(2, "Columbia")
		if got := owedOf(t, st, own.FilePID); !slices.Equal(got, []string{"album.label"}) {
			t.Errorf("the song retagged owes %v, want the album's label", got)
		}
	})
	t.Run("a merge", func(t *testing.T) {
		t.Parallel()
		st, lib, rest, own, copied := build(t)
		other := moonTrack(4, 0, nil)
		other.album, other.path = "Moon (Live)", "/lib/PF/Live/4.flac"
		putTrack(t, st, lib.ID, other)
		live := entityPIDByCol(t, st, "album", "title", "Moon (Live)")
		editEntity(t, st, model.MergeAlbum, live, "label", "EMI", userAttr, model.LockOn.By(nil))
		if _, err := st.MergeEntity(ctx, model.MergeAlbum, moonAlbum(t, st), live); err != nil {
			t.Fatal(err)
		}
		check(t, st, rest, own, copied)
	})
	t.Run("its own edit after", func(t *testing.T) {
		t.Parallel()
		st, _, rest, own, copied := build(t)
		label := func(label string) {
			t.Helper()
			if err := st.EditItemField(ctx, own.ItemPID, "label", label, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		}
		label("Harvest")
		editEntity(t, st, model.MergeAlbum, moonAlbum(t, st), "label", "EMI", userAttr, model.LockOn.By(nil))
		for what, f := range map[string]model.PID{"song": own.FilePID, "copy": copied} {
			if got := owedOf(t, st, f); !slices.Equal(got, []string{"album.label"}) {
				t.Errorf("the %s goes with the album and owes %v, want its label", what, got)
			}
		}
		label("Capitol")
		if got := owedOf(t, st, rest.FilePID); !slices.Equal(got, []string{"album.label"}) {
			t.Errorf("another song's file owes %v, want the album's label", got)
		}
		for what, f := range map[string]model.PID{"song": own.FilePID, "copy": copied} {
			if got := owedOf(t, st, f); !slices.Equal(got, []string{"label"}) {
				t.Errorf("the %s owes %v, want the song's label", what, got)
			}
		}
		assertVerifyClean(t, st)
		// One tag holds both, so the song's label in it leaves nothing of the album's to take off.
		if err := st.writeTx(ctx, func(tx *sql.Tx) error {
			ids, err := queryInt64sTx(ctx, tx, "SELECT id FROM file WHERE pid = ?", string(copied))
			if err != nil {
				return err
			}
			return noteOwedStripTx(ctx, tx, ids, "album.label", model.OwedStrip{Values: []string{"Harvest"}}, userAttr)
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.SettleTagWriteOwed(ctx, copied, []string{"label"}); err != nil {
			t.Fatal(err)
		}
		if got := owedOf(t, st, copied); len(got) != 0 {
			t.Errorf("the copy written owes %v, want nothing", got)
		}
	})
	t.Run("labelled song by song, then merged", func(t *testing.T) {
		t.Parallel()
		st, lib := entityFixture(t)
		var songs []*model.ScanItemResult
		for n := 1; n <= 2; n++ {
			songs = append(songs, putTrack(t, st, lib.ID, moonTrack(n, 0, labelled("Harvest"))))
		}
		for _, s := range songs {
			if err := st.EditItemField(ctx, s.ItemPID, "label", "Capitol", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			if err := st.SettleTagWriteOwed(ctx, s.FilePID, []string{"label"}); err != nil {
				t.Fatal(err)
			}
		}
		other := moonTrack(4, 0, nil)
		other.album, other.path = "Moon (Live)", "/lib/PF/Live/4.flac"
		putTrack(t, st, lib.ID, other)
		live := entityPIDByCol(t, st, "album", "title", "Moon (Live)")
		editEntity(t, st, model.MergeAlbum, live, "label", "EMI", userAttr, model.LockOn.By(nil))
		if _, err := st.MergeEntity(ctx, model.MergeAlbum, moonAlbum(t, st), live); err != nil {
			t.Fatal(err)
		}
		for i, s := range songs {
			if got := owedOf(t, st, s.FilePID); !slices.Equal(got, []string{"album.label"}) {
				t.Errorf("song %d owes %v, want the label the merge brought", i+1, got)
			}
		}
		assertVerifyClean(t, st)
	})
}

// TestAnOwedRowSaysWhatPayingItDoes: an album's label is taken back with its release, then given by hand,
// then left to the files again. The row of a file that holds the old one takes off, does both, and takes off.
func TestAnOwedRowSaysWhatPayingItDoes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	song := putTrack(t, st, lib.ID, moonTrack(1, 0, labelled("Harvest")))
	if _, err := st.wdb().ExecContext(ctx, "INSERT INTO file_release_value(file_id, field, value, release_mbid) SELECT id, 'album.label', 'Harvest', ? FROM file", alphaID); err != nil {
		t.Fatal(err)
	}
	want := func(step string, writes bool, strip []string, detail string) {
		t.Helper()
		rows, err := st.FileDiagnostics(ctx, model.DiagnosticFilter{FilePID: song.FilePID, Code: model.DiagTagWriteOwed})
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(rows, func(d model.FileDiagnostic) bool { return d.TagKey == "album.label" })
		if i < 0 {
			t.Errorf("%s: no row for the label among %+v", step, rows)
			return
		}
		if d := rows[i]; d.Writes != writes || !slices.Equal(d.Strip.Values, strip) || d.Strip.All || !strings.Contains(d.Detail, detail) {
			t.Errorf("%s: writes %v, takes off %+v, %q; want %v, %v and %q", step, d.Writes, d.Strip, d.Detail, writes, strip, detail)
		}
	}
	album := moonAlbum(t, st)
	editEntity(t, st, model.MergeAlbum, album, "mbid", betaID, userAttr, model.LockUnchanged.By(nil))
	want("its release taken back", false, []string{"Harvest"}, "the catalog gave up")
	editEntity(t, st, model.MergeAlbum, album, "label", "EMI", userAttr, model.LockUnchanged.By(nil))
	want("given another", true, []string{"Harvest"}, "was edited")
	editEntity(t, st, model.MergeAlbum, album, "label", "", userAttr, model.LockUnchanged.By(nil))
	want("left to the files", false, []string{"Harvest"}, "the catalog gave up")
	other := putTrack(t, st, lib.ID, moonTrack(2, 0, labelled("Columbia")))
	editEntity(t, st, model.MergeAlbum, album, "label", "EMI", userAttr, model.LockUnchanged.By(nil))
	song = other
	want("a file with nothing to give up", true, nil, "was edited")
	assertVerifyClean(t, st)
}
