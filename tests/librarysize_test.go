package tests

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/podcast"
	"github.com/colespringer/waxbin/query"
)

// TestLibrarySizesCountEachFileOnce: a library's size is its files on disk, each once: every
// part of a book, a rip's one file whatever tracks it holds, and an alternate copy beside its
// primary, the episodes of the podcast library included. A sidecar is no file of the
// catalog's, a library with none is there with zeros, and a file gone from disk leaves the
// size as its item is marked missing.
func TestLibrarySizesCountEachFileOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	music, empty, podcasts := t.TempDir(), t.TempDir(), t.TempDir()
	song := func(path string, seed byte) string {
		writeFile(t, path, testaudio.BuildMP3WithAudio("Song", "Band", "Record", 1, testaudio.AudioWithSeed(seed)))
		return path
	}
	files := []string{
		filepath.Join(music, "Jane Austen", "Persuasion", "01.m4b"), filepath.Join(music, "Jane Austen", "Persuasion", "02.m4b"),
		writeCueRip(t, filepath.Join(music, "rip"), 7, "One", "Two"),
		song(filepath.Join(music, "Band", "Record", "1.mp3"), 61), song(filepath.Join(music, "Copies", "1.mp3"), 61),
	}
	librivoxPart(t, files[0], 1)
	librivoxPart(t, files[1], 2)
	lib, pids := openRoots(t, ctx, waxbin.Options{Podcasts: config.PodcastConfig{Dir: podcasts}}, music, empty)
	scanLib(t, ctx, lib)
	if items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), ""); err != nil || len(items) != 4 {
		t.Fatalf("items = %d (err %v), want the book, the rip's two tracks and the song", len(items), err)
	}

	show, err := lib.Podcasts().AddManual(ctx, "Show", podcast.ManualOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := lib.Podcasts().AddEpisode(ctx, show.PID, model.FeedEpisode{Title: "Episode", GUID: "g1"}, true)
	if err != nil {
		t.Fatal(err)
	}
	src := song(filepath.Join(t.TempDir(), "episode.mp3"), 62)
	if _, err := lib.Podcasts().ImportEpisodeFile(ctx, ep.EpisodePID, src, true); err != nil {
		t.Fatal(err)
	}
	pods, err := lib.PodcastLibrary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sizeOf := func(paths ...string) (n int64) {
		for _, p := range paths {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			n += info.Size()
		}
		return n
	}
	check := func(when string, files []string) {
		t.Helper()
		got, err := lib.LibrarySizes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := []model.LibrarySize{
			{LibraryPID: pids[0], Files: len(files), Bytes: sizeOf(files...)},
			{LibraryPID: pids[1]},
			{LibraryPID: pods.PID, Files: 1, Bytes: sizeOf(src)},
		}
		order := append(slices.Clone(pids), pods.PID)
		slices.SortFunc(got, func(a, b model.LibrarySize) int {
			return slices.Index(order, a.LibraryPID) - slices.Index(order, b.LibraryPID)
		})
		if !slices.Equal(got, want) {
			t.Errorf("%s: sizes = %+v, want %+v", when, got, want)
		}
	}
	check("scanned", files)
	if err := os.Remove(files[2]); err != nil {
		t.Fatal(err)
	}
	scanLib(t, ctx, lib)
	check("the rip deleted", slices.Delete(slices.Clone(files), 2, 3))
}
