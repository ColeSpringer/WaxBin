package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// A tag library bump can rename the extent an essence digest is taken over (WaxLabel 1.9
// moved MP3 from mp3-frames-v1 to v2), which changes the digest of audio that did not
// change. These pin that the catalog keeps every item through it, whether the first read
// under the new extent finds the bytes as they were, retagged or moved, and that a copy or
// another encoding still lands where it would with no bump between.

// TestARetagReadUnderANewExtentKeepsTheItem: a file retagged by another program after the
// bump is read with new bytes and a digest under the new extent. That is the same audio,
// so the item keeps its pid and its stars.
func TestARetagReadUnderANewExtentKeepsTheItem(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	spec := trackSpec{path: "/lib/a/1.mp3", essence: "sha256/mp3-frames-v1:aa", content: "c1", title: "Song", artist: "X", album: "Al"}
	r1 := putTrack(t, st, lib.ID, spec)
	if _, err := st.SetStar(ctx, "", r1.ItemPID, true, nil); err != nil {
		t.Fatal(err)
	}
	spec.essence, spec.content, spec.title = "sha256/mp3-frames-v2:bb", "c2", "Song (Remaster)"
	r2 := putTrack(t, st, lib.ID, spec)
	if r2.ItemPID != r1.ItemPID || r2.ItemCreated {
		t.Fatalf("retag under a new extent = %s (created %v), want %s kept", r2.ItemPID, r2.ItemCreated, r1.ItemPID)
	}
	if ps, err := st.PlayStateFor(ctx, "", r1.ItemPID); err != nil || !ps.Starred {
		t.Errorf("play state = %+v (err %v), want the star kept", ps, err)
	}
	if got := identityKeyOf(t, st, r1.ItemPID); got != "essence:"+spec.essence {
		t.Errorf("key = %q, want the new digest's", got)
	}
}

// TestAReencodeUnderOneExtentStillForks: new bytes and a new digest under the same extent
// are other audio, which the relabel rule leaves to the usual re-key.
func TestAReencodeUnderOneExtentStillForks(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	spec := trackSpec{path: "/lib/a/1.mp3", essence: "sha256/mp3-frames-v2:aa", content: "c1", title: "First", artist: "A", album: "Al"}
	r1 := putTrack(t, st, lib.ID, spec)
	spec.essence, spec.content = "sha256/mp3-frames-v2:bb", "c2"
	if r2 := putTrack(t, st, lib.ID, spec); r2.ItemPID == r1.ItemPID {
		t.Error("a re-encode under the same extent kept the item; it is other audio")
	}
}

// TestAnAlternateRetaggedUnderANewExtentLeaves: an MP3 beside a FLAC on one recording is
// retagged with another recording id by itself and first read after the bump. It leaves for
// an item of its own and the FLAC's item keeps its id, as with no bump between.
func TestAnAlternateRetaggedUnderANewExtentLeaves(t *testing.T) {
	t.Parallel()
	st, put, _ := rekeyFixture(t)
	item := put("A/one.flac", "sha256/flac-frames-v2:f1", "c1", "flac", rekeyR1).ItemPID
	if res := put("A/one.mp3", "sha256/mp3-frames-v1:m1", "m1", "mp3", rekeyR1); res.ItemPID != item {
		t.Fatalf("the mp3 backs %s, want the flac's item %s", res.ItemPID, item)
	}
	if res := put("A/one.mp3", "sha256/mp3-frames-v2:m2", "m2", "mp3", rekeyR2); res.ItemPID == item {
		t.Errorf("the mp3 retagged with another recording still backs %s", item)
	}
	if got := identityKeyOf(t, st, item); got != "mbid:"+rekeyR1 {
		t.Errorf("key = %q, want the flac's id kept", got)
	}
	assertVerifyClean(t, st)
}

// TestACopyRetaggedUnderANewExtentStays: a copy of a primary's audio retagged with a
// recording id and first read after the bump, before or after the primary, stays on the
// item and re-keys nothing, as with no bump between.
func TestACopyRetaggedUnderANewExtentStays(t *testing.T) {
	t.Parallel()
	for _, primaryFirst := range []bool{true, false} {
		st, put, _ := rekeyFixture(t)
		item := put("A/one.flac", "sha256/flac-frames-v1:aa", "c1", "flac", "").ItemPID
		if res := put("B/one.flac", "sha256/flac-frames-v1:aa", "c1", "flac", ""); res.ItemPID != item || !res.AttachedAsCopy {
			t.Fatalf("the copy = %+v, want it on %s", res, item)
		}
		key := "essence:sha256/flac-frames-v1:aa"
		if primaryFirst {
			put("A/one.flac", "sha256/flac-frames-v2:bb", "c1", "flac", "")
			key = "essence:sha256/flac-frames-v2:bb"
		}
		if res := put("B/one.flac", "sha256/flac-frames-v2:bb", "c2", "flac", rekeyR2); res.ItemPID != item {
			t.Errorf("primary read first %v: the retagged copy backs %s, want %s", primaryFirst, res.ItemPID, item)
		}
		if got := identityKeyOf(t, st, item); got != key {
			t.Errorf("primary read first %v: key = %q, want %q kept", primaryFirst, got, key)
		}
		assertVerifyClean(t, st)
	}
}

// TestAFileMovedUnderANewExtentKeepsItsItem: a file moved or renamed outside WaxBin before
// its first read after the bump arrives at a new path under a new digest, holding the same
// bytes. It relinks to its row and keeps its item, a single track and a cue rip's tracks
// alike.
func TestAFileMovedUnderANewExtentKeepsItsItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("track", func(t *testing.T) {
		t.Parallel()
		st, _ := entityFixture(t)
		lib, file := diskLibrary(t, st)
		from := file("A/one.mp3", "c1")
		r1 := putTrack(t, st, lib.ID, trackSpec{path: from, essence: "sha256/mp3-frames-v1:aa", content: "c1", title: "One", artist: "A", album: "T"})
		if _, err := st.SetStar(ctx, "", r1.ItemPID, true, nil); err != nil {
			t.Fatal(err)
		}
		to := filepath.Join(filepath.Dir(filepath.Dir(from)), "B", "one.mp3")
		moveFile(t, from, to)
		r2 := putTrack(t, st, lib.ID, trackSpec{path: to, essence: "sha256/mp3-frames-v2:bb", content: "c1", title: "One", artist: "A", album: "T"})
		if r2.ItemPID != r1.ItemPID || r2.FilePID != r1.FilePID {
			t.Fatalf("the moved file = item %s file %s, want %s on %s relinked", r2.ItemPID, r2.FilePID, r1.ItemPID, r1.FilePID)
		}
		if ps, err := st.PlayStateFor(ctx, "", r1.ItemPID); err != nil || !ps.Starred {
			t.Errorf("play state = %+v (err %v), want the star kept", ps, err)
		}
		assertVerifyClean(t, st)
	})
	t.Run("cue rip", func(t *testing.T) {
		t.Parallel()
		st, _ := entityFixture(t)
		lib, file := diskLibrary(t, st)
		windows := [][2]int64{{0, 750}, {750, 0}}
		from := file("A/rip.ape", "c1")
		if _, err := st.PutScannedVirtualTracks(ctx, vtrackSpecInput(lib.ID, from, "sha256/monkeys-audio-v1:aa", "c1", 30_000, windows)); err != nil {
			t.Fatal(err)
		}
		before := ripPIDs(t, st)
		to := filepath.Join(filepath.Dir(filepath.Dir(from)), "B", "rip.ape")
		moveFile(t, from, to)
		if _, err := st.PutScannedVirtualTracks(ctx, vtrackSpecInput(lib.ID, to, "sha256/monkeys-audio-v2:bb", "c1", 30_000, windows)); err != nil {
			t.Fatal(err)
		}
		if got := ripPIDs(t, st); !slices.Equal(got, before) {
			t.Errorf("tracks = %v, want %v kept", got, before)
		}
		assertVerifyClean(t, st)
	})
}

// TestAMovedFileUnderANewExtentKeepsItsStanding: the scan asks what stands behind a file
// before it writes, and a file moved before its first read after the bump is known by its
// bytes alone. Its kind lock and its book's host assignment answer at the new path.
func TestAMovedFileUnderANewExtentKeepsItsStanding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := entityFixture(t)
	lib, file := diskLibrary(t, st)
	from := file("Tome/01.mp3", "c1")
	res := putAssigned(t, st, lib.ID, bookSpec{path: from, essence: "sha256/mp3-frames-v1:aa", content: "c1",
		title: "Tome", author: "Author"}, new(4))
	if err := st.LockFields(ctx, res.ItemPID, model.Attribution{}, model.KindLockField); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(filepath.Dir(filepath.Dir(from)), "Moved", "01.mp3")
	moveFile(t, from, to)
	got, err := st.FileStanding(ctx, lib.ID, []byte(to), "sha256/mp3-frames-v2:bb", "c1")
	if err != nil || got == nil || got.ItemPID != res.ItemPID || got.Kind != model.KindBook || !got.KindLocked {
		t.Errorf("standing = %+v (err %v), want the book with its kind lock", got, err)
	}
	ap, err := st.AssignedPart(ctx, []byte(to), "sha256/mp3-frames-v2:bb", "c1")
	if err != nil || ap == nil || ap.Book.ItemPID != res.ItemPID || ap.Position == nil || *ap.Position != 4 {
		t.Errorf("assigned part = %+v (err %v), want the book at 4", ap, err)
	}
}

// moveFile renames from to to, making to's folder.
func moveFile(t *testing.T, from, to string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// TestARetitledBookReadUnderANewExtentKeepsItsItem: a single-file book retitled by another
// program and first read after the bump arrives with a new key and a digest under a new
// extent. It is the same audio, so the book keeps its item and the place it was played to.
func TestARetitledBookReadUnderANewExtentKeepsItsItem(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	book := putBook(t, st, lib.ID, bookSpec{path: "/lib/W/book.m4b", essence: "sha256/mp4-mdat-v3:aa", content: "b1",
		title: "Old Title", author: "Writer", durationMS: 1000}).ItemPID
	res := putBook(t, st, lib.ID, bookSpec{path: "/lib/W/book.m4b", essence: "sha256/mp4-samples-v4:bb", content: "b2",
		title: "New Title", author: "Writer", durationMS: 1000})
	if res.ItemPID != book {
		t.Errorf("the retitled book is %s, want %s kept", res.ItemPID, book)
	}
	assertVerifyClean(t, st)
}

// TestRipTracksKeepTheirItemsAcrossANewExtent: a cue rip's tracks are keyed on the file's
// digest, so a new extent re-keys every one of them in place, whether the file was read
// as it was, retagged, or with its sheet unreadable (the kept tracks re-put under their
// stored keys).
func TestRipTracksKeepTheirItemsAcrossANewExtent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	windows := [][2]int64{{0, 750}, {750, 1500}, {1500, 0}}
	const v1, v2 = "sha256/monkeys-audio-v1:aa", "sha256/monkeys-audio-v2:bb"
	for _, c := range []struct {
		name    string
		content string
		kept    bool
	}{
		{"bytes as they were", "c1", false},
		{"retagged", "c2", false},
		{"sheet unreadable", "c1", true},
	} {
		st, lib := entityFixture(t)
		if _, err := st.PutScannedVirtualTracks(ctx, vtrackSpecInput(lib.ID, "/lib/rip.ape", v1, "c1", 30_000, windows)); err != nil {
			t.Fatal(err)
		}
		before := ripPIDs(t, st)
		if _, err := st.SetStar(ctx, "", before[1], true, nil); err != nil {
			t.Fatal(err)
		}

		in := vtrackSpecInput(lib.ID, "/lib/rip.ape", v2, c.content, 30_000, windows)
		if c.kept {
			old := vtrackSpecInput(lib.ID, "/lib/rip.ape", v1, c.content, 30_000, windows)
			in.Tracks = old.Tracks
		}
		if _, err := st.PutScannedVirtualTracks(ctx, in); err != nil {
			t.Fatalf("%s: re-put: %v", c.name, err)
		}
		if got := ripPIDs(t, st); !slices.Equal(got, before) {
			t.Errorf("%s: tracks = %v, want %v kept", c.name, got, before)
		}
		if ps, err := st.PlayStateFor(ctx, "", before[1]); err != nil || !ps.Starred {
			t.Errorf("%s: play state = %+v (err %v), want the star kept", c.name, ps, err)
		}
		if got, want := identityKeyOf(t, st, before[0]), identity.VirtualTrackKey(v2, 1, 0); got != want {
			t.Errorf("%s: key = %q, want %q", c.name, got, want)
		}
		// The next read carves the sheet under the new extent and keeps them still.
		if _, err := st.PutScannedVirtualTracks(ctx, vtrackSpecInput(lib.ID, "/lib/rip.ape", v2, c.content, 30_000, windows)); err != nil {
			t.Fatal(err)
		}
		if got := ripPIDs(t, st); !slices.Equal(got, before) {
			t.Errorf("%s: tracks after the next read = %v, want %v", c.name, got, before)
		}
		assertVerifyClean(t, st)
	}
}

// ripPIDs lists the catalog's track pids in start order of their windows.
func ripPIDs(t *testing.T, st *Store) []model.PID {
	t.Helper()
	rows, err := st.rdb().QueryContext(context.Background(), `SELECT pi.pid FROM playable_item pi
		JOIN item_file itf ON itf.item_id = pi.id AND itf.start_frames IS NOT NULL ORDER BY itf.start_frames`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []model.PID
	for rows.Next() {
		var p model.PID
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
