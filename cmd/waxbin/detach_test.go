package main

import (
	"context"
	"fmt"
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

// TestDetachDurabilityWarning: the caveat follows whether the member's files still owe a
// strip once the call is done (DetachReport.StripsOwed), not whether --write-back was asked
// for: a file naming no id of what the member left owes nothing, and a strip that failed
// leaves its file owing it.
func TestDetachDurabilityWarning(t *testing.T) {
	t.Parallel()
	owed, none := &model.DetachReport{StripsOwed: 1}, &model.DetachReport{}
	for _, tc := range []struct {
		name      string
		writeBack bool
		rep       *model.DetachReport
		want      string
	}{
		{"no write-back", false, owed, "detach it again with --write-back"},
		{"no write-back, nothing owed", false, none, ""},
		{"clean strip", true, none, ""},
		{"failed strip", true, owed, "retag, move, or content change"},
		{"no report", false, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := detachDurabilityWarning(tc.writeBack, tc.rep)
			if tc.want == "" {
				if got != "" {
					t.Fatalf("warning = %q, want none", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("warning = %q, want it to mention %q", got, tc.want)
			}
			// A detach that only finished a strip detached nothing, so a failed strip
			// cannot be said to revert one.
			if strings.Contains(got, "detach reverts") {
				t.Fatalf("warning = %q, want no claim that the call's own detach reverts", got)
			}
		})
	}
}

// TestDetachAgainSaysItStripped: a second detach with --write-back after a catalog-only
// one has no album to leave, and says it stripped what the file still named rather than
// naming an empty album; its --json leaves the album out.
func TestDetachAgainSaysItStripped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	titles := []string{"One", "Two", "Three"}
	for i, title := range titles {
		writeAsset(t, filepath.Join(root, "All", title+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: title, Artist: "Alpha", AlbumArtist: "Alpha", Album: "All", Track: i + 1,
			Audio: testaudio.AudioWithSeed(byte(61 + i)),
			TXXX:  []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: "61616161-6161-6161-6161-616161616161"}},
		}))
	}
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db,
		Roots: []config.Root{{Path: root, Mode: model.ModeInPlace, Profile: "waxbin-native"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 3 {
		t.Fatalf("items = %d (err %v), want 3", len(items), err)
	}
	pids := map[string]string{}
	for _, it := range items {
		pids[it.Title] = string(it.PID)
	}
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	for _, title := range titles[:2] {
		if _, err := runLibraryCmd(t, db, false, "detach", pids[title]); err != nil {
			t.Fatalf("detach %s: %v", title, err)
		}
	}
	text, err := runLibraryCmd(t, db, false, "detach", pids["One"], "--write-back")
	if err != nil {
		t.Fatalf("detach again: %v", err)
	}
	if !strings.Contains(text, "stripped what") {
		t.Errorf("detach again printed %q, want the strip named", text)
	}
	js, err := runLibraryCmd(t, db, true, "detach", pids["Two"], "--write-back")
	if err != nil {
		t.Fatalf("detach again with --json: %v", err)
	}
	if strings.Contains(js, "oldAlbumPid") || !strings.Contains(js, "newAlbumPid") {
		t.Errorf("detach --json printed %s, want the album it sits on and no album left", js)
	}
}

// TestARefusedDetachIsHinted: each refusal of a detach arrives with its reason, and one a
// command answers is followed by that command with the pids it takes, whether the command
// held the catalog itself or a server answered it, whose word carries the reason and message
// alone.
func TestARefusedDetachIsHinted(t *testing.T) {
	t.Parallel()
	const groupID, laterID = "72727272-7272-4272-8272-727272727272", "73737373-7373-4373-8373-737373737373"
	id := func(desc, value string) []testaudio.TXXXFrame {
		return []testaudio.TXXXFrame{{Desc: desc, Value: value}}
	}
	for _, served := range []bool{false, true} {
		t.Run(fmt.Sprintf("served=%v", served), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			for i, f := range []struct {
				path, title, album string
				ids                []testaudio.TXXXFrame
			}{
				{"book.m4b", "Book", "", nil},
				{"loose.mp3", "Loose", "", nil},
				{"Plain/1.mp3", "Plain", "Plain", nil},
				{"Edited/1.mp3", "Edited", "Edited", nil},
				{"Kept/1.mp3", "Kept", "Kept", nil},
				{"Merged/1.mp3", "Merged", "Merged", nil},
				{"Shared/1.mp3", "Shared", "Shared", nil},
				{"Shared/2.mp3", "Shared Two", "Shared", nil},
				{"Edited/2.mp3", "Edited Two", "Edited", nil},
				{"Pair/1.mp3", "Pair", "Pair", id("MusicBrainz Album Id", "74747474-7474-4474-8474-747474747474")},
				{"Pair/2.mp3", "Pair Two", "Pair", id("MusicBrainz Album Id", "74747474-7474-4474-8474-747474747474")},
			} {
				writeTestFile(t, filepath.Join(root, filepath.FromSlash(f.path)), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
					Title: f.title, Artist: "Alpha", AlbumArtist: "Alpha", Album: f.album, Track: 1, Audio: testaudio.AudioWithSeed(byte(20 + i)), TXXX: f.ids}))
			}
			lib := openCLILib(t, ctx, db, root, false)
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
				t.Fatal(err)
			}
			items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
			if err != nil || len(items) != 11 {
				t.Fatalf("items = %d (err %v), want 11", len(items), err)
			}
			by := map[string]*model.ItemView{}
			for _, it := range items {
				by[it.Title] = it
			}
			if err := lib.Close(); err != nil {
				t.Fatal(err)
			}
			if served {
				serveCatalog(t, waxbin.Options{DBPath: db})
			}
			run := func(args ...string) {
				t.Helper()
				if _, err := runLibraryCmd(t, db, false, args...); err != nil {
					t.Fatalf("%v: %v", args, err)
				}
			}
			album := func(title string) string { return string(by[title].AlbumPID) }
			run("entity", "edit", "album", album("Edited"), "--set", "mbid="+laterID)
			run("merge", "album", album("Kept"), album("Merged"))
			run("entity", "edit", "album", album("Kept"), "--set", "mbid=75757575-7575-4575-8575-757575757575")
			run("entity", "edit", "release_group", string(by["Shared"].ReleaseGroupPID), "--set", "mbid="+groupID, "--write-back")
			run("detach", string(by["Pair"].PID))

			for _, c := range []struct {
				title  string
				reason waxerr.Reason
				want   string // the command hinted, "" for none
			}{
				{"Book", model.ReasonDetachNotTrack, ""},
				{"Loose", model.ReasonDetachNoAlbum, ""},
				{"Plain", model.ReasonDetachNoID, ""},
				{"Edited", model.ReasonDetachOwnTags, "`waxbin entity edit album " + album("Edited") + " --set mbid=`"},
				{"Merged", model.ReasonDetachFolded, "`waxbin entity unfold album <key> --re-resolve`"},
				{"Shared", model.ReasonDetachOwnTags, ""}, // clearing its group's id would take it off every album there
				{"Pair", model.ReasonDetachStripOwed, "`waxbin detach " + string(by["Pair"].PID) + " --write-back`"},
			} {
				_, err := runLibraryCmd(t, db, false, "detach", string(by[c.title].PID))
				if !waxerr.Is(err, waxerr.CodeInvalid) || waxerr.ReasonOf(err) != c.reason {
					t.Errorf("detach %s = %v (reason %q), want CodeInvalid for %q", c.title, err, waxerr.ReasonOf(err), c.reason)
					continue
				}
				if got := hintFor(err); (c.want == "") != (got == "") || !strings.Contains(got, c.want) || strings.Contains(err.Error(), "waxbin entity") {
					t.Errorf("detach %s = %v, hinted %q, want %s", c.title, err, got, c.want)
				} else if got != "" {
					accepted(t, got)
				}
			}
		})
	}
}

// TestDetachOfAnOnlyTrackSaysItsAlbumWentAlong: the album is the same one after, and off its release.
func TestDetachOfAnOnlyTrackSaysItsAlbumWentAlong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	writeTestFile(t, filepath.Join(root, "Single", "1.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Single", Artist: "Alpha", AlbumArtist: "Alpha",
		Album: "Single", Track: 1, Audio: testaudio.AudioWithSeed(31), TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: "71717171-7171-4171-8171-717171717171"}}}))
	lib := openCLILib(t, ctx, db, root, false)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %d (err %v), want 1", len(items), err)
	}
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	text, err := runLibraryCmd(t, db, false, "detach", string(items[0].PID), "--write-back")
	if err != nil {
		t.Fatal(err)
	}
	if want := "detached " + string(items[0].PID) + ", and it is on album " + string(items[0].AlbumPID) + " still"; !strings.Contains(text, want) {
		t.Errorf("detach printed %q, want %q in it", text, want)
	}
}
