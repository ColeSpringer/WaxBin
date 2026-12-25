package scan

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
)

// joinedBook is a book as concatenating its chapters' files leaves it, one chapter of each
// length in seconds, tagged with the title beside it.
func joinedBook(t *testing.T, track int, chapters ...model.Chapter) []byte {
	t.Helper()
	const rate = 44100
	var out []byte
	for i, c := range chapters {
		secs := float64(c.EndMS-c.StartMS) / 1000
		out = append(out, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: c.Title, AlbumArtist: "Herman Melville", Album: "Moby Dick",
			Genre: "Audiobook", Track: track + i, Audio: testaudio.EncodeAs(t, "mp3", "", rate,
				testaudio.RichSignal(rate, secs, testaudio.MusicalPartials, int64(track+i)))})...)
	}
	return out
}

// TestJoinedChaptersNavigateABook: a book whose files are chapters concatenated is
// navigated by those chapters under their own titles, part by part. A forced rescan finds
// nothing to change, and a cue sheet beside a part names that part's chapters instead.
func TestJoinedChaptersNavigateABook(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	first := []model.Chapter{
		{Title: "Loomings", StartMS: 0, EndMS: 1000},
		{Title: "The Carpet-Bag", StartMS: 1000, EndMS: 3000},
		{Title: "The Spouter-Inn", StartMS: 3000, EndMS: 4000},
	}
	last := model.Chapter{Title: "Epilogue", StartMS: 4000, EndMS: 5000}
	writeMP3Raw(t, filepath.Join(root, "moby 1.mp3"), joinedBook(t, 1, first...))
	writeMP3Raw(t, filepath.Join(root, "moby 2.mp3"), joinedBook(t, 4, last))
	scanAll(t, sc, lib, false)
	pid := currentItemPID(t, st, "Moby Dick")
	assertChapters(t, st, pid, append(first, last))

	if r := scanAll(t, sc, lib, true); r.ItemsUpdated != 0 || r.Unchanged != 2 {
		t.Errorf("forced rescan = %+v, want both parts unchanged", r)
	}

	cue := "FILE \"moby 1.mp3\" MP3\n  TRACK 01 AUDIO\n    TITLE \"Chapters 1 and 2\"\n    INDEX 01 00:00:00\n" +
		"  TRACK 02 AUDIO\n    TITLE \"Chapter 3\"\n    INDEX 01 00:03:00\n"
	if err := os.WriteFile(filepath.Join(root, "moby 1.cue"), []byte(cue), 0o644); err != nil {
		t.Fatal(err)
	}
	scanAll(t, sc, lib, false)
	assertChapters(t, st, pid, []model.Chapter{
		{Title: "Chapters 1 and 2", StartMS: 0, EndMS: 3000}, {Title: "Chapter 3", StartMS: 3000, EndMS: 4000}, last})
}

// TestAJoinedTrackIsOneTrack: streams joined into a file that is no book leave it the one
// track it was, at the length of them all.
func TestAJoinedTrackIsOneTrack(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	copyFixture(t, "chained-2link.ogg", filepath.Join(root, "rip.ogg"))
	scanAll(t, sc, lib, false)
	tracks := itemsOfKind(t, st, model.KindTrack)
	if len(tracks) != 1 || len(itemsOfKind(t, st, model.KindBook)) != 0 {
		t.Fatalf("tracks = %+v, want the rip alone", tracks)
	}
	if files, err := st.ItemFiles(context.Background(), tracks[0].PID); err != nil || len(files) != 1 {
		t.Errorf("files = %+v (err %v), want one", files, err)
	}
	if ms := fileOfItem(t, st, "rip").DurationMS; ms < 1400 || ms > 1600 {
		t.Errorf("length = %d ms, want both links' 1.5 s", ms)
	}
}
