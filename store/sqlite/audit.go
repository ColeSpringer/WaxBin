package sqlite

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file implements the audit.Store port: read-only quality queries that feed
// the auditor. Each returns raw candidate data; the audit package turns it into
// severity-ranked findings (and, for duplicates, merge suggestions).

// DuplicateArtists finds artist entities that likely should be one: they share an
// MBID (an enrichment collision left for the merge primitive) or their names fold to the
// same collation key ("Beatles" vs "The Beatles"), which the match-key dedup keeps apart.
// The names are compared, not the sort keys, which a sort spelling moves. One nothing credits is
// left out: an edit left it so, for its items to be credited back to.
func (s *Store) DuplicateArtists(ctx context.Context) ([]model.DuplicateSet, error) {
	byMBID, err := s.artistDupSets(ctx, "mbid", model.ReasonSharedMBID)
	if err != nil {
		return nil, err
	}
	bySort, err := s.artistDupSets(ctx, "name_key", model.ReasonSameCollationKey)
	if err != nil {
		return nil, err
	}
	return append(byMBID, bySort...), nil
}

// The duplicate sets count their members' live tracks (liveMembers) rather than reading
// the rollups, which trail a running scan until its next settle, so the member backing the
// most tracks leads its set (the survivor a merge keeps) whatever a scan has left pending.
const (
	artistLiveTracks = `(SELECT COUNT(DISTINCT t.item_id) FROM track t ` + liveMembers + ` WHERE t.artist_id = e.id)`
	genreLiveTracks  = `(SELECT COUNT(DISTINCT ig.item_id) FROM item_genre ig ` + liveGenreMembers + ` WHERE ig.genre_id = e.id)`
)

func (s *Store) artistDupSets(ctx context.Context, col string, reason model.DuplicateReason) ([]model.DuplicateSet, error) {
	credited := func(artist string) string {
		return "(" + itemsBy(artist) + " OR EXISTS (SELECT 1 FROM item_contributor dc WHERE dc.artist_id = " + artist + "))"
	}
	q := `SELECT e.` + col + `, e.pid, e.name, ` + artistLiveTracks + ` AS n
		FROM artist e
		WHERE e.` + col + ` IN (
			SELECT d.` + col + ` FROM artist d
			WHERE d.` + col + ` IS NOT NULL AND d.` + col + ` <> '' AND ` + credited("d.id") + `
			GROUP BY d.` + col + ` HAVING COUNT(*) > 1) AND ` + credited("e.id") + `
		ORDER BY e.` + col + `, n DESC, e.pid`
	return s.scanDupSets(ctx, q, model.MergeArtist, reason)
}

// DuplicateGenres finds genre/mood entities within one facet that share a
// collation sort key but were kept apart by a differing match key.
func (s *Store) DuplicateGenres(ctx context.Context) ([]model.DuplicateSet, error) {
	q := `SELECT e.facet || char(31) || e.sort_key, e.pid, e.name, ` + genreLiveTracks + ` AS n
		FROM genre e
		WHERE e.facet || char(31) || e.sort_key IN (
			SELECT facet || char(31) || sort_key FROM genre GROUP BY 1 HAVING COUNT(*) > 1)
		ORDER BY 1, n DESC, e.pid`
	return s.scanDupSets(ctx, q, model.MergeGenre, model.ReasonSameCollationKey)
}

// DuplicateAlbums finds album entities that share a MusicBrainz release id, and ones
// that carry one title under one album artist (albumNameDupSets). A name set leaves out
// the albums an id set would merge away, so no two findings name one loser and acting on
// one never strands the other; a pair found both ways is reported once, by its id.
func (s *Store) DuplicateAlbums(ctx context.Context) ([]model.DuplicateSet, error) {
	// Order each group by track count DESC so scanDupSets picks the album with the
	// most tracks as the survivor (re-pointing the fewest tracks), matching the
	// "survivor = most tracks" contract the artist/genre queries honor.
	byMBID, err := s.scanDupSets(ctx, effectiveMBIDDupQuery("album", fmt.Sprintf(liveAlbumMembers, "k.id"), "1"),
		model.MergeAlbum, model.ReasonSharedMBID)
	if err != nil {
		return nil, err
	}
	byName, err := s.albumNameDupSets(ctx)
	if err != nil {
		return nil, err
	}
	merged := map[model.PID]bool{}
	for _, set := range byMBID {
		for _, m := range set.Members[1:] {
			merged[m.PID] = true
		}
	}
	for _, set := range byName {
		set.Members = slices.DeleteFunc(set.Members, func(m model.DuplicateMember) bool { return merged[m.PID] })
		if len(set.Members) > 1 {
			byMBID = append(byMBID, set)
		}
	}
	return byMBID, nil
}

// albumNameDupSets groups albums by their release group's primary artist and their
// folded title, across name-keyed and id-keyed groups alike, which is what an album split
// across folders, or tagged in part, looks like. Albums carrying different MusicBrainz ids,
// of the release or of its group, are different releases of one name (an artist's two
// "Greatest Hits"), so a group is split into sets that never hold two ids: each album, the
// largest first, joins the first set it does not conflict with. A set's first member is
// its largest. Size counts live members only, and an album holding none is left out.
// Merging a pair by name lasts only until a scan re-derives the members' keys
// (MergeEntities).
func (s *Store) albumNameDupSets(ctx context.Context) ([]model.DuplicateSet, error) {
	q := `SELECT pid, title, artist_key, mb, rg_mb, n FROM (
		SELECT al.pid, al.title, ar.match_key AS artist_key,
			COALESCE(NULLIF(al.mbid,''), CASE WHEN al.match_key LIKE 'mbid:%' THEN substr(al.match_key, 6) END, '') AS mb,
			COALESCE(NULLIF(rg.mbid,''), CASE WHEN rg.match_key LIKE 'mbid:%' THEN substr(rg.match_key, 6) END, '') AS rg_mb,
			` + fmt.Sprintf(liveAlbumMembers, "al.id") + ` AS n
		FROM album al
		JOIN release_group rg ON rg.id = al.release_group_id
		JOIN artist ar ON ar.id = rg.primary_artist_id)
		WHERE n > 0
		ORDER BY n DESC, pid`
	rows, err := s.rdb().QueryContext(ctx, q)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, "store.audit", err)
	}
	defer rows.Close()
	type album struct {
		member     model.DuplicateMember
		mbid, rgMB string
	}
	conflicts := func(a, b album) bool {
		return (a.mbid != "" && b.mbid != "" && a.mbid != b.mbid) ||
			(a.rgMB != "" && b.rgMB != "" && a.rgMB != b.rgMB)
	}
	groups := map[string][][]album{}
	var order []string
	for rows.Next() {
		var a album
		var pid, artistKey string
		if err := rows.Scan(&pid, &a.member.Name, &artistKey, &a.mbid, &a.rgMB, &a.member.TrackCount); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, "store.audit", err)
		}
		a.member.PID = model.PID(pid)
		title := identity.TitleKey(a.member.Name)
		if artistKey == "" || title == "" {
			continue
		}
		key := artistKey + "\x1f" + title
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		sets := groups[key]
		placed := false
		for i := range sets {
			if !slices.ContainsFunc(sets[i], func(b album) bool { return conflicts(a, b) }) {
				sets[i] = append(sets[i], a)
				placed = true
				break
			}
		}
		if !placed {
			sets = append(sets, []album{a})
		}
		groups[key] = sets
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, "store.audit", err)
	}
	slices.Sort(order)
	var out []model.DuplicateSet
	for _, key := range order {
		for _, set := range groups[key] {
			if len(set) < 2 {
				continue
			}
			ds := model.DuplicateSet{EntityType: model.MergeAlbum, Reason: model.ReasonSameAlbumName}
			for _, a := range set {
				ds.Members = append(ds.Members, a.member)
			}
			out = append(out, ds)
		}
	}
	return out, nil
}

// liveAlbumMembers counts an album's live members (liveMembers). %s is the album id.
const liveAlbumMembers = `(SELECT COUNT(*) FROM track t ` + liveMembers + ` WHERE t.album_id = %s)`

// DuplicateReleaseGroups finds release-group entities that share a MusicBrainz
// release-group id. Ordered by member-album count DESC, which is the group rung's
// reading of "survivor = the row holding the most", so a merge repoints the fewest
// albums. One with no track is left out, as an artist nothing credits is.
func (s *Store) DuplicateReleaseGroups(ctx context.Context) ([]model.DuplicateSet, error) {
	return s.scanDupSets(ctx, effectiveMBIDDupQuery("release_group",
		"(SELECT COUNT(*) FROM album a WHERE a.release_group_id = k.id)", groupHasTracks("k.id")),
		model.MergeReleaseGroup, model.ReasonSharedMBID)
}

// effectiveMBIDDupQuery builds the duplicate scan for an entity that keys MBID-first,
// grouping on an EFFECTIVE id: the mbid column when it is filled, otherwise the id
// carried in an mbid: match_key. Grouping on the column alone would miss exactly the
// population these finders exist for, a pair where one row holds the id in its column
// (enrichment put it there without moving the key) and the other in its key.
//
// The bare = grouping is only right because every write site folds the id to lowercase
// (normMBID) and identity's keys already do; a case-divergent spelling would read here
// as a different identity. counts is true of the rows that are compared, k each. table, count
// and counts are caller constants, never caller text.
func effectiveMBIDDupQuery(table, count, counts string) string {
	return `WITH keyed AS (
			SELECT k.id, k.pid, k.title,
				COALESCE(NULLIF(k.mbid,''),
					CASE WHEN k.match_key LIKE 'mbid:%' THEN substr(k.match_key, 6) END) AS mb
			FROM ` + table + ` k WHERE ` + counts + `)
		SELECT k.mb, k.pid, k.title, ` + count + ` AS n
		FROM keyed k
		WHERE k.mb IS NOT NULL AND k.mb <> '' AND k.mb IN (
			SELECT mb FROM keyed WHERE mb IS NOT NULL AND mb <> ''
			GROUP BY mb HAVING COUNT(*) > 1)
		ORDER BY k.mb, n DESC, k.pid`
}

// scanDupSets buckets rows ordered by a group key into DuplicateSets. Each row is
// (groupKey, pid, name, trackCount); the survivor (first member) is the highest
// track count within a group, so re-pointing moves the fewest children. A shared-MBID
// set's key is the id, which it names.
func (s *Store) scanDupSets(ctx context.Context, q string, et model.MergeEntity, reason model.DuplicateReason) ([]model.DuplicateSet, error) {
	rows, err := s.rdb().QueryContext(ctx, q)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, "store.audit", err)
	}
	defer rows.Close()
	var sets []model.DuplicateSet
	var curKey string
	var cur *model.DuplicateSet
	for rows.Next() {
		var key, pid, name string
		var tc int
		if err := rows.Scan(&key, &pid, &name, &tc); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, "store.audit", err)
		}
		if cur == nil || key != curKey {
			sets = append(sets, model.DuplicateSet{EntityType: et, Reason: reason})
			if reason == model.ReasonSharedMBID {
				sets[len(sets)-1].MBID = key
			}
			cur = &sets[len(sets)-1]
			curKey = key
		}
		cur.Members = append(cur.Members, model.DuplicateMember{PID: model.PID(pid), Name: name, TrackCount: tc})
	}
	return sets, rows.Err()
}

// SplitAlbums finds one album title by one artist spread across multiple album
// entities: the same normalized (album-artist, album title) maps to more than one
// album_id (its tracks split by folder or inconsistent tags), over the members with a say in
// their album only (votingMembers).
func (s *Store) SplitAlbums(ctx context.Context) ([]model.SplitAlbum, error) {
	q := `SELECT LOWER(t.album_artist) || char(31) || LOWER(t.album),
			t.album_artist, t.album, al.pid, al.title, COUNT(*)
		FROM track t
		JOIN album al ON al.id = t.album_id
		` + votingMembers + `
		WHERE t.album <> '' AND NOT ` + statesNoAlbumArtist("t") + ` AND t.album_id IS NOT NULL
		  AND LOWER(t.album_artist) || char(31) || LOWER(t.album) IN (
			SELECT LOWER(t.album_artist) || char(31) || LOWER(t.album) FROM track t ` + votingMembers + `
			WHERE t.album <> '' AND NOT ` + statesNoAlbumArtist("t") + ` AND t.album_id IS NOT NULL
			GROUP BY 1 HAVING COUNT(DISTINCT t.album_id) > 1)
		GROUP BY 1, al.id
		ORDER BY 1, COUNT(*) DESC, al.pid`
	rows, err := s.rdb().QueryContext(ctx, q)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, "store.SplitAlbums", err)
	}
	defer rows.Close()
	var out []model.SplitAlbum
	var curKey string
	var cur *model.SplitAlbum
	for rows.Next() {
		var key, artist, title, pid, albTitle string
		var tc int
		if err := rows.Scan(&key, &artist, &title, &pid, &albTitle, &tc); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, "store.SplitAlbums", err)
		}
		if cur == nil || key != curKey {
			out = append(out, model.SplitAlbum{Artist: artist, Title: title})
			cur = &out[len(out)-1]
			curKey = key
		}
		cur.Albums = append(cur.Albums, model.DuplicateMember{PID: model.PID(pid), Name: albTitle, TrackCount: tc})
	}
	return out, rows.Err()
}

// InconsistentAlbums finds album entities whose member tracks disagree on
// metadata that is not part of the album identity key: the disc total and the year, and
// track numbers two members claim on one disc. The compilation flag is part of it where the
// tracks state no album artist, so one set on some of an album by several artists makes more of it, one
// of them under Various Artists; all are reported, by their title and folder. Album-artist is part
// of album identity too, so tracks that disagree on it land in separate album rows, which
// SplitAlbums reports as a split album. A mixed compilation flag, disc total or year within one album is a real tagging inconsistency worth
// surfacing, a year only where most members share one (members that each carry their own
// year are a compilation tagged with original years, which is deliberate); the album shows
// its members' year meanwhile (model.AlbumYear). Repeated track numbers are most often
// two same-titled releases sharing a folder, which the album key cannot tell apart once
// the year keys nothing. Only members with a say are read (votingMembers).
func (s *Store) InconsistentAlbums(ctx context.Context) ([]model.AlbumIssue, error) {
	// What an album key says after its artist is the title and the folder.
	q := `WITH unstated AS (
			SELECT al.id, substr(al.match_key, instr(al.match_key, char(31))) AS place, MIN(t.compilation) AS least, MAX(t.compilation) AS most
			FROM album al JOIN track t ON t.album_id = al.id ` + votingMembers + `
			WHERE al.match_key LIKE 'al:rg:%' AND ` + statesNoAlbumArtist("t") + ` GROUP BY al.id),
		parted AS (SELECT id FROM unstated WHERE place IN (SELECT place FROM unstated GROUP BY place HAVING MIN(least) < MAX(most)))
		SELECT pid, title, comps, discs, years, repeats FROM (
		SELECT al.pid, al.title, al.sort_key,
			MAX(COUNT(DISTINCT t.compilation), 2 * (al.id IN (SELECT id FROM parted))) AS comps,
			COUNT(DISTINCT NULLIF(t.disc_total,0)) AS discs,
			CASE WHEN (SELECT MAX(n) > 1 AND 2 * MAX(n) >= SUM(n) FROM (
					SELECT COUNT(*) AS n FROM track t ` + votingMembers + `
					WHERE t.album_id = al.id AND t.year > 0 GROUP BY t.year))
				THEN COUNT(DISTINCT NULLIF(t.year,0)) ELSE 0 END AS years,
			(SELECT COUNT(*) FROM (SELECT 1 FROM track t ` + votingMembers + `
				WHERE t.album_id = al.id AND t.track_no > 0
				GROUP BY COALESCE(NULLIF(t.disc_no,0),1), t.track_no HAVING COUNT(*) > 1)) AS repeats
		FROM album al
		JOIN track t ON t.album_id = al.id
		` + votingMembers + `
		WHERE pi.kind = 'track'
		GROUP BY al.id)
		WHERE comps > 1 OR discs > 1 OR years > 1 OR repeats > 0
		ORDER BY sort_key`
	rows, err := s.rdb().QueryContext(ctx, q)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, "store.InconsistentAlbums", err)
	}
	defer rows.Close()
	var out []model.AlbumIssue
	for rows.Next() {
		var pid, title string
		var comps, discs, years, repeats int
		if err := rows.Scan(&pid, &title, &comps, &discs, &years, &repeats); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, "store.InconsistentAlbums", err)
		}
		var parts []string
		if comps > 1 {
			parts = append(parts, "mixed compilation flag")
		}
		if discs > 1 {
			parts = append(parts, plural(discs, "distinct disc total"))
		}
		if years > 1 {
			parts = append(parts, plural(years, "distinct year"))
		}
		if repeats > 0 {
			parts = append(parts, plural(repeats, "repeated track number"))
		}
		out = append(out, model.AlbumIssue{
			AlbumPID: model.PID(pid), Title: title, Problem: strings.Join(parts, ", "), RepeatedPositions: repeats,
		})
	}
	return out, rows.Err()
}

func plural(n int, noun string) string {
	s := ""
	if n != 1 {
		s = "s"
	}
	return strconv.Itoa(n) + " " + noun + s
}

// itemsMissingArtWhere selects the present tracks and books that resolve no front cover:
// the art walk's answer of nothing, rung for rung, as one predicate so the check stays a
// count and a sample whatever the library's size. A book stops at its own cover; a track
// goes on to its album's row, a member's cover, its release group, the artist rung (the
// group's primary artist, else the album artist, else the artist) and its lowest-id
// genre. TestItemsMissingArtIsWhatTheWalkLeavesBare holds it to the walk, which is the
// definition. Episodes and playlists stay out: the report is about a library's music and
// books, and neither of those going without a cover is a finding.
//
// The member rung is one set, built once from every track cover, rather than a probe per
// item, which for a coverless album would read its members once per member.
const itemsMissingArtWhere = `
	FROM playable_item pi
	LEFT JOIN track t ON t.item_id = pi.id
	LEFT JOIN album al ON al.id = t.album_id
	LEFT JOIN release_group rg ON rg.id = al.release_group_id
	WHERE pi.kind IN ('track','book') AND pi.state = 'present'
	  AND NOT EXISTS (SELECT 1 FROM art_map am WHERE am.entity_type='track' AND am.entity_id=pi.id AND am.role='front')
	  AND (pi.kind = 'book' OR (
	    NOT EXISTS (SELECT 1 FROM art_map am WHERE am.entity_type='album' AND am.entity_id=t.album_id AND am.role='front')
	    AND (t.album_id IS NULL OR t.album_id NOT IN (SELECT t2.album_id FROM art_map tm JOIN track t2 ON t2.item_id = tm.entity_id
			WHERE tm.entity_type='track' AND tm.role='front' AND t2.album_id IS NOT NULL))
	    AND NOT EXISTS (SELECT 1 FROM art_map am WHERE am.entity_type='release_group' AND am.entity_id=al.release_group_id AND am.role='front')
	    AND NOT EXISTS (SELECT 1 FROM art_map am WHERE am.entity_type='artist'
			AND am.entity_id=COALESCE(rg.primary_artist_id, t.album_artist_id, t.artist_id) AND am.role='front')
	    AND NOT EXISTS (SELECT 1 FROM art_map am WHERE am.entity_type='genre'
			AND am.entity_id=(SELECT MIN(ig.genre_id) FROM item_genre ig WHERE ig.item_id = pi.id) AND am.role='front')))`

// sampleItemRefs is the count-then-sample shape the list-style audit checks share.
// where is a package constant beginning at FROM, never caller text; a non-positive
// limit counts without sampling. The pid tiebreak is load-bearing: sort_key is not
// unique, so ordering by it alone returns a different subset run to run.
func (s *Store) sampleItemRefs(ctx context.Context, op, where string, limit int) ([]model.ItemRef, int, error) {
	var total int
	if err := s.rdb().QueryRowContext(ctx, "SELECT COUNT(*) "+where).Scan(&total); err != nil {
		return nil, 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if total == 0 || limit <= 0 {
		return nil, total, nil
	}
	rows, err := s.rdb().QueryContext(ctx,
		"SELECT pi.pid, pi.title, pi.kind "+where+" ORDER BY pi.sort_key, pi.pid LIMIT ?", limit)
	if err != nil {
		return nil, 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.ItemRef
	for rows.Next() {
		var pid, title, kind string
		if err := rows.Scan(&pid, &title, &kind); err != nil {
			return nil, 0, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, model.ItemRef{PID: model.PID(pid), Title: title, Kind: model.Kind(kind)})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, total, nil
}

// ItemsMissingArt returns a sample (up to limit) of the present tracks and books that
// resolve no front cover, plus the total count: the items ResolveArt would find nothing
// for, on any rung.
func (s *Store) ItemsMissingArt(ctx context.Context, limit int) ([]model.ItemRef, int, error) {
	return s.sampleItemRefs(ctx, "store.ItemsMissingArt", itemsMissingArtWhere, limit)
}

// itemsMissingMBIDWhere selects present tracks and books with no MusicBrainz identity
// anywhere on the chain: not their own recording/release id, and not their album's or
// release group's. A track whose release group enrichment matched is therefore not
// reported, the way the missing-art check follows the art chain. Episodes
// stay out: a podcast's identity is a feed GUID and no MusicBrainz id will ever exist
// for one.
//
// artist.mbid is deliberately not on the chain even though an item resolves through an
// artist. Coverage here means the item can be resolved to a specific recording,
// release, or release group. An artist id identifies the credited artist and says
// nothing about which of their works this is, so counting it would report clean on
// items nothing can be fetched for.
//
// It joins book, which cannot fan the row out: book is
// unique on item_id (upsertBook's ON CONFLICT(item_id)), so it is at most one row like
// every other join here.
const itemsMissingMBIDWhere = `
	FROM playable_item pi
	LEFT JOIN track t ON t.item_id = pi.id
	LEFT JOIN book bk ON bk.item_id = pi.id
	LEFT JOIN album al ON al.id = t.album_id
	LEFT JOIN release_group rg ON rg.id = al.release_group_id
	WHERE pi.kind IN ('track','book') AND pi.state = 'present'
	  AND COALESCE(NULLIF(t.mbid,''), NULLIF(bk.mbid,'')) IS NULL
	  AND COALESCE(NULLIF(al.mbid,''), NULLIF(rg.mbid,'')) IS NULL`

// ItemsMissingMBID returns a sample (up to limit) of present items with no
// MusicBrainz identity, plus the total count.
// It samples per item like ItemsMissingArt rather than returning a bare count,
// because the pid is what a caller acts on. That makes it the loudest check on an
// untagged library, which is accepted: Sample bounds it.
func (s *Store) ItemsMissingMBID(ctx context.Context, limit int) ([]model.ItemRef, int, error) {
	return s.sampleItemRefs(ctx, "store.ItemsMissingMBID", itemsMissingMBIDWhere, limit)
}

// CountItemsMissingReplayGain counts audio files with no essence-matched loudness
// measurement, restricted to the files the analyze pass actually processes. It
// mirrors the analyze selection (audio, has an essence hash, not in the internal
// podcast library), so it never reports podcast episodes as fixable by
// `waxbin analyze`, which skips them. On an un-analyzed music catalog this is
// every track/book file, so the audit reports it at info severity.
func (s *Store) CountItemsMissingReplayGain(ctx context.Context) (int, error) {
	var n int
	err := s.rdb().QueryRowContext(ctx, `SELECT COUNT(*) FROM file
		WHERE file.kind = 'audio' AND file.essence_hash IS NOT NULL
		  AND file.library_id NOT IN (SELECT id FROM library WHERE mode = 'podcast')
		  AND NOT `+sameAudioAlternateExpr+`
		  AND NOT EXISTS (SELECT 1 FROM loudness l WHERE l.essence_hash = file.essence_hash)`).Scan(&n)
	if err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, "store.CountItemsMissingReplayGain", err)
	}
	return n, nil
}

// AuditFiles returns every catalogued file's path, kind, content hash, and owning
// item, for the filesystem-level checks (bad filenames, path conflicts,
// integrity/corrupt audio). These are file-level checks, so it yields
// exactly one row per file.
//
// The item lookup is gated on if2.start_frames IS NULL, mirroring the portable
// export: a single-file CUE album's shared file is backed by N virtual-track primary
// edges, so an ungated join returns that file N times. Every consumer then treats one
// file as N: the path-conflict check groups those rows by folded path, finds more than
// one, and reports the file as colliding with ITSELF at error severity, which exits
// the CLI non-zero for anyone with a rip; integrity re-hashes the same bytes N times
// and inflates FilesChecked; corrupt-audio re-decodes them N times; and any real
// finding is emitted N times over.
//
// Gating to whole-file edges names one (or no) item per file, so a virtual-track-backed
// file reports an empty owning item rather than an arbitrary sibling. That is the
// truthful answer: N items share the file and none of them owns it, and a finding about
// the file must not be pinned on whichever track sorted first. A whole-file edge of any
// role names its item, so a book part or an alternate copy is pinned on the item it
// backs, the primary edge first should a stray second edge exist. The file itself is
// still audited with no item, and every finding still carries its path.
func (s *Store) AuditFiles(ctx context.Context) ([]model.AuditFileInfo, error) {
	rows, err := s.rdb().QueryContext(ctx, `SELECT f.pid, f.path, f.display_path, f.kind, f.content_hash,
			COALESCE((SELECT pi.pid FROM item_file if2 JOIN playable_item pi ON pi.id = if2.item_id
				WHERE if2.file_id = f.id AND if2.start_frames IS NULL
				ORDER BY if2.role = 'primary' DESC, if2.item_id LIMIT 1), '')
		FROM file f
		ORDER BY f.id`)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, "store.AuditFiles", err)
	}
	defer rows.Close()
	var out []model.AuditFileInfo
	for rows.Next() {
		var fi model.AuditFileInfo
		var pid, kind, itemPID string
		if err := rows.Scan(&pid, &fi.Path, &fi.DisplayPath, &kind, &fi.ContentHash, &itemPID); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, "store.AuditFiles", err)
		}
		fi.PID = model.PID(pid)
		fi.Kind = model.FileKind(kind)
		fi.ItemPID = model.PID(itemPID)
		out = append(out, fi)
	}
	return out, rows.Err()
}

// DerivedDrift runs the derived-data consistency check and returns its drift
// counts (FTS/rollups/sort keys), mapped to a model type so the audit can fold it
// in without depending on the store's report type.
func (s *Store) DerivedDrift(ctx context.Context) (model.DerivedDrift, error) {
	rep, err := s.VerifyDerived(ctx)
	if err != nil {
		return model.DerivedDrift{}, err
	}
	return model.DerivedDrift{
		ItemsMissingFTS:         rep.ItemsMissingFTS,
		OrphanFTSRows:           rep.OrphanFTSRows,
		ArtistRollupDrift:       rep.ArtistRollupDrift,
		GenreRollupDrift:        rep.GenreRollupDrift,
		ReleaseGroupRollupDrift: rep.ReleaseGroupRollupDrift,
		SortKeyDrift:            rep.SortKeyDrift,
		BookDurationDrift:       rep.BookDurationDrift,
		BookISBNKeyDrift:        rep.BookISBNKeyDrift,
		AlbumYearDrift:          rep.AlbumYearDrift,
		AlbumCreditDrift:        rep.AlbumCreditDrift,
		CompilationDrift:        rep.CompilationDrift,
		AlbumValueDrift:         rep.AlbumValueDrift,
		OriginalDateDrift:       rep.OriginalDateDrift,
		ComposerDrift:           rep.ComposerDrift,
		ReleaseYearDrift:        rep.ReleaseYearDrift,
		CoverDrift:              rep.CoverDrift,
	}, nil
}

// filesDurationMismatchWhere selects the audio files whose header duration and the
// decoded length of their current waveform differ by more than two seconds and two
// percent of the header's length, so a lossy file's priming never fires it and a 20
// second gap on a long track does. A stale waveform describes other audio and a file
// with no header duration has nothing to compare, so both are left out.
const filesDurationMismatchWhere = `
	FROM file f
	JOIN peaks p ON p.file_id = f.id AND p.essence_hash = f.essence_hash
	WHERE f.kind = 'audio' AND f.duration_ms > 0 AND p.sample_rate > 0
	  AND ABS(p.frames * 1000 / p.sample_rate - f.duration_ms) > MAX(2000, f.duration_ms / 50)`

// FilesDurationMismatch returns audio files whose header states a length the decoded
// audio does not have, in path order, plus the total count: up to limit of them (0 is
// all) after skipping offset. It is an audit computation rather than a stored finding:
// the header half changes without the essence changing (a retag, an MP3 gaining an info
// frame), and only the scan rewrites it, so a persisted row would outlive the fix.
func (s *Store) FilesDurationMismatch(ctx context.Context, limit, offset int) ([]model.FileDurationMismatch, int, error) {
	const op = "store.FilesDurationMismatch"
	var total int
	if err := s.rdb().QueryRowContext(ctx, "SELECT COUNT(*) "+filesDurationMismatchWhere).Scan(&total); err != nil {
		return nil, 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if total == 0 || offset >= total {
		return nil, total, nil
	}
	if limit <= 0 {
		limit = -1 // SQLite reads a negative LIMIT as none, and OFFSET needs one
	}
	rows, err := s.rdb().QueryContext(ctx,
		"SELECT f.pid, f.display_path, f.duration_ms, p.frames * 1000 / p.sample_rate "+
			filesDurationMismatchWhere+" ORDER BY f.display_path, f.pid LIMIT ? OFFSET ?", limit, max(offset, 0))
	if err != nil {
		return nil, 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.FileDurationMismatch
	for rows.Next() {
		var m model.FileDurationMismatch
		var pid string
		if err := rows.Scan(&pid, &m.DisplayPath, &m.HeaderMS, &m.DecodedMS); err != nil {
			return nil, 0, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		m.FilePID = model.PID(pid)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, total, nil
}
