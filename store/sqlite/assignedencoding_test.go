package sqlite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// mp3Part is the put of part pos of "Dune" as an MP3 at kbps, which a host assigned as
// another encoding of the part at pos when encoding is set.
func mp3Part(libID int64, path, essence string, pos, kbps int, durationMS int64, encoding bool) model.PutScannedBookInput {
	in := encodedPart(libID, path, essence, "mp3", pos, durationMS)
	in.File.Bitrate = kbps
	if encoding {
		in.Assigned = &model.AssignedPlace{Position: new(pos), Encoding: true}
	}
	return in
}

// putParts puts each part in order and returns the book and each part's file.
func putParts(t *testing.T, st *Store, ins ...model.PutScannedBookInput) (model.PID, []model.PID) {
	t.Helper()
	var book model.PID
	files := make([]model.PID, len(ins))
	for i, in := range ins {
		res, err := st.PutScannedBook(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		book, files[i] = res.ItemPID, res.FilePID
	}
	return book, files
}

// edgesOf maps each file of a book to its edge.
func edgesOf(t *testing.T, st *Store, book model.PID) map[model.PID]model.ItemFileRef {
	t.Helper()
	refs, err := st.ItemFiles(context.Background(), book)
	if err != nil {
		t.Fatal(err)
	}
	out := map[model.PID]model.ItemFileRef{}
	for _, r := range refs {
		out[r.FilePID] = r
	}
	return out
}

// TestAnAssignedEncodingInOneCodecPairsWithItsPart: two MP3s of a part at two bit rates are
// two parts by their tags alone, and one part with its other encoding once a host assigned
// either as an encoding of the part, whichever is read first: the better plays, the lesser
// waits as its alternate, named in its diagnostic, and the book runs as long as before.
func TestAnAssignedEncodingInOneCodecPairsWithItsPart(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name               string
		assignOld, newLast bool
	}{{"new assigned, read last", false, true}, {"new assigned, read first", false, false}, {"old assigned, read first", true, false}} {
		st, _ := entityFixture(t)
		ctx := context.Background()
		lib, file := diskLibrary(t, st)
		one := mp3Part(lib.ID, file("Dune/01.mp3", "1"), "ae-1", 1, 64, 1000, false)
		old := mp3Part(lib.ID, file("Dune/02.mp3", "2"), "ae-2", 2, 64, 2000, c.assignOld)
		better := mp3Part(lib.ID, file("Dune/02 (2).mp3", "2b"), "ae-2b", 2, 128, 2004, !c.assignOld)
		order := []model.PutScannedBookInput{one, old, better}
		if !c.newLast {
			order = []model.PutScannedBookInput{one, better, old}
		}
		book, _ := putParts(t, st, order...)
		refs, err := st.ItemFiles(ctx, book)
		if err != nil {
			t.Fatal(err)
		}
		if len(refs) != 3 || refs[1].DisplayPath != string(better.File.Path) || refs[1].Role != "part" ||
			refs[2].DisplayPath != string(old.File.Path) || refs[2].Role != "alternate" || refs[2].Position != 2 {
			t.Fatalf("%s: edges = %+v, want the 128 kb/s part two and the 64 kb/s its alternate", c.name, refs)
		}
		if refs[1].Assigned == c.assignOld || refs[2].Assigned != c.assignOld {
			t.Errorf("%s: assigned part %v alternate %v, want the assigned file marked", c.name, refs[1].Assigned, refs[2].Assigned)
		}
		if d, err := st.BookByPID(ctx, book); err != nil || len(d.Files) != 2 || d.TotalDurationMS != 3004 {
			t.Errorf("%s: book = %+v (err %v), want two parts over 3004 ms", c.name, d, err)
		}
		ds, err := st.FileDiagnostics(ctx, model.DiagnosticFilter{FilePID: refs[2].FilePID, Code: model.DiagAlternateEncoding})
		if err != nil || len(ds) != 1 || ds[0].Detail != string(better.File.Path) {
			t.Errorf("%s: alternate diagnostics = %+v (err %v), want one naming part two", c.name, ds, err)
		}
		assertVerifyClean(t, st)
	}

	st, _ := entityFixture(t)
	lib, file := diskLibrary(t, st)
	book, _ := putParts(t, st, mp3Part(lib.ID, file("Dune/02.mp3", "2"), "au-2", 2, 64, 2000, false),
		mp3Part(lib.ID, file("Dune/02 (2).mp3", "2b"), "au-2b", 2, 128, 2004, false))
	if d, err := st.BookByPID(context.Background(), book); err != nil || len(d.Files) != 2 {
		t.Errorf("unassigned: book = %+v (err %v), want two parts", d, err)
	}
}

// TestACopyNamedEncodingPairsWithItsPart: in a managed library a file in one codec named as
// the copy of a part at its place (model.CopyNamed) is that part's other encoding when the
// two run as long, as a host's word makes it, whichever is read first: the better plays and
// the arriving file keeps the word for later reads, as the import recorded it before the
// catalog was made again, so the lesser stands in when the better leaves. The word holds
// nothing else: no assignment a scan applies, and no identity held. Names that are no
// copies, another length or an in-place library leave two parts.
func TestACopyNamedEncodingPairsWithItsPart(t *testing.T) {
	t.Parallel()
	type file struct {
		rel, codec string
		kbps       int
		ms         int64
	}
	for _, c := range []struct {
		name  string
		mode  model.Mode
		files []file
		want  string // the files' roles in put order, "part" the better playing
	}{
		{"marked, read last", model.ModeManaged, []file{{"Dune - 01.mp3", "mp3", 64, 1000}, {"Dune - 01 (2).mp3", "mp3", 128, 1004}}, "alternate part"},
		{"marked, read first", model.ModeManaged, []file{{"Dune - 01 (2).mp3", "mp3", 128, 1004}, {"Dune - 01.mp3", "mp3", 64, 1000}}, "part alternate"},
		{"three", model.ModeManaged, []file{{"Dune - 01.mp3", "mp3", 64, 1000}, {"Dune - 01 (2).mp3", "mp3", 128, 1004},
			{"Dune - 01 (3).mp3", "mp3", 32, 998}}, "alternate part alternate"},
		{"another extension", model.ModeManaged, []file{{"Dune.m4a", "aac", 64, 1000}, {"Dune.m4b", "aac", 128, 1004}}, "alternate part"},
		{"no copy name", model.ModeManaged, []file{{"Dune - 01.mp3", "mp3", 64, 1000}, {"Dune - 01 (1).mp3", "mp3", 128, 1004}}, "part part"},
		{"another length", model.ModeManaged, []file{{"Dune - 01.mp3", "mp3", 64, 1000}, {"Dune - 01 (2).mp3", "mp3", 128, 60000}}, "part part"},
		{"in place", model.ModeInPlace, []file{{"Dune - 01.mp3", "mp3", 64, 1000}, {"Dune - 01 (2).mp3", "mp3", 128, 1004}}, "part part"},
	} {
		st, _ := entityFixture(t)
		ctx := context.Background()
		lib, write := diskLibraryIn(t, st, c.mode)
		ins := make([]model.PutScannedBookInput, len(c.files))
		for i, f := range c.files {
			essence := fmt.Sprintf("cn-%d", i)
			ins[i] = encodedPart(lib.ID, write(filepath.Join("Dune", f.rel), essence), essence, f.codec, 1, f.ms)
			ins[i].File.Bitrate = f.kbps
		}
		book, files := putParts(t, st, ins...)
		edges := edgesOf(t, st, book)
		paired := strings.Contains(c.want, "alternate")
		var roles []string
		for i, f := range files {
			role := edges[f].Role
			if role == "primary" {
				role = "part"
			}
			roles = append(roles, role)
			word := scalarInt(t, st, "SELECT COALESCE((SELECT encoding FROM assigned_part WHERE essence_hash = ?), 0)", ins[i].File.EssenceHash)
			if (word == namedEncoding) != (paired && i > 0) {
				t.Errorf("%s: %s holds word %d, want it on each file that arrived to pair", c.name, c.files[i].rel, word)
			}
			ap, err := st.AssignedPart(ctx, ins[i].File.Path, ins[i].File.EssenceHash, "")
			if err != nil || ap != nil || edges[f].Assigned {
				t.Errorf("%s: %s assigned %+v (edge %v, err %v), want no assignment a scan applies", c.name, c.files[i].rel, ap, edges[f].Assigned, err)
			}
		}
		if got := strings.Join(roles, " "); got != c.want {
			t.Errorf("%s: roles %s, want %s", c.name, got, c.want)
		}
		if d, err := st.BookByPID(ctx, book); err != nil || d.IdentityHeld {
			t.Errorf("%s: book identity held %v (err %v), want it free", c.name, d.IdentityHeld, err)
		}
		assertVerifyClean(t, st)
		if !paired {
			continue
		}
		for i, f := range files {
			if edges[f].Role == "primary" {
				if _, err := st.DetachFile(ctx, f, model.ArchivePermanent, ""); err != nil {
					t.Fatal(err)
				}
				if refs, err := st.ItemFiles(ctx, book); err != nil || len(refs) == 0 || refs[0].Role != "primary" || refs[0].Position != 1 {
					t.Errorf("%s: after %s left, files = %+v (err %v), want another encoding standing in", c.name, c.files[i].rel, refs, err)
				}
			}
		}
	}
}

// TestAnAssignedEncodingOfAnotherLengthIsAPart: a host's word pairs a file with its part only
// when the two run as long.
func TestAnAssignedEncodingOfAnotherLengthIsAPart(t *testing.T) {
	t.Parallel()
	st, _ := entityFixture(t)
	lib, file := diskLibrary(t, st)
	book, _ := putParts(t, st, mp3Part(lib.ID, file("Dune/01.mp3", "1"), "al-1", 1, 64, 1000, false),
		mp3Part(lib.ID, file("Dune/01 (2).mp3", "1b"), "al-1b", 1, 128, 60000, true))
	if d, err := st.BookByPID(context.Background(), book); err != nil || len(d.Files) != 2 {
		t.Errorf("book = %+v (err %v), want two parts", d, err)
	}
}

// TestAnAssignedEncodingTakesItsLostPartsPlace: a lesser encoding a host assigned waits as
// the part's alternate, and takes the part's place when the part leaves the book, deleted
// or gone from disk, where an MP3 of another bit rate the tags alone pair with nothing would
// leave the place empty.
func TestAnAssignedEncodingTakesItsLostPartsPlace(t *testing.T) {
	t.Parallel()
	for _, gone := range []bool{false, true} {
		st, _ := entityFixture(t)
		ctx := context.Background()
		lib, file := diskLibrary(t, st)
		part := mp3Part(lib.ID, file("Dune/01.mp3", "1"), "at-1", 1, 128, 1000, false)
		book, files := putParts(t, st, part, mp3Part(lib.ID, file("Dune/01 (2).mp3", "1s"), "at-1s", 1, 32, 996, true))
		if e := edgesOf(t, st, book)[files[1]]; e.Role != "alternate" || !e.Assigned {
			t.Fatalf("gone %v: the 32 kb/s file = %+v, want an assigned alternate", gone, e)
		}
		if gone {
			if err := os.Remove(string(part.File.Path)); err != nil {
				t.Fatal(err)
			}
			if _, err := st.MarkFilesMissing(ctx, []model.PID{files[0]}); err != nil {
				t.Fatal(err)
			}
		} else if _, err := st.DetachFile(ctx, files[0], model.ArchivePermanent, ""); err != nil {
			t.Fatal(err)
		}
		refs, err := st.ItemFiles(ctx, book)
		if err != nil || len(refs) != 1 || refs[0].FilePID != files[1] || refs[0].Role != "primary" || refs[0].Position != 1 {
			t.Errorf("gone %v: edges = %+v (err %v), want the 32 kb/s file in the part's place", gone, refs, err)
		}
	}
}

// TestAPartYieldsToAnAssignedEncodingOnDisk: an encoding a host assigned, read while its part
// was away, waits as an alternate, and the part read again yields its place to it when it is
// the better one.
func TestAPartYieldsToAnAssignedEncodingOnDisk(t *testing.T) {
	t.Parallel()
	st, _ := entityFixture(t)
	ctx := context.Background()
	lib, file := diskLibrary(t, st)
	old := mp3Part(lib.ID, file("Dune/01.mp3", "1"), "ay-1", 1, 64, 1000, false)
	book, files := putParts(t, st, old)
	if err := os.Remove(string(old.File.Path)); err != nil {
		t.Fatal(err)
	}
	if out, err := st.PutScannedBook(ctx, mp3Part(lib.ID, file("Dune/01 (2).mp3", "1b"), "ay-1b", 1, 128, 1000, true)); err != nil || !out.AttachedAsCopy {
		t.Fatalf("the 128 kb/s file = %+v (err %v), want it waiting as an alternate while its part is away", out, err)
	}
	moved := file("Moved/01.mp3", "1")
	old.File.Path, old.File.DisplayPath = []byte(moved), moved
	if _, err := st.PutScannedBook(ctx, old); err != nil {
		t.Fatal(err)
	}
	if e := edgesOf(t, st, book)[files[0]]; e.Role != "alternate" {
		t.Errorf("the 64 kb/s part read again = %+v, want it the alternate of the 128 kb/s file", e)
	}
}

// TestAnAssignedEncodingIsRecorded: the row an encoding's put records says so, and the place a
// host gives it reads back with that; a later assignment in the same book leaves the word
// standing, and one into another book drops it.
func TestAnAssignedEncodingIsRecorded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := entityFixture(t)
	lib, file := diskLibrary(t, st)
	in := mp3Part(lib.ID, file("Dune/01.mp3", "1"), "ar-1", 1, 128, 1000, true)
	putParts(t, st, in)
	encoding := func() bool {
		t.Helper()
		ap, err := st.AssignedPart(ctx, in.File.Path, "ar-1", "")
		if err != nil || ap == nil || ap.Position == nil || *ap.Position != 1 {
			t.Fatalf("assigned part = %+v (err %v), want one at 1", ap, err)
		}
		return ap.Encoding
	}
	if !encoding() {
		t.Fatal("assigned part is no encoding, want one")
	}
	in.Assigned.Encoding = false
	putParts(t, st, in)
	if !encoding() {
		t.Error("filed again in its book, the audio is no encoding, want the word standing")
	}
	other := bookSpecInput(lib.ID, bookSpec{path: file("Children/01.mp3", "c"), essence: "ar-c", content: "ar-c-bytes",
		title: "Children of Dune", author: "Frank Herbert", position: 1, durationMS: 3000})
	putParts(t, st, other)
	in.Item.Title, in.Item.IdentityKey = other.Item.Title, other.Item.IdentityKey
	in.Assigned.Position = new(2)
	putParts(t, st, in)
	ap, err := st.AssignedPart(ctx, in.File.Path, "ar-1", "")
	if err != nil || ap == nil || ap.Book.Title != "Children of Dune" || ap.Encoding {
		t.Errorf("filed into another book: assigned part = %+v (err %v), want that book's part, no encoding", ap, err)
	}
}

// TestAMovedPartTakesItsEncodingAlong: a part read again at another place in its book, as a
// retag of its number moves it, takes the other encoding it held at the old place along, so
// the two stay one part, while a part of another length left there stays.
func TestAMovedPartTakesItsEncodingAlong(t *testing.T) {
	t.Parallel()
	st, _ := entityFixture(t)
	lib, file := diskLibrary(t, st)
	flac := encodedPart(lib.ID, file("Dune/02.flac", "f"), "mv-flac", "flac", 2, 1000)
	book, files := putParts(t, st,
		encodedPart(lib.ID, file("Dune/01.flac", "1"), "mv-1", "flac", 1, 3000), flac,
		encodedPart(lib.ID, file("Dune/02.mp3", "m"), "mv-mp3", "mp3", 2, 1000),
		encodedPart(lib.ID, file("Dune/02 other.mp3", "o"), "mv-other", "mp3", 2, 60000))
	if e := edgesOf(t, st, book)[files[2]]; e.Role != "alternate" || e.Position != 2 {
		t.Fatalf("the MP3 = %+v, want part two's alternate", e)
	}
	flac.Position = 4
	putParts(t, st, flac)
	edges := edgesOf(t, st, book)
	if e := edges[files[1]]; e.Role == "alternate" || e.Position != 4 {
		t.Errorf("the FLAC = %+v, want the part at 4", e)
	}
	if e := edges[files[2]]; e.Role != "alternate" || e.Position != 4 {
		t.Errorf("the MP3 = %+v, want the FLAC's alternate at 4", e)
	}
	if e := edges[files[3]]; e.Role == "alternate" || e.Position != 2 {
		t.Errorf("the other MP3 = %+v, want a part left at 2", e)
	}
}
