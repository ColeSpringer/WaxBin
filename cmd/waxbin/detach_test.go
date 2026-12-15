package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// TestDetachDurabilityWarning: the caveat tracks whether the file's tags actually lost
// the release ids, not whether --write-back was asked for. A strip that reported
// failures is surfaced as a warning and returns a nil error, which is exactly the case
// where the linkage comes back and the user has to hear about it.
func TestDetachDurabilityWarning(t *testing.T) {
	t.Parallel()
	stripFailed := &waxbin.WriteBackError{
		ItemPID: "i1",
		Failures: []waxbin.WriteBackFailure{{
			Path:   "/lib/one/01.flac",
			Reason: "on-disk tag write-back is unavailable for a file shared by multiple items",
		}},
	}
	for _, tc := range []struct {
		name      string
		writeBack bool
		err       error
		want      string
	}{
		{"no write-back", false, nil, "detach it again with --write-back"},
		{"clean strip", true, nil, ""},
		{"failed strip", true, error(stripFailed), "retag, move, or content change"},
		{"failed strip wrapped", true, errors.Join(errors.New("ctx"), stripFailed), "retag, move, or content change"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := detachDurabilityWarning(tc.writeBack, tc.err)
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
			if tc.err != nil && strings.Contains(got, "detach reverts") {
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
	if !strings.Contains(text, "stripped the release ids") {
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
