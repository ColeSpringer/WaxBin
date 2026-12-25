package waxbin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
)

// cancelAfterPut cancels its scan once the first track lands.
type cancelAfterPut struct {
	model.Catalog
	cancel func()
}

func (c cancelAfterPut) PutScannedTrack(ctx context.Context, in model.PutScannedTrackInput) (*model.ScanItemResult, error) {
	res, err := c.Catalog.PutScannedTrack(ctx, in)
	c.cancel()
	return res, err
}

// ripThenOthers opens a catalog over roots, the first holding a rip of the tracks One and
// Two, scans it and takes the rip's sheet away, so the next scan folds Two into One.
func ripThenOthers(t *testing.T, roots ...string) (lib *Library, one, two model.PID) {
	t.Helper()
	ctx := context.Background()
	dir := filepath.Join(roots[0], "a-rip")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const rate = 22050
	writeRaw(t, filepath.Join(dir, "album.wav"), testaudio.EncodeWAV16(rate, testaudio.RichSignal(rate, 20, testaudio.AltPartials, 9)))
	writeRaw(t, filepath.Join(dir, "album.cue"), []byte("PERFORMER \"Rip Artist\"\nTITLE \"Rip Album\"\nFILE \"album.wav\" WAVE\n"+
		"  TRACK 01 AUDIO\n    TITLE \"One\"\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    TITLE \"Two\"\n    INDEX 01 00:10:00\n"))
	opts := Options{DBPath: filepath.Join(t.TempDir(), "catalog.db")}
	for _, r := range roots {
		opts.Roots = append(opts.Roots, config.Root{Path: r, Mode: model.ModeManaged, Profile: "waxbin-native"})
	}
	lib, err := openSeeded(t, ctx, opts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	one, two = ripTrack(t, lib, "One"), ripTrack(t, lib, "Two")
	if err := os.Remove(filepath.Join(dir, "album.cue")); err != nil {
		t.Fatal(err)
	}
	return lib, one, two
}

// foldRecorded checks that a scan cut short answered with, and recorded in its job, that two
// was folded into one.
func foldRecorded(t *testing.T, lib *Library, res *ScanResult, one, two model.PID) {
	t.Helper()
	if res == nil || res.Total.Absorbed[two] != one {
		t.Fatalf("result = %+v, want Two folded back into %s", res, one)
	}
	j, err := lib.Job(context.Background(), res.JobPID)
	if err != nil {
		t.Fatal(err)
	}
	var recorded scan.Result
	if err := json.Unmarshal([]byte(j.Result), &recorded); err != nil || recorded.Absorbed[two] != one {
		t.Errorf("job %s result %q (err %v), want Two folded into %s", j.State, j.Result, err, one)
	}
}

// TestACanceledScanReportsItsFolds: a scan canceled partway through a library still answers
// with, and records in its job, what it did to items' pids before the cancel.
func TestACanceledScanReportsItsFolds(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "b-later"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeRaw(t, filepath.Join(root, "b-later", "later.mp3"), testaudio.BuildMP3WithAudio("Later", "Band", "Record", 1, testaudio.AudioWithSeed(5)))
	lib, one, two := ripThenOthers(t, root)
	cctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lib.scanner = scan.New(cancelAfterPut{Catalog: lib.store, cancel: cancel}, meta.NewReader(), lib.log)
	res, err := lib.Scan(cctx, ScanRequest{})
	if err == nil {
		t.Fatal("scan succeeded, want the cancel")
	}
	foldRecorded(t, lib, res, one, two)
}

// refusesMissing is a catalog that takes every write but the one marking files missing, as
// one on a full disk may.
type refusesMissing struct{ model.Catalog }

func (refusesMissing) MarkFilesMissing(context.Context, []model.PID, ...model.PID) (*model.MissingResult, error) {
	return nil, waxerr.New(waxerr.CodeIO, "store.MarkFilesMissing", "database or disk is full")
}

// TestAScanThatFailsStillReportsItsFolds: a scan over several libraries that fails on one,
// after another folded items away, still answers, and records in its job, what it did to
// those items' pids.
func TestAScanThatFailsStillReportsItsFolds(t *testing.T) {
	t.Parallel()
	root, other := t.TempDir(), t.TempDir()
	for i, name := range []string{"a.mp3", "b.mp3"} {
		writeRaw(t, filepath.Join(other, name), testaudio.BuildMP3WithAudio(name, "Band", "Record", i+1, testaudio.AudioWithSeed(byte(5+i))))
	}
	lib, one, two := ripThenOthers(t, root, other)
	if err := os.Remove(filepath.Join(other, "b.mp3")); err != nil {
		t.Fatal(err)
	}
	lib.scanner = scan.New(refusesMissing{lib.store}, meta.NewReader(), lib.log)
	res, err := lib.Scan(context.Background(), ScanRequest{})
	if !waxerr.Is(err, waxerr.CodeIO) {
		t.Fatalf("scan = %v, want the second library's failure", err)
	}
	foldRecorded(t, lib, res, one, two)
}

// ripTrack is the pid of the item titled title.
func ripTrack(t *testing.T, lib *Library, title string) model.PID {
	t.Helper()
	items, err := lib.Query(context.Background(), query.New(query.EntityItems).Where("title", query.OpIs, title).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("%s = %d items (err %v)", title, len(items), err)
	}
	return items[0].PID
}
