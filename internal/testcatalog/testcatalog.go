// Package testcatalog hands tests an empty migrated catalog. The schema is built once per
// test binary and copied, since building it through a race-built SQLite costs about a
// quarter of a second of CPU per catalog. It also turns off SQLite's syncs of the catalog
// file, though not of the thumbnail file beside it, in every test binary that links it.
package testcatalog

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/colespringer/waxbin/store/sqlite"
	msqlite "modernc.org/sqlite"
)

// A sync only matters if the machine loses power, and no test covers that; a process that
// dies leaves the same files either way. Each one is a disk flush on Windows, slow enough
// there to take most of the store's test time. The hook runs after the pragmas in a DSN, so
// it overrides the store's NORMAL, and before the thumbnail file is attached, so that file
// still syncs, as does laying out a fresh catalog. A benchmark run keeps every sync, since
// the shipped store pays for them. An error is left for the test's own first statement to
// meet, since some tests open files that are no database.
func init() {
	msqlite.RegisterConnectionHook(func(conn msqlite.ExecQuerierContext, _ string) error {
		if bench := flag.Lookup("test.bench"); bench != nil && bench.Value.String() != "" {
			return nil
		}
		_, _ = conn.ExecContext(context.Background(), "PRAGMA synchronous = OFF", nil)
		return nil
	})
}

// seed holds the bytes of a migrated catalog that no open has used yet: a first open
// leaves its default user and that user's change row behind, and a copy of those would
// hand every test the same user pid, so they are taken out and each catalog's own first
// open makes them, as it would in a catalog it created. It also holds the thumbnail file
// the seed's own open lays out, since laying one out takes eight syncs, each a disk flush
// on Windows.
var seed = sync.OnceValues(func() (files, error) {
	dir, err := os.MkdirTemp("", "waxbin-seed")
	if err != nil {
		return files{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	path := filepath.Join(dir, "seed.db")
	st, err := sqlite.Open(context.Background(), sqlite.OpenOptions{Path: path, Owner: "seed"})
	if err != nil {
		return files{}, err
	}
	// Close checkpoints both WALs, so each file carries its whole content.
	if err := st.Close(); err != nil {
		return files{}, err
	}
	thumbs, err := os.ReadFile(sqlite.ThumbFile(path))
	if err != nil {
		return files{}, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return files{}, err
	}
	_, err = db.Exec("DELETE FROM user; DELETE FROM change_log; DELETE FROM sqlite_sequence")
	// The last connection to close checkpoints the deletes into the file.
	if err = errors.Join(err, db.Close()); err != nil {
		return files{}, err
	}
	catalog, err := os.ReadFile(path)
	return files{catalog: catalog, thumbs: thumbs}, err
})

type files struct{ catalog, thumbs []byte }

// Seed puts an empty migrated catalog at path when nothing is there yet, where a first
// read-write open would create one, with the thumbnail file that open would lay out, and
// returns path. An existing catalog is left alone, so a helper that also reopens catalogs
// can seed every path it is handed. A read-only open of a missing catalog must not be
// seeded: it fails, and a test may mean it to.
func Seed(tb testing.TB, path string) string {
	tb.Helper()
	if err := seedAt(path); err != nil {
		tb.Fatalf("seed %s: %v", path, err)
	}
	return path
}

// seedAt writes the seed to path unless something is there. Each file appears whole or
// not at all, so two openers of one fresh path never write under each other, and a WAL
// with no catalog beside it is refused rather than replayed onto the seed. The thumbnail
// file goes first, so an open that finds the catalog finds it too, and one already there
// is left alone.
func seedAt(path string) error {
	if path == "" {
		return errors.New("no path")
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if _, err := os.Lstat(path + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		return errors.New("a WAL is there without its catalog")
	}
	s, err := seed()
	if err != nil {
		return err
	}
	if err := publish(sqlite.ThumbFile(path), s.thumbs); err != nil {
		return err
	}
	return publish(path, s.catalog)
}

// publish writes blob to path unless something is there.
func publish(path string, blob []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".seed-*")
	if err != nil {
		return err
	}
	// A temp file a scanner still holds open lingers in the test's own folder and goes
	// with it, which is no reason to fail the seed.
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(blob)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	// A link fails when the path exists, so only one seeder publishes it.
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}
