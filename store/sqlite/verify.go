package sqlite

import (
	"context"
	"fmt"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// DerivedReport is the result of the derived-data consistency check: a count of
// drift in each kind of writer-maintained denormalized state versus a fresh
// recompute from the source rows. All zeros means clean.
type DerivedReport struct {
	ItemsMissingFTS         int // present items with no search_fts row
	OrphanFTSRows           int // search_fts rows with no backing item
	ArtistRollupDrift       int // artists whose stored rollup != recompute
	GenreRollupDrift        int
	ReleaseGroupRollupDrift int
	SortKeyDrift            int // stored sort keys != regenerated; a row can hold several
	BookDurationDrift       int // books whose stored total_duration_ms != summed parts
	BookISBNKeyDrift        int // books whose stored isbn_key != identity.ISBNKey(isbn)
	AlbumYearDrift          int // albums whose year is not their members' (model.AlbumYear)
	AlbumCreditDrift        int // albums whose album artist is not the one their members state (mostCredited)
	CompilationDrift        int // flagged tracks not filed as the others of their album say (settleCompilationsTx)
	AlbumValueDrift         int // albums whose label, barcode, catalog number, country or medium is not what their members and curation give
	OriginalDateDrift       int // release groups whose original date is not, likewise
	ComposerDrift           int // tracks whose track_composer rows are not the names their composer reads as
	ReleaseYearDrift        int // items whose release_year != their track's or book's year
	// Items whose cover from disk is not the one their files state (settleFrontTx), which
	// a write that moved a file and settled no cover leaves behind.
	CoverDrift int
	// Albums, release groups and artists whose derived sort spelling is not the one their
	// live members state (sortSpellings).
	SortSpellingDrift int
	// Static playlists whose positions are not 0..n-1. Informational: an index resolves
	// by rank, so such a gap changes nothing a reader sees; --fix renumbers it.
	PlaylistPositionDrift int
	// Entities a scan's deferred puts left for its next settle (SettleRollups). Their
	// rollups and album years lag by design until it runs, so while a scan holds the
	// filesystem lease the drift checks leave them out. With none running they are a
	// settle that failed, or a crash the next read-write open settles, and they read as
	// drift.
	RollupsPending   int
	OrphanArtSources int // art_source images no live art_map row references and no file states
	OrphanThumbnails int // thumbnails whose source is unreferenced
	// ThumbnailsDamaged says the thumbnail file could not be read whole, so
	// OrphanThumbnails is not counted. A read-write store marks such a file, and its
	// next open replaces it. A damaged cache is no fault of the catalog, so it is in
	// neither Consistent nor Reclaimable.
	ThumbnailsDamaged bool
	// field_provenance rows under a "tag.<KEY>" whose key WaxBin has since reserved.
	// Nothing can read, edit, or unlock one, and the scan's own sweep cannot reach the
	// row on an item that holds no custom tags at all.
	OrphanReservedTagProvenance int
	// item_tag rows and "tag.<KEY>" provenance rows under a key the key rule no longer
	// accepts as stored, and "tag.<KEY>" owed rows no write-back can pay: under such a key,
	// a reserved one, or one a tag write puts onto another field. Nothing can query, edit,
	// or unlock one, and the scan keeps a locked one on purpose, since its value has no
	// other home.
	StrandedTagKeyRows int
	// Book part assignments whose item is no book, which no scan applies and nothing
	// withdraws.
	StrandedAssignments int
}

// Consistent reports whether the writer-maintained derived data is correct: FTS
// coverage, rollups, and generated sort keys. Orphan-art counts are excluded because a
// cover swap or an item deletion leaves reclaimable sources behind as a matter of
// course; Reclaimable reports those. Playlist position gaps are excluded too (see
// PlaylistPositionDrift).
func (r DerivedReport) Consistent() bool {
	return r.SortKeyDrift == 0 && r.ItemsMissingFTS == 0 && r.OrphanFTSRows == 0 &&
		r.ArtistRollupDrift == 0 && r.GenreRollupDrift == 0 &&
		r.ReleaseGroupRollupDrift == 0 && r.BookDurationDrift == 0 &&
		r.BookISBNKeyDrift == 0 && r.AlbumYearDrift == 0 && r.AlbumCreditDrift == 0 && r.CompilationDrift == 0 && r.AlbumValueDrift == 0 && r.OriginalDateDrift == 0 &&
		r.ComposerDrift == 0 && r.ReleaseYearDrift == 0 && r.SortSpellingDrift == 0 &&
		r.CoverDrift == 0
}

// Reclaimable reports whether `db verify --fix` would reclaim space: orphaned art
// sources or thumbnails with no live entity references, or provenance rows under a
// reserved tag key. It is informational, and independent of Consistent.
func (r DerivedReport) Reclaimable() bool {
	return r.OrphanArtSources > 0 || r.OrphanThumbnails > 0 || r.OrphanReservedTagProvenance > 0 ||
		r.StrandedTagKeyRows > 0 || r.StrandedAssignments > 0
}

// VerifyDerived checks FTS coverage, the maintained rollups, and the generated
// sort keys against the source rows. FTS field content is not diffed, only
// coverage; RebuildSearchIndex rewrites stale content. While a scan runs, an entity its
// deferred puts left for the next settle is counted as pending rather than checked. It
// never writes the catalog: `db verify` surfaces the report and the operator runs the
// matching repair.
func (s *Store) VerifyDerived(ctx context.Context) (*DerivedReport, error) {
	const op = "store.VerifyDerived"
	rep := &DerivedReport{}
	var scanning bool
	if err := s.rdb().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM lease WHERE scope = ?)",
		model.FSMutateScope).Scan(&scanning); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	// While a scan runs, what it has yet to settle is no drift.
	unsettled := func(kind, idExpr string) string {
		if !scanning {
			return ""
		}
		return " AND NOT " + settlePending(kind, idExpr)
	}

	checks := []struct {
		dst  *int
		stmt string
	}{
		{&rep.ItemsMissingFTS, `SELECT COUNT(*) FROM playable_item pi
			WHERE pi.state = 'present' AND NOT EXISTS (SELECT 1 FROM search_fts WHERE rowid = pi.id)`},
		{&rep.OrphanFTSRows, `SELECT COUNT(*) FROM search_fts s
			WHERE NOT EXISTS (SELECT 1 FROM playable_item pi WHERE pi.id = s.rowid)`},
		{&rep.RollupsPending, "SELECT COUNT(*) FROM rollup_dirty"},
		{&rep.ArtistRollupDrift, artistRollupDriftQ + unsettled("artist", "a.id")},
		{&rep.GenreRollupDrift, genreRollupDriftQ + unsettled("genre", "g.id")},
		{&rep.ReleaseGroupRollupDrift, releaseGroupRollupDriftQ + unsettled("release_group", "rg.id")},
		{&rep.BookDurationDrift, bookDurationDriftQ},
		{&rep.ReleaseYearDrift, releaseYearDriftQ},
		{&rep.CoverDrift, "SELECT COUNT(*) FROM (" + coverDriftQ + ")"},
		{&rep.PlaylistPositionDrift, "SELECT COUNT(*) FROM (" + playlistPositionDriftQ + ")"},
		// A map row pointing at a deleted entity does not count as a reference here,
		// matching GCArt, which removes the stale map before deleting the source.
		{&rep.OrphanArtSources, "SELECT COUNT(*) FROM art_source WHERE hash NOT IN (" + liveArtSourceQ + ")"},
		{&rep.StrandedAssignments, "SELECT COUNT(*) " + strandedAssignmentsQ},
	}
	for _, c := range checks {
		if err := s.rdb().QueryRowContext(ctx, c.stmt).Scan(c.dst); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	if err := s.verifyValues(ctx, rep); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	misfiled, err := s.compilationDrift(ctx)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	rep.CompilationDrift = misfiled
	composers, err := composerMoves(ctx, s.rdb())
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	rep.ComposerDrift = len(composers)
	// The derived spellings settle with the rollups, so the same pending rule applies.
	for _, sp := range entitySpellings {
		var n int
		if err := s.rdb().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+sp.table+" e WHERE e."+sp.col+" <> "+
			sp.derived()+unsettled(sp.table, "e.id")).Scan(&n); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		rep.SortSpellingDrift += n
	}
	// Apart from the table above, since a damaged thumbnail file is the cache's fault, not
	// the catalog's.
	if s.thumbsDamaged.Load() {
		rep.ThumbnailsDamaged = true
	} else if err := s.rdb().QueryRowContext(ctx, "SELECT COUNT(*) FROM thumbs.thumb WHERE source_hash NOT IN ("+
		liveArtSourceQ+")").Scan(&rep.OrphanThumbnails); err != nil {
		if !s.noteThumbsDamage(ctx, err) {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		rep.ThumbnailsDamaged = true
	}
	// Stands apart from the table above because it is the one check with bound
	// arguments: the reserved key set lives in Go, not in the schema.
	q, args := reservedTagProvenanceQuery("SELECT COUNT(*)")
	if err := s.rdb().QueryRowContext(ctx, q, args...).Scan(&rep.OrphanReservedTagProvenance); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	stranded, err := s.countStrandedTagKeyRows(ctx)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	rep.StrandedTagKeyRows = stranded

	isbnDrift, err := s.bookISBNKeyDrift(ctx)
	if err != nil {
		return nil, err
	}
	rep.BookISBNKeyDrift = isbnDrift

	drift, err := s.sortKeyDrift(ctx)
	if err != nil {
		return nil, err
	}
	rep.SortKeyDrift = drift
	return rep, nil
}

// verifyValues counts the albums and release groups whose year, credit, values or original date are not
// what the repair would make them (albumMoves, groupMoves). They settle with the rollups, so
// while a scan runs those it has yet to settle are left out. It takes several statements, read in
// one transaction: a scan writing between two of them would look like drift.
func (s *Store) verifyValues(ctx context.Context, rep *DerivedReport) error {
	tx, err := s.rdb().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, d := range []struct {
		table string
		moves func(context.Context, queryer, []int64) ([]derivedMove, error)
		count func([]derivedMove)
	}{
		{"album", albumMoves, func(m []derivedMove) {
			n := countMoves(m)
			rep.AlbumYearDrift, rep.AlbumCreditDrift, rep.AlbumValueDrift = n.years, n.credits, n.values
		}},
		{"release_group", groupMoves, func(m []derivedMove) { rep.OriginalDateDrift = countMoves(m).values }},
	} {
		ids, err := queryInt64sTx(ctx, tx, "SELECT e.id FROM "+d.table+" e WHERE NOT ("+settlePending(d.table, "e.id")+
			" AND EXISTS (SELECT 1 FROM lease WHERE scope = ?))", model.FSMutateScope)
		if err != nil {
			return err
		}
		moves, err := d.moves(ctx, tx, ids)
		if err != nil {
			return err
		}
		d.count(moves)
	}
	return nil
}

// bookISBNKeyDrift counts books whose stored isbn_key does not match recomputing it from
// the raw column. It reads the same rows the repair rewrites (bookISBNKeyMoves), so the
// two cannot disagree; refreshAllISBNKeysTx is the repair.
func (s *Store) bookISBNKeyDrift(ctx context.Context) (int, error) {
	moves, err := bookISBNKeyMoves(ctx, s.rdb())
	if err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, "store.VerifyDerived", err)
	}
	return len(moves), nil
}

// sortKeyDrift counts the stored sort keys that differ from regenerating them, so a row
// holding two stale keys counts twice. It is the repair's own walk (walkSortKeys), so
// the check and the repair cannot disagree; a divergence would present as permanent
// unfixable drift. A curated entity is checked against its sort override, which is
// what applyEntityFieldTx stored the key from.
//
// Sort keys are generated in Go, so this streams every row (O(n) time, O(1)
// memory) and recomputes model.SortKey per row. That is acceptable for `db
// verify`; if it ever needs to run hot, model.SortKey can be registered as a
// deterministic SQLite scalar function so the comparison runs in SQL.
func (s *Store) sortKeyDrift(ctx context.Context) (int, error) {
	total := 0
	for _, e := range sortKeyEntities {
		if err := s.walkSortKeys(ctx, "store.VerifyDerived", e, func(f sortKeyFix) error {
			total += f.keys()
			return nil
		}); err != nil {
			return 0, err
		}
	}
	return total, nil
}

// bookDurationDriftQ counts the books whose denormalized total duration is not the sum of
// their parts' effective durations (the same definition refreshBookDuration writes).
var bookDurationDriftQ = "SELECT COUNT(*) FROM book b WHERE b.total_duration_ms <> " +
	fmt.Sprintf(bookEffectiveDurationSum, "b.item_id")

// settlePending is the condition that the entity of kind idExpr names is in rollup_dirty.
func settlePending(kind, idExpr string) string {
	return "EXISTS (SELECT 1 FROM rollup_dirty d WHERE d.kind = '" + kind + "' AND d.entity_id = " + idExpr + ")"
}

// Each rollup-drift query counts entities whose stored rollup row disagrees with
// a recompute from the base tables (a missing rollup row counts as drift via the
// COALESCE(...,-1) sentinel, which never equals a real non-negative count). The condition
// is parenthesized whole, so a caller can AND another onto it.
var artistRollupDriftQ = `
SELECT COUNT(*) FROM artist a
LEFT JOIN artist_rollup ar ON ar.artist_id = a.id
WHERE (COALESCE(ar.track_count, -1) <>
        (SELECT COUNT(DISTINCT t.item_id) FROM track t ` + liveMembers + ` WHERE t.artist_id = a.id)
   OR COALESCE(ar.release_group_count, -1) <>
        ` + artistGroupCount + `
   OR COALESCE(ar.total_duration_ms, -1) <>
        (SELECT COALESCE(SUM(` + itemEffectiveDurationExpr + `), 0) FROM track t ` + liveMembers + `
           LEFT JOIN item_file pf ON pf.item_id = t.item_id AND pf.role = 'primary'
           LEFT JOIN file f ON f.id = pf.file_id
         WHERE t.artist_id = a.id))`

const genreRollupDriftQ = `
SELECT COUNT(*) FROM genre g
LEFT JOIN genre_rollup gr ON gr.genre_id = g.id
WHERE (COALESCE(gr.track_count, -1) <>
        (SELECT COUNT(DISTINCT ig.item_id) FROM item_genre ig ` + liveGenreMembers + ` WHERE ig.genre_id = g.id)
   OR COALESCE(gr.total_duration_ms, -1) <>
        (SELECT COALESCE(SUM(` + itemDurationExpr + `), 0) FROM item_genre ig ` + liveGenreMembers + itemDurationJoins + `
         WHERE ig.genre_id = g.id))`

// statedArtSourceQ selects the source hashes files state as their covers, and the
// placeholders they passed over, whose marks have to outlive the pass. The comparison
// leaves out a file that states none and one whose cover is unknown.
const statedArtSourceQ = `SELECT front_hash FROM file WHERE front_hash <> ''
	UNION ALL SELECT front_stand_in FROM file WHERE front_stand_in <> ''`

// liveArtSourceQ selects the source hashes still reachable: a picture a file states,
// and one a live entity maps, an art_map row whose (entity_type, entity_id) exists in
// its table. A source not in this set is referenced only by dead-entity map rows, or
// none, so it and its thumbnails are reclaimable. The arms must mirror GCArt's slot list
// exactly, or verify reports as orphaned what GC correctly keeps.
const liveArtSourceQ = statedArtSourceQ + ` UNION ALL SELECT source_hash FROM art_map m WHERE
    (m.entity_type='track'         AND EXISTS (SELECT 1 FROM playable_item e WHERE e.id = m.entity_id))
 OR (m.entity_type='episode'       AND EXISTS (SELECT 1 FROM playable_item e WHERE e.id = m.entity_id))
 OR (m.entity_type='album'         AND EXISTS (SELECT 1 FROM album e         WHERE e.id = m.entity_id))
 OR (m.entity_type='release_group' AND EXISTS (SELECT 1 FROM release_group e WHERE e.id = m.entity_id))
 OR (m.entity_type='artist'        AND EXISTS (SELECT 1 FROM artist e        WHERE e.id = m.entity_id))
 OR (m.entity_type='genre'         AND EXISTS (SELECT 1 FROM genre e         WHERE e.id = m.entity_id))
 OR (m.entity_type='podcast'       AND EXISTS (SELECT 1 FROM podcast e       WHERE e.id = m.entity_id))
 OR (m.entity_type='playlist'      AND EXISTS (SELECT 1 FROM playlist e      WHERE e.id = m.entity_id))`

const releaseGroupRollupDriftQ = `
SELECT COUNT(*) FROM release_group rg
LEFT JOIN release_group_rollup rr ON rr.release_group_id = rg.id
WHERE (COALESCE(rr.track_count, -1) <>
        (SELECT COUNT(DISTINCT t.item_id) FROM track t
           JOIN album al ON al.id = t.album_id ` + liveMembers + ` WHERE al.release_group_id = rg.id)
   OR COALESCE(rr.total_duration_ms, -1) <>
        (SELECT COALESCE(SUM(` + itemEffectiveDurationExpr + `), 0) FROM track t
           JOIN album al ON al.id = t.album_id ` + liveMembers + `
           LEFT JOIN item_file pf ON pf.item_id = t.item_id AND pf.role = 'primary'
           LEFT JOIN file f ON f.id = pf.file_id
         WHERE al.release_group_id = rg.id))`
