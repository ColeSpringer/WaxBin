package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

const advisoryTag = "ITUNESADVISORY"

// advisoryLib is a library of an album's three songs, a FLAC, an MP3 and an M4A, whose files say value
// of their words, or nothing.
func advisoryLib(t *testing.T, ctx context.Context, value string) (lib *waxbin.Library, db string, paths []string, pids []model.PID) {
	t.Helper()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	var tags [][]string
	if value != "" {
		tags = [][]string{{advisoryTag, value}}
	}
	paths = editionSongs(t, ctx, root, tags)
	lib = openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	for i := range paths {
		pids = append(pids, itemPIDByTitle(t, ctx, lib, fmt.Sprint("Song ", i+1)))
	}
	return lib, db, paths, pids
}

// wantAdvisory checks what an item says, by its view and by the two query fields.
func wantAdvisory(t *testing.T, ctx context.Context, lib *waxbin.Library, when string, pid model.PID, want model.Advisory) {
	t.Helper()
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	explicit := want == model.AdvisoryExplicit
	if v.Advisory != want || v.Explicit != explicit || v.AdvisoryFlagged() != explicit {
		t.Errorf("%s: %s says %q (explicit %v, flagged %v), want %q", when, v.Title, v.Advisory, v.Explicit, v.AdvisoryFlagged(), want)
	}
	for _, c := range []struct {
		field string
		value any
	}{{"explicit", map[bool]int{true: 1, false: 0}[explicit]}, {"advisory", string(want)}} {
		found, err := lib.Query(ctx, query.New(query.EntityItems).Where("pid", query.OpIs, string(pid)).Where(c.field, query.OpIs, c.value).Build(), "")
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 {
			t.Errorf("%s: %s is not found by %s %v", when, v.Title, c.field, c.value)
		}
	}
}

func readAll(t *testing.T, paths ...string) (out []string) {
	t.Helper()
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}

// TestAFileSaysASongIsExplicit: iTunes' rating of an M4A, and the tag of that name elsewhere.
func TestAFileSaysASongIsExplicit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for value, want := range map[string]model.Advisory{"": "", "0": "", "1": model.AdvisoryExplicit, "2": model.AdvisoryClean, "4": model.AdvisoryExplicit} {
		t.Run("a tag of "+value, func(t *testing.T) {
			t.Parallel()
			lib, _, paths, pids := advisoryLib(t, ctx, value)
			for i, pid := range pids {
				wantAdvisory(t, ctx, lib, "scanned", pid, want)
				if got := rawTag(t, ctx, paths[i], advisoryTag); value != "" && !slices.Equal(got, []string{value}) {
					t.Fatalf("%s holds %q; the test's premise is gone", filepath.Base(paths[i]), got)
				}
				tags, err := lib.ItemTags(ctx, pid)
				if err != nil || len(tags) != 0 {
					t.Errorf("custom tags = %+v (err %v), want none", tags, err)
				}
			}
			if _, err := lib.SetItemTags(ctx, pids[0], []model.TagEdit{{Key: advisoryTag, Values: []string{"1"}}}, waxbin.TagEditOptions{}); !waxerr.Is(err, waxerr.CodeInvalid) {
				t.Errorf("the tag set by hand: %v, want it refused", err)
			}
		})
	}
}

// TestASongIsMarkedExplicitAndNot: each value goes into the file, and reading that again changes
// nothing. No takes the mark off an explicit song and leaves a clean one alone, and an empty value
// takes off either.
func TestASongIsMarkedExplicitAndNot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, db, paths, pids := advisoryLib(t, ctx, "")
	for _, c := range []struct {
		value, tag string
		want       model.Advisory
		untouched  bool
	}{
		{"no", "", "", true},
		{"yes", "1", model.AdvisoryExplicit, false},
		{"explicit", "1", model.AdvisoryExplicit, true},
		{"clean", "2", model.AdvisoryClean, false},
		{"no", "2", model.AdvisoryClean, true},
		{"false", "2", model.AdvisoryClean, true},
		{"true", "1", model.AdvisoryExplicit, false},
		{"no", "", "", false},
		{"clean", "2", model.AdvisoryClean, false},
		{"", "", "", false},
	} {
		when := fmt.Sprintf("set to %q", c.value)
		before := readAll(t, paths...)
		res, err := lib.EditManyFields(ctx, pids, map[string]string{"explicit": c.value}, waxbin.EditOptions{WriteBack: true})
		if err != nil || len(res.WriteBackErrors) > 0 {
			t.Fatalf("%s: batch = %+v (err %v)", when, res, err)
		}
		if untouched := slices.Equal(before, readAll(t, paths...)); untouched != c.untouched {
			t.Errorf("%s: the files are untouched %v, want %v", when, untouched, c.untouched)
		}
		for i, pid := range pids {
			wantAdvisory(t, ctx, lib, when, pid, c.want)
			var tag []string
			if c.tag != "" {
				tag = []string{c.tag}
			}
			if got := rawTag(t, ctx, paths[i], advisoryTag); !slices.Equal(got, tag) {
				t.Errorf("%s: %s says %q, want %q", when, filepath.Base(paths[i]), got, tag)
			}
			if owed := owedFields(t, ctx, db, pid); owed != "" {
				t.Errorf("%s: %s is owed %q", when, filepath.Base(paths[i]), owed)
			}
		}
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
			t.Fatal(err)
		}
		for _, pid := range pids {
			wantAdvisory(t, ctx, lib, when+" and read again", pid, c.want)
		}
	}
	err := lib.EditField(ctx, pids[0], "explicit", "maybe", waxbin.EditOptions{})
	if want := "store.EditItemFields: field explicit must be a boolean or clean: maybe"; !waxerr.Is(err, waxerr.CodeInvalid) || err.Error() != want {
		t.Errorf("a value that is none: %v, want %s", err, want)
	}
}

// TestANoOverSongsThatDiffer: in one call an explicit song loses its mark, a clean one stays so, and what
// is recorded of each is what it came to. That goes once another program has written something else.
func TestANoOverSongsThatDiffer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, _, paths, pids := advisoryLib(t, ctx, "")
	for i, value := range []string{"2", "1"} {
		tagFile(t, ctx, paths[i], [][]string{{advisoryTag, value}})
	}
	scanLib(t, ctx, lib)
	if _, err := lib.EditManyFields(ctx, pids[:2], map[string]string{"explicit": "no"}, waxbin.EditOptions{WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	recorded := func(pid model.PID) string {
		t.Helper()
		rows, err := lib.Provenance(ctx, pid)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Field == "explicit" {
				return fmt.Sprintf("%s %q", r.Source, r.Value)
			}
		}
		return "nothing"
	}
	wantAdvisory(t, ctx, lib, "the clean one", pids[0], model.AdvisoryClean)
	wantAdvisory(t, ctx, lib, "the explicit one", pids[1], "")
	if a, b := recorded(pids[0]), recorded(pids[1]); a != `user "clean"` || b != `user ""` {
		t.Errorf("recorded are %s and %s, want clean and an empty value", a, b)
	}
	tagFile(t, ctx, paths[1], [][]string{{advisoryTag, "2"}})
	scanLib(t, ctx, lib)
	wantAdvisory(t, ctx, lib, "retagged", pids[1], model.AdvisoryClean)
	if got := recorded(pids[1]); got != "nothing" {
		t.Errorf("recorded is %s once another program wrote the file, want nothing", got)
	}
}

// TestAFormLeavesWhatAFileSaysOfItsWords: a form of yes and no, saved as it stands, leaves every file as
// it was, one that says 0, one that is the clean version and one with iTunes' older number among them.
func TestAFormLeavesWhatAFileSaysOfItsWords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, value := range []string{"", "0", "1", "2", "4"} {
		t.Run("a tag of "+value, func(t *testing.T) {
			t.Parallel()
			lib, _, paths, pids := advisoryLib(t, ctx, value)
			before := readAll(t, paths...)
			for _, pid := range pids {
				v, err := lib.Get(ctx, pid)
				if err != nil {
					t.Fatal(err)
				}
				form := map[string]string{"title": v.Title, "artist": v.Artist, "album": v.Album, "explicit": map[bool]string{true: "yes", false: "no"}[v.Explicit]}
				if err := lib.EditFields(ctx, pid, form, waxbin.EditOptions{WriteBack: true, Lock: model.LockOn}); err != nil {
					t.Fatal(err)
				}
				wantAdvisory(t, ctx, lib, "saved", pid, v.Advisory)
			}
			if !slices.Equal(before, readAll(t, paths...)) {
				t.Error("the files were written")
			}
		})
	}
}

// TestAnotherProgramSaysASongIsExplicit: what it writes is the song's, unless somebody has locked that.
func TestAnotherProgramSaysASongIsExplicit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, db, paths, pids := advisoryLib(t, ctx, "")
	if err := lib.EditField(ctx, pids[0], "explicit", "clean", waxbin.EditOptions{WriteBack: true, Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths[:2] {
		tagFile(t, ctx, p, [][]string{{advisoryTag, "1"}})
	}
	scanLib(t, ctx, lib)
	wantAdvisory(t, ctx, lib, "locked", pids[0], model.AdvisoryClean)
	wantAdvisory(t, ctx, lib, "not locked", pids[1], model.AdvisoryExplicit)
	if owed := owedFields(t, ctx, db, pids[0]); owed != "explicit" {
		t.Errorf("the file of the locked song is owed %q, want explicit", owed)
	}
	if err := lib.EditField(ctx, pids[0], "explicit", "yes", waxbin.EditOptions{}); !waxerr.Is(err, waxerr.CodeLocked) {
		t.Errorf("an edit of the locked field: %v, want it refused", err)
	}
}

// TestATrackOfACueRipSaysNothingOfItsWords: what the file says is of the whole rip. A track takes a mark
// of its own.
func TestATrackOfACueRipSaysNothingOfItsWords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeCueRip(t, filepath.Join(root, "rip"), 7, "First", "Second")
	rips, err := filepath.Glob(filepath.Join(root, "rip", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range rips {
		if filepath.Ext(p) != ".cue" {
			tagFile(t, ctx, p, [][]string{{advisoryTag, "1"}})
		}
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	first, second := itemPIDByTitle(t, ctx, lib, "First"), itemPIDByTitle(t, ctx, lib, "Second")
	wantAdvisory(t, ctx, lib, "scanned", first, "")
	if err := lib.EditField(ctx, second, "explicit", "yes", waxbin.EditOptions{Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatal(err)
	}
	wantAdvisory(t, ctx, lib, "marked", first, "")
	wantAdvisory(t, ctx, lib, "marked", second, model.AdvisoryExplicit)
}

// TestAReplacedFileKeepsALockedMark: another encode in the place of a song somebody marked.
func TestAReplacedFileKeepsALockedMark(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	p := filepath.Join(root, "a", "1.mp3")
	song := func(seed byte) []byte {
		return testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "Alfa", Album: "One", Track: 1, Audio: testaudio.AudioWithSeed(seed)})
	}
	writeFile(t, p, song(1))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	if err := lib.EditField(ctx, itemPIDByTitle(t, ctx, lib, "Song"), "explicit", "yes", waxbin.EditOptions{Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, p, song(2))
	scanLib(t, ctx, lib)
	wantAdvisory(t, ctx, lib, "replaced", itemPIDByTitle(t, ctx, lib, "Song"), model.AdvisoryExplicit)
}
