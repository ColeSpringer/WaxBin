package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// TestATrimFollowsARenamedDigest: a tag library bump gives the same audio another digest. The trim
// set under the old one goes on applying, whether the item's file is read first or a copy of it.
func TestATrimFollowsARenamedDigest(t *testing.T) {
	t.Parallel()
	for _, copyFirst := range []bool{false, true} {
		st, lib := entityFixture(t)
		ctx, root := context.Background(), t.TempDir()
		orig, copied := filepath.Join(root, "a.mp3"), filepath.Join(root, "b.mp3")
		for _, p := range []string{orig, copied} { // or the second read takes the first for moved
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		put := func(path, extent string) model.PID {
			t.Helper()
			in := trackSpecInput(lib.ID, trackSpec{path: path, essence: "sha256/mp3-frames-" + extent + ":aa", content: path + extent,
				title: "Song", artist: "X", album: "Al", durationMS: 30000})
			in.File.SampleRate = 44100
			res, err := st.PutScannedTrack(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			return res.ItemPID
		}
		item := put(orig, "v1")
		if of := put(copied, "v1"); of != item {
			t.Fatalf("the copy backs %s, want %s", of, item)
		}
		if err := st.SetTrim(ctx, item, 2000, 20000); err != nil {
			t.Fatal(err)
		}
		order := []string{orig, copied}
		if copyFirst {
			order = []string{copied, orig}
		}
		for _, path := range order {
			put(path, "v2")
			if v, err := st.ItemByPID(ctx, item); err != nil || !v.Trimmed || v.StartMS != 2000 || v.DurationMS != 18000 {
				t.Errorf("copy first %v, after %s: %+v (err %v), want the trim", copyFirst, path, v, err)
			}
		}
		assertVerifyClean(t, st)
	}
}

// TestLinesOnATrimsClock: a song in two languages has two lines at one time, and both are up as the
// track starts.
func TestLinesOnATrimsClock(t *testing.T) {
	t.Parallel()
	lines := []model.SyncedLine{{TimeMS: 1000, Text: "talk"}, {TimeMS: 3000, Text: "uno"}, {TimeMS: 3000, Text: "one"},
		{TimeMS: 9000, Text: "dos"}, {TimeMS: 9000, Text: "two"}, {TimeMS: 12000, Text: "credits"}}
	for _, c := range []struct {
		start, end int64
		want       []model.SyncedLine
	}{
		{5000, 12000, []model.SyncedLine{{TimeMS: 0, Text: "uno"}, {TimeMS: 0, Text: "one"}, {TimeMS: 4000, Text: "dos"}, {TimeMS: 4000, Text: "two"}}},
		{500, 3000, []model.SyncedLine{{TimeMS: 500, Text: "talk"}}},
		{0, 1000, nil},
		{20000, 0, []model.SyncedLine{{TimeMS: 0, Text: "credits"}}},
	} {
		if got := onTrimClock(lines, c.start, c.end); !reflect.DeepEqual(got, c.want) {
			t.Errorf("from %d to %d = %+v, want %+v", c.start, c.end, got, c.want)
		}
	}
	if got := onTrimClock(nil, 1000, 0); got != nil {
		t.Errorf("no lines = %+v, want none", got)
	}
}

// TestAPromotionAloneSettlesATrim: with the better encoding deleted the trimmed one plays, on a drive
// that may be away, so nothing reads it again. The place that moved is announced all the same.
func TestAPromotionAloneSettlesATrim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, put, _ := rekeyFixture(t)
	item := put("A/one.mp3", "sha256/mp3-frames-v2:m1", "m1", "mp3", rekeyR1).ItemPID
	if err := st.SetTrim(ctx, item, 200, 800); err != nil {
		t.Fatal(err)
	}
	if err := st.SetProgress(ctx, "", item, 300, nil); err != nil {
		t.Fatal(err)
	}
	better := put("A/one.flac", "sha256/flac-frames-v2:f1", "f1", "flac", rekeyR1)
	if v, err := st.ItemByPID(ctx, item); err != nil || better.ItemPID != item || v.Trimmed || v.FilePID != better.FilePID {
		t.Fatalf("item = %+v (err %v), want the flac playing whole", v, err)
	}
	seq, err := st.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	detach(t, st, better.FilePID, model.ArchivePermanent)
	if v, err := st.ItemByPID(ctx, item); err != nil || !v.Trimmed {
		t.Fatalf("item = %+v (err %v), want the trim back", v, err)
	}
	rows, err := st.ChangesSince(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(rows, func(c model.Change) bool { return c.EntityType == "play_state" && c.EntityPID == item }) {
		t.Errorf("changes = %+v, want the play state", rows)
	}
}
