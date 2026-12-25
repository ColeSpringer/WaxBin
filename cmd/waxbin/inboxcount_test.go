package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/internal/testpath"
	"github.com/colespringer/waxbin/model"
)

// TestInboxCountFollowsALinkedFolder: the inbox listing's pending count walks a
// staging folder given as a link to a folder as that folder.
func TestInboxCountFollowsALinkedFolder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	real, link := filepath.Join(dir, "real"), filepath.Join(dir, "inbox")
	for _, name := range []string{"a.mp3", filepath.Join("sub", "b.flac"), "notes.txt"} {
		p := filepath.Join(real, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	testpath.Symlink(t, real, link)
	if n := countAudio(link); n != 2 {
		t.Errorf("countAudio(link) = %d, want 2", n)
	}
}

// TestInboxCountPassesOverAppleDoubleFiles: the pending count leaves out the resource
// forks a Mac leaves beside the songs it copies, which an import passes over too.
func TestInboxCountPassesOverAppleDoubleFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{"a.mp3", "._a.mp3", filepath.Join(".AppleDouble", "a.mp3")} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if n := countAudio(dir); n != 1 {
		t.Errorf("countAudio = %d, want the song alone", n)
	}
}

// TestInboxCountPassesOverABin: the pending count leaves out what a share's recycle bin
// and Windows' bin hold, which an import passes over too.
func TestInboxCountPassesOverABin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{"a.mp3", filepath.Join("#recycle", "b.mp3"), filepath.Join("$RECYCLE.BIN", "S-1-5-21", "$RC1.mp3")} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if n := countAudio(dir); n != 1 {
		t.Errorf("countAudio = %d, want the song alone", n)
	}
}

// TestInboxCountPassesOverAWaxBinTrash: the pending count of a folder that was a WaxBin
// library leaves out what its trash folder holds, which an import passes over too.
func TestInboxCountPassesOverAWaxBinTrash(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{"a.mp3", filepath.Join(model.TrashDirName, "01JTRASHED", "b.mp3")} {
		writeTestFile(t, filepath.Join(dir, name), []byte("x"))
	}
	if n := countAudio(dir); n != 1 {
		t.Errorf("countAudio = %d, want the song alone", n)
	}
}
