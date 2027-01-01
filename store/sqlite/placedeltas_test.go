package sqlite

import (
	"context"
	"fmt"
	"testing"

	"github.com/colespringer/waxbin/model"
)

// updatesSince counts the update deltas of entityType per pid since seq.
func updatesSince(t *testing.T, st *Store, seq int64, entityType string) map[model.PID]int {
	t.Helper()
	changes, err := st.ChangesSince(context.Background(), seq)
	if err != nil {
		t.Fatal(err)
	}
	out := map[model.PID]int{}
	for _, c := range changes {
		if c.EntityType == entityType && c.Op == model.OpUpdate {
			out[c.EntityPID]++
		}
	}
	return out
}

// bookmarkPIDs maps a book's bookmarks by position to their pids.
func bookmarkPIDs(t *testing.T, st *Store, item model.PID) map[int64]model.PID {
	t.Helper()
	marks, err := st.Bookmarks(context.Background(), "", item)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64]model.PID{}
	for _, m := range marks {
		out[m.PositionMS] = m.PID
	}
	return out
}

// TestAChapterEditAnnouncesThePlacesItMoves: a chapter edit that moves resume positions
// and bookmarks says so in the change feed, a play state delta for the book and an
// update for each bookmark it moved, and none for a bookmark it left where it was.
func TestAChapterEditAnnouncesThePlacesItMoves(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putBook(t, st, lib.ID, bookSpec{path: "/lib/d/p1.mp3", essence: "dd1", content: "ddc1", title: "Announced", author: "Author",
		position: 1, durationMS: 60000, chapters: []model.Chapter{{Title: "One"}}})
	book := putBook(t, st, lib.ID, bookSpec{path: "/lib/d/p2.mp3", essence: "dd2", content: "ddc2", title: "Announced", author: "Author",
		position: 2, durationMS: 100000, chapters: []model.Chapter{{Title: "Two"}}}).ItemPID
	if _, err := st.wdb().ExecContext(ctx, `INSERT INTO chapter(book_item_id, file_id, position, title, start_ms, end_ms, source)
		SELECT pi.id, f.id, 0, 'Stale', 90000, 0, 'user' FROM playable_item pi, file f
		WHERE pi.pid = ? AND f.path = CAST('/lib/d/p1.mp3' AS BLOB)`, string(book)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetProgress(ctx, "", book, 100000, nil); err != nil {
		t.Fatal(err)
	}
	for _, pos := range []int64{95000, 10000} {
		if _, err := st.AddBookmark(ctx, "", book, pos, ""); err != nil {
			t.Fatal(err)
		}
	}
	marks := bookmarkPIDs(t, st, book)
	seq, _ := st.LatestChangeSeq(ctx)
	if err := st.SetItemChapters(ctx, book, []model.Chapter{{Title: "New"}}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got := updatesSince(t, st, seq, "play_state"); got[book] != 1 {
		t.Errorf("play state deltas = %v, want one for the book", got)
	}
	if got := updatesSince(t, st, seq, "bookmark"); got[marks[95000]] != 1 || got[marks[10000]] != 0 {
		t.Errorf("bookmark deltas = %v, want one for the moved mark %s and none for %s", got, marks[95000], marks[10000])
	}
}

// TestAPartArrivingAnnouncesThePlacesItMoves: a part joining a book ahead of a place moves
// it on, and says so.
func TestAPartArrivingAnnouncesThePlacesItMoves(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	part := func(n int) bookSpec {
		return bookSpec{path: fmt.Sprintf("/lib/ar/%d.mp3", n), essence: fmt.Sprintf("are%d", n), content: fmt.Sprintf("arc%d", n),
			title: "Arrivals", author: "Author", position: n, durationMS: 1000}
	}
	putBook(t, st, lib.ID, part(1))
	book := putBook(t, st, lib.ID, part(3)).ItemPID
	if err := st.SetProgress(ctx, "", book, 1500, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddBookmark(ctx, "", book, 1600, ""); err != nil {
		t.Fatal(err)
	}
	mark := bookmarkPIDs(t, st, book)[1600]
	seq, _ := st.LatestChangeSeq(ctx)
	putBook(t, st, lib.ID, part(2))
	if got := updatesSince(t, st, seq, "play_state"); got[book] != 1 {
		t.Errorf("play state deltas = %v, want one for the book", got)
	}
	if got := updatesSince(t, st, seq, "bookmark"); got[mark] != 1 {
		t.Errorf("bookmark deltas = %v, want one for %s", got, mark)
	}
}

// TestAPartArrivingAnnouncesTheUnfinish: a part that unfinishes a book says so even when it
// moves no place: the last part after the listener reached the old end, a middle part for
// a listener marked finished with no place, and the last part from a track no one heard.
func TestAPartArrivingAnnouncesTheUnfinish(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	part := func(n int) bookSpec {
		return bookSpec{path: fmt.Sprintf("/lib/u/%d.mp3", n), essence: fmt.Sprintf("ue%d", n), content: fmt.Sprintf("uc%d", n),
			title: "Unfinished", author: "Author", position: n, durationMS: 1000}
	}
	for _, tc := range []struct {
		name    string
		have    []int
		arrives int
		// heard leaves the listener at the old end before the finish; otherwise the book is
		// only marked finished.
		heard bool
		// track puts the arriving file as a track of its own before it joins.
		track bool
	}{
		{name: "last part", have: []int{1, 2}, arrives: 3, heard: true},
		{name: "middle part", have: []int{1, 3}, arrives: 2},
		{name: "unheard track", have: []int{1, 2}, arrives: 3, heard: true, track: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			var book model.PID
			for _, n := range tc.have {
				book = putBook(t, st, lib.ID, part(n)).ItemPID
			}
			if tc.track {
				p := part(tc.arrives)
				putTrack(t, st, lib.ID, trackSpec{path: p.path, essence: p.essence, content: p.content,
					title: "Stray", artist: "Author", album: p.title, durationMS: 1000})
			}
			if tc.heard {
				if err := st.SetProgress(ctx, "", book, 1990, nil); err != nil {
					t.Fatal(err)
				}
				if err := st.MarkPlayed(ctx, "", book, true, nil); err != nil {
					t.Fatal(err)
				}
			} else if _, err := st.SetPlayed(ctx, "", book, true, true, nil, nil); err != nil {
				t.Fatal(err)
			}
			seq, _ := st.LatestChangeSeq(ctx)
			putBook(t, st, lib.ID, part(tc.arrives))
			if ps, err := st.PlayStateFor(ctx, "", book); err != nil || ps.Finished {
				t.Fatalf("book state = %+v (err %v), want it unfinished", ps, err)
			}
			if got := updatesSince(t, st, seq, "play_state"); got[book] != 1 {
				t.Errorf("play state deltas = %v, want one for the book %s", got, book)
			}
		})
	}
}

// ripTrackPIDs lists the tracks a file's windows back, in window order.
func ripTrackPIDs(t *testing.T, st *Store, path string) []model.PID {
	t.Helper()
	rows, err := st.rdb().QueryContext(context.Background(), `SELECT pi.pid FROM playable_item pi
		JOIN item_file f ON f.item_id = pi.id JOIN file fl ON fl.id = f.file_id
		WHERE fl.path = CAST(? AS BLOB) AND f.start_frames IS NOT NULL ORDER BY f.start_frames`, path)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []model.PID
	for rows.Next() {
		var pid model.PID
		if err := rows.Scan(&pid); err != nil {
			t.Fatal(err)
		}
		out = append(out, pid)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestARipMadeFromAHeardFileAnnouncesItsTracks: a whole file read again with its sheet
// carries what was heard onto its tracks, a finish onto every track and a place or a
// bookmark onto the track that holds it, and says so for each track it changed, the
// opening track under the whole file's pid.
func TestARipMadeFromAHeardFileAnnouncesItsTracks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const path = "/lib/cue/image.flac"
	for _, tc := range []struct {
		name     string
		finished bool
		// announced are the windows whose tracks the conversion gave play state.
		announced []int
	}{
		{name: "heard to its end", finished: true, announced: []int{0, 1, 2}},
		{name: "heard in part", announced: []int{0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			whole := putTrack(t, st, lib.ID, trackSpec{path: path, essence: "cie", content: "cic", title: "Image", artist: "A", album: "Rip", durationMS: 3000}).ItemPID
			var mark model.PID
			if tc.finished {
				if err := st.MarkPlayed(ctx, "", whole, true, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				// Half a second into the second track, and a bookmark in the third.
				if err := st.SetProgress(ctx, "", whole, 1500, nil); err != nil {
					t.Fatal(err)
				}
				var err error
				if mark, err = st.AddBookmark(ctx, "", whole, 2200, ""); err != nil {
					t.Fatal(err)
				}
			}
			seq, _ := st.LatestChangeSeq(ctx)
			if _, err := st.PutScannedVirtualTracks(ctx, vtrackSpecInput(lib.ID, path, "cie", "cic", 3000, [][2]int64{{0, 75}, {75, 150}, {150, 0}})); err != nil {
				t.Fatal(err)
			}
			tracks := ripTrackPIDs(t, st, path)
			if len(tracks) != 3 || tracks[0] != whole {
				t.Fatalf("rip tracks = %v, want three opening with %s", tracks, whole)
			}
			if ps, err := st.PlayStateFor(ctx, "", tracks[1]); err != nil || ps.Finished != tc.finished || (!tc.finished && ps.PositionMS != 500) {
				t.Errorf("second track state = %+v (err %v), want finished %v, or at 500", ps, err, tc.finished)
			}
			got := updatesSince(t, st, seq, "play_state")
			for _, i := range tc.announced {
				if got[tracks[i]] == 0 {
					t.Errorf("play state deltas = %v, want one for track %d, %s", got, i+1, tracks[i])
				}
			}
			if mark != "" {
				if got := updatesSince(t, st, seq, "bookmark"); got[mark] != 1 {
					t.Errorf("bookmark deltas = %v, want one for %s", got, mark)
				}
			}
		})
	}
}

// TestAFileReadWholeAgainAnnouncesThePidItKeeps: a rip's opening track heard, its file then
// read whole, leaves its play state on the item that takes its pid, and says so under that
// pid.
func TestAFileReadWholeAgainAnnouncesThePidItKeeps(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	const path = "/lib/cw/image.flac"
	if _, err := st.PutScannedVirtualTracks(ctx, vtrackSpecInput(lib.ID, path, "cwe", "cwc", 3000, [][2]int64{{0, 75}, {75, 150}, {150, 0}})); err != nil {
		t.Fatal(err)
	}
	opener := ripTrackPIDs(t, st, path)[0]
	if err := st.MarkPlayed(ctx, "", opener, true, nil); err != nil {
		t.Fatal(err)
	}
	seq, _ := st.LatestChangeSeq(ctx)
	if res := putTrack(t, st, lib.ID, trackSpec{path: path, essence: "cwe", content: "cwc", title: "Image", artist: "A", album: "Rip", durationMS: 3000}); res.ItemPID != opener {
		t.Fatalf("whole item = %s, want the opening track's pid %s", res.ItemPID, opener)
	}
	// The track was a window of the file, so the whole is heard in part, up to the window's
	// last moment.
	if ps, err := st.PlayStateFor(ctx, "", opener); err != nil || ps.Finished || ps.PositionMS != 999 {
		t.Errorf("whole state = %+v (err %v), want unfinished at 999", ps, err)
	}
	if got := updatesSince(t, st, seq, "play_state"); got[opener] == 0 {
		t.Errorf("play state deltas = %v, want one for %s", got, opener)
	}
}

// TestAPartLeavingAnnouncesThePlacesItMoves: a part leaving a book for a track of its own
// takes the places inside it along and moves later ones back, and says so for the book
// and for the track.
func TestAPartLeavingAnnouncesThePlacesItMoves(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	var book model.PID
	for i, n := range []string{"01", "02", "03"} {
		book = putBook(t, st, lib.ID, bookSpec{path: "/lib/lv/" + n + ".mp3", essence: "lve" + n, content: "lvc" + n,
			title: "Leaving", author: "A", position: i + 1, durationMS: 1000}).ItemPID
	}
	bob, err := st.CreateUser(ctx, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetProgress(ctx, "", book, 1500, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.SetProgress(ctx, bob.PID, book, 2500, nil); err != nil {
		t.Fatal(err)
	}
	for _, pos := range []int64{1200, 2100} {
		if _, err := st.AddBookmark(ctx, "", book, pos, ""); err != nil {
			t.Fatal(err)
		}
	}
	marks := bookmarkPIDs(t, st, book)
	seq, _ := st.LatestChangeSeq(ctx)
	track := putTrack(t, st, lib.ID, trackSpec{path: "/lib/lv/02.mp3", essence: "lve02", content: "lvc02",
		title: "Chapter 02", durationMS: 1000}).ItemPID
	// The book is announced for the place that left it and again for the place moved back.
	if got := updatesSince(t, st, seq, "play_state"); got[book] == 0 || got[track] != 1 {
		t.Errorf("play state deltas = %v, want the book %s and the track %s announced", got, book, track)
	}
	if got := updatesSince(t, st, seq, "bookmark"); got[marks[1200]] != 1 || got[marks[2100]] != 1 {
		t.Errorf("bookmark deltas = %v, want one for each moved mark", got)
	}
}

// TestAFoldAnnouncesThePlacesItBrings: a track whose file becomes a book's part folds
// into the book, bringing its resume position and bookmark, and says so for the book.
func TestAFoldAnnouncesThePlacesItBrings(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	track := putTrack(t, st, lib.ID, trackSpec{path: "/lib/fo/02.mp3", essence: "foe2", content: "foc2",
		title: "Chapter 02", artist: "A", album: "T", durationMS: 1000}).ItemPID
	if err := st.SetProgress(ctx, "", track, 400, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddBookmark(ctx, "", track, 600, ""); err != nil {
		t.Fatal(err)
	}
	mark := bookmarkPIDs(t, st, track)[600]
	book := putBook(t, st, lib.ID, bookSpec{path: "/lib/fo/01.mp3", essence: "foe1", content: "foc1",
		title: "T", author: "A", position: 1, durationMS: 1000}).ItemPID
	seq, _ := st.LatestChangeSeq(ctx)
	putBook(t, st, lib.ID, bookSpec{path: "/lib/fo/02.mp3", essence: "foe2", content: "foc2",
		title: "T", author: "A", position: 2, durationMS: 1000})
	if got := updatesSince(t, st, seq, "play_state"); got[book] != 1 {
		t.Errorf("play state deltas = %v, want one for the book %s", got, book)
	}
	if got := updatesSince(t, st, seq, "bookmark"); got[mark] != 1 {
		t.Errorf("bookmark deltas = %v, want one for %s", got, mark)
	}
}

// TestAnEntityMergeAnnouncesTheStarsItMoves: merging a starred artist into another moves
// the star onto the survivor, and says so under the survivor's per-user delta.
func TestAnEntityMergeAnnouncesTheStarsItMoves(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/m/1.flac", essence: "me1", content: "mc1", title: "One", artist: "Beatles", album: "A1"})
	putTrack(t, st, lib.ID, trackSpec{path: "/lib/m/2.flac", essence: "me2", content: "mc2", title: "Two", artist: "The Beatles", album: "A2"})
	survivor, loser := entityPID(t, st, "artist", "The Beatles"), entityPID(t, st, "artist", "Beatles")
	if _, err := st.SetEntityStar(ctx, "", model.MergeArtist, loser, true, nil); err != nil {
		t.Fatal(err)
	}
	seq, _ := st.LatestChangeSeq(ctx)
	if _, err := st.MergeEntity(ctx, model.MergeArtist, survivor, loser); err != nil {
		t.Fatal(err)
	}
	if got := updatesSince(t, st, seq, "entity_play_state"); got[survivor] != 1 {
		t.Errorf("entity play state deltas = %v, want one for the survivor %s", got, survivor)
	}
}
