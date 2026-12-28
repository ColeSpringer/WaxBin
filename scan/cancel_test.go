package scan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
)

// warnings records what is logged at warning level and above.
type warnings struct {
	mu   sync.Mutex
	msgs []string
}

func (w *warnings) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }

func (w *warnings) Handle(_ context.Context, r slog.Record) error {
	msg := r.Message
	r.Attrs(func(a slog.Attr) bool { msg += " " + a.String(); return true })
	w.mu.Lock()
	defer w.mu.Unlock()
	w.msgs = append(w.msgs, msg)
	return nil
}

func (w *warnings) WithAttrs([]slog.Attr) slog.Handler { return w }
func (w *warnings) WithGroup(string) slog.Handler      { return w }

// cancelAt cancels a scan as it makes its nth call of one catalog method, which then
// meets the cancel.
type cancelAt struct {
	model.Catalog
	method string
	n      int
	calls  int
	cancel context.CancelFunc
}

func (c *cancelAt) call(method string) {
	if method == c.method {
		if c.calls++; c.calls == c.n {
			c.cancel()
		}
	}
}

func (c *cancelAt) LoadScopedFileIndex(ctx context.Context, library int64, prefix []byte) (map[string]model.ScopedFile, error) {
	c.call("LoadScopedFileIndex")
	return c.Catalog.LoadScopedFileIndex(ctx, library, prefix)
}

func (c *cancelAt) Libraries(ctx context.Context) ([]*model.Library, error) {
	c.call("Libraries")
	return c.Catalog.Libraries(ctx)
}

func (c *cancelAt) PutScannedTrack(ctx context.Context, in model.PutScannedTrackInput) (*model.ScanItemResult, error) {
	c.call("PutScannedTrack")
	return c.Catalog.PutScannedTrack(ctx, in)
}

func (c *cancelAt) PutScannedBook(ctx context.Context, in model.PutScannedBookInput) (*model.ScanItemResult, error) {
	c.call("PutScannedBook")
	return c.Catalog.PutScannedBook(ctx, in)
}

func (c *cancelAt) SettleRollups(ctx context.Context) (model.RollupSettle, error) {
	c.call("SettleRollups")
	return c.Catalog.SettleRollups(ctx)
}

func (c *cancelAt) FolderStanding(ctx context.Context, library int64, root, folder string) ([]model.FileStanding, error) {
	c.call("FolderStanding")
	return c.Catalog.FolderStanding(ctx, library, root, folder)
}

func (c *cancelAt) PutFolderCover(ctx context.Context, in model.FolderCoverInput) (bool, error) {
	c.call("PutFolderCover")
	return c.Catalog.PutFolderCover(ctx, in)
}

// TestACanceledScanWarnsOfNothing: a scan canceled at any point ends as canceled, and what
// the cancel cut short is no failure to warn of.
func TestACanceledScanWarnsOfNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	music := func(t *testing.T) (*sqlite.Store, *model.Library, *Scanner, string) {
		st, lib, sc, _, root := fastPathFixture(t)
		writeMP3(t, filepath.Join(root, "a", "1.mp3"), "One", 1)
		writeMP3(t, filepath.Join(root, "b", "2.mp3"), "Two", 2)
		return st, lib, sc, root
	}
	// The primary of an item with a copy goes from the disk, so the copy takes its place
	// and is read again as the scan ends.
	promoted := func(t *testing.T) (*sqlite.Store, *model.Library, *Scanner, string) {
		st, lib, sc, root := music(t)
		writeMP3(t, filepath.Join(root, "c", "1.mp3"), "Copy", 1)
		scanAll(t, sc, lib, false)
		if err := os.Remove(filepath.Join(root, "a", "1.mp3")); err != nil {
			t.Fatal(err)
		}
		return st, lib, sc, root
	}
	// A part read before the narrated one that makes the folder a book.
	book := func(t *testing.T, dir string) (*sqlite.Store, *model.Library, *Scanner, string) {
		st, lib, sc, root := kindFixture(t, model.MediaMixed)
		writeUnder(t, root, dir+"/02.mp3", testaudio.MP3Spec{Title: "Chapter 2", Artist: "Author", AlbumArtist: "Author",
			Album: "Tome", Track: 2, Audio: testaudio.AudioWithSeed(2)})
		scanAll(t, sc, lib, false)
		writeUnder(t, root, dir+"/01.mp3", testaudio.MP3Spec{Title: "Chapter 1", Artist: "Author", AlbumArtist: "Author",
			Album: "Tome", Track: 1, TXXX: []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "Reader"}}, Audio: testaudio.AudioWithSeed(1)})
		return st, lib, sc, root
	}
	for _, c := range []struct {
		name   string
		method string
		n      int
		sub    string
		setup  func(t *testing.T) (*sqlite.Store, *model.Library, *Scanner, string)
	}{
		{"loading the file index", "LoadScopedFileIndex", 1, "", music},
		{"cataloging a file", "PutScannedTrack", 2, "", music},
		{"settling rollups", "SettleRollups", 1, "", music},
		{"reading the libraries of promoted files", "Libraries", 1, "", promoted},
		{"reading a promoted file", "PutScannedTrack", 1, "", promoted},
		{"listing a folder", "FolderStanding", 1, "", func(t *testing.T) (*sqlite.Store, *model.Library, *Scanner, string) {
			return book(t, "Author/Tome")
		}},
		{"listing a folder above the one scanned", "FolderStanding", 2, "Author/Tome/CD 1", func(t *testing.T) (*sqlite.Store, *model.Library, *Scanner, string) {
			return book(t, "Author/Tome/CD 1")
		}},
		{"joining a book", "PutScannedBook", 2, "", func(t *testing.T) (*sqlite.Store, *model.Library, *Scanner, string) {
			return book(t, "Author/Tome")
		}},
		{"settling a folder's cover", "PutFolderCover", 1, "", func(t *testing.T) (*sqlite.Store, *model.Library, *Scanner, string) {
			st, lib, sc, _, root := fastPathFixture(t)
			path := filepath.Join(root, "a", "1.mp3")
			writeMP3(t, path, "One", 1)
			if _, _, err := sc.ScanFileWith(ctx, lib, path, FileOptions{CoverPending: true}); err != nil {
				t.Fatal(err)
			}
			return st, lib, sc, root
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib, _, _ := c.setup(t)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			cat := &cancelAt{Catalog: st, method: c.method, n: c.n, cancel: cancel}
			warned := &warnings{}
			sc := New(cat, meta.NewReader(), slog.New(warned))
			sc.RollupSettleEvery = 1
			res, err := sc.Scan(ctx, Request{Library: lib, SubPath: filepath.FromSlash(c.sub)}, nil)
			if cat.calls < c.n {
				t.Fatalf("the scan made %d calls of %s, want it canceled at the %dth (%+v, err %v)", cat.calls, c.method, c.n, res, err)
			}
			if !waxerr.Is(err, waxerr.CodeCanceled) {
				t.Errorf("scan = %+v, err %v, want it canceled", res, err)
			}
			if res == nil || res.LibraryPID != lib.PID || res.Errored != 0 {
				t.Errorf("result = %+v, want what the scan had done with nothing errored", res)
			}
			if len(warned.msgs) != 0 {
				t.Errorf("warnings = %q, want none", warned.msgs)
			}
		})
	}
}

// TestAFileIndexThatWillNotLoadIsWarnedOf: a load that fails for a reason of its own still
// says so, and the scan reads every file without the index.
func TestAFileIndexThatWillNotLoadIsWarnedOf(t *testing.T) {
	t.Parallel()
	st, lib, _, _, root := fastPathFixture(t)
	writeMP3(t, filepath.Join(root, "1.mp3"), "One", 1)
	warned := &warnings{}
	res, err := New(noIndex{st}, meta.NewReader(), slog.New(warned)).Scan(context.Background(), Request{Library: lib}, nil)
	if err != nil || res.ItemsCreated != 1 {
		t.Errorf("scan = %+v, err %v, want the file cataloged", res, err)
	}
	if want := []string{"scan fast-path disabled: could not preload file index err=the disk is full"}; !slices.Equal(warned.msgs, want) {
		t.Errorf("warnings = %q, want %q", warned.msgs, want)
	}
}

// noIndex is a catalog whose file index does not load.
type noIndex struct{ model.Catalog }

func (noIndex) LoadScopedFileIndex(context.Context, int64, []byte) (map[string]model.ScopedFile, error) {
	return nil, errors.New("the disk is full")
}

// TestACanceledScanReadsNoFurtherFiles: a scan reads some files again once its walk is over
// or has left a folder, and a cancel stops it at the one in hand. Whoever canceled it waits
// for no other.
func TestACanceledScanReadsNoFurtherFiles(t *testing.T) {
	t.Parallel()
	part := func(t *testing.T, root string, n int, narrated bool) {
		spec := testaudio.MP3Spec{Title: fmt.Sprintf("Chapter %d", n), Artist: "Author", AlbumArtist: "Author",
			Album: "Tome", Track: n, Audio: testaudio.AudioWithSeed(byte(n))}
		if narrated {
			spec.TXXX = []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "Reader"}}
		}
		writeUnder(t, root, fmt.Sprintf("Author/Tome/%02d.mp3", n), spec)
	}
	for _, c := range []struct {
		name   string
		method string
		n      int
		reads  int
		setup  func(t *testing.T) (*sqlite.Store, *model.Library)
	}{
		{"copies that took their primaries' place", "PutScannedTrack", 1, 1, func(t *testing.T) (*sqlite.Store, *model.Library) {
			st, lib, sc, _, root := fastPathFixture(t)
			for i := range 4 {
				writeMP3(t, filepath.Join(root, "a", fmt.Sprintf("%d.mp3", i)), fmt.Sprintf("Song %d", i), byte(i+1))
				writeMP3(t, filepath.Join(root, "b", fmt.Sprintf("%d.mp3", i)), fmt.Sprintf("Copy %d", i), byte(i+1))
			}
			scanAll(t, sc, lib, false)
			if err := os.RemoveAll(filepath.Join(root, "a")); err != nil {
				t.Fatal(err)
			}
			return st, lib
		}},
		{"files the walk read before their book", "PutScannedBook", 2, 6, func(t *testing.T) (*sqlite.Store, *model.Library) {
			st, lib, _, root := kindFixture(t, model.MediaMixed)
			for i := range 5 {
				part(t, root, i+1, i == 4)
			}
			return st, lib
		}},
		// The new part's read, then the first unread one's: its tags and the file.
		{"files the walk passed before their book", "PutScannedBook", 2, 3, func(t *testing.T) (*sqlite.Store, *model.Library) {
			st, lib, sc, root := kindFixture(t, model.MediaMixed)
			for i := range 4 {
				part(t, root, i+1, false)
			}
			scanAll(t, sc, lib, false)
			part(t, root, 5, true)
			return st, lib
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := c.setup(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cat := &cancelAt{Catalog: st, method: c.method, n: c.n, cancel: cancel}
			reader := &countingReader{inner: meta.NewReader()}
			res, err := New(cat, reader, slog.New(&warnings{})).Scan(ctx, Request{Library: lib}, nil)
			if !waxerr.Is(err, waxerr.CodeCanceled) || cat.calls != c.n {
				t.Fatalf("scan = %+v, err %v after %d writes, want it canceled at write %d", res, err, cat.calls, c.n)
			}
			if reader.reads != c.reads {
				t.Errorf("the scan read %d files, want %d and none after the cancel", reader.reads, c.reads)
			}
		})
	}
}

// TestACoverSettleCanceledPartwayWarnsOfNothing: the covers an import places are settled
// file by file, and a cancel leaves the rest for the next scan without a word.
func TestACoverSettleCanceledPartwayWarnsOfNothing(t *testing.T) {
	t.Parallel()
	st, lib, sc, _, root := fastPathFixture(t)
	var placed []PlacedFile
	for i, name := range []string{"a", "b", "c"} {
		path := filepath.Join(root, name, "song.mp3")
		writeMP3(t, path, name, byte(i+1))
		_, out, err := sc.ScanFileWith(context.Background(), lib, path, FileOptions{CoverPending: true})
		if err != nil {
			t.Fatal(err)
		}
		writeJPEG(t, filepath.Join(root, name, "cover.jpg"), 64, 64)
		placed = append(placed, PlacedFile{FilePID: out.FilePID, Path: path})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cat := &cancelAt{Catalog: st, method: "PutFolderCover", n: 2, cancel: cancel}
	warned := &warnings{}
	if n := New(cat, meta.NewReader(), slog.New(warned)).SettleFolderCovers(ctx, lib, placed); n != 1 || cat.calls != 2 {
		t.Errorf("settled %d covers over %d calls, want the one before the cancel and no call after it", n, cat.calls)
	}
	if len(warned.msgs) != 0 {
		t.Errorf("warnings = %q, want none", warned.msgs)
	}
}
