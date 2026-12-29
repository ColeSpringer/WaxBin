package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

func TestParseFileTime(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int64{"12.34": 12340, "0": 0, "90": 90000, "1:02.5": 62500, "72:00": 4320000,
		"1:02:03": 3723000, "0:00:02.000": 2000, "4.0007": 4001} {
		if got, err := parseFileTime(in); err != nil || got != want {
			t.Errorf("%q = %d (err %v), want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "-1", "1:60", "1:2:3:4", "1:", ":5", "abc", "1e3", "1m30s", "NaN", "99999999999999999999"} {
		if got, err := parseFileTime(in); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("%q = %d (err %v), want CodeInvalid", in, got, err)
		}
	}
	for ms, want := range map[int64]string{0: "0:00:00.000", 62500: "0:01:02.500", 3723004: "1:02:03.004"} {
		got := fileTimeLabel(ms)
		if back, err := parseFileTime(got); got != want || err != nil || back != ms {
			t.Errorf("%d reads %q and back %d (err %v), want %q", ms, got, back, err, want)
		}
	}
}

// TestTrimCommand: a trim typed as a time is what show prints and its --json carries, by the catalog
// itself and through a server, and --clear takes it off.
func TestTrimCommand(t *testing.T) {
	t.Parallel()
	for _, served := range []bool{false, true} {
		ctx := context.Background()
		root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
		writeAsset(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3WithAudio("Song", "Band", "Record", 1, testaudio.FramesAt(128, 1000, 1)))
		opts := waxbin.Options{DBPath: db, Roots: []config.Root{{Path: root, Mode: model.ModeInPlace, Profile: "waxbin-native"}}}
		var lib *waxbin.Library
		if served {
			lib = serveCatalog(t, opts)
		} else {
			var err error
			if lib, err = openSeeded(t, ctx, opts); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
			t.Fatal(err)
		}
		items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
		if err != nil || len(items) != 1 {
			t.Fatalf("items = %d (err %v), want 1", len(items), err)
		}
		pid := string(items[0].PID)
		if !served {
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
		}
		run := func(jsonOut bool, args ...string) string {
			t.Helper()
			text, err := runLibraryCmd(t, db, jsonOut, args...)
			if err != nil {
				t.Fatalf("served %v: %v: %v", served, args, err)
			}
			return text
		}
		if text := run(false, "trim", pid, "--start", "2", "--end", "0:12.34"); !strings.Contains(text, "0:00:02.000 to 0:00:12.340") {
			t.Errorf("trim printed %q", text)
		}
		if text := run(false, "show", pid); !strings.Contains(text, "duration(ms): 10340\n") || !strings.Contains(text, "0:00:02.000 to 0:00:12.340 of a file of 0:00:26.122\n") {
			t.Errorf("show printed %q, want the trim", text)
		}
		var env struct {
			Data struct {
				Item struct {
					Trimmed, Virtual                           bool
					StartMS, EndMS, DurationMS, FileDurationMS int64
				}
			}
		}
		if err := json.Unmarshal([]byte(run(true, "show", pid)), &env); err != nil {
			t.Fatal(err)
		}
		if it := env.Data.Item; !it.Trimmed || it.Virtual || it.StartMS != 2000 || it.EndMS != 12340 || it.DurationMS != 10340 || it.FileDurationMS != 26122 {
			t.Errorf("show --json = %+v, want the trim", it)
		}
		if text := run(false, "trim", pid, "--start", "2"); !strings.Contains(text, "0:00:02.000 to the end of its file") {
			t.Errorf("an open end printed %q", text)
		}
		if text := run(false, "show", pid); !strings.Contains(text, "trim:         0:00:02.000 to 0:00:26.122, the end of its file\n") {
			t.Errorf("show of an open end printed %q", text)
		}
		if _, err := runLibraryCmd(t, db, false, "trim", pid, "--start", "30"); waxerr.ReasonOf(err) != model.ReasonTrimOutside || !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("served %v: a start past the file = %v (reason %q), want it refused with its reason", served, err, waxerr.ReasonOf(err))
		}
		// An unset shell variable reads as "", and leaves the trim there is alone.
		for _, args := range [][]string{{"trim", pid}, {"trim", pid, "--clear", "--start", "2"}, {"trim", pid, "--clear=false"},
			{"trim", pid, "--start", ""}, {"trim", pid, "--start", "3", "--end", ""}} {
			if _, err := runLibraryCmd(t, db, false, args...); err == nil {
				t.Errorf("%v was accepted", args)
			}
		}
		if text := run(false, "show", pid); !strings.Contains(text, "trim:         0:00:02.000 to") {
			t.Errorf("show after refused trims printed %q, want the trim there was", text)
		}
		// The answer is what was stored.
		if text := run(true, "trim", pid, "--start", "2", "--end", "26.122"); !strings.Contains(text, `"startMs": 2000`) || !strings.Contains(text, `"endMs": 0`) {
			t.Errorf("trim to the file's length answered %s, want the end of the file, 0", text)
		}
		if text := run(false, "trim", pid, "--clear"); !strings.Contains(text, "plays its whole file") {
			t.Errorf("trim --clear printed %q", text)
		}
		if text := run(false, "show", pid); strings.Contains(text, "trim:") || !strings.Contains(text, "duration(ms): 26122\n") {
			t.Errorf("show printed %q, want the whole file", text)
		}
	}
}

// TestLyricsOfATrimmedTrack: an .lrc from beside the file is of the whole file, which --file-times says
// of what is set and of what is printed. Without it the times are of what the track plays.
func TestLyricsOfATrimmedTrack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	writeAsset(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3WithAudio("Song", "Band", "Record", 1, testaudio.FramesAt(128, 1000, 1)))
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db, Roots: []config.Root{{Path: root, Mode: model.ModeInPlace, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %d (err %v), want 1", len(items), err)
	}
	pid := string(items[0].PID)
	if err := lib.SetTrim(ctx, items[0].PID, 4000, 0); err != nil {
		t.Fatal(err)
	}
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	lrc := filepath.Join(t.TempDir(), "song.lrc")
	writeAsset(t, lrc, []byte("[00:01.000] talk\n[00:05.000] one\n"))
	run := func(args ...string) string {
		t.Helper()
		text, err := runLibraryCmd(t, db, false, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return strings.TrimSpace(text)
	}
	run("lyrics", "set", pid, "--file", lrc, "--file-times")
	if got := run("lyrics", pid); got != "[00:00.000] talk\n[00:01.000] one" {
		t.Errorf("lines of the trim = %q", got)
	}
	if got := run("lyrics", pid, "--file-times"); got != "[00:01.000] talk\n[00:05.000] one" {
		t.Errorf("lines of the file = %q, want the .lrc", got)
	}
	run("lyrics", "set", pid, "--file", lrc, "--force")
	if got := run("lyrics", pid); got != "[00:01.000] talk\n[00:05.000] one" {
		t.Errorf("lines set by the trim = %q, want them as given", got)
	}
}
