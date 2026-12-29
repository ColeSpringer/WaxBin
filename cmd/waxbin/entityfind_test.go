package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/waxerr"
)

// TestEntityFind: the albums of a name in either folder, each as `entity info` prints it, and an id
// nobody has answered by an empty list.
func TestEntityFind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	for i, dir := range []string{"Help", "Help (2)"} {
		path := filepath.Join(root, dir, "1.mp3")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, testaudio.BuildMP3WithAudio("Help", "The Beatles", "Help!", 1, testaudio.AudioWithSeed(byte(i+1))), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lib := openCLILib(t, ctx, db, root, false)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}

	const nobody = "b0000000-0000-4000-8000-000000000001"
	args := []string{"entity", "find", "--release-id", nobody, "--artist", "the beatles", "--title", "help"}
	out, err := runCLIJSON(t, db, root, args...)
	if err != nil {
		t.Fatalf("entity find: %v (%s)", err, out)
	}
	var got struct {
		Data []struct {
			ReleaseID   string            `json:"releaseId"`
			AlbumArtist string            `json:"albumArtist"`
			Title       string            `json:"title"`
			Albums      *[]entityInfoView `json:"albums"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Data) != 2 || got.Data[0].Albums == nil || got.Data[1].Albums == nil {
		t.Fatalf("entity find printed %q (err %v), want two answers, each a list", out, err)
	}
	if a := got.Data[0]; a.ReleaseID != nobody || len(*a.Albums) != 0 {
		t.Errorf("the id finds %+v, want nothing", a)
	}
	if a := got.Data[1]; a.AlbumArtist != "the beatles" || a.Title != "help" || len(*a.Albums) != 2 || (*a.Albums)[0].Name != "Help!" || (*a.Albums)[0].ItemCount != 1 {
		t.Errorf("the names find %+v, want both albums of them", a)
	}

	text, err := runCLIText(t, db, root, args...)
	if err != nil || strings.Count(text, "Help!") != 2 || !strings.Contains(text, nobody) || !strings.Contains(text, "none") {
		t.Errorf("entity find printed %q (err %v), want both albums and none for the id", text, err)
	}
	for _, bad := range [][]string{{"entity", "find"}, {"entity", "find", "--artist", "The Beatles"}, {"entity", "find", "--title", "Help!"},
		{"entity", "find", "--release-id", "https://musicbrainz.org/release/" + nobody}} {
		if _, err := runCLIText(t, db, root, bad...); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("%v: err = %v, want a usage error", bad, err)
		}
	}
}
