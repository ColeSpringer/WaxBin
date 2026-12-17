package organize

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/store/sqlite"
)

// bookPlan plans the book pid under the native layout and maps each action by the base name
// of its source.
func bookPlan(t *testing.T, o *Organizer, st *sqlite.Store, lib *model.Library, pid model.PID) map[string]Action {
	t.Helper()
	v, err := st.ItemByPID(context.Background(), pid)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Action{}
	for _, a := range planFor(t, o, lib, nativeProfile, v).Actions {
		out[filepath.Base(a.Src)] = a
	}
	return out
}

// TestABooksAlternateFollowsItsPart: a book part's other file in the part's own folder moves
// with the part to the first copy name beside it, under its own extension (the part's own
// name when that is free), and marks its move an alternate's.
func TestABooksAlternateFollowsItsPart(t *testing.T) {
	t.Parallel()
	o, st, lib := holdLib(t)
	book := holdBookPart(t, st, lib, filepath.Join("in", "one.mp3"), "e-1", 1)
	holdBookPart(t, st, lib, filepath.Join("in", "two.mp3"), "e-2", 2)
	holdBookPart(t, st, lib, filepath.Join("in", "one (2).mp3"), "e-1", 1)
	holdBookPart(t, st, lib, filepath.Join("in", "two.m4b"), "e-2", 2)
	dir := filepath.Join("Frank Herbert", "Dune")
	acts := bookPlan(t, o, st, lib, book)
	for src, want := range map[string]string{
		"one.mp3": "Dune - 01.mp3", "two.mp3": "Dune - 02.mp3", "one (2).mp3": "Dune - 01 (2).mp3", "two.m4b": "Dune - 02.m4b",
	} {
		a, ok := acts[src]
		if !ok || a.Skip || a.RelDst != filepath.Join(dir, want) {
			t.Errorf("%s: %+v, want it moving to %s", src, a, want)
		}
		if alternate := src == "one (2).mp3" || src == "two.m4b"; a.Alternate != alternate {
			t.Errorf("%s: alternate %v, want %v", src, a.Alternate, alternate)
		}
	}
}

// TestABooksAlternateInPlaceStays: a part's other file already named as its copy beside the
// part's destination stays, the part keeping the copy name the other file leaves it rather
// than the two trading names.
func TestABooksAlternateInPlaceStays(t *testing.T) {
	t.Parallel()
	o, st, lib := holdLib(t)
	dir := filepath.Join("Frank Herbert", "Dune")
	book := holdBookPart(t, st, lib, filepath.Join(dir, "Dune - 01 (2).mp3"), "e-1", 1)
	holdBookPart(t, st, lib, filepath.Join(dir, "Dune - 02.mp3"), "e-2", 2)
	holdBookPart(t, st, lib, filepath.Join(dir, "Dune - 01.mp3"), "e-1", 1)
	holdBookPart(t, st, lib, filepath.Join(dir, "Dune - 02 (2).m4b"), "e-2", 2)
	for src, a := range bookPlan(t, o, st, lib, book) {
		if !a.Skip || a.Code != HoldInPlace {
			t.Errorf("%s: %+v, want it in place", src, a)
		}
	}
}

// TestABooksAlternateStepsPastATakenName: a part's other file follows it to the first of the
// part's copy names nothing stands at, as the import names one.
func TestABooksAlternateStepsPastATakenName(t *testing.T) {
	t.Parallel()
	o, st, lib := holdLib(t)
	book := holdBookPart(t, st, lib, filepath.Join("in", "one.mp3"), "e-1", 1)
	holdBookPart(t, st, lib, filepath.Join("in", "two.mp3"), "e-2", 2)
	holdBookPart(t, st, lib, filepath.Join("in", "one (2).mp3"), "e-1", 1)
	dir := filepath.Join("Frank Herbert", "Dune")
	stray := filepath.Join(lib.RootPath(), dir, "Dune - 01 (2).mp3")
	mustMkdir(t, filepath.Dir(stray))
	mustWrite(t, stray)
	if a := bookPlan(t, o, st, lib, book)["one (2).mp3"]; a.Skip || a.RelDst != filepath.Join(dir, "Dune - 01 (3).mp3") {
		t.Errorf("the alternate = %+v, want it moving past the taken name to Dune - 01 (3).mp3", a)
	}
}

// TestAHeldAlternateHoldsNoBook: a part's other file held from following its part holds
// nothing else, while a part held holds its book's other files with it.
func TestAHeldAlternateHoldsNoBook(t *testing.T) {
	t.Parallel()
	for _, held := range []string{"alternate", "part"} {
		o, st, lib := holdLib(t)
		book := holdBookPart(t, st, lib, filepath.Join("in", "one.mp3"), "e-1", 1)
		holdBookPart(t, st, lib, filepath.Join("in", "two.mp3"), "e-2", 2)
		holdBookPart(t, st, lib, filepath.Join("in", "one (2).mp3"), "e-1", 1)
		want := HoldMissing
		if held == "alternate" {
			if err := os.Remove(filepath.Join(lib.RootPath(), "in", "one (2).mp3")); err != nil {
				t.Fatal(err)
			}
		} else {
			taken := filepath.Join(lib.RootPath(), "Frank Herbert", "Dune", "Dune - 02.mp3")
			mustMkdir(t, filepath.Dir(taken))
			mustWrite(t, taken)
			want = HoldBookHeld
		}
		acts := bookPlan(t, o, st, lib, book)
		alternate, part := acts["one (2).mp3"], acts["one.mp3"]
		if !alternate.Alternate || !alternate.Skip || alternate.Code != want {
			t.Errorf("%s held: the alternate %+v, want an alternate's move held %s", held, alternate, want)
		}
		if moving := !part.Skip; moving != (held == "alternate") {
			t.Errorf("%s held: part one %+v, want it moving only while no part is held", held, part)
		}
	}
}

// TestAFollowingFileIsNamedAfterTheRootCheck: a following file's copy name is looked up on
// the disk only once its root answers, so a root that stops answering holds every move
// from one bounded check rather than a listing that blocks.
func TestAFollowingFileIsNamedAfterTheRootCheck(t *testing.T) {
	t.Parallel()
	o, st, lib := holdLib(t)
	book := holdBookPart(t, st, lib, filepath.Join("in", "one.mp3"), "e-1", 1)
	holdBookPart(t, st, lib, filepath.Join("in", "two.mp3"), "e-2", 2)
	holdBookPart(t, st, lib, filepath.Join("in", "one (2).mp3"), "e-1", 1)
	stray := filepath.Join(lib.RootPath(), "Frank Herbert", "Dune", "Dune - 01 (2).mp3")
	mustMkdir(t, filepath.Dir(stray))
	mustWrite(t, stray)
	o.roots = fsx.RootChecker{Stat: func(string) error { return errors.New("the server does not answer") }}
	for src, a := range bookPlan(t, o, st, lib, book) {
		if !a.Skip || a.Code != HoldRootUnreachable {
			t.Errorf("%s = %+v, want held root-unreachable", src, a)
		}
		if src == "one (2).mp3" && filepath.Base(a.RelDst) != "Dune - 01 (2).mp3" {
			t.Errorf("the following file was named %s past a file under a root that does not answer", a.RelDst)
		}
	}
}

// TestAFollowingFileStepsPastANameTakenSinceThePlan: a plan made from the catalog alone names
// a following file its part's first free copy name, and the apply's look at the disk steps
// it past a file standing there rather than holding it.
func TestAFollowingFileStepsPastANameTakenSinceThePlan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, st, lib := holdLib(t)
	book := holdBookPart(t, st, lib, filepath.Join("in", "one.mp3"), "e-1", 1)
	holdBookPart(t, st, lib, filepath.Join("in", "two.mp3"), "e-2", 2)
	holdBookPart(t, st, lib, filepath.Join("in", "one (2).mp3"), "e-1", 1)
	v, err := st.ItemByPID(ctx, book)
	if err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(lib.RootPath(), "Frank Herbert", "Dune", "Dune - 01 (2).mp3")
	mustMkdir(t, filepath.Dir(stray))
	mustWrite(t, stray)
	plan, err := o.Plan(ctx, lib, nativeProfile, []*model.ItemView{v}, PlanOptions{SkipDiskCheck: true})
	if err != nil {
		t.Fatal(err)
	}
	plan.Reopen()
	if err := o.Hold(ctx, plan); err != nil {
		t.Fatal(err)
	}
	for _, a := range plan.Actions {
		if filepath.Base(a.Src) == "one (2).mp3" && (a.Skip || filepath.Base(a.RelDst) != "Dune - 01 (3).mp3") {
			t.Errorf("the following file = %+v, want it moving past the file standing at its first copy name", a)
		}
	}
}

// TestAFileLeftBehindFollowsItsPartLater: a part's other file an earlier organize left in
// another folder (its move failed, or came before files followed their parts) follows the
// part beside it on a later run, when its place names one part.
func TestAFileLeftBehindFollowsItsPartLater(t *testing.T) {
	t.Parallel()
	o, st, lib := holdLib(t)
	dir := filepath.Join("Frank Herbert", "Dune")
	book := holdBookPart(t, st, lib, filepath.Join(dir, "Dune - 01.mp3"), "e-1", 1)
	holdBookPart(t, st, lib, filepath.Join(dir, "Dune - 02.mp3"), "e-2", 2)
	holdBookPart(t, st, lib, filepath.Join("in", "one (2).mp3"), "e-1", 1)
	if a := bookPlan(t, o, st, lib, book)["one (2).mp3"]; a.Skip || a.RelDst != filepath.Join(dir, "Dune - 01 (2).mp3") || !a.Alternate {
		t.Errorf("the file left behind = %+v, want it following its part to Dune - 01 (2).mp3", a)
	}
}
