package sqlite

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// dateRows reads an item's provenance of its release date, "field=value" by source, and a "*" on
// a locked one.
func dateRows(t *testing.T, st *Store, pid model.PID) string {
	t.Helper()
	return scalarStr(t, st, `SELECT COALESCE(group_concat(r, ' '), '') FROM (
		SELECT fp.field || '=' || COALESCE(fp.value, '') || ' by ' || COALESCE(fp.provider, fp.source) || iif(fp.locked, '*', '') AS r
		FROM field_provenance fp JOIN playable_item pi ON pi.id = fp.item_id
		WHERE pi.pid = ? AND fp.field IN ('year', 'date') ORDER BY fp.field)`, string(pid))
}

func dateOf(t *testing.T, st *Store, pid model.PID) string {
	t.Helper()
	v, err := st.ItemByPID(context.Background(), pid)
	if err != nil {
		t.Fatal(err)
	}
	if v.Year != model.DateYear(v.Date) {
		t.Errorf("the item is dated %q beside the year %d", v.Date, v.Year)
	}
	return v.Date
}

// datedKinds puts a track and a book dated 2019-03-08, each with a put that reads its file again
// under another date.
func datedKinds(t *testing.T) (*Store, map[string]model.PID, map[string]func(date string)) {
	t.Helper()
	st, lib := entityFixture(t)
	track := trackSpec{path: "/lib/Al/1.flac", essence: "e1", content: "c1", title: "Song", artist: "X", albumArt: "X", album: "Al",
		date: "2019-03-08", preserveLocks: true}
	book := bookSpec{path: "/lib/bk.m4b", essence: "eb", content: "cb", title: "Book", author: "Author", date: "2019-03-08", preserveLocks: true}
	pids := map[string]model.PID{"track": putTrack(t, st, lib.ID, track).ItemPID, "book": putBook(t, st, lib.ID, book).ItemPID}
	return st, pids, map[string]func(string){
		"track": func(date string) {
			track.date, track.year, track.content = date, 0, track.content+"+"
			putTrack(t, st, lib.ID, track)
		},
		"book": func(date string) {
			book.date, book.year, book.content = date, 0, book.content+"+"
			putBook(t, st, lib.ID, book)
		},
	}
}

// TestAYearAndItsDateAreOneValue: year and date name one value, so a lock on either holds both, and
// setting one ends what was recorded of the other where that no longer holds.
func TestAYearAndItsDateAreOneValue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, pids, _ := datedKinds(t)
	for kind, pid := range pids {
		for i, c := range []struct {
			field, value string
			lock         model.LockChange
			force        bool
			date, rows   string // "" for refused as locked
		}{
			{"year", "2019", model.LockOn, false, "2019-03-08", "year=2019 by user*"},
			{"date", "2019-05-01", model.LockUnchanged, false, "", ""},
			{"date", "2019-05-01", model.LockUnchanged, true, "2019-05-01", "date=2019-05-01 by user* year=2019 by user*"},
			{"year", "2021", model.LockUnchanged, true, "2021", "year=2021 by user*"},
			{"date", "2019-03", model.LockOn, true, "2019-03", "date=2019-03 by user*"},
			{"year", "2019", model.LockUnchanged, false, "", ""},
			{"year", "2020", model.LockUnchanged, true, "2020", "year=2020 by user*"},
			{"date", "", model.LockOff, true, "", "date= by user"},
			{"year", "0", model.LockOn, false, "", "date= by user year= by user*"},
			{"year", "0000", model.LockUnchanged, true, "", "date= by user year= by user*"},
		} {
			err := st.EditItemFields(ctx, pid, map[string]string{c.field: c.value}, userAttr, c.lock.By(nil), model.ForceOf(c.force))
			if c.rows == "" {
				if !waxerr.Is(err, waxerr.CodeLocked) {
					t.Fatalf("%s, step %d: err = %v, want it locked", kind, i, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s, step %d: %v", kind, i, err)
			}
			if d, r := dateOf(t, st, pid), dateRows(t, st, pid); d != c.date || r != c.rows {
				t.Errorf("%s, step %d (%s = %q): dated %q with %q, want %q with %q", kind, i, c.field, c.value, d, r, c.date, c.rows)
			}
		}
		if err := st.UnlockFields(ctx, pid, "date"); err != nil {
			t.Fatal(err)
		}
		if on, err := st.IsFieldLocked(ctx, pid, "year"); err != nil || on {
			t.Errorf("%s: the year is locked after its date was unlocked (err %v)", kind, err)
		}
	}
	assertReleaseYearsHold(t, st)
	assertVerifyClean(t, st)
}

// TestARescanTellsTheDayFromTheYear: a file read again under another day takes the day and leaves
// what is recorded of the year, which it still says, where one of another year ends both.
func TestARescanTellsTheDayFromTheYear(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, pids, again := datedKinds(t)
	for kind, pid := range pids {
		edit := func(field, value string) {
			t.Helper()
			if err := st.EditItemFields(ctx, pid, map[string]string{field: value}, userAttr, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
		}
		want := func(what, date, rows string) {
			t.Helper()
			if d, r := dateOf(t, st, pid), dateRows(t, st, pid); d != date || r != rows {
				t.Errorf("%s, %s: dated %q with %q, want %q with %q", kind, what, d, r, date, rows)
			}
		}
		edit("year", "2019")
		seq, err := st.LatestChangeSeq(ctx)
		if err != nil {
			t.Fatal(err)
		}
		again[kind]("2019-05-01")
		want("another day", "2019-05-01", "year=2019 by user")
		if n := itemChangesSince(t, st, pid, seq); n != 1 {
			t.Errorf("%s: another day wrote %d item changes, want one", kind, n)
		}
		edit("date", "2019-03-01")
		again[kind]("2019-05-01")
		want("a date edited in the catalog alone", "2019-05-01", "year=2019 by user")
		again[kind]("2020-01-01")
		want("another year", "2020-01-01", "")
		again[kind]("")
		want("no date", "", "")
	}
	assertReleaseYearsHold(t, st)
}

// TestAProvidersDateKeepsItsDay: a catalog of audiobooks gives a release's whole date for its year.
// It goes in as the date, to be written to the file so, and stays until the file states one.
func TestAProvidersDateKeepsItsDay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct{ given, date, rows string }{
		{"2017-11-14T00:00:00.000Z", "2017-11-14", "date=2017-11-14 by audible"},
		{"2017", "2017", "year=2017 by audible"},
		{"soon", "", ""},
		{"0", "", ""},
		{"0000-00-00", "", ""},
	} {
		st, pids, again := datedKinds(t)
		again["book"]("")
		again["track"]("")
		pid := pids["book"]
		if err := st.ApplyItemFields(ctx, model.ItemFieldsEnrichment{ItemID: int64(scalarInt(t, st, "SELECT id FROM playable_item WHERE pid = ?", string(pid))),
			PID: pid, Matched: true, Provider: "other", Providers: map[string]string{"year": "audible", "publisher": "other"},
			Fields: map[string]string{"year": c.given, "publisher": "Tor"}}); err != nil {
			t.Fatal(err)
		}
		if err := st.ApplyAlbumFields(ctx, model.AlbumFieldsEnrichment{AlbumID: int64(scalarInt(t, st, "SELECT id FROM album")),
			PID: model.PID(scalarStr(t, st, "SELECT pid FROM album")), Matched: true, Provider: "audible", Fields: map[string]string{"year": c.given}}); err != nil {
			t.Fatal(err)
		}
		for _, when := range []string{"filled", "read again"} {
			for kind, pid := range pids {
				if d, r := dateOf(t, st, pid), dateRows(t, st, pid); d != c.date || r != c.rows {
					t.Errorf("%q, %s, %s: dated %q with %q, want %q with %q", c.given, kind, when, d, r, c.date, c.rows)
				}
				again[kind]("")
			}
		}
		rows, err := st.EnrichmentWriteback(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			fields := maps.Clone(r.Fields)
			delete(fields, "publisher")
			field, _, _ := strings.Cut(c.rows, "=")
			if c.rows == "" && len(fields) != 0 || c.rows != "" && !maps.Equal(fields, map[string]string{field: c.date}) {
				t.Errorf("%q: a file is owed %v, want its %s", c.given, fields, field)
			}
		}
		for kind := range pids {
			again[kind]("2018-01-02")
			if d, r := dateOf(t, st, pids[kind]), dateRows(t, st, pids[kind]); d != "2018-01-02" || r != "" {
				t.Errorf("%q, %s: a file stating its own date reads %q with %q", c.given, kind, d, r)
			}
		}
	}
}

// TestAnEmptyDateUnlockedIsLookedUpAgain: a date cleared and locked refuses a lookup's answer, which
// counts as given. The pass asks again once either name of it is unlocked.
func TestAnEmptyDateUnlockedIsLookedUpAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, field := range []string{"year", "date"} {
		st, pids, _ := datedKinds(t)
		book := pids["book"]
		id := int64(scalarInt(t, st, "SELECT id FROM playable_item WHERE pid = ?", string(book)))
		if err := st.EditItemFields(ctx, book, map[string]string{field: ""}, userAttr, model.LockOn.By(nil), model.ForceNone); err != nil {
			t.Fatal(err)
		}
		answer := model.ItemFieldsEnrichment{ItemID: id, PID: book, Matched: true, Provider: "audible", Fields: map[string]string{"year": "2017-11-14"}}
		if err := st.ApplyItemFields(ctx, answer); err != nil {
			t.Fatal(err)
		}
		if d := dateOf(t, st, book); d != "" {
			t.Errorf("%s: the locked date took %q", field, d)
		}
		marker := "SELECT COUNT(*) FROM entity_enrichment WHERE entity_type = 'fields' AND entity_id = ?"
		if n := scalarInt(t, st, marker, id); n != 1 {
			t.Fatalf("%s: %d markers, want the answer's", field, n)
		}
		if err := st.UnlockFields(ctx, book, field); err != nil {
			t.Fatal(err)
		}
		if n := scalarInt(t, st, marker, id); n != 0 {
			t.Errorf("%s: unlocked, and the book is not asked about again", field)
		}
	}
}

// TestALockOnEitherNameHoldsAFill: a provider fills a value that goes by two names, and the other is
// locked. The value stays out of the file as one locked under its own does, and a scan that sets
// locks aside keeps it over a file that states none.
func TestALockOnEitherNameHoldsAFill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	track := trackSpec{path: "/lib/Al/1.flac", essence: "e1", content: "c1", title: "Song", artist: "X", albumArt: "X", album: "Al"}
	book := bookSpec{path: "/lib/bk.m4b", essence: "eb", content: "cb", title: "Book", author: "Author"}
	pids := map[string]model.PID{"track": putTrack(t, st, lib.ID, track).ItemPID, "book": putBook(t, st, lib.ID, book).ItemPID}
	fill := map[string]map[string]string{"track": {"composer": "Nina"}, "book": {"narrator": "Nina", "year": "2017-11-14"}}
	for kind, pid := range pids {
		if err := st.ApplyItemFields(ctx, model.ItemFieldsEnrichment{ItemID: int64(scalarInt(t, st, "SELECT id FROM playable_item WHERE pid = ?", string(pid))),
			PID: pid, Matched: true, Provider: "audible", Fields: fill[kind]}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ApplyAlbumFields(ctx, model.AlbumFieldsEnrichment{AlbumID: int64(scalarInt(t, st, "SELECT id FROM album")),
		PID: model.PID(scalarStr(t, st, "SELECT pid FROM album")), Matched: true, Provider: "audible", Fields: map[string]string{"year": "2017-11-14"}}); err != nil {
		t.Fatal(err)
	}
	owed := func() int {
		t.Helper()
		rows, err := st.EnrichmentWriteback(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, r := range rows {
			n += len(r.Fields)
		}
		return n
	}
	if n := owed(); n != 4 {
		t.Fatalf("the files are owed %d values, want the four filled", n)
	}
	for kind, fields := range map[string][]string{"track": {"year", "credit.composer"}, "book": {"year", "credit.narrator"}} {
		if err := st.LockFields(ctx, pids[kind], userAttr, fields...); err != nil {
			t.Fatal(err)
		}
	}
	if n := owed(); n != 0 {
		t.Errorf("locked, the files are owed %d values, want none", n)
	}
	putTrack(t, st, lib.ID, track)
	putBook(t, st, lib.ID, book)
	for kind, pid := range pids {
		name := scalarStr(t, st, "SELECT COALESCE((SELECT composer FROM track t WHERE t.item_id = pi.id), (SELECT narrator FROM book b WHERE b.item_id = pi.id)) FROM playable_item pi WHERE pi.pid = ?", string(pid))
		if d := dateOf(t, st, pid); d != "2017-11-14" || name != "Nina" {
			t.Errorf("%s: read with locks set aside, dated %q by %q, want 2017-11-14 by Nina", kind, d, name)
		}
	}
	if err := st.UnlockFields(ctx, pids["book"], "date", "narrator"); err != nil {
		t.Fatal(err)
	}
	if n := owed(); n != 2 {
		t.Errorf("the book unlocked, its file is owed %d values, want its two", n)
	}
}

// datedBook puts a book of two parts, each dated a day of its own, with a put that reads a part again
// and a write of a date in one.
func datedBook(t *testing.T, days ...string) (st *Store, book model.PID, parts []model.PID, again func(part int), write func(part int, date string)) {
	t.Helper()
	st, lib := entityFixture(t)
	var specs []bookSpec
	for i, day := range days {
		specs = append(specs, bookSpec{path: fmt.Sprintf("/lib/Book/%d.mp3", i+1), essence: fmt.Sprintf("e%d", i), content: fmt.Sprintf("c%d", i),
			title: "Book", author: "Author", date: day, position: i + 1, preserveLocks: true})
		res := putBook(t, st, lib.ID, specs[i])
		book, parts = res.ItemPID, append(parts, res.FilePID)
	}
	again = func(part int) { putBook(t, st, lib.ID, specs[part]) }
	return st, book, parts, again, func(part int, date string) {
		t.Helper()
		f, err := st.FileByPID(context.Background(), parts[part])
		if err != nil {
			t.Fatal(err)
		}
		specs[part].content, specs[part].date = specs[part].content+"+", date
		if ok, err := st.UpdateFileStateIfUnchanged(context.Background(), model.FileStateUpdate{FilePID: f.PID, ExpectedSize: f.Size, ExpectedMTimeNS: f.MTimeNS,
			NewSize: f.Size, NewMTimeNS: f.MTimeNS, NewContentHash: specs[part].content, Date: &date}); err != nil || !ok {
			t.Fatalf("part %d: %v (err %v)", part+1, ok, err)
		}
	}
}

// TestAPartAWriteMissedOwesItsDate: the write of an approval reaches a book's first part and not its
// second, which goes on owing the date. Taken back it owes nothing, never having lost its own. Where the
// approval did reach it and the way back does not, it owes the date it had, which is not the book's.
func TestAPartAWriteMissedOwesItsDate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, book, parts, again, write := datedBook(t, "2019-03-08", "2019-03-15")
	edit := func(date string) {
		t.Helper()
		if err := st.EditItemFields(ctx, book, map[string]string{"date": date}, userAttr, model.LockOn.By(nil), model.ForceAll); err != nil {
			t.Fatal(err)
		}
	}
	want := func(what string, first, second bool, own string) {
		t.Helper()
		for _, when := range []string{"", ", read again"} {
			if when != "" {
				again(1)
				again(0)
			}
			for i, owes := range []bool{first, second} {
				if owed := owedOf(t, st, parts[i]); slices.Contains(owed, "date") != owes {
					t.Errorf("%s%s: part %d owes %v, want the date: %v", what, when, i+1, owed, owes)
				}
			}
			dates, err := st.FileDates(ctx, book)
			if err != nil || dates[parts[0]] != "" || dates[parts[1]] != own {
				t.Errorf("%s%s: the parts' own dates are %v (err %v), want the second's %q", what, when, dates, err, own)
			}
		}
	}
	edit("2021-05-02")
	want("approved", true, true, "")
	write(0, "2021-05-02")
	want("written to the first part", false, true, "")
	edit("2019-03-08")
	want("taken back", true, false, "2019-03-15")
	write(0, "2019-03-08")
	want("the first part written back", false, false, "2019-03-15")

	edit("2019-11-30")
	write(0, "2019-11-30")
	write(1, "2019-11-30")
	want("written to both", false, false, "")
	edit("2019-03-08")
	write(0, "2019-03-08")
	want("the first of them written back", false, true, "2019-03-15")
	write(1, "2019-03-15")
	want("both written back", false, false, "2019-03-15")
	assertVerifyClean(t, st)
}

// TestABooksYearIsItsFirstParts: the newest list places a book by the year of its first part, whatever a
// later one says and whichever was read last.
func TestABooksYearIsItsFirstParts(t *testing.T) {
	t.Parallel()
	for _, second := range []string{"2020-01-03", ""} {
		st, book, _, again, _ := datedBook(t, "2019-12-20", second)
		for _, part := range []int{0, 1} {
			assertReleaseYearsHold(t, st)
			if d := dateOf(t, st, book); d != "2019-12-20" {
				t.Errorf("beside a part dated %q the book is dated %q", second, d)
			}
			again(part)
		}
		assertReleaseYearsHold(t, st)
		assertVerifyClean(t, st)
	}
}

// TestACarvedTrackKeepsItsDate: a rip whose sheet cannot be read is put again from the tracks the
// catalog holds, day and all.
func TestACarvedTrackKeepsItsDate(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	rip := vtrackSpecInput(lib.ID, "/lib/Rip/rip.flac", "er", "cr", 1000, [][2]int64{{0, 300}, {300, 0}})
	for i := range rip.Tracks {
		rip.Tracks[i].Track.Year, rip.Tracks[i].Track.Date = 1997, "1997-05-21"
	}
	if _, err := st.PutScannedVirtualTracks(ctx, rip); err != nil {
		t.Fatal(err)
	}
	vts, err := st.VirtualTracksForPath(ctx, []byte("/lib/Rip/rip.flac"))
	if err != nil || len(vts) != 2 {
		t.Fatalf("%d tracks (err %v), want 2", len(vts), err)
	}
	if slices.ContainsFunc(vts, func(vt model.VirtualTrack) bool { return vt.Track.Date != "1997-05-21" || vt.Track.Year != 1997 }) {
		t.Errorf("the tracks read back dated %q and %q, want 1997-05-21", vts[0].Track.Date, vts[1].Track.Date)
	}
}
