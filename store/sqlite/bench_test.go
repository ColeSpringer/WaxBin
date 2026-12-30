package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
)

// benchStore opens a fresh catalog for a benchmark.
func benchStore(tb testing.TB) (*Store, *model.Library) {
	tb.Helper()
	ctx := context.Background()
	st, err := Open(ctx, OpenOptions{Path: filepath.Join(tb.TempDir(), "c.db"), Owner: "bench"})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = st.Close() })
	lib, err := st.EnsureLibrary(ctx, &model.Library{
		Root: []byte("/lib"), DisplayRoot: "/lib", Mode: model.ModeManaged, Profile: "waxbin-native",
	})
	if err != nil {
		tb.Fatal(err)
	}
	return st, lib
}

// benchInsert persists one synthetic track with realistic entity spread (50
// artists, 200 albums, 5 genres) so the read benchmarks exercise real grouping.
func benchInsert(tb testing.TB, st *Store, libID int64, i int) {
	tb.Helper()
	if _, err := st.PutScannedTrack(context.Background(), benchTrack(libID, i)); err != nil {
		tb.Fatal(err)
	}
}

// benchTrack is the i-th synthetic track benchInsert puts.
func benchTrack(libID int64, i int) model.PutScannedTrackInput {
	artist := fmt.Sprintf("Artist %d", i%50)
	album := fmt.Sprintf("Album %d", i%200)
	genre := []string{"Rock", "Jazz", "Pop", "Electronic", "Classical"}[i%5]
	path := fmt.Sprintf("/lib/%d/%d.flac", i%200, i)
	title := fmt.Sprintf("Track %d", i)
	return model.PutScannedTrackInput{
		LibraryID: libID,
		File: model.File{
			Path: []byte(path), DisplayPath: path, RelPath: fmt.Appendf(nil, "%d.flac", i),
			Kind: model.FileAudio, ContentHash: fmt.Sprintf("c%d", i), EssenceHash: fmt.Sprintf("e%d", i),
			DurationMS: 200000, ScanState: model.ScanIndexed,
		},
		Item: model.PlayableItem{
			Kind: model.KindTrack, State: model.StatePresent, Title: title,
			IdentityKey: "essence:e" + fmt.Sprint(i),
		},
		Track: model.Track{
			Artist: artist, ArtistSort: model.SortKey(artist), Album: album, AlbumArtist: artist,
			Genre: genre, Genres: []string{genre}, Year: 2000 + i%20,
		},
	}
}

func populate(tb testing.TB, st *Store, libID int64, n int) {
	tb.Helper()
	for i := range n {
		benchInsert(tb, st, libID, i)
	}
}

const benchScale = 5000

// BenchmarkPutScannedTrack measures the scan-persist hot path (one atomic write
// txn per track, including entity resolution, FTS, and maintained rollups).
func BenchmarkPutScannedTrack(b *testing.B) {
	st, lib := benchStore(b)
	// Each iteration must insert a distinct track (distinct essence and identity),
	// so a manual counter supplies the per-iteration index that b.Loop does not.
	i := 0
	for b.Loop() {
		benchInsert(b, st, lib.ID, i)
		i++
	}
}

// BenchmarkWriteTx measures what every write transaction pays around its own work: the
// change_log head read and the placement of the rows it logged (placeChangesSQL), with
// nothing logged and with one item row.
func BenchmarkWriteTx(b *testing.B) {
	st, lib := benchStore(b)
	ctx := context.Background()
	put, err := st.PutScannedTrack(ctx, benchTrack(lib.ID, 0))
	if err != nil {
		b.Fatal(err)
	}
	item := put.ItemPID
	for _, c := range []struct {
		name string
		fn   func(*sql.Tx) error
	}{
		{"empty", func(*sql.Tx) error { return nil }},
		{"one item row", func(tx *sql.Tx) error { return appendChange(ctx, tx, "item", item, model.OpUpdate) }},
	} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				if err := st.writeTx(ctx, c.fn); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkPutScannedTrackSharedEntities measures one more put into an artist and a genre
// holding 20,000 tracks: recomputing their rollups and spellings in the put, as an edit
// does, and deferring them to a settle every 2,000 puts, as a scan does, the settles' cost
// included. The spelled catalog states ARTISTSORT and ALBUMARTISTSORT on every track, so
// the artist's derived spelling reads every member (measured 2026-10-30: about 6.5 ms an
// artist refresh unspelled, 48 ms spelled, beside a 32 ms artist rollup).
func BenchmarkPutScannedTrackSharedEntities(b *testing.B) {
	for _, spelled := range []bool{false, true} {
		b.Run(map[bool]string{false: "plain", true: "spelled"}[spelled], func(b *testing.B) {
			benchSharedEntities(b, spelled)
		})
	}
}

func benchSharedEntities(b *testing.B, spelled bool) {
	st, lib := benchStore(b)
	ctx := context.Background()
	spelling := ""
	if spelled {
		spelling = "Artist, One"
	}
	shared := func(i int, deferred bool) model.PutScannedTrackInput {
		in := benchTrack(lib.ID, i)
		in.Track.Artist, in.Track.AlbumArtist, in.Track.ArtistSort = "One Artist", "One Artist", spelling
		in.Track.AlbumArtistSort = spelling
		in.Track.Genre, in.Track.Genres = "Rock", []string{"Rock"}
		in.Track.Album = fmt.Sprintf("Album %d", i/20)
		in.DeferRollups = deferred
		return in
	}
	put := func(in model.PutScannedTrackInput) {
		if _, err := st.PutScannedTrack(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
	settle := func() {
		if _, err := st.SettleRollups(ctx); err != nil {
			b.Fatal(err)
		}
	}
	const members = 20000
	for i := range members {
		put(shared(i, true))
	}
	settle()
	next := members
	for _, deferred := range []bool{false, true} {
		b.Run(map[bool]string{false: "recompute", true: "deferred"}[deferred], func(b *testing.B) {
			for n := range b.N {
				put(shared(next, deferred))
				next++
				if deferred && (n+1)%2000 == 0 {
					settle()
				}
			}
			if deferred {
				settle()
			}
		})
	}
}

// BenchmarkQueryPageAtScale measures keyset pagination over a 5k-track catalog.
// The browse hot path must stay cheap regardless of catalog size.
func BenchmarkQueryPageAtScale(b *testing.B) {
	st, lib := benchStore(b)
	populate(b, st, lib.ID, benchScale)
	q := query.New(query.EntityItems).Build()
	for b.Loop() {
		if _, err := st.QueryPage(context.Background(), q, "", 50, false, ""); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkFacetGenreAtScale measures the genre facet aggregation at scale.
func BenchmarkFacetGenreAtScale(b *testing.B) {
	st, lib := benchStore(b)
	populate(b, st, lib.ID, benchScale)
	q := query.New(query.EntityItems).Build()
	for b.Loop() {
		if _, err := st.Facet(context.Background(), q, read.GroupGenre, "", 0, ""); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkBrowseNewestAtScale measures a discovery-list page at scale.
func BenchmarkBrowseNewestAtScale(b *testing.B) {
	st, lib := benchStore(b)
	populate(b, st, lib.ID, benchScale)
	for b.Loop() {
		if _, err := st.BrowsePage(context.Background(), read.ListNewest, read.BrowseOptions{Limit: 50}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkBrowseRandomAtScale measures a shuffled page at scale, the one list that
// sorts the catalog rather than walking an index.
func BenchmarkBrowseRandomAtScale(b *testing.B) {
	st, lib := benchStore(b)
	populate(b, st, lib.ID, benchScale)
	for b.Loop() {
		if _, err := st.BrowsePage(context.Background(), read.ListRandom, read.BrowseOptions{Limit: 50, Seed: 42}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSearchAtScale measures grouped BM25 search at scale.
func BenchmarkSearchAtScale(b *testing.B) {
	st, lib := benchStore(b)
	populate(b, st, lib.ID, benchScale)
	for b.Loop() {
		if _, err := st.Search(context.Background(), "track", read.SearchOptions{Limit: 20}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSearchOfCreditedTracksAtScale is BenchmarkSearchAtScale over tracks that each credit a
// dozen people for work behind them, as Picard tags a song with the relationships of its recording.
// A word of the titles keeps as many tracks as a search reads and names none of those people. A name
// finds the one.
func BenchmarkSearchOfCreditedTracksAtScale(b *testing.B) {
	st, lib := benchStore(b)
	for i := range benchScale {
		in := benchTrack(lib.ID, i)
		in.DeferRollups = true
		in.Track.Credits = map[model.ContributorRole][]string{}
		for n, role := range []model.ContributorRole{model.RolePerformer, model.RoleProducer, model.RoleEngineer, model.RoleMixer} {
			for j := range 3 {
				in.Track.Credits[role] = append(in.Track.Credits[role], fmt.Sprintf("Crew%d Person%d", (i*7+n*31+j*3)%1500, n))
			}
		}
		if _, err := st.PutScannedTrack(context.Background(), in); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := st.SettleRollups(context.Background()); err != nil {
		b.Fatal(err)
	}
	for _, q := range []string{"track", "crew77", "crew77 person1"} {
		b.Run(q, func(b *testing.B) {
			for b.Loop() {
				if _, err := st.Search(context.Background(), q, read.SearchOptions{Limit: 20}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkSearchInLibraryAtScale measures a search scoped to a library that finds a few
// rows, which is what a host granting a reader one library runs on every keystroke. Its
// cost must not follow the size of the library.
func BenchmarkSearchInLibraryAtScale(b *testing.B) {
	st, lib := benchStore(b)
	populate(b, st, lib.ID, benchScale)
	opt := read.SearchOptions{Limit: 20, PrimaryLibraries: []model.PID{lib.PID}}
	for b.Loop() {
		if _, err := st.Search(context.Background(), "track 777", opt); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRefreshSortKeys measures the whole-catalog sort-key refold, the bulk
// write path behind `db verify --fix`. Every key of every seeded artist is stale,
// so it is the worst case: one update and one delta per artist, rewriting all its keys.
func BenchmarkRefreshSortKeys(b *testing.B) {
	const n = 20000
	ctx := context.Background()
	for b.Loop() {
		// Opened and closed per iteration rather than through benchStore, whose
		// cleanup would hold every catalog open until the benchmark ends.
		b.StopTimer()
		st, err := Open(ctx, OpenOptions{Path: filepath.Join(b.TempDir(), "c.db"), Owner: "bench"})
		if err != nil {
			b.Fatal(err)
		}
		keys := staleArtists(b, st, n)
		b.StartTimer()
		got, err := st.RefreshSortKeys(ctx)
		b.StopTimer()
		if err != nil || got != keys {
			b.Fatalf("rewrote %d keys (err %v), want %d", got, err, keys)
		}
		_ = st.Close()
		b.StartTimer()
	}
}
