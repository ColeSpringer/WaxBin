package scan

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/store/sqlite"
)

// countingReader wraps a real meta.Reader and counts full parses, so a test can
// prove the fast-path skipped tag parsing (and, by extension, hashing) for an
// unchanged file.
type countingReader struct {
	inner meta.Reader
	reads int
}

func (c *countingReader) Read(ctx context.Context, path string) (*meta.FileMeta, error) {
	c.reads++
	return c.inner.Read(ctx, path)
}

func fastPathFixture(t *testing.T) (*sqlite.Store, *model.Library, *Scanner, *countingReader, string) {
	t.Helper()
	return fastPathFixtureAt(t, t.TempDir())
}

// fastPathFixtureAt is fastPathFixture with the library rooted at root, which it creates.
func fastPathFixtureAt(t *testing.T, root string) (*sqlite.Store, *model.Library, *Scanner, *countingReader, string) {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, sqlite.OpenOptions{Path: testcatalog.Seed(t, filepath.Join(t.TempDir(), "c.db")), Owner: "test"})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	lib, err := st.EnsureLibrary(ctx, &model.Library{
		Root: []byte(root), DisplayRoot: root, Mode: model.ModeManaged, Profile: "waxbin-native",
	})
	if err != nil {
		t.Fatalf("ensure lib: %v", err)
	}
	cr := &countingReader{inner: meta.NewReader()}
	sc := New(st, cr, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return st, lib, sc, cr, root
}

func writeMP3(t *testing.T, path, title string, seed byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data := testaudio.BuildMP3WithAudio(title, "Artist", "Album", 1, testaudio.AudioWithSeed(seed))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func scanAll(t *testing.T, sc *Scanner, lib *model.Library, force bool) *Result {
	t.Helper()
	res, err := sc.Scan(context.Background(), Request{Library: lib, Force: force}, nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	assertScanPartition(t, res)
	return res
}

// TestFastPathSkipsUnchanged verifies a rescan of an untouched tree parses nothing
// and reports every file as unchanged.
func TestFastPathSkipsUnchanged(t *testing.T) {
	t.Parallel()
	_, lib, sc, cr, root := fastPathFixture(t)
	writeMP3(t, filepath.Join(root, "a.mp3"), "A", 1)
	writeMP3(t, filepath.Join(root, "b.mp3"), "B", 2)

	r1 := scanAll(t, sc, lib, false)
	if r1.AudioFiles != 2 || r1.ItemsCreated != 2 {
		t.Fatalf("first scan = %+v, want 2 audio / 2 created", r1)
	}
	if cr.reads != 2 {
		t.Fatalf("first scan parsed %d files, want 2", cr.reads)
	}

	readsBefore := cr.reads
	r2 := scanAll(t, sc, lib, false)
	if cr.reads != readsBefore {
		t.Errorf("unchanged rescan parsed %d more files, want 0", cr.reads-readsBefore)
	}
	if r2.Unchanged != 2 || r2.ItemsCreated != 0 || r2.ItemsUpdated != 0 || r2.Relinked != 0 {
		t.Errorf("unchanged rescan = %+v, want 2 unchanged / 0 created,updated,relinked", r2)
	}
}

// TestFastPathReprocessesOnTouch verifies a changed mtime OR size re-parses just
// that file.
func TestFastPathReprocessesOnTouch(t *testing.T) {
	t.Parallel()
	_, lib, sc, cr, root := fastPathFixture(t)
	a := filepath.Join(root, "a.mp3")
	writeMP3(t, a, "A", 1)
	writeMP3(t, filepath.Join(root, "b.mp3"), "B", 2)
	scanAll(t, sc, lib, false)

	// Bump only a.mp3's mtime (same bytes): only it re-parses.
	future := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(a, future, future); err != nil {
		t.Fatal(err)
	}
	readsBefore := cr.reads
	r := scanAll(t, sc, lib, false)
	if cr.reads-readsBefore != 1 {
		t.Errorf("touched-mtime rescan parsed %d files, want 1", cr.reads-readsBefore)
	}
	if r.Unchanged != 2 || r.Reread != 1 {
		t.Errorf("touched-mtime rescan = %+v, want both unchanged and the touched one re-read", r)
	}
}

// TestFastPathForce re-parses everything under --force.
func TestFastPathForce(t *testing.T) {
	t.Parallel()
	_, lib, sc, cr, root := fastPathFixture(t)
	writeMP3(t, filepath.Join(root, "a.mp3"), "A", 1)
	writeMP3(t, filepath.Join(root, "b.mp3"), "B", 2)
	scanAll(t, sc, lib, false)

	readsBefore := cr.reads
	r := scanAll(t, sc, lib, true)
	if cr.reads-readsBefore != 2 {
		t.Errorf("forced rescan parsed %d files, want 2", cr.reads-readsBefore)
	}
	if r.Unchanged != 2 || r.Reread != 2 {
		t.Errorf("forced rescan = %+v, want both unchanged and both re-read", r)
	}
}

// TestFastPathPicksUpLyricSidecar confirms an added .lrc over unchanged audio is
// ingested and emits a delta.
//
// A changed .lrc routes to the full path on purpose. Re-deriving its lyrics_partial
// diagnostic is full-path work, and routing only a break there would strand a stale
// diagnostic once the .lrc was repaired. The price is one re-parse of a file whose
// sidecar just changed, and it stops there: the stat gate short-circuits the next
// scan, which this test pins below.
func TestFastPathPicksUpLyricSidecar(t *testing.T) {
	t.Parallel()
	st, lib, sc, cr, root := fastPathFixture(t)
	a := filepath.Join(root, "a.mp3")
	writeMP3(t, a, "A", 1)
	scanAll(t, sc, lib, false)
	itemPID := currentItemPID(t, st, "A")

	// Add a .lrc beside the audio; the audio bytes are untouched.
	if err := os.WriteFile(filepath.Join(root, "a.lrc"), []byte("[00:00.00]hi\n[00:01.00]there\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seqBefore, _ := st.LatestChangeSeq(context.Background())
	readsBefore := cr.reads
	r2 := scanAll(t, sc, lib, false)
	if cr.reads-readsBefore != 1 {
		t.Errorf("lyric-sidecar rescan parsed %d audio files, want 1 (the changed .lrc routes to the full path)",
			cr.reads-readsBefore)
	}
	// The counter that keeps watch mode alive: the audio did not change, so neither
	// ItemsCreated nor ItemsUpdated moves, and only SidecarsUpdated makes the scan
	// report changed=true.
	if r2.SidecarsUpdated != 1 {
		t.Errorf("SidecarsUpdated = %d, want 1: a sidecar-only change must report as a change",
			r2.SidecarsUpdated)
	}
	if r2.ItemsUpdated != 0 {
		t.Errorf("ItemsUpdated = %d, want 0: the audio bytes did not change", r2.ItemsUpdated)
	}
	ly, err := st.LyricsByItem(context.Background(), itemPID)
	if err != nil || len(ly.Synced) != 2 {
		t.Fatalf("lyrics not ingested: %v %+v", err, ly)
	}
	seqAfter, _ := st.LatestChangeSeq(context.Background())
	if seqAfter <= seqBefore {
		t.Error("lyric-sidecar change emitted no change_log delta")
	}

	// A third scan with no change stays silent and re-parses nothing. The stat gate
	// short-circuits before the .lrc is read, which is what keeps routing every .lrc
	// change to the full path from becoming a permanent per-scan cost.
	seqBefore2, _ := st.LatestChangeSeq(context.Background())
	readsBefore2 := cr.reads
	r3 := scanAll(t, sc, lib, false)
	seqAfter2, _ := st.LatestChangeSeq(context.Background())
	if seqAfter2 != seqBefore2 {
		t.Error("no-op rescan emitted a change_log delta")
	}
	if cr.reads != readsBefore2 {
		t.Errorf("no-op rescan re-parsed %d audio files, want 0: the stat gate must short-circuit",
			cr.reads-readsBefore2)
	}
	if r3.Unchanged != 1 {
		t.Errorf("no-op rescan Unchanged = %d, want 1", r3.Unchanged)
	}
}

// TestFastPathReconcilesDelete marks an item missing when its file is deleted, with
// the other file present (above the survival floor).
func TestFastPathReconcilesDelete(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	a := filepath.Join(root, "a.mp3")
	writeMP3(t, a, "A", 1)
	writeMP3(t, filepath.Join(root, "b.mp3"), "B", 2)
	scanAll(t, sc, lib, false)
	aPID := currentItemPID(t, st, "A")

	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	r := scanAll(t, sc, lib, false)
	if r.Missing != 1 {
		t.Fatalf("delete rescan Missing = %d, want 1", r.Missing)
	}
	if s := itemStateByPID(t, st, aPID); s != string(model.StateMissing) {
		t.Errorf("deleted file's item state = %q, want missing", s)
	}
}

// TestSurvivalGateEmptyRoot: a root that exists but has no files leaves every row
// intact (the transient-mount-loss guard), and the scan reads it as out of reach because
// its folder is empty, holding every file the catalog knows there.
func TestSurvivalGateEmptyRoot(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	var buf bytes.Buffer
	sc.log = slog.New(slog.NewTextHandler(&buf, nil))
	writeMP3(t, filepath.Join(root, "a.mp3"), "A", 1)
	writeMP3(t, filepath.Join(root, "b.mp3"), "B", 2)
	scanAll(t, sc, lib, false)
	aPID := currentItemPID(t, st, "A")

	// Everything vanishes but the mount point remains: treat as transient, keep rows.
	if err := os.Remove(filepath.Join(root, "a.mp3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "b.mp3")); err != nil {
		t.Fatal(err)
	}
	r := scanAll(t, sc, lib, false)
	if r.Missing != 0 || !r.RootUnreachable || r.RootReason != model.RootEmpty || r.MissingHeld != 2 {
		t.Fatalf("empty-root rescan = %+v, want nothing marked, the root out of reach as empty, 2 held", r)
	}
	hint := "--library " + string(lib.PID) + " --reconcile-deletions"
	if !strings.Contains(buf.String(), hint) {
		t.Errorf("the empty root's word does not name %q:\n%s", hint, buf.String())
	}
	if err := r.OutOfReach(); !errors.Is(err, fsx.ErrEmpty) || !strings.Contains(err.Error(), "2 files") || !strings.Contains(err.Error(), hint) ||
		!strings.Contains(err.Error(), "no `waxbin watch` running") {
		t.Errorf("OutOfReach = %v, want it empty, with the count and %q, run with no watch holding the catalog", err, hint)
	}
	if s := itemStateByPID(t, st, aPID); s != string(model.StatePresent) {
		t.Errorf("empty-root rescan changed state to %q, want present (rows intact)", s)
	}
}

// TestSurvivalGateBelowFloor: seeing fewer than half the known files skips
// reconciliation, keeping the vanished ones present until a healthier scan.
func TestSurvivalGateBelowFloor(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	writeMP3(t, filepath.Join(root, "a.mp3"), "A", 1)
	writeMP3(t, filepath.Join(root, "b.mp3"), "B", 2)
	writeMP3(t, filepath.Join(root, "c.mp3"), "C", 3)
	scanAll(t, sc, lib, false)
	bPID := currentItemPID(t, st, "B")

	// Remove 2 of 3 (66% gone): below the 50%-seen floor, so skip reconciliation.
	if err := os.Remove(filepath.Join(root, "b.mp3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "c.mp3")); err != nil {
		t.Fatal(err)
	}
	r := scanAll(t, sc, lib, false)
	if r.Missing != 0 || r.MissingHeld != 2 || r.RootUnreachable || r.RootReason != "" {
		t.Fatalf("below-floor rescan = %+v, want nothing marked, 2 held, the root in reach", r)
	}
	if s := itemStateByPID(t, st, bPID); s != string(model.StatePresent) {
		t.Errorf("below-floor rescan changed state to %q, want present", s)
	}
}

// TestFastPathRestoresMissingItem: a file marked missing, then restored with the
// same size+mtime, must be reprocessed back to present (not left missing by a
// fast-path skip).
func TestFastPathRestoresMissingItem(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	a := filepath.Join(root, "a.mp3")
	writeMP3(t, a, "A", 1)
	writeMP3(t, filepath.Join(root, "b.mp3"), "B", 2)
	scanAll(t, sc, lib, false)
	aPID := currentItemPID(t, st, "A")

	// Capture a.mp3's on-disk state, then delete it and reconcile to missing (b keeps
	// the survival floor).
	info, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	origMtime := info.ModTime()
	data, err := os.ReadFile(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if r := scanAll(t, sc, lib, false); r.Missing != 1 {
		t.Fatalf("delete rescan Missing = %d, want 1", r.Missing)
	}
	if s := itemStateByPID(t, st, aPID); s != string(model.StateMissing) {
		t.Fatalf("state after delete = %q, want missing", s)
	}

	// Restore with identical bytes AND mtime (the fast-path's blind spot). It must
	// still be reprocessed to present.
	if err := os.WriteFile(a, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(a, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}
	seqBefore := latestSeq(t, st)
	scanAll(t, sc, lib, false)
	if s := itemStateByPID(t, st, aPID); s != string(model.StatePresent) {
		t.Errorf("restored item state = %q, want present", s)
	}
	// The missing -> present transition must emit a delta (symmetric with MarkFilesMissing),
	// so a delta consumer's cache does not stay "missing" after the restore.
	if latestSeq(t, st) <= seqBefore {
		t.Error("restore emitted no change_log delta for the missing->present transition")
	}
}

// TestFastPathReconcilesDeletedLyricSidecar: deleting a .lrc over unchanged audio is
// reconciled (lyrics reverting to embedded, here none, so cleared).
func TestFastPathReconcilesDeletedLyricSidecar(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	ctx := context.Background()
	a := filepath.Join(root, "a.mp3")
	writeMP3(t, a, "A", 1)
	if err := os.WriteFile(filepath.Join(root, "a.lrc"), []byte("[00:00.00]hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scanAll(t, sc, lib, false)
	pid := currentItemPID(t, st, "A")
	if _, err := st.LyricsByItem(ctx, pid); err != nil {
		t.Fatalf("lyrics not stored on first scan: %v", err)
	}

	// Delete the .lrc; the audio is untouched. The next scan must clear the stale
	// lyrics rather than leave them.
	if err := os.Remove(filepath.Join(root, "a.lrc")); err != nil {
		t.Fatal(err)
	}
	scanAll(t, sc, lib, false)
	if _, err := st.LyricsByItem(ctx, pid); err == nil {
		t.Error("lyrics survived .lrc deletion; a vanished sidecar was not reconciled")
	}
}

// TestCoverChangedFast verifies the stat-gated cover change detection: an unchanged
// cover is cheap (false), while a changed or newly-appeared cover reports true (so
// the caller routes through the full path and resolveCover keeps embedded precedence).
func TestCoverChangedFast(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeJPEG(t, filepath.Join(dir, "cover.jpg"), 40, 40)
	audio := filepath.Join(dir, "a.mp3")
	coverPath := filepath.Join(dir, "cover.jpg")
	info, err := os.Stat(coverPath)
	if err != nil {
		t.Fatal(err)
	}

	obs := model.AuxObservation{Kind: model.AuxCover, Path: []byte(coverPath), Size: info.Size(), MTimeNS: info.ModTime().UnixNano()}

	// Unchanged cover (stored stat == current): not changed.
	if coverChangedFast(audio, map[string]model.AuxObservation{model.AuxCover: obs}, newArtCache()) {
		t.Error("unchanged cover reported changed")
	}
	// Changed cover (stored mtime differs from disk): changed.
	stale := obs
	stale.MTimeNS = obs.MTimeNS - 1
	if !coverChangedFast(audio, map[string]model.AuxObservation{model.AuxCover: stale}, newArtCache()) {
		t.Error("changed cover not detected")
	}
	// Newly-appeared cover (no stored cover obs, cover on disk): changed.
	if !coverChangedFast(audio, map[string]model.AuxObservation{}, newArtCache()) {
		t.Error("newly-appeared cover not detected")
	}
	// Vanished cover (stored obs, file gone): changed.
	gone := model.AuxObservation{Kind: model.AuxCover, Path: []byte(filepath.Join(dir, "nope.jpg")), Size: 1, MTimeNS: 1}
	if !coverChangedFast(audio, map[string]model.AuxObservation{model.AuxCover: gone}, newArtCache()) {
		t.Error("vanished cover not detected")
	}
}

func currentItemPID(t *testing.T, st *sqlite.Store, title string) model.PID {
	t.Helper()
	q := query.New(query.EntityItems).Where("title", query.OpIs, title).Build()
	items, err := st.QueryItems(context.Background(), q, "")
	if err != nil || len(items) == 0 {
		t.Fatalf("find item %q: %v (n=%d)", title, err, len(items))
	}
	return items[0].PID
}

// TestForceReconcileRecoversLargeDeletion: a >50% deletion is skipped by the
// survival gate, but ForceReconcile reconciles it (the recovery path).
func TestForceReconcileRecoversLargeDeletion(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	writeMP3(t, filepath.Join(root, "a.mp3"), "A", 1)
	writeMP3(t, filepath.Join(root, "b.mp3"), "B", 2)
	writeMP3(t, filepath.Join(root, "c.mp3"), "C", 3)
	scanAll(t, sc, lib, false)
	bPID := currentItemPID(t, st, "B")

	// Remove 2 of 3 (below the floor); a normal scan keeps them present.
	if err := os.Remove(filepath.Join(root, "b.mp3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "c.mp3")); err != nil {
		t.Fatal(err)
	}
	if r := scanAll(t, sc, lib, false); r.Missing != 0 {
		t.Fatalf("normal scan Missing = %d, want 0 (survival gate)", r.Missing)
	}
	if s := itemStateByPID(t, st, bPID); s != string(model.StatePresent) {
		t.Fatalf("B state after gated scan = %q, want present", s)
	}

	// The recovery path: --reconcile-deletions reconciles past the floor.
	res, err := sc.Scan(context.Background(), Request{Library: lib, ForceReconcile: true}, nil)
	if err != nil {
		t.Fatalf("reconcile scan: %v", err)
	}
	assertScanPartition(t, res)
	if res.Missing != 2 {
		t.Fatalf("ForceReconcile Missing = %d, want 2", res.Missing)
	}
	if s := itemStateByPID(t, st, bPID); s != string(model.StateMissing) {
		t.Errorf("B state after ForceReconcile = %q, want missing", s)
	}
}

// TestSurvivalGateSaysWhyTheRootIsOutOfReach: a root out of reach says why, so a host
// tells a drive that is gone from one that does not answer or cannot be read, wherever the
// scan finds it so: at the start, in the walk, or gone by the end. The gate held nothing
// there, the scan not having looked.
func TestSurvivalGateSaysWhyTheRootIsOutOfReach(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		do   func(t *testing.T, sc *Scanner, root string)
		want model.RootReason
		is   func(error) bool // what OutOfReach's error says
	}{
		{"gone", func(t *testing.T, _ *Scanner, root string) { mustRename(t, root, root+".away") }, model.RootGone,
			func(err error) bool { return errors.Is(err, fs.ErrNotExist) }},
		{"no answer", func(t *testing.T, sc *Scanner, _ string) {
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			sc.roots = fsx.RootChecker{Stat: func(string) error { <-release; return nil }, Timeout: 10 * time.Millisecond}
		}, model.RootNoAnswer, func(err error) bool { return errors.Is(err, fsx.ErrUnverified) }},
		{"unreadable by the walk", func(_ *testing.T, sc *Scanner, root string) { unreadableAt(sc, root) }, model.RootUnreadable,
			func(err error) bool { return err != nil && strings.Contains(err.Error(), "permission denied") }},
		{"gone by the end", func(t *testing.T, sc *Scanner, root string) {
			if err := os.Remove(filepath.Join(root, "c.mp3")); err != nil {
				t.Fatal(err)
			}
			sc.walk = func(dir string, fn fs.WalkDirFunc) error {
				err := fsx.WalkRoot(dir, fn)
				mustRename(t, root, root+".away")
				return err
			}
		}, model.RootGone, func(err error) bool { return errors.Is(err, fs.ErrNotExist) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, lib, sc, _, root := fastPathFixture(t)
			for i, name := range []string{"a", "b", "c"} {
				writeMP3(t, filepath.Join(root, name+".mp3"), name, byte(i+1))
			}
			scanAll(t, sc, lib, false)
			tc.do(t, sc, root)
			r, err := sc.Scan(context.Background(), Request{Library: lib}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !r.RootUnreachable || r.RootReason != tc.want || r.Missing != 0 || r.MissingHeld != 0 {
				t.Errorf("scan = %+v, want the root out of reach as %q, nothing marked or held", r, tc.want)
			}
			if err := r.OutOfReach(); !tc.is(err) {
				t.Errorf("OutOfReach = %v, want it to say why", err)
			}
		})
	}
}

// TestForceReconcileEmptiedRoot: a library emptied on purpose is reconciled by the forced
// scan the empty root's warning names, as any large deletion is.
func TestForceReconcileEmptiedRoot(t *testing.T) {
	t.Parallel()
	_, lib, sc, _, root := fastPathFixture(t)
	writeMP3(t, filepath.Join(root, "a.mp3"), "A", 1)
	writeMP3(t, filepath.Join(root, "b.mp3"), "B", 2)
	scanAll(t, sc, lib, false)
	for _, name := range []string{"a.mp3", "b.mp3"} {
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	r, err := sc.Scan(context.Background(), Request{Library: lib, ForceReconcile: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Missing != 2 || r.MissingHeld != 0 || r.RootUnreachable {
		t.Errorf("forced scan = %+v, want both marked missing and the root in reach", r)
	}
}

// TestSurvivalGateSubPathReportsACount: a sub-path scan the gate holds reports what it
// held, and never the root as out of reach, even when the folder it walked stands empty.
func TestSurvivalGateSubPathReportsACount(t *testing.T) {
	t.Parallel()
	_, lib, sc, _, root := fastPathFixture(t)
	album := filepath.Join(root, "Album")
	for i, name := range []string{"a", "b", "c"} {
		writeMP3(t, filepath.Join(album, name+".mp3"), name, byte(i+1))
	}
	writeMP3(t, filepath.Join(root, "Other", "d.mp3"), "d", 4)
	scanAll(t, sc, lib, false)
	for _, gone := range []struct {
		names []string
		held  int
	}{{[]string{"b", "c"}, 2}, {[]string{"a"}, 3}} {
		for _, name := range gone.names {
			if err := os.Remove(filepath.Join(album, name+".mp3")); err != nil {
				t.Fatal(err)
			}
		}
		r, err := sc.Scan(context.Background(), Request{Library: lib, SubPath: "Album"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if r.Missing != 0 || r.MissingHeld != gone.held || r.RootUnreachable || r.RootReason != "" {
			t.Errorf("sub-path scan = %+v, want %d held and the root in reach", r, gone.held)
		}
	}
}

// TestARootThatStopsAnsweringAsTheWalkEndsHoldsItsRows: a root whose server restarts as
// the walk ends, as an NFS mount's does, is out of reach for want of an answer, and the
// scan ends rather than waiting on the mount.
func TestARootThatStopsAnsweringAsTheWalkEndsHoldsItsRows(t *testing.T) {
	t.Parallel()
	_, lib, sc, _, root := fastPathFixture(t)
	for i, name := range []string{"a", "b", "c"} {
		writeMP3(t, filepath.Join(root, name+".mp3"), name, byte(i+1))
	}
	scanAll(t, sc, lib, false)
	if err := os.Remove(filepath.Join(root, "c.mp3")); err != nil {
		t.Fatal(err)
	}
	var checks atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	sc.roots = fsx.RootChecker{Timeout: 50 * time.Millisecond, Stat: func(p string) error {
		if checks.Add(1) > 1 {
			<-release
		}
		return fsx.RootUnreachable(p)
	}}
	r, err := sc.Scan(context.Background(), Request{Library: lib}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !r.RootUnreachable || r.RootReason != model.RootNoAnswer || r.Missing != 0 {
		t.Errorf("scan = %+v, want the root out of reach for no answer and nothing marked", r)
	}
}

// TestASubPathScanOfAnEmptyRootMarksNothing: a sub-path scan, as the watcher makes for a
// folder, of a library whose drive was unplugged from its mount point finds the folder
// gone and the root standing empty. The root is out of reach and nothing under the folder
// is marked missing, unless the scan is told to reconcile.
func TestASubPathScanOfAnEmptyRootMarksNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib, sc, _, root := fastPathFixture(t)
	for i, name := range []string{"a", "b", "c"} {
		writeMP3(t, filepath.Join(root, "Artist", "Album", name+".mp3"), name, byte(i+1))
	}
	scanAll(t, sc, lib, false)
	aPID := currentItemPID(t, st, "a")
	mustRename(t, filepath.Join(root, "Artist"), filepath.Join(t.TempDir(), "Artist"))
	r, err := sc.Scan(ctx, Request{Library: lib, SubPath: filepath.Join("Artist", "Album")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Missing != 0 || !r.RootUnreachable || r.RootReason != model.RootEmpty || r.MissingHeld != 3 {
		t.Errorf("sub-path scan = %+v, want the root out of reach as empty, 3 held, nothing marked", r)
	}
	if s := itemStateByPID(t, st, aPID); s != string(model.StatePresent) {
		t.Errorf("a is %s, want present", s)
	}
	r, err = sc.Scan(ctx, Request{Library: lib, SubPath: filepath.Join("Artist", "Album"), ForceReconcile: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Missing != 3 || r.RootUnreachable {
		t.Errorf("forced sub-path scan = %+v, want all 3 marked missing", r)
	}
}

// TestSurvivalGateWarnsOncePerFolder: a gate that holds the same files scan after scan
// warns once and says the rest at debug, a sub-path of the root warning for its own
// folder, and a gate that let go in between, over the folder or the whole root, warns
// again. The warning names the library a forced reconcile is to cover alone.
func TestSurvivalGateWarnsOncePerFolder(t *testing.T) {
	t.Parallel()
	_, lib, sc, _, root := fastPathFixture(t)
	var buf bytes.Buffer
	sc.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	gateLines := func() (warns, debugs int) {
		for line := range strings.Lines(buf.String()) {
			if strings.Contains(line, "survival gate") {
				if !strings.Contains(line, "--library "+string(lib.PID)+" --reconcile-deletions") {
					t.Errorf("the gate's word does not name the library to reconcile: %s", line)
				}
				if strings.Contains(line, "level=WARN") {
					warns++
				} else if strings.Contains(line, "level=DEBUG") {
					debugs++
				}
			}
		}
		buf.Reset()
		return warns, debugs
	}
	var files []string
	for i, dir := range []string{"Album", "Other"} {
		for j, name := range []string{"a", "b", "c"} {
			files = append(files, filepath.Join(root, dir, name+".mp3"))
			writeMP3(t, files[len(files)-1], dir+name, byte(i*3+j+1))
		}
	}
	scanAll(t, sc, lib, false)
	stash := t.TempDir()
	hide := func(back bool) {
		for _, i := range []int{1, 2, 4, 5} {
			from, to := files[i], filepath.Join(stash, strconv.Itoa(i))
			if back {
				from, to = to, from
			}
			mustRename(t, from, to)
		}
	}
	scan := func(sub string) {
		if _, err := sc.Scan(context.Background(), Request{Library: lib, SubPath: sub}, nil); err != nil {
			t.Fatal(err)
		}
	}
	hide(false)
	for _, sub := range []string{"", "", "Album", "Album"} {
		scan(sub)
	}
	if w, d := gateLines(); w != 2 || d != 2 {
		t.Errorf("held twice each over the root and a sub-path: %d warnings, %d at debug; want 2 and 2", w, d)
	}
	hide(true)
	scan("")
	hide(false)
	scan("")
	scan("Album")
	if w, _ := gateLines(); w != 2 {
		t.Errorf("held again after the gate let go over the root: %d warnings, want 2", w)
	}
}

func mustRename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// TestFastPathEmptiedLyricSidecar: a .lrc edited to no usable synced lines reverts
// to embedded (here none, so cleared), like the full path, not left stale.
func TestFastPathEmptiedLyricSidecar(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	ctx := context.Background()
	writeMP3(t, filepath.Join(root, "a.mp3"), "A", 1)
	lrc := filepath.Join(root, "a.lrc")
	if err := os.WriteFile(lrc, []byte("[00:00.00]hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scanAll(t, sc, lib, false)
	pid := currentItemPID(t, st, "A")
	if _, err := st.LyricsByItem(ctx, pid); err != nil {
		t.Fatalf("lyrics not stored: %v", err)
	}

	// Edit the .lrc to content with no timed lines, then rescan.
	if err := os.WriteFile(lrc, []byte("just some prose, no timestamps\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	_ = os.Chtimes(lrc, future, future)
	scanAll(t, sc, lib, false)
	if _, err := st.LyricsByItem(ctx, pid); err == nil {
		t.Error("stale synced lyrics survived an emptied .lrc; should revert to embedded (none)")
	}
}

// TestFastPathDeletedSidecarNotForeverFull: after a .lrc is deleted and the file is
// reconciled once (full path), later scans fast-path it again (the vanished aux row
// was pruned, so the file is not re-hashed forever).
func TestFastPathDeletedSidecarNotForeverFull(t *testing.T) {
	t.Parallel()
	_, lib, sc, cr, root := fastPathFixture(t)
	writeMP3(t, filepath.Join(root, "a.mp3"), "A", 1)
	lrc := filepath.Join(root, "a.lrc")
	if err := os.WriteFile(lrc, []byte("[00:00.00]hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scanAll(t, sc, lib, false)

	// Delete the .lrc; the next scan full-reprocesses the file (to revert lyrics).
	if err := os.Remove(lrc); err != nil {
		t.Fatal(err)
	}
	readsBefore := cr.reads
	scanAll(t, sc, lib, false)
	if cr.reads == readsBefore {
		t.Fatal("expected a full reprocess (audio re-read) after the .lrc deletion")
	}

	// A subsequent scan must fast-path again (no forever-full re-hash): zero reads.
	readsBefore = cr.reads
	r := scanAll(t, sc, lib, false)
	if cr.reads != readsBefore {
		t.Errorf("post-deletion scan re-read %d files; the vanished aux row was not pruned", cr.reads-readsBefore)
	}
	if r.Unchanged != 1 {
		t.Errorf("post-deletion scan Unchanged = %d, want 1 (fast-pathed)", r.Unchanged)
	}
}

// TestFullPathLyricsOnlyEmitsDelta: on the full path (here --force), a lyrics-only
// change with unchanged audio still emits an item change_log delta so consumers
// don't serve stale lyrics.
func TestFullPathLyricsOnlyEmitsDelta(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	writeMP3(t, filepath.Join(root, "a.mp3"), "A", 1)
	scanAll(t, sc, lib, false)

	// Add a .lrc, then force a full rescan (audio unchanged).
	if err := os.WriteFile(filepath.Join(root, "a.lrc"), []byte("[00:00.00]hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seqBefore := latestSeq(t, st)
	scanAll(t, sc, lib, true) // --force runs the full path
	if latestSeq(t, st) <= seqBefore {
		t.Error("full-path lyrics-only change emitted no change_log delta")
	}
}

func latestSeq(t *testing.T, st *sqlite.Store) int64 {
	t.Helper()
	seq, err := st.LatestChangeSeq(context.Background())
	if err != nil {
		t.Fatalf("latest seq: %v", err)
	}
	return seq
}

func itemStateByPID(t *testing.T, st *sqlite.Store, pid model.PID) string {
	t.Helper()
	v, err := st.ItemByPID(context.Background(), pid)
	if err != nil {
		t.Fatalf("item by pid %s: %v", pid, err)
	}
	return string(v.State)
}

// TestLyricsPartialDiagnosticClearsOnRepair is the repair direction, and the reason a
// changed .lrc routes to the full path UNCONDITIONALLY.
//
// Routing only a break to the full path handles only half the story. Trace the
// repair: a .lrc fixed from partial back to clean would take the fast path,
// PutScannedTrack would never run, the scan-origin diagnostic replace would never
// run, and the stale lyrics_partial row would live on, which is the staleness the
// diagnostics design exists to prevent.
func TestLyricsPartialDiagnosticClearsOnRepair(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	a := filepath.Join(root, "a.mp3")
	writeMP3(t, a, "A", 1)
	scanAll(t, sc, lib, false)

	lrc := filepath.Join(root, "a.lrc")
	partial := func() []model.FileDiagnostic {
		t.Helper()
		ds, err := st.FileDiagnostics(context.Background(), model.DiagnosticFilter{})
		if err != nil {
			t.Fatal(err)
		}
		var out []model.FileDiagnostic
		for _, d := range ds {
			if d.Code == model.DiagLyricsPartial {
				out = append(out, d)
			}
		}
		return out
	}

	// Break it: one good line, one bad timestamp, one untimed line.
	if err := os.WriteFile(lrc, []byte("[00:00.00]good\n[bogus]bad\nuntimed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scanAll(t, sc, lib, false)
	got := partial()
	if len(got) != 1 {
		t.Fatalf("lyrics_partial diagnostics = %d, want 1: %+v", len(got), got)
	}
	if got[0].Severity != model.SeverityWarn {
		t.Errorf("severity = %q, want warn", got[0].Severity)
	}
	// The detail is a bounded summary, never the serialized dropped list.
	if !strings.Contains(got[0].Detail, "first at line 2") {
		t.Errorf("detail = %q, want a count plus the first offending line", got[0].Detail)
	}

	// Repair it. The diagnostic must go.
	if err := os.WriteFile(lrc, []byte("[00:00.00]good\n[00:01.00]also good\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scanAll(t, sc, lib, false)
	if got := partial(); len(got) != 0 {
		t.Fatalf("stale lyrics_partial survived the repair: %+v", got)
	}
}

// TestScanRecordsATruncatedFLAC: a FLAC cut mid-frame carries the scan's own
// corrupt_audio verdict in the catalog, from WaxLabel's frame-tail walk against
// STREAMINFO, before analyze has decoded it, and an intact copy carries none.
func TestScanRecordsATruncatedFLAC(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	const rate = 8000
	flac := testaudio.EncodeAs(t, "flac", "", rate, testaudio.ReferenceSignal(rate, 4*time.Second))
	for name, data := range map[string][]byte{"intact.flac": flac, "cut.flac": flac[:len(flac)*60/100]} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	scanAll(t, sc, lib, false)

	ds, err := st.FileDiagnostics(context.Background(), model.DiagnosticFilter{Code: model.DiagCorruptAudio})
	if err != nil {
		t.Fatalf("diagnostics: %v", err)
	}
	if len(ds) != 1 || filepath.Base(ds[0].DisplayPath) != "cut.flac" || ds[0].Origin != model.OriginScan ||
		ds[0].Severity != model.SeverityError {
		t.Fatalf("corrupt_audio rows = %+v, want one error from the scan on cut.flac", ds)
	}
}

// TestOversizedSidecarSkipped verifies the read is bounded. WaxBin pulls a sidecar
// whole into memory before any parser sees it, so the bound must be on the read, not
// the parse, since a parser-side line cap never protected anything.
func TestOversizedSidecarSkipped(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	a := filepath.Join(root, "a.mp3")
	writeMP3(t, a, "A", 1)
	scanAll(t, sc, lib, false)
	itemPID := currentItemPID(t, st, "A")

	// A .lrc orders of magnitude larger than any real one: valid LRC, but far past the
	// memory guard.
	var big strings.Builder
	big.WriteString("[00:00.00]first\n")
	for big.Len() <= maxSidecarBytes {
		big.WriteString("[00:01.00]padding line to grow the file\n")
	}
	if err := os.WriteFile(filepath.Join(root, "a.lrc"), []byte(big.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	scanAll(t, sc, lib, true)

	// It must be skipped, not ingested: no lyrics row was created from it.
	if ly, err := st.LyricsByItem(context.Background(), itemPID); err == nil && ly != nil && len(ly.Synced) > 0 {
		t.Errorf("oversized .lrc was read and ingested (%d synced lines); it must be skipped", len(ly.Synced))
	}

	// And the skip must be visible. A sidecar sitting beside the audio doing nothing,
	// with nothing anywhere explaining why, is the exact failure this vocabulary exists
	// to prevent.
	ds, err := st.FileDiagnostics(context.Background(), model.DiagnosticFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var skipped []model.FileDiagnostic
	for _, d := range ds {
		if d.Code == model.DiagSidecarSkipped {
			skipped = append(skipped, d)
		}
	}
	if len(skipped) != 1 {
		t.Fatalf("sidecar_skipped diagnostics = %d, want 1: %+v", len(skipped), ds)
	}
	if !strings.Contains(skipped[0].Detail, "read limit") {
		t.Errorf("detail = %q, want it to name the limit that rejected the file", skipped[0].Detail)
	}
}

// TestOversizedSidecarDoesNotChurn is the other half of the skip: an oversized
// sidecar must cost one full-path pass, not one on every scan forever.
//
// A skipped file records a stat-only observation precisely so the fast path's
// size+mtime comparison matches on the next scan. Without it there is no
// observation to compare against, the sidecar reads as newly-appeared every time,
// and every scan re-routes to the full path and re-hashes the audio. It is the same
// trap the directory-cover stat fallback already exists to avoid.
func TestOversizedSidecarDoesNotChurn(t *testing.T) {
	t.Parallel()
	_, lib, sc, cr, root := fastPathFixture(t)
	writeMP3(t, filepath.Join(root, "a.mp3"), "A", 1)
	scanAll(t, sc, lib, false)

	var big strings.Builder
	for big.Len() <= maxSidecarBytes {
		big.WriteString("[00:01.00]padding line to grow the file\n")
	}
	if err := os.WriteFile(filepath.Join(root, "a.lrc"), []byte(big.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// First scan after it appears: one full-path pass, to record the skip.
	readsBefore := cr.reads
	scanAll(t, sc, lib, false)
	if cr.reads-readsBefore != 1 {
		t.Fatalf("oversized .lrc appearing parsed %d audio files, want 1", cr.reads-readsBefore)
	}

	// Every scan after: nothing. The stat-only observation short-circuits it.
	readsBefore = cr.reads
	r := scanAll(t, sc, lib, false)
	if cr.reads != readsBefore {
		t.Errorf("re-parsed %d audio files with an unchanged oversized .lrc, want 0: it must not churn every scan",
			cr.reads-readsBefore)
	}
	if r.Unchanged != 1 {
		t.Errorf("Unchanged = %d, want 1", r.Unchanged)
	}
}

// TestOversizedCueSidecarSkipped pins the memory guard on the OTHER sidecar. The
// .cue read is the one that stats after reading, so it is the one that would slip
// past a guard applied only to the .lrc.
//
// A skipped sidecar must not look like an absent one. It reports readable, with a
// stat-only observation so the fast path stops re-routing to the full path and a
// diagnostic so the skip stays visible, but it contributes no chapters.
func TestOversizedCueSidecarSkipped(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	audio := filepath.Join(dir, "book.m4b")

	var big strings.Builder
	big.WriteString("FILE \"book.m4b\" WAVE\n")
	for big.Len() <= maxSidecarBytes {
		big.WriteString("  TRACK 01 AUDIO\n    INDEX 01 00:00:00\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "book.cue"), []byte(big.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	sheet, obs, diags, _, unread, ok := scanCueSidecar(audio)
	if !ok {
		t.Fatal("oversized .cue reported not-readable; it must report its skip, not vanish")
	}
	if sheet != nil || !unread {
		t.Errorf("sheet = %+v, unread = %v; want nil and unread: the file was never read", sheet, unread)
	}
	if obs.Size == 0 || len(obs.Hash) != 0 {
		t.Errorf("obs = %+v, want a stat-only observation (size set, no content hash)", obs)
	}
	if len(diags) != 1 || diags[0].Code != model.DiagSidecarSkipped {
		t.Fatalf("diagnostics = %+v, want one sidecar_skipped", diags)
	}

	// A normal .cue is still read, so the guard bounds rather than disables.
	small := filepath.Join(dir, "ok.m4b")
	if err := os.WriteFile(filepath.Join(dir, "ok.cue"),
		[]byte("FILE \"ok.m4b\" WAVE\n  TRACK 01 AUDIO\n    INDEX 01 00:00:00\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, obs, diags, _, unread, ok := scanCueSidecar(small); !ok || unread || obs.Size == 0 || len(diags) != 0 {
		t.Errorf("normal .cue not read cleanly: ok=%v unread=%v obs=%+v diags=%+v", ok, unread, obs, diags)
	}

	// A truly-absent .cue still reports not-readable, and records nothing.
	if _, _, _, _, _, ok := scanCueSidecar(filepath.Join(dir, "missing.m4b")); ok {
		t.Error("absent .cue reported readable")
	}
}

// TestChapterlessCueOnTrackDoesNotChurn covers the sidecar the book branch used to
// own exclusively. A .cue beside a music track is ordinary (a whole-album rip), and
// a chapterless one routes to the full path, so if its observation is recorded only
// for books, the track re-parses and re-hashes its audio on every scan.
func TestChapterlessCueOnTrackDoesNotChurn(t *testing.T) {
	t.Parallel()
	_, lib, sc, cr, root := fastPathFixture(t)
	a := filepath.Join(root, "a.mp3")
	writeMP3(t, a, "A", 1)
	// A .cue with no TRACK/INDEX entries: readable, but it yields no chapters.
	if err := os.WriteFile(filepath.Join(root, "a.cue"), []byte("REM just a comment\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	scanAll(t, sc, lib, false) // full path: creates the item, records the .cue observation
	readsBefore := cr.reads
	r := scanAll(t, sc, lib, false)
	if cr.reads != readsBefore {
		t.Errorf("re-parsed %d audio files with an unchanged chapterless .cue, want 0: "+
			"the observation must be recorded for a track too, not only inside the book branch",
			cr.reads-readsBefore)
	}
	if r.Unchanged != 1 {
		t.Errorf("Unchanged = %d, want 1", r.Unchanged)
	}
}

// TestForcedRescanCountsRederivedEditAsUpdated: a forced rescan of an unchanged file
// that re-derives a catalog-only edit changed the item, so the scan says so.
func TestForcedRescanCountsRederivedEditAsUpdated(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	ctx := context.Background()
	writeMP3(t, filepath.Join(root, "a.mp3"), "A", 1)
	scanAll(t, sc, lib, false)
	items, err := st.QueryItems(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %d (err %v), want 1", len(items), err)
	}
	if err := st.EditItemField(ctx, items[0].PID, "title", "Edited", model.Attribution{Source: model.SourceUser}, model.LockUnchanged, false); err != nil {
		t.Fatalf("edit: %v", err)
	}

	r := scanAll(t, sc, lib, true)
	if r.ItemsUpdated != 1 {
		t.Fatalf("forced rescan = %+v, want the re-derived title counted as 1 updated", r)
	}
}

// TestFolderFallbackNamesUntaggedFiles: in a library that opts in, a file with no artist,
// album artist or album takes the artist from its grandparent folder and the album from
// its parent, less a trailing year. A file too shallow to name both takes neither, a
// file tagged with any of the three takes nothing, and a library that has not opted in
// takes nothing from its folders.
func TestFolderFallbackNamesUntaggedFiles(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	ctx := context.Background()
	put := func(rel string, spec testaudio.MP3Spec, seed byte) {
		t.Helper()
		p := filepath.Join(append([]string{root}, strings.Split(rel, "/")...)...)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		spec.Audio = testaudio.AudioWithSeed(seed)
		if err := os.WriteFile(p, testaudio.BuildMP3FromSpec(spec), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("Some Artist/Some Album (2016)/01 First.mp3", testaudio.MP3Spec{Title: "First"}, 1)
	put("Loose Album/02 Second.mp3", testaudio.MP3Spec{Title: "Second"}, 2)
	put("03 Third.mp3", testaudio.MP3Spec{Title: "Third"}, 3)
	put("Other Artist/Other Album/04 Fourth.mp3", testaudio.MP3Spec{Title: "Fourth", Album: "Tagged Album"}, 4)
	names := func() map[string][2]string {
		t.Helper()
		items, err := st.QueryItems(ctx, query.New(query.EntityItems).Build(), "")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		out := map[string][2]string{}
		for _, it := range items {
			out[it.Title] = [2]string{it.Artist, it.Album}
		}
		return out
	}

	// A managed library's folders are WaxBin's own rendering of the catalog, so the
	// scan ignores the flag there even if one is set.
	lib.FolderFallback = true
	scanAll(t, sc, lib, false)
	for title, got := range names() {
		if got[0] != "" && title != "Fourth" {
			t.Fatalf("%s took artist %q from a managed library's folders", title, got[0])
		}
	}

	inPlace, err := st.EnsureLibrary(ctx, &model.Library{Root: lib.Root, DisplayRoot: lib.DisplayRoot,
		Mode: model.ModeInPlace, Profile: lib.Profile})
	if err != nil {
		t.Fatalf("make the library in-place: %v", err)
	}
	scanAll(t, sc, inPlace, true)
	for title, got := range names() {
		if got[0] != "" && title != "Fourth" {
			t.Fatalf("%s took artist %q with the fallback off", title, got[0])
		}
	}

	on, err := st.SetLibraryFolderFallback(ctx, inPlace.PID, true)
	if err != nil {
		t.Fatalf("set folder fallback: %v", err)
	}
	scanAll(t, sc, on, true)
	got := names()
	want := map[string][2]string{
		"First":  {"Some Artist", "Some Album"},
		"Second": {"", ""},
		"Third":  {"", ""},
		"Fourth": {"", "Tagged Album"},
	}
	for title, w := range want {
		if got[title] != w {
			t.Errorf("%s = artist %q album %q, want %q %q", title, got[title][0], got[title][1], w[0], w[1])
		}
	}
}

// TestSortNameFallbackIsAFilterableDiagnostic: the scan stores the fallback's
// diagnostic, and a query by its code finds it rather than refusing an unknown code.
func TestSortNameFallbackIsAFilterableDiagnostic(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	ctx := context.Background()
	p := filepath.Join(root, "07 - Untagged Song.mp3")
	if err := os.WriteFile(p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Genre: "Rock"}), 0o644); err != nil {
		t.Fatal(err)
	}
	scanAll(t, sc, lib, false)
	diags, err := st.FileDiagnostics(ctx, model.DiagnosticFilter{Code: model.DiagSortNameFallback})
	if err != nil {
		t.Fatalf("diagnostics by code: %v", err)
	}
	if len(diags) != 1 || diags[0].Origin != model.OriginScan {
		t.Fatalf("diagnostics = %+v, want the scan's one sort_name_fallback row", diags)
	}
}

// TestFolderFallbackClimbsDiscFolders: a disc subfolder (CD1, Disc 2) names the disc, not
// the album, so the album and artist come from the two folders above it, and the discs
// land the way tagged discs in their own folders do: one album.
func TestFolderFallbackClimbsDiscFolders(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	ctx := context.Background()
	for i, rel := range []string{"Pink Floyd/The Wall (1979)/CD1/01 In the Flesh.mp3", "Pink Floyd/The Wall (1979)/Disc 2/01 Hey You.mp3"} {
		p := filepath.Join(append([]string{root}, strings.Split(rel, "/")...)...)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		spec := testaudio.MP3Spec{Title: strings.TrimSuffix(filepath.Base(rel), ".mp3"), Audio: testaudio.AudioWithSeed(byte(i + 1))}
		if err := os.WriteFile(p, testaudio.BuildMP3FromSpec(spec), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	inPlace, err := st.EnsureLibrary(ctx, &model.Library{Root: lib.Root, DisplayRoot: lib.DisplayRoot,
		Mode: model.ModeInPlace, Profile: lib.Profile})
	if err != nil {
		t.Fatal(err)
	}
	on, err := st.SetLibraryFolderFallback(ctx, inPlace.PID, true)
	if err != nil {
		t.Fatal(err)
	}
	scanAll(t, sc, on, false)
	items, err := st.QueryItems(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 2 {
		t.Fatalf("items = %d (err %v), want 2", len(items), err)
	}
	for _, it := range items {
		wantDisc := 1
		if strings.Contains(it.Title, "Hey You") {
			wantDisc = 2
		}
		if it.Artist != "Pink Floyd" || it.Album != "The Wall" || it.DiscNo != wantDisc {
			t.Errorf("%s = artist %q album %q disc %d, want Pink Floyd, The Wall, disc %d",
				it.Title, it.Artist, it.Album, it.DiscNo, wantDisc)
		}
	}
	if items[0].AlbumPID == "" || items[0].AlbumPID != items[1].AlbumPID {
		t.Errorf("albums = %q and %q, want the two discs on one", items[0].AlbumPID, items[1].AlbumPID)
	}
}
