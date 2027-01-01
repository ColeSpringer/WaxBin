package waxbin

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testcancel"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
)

// TestACanceledEnrichmentWriteKeepsTheBook: an identifier enrichment found is going into the
// parts of a book when a cancel lands, after the first part or the last. The book is keyed on the
// identifier from then on, as its files have it, and once the next pass has written the rest a
// scan reading every part again finds the book it was.
func TestACanceledEnrichmentWriteKeepsTheBook(t *testing.T) {
	t.Parallel()
	for _, after := range []int{0, 2} {
		t.Run("after part "+strconv.Itoa(after+1), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, db := t.TempDir(), filepath.Join(t.TempDir(), "catalog.db")
			lib, err := openSeeded(t, ctx, Options{DBPath: db, WriteEnrichmentTags: true,
				Roots: []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			for i := range 3 {
				writeRaw(t, filepath.Join(root, "part"+strconv.Itoa(i+1)+".m4b"),
					testaudio.BuildMP3WithAudio("Chapter "+strconv.Itoa(i+1), "Tolkien", "The Hobbit", i+1, testaudio.AudioWithSeed(byte(i+1))))
			}
			if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
				t.Fatal(err)
			}
			book := func() *model.ItemView {
				t.Helper()
				books, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
				if err != nil || len(books) != 1 {
					t.Fatalf("books = %d (err %v), want the one", len(books), err)
				}
				return books[0]
			}
			was := book()
			enrichItemFields(t, ctx, lib, db, was.PID, map[string]string{"asin": "B002V0QUOC"})
			rows, err := lib.store.EnrichmentWriteback(ctx, nil)
			if err != nil || len(rows) != 3 {
				t.Fatalf("parts owed = %d (err %v), want 3", len(rows), err)
			}
			if c, err := lib.writeEnrichmentTags(testcancel.OnceWritten(t, string(rows[after].Path)), nil); c.written != after+1 {
				t.Fatalf("parts written = %d (err %v), want %d before the cancel", c.written, err, after+1)
			}
			if rows, err := lib.store.EnrichmentWriteback(ctx, nil); err != nil || len(rows) != 2-after {
				t.Errorf("parts owed after the cancel = %d (err %v), want the %d not written", len(rows), err, 2-after)
			}
			if after < 2 {
				if c, err := lib.writeEnrichmentTags(ctx, nil); err != nil || c.written != 2-after {
					t.Fatalf("the next pass wrote %d parts (err %v), want the other %d", c.written, err, 2-after)
				}
			}
			raw, err := sql.Open("sqlite", "file:"+db+"?mode=ro")
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			var key string
			if err := raw.QueryRow("SELECT identity_key FROM playable_item").Scan(&key); err != nil || key != "asin:b002v0quoc" {
				t.Errorf("the book's key = %q (err %v), want the identifier in its files", key, err)
			}
			if _, err := lib.Scan(ctx, ScanRequest{Force: true}); err != nil {
				t.Fatal(err)
			}
			if now := book(); now.PID != was.PID {
				t.Errorf("the book is %s after the scan, want %s", now.PID, was.PID)
			}
		})
	}
}

// TestACanceledGainWriteKeepsItsRecord: a cancel lands as a song has taken its gain tags. The
// catalog has the file as written, so the next scan does not take it for another program's work.
func TestACanceledGainWriteKeepsItsRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root := threeTracks(t, model.ModeManaged)
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "a.mp3")
	f, err := lib.store.FileByPath(ctx, []byte(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.writeReplayGainRows(testcancel.OnceWritten(t, path), []model.ReplayGainRow{
		{FilePID: f.PID, LibraryID: f.LibraryID, Path: f.Path, Codec: "mp3", Size: f.Size, MTimeNS: f.MTimeNS, TrackGainDB: -6, TrackPeak: 0.9}}); err != nil {
		t.Fatal(err)
	}
	hash, err := identity.ContentHash(path)
	if err != nil {
		t.Fatal(err)
	}
	if now, err := lib.store.FileByPID(ctx, f.PID); err != nil || hash == f.ContentHash || now.ContentHash != hash {
		t.Errorf("content hash = %s (err %v), was %s; want the written file's %s", now.ContentHash, err, f.ContentHash, hash)
	}
}

// TestAnArtistsWriteBackGoesOnPastASongOfNoMore: a scan folds one of an artist's songs into
// another while the artist's id goes into their files. The other songs take it.
func TestAnArtistsWriteBackGoesOnPastASongOfNoMore(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	lib, _ := threeTracks(t, model.ModeManaged)
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	edits := map[string]string{"mbid": "c3c3c3c3-c3c3-c3c3-c3c3-c3c3c3c3c3c3"}
	band := artistNamed(t, lib.opts.DBPath, "Band")
	rep, err := lib.store.EditEntityFields(ctx, model.MergeArtist, band, edits, model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil), model.ForceNone)
	if err != nil || len(rep.CreditedPIDs) != 3 {
		t.Fatalf("report = %+v (err %v), want three songs credited", rep, err)
	}
	rep.CreditedPIDs[1] = model.NewPID()
	if err := lib.writeBackArtist(ctx, band, edits, rep, false); err != nil || rep.Written != 2 {
		t.Errorf("files written = %d (err %v), want the other two and nothing amiss", rep.Written, err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeArtist, model.NewPID(), edits, EntityEditOptions{WriteBack: true}); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("an artist of no more: err = %v, want it not found", err)
	}
}

// TestASongThatCannotBeReadIsReported: one song's row is damaged while an artist's id goes into
// their files. It is reported, and the others take the id.
func TestASongThatCannotBeReadIsReported(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root := threeTracks(t, model.ModeManaged)
	if _, err := lib.Scan(ctx, ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+lib.opts.DBPath+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("UPDATE file SET duration_ms = 'damaged' WHERE path = CAST(? AS BLOB)", filepath.Join(root, "b.mp3")); err != nil {
		t.Fatal(err)
	}
	rep, err := lib.EditEntity(ctx, model.MergeArtist, artistNamed(t, lib.opts.DBPath, "Band"), map[string]string{"mbid": "c3c3c3c3-c3c3-c3c3-c3c3-c3c3c3c3c3c3"},
		EntityEditOptions{WriteBack: true})
	wb, ok := errors.AsType[*WriteBackError](err)
	if !ok || len(wb.Failures) != 1 || rep == nil || rep.Written != 2 {
		t.Errorf("report = %+v (err %v), want two files written and the damaged song reported", rep, err)
	}
}

// TestAWriteCutOffIsTheCancel: a cancel stops a file's write before it lands, the last of the
// call. That is no fault of the file's: the call is canceled, and the file has nothing said of it.
func TestAWriteCutOffIsTheCancel(t *testing.T) {
	t.Parallel()
	lib, _ := threeTracks(t, model.ModeManaged)
	if _, err := lib.Scan(context.Background(), ScanRequest{}); err != nil {
		t.Fatal(err)
	}
	items, err := lib.Query(context.Background(), query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 3 {
		t.Fatalf("songs = %d (err %v), want 3", len(items), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wbErr := &WriteBackError{}
	err = lib.writeBackFiles(ctx, "test", model.OriginEdit, []model.ItemFileRef{{FilePID: items[0].FilePID}}, wbErr, nil, nil,
		func(*meta.Writer, *model.File) (fileWrite, error) {
			cancel()
			return fileWrite{}, ctx.Err()
		})
	if !waxerr.Is(err, waxerr.CodeCanceled) || len(wbErr.Failures) != 0 {
		t.Errorf("err = %v with failures %+v, want the cancel alone", err, wbErr.Failures)
	}
	if ds, err := lib.FileDiagnostics(context.Background(), model.DiagnosticFilter{FilePID: items[0].FilePID, Origin: model.OriginEdit}); err != nil || len(ds) != 0 {
		t.Errorf("said of the file: %+v (err %v), want nothing", ds, err)
	}
}
