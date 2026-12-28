package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// catalogSeed holds the bytes of an empty migrated catalog and of the thumbnail file
// its first open lays out, built once for the whole test binary. Applying the schema
// costs several times what copying the file it produces costs, and almost every test
// here wants a catalog of its own, so the suite used to spend most of its wall clock
// re-running the same DDL through a race-instrumented SQLite. Laying out the thumbnail
// file takes eight syncs, each a disk flush on Windows. The default user and its change
// row a first open leaves are taken out, so each catalog's own first open makes them
// and no two share a user pid. internal/testcatalog builds the same seed for other
// packages; this copy exists because those tests cannot be imported from here.
var catalogSeed = sync.OnceValues(func() (seedFiles, error) {
	dir, err := os.MkdirTemp("", "waxbin-seed")
	if err != nil {
		return seedFiles{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	path := filepath.Join(dir, "seed.db")
	st, err := Open(context.Background(), OpenOptions{Path: path, Owner: "seed"})
	if err != nil {
		return seedFiles{}, err
	}
	// Close checkpoints both WALs, so each file carries its whole content.
	if err := st.Close(); err != nil {
		return seedFiles{}, err
	}
	thumbs, err := os.ReadFile(ThumbFile(path))
	if err != nil {
		return seedFiles{}, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return seedFiles{}, err
	}
	_, err = db.Exec("DELETE FROM user; DELETE FROM change_log; DELETE FROM sqlite_sequence")
	// The last connection to close checkpoints the deletes into the file.
	if err = errors.Join(err, db.Close()); err != nil {
		return seedFiles{}, err
	}
	catalog, err := os.ReadFile(path)
	return seedFiles{catalog: catalog, thumbs: thumbs}, err
})

type seedFiles struct{ catalog, thumbs []byte }

// seedCatalog writes an empty migrated catalog and its thumbnail file to path and
// returns path. Opening it finds no pending migration and lands where a first open
// would.
func seedCatalog(tb testing.TB, path string) string {
	tb.Helper()
	seed, err := catalogSeed()
	if err != nil {
		tb.Fatalf("build catalog seed: %v", err)
	}
	if err := os.WriteFile(ThumbFile(path), seed.thumbs, 0o600); err != nil {
		tb.Fatalf("write thumbnail seed: %v", err)
	}
	if err := os.WriteFile(path, seed.catalog, 0o600); err != nil {
		tb.Fatalf("write catalog seed: %v", err)
	}
	return path
}

// catalogShape describes everything a test could tell apart between two empty
// catalogs: the schema itself, the version and baseline it was stamped with, what
// each table already holds, and the thumbnail file beside it. Values that are
// stamped from the clock are left out, since the seed is built once and the
// catalogs it fills are not.
func catalogShape(t *testing.T, st *Store) string {
	t.Helper()
	ctx := context.Background()

	var b strings.Builder
	version, err := st.currentVersion(ctx)
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	stamp, err := baselineStamp(ctx, st.rdb())
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	fmt.Fprintf(&b, "version=%d baseline=%d\n", version, stamp)

	rows, err := st.rdb().QueryContext(ctx,
		"SELECT type, name, IFNULL(sql, '') FROM sqlite_master ORDER BY type, name")
	if err != nil {
		t.Fatalf("sqlite_master: %v", err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var kind, name, sql string
		if err := rows.Scan(&kind, &name, &sql); err != nil {
			t.Fatalf("scan master: %v", err)
		}
		fmt.Fprintf(&b, "%s %s %s\n", kind, name, sql)
		if kind == "table" {
			tables = append(tables, name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("master rows: %v", err)
	}

	sort.Strings(tables)
	for _, name := range tables {
		var n int64
		if err := st.rdb().QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+name+`"`).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", name, err)
		}
		fmt.Fprintf(&b, "rows %s %d\n", name, n)
	}

	for _, p := range []string{"user_version", "auto_vacuum", "journal_mode", "page_size"} {
		fmt.Fprintf(&b, "thumbs %s=%s\n", p, scalarStr(t, st, "PRAGMA thumbs."+p))
	}
	fmt.Fprintf(&b, "thumbs schema\n%s\nthumbs rows %d\n",
		scalarStr(t, st, `SELECT group_concat(type || ' ' || name || ' ' || IFNULL(sql, ''), char(10)
			ORDER BY type, name) FROM thumbs.sqlite_master`),
		scalarInt(t, st, "SELECT COUNT(*) FROM thumbs.thumb"))
	return b.String()
}

// TestSeededCatalogMatchesAFreshOne pins the trade seedCatalog makes. Every test
// that takes a seeded catalog reads as though it opened a new one, so a migration
// or an open-time seeding step that only runs on the fresh path would quietly put
// most of this package on a different catalog than it appears to use.
func TestSeededCatalogMatchesAFreshOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	open := func(path string) *Store {
		t.Helper()
		st, err := Open(ctx, OpenOptions{Path: path, Owner: "test"})
		if err != nil {
			t.Fatalf("open %s: %v", filepath.Base(path), err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}

	fresh := catalogShape(t, open(filepath.Join(t.TempDir(), "fresh.db")))
	path := seedCatalog(t, filepath.Join(t.TempDir(), "seeded.db"))
	// The seed carries the thumbnail file laid out, so its open has nothing to lay out.
	if v := dbInt(t, thumbFileDB(t, path), "PRAGMA user_version"); v != thumbLayoutVersion {
		t.Errorf("the seeded thumbnail file is at layout version %d before its open, want %d", v, thumbLayoutVersion)
	}
	seeded := open(path)
	if shape := catalogShape(t, seeded); fresh != shape {
		t.Errorf("a seeded catalog differs from a fresh one:\nfresh:\n%s\nseeded:\n%s", fresh, shape)
	}
	// The counts cannot tell a shared default user from two, so the pids are compared.
	other := open(seedCatalog(t, filepath.Join(t.TempDir(), "other.db")))
	if a, b := scalarStr(t, seeded, defaultUserQ), scalarStr(t, other, defaultUserQ); a == b {
		t.Errorf("two seeded catalogs share the default user %s", a)
	}
}

const defaultUserQ = "SELECT pid FROM user WHERE is_default = 1"

// TestCatalogsHereSkipDiskSyncs: internal/testcatalog turns off SQLite's syncs of the
// catalog file, though not of the thumbnail file, for a test binary that links it, which this
// one does through the sqlite_test files. Without that every catalog here costs several disk
// flushes, a large part of the package's time on Windows.
func TestCatalogsHereSkipDiskSyncs(t *testing.T) {
	t.Parallel()
	if bench := flag.Lookup("test.bench"); bench.Value.String() != "" {
		t.Skip("a benchmark run keeps the syncs")
	}
	st, _ := entityFixture(t)
	for _, db := range []*sql.DB{st.wdb(), st.rdb()} {
		if v := dbInt(t, db, "PRAGMA main.synchronous"); v != 0 {
			t.Errorf("main.synchronous = %d, want 0 (OFF)", v)
		}
	}
}
