package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
)

// queryer is the read surface shared by *sql.DB and *sql.Tx.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// rowScanner is satisfied by both *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// itemJoins LEFT JOINs all three subtypes (track, book, episode) plus the book's
// series, the episode's podcast, and the track's album, so a book or episode item,
// which has no track row, still reads back. The book's author/series/year and the
// podcast's title stand in for the music artist/album/year columns via COALESCE in
// itemViewCols, and the primary file is the representative backing file (the first
// part of a multi-file book, or the downloaded enclosure of an episode; NULL for a
// not-yet-downloaded episode).
//
// The album is joined rather than sought per row (unlike artist_pid, whose COALESCE
// across subtypes no join can serve) because a subquery-valued release_group_pid
// would plan as CORRELATED, which TestLoweredIdentityFieldPlans rejects. It does not
// make that filter indexed: it still plans as SCAN pi with a per-row alb probe.
//
// The release group is joined on the same trade, which makes rg.mbid free and
// collapses the release-group pid column from a correlated subquery to rg.pid.
//
// facet.go's album and releaseGroup specs read alb and rg instead of joining their
// own, so this join cannot be made conditional. itemCountSelect and portable.go's
// identitySelect pay one PK seek for a column they never read.
const itemJoins = ` FROM playable_item pi` + itemSubJoins

// itemSubJoins is itemJoins after its FROM, for a statement that reaches pi through a
// join of its own.
const itemSubJoins = `
	LEFT JOIN track t ON t.item_id = pi.id
	LEFT JOIN book bk ON bk.item_id = pi.id
	LEFT JOIN series srs ON srs.id = bk.series_id
	LEFT JOIN episode ep ON ep.item_id = pi.id
	LEFT JOIN podcast pod ON pod.id = ep.podcast_id
	LEFT JOIN album alb ON alb.id = t.album_id
	LEFT JOIN release_group rg ON rg.id = alb.release_group_id
	LEFT JOIN acquisition acq ON acq.item_id = pi.id
	LEFT JOIN item_file pf ON pf.item_id = pi.id AND pf.role = 'primary'
	LEFT JOIN file f ON f.id = pf.file_id`

// itemEffectiveDurationExpr is the playable duration of one item, in milliseconds,
// given its track row (alias t), primary item_file edge (alias pf) and backing file
// (alias f). A virtual track carved from a shared single-file rip by a .cue sheet plays
// only its window [start_frames, end_frames) within the file, so its duration is that
// window, and a trimmed track (trimApplies) plays its trim; every other item plays the
// whole file. It is reused verbatim by the item read view, the duration_ms query field,
// the maintained rollups, db verify's rollup-drift checks, and the library stats total,
// so display, filter, and aggregates can never disagree. itemFileDurationExpr is the same
// without the trim, for what is said of the file.
//
// The window is stored in CD frames and the file's duration in milliseconds, so both
// branches convert to milliseconds here. The frame delta converts as a unit:
// converting each endpoint and subtracting (end*1000/75 - start*1000/75) truncates
// twice and drifts, because frames 1 and 3 are a 2-frame window, 26 ms truncated,
// but 40 - 13 reports 27.
//
// The 75 is model.FramesPerSecond, spelled out because a SQL string constant cannot
// reference a Go one and stay a constant. It is the CD format's fixed frame rate, so
// it does not drift; see model.FramesToMS, which is this same arithmetic in Go.
//
// The MAX(0, ...) floors the window against a malformed or mismatched cue: if the
// final track's start lies past the file's probed duration (its end is left open, so
// the window falls back to f.duration_ms), the raw subtraction would be negative and
// would corrupt every duration sum. A window of genuinely unknown length (both
// end_frames and f.duration_ms NULL) still yields NULL, since scalar MAX returns NULL
// when any argument is NULL, so it is skipped in a SUM and COALESCEd in the view,
// exactly as before.
const (
	itemEffectiveDurationExpr = itemWindowDurationArm + `WHEN t.trim_essence = f.essence_hash ` +
		`THEN MAX(0, COALESCE(NULLIF(t.trim_end_ms, 0), f.duration_ms) - t.trim_start_ms) ` +
		`ELSE f.duration_ms END`
	itemFileDurationExpr  = itemWindowDurationArm + `ELSE f.duration_ms END`
	itemWindowDurationArm = `CASE WHEN pf.start_frames IS NOT NULL ` +
		`THEN MAX(0, COALESCE((pf.end_frames - pf.start_frames) * 1000 / 75, ` +
		`f.duration_ms - pf.start_frames * 1000 / 75)) `
)

// itemDurationJoins and itemDurationExpr read an item's (pi) duration as its view does:
// a book's timeline total, else its primary edge's effective duration.
const (
	itemDurationJoins = ` LEFT JOIN item_file pf ON pf.item_id = pi.id AND pf.role = 'primary'
	LEFT JOIN file f ON f.id = pf.file_id LEFT JOIN track t ON t.item_id = pi.id LEFT JOIN book bk ON bk.item_id = pi.id`
	itemDurationExpr = `COALESCE(bk.total_duration_ms, ` + itemEffectiveDurationExpr + `)`
)

// itemViewCols is the column list for an item read-view, shared by the plain
// select and the keyset-paginated select (which prepends pi.sort_key). The shared
// artist/album_artist/album/year/genre columns COALESCE the track values with the
// book's author/series/year and the podcast's title so one view shape serves all
// three kinds; the composer pair and the audiobook columns are empty for the
// kinds that lack them, and the podcast columns (season, pub_date with its precision, and the
// episode's own and its show's explicit flags) are empty otherwise. The duration is the
// book's denormalized total_duration_ms (the sum of its parts), then the item's
// effective duration (a virtual track's window or a track's trim, else the primary file's
// whole duration for a downloaded episode or a track), then the feed-declared episode
// duration (an undownloaded episode). The trailing pf.start_frames/pf.end_frames
// expose a virtual track's offset window, and f.sample_rate rides along beside the
// container and codec so a consumer can convert that window to samples.
//
// The six entity-pid columns project the artist/album-artist/album/release-group/
// podcast/series entity pids, sharing their expressions with the matching query fields so
// a projected pid and a pid filter cannot disagree. A book resolves its author for the
// artist pair, NULL for the album pair and its series for the last; an episode is NULL
// for all but the podcast, which is NULL for everything else. The release group is also
// NULL for a track whose album has none. The library pid follows them and is not an
// entity: it reads through the primary file, so it is NULL for a fileless item and
// matches the primary_library query field, which reads the same primary edge; the
// library field matches through any of the item's files.
//
// The six external-identifier columns near the end of the list are the MusicBrainz ids
// and the ISRC (see model.ItemView). The first four read off joined aliases; the artist
// pair is sought per row, reusing itemArtistIDExpr so a projected MBID and a projected
// pid cannot point at different artist rows. These COALESCE to an empty string rather
// than scanning through sql.NullString, which only the pid columns need for model.PID's
// empty value.
// bpm is the one nullable scalar among them: it reads the column straight, since 0 and
// "no tempo stated" are the same thing to every consumer. The primary file's size and
// bitrate, the item's added time and the title, album and album-artist spellings close
// the list, read off rows already joined.
//
// These ride on every item read. BenchmarkQueryPageAtScale puts a 50-item page around
// 0.7 ms, unchanged by the release group (p=0.69 over 5 runs). The identifiers cost
// 689 -> 792 us, 15% over 8 runs: the artist pair adds two per-row probes and the rg
// join removes one, so a row does four where it did three. The library pid costs a
// fifth probe and another 797 -> 842 us, 5.6% over 8 runs (p=0.01). A rowid seek into a
// one-row table is not free, so measure before adding a sixth. The file's size and
// bitrate and the added time cost no probe (606 -> 616 us over 5 interleaved runs, within
// this machine's noise), nor does a book's edition (631 -> 641 us over 3) or a track's (803 and
// 791 us medians over 5). The archive
// reason, last, probes the trash only for an item the trash archived, and a page reads in
// the same 600 us with it as with the plain column (602 and 615 us medians over 5
// interleaved runs). A track's trim and its file's length are read off the same rows.
// The tax also falls on readers that never want the column, since every
// splicer of this list pays it: the playback queue, share's resolve ladders, portable's
// identity selects, and port's export, which discards the library pid outright.
//
// Serving the artist pair from two more joins instead cuts it to two probes but costs
// album_pid its track_album_id seek, which TestLoweredIdentityFieldPlans catches, so a
// column only the projection reads is added as a correlated scalar subquery even though
// the per-row probe is the more expensive half.
//
// The front cover an item resolves is not here. Read per row it walks the art chain, and
// cost a 50-item page 19% where every item holds its own cover and 35% where none does,
// on every reader of the list. ArtFronts answers a page in one call for the reader that
// draws covers, and the members of an album share its rungs there. The entity cards,
// facet buckets and search hits do carry theirs (ArtHash), their readers being the ones
// that draw.
const itemViewCols = `pi.pid, pi.kind, pi.state, pi.title,
	COALESCE(NULLIF(t.artist,''), bk.author, pod.title, ''),
	COALESCE(NULLIF(t.album_artist,''), bk.author, pod.title, ''),
	COALESCE(NULLIF(t.album,''), srs.name, pod.title, ''),
	t.track_no, t.track_total, t.disc_no, t.disc_total, ` + itemYearExpr + `,
	COALESCE(NULLIF(t.genre,''), bk.genre, ''), t.compilation, COALESCE(t.own_compilation, 0), COALESCE(t.artist_sort,''),
	COALESCE(t.composer,''), COALESCE(t.composer_sort,''),
	COALESCE(bk.author_sort,''), COALESCE(bk.narrator,''), COALESCE(srs.name,''),
	COALESCE(bk.series_seq,''), COALESCE(bk.subtitle,''), COALESCE(bk.asin,''), COALESCE(bk.edition,''),
	ep.season, ep.pub_date, COALESCE(ep.pub_date_precision,''), ep.explicit, COALESCE(pod.explicit, 0),
	COALESCE(acq.source_type, pod.source_type, 'local'),
	f.pid, f.path, f.display_path,
	COALESCE(bk.total_duration_ms, ` + itemEffectiveDurationExpr + `, ep.duration_ms),
	f.container, f.codec, f.sample_rate, pf.start_frames, pf.end_frames,
	(SELECT vap.pid FROM artist vap WHERE vap.id = ` + itemArtistIDExpr + `),
	(SELECT vaap.pid FROM artist vaap WHERE vaap.id = ` + itemAlbumArtistIDExpr + `),
	alb.pid, rg.pid, pod.pid, srs.pid,
	(SELECT vlib.pid FROM library vlib WHERE vlib.id = f.library_id),
	COALESCE(NULLIF(t.mbid,''), bk.mbid, ''),
	COALESCE(t.isrc,''),
	COALESCE(NULLIF(alb.mbid,''), bk.mbid, ''),
	COALESCE(rg.mbid,''),
	COALESCE((SELECT vapm.mbid FROM artist vapm WHERE vapm.id = ` + itemArtistIDExpr + `),''),
	COALESCE((SELECT vaapm.mbid FROM artist vaapm WHERE vaapm.id = ` + itemAlbumArtistIDExpr + `),''),
	t.bpm, COALESCE(t.advisory,''), bk.track_total, f.size, f.bitrate, pi.created_at, pi.title_sort, COALESCE(t.album_sort,''),
	COALESCE(t.album_artist_sort,''), COALESCE(t.media,''), COALESCE(rg.original_date,''), ` + itemDateExpr + `, ` + archiveReasonExpr + `,
	CASE WHEN ` + trimApplies + ` THEN t.trim_start_ms END, t.trim_end_ms, f.duration_ms,
	COALESCE(t.label,''), COALESCE(t.catalog_number,''), COALESCE(t.barcode,''), COALESCE(t.country,'')`

const itemSelect = `SELECT ` + itemViewCols + itemJoins

// pageItemSelect prepends the item's sort key so keyset pagination can build the
// next cursor from the last row without a second lookup.
const pageItemSelect = `SELECT pi.sort_key, ` + itemViewCols + itemJoins

const itemCountSelect = `SELECT COUNT(*)` + itemJoins

const fileSelect = `SELECT id, pid, library_id, path, display_path, rel_path, kind, size,
	mtime_ns, content_hash, essence_hash, analyzed_essence, analysis_version,
	container, codec, duration_ms, bitrate, sample_rate, channels, bit_depth,
	scan_state, first_seen, last_seen, staged_name, release_date FROM file`

// fileFactCols reads a file's facts (alias f) in fileFactDests' order, for every read
// returning an ItemFileRef.
const fileFactCols = `f.first_seen, f.size, COALESCE(f.bitrate, 0), COALESCE(f.sample_rate, 0),
	COALESCE(f.channels, 0), COALESCE(f.bit_depth, 0), COALESCE(f.codec, ''), COALESCE(f.container, ''),
	COALESCE(f.duration_ms, 0)`

func fileFactDests(r *model.ItemFileRef) []any {
	return []any{&r.FirstSeen, &r.Size, &r.Bitrate, &r.SampleRate, &r.Channels, &r.BitDepth, &r.Codec, &r.Container,
		&r.DurationMS}
}

// itemViewNulls holds the nullable columns of an item view during a scan.
type itemViewNulls struct {
	trackNo, discNo, year, bpm, dur     sql.NullInt64
	trackTotal, discTotal, partTotal    sql.NullInt64
	compilation                         sql.NullInt64
	season, pubDate, explicit           sql.NullInt64
	podcastExplicit                     sql.NullInt64
	sampleRate, fileSize, bitrate       sql.NullInt64
	startFrames, endFrames              sql.NullInt64
	trimStart, trimEnd, fileDur         sql.NullInt64
	fpid, fdisp, container, codec       sql.NullString
	artistPID, albumArtistPID, albumPID sql.NullString
	releaseGroupPID, podcastPID         sql.NullString
	seriesPID, libraryPID               sql.NullString
	fpath                               []byte
}

// itemViewDests returns the scan destinations for an item view, in itemViewCols
// order, so every reader scans the same row shape.
func itemViewDests(v *model.ItemView, n *itemViewNulls) []any {
	return []any{
		&v.PID, &v.Kind, &v.State, &v.Title,
		&v.Artist, &v.AlbumArtist, &v.Album, &n.trackNo, &n.trackTotal, &n.discNo, &n.discTotal, &n.year, &v.Genre, &n.compilation, &v.OwnCompilation,
		&v.ArtistSort, &v.Composer, &v.ComposerSort,
		&v.AuthorSort, &v.Narrator, &v.Series, &v.SeriesSeq, &v.Subtitle, &v.ASIN, &v.Edition,
		&n.season, &n.pubDate, &v.PubDatePrecision, &n.explicit, &n.podcastExplicit, &v.Source,
		&n.fpid, &n.fpath, &n.fdisp, &n.dur, &n.container, &n.codec, &n.sampleRate,
		&n.startFrames, &n.endFrames,
		&n.artistPID, &n.albumArtistPID, &n.albumPID, &n.releaseGroupPID, &n.podcastPID,
		&n.seriesPID, &n.libraryPID,
		&v.MBID, &v.ISRC, &v.AlbumMBID, &v.ReleaseGroupMBID, &v.ArtistMBID, &v.AlbumArtistMBID,
		&n.bpm, &v.Advisory, &n.partTotal, &n.fileSize, &n.bitrate, &v.CreatedAt, &v.TitleSort, &v.AlbumSort,
		&v.AlbumArtistSort, &v.Media, &v.OriginalDate, &v.Date, &v.ArchiveReason,
		&n.trimStart, &n.trimEnd, &n.fileDur,
		&v.Label, &v.CatalogNumber, &v.Barcode, &v.Country,
	}
}

func (n *itemViewNulls) apply(v *model.ItemView) {
	v.TrackNo = int(n.trackNo.Int64)
	v.TrackTotal = int(n.trackTotal.Int64)
	v.DiscNo = int(n.discNo.Int64)
	v.DiscTotal = int(n.discTotal.Int64)
	v.Year = int(n.year.Int64)
	v.BPM = int(n.bpm.Int64)
	v.PartTotal = int(n.partTotal.Int64)
	v.Compilation = n.compilation.Int64 != 0
	v.Season = int(n.season.Int64)
	v.PubDateNS = n.pubDate.Int64
	if n.explicit.Int64 != 0 {
		v.Advisory = model.AdvisoryExplicit
	}
	v.Explicit = v.Advisory == model.AdvisoryExplicit
	v.PodcastExplicit = n.podcastExplicit.Int64 != 0
	v.DurationMS = n.dur.Int64
	v.FilePID = model.PID(n.fpid.String)
	v.Path = n.fpath
	v.DisplayPath = n.fdisp.String
	v.Container = n.container.String
	v.Codec = n.codec.String
	v.SampleRate = int(n.sampleRate.Int64)
	v.FileSize = n.fileSize.Int64
	v.Bitrate = int(n.bitrate.Int64)
	// Absent entity pids scan as NULL, which NullString maps to "" -> the empty PID.
	v.ArtistPID = model.PID(n.artistPID.String)
	v.AlbumArtistPID = model.PID(n.albumArtistPID.String)
	v.AlbumPID = model.PID(n.albumPID.String)
	v.ReleaseGroupPID = model.PID(n.releaseGroupPID.String)
	v.PodcastPID = model.PID(n.podcastPID.String)
	v.SeriesPID = model.PID(n.seriesPID.String)
	v.LibraryPID = model.PID(n.libraryPID.String)
	// A non-NULL start offset marks the primary edge as a virtual track's window.
	v.Virtual = n.startFrames.Valid
	v.StartFrames = n.startFrames.Int64
	v.EndFrames = n.endFrames.Int64
	v.StartMS = model.FramesToMS(n.startFrames.Int64)
	v.EndMS = model.FramesToMS(n.endFrames.Int64)
	v.FileDurationMS = v.DurationMS
	if n.trimStart.Valid {
		v.Trimmed, v.StartMS, v.EndMS = true, n.trimStart.Int64, n.trimEnd.Int64
		v.FileDurationMS = n.fileDur.Int64
	}
}

func scanItemView(sc rowScanner) (*model.ItemView, error) {
	var v model.ItemView
	var n itemViewNulls
	if err := sc.Scan(itemViewDests(&v, &n)...); err != nil {
		return nil, err
	}
	n.apply(&v)
	return &v, nil
}

// scanPageItem scans a page row: the leading sort key followed by the item view.
func scanPageItem(sc rowScanner) (*model.ItemView, string, error) {
	var v model.ItemView
	var n itemViewNulls
	var sortKey string
	dests := append([]any{&sortKey}, itemViewDests(&v, &n)...)
	if err := sc.Scan(dests...); err != nil {
		return nil, "", err
	}
	n.apply(&v)
	return &v, sortKey, nil
}

func scanFile(sc rowScanner) (*model.File, error) {
	var f model.File
	var essence, analyzedEssence, container, codec sql.NullString
	var analysisVersion, duration, bitrate, sampleRate, channels, bitDepth sql.NullInt64
	if err := sc.Scan(
		&f.ID, &f.PID, &f.LibraryID, &f.Path, &f.DisplayPath, &f.RelPath, &f.Kind, &f.Size,
		&f.MTimeNS, &f.ContentHash, &essence, &analyzedEssence, &analysisVersion,
		&container, &codec, &duration, &bitrate, &sampleRate, &channels, &bitDepth,
		&f.ScanState, &f.FirstSeen, &f.LastSeen, &f.StagedName, &f.ReleaseDate,
	); err != nil {
		return nil, err
	}
	f.EssenceHash = essence.String
	f.AnalyzedEssence = analyzedEssence.String
	f.AnalysisVersion = int(analysisVersion.Int64)
	f.Container = container.String
	f.Codec = codec.String
	f.DurationMS = duration.Int64
	f.Bitrate = int(bitrate.Int64)
	f.SampleRate = int(sampleRate.Int64)
	f.Channels = int(channels.Int64)
	f.BitDepth = int(bitDepth.Int64)
	return &f, nil
}

func scanLibrary(sc rowScanner) (*model.Library, error) {
	var lib model.Library
	var mode, media string
	if err := sc.Scan(&lib.ID, &lib.PID, &lib.Root, &lib.DisplayRoot, &mode, &media, &lib.Profile, &lib.ReadOnly, &lib.FolderFallback, &lib.CreatedAt); err != nil {
		return nil, err
	}
	lib.Mode = model.Mode(mode)
	lib.Media = model.MediaType(media)
	return &lib, nil
}

const librarySelect = "SELECT id, pid, root, display_root, mode, media, profile, read_only, folder_fallback, created_at FROM library"

func libraryByRootTx(ctx context.Context, q queryer, root []byte) (*model.Library, error) {
	return libraryByRootDB(ctx, q, root)
}

// libraryByRootDB finds a library by root, byte-exact first and then by the
// platform's own path rule. The exact match stays primary because a POSIX root can
// hold bytes that are not valid UTF-8, where raw bytes are the only safe identity;
// the fold only runs on a miss, and only where pathx.FoldsCase says path comparison
// is case-insensitive anyway.
//
// It exists because the CLI's --library resolver already folds (pathx.SamePath), so
// a byte-exact store left the two layers disagreeing: on Windows, re-registering
// C:\Music as c:\Music inserted a second library row over one tree. Libraries number
// in the single digits, so the miss path scans them rather than earning an index or a
// normalized column, and no DDL changes.
//
// A fold hit means "same library, different spelling", and the caller must keep the
// stored spelling: every file.path was built by joining it with rel_path, and
// LoadScopedFileIndex selects a scan's rows with a raw byte-range prefix over it.
// RelocateLibraryRoot is the supported way to change a root, and it rewrites those
// paths to match.
func libraryByRootDB(ctx context.Context, q queryer, root []byte) (*model.Library, error) {
	lib, err := scanLibrary(q.QueryRowContext(ctx, librarySelect+" WHERE root = ?", root))
	if err == nil {
		return lib, nil
	}
	if err != sql.ErrNoRows {
		return nil, err
	}
	if !pathx.FoldsCase {
		return nil, nil
	}
	libs, err := librariesDB(ctx, q)
	if err != nil {
		return nil, err
	}
	for _, l := range libs {
		if pathx.SamePath(string(l.Root), string(root)) {
			return l, nil
		}
	}
	return nil, nil
}

// librariesDB lists every library row, for the fold-match scan above.
func librariesDB(ctx context.Context, q queryer) ([]*model.Library, error) {
	rows, err := q.QueryContext(ctx, librarySelect+" ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Library
	for rows.Next() {
		lib, err := scanLibrary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, lib)
	}
	return out, rows.Err()
}

func fileByPathTx(ctx context.Context, q queryer, path []byte) (*model.File, error) {
	return fileByPathDB(ctx, q, path)
}

// fileByPathDB finds a file by its raw path bytes, with no case fold, unlike the
// library lookup above. A stored file path is normally not user-typed: it descends
// from one canonical library root, which EnsureLibrary pins to its first-registered
// spelling and scan.Scan re-anchors a sub-path onto, and the walker supplies the real
// on-disk casing of every component beneath it.
//
// Two residuals on Windows, both of which read as a new file and leave a duplicate row
// the audit's path_conflict check reports. A case-only rename of a deep component is
// not recognized, because the essence re-link that would catch it is gated on the old
// path no longer existing (fileByEssenceGoneTx) and the old path still resolves.
// And a scan sub-path re-spells whatever lies below the root: scan.Scan canonicalizes
// the root prefix only, so `--sub-path C:\Music\someartist` against a stored
// SomeArtist walks and stores the typed casing. Canonicalizing that would mean
// resolving each component's real on-disk name, which is the cost the fold deliberately
// avoids paying.
func fileByPathDB(ctx context.Context, q queryer, path []byte) (*model.File, error) {
	f, err := scanFile(q.QueryRowContext(ctx, fileSelect+" WHERE path = ?", path))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return f, err
}

// insertFileRow adds the row of a file the catalog has none for. A file put back from the trash, by a
// restore or by hand, came in with the import that had brought it (file.imported_at).
func insertFileRow(ctx context.Context, tx *sql.Tx, libraryID int64, pid model.PID, f model.File, ids artistIDLists, now int64) (int64, error) {
	r, err := tx.ExecContext(ctx, `INSERT INTO file
		(pid, library_id, path, display_path, rel_path, kind, size, mtime_ns,
		 content_hash, essence_hash, container, codec, duration_ms, bitrate,
		 sample_rate, channels, bit_depth, scan_state, artist_mbids, album_artist_mbids, first_seen, last_seen, staged_name, release_date,
		 imported_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,
			COALESCE((SELECT t.imported_at FROM trash t WHERE t.essence_hash = ? AND t.restored_at IS NULL
				ORDER BY t.orig_path = ? DESC, t.trashed_at DESC LIMIT 1), 0))`,
		string(pid), libraryID, f.Path, f.DisplayPath, f.RelPath, string(f.Kind), f.Size, f.MTimeNS,
		f.ContentHash, nullStr(f.EssenceHash), nullStr(f.Container), nullStr(f.Codec),
		nullInt64(f.DurationMS), nullInt(f.Bitrate), nullInt(f.SampleRate), nullInt(f.Channels),
		nullInt(f.BitDepth), scanStateOr(f.ScanState), ids.artist, ids.albumArtist, now, now, f.StagedName, f.ReleaseDate,
		nullStr(f.EssenceHash), f.Path)
	if err != nil {
		return 0, err
	}
	id, err := r.LastInsertId()
	if err != nil || f.EssenceHash == "" {
		return id, err
	}
	// The audio is cataloged again, which ends the record its last file left.
	if _, err := tx.ExecContext(ctx, "DELETE FROM removed_file WHERE essence_hash = ?", f.EssenceHash); err != nil {
		return 0, err
	}
	return id, valuesBackTx(ctx, tx, id, f.EssenceHash)
}

// updateFileRow refreshes a file's mutable columns from a read of it (including path, so it
// serves both the rescan/retag and the essence re-link paths), which pays a read the file
// was owed. library_id is left unchanged. changed says the read found other bytes than the
// row's, which ends what the catalog remembers of the tags it wrote.
func updateFileRow(ctx context.Context, tx *sql.Tx, id int64, f model.File, ids artistIDLists, changed bool, now int64) error {
	if changed {
		if _, err := tx.ExecContext(ctx, "DELETE FROM file_credit_taken WHERE file_id = ?", id); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE file SET
		path=?, display_path=?, rel_path=?, kind=?, size=?, mtime_ns=?, reread=0,
		content_hash=?, essence_hash=?, container=?, codec=?, duration_ms=?,
		bitrate=?, sample_rate=?, channels=?, bit_depth=?, scan_state=?,
		artist_mbids=?, album_artist_mbids=?, last_seen=?, staged_name=?, release_date=?,
		release_date_was=CASE WHEN ? THEN NULL ELSE release_date_was END
		WHERE id=?`,
		f.Path, f.DisplayPath, f.RelPath, string(f.Kind), f.Size, f.MTimeNS,
		f.ContentHash, nullStr(f.EssenceHash), nullStr(f.Container), nullStr(f.Codec),
		nullInt64(f.DurationMS), nullInt(f.Bitrate), nullInt(f.SampleRate), nullInt(f.Channels),
		nullInt(f.BitDepth), scanStateOr(f.ScanState), ids.artist, ids.albumArtist, now, f.StagedName, f.ReleaseDate, changed, id)
	return err
}

// factsMoved reports whether a read states one of a file's facts otherwise than its row
// held it: the ones fileFactCols reads, less the size and the first sighting, which only
// new bytes or a new row move.
func factsMoved(was *model.File, read model.File) bool {
	return was.DurationMS != read.DurationMS || was.Codec != read.Codec || was.Container != read.Container ||
		was.Bitrate != read.Bitrate || was.SampleRate != read.SampleRate || was.Channels != read.Channels ||
		was.BitDepth != read.BitDepth
}

// The prefixes identity.BookKey puts on a book key anchored to a strong identifier. Both
// are emitted in the canonical form the catalog stores: an ASIN lowercased, an ISBN run
// through identity.ISBNKey.
const (
	bookASINKeyPrefix = "asin:"
	bookISBNKeyPrefix = "isbn:"
)

// The shape of a heuristic book key: the prefix, then the author, title, and edition
// match keys joined by the separator, the last segment empty for a book with no edition.
const (
	bookKeyPrefix = "book:"
	bookKeySep    = '\x1f'
)

// bookAdoptKey is the descriptive evidence an ASIN adoption corroborates against: the
// author and title the arriving file states. Zero for a track, which never adopts. The rest is
// where the file is and its number, placed when it states one (adoptBookItemGivenIdentTx).
type bookAdoptKey struct {
	author, title string
	path          []byte
	libraryID     int64
	position      int
	placed        bool
}

// adoptBookItemByIdentTx resolves the book item already holding the strong identifier a
// key is built on, returning 0 when none does. It is the item-scoped twin of
// adoptEntityByMBIDTx: BookEnrichment fills book.asin and book.isbn without moving the
// item's identity_key, so a part that later arrives tagged with one computes a key no row
// has and forks a second book.
//
// The ISBN arm compares book.isbn_key rather than the raw column, since identity.BookKey
// strips an ISBN's separators and the column keeps them.
//
// Unlike the entity version it corroborates, because these identifiers arrive in tags
// anyone can write and this join links the file as a part, moving total_duration_ms, the
// part ordering and the lock overlay with it. The author must agree, and the title too
// unless the standing title is locked, which means it no longer describes what its files
// say. Undoing a wrong adoption means retagging and rescanning; detach is album-member
// scoped and will not split a part back out.
//
// It writes nothing, so there is no delta and no forward re-key, and the lowest
// corroborating id wins a tie with a warn for audit.
func adoptBookItemByIdentTx(ctx context.Context, tx *sql.Tx, log logger, identityKey string, k bookAdoptKey) (int64, error) {
	var column, ident, label string
	switch {
	case strings.HasPrefix(identityKey, bookASINKeyPrefix):
		column, ident, label = "b.asin COLLATE NOCASE", strings.TrimPrefix(identityKey, bookASINKeyPrefix), "asin"
	case strings.HasPrefix(identityKey, bookISBNKeyPrefix):
		column, ident, label = "b.isbn_key", strings.TrimPrefix(identityKey, bookISBNKeyPrefix), "isbn"
	}
	if ident == "" {
		if id, err := adoptBookItemByEditionTx(ctx, tx, identityKey); err != nil || id != 0 {
			return id, err
		}
		return adoptBookItemGivenIdentTx(ctx, tx, identityKey, k)
	}
	rows, err := tx.QueryContext(ctx, `SELECT b.item_id, b.author, pi.title
		FROM book b JOIN playable_item pi ON pi.id = b.item_id
		WHERE `+column+` = ? ORDER BY b.item_id`, ident)
	if err != nil {
		return 0, err
	}
	type holder struct {
		id            int64
		author, title string
	}
	var holders []holder
	for rows.Next() {
		var h holder
		if err := rows.Scan(&h.id, &h.author, &h.title); err != nil {
			rows.Close()
			return 0, err
		}
		holders = append(holders, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var ids []int64
	for _, h := range holders {
		if identity.MatchKey(h.author) != identity.MatchKey(k.author) {
			continue
		}
		if identity.MatchKey(h.title) != identity.MatchKey(k.title) {
			locked, err := fieldLockedTx(ctx, tx, h.id, "title")
			if err != nil {
				return 0, err
			}
			if !locked {
				continue
			}
		}
		ids = append(ids, h.id)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if len(ids) > 1 {
		log.Warn("scan: book identifier held by more than one matching book; adopting the lowest",
			label, ident, "adopted", ids[0], "other", ids[1])
	}
	return ids[0], nil
}

// adoptBookItemByEditionTx is the edition arm of adoptBookItemByIdentTx. An edition can
// sit in book.edition while the stored key stays edition-less: an edit that never reached
// disk, or a file tagged before the reader knew the EDITION key. A rescan of that file
// computes the key with the edition segment, which matches nothing, and would fork. The
// book keyed by the same author and title with no edition segment is adopted when its
// column folds to the same edition, since that row already describes itself as this
// edition; any other edition is a different book. Like the identifier arms it writes
// nothing, so the file keeps adopting until a write-back re-anchors the key.
func adoptBookItemByEditionTx(ctx context.Context, tx *sql.Tx, identityKey string) (int64, error) {
	if !strings.HasPrefix(identityKey, bookKeyPrefix) {
		return 0, nil
	}
	i := strings.LastIndexByte(identityKey, bookKeySep)
	if i < 0 || i == len(identityKey)-1 {
		return 0, nil
	}
	var id int64
	var edition string
	err := tx.QueryRowContext(ctx, `SELECT b.item_id, COALESCE(b.edition,'') FROM book b
		JOIN playable_item pi ON pi.id = b.item_id
		WHERE pi.kind = 'book' AND pi.identity_key = ?`, identityKey[:i+1]).Scan(&id, &edition)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if identity.MatchKey(edition) != identityKey[i+1:] {
		return 0, nil
	}
	return id, nil
}

// adoptBookItemGivenIdentTx is the other way round: a part that states no identifier, for a book of
// its author, title and edition that is keyed by an ASIN or an ISBN the catalog was given and a tag
// write put in the parts there were, as the enrichment pass does. One the book's own files stated
// makes it another edition than one of none. A part new to the book has to be in its folder with a
// number none there has, or it is of another recording.
func adoptBookItemGivenIdentTx(ctx context.Context, tx *sql.Tx, identityKey string, k bookAdoptKey) (int64, error) {
	i := strings.LastIndexByte(identityKey, bookKeySep)
	if !strings.HasPrefix(identityKey, bookKeyPrefix) || i < 0 {
		return 0, nil
	}
	var id int64
	err := queryEach(ctx, tx, `SELECT b.item_id, b.author, pi.title, COALESCE(b.edition, '') FROM playable_item pi JOIN book b ON b.item_id = pi.id
		JOIN field_provenance fp ON fp.item_id = pi.id AND fp.field = CASE substr(pi.identity_key, 1, 5) WHEN 'asin:' THEN 'asin' ELSE 'isbn' END AND fp.source <> 'tag'
		WHERE pi.kind = 'book' AND (pi.identity_key >= 'asin:' AND pi.identity_key < 'asin;' OR pi.identity_key >= 'isbn:' AND pi.identity_key < 'isbn;')
		ORDER BY b.item_id`, nil, func(scan func(...any) error) error {
		var held int64
		var author, title, edition string
		if err := scan(&held, &author, &title, &edition); err != nil {
			return err
		}
		if id == 0 && identity.MatchKey(author) == identity.MatchKey(k.author) && identity.MatchKey(title) == identity.MatchKey(k.title) && identity.MatchKey(edition) == identityKey[i+1:] {
			id = held
		}
		return nil
	})
	if err != nil || id == 0 {
		return 0, err
	}
	var root []byte
	if err := tx.QueryRowContext(ctx, "SELECT root FROM library WHERE id = ?", k.libraryID).Scan(&root); err != nil {
		return 0, err
	}
	holds, beside, taken := false, false, false
	err = queryEach(ctx, tx, `SELECT f.path, jf.position FROM item_file jf JOIN file f ON f.id = jf.file_id
		WHERE jf.item_id = ? AND jf.role IN ('primary', 'part')`, []any{id}, func(scan func(...any) error) error {
		var path []byte
		var position int
		if err := scan(&path, &position); err != nil {
			return err
		}
		if string(path) == string(k.path) {
			holds = true
			return nil
		}
		beside = beside || pathx.SamePath(identity.AlbumFolder(string(root), string(path)), identity.AlbumFolder(string(root), string(k.path)))
		taken = taken || !k.placed || position == k.position
		return nil
	})
	if err != nil || !holds && (!beside || taken) {
		return 0, err
	}
	return id, nil
}

// upsertItem finds-or-creates the logical item, returning its id, pid, whether it
// was created, and whether an existing item's state transitioned (e.g. missing ->
// present when a file is restored) so the caller can emit a change_log delta for the
// transition even when the audio content is unchanged. prior is the title and spelling
// an existing item held before this write replaced them, which is how a scan put tells a
// re-derived title from an unchanged one. The item's sort key is computed here from the
// title and its spelling (itemSortKey), never taken from the caller.
//
// A book whose key matches nothing gets a second look by its strong identifier, so an
// enrichment-derived ASIN or ISBN joins the standing book rather than forking a new one,
// and by its edition column for the same reason. See adoptBookItemByIdentTx. A non-nil
// known is the put's earlier resolution of the key (resolvedItem), used in its place.
// releaseYear is the track's or book's year, 0 for an episode, kept on the item row for
// the newest list; it rides on the row's write rather than costing a statement of its own.
func upsertItem(ctx context.Context, tx *sql.Tx, log logger, item model.PlayableItem, releaseYear int, adopt bookAdoptKey, now int64, preferredPID model.PID, known *resolvedItem) (id int64, pid model.PID, created, stateChanged bool, prior itemTitle, err error) {
	key := itemSortKey(item.Title, item.TitleSort)
	if item.IdentityKey != "" {
		var rid int64
		var rpid, curState string
		var cur itemTitle
		var qerr error
		const cols = "SELECT id, pid, state, title, title_sort FROM playable_item"
		switch {
		case known != nil && known.id != 0:
			qerr = tx.QueryRowContext(ctx, cols+" WHERE id = ?", known.id).Scan(&rid, &rpid, &curState, &cur.title, &cur.sort)
		case known != nil:
			qerr = sql.ErrNoRows
		default:
			qerr = tx.QueryRowContext(ctx, cols+" WHERE kind = ? AND identity_key = ?",
				string(item.Kind), item.IdentityKey).Scan(&rid, &rpid, &curState, &cur.title, &cur.sort)
		}
		if known == nil && errors.Is(qerr, sql.ErrNoRows) && item.Kind == model.KindBook {
			adopted, aerr := adoptBookItemByIdentTx(ctx, tx, log, item.IdentityKey, adopt)
			if aerr != nil {
				return 0, "", false, false, itemTitle{}, aerr
			}
			if adopted != 0 {
				qerr = tx.QueryRowContext(ctx, cols+" WHERE id = ?", adopted).Scan(&rid, &rpid, &curState, &cur.title, &cur.sort)
			}
		}
		switch {
		case qerr == nil:
			if _, uerr := tx.ExecContext(ctx,
				"UPDATE playable_item SET title=?, title_sort=?, sort_key=?, title_key=?, state=?, archive_reason='', release_year=?, updated_at=? WHERE id=?",
				item.Title, item.TitleSort, key, model.SortKey(item.Title), string(item.State), releaseYear, now, rid); uerr != nil {
				return 0, "", false, false, itemTitle{}, uerr
			}
			return rid, model.PID(rpid), false, curState != string(item.State), cur, nil
		case !errors.Is(qerr, sql.ErrNoRows):
			return 0, "", false, false, itemTitle{}, qerr
		}
	}
	// A new item mints a fresh PID, unless a rebuild supplied a valid, unclaimed
	// preferred PID (from a WAXBIN_ITEM_PID tag) to restore the original identity.
	// Identity stays essence-first: the tag is only a hint, so any conflict (invalid,
	// or already taken by another item, e.g. a copied file or a wrong-kind or stale tag)
	// falls back to a fresh PID.
	newPID := model.NewPID()
	if preferredPID != "" && preferredPID.Valid() {
		var taken int
		if terr := tx.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM playable_item WHERE pid = ?)", string(preferredPID)).Scan(&taken); terr != nil {
			return 0, "", false, false, itemTitle{}, terr
		}
		if taken == 0 {
			newPID = preferredPID
		}
	}
	r, ierr := tx.ExecContext(ctx, `INSERT INTO playable_item
		(pid, kind, state, title, title_sort, sort_key, title_key, identity_key, release_year, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		string(newPID), string(item.Kind), string(item.State), item.Title, item.TitleSort, key, model.SortKey(item.Title),
		nullStr(item.IdentityKey), releaseYear, now, now)
	if ierr != nil {
		return 0, "", false, false, itemTitle{}, ierr
	}
	rid, ierr := r.LastInsertId()
	if ierr != nil {
		return 0, "", false, false, itemTitle{}, ierr
	}
	return rid, newPID, true, false, itemTitle{}, nil
}

func upsertTrack(ctx context.Context, tx *sql.Tx, itemID int64, tr model.Track) error {
	// A song's fields are asked for by its two ids, so a lookup nobody answered is asked again
	// once it gains one.
	if _, err := tx.ExecContext(ctx, `DELETE FROM entity_enrichment WHERE entity_id = ?1 AND entity_type = ?2 AND matched = 0
		AND EXISTS (SELECT 1 FROM track WHERE item_id = ?1 AND (?3 <> '' AND COALESCE(isrc, '') <> ?3 OR ?4 <> '' AND COALESCE(mbid, '') <> ?4 COLLATE NOCASE))`,
		itemID, enrichEntityFields, tr.ISRC, tr.MBID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO track
		(item_id, artist, artist_sort, artist_sort_key, album, album_sort, album_artist, album_artist_sort,
		 composer, composer_sort, composer_sort_key, comment, track_no, track_total, disc_no, disc_total,
		 date, bpm, genre, compilation, advisory, isrc, mbid, media, label, barcode, catalog_number, country, original_date)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(item_id) DO UPDATE SET
			artist=excluded.artist, artist_sort=excluded.artist_sort,
			artist_sort_key=excluded.artist_sort_key, album=excluded.album, album_sort=excluded.album_sort,
			album_artist=excluded.album_artist, album_artist_sort=excluded.album_artist_sort,
			composer=excluded.composer,
			composer_sort=excluded.composer_sort, composer_sort_key=excluded.composer_sort_key,
			comment=excluded.comment, track_no=excluded.track_no, track_total=excluded.track_total,
			disc_no=excluded.disc_no, disc_total=excluded.disc_total, date=excluded.date, bpm=excluded.bpm,
			genre=excluded.genre, compilation=excluded.compilation, advisory=excluded.advisory, isrc=excluded.isrc, mbid=excluded.mbid,
			media=excluded.media, label=excluded.label, barcode=excluded.barcode,
			catalog_number=excluded.catalog_number, country=excluded.country, original_date=excluded.original_date`,
		itemID, tr.Artist, tr.ArtistSort, artistSortKey(tr), tr.Album, tr.AlbumSort, tr.AlbumArtist,
		tr.AlbumArtistSort, tr.Composer, tr.ComposerSort, composerSortKey(tr), tr.Comment,
		nullInt(tr.TrackNo), nullInt(tr.TrackTotal), nullInt(tr.DiscNo), nullInt(tr.DiscTotal),
		model.DateOf(tr.Date, tr.Year), nullInt(tr.BPM), tr.Genre, boolInt(tr.Compilation), string(tr.Advisory), tr.ISRC, nullStr(tr.MBID),
		tr.Media, tr.Label, tr.Barcode, tr.CatalogNumber, tr.Country, tr.OriginalDate)
	if err != nil {
		return err
	}
	return writeComposersTx(ctx, tx, itemID, tr.Composer)
}

// linkPrimaryFile makes fileID the primary file of itemID and detaches it from
// any other item, in ANY role. It returns the ids of items that previously held
// this file (other than itemID), so the caller can delete items left with no files
// or promote a new primary. Detaching every role matters because a file can be a
// multi-file book's 'part' edge; re-keying it to a track must not leave that edge
// dangling (the file attached to both the book and the track).
//
// It also drops the item's own primary edge if one is left. PutScannedTrack demotes a
// standing primary to an alternate before it gets here, so that arm only matters for a
// row that is no longer a whole-file primary of a live file.
func linkPrimaryFile(ctx context.Context, tx *sql.Tx, itemID, fileID int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT DISTINCT item_id FROM item_file WHERE file_id = ? AND item_id <> ?",
		fileID, itemID)
	if err != nil {
		return nil, err
	}
	var prev []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		prev = append(prev, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	// Drop every edge of this file (anywhere it is attached) plus this item's own
	// existing primary, then re-insert it as this item's primary.
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM item_file WHERE file_id = ? OR (item_id = ? AND role = 'primary')",
		fileID, itemID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO item_file(item_id, file_id, role, position) VALUES (?, ?, 'primary', 0)",
		itemID, fileID); err != nil {
		return nil, err
	}
	return prev, settleClockTx(ctx, tx, itemID)
}

// linkVirtualTrackFile attaches the shared file to a virtual-track item as its
// primary edge, carrying the [startFrames, endFrames) offset window, WITHOUT
// detaching the file from its sibling virtual tracks and WITHOUT deleting an item
// left with no files. This is the deliberate departure from linkPrimaryFile's
// single-owner detach: one file backs every virtual track of a single-file rip, so
// the normal path would rip the edge out from under the siblings and delete them. It
// replaces only this item's own primary edge and no-ops when that edge already
// carries the same file and window, so a rescan of an unchanged rip stays silent. It
// reports whether it changed the edge. startFrames is stored verbatim (0 for the
// first track is a real value, and its non-NULL presence is what marks the edge
// virtual); endFrames is stored NULL when 0.
//
// An endFrames of 0 is therefore a sentinel meaning "runs to the end of the file",
// not a length: an empty [n, n) window is unrepresentable here by construction, and
// passing one would read back as the whole file. The caller owes it a non-empty
// window or an open end; meta's Carve drops a cue track the next one starts on top
// of for exactly this reason.
func linkVirtualTrackFile(ctx context.Context, tx *sql.Tx, itemID, fileID, startFrames, endFrames int64) (bool, error) {
	var curFile int64
	var curStart, curEnd sql.NullInt64
	err := tx.QueryRowContext(ctx,
		"SELECT file_id, start_frames, end_frames FROM item_file WHERE item_id = ? AND role = 'primary'", itemID).
		Scan(&curFile, &curStart, &curEnd)
	switch {
	case err == nil:
		if curFile == fileID && curStart.Valid && curStart.Int64 == startFrames &&
			curEnd.Valid == (endFrames != 0) && curEnd.Int64 == endFrames {
			return false, nil // unchanged
		}
	case err != sql.ErrNoRows:
		return false, err
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM item_file WHERE item_id = ? AND (role = 'primary' OR file_id = ?)", itemID, fileID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO item_file(item_id, file_id, role, position, start_frames, end_frames) VALUES (?,?,'primary',0,?,?)",
		itemID, fileID, startFrames, nullInt64(endFrames)); err != nil {
		return false, err
	}
	return true, nil
}

// itemHasAnyFile reports whether an item still has any backing file.
func itemHasAnyFile(ctx context.Context, tx *sql.Tx, itemID int64) (bool, error) {
	var exists int
	err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM item_file WHERE item_id = ?)", itemID).Scan(&exists)
	return exists == 1, err
}

// deleteItemCascade removes an item (and, via FK cascade, its track, edges, and
// item_genre links), returning its pid for the change_log. The FTS row is keyed
// by rowid with no foreign key, so it is removed explicitly to avoid a stale
// search hit pointing at a deleted item. The playlists and queues the cascade
// takes entries from are settled (entryHolders): here, or by the caller once for a
// loop of deletes when it passes a batch.
func deleteItemCascade(ctx context.Context, tx *sql.Tx, itemID int64, batch *entryHolders) (model.PID, error) {
	var pid model.PID
	if err := tx.QueryRowContext(ctx, "SELECT pid FROM playable_item WHERE id = ?", itemID).Scan(&pid); err != nil {
		return "", err
	}
	var own entryHolders
	if batch == nil {
		batch = &own
	}
	if err := batch.addTx(ctx, tx, "item_id = ?", itemID); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM search_fts WHERE rowid = ?", itemID); err != nil {
		return "", err
	}
	// entity_enrichment is polymorphic (no FK cascade). A book's marker, a track's
	// lyrics marker, and the fields walk's are all keyed by the item id, so drop them
	// here. Because playable_item.id is not AUTOINCREMENT, a reused rowid could
	// otherwise inherit a stale "already enriched" marker and skip a new book, or skip
	// lyrics or fields for a new track. Artist and release-group markers have no delete
	// path here; the merge primitive and the orphan sweep own their cleanup.
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM entity_enrichment WHERE entity_type IN ('book','lyrics','fields') AND entity_id = ?", itemID); err != nil {
		return "", err
	}
	// art_map is polymorphic too, and a reused rowid would inherit the old item's cover
	// the same way. An item's own art sits under the track slot (a track or a book) or
	// the episode slot; the kind is not loaded here, so clear both.
	for _, slot := range []string{"track", "episode"} {
		if err := deleteEntityArtTx(ctx, tx, slot, itemID); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM playable_item WHERE id = ?", itemID); err != nil {
		return "", err
	}
	return pid, own.settleTx(ctx, tx)
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// normMBID canonicalizes a MusicBrainz id for the column: trimmed and lowercased.
// The identity keys already lowercase (identity.ArtistKey and its siblings) while
// model.IsMBID accepts either case, so a column written verbatim can hold a spelling
// no key ever computes and no probe comparing with a bare = ever finds. Folding on
// write instead of on read keeps the partial mbid indexes usable and lets the
// duplicate finders group on the column directly. A UUID's canonical form is
// lowercase, so nothing is lost.
func normMBID(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func nullInt(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

func nullInt64(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func scanStateOr(s model.ScanState) string {
	if s == "" {
		return string(model.ScanIndexed)
	}
	return string(s)
}
