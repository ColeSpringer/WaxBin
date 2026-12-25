package scan

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// TestIdleSaysNothingHappenedAndNothingWentWrong: a scan is idle only while every field that
// tells of a change, a failed read, a held file, or a root or sub-path not reached is zero.
// Each field is set alone, so a field added to Result has to be placed on one side here.
func TestIdleSaysNothingHappenedAndNothingWentWrong(t *testing.T) {
	t.Parallel()
	quiet := map[string]bool{
		"FilesSeen": true, "AudioFiles": true, "Unchanged": true, "Reread": true, "Skipped": true, "Links": true,
		"RootReason": true, "RootErr": true, // set only beside RootUnreachable
		"LibraryPID": true, "LibraryName": true,
	}
	typ := reflect.TypeFor[Result]()
	for i := range typ.NumField() {
		var r Result
		f := reflect.ValueOf(&r).Elem().Field(i)
		switch v := f.Addr().Interface().(type) {
		case *int:
			*v = 1
		case *bool:
			*v = true
		case *string:
			*v = "x"
		case *model.PID:
			*v = "x"
		case *model.RootReason:
			*v = model.RootGone
		case *error:
			*v = fs.ErrNotExist
		case *[]model.PID:
			*v = []model.PID{"x"}
		case *map[model.PID]model.PID:
			*v = map[model.PID]model.PID{"x": "y"}
		default:
			t.Fatalf("%s is a %T, which this test does not set", typ.Field(i).Name, v)
		}
		name := typ.Field(i).Name
		if got := r.Idle(); got != quiet[name] {
			t.Errorf("Idle with only %s set = %v, want %v", name, got, quiet[name])
		}
		delete(quiet, name)
	}
	if len(quiet) > 0 {
		t.Errorf("Result has no field %v", slices.Collect(maps.Keys(quiet)))
	}
	if !(&Result{}).Idle() {
		t.Error("a scan that found nothing is not idle")
	}
}

// TestAStoredResultLeavesOutWhatIsZero: a job row keeps a scan's result as JSON on a table
// nothing prunes, so what a scan has nothing to say of is left out, and reads back as zero.
func TestAStoredResultLeavesOutWhatIsZero(t *testing.T) {
	t.Parallel()
	if b, err := json.Marshal(Result{}); err != nil || string(b) != "{}" {
		t.Errorf("an empty result = %s (err %v), want {}", b, err)
	}
	in := Result{FilesSeen: 3, WalkErrors: 1, LibraryPID: "L", RootErr: errors.New("not stored")}
	b, err := json.Marshal(in)
	if want := `{"FilesSeen":3,"WalkErrors":1,"LibraryPID":"L"}`; err != nil || string(b) != want {
		t.Errorf("result = %s (err %v), want %s", b, err, want)
	}
	var out Result
	if err := json.Unmarshal(b, &out); err != nil || out.FilesSeen != 3 || out.WalkErrors != 1 || out.LibraryPID != "L" || out.AudioFiles != 0 || out.RootErr != nil {
		t.Errorf("read back %+v (err %v), want what was stored and zeros", out, err)
	}
}

// TestASubPathLostAsTheWalkEndsIsAWalkError: a folder that cannot be read once its walk is
// over, as when a server restarts under a live rescan, has the files the walk did not find
// left as they are, and the scan says it met a folder it could not read.
func TestASubPathLostAsTheWalkEndsIsAWalkError(t *testing.T) {
	t.Parallel()
	_, lib, sc, _, root := fastPathFixture(t)
	album := filepath.Join(root, "Album")
	for i, name := range []string{"a", "b", "c"} {
		writeMP3(t, filepath.Join(album, name+".mp3"), name, byte(i+1))
	}
	scanAll(t, sc, lib, false)
	if err := os.Remove(filepath.Join(album, "c.mp3")); err != nil {
		t.Fatal(err)
	}
	sc.roots = fsx.RootChecker{Stat: func(p string) error {
		if p == album {
			return errors.New("stale file handle")
		}
		return fsx.RootUnreachable(p)
	}}
	r, err := sc.Scan(context.Background(), Request{Library: lib, SubPath: "Album"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.WalkErrors != 1 || r.Missing != 0 || r.RootUnreachable || r.Idle() {
		t.Errorf("scan = %+v, want one walk error, nothing marked, and the root in reach", r)
	}
}

// refusesMissing is a catalog that takes every write but the one marking files missing, as
// one on a full disk may.
type refusesMissing struct{ model.Catalog }

func (refusesMissing) MarkFilesMissing(context.Context, []model.PID, ...model.PID) (*model.MissingResult, error) {
	return nil, waxerr.New(waxerr.CodeIO, "store.MarkFilesMissing", "database or disk is full")
}

// TestAScanThatCannotMarkWhatIsGoneFails: a scan whose word on the files it did not find the
// catalog refuses says so with what it did, rather than ending as one that found every file.
func TestAScanThatCannotMarkWhatIsGoneFails(t *testing.T) {
	t.Parallel()
	_, lib, sc, _, root := fastPathFixture(t)
	for i, name := range []string{"a", "b", "c"} {
		writeMP3(t, filepath.Join(root, name+".mp3"), name, byte(i+1))
	}
	scanAll(t, sc, lib, false)
	if err := os.Remove(filepath.Join(root, "c.mp3")); err != nil {
		t.Fatal(err)
	}
	real := sc.cat
	sc.cat = refusesMissing{real}
	r, err := sc.Scan(context.Background(), Request{Library: lib}, nil)
	if !waxerr.Is(err, waxerr.CodeIO) || r == nil || r.Unchanged != 2 {
		t.Fatalf("scan = %+v (err %v), want the refusal as an I/O failure beside the two files read", r, err)
	}
	sc.cat = real
	if r := scanAll(t, sc, lib, false); r.Missing != 1 {
		t.Errorf("the next scan = %+v, want the file marked missing", r)
	}
}

// afterPuts is a catalog that calls then once its nth track put has landed.
type afterPuts struct {
	model.Catalog
	n    int
	then func()
}

func (c *afterPuts) PutScannedTrack(ctx context.Context, in model.PutScannedTrackInput) (*model.ScanItemResult, error) {
	res, err := c.Catalog.PutScannedTrack(ctx, in)
	if c.n--; c.n == 0 {
		c.then()
	}
	return res, err
}

// TestAScanCanceledAsItsWalkEndsIsCanceled: a cancel that lands once the last file is read,
// or while the scan looks at its folder one last time, comes before the files gone from disk
// are marked, so the scan ends canceled rather than as one that found nothing gone, and the
// next scan marks them.
func TestAScanCanceledAsItsWalkEndsIsCanceled(t *testing.T) {
	t.Parallel()
	for name, arm := range map[string]func(sc *Scanner, cancel func()){
		"on its last file": func(sc *Scanner, cancel func()) { sc.cat = &afterPuts{Catalog: sc.cat, n: 2, then: cancel} },
		"in its closing look": func(sc *Scanner, cancel func()) {
			looks := 0
			sc.roots = fsx.RootChecker{Stat: func(p string) error {
				if looks++; looks == 2 {
					cancel()
				}
				return fsx.RootUnreachable(p)
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, lib, sc, _, root := fastPathFixture(t)
			for i, name := range []string{"a", "b", "c"} {
				writeMP3(t, filepath.Join(root, name+".mp3"), name, byte(i+1))
			}
			scanAll(t, sc, lib, false)
			if err := os.Remove(filepath.Join(root, "c.mp3")); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cat, roots := sc.cat, sc.roots
			arm(sc, cancel)
			r, err := sc.Scan(ctx, Request{Library: lib, Force: true}, nil)
			if !waxerr.Is(err, waxerr.CodeCanceled) || r == nil || r.Unchanged != 2 || r.Missing != 0 {
				t.Errorf("scan = %+v (err %v), want it canceled after reading both files", r, err)
			}
			sc.cat, sc.roots = cat, roots
			if r := scanAll(t, sc, lib, false); r.Missing != 1 {
				t.Errorf("the next scan = %+v, want the file marked missing", r)
			}
		})
	}
}
