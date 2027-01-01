package organize

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/store/sqlite"
)

func TestMarkCollisions(t *testing.T) {
	t.Parallel()
	plan := &Plan{Actions: []Action{
		{Src: "/in/1.mp3", Dst: "/lib/A/Al/01 - X.mp3"},
		{Src: "/in/2.mp3", Dst: "/lib/A/Al/01 - X.mp3"}, // identical destination
		{Src: "/in/3.mp3", Dst: "/lib/A/Al/01 - x.mp3"}, // differs only by case
		{Src: "/in/4.mp3", Dst: "/lib/A/Al/02 - Y.mp3"}, // distinct
	}}
	markCollisions(plan, nil)

	if plan.Actions[0].Skip {
		t.Fatal("first claimant of a destination should still move")
	}
	if !plan.Actions[1].Skip || plan.Actions[1].Reason == "" {
		t.Fatalf("exact destination collision should be skipped with a reason: %+v", plan.Actions[1])
	}
	if !plan.Actions[2].Skip {
		t.Fatal("case-only collision should be skipped (case-insensitive filesystems)")
	}
	if plan.Actions[3].Skip {
		t.Fatal("a distinct destination should not be flagged")
	}
	if plan.Pending() != 2 {
		t.Fatalf("pending = %d, want 2", plan.Pending())
	}

	// Names a filesystem that folds case takes for one, though lower-casing tells them
	// apart: the Greek final sigma.
	sigma := &Plan{Actions: []Action{
		{Src: "/in/5.mp3", Dst: "/lib/Οδος.mp3"},
		{Src: "/in/6.mp3", Dst: "/lib/ΟΔΟΣ.mp3"},
	}}
	markCollisions(sigma, nil)
	if !sigma.Actions[1].Skip {
		t.Error("a final sigma and a capital sigma are one name to a folding filesystem")
	}
}

func TestSidecarMovesEnumeration(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	dstDir := filepath.Join(dir, "Artist", "Album")
	mustMkdir(t, srcDir)
	for _, name := range []string{"song.mp3", "song.lrc", "song.jpg", "song.cue", "cover.jpg", "notes.md"} {
		mustWrite(t, filepath.Join(srcDir, name))
	}

	moves := SidecarMoves(filepath.Join(srcDir, "song.mp3"), filepath.Join(dstDir, "01 - Song.mp3"), nil)
	got := make([]string, 0, len(moves))
	for _, m := range moves {
		got = append(got, filepath.Base(m.Src)+" -> "+filepath.Base(m.Dst))
	}
	sort.Strings(got)
	// The directory's own cover.jpg is not here: it belongs to the directory rather than
	// to this file, and CoverMoves plans it over the whole batch.
	want := []string{
		"song.cue -> 01 - Song.cue", // same-basename companion, renamed
		"song.jpg -> 01 - Song.jpg", // per-track art, renamed
		"song.lrc -> 01 - Song.lrc", // lyrics, renamed
	}
	if len(got) != len(want) {
		t.Fatalf("sidecar moves = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sidecar moves = %v, want %v", got, want)
		}
	}
	// notes.md is not a recognized sidecar and must be left behind.
	for _, m := range moves {
		if filepath.Base(m.Src) == "notes.md" {
			t.Fatal("unrecognized file should not be swept up as a sidecar")
		}
	}
}

func TestMoveSidecarOnDiskAndCollision(t *testing.T) {
	t.Parallel()
	o := New(nil, nil, nil)
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	dstDir := filepath.Join(dir, "dst")
	mustMkdir(t, srcDir)
	mustWrite(t, filepath.Join(srcDir, "song.lrc"))
	mustWrite(t, filepath.Join(srcDir, "cover.jpg"))
	// A cover already exists at the destination, so that one must be left in place.
	mustMkdir(t, dstDir)
	mustWrite(t, filepath.Join(dstDir, "cover.jpg"))

	moved := o.moveSidecars(fsx.NewSpeller(dir, nil), filepath.Join(srcDir, "song.mp3"), filepath.Join(dstDir, "01 - Song.mp3"), nil)
	if moved != 1 {
		t.Fatalf("moved %d sidecars, want 1 (lrc moved, conflicting cover left)", moved)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "01 - Song.lrc")); err != nil {
		t.Fatalf("lyrics sidecar not at destination: %v", err)
	}
	if _, err := os.Stat(filepath.Join(srcDir, "song.lrc")); !os.IsNotExist(err) {
		t.Fatal("lyrics sidecar still at source after move")
	}
	if _, err := os.Stat(filepath.Join(srcDir, "cover.jpg")); err != nil {
		t.Fatal("conflicting cover should be left at source, not lost")
	}
}

// TestExecuteSplitsADirectoryCoverAcrossDestinations is the batch planner at the level
// it runs: a plan routing one directory's tracks to two destinations leaves a cover in
// each, and both are counted.
func TestExecuteSplitsADirectoryCoverAcrossDestinations(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	dstA, dstB := filepath.Join(dir, "A"), filepath.Join(dir, "B")
	mustMkdir(t, srcDir)
	for _, name := range []string{"one.mp3", "two.mp3", "cover.jpg"} {
		mustWrite(t, filepath.Join(srcDir, name))
	}

	o := New(nil, nil, nil)
	plan := &Plan{Actions: []Action{
		{Src: filepath.Join(srcDir, "one.mp3"), Dst: filepath.Join(dstA, "01 - One.mp3")},
		{Src: filepath.Join(srcDir, "two.mp3"), Dst: filepath.Join(dstB, "01 - Two.mp3")},
	}}
	// apply needs a store, so the moves are made here and Execute is driven over a plan
	// whose actions are already applied; what is under test is the cover pass after the
	// loop, which reads the directory as it now is.
	for i := range plan.Actions {
		a := &plan.Actions[i]
		if err := fsx.Move(a.Src, a.Dst); err != nil {
			t.Fatalf("stage the move: %v", err)
		}
	}
	moved := []SidecarMove{
		{Src: plan.Actions[0].Src, Dst: plan.Actions[0].Dst},
		{Src: plan.Actions[1].Src, Dst: plan.Actions[1].Dst},
	}
	if took := o.applyCoverMoves(fsx.NewSpeller(dir, nil), CoverMoves(moved, PruneOptions(dir, nil))); len(took) != 2 {
		t.Fatalf("covers placed = %+v, want one per destination", took)
	}
	for _, d := range []string{dstA, dstB} {
		if _, err := os.Stat(filepath.Join(d, "cover.jpg")); err != nil {
			t.Errorf("%s has no cover: %v", d, err)
		}
	}
	if _, err := os.Stat(filepath.Join(srcDir, "cover.jpg")); !os.IsNotExist(err) {
		t.Error("the emptied source directory is still holding its cover")
	}
}

// TestExecuteCarriesCoversWhenCancelled: the audio of the first action has already
// moved by the time the cancel is seen on the second, so the pass that carries the
// directory covers has to run on that exit too, or the emptied directory keeps a cover
// with nothing to hold it. The cancel fires from the heartbeat, between the two
// actions, so nothing here races.
func TestExecuteCarriesCoversWhenCancelled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, sqlite.OpenOptions{
		Path: testcatalog.Seed(t, filepath.Join(t.TempDir(), "c.db")), Owner: "test",
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	dstA, dstB := filepath.Join(root, "A"), filepath.Join(root, "B")
	mustMkdir(t, srcDir)
	mustWrite(t, filepath.Join(srcDir, "cover.jpg"))
	lib, err := st.EnsureLibrary(ctx, &model.Library{
		Root: []byte(root), DisplayRoot: root, Mode: model.ModeManaged, Profile: "waxbin-native",
	})
	if err != nil {
		t.Fatalf("ensure library: %v", err)
	}

	actions := make([]Action, 0, 2)
	for i, dst := range []string{filepath.Join(dstA, "01 - One.mp3"), filepath.Join(dstB, "01 - Two.mp3")} {
		name := []string{"one.mp3", "two.mp3"}[i]
		src := filepath.Join(srcDir, name)
		mustWrite(t, src)
		res, err := st.PutScannedTrack(ctx, model.PutScannedTrackInput{
			LibraryID: lib.ID,
			File: model.File{
				Path: []byte(src), DisplayPath: src, RelPath: []byte(filepath.Join("src", name)),
				Kind: model.FileAudio, Size: 1, MTimeNS: 1, DurationMS: 1000,
				ContentHash: "c-" + name, EssenceHash: "e-" + name, ScanState: model.ScanIndexed,
			},
			Item: model.PlayableItem{
				Kind: model.KindTrack, State: model.StatePresent, Title: name,
				IdentityKey: "essence:e-" + name,
			},
			Track: model.Track{Artist: "A", AlbumArtist: "A", Album: "Al", TrackNo: i + 1},
		})
		if err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
		actions = append(actions, Action{
			FilePID: res.FilePID, ItemPID: res.ItemPID,
			Src: src, SrcBytes: []byte(src), Dst: dst, Root: root,
		})
	}

	runCtx, cancel := context.WithCancel(ctx)
	o := New(st, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rep, err := o.Execute(runCtx, &Plan{Actions: actions}, "",
		func(float64, string) error {
			cancel() // after the first action, so the second sees a canceled context
			return nil
		})
	if err == nil {
		t.Fatal("Execute returned no error on a canceled run")
	}
	if rep.Moved != 1 {
		t.Fatalf("moved = %d, want the one action before the cancel", rep.Moved)
	}
	if _, serr := os.Stat(filepath.Join(dstA, "cover.jpg")); serr != nil {
		t.Errorf("the cancel stranded the cover: %v", serr)
	}
	// A copy rather than a move, and the right one: the second track never left, so the
	// planner reads a directory that still holds audio and leaves its cover in place.
	if _, serr := os.Stat(filepath.Join(srcDir, "cover.jpg")); serr != nil {
		t.Errorf("the source still holds audio but lost its cover: %v", serr)
	}
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, p string) {
	t.Helper()
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestExecuteTakesSharedLyricsWithTheLastFile: three files of one name moving to three
// places each leave with the lyrics they share, copies for the first two and the file
// itself for the last, so nothing is left behind.
func TestExecuteTakesSharedLyricsWithTheLastFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, sqlite.OpenOptions{Path: testcatalog.Seed(t, filepath.Join(t.TempDir(), "c.db")), Owner: "test"})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := t.TempDir()
	srcDir := filepath.Join(root, "Rip")
	mustMkdir(t, srcDir)
	mustWrite(t, filepath.Join(srcDir, "Song.lrc"))
	lib, err := st.EnsureLibrary(ctx, &model.Library{Root: []byte(root), DisplayRoot: root, Mode: model.ModeManaged, Profile: "waxbin-native"})
	if err != nil {
		t.Fatalf("ensure library: %v", err)
	}
	var actions []Action
	for i, name := range []string{"Song.mp3", "Song.mpga", "Song.wav"} {
		src, dst := filepath.Join(srcDir, name), filepath.Join(root, "Album"+name[5:], "01 - Song"+filepath.Ext(name))
		mustWrite(t, src)
		res, err := st.PutScannedTrack(ctx, model.PutScannedTrackInput{
			LibraryID: lib.ID,
			File: model.File{Path: []byte(src), DisplayPath: src, RelPath: []byte(filepath.Join("Rip", name)),
				Kind: model.FileAudio, Size: 1, MTimeNS: 1, DurationMS: 1000,
				ContentHash: "c-" + name, EssenceHash: "e-" + name, ScanState: model.ScanIndexed},
			Item: model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: name,
				IdentityKey: "essence:e-" + name},
			Track: model.Track{Artist: "A", AlbumArtist: "A", Album: name, TrackNo: i + 1},
		})
		if err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
		actions = append(actions, Action{FilePID: res.FilePID, ItemPID: res.ItemPID, Src: src, SrcBytes: []byte(src), Dst: dst, Root: root})
	}
	rep, err := New(st, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).Execute(ctx, &Plan{Actions: actions}, "", nil)
	if err != nil || rep.Moved != 3 {
		t.Fatalf("execute: %+v (err %v), want three moved", rep, err)
	}
	if exists(srcDir) {
		t.Fatal("the lyrics stayed behind, keeping the source folder")
	}
	for _, a := range actions {
		if !exists(strings.TrimSuffix(a.Dst, filepath.Ext(a.Dst)) + ".lrc") {
			t.Errorf("%s has no lyrics beside it", a.Dst)
		}
	}
}

// TestParkRecordsItsPathBelowTheActionsRoot: a part parked under a free name in a plan
// that spans two libraries, which has no root of its own, records its path below its own
// library's root.
func TestParkRecordsItsPathBelowTheActionsRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlite.Open(ctx, sqlite.OpenOptions{Path: testcatalog.Seed(t, filepath.Join(t.TempDir(), "c.db")), Owner: "test"})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := t.TempDir()
	src := filepath.Join(root, "Book", "01.mp3")
	mustMkdir(t, filepath.Dir(src))
	mustWrite(t, src)
	lib, err := st.EnsureLibrary(ctx, &model.Library{Root: []byte(root), DisplayRoot: root, Mode: model.ModeManaged, Profile: "waxbin-native"})
	if err != nil {
		t.Fatalf("ensure library: %v", err)
	}
	res, err := st.PutScannedTrack(ctx, model.PutScannedTrackInput{
		LibraryID: lib.ID,
		File: model.File{Path: []byte(src), DisplayPath: src, RelPath: []byte(filepath.Join("Book", "01.mp3")),
			Kind: model.FileAudio, Size: 1, MTimeNS: 1, DurationMS: 1000,
			ContentHash: "c-1", EssenceHash: "e-1", ScanState: model.ScanIndexed},
		Item:  model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: "One", IdentityKey: "essence:e-1"},
		Track: model.Track{Artist: "A", AlbumArtist: "A", Album: "Book", TrackNo: 1},
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	a := &Action{FilePID: res.FilePID, ItemPID: res.ItemPID, Src: src, SrcBytes: []byte(src), Root: root}
	o := New(st, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := o.park(ctx, &Plan{Actions: []Action{*a}}, a, "", fsx.NewSpeller(root, nil), NewSiblings()); err != nil {
		t.Fatalf("park: %v", err)
	}
	f, err := st.FileByPath(ctx, []byte(a.Src))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("Book", filepath.Base(a.Src)); string(f.RelPath) != want {
		t.Fatalf("parked rel_path = %q, want %q", f.RelPath, want)
	}
}

// cancelingCatalog cancels the run once a move is planned, as a cancel arriving while the
// file moves would.
type cancelingCatalog struct {
	*sqlite.Store
	cancel context.CancelFunc
}

func (c cancelingCatalog) PlanMove(ctx context.Context, in model.RelocateInput) (model.PID, error) {
	jpid, err := c.Store.PlanMove(ctx, in)
	c.cancel()
	return jpid, err
}

// TestACancelAfterTheMoveStillCommitsIt: a move a cancel catches on disk is still
// committed, so the catalog follows the file instead of leaving a planned row to recovery.
func TestACancelAfterTheMoveStillCommitsIt(t *testing.T) {
	t.Parallel()
	st, err := sqlite.Open(context.Background(), sqlite.OpenOptions{Path: testcatalog.Seed(t, filepath.Join(t.TempDir(), "c.db")), Owner: "test"})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := t.TempDir()
	src, dst := filepath.Join(root, "Rip", "Song.mp3"), filepath.Join(root, "Album", "01 - Song.mp3")
	mustMkdir(t, filepath.Dir(src))
	mustWrite(t, src)
	lib, err := st.EnsureLibrary(context.Background(), &model.Library{Root: []byte(root), DisplayRoot: root, Mode: model.ModeManaged, Profile: "waxbin-native"})
	if err != nil {
		t.Fatalf("ensure library: %v", err)
	}
	res, err := st.PutScannedTrack(context.Background(), model.PutScannedTrackInput{
		LibraryID: lib.ID,
		File: model.File{Path: []byte(src), DisplayPath: src, RelPath: []byte(filepath.Join("Rip", "Song.mp3")),
			Kind: model.FileAudio, Size: 1, MTimeNS: 1, ContentHash: "c", EssenceHash: "e", ScanState: model.ScanIndexed},
		Item:  model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: "Song", IdentityKey: "essence:e"},
		Track: model.Track{Artist: "A", AlbumArtist: "A", Album: "Album", TrackNo: 1},
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := st.PutFileDiagnostics(context.Background(), res.FilePID, model.OriginOrganize, []model.FileDiagnostic{{Code: model.DiagTagWriteLost, Detail: "an earlier organize's"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	plan := &Plan{Actions: []Action{{FilePID: res.FilePID, ItemPID: res.ItemPID, Src: src, SrcBytes: []byte(src), Dst: dst, Root: root}}}
	rep, _ := New(cancelingCatalog{Store: st, cancel: cancel}, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).Execute(ctx, plan, "", nil)
	if rep == nil || rep.Moved != 1 || rep.Errored != 0 {
		t.Fatalf("report = %+v, want the move made and committed", rep)
	}
	if f, err := st.FileByPath(context.Background(), []byte(dst)); err != nil || f.PID != res.FilePID {
		t.Fatalf("file at the destination = %+v (err %v), want the catalog to follow the move", f, err)
	}
	if ds, err := st.FileDiagnostics(context.Background(), model.DiagnosticFilter{FilePID: res.FilePID}); err != nil || len(ds) != 0 {
		t.Errorf("said of the file: %+v (err %v), want what an earlier organize said gone", ds, err)
	}
}

// stuckCatalog fails the named half of every move's record.
type stuckCatalog struct {
	*sqlite.Store
	step string
}

func (c stuckCatalog) PlanMove(ctx context.Context, in model.RelocateInput) (model.PID, error) {
	if c.step == "plan" {
		return "", errors.New("the catalog is busy")
	}
	return c.Store.PlanMove(ctx, in)
}

func (c stuckCatalog) CommitMove(ctx context.Context, jpid model.PID, in model.RelocateInput) error {
	if c.step == "commit" {
		return errors.New("the catalog is busy")
	}
	return c.Store.CommitMove(ctx, jpid, in)
}

// TestARetagIsRecordedWhateverBecomesOfTheMove: an organize writes a file's tags and moves it.
// Where the move cannot be planned or recorded, the catalog still has the file as the tags left
// it, and what they took off its lists of ids.
func TestARetagIsRecordedWhateverBecomesOfTheMove(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"plan", "commit"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			st, err := sqlite.Open(ctx, sqlite.OpenOptions{Path: testcatalog.Seed(t, filepath.Join(t.TempDir(), "c.db")), Owner: "test"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			root := t.TempDir()
			src, dst := filepath.Join(root, "Song.mp3"), filepath.Join(root, "Gamma", "Song.mp3")
			if err := os.WriteFile(src, testaudio.BuildMP3("Song", "Alpha", "One", 1), 0o644); err != nil {
				t.Fatal(err)
			}
			const alphaID, betaID = "a1a1a1a1-a1a1-a1a1-a1a1-a1a1a1a1a1a1", "b2b2b2b2-b2b2-b2b2-b2b2-b2b2b2b2b2b2"
			w := meta.NewWriter()
			tagged, err := w.Apply(ctx, src, []meta.TagEdit{{Key: "ALBUMARTIST", Values: []string{"Alpha & Beta"}}, {Key: meta.AlbumArtistIDTagKey, Values: []string{alphaID, betaID}}})
			if err != nil {
				t.Fatal(err)
			}
			lib, err := st.EnsureLibrary(ctx, &model.Library{Root: []byte(root), DisplayRoot: root, Mode: model.ModeManaged, Profile: "waxbin-native"})
			if err != nil {
				t.Fatal(err)
			}
			res, err := st.PutScannedTrack(ctx, model.PutScannedTrackInput{
				LibraryID: lib.ID,
				File: model.File{Path: []byte(src), DisplayPath: src, RelPath: []byte("Song.mp3"), Kind: model.FileAudio, Size: tagged.Size,
					MTimeNS: tagged.MTimeNS, ContentHash: tagged.ContentHash, EssenceHash: "e", ScanState: model.ScanIndexed},
				Item:  model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: "Song", IdentityKey: "essence:e"},
				Track: model.Track{Artist: "Alpha", AlbumArtist: "Alpha & Beta", MBAlbumArtistIDs: []string{alphaID, betaID}, Album: "One", TrackNo: 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.EditItemFields(ctx, res.ItemPID, map[string]string{"album_artist": "Gamma"}, model.Attribution{Source: model.SourceUser}, model.LockOff.By(nil), model.ForceNone); err != nil {
				t.Fatal(err)
			}
			plan := &Plan{TagWrite: true, Actions: []Action{{FilePID: res.FilePID, ItemPID: res.ItemPID, Src: src, SrcBytes: []byte(src), Dst: dst, RelDst: filepath.Join("Gamma", "Song.mp3"), Root: root,
				TagFields: []TagField{{Field: "album_artist", Key: "ALBUMARTIST", Value: "Gamma"}}}}}
			rep, _ := New(stuckCatalog{st, step}, w, slog.New(slog.NewTextHandler(io.Discard, nil))).Execute(ctx, plan, "", nil)
			if rep == nil || rep.Errored != 1 {
				t.Fatalf("report = %+v, want the one error", rep)
			}
			at := src
			if step == "commit" {
				at = dst // on disk, for the next open to record
			}
			hash, err := identity.ContentHash(at)
			if err != nil {
				t.Fatal(err)
			}
			if f, err := st.FileByPID(ctx, res.FilePID); err != nil || hash == tagged.ContentHash || f.ContentHash != hash {
				t.Errorf("content hash = %s (err %v), was %s; want the retagged file's %s", f.ContentHash, err, tagged.ContentHash, hash)
			}
			if owed, err := st.FileDiagnostics(ctx, model.DiagnosticFilter{FilePID: res.FilePID, Code: model.DiagTagWriteOwed}); err != nil || len(owed) != 0 {
				t.Errorf("owed = %+v (err %v), want nothing the file has", owed, err)
			}
			if of, err := st.FileCredits(ctx, res.FilePID); err != nil || len(of.Taken["album_artist"]) != 1 {
				t.Errorf("taken off the file = %+v (err %v), want the album artist's ids", of.Taken, err)
			}
		})
	}
}
