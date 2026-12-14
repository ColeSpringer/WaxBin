package scan

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/query"
)

// appleDouble is the 4 KB resource-fork file macOS writes beside a file it copies to a
// volume with no place for one (SMB, exFAT, FAT), named "._" and the file's name, and in
// a netatalk share an .AppleDouble folder holds the same under the file's own name.
func appleDouble() []byte {
	b := make([]byte, 4096)
	binary.BigEndian.PutUint32(b[0:], 0x00051607) // AppleDouble magic
	binary.BigEndian.PutUint32(b[4:], 0x00020000) // version 2
	copy(b[8:], "Mac OS X        ")
	binary.BigEndian.PutUint16(b[24:], 2)
	binary.BigEndian.PutUint32(b[26:], 9) // Finder info
	binary.BigEndian.PutUint32(b[30:], 50)
	binary.BigEndian.PutUint32(b[34:], 3698)
	binary.BigEndian.PutUint32(b[38:], 2) // resource fork
	binary.BigEndian.PutUint32(b[42:], 3748)
	binary.BigEndian.PutUint32(b[46:], 348)
	return b
}

// TestScanPassesOverAppleDoubleFiles: the resource forks macOS leaves beside the audio it
// copies, "._Song.mp3" and .AppleDouble/Song.mp3, carry an audio file's name and none of
// its content, so a scan catalogs the song alone and counts no error for them, each scan.
func TestScanPassesOverAppleDoubleFiles(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	album := filepath.Join(root, "Artist", "Album")
	writeMP3(t, filepath.Join(album, "Song.mp3"), "Song", 1)
	for _, p := range []string{filepath.Join(album, "._Song.mp3"), filepath.Join(album, ".AppleDouble", "Song.mp3")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, appleDouble(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for pass := 1; pass <= 2; pass++ {
		res, err := sc.Scan(context.Background(), Request{Library: lib}, nil)
		if err != nil {
			t.Fatalf("scan %d: %v", pass, err)
		}
		if res.Errored != 0 || res.WalkErrors != 0 {
			t.Errorf("scan %d: %d errored, %d walk errors; want none", pass, res.Errored, res.WalkErrors)
		}
	}
	items, err := st.QueryItems(context.Background(), query.New(query.EntityItems).Build(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Errorf("cataloged %d items, want the song alone", len(items))
	}
}
