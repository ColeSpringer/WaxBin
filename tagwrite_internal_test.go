package waxbin

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/organize"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
	wlerr "github.com/colespringer/waxlabel/waxerr"
)

// TestBookTagEditsClearDescriptionClearsTheLongForm: the reader folds DESCRIPTION and
// LONGDESCRIPTION into one description, so a clear has to empty both or the long form
// reads back as the old value. A set writes the short key alone and leaves the long
// form, which may hold a fuller text, in place.
func TestBookTagEditsClearDescriptionClearsTheLongForm(t *testing.T) {
	t.Parallel()
	cleared := map[string]bool{}
	for _, e := range bookTagEditsForFields(map[string]string{"description": ""}, "", "") {
		if len(e.Values) != 0 {
			t.Errorf("clear wrote %s=%v, want an empty edit", e.Key, e.Values)
		}
		cleared[e.Key] = true
	}
	if !cleared["DESCRIPTION"] || !cleared["LONGDESCRIPTION"] || len(cleared) != 2 {
		t.Errorf("a description clear touched %v, want DESCRIPTION and LONGDESCRIPTION", cleared)
	}
	set := bookTagEditsForFields(map[string]string{"description": "Short."}, "", "")
	if len(set) != 1 || set[0].Key != "DESCRIPTION" || len(set[0].Values) != 1 || set[0].Values[0] != "Short." {
		t.Errorf("a description set produced %+v, want DESCRIPTION alone", set)
	}
}

// TestBookTagEditsClearTitleSortClearsTitleSort: a book titled by its TITLE reads its
// spelling from TITLESORT when ALBUMSORT is empty, so a clear has to empty both; a set
// writes ALBUMSORT alone, which the reader takes first.
func TestBookTagEditsClearTitleSortClearsTitleSort(t *testing.T) {
	t.Parallel()
	cleared := map[string]bool{}
	for _, e := range bookTagEditsForFields(map[string]string{"title_sort": ""}, "", "") {
		if len(e.Values) != 0 {
			t.Errorf("clear wrote %s=%v, want an empty edit", e.Key, e.Values)
		}
		cleared[e.Key] = true
	}
	if !cleared["ALBUMSORT"] || !cleared["TITLESORT"] || len(cleared) != 2 {
		t.Errorf("a title_sort clear touched %v, want ALBUMSORT and TITLESORT", cleared)
	}
	set := bookTagEditsForFields(map[string]string{"title_sort": "Tokyo Story"}, "", "")
	if len(set) != 1 || set[0].Key != "ALBUMSORT" || len(set[0].Values) != 1 || set[0].Values[0] != "Tokyo Story" {
		t.Errorf("a title_sort set produced %+v, want ALBUMSORT alone", set)
	}
}

func TestReplayGainEdits(t *testing.T) {
	t.Parallel()
	// A standalone track (no album) writes track keys and CLEARS the album keys, so
	// stale album gain from a former album membership is removed on disk.
	e, gain := replayGainEdits(model.ReplayGainRow{Codec: "mp3", TrackGainDB: -6.35, TrackPeak: 0.988})
	if !hasEdit(e, "REPLAYGAIN_TRACK_GAIN", "-6.35 dB") || !hasEdit(e, "REPLAYGAIN_TRACK_PEAK", "0.988000") {
		t.Errorf("track-only edits wrong: %+v", e)
	}
	if !isClear(e, "REPLAYGAIN_ALBUM_GAIN") || !isClear(e, "REPLAYGAIN_ALBUM_PEAK") {
		t.Errorf("track-only edits must clear album keys: %+v", e)
	}
	if hasKey(e, "R128_TRACK_GAIN") {
		t.Errorf("non-opus track must not contain R128 keys: %+v", e)
	}
	if gain != nil {
		t.Errorf("mp3 asked for a header gain of %d; only Ogg Opus has one", *gain)
	}

	// An album member gets track + album keys.
	e, _ = replayGainEdits(model.ReplayGainRow{Codec: "flac", TrackGainDB: -6.0, HasAlbum: true, AlbumGainDB: -5.5, AlbumPeak: 0.99})
	if !hasKey(e, "REPLAYGAIN_ALBUM_GAIN") || !hasKey(e, "REPLAYGAIN_ALBUM_PEAK") {
		t.Errorf("album member missing album keys: %+v", e)
	}

	// Opus outside Ogg keeps the old arm: the tags carry the whole gain, because
	// nothing here can reach an MP4 or Matroska file's header.
	e, gain = replayGainEdits(model.ReplayGainRow{Codec: "opus", Container: "matroska", TrackGainDB: -5.0, HasAlbum: true, AlbumGainDB: -4.0})
	if !hasEdit(e, "R128_TRACK_GAIN", "-2560") || !hasEdit(e, "R128_ALBUM_GAIN", "-2304") {
		t.Errorf("opus in matroska: edits %+v, want the whole gain in the tags", e)
	}
	if hasKey(e, "REPLAYGAIN_TRACK_GAIN") {
		t.Errorf("opus should not use REPLAYGAIN_* keys: %+v", e)
	}
	if gain != nil {
		t.Errorf("opus in matroska asked for a header gain of %d; only Ogg has one", *gain)
	}
}

// TestReplayGainEditsOggOpusHeader: in an Ogg file the header carries the album to
// -18 LUFS and each tag carries the rest of the way to -23. So the album tag is a
// flat -1280 (the 5 dB between the two references) and the track tag is that plus
// the track's distance from the album, whatever the header ends up as.
func TestReplayGainEditsOggOpusHeader(t *testing.T) {
	t.Parallel()
	// An album member. Header = the album gain; album tag = -1280; track tag =
	// -1280 plus (track - album), here -5 - -4 = -1 dB = -256 steps.
	e, gain := replayGainEdits(model.ReplayGainRow{
		Codec: "opus", Container: "ogg",
		TrackGainDB: -5.0, TrackPeak: 0.5,
		HasAlbum: true, AlbumGainDB: -4.0, AlbumPeak: 0.5,
	})
	if gain == nil || *gain != q78(-4.0) {
		t.Fatalf("header gain = %v, want %d (the album gain)", gain, q78(-4.0))
	}
	if !hasEdit(e, "R128_ALBUM_GAIN", "-1280") {
		t.Errorf("album tag wrong: %+v", e)
	}
	if !hasEdit(e, "R128_TRACK_GAIN", strconv.Itoa(-1280-256)) {
		t.Errorf("track tag wrong: %+v", e)
	}
	// Header plus tag is the whole gain to -23, which is what a tag-aware player
	// applies. That identity is the point of the scheme.
	if *gain+(-1280-256) != r128Gain(-5.0) {
		t.Errorf("header %d plus track tag %d != the whole -23 gain %d", *gain, -1280-256, r128Gain(-5.0))
	}
	// Another tagger's REPLAYGAIN_* keys go: beside the header, a player honouring
	// them would apply the gain twice.
	for _, k := range []string{"REPLAYGAIN_TRACK_GAIN", "REPLAYGAIN_TRACK_PEAK", "REPLAYGAIN_ALBUM_GAIN", "REPLAYGAIN_ALBUM_PEAK"} {
		if !isClear(e, k) {
			t.Errorf("Ogg Opus edits do not clear %s: %+v", k, e)
		}
	}

	// A standalone track: the header carries the track's own gain, the track tag is
	// the flat -1280, and the album key is cleared.
	e, gain = replayGainEdits(model.ReplayGainRow{
		Codec: "opus", Container: "ogg", TrackGainDB: -5.0, TrackPeak: 0.5,
	})
	if gain == nil || *gain != q78(-5.0) {
		t.Fatalf("header gain = %v, want %d (the track gain)", gain, q78(-5.0))
	}
	if !hasEdit(e, "R128_TRACK_GAIN", "-1280") || !isClear(e, "R128_ALBUM_GAIN") {
		t.Errorf("standalone edits wrong: %+v", e)
	}
}

// TestReplayGainEditsOggOpusPeakCap: every decoder applies the header before it
// reads a tag, and R128 has no peak tag a player could protect itself with, so a
// quiet album's positive header is capped at the point its own sample peak reaches
// full scale. The tags grow by exactly what the cap took, so a tag-aware player
// still lands at -23.
func TestReplayGainEditsOggOpusPeakCap(t *testing.T) {
	t.Parallel()
	// +6 dB of album gain against a peak of 0.9: 0.9 * 2.0 is well past full scale.
	// The cap is -20*log10(0.9) = 0.9151 dB, 234.3 steps, rounded down to 234.
	const albumGain, peak = 6.0, 0.9
	const capped = 234
	e, gain := replayGainEdits(model.ReplayGainRow{
		Codec: "opus", Container: "ogg",
		TrackGainDB: albumGain, TrackPeak: peak,
		HasAlbum: true, AlbumGainDB: albumGain, AlbumPeak: peak,
	})
	if gain == nil || *gain != capped {
		t.Fatalf("header gain = %v, want the capped %d rather than %d", gain, capped, q78(albumGain))
	}
	// The tags absorb the difference: each is its whole -23 gain less the header.
	if !hasEdit(e, "R128_ALBUM_GAIN", strconv.Itoa(r128Gain(albumGain)-capped)) ||
		!hasEdit(e, "R128_TRACK_GAIN", strconv.Itoa(r128Gain(albumGain)-capped)) {
		t.Errorf("tags did not absorb the cap: %+v", e)
	}

	// The cap rounds down, never to nearest. A peak of 0.6 caps at 1135.87 steps, and
	// rounding that up to 1136 would carry the peak just past full scale.
	_, gain = replayGainEdits(model.ReplayGainRow{Codec: "opus", Container: "ogg", TrackGainDB: albumGain, TrackPeak: 0.6})
	if gain == nil || *gain != 1135 {
		t.Fatalf("header gain = %v, want 1135", gain)
	}
	if got := 0.6 * math.Pow(10, float64(*gain)/256/20); got > 1 {
		t.Errorf("the capped header carries a 0.6 peak to %.6f, past full scale", got)
	}

	// A silent row states a peak of 0, which has no logarithm; it is left uncapped.
	_, gain = replayGainEdits(model.ReplayGainRow{
		Codec: "opus", Container: "ogg", TrackGainDB: albumGain, TrackPeak: 0,
	})
	if gain == nil || *gain != q78(albumGain) {
		t.Fatalf("header gain = %v, want the uncapped %d for a peak of 0", gain, q78(albumGain))
	}
}

func TestR128Gain(t *testing.T) {
	t.Parallel()
	// WaxBin gain references -18 LUFS; R128 references -23, so 5 dB is subtracted,
	// then Q7.8: (-5 - 5) * 256 = -2560.
	if got := r128Gain(-5.0); got != -2560 {
		t.Errorf("r128Gain(-5.0) = %d, want -2560", got)
	}
	// 5 dB gain -> (5-5)*256 = 0.
	if got := r128Gain(5.0); got != 0 {
		t.Errorf("r128Gain(5.0) = %d, want 0", got)
	}
	// q78 is the plain scale-and-round the two share.
	if got := q78(-6.0); got != -1536 {
		t.Errorf("q78(-6.0) = %d, want -1536", got)
	}
	if got := q78(0); got != 0 {
		t.Errorf("q78(0) = %d, want 0", got)
	}
}

// TestReplayGainWriteBackAlbum scans two tracks of one album, records loudness,
// aggregates album gain, writes it back, and confirms each file carries both the
// track and album ReplayGain tags, and that the catalog's file row was updated so
// the scan fast-path recognizes WaxBin's own write.
func TestReplayGainWriteBackAlbum(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, Options{
		DBPath: db, WriteReplayGainTags: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()

	// Two distinct-essence tracks sharing one album.
	writeRaw(t, filepath.Join(root, "a.mp3"), testaudio.BuildMP3WithAudio("A", "The Band", "One", 1, testaudio.AudioWithSeed(1)))
	writeRaw(t, filepath.Join(root, "b.mp3"), testaudio.BuildMP3WithAudio("B", "The Band", "One", 2, testaudio.AudioWithSeed(2)))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}

	// Record loudness for each track directly (no decoder needed in the test env).
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 2 {
		t.Fatalf("query items: %v (n=%d)", err, len(items))
	}
	for i, it := range items {
		f, err := lib.store.FileByPID(ctx, it.FilePID)
		if err != nil {
			t.Fatalf("file by pid: %v", err)
		}
		if err := lib.store.PutAnalysis(ctx, model.AnalysisInput{
			AnalysisVersion: 1,
			Fingerprint:     model.FingerprintInput{FilePID: it.FilePID, EssenceHash: f.EssenceHash, AlgoVersion: 1, FP: []byte{}},
			Loudness:        &model.LoudnessData{IntegratedLUFS: -12 - float64(i), TrackGainDB: -6 - float64(i), TrackPeak: 0.9},
		}); err != nil {
			t.Fatalf("put analysis: %v", err)
		}
	}
	if err := lib.store.RefreshAlbumGain(ctx); err != nil {
		t.Fatalf("album gain: %v", err)
	}

	c, err := lib.writeReplayGainTags(ctx)
	if err != nil {
		t.Fatalf("write rg tags: %v", err)
	}
	if c.written != 2 {
		t.Fatalf("wrote %d rg tags, want 2", c.written)
	}
	if c.failed != 0 || c.unrepresented != 0 {
		t.Fatalf("clean run reported failed=%d unrepresented=%d, want 0/0", c.failed, c.unrepresented)
	}

	// Each file now carries track + album ReplayGain, and its catalog row's content
	// hash/mtime match the new bytes (so a rescan won't re-hash it).
	for _, it := range items {
		doc, err := waxlabel.ParseFile(ctx, string(it.Path))
		if err != nil {
			t.Fatalf("parse %s: %v", it.Path, err)
		}
		if v, ok := doc.Tags().First(tag.ReplayGainTrackGain); !ok || v == "" {
			t.Errorf("%s missing REPLAYGAIN_TRACK_GAIN", it.Path)
		}
		if v, ok := doc.Tags().First(tag.ReplayGainAlbumGain); !ok || v == "" {
			t.Errorf("%s missing REPLAYGAIN_ALBUM_GAIN", it.Path)
		}

		f, err := lib.store.FileByPID(ctx, it.FilePID)
		if err != nil {
			t.Fatalf("file after: %v", err)
		}
		info, err := os.Stat(string(it.Path))
		if err != nil {
			t.Fatal(err)
		}
		if f.Size != info.Size() || f.MTimeNS != info.ModTime().UnixNano() {
			t.Errorf("catalog file state not updated after RG write: db(%d,%d) disk(%d,%d)",
				f.Size, f.MTimeNS, info.Size(), info.ModTime().UnixNano())
		}
	}
}

// TestReplayGainWriteBackCountsFailures is the regression test for the defect this
// counter exists to fix: writeReplayGainTags used to log-and-continue on a write
// error, so a run against a read-only library reported success with nothing
// written, which is indistinguishable from a run with nothing to write.
func TestReplayGainWriteBackCountsFailures(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only bit, so the write would succeed")
	}
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, Options{
		DBPath: db, WriteReplayGainTags: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()

	writeRaw(t, filepath.Join(root, "a.mp3"), testaudio.BuildMP3WithAudio("A", "The Band", "One", 1, testaudio.AudioWithSeed(1)))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("query items: %v (n=%d)", err, len(items))
	}
	f, err := lib.store.FileByPID(ctx, items[0].FilePID)
	if err != nil {
		t.Fatalf("file by pid: %v", err)
	}
	if err := lib.store.PutAnalysis(ctx, model.AnalysisInput{
		AnalysisVersion: 1,
		Fingerprint:     model.FingerprintInput{FilePID: items[0].FilePID, EssenceHash: f.EssenceHash, AlgoVersion: 1, FP: []byte{}},
		Loudness:        &model.LoudnessData{IntegratedLUFS: -12, TrackGainDB: -6, TrackPeak: 0.9},
	}); err != nil {
		t.Fatalf("put analysis: %v", err)
	}

	// The write is atomic (a rewrite into the directory), so removing the directory's
	// write bit is what makes it fail. Windows ignores that bit on a directory, so
	// there the blocker is an open handle on the target: WaxLabel documents that a
	// handle the caller still holds on the path fails the replacing rename.
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	if runtime.GOOS == "windows" {
		h, err := os.Open(string(items[0].Path))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
	}

	c, err := lib.writeReplayGainTags(ctx)
	if err != nil {
		t.Fatalf("write rg tags: %v", err)
	}
	if c.written != 0 {
		t.Fatalf("wrote %d rg tags into a read-only library, want 0", c.written)
	}
	if c.failed != 1 {
		t.Fatalf("failed = %d, want 1: a write-back that errored must not report as nothing-to-write", c.failed)
	}
}

// TestReplayGainWriteBackUnwritableContainer: WaxFlow decoding WMA gave .wma files
// loudness rows, and ReplayGainWriteback has no format gate, so this pass reaches
// them. WaxLabel reads ASF but does not write it, so the gain can never land there.
// That is a value the file cannot hold, not a failure to chase, and counting it as a
// failure would report the same file as freshly broken on every run.
//
// The second half is the diagnostic sync. The write-back replaces its own rows
// wholesale, so a file that flips from unwritable to a plain failure must not keep
// the stale "cannot store" row.
func TestReplayGainWriteBackUnwritableContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, Options{
		DBPath: db, WriteReplayGainTags: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()

	path := filepath.Join(root, "a.wma")
	writeRaw(t, path, testaudio.Fixture(t, "mono-8k.wma"))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("query items: %v (n=%d)", err, len(items))
	}
	f, err := lib.store.FileByPID(ctx, items[0].FilePID)
	if err != nil {
		t.Fatalf("file by pid: %v", err)
	}
	// Parsed natively now: the ASF generation label folds to the catalog's "wma".
	if f.Container != "asf" || f.Codec != "wma" {
		t.Errorf("labels = %q/%q, want asf/wma", f.Container, f.Codec)
	}
	if err := lib.store.PutAnalysis(ctx, model.AnalysisInput{
		AnalysisVersion: 1, MeasureCompleted: true,
		Fingerprint: model.FingerprintInput{FilePID: f.PID, EssenceHash: f.EssenceHash, AlgoVersion: 1, FP: []byte{}},
		Loudness:    &model.LoudnessData{IntegratedLUFS: -12, TrackGainDB: -6, TrackPeak: 0.9},
	}); err != nil {
		t.Fatalf("put analysis: %v", err)
	}

	c, err := lib.writeReplayGainTags(ctx)
	if err != nil {
		t.Fatalf("write rg tags: %v", err)
	}
	if c.written != 0 || c.failed != 0 || c.unrepresented != 1 {
		t.Fatalf("counts = {written:%d failed:%d unrepresented:%d}, want {0 0 1}: a container that cannot hold the gain is not a failure",
			c.written, c.failed, c.unrepresented)
	}
	diags, err := lib.store.FileDiagnostics(ctx, model.DiagnosticFilter{
		FilePID: f.PID, Origin: model.OriginReplayGain,
	})
	if err != nil {
		t.Fatalf("diagnostics: %v", err)
	}
	if len(diags) != 1 || diags[0].Code != model.DiagTagWriteLost {
		t.Fatalf("diagnostics = %+v, want one tag_write_lost", diags)
	}

	// The file goes away, so the same write is now a plain failure. A failure
	// lands nothing and proves nothing, so the standing drift row stays: clearing
	// it on a transient error would hide a true unrepresented mark from audit.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	c, err = lib.writeReplayGainTags(ctx)
	if err != nil {
		t.Fatalf("write rg tags after removal: %v", err)
	}
	if c.failed != 1 || c.unrepresented != 0 {
		t.Fatalf("counts = {failed:%d unrepresented:%d}, want {1 0} for a vanished file", c.failed, c.unrepresented)
	}
	diags, err = lib.store.FileDiagnostics(ctx, model.DiagnosticFilter{
		FilePID: f.PID, Origin: model.OriginReplayGain,
	})
	if err != nil {
		t.Fatalf("diagnostics after removal: %v", err)
	}
	if len(diags) != 1 {
		t.Errorf("diagnostics = %+v, want the drift row kept: a failed run must not erase what is still true", diags)
	}
}

// TestOrganizeTagWriteAndPIDStamp organizes a compilation track with tag-write and
// PID stamping enabled, then confirms the moved file carries the corrected
// albumArtist ("Various Artists"), the item PID tag, organize provenance, and a
// locked field left untouched.
func TestOrganizeTagWriteAndPIDStamp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, Options{
		DBPath:       db,
		StampItemPID: true,
		// Override the native profile to enable tag write-back.
		Profiles: []config.ProfileDef{{Name: "waxbin-native", TagWrite: true}},
		Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()

	// A compilation track whose file tags a specific album artist; organize should
	// correct it to the literal "Various Artists" on disk.
	spec := testaudio.MP3Spec{Title: "Hit", Artist: "Solo", Album: "Comp", AlbumArtist: "Solo", Track: 4, Compilation: true, Audio: testaudio.AudioWithSeed(7)}
	writeRaw(t, filepath.Join(root, "in.mp3"), testaudio.BuildMP3FromSpec(spec))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("query: %v (n=%d)", err, len(items))
	}
	itemPID := items[0].PID

	// Lock the composer field with a curated value to prove locks are respected. (We
	// lock a field organize would not otherwise write, then also lock album_artist to
	// prove the write skips it.)
	if err := lib.store.LockFields(ctx, itemPID, model.Attribution{}, "album_artist"); err != nil {
		t.Fatalf("lock: %v", err)
	}

	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), OrganizeOptions{ProfileName: "waxbin-native"})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if !plan.TagWrite || !plan.StampPID {
		t.Fatalf("plan flags: TagWrite=%v StampPID=%v, want both true", plan.TagWrite, plan.StampPID)
	}
	if _, err := lib.ApplyOrganize(ctx, plan); err != nil {
		t.Fatalf("apply organize: %v", err)
	}

	// Find the moved file and read its tags.
	items, _ = lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	moved := string(items[0].Path)
	doc, err := waxlabel.ParseFile(ctx, moved)
	if err != nil {
		t.Fatalf("parse moved: %v", err)
	}
	// album_artist was LOCKED, so organize must NOT have rewritten it to "Various
	// Artists"; it keeps the original tagged value.
	if v, _ := doc.Tags().First(tag.AlbumArtist); v == "Various Artists" {
		t.Errorf("locked album_artist was overwritten to %q", v)
	}
	// track number written.
	if v, ok := doc.Tags().First(tag.TrackNumber); !ok || v == "" {
		t.Errorf("track number not written")
	}
	// PID stamped.
	if v, _ := doc.Tags().First(tag.Key(organize.WaxbinItemPIDKey)); v != string(itemPID) {
		t.Errorf("WAXBIN_ITEM_PID = %q, want %q", v, itemPID)
	}
}

// TestOrganizeWritesTheCompilationFolderAsTheAlbumArtist: a compilation files under its
// profile's compilation folder, its tagged album artist when the folder is empty (Various
// Artists when it has none), and the tag write gives the file that same album artist. One artist's
// best-of keeps the album artist it has, and with none and no folder files under that artist.
func TestOrganizeWritesTheCompilationFolderAsTheAlbumArtist(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		folder, albumArtist string
		beside              string // the artist of another song on the album
		want, tagged        string // the folder it goes to, and the album artist in its file then
	}{
		"Compilations":    {"Compilations", "Solo", "Duo", "Compilations", "Compilations"},
		"its own":         {"", "Solo", "Duo", "Solo", "Solo"},
		"Solo's best-of":  {"Compilations", "Solo", "", "Compilations", "Solo"},
		"Various Artists": {"", "", "Duo", "Various Artists", "Various Artists"},
		"a best-of":       {"", "", "Solo", "Solo", ""},
	} {
		folder, want := tc.folder, tc.want
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root := t.TempDir()
			lib, err := openSeeded(t, ctx, Options{
				DBPath:   filepath.Join(t.TempDir(), "catalog.db"),
				Profiles: []config.ProfileDef{{Name: "waxbin-native", TagWrite: true, CompilationFolder: &folder}},
				Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
			})
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer lib.Close()
			spec := testaudio.MP3Spec{Title: "Hit", Artist: "Solo", Album: "Comp", AlbumArtist: tc.albumArtist, Track: 4, Compilation: true, Audio: testaudio.AudioWithSeed(7)}
			writeRaw(t, filepath.Join(root, "in.mp3"), testaudio.BuildMP3FromSpec(spec))
			if tc.beside != "" {
				spec.Title, spec.Artist, spec.Track, spec.Audio = "Other", tc.beside, 5, testaudio.AudioWithSeed(8)
				writeRaw(t, filepath.Join(root, "other.mp3"), testaudio.BuildMP3FromSpec(spec))
			}
			if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
				t.Fatalf("scan: %v", err)
			}
			plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), OrganizeOptions{})
			if err != nil {
				t.Fatalf("plan: %v", err)
			}
			if _, err := lib.ApplyOrganize(ctx, plan); err != nil {
				t.Fatalf("apply organize: %v", err)
			}
			items, _ := lib.Query(ctx, query.New(query.EntityItems).OrderBy("title", false).Build(), "")
			if moved := string(items[0].Path); moved != filepath.Join(root, want, "Comp", "04 - Hit.mp3") {
				t.Fatalf("moved to %s, want it under %s", moved, want)
			}
			fm, err := meta.NewReader().Read(ctx, string(items[0].Path))
			if err != nil {
				t.Fatalf("read moved: %v", err)
			}
			if fm.Tags.AlbumArtist != tc.tagged {
				t.Errorf("album artist on disk = %q, want %q", fm.Tags.AlbumArtist, tc.tagged)
			}
		})
	}
}

// TestOrganizeTagWriteCarriesTheTotals: organize writes each number with the total the
// catalog holds beside it, so a file it renumbers never reads as the old pair.
func TestOrganizeTagWriteCarriesTheTotals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib, err := openSeeded(t, ctx, Options{
		DBPath:   filepath.Join(t.TempDir(), "catalog.db"),
		Profiles: []config.ProfileDef{{Name: "waxbin-native", TagWrite: true}},
		Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()
	spec := testaudio.MP3Spec{Title: "Hit", Artist: "Solo", Album: "One", Track: 4, TrackTotal: 9, Disc: 1, DiscTotal: 1}
	writeRaw(t, filepath.Join(root, "in.mp3"), testaudio.BuildMP3FromSpec(spec))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("query: %v (n=%d)", err, len(items))
	}
	// Left unlocked: organize writes no locked field.
	if err := lib.EditFields(ctx, items[0].PID, map[string]string{"track_total": "12", "disc_total": "2"},
		EditOptions{}); err != nil {
		t.Fatalf("edit totals: %v", err)
	}

	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), OrganizeOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if _, err := lib.ApplyOrganize(ctx, plan); err != nil {
		t.Fatalf("apply organize: %v", err)
	}
	items, _ = lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	fm, err := meta.NewReader().Read(ctx, string(items[0].Path))
	if err != nil {
		t.Fatalf("read moved: %v", err)
	}
	if fm.Tags.TrackNo != 4 || fm.Tags.TrackTotal != 12 || fm.Tags.DiscNo != 1 || fm.Tags.DiscTotal != 2 {
		t.Fatalf("moved file numbering = %d/%d disc %d/%d, want 4/12 disc 1/2",
			fm.Tags.TrackNo, fm.Tags.TrackTotal, fm.Tags.DiscNo, fm.Tags.DiscTotal)
	}
}

// TestOrganizeClearsATotalTheNumberPassed: a catalog-only renumber past the file's total
// leaves the catalog with no total, and organize's tag write clears the file's total beside
// the number rather than leaving it reading "7 of 1". The landed write pays the owed number.
func TestOrganizeClearsATotalTheNumberPassed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib, err := openSeeded(t, ctx, Options{
		DBPath:   filepath.Join(t.TempDir(), "catalog.db"),
		Profiles: []config.ProfileDef{{Name: "waxbin-native", TagWrite: true}},
		Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()
	writeRaw(t, filepath.Join(root, "in.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Hit", Artist: "Solo", Album: "One", Track: 1, TrackTotal: 1,
	}))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("query: %v (n=%d)", err, len(items))
	}
	pid := items[0].PID
	if err := lib.EditFields(ctx, pid, map[string]string{"track_no": "7"}, EditOptions{}); err != nil {
		t.Fatalf("renumber: %v", err)
	}

	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), OrganizeOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if _, err := lib.ApplyOrganize(ctx, plan); err != nil {
		t.Fatalf("apply organize: %v", err)
	}
	items, _ = lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	fm, err := meta.NewReader().Read(ctx, string(items[0].Path))
	if err != nil {
		t.Fatalf("read moved: %v", err)
	}
	if fm.Tags.TrackNo != 7 || fm.Tags.TrackTotal != 0 {
		t.Fatalf("moved file numbering = %d/%d, want 7 with no total", fm.Tags.TrackNo, fm.Tags.TrackTotal)
	}
	diags, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pid, Code: model.DiagTagWriteOwed})
	if err != nil {
		t.Fatalf("owed rows: %v", err)
	}
	for _, d := range diags {
		if d.TagKey == "track_no" {
			t.Fatalf("owed rows = %+v, want the number organize wrote settled", diags)
		}
	}
}

// TestOrganizeSettlesAnAlbumArtistOnlyWhenItWroteTheCatalogsValue: a compilation's
// organize write names the album artist "Various Artists" whatever the catalog holds, so a
// catalog-only edit of it stays owed, while any other track's write carries the catalog's
// own value and pays it.
func TestOrganizeSettlesAnAlbumArtistOnlyWhenItWroteTheCatalogsValue(t *testing.T) {
	t.Parallel()
	for _, compilation := range []bool{true, false} {
		ctx := context.Background()
		root := t.TempDir()
		lib, err := openSeeded(t, ctx, Options{
			DBPath:   filepath.Join(t.TempDir(), "catalog.db"),
			Profiles: []config.ProfileDef{{Name: "waxbin-native", TagWrite: true}},
			Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		writeRaw(t, filepath.Join(root, "in.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: "Hit", Artist: "Solo", Album: "Comp", AlbumArtist: "Solo", Track: 4, Compilation: compilation,
		}))
		if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
			t.Fatalf("scan: %v", err)
		}
		items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
		if err != nil || len(items) != 1 {
			t.Fatalf("query: %v (n=%d)", err, len(items))
		}
		pid := items[0].PID
		// Left unlocked: organize writes no locked field.
		if err := lib.EditFields(ctx, pid, map[string]string{"album_artist": "Curated"}, EditOptions{}); err != nil {
			t.Fatalf("edit album artist: %v", err)
		}

		plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), OrganizeOptions{})
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		if _, err := lib.ApplyOrganize(ctx, plan); err != nil {
			t.Fatalf("apply organize: %v", err)
		}
		items, _ = lib.Query(ctx, query.New(query.EntityItems).Build(), "")
		fm, err := meta.NewReader().Read(ctx, string(items[0].Path))
		if err != nil {
			t.Fatalf("read moved: %v", err)
		}
		wantFile := "Curated"
		if compilation {
			wantFile = "Various Artists"
		}
		if fm.Tags.AlbumArtist != wantFile {
			t.Fatalf("compilation %v: file album artist = %q, want %q", compilation, fm.Tags.AlbumArtist, wantFile)
		}
		diags, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pid, Code: model.DiagTagWriteOwed})
		if err != nil {
			t.Fatalf("owed rows: %v", err)
		}
		owed := slices.ContainsFunc(diags, func(d model.FileDiagnostic) bool { return d.TagKey == "album_artist" })
		if owed != compilation {
			t.Errorf("compilation %v: album_artist owed = %v, want %v (rows %+v)", compilation, owed, compilation, diags)
		}
		_ = lib.Close()
	}
}

// TestRebuildAdoptsStampedPID stamps an item PID during organize, then rebuilds a
// fresh catalog over the same files and confirms the item's PID is restored from the
// WAXBIN_ITEM_PID tag.
func TestRebuildAdoptsStampedPID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()

	lib1, err := openSeeded(t, ctx, Options{
		DBPath:       filepath.Join(t.TempDir(), "c1.db"),
		StampItemPID: true,
		Roots:        []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open lib1: %v", err)
	}
	writeRaw(t, filepath.Join(root, "in.mp3"), testaudio.BuildMP3WithAudio("Song", "Artist", "Album", 1, testaudio.AudioWithSeed(3)))
	if _, err := lib1.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan1: %v", err)
	}
	plan, err := lib1.PlanOrganize(ctx, query.New(query.EntityItems).Build(), OrganizeOptions{ProfileName: "waxbin-native"})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if _, err := lib1.ApplyOrganize(ctx, plan); err != nil {
		t.Fatalf("apply: %v", err)
	}
	items, _ := lib1.Query(ctx, query.New(query.EntityItems).Build(), "")
	origPID := items[0].PID
	lib1.Close()

	// Rebuild into a fresh catalog over the same (now organized + stamped) files.
	lib2, err := openSeeded(t, ctx, Options{
		DBPath: filepath.Join(t.TempDir(), "c2.db"),
		Roots:  []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open lib2: %v", err)
	}
	defer lib2.Close()
	if _, err := lib2.Scan(ctx, ScanRequest{AdoptStampedPIDs: true}); err != nil {
		t.Fatalf("rebuild scan: %v", err)
	}
	items2, _ := lib2.Query(ctx, query.New(query.EntityItems).Build(), "")
	if len(items2) != 1 {
		t.Fatalf("rebuild items = %d, want 1", len(items2))
	}
	if items2[0].PID != origPID {
		t.Errorf("rebuilt item PID = %s, want restored %s", items2[0].PID, origPID)
	}
}

// TestPIDAdoptionConflictMintsFresh stamps the SAME PID on two distinct-essence
// files; a rebuild adopts it for exactly one and mints a fresh PID for the other (a
// copyable tag must never make two files claim one identity).
func TestPIDAdoptionConflictMintsFresh(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	shared := model.NewPID()
	w := meta.NewWriter()

	for i, name := range []string{"one.mp3", "two.mp3"} {
		p := filepath.Join(root, name)
		writeRaw(t, p, testaudio.BuildMP3WithAudio(name, "Artist", "Album", 1, testaudio.AudioWithSeed(byte(i+1))))
		if _, err := w.Apply(ctx, p, []meta.TagEdit{{Key: model.TagWaxbinItemPID, Values: []string{string(shared)}}}); err != nil {
			t.Fatalf("stamp %s: %v", name, err)
		}
	}

	lib, err := openSeeded(t, ctx, Options{
		DBPath: filepath.Join(t.TempDir(), "c.db"),
		Roots:  []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()
	if _, err := lib.Scan(ctx, ScanRequest{AdoptStampedPIDs: true}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, _ := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2 distinct", len(items))
	}
	adopted := 0
	for _, it := range items {
		if it.PID == shared {
			adopted++
		}
		if !it.PID.Valid() {
			t.Errorf("item PID %q is not a valid ULID", it.PID)
		}
	}
	if adopted != 1 {
		t.Errorf("%d items adopted the shared PID, want exactly 1 (the other must mint fresh)", adopted)
	}
}

func hasEdit(edits []meta.TagEdit, key, val string) bool {
	for _, e := range edits {
		if e.Key == key {
			if slices.Contains(e.Values, val) {
				return true
			}
		}
	}
	return false
}

func hasKey(edits []meta.TagEdit, key string) bool {
	for _, e := range edits {
		if e.Key == key {
			return true
		}
	}
	return false
}

// isClear reports whether the edits contain key as a clear (present with no values).
func isClear(edits []meta.TagEdit, key string) bool {
	for _, e := range edits {
		if e.Key == key {
			return len(e.Values) == 0
		}
	}
	return false
}

func writeRaw(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestReplayGainWriteBackLandsOnWavPack: WaxLabel 1.6 writes APEv2, so the gain a
// WavPack file could not hold before now lands on disk and reads back through the
// same library the scan uses, with no lost-write diagnostic left behind.
func TestReplayGainWriteBackLandsOnWavPack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, Options{
		DBPath: db, WriteReplayGainTags: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()

	const rate = 8000
	path := filepath.Join(root, "a.wv")
	writeRaw(t, path, testaudio.EncodeAs(t, "wavpack", "", rate, testaudio.ReferenceSignal(rate, 2*time.Second)))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("query items: %v (n=%d)", err, len(items))
	}
	f, err := lib.store.FileByPID(ctx, items[0].FilePID)
	if err != nil {
		t.Fatalf("file by pid: %v", err)
	}
	if err := lib.store.PutAnalysis(ctx, model.AnalysisInput{
		AnalysisVersion: 1, MeasureCompleted: true,
		Fingerprint: model.FingerprintInput{FilePID: f.PID, EssenceHash: f.EssenceHash, AlgoVersion: 1, FP: []byte{}},
		Loudness:    &model.LoudnessData{IntegratedLUFS: -12, TrackGainDB: -6, TrackPeak: 0.9},
	}); err != nil {
		t.Fatalf("put analysis: %v", err)
	}

	c, err := lib.writeReplayGainTags(ctx)
	if err != nil {
		t.Fatalf("write rg tags: %v", err)
	}
	if c.written != 1 || c.failed != 0 || c.unrepresented != 0 {
		t.Fatalf("counts = {written:%d failed:%d unrepresented:%d}, want {1 0 0}", c.written, c.failed, c.unrepresented)
	}
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("parse after write: %v", err)
	}
	if got, ok := doc.Get(tag.ReplayGainTrackGain); !ok || len(got) != 1 || got[0] != "-6.00 dB" {
		t.Errorf("REPLAYGAIN_TRACK_GAIN on disk = %v, want [-6.00 dB]", got)
	}
	diags, err := lib.store.FileDiagnostics(ctx, model.DiagnosticFilter{FilePID: f.PID, Origin: model.OriginReplayGain})
	if err != nil {
		t.Fatalf("diagnostics: %v", err)
	}
	if len(diags) != 0 {
		t.Errorf("diagnostics = %+v, want none for a write that landed whole", diags)
	}
}

// TestReplayGainWriteSetsTheOpusHeader is the write-back end to end: an Ogg Opus
// file gets its header output gain as well as its R128 tags, and the tag is the flat
// -1280 that a standalone track's header leaves for it. The second pass proves the
// scheme settles: WaxLabel treats an unchanged gain as a no-op and the tags are
// already right, so nothing is written.
func TestReplayGainWriteSetsTheOpusHeader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, Options{
		DBPath: db, WriteReplayGainTags: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()

	const rate = 48000
	path := filepath.Join(root, "a.opus")
	writeRaw(t, path, testaudio.EncodeAs(t, "opus", "", rate, testaudio.ReferenceSignal(rate, 2*time.Second)))
	// Another tagger's ReplayGain, which the header would make a player apply twice.
	if _, err := meta.NewWriter().Apply(ctx, path, []meta.TagEdit{{Key: "REPLAYGAIN_TRACK_GAIN", Values: []string{"-3.00 dB"}}}); err != nil {
		t.Fatalf("seeding a leftover gain tag: %v", err)
	}
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("query items: %v (n=%d)", err, len(items))
	}
	f, err := lib.store.FileByPID(ctx, items[0].FilePID)
	if err != nil {
		t.Fatalf("file by pid: %v", err)
	}
	// A negative gain against a modest peak, so the cap does not engage and the
	// header is exactly the track gain.
	const trackGain = -6.0
	if err := lib.store.PutAnalysis(ctx, model.AnalysisInput{
		AnalysisVersion: 1, MeasureCompleted: true,
		Fingerprint: model.FingerprintInput{FilePID: f.PID, EssenceHash: f.EssenceHash, AlgoVersion: 1, FP: []byte{}},
		Loudness:    &model.LoudnessData{IntegratedLUFS: -12, TrackGainDB: trackGain, TrackPeak: 0.5},
	}); err != nil {
		t.Fatalf("put analysis: %v", err)
	}

	c, err := lib.writeReplayGainTags(ctx)
	if err != nil {
		t.Fatalf("write rg tags: %v", err)
	}
	if c.written != 1 || c.failed != 0 || c.unrepresented != 0 {
		t.Fatalf("counts = {written:%d failed:%d unrepresented:%d}, want {1 0 0}", c.written, c.failed, c.unrepresented)
	}

	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("parse after write: %v", err)
	}
	if got := doc.Properties().First().OutputGain; got != q78(trackGain) {
		t.Errorf("header output gain = %d, want %d", got, q78(trackGain))
	}
	if got, ok := doc.Get("R128_TRACK_GAIN"); !ok || len(got) != 1 || got[0] != "-1280" {
		t.Errorf("R128_TRACK_GAIN on disk = %v, want [-1280]", got)
	}
	if got, ok := doc.Get(tag.ReplayGainTrackGain); ok {
		t.Errorf("REPLAYGAIN_TRACK_GAIN survived the write as %v", got)
	}

	// A second pass has nothing to do: the tags match and the header is unchanged.
	c, err = lib.writeReplayGainTags(ctx)
	if err != nil {
		t.Fatalf("second write rg tags: %v", err)
	}
	if c.written != 0 || c.failed != 0 || c.unrepresented != 0 {
		t.Errorf("second pass = {written:%d failed:%d unrepresented:%d}, want all zero", c.written, c.failed, c.unrepresented)
	}
}

// enrichItemFields fills one item's fields as an enrichment pass would, so a write-back
// test can seed catalog-only values without a provider.
func enrichItemFields(t *testing.T, ctx context.Context, lib *Library, dbPath string, pid model.PID, fields map[string]string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer raw.Close()
	var id int64
	if err := raw.QueryRowContext(ctx, "SELECT id FROM playable_item WHERE pid = ?", string(pid)).Scan(&id); err != nil {
		t.Fatalf("item rowid: %v", err)
	}
	if err := lib.store.ApplyItemFields(ctx, model.ItemFieldsEnrichment{
		ItemID: id, PID: pid, Matched: true, Provider: "test", Fields: fields,
	}); err != nil {
		t.Fatalf("ApplyItemFields: %v", err)
	}
}

// TestEnrichmentWriteBackPaysTheOwedRowsItLands: an edit that names enrichment as its
// source still owes the file its tags until a write lands them, and the enrichment
// write-back is a writer like any other, so what it lands pays the row. The album label
// reaches a member with a field of its own through the item walk and the other through the
// leftover pass.
func TestEnrichmentWriteBackPaysTheOwedRowsItLands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib, err := openSeeded(t, ctx, Options{
		DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots:  []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()
	for i, title := range []string{"One", "Two"} {
		writeRaw(t, filepath.Join(root, title+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: title, Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: i + 1,
			Audio: testaudio.AudioWithSeed(byte(i + 1)),
		}))
	}
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 2 {
		t.Fatalf("query: %v (n=%d)", err, len(items))
	}
	byTitle := map[string]*model.ItemView{}
	for _, it := range items {
		byTitle[it.Title] = it
	}
	owed := func(title string) []string {
		t.Helper()
		diags, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: byTitle[title].PID, Code: model.DiagTagWriteOwed})
		if err != nil {
			t.Fatalf("owed rows: %v", err)
		}
		var keys []string
		for _, d := range diags {
			keys = append(keys, d.TagKey)
		}
		slices.Sort(keys)
		return keys
	}

	if err := lib.EditFields(ctx, byTitle["One"].PID, map[string]string{"composer": "Someone"},
		EditOptions{Source: model.SourceEnrichment, Provider: "mb"}); err != nil {
		t.Fatalf("enrichment composer: %v", err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, byTitle["One"].AlbumPID, map[string]string{"label": "Warp"},
		EntityEditOptions{Source: model.SourceEnrichment, Provider: "mb"}); err != nil {
		t.Fatalf("enrichment label: %v", err)
	}
	if got := owed("One"); !slices.Equal(got, []string{"album.label", "composer"}) {
		t.Fatalf("owed on One = %v, want [album.label composer]", got)
	}
	if got := owed("Two"); !slices.Equal(got, []string{"album.label"}) {
		t.Fatalf("owed on Two = %v, want [album.label]", got)
	}

	c, err := lib.writeEnrichmentTags(ctx, nil)
	if err != nil {
		t.Fatalf("write enrichment tags: %v", err)
	}
	if c.written != 2 || c.failed != 0 || c.unrepresented != 0 {
		t.Fatalf("counts = {written:%d failed:%d unrepresented:%d}, want both files written", c.written, c.failed, c.unrepresented)
	}
	for _, title := range []string{"One", "Two"} {
		if got := owed(title); len(got) != 0 {
			t.Errorf("owed on %s after the write-back = %v, want none", title, got)
		}
	}
	fm, err := meta.NewReader().Read(ctx, string(byTitle["One"].Path))
	if err != nil || fm.Tags.Composer != "Someone" {
		t.Errorf("composer on One = %q (err %v), want the value the write-back landed", fm.Tags.Composer, err)
	}
}

// TestEnrichmentWriteBackUnwritableContainer: a file WaxLabel refuses to write at all
// (it reads ASF and never writes it) cannot be retried into success, so it is counted
// and diagnosed as unrepresented rather than failed, and the next pass leaves it alone
// instead of reporting the same file as a fresh failure every run.
func TestEnrichmentWriteBackUnwritableContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, Options{
		DBPath: db, WriteEnrichmentTags: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()

	writeRaw(t, filepath.Join(root, "a.wma"), testaudio.Fixture(t, "mono-8k.wma"))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("query items: %v (n=%d)", err, len(items))
	}
	enrichItemFields(t, ctx, lib, db, items[0].PID, map[string]string{"composer": "Someone"})

	c, err := lib.writeEnrichmentTags(ctx, nil)
	if err != nil {
		t.Fatalf("write enrichment tags: %v", err)
	}
	if c.written != 0 || c.failed != 0 || c.unrepresented != 1 {
		t.Fatalf("counts = {written:%d failed:%d unrepresented:%d}, want {0 0 1}: a container that cannot take the write is not a failure",
			c.written, c.failed, c.unrepresented)
	}
	diags, err := lib.store.FileDiagnostics(ctx, model.DiagnosticFilter{FilePID: items[0].FilePID, Origin: model.OriginEnrichment})
	if err != nil {
		t.Fatalf("diagnostics: %v", err)
	}
	if len(diags) != 1 || diags[0].Code != model.DiagTagWriteLost {
		t.Fatalf("diagnostics = %+v, want one tag_write_lost", diags)
	}

	// A lost value is settled, so the next pass does not reopen the file.
	c, err = lib.writeEnrichmentTags(ctx, nil)
	if err != nil {
		t.Fatalf("write enrichment tags again: %v", err)
	}
	if c.written+c.failed+c.unrepresented != 0 {
		t.Fatalf("counts on the next pass = {written:%d failed:%d unrepresented:%d}, want all zero", c.written, c.failed, c.unrepresented)
	}
}

// TestEnrichmentWriteBackMarksAbandonedParts: when a book's primary part cannot be
// written, the parts skipped behind it stay owed and take the same drift row, so the
// next pass reopens the whole book rather than the primary alone. Written apart, the primary
// would carry an identifier the parts lack, and identity.BookKey would split the book
// on the next scan.
func TestEnrichmentWriteBackMarksAbandonedParts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, Options{
		DBPath: db, WriteEnrichmentTags: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()

	bytesOf := map[string][]byte{}
	for i, seed := range []byte{11, 12, 13} {
		p := filepath.Join(root, "part"+string(rune('1'+i))+".m4b")
		bytesOf[p] = testaudio.BuildMP3WithAudio("Chapter "+string(rune('1'+i)), "Tolkien", "The Hobbit", i+1, testaudio.AudioWithSeed(seed))
		writeRaw(t, p, bytesOf[p])
	}
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("book query: %d books (err %v), want 1", len(books), err)
	}
	pid := books[0].PID
	enrichItemFields(t, ctx, lib, db, pid, map[string]string{"asin": "B002V0QUOC"})

	parts, err := lib.store.ItemFiles(ctx, pid)
	if err != nil || len(parts) != 3 {
		t.Fatalf("book parts: %d (err %v), want 3", len(parts), err)
	}
	var primary string
	for _, p := range parts {
		if p.Role == "primary" {
			primary = p.DisplayPath
		}
	}
	if primary == "" {
		t.Fatal("no primary part")
	}
	// The primary vanishes, so its write fails and the parts behind it are skipped.
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	c, err := lib.writeEnrichmentTags(ctx, nil)
	if err != nil {
		t.Fatalf("write enrichment tags: %v", err)
	}
	if c.written != 0 || c.failed != 1 || c.skipped != 2 {
		t.Fatalf("counts = {written:%d failed:%d skipped:%d}, want {0 1 2}", c.written, c.failed, c.skipped)
	}
	diags, err := lib.store.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pid, Origin: model.OriginEnrichment})
	if err != nil {
		t.Fatalf("diagnostics: %v", err)
	}
	if len(diags) != 3 {
		t.Fatalf("diagnostics = %+v, want every part marked, the skipped ones included", diags)
	}
	for _, d := range diags {
		if d.Code != model.DiagTagWriteUnsynced {
			t.Errorf("%s: code %s, want tag_write_unsynced", d.DisplayPath, d.Code)
		}
	}

	// The primary is back. Nothing was settled, so the next pass brings the whole book
	// in, primary first.
	writeRaw(t, primary, bytesOf[primary])
	c, err = lib.writeEnrichmentTags(ctx, nil)
	if err != nil {
		t.Fatalf("write enrichment tags again: %v", err)
	}
	if c.written != 3 || c.failed != 0 || c.skipped != 0 {
		t.Fatalf("counts on retry = {written:%d failed:%d skipped:%d}, want {3 0 0}", c.written, c.failed, c.skipped)
	}
	diags, err = lib.store.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pid, Origin: model.OriginEnrichment})
	if err != nil {
		t.Fatalf("diagnostics after retry: %v", err)
	}
	if len(diags) != 0 {
		t.Errorf("diagnostics after retry = %+v, want none", diags)
	}
	for p := range bytesOf {
		fm, err := meta.NewReader().Read(ctx, p)
		if err != nil {
			t.Fatalf("re-read %s: %v", p, err)
		}
		meta.PromoteBookFields(&fm.Tags)
		if fm.Tags.ASIN != "B002V0QUOC" {
			t.Errorf("%s ASIN = %q, want the enriched identifier on every part", filepath.Base(p), fm.Tags.ASIN)
		}
	}
	// The book stays whole through the scan that recomputes identity from the tags.
	if _, err := lib.Scan(ctx, ScanRequest{Force: true}); err != nil {
		t.Fatalf("scan --force: %v", err)
	}
	books, err = lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 || books[0].PID != pid {
		t.Fatalf("after the rescan: %d books (err %v), want the one re-anchored book %s", len(books), err, pid)
	}
}

// TestEnrichmentWriteBackSettlesAClearedValue: a value whose write failed stays owed,
// and if a retag giving the file its own value and a rescan clear it from the catalog
// before the retry, the next pass finds nothing to write. That settles the file and
// clears the drift row rather than leaving a stale mark that every later pass would scan
// past.
func TestEnrichmentWriteBackSettlesAClearedValue(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only bit, so the write would succeed")
	}
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, Options{
		DBPath: db, WriteEnrichmentTags: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()

	path := filepath.Join(root, "a.mp3")
	audio := testaudio.AudioWithSeed(1)
	writeRaw(t, path, testaudio.BuildMP3WithAudio("A", "The Band", "One", 1, audio))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("query items: %v (n=%d)", err, len(items))
	}
	enrichItemFields(t, ctx, lib, db, items[0].PID, map[string]string{"composer": "Someone"})

	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	var handle *os.File
	if runtime.GOOS == "windows" {
		if handle, err = os.Open(path); err != nil {
			t.Fatal(err)
		}
	}
	c, err := lib.writeEnrichmentTags(ctx, nil)
	if err != nil {
		t.Fatalf("write enrichment tags: %v", err)
	}
	if c.failed != 1 {
		t.Fatalf("failed = %d, want the read-only write counted", c.failed)
	}
	if handle != nil {
		_ = handle.Close()
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}

	// Retagged by another tool with a composer of its own and rescanned: the file's value
	// retires the enrichment value, and the drift the failed write left is moot with
	// nothing owed.
	writeRaw(t, path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "A (remaster)", Artist: "The Band",
		Album: "One", Track: 1, Composer: "Another", Audio: audio}))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	c, err = lib.writeEnrichmentTags(ctx, nil)
	if err != nil {
		t.Fatalf("write enrichment tags after the rescan: %v", err)
	}
	if c.written+c.failed+c.unrepresented != 0 {
		t.Fatalf("counts = {written:%d failed:%d unrepresented:%d}, want all zero with nothing left to write",
			c.written, c.failed, c.unrepresented)
	}
	diags, err := lib.store.FileDiagnostics(ctx, model.DiagnosticFilter{FilePID: items[0].FilePID, Origin: model.OriginEnrichment})
	if err != nil {
		t.Fatalf("diagnostics: %v", err)
	}
	if len(diags) != 0 {
		t.Errorf("diagnostics = %+v, want the drift cleared once nothing is owed", diags)
	}
	rows, err := lib.store.EnrichmentWriteback(ctx, nil)
	if err != nil {
		t.Fatalf("EnrichmentWriteback: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("owed rows = %+v, want the file settled", rows)
	}
}

// TestLostBookIdentityReadsOnlyTheIdentifierKeys: a landed write that dropped an
// identifier is still a failure to the caller, since asin, isbn and edition feed
// identity.BookKey and a part written with one the primary lacks keys apart on the next
// scan. The classification is tested on its own because no container this suite can build
// refuses those keys, so there is no file that would drive the warning end to end.
func TestLostBookIdentityReadsOnlyTheIdentifierKeys(t *testing.T) {
	t.Parallel()
	lostASIN := []model.TagWriteWarning{{Key: "ASIN", Unrepresented: true, Message: "dropped"}}
	if !lostBookIdentity(model.KindBook, lostASIN) {
		t.Errorf("a book that lost its ASIN read as a clean write")
	}
	for _, key := range []string{"ISBN", "EDITION"} {
		if !lostBookIdentity(model.KindBook, []model.TagWriteWarning{{Key: key, Unrepresented: true}}) {
			t.Errorf("a book that lost its %s read as a clean write", key)
		}
	}
	// A track has no book key to split, and the label pass borrows this same path.
	if lostBookIdentity(model.KindTrack, lostASIN) {
		t.Errorf("a track was read as having lost a book identifier")
	}
	// A key outside the three leaves the book keying the way its siblings do, and a
	// keyless loss names content the rewrite destroyed rather than a value it was given.
	if lostBookIdentity(model.KindBook, []model.TagWriteWarning{{Key: "GENRE", Unrepresented: true}}) {
		t.Errorf("a lost genre abandoned the book's remaining parts")
	}
	if lostBookIdentity(model.KindBook, []model.TagWriteWarning{{Key: "", Unrepresented: true, Message: "a second LIST/INFO chunk was dropped"}}) {
		t.Errorf("a keyless rewrite loss abandoned the book's remaining parts")
	}
	// An advisory warning on an identifier key is not a loss.
	if lostBookIdentity(model.KindBook, []model.TagWriteWarning{{Key: "ASIN"}}) {
		t.Errorf("an advisory warning on ASIN read as a loss")
	}
}

// TestEnrichmentWriteBackRefusesASharedFile: a file whose edge carries an offset window,
// or that several items back, survives the item select's virtual-track gate. Its tags
// belong to the whole file, so the write-back refuses it the way the album-label pass and
// the edit write-back do rather than rewriting it for one item: the settle stamp is per
// file while the newest value is per item, so a rewrite would settle the file past the
// other item's value and lose it.
func TestEnrichmentWriteBackRefusesASharedFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, Options{
		DBPath: db, WriteEnrichmentTags: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()

	path := filepath.Join(root, "a.mp3")
	writeRaw(t, path, testaudio.BuildMP3("Dogs", "Pink Floyd", "Animals", 1))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %d (err %v), want 1", len(items), err)
	}
	pid := items[0].PID
	enrichItemFields(t, ctx, lib, db, pid, map[string]string{"composer": "Roger Waters"})

	// The edge takes an offset window, which is what makes the file unsafe to write per
	// item while leaving it in the select the item walk reads.
	raw, err := sql.Open("sqlite", "file:"+db+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer raw.Close()
	res, err := raw.ExecContext(ctx, `UPDATE item_file SET end_frames = 75
		WHERE item_id = (SELECT id FROM playable_item WHERE pid = ?)`, string(pid))
	if err != nil {
		t.Fatalf("mark shared: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("marked %d edges, want 1", n)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	c, err := lib.writeEnrichmentTags(ctx, nil)
	if err != nil {
		t.Fatalf("write enrichment tags: %v", err)
	}
	if c.written != 0 || c.failed != 0 || c.unrepresented != 1 {
		t.Fatalf("counts = {written:%d failed:%d unrepresented:%d}, want the file refused once",
			c.written, c.failed, c.unrepresented)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Errorf("the shared file was rewritten")
	}
	diags, err := lib.store.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pid, Origin: model.OriginEnrichment})
	if err != nil {
		t.Fatalf("diagnostics: %v", err)
	}
	if len(diags) != 1 || diags[0].Code != model.DiagTagWriteUnsynced {
		t.Fatalf("diagnostics = %+v, want the one drift row naming the refusal", diags)
	}

	// Settled by the refusal, so the next pass does not walk it again.
	c, err = lib.writeEnrichmentTags(ctx, nil)
	if err != nil {
		t.Fatalf("write enrichment tags again: %v", err)
	}
	if c.written != 0 || c.unrepresented != 0 {
		t.Errorf("counts on the next pass = %+v, want the refusal settled rather than repeated", c)
	}
}

// TestCreditWritableMatchesTheWriteBack: model.CreditWritable, which decides whether an
// edit owes a credit to the files, names exactly the roles the credit write-back writes, a
// track's through meta.RoleTagKey and a book's as the text it shows (creditShown).
func TestCreditWritableMatchesTheWriteBack(t *testing.T) {
	t.Parallel()
	for _, r := range []model.ContributorRole{
		model.RoleArtist, model.RoleAlbumArtist, model.RoleComposer, model.RoleLyricist, model.RoleConductor,
		model.RolePerformer, model.RoleRemixer, model.RoleProducer, model.RoleEngineer,
		model.RoleMixer, model.RoleArranger, model.RoleWriter, model.RoleDJMixer,
		model.RoleAuthor, model.RoleNarrator, model.RoleTranslator, model.RoleEditor,
	} {
		var writes bool
		if model.IsBookRole(r) {
			_, writes = creditShown(&model.ItemView{Kind: model.KindBook}, r)
		} else {
			_, writes = meta.RoleTagKey(r)
		}
		if got := model.CreditWritable(r); got != writes {
			t.Errorf("model.CreditWritable(%s) = %v, but the write-back writes it: %v", r, got, writes)
		}
	}
}

// TestEnrichmentFillSurvivesASilentRetag: a value enrichment filled stays in the catalog
// through a retag that says nothing for it and a forced scan, rather than vanishing with
// nothing left to queue it again, and the next write pass still owes the file and writes
// it.
func TestEnrichmentFillSurvivesASilentRetag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, Options{
		DBPath: db, WriteEnrichmentTags: true,
		Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()

	path := filepath.Join(root, "a.mp3")
	audio := testaudio.AudioWithSeed(1)
	writeRaw(t, path, testaudio.BuildMP3WithAudio("A", "The Band", "One", 1, audio))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("query items: %v (n=%d)", err, len(items))
	}
	enrichItemFields(t, ctx, lib, db, items[0].PID, map[string]string{"composer": "Someone"})

	writeRaw(t, path, testaudio.BuildMP3WithAudio("A (remaster)", "The Band", "One", 1, audio))
	if _, err := lib.Scan(ctx, ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	if v, err := lib.Get(ctx, items[0].PID); err != nil || v.Composer != "Someone" {
		t.Fatalf("composer after the retag = %q (err %v), want the fill kept", v.Composer, err)
	}
	c, err := lib.writeEnrichmentTags(ctx, nil)
	if err != nil {
		t.Fatalf("write enrichment tags: %v", err)
	}
	if c.written != 1 {
		t.Fatalf("written = %d, want the kept fill written to the file", c.written)
	}
	fm, err := meta.NewReader().Read(ctx, path)
	if err != nil || fm.Tags.Composer != "Someone" {
		t.Fatalf("on-disk composer = %q (err %v), want Someone", fm.Tags.Composer, err)
	}
}

// TestABatchNoKeyWentInOnKeepsTheFilesDrift: a file that refused every key of a batch was
// not written, so like a failed write it keeps the drift it had, beside a row per refused
// key, and each refusal is a failure naming its key.
func TestABatchNoKeyWentInOnKeepsTheFilesDrift(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib, err := openSeeded(t, ctx, Options{
		DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots:  []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer lib.Close()
	writeRaw(t, filepath.Join(root, "song.m4a"), testaudio.Fixture(t, "sample.m4a"))
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("query items: %v (n=%d)", err, len(items))
	}
	song := items[0]
	lib.recordWriteBackDrift(ctx, model.OriginEdit, song.FilePID, "an earlier write could not reach the file")

	const id = "11111111-1111-1111-1111-111111111111"
	_, err = lib.SetItemTags(ctx, song.PID, []model.TagEdit{
		{Key: "MUSICBRAINZ TRACK ID", Values: []string{id}}, {Key: "MUSICBRAINZ ALBUM ID", Values: []string{id}},
	}, TagEditOptions{WriteBack: true})
	var wb *WriteBackError
	if !errors.As(err, &wb) || len(wb.Failures) != 2 || wb.Failures[0].Key != "MUSICBRAINZ TRACK ID" || wb.Failures[1].Key != "MUSICBRAINZ ALBUM ID" {
		t.Fatalf("write-back = %v, want both keys refused by name", err)
	}
	ds, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{FilePID: song.FilePID, Code: model.DiagTagWriteUnsynced})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, d := range ds {
		keys = append(keys, d.TagKey)
	}
	if !slices.Equal(keys, []string{"", "MUSICBRAINZ ALBUM ID", "MUSICBRAINZ TRACK ID"}) {
		t.Errorf("drift keys = %q, want the earlier row kept beside one per refused key", keys)
	}
	if owed, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{FilePID: song.FilePID, Code: model.DiagTagWriteOwed}); err != nil || len(owed) != 0 {
		t.Errorf("owed = %+v (err %v), want both settled: the format can never carry them", owed, err)
	}
}

// readAgain records the item's file as it is on disk now, its size, mtime and content
// hash, as a read of it would, without a scan re-deriving its tags.
func readAgain(t *testing.T, ctx context.Context, lib *Library, item *model.ItemView) {
	t.Helper()
	path := string(item.Path)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := identity.ContentHash(path)
	if err != nil {
		t.Fatal(err)
	}
	file, err := lib.store.FileByPID(ctx, item.FilePID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := lib.store.UpdateFileStateIfUnchanged(ctx, model.FileStateUpdate{FilePID: item.FilePID,
		ExpectedSize: file.Size, ExpectedMTimeNS: file.MTimeNS,
		NewSize: info.Size(), NewMTimeNS: info.ModTime().UnixNano(), NewContentHash: hash}); err != nil || !ok {
		t.Fatalf("record the file's state = %v (err %v)", ok, err)
	}
}

// enrichAlbumID gives the album the item sits on the release id enrichment matched.
func enrichAlbumID(t *testing.T, ctx context.Context, lib *Library, dbPath string, item model.PID, mbid string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer raw.Close()
	var id int64
	var pid string
	if err := raw.QueryRowContext(ctx, `SELECT al.id, al.pid FROM album al JOIN track t ON t.album_id = al.id
		JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(item)).Scan(&id, &pid); err != nil {
		t.Fatalf("album rowid: %v", err)
	}
	if err := lib.store.ApplyAlbumReleaseMatch(ctx, model.AlbumReleaseMatch{AlbumID: id, PID: model.PID(pid), Matched: true, MBID: mbid}); err != nil {
		t.Fatalf("ApplyAlbumReleaseMatch: %v", err)
	}
}

// TestEnrichmentIDsWaitForEveryMember: an album's id goes on every member file at once.
// A pass whose reach holds one of the two members writes it to neither, and so does a
// pass where a member has become a file the tag writer cannot write. Neither settles
// it, and once a scan reads the member as one the writer takes, a pass writes both.
func TestEnrichmentIDsWaitForEveryMember(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, db, items := openTwoTracks(t)
	const release = "e2000000-0000-4000-8000-000000000001"
	enrichAlbumID(t, ctx, lib, db, items[0].PID, release)
	carried := func(when string, want string) {
		t.Helper()
		for _, it := range items {
			fm, err := meta.NewReader().Read(ctx, string(it.Path))
			if err != nil || fm.Tags.MBReleaseID != want {
				t.Errorf("%s: %s names release %q (err %v), want %q", when, it.Path, fm.Tags.MBReleaseID, err, want)
			}
		}
	}
	raw, err := sql.Open("sqlite", "file:"+db+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var first int64
	if err := raw.QueryRowContext(ctx, "SELECT id FROM playable_item WHERE pid = ?", string(items[0].PID)).Scan(&first); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	c, err := lib.writeEnrichmentTags(ctx, &model.EnrichScope{FieldsItemIDs: []int64{first}})
	if err != nil || c.idsHeld != 1 || c.written != 0 {
		t.Fatalf("a pass reaching one member = %+v (err %v), want its id held and nothing written", c, err)
	}
	carried("one member reached", "")

	kept, err := os.ReadFile(string(items[1].Path))
	if err != nil {
		t.Fatal(err)
	}
	writeRaw(t, string(items[1].Path), testaudio.Fixture(t, "lossless-s16.wma"))
	readAgain(t, ctx, lib, items[1])
	c, err = lib.writeEnrichmentTags(ctx, nil)
	if err != nil || c.idsHeld != 2 || c.written != 0 {
		t.Fatalf("a pass over an unwritable member = %+v (err %v), want the id held from both", c, err)
	}
	if fm, err := meta.NewReader().Read(ctx, string(items[0].Path)); err != nil || fm.Tags.MBReleaseID != "" {
		t.Errorf("the writable member names release %q (err %v), want none while the id is held", fm.Tags.MBReleaseID, err)
	}

	// The writer's refusal holds the id until the file changes, which a scan reads.
	writeRaw(t, string(items[1].Path), kept)
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(string(items[1].Path), later, later); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	c, err = lib.writeEnrichmentTags(ctx, nil)
	if err != nil || c.idsHeld != 0 || c.written != 2 {
		t.Fatalf("a pass once both can take it = %+v (err %v), want both written", c, err)
	}
	carried("written", release)
}

// TestAHeldIDLeavesItsAlbumAloneOnLaterPasses: both members owe an enriched composer and
// the album's matched id, and one has become a file the writer never writes. The first
// pass writes the composer where it can and holds the id from both; later passes find
// nothing to do, reading no member again and leaving the lost row as it was.
func TestAHeldIDLeavesItsAlbumAloneOnLaterPasses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, db, items := openTwoTracks(t)
	for _, it := range items {
		enrichItemFields(t, ctx, lib, db, it.PID, map[string]string{"composer": "Someone"})
	}
	enrichAlbumID(t, ctx, lib, db, items[0].PID, "e5000000-0000-4000-8000-000000000001")
	writeRaw(t, string(items[1].Path), testaudio.Fixture(t, "lossless-s16.wma"))
	readAgain(t, ctx, lib, items[1])
	c, err := lib.writeEnrichmentTags(ctx, nil)
	if err != nil || c.written != 1 || c.unrepresented != 1 || c.idsHeld != 2 {
		t.Fatalf("first pass = %+v (err %v), want the composer written once, the WMA lost and the id held from both", c, err)
	}
	lost := func() int64 {
		t.Helper()
		diags, err := lib.store.FileDiagnostics(ctx, model.DiagnosticFilter{FilePID: items[1].FilePID, Origin: model.OriginEnrichment})
		if err != nil || len(diags) != 1 {
			t.Fatalf("the WMA's rows = %+v (err %v), want its one lost row", diags, err)
		}
		return diags[0].SeenAt
	}
	seen := lost()
	for pass := 2; pass <= 3; pass++ {
		rows, err := lib.store.EnrichmentWriteback(ctx, nil)
		if err != nil || len(rows) != 0 {
			t.Errorf("pass %d selects %d rows (err %v), want none while the id is held", pass, len(rows), err)
		}
		c, err := lib.writeEnrichmentTags(ctx, nil)
		if err != nil || c.written+c.failed+c.unrepresented != 0 || c.idsHeld != 2 {
			t.Errorf("pass %d = %+v (err %v), want nothing done and the id still held from both", pass, c, err)
		}
		if got := lost(); got != seen {
			t.Errorf("pass %d rewrote the lost row (seen at %d, was %d)", pass, got, seen)
		}
	}
}

// TestAnIDIsHeldForGoodByTheFilesForm: a check's answer holds a file's ids until its
// bytes change when the writer refuses the file's form or would not store an id's key,
// and for this pass alone when a key of another field is lost or the trouble may pass.
func TestAnIDIsHeldForGoodByTheFilesForm(t *testing.T) {
	t.Parallel()
	form := waxerr.Classifyf(waxerr.CodeUnsupported, "check", wlerr.ErrUnsupportedFormat, "preparing %s", "a.wma")
	io := waxerr.New(waxerr.CodeIO, "check", "permission denied")
	for _, tc := range []struct {
		name string
		err  error
		lost []string
		want bool
	}{
		{"a refused form", form, nil, true},
		{"a lost album id key", nil, []string{"musicbrainz_albumid"}, true},
		{"a lost group id key", nil, []string{"MUSICBRAINZ_RELEASEGROUPID"}, true},
		{"a lost field key", nil, []string{"BPM"}, false},
		{"a file it cannot replace now", io, nil, false},
		{"a clean check", nil, nil, false},
	} {
		if got := heldForGood(tc.err, tc.lost); got != tc.want {
			t.Errorf("%s: held for good = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestAFolderTheWriterCannotWriteHoldsForThePass: the members sit in a folder the writer
// cannot write into now, so the album's id waits on both. That may pass without the files
// changing, so nothing is kept of it: the pass after the folder takes writes again writes
// both.
func TestAFolderTheWriterCannotWriteHoldsForThePass(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder mode the writer obeys")
	}
	ctx := context.Background()
	lib, db, items := openTwoTracks(t)
	enrichAlbumID(t, ctx, lib, db, items[0].PID, "e9000000-0000-4000-8000-000000000001")
	dir := filepath.Dir(string(items[0].Path))
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	c, err := lib.writeEnrichmentTags(ctx, nil)
	if err != nil || c.idsHeld != 2 || c.written+c.failed != 0 {
		t.Fatalf("a pass while the folder takes no write = %+v (err %v), want the id held from both", c, err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	c, err = lib.writeEnrichmentTags(ctx, nil)
	if err != nil || c.idsHeld != 0 || c.written != 2 {
		t.Fatalf("a pass once the folder takes writes = %+v (err %v), want both written", c, err)
	}
}
