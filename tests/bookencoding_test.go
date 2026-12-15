package tests

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/organize"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
)

// atRate is a part whose tags hold a title and nothing else, in MP3 frames at kbps whose
// fill derives from seed. Every rate's frames run as long, so the same seed at two rates is
// one part in two encodings.
func atRate(title string, kbps int, seed byte) testaudio.MP3Spec {
	return testaudio.MP3Spec{Title: title, Audio: testaudio.FramesAt(kbps, 20, seed)}
}

// reacquire plans parts handed over as other encodings of the parts of book, each of the
// part at the place it is given.
func reacquire(t *testing.T, ctx context.Context, lib *waxbin.Library, book model.PID, parts ...acquirePart) *waxbin.AcquiredUnitResult {
	t.Helper()
	dir := t.TempDir()
	files := make([]waxbin.AcquiredFile, len(parts))
	for i, p := range parts {
		path := filepath.Join(dir, fmt.Sprintf("again-%c.mp3", 'a'+i))
		writeFile(t, path, testaudio.BuildMP3FromSpec(p.spec))
		files[i] = waxbin.AcquiredFile{Path: path, Disc: p.disc, Part: p.part}
	}
	res, err := lib.ImportAcquiredUnit(ctx, files, model.KindBook, waxbin.AcquiredMeta{Book: &waxbin.AcquiredBook{PID: book, Encodings: true}})
	if err != nil {
		t.Fatalf("ImportAcquiredUnit: %v", err)
	}
	return res
}

// bookRates lists a book's files as "role@position:kb/s", parts first.
func bookRates(t *testing.T, ctx context.Context, lib *waxbin.Library, book model.PID) string {
	t.Helper()
	files, err := lib.ItemFiles(ctx, book)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		role := "part"
		if f.Role == "alternate" {
			role = "alt"
		}
		out = append(out, fmt.Sprintf("%s@%d:%d", role, f.Position, f.Bitrate))
	}
	return strings.Join(out, " ")
}

// organizeStill lists the files organize would leave where they are other than in place,
// with why.
func organizeStill(t *testing.T, ctx context.Context, lib *waxbin.Library) []string {
	t.Helper()
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{ProfileName: "waxbin-native"})
	if err != nil {
		t.Fatalf("PlanOrganize: %v", err)
	}
	var held []string
	for _, a := range plan.Actions {
		if a.Skip && a.Code != organize.HoldInPlace {
			held = append(held, filepath.Base(a.Src)+": "+a.Reason)
		}
	}
	return held
}

// trashFiles moves the book's files at kbps to the trash.
func trashFiles(t *testing.T, ctx context.Context, lib *waxbin.Library, book model.PID, kbps int) {
	t.Helper()
	files, err := lib.ItemFiles(ctx, book)
	if err != nil {
		t.Fatal(err)
	}
	var pids []model.PID
	for _, f := range files {
		if f.Bitrate == kbps {
			pids = append(pids, f.FilePID)
		}
	}
	plan, err := lib.PlanDeleteFiles(ctx, pids, model.DeleteTrash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ApplyDelete(ctx, plan); err != nil {
		t.Fatal(err)
	}
}

// TestABookAcquiredAgainAtAHigherBitRatePlaysTheBetterFiles: a 64 kb/s MP3 book acquired
// again at 128 kb/s, each file given the place of the part it encodes, keeps its parts: each
// new file pairs with its part and plays in its place, the book keeping its pid, length and
// place in it, through a forced scan; once the host trashes the lesser files the book plays
// the better ones alone, and organize gives them the parts' names.
func TestABookAcquiredAgainAtAHigherBitRatePlaysTheBetterFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	acquireBook(t, ctx, lib, dune, acquirePart{spec: atRate("One", 64, 1), part: 1}, acquirePart{spec: atRate("Two", 64, 2), part: 2},
		acquirePart{spec: atRate("Three", 64, 3), part: 3})
	book := acquiredBook(t, ctx, lib, 3).PID
	if err := lib.Playback().Checkpoint(ctx, "", book, 700, nil); err != nil {
		t.Fatal(err)
	}
	before, err := lib.Book(ctx, book)
	if err != nil {
		t.Fatal(err)
	}
	// Part two's file names its book and place itself, as a better download's tags may.
	two := atRate("Two", 128, 2)
	two.Album, two.Artist, two.AlbumArtist, two.Track, two.TrackTotal = "Dune", "Frank Herbert", "Frank Herbert", 2, 3
	res := reacquire(t, ctx, lib, book, acquirePart{spec: atRate("One", 128, 1), part: 1},
		acquirePart{spec: two, part: 2}, acquirePart{spec: atRate("Three", 128, 3), part: 3})
	for _, a := range res.Plan.Actions {
		if a.Outcome != inbox.OutcomeImport || !a.Alternate || a.Assign == nil || !a.Assign.Encoding || !strings.HasSuffix(a.RelDst, " (2).mp3") {
			t.Errorf("%s: %s %q alternate %v assign %+v, want an encoding of its part named beside it", filepath.Base(a.Src), a.Outcome, a.RelDst, a.Alternate, a.Assign)
		}
	}
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Imported != 3 {
		t.Fatalf("apply = %+v (err %v), want three imported", rep, err)
	}
	for _, f := range rep.Files {
		if f.ItemPID != book || f.Verdict != scan.VerdictJoined {
			t.Errorf("%s: %s %s, want it taking its part's place in %s", filepath.Base(f.Path), f.ItemPID, f.Verdict, book)
		}
	}
	check := func(when string) {
		t.Helper()
		if got := bookRates(t, ctx, lib, book); got != "part@1:128 part@2:128 part@3:128 alt@1:64 alt@2:64 alt@3:64" {
			t.Errorf("%s: files %s, want the 128 kb/s parts and the 64 kb/s their alternates", when, got)
		}
		d, err := lib.Book(ctx, book)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(chapterTitles(t, ctx, lib, book), ","); got != "One,Two,Three" || d.TotalDurationMS != before.TotalDurationMS {
			t.Errorf("%s: parts read %s over %d ms, want One,Two,Three over %d", when, got, d.TotalDurationMS, before.TotalDurationMS)
		}
		if st, err := lib.Playback().State(ctx, "", book); err != nil || st.PositionMS != 700 {
			t.Errorf("%s: play state = %+v (err %v), want it at 700 ms", when, st, err)
		}
	}
	check("imported")
	if moves, held := organizeMoves(t, ctx, lib), organizeStill(t, ctx, lib); len(moves)+len(held) != 0 {
		t.Errorf("organize after the import would move %v and hold %v", moves, held)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	check("after a forced scan")
	verifyClean(t, ctx, lib)

	trashFiles(t, ctx, lib, book, 64)
	if got := bookRates(t, ctx, lib, book); got != "part@1:128 part@2:128 part@3:128" {
		t.Errorf("after the trash: files %s, want the 128 kb/s parts alone", got)
	}
	moves := organizeMoves(t, ctx, lib)
	if len(moves) != 3 || !strings.HasSuffix(moves[0], "Dune - 01.mp3") {
		t.Errorf("organize after the trash would move %v, want each part to its own name", moves)
	}
	verifyClean(t, ctx, lib)
}

// TestABookAcquiredAgainAtALowerBitRateStandsInForItsParts: files acquired again at a lower
// bit rate wait as their parts' alternates, and when the host trashes the parts each takes
// its part's place, the book keeping every part.
func TestABookAcquiredAgainAtALowerBitRateStandsInForItsParts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	acquireBook(t, ctx, lib, dune, acquirePart{spec: atRate("One", 128, 1), part: 1}, acquirePart{spec: atRate("Two", 128, 2), part: 2},
		acquirePart{spec: atRate("Three", 128, 3), part: 3})
	book := acquiredBook(t, ctx, lib, 3).PID
	res := reacquire(t, ctx, lib, book, acquirePart{spec: atRate("One", 32, 1), part: 1},
		acquirePart{spec: atRate("Two", 32, 2), part: 2}, acquirePart{spec: atRate("Three", 32, 3), part: 3})
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Imported != 3 {
		t.Fatalf("apply = %+v (err %v), want three imported", rep, err)
	}
	for _, f := range rep.Files {
		if f.ItemPID != book || f.Verdict != scan.VerdictCopy {
			t.Errorf("%s: %s %s, want it the alternate of its part in %s", filepath.Base(f.Path), f.ItemPID, f.Verdict, book)
		}
	}
	trashFiles(t, ctx, lib, book, 128)
	if got := bookRates(t, ctx, lib, book); got != "part@1:32 part@2:32 part@3:32" {
		t.Errorf("after the trash: files %s, want the 32 kb/s files in the parts' places", got)
	}
	if got := strings.Join(chapterTitles(t, ctx, lib, book), ","); got != "One,Two,Three" {
		t.Errorf("after the trash: parts read %s, want One,Two,Three", got)
	}
	verifyClean(t, ctx, lib)
}

// TestAnEncodingOfAnotherLengthHoldsItsBook: a file given the place of a part it does not
// run as long as is held, and the book's other files with it, so nothing lands.
func TestAnEncodingOfAnotherLengthHoldsItsBook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	acquireBook(t, ctx, lib, dune, acquirePart{spec: atRate("One", 64, 1), part: 1}, acquirePart{spec: atRate("Two", 64, 2), part: 2},
		acquirePart{spec: atRate("Three", 64, 3), part: 3})
	book := acquiredBook(t, ctx, lib, 3).PID
	longer := testaudio.MP3Spec{Title: "Two", Audio: testaudio.FramesAt(128, 80, 2)}
	res := reacquire(t, ctx, lib, book, acquirePart{spec: atRate("One", 128, 1), part: 1}, acquirePart{spec: longer, part: 2},
		acquirePart{spec: atRate("Three", 128, 3), part: 3})
	for i, want := range []inbox.HoldCode{inbox.HoldBook, inbox.HoldPlaceTaken, inbox.HoldBook} {
		if f := res.Files[i]; f.Outcome != inbox.OutcomeQuarantine || f.Code != want {
			t.Errorf("file %d: %s %s, want it held %s", i+1, f.Outcome, f.Code, want)
		}
	}
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 0 {
		t.Errorf("apply = %+v (err %v), want nothing imported", rep, err)
	}
	if got := bookRates(t, ctx, lib, book); got != "part@1:64 part@2:64 part@3:64" {
		t.Errorf("files %s, want the book as it stood", got)
	}
}

// TestAnEncodingWhereNoPartStandsIsThePart: a file given a place the book holds no part at
// fills it, beside the files that pair with the parts that stand.
func TestAnEncodingWhereNoPartStandsIsThePart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	acquireBook(t, ctx, lib, dune, acquirePart{spec: atRate("One", 64, 1), part: 1}, acquirePart{spec: atRate("Three", 64, 3), part: 3})
	book := acquiredBook(t, ctx, lib, 2).PID
	res := reacquire(t, ctx, lib, book, acquirePart{spec: atRate("One", 128, 1), part: 1},
		acquirePart{spec: atRate("Two", 128, 2), part: 2}, acquirePart{spec: atRate("Three", 128, 3), part: 3})
	for i, a := range res.Plan.Actions {
		if want := filepath.Base(a.Src) != "again-b.mp3"; a.Outcome != inbox.OutcomeImport || a.Alternate != want {
			t.Errorf("action %d %s: %s alternate %v, want alternate %v", i, filepath.Base(a.Src), a.Outcome, a.Alternate, want)
		}
	}
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 3 {
		t.Fatalf("apply = %+v (err %v), want three imported", rep, err)
	}
	if got := bookRates(t, ctx, lib, book); got != "part@1:128 part@2:128 part@3:128 alt@1:64 alt@3:64" {
		t.Errorf("files %s, want part two filled and the others paired", got)
	}
	if got := strings.Join(chapterTitles(t, ctx, lib, book), ","); got != "One,Two,Three" {
		t.Errorf("parts read %s, want One,Two,Three", got)
	}
	verifyClean(t, ctx, lib)
}

// TestAnEncodingImportNamesItsBookAndParts: encodings name their book by its pid, and each
// file of a book of several parts the part it encodes.
func TestAnEncodingImportNamesItsBookAndParts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	acquireBook(t, ctx, lib, dune, acquirePart{spec: atRate("One", 64, 1), part: 1}, acquirePart{spec: atRate("Two", 64, 2), part: 2})
	book := acquiredBook(t, ctx, lib, 2).PID
	path := filepath.Join(t.TempDir(), "again.mp3")
	writeFile(t, path, testaudio.BuildMP3FromSpec(atRate("One", 128, 1)))
	for name, c := range map[string]struct {
		book waxbin.AcquiredBook
		part int
	}{
		"by title":  {waxbin.AcquiredBook{Title: "Dune", Author: "Frank Herbert", Encodings: true}, 1},
		"no number": {waxbin.AcquiredBook{PID: book, Encodings: true}, 0},
	} {
		_, err := lib.ImportAcquiredUnit(ctx, []waxbin.AcquiredFile{{Path: path, Part: c.part}}, model.KindBook,
			waxbin.AcquiredMeta{Book: &c.book})
		if !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("%s: err = %v, want it refused as invalid", name, err)
		}
	}
}

// TestAPairedEncodingComesBackFromTheTrash: a lesser encoding trashed and restored pairs with
// its part again, and a better one trashed hands its place to the lesser and takes it back
// when restored, whichever of them the host's word names.
func TestAPairedEncodingComesBackFromTheTrash(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	acquireBook(t, ctx, lib, dune, acquirePart{spec: atRate("One", 64, 1), part: 1}, acquirePart{spec: atRate("Two", 64, 2), part: 2})
	book := acquiredBook(t, ctx, lib, 2).PID
	res := reacquire(t, ctx, lib, book, acquirePart{spec: atRate("One", 128, 1), part: 1}, acquirePart{spec: atRate("Two", 128, 2), part: 2})
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 2 {
		t.Fatalf("apply = %+v (err %v), want two imported", rep, err)
	}
	const paired = "part@1:128 part@2:128 alt@1:64 alt@2:64"
	restore := func(kbps int, want, when string) {
		t.Helper()
		trashFiles(t, ctx, lib, book, kbps)
		if got := bookRates(t, ctx, lib, book); got != want {
			t.Errorf("%s trashed: files %s, want %s", when, got, want)
		}
		entries, err := lib.Trash(ctx, false, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if err := lib.RestoreTrash(ctx, e.PID); err != nil {
				t.Fatal(err)
			}
		}
		if got := bookRates(t, ctx, lib, book); got != paired {
			t.Errorf("%s restored: files %s, want %s", when, got, paired)
		}
	}
	restore(64, "part@1:128 part@2:128", "the lesser")
	restore(128, "part@1:64 part@2:64", "the better")
	verifyClean(t, ctx, lib)
}

// TestAOneFileBookAcquiredAgainNamesNoPart: a file handed over with no part encodes a
// one-file book's only part, which stands at no number, and lands under the book's own name
// beside it, where organize leaves it while the lesser file stays.
func TestAOneFileBookAcquiredAgainNamesNoPart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	acquireBook(t, ctx, lib, waxbin.AcquiredBook{Title: "Dune", Author: "Frank Herbert"}, acquirePart{spec: atRate("Dune", 64, 1)})
	book := acquiredBook(t, ctx, lib, 1).PID
	res := reacquire(t, ctx, lib, book, acquirePart{spec: atRate("Dune", 128, 1)})
	if a := res.Plan.Actions[0]; a.Outcome != inbox.OutcomeImport || !a.Alternate || filepath.Base(a.RelDst) != "Dune (2).mp3" {
		t.Fatalf("planned %s to %q alternate %v, want the book's own name beside its part", a.Outcome, a.RelDst, a.Alternate)
	}
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 1 {
		t.Fatalf("apply = %+v (err %v), want it imported", rep, err)
	}
	if got := bookRates(t, ctx, lib, book); got != "part@0:128 alt@0:64" {
		t.Errorf("files %s, want the 128 kb/s file the part and the 64 kb/s its alternate", got)
	}
	if moves, held := organizeMoves(t, ctx, lib), organizeStill(t, ctx, lib); len(moves)+len(held) != 0 {
		t.Errorf("organize after the import would move %v and hold %v", moves, held)
	}
	trashFiles(t, ctx, lib, book, 64)
	if moves := organizeMoves(t, ctx, lib); len(moves) != 1 || !strings.HasSuffix(moves[0], string(filepath.Separator)+"Dune.mp3") {
		t.Errorf("organize after the trash would move %v, want the part to the book's own name", moves)
	}
	verifyClean(t, ctx, lib)
}

// TestAnEncodingOfABookWithAnUnnumberedPartNamesItsPlace: a one-file book's part stands at
// no number, so a file given a numbered place under it encodes no part of the book; it is
// held, rather than landing as another part that would play the book twice, as is a book
// downloaded again in parts.
func TestAnEncodingOfABookWithAnUnnumberedPartNamesItsPlace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	acquireBook(t, ctx, lib, waxbin.AcquiredBook{Title: "Dune", Author: "Frank Herbert"}, acquirePart{spec: atRate("Dune", 64, 1)})
	book := acquiredBook(t, ctx, lib, 1).PID
	for name, parts := range map[string][]acquirePart{
		"numbered":    {{spec: atRate("Dune", 128, 1), part: 1}},
		"split again": {{spec: atRate("One", 128, 11), part: 1}, {spec: atRate("Two", 128, 12), part: 2}},
	} {
		res := reacquire(t, ctx, lib, book, parts...)
		for i, f := range res.Files {
			if f.Outcome != inbox.OutcomeQuarantine || f.Code != inbox.HoldNoPart && f.Code != inbox.HoldBook {
				t.Errorf("%s: file %d %s %s, want it held", name, i+1, f.Outcome, f.Code)
			}
		}
		if res.Files[0].Code != inbox.HoldNoPart {
			t.Errorf("%s: first file held %s, want %s", name, res.Files[0].Code, inbox.HoldNoPart)
		}
		if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 0 {
			t.Errorf("%s: apply = %+v (err %v), want nothing imported", name, rep, err)
		}
	}
	if got := bookRates(t, ctx, lib, book); got != "part@0:64" {
		t.Errorf("files %s, want the book as it stood", got)
	}
}

// TestAPairedEncodingStaysPairedWhenItsPartIsFiledAgain: a host filing the better encoding
// of a part again, at its own place or at another, keeps the pair: the lesser file goes with
// it, a root added back brings each pair back as one part, and trashing the better files
// leaves the lesser ones playing every part where it now stands.
func TestAPairedEncodingStaysPairedWhenItsPartIsFiledAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	native := config.Root{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}
	managed, err := lib.AddRoot(ctx, native)
	if err != nil {
		t.Fatal(err)
	}
	acquireBook(t, ctx, lib, dune, acquirePart{spec: atRate("One", 64, 1), part: 1}, acquirePart{spec: atRate("Two", 64, 2), part: 2},
		acquirePart{spec: atRate("Three", 64, 3), part: 3})
	book := acquiredBook(t, ctx, lib, 3).PID
	res := reacquire(t, ctx, lib, book, acquirePart{spec: atRate("One", 128, 1), part: 1},
		acquirePart{spec: atRate("Two", 128, 2), part: 2}, acquirePart{spec: atRate("Three", 128, 3), part: 3})
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 3 {
		t.Fatalf("apply = %+v (err %v), want three imported", rep, err)
	}
	better := func(position int) model.PID {
		t.Helper()
		files, err := lib.ItemFiles(ctx, book)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if f.Bitrate == 128 && f.Position == position {
				return f.FilePID
			}
		}
		t.Fatalf("no 128 kb/s file at %d", position)
		return ""
	}
	if _, err := lib.AssignBookParts(ctx, []waxbin.BookPartChange{{FilePID: better(2), BookPID: book, Part: 2}}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.AssignBookParts(ctx, []waxbin.BookPartChange{{FilePID: better(3), BookPID: book, Part: 4}}); err != nil {
		t.Fatal(err)
	}
	const paired = "part@1:128 part@2:128 part@4:128 alt@1:64 alt@2:64 alt@4:64"
	if got := bookRates(t, ctx, lib, book); got != paired {
		t.Errorf("filed again: files %s, want %s", got, paired)
	}
	if _, err := lib.RemoveRoot(ctx, managed.PID, waxbin.RemoveRootOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.AddRoot(ctx, native); err != nil {
		t.Fatal(err)
	}
	scanLib(t, ctx, lib)
	if got := bookRates(t, ctx, lib, book); got != paired {
		t.Errorf("after the root came back: files %s, want %s", got, paired)
	}
	trashFiles(t, ctx, lib, book, 128)
	if got := bookRates(t, ctx, lib, book); got != "part@1:64 part@2:64 part@4:64" {
		t.Errorf("after the trash: files %s, want the 64 kb/s files in every place", got)
	}
	verifyClean(t, ctx, lib)
}
