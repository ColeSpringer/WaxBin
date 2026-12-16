package sqlite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// A tag library can measure a file anew over the same bytes (WaxLabel 1.13 dropped the
// encoder's delay and padding from an MP3's length), and a forced rescan then rewrites the
// file's facts. These tests pin that such a read keeps what is derived from the facts
// current and logs what moved.

// TestARereadTrackLogsItsNewFacts: a track read again over the same bytes at another length
// logs its file's update and its item's and moves its artist's, group's and genre's running
// times; another sample rate alone logs the same two rows, and a read that finds the same
// facts logs nothing.
func TestARereadTrackLogsItsNewFacts(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	s := trackSpec{path: "/lib/rf/1.mp3", essence: "rf1", content: "rfc1", title: "Song", artist: "Artist",
		album: "Album", genre: "Rock", durationMS: 1000}
	r := putTrack(t, st, lib.ID, s)
	logged := func(seq int64) {
		t.Helper()
		if all, updates := itemChanges(t, st, seq, r.ItemPID); all != 1 || updates != 1 {
			t.Errorf("item deltas = %d (%d updates), want one update", all, updates)
		}
		if n := changeCountFor(t, st, seq, "file", string(r.FilePID), model.OpUpdate); n != 1 {
			t.Errorf("file updates = %d, want 1", n)
		}
	}

	seq := latestSeq(t, st)
	s.durationMS = 950
	if again := putTrack(t, st, lib.ID, s); !again.FactsChanged || again.ContentChanged {
		t.Errorf("re-read = %+v, want new facts over the same bytes", *again)
	}
	logged(seq)
	if d := scalarInt(t, st, `SELECT ar.total_duration_ms FROM artist_rollup ar
		JOIN artist a ON a.id = ar.artist_id WHERE a.name = 'Artist'`); d != 950 {
		t.Errorf("artist running time = %d, want 950", d)
	}
	assertVerifyClean(t, st)

	seq = latestSeq(t, st)
	in := trackSpecInput(lib.ID, s)
	in.File.SampleRate = 96000
	if _, err := st.PutScannedTrack(ctx, in); err != nil {
		t.Fatalf("put at a new rate: %v", err)
	}
	logged(seq)

	seq = latestSeq(t, st)
	if _, err := st.PutScannedTrack(ctx, in); err != nil {
		t.Fatalf("put again: %v", err)
	}
	if head := latestSeq(t, st); head != seq {
		t.Errorf("a re-read finding the same facts logged %d rows, want none", head-seq)
	}
}

// TestARereadPartMovesItsBooksLength: a part read again over the same bytes at another
// length moves the total its book's view reads, and the book logs an update beside the
// file's, a part other than the primary included, whose file the view does not name.
func TestARereadPartMovesItsBooksLength(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	part := func(n int, dur int64) bookSpec {
		return bookSpec{path: fmt.Sprintf("/lib/rp/%d.mp3", n), essence: fmt.Sprintf("rp%d", n),
			content: fmt.Sprintf("rpc%d", n), title: "Reread", author: "Auth", asin: "BRP", position: n,
			durationMS: dur, genres: []string{"Fantasy"}}
	}
	book := putBook(t, st, lib.ID, part(1, 1000)).ItemPID
	second := putBook(t, st, lib.ID, part(2, 2000)).FilePID

	seq := latestSeq(t, st)
	if again := putBook(t, st, lib.ID, part(2, 1950)); !again.FactsChanged {
		t.Errorf("re-read = %+v, want new facts", *again)
	}
	if v, err := st.ItemByPID(ctx, book); err != nil || v.DurationMS != 2950 {
		t.Errorf("book view = %+v (err %v), want 2950 ms", v, err)
	}
	if all, updates := itemChanges(t, st, seq, book); all != 1 || updates != 1 {
		t.Errorf("book deltas = %d (%d updates), want one update", all, updates)
	}
	if n := changeCountFor(t, st, seq, "file", string(second), model.OpUpdate); n != 1 {
		t.Errorf("file updates = %d, want 1", n)
	}
	if d := genreDuration(t, st, "Fantasy"); d != 2950 {
		t.Errorf("genre running time = %d, want 2950", d)
	}
	assertVerifyClean(t, st)
}

// TestAPartsCopyMeasuredAnewLogsOnlyItsFile: a copy of a part read again over the same
// bytes at another length logs its own file's update and leaves the book, whose total
// counts its parts alone, as it was.
func TestAPartsCopyMeasuredAnewLogsOnlyItsFile(t *testing.T) {
	t.Parallel()
	st, _ := entityFixture(t)
	ctx := context.Background()
	root := t.TempDir()
	lib, err := st.EnsureLibrary(ctx, &model.Library{Root: []byte(root), DisplayRoot: root, Mode: model.ModeInPlace})
	if err != nil {
		t.Fatal(err)
	}
	part := func(path, essence, content string, pos int, dur int64) bookSpec {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return bookSpec{path: path, essence: essence, content: content, title: "Copied", author: "Auth",
			asin: "BCP", position: pos, durationMS: dur}
	}
	book := putBook(t, st, lib.ID, part(filepath.Join(root, "book", "1.mp3"), "cp1", "cpc1", 1, 1000)).ItemPID
	putBook(t, st, lib.ID, part(filepath.Join(root, "book", "2.mp3"), "cp2", "cpc2", 2, 2000))
	spare := filepath.Join(root, "backup", "2.mp3")
	copied := putBook(t, st, lib.ID, part(spare, "cp2", "cpc2-copy", 2, 2000))
	if !copied.AttachedAsCopy {
		t.Fatalf("copy = %+v, want an alternate", *copied)
	}

	seq := latestSeq(t, st)
	again := putBook(t, st, lib.ID, part(spare, "cp2", "cpc2-copy", 2, 1950))
	if !again.AttachedAsCopy || !again.FactsChanged {
		t.Errorf("re-read copy = %+v, want an alternate with new facts", *again)
	}
	cs, err := st.ChangesSince(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].EntityType != "file" || cs[0].EntityPID != copied.FilePID || cs[0].Op != model.OpUpdate {
		t.Errorf("deltas = %+v, want the copy's file update alone", cs)
	}
	if v, err := st.ItemByPID(ctx, book); err != nil || v.DurationMS != 3000 {
		t.Errorf("book view = %+v (err %v), want 3000 ms", v, err)
	}
	assertVerifyClean(t, st)
}

// TestARereadRipLogsEveryTrack: a rip read again over the same bytes at another length
// moves its last track, whose window runs to the file's end, and every track the file
// backs logs an update beside the file's, each showing the file's facts.
func TestARereadRipLogsEveryTrack(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	rip := model.PutScannedVirtualTracksInput{LibraryID: lib.ID,
		File: model.File{Path: []byte("/lib/rr/rip.flac"), DisplayPath: "/lib/rr/rip.flac", RelPath: []byte("rip.flac"),
			Kind: model.FileAudio, Size: 2, MTimeNS: 1, ContentHash: "rrc", EssenceHash: "rre", DurationMS: 60000,
			ScanState: model.ScanIndexed}}
	for i, w := range [][2]int64{{0, 1500}, {1500, 0}} {
		rip.Tracks = append(rip.Tracks, model.VirtualTrack{
			Item: model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: fmt.Sprint(i),
				IdentityKey: identity.VirtualTrackKey("rre", i+1, w[0])},
			Track: model.Track{Artist: "Rip", AlbumArtist: "Rip", Album: "Rip Album", Genre: "Jazz",
				Genres: []string{"Jazz"}, TrackNo: i + 1},
			StartFrames: w[0], EndFrames: w[1]})
	}
	first, err := st.PutScannedVirtualTracks(ctx, rip)
	if err != nil {
		t.Fatalf("put rip: %v", err)
	}
	tracks := map[string]model.PID{}
	for _, title := range []string{"0", "1"} {
		var pid string
		if err := st.rdb().QueryRowContext(ctx, "SELECT pid FROM playable_item WHERE title = ?", title).Scan(&pid); err != nil {
			t.Fatalf("track %s: %v", title, err)
		}
		tracks[title] = model.PID(pid)
	}

	seq := latestSeq(t, st)
	rip.File.DurationMS = 59950
	again, err := st.PutScannedVirtualTracks(ctx, rip)
	if err != nil {
		t.Fatalf("re-read rip: %v", err)
	}
	if !again.FactsChanged {
		t.Errorf("re-read = %+v, want new facts", *again)
	}
	// The window of 1500 frames is 20 s, so the last track runs from there to the end.
	if v, err := st.ItemByPID(ctx, tracks["1"]); err != nil || v.DurationMS != 39950 {
		t.Errorf("last track = %+v (err %v), want 39950 ms", v, err)
	}
	for title, pid := range tracks {
		if all, updates := itemChanges(t, st, seq, pid); all != 1 || updates != 1 {
			t.Errorf("track %s deltas = %d (%d updates), want one update", title, all, updates)
		}
	}
	if n := changeCountFor(t, st, seq, "file", string(first.FilePID), model.OpUpdate); n != 1 {
		t.Errorf("file updates = %d, want 1", n)
	}
	if d := scalarInt(t, st, `SELECT ar.total_duration_ms FROM artist_rollup ar
		JOIN artist a ON a.id = ar.artist_id WHERE a.name = 'Rip'`); d != 59950 {
		t.Errorf("artist running time = %d, want 59950", d)
	}
	assertVerifyClean(t, st)
}
