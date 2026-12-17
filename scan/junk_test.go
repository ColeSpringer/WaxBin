package scan

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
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

// TestScanLeavesASongInTheBinMissing: a song a NAS share deleted into its #recycle bin is
// gone from the library, so its item goes missing rather than playing from the bin.
func TestScanLeavesASongInTheBinMissing(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	album := filepath.Join(root, "Artist", "Album")
	for i, title := range []string{"A", "B", "C"} {
		writeMP3(t, filepath.Join(album, title+".mp3"), title, byte(i+1))
	}
	scanAll(t, sc, lib, false)
	aPID := currentItemPID(t, st, "A")
	moveTo(t, filepath.Join(album, "A.mp3"), filepath.Join(root, "#recycle", "Artist", "Album", "A.mp3"))
	r := scanAll(t, sc, lib, false)
	if s := itemStateByPID(t, st, aPID); r.Missing != 1 || s != string(model.StateMissing) {
		t.Errorf("scan = %+v, item %s; want the binned song's item missing", r, s)
	}
}

// TestScanDropsWhatEarlierScansFollowedIntoABin: scans that walked a bin followed songs
// deleted into it, so the catalog holds them at the bin's paths, more of them than the
// library still has. The walk never reads them there now, and they go missing on the next
// scan rather than counting as known files a scan failed to find, which held them for good.
func TestScanDropsWhatEarlierScansFollowedIntoABin(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	ctx := context.Background()
	writeMP3(t, filepath.Join(root, "Kept", "D.mp3"), "D", 4)
	album := filepath.Join(root, "Artist", "Album")
	var binned []model.PID
	for i, title := range []string{"A", "B", "C"} {
		writeMP3(t, filepath.Join(album, title+".mp3"), title, byte(i+1))
	}
	scanAll(t, sc, lib, false)
	for _, title := range []string{"A", "B", "C"} {
		binned = append(binned, currentItemPID(t, st, title))
		bin := filepath.Join(root, "#recycle", "Artist", "Album", title+".mp3")
		moveTo(t, filepath.Join(album, title+".mp3"), bin)
		if _, err := sc.ScanFile(ctx, lib, bin); err != nil {
			t.Fatalf("follow %s into the bin: %v", title, err)
		}
	}
	r := scanAll(t, sc, lib, false)
	for _, pid := range binned {
		if s := itemStateByPID(t, st, pid); s != string(model.StateMissing) {
			t.Errorf("scan = %+v, a binned song's item %s; want missing", r, s)
		}
	}
	if s := itemStateByPID(t, st, currentItemPID(t, st, "D")); s != string(model.StatePresent) {
		t.Errorf("the kept song's item is %s, want present", s)
	}
}

// TestScanKeepsASongRestoredFromTheBin: a catalog that followed a song into the bin, as
// scans did before they passed bins over, finds it where the bin's restore put it back,
// and the scan that relinks it there leaves it playing rather than marking it missing.
func TestScanKeepsASongRestoredFromTheBin(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	ctx := context.Background()
	album := filepath.Join(root, "Artist", "Album")
	for i, title := range []string{"A", "B", "C"} {
		writeMP3(t, filepath.Join(album, title+".mp3"), title, byte(i+1))
	}
	scanAll(t, sc, lib, false)
	aPID := currentItemPID(t, st, "A")
	live, bin := filepath.Join(album, "A.mp3"), filepath.Join(root, "#recycle", "Artist", "Album", "A.mp3")
	moveTo(t, live, bin)
	if _, err := sc.ScanFile(ctx, lib, bin); err != nil {
		t.Fatal(err)
	}
	moveTo(t, bin, live)
	r := scanAll(t, sc, lib, false)
	files, err := st.ItemFiles(ctx, aPID)
	if err != nil {
		t.Fatal(err)
	}
	if s := itemStateByPID(t, st, aPID); r.Missing != 0 || s != string(model.StatePresent) || len(files) != 1 || files[0].DisplayPath != live {
		t.Errorf("scan = %+v, item %s on %+v; want it present on %s", r, s, files, live)
	}
}

// TestScanDropsRowsUnderASnapshotWithTheGateUntripped: a share with visible snapshots
// holds the library again under #snapshot, three times here, and scans that walked it
// cataloged every copy. Those rows are not known files the next scan failed to read, so
// the survival gate weighs the library alone and holds nothing back: the snapshot rows go,
// every song plays from its own file, and a song deleted from the library goes missing.
func TestScanDropsRowsUnderASnapshotWithTheGateUntripped(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	ctx := context.Background()
	titles := []string{"A", "B", "C"}
	var paths []string
	for _, snap := range []string{"GMT+00_2026-12-01-00h00m", "GMT+00_2026-12-08-00h00m", "GMT+00_2026-12-15-00h00m"} {
		for _, title := range titles {
			paths = append(paths, filepath.Join(root, "#snapshot", snap, "Album", title+".mp3"))
		}
	}
	for _, title := range titles {
		paths = append(paths, filepath.Join(root, "Album", title+".mp3"))
	}
	// The walk took #snapshot first, ahead of every letter.
	for _, p := range paths {
		writeMP3(t, p, strings.TrimSuffix(filepath.Base(p), ".mp3"), filepath.Base(p)[0])
		if _, err := sc.ScanFile(ctx, lib, p); err != nil {
			t.Fatalf("catalog %s: %v", p, err)
		}
	}
	gone := currentItemPID(t, st, "C")
	if err := os.Remove(filepath.Join(root, "Album", "C.mp3")); err != nil {
		t.Fatal(err)
	}
	r := scanAll(t, sc, lib, false)
	if s := itemStateByPID(t, st, gone); r.Missing != 1 || s != string(model.StateMissing) {
		t.Errorf("scan = %+v, the deleted song's item %s; want it missing, the gate untripped", r, s)
	}
	for _, title := range []string{"A", "B"} {
		files, err := st.ItemFiles(ctx, currentItemPID(t, st, title))
		if err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, f := range files {
			paths = append(paths, f.DisplayPath)
		}
		if want := filepath.Join(root, "Album", title+".mp3"); len(paths) != 1 || paths[0] != want {
			t.Errorf("%s plays from %q, want %s alone", title, paths, want)
		}
	}
}

// TestScanPassesOverVolumeHousekeeping: a library at the top of a volume holds the
// volume's lost+found, which a user cannot read, and a scan passes it over rather than
// counting a walk error every time.
func TestScanPassesOverVolumeHousekeeping(t *testing.T) {
	t.Parallel()
	_, lib, sc, _, root := fastPathFixture(t)
	writeMP3(t, filepath.Join(root, "Album", "01.mp3"), "One", 1)
	lostFound := filepath.Join(root, "lost+found")
	if err := os.Mkdir(lostFound, 0o700); err != nil {
		t.Fatal(err)
	}
	unreadableAt(sc, lostFound)
	if r := scanAll(t, sc, lib, false); r.WalkErrors != 0 || r.AudioFiles != 1 {
		t.Errorf("scan = %+v, want the album alone and no walk error", r)
	}
}

func moveTo(t *testing.T, from, to string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// TestScanLetsABookPartGoFromTheBin: a part deleted from a book on a NAS share went to the
// share's #recycle bin, where scans that walked bins followed it. The book gives that part
// up rather than playing it from the bin, and plays on from the others.
func TestScanLetsABookPartGoFromTheBin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib, sc, root := kindFixture(t, model.MediaMixed)
	for i := 1; i <= 3; i++ {
		writeUnder(t, root, fmt.Sprintf("Author/Tome/0%d.mp3", i), testaudio.MP3Spec{Title: fmt.Sprintf("Chapter %d", i), Artist: "Author",
			AlbumArtist: "Author", Album: "Tome", Track: i, TXXX: []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "Reader"}}, Audio: testaudio.AudioWithSeed(byte(i))})
	}
	scanAll(t, sc, lib, false)
	tome := bookTitled(t, st, "Tome")
	bin := filepath.Join(root, "#recycle", "Author", "Tome", "03.mp3")
	moveTo(t, filepath.Join(root, "Author", "Tome", "03.mp3"), bin)
	if _, err := sc.ScanFile(ctx, lib, bin); err != nil {
		t.Fatal(err)
	}
	if partAt(t, st, tome.PID, bin) < 0 {
		t.Fatal("the book did not follow its part into the bin")
	}
	scanAll(t, sc, lib, false)
	files, err := st.ItemFiles(ctx, tome.PID)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, f.DisplayPath)
	}
	if len(paths) != 2 || slices.ContainsFunc(paths, func(p string) bool { return strings.Contains(p, "#recycle") }) {
		t.Errorf("the book plays from %q, want its two parts left in the library", paths)
	}
	if s := itemStateByPID(t, st, tome.PID); s != string(model.StatePresent) {
		t.Errorf("the book is %s, want present", s)
	}
}

// TestScanHoldsRowsUnderASnapshotWhileTheGateHolds: an old catalog read a share's
// #snapshot first, so a snapshot copy is each song's primary and the live file its
// alternate. A scan while the live files are out of reach (a pool missing a disk) holds
// the snapshot rows with the rest, so no song goes missing for the outage; once the files
// are back, the snapshot rows go and each song plays from its own file.
func TestScanHoldsRowsUnderASnapshotWhileTheGateHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib, sc, _, root := fastPathFixture(t)
	titles := []string{"A", "B", "C"}
	var paths []string
	for _, dir := range []string{filepath.Join("#snapshot", "GMT+00_2026-12-01-00h00m", "Album"), "Album"} {
		for _, title := range titles {
			paths = append(paths, filepath.Join(root, dir, title+".mp3"))
		}
	}
	for _, p := range paths {
		writeMP3(t, p, strings.TrimSuffix(filepath.Base(p), ".mp3"), filepath.Base(p)[0])
		if _, err := sc.ScanFile(ctx, lib, p); err != nil {
			t.Fatalf("catalog %s: %v", p, err)
		}
	}
	away := filepath.Join(t.TempDir(), "Album")
	mustRename(t, filepath.Join(root, "Album"), away)
	if r := scanAll(t, sc, lib, false); r.Missing != 0 || r.MissingHeld != 3 {
		t.Errorf("scan during the outage = %+v, want nothing marked and 3 held", r)
	}
	for _, title := range titles {
		if s := itemStateByPID(t, st, currentItemPID(t, st, title)); s != string(model.StatePresent) {
			t.Errorf("%s is %s during the outage, want present", title, s)
		}
	}
	mustRename(t, away, filepath.Join(root, "Album"))
	scanAll(t, sc, lib, false)
	for _, title := range titles {
		files, err := st.ItemFiles(ctx, currentItemPID(t, st, title))
		if err != nil {
			t.Fatal(err)
		}
		var at []string
		for _, f := range files {
			at = append(at, f.DisplayPath)
		}
		if want := filepath.Join(root, "Album", title+".mp3"); len(at) != 1 || at[0] != want {
			t.Errorf("%s plays from %q once the files are back, want %s alone", title, at, want)
		}
	}
}
