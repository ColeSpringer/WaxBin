package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testcatalog"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// TestImportPlacesAndTakesBack: `import --place` lays a file out by the names given, its report
// names the file and its audio, and `import take-back` moves the file out again by those,
// refusing it by a code of its own when it cannot.
func TestImportPlacesAndTakesBack(t *testing.T) {
	t.Parallel()
	root, staging := t.TempDir(), t.TempDir()
	db := testcatalog.Seed(t, filepath.Join(t.TempDir(), "catalog.db"))
	src := filepath.Join(staging, "video.mp3")
	if err := os.WriteFile(src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Video", Artist: "Queen Official"}), 0o644); err != nil {
		t.Fatal(err)
	}
	place := []string{"import", src, "--as", "track", "--place", "artist=Queen", "--place", "album_artist=Queen", "--place", "album=Jazz",
		"--place", "title=Mustapha", "--place", "track_no=1", "--place", "year=1978", "--place", "compilation=false"}
	want := filepath.Join(root, "Queen", "Jazz (1978)", "01 - Mustapha.mp3")
	if out, err := runCLIText(t, db, root, place...); err != nil || !strings.Contains(out, "-> "+want) {
		t.Fatalf("review = %q (err %v), want %s", out, err, want)
	}
	out, err := runCLIJSON(t, db, root, append(place, "--apply")...)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Data struct {
			Files []struct{ Path, Src, FilePID, ItemPID, EssenceHash string } `json:"files"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || len(env.Data.Files) != 1 || env.Data.Files[0].Path != want || env.Data.Files[0].Src != src {
		t.Fatalf("report = %q (err %v), want the file at %s from %s", out, err, want, src)
	}
	f := env.Data.Files[0]
	if _, err := runCLIText(t, db, root, "import", "take-back", f.FilePID, filepath.Join(root, "x.mp3")); !waxerr.Is(err, waxerr.CodeInvalid) ||
		waxerr.ReasonOf(err) != waxerr.Reason(inbox.TakeBackInLibrary) {
		t.Errorf("back into the library: %v, want it refused as that", err)
	}
	if _, err := runCLIText(t, db, root, "import", "take-back", f.FilePID, src, "--essence", "sha256/x:00"); !waxerr.Is(err, waxerr.CodeConflict) {
		t.Errorf("other audio: %v, want CodeConflict", err)
	}
	if _, err := runCLIText(t, db, root, "import", "take-back", string(model.NewPID()), src); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("an unknown file: %v, want CodeNotFound", err)
	}
	out, err = runCLIText(t, db, root, "import", "take-back", f.FilePID, src, "--essence", f.EssenceHash)
	if err != nil || !strings.Contains(out, "Took back "+src) || !strings.Contains(out, "item "+f.ItemPID+" is archived") || !strings.Contains(out, "pruned 2 folders") {
		t.Errorf("take-back = %q (err %v), want the file back and its item archived", out, err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("the file is not back: %v", err)
	}
	for _, bad := range []string{"title", "title=", "mood=blue", "year=soon", "compilation=maybe", "album_mbid=nonsense"} {
		if _, err := runCLIText(t, db, root, "import", src, "--as", "track", "--place", bad); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("--place %s: %v, want CodeInvalid", bad, err)
		}
	}
}
