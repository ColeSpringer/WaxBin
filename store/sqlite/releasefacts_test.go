package sqlite

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// What the release alphaID says of the album Moon, and as the album holds it.
var moonFacts = model.AlbumFacts{MBID: alphaID, Matched: true, Labels: []string{"Harvest", "EMI"}, CatalogNumbers: []string{"SHVL 804"},
	Barcode: "077774600125", Country: "GB", Media: "CD"}

const moonHas = "Harvest; EMI|SHVL 804|077774600125|GB|CD"

func applyFacts(t *testing.T, st *Store, album model.PID, facts model.AlbumFacts) {
	t.Helper()
	facts.AlbumID, facts.PID = entityIDByCol(t, st, "album", "pid", string(album)), album
	if err := st.ApplyAlbumFacts(context.Background(), facts); err != nil {
		t.Fatal(err)
	}
}

func editionOf(t *testing.T, st *Store, album model.PID) string {
	t.Helper()
	return scalarStr(t, st, `SELECT COALESCE(label,'')||'|'||COALESCE(catalog_number,'')||'|'||COALESCE(barcode,'')||'|'||COALESCE(country,'')||'|'||COALESCE(media,'')
		FROM album WHERE pid = ?`, string(album))
}

func factsMarkers(t *testing.T, st *Store) int {
	t.Helper()
	return scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type = 'release_facts'")
}

// writeOwed does what the pass's tag write does to the album files it owes, the bytes aside: the
// catalog takes what each file states from then on, and the file is settled.
func writeOwed(t *testing.T, st *Store) int {
	t.Helper()
	ctx := context.Background()
	rows, err := st.EnrichedAlbumFiles(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		f, err := st.FileByPID(ctx, r.FilePID)
		if err != nil {
			t.Fatal(err)
		}
		has := statedEdition(t, st, r.FilePID)
		in := map[string]*string{"label": &has.Label, "barcode": &has.Barcode, "catalog_number": &has.CatalogNumber, "country": &has.Country}
		settled := settledBy(r.Values)
		for i, v := range r.Values {
			if *in[v.Field] == v.Value {
				settled[i].Release = ""
			}
			*in[v.Field] = v.Value
		}
		states(t, st, f, has)
		if err := st.SettleEnrichmentWrite(ctx, r.FilePID, 0, r.AlbumMBIDAt, r.ReleaseGroupMBIDAt, settled...); err != nil {
			t.Fatal(err)
		}
	}
	return len(rows)
}

// settledBy is what a write that puts all of an album's values in a file settles.
func settledBy(values []model.EnrichedValue) []model.SettledValue {
	out := make([]model.SettledValue, len(values))
	for i, v := range values {
		out[i] = model.SettledValue{Key: model.AlbumValueOwed(v.Field), Value: v.Value, Release: v.Release}
	}
	return out
}

func statedEdition(t *testing.T, st *Store, file model.PID) model.FileEdition {
	t.Helper()
	var ed model.FileEdition
	if err := st.rdb().QueryRow(`SELECT t.label, t.catalog_number, t.barcode, t.country FROM track t JOIN item_file jf ON jf.item_id = t.item_id
		JOIN file f ON f.id = jf.file_id WHERE f.pid = ?`, string(file)).Scan(&ed.Label, &ed.CatalogNumber, &ed.Barcode, &ed.Country); err != nil {
		t.Fatal(err)
	}
	return ed
}

// states has a write leave a file stating an edition.
func states(t *testing.T, st *Store, f *model.File, ed model.FileEdition) {
	t.Helper()
	if _, err := st.UpdateFileStateIfUnchanged(context.Background(), model.FileStateUpdate{FilePID: f.PID, ExpectedSize: f.Size, ExpectedMTimeNS: f.MTimeNS,
		NewSize: f.Size, NewMTimeNS: f.MTimeNS + 1, NewContentHash: f.ContentHash + "w", Edition: &ed}); err != nil {
		t.Fatal(err)
	}
}

// stripsOf is what each value of its album's a file is to give up.
func stripsOf(t *testing.T, st *Store, file model.PID) string {
	t.Helper()
	return strings.ReplaceAll(scalarStr(t, st, `SELECT COALESCE(GROUP_CONCAT(substr(d.tag_key, 7) || '=' || d.strip, ' ' ORDER BY d.tag_key), '') FROM file_diagnostic d JOIN file f ON f.id = d.file_id
		WHERE f.pid = ? AND d.code = 'tag_write_owed' AND d.strip <> '' AND d.tag_key <> 'album.mbid'`, string(file)), "\n", "/")
}

const moonStrips = "barcode=077774600125 catalog_number=SHVL 804 country=GB label=Harvest/EMI"

// foundMoon is an album of two songs the pass knows the release and the facts of.
func foundMoon(t *testing.T, st *Store, lib *model.Library) (album model.PID, one, two *model.ScanItemResult) {
	t.Helper()
	one, two = putTrack(t, st, lib.ID, moonTrack(1, 0, nil)), putTrack(t, st, lib.ID, moonTrack(2, 0, nil))
	album = moonAlbum(t, st)
	findAlbum(t, st, album, alphaID)
	applyFacts(t, st, album, moonFacts)
	if got := editionOf(t, st, album); got != moonHas {
		t.Fatalf("the album has %q, want %q", got, moonHas)
	}
	return album, one, two
}

// TestWhatAReleaseSaidGoesWithItsID: an album given another release id, or none, loses what the
// pass found by the one it had, in the catalog whatever the files say of it by then.
func TestWhatAReleaseSaidGoesWithItsID(t *testing.T) {
	t.Parallel()
	edit := func(lock model.LockChange, edits map[string]string) func(*testing.T, *Store, *model.Library, model.PID) {
		return func(t *testing.T, st *Store, _ *model.Library, album model.PID) {
			t.Helper()
			if _, err := st.EditEntityFields(context.Background(), model.MergeAlbum, album, edits, userAttr, lock.By(nil), model.ForceAll); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		name string
		does func(*testing.T, *Store, *model.Library, model.PID)
		want string
		owed string // by a file the pass wrote
	}{
		{"another id", edit(model.LockUnchanged, map[string]string{"mbid": betaID}), "||||", moonStrips},
		{"another id, locked", edit(model.LockOn, map[string]string{"mbid": betaID}), "||||", moonStrips},
		{"cleared", edit(model.LockOff, map[string]string{"mbid": ""}), "||||", moonStrips},
		{"cleared, locked", edit(model.LockOn, map[string]string{"mbid": ""}), "||||", moonStrips},
		{"a form saved whole", edit(model.LockUnchanged, map[string]string{"mbid": betaID, "label": "Harvest; EMI", "country": "GB", "media": "CD"}), "||||", moonStrips},
		{"a value given beside it", edit(model.LockUnchanged, map[string]string{"mbid": betaID, "label": "Capitol"}), "Capitol||||", moonStrips},
		{"a value cleared beside it", edit(model.LockUnchanged, map[string]string{"mbid": betaID, "label": ""}), "||||", moonStrips},
		{"a value somebody locked", func(t *testing.T, st *Store, lib *model.Library, album model.PID) {
			if err := st.LockEntityFields(context.Background(), model.MergeAlbum, album, userAttr, "label"); err != nil {
				t.Fatal(err)
			}
			edit(model.LockUnchanged, map[string]string{"mbid": betaID})(t, st, lib, album)
		}, "Harvest; EMI||||", "barcode=077774600125 catalog_number=SHVL 804 country=GB"},
		{"the files come to name another release", func(t *testing.T, st *Store, lib *model.Library, album model.PID) {
			for n := range 2 {
				was := statedEdition(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM file WHERE essence_hash = ?", moonTrack(n+1, 0, nil).essence)))
				putTrack(t, st, lib.ID, moonTrack(n+1, 1, func(s *trackSpec) {
					s.mbRelease, s.label, s.catNo, s.barcode, s.country = betaID, was.Label, was.CatalogNumber, was.Barcode, was.Country
				}))
			}
		}, "||||", moonStrips},
		{"merged into an album of another release", func(t *testing.T, st *Store, lib *model.Library, album model.PID) {
			putTrack(t, st, lib.ID, xTrack("Pink Floyd", "Other", "9"))
			other := entityPIDByCol(t, st, "album", "title", "Other")
			findAlbum(t, st, other, betaID)
			if _, err := st.MergeEntity(context.Background(), model.MergeAlbum, other, album); err != nil {
				t.Fatal(err)
			}
		}, "||||", moonStrips},
		{"an album a person gave another release merged into it", func(t *testing.T, st *Store, lib *model.Library, album model.PID) {
			putTrack(t, st, lib.ID, xTrack("Pink Floyd", "Other", "9"))
			other := entityPIDByCol(t, st, "album", "title", "Other")
			editEntity(t, st, model.MergeAlbum, other, "mbid", betaID, userAttr, model.LockUnchanged.By(nil))
			if _, err := st.MergeEntity(context.Background(), model.MergeAlbum, album, other); err != nil {
				t.Fatal(err)
			}
		}, "||||", moonStrips},
	} {
		for _, written := range []bool{false, true} {
			t.Run(c.name+map[bool]string{true: ", written"}[written], func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				album, one, _ := foundMoon(t, st, lib)
				if written && writeOwed(t, st) != 2 {
					t.Fatal("the pass did not owe both files")
				}
				c.does(t, st, lib, album)
				if p := scalarStr(t, st, "SELECT al.pid FROM track t JOIN album al ON al.id = t.album_id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?", string(one.ItemPID)); p != string(album) {
					album = model.PID(p)
				}
				if got := editionOf(t, st, album); got != c.want {
					t.Errorf("the album has %q, want %q", got, c.want)
				}
				if n := factsMarkers(t, st); n != 0 {
					t.Errorf("%d lookups of a release are recorded, want the album asked about again", n)
				}
				want := ""
				if written {
					want = c.owed
				}
				if got := stripsOf(t, st, one.FilePID); got != want {
					t.Errorf("the file is to give up %q, want %q", got, want)
				}
				assertVerifyClean(t, st)
				// The values stay gone through another read of the files, which say them still.
				if written {
					is := statedEdition(t, st, one.FilePID)
					spec := moonTrack(1, 9, func(s *trackSpec) {
						s.label, s.catNo, s.barcode, s.country = is.Label, is.CatalogNumber, is.Barcode, is.Country
						s.mbRelease = scalarStr(t, st, "SELECT release_mbid FROM file WHERE pid = ?", string(one.FilePID))
					})
					putTrack(t, st, lib.ID, spec)
					if got := editionOf(t, st, album); got != c.want {
						t.Errorf("the album has %q after a read, want %q", got, c.want)
					}
					assertVerifyClean(t, st)
				}
			})
		}
	}
}

// TestAFileKeepsAValueOfItsOwn: a file gives up what the pass wrote in it and nothing else, and
// owes nothing once it holds none of that.
func TestAFileKeepsAValueOfItsOwn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	album, one, two := foundMoon(t, st, lib)
	putTrack(t, st, lib.ID, moonTrack(3, 0, nil))
	writeOwed(t, st)
	// Another program puts a barcode of its own in the first file, and a label beside the pass's.
	putTrack(t, st, lib.ID, moonTrack(1, 1, func(s *trackSpec) {
		s.label, s.catNo, s.barcode, s.country = "Harvest; EMI; Capitol", "SHVL 804", "036000291452", "GB"
	}))
	editEntity(t, st, model.MergeAlbum, album, "mbid", betaID, userAttr, model.LockUnchanged.By(nil))
	if got, want := stripsOf(t, st, one.FilePID), "catalog_number=SHVL 804 country=GB label=Harvest/EMI"; got != want {
		t.Errorf("the first file is to give up %q, want %q", got, want)
	}
	if got := editionOf(t, st, album); got != "Capitol||036000291452||" {
		t.Errorf("the album has %q, want what the first file says of its own", got)
	}
	strips, err := st.OwedStrips(ctx, model.AlbumValueOwed("label"), []model.PID{one.FilePID, two.FilePID})
	if err != nil || len(strips) != 2 || !slices.Equal(strips[two.FilePID].Values, []string{"Harvest", "EMI"}) {
		t.Errorf("the labels owed are %v (err %v)", strips, err)
	}
	// One file is corrected in another program, and the other by the release it is of now, which
	// has a label and a number in common with the one it was taken for.
	putTrack(t, st, lib.ID, moonTrack(1, 2, func(s *trackSpec) { s.label = "Capitol" }))
	if got := stripsOf(t, st, one.FilePID); got != "" {
		t.Errorf("the corrected file is to give up %q still", got)
	}
	putTrack(t, st, lib.ID, moonTrack(1, 3, nil))
	applyFacts(t, st, album, model.AlbumFacts{MBID: betaID, Matched: true, Labels: []string{"Harvest", "EMI"}, CatalogNumbers: []string{"SHVL 804"}, Barcode: "036000291452"})
	if got := editionOf(t, st, album); got != "Harvest; EMI|SHVL 804|036000291452||" {
		t.Errorf("the album has %q, want its own release's", got)
	}
	if got, want := stripsOf(t, st, two.FilePID), "barcode=077774600125 country=GB"; got != want {
		t.Errorf("the second file is to give up %q, want %q", got, want)
	}
	assertVerifyClean(t, st)
	// Another program gives the second file a barcode that is not the one most have.
	for _, n := range []int{1, 4} {
		putTrack(t, st, lib.ID, moonTrack(n, 4, func(s *trackSpec) { s.barcode = "036000291452" }))
	}
	is := statedEdition(t, st, two.FilePID)
	putTrack(t, st, lib.ID, moonTrack(2, 1, func(s *trackSpec) {
		s.label, s.catNo, s.barcode, s.country = is.Label, is.CatalogNumber, "724385522925", is.Country
	}))
	if got, want := stripsOf(t, st, two.FilePID), "country=GB"; got != want {
		t.Errorf("the second file is to give up %q with a barcode of its own, want %q", got, want)
	}
	two = putTrack(t, st, lib.ID, moonTrack(3, 1, func(s *trackSpec) {
		s.label, s.catNo, s.barcode, s.country = is.Label, is.CatalogNumber, is.Barcode, is.Country
	}))
	if got, want := stripsOf(t, st, two.FilePID), "barcode=077774600125 country=GB"; got != want {
		t.Errorf("the third file is to give up %q, want %q", got, want)
	}
	// An edit that gives the album what the file says is the last word on it.
	editEntity(t, st, model.MergeAlbum, album, "country", "GB", userAttr, model.LockUnchanged.By(nil))
	if got, want := stripsOf(t, st, two.FilePID), "barcode=077774600125"; got != want {
		t.Errorf("the third file is to give up %q once a person says GB, want %q", got, want)
	}
	// One that gives it another is owed beside the strip, and paying that leaves nothing.
	editEntity(t, st, model.MergeAlbum, album, "barcode", "724385522925", userAttr, model.LockOn.By(nil))
	if got := owedOf(t, st, two.FilePID); !slices.Contains(got, "album.barcode") {
		t.Errorf("the third file owes %v, want the barcode a person gave", got)
	}
	if err := st.SettleTagWriteOwed(ctx, two.FilePID, []string{"album.barcode"}); err != nil {
		t.Fatal(err)
	}
	if got := stripsOf(t, st, two.FilePID); got != "" {
		t.Errorf("the third file is to give up %q once the barcode is written", got)
	}
}

// TestARetaggedAlbumJoinsItsReleaseAndItsFacts: the songs of an album are corrected in Picard to a
// release the catalog has a song and the facts of already. The album is that release now, with what
// was found by its id and nothing found by the other.
func TestARetaggedAlbumJoinsItsReleaseAndItsFacts(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	on := func(id string) func(*trackSpec) { return func(s *trackSpec) { s.mbRelease = id } }
	there := putTrack(t, st, lib.ID, moonTrack(9, 0, on(betaID)))
	second := moonFacts
	second.MBID, second.Labels, second.Barcode = betaID, []string{"Capitol"}, "724385522925"
	applyFacts(t, st, albumPIDByItem(t, st, there.ItemPID), second)
	var one *model.ScanItemResult
	for n := 1; n <= 3; n++ {
		one = putTrack(t, st, lib.ID, moonTrack(n, 0, on(alphaID)))
	}
	applyFacts(t, st, albumPIDByItem(t, st, one.ItemPID), moonFacts)
	writeOwed(t, st)
	for n := 1; n <= 3; n++ {
		putTrack(t, st, lib.ID, moonTrack(n, 1, func(s *trackSpec) { s.mbRelease, s.label, s.barcode = betaID, "Capitol", "724385522925" }))
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("%d albums, want one", n)
	}
	if got, want := editionOf(t, st, albumPIDByItem(t, st, one.ItemPID)), "Capitol|SHVL 804|724385522925|GB|CD"; got != want {
		t.Errorf("the album has %q, want %q", got, want)
	}
	for _, f := range []model.PID{one.FilePID, there.FilePID} {
		if got := stripsOf(t, st, f); got != "" {
			t.Errorf("a file is to give up %q, which the album has", got)
		}
	}
	assertVerifyClean(t, st)
}

// TestATagThePassDidNotWriteStays: another program tagged the files by the same release before a tag
// write did, so what they say is that program's.
func TestATagThePassDidNotWriteStays(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	album, one, _ := foundMoon(t, st, lib)
	putTrack(t, st, lib.ID, moonTrack(1, 1, func(s *trackSpec) { s.barcode = "077774600125" }))
	editEntity(t, st, model.MergeAlbum, album, "mbid", betaID, userAttr, model.LockUnchanged.By(nil))
	if got := stripsOf(t, st, one.FilePID); got != "" {
		t.Errorf("the file is to give up %q, which the pass never wrote", got)
	}
	if got := editionOf(t, st, album); got != "||077774600125||" {
		t.Errorf("the album has %q, want what its file says", got)
	}
}

// TestASongLeavesItsReleasesFactsBehind: a song edited or detached onto another album takes there
// none of what the pass wrote in its file, and has it again once it is put back.
func TestASongLeavesItsReleasesFactsBehind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	album, one, _ := foundMoon(t, st, lib)
	writeOwed(t, st)
	put := func(title string) {
		t.Helper()
		if err := st.EditItemField(ctx, one.ItemPID, "album", title, userAttr, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
			t.Fatal(err)
		}
		assertVerifyClean(t, st)
	}
	put("Elsewhere")
	if got := editionOf(t, st, entityPIDByCol(t, st, "album", "title", "Elsewhere")); got != "||||" {
		t.Errorf("the other album has %q, want nothing of the release the song left", got)
	}
	if got := stripsOf(t, st, one.FilePID); got != moonStrips {
		t.Errorf("the song's file is to give up %q, want %q", got, moonStrips)
	}
	if got := editionOf(t, st, album); got != moonHas {
		t.Errorf("the album it left has %q, want %q", got, moonHas)
	}
	put("Moon")
	if got := stripsOf(t, st, one.FilePID); got != "" {
		t.Errorf("the song's file is to give up %q once it is back", got)
	}
}

// TestAPaidStripOwesNoValueNobodyGave: the song comes to an album whose label is locked at what its
// files say, which is no edit of it.
func TestAPaidStripOwesNoValueNobodyGave(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	_, one, _ := foundMoon(t, st, lib)
	writeOwed(t, st)
	other := moonTrack(3, 0, labelled("Capitol"))
	other.album = "Elsewhere"
	putTrack(t, st, lib.ID, other)
	if err := st.LockEntityFields(ctx, model.MergeAlbum, entityPIDByCol(t, st, "album", "title", "Elsewhere"), userAttr, "label"); err != nil {
		t.Fatal(err)
	}
	if err := st.EditItemField(ctx, one.ItemPID, "album", "Elsewhere", userAttr, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
		t.Fatal(err)
	}
	if got := stripsOf(t, st, one.FilePID); got != moonStrips {
		t.Fatalf("the song's file is to give up %q, want %q", got, moonStrips)
	}
	if err := st.SettleOwedStrips(ctx, one.FilePID, albumValueKeys); err != nil {
		t.Fatal(err)
	}
	if got := owedOf(t, st, one.FilePID); !slices.Equal(got, []string{"album"}) {
		t.Errorf("the file owes %v once it gave them up, want the album title it was given alone", got)
	}
}

// TestAMovedAlbumsFilesGiveUpNothing: its folder renamed, the album is made anew for the first song
// read there and takes it back with the last.
func TestAMovedAlbumsFilesGiveUpNothing(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	album, one, two := foundMoon(t, st, lib)
	writeOwed(t, st)
	for n := range 2 {
		putTrack(t, st, lib.ID, moonTrack(n+1, 0, func(s *trackSpec) {
			s.path = strings.Replace(s.path, "/Moon/", "/Moon (1973)/", 1)
			s.label, s.catNo, s.barcode, s.country = "Harvest; EMI", "SHVL 804", "077774600125", "GB"
		}))
	}
	if got := editionOf(t, st, album); got != moonHas {
		t.Errorf("the album has %q after the move, want %q", got, moonHas)
	}
	for _, f := range []model.PID{one.FilePID, two.FilePID} {
		if got := stripsOf(t, st, f); got != "" {
			t.Errorf("a moved file is to give up %q", got)
		}
	}
	assertVerifyClean(t, st)
}

// TestAGuessIsWrittenOnceConfirmed: what the edition tier's guess brought an album stays out of its
// files until somebody says the guess is right.
func TestAGuessIsWrittenOnceConfirmed(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, moonTrack(1, 0, nil))
	album := moonAlbum(t, st)
	if err := st.ApplyAlbumReleaseMatch(context.Background(), model.AlbumReleaseMatch{AlbumID: entityIDByCol(t, st, "album", "pid", string(album)), PID: album,
		Matched: true, MBID: alphaID, Provider: model.EnrichProviderMBEdition}); err != nil {
		t.Fatal(err)
	}
	applyFacts(t, st, album, moonFacts)
	if got := curationOf(t, st, model.MergeAlbum, album, "label"); got != "Harvest; EMI by enrichment/musicbrainz:edition" {
		t.Fatalf("the label is %s", got)
	}
	if n := writeOwed(t, st); n != 0 {
		t.Fatalf("%d files are owed what a guess brought", n)
	}
	editEntity(t, st, model.MergeAlbum, album, "mbid", alphaID, userAttr, model.LockOn.By(nil))
	for _, field := range []string{"label", "media"} {
		if got := curationOf(t, st, model.MergeAlbum, album, field); !strings.HasSuffix(got, " by enrichment/musicbrainz") {
			t.Errorf("the %s is %s, want MusicBrainz's", field, got)
		}
	}
	for _, want := range []int{1, 0} {
		if n := writeOwed(t, st); n != want {
			t.Errorf("%d files are owed what the confirmed release says, want %d", n, want)
		}
	}
	assertVerifyClean(t, st)
	// Corrected after all, it takes along what it brought.
	editEntity(t, st, model.MergeAlbum, album, "mbid", betaID, userAttr, model.LockOn.By(nil))
	if got := editionOf(t, st, album); got != "||||" {
		t.Errorf("the album has %q under another id", got)
	}
}

// TestATagWriteFillsAFileAndTakesNothingFromIt: a song that comes to the album later with a label of
// its own is owed the rest, and one whose file is replaced by an encode without tags is owed all of
// it again.
func TestATagWriteFillsAFileAndTakesNothingFromIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	album, one, _ := foundMoon(t, st, lib)
	writeOwed(t, st)
	owed := func() map[model.PID]string {
		t.Helper()
		rows, err := st.EnrichedAlbumFiles(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		out := map[model.PID]string{}
		for _, r := range rows {
			for _, v := range r.Values {
				out[r.FilePID] += v.Field + " "
			}
		}
		return out
	}
	three := putTrack(t, st, lib.ID, moonTrack(3, 0, labelled("Capitol")))
	if got := owed(); len(got) != 1 || got[three.FilePID] != "barcode catalog_number country " {
		t.Errorf("the files are owed %v, want the new song's all but a label", got)
	}
	writeOwed(t, st)
	if got := owed(); len(got) != 0 {
		t.Errorf("the files are owed %v after the write", got)
	}
	putTrack(t, st, lib.ID, moonTrack(1, 1, nil))
	if got := owed(); len(got) != 1 || got[one.FilePID] != "barcode catalog_number country label " {
		t.Errorf("the files are owed %v, want everything of the one that lost it", got)
	}
	writeOwed(t, st)
	if got := editionOf(t, st, album); got != moonHas || len(owed()) != 0 {
		t.Errorf("the album has %q and its files are owed %v", got, owed())
	}
	assertVerifyClean(t, st)
}

// TestAMergedAlbumBringsItsReleasesFacts: two rows of one release settle on what it says, and the
// files that lack a value take it with the next tag write.
func TestAMergedAlbumBringsItsReleasesFacts(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	album, _, _ := foundMoon(t, st, lib)
	putTrack(t, st, lib.ID, xTrack("Pink Floyd", "Other", "9"))
	other := entityPIDByCol(t, st, "album", "title", "Other")
	writeOwed(t, st)
	if _, err := st.MergeEntity(context.Background(), model.MergeAlbum, other, album); err != nil {
		t.Fatal(err)
	}
	if got := editionOf(t, st, other); got != moonHas {
		t.Errorf("the album has %q, want what the id it took brings", got)
	}
	if n := writeOwed(t, st); n == 0 {
		t.Error("the song that was there is owed nothing")
	}
	assertVerifyClean(t, st)
}

// TestFactsOfAnIDTheAlbumNoLongerHasAreRefused: a person corrects the id while the pass is asking.
func TestFactsOfAnIDTheAlbumNoLongerHasAreRefused(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, moonTrack(1, 0, nil))
	editEntity(t, st, model.MergeAlbum, moonAlbum(t, st), "mbid", betaID, userAttr, model.LockOn.By(nil))
	applyFacts(t, st, moonAlbum(t, st), moonFacts)
	if got := editionOf(t, st, moonAlbum(t, st)); got != "||||" || factsMarkers(t, st) != 0 {
		t.Errorf("the album has %q and %d lookups recorded, want neither", got, factsMarkers(t, st))
	}
}

// TestAValueNothingGivesIsAskedForAgain: the only file that stated the barcode loses it.
func TestAValueNothingGivesIsAskedForAgain(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, moonTrack(1, 0, func(s *trackSpec) { s.mbRelease, s.barcode = alphaID, "036000291452" }))
	applyFacts(t, st, moonAlbum(t, st), moonFacts)
	putTrack(t, st, lib.ID, moonTrack(1, 1, func(s *trackSpec) { s.mbRelease = alphaID }))
	if n := factsMarkers(t, st); n != 0 {
		t.Errorf("%d lookups are recorded with the barcode gone, want none", n)
	}
	applyFacts(t, st, moonAlbum(t, st), moonFacts)
	if got := editionOf(t, st, moonAlbum(t, st)); got != moonHas {
		t.Errorf("the album has %q, want %q", got, moonHas)
	}
}

// TestALockedAlbumLosesTheFactsOfAnIDItLoses: its files name a release of their own, so what it has
// is no file's to say.
func TestALockedAlbumLosesTheFactsOfAnIDItLoses(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, moonTrack(1, 0, func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup = gammaID, gammaID }))
	album, group := moonAlbum(t, st), moonGroup(t, st)
	editEntity(t, st, model.MergeAlbum, album, "mbid", alphaID, userAttr, model.LockOn.By(nil))
	editEntity(t, st, model.MergeReleaseGroup, group, "mbid", alphaID, userAttr, model.LockOn.By(nil))
	applyFacts(t, st, album, moonFacts)
	findDate(t, st, alphaID, "1973-03-01")
	if got := editionOf(t, st, album) + "|" + originalDate(t, st); got != moonHas+"|1973-03-01" {
		t.Fatalf("the album and its group have %q", got)
	}
	editEntity(t, st, model.MergeAlbum, album, "mbid", betaID, userAttr, model.LockOn.By(nil))
	editEntity(t, st, model.MergeReleaseGroup, group, "mbid", betaID, userAttr, model.LockOn.By(nil))
	if got := editionOf(t, st, album) + "|" + originalDate(t, st); got != "|||||" {
		t.Errorf("the album and its group have %q once they are of another release, want nothing", got)
	}
	assertVerifyClean(t, st)
}

// TestARetagToAnotherReleaseTakesTheFetchedCover: a release corrected in Picard and read again. The
// covers fetched by the ids the album and its group had go, and one a person set stays.
func TestARetagToAnotherReleaseTakesTheFetchedCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		was    string // the ids the files name before
		set    bool   // a person set the covers
		beside bool   // the songs of the release they come to are there
		want   int
	}{
		{"fetched", alphaID, false, false, 0},
		{"fetched, into the album of the release", alphaID, false, true, 0},
		{"set by a person", alphaID, true, false, 2},
		{"fetched before the files named a release", "", false, false, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			as := func(id string) func(*trackSpec) {
				return func(s *trackSpec) { s.mbRelease, s.mbReleaseGroup = id, id }
			}
			putTrack(t, st, lib.ID, moonTrack(1, 0, as(c.was)))
			album, group := moonAlbum(t, st), moonGroup(t, st)
			cover := testPNG(t, 4, 4)
			cover.Attribution = model.Attribution{Source: model.SourceEnrichment, Provider: "coverartarchive"}
			if c.set {
				for et, pid := range map[model.ArtEntity]model.PID{model.ArtAlbum: album, model.ArtReleaseGroup: group} {
					if _, err := st.SetEntityArt(ctx, et, pid, model.ArtRoleFront, cover.Data, "", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				if err := st.ApplyAlbumArtBackfill(ctx, model.AlbumArtBackfill{AlbumID: entityIDByCol(t, st, "album", "pid", string(album)), PID: album,
					Front: model.ArtHalf{Asked: true, Provider: "coverartarchive"}, Art: cover}); err != nil {
					t.Fatal(err)
				}
				if err := st.ApplyReleaseGroupArtBackfill(ctx, model.ReleaseGroupArtBackfill{ReleaseGroupID: entityIDByCol(t, st, "release_group", "pid", string(group)), PID: group,
					Front: model.ArtHalf{Asked: true, Provider: "coverartarchive"}, Art: cover}); err != nil {
					t.Fatal(err)
				}
			}
			if c.beside {
				there := putTrack(t, st, lib.ID, moonTrack(7, 0, as(betaID)))
				to := albumPIDByItem(t, st, there.ItemPID)
				editEntity(t, st, model.MergeAlbum, to, "sort", "Moon, The", userAttr, model.LockOn.By(nil))
				editEntity(t, st, model.MergeReleaseGroup, model.PID(scalarStr(t, st, "SELECT rg.pid FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.pid = ?", string(to))),
					"sort", "Moon, The", userAttr, model.LockOn.By(nil))
			}
			putTrack(t, st, lib.ID, moonTrack(1, 1, as(betaID)))
			if got := scalarInt(t, st, "SELECT COUNT(*) FROM art_map WHERE entity_type IN ('album', 'release_group')"); got != c.want {
				t.Errorf("%d covers are left, want %d", got, c.want)
			}
			if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type IN ('album_front', 'group_front')"); n != 0 {
				t.Errorf("%d cover lookups are recorded, want them asked again", n)
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestABooksReleaseFactsGoWithItsID: an audiobook's wrong release id corrected, by an edit or in its
// file, takes along the ASIN, ISBN and publisher found by it.
func TestABooksReleaseFactsGoWithItsID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	spec := bookSpec{path: "/lib/hobbit.m4b", essence: "hobbit", content: "0", title: "The Hobbit", author: "J.R.R. Tolkien", mbid: alphaID, preserveLocks: true}
	const all = "B002V0QUOC|9780261102217|HarperCollins"
	for _, c := range []struct {
		name  string
		does  func(t *testing.T, st *Store, lib *model.Library, item model.PID, file bookSpec)
		want  string
		again string // once a scan reads the file again
		owed  string
	}{
		{"an edit", func(t *testing.T, st *Store, _ *model.Library, item model.PID, _ bookSpec) {
			if err := st.EditItemField(ctx, item, "mbid", betaID, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		}, "||", "||", "asin isbn publisher"},
		{"cleared", func(t *testing.T, st *Store, _ *model.Library, item model.PID, _ bookSpec) {
			if err := st.EditItemField(ctx, item, "mbid", "", userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		}, "||", "||", "asin isbn publisher"},
		{"a publisher given beside it", func(t *testing.T, st *Store, _ *model.Library, item model.PID, _ bookSpec) {
			if err := st.EditItemFields(ctx, item, map[string]string{"mbid": betaID, "publisher": "HarperCollins"}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		}, "||HarperCollins", "||HarperCollins", "asin isbn"},
		{"corrected in the file", func(t *testing.T, st *Store, lib *model.Library, _ model.PID, file bookSpec) {
			file.mbid, file.content = betaID, "9"
			putBook(t, st, lib.ID, file)
		}, "||", "||", "asin isbn publisher"},
		{"retagged whole as a release of the same publisher", func(t *testing.T, st *Store, lib *model.Library, _ model.PID, file bookSpec) {
			file.mbid, file.asin, file.isbn, file.publisher, file.content = betaID, "B003XXXXXX", "9780008108281", "HarperCollins", "9"
			putBook(t, st, lib.ID, file)
		}, "B003XXXXXX|9780008108281|HarperCollins", "", ""},
		{"tagged as a release that says the same", func(t *testing.T, st *Store, lib *model.Library, _ model.PID, file bookSpec) {
			if file.content == "0" { // nothing was written in it
				file.mbid, file.asin, file.isbn, file.publisher, file.content = betaID, "B002V0QUOC", "9780261102217", "HarperCollins", "9"
				putBook(t, st, lib.ID, file)
			}
		}, all, "", ""},
		{"another field", func(t *testing.T, st *Store, _ *model.Library, item model.PID, _ bookSpec) {
			if err := st.EditItemField(ctx, item, "narrator", "Andy Serkis", userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		}, all, all, ""},
	} {
		for _, written := range []bool{false, true} {
			t.Run(c.name+map[bool]string{true: ", written"}[written], func(t *testing.T) {
				t.Parallel()
				st, lib := entityFixture(t)
				spec := spec
				res := putBook(t, st, lib.ID, spec)
				if err := st.ApplyBookEnrichment(ctx, model.BookEnrichment{BookItemID: int64(scalarInt(t, st, "SELECT item_id FROM book")), PID: res.ItemPID, Matched: true,
					MBID: alphaID, ASIN: "B002V0QUOC", ISBN: "9780261102217", Publisher: "HarperCollins"}); err != nil {
					t.Fatal(err)
				}
				has := func() string { return scalarStr(t, st, "SELECT asin||'|'||isbn||'|'||publisher FROM book") }
				if got := has(); got != all {
					t.Fatalf("the book has %q", got)
				}
				if written {
					if err := st.SettleEnrichmentWrite(ctx, res.FilePID, nowNS(), 0, 0, model.SettledValue{Key: "asin", Value: "B002V0QUOC", Release: alphaID},
						model.SettledValue{Key: "isbn", Value: "9780261102217", Release: alphaID}, model.SettledValue{Key: "publisher", Value: "HarperCollins", Release: alphaID}); err != nil {
						t.Fatal(err)
					}
					spec.asin, spec.isbn, spec.publisher, spec.content = "B002V0QUOC", "9780261102217", "HarperCollins", "1"
					putBook(t, st, lib.ID, spec)
				}
				c.does(t, st, lib, res.ItemPID, spec)
				if got := has(); got != c.want {
					t.Errorf("the book has %q, want %q", got, c.want)
				}
				if got := scalarStr(t, st, "SELECT COALESCE(GROUP_CONCAT(tag_key, ' ' ORDER BY tag_key), '') FROM file_diagnostic WHERE strip <> ''"); got != map[bool]string{true: c.owed}[written] {
					t.Errorf("the file is to give up %q, want %q of a file written %v", got, c.owed, written)
				}
				if c.again == "" {
					return
				}
				spec.content = "2"
				if c.name == "corrected in the file" {
					spec.mbid = betaID
				}
				putBook(t, st, lib.ID, spec)
				if got := has(); got != c.again {
					t.Errorf("the book has %q after a read of its file, want %q", got, c.again)
				}
				assertVerifyClean(t, st)
				if written && strings.HasPrefix(c.owed, "asin") {
					// The release it is of now has the ASIN of the one it was taken for.
					if err := st.ApplyBookEnrichment(ctx, model.BookEnrichment{BookItemID: int64(scalarInt(t, st, "SELECT item_id FROM book")), PID: res.ItemPID, Matched: true,
						MBID: scalarStr(t, st, "SELECT COALESCE(mbid, '') FROM book"), ASIN: "B002V0QUOC"}); err != nil {
						t.Fatal(err)
					}
					if n := scalarInt(t, st, "SELECT COUNT(*) FROM file_diagnostic WHERE tag_key = 'asin' AND strip <> ''"); n != 0 {
						t.Error("the file is to give up the ASIN the book has again")
					}
				}
			})
		}
	}
}

// foundHobbit is an audiobook of one file with what the pass found by its release id written in it, and
// the file as it is then.
func foundHobbit(t *testing.T, st *Store, lib *model.Library) (*model.ScanItemResult, bookSpec) {
	t.Helper()
	ctx := context.Background()
	spec := bookSpec{path: "/lib/hobbit.m4b", essence: "hobbit", content: "0", title: "The Hobbit", author: "J.R.R. Tolkien", mbid: alphaID, preserveLocks: true}
	res := putBook(t, st, lib.ID, spec)
	if err := st.ApplyBookEnrichment(ctx, model.BookEnrichment{BookItemID: int64(scalarInt(t, st, "SELECT item_id FROM book")), PID: res.ItemPID, Matched: true,
		MBID: alphaID, ASIN: "B002V0QUOC", ISBN: "9780261102217", Publisher: "HarperCollins"}); err != nil {
		t.Fatal(err)
	}
	rows, err := st.EnrichmentWriteback(ctx, nil)
	if err != nil || len(rows) != 1 || rows[0].ReleaseMBID != alphaID || len(rows[0].ReleaseFields) != 3 {
		t.Fatalf("owed %+v (err %v), want the three values of the release", rows, err)
	}
	var settled []model.SettledValue
	for _, f := range rows[0].ReleaseFields {
		settled = append(settled, model.SettledValue{Key: f, Value: rows[0].Fields[f], Release: rows[0].ReleaseMBID})
	}
	if err := st.SettleEnrichmentWrite(ctx, res.FilePID, rows[0].Newest, 0, 0, settled...); err != nil {
		t.Fatal(err)
	}
	spec.asin, spec.isbn, spec.publisher, spec.content = "B002V0QUOC", "9780261102217", "HarperCollins", "1"
	putBook(t, st, lib.ID, spec)
	return res, spec
}

func bookHas(t *testing.T, st *Store) string {
	t.Helper()
	return scalarStr(t, st, "SELECT asin||'|'||isbn||'|'||publisher FROM book")
}

// TestABookRetaggedAfterAClearIsTheFilesOwn: the id cleared in the catalog leaves the file its values to
// give up, until a tagger writes another release over them, of the same publisher.
func TestABookRetaggedAfterAClearIsTheFilesOwn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name string
		as   func(*bookSpec)
		want string
	}{
		{"another release", func(s *bookSpec) { s.mbid, s.asin, s.isbn = betaID, "B003XXXXXX", "" }, "B003XXXXXX||HarperCollins"},
		{"a publisher put right", func(s *bookSpec) { s.publisher = "Allen & Unwin" }, "||Allen & Unwin"},
		{"an ASIN taken off", func(s *bookSpec) { s.asin = "" }, "||"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			res, spec := foundHobbit(t, st, lib)
			if err := st.EditItemField(ctx, res.ItemPID, "mbid", "", userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			if got := bookHas(t, st); got != "||" {
				t.Fatalf("the book has %q once cleared", got)
			}
			c.as(&spec)
			for _, content := range []string{"2", "3"} {
				spec.content = content
				putBook(t, st, lib.ID, spec)
				if got := bookHas(t, st); got != c.want {
					t.Errorf("the book has %q after read %s, want %q", got, content, c.want)
				}
			}
			assertVerifyClean(t, st)
		})
	}
}

// TestAPaidStripLeavesABooksOwnValueOwed: a person gives the book a publisher after its id was
// corrected, and the strip is paid on its own.
func TestAPaidStripLeavesABooksOwnValueOwed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	res, _ := foundHobbit(t, st, lib)
	for _, e := range [][2]string{{"mbid", betaID}, {"publisher", "Allen & Unwin"}} {
		if err := st.EditItemField(ctx, res.ItemPID, e[0], e[1], userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SettleOwedStrips(ctx, res.FilePID, model.BookReleaseFields()); err != nil {
		t.Fatal(err)
	}
	if got, want := scalarStr(t, st, "SELECT COALESCE(GROUP_CONCAT(tag_key || '=' || strip, ' ' ORDER BY tag_key), '') FROM file_diagnostic WHERE code = 'tag_write_owed'"), "mbid= publisher="; got != want {
		t.Errorf("the file owes %q once it gave the old values up, want %q", got, want)
	}
}

// TestABookGivenAnotherIDDuringItsLookupTakesNothing: the answer is the wrong release's.
func TestABookGivenAnotherIDDuringItsLookupTakesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, matched := range []bool{true, false} {
		st, lib := entityFixture(t)
		res := putBook(t, st, lib.ID, bookSpec{path: "/lib/hobbit.m4b", essence: "hobbit", content: "0", title: "The Hobbit", author: "J.R.R. Tolkien", mbid: alphaID})
		if err := st.EditItemField(ctx, res.ItemPID, "mbid", betaID, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		if err := st.ApplyBookEnrichment(ctx, model.BookEnrichment{BookItemID: int64(scalarInt(t, st, "SELECT item_id FROM book")), PID: res.ItemPID, Matched: matched, MBID: alphaID, ASIN: "B002V0QUOC"}); err != nil {
			t.Fatal(err)
		}
		if got := bookHas(t, st); got != "||" {
			t.Errorf("the book has %q", got)
		}
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment"); n != 0 {
			t.Error("the lookup of the id it had is recorded")
		}
	}
}

// TestAGroupLosesTheDateOfAMatchItWasRefused: another group holds the id the pass matched it to. Its
// files name the right one later.
func TestAGroupLosesTheDateOfAMatchItWasRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const wrong, right = "ed000000-0000-4000-8000-00000000000a", "ed000000-0000-4000-8000-00000000000b"
	for _, c := range []struct{ release, retagged string }{{"", ""}, {"", betaID}, {alphaID, betaID}} {
		st, lib := entityFixture(t)
		other, song := xTrack("Pink Floyd", "Animals", "1"), xTrack("Pink Floyd", "Moon", "2")
		other.mbReleaseGroup, song.mbRelease = wrong, c.release
		putTrack(t, st, lib.ID, other)
		putTrack(t, st, lib.ID, song)
		id := int64(scalarInt(t, st, "SELECT id FROM release_group WHERE mbid IS NULL"))
		pid := model.PID(scalarStr(t, st, "SELECT pid FROM release_group WHERE mbid IS NULL"))
		if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{ReleaseGroupID: id, PID: pid, Matched: true, MBID: wrong, Type: "album", OriginalDate: "1977-01-21"}); err != nil {
			t.Fatal(err)
		}
		if got := scalarStr(t, st, "SELECT COALESCE(mbid, '')||COALESCE(original_date, '') FROM release_group WHERE id = ?", id); got != "1977-01-21" {
			t.Fatalf("the refused match left the group %q, want the date alone", got)
		}
		song.content, song.mbRelease, song.mbReleaseGroup = "1", c.retagged, right
		putTrack(t, st, lib.ID, song)
		if got := scalarStr(t, st, "SELECT GROUP_CONCAT(COALESCE(mbid, '')||'='||COALESCE(original_date, ''), ' ' ORDER BY mbid) FROM release_group"); got != wrong+"= "+right+"=" {
			t.Errorf("%+v: the groups are %q, want no date of the wrong one", c, got)
		}
		if n := scalarInt(t, st, "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type = 'release_group'"); n != 0 {
			t.Errorf("%+v: the group is not looked up again under its own id", c)
		}
		assertVerifyClean(t, st)
	}
}

// TestAMergeLeavesTheDateOfARefusedMatchBehind: a group matched to an id another holds has its date and
// no id. Merged into that one it brings the date along, and into any other it does not.
func TestAMergeLeavesTheDateOfARefusedMatchBehind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const held, another = "ed000000-0000-4000-8000-00000000000a", "ed000000-0000-4000-8000-00000000000b"
	for into, want := range map[string]string{held: "1977-01-21", another: ""} {
		st, lib := entityFixture(t)
		for i, id := range []string{held, another, ""} {
			spec := xTrack("Pink Floyd", "Album "+string(rune('A'+i)), "1")
			spec.mbReleaseGroup = id
			putTrack(t, st, lib.ID, spec)
		}
		pid := model.PID(scalarStr(t, st, "SELECT pid FROM release_group WHERE mbid IS NULL"))
		if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{ReleaseGroupID: entityIDByCol(t, st, "release_group", "pid", string(pid)), PID: pid,
			Matched: true, MBID: held, Type: "album", OriginalDate: "1977-01-21"}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.MergeEntity(ctx, model.MergeReleaseGroup, model.PID(scalarStr(t, st, "SELECT pid FROM release_group WHERE mbid = ?", into)), pid); err != nil {
			t.Fatal(err)
		}
		if got := scalarStr(t, st, "SELECT COALESCE(original_date, '') FROM release_group WHERE mbid = ?", into); got != want {
			t.Errorf("merged into %s the date is %q, want %q", into, got, want)
		}
		assertVerifyClean(t, st)
	}
}

// TestAScanDuringATagWriteTakesNothingForATaggers: a scan reads a file the pass has just written, id and
// all, before the catalog is told what the write left in it.
func TestAScanDuringATagWriteTakesNothingForATaggers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	album, one, _ := foundMoon(t, st, lib)
	rows, err := st.EnrichedAlbumFiles(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if err := st.SettleEnrichmentWrite(ctx, r.FilePID, 0, r.AlbumMBIDAt, r.ReleaseGroupMBIDAt, settledBy(r.Values)...); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= 2; n++ {
		putTrack(t, st, lib.ID, moonTrack(n, 1, func(s *trackSpec) {
			s.mbRelease, s.label, s.catNo, s.barcode, s.country = alphaID, "Harvest; EMI", "SHVL 804", "077774600125", "GB"
		}))
	}
	editEntity(t, st, model.MergeAlbum, album, "mbid", betaID, userAttr, model.LockOn.By(nil))
	if got := stripsOf(t, st, one.FilePID); got != moonStrips {
		t.Errorf("the file is to give up %q, want %q", got, moonStrips)
	}
}
