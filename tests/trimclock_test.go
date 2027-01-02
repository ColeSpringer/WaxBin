package tests

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

func resumeOf(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID) int64 {
	t.Helper()
	st, err := lib.Playback().State(ctx, "", pid)
	if err != nil {
		t.Fatal(err)
	}
	return st.PositionMS
}

// TestATrimmedTrackMadeABookAnnouncesItsPlaces: a book plays its whole file, so what was said of the
// track's places does not hold any more.
func TestATrimmedTrackMadeABookAnnouncesItsPlaces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	trim(t, ctx, s.lib, s.pid, 2000, 0)
	if err := s.lib.Playback().Checkpoint(ctx, "", s.pid, 5000, nil); err != nil {
		t.Fatal(err)
	}
	mark, err := s.lib.Playback().AddBookmark(ctx, "", s.pid, 5000, "here")
	if err != nil {
		t.Fatal(err)
	}
	seq, _ := s.lib.LatestChangeSeq(ctx)
	if _, err := s.lib.SetItemKind(ctx, []model.PID{s.pid}, model.KindBook, waxbin.KindOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := resumeOf(t, ctx, s.lib, s.pid); got != 7000 {
		t.Errorf("place = %d, want 7000 of the whole file", got)
	}
	if got := changesSince(t, ctx, s.lib, seq); got["play_state "+string(s.pid)] != 1 || got["bookmark "+string(mark)] != 1 {
		t.Errorf("changes = %v, want the play state and the bookmark", got)
	}
}

// TestAProvidersLinesMoveWithTheStart: lines matched by the length of the file are timed for it, and
// go by the trim at once. A locked set is asked for by no pass, and where the length of the trim finds
// nothing but the song by its name, the lines that were matched stay. Those found by name alone are
// of the song wherever the file has it, and stay as they are.
func TestAProvidersLinesMoveWithTheStart(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name          string
		byName, lock  bool
		after, passed int64
		asks          []int
	}{
		{"locked", false, true, 1000, 1000, []int{26}},
		{"matched, then found by name alone", false, false, 1000, 1000, []int{26, 22}},
		{"found by name alone", true, false, 5000, 5000, []int{26, 22}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3FromSpec(songSpec()))
			lib, asked := openWithLyrics(t, ctx, db, root, func(req enrich.Request) *model.Lyrics {
				return &model.Lyrics{Synced: []model.SyncedLine{{TimeMS: 5000, Text: "word"}}, ByName: c.byName || req.DurationSec != songMS/1000}
			})
			scanLib(t, ctx, lib)
			pid := itemPIDByTitle(t, ctx, lib, "Song")
			enrichLib(t, ctx, lib)
			if c.lock {
				if err := lib.Lock(ctx, pid, waxbin.LockOptions{}, "lyrics"); err != nil {
					t.Fatal(err)
				}
			}
			at := func(when string, ms int64) {
				t.Helper()
				if got := syncedLines(t, ctx, lib, pid); len(got) != 1 || got[0].TimeMS != ms {
					t.Errorf("%s: lines = %+v, want the word at %d", when, got, ms)
				}
			}
			trim(t, ctx, lib, pid, 4000, 0)
			at("trimmed", c.after)
			enrichLib(t, ctx, lib)
			enrichLib(t, ctx, lib)
			at("after two passes", c.passed)
			if !reflect.DeepEqual(*asked, c.asks) {
				t.Errorf("asked by %v, want %v", *asked, c.asks)
			}
			trim(t, ctx, lib, pid, 0, 0)
			at("the trim off", 5000)
		})
	}
}

// TestLyricsByTheWholeFile: what an .lrc beside the file has to say holds the lines a trim leaves out,
// and set back it changes nothing. Lines found by name are as they are heard now.
func TestLyricsByTheWholeFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	whole := []model.SyncedLine{{TimeMS: 1000, Text: "talk"}, {TimeMS: 5000, Text: "one"}, {TimeMS: 24000, Text: "credits"}}
	if err := s.lib.SetLyrics(ctx, s.pid, &model.Lyrics{Synced: whole}, model.LockWrite{}, model.ForceNone); err != nil {
		t.Fatal(err)
	}
	trim(t, ctx, s.lib, s.pid, 4000, 20000)
	ly, err := s.lib.FileLyrics(ctx, s.pid)
	if err != nil || !ly.OfFile || !reflect.DeepEqual(ly.Synced, whole) {
		t.Fatalf("lines of the file = %+v (err %v), want %+v", ly, err, whole)
	}
	if err := s.lib.SetLyrics(ctx, s.pid, ly, model.LockWrite{}, model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if got, want := syncedLines(t, ctx, s.lib, s.pid), []model.SyncedLine{{TimeMS: 0, Text: "talk"}, {TimeMS: 1000, Text: "one"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("lines of the trim = %+v, want %+v", got, want)
	}
	trim(t, ctx, s.lib, s.pid, 0, 0)
	if got := syncedLines(t, ctx, s.lib, s.pid); !reflect.DeepEqual(got, whole) {
		t.Errorf("lines with the trim off = %+v, want %+v", got, whole)
	}

	trim(t, ctx, s.lib, s.pid, 4000, 0)
	byName := &model.Lyrics{Source: model.SourceEnrichment, Provider: "words", ByName: true, Synced: []model.SyncedLine{{TimeMS: 1000, Text: "one"}}}
	if err := s.lib.SetLyrics(ctx, s.pid, byName, model.LockWrite{}, model.ForceNone); err != nil {
		t.Fatal(err)
	}
	if ly, err := s.lib.FileLyrics(ctx, s.pid); err != nil || len(ly.Synced) != 1 || ly.Synced[0].TimeMS != 5000 || ly.ByName {
		t.Errorf("lines found by name, by the file = %+v (err %v), want the one at 5000", ly, err)
	}
}

// TestLyricsATrimLeavesNoneOf: a song whose every timed line comes after its end has no lyrics.
func TestLyricsATrimLeavesNoneOf(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	set := func(ly *model.Lyrics) {
		t.Helper()
		if err := s.lib.SetLyrics(ctx, s.pid, ly, model.LockWrite{}, model.ForceNone); err != nil {
			t.Fatal(err)
		}
	}
	late := []model.SyncedLine{{TimeMS: 15000, Text: "hidden track"}}
	set(&model.Lyrics{Synced: late})
	trim(t, ctx, s.lib, s.pid, 0, 10000)
	if ly, err := s.lib.Lyrics(ctx, s.pid); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("lyrics = %+v (err %v), want CodeNotFound", ly, err)
	}
	set(&model.Lyrics{Synced: late, Unsynced: "hidden track"})
	if ly, err := s.lib.Lyrics(ctx, s.pid); err != nil || len(ly.Synced) != 0 || ly.Unsynced != "hidden track" {
		t.Errorf("lyrics = %+v (err %v), want the untimed words", ly, err)
	}
}

// TestATakeBackLeavesATrimFromBefore: the same download approved again by mistake, after the song was
// trimmed and deleted, takes only what was done since along as it goes back.
func TestATakeBackLeavesATrimFromBefore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	_, first := importOne(t, ctx, lib, stageSpec(t, "a.mp3", songSpec()))
	trim(t, ctx, lib, first.ItemPID, 2000, 20000)
	deleteFiles(t, lib, first.FilePID)
	_, again := importOne(t, ctx, lib, stageSpec(t, "a.mp3", songSpec()))
	if again.ItemPID != first.ItemPID {
		t.Fatalf("imported again as %s, want %s", again.ItemPID, first.ItemPID)
	}
	plays(t, ctx, lib, first.ItemPID, "imported again", true, 2000, 20000, 18000)
	takeBackOne(t, ctx, lib, again)
	entries, err := lib.Trash(ctx, false, 0)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash = %+v (err %v), want the first file", entries, err)
	}
	if err := lib.RestoreTrash(ctx, entries[0].PID); err != nil {
		t.Fatal(err)
	}
	plays(t, ctx, lib, first.ItemPID, "the first restored", true, 2000, 20000, 18000)
}

// nextTick is the time once the clock has moved, and so is past every stamp the store has made. On
// Windows the clock can stand still for 15.6ms, and the store counts on from it meanwhile.
func nextTick() int64 {
	was := time.Now().UnixNano()
	for {
		if now := time.Now().UnixNano(); now > was {
			return now
		}
		time.Sleep(time.Millisecond)
	}
}

// TestAPlaceRecordedBeforeATrim: a phone that was offline sends where it stopped after the song was
// trimmed, and again after the trim is taken off. Each place is of the clock the song had then.
func TestAPlaceRecordedBeforeATrim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	send := func(when string, ms, asOf, want int64) {
		t.Helper()
		if err := s.lib.Playback().Checkpoint(ctx, "", s.pid, ms, &asOf); err != nil {
			t.Fatal(err)
		}
		if got := resumeOf(t, ctx, s.lib, s.pid); got != want {
			t.Errorf("%s: place = %d, want %d", when, got, want)
		}
	}
	whole := time.Now().UnixNano()
	trim(t, ctx, s.lib, s.pid, 4000, 0)
	trimmed := nextTick()
	send("before the trim, sent after", 10000, whole, 6000)
	send("since the trim", 10000, trimmed, 10000)
	trim(t, ctx, s.lib, s.pid, 0, 0)
	send("while trimmed, sent after", 10000, trimmed, 14000)
	send("since it came off", 10000, nextTick(), 10000)
}

// TestATrashedTrackKeepsItsClock: the last place a player reports can come as the song is deleted,
// and is where it stopped once the song is back.
func TestATrashedTrackKeepsItsClock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newSong(t, ctx)
	trim(t, ctx, s.lib, s.pid, 2000, 20000)
	if err := s.lib.Playback().Checkpoint(ctx, "", s.pid, 5000, nil); err != nil {
		t.Fatal(err)
	}
	v, err := s.lib.Get(ctx, s.pid)
	if err != nil {
		t.Fatal(err)
	}
	deleteFiles(t, s.lib, v.FilePID)
	if got := resumeOf(t, ctx, s.lib, s.pid); got != 5000 {
		t.Errorf("place in the trash = %d, want 5000 as before", got)
	}
	if err := s.lib.Playback().Checkpoint(ctx, "", s.pid, 6000, nil); err != nil {
		t.Fatal(err)
	}
	entries, err := s.lib.Trash(ctx, false, 0)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash = %+v (err %v)", entries, err)
	}
	if err := s.lib.RestoreTrash(ctx, entries[0].PID); err != nil {
		t.Fatal(err)
	}
	if got := resumeOf(t, ctx, s.lib, s.pid); got != 6000 {
		t.Errorf("place once restored = %d, want 6000", got)
	}
}
