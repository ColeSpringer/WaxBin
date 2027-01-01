package sqlite

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/colespringer/waxbin/model"
)

const (
	alphaID = "a1a1a1a1-a1a1-a1a1-a1a1-a1a1a1a1a1a1"
	betaID  = "b2b2b2b2-b2b2-b2b2-b2b2-b2b2b2b2b2b2"
	gammaID = "c3c3c3c3-c3c3-c3c3-c3c3-c3c3c3c3c3c3"
)

// idTrack is a song of two artists whose file lists both ids beside each credit.
func idTrack() trackSpec {
	s := xTrack("Alpha feat. Beta", "One", "1")
	s.albumArt, s.mbArtists, s.mbAlbumArtists = "Alpha", []string{alphaID, betaID}, []string{alphaID}
	return s
}

// listedIDs is what the catalog records of the artist ids the file at path lists.
func listedIDs(t *testing.T, st *Store, path string) [2][]string {
	t.Helper()
	var a, b string
	if err := st.rdb().QueryRow("SELECT artist_mbids, album_artist_mbids FROM file WHERE display_path = ?", path).Scan(&a, &b); err != nil {
		t.Fatal(err)
	}
	return [2][]string{parseIDList(a), parseIDList(b)}
}

// settleWrite records a write of a file's artist credit from was to is.
func settleWrite(t *testing.T, st *Store, file model.PID, content string, was, is model.CreditLists) {
	t.Helper()
	if err := st.SettleCreditWrites(context.Background(), file, content, []model.CreditWrite{{Field: "artist", Was: was, Is: is}}); err != nil {
		t.Fatal(err)
	}
}

func fileCredits(t *testing.T, st *Store, file model.PID) model.FileCredits {
	t.Helper()
	fc, err := st.FileCredits(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	return fc
}

// TestAFilesArtistIDsAreRecorded: a read of a file records the artist ids it lists beside each
// credit, a later read replaces them, and a write says what they are from then on.
func TestAFilesArtistIDsAreRecorded(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	s := idTrack()
	s.mbArtists[1] = "B2B2B2B2-B2B2-B2B2-B2B2-B2B2B2B2B2B2"
	file := putTrack(t, st, lib.ID, s).FilePID
	if got, want := listedIDs(t, st, s.path), [2][]string{{alphaID, betaID}, {alphaID}}; !reflect.DeepEqual(got, want) {
		t.Errorf("recorded %q, want %q", got, want)
	}
	s.mbArtists, s.mbAlbumArtists, s.content = nil, []string{betaID}, "retagged"
	putTrack(t, st, lib.ID, s)
	if got, want := listedIDs(t, st, s.path), [2][]string{nil, {betaID}}; !reflect.DeepEqual(got, want) {
		t.Errorf("read again, recorded %q, want %q", got, want)
	}
	settleWrite(t, st, file, s.content, model.CreditLists{Names: []string{"Alpha", "Beta"}}, model.CreditLists{Names: []string{"Gamma"}, IDs: []string{gammaID}})
	if got, want := listedIDs(t, st, s.path), [2][]string{{gammaID}, {betaID}}; !reflect.DeepEqual(got, want) {
		t.Errorf("written, recorded %q, want %q", got, want)
	}
}

// TestWhatAWriteTookOffAFileIsKept: the names, ids and list of names a write replaced are kept
// for the file, the last first. A write that took nothing leaves them, one that put them back
// drops them, and so does a read that finds the file changed.
func TestWhatAWriteTookOffAFileIsKept(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	s := idTrack()
	file := putTrack(t, st, lib.ID, s).FilePID
	both := model.CreditLists{Names: []string{"Alpha", "Beta"}, IDs: []string{alphaID, betaID}, Each: []string{"Alpha", "Beta"}}
	alone := model.CreditLists{Names: []string{"Alpha"}, IDs: []string{alphaID}, Each: []string{"Alpha"}}
	bare := func(name string) model.CreditLists {
		return model.CreditLists{Names: []string{name}, Each: []string{name}}
	}
	taken := func(step string, want ...model.CreditLists) {
		t.Helper()
		if got := fileCredits(t, st, file).Taken["artist"]; len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("%s: kept %+v, want %+v", step, got, want)
		}
		if got := fileCredits(t, st, file).Taken["album_artist"]; got != nil {
			t.Errorf("%s: kept %+v of the album artist, want none", step, got)
		}
	}
	taken("as scanned")
	settleWrite(t, st, file, s.content, both, bare("Gamma"))
	taken("credited to another", both)
	settleWrite(t, st, file, s.content, bare("Gamma"), bare("Delta"))
	taken("and to a third", both)
	settleWrite(t, st, file, s.content, bare("Delta"), alone)
	taken("to one of the two", both)
	settleWrite(t, st, file, s.content, alone, bare("Gamma"))
	taken("and away again", alone, both)
	settleWrite(t, st, file, "other bytes", bare("Gamma"), both)
	taken("a write whose bytes the file no longer has", alone, both)
	settleWrite(t, st, file, s.content, bare("Gamma"), both)
	taken("back to both")

	unpaired := model.CreditLists{Names: []string{"Alpha"}, IDs: []string{alphaID, betaID}, Each: []string{"Alpha"}}
	settleWrite(t, st, file, s.content, unpaired, bare("Gamma"))
	taken("ids that pair with nobody", unpaired)
	settleWrite(t, st, file, s.content, bare("Gamma"), unpaired)
	taken("and put back")
	unlisted, gamma := model.CreditLists{Names: unpaired.Names, IDs: unpaired.IDs}, model.CreditLists{Names: []string{"Gamma"}}
	settleWrite(t, st, file, s.content, unlisted, gamma)
	taken("in a file with no list of names", unlisted)
	settleWrite(t, st, file, s.content, gamma, unlisted)
	taken("and put back there")

	settleWrite(t, st, file, s.content, bare("Gamma"), model.CreditLists{})
	taken("the credit cleared with its list", bare("Gamma"))
	settleWrite(t, st, file, s.content, model.CreditLists{}, bare("Gamma"))
	taken("and given again")

	settleWrite(t, st, file, s.content, both, bare("Gamma"))
	putTrack(t, st, lib.ID, s)
	taken("read again unchanged", both)
	if err := st.SettleCreditWrites(context.Background(), file, s.content, []model.CreditWrite{{Field: "album_artist", Was: bare("Gamma"), Is: both}}); err != nil {
		t.Fatal(err)
	}
	taken("the same people put in the other credit", both)
	s.content = "retagged"
	putTrack(t, st, lib.ID, s)
	taken("retagged by another program")
}

// TestAnIDThatStayedIsKeptForTheNameItLeft: a rename, or a credit to another artist of the same id,
// changes the name beside an id and leaves the id. The file no longer says it of the name it left,
// which is what is kept, for each name in turn.
func TestAnIDThatStayedIsKeptForTheNameItLeft(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	s := idTrack()
	file := putTrack(t, st, lib.ID, s).FilePID
	of := func(name string) model.CreditLists {
		return model.CreditLists{Names: []string{name}, IDs: []string{alphaID}, Each: []string{name}}
	}
	for _, c := range []struct {
		from, to string
		kept     []model.CreditLists
	}{
		{"Alpha", "Omega", []model.CreditLists{of("Alpha")}},
		{"Omega", "Psi", []model.CreditLists{of("Omega"), of("Alpha")}},
		{"Psi", "Alpha", []model.CreditLists{of("Psi"), of("Omega")}},
		{"Alpha", "ALPHA", []model.CreditLists{of("Psi"), of("Omega")}},
	} {
		settleWrite(t, st, file, s.content, of(c.from), of(c.to))
		if got := fileCredits(t, st, file).Taken["artist"]; !reflect.DeepEqual(got, c.kept) {
			t.Errorf("%s to %s: kept %+v, want %+v", c.from, c.to, got, c.kept)
		}
	}
}

// TestCreditArtists: a name comes back as the artist it files under, with every name that
// artist goes by, the id it holds and whether an edit or a lock has it count. A name another artist answers
// to is not its.
func TestCreditArtists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	for i, name := range []string{"X", "The X", "Alpha", "Beta", "Gamma", "Delta"} {
		s := xTrack(name, name, string(rune('1'+i)))
		if name == "Beta" {
			s.mbArtists = []string{betaID}
		}
		putTrack(t, st, lib.ID, s)
	}
	pid := func(name string) model.PID {
		return model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = ?", name))
	}
	if _, err := st.MergeEntity(ctx, model.MergeArtist, pid("X"), pid("The X")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RenameEntity(ctx, model.MergeArtist, pid("Alpha"), map[string]string{"name": "Omega"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	edit := func(name, id string, lock model.LockChange, attr model.Attribution) {
		t.Helper()
		if _, err := st.EditEntityFields(ctx, model.MergeArtist, pid(name), map[string]string{"mbid": id}, attr, lock.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
	}
	edit("X", alphaID, model.LockUnchanged, userAttr)
	edit("Gamma", "", model.LockOn, userAttr)
	edit("Delta", gammaID, model.LockOn, model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"})
	want := []model.CreditArtist{
		{Name: "the x", Keys: []string{"the x", "x"}, MBID: alphaID, Given: true},
		{Name: "Omega", Keys: []string{"alpha", "omega"}},
		{Name: "Beta", Keys: []string{"beta"}, MBID: betaID, Found: true},
		{Name: "Gamma", Keys: []string{"gamma"}, Given: true},
		{Name: "Delta", Keys: []string{"delta"}, MBID: gammaID, Given: true},
		{Name: "Nobody"},
	}
	names := make([]string, len(want))
	for i, w := range want {
		names[i] = w.Name
	}
	check := func(step string) {
		t.Helper()
		got, err := st.CreditArtists(ctx, names)
		if err != nil {
			t.Fatal(err)
		}
		for i := range got {
			slices.Sort(got[i].Keys)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", step, got, want)
		}
	}
	check("as merged, renamed and edited")
	// Another artist of the old name is another person.
	s := xTrack("Alpha", "Alpha again", "9")
	putTrack(t, st, lib.ID, s)
	want[1].Keys = []string{"omega"}
	check("with a new artist of the old name")
	// Nor does a name say who the artist is once an edit credits all of their songs to another.
	if _, err := st.RenameEntity(ctx, model.MergeArtist, pid("Beta"), map[string]string{"name": "Beth"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	names[2], want[2] = "Beth", model.CreditArtist{Name: "Beth", Keys: []string{"beta", "beth"}, MBID: betaID, Found: true}
	check("with Beta renamed")
	song := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'Beta4'"))
	if err := st.EditItemFields(ctx, song, map[string]string{"artist": "Psi"}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	names[2], want[2] = "Psi", model.CreditArtist{Name: "Psi", Keys: []string{"psi"}}
	check("with Beth's song credited to Psi")
}

// TestAWrittenCreditGivesItsArtistsTheirIDs: the ids a write leaves beside a credit go to the
// artists that have none, as a read of the file would give them, and to no artist holding one or
// locked without.
func TestAWrittenCreditGivesItsArtistsTheirIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	s := xTrack("Alpha feat. Beta", "One", "1")
	file := putTrack(t, st, lib.ID, s).FilePID
	held := xTrack("Gamma feat. Delta", "Two", "2")
	held.mbArtists = []string{gammaID, betaID}
	putTrack(t, st, lib.ID, held)
	pid := model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Beta'"))
	if _, err := st.EditEntityFields(ctx, model.MergeArtist, pid, map[string]string{"mbid": ""}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	head := scalarInt(t, st, "SELECT MAX(seq) FROM change_log")
	ids := []string{alphaID, betaID}
	both := model.CreditLists{Names: []string{"Alpha", "Beta"}, IDs: ids}
	settleWrite(t, st, file, s.content, both, both)
	settleWrite(t, st, file, s.content, model.CreditLists{Names: []string{"Gamma"}, IDs: []string{alphaID}}, model.CreditLists{Names: []string{"Gamma"}, IDs: []string{alphaID}})
	for name, want := range map[string]string{"Alpha": alphaID, "Beta": "", "Gamma": gammaID, "Delta": betaID} {
		if got := artistMBID(t, st, name); got != want {
			t.Errorf("%s's id = %q, want %q", name, got, want)
		}
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM change_log WHERE seq > ? AND entity_type = 'artist'", head); n != 1 {
		t.Errorf("artist changes = %d, want Alpha's alone", n)
	}
}

// TestTheListOfNamesIsTheCatalogsToo: a write that changes a file's ARTISTS changes the custom
// tag the catalog holds of it, for the item the file is the primary of, and its search row.
func TestTheListOfNamesIsTheCatalogsToo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	in := trackSpecInput(lib.ID, xTrack("Alpha", "One", "1"))
	in.CustomTags = map[string][]string{"ARTISTS": {"Alpha"}, "MOOD": {"calm"}}
	res, err := st.PutScannedTrack(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	tags := func(step string, want map[string][]string) {
		t.Helper()
		got, err := st.ItemTags(ctx, res.ItemPID)
		if err != nil {
			t.Fatal(err)
		}
		held := map[string][]string{}
		for _, it := range got {
			held[it.Key] = it.Values
		}
		if !reflect.DeepEqual(held, want) {
			t.Errorf("%s: tags = %v, want %v", step, held, want)
		}
	}
	// A person's own words for the tag are owed to the file until the file has others.
	if _, err := st.SetItemTags(ctx, res.ItemPID, []model.TagEdit{{Key: "ARTISTS", Values: []string{"Alpha!"}}}, userAttr, model.LockOff.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	head := scalarInt(t, st, "SELECT MAX(seq) FROM change_log")
	settleWrite(t, st, res.FilePID, in.File.ContentHash, model.CreditLists{Names: []string{"Alpha"}, Each: []string{"Alpha"}},
		model.CreditLists{Names: []string{"Zebra", "Beta"}, Each: []string{"Zebra", "Beta"}})
	tags("written", map[string][]string{"ARTISTS": {"Zebra", "Beta"}, "MOOD": {"calm"}})
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM file_diagnostic WHERE tag_key = 'tag.ARTISTS'"); n != 0 {
		t.Errorf("rows owing the tag = %d, want none", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM change_log WHERE seq > ? AND entity_type = 'item'", head); n != 1 {
		t.Errorf("item changes = %d, want the song's", n)
	}
	if n := scalarInt(t, st, "SELECT COUNT(*) FROM search_fts WHERE search_fts MATCH 'zebra'"); n != 1 {
		t.Errorf("rows found by the new name = %d, want the song", n)
	}
	settleWrite(t, st, res.FilePID, in.File.ContentHash, model.CreditLists{Names: []string{"Zebra", "Beta"}, Each: []string{"Zebra", "Beta"}}, model.CreditLists{})
	tags("cleared", map[string][]string{"MOOD": {"calm"}})
}

// owedArtistIDs lists the files owing an artist's id, by path, each with what the row strips.
func owedArtistIDs(t *testing.T, st *Store) map[string]string {
	t.Helper()
	rows, err := st.rdb().Query("SELECT f.display_path, d.strip || '|' || d.detail FROM file_diagnostic d JOIN file f ON f.id = d.file_id WHERE d.tag_key = 'artist.mbid'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var path, row string
		if err := rows.Scan(&path, &row); err != nil {
			t.Fatal(err)
		}
		out[path] = row
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

const (
	idUnwritten = "artist.mbid was edited in the catalog and not written to the file"
	idStale     = "artist.mbid: the file still names an id the catalog gave up"
)

// artistIDStore holds songs that list Alpha's id in every way: not at all, alone, beside a
// guest's, beside the album artist, and a song that does not credit Alpha.
func artistIDStore(t *testing.T) (*Store, *model.Library, map[string]trackSpec, map[string]model.PID, model.PID) {
	t.Helper()
	st, lib := entityFixture(t)
	songs, files := map[string]trackSpec{}, map[string]model.PID{}
	for _, s := range []struct {
		name, artist, album string
		ids, albumIDs       []string
	}{
		{"untagged", "Alpha", "", nil, nil},
		{"alone", "Alpha", "", []string{alphaID}, nil},
		{"guest", "Alpha feat. Beta", "", []string{alphaID, betaID}, nil},
		{"album", "Beta", "Alpha", []string{betaID}, []string{alphaID}},
		{"other", "Beta", "", []string{betaID}, nil},
	} {
		spec := xTrack(s.artist, s.name, "1")
		spec.albumArt, spec.mbArtists, spec.mbAlbumArtists = s.album, s.ids, s.albumIDs
		songs[s.name] = spec
		files[s.name] = putTrack(t, st, lib.ID, spec).FilePID
	}
	return st, lib, songs, files, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Alpha'"))
}

func setArtistID(t *testing.T, st *Store, artist model.PID, id string) *model.EntityEditReport {
	t.Helper()
	rep, err := st.EditEntityFields(context.Background(), model.MergeArtist, artist, map[string]string{"mbid": id}, userAttr, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// TestAnArtistsIDIsOwedWhereAFileLacksIt: an id set on an artist is owed to the files that
// credit the artist in either credit and do not list it, and one taken back to the files that
// go on listing it. The report names every song that credits the artist.
func TestAnArtistsIDIsOwedWhereAFileLacksIt(t *testing.T) {
	t.Parallel()
	st, _, songs, _, alpha := artistIDStore(t)
	path := func(name string) string { return songs[name].path }
	want := func(step string, want map[string]string) {
		t.Helper()
		if got := owedArtistIDs(t, st); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: owed %v, want %v", step, got, want)
		}
	}
	rep := setArtistID(t, st, alpha, gammaID)
	if len(rep.CreditedPIDs) != 4 {
		t.Errorf("songs crediting the artist = %d, want 4", len(rep.CreditedPIDs))
	}
	want("set over the files' id", map[string]string{path("untagged"): "|" + idUnwritten, path("alone"): alphaID + "|" + idUnwritten,
		path("guest"): alphaID + "|" + idUnwritten, path("album"): alphaID + "|" + idUnwritten})
	setArtistID(t, st, alpha, gammaID)
	want("set again", map[string]string{path("untagged"): "|" + idUnwritten, path("alone"): alphaID + "|" + idUnwritten,
		path("guest"): alphaID + "|" + idUnwritten, path("album"): alphaID + "|" + idUnwritten})
	setArtistID(t, st, alpha, "")
	want("cleared before it was written", map[string]string{path("alone"): alphaID + "|" + idStale, path("guest"): alphaID + "|" + idStale, path("album"): alphaID + "|" + idStale})
	setArtistID(t, st, alpha, alphaID)
	want("set back to the files' id", map[string]string{path("untagged"): "|" + idUnwritten})
	setArtistID(t, st, alpha, "")
	want("and taken back", map[string]string{path("alone"): alphaID + "|" + idStale, path("guest"): alphaID + "|" + idStale, path("album"): alphaID + "|" + idStale})
	// A file owing the strip of Alpha's id is none of Beta's business where Beta is not credited.
	if rep = setArtistID(t, st, entityPID(t, st, "artist", "Beta"), gammaID); len(rep.CreditedPIDs) != 3 {
		t.Errorf("songs an edit of the guest's id reaches = %d, want the 3 crediting them", len(rep.CreditedPIDs))
	}
}

// TestAnIDSomebodyElseHoldsStays: Alpha had Beta's id from one wrong file. Taken from Alpha, it is
// still Beta's in a file that credits them both.
func TestAnIDSomebodyElseHoldsStays(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	wrong, right := xTrack("Alpha", "Wrong", "1"), xTrack("Alpha feat. Beta", "Right", "1")
	wrong.mbArtists, right.mbArtists = []string{betaID}, []string{alphaID, betaID}
	putTrack(t, st, lib.ID, wrong)
	putTrack(t, st, lib.ID, right)
	setArtistID(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Alpha'")), "")
	if got, want := owedArtistIDs(t, st), map[string]string{wrong.path: betaID + "|" + idStale}; !reflect.DeepEqual(got, want) {
		t.Errorf("owed %v, want %v", got, want)
	}
}

// TestAnIDGivenUpInOneCreditAlone: "X" and "The X" are two artists with one id. Taken from X, it
// comes off beside X, and stays beside The X on the same song.
func TestAnIDGivenUpInOneCreditAlone(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	s := xTrack("X", "One", "1")
	s.albumArt, s.mbArtists, s.mbAlbumArtists = "The X", []string{alphaID}, []string{alphaID}
	file := putTrack(t, st, lib.ID, s).FilePID
	setArtistID(t, st, entityPID(t, st, "artist", "X"), "")
	if got, want := owedArtistIDs(t, st), map[string]string{s.path: alphaID + "|" + idStale}; !reflect.DeepEqual(got, want) {
		t.Errorf("owed %v, want %v", got, want)
	}
	settleWrite(t, st, file, s.content, model.CreditLists{Names: []string{"X"}, IDs: []string{alphaID}}, model.CreditLists{Names: []string{"X"}})
	if got := owedArtistIDs(t, st); len(got) != 0 {
		t.Errorf("with the artist's list written, owed %v, want none", got)
	}
}

// TestACreditEditDropsAnOwedArtistID: a credit set by name takes the song off the artist whose
// id its file was owed, the song's album staying where it was.
func TestACreditEditDropsAnOwedArtistID(t *testing.T) {
	t.Parallel()
	st, _, songs, _, _ := artistIDStore(t)
	setArtistID(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Beta'")), gammaID)
	path := songs["album"].path
	if owedArtistIDs(t, st)[path] == "" {
		t.Fatal("the song owes nothing; the test's premise is gone")
	}
	item := model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'album1'"))
	if _, _, err := st.SetItemCredits(context.Background(), item, model.RoleArtist, []string{"Delta"}, userAttr, model.LockOff.By(nil), model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	if got := owedArtistIDs(t, st)[path]; got != betaID+"|"+idStale {
		t.Errorf("owed %q, want the old id's strip alone", got)
	}
}

// TestABookPartPaysAnOwedArtistID: a book's part settles what it owes of its author's id when it
// is read again with it.
func TestABookPartPaysAnOwedArtistID(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	part := bookSpec{path: "/lib/book/1.m4b", essence: "eb", content: "cb", title: "Book", author: "Alpha"}
	putBook(t, st, lib.ID, part)
	setArtistID(t, st, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'Alpha'")), gammaID)
	if got, want := owedArtistIDs(t, st), map[string]string{part.path: "|" + idUnwritten}; !reflect.DeepEqual(got, want) {
		t.Fatalf("owed %v, want %v", got, want)
	}
	in := bookSpecInput(lib.ID, part)
	in.File.ContentHash, in.MBAlbumArtistIDs, in.Book.AuthorMBIDs = "cb, tagged", []string{gammaID}, []string{gammaID}
	if _, err := st.PutScannedBook(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if got := owedArtistIDs(t, st); len(got) != 0 {
		t.Errorf("owed %v, want none", got)
	}
}

// TestABooksIDSetBackIsNotStripped: a book's file with no album artist lists its author's id
// beside its artist. Taken from the author and given back, it is no longer owed the strip.
func TestABooksIDSetBackIsNotStripped(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	part := bookSpec{path: "/lib/book/1.m4b", essence: "eb", content: "cb", title: "Book", author: "Alpha"}
	in := bookSpecInput(lib.ID, part)
	in.MBArtistIDs, in.Book.AuthorMBIDs = []string{alphaID}, []string{alphaID}
	if _, err := st.PutScannedBook(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	author := entityPID(t, st, "artist", "Alpha")
	setArtistID(t, st, author, "")
	if got, want := owedArtistIDs(t, st), map[string]string{part.path: alphaID + "|" + idStale}; !reflect.DeepEqual(got, want) {
		t.Errorf("owed %v, want %v", got, want)
	}
	setArtistID(t, st, author, alphaID)
	if got := owedArtistIDs(t, st); len(got) != 0 {
		t.Errorf("with the id given back, owed %v, want none", got)
	}
}

// TestALockedAuthorTakesNoOtherAuthorsID: a book whose author is locked keeps them over the one
// its file names, whose id the file lists.
func TestALockedAuthorTakesNoOtherAuthorsID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	part := bookSpec{path: "/lib/book/1.m4b", essence: "eb", content: "cb", title: "Book", author: "Alpha"}
	book := putBook(t, st, lib.ID, part).ItemPID
	if err := st.EditItemField(ctx, book, "author", "Zeta", userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	in := bookSpecInput(lib.ID, part)
	in.File.ContentHash, in.Book.AuthorMBIDs, in.PreserveLocks = "cb, tagged", []string{alphaID}, true
	if _, err := st.PutScannedBook(ctx, in); err != nil {
		t.Fatal(err)
	}
	if got := artistMBID(t, st, "Zeta"); got != "" {
		t.Errorf("Zeta's id = %q, want none of Alpha's", got)
	}
}

// TestAWriteOrAReadPaysAnOwedArtistID: a file stops owing an artist's id once it lists the one
// set and none taken back, whether a write put it so or another program did.
func TestAWriteOrAReadPaysAnOwedArtistID(t *testing.T) {
	t.Parallel()
	st, lib, songs, files, alpha := artistIDStore(t)
	setArtistID(t, st, alpha, gammaID)
	s := songs["guest"]
	settleWrite(t, st, files["guest"], s.content, model.CreditLists{Names: []string{"Alpha", "Beta"}, IDs: []string{alphaID, betaID}}, model.CreditLists{Names: []string{"Alpha", "Beta"}})
	if got := owedArtistIDs(t, st)[s.path]; got != "|"+idUnwritten {
		t.Errorf("with the old id off and no list = %q, want the set still owed", got)
	}
	if got := fileCredits(t, st, files["guest"]).Taken["artist"]; len(got) != 1 || !slices.Equal(got[0].IDs, []string{"", betaID}) {
		t.Errorf("remembered %+v, want Beta's id and not the one Alpha gave up", got)
	}
	settleWrite(t, st, files["guest"], s.content, model.CreditLists{Names: []string{"Alpha", "Beta"}}, model.CreditLists{Names: []string{"Alpha", "Beta"}, IDs: []string{gammaID, betaID}})
	alone, album := songs["alone"], songs["album"]
	alone.mbArtists, alone.content = []string{gammaID}, "retagged"
	putTrack(t, st, lib.ID, alone)
	album.year, album.content = 1999, "retagged too"
	putTrack(t, st, lib.ID, album)
	want := map[string]string{songs["untagged"].path: "|" + idUnwritten, album.path: alphaID + "|" + idUnwritten}
	if got := owedArtistIDs(t, st); !reflect.DeepEqual(got, want) {
		t.Errorf("owed %v, want %v", got, want)
	}
	if err := st.EditItemField(context.Background(), model.PID(scalarStr(t, st, "SELECT pid FROM playable_item WHERE title = 'untagged1'")), "artist", "Delta", userAttr, model.LockOff.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	delete(want, songs["untagged"].path)
	if got := owedArtistIDs(t, st); !reflect.DeepEqual(got, want) {
		t.Errorf("once the song credits another, owed %v, want %v", got, want)
	}
}

// TestAnIDGivenUpIsForgotten: an id taken from an artist, or changed for another, leaves what
// the catalog remembers of files crediting that artist, and stays with whoever else it is of.
func TestAnIDGivenUpIsForgotten(t *testing.T) {
	t.Parallel()
	for _, to := range []string{"", gammaID} {
		st, _, songs, files, alpha := artistIDStore(t)
		gone := model.CreditLists{Names: []string{"Delta"}}
		both := model.CreditLists{Names: []string{"Alpha", "Beta"}, IDs: []string{alphaID, betaID}}
		joint := model.CreditLists{Names: []string{"Alpha & Beta"}, IDs: []string{alphaID, betaID}, Each: []string{"Alpha", "Beta"}}
		theirs := model.CreditLists{Names: []string{"Zeta"}, IDs: []string{alphaID}}
		for name, was := range map[string]model.CreditLists{"alone": {Names: []string{"Alpha"}, IDs: []string{alphaID}}, "guest": both, "album": joint, "other": theirs} {
			settleWrite(t, st, files[name], songs[name].content, was, gone)
		}
		setArtistID(t, st, alpha, to)
		both.IDs, joint.IDs = []string{"", betaID}, []string{"", betaID}
		for name, want := range map[string][]model.CreditLists{"alone": nil, "guest": {both}, "album": {joint}, "other": {theirs}} {
			if got := fileCredits(t, st, files[name]).Taken["artist"]; !reflect.DeepEqual(got, want) {
				t.Errorf("id to %q: remembered of %s %+v, want %+v", to, name, got, want)
			}
		}
	}
}

// TestAMergedArtistsIDIsOwed: an artist merged into another brings along an id a person set, and
// the files of both owe it where they do not list it. One the files gave it is owed nowhere.
func TestAMergedArtistsIDIsOwed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, set := range []bool{true, false} {
		st, lib, songs, _, alpha := artistIDStore(t)
		own := xTrack("The Alpha", "Own", "1")
		putTrack(t, st, lib.ID, own)
		want := map[string]string{}
		if set {
			setArtistID(t, st, alpha, gammaID)
			want = map[string]string{own.path: "|" + idUnwritten, songs["untagged"].path: "|" + idUnwritten}
			for _, name := range []string{"alone", "guest", "album"} {
				want[songs[name].path] = alphaID + "|" + idUnwritten
			}
		}
		if _, err := st.MergeEntity(ctx, model.MergeArtist, model.PID(scalarStr(t, st, "SELECT pid FROM artist WHERE name = 'The Alpha'")), alpha); err != nil {
			t.Fatal(err)
		}
		if got := owedArtistIDs(t, st); !reflect.DeepEqual(got, want) {
			t.Errorf("set by hand %v: owed %v, want %v", set, got, want)
		}
	}
}

// TestAnOwedArtistIDNamesWhoSetIt: a file owing an artist's id names whoever set it, a service or
// a person, also where the file came to credit the artist later. One owing two names the last to
// set one of them, and when that was.
func TestAnOwedArtistIDNamesWhoSetIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	putTrack(t, st, lib.ID, xTrack("Alpha", "One", "1"))
	service := model.Attribution{Source: model.SourceEnrichment, Provider: "musicbrainz"}
	set := func(artist, id string, attr model.Attribution) {
		t.Helper()
		if _, err := st.EditEntityFields(ctx, model.MergeArtist, entityPID(t, st, "artist", artist), map[string]string{"mbid": id}, attr, model.LockUnchanged.By(nil), model.ForceAll); err != nil {
			t.Fatal(err)
		}
	}
	set("Alpha", alphaID, service)
	both := xTrack("Alpha", "Two", "2")
	putTrack(t, st, lib.ID, both)
	var seen []int
	want := func(step string, want model.Attribution) {
		t.Helper()
		var got model.Attribution
		var at int
		if err := st.rdb().QueryRow(`SELECT d.source, d.provider, d.seen_at FROM file_diagnostic d JOIN file f ON f.id = d.file_id
			WHERE d.tag_key = 'artist.mbid' AND f.display_path = ?`, both.path).Scan(&got.Source, &got.Provider, &at); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if got != want {
			t.Errorf("%s: set by %+v, want %+v", step, got, want)
		}
		seen = append(seen, at)
	}
	want("with a new song", service)
	putTrack(t, st, lib.ID, xTrack("Beta", "Three", "3"))
	both.artist, both.content = "Alpha feat. Beta", "retagged"
	putTrack(t, st, lib.ID, both)
	if got := owedArtistIDs(t, st)[both.path]; got != "" {
		t.Errorf("with a guest who has no id: owed %q, want nothing of a list no write could make", got)
	}
	set("Beta", betaID, userAttr)
	want("with the guest's by hand", userAttr)
	both.content = "retagged again"
	putTrack(t, st, lib.ID, both)
	want("read again", userAttr)
	set("Alpha", gammaID, service)
	want("with the first set anew", service)
	if seen[0] >= seen[1] || seen[1] != seen[2] || seen[2] >= seen[3] {
		t.Errorf("seen at %v, want the time of each edit and not of the scan", seen)
	}
}

// TestAWriteAScanReadFirstIsRecorded: a scan reads a file a write has just changed, ahead of the
// write's own record. The record leaves the row to the scan, and keeps what the write took off
// the file's lists, which the scan cannot know.
func TestAWriteAScanReadFirstIsRecorded(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	s := idTrack()
	file := putTrack(t, st, lib.ID, s).FilePID
	was := scalarInt(t, st, "SELECT mtime_ns FROM file")
	s.artist, s.mbArtists, s.content = "Gamma", nil, "written"
	in := trackSpecInput(lib.ID, s)
	in.File.MTimeNS = int64(was) + 1
	if _, err := st.PutScannedTrack(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	both := model.CreditLists{Names: []string{"Alpha", "Beta"}, IDs: []string{alphaID, betaID}}
	updated, err := st.UpdateFileStateIfUnchanged(context.Background(), model.FileStateUpdate{FilePID: file, ExpectedSize: in.File.Size, ExpectedMTimeNS: int64(was),
		NewSize: in.File.Size, NewMTimeNS: in.File.MTimeNS, NewContentHash: s.content,
		Credits: []model.CreditWrite{{Field: "artist", Was: both, Is: model.CreditLists{Names: []string{"Gamma"}}}}})
	if err != nil || updated {
		t.Fatalf("updated = %v (err %v), want the row left to the scan", updated, err)
	}
	if got := fileCredits(t, st, file).Taken["artist"]; len(got) != 1 || !reflect.DeepEqual(got[0], both) {
		t.Errorf("kept %+v, want %+v", got, both)
	}
}

// diskFixture is entityFixture over a library on disk, where two files of one audio are a file and
// its copy.
func diskFixture(t *testing.T) (*Store, *model.Library, string) {
	t.Helper()
	st, _ := entityFixture(t)
	root := t.TempDir()
	lib, err := st.EnsureLibrary(context.Background(), &model.Library{Root: []byte(root), DisplayRoot: root, Mode: model.ModeInPlace})
	if err != nil {
		t.Fatal(err)
	}
	return st, lib, root
}

// TestACopyIsAskedForNoOtherArtistsID: a copy of a song lists the wrong id of its artist, and does
// not name the album artist, whose id a person set. Taken from the artist, the wrong id is all
// the copy owes.
func TestACopyIsAskedForNoOtherArtistsID(t *testing.T) {
	t.Parallel()
	st, lib, root := diskFixture(t)
	s := xTrack("Alpha", "One", "1")
	s.path, s.albumArt, s.mbArtists, s.mbAlbumArtists = realFile(t, filepath.Join(root, "1.flac")), "Zeta", []string{alphaID}, []string{gammaID}
	putTrack(t, st, lib.ID, s)
	copied := s
	copied.path, copied.content, copied.albumArt, copied.mbAlbumArtists = realFile(t, filepath.Join(root, "copy.flac")), "copy", "", nil
	if !putTrack(t, st, lib.ID, copied).AttachedAsCopy {
		t.Fatal("not attached as a copy; the test's premise is gone")
	}
	setArtistID(t, st, entityPID(t, st, "artist", "Zeta"), gammaID)
	putTrack(t, st, lib.ID, copied)
	if got := owedArtistIDs(t, st); len(got) != 0 {
		t.Errorf("owed %v before, want none", got)
	}
	setArtistID(t, st, entityPID(t, st, "artist", "Alpha"), "")
	if got, want := owedArtistIDs(t, st), map[string]string{s.path: alphaID + "|" + idStale, copied.path: alphaID + "|" + idStale}; !reflect.DeepEqual(got, want) {
		t.Errorf("owed %v, want %v", got, want)
	}
}

// TestACopyOfAPartOwesItsAuthorsID: a copy of a book's part owes the author's id where its own
// tags name the author, and not where they name nobody.
func TestACopyOfAPartOwesItsAuthorsID(t *testing.T) {
	t.Parallel()
	st, lib, root := diskFixture(t)
	part := bookSpec{path: realFile(t, filepath.Join(root, "book", "1.m4b")), essence: "eb", content: "cb", title: "Book", author: "Alpha"}
	putBook(t, st, lib.ID, part)
	setArtistID(t, st, entityPID(t, st, "artist", "Alpha"), gammaID)
	want := map[string]string{part.path: "|" + idUnwritten}
	for _, author := range []string{"Alpha", ""} {
		copied := part
		copied.path, copied.content = realFile(t, filepath.Join(root, "book", "copy"+author+".m4b")), "copy"+author
		in := bookSpecInput(lib.ID, copied)
		in.Book.Author, in.Book.Authors = author, nil
		if res, err := st.PutScannedBook(context.Background(), in); err != nil || !res.AttachedAsCopy {
			t.Fatalf("result = %+v (err %v), want a copy; the test's premise is gone", res, err)
		}
		if author != "" {
			want[copied.path] = "|" + idUnwritten
		}
	}
	if got := owedArtistIDs(t, st); !reflect.DeepEqual(got, want) {
		t.Errorf("owed %v, want %v", got, want)
	}
}

// TestAnIDInOneOfTwoCreditsIsOwedToTheOther: a song's artist is its album artist too, and its file
// lists the id beside the one alone. Confirmed by a person, the id is owed for the other, and what
// earlier writes took off the file is remembered whole.
func TestAnIDInOneOfTwoCreditsIsOwedToTheOther(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	s := xTrack("Alpha", "One", "1")
	s.albumArt, s.mbArtists = "Alpha", []string{alphaID}
	file := putTrack(t, st, lib.ID, s).FilePID
	both := model.CreditLists{Names: []string{"Alpha", "Beta"}, IDs: []string{alphaID, betaID}}
	settleWrite(t, st, file, s.content, both, model.CreditLists{Names: []string{"Alpha"}, IDs: []string{alphaID}})
	setArtistID(t, st, entityPID(t, st, "artist", "Alpha"), alphaID)
	if got, want := owedArtistIDs(t, st), map[string]string{s.path: "|" + idUnwritten}; !reflect.DeepEqual(got, want) {
		t.Errorf("owed %v, want %v", got, want)
	}
	if got := fileCredits(t, st, file).Taken["artist"]; len(got) != 1 || !reflect.DeepEqual(got[0], both) {
		t.Errorf("remembered %+v, want %+v", got, both)
	}
}
