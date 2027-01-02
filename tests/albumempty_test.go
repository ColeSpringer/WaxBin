package tests

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
)

// planOne plans one track handed over and returns where it would land and what the plan says of it.
func planOne(t *testing.T, ctx context.Context, lib *waxbin.Library, f waxbin.AcquiredFile) (string, waxbin.AcquiredFileResult) {
	t.Helper()
	res, err := lib.ImportAcquiredUnit(ctx, []waxbin.AcquiredFile{f}, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil || res.Plan.Importable() != 1 {
		t.Fatalf("plan = %+v (err %v), want the file importable", res, err)
	}
	return res.Plan.Actions[0].Dst, res.Files[0]
}

// TestAnAlbumWithNoSongLaysNothingOut: the one song of a release was deleted, and a better rip of it
// comes in that gives the year the first did not. The plan names the album the library still holds,
// which the song lands on, and lays the file out by what it says itself, since an album with no song
// has no folder to match.
func TestAnAlbumWithNoSongLaysNothingOut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	song := func(year int, seed byte) waxbin.AcquiredFile {
		return stageSpec(t, "39.mp3", testaudio.MP3Spec{Title: "'39", Artist: "Queen", AlbumArtist: "Queen", Album: "A Night at the Opera", Track: 5, Year: year,
			TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: operaID}}, Audio: testaudio.AudioWithSeed(seed)})
	}
	_, first := importOne(t, ctx, lib, song(0, 1))
	album := onlyAlbumPID(t, ctx, lib)
	trashOne(t, ctx, lib, first.ItemPID, model.DeletePermanent)
	planned, out := importOne(t, ctx, lib, song(1975, 2))
	if want := filepath.Join(root, "Queen", "A Night at the Opera (1975)", "05 - '39.mp3"); out.Path != want {
		t.Errorf("landed at %s, want %s", out.Path, want)
	}
	if planned.AlbumPID != album || planned.AlbumTitle != "" || planned.AlbumArtist != "" || planned.AlbumYear != 0 {
		t.Errorf("plan = %+v, want album %s and nothing of how it is filed", planned, album)
	}
	if v, err := lib.Get(ctx, out.ItemPID); err != nil || v.AlbumPID != album {
		t.Errorf("the song is on %s (err %v), want %s", v.AlbumPID, err, album)
	}
	if moves := organizeMoves(t, ctx, lib); len(moves) != 0 {
		t.Errorf("an organize would move %v, want the file in its place", moves)
	}
	verifyClean(t, ctx, lib)
}

// TestADownloadTakenBackIsPlacedByItsMatchAgain: a video is approved to a release and its host has
// written the album's title so far, so the album is filed under the channel. Taken back and approved
// again it lands where the match says, as it did the first time, and not under the channel, whose
// name the album has of the song that left it.
func TestADownloadTakenBackIsPlacedByItsMatchAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	f := stageSpec(t, "video.mp3", testaudio.MP3Spec{Title: "Queen - '39 (Official Video)", Artist: "Queen Official", Year: 2011, Audio: testaudio.AudioWithSeed(1)})
	f.Place = &waxbin.AcquiredPlace{Artists: []string{"Queen"}, AlbumArtists: []string{"Queen"}, Album: "A Night at the Opera", Title: "'39", TrackNo: 5, Year: 1975, ReleaseID: operaID}
	want := filepath.Join(root, "Queen", "A Night at the Opera (1975)", "05 - '39.mp3")
	_, out := importOne(t, ctx, lib, f)
	if out.Path != want {
		t.Fatalf("landed at %s, want %s", out.Path, want)
	}
	if err := lib.EditFields(ctx, out.ItemPID, map[string]string{"album": "A Night at the Opera"}, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
		t.Fatal(err)
	}
	album := onlyAlbumPID(t, ctx, lib)
	setAlbumID(t, ctx, lib, album, operaID, false)
	if got := takeBackOne(t, ctx, lib, out); got.Code != "" {
		t.Fatalf("taken back = %+v", got)
	}
	dst, planned := planOne(t, ctx, lib, f)
	if dst != want || planned.AlbumPID != album || planned.AlbumArtist != "" {
		t.Errorf("planned at %s as %+v, want %s on album %s", dst, planned, want, album)
	}
}

// TestACompilationImportedSongBySongKeepsToTheAlbumThatStands: the songs of a compilation with the flag
// and no album artist come in one at a time, and the first is deleted again. The third is planned
// onto the album the second is on, a compilation from then on, and not onto the one left with no
// song.
func TestACompilationImportedSongBySongKeepsToTheAlbumThatStands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	song := func(artist string, n int) waxbin.AcquiredFile {
		return stageSpec(t, "s.mp3", testaudio.MP3Spec{Title: "Song by " + artist, Artist: artist, Album: "Now 1", Track: n, Compilation: true, Audio: testaudio.AudioWithSeed(byte(n))})
	}
	albumOf := func(item model.PID) model.PID {
		t.Helper()
		v, err := lib.Get(ctx, item)
		if err != nil {
			t.Fatal(err)
		}
		return v.AlbumPID
	}
	_, queen := importOne(t, ctx, lib, song("Queen", 1))
	emptied := albumOf(queen.ItemPID)
	trashOne(t, ctx, lib, queen.ItemPID, model.DeletePermanent)
	_, abba := importOne(t, ctx, lib, song("Abba", 2))
	stands := albumOf(abba.ItemPID)
	if stands == emptied {
		t.Fatalf("both songs were put on %s, want the second on an album of its own", stands)
	}
	planned, cher := importOne(t, ctx, lib, song("Cher", 3))
	if planned.AlbumPID != stands || planned.AlbumTitle != "Now 1" || planned.AlbumArtist != identity.VariousArtists {
		t.Errorf("plan = %+v, want album %s, Now 1 by Various Artists", planned, stands)
	}
	if want := filepath.Join(root, "Various Artists", "Now 1", "03 - Song by Cher.mp3"); cher.Path != want {
		t.Errorf("landed at %s, want %s", cher.Path, want)
	}
	if a, b := albumOf(abba.ItemPID), albumOf(cher.ItemPID); a != stands || b != stands {
		t.Errorf("the songs are on %s and %s, want both on %s", a, b, stands)
	}
	verifyClean(t, ctx, lib)
}
