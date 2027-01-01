package sqlite_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/store/sqlite"
)

// vtrackInput builds a virtual-track scan input for one single-file rip: each window
// is a [start, end) pair in CD frames (75/sec, so 3 frames is 40 ms), and the track
// number is its 1-based position, so the offset-anchored identity key is stable when
// the trailing window is dropped. dur is the backing file's duration in
// milliseconds, which is what the file row stores.
func vtrackInput(libID int64, path, essence, content string, dur int64, windows [][2]int64) model.PutScannedVirtualTracksInput {
	tracks := make([]model.VirtualTrack, len(windows))
	for i, w := range windows {
		n := i + 1
		title := fmt.Sprintf("Track %d", n)
		tracks[i] = model.VirtualTrack{
			Item: model.PlayableItem{
				Kind: model.KindTrack, State: model.StatePresent,
				Title:       title,
				IdentityKey: identity.VirtualTrackKey(essence, n, w[0]),
			},
			Track:       model.Track{Artist: "Rip Artist", AlbumArtist: "Rip Artist", Album: "Rip Album", TrackNo: n},
			StartFrames: w[0], EndFrames: w[1],
		}
	}
	return model.PutScannedVirtualTracksInput{
		LibraryID: libID,
		File: model.File{
			Path: []byte(path), DisplayPath: path, RelPath: []byte(filepath.Base(path)),
			Kind: model.FileAudio, Size: int64(len(content)), MTimeNS: 1,
			ContentHash: content, EssenceHash: essence, DurationMS: dur, ScanState: model.ScanIndexed,
		},
		Tracks: tracks,
	}
}

func vtItems(t *testing.T, st *sqlite.Store) []*model.ItemView {
	t.Helper()
	items, err := st.QueryItems(context.Background(), query.New(query.EntityItems).OrderBy("track", false).Build(), "")
	if err != nil {
		t.Fatalf("query items: %v", err)
	}
	return items
}

func assertConsistent(t *testing.T, st *sqlite.Store) {
	t.Helper()
	rep, err := st.VerifyDerived(context.Background())
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !rep.Consistent() {
		t.Fatalf("db verify not clean: %+v", rep)
	}
}

// TestVirtualTrackForcePreservesLockedTitle: a curated edit on a CUE-carved virtual
// track survives a content-changed forced rescan, and --ignore-locks re-derives it.
func TestVirtualTrackForcePreservesLockedTitle(t *testing.T) {
	t.Parallel()
	st, lib := openTestStore(t)
	ctx := context.Background()
	windows := [][2]int64{{0, 300}, {300, 600}}
	if _, err := st.PutScannedVirtualTracks(ctx,
		vtrackInput(lib.ID, "/lib/album.flac", "sha256:VE", "sha256:VC1", 8000, windows)); err != nil {
		t.Fatalf("put vtracks: %v", err)
	}
	pid := vtItems(t, st)[0].PID // Track 1

	if err := st.EditItemFields(ctx, pid, map[string]string{"title": "Curated VT"}, model.Attribution{Source: model.SourceUser}, model.LockOf(true).By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit vtrack: %v", err)
	}

	// Forced rescan (fresh content) with lock preservation: the locked title survives.
	preserve := vtrackInput(lib.ID, "/lib/album.flac", "sha256:VE", "sha256:VC2", 8000, windows)
	preserve.PreserveLocks = true
	if _, err := st.PutScannedVirtualTracks(ctx, preserve); err != nil {
		t.Fatalf("preserve rescan: %v", err)
	}
	if v, _ := st.ItemByPID(ctx, pid); v.Title != "Curated VT" {
		t.Fatalf("vtrack title after rescan = %q, want Curated VT", v.Title)
	}

	// --ignore-locks (PreserveLocks=false) re-derives the .cue title.
	ignore := vtrackInput(lib.ID, "/lib/album.flac", "sha256:VE", "sha256:VC3", 8000, windows)
	ignore.PreserveLocks = false
	if _, err := st.PutScannedVirtualTracks(ctx, ignore); err != nil {
		t.Fatalf("ignore rescan: %v", err)
	}
	if v, _ := st.ItemByPID(ctx, pid); v.Title != "Track 1" {
		t.Fatalf("vtrack title after ignore-locks = %q, want Track 1", v.Title)
	}
}

// TestVirtualTracksCreateAndOffsets: a single-file rip becomes N ordinary track
// items sharing one file, each with its offset window driving its duration, and the
// rollups/stats sum the windows rather than the whole file once per track.
func TestVirtualTracksCreateAndOffsets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)

	// Frames 0..9..27 over a 360 ms file: a 9-frame (120 ms) opener and an 18-frame
	// (240 ms) remainder.
	in := vtrackInput(lib.ID, "/lib/album.mp3", "sha256:VE", "sha256:VC", 360, [][2]int64{{0, 9}, {9, 27}})
	res, err := st.PutScannedVirtualTracks(ctx, in)
	if err != nil {
		t.Fatalf("put virtual tracks: %v", err)
	}
	if !res.ItemCreated || !res.FileCreated {
		t.Fatalf("first put should create items + file: %+v", res)
	}

	items := vtItems(t, st)
	if len(items) != 2 {
		t.Fatalf("virtual tracks = %d, want 2", len(items))
	}
	t1, t2 := items[0], items[1]
	if !t1.Virtual || t1.StartFrames != 0 || t1.EndFrames != 9 || t1.DurationMS != 120 {
		t.Errorf("track 1 = virtual %v [%d,%d) frames dur %d, want virtual [0,9) dur 120",
			t1.Virtual, t1.StartFrames, t1.EndFrames, t1.DurationMS)
	}
	if !t2.Virtual || t2.StartFrames != 9 || t2.EndFrames != 27 || t2.DurationMS != 240 {
		t.Errorf("track 2 = virtual %v [%d,%d) frames dur %d, want virtual [9,27) dur 240",
			t2.Virtual, t2.StartFrames, t2.EndFrames, t2.DurationMS)
	}
	// The millisecond pair rides along, derived, for a player that seeks.
	if t2.StartMS != 120 || t2.EndMS != 360 {
		t.Errorf("track 2 ms window = [%d,%d), want [120,360)", t2.StartMS, t2.EndMS)
	}
	if t1.FilePID != t2.FilePID || t1.FilePID != res.FilePID {
		t.Fatalf("virtual tracks must share one file: %s / %s / %s", t1.FilePID, t2.FilePID, res.FilePID)
	}

	// The library total sums the two windows (360), not the file duration once per
	// track (720). Because db verify uses the same expression, it also stays clean.
	stats, err := st.Stats(ctx, "", 5)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.TotalDuration != 360 {
		t.Fatalf("stats total = %d, want 360 (window sum, not inflated per-track file duration)", stats.TotalDuration)
	}
	assertConsistent(t, st)

	// The shared file's on-disk tags are unsafe to rewrite for one virtual track.
	shared, err := st.FileSharedOrVirtual(ctx, t1.FilePID)
	if err != nil || !shared {
		t.Fatalf("FileSharedOrVirtual = %v (err %v), want true for a virtual-track file", shared, err)
	}
}

// TestVirtualTracksReconcileSet: a rescan reconciles the whole set against the file
// without forking siblings. An unchanged rescan is silent, and dropping a track
// deletes only it while the survivors keep their pids.
func TestVirtualTracksReconcileSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)

	three := func() model.PutScannedVirtualTracksInput {
		return vtrackInput(lib.ID, "/lib/album.mp3", "sha256:VE", "sha256:VC", 600,
			[][2]int64{{0, 9}, {9, 27}, {27, 45}})
	}
	if _, err := st.PutScannedVirtualTracks(ctx, three()); err != nil {
		t.Fatalf("initial put: %v", err)
	}
	before := vtItems(t, st)
	if len(before) != 3 {
		t.Fatalf("initial virtual tracks = %d, want 3", len(before))
	}
	p1, p2 := before[0].PID, before[1].PID

	// An identical rescan changes nothing and emits no change_log rows.
	seq1, _ := st.LatestChangeSeq(ctx)
	if _, err := st.PutScannedVirtualTracks(ctx, three()); err != nil {
		t.Fatalf("idempotent put: %v", err)
	}
	seq2, _ := st.LatestChangeSeq(ctx)
	if seq2 != seq1 {
		t.Fatalf("idempotent rescan emitted %d change rows, want 0", seq2-seq1)
	}
	if got := vtItems(t, st); len(got) != 3 || got[0].PID != p1 || got[1].PID != p2 {
		t.Fatalf("idempotent rescan reshaped the set: %d items", len(got))
	}

	// Drop the trailing track: only it is deleted; the survivors keep their pids
	// (linkVirtualTrackFile never detaches or deletes a sibling).
	dropped := vtrackInput(lib.ID, "/lib/album.mp3", "sha256:VE", "sha256:VC", 600,
		[][2]int64{{0, 9}, {9, 27}})
	if _, err := st.PutScannedVirtualTracks(ctx, dropped); err != nil {
		t.Fatalf("drop-track put: %v", err)
	}
	after := vtItems(t, st)
	if len(after) != 2 {
		t.Fatalf("after dropping a track, virtual tracks = %d, want 2", len(after))
	}
	if after[0].PID != p1 || after[1].PID != p2 {
		t.Fatalf("dropping a track forked its siblings: %s/%s -> %s/%s", p1, p2, after[0].PID, after[1].PID)
	}
	assertConsistent(t, st)
}

// TestVirtualTrackDurationNeverNegative: a malformed or mismatched cue whose final
// track starts past the file's probed duration must not yield a negative window
// duration; the effective-duration expression floors it at 0 so stats and rollups
// stay sane and db verify stays clean.
func TestVirtualTrackDurationNeverNegative(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)

	// The file is 120 ms, but track 2 (the last) starts at frame 15 (200 ms) with an
	// open end, so its window would compute as 120 - 200 = -80 without the floor.
	in := vtrackInput(lib.ID, "/lib/album.mp3", "sha256:VE", "sha256:VC", 120,
		[][2]int64{{0, 9}, {15, 0}})
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("put virtual tracks: %v", err)
	}
	for _, it := range vtItems(t, st) {
		if it.DurationMS < 0 {
			t.Fatalf("virtual track %s has negative duration %d", it.PID, it.DurationMS)
		}
	}
	stats, err := st.Stats(ctx, "", 5)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if stats.TotalDuration != 120 {
		t.Fatalf("stats total = %d, want 120 (the out-of-range window floors to 0)", stats.TotalDuration)
	}
	assertConsistent(t, st)
}

// TestVirtualTrackLyricsUsesWindowDuration: lyrics enrichment must key on a virtual
// track's window, not the whole shared file, or a provider that matches on duration
// (LRCLIB) is fed the wrong length and never matches.
func TestVirtualTrackLyricsUsesWindowDuration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)

	// A 60 s file (4500 frames) carved into a 3 s opening track (225 frames) and a
	// 57 s remainder.
	in := vtrackInput(lib.ID, "/lib/album.mp3", "sha256:VE", "sha256:VC", 60000,
		[][2]int64{{0, 225}, {225, 4500}})
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("put virtual tracks: %v", err)
	}

	targets, err := st.ItemsNeedingLyrics(ctx, model.EnrichQueueOptions{}, 0, 100, nil)
	if err != nil {
		t.Fatalf("items needing lyrics: %v", err)
	}
	byTitle := make(map[string]int, len(targets))
	for _, tg := range targets {
		byTitle[tg.Name] = tg.DurationSec
	}
	if got := byTitle["Track 1"]; got != 3 {
		t.Errorf("track 1 lyrics duration = %d s, want 3 s (its window, not the 60 s file)", got)
	}
	if got := byTitle["Track 2"]; got != 57 {
		t.Errorf("track 2 lyrics duration = %d s, want 57 s (window frames 225..4500)", got)
	}
}

// TestVirtualTrackWindowRoundTripsExactly is the store half of the guard the frame
// unit exists for: a window on frames not divisible by 3 must read back as the same
// frames it was written with, so a consumer converts them to the exact sample the
// disc named. Asserted on frames, never on the derived milliseconds, which are lossy
// by construction.
//
// It also pins the duration expression against the drift it would have if it
// converted each endpoint before subtracting: frames 1 to 3 is a 2-frame window,
// which is 26 ms, while 40 - 13 reports 27.
func TestVirtualTrackWindowRoundTripsExactly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)

	// Track 2 starts at cue time 03:15:22 = (3*60+15)*75 + 22 = 14647 frames, which at
	// 44.1 kHz is sample 8612436 exactly. The old millisecond path landed 15 samples
	// early.
	in := vtrackInput(lib.ID, "/lib/album.mp3", "sha256:VE", "sha256:VC", 300000,
		[][2]int64{{1, 3}, {14647, 0}})
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("put virtual tracks: %v", err)
	}

	items := vtItems(t, st)
	if len(items) != 2 {
		t.Fatalf("virtual tracks = %d, want 2", len(items))
	}
	t1, t2 := items[0], items[1]
	if t1.StartFrames != 1 || t1.EndFrames != 3 {
		t.Errorf("track 1 window = [%d,%d) frames, want [1,3)", t1.StartFrames, t1.EndFrames)
	}
	if t1.DurationMS != 26 {
		t.Errorf("track 1 duration = %d ms, want 26 (the frame delta converts as a unit; "+
			"converting each endpoint first reports 27)", t1.DurationMS)
	}
	if t2.StartFrames != 14647 {
		t.Errorf("track 2 start = %d frames, want 14647 exactly", t2.StartFrames)
	}
	if got := t2.StartFrames * 44100 / 75; got != 8612436 {
		t.Errorf("track 2 first sample at 44.1 kHz = %d, want 8612436", got)
	}
	// An open end reads back as 0 frames, and the window's duration falls through to
	// the file's own.
	if t2.EndFrames != 0 || t2.EndMS != 0 {
		t.Errorf("track 2 end = %d frames / %d ms, want 0 (runs to the end of the file)",
			t2.EndFrames, t2.EndMS)
	}
}

// TestVirtualTracksConvertFromWholeFile: a whole-file track scanned before the .cue
// existed is detached when the file is re-cataloged as virtual tracks, and carries on as
// the track that opens the file.
func TestVirtualTracksConvertFromWholeFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := openTestStore(t)

	// A plain whole-file track keyed on the essence.
	whole := input(lib.ID, "/lib/album.mp3", "sha256:VE", "sha256:VC", "Whole File")
	r, err := st.PutScannedTrack(ctx, whole)
	if err != nil {
		t.Fatalf("put whole-file track: %v", err)
	}
	wholePID := r.ItemPID
	seq0, err := st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Re-catalog the same file as a two-track rip.
	if _, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, "/lib/album.mp3", "sha256:VE", "sha256:VC", 360,
		[][2]int64{{0, 9}, {9, 27}})); err != nil {
		t.Fatalf("put virtual tracks: %v", err)
	}
	// The opening track the put made carries on under the whole file's pid, so the feed's
	// delete of the pid it was made with names the one it took.
	if gone := itemDeletes(t, st, seq0); len(gone) != 1 || gone[0].EntityPID == wholePID || gone[0].MergedInto != wholePID {
		t.Errorf("item deletes = %+v, want the opening track's first pid naming %s", gone, wholePID)
	}

	if v, err := st.ItemByPID(ctx, wholePID); err != nil || !v.Virtual || v.StartMS != 0 {
		t.Fatalf("the whole-file track's pid after conversion = %+v (err %v), want the opening virtual track", v, err)
	}
	items := vtItems(t, st)
	if len(items) != 2 {
		t.Fatalf("after conversion, items = %d, want 2 virtual tracks", len(items))
	}
	for _, it := range items {
		if !it.Virtual {
			t.Errorf("item %s is not virtual after conversion", it.PID)
		}
	}
	assertConsistent(t, st)
}

// TestForcedRescanClearsVirtualTrackProvenance: when a forced rescan rewrites a virtual
// track from its sheet, an unlocked edit the sheet does not carry is re-derived, and its
// provenance row goes with it rather than naming a value the track no longer holds.
func TestForcedRescanClearsVirtualTrackProvenance(t *testing.T) {
	t.Parallel()
	st, lib := openTestStore(t)
	ctx := context.Background()
	windows := [][2]int64{{0, 300}, {300, 600}}
	in := vtrackInput(lib.ID, "/lib/album.flac", "sha256:VE", "sha256:VC1", 8000, windows)
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("put vtracks: %v", err)
	}
	pid := vtItems(t, st)[0].PID
	if err := st.EditItemField(ctx, pid, "genre", "Jazz", model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit genre: %v", err)
	}

	in.PreserveLocks = true
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}

	v, err := st.ItemByPID(ctx, pid)
	if err != nil {
		t.Fatalf("item: %v", err)
	}
	if v.Genre != "" {
		t.Fatalf("genre = %q, want the sheet's empty genre", v.Genre)
	}
	prov, err := st.FieldProvenance(ctx, pid)
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	for _, p := range prov {
		if p.Field == "genre" {
			t.Fatalf("genre provenance survived the re-derive: %+v", p)
		}
	}
	assertConsistent(t, st)
}

// TestForcedRescanRederivesEveryFieldOfARipTrack: the rip's change check covers every field
// a plain track's does, so an unlocked catalog-only edit of any of them is re-derived from
// the sheet by a forced rescan, its provenance row retired, and the track's siblings stay
// silent. The check once compared only the title, artist, album, genre, numbers and year.
func TestForcedRescanRederivesEveryFieldOfARipTrack(t *testing.T) {
	t.Parallel()
	st, lib := openTestStore(t)
	ctx := context.Background()
	in := vtrackInput(lib.ID, "/lib/album.flac", "sha256:VE", "sha256:VC1", 8000, [][2]int64{{0, 300}, {300, 600}})
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("put vtracks: %v", err)
	}
	items := vtItems(t, st)
	edited, sibling := items[0].PID, items[1].PID
	fields := map[string]string{"composer": "Someone", "comment": "Noted", "bpm": "120", "isrc": "USRC17607839"}
	if err := st.EditItemFields(ctx, edited, fields, model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatalf("edit: %v", err)
	}
	seq, err := st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}

	in.PreserveLocks = true
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}

	v, err := st.ItemByPID(ctx, edited)
	if err != nil {
		t.Fatalf("item: %v", err)
	}
	if v.Composer != "" || v.BPM != 0 || v.ISRC != "" {
		t.Errorf("composer %q bpm %d isrc %q, want the sheet's empty values back", v.Composer, v.BPM, v.ISRC)
	}
	prov, err := st.FieldProvenance(ctx, edited)
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	for _, p := range prov {
		if _, edit := fields[p.Field]; edit {
			t.Errorf("%s provenance survived the re-derive: %+v", p.Field, p)
		}
	}
	rows, err := st.ChangesSince(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	deltas := map[model.PID]int{}
	for _, r := range rows {
		if r.EntityType == "item" {
			deltas[r.EntityPID]++
		}
	}
	if deltas[edited] != 1 || deltas[sibling] != 0 {
		t.Errorf("item deltas = %v, want one for the re-derived track and none for its sibling", deltas)
	}
	assertConsistent(t, st)
}

// TestRipRescanKeepsEnrichmentFills: a value enrichment filled on a rip's track stays
// through a rescan that rewrites the track from an edited sheet, while the sheet says
// nothing for that field.
func TestRipRescanKeepsEnrichmentFills(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStoreAt(t)
	db := roConn(t, dbPath)
	in := vtrackInput(lib.ID, "/lib/album.flac", "sha256:VE", "sha256:VC1", 8000, [][2]int64{{0, 300}, {300, 600}})
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("put vtracks: %v", err)
	}
	pid := vtItems(t, st)[0].PID
	if err := st.ApplyItemFields(ctx, model.ItemFieldsEnrichment{ItemID: itemRowID(t, db, pid), PID: pid,
		Matched: true, Provider: "mb", Fields: map[string]string{"bpm": "120"}}); err != nil {
		t.Fatalf("fill bpm: %v", err)
	}
	in.PreserveLocks = true
	for i := range in.Tracks {
		in.Tracks[i].Item.Title += " (edited)"
	}
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	v, err := st.ItemByPID(ctx, pid)
	if err != nil || !strings.HasSuffix(v.Title, "(edited)") || v.BPM != 120 {
		t.Fatalf("after the rescan: title %q bpm %d (err %v), want the sheet's title and the fill kept", v.Title, v.BPM, err)
	}
}

// TestRipRescanKeepsAGenreFillWithoutRewriting: the rip's change check compares the
// genre, so a genre enrichment filled must be carried over the silent sheet, or every
// rescan of the unchanged rip would rewrite its tracks.
func TestRipRescanKeepsAGenreFillWithoutRewriting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStoreAt(t)
	db := roConn(t, dbPath)
	in := vtrackInput(lib.ID, "/lib/album.flac", "sha256:VE", "sha256:VC1", 8000, [][2]int64{{0, 300}, {300, 600}})
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("put vtracks: %v", err)
	}
	var rgID int64
	var rgPID string
	if err := db.QueryRow("SELECT id, pid FROM release_group").Scan(&rgID, &rgPID); err != nil {
		t.Fatalf("release group: %v", err)
	}
	if err := st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{ReleaseGroupID: rgID, PID: model.PID(rgPID),
		Matched: true, Genres: []string{"Ambient"}, GenreProvider: "mb"}); err != nil {
		t.Fatalf("fill genre: %v", err)
	}
	seq, err := st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in.PreserveLocks = true
	for range 2 {
		if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
			t.Fatalf("rescan: %v", err)
		}
	}
	for _, it := range vtItems(t, st) {
		if it.Genre != "Ambient" {
			t.Errorf("%s genre = %q, want the fill kept", it.Title, it.Genre)
		}
	}
	rows, err := st.ChangesSince(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.EntityType == "item" {
			t.Errorf("item delta %+v from rescans of an unchanged rip, want none", r)
		}
	}
}

// TestRipTrackTakesANewDiscNumber: the rip's change check compares the disc, so a rip
// first carved without one takes the disc its file or folder now states.
func TestRipTrackTakesANewDiscNumber(t *testing.T) {
	t.Parallel()
	st, lib := openTestStore(t)
	ctx := context.Background()
	in := vtrackInput(lib.ID, "/lib/CD2/album.flac", "sha256:VE", "sha256:VC1", 8000, [][2]int64{{0, 300}, {300, 600}})
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("put vtracks: %v", err)
	}
	for i := range in.Tracks {
		in.Tracks[i].Track.DiscNo = 2
	}
	if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	for _, it := range vtItems(t, st) {
		if it.DiscNo != 2 {
			t.Errorf("%s disc = %d, want 2", it.Title, it.DiscNo)
		}
	}
}

// TestVirtualTrackRipCopyAddsAlternates: a copy of a cue rip (the same audio and sheet)
// gives each virtual track an alternate edge on the copy carrying the same window, the
// primaries stay on the original, and dropping the copy drops only the alternates.
func TestVirtualTrackRipCopyAddsAlternates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, _ := openStoreAt(t)
	lib, root := addCopyLibrary(t, st)
	orig, cp := filepath.Join(root, "a", "album.flac"), filepath.Join(root, "b", "album.flac")
	touch(t, orig)
	touch(t, cp)
	windows := [][2]int64{{0, 9}, {9, 27}, {27, 0}}
	r1, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, orig, "sha256:VE", "sha256:VC", 600, windows))
	if err != nil {
		t.Fatal(err)
	}
	seq := headSeq(t, st)
	rc, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, cp, "sha256:VE", "sha256:VC2", 600, windows))
	if err != nil {
		t.Fatal(err)
	}
	if !rc.AttachedAsCopy || rc.ItemCreated {
		t.Fatalf("rip copy = %+v, want it attached as a copy", rc)
	}
	items := vtItems(t, st)
	if len(items) != 3 {
		t.Fatalf("virtual tracks = %d, want 3", len(items))
	}
	for _, it := range items {
		if it.FilePID != r1.FilePID || it.Title == "" {
			t.Errorf("track %s plays %s, want the original %s", it.PID, it.FilePID, r1.FilePID)
		}
	}
	type edge struct {
		role       string
		start, end int64
	}
	edgesOf := func(file model.PID) map[string]edge {
		rows, err := roConn(t, dbPath).QueryContext(ctx, `SELECT pi.pid, itf.role, itf.start_frames, COALESCE(itf.end_frames, 0)
			FROM item_file itf JOIN file f ON f.id = itf.file_id JOIN playable_item pi ON pi.id = itf.item_id
			WHERE f.pid = ?`, string(file))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]edge{}
		for rows.Next() {
			var pid string
			var e edge
			if err := rows.Scan(&pid, &e.role, &e.start, &e.end); err != nil {
				t.Fatal(err)
			}
			out[pid] = e
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	want := edgesOf(r1.FilePID)
	got := edgesOf(rc.FilePID)
	if len(got) != 3 {
		t.Fatalf("copy edges = %+v, want one per track", got)
	}
	for pid, e := range want {
		if e.role != "primary" || got[pid] != (edge{"alternate", e.start, e.end}) {
			t.Errorf("track %s: original %+v, copy %+v; want the copy an alternate over the same window", pid, e, got[pid])
		}
	}
	var updates int
	for _, c := range changesAfter(t, st, seq) {
		if c.EntityType == "item" && c.Op == model.OpUpdate {
			updates++
		}
	}
	if updates != 3 {
		t.Errorf("item updates = %d, want one per track", updates)
	}
	if ds := diagsOf(t, st, rc.FilePID, model.DiagDuplicateCopy); len(ds) != 1 || ds[0].Detail != orig {
		t.Errorf("copy diagnostics = %+v, want one naming %s", ds, orig)
	}

	seq = headSeq(t, st)
	if again, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, cp, "sha256:VE", "sha256:VC2", 600, windows)); err != nil || !again.AttachedAsCopy {
		t.Fatalf("copy re-put = %+v (err %v), want it kept a copy", again, err)
	}
	if cs := changesAfter(t, st, seq); len(cs) != 0 {
		t.Errorf("copy re-put deltas = %+v, want none", cs)
	}

	if _, err := st.DetachFile(ctx, rc.FilePID, model.ArchivePermanent, ""); err != nil {
		t.Fatal(err)
	}
	for _, it := range vtItems(t, st) {
		if it.State != model.StatePresent || it.FilePID != r1.FilePID {
			t.Errorf("after dropping the copy, track %s = %s on %s, want present on the original", it.PID, it.State, it.FilePID)
		}
	}
	if left := edgesOf(r1.FilePID); len(left) != 3 {
		t.Errorf("original edges after dropping the copy = %+v, want all three", left)
	}
	assertConsistent(t, st)
}

// TestVirtualTrackRipCopyWaitsForReconciliation: a rip copy re-read while the original's
// path is missing keeps its alternates (mid-walk the original may have moved), and
// reconciling the gone rip makes the copy every track's primary.
func TestVirtualTrackRipCopyWaitsForReconciliation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _, _ := openStoreAt(t)
	lib, root := addCopyLibrary(t, st)
	orig, cp := filepath.Join(root, "a", "album.flac"), filepath.Join(root, "b", "album.flac")
	touch(t, orig)
	touch(t, cp)
	windows := [][2]int64{{0, 9}, {9, 0}}
	r1, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, orig, "sha256:VE", "sha256:VC", 600, windows))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, cp, "sha256:VE", "sha256:VC2", 600, windows)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(orig); err != nil {
		t.Fatal(err)
	}
	rc, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, cp, "sha256:VE", "sha256:VC2", 600, windows))
	if err != nil {
		t.Fatal(err)
	}
	if !rc.AttachedAsCopy {
		t.Errorf("re-read copy = %+v, want it kept the copy", rc)
	}
	if _, err := st.MarkFilesMissing(ctx, []model.PID{r1.FilePID}); err != nil {
		t.Fatal(err)
	}
	items := vtItems(t, st)
	if len(items) != 2 {
		t.Fatalf("virtual tracks = %d, want 2", len(items))
	}
	for _, it := range items {
		if it.FilePID != rc.FilePID {
			t.Errorf("track %s plays %s, want the copy %s", it.PID, it.FilePID, rc.FilePID)
		}
		if got := rolesOf(t, st, it.PID); len(got) != 1 || got[rc.FilePID] != "primary" {
			t.Errorf("track %s edges = %v, want the copy alone as primary", it.PID, got)
		}
	}
	assertConsistent(t, st)
}

// TestEssenceRekeyLeavesARipCopysTracks: a rip copy re-read as a plain track under a new
// essence digest (unchanged bytes) does not re-key one of the virtual tracks its windows
// back; the whole file gets an item of its own.
func TestEssenceRekeyLeavesARipCopysTracks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib, root := openCopyStore(t)
	orig, cp := filepath.Join(root, "a", "album.flac"), filepath.Join(root, "b", "album.flac")
	touch(t, orig)
	touch(t, cp)
	windows := [][2]int64{{0, 9}, {9, 27}, {27, 0}}
	if _, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, orig, "sha256:VE", "sha256:VC", 600, windows)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, cp, "sha256:VE", "sha256:VC2", 600, windows)); err != nil {
		t.Fatal(err)
	}
	tracks := map[model.PID]bool{}
	for _, it := range vtItems(t, st) {
		tracks[it.PID] = true
	}
	res := mustPut(t, st, input(lib.ID, cp, "sha256:VE2", "sha256:VC2", "Whole"))
	if tracks[res.ItemPID] || !res.ItemCreated {
		t.Errorf("re-read = %+v, want a new item rather than virtual track %s", res, res.ItemPID)
	}
}

// TestRipComesBackFromMissing: the tracks of a rip reconciliation marked missing come
// back when the rip is read again at its path, and when a copy of it arrives in another
// library, which then plays them.
func TestRipComesBackFromMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib, root := openCopyStore(t)
	other, otherRoot := addCopyLibrary(t, st)
	orig := filepath.Join(root, "a", "album.flac")
	touch(t, orig)
	windows := [][2]int64{{0, 9}, {9, 27}, {27, 0}}
	r1, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, orig, "sha256:VE", "sha256:VC", 600, windows))
	if err != nil {
		t.Fatal(err)
	}
	allState := func(want model.ItemState) bool {
		for _, it := range vtItems(t, st) {
			if it.State != want {
				return false
			}
		}
		return true
	}
	if _, err := st.MarkFilesMissing(ctx, []model.PID{r1.FilePID}); err != nil || !allState(model.StateMissing) {
		t.Fatalf("reconcile err %v, want every track missing", err)
	}
	if _, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, orig, "sha256:VE", "sha256:VC", 600, windows)); err != nil {
		t.Fatal(err)
	}
	if !allState(model.StatePresent) {
		t.Error("the rip read again at its path left its tracks missing")
	}

	if err := os.Remove(orig); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MarkFilesMissing(ctx, []model.PID{r1.FilePID}); err != nil || !allState(model.StateMissing) {
		t.Fatalf("reconcile err %v, want every track missing again", err)
	}
	cp := filepath.Join(otherRoot, "album.flac")
	touch(t, cp)
	rc, err := st.PutScannedVirtualTracks(ctx, vtrackInput(other.ID, cp, "sha256:VE", "sha256:VC2", 600, windows))
	if err != nil {
		t.Fatal(err)
	}
	if !allState(model.StatePresent) {
		t.Error("the copy left the tracks missing")
	}
	for _, it := range vtItems(t, st) {
		if it.FilePID != rc.FilePID {
			t.Errorf("track %s plays %s, want the copy %s", it.PID, it.FilePID, rc.FilePID)
		}
	}
}

// ripCopies catalogs n copies of one three-track rip, the first the original, and returns
// each put's result and path.
func ripCopies(t *testing.T, st *sqlite.Store, lib *model.Library, root string, n int) ([]*model.ScanItemResult, []string) {
	t.Helper()
	windows := [][2]int64{{0, 9}, {9, 27}, {27, 0}}
	var res []*model.ScanItemResult
	var paths []string
	for i := range n {
		p := filepath.Join(root, fmt.Sprintf("r%d", i+1), "album.flac")
		touch(t, p)
		r, err := st.PutScannedVirtualTracks(context.Background(),
			vtrackInput(lib.ID, p, "sha256:VE", fmt.Sprintf("sha256:VC%d", i+1), 600, windows))
		if err != nil {
			t.Fatal(err)
		}
		res, paths = append(res, r), append(paths, p)
	}
	return res, paths
}

// TestRipTrackDroppedFromTheOriginalStaysOnItsCopy: a track the original rip's sheet no
// longer declares is still backed by a copy whose sheet does, so the copy takes it over
// rather than the track being deleted with its plays and stars. The copy is still a copy
// of the original for the other tracks.
func TestRipTrackDroppedFromTheOriginalStaysOnItsCopy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib, root := openCopyStore(t)
	rips, paths := ripCopies(t, st, lib, root, 2)
	third := vtItems(t, st)[2]
	res, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, paths[0], "sha256:VE", "sha256:VC1", 600, [][2]int64{{0, 9}, {9, 27}}))
	if err != nil {
		t.Fatal(err)
	}
	items := vtItems(t, st)
	if len(items) != 3 || items[2].PID != third.PID || items[2].FilePID != rips[1].FilePID {
		t.Fatalf("tracks = %+v, want track 3 kept and played from the copy %s", items, rips[1].FilePID)
	}
	if got := promotedPIDs(res.Promoted); len(got) != 1 || got[0] != rips[1].FilePID {
		t.Errorf("promoted = %v, want the copy", got)
	}
	if ds := diagsOf(t, st, rips[1].FilePID, model.DiagDuplicateCopy); len(ds) != 1 || ds[0].Detail != paths[0] {
		t.Errorf("copy diagnostics = %+v, want it still naming the original %s", ds, paths[0])
	}
}

// TestRipCopyDiagnosticsFollowAPromotion: when the original rip goes and a copy plays its
// tracks, another copy's diagnostic names the copy now playing them.
func TestRipCopyDiagnosticsFollowAPromotion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib, root := openCopyStore(t)
	rips, paths := ripCopies(t, st, lib, root, 3)
	if _, err := st.DetachFile(ctx, rips[0].FilePID, model.ArchivePermanent, ""); err != nil {
		t.Fatal(err)
	}
	for _, it := range vtItems(t, st) {
		if it.FilePID != rips[1].FilePID {
			t.Fatalf("track %s plays %s, want the first copy %s", it.PID, it.FilePID, rips[1].FilePID)
		}
	}
	if ds := diagsOf(t, st, rips[2].FilePID, model.DiagDuplicateCopy); len(ds) != 1 || ds[0].Detail != paths[1] {
		t.Errorf("second copy diagnostics = %+v, want one naming %s", ds, paths[1])
	}
	if ds := diagsOf(t, st, rips[1].FilePID, model.DiagDuplicateCopy); len(ds) != 0 {
		t.Errorf("promoted copy diagnostics = %+v, want none", ds)
	}
}

// TestRipRelinkFollowsAChangedWindow: a rip moved in the same pass as an edit to one
// track's window relinks its own row, so the other tracks keep their identity and only the
// edited track is replaced, as the edit made in place would do.
func TestRipRelinkFollowsAChangedWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib, root := openCopyStore(t)
	orig, moved := filepath.Join(root, "a", "album.flac"), filepath.Join(root, "b", "album.flac")
	touch(t, orig)
	r1, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, orig, "sha256:VE", "sha256:VC", 600, [][2]int64{{0, 9}, {9, 27}, {27, 0}}))
	if err != nil {
		t.Fatal(err)
	}
	before := vtItems(t, st)
	if err := os.Remove(orig); err != nil {
		t.Fatal(err)
	}
	touch(t, moved)
	r2, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, moved, "sha256:VE", "sha256:VC", 600, [][2]int64{{0, 9}, {9, 30}, {30, 0}}))
	if err != nil {
		t.Fatal(err)
	}
	if !r2.Relinked || r2.FilePID != r1.FilePID {
		t.Errorf("moved rip = %+v, want its row %s relinked", r2, r1.FilePID)
	}
	after := vtItems(t, st)
	if len(after) != 3 || after[0].PID != before[0].PID || after[1].PID != before[1].PID || after[2].PID == before[2].PID {
		t.Errorf("tracks = %v, want the first two kept and the third replaced", after)
	}
}

// itemDeletes returns the item deletes the change feed holds after seq.
func itemDeletes(t *testing.T, st *sqlite.Store, seq int64) []model.Change {
	t.Helper()
	changes, err := st.ChangesSince(context.Background(), seq)
	if err != nil {
		t.Fatalf("ChangesSince: %v", err)
	}
	var out []model.Change
	for _, c := range changes {
		if c.EntityType == "item" && c.Op == model.OpDelete {
			out = append(out, c)
		}
	}
	return out
}

// TestAWholeFileBecomingARipCopyFoldsIntoItsTracks: a byte copy of a rip read as one
// whole-file track before its sheet arrived, then read with the sheet, backs the rip's
// tracks as alternates; the whole-file item folds into them rather than staying present
// with no file, its star landing on the opening track.
func TestAWholeFileBecomingARipCopyFoldsIntoItsTracks(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t)
	ctx := context.Background()
	root := t.TempDir()
	lib, err := st.EnsureLibrary(ctx, &model.Library{Root: []byte(root), DisplayRoot: root, Mode: model.ModeManaged, Profile: "waxbin-native"})
	if err != nil {
		t.Fatal(err)
	}
	g, f := filepath.Join(root, "a", "album.flac"), filepath.Join(root, "b", "album.flac")
	for _, p := range []string{g, f} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	windows := [][2]int64{{0, 300}, {300, 600}}
	if _, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, g, "sha256:VE", "sha256:G", 8000, windows)); err != nil {
		t.Fatal(err)
	}
	r, err := st.PutScannedTrack(ctx, input(lib.ID, f, "sha256:VE", "sha256:F", "Whole"))
	if err != nil {
		t.Fatal(err)
	}
	whole := r.ItemPID
	if _, err := st.SetStar(ctx, "", whole, true, nil); err != nil {
		t.Fatal(err)
	}
	seq0, err := st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutScannedVirtualTracks(ctx, vtrackInput(lib.ID, f, "sha256:VE", "sha256:F", 8000, windows)); err != nil {
		t.Fatal(err)
	}
	if v, err := st.ItemByPID(ctx, whole); err == nil {
		t.Fatalf("the whole-file item is still in the catalog (state %s, file %q), want it folded into the rip", v.State, v.FilePID)
	}
	items := vtItems(t, st)
	if len(items) != 2 {
		t.Fatalf("items = %d, want the rip's two tracks", len(items))
	}
	var opener model.PID
	for _, it := range items {
		ps, err := st.PlayStateFor(ctx, "", it.PID)
		if err != nil {
			t.Fatal(err)
		}
		if want := it.StartMS == 0; ps.Starred != want {
			t.Errorf("track at %d ms starred = %v, want %v (the star goes to the opening track)", it.StartMS, ps.Starred, want)
		}
		if it.StartMS == 0 {
			opener = it.PID
		}
	}
	if gone := itemDeletes(t, st, seq0); len(gone) != 1 || gone[0].EntityPID != whole || gone[0].MergedInto != opener {
		t.Errorf("item deletes = %+v, want the whole-file item's naming the opening track %s", gone, opener)
	}
	rep, err := st.VerifyDerived(ctx)
	if err != nil || !rep.Consistent() {
		t.Errorf("verify = %+v (err %v), want consistent", rep, err)
	}
}
