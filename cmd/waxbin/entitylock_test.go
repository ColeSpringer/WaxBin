package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/query"
)

// TestLockCommandsSayWhoseTheLockIs: `lock`, `art lock` and `entity lock` record a person's lock, or
// the one --source names, and the three views name it apart from where the value came from.
// `entity unlock` takes it off and leaves the value.
func TestLockCommandsSayWhoseTheLockIs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
	writeAsset(t, filepath.Join(root, "one.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: 1, Audio: testaudio.AudioWithSeed(71)}))
	lib := openCLILib(t, ctx, db, root, false)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %d (err %v), want 1", len(items), err)
	}
	item, artist := string(items[0].PID), string(items[0].ArtistPID)
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	try := func(args ...string) (string, error) {
		cmd := newRootCmd(&globals{})
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(append([]string{"--db", db, "--root", root + ":managed:waxbin-native"}, args...))
		err := cmd.ExecuteContext(ctx)
		return stdout.String(), err
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := try(args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	says := func(out string, wants ...string) {
		t.Helper()
		for _, w := range wants {
			if !strings.Contains(strings.Join(strings.Fields(out), " "), w) {
				t.Errorf("printed %q, want %q in it", out, w)
			}
		}
	}
	says(run("lock", item, "title"), "title tag [locked by user]")
	says(run("lock", item, "title", "--source", "enrichment", "--provider", "musicbrainz"), "title tag [locked by enrichment (musicbrainz)]")
	if _, err := try("lock", item, "title", "--source", "enrichment"); err == nil || !strings.Contains(err.Error(), "--provider") {
		t.Errorf("a service with no name: err = %v, want --provider asked for", err)
	}
	if _, err := try("lock", item, "artist", "titel"); err == nil || strings.Contains(run("provenance", item), "artist") {
		t.Errorf("a field no item has: err = %v, want neither locked", err)
	}
	run("art", "lock", artist, "--type", "artist", "--source", "enrichment", "--provider", "caa")
	says(run("art", "roles", artist, "--type", "artist"), "front (no image) tag [locked by enrichment (caa)]")
	says(run("entity", "lock", "artist", artist, "sort", "mbid"), "locked sort, mbid on artist "+artist)
	says(run("entity", "show", "artist", artist), "FIELD SOURCE LOCKED BY VALUE", "sort tag user Alpha", "mbid tag user", "art tag enrichment (caa)")
	var shown struct {
		Data []struct{ Field, LockSource, LockProvider string }
	}
	if err := json.Unmarshal([]byte(run("--json", "entity", "show", "artist", artist)), &shown); err != nil || len(shown.Data) != 3 ||
		shown.Data[0].LockProvider != "caa" || shown.Data[1].LockSource != "user" {
		t.Errorf("rows = %+v (err %v), want the three with whose lock each is", shown.Data, err)
	}
	says(run("entity", "unlock", "artist", artist, "sort"), "unlocked sort on artist "+artist)
	if out := run("entity", "show", "artist", artist); strings.Contains(out, "sort") {
		t.Errorf("printed %q, want no row for the unlocked field", out)
	}
	for _, verb := range []string{"lock", "unlock"} {
		_, err := try("entity", verb, "artist", artist, "art")
		if hint := hintFor(err); !strings.Contains(hint, "`waxbin art "+verb+" "+artist+" --type artist`") {
			t.Errorf("%s of an entity's art is hinted %q", verb, hint)
		} else {
			accepted(t, hint)
		}
		if _, err := try("entity", verb, "genre", artist, "sort"); err == nil {
			t.Errorf("%s of a genre's field was taken", verb)
		}
	}
}
