package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
)

// unofficialTags is the custom tag a host marks its downloads with, and excludeUnofficial
// the rule naming them.
var unofficialTags = map[string][]string{"RELEASESTATUS": {"unofficial"}}

func excludeUnofficial() *query.Query {
	q := query.New(query.EntityItems).Where("tag.RELEASESTATUS", query.OpIs, "unofficial").Build()
	return &q
}

const (
	exclDownloadGroup = "e1000000-0000-4000-8000-000000000001"
	exclSharedGroup   = "e2000000-0000-4000-8000-000000000002"
)

// exclusionTrack persists a track in its own folder's album, carrying a group id and a
// barcode so every album and group walk reaches it.
func exclusionTrack(t *testing.T, st *sqlite.Store, libID int64, folder, essence, title, artist, album, group, barcode string, no int, tags map[string][]string) {
	t.Helper()
	path := "/lib/" + folder + "/" + essence + ".mp3"
	if _, err := st.PutScannedTrack(context.Background(), model.PutScannedTrackInput{
		LibraryID: libID,
		File: model.File{
			Path: []byte(path), DisplayPath: path, RelPath: []byte(filepath.Base(path)),
			Kind: model.FileAudio, Size: 100, MTimeNS: 1, DurationMS: 200000,
			ContentHash: "c-" + essence, EssenceHash: essence, ScanState: model.ScanIndexed,
		},
		Item: model.PlayableItem{
			Kind: model.KindTrack, State: model.StatePresent, Title: title,
			IdentityKey: "essence:" + essence,
		},
		Track: model.Track{
			Artist: artist, AlbumArtist: artist, Album: album, TrackNo: no,
			MBReleaseGroupID: group, Barcode: barcode,
		},
		CustomTags: tags,
	}); err != nil {
		t.Fatalf("put %s: %v", title, err)
	}
}

func exclusionBook(t *testing.T, st *sqlite.Store, libID int64, essence, title, author, mbid string, tags map[string][]string) {
	t.Helper()
	path := "/lib/books/" + essence + ".m4b"
	if _, err := st.PutScannedBook(context.Background(), model.PutScannedBookInput{
		LibraryID: libID,
		File: model.File{
			Path: []byte(path), DisplayPath: path, RelPath: []byte(filepath.Base(path)),
			Kind: model.FileAudio, Size: 100, MTimeNS: 1, DurationMS: 600000,
			ContentHash: "c-" + essence, EssenceHash: essence, ScanState: model.ScanIndexed,
		},
		Item: model.PlayableItem{
			Kind: model.KindBook, State: model.StatePresent, Title: title,
			IdentityKey: "essence:" + essence,
		},
		Book:       model.Book{Author: author, AuthorSort: model.SortKey(author), Authors: []string{author}, MBID: mbid},
		Chapters:   []model.Chapter{{Position: 0, Title: title}},
		CustomTags: tags,
	}); err != nil {
		t.Fatalf("put %s: %v", title, err)
	}
}

// seedExclusionCatalog lays out what the walks are judged on: a download whose artist,
// album and group nothing else holds; an album shared by a download and an official
// track; and a downloaded book beside an official one, each by its own author.
func seedExclusionCatalog(t *testing.T, st *sqlite.Store, libID int64) {
	t.Helper()
	exclusionTrack(t, st, libID, "dl", "ess-dl", "Song", "Download Artist", "Song - Single", exclDownloadGroup, "111", 1, unofficialTags)
	exclusionTrack(t, st, libID, "shared", "ess-bonus", "Bonus", "Shared Band", "Shared Album", exclSharedGroup, "222", 1, unofficialTags)
	exclusionTrack(t, st, libID, "shared", "ess-hit", "Hit", "Shared Band", "Shared Album", exclSharedGroup, "222", 2, nil)
	exclusionBook(t, st, libID, "ess-ub", "Unofficial Book", "Ghost Writer", "e3000000-0000-4000-8000-000000000003", unofficialTags)
	exclusionBook(t, st, libID, "ess-rb", "Real Book", "Real Author", "e4000000-0000-4000-8000-000000000004", nil)
}

type exclusionQueue struct {
	phase model.EnrichPhase
	walk  func(q model.EnrichQueueOptions, after int64, limit int) ([]model.EnrichTarget, error)
}

// exclusionQueues is one queue per phase, the art backfills asked about their front.
func exclusionQueues(st *sqlite.Store) []exclusionQueue {
	ctx := context.Background()
	front := model.ArtSlots{Front: true}
	return []exclusionQueue{
		{model.EnrichPhaseArtist, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.ArtistsNeedingEnrichment(ctx, q, after, lim, nil)
		}},
		{model.EnrichPhaseReleaseGroup, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.ReleaseGroupsNeedingEnrichment(ctx, q, after, lim, true, nil)
		}},
		{model.EnrichPhaseAlbumRelease, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.AlbumsNeedingReleaseMatch(ctx, q, after, lim, nil)
		}},
		{model.EnrichPhaseGroupArt, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.ReleaseGroupsNeedingArt(ctx, q, after, lim, front, nil)
		}},
		{model.EnrichPhaseArtistArt, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.ArtistsNeedingArtBackfill(ctx, q, after, lim, front, nil)
		}},
		{model.EnrichPhaseAlbumArt, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.AlbumsNeedingArt(ctx, q, after, lim, front, nil)
		}},
		{model.EnrichPhaseBook, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.BooksNeedingEnrichment(ctx, q, after, lim, nil)
		}},
		{model.EnrichPhaseLyrics, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.ItemsNeedingLyrics(ctx, q, after, lim, nil)
		}},
		{model.EnrichPhaseTrackFields, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.ItemsNeedingFields(ctx, q, after, lim, model.KindTrack, nil)
		}},
		{model.EnrichPhaseBookFields, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.ItemsNeedingFields(ctx, q, after, lim, model.KindBook, nil)
		}},
		{model.EnrichPhaseAlbumFields, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.AlbumsNeedingFields(ctx, q, after, lim, nil)
		}},
		{model.EnrichPhaseAlbumFacts, func(q model.EnrichQueueOptions, after int64, lim int) ([]model.EnrichTarget, error) {
			return st.AlbumsNeedingFacts(ctx, q, after, lim, nil)
		}},
	}
}

// identifyAlbum gives an album a release id, which takes it out of the release match's walk and
// into that of its release's facts.
func identifyAlbum(t *testing.T, st *sqlite.Store, db *sql.DB, title, mbid string) {
	t.Helper()
	if err := st.ApplyAlbumReleaseMatch(context.Background(), model.AlbumReleaseMatch{AlbumID: albumIDByTitle(t, db, title),
		PID: model.PID(scalarQueryStr(t, db, "SELECT pid FROM album WHERE title = ?", title)), Matched: true, MBID: mbid}); err != nil {
		t.Fatalf("identify %s: %v", title, err)
	}
}

// pageOut walks a queue to its end one target a page, so the keyset reads the rule on
// every page.
func pageOut(t *testing.T, queue exclusionQueue, q model.EnrichQueueOptions) []model.EnrichTarget {
	t.Helper()
	var out []model.EnrichTarget
	var after int64
	for {
		page, err := queue.walk(q, after, 1)
		if err != nil {
			t.Fatalf("%s queue: %v", queue.phase, err)
		}
		if len(page) == 0 {
			return out
		}
		out = append(out, page...)
		after = page[len(page)-1].ID
	}
}

func targetNames(ts []model.EnrichTarget) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Name
	}
	return out
}

// TestAnExclusionLeavesOutWhatOnlyExcludedItemsHold: every phase leaves out an excluded
// item, and an artist, album or group no other item holds, while the album and group a
// download shares with an official track, and the artist they share, are walked.
func TestAnExclusionLeavesOutWhatOnlyExcludedItemsHold(t *testing.T) {
	t.Parallel()
	st, dbPath, lib := openStoreAt(t)
	seedExclusionCatalog(t, st, lib.ID)

	// The name each phase walks for what an excluded item alone holds, and for what is
	// shared with an official item or is official.
	want := map[model.EnrichPhase]struct{ left, kept []string }{
		model.EnrichPhaseArtist:       {[]string{"Download Artist", "Ghost Writer"}, []string{"Shared Band", "Real Author"}},
		model.EnrichPhaseArtistArt:    {[]string{"Download Artist", "Ghost Writer"}, []string{"Shared Band", "Real Author"}},
		model.EnrichPhaseReleaseGroup: {[]string{"Song - Single"}, []string{"Shared Album"}},
		model.EnrichPhaseGroupArt:     {[]string{"Song - Single"}, []string{"Shared Album"}},
		model.EnrichPhaseAlbumRelease: {[]string{"Song - Single"}, []string{"Shared Album"}},
		model.EnrichPhaseAlbumArt:     {[]string{"Song - Single"}, []string{"Shared Album"}},
		model.EnrichPhaseAlbumFields:  {[]string{"Song - Single"}, []string{"Shared Album"}},
		model.EnrichPhaseAlbumFacts:   {[]string{"Song - Single"}, []string{"Shared Album"}},
		model.EnrichPhaseBook:         {[]string{"Unofficial Book"}, []string{"Real Book"}},
		model.EnrichPhaseBookFields:   {[]string{"Unofficial Book"}, []string{"Real Book"}},
		model.EnrichPhaseLyrics:       {[]string{"Song", "Bonus"}, []string{"Hit"}},
		model.EnrichPhaseTrackFields:  {[]string{"Song", "Bonus"}, []string{"Hit"}},
	}
	queues := exclusionQueues(st)
	if len(queues) != len(model.EnrichPhases()) {
		t.Fatalf("%d queues for %d phases", len(queues), len(model.EnrichPhases()))
	}
	for _, queue := range queues {
		if queue.phase == model.EnrichPhaseAlbumFacts {
			db := roConn(t, dbPath)
			identifyAlbum(t, st, db, "Song - Single", relTestOneMBID)
			identifyAlbum(t, st, db, "Shared Album", relTestTwoMBID)
		}
		w := want[queue.phase]
		all := targetNames(pageOut(t, queue, model.EnrichQueueOptions{}))
		for _, name := range slices.Concat(w.left, w.kept) {
			if !slices.Contains(all, name) {
				t.Fatalf("%s without a rule walks %v, want %q among them", queue.phase, all, name)
			}
		}
		got := targetNames(pageOut(t, queue, model.EnrichQueueOptions{Exclude: excludeUnofficial()}))
		for _, name := range w.left {
			if slices.Contains(got, name) {
				t.Errorf("%s under the rule walks %v, want %q left out", queue.phase, got, name)
			}
		}
		for _, name := range w.kept {
			if !slices.Contains(got, name) {
				t.Errorf("%s under the rule walks %v, want %q kept", queue.phase, got, name)
			}
		}
	}

	// The group's representative file, which the AcoustID fallback fingerprints, is the
	// official member's: the excluded one sorts first without the rule.
	groups, err := st.ReleaseGroupsNeedingEnrichment(context.Background(), model.EnrichQueueOptions{Exclude: excludeUnofficial()}, 0, 10, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		if g.Name == "Shared Album" && g.FilePath != "/lib/shared/ess-hit.mp3" {
			t.Errorf("the shared group's representative file = %q, want the official track's", g.FilePath)
		}
	}
	verifyClean(t, st)
}

func verifyClean(t *testing.T, st *sqlite.Store) {
	t.Helper()
	if rep, err := st.VerifyDerived(context.Background()); err != nil || !rep.Consistent() {
		t.Fatalf("db verify = %+v (err %v), want clean", rep, err)
	}
}

// TestAnExclusionCountsWhatTheQueuesWalk: the count a run's heartbeat divides by equals
// what the queues page out, with no rule, with one, and with a phase forced under one.
func TestAnExclusionCountsWhatTheQueuesWalk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStoreAt(t)
	db := roConn(t, dbPath)
	seedExclusionCatalog(t, st, lib.ID)
	// Every artist carries a marker, so only a forced walk reaches one.
	for _, name := range []string{"Download Artist", "Shared Band", "Ghost Writer", "Real Author"} {
		id := int64(scalarQueryInt(t, db, "SELECT id FROM artist WHERE name = ?", name))
		pid := model.PID(scalarQueryStr(t, db, "SELECT pid FROM artist WHERE name = ?", name))
		if err := st.ApplyArtistEnrichment(ctx, model.ArtistEnrichment{ArtistID: id, PID: pid}); err != nil {
			t.Fatalf("mark %s: %v", name, err)
		}
	}

	identifyAlbum(t, st, db, "Song - Single", relTestOneMBID)

	front := model.ArtSlots{Front: true}
	queues := exclusionQueues(st)
	for _, tc := range []struct {
		name   string
		rule   *query.Query
		forced []model.EnrichPhase
	}{
		{"no rule", nil, nil},
		{"a rule", excludeUnofficial(), nil},
		{"a rule and a forced phase", excludeUnofficial(), []model.EnrichPhase{model.EnrichPhaseArtist}},
	} {
		q := model.EnrichQueueOptions{Sweep: model.SweepFresh, Exclude: tc.rule}
		walked := 0
		for _, queue := range queues {
			qp := q
			if slices.Contains(tc.forced, queue.phase) {
				qp.Sweep = model.SweepAll
			}
			walked += len(pageOut(t, queue, qp))
		}
		n, err := st.CountEntitiesNeedingEnrichment(ctx, q, model.EnrichCountOptions{
			Phases: model.EnrichPhases(), GroupArt: front, ArtistArt: front, AlbumArt: front, Forced: tc.forced,
		}, nil)
		if err != nil {
			t.Fatalf("%s: count: %v", tc.name, err)
		}
		if n != walked {
			t.Errorf("%s: count = %d, the queues page out %d", tc.name, n, walked)
		}
	}
	verifyClean(t, st)
}

// TestAnExclusionRefusesWhatItCannotUse: a rule the walks cannot read is refused before
// anything runs, and a queue handed one refuses it rather than walking.
func TestAnExclusionRefusesWhatItCannotUse(t *testing.T) {
	t.Parallel()
	byTag := func() *query.Builder {
		return query.New(query.EntityItems).Where("tag.RELEASESTATUS", query.OpIs, "unofficial")
	}
	for name, q := range map[string]query.Query{
		"over tracks":         query.New(query.EntityTracks).Where("tag.RELEASESTATUS", query.OpIs, "unofficial").Build(),
		"over files":          query.New(query.EntityFiles).Where("path", query.OpContains, "x").Build(),
		"a sort":              byTag().OrderBy("title", false).Build(),
		"a limit":             byTag().Limit(10).Build(),
		"an offset":           byTag().Offset(10).Build(),
		"a per-user field":    query.New(query.EntityItems).Where("starred", query.OpIs, 1).Build(),
		"no condition":        query.New(query.EntityItems).Build(),
		"an empty group":      {Entity: query.EntityItems, Where: query.And{}},
		"an unknown field":    query.New(query.EntityItems).Where("nope", query.OpIs, 1).Build(),
		"a per-user negation": {Entity: query.EntityItems, Where: query.Not{Node: query.Cond{Field: "played", Op: query.OpIs, Value: 1}}},
	} {
		if err := sqlite.CheckEnrichExclusion(q); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("%s: check = %v, want CodeInvalid", name, err)
		}
	}
	if err := sqlite.CheckEnrichExclusion(*excludeUnofficial()); err != nil {
		t.Errorf("a tag rule: check = %v, want it taken", err)
	}
	// A rule typed into config by hand can leave the entity out.
	noEntity := query.Query{Where: query.Cond{Field: "tag.RELEASESTATUS", Op: query.OpIs, Value: "unofficial"}}
	if err := sqlite.CheckEnrichExclusion(noEntity); !waxerr.Is(err, waxerr.CodeInvalid) || !strings.Contains(err.Error(), "names no entity") {
		t.Errorf("a rule naming no entity: check = %v, want it refused saying so", err)
	}

	st, _, lib := openStoreAt(t)
	seedExclusionCatalog(t, st, lib.ID)
	perUser := query.New(query.EntityItems).Where("starred", query.OpIs, 1).Build()
	for _, queue := range exclusionQueues(st) {
		if _, err := queue.walk(model.EnrichQueueOptions{Exclude: &perUser}, 0, 10); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("%s queue with a per-user rule = %v, want CodeInvalid", queue.phase, err)
		}
	}
	if _, err := st.CountEntitiesNeedingEnrichment(context.Background(), model.EnrichQueueOptions{Exclude: &perUser},
		model.EnrichCountOptions{Phases: model.EnrichPhases()}, nil); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("count with a per-user rule = %v, want CodeInvalid", err)
	}
	verifyClean(t, st)
}

// TestCoverageLeavesOutTheTracksARuleNames: the three track figures leave out the tracks
// the library's rule names, so a library whose downloads are never enriched can still
// reach its total; without a rule they count every present track.
func TestCoverageLeavesOutTheTracksARuleNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStoreAt(t)
	db := roConn(t, dbPath)
	seedExclusionCatalog(t, st, lib.ID)
	if err := st.ApplyLyricsEnrichment(ctx, model.LyricsEnrichment{
		ItemID:  int64(scalarQueryInt(t, db, "SELECT id FROM playable_item WHERE title = 'Song'")),
		PID:     model.PID(scalarQueryStr(t, db, "SELECT pid FROM playable_item WHERE title = 'Song'")),
		Matched: true, Provider: "lrclib", Lyrics: &model.Lyrics{Source: model.SourceEnrichment, Provider: "lrclib", Unsynced: "la la"},
		DurationSec: 200,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyLyricsEnrichment(ctx, model.LyricsEnrichment{
		ItemID: int64(scalarQueryInt(t, db, "SELECT id FROM playable_item WHERE title = 'Bonus'")),
		PID:    model.PID(scalarQueryStr(t, db, "SELECT pid FROM playable_item WHERE title = 'Bonus'")), DurationSec: 200,
	}); err != nil {
		t.Fatal(err)
	}

	all, err := st.EnrichmentCoverage(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if all.Tracks != 3 || all.TracksWithLyrics != 1 || all.TracksLyricsAsked != 1 || all.TracksExcluded != 0 {
		t.Fatalf("coverage with no rule = %d tracks, %d with lyrics, %d asked, %d left out; want 3, 1, 1, 0",
			all.Tracks, all.TracksWithLyrics, all.TracksLyricsAsked, all.TracksExcluded)
	}
	ruled, err := st.EnrichmentCoverage(ctx, excludeUnofficial())
	if err != nil {
		t.Fatal(err)
	}
	if ruled.Tracks != 1 || ruled.TracksWithLyrics != 0 || ruled.TracksLyricsAsked != 0 || ruled.TracksExcluded != 2 {
		t.Errorf("coverage under the rule = %d tracks, %d with lyrics, %d asked, %d left out; want 1, 0, 0, 2",
			ruled.Tracks, ruled.TracksWithLyrics, ruled.TracksLyricsAsked, ruled.TracksExcluded)
	}
	verifyClean(t, st)
}

// trashExclusionFile trashes the file exclusionTrack or exclusionBook put under essence.
func trashExclusionFile(t *testing.T, st *sqlite.Store, db *sql.DB, essence string) {
	t.Helper()
	file := model.PID(scalarQueryStr(t, db, "SELECT pid FROM file WHERE essence_hash = ?", essence))
	if _, err := st.TrashFile(context.Background(), model.TrashFileInput{
		FilePID: file, TrashPath: []byte("/trash/" + essence), TrashDisplay: "/trash/" + essence}); err != nil {
		t.Fatalf("trash %s: %v", essence, err)
	}
}

// bookReleaseID is the release id a book has, which a lookup of it asks by.
func bookReleaseID(t *testing.T, db *sql.DB, item int64) string {
	t.Helper()
	return scalarQueryStr(t, db, "SELECT COALESCE(mbid, '') FROM book WHERE item_id = "+strconv.FormatInt(item, 10))
}

// markIdentities records a match for every artist, release group and book of the catalog.
func markIdentities(t *testing.T, st *sqlite.Store, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []struct {
		rows  string
		apply func(id int64, pid model.PID) error
	}{
		{"SELECT id, pid FROM artist", func(id int64, pid model.PID) error {
			return st.ApplyArtistEnrichment(ctx, model.ArtistEnrichment{ArtistID: id, PID: pid, Matched: true})
		}},
		{"SELECT id, pid FROM release_group", func(id int64, pid model.PID) error {
			return st.ApplyReleaseGroupEnrichment(ctx, model.ReleaseGroupEnrichment{ReleaseGroupID: id, PID: pid, Matched: true})
		}},
		{"SELECT id, pid FROM playable_item WHERE kind = 'book'", func(id int64, pid model.PID) error {
			return st.ApplyBookEnrichment(ctx, model.BookEnrichment{BookItemID: id, PID: pid, Matched: true, MBID: bookReleaseID(t, db, id)})
		}},
	} {
		rows, err := db.Query(q.rows)
		if err != nil {
			t.Fatal(err)
		}
		found := map[int64]model.PID{}
		for rows.Next() {
			var id int64
			var pid model.PID
			if err := rows.Scan(&id, &pid); err != nil {
				t.Fatal(err)
			}
			found[id] = pid
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		for id, pid := range found {
			if err := q.apply(id, pid); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestCoverageCountsWhatAPassWalks: the artists, release groups and books enriched, and their
// totals, are the ones a pass under the rule walks. What only items it leaves out hold, what
// only trashed items hold, an artist a retag left with nothing, and a book with no release id
// are in neither figure, whatever marker an earlier pass left on them.
func TestCoverageCountsWhatAPassWalks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStoreAt(t)
	db := roConn(t, dbPath)
	seedExclusionCatalog(t, st, lib.ID)
	exclusionTrack(t, st, lib.ID, "gone", "ess-gone", "Gone", "Gone Artist", "Gone Album", "e5000000-0000-4000-8000-000000000005", "333", 1, nil)
	exclusionBook(t, st, lib.ID, "ess-gb", "Gone Book", "Gone Author", "e6000000-0000-4000-8000-000000000006", nil)
	exclusionBook(t, st, lib.ID, "ess-nb", "Untagged Book", "Real Author", "", nil)
	type figures struct{ artists, artistsTotal, groups, groupsTotal, books, booksTotal, matched int }
	check := func(step string, rule *query.Query, want figures) {
		t.Helper()
		c, err := st.EnrichmentCoverage(ctx, rule)
		if err != nil {
			t.Fatal(err)
		}
		if got := (figures{c.Artists, c.ArtistsTotal, c.ReleaseGroups, c.ReleaseGroupsTotal, c.Books, c.BooksTotal, c.Matched}); got != want {
			t.Errorf("%s: %+v, want %+v", step, got, want)
		}
	}
	check("nothing asked yet", nil, figures{0, 6, 0, 3, 0, 3, 0})
	markIdentities(t, st, db)
	check("everything asked", nil, figures{6, 6, 3, 3, 3, 3, 12})
	check("everything asked, under the rule", excludeUnofficial(), figures{4, 4, 2, 2, 2, 2, 8})

	trashExclusionFile(t, st, db, "ess-gone")
	trashExclusionFile(t, st, db, "ess-gb")
	check("a song and a book trashed", nil, figures{4, 4, 2, 2, 2, 2, 8})
	check("a song and a book trashed, under the rule", excludeUnofficial(), figures{2, 2, 1, 1, 1, 1, 4})

	exclusionTrack(t, st, lib.ID, "dl", "ess-dl", "Song", "Shared Band", "Song - Single", exclDownloadGroup, "111", 1, unofficialTags)
	check("the download's artist retagged away", nil, figures{3, 3, 2, 2, 2, 2, 7})
	real := model.PID(scalarQueryStr(t, db, "SELECT pid FROM playable_item WHERE title = 'Real Book'"))
	if err := st.EditItemField(ctx, real, "mbid", "", model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	check("a book's release id cleared", nil, figures{3, 3, 2, 2, 1, 1, 6})
	exclusionTrack(t, st, lib.ID, "new", "ess-new", "New", "New Artist", "New Album", "", "", 1, nil)
	check("a new song by a new artist", nil, figures{3, 4, 2, 3, 1, 1, 6})
	verifyClean(t, st)
}

// TestWhatOnlyTrashHoldsIsNotAsked: no phase walks a trashed book or song, or an artist, group
// or album nothing but trash holds. Under a rule that is judged on the live items alone, so an
// artist of an excluded download and a trashed song is left out as the download is.
func TestWhatOnlyTrashHoldsIsNotAsked(t *testing.T) {
	t.Parallel()
	st, dbPath, lib := openStoreAt(t)
	db := roConn(t, dbPath)
	seedExclusionCatalog(t, st, lib.ID)
	exclusionTrack(t, st, lib.ID, "gone", "ess-gone", "Gone", "Gone Artist", "Gone Album", "e5000000-0000-4000-8000-000000000005", "333", 1, nil)
	exclusionBook(t, st, lib.ID, "ess-gb", "Gone Book", "Gone Author", "e6000000-0000-4000-8000-000000000006", nil)
	exclusionTrack(t, st, lib.ID, "dl", "ess-official", "Official", "Download Artist", "Song - Single", exclDownloadGroup, "111", 2, nil)
	gone := []string{"Gone", "Gone Artist", "Gone Album", "Gone Book", "Gone Author"}
	download := []string{"Download Artist", "Song - Single"}
	rw := writeConn(t, dbPath)
	walked := func(rule *query.Query) map[model.EnrichPhase][]string {
		out := map[model.EnrichPhase][]string{}
		for _, q := range exclusionQueues(st) {
			// The facts are asked of an album with a release id, and the release of one without.
			ids := "NULL"
			if q.phase == model.EnrichPhaseAlbumFacts {
				ids = "printf('f0000000-0000-4000-8000-%012d', id)"
			}
			if _, err := rw.Exec("UPDATE album SET mbid = " + ids); err != nil {
				t.Fatal(err)
			}
			out[q.phase] = targetNames(pageOut(t, q, model.EnrichQueueOptions{Sweep: model.SweepAll, Exclude: rule}))
		}
		return out
	}
	has := func(names, of []string) bool {
		return slices.ContainsFunc(of, func(n string) bool { return slices.Contains(names, n) })
	}
	for phase, names := range walked(excludeUnofficial()) {
		if !has(names, gone) {
			t.Errorf("%s walks %v before the trash, want one of %v", phase, names, gone)
		}
		if named := phase != model.EnrichPhaseBook && phase != model.EnrichPhaseBookFields && phase != model.EnrichPhaseLyrics && phase != model.EnrichPhaseTrackFields; named != has(names, download) {
			t.Errorf("%s under the rule walks %v, want the download's artist and album while an official song shares them", phase, names)
		}
	}
	for _, essence := range []string{"ess-gone", "ess-gb", "ess-official"} {
		trashExclusionFile(t, st, db, essence)
	}
	for phase, names := range walked(nil) {
		if has(names, gone) {
			t.Errorf("%s walks %v, want nothing only trash holds", phase, names)
		}
	}
	for phase, names := range walked(excludeUnofficial()) {
		if has(names, slices.Concat(gone, download)) {
			t.Errorf("%s under the rule walks %v, want nothing only trash and downloads hold", phase, names)
		}
	}
	verifyClean(t, st)
}

// TestABooksNewReleaseIDIsAskedAbout: a pass looks a book up by its release id, so one given
// another id, by hand or by a retag, is asked about again whatever the first one found, and is
// not counted as enriched until it was. One read again with the same id is left alone.
func TestABooksNewReleaseIDIsAskedAbout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStoreAt(t)
	db := roConn(t, dbPath)
	const first, second, third = "e7000000-0000-4000-8000-000000000007", "e8000000-0000-4000-8000-000000000008", "e9000000-0000-4000-8000-000000000009"
	exclusionBook(t, st, lib.ID, "ess-b", "Book", "Author", first, nil)
	id := int64(scalarQueryInt(t, db, "SELECT id FROM playable_item WHERE title = 'Book'"))
	pid := model.PID(scalarQueryStr(t, db, "SELECT pid FROM playable_item WHERE title = 'Book'"))
	check := func(step string, enriched int, asked ...string) {
		t.Helper()
		ts, err := st.BooksNeedingEnrichment(ctx, model.EnrichQueueOptions{}, 0, 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, b := range ts {
			ids = append(ids, b.MBID)
		}
		c, err := st.EnrichmentCoverage(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ids, asked) || c.Books != enriched || c.BooksTotal != 1 {
			t.Errorf("%s: asks about %q with %d of %d books enriched, want %q and %d of 1", step, ids, c.Books, c.BooksTotal, asked, enriched)
		}
	}
	answer := func(matched bool) {
		t.Helper()
		if err := st.ApplyBookEnrichment(ctx, model.BookEnrichment{BookItemID: id, PID: pid, Matched: matched, MBID: bookReleaseID(t, db, id)}); err != nil {
			t.Fatal(err)
		}
	}
	check("as scanned", 0, first)
	answer(true)
	check("matched", 1)
	exclusionBook(t, st, lib.ID, "ess-b", "Book", "Author", strings.ToUpper(first), nil)
	check("read again with the id in capitals", 1)
	exclusionBook(t, st, lib.ID, "ess-b", "Book", "Author", second, nil)
	check("retagged with another id", 0, second)
	answer(false)
	check("not found", 1)
	if err := st.EditItemField(ctx, pid, "subtitle", "A Novel", model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	check("another field edited", 1)
	if err := st.EditItemField(ctx, pid, "mbid", third, model.Attribution{Source: model.SourceUser}, model.LockUnchanged.By(nil), model.ForceNone); err != nil {
		t.Fatal(err)
	}
	check("given another id by hand", 0, third)
}

// TestAnIDThatLandsReopensTheFieldsLookup: a fields provider is asked by an album's, a book's or a
// song's identifiers, so a lookup that found nothing without one is asked again once it is there,
// whoever brought it: a match, an edit or a retag. An answer some provider gave stands, and so
// does a miss nothing new was learned about.
func TestAnIDThatLandsReopensTheFieldsLookup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release, group = "ea000000-0000-4000-8000-00000000000a", "eb000000-0000-4000-8000-00000000000b"
	user := model.Attribution{Source: model.SourceUser}
	type catalog struct {
		st              *sqlite.Store
		lib             int64
		album           int64
		albumPID        model.PID
		song, book      int64
		songPID, bkPID  model.PID
		track           model.PutScannedTrackInput
		answer          func(matched bool)
		matched         bool // what the last lookup of each was
		albums, tr, bks func() int
	}
	open := func(t *testing.T) *catalog {
		t.Helper()
		st, dbPath, lib := openStoreAt(t)
		db := roConn(t, dbPath)
		c := &catalog{st: st, lib: lib.ID}
		c.track = model.PutScannedTrackInput{
			LibraryID: lib.ID,
			File: model.File{Path: []byte("/lib/a/1.mp3"), DisplayPath: "/lib/a/1.mp3", RelPath: []byte("a/1.mp3"), Kind: model.FileAudio, Size: 100, MTimeNS: 1,
				ContentHash: "c", EssenceHash: "e", ScanState: model.ScanIndexed},
			Item:  model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: "Song", IdentityKey: "essence:e"},
			Track: model.Track{Artist: "Band", AlbumArtist: "Band", Album: "Album", MBReleaseGroupID: group},
		}
		if _, err := st.PutScannedTrack(ctx, c.track); err != nil {
			t.Fatal(err)
		}
		exclusionBook(t, st, lib.ID, "ess-b", "Book", "Author", release, nil)
		id := func(q string) (int64, model.PID) {
			return int64(scalarQueryInt(t, db, "SELECT id FROM "+q)), model.PID(scalarQueryStr(t, db, "SELECT pid FROM "+q))
		}
		c.album, c.albumPID = id("album")
		c.song, c.songPID = id("playable_item WHERE title = 'Song'")
		c.book, c.bkPID = id("playable_item WHERE title = 'Book'")
		c.answer = func(matched bool) {
			t.Helper()
			c.matched = matched
			for _, err := range []error{
				st.ApplyAlbumFields(ctx, model.AlbumFieldsEnrichment{AlbumID: c.album, PID: c.albumPID, Matched: matched, Provider: "p"}),
				st.ApplyItemFields(ctx, model.ItemFieldsEnrichment{ItemID: c.song, PID: c.songPID, Matched: matched, Provider: "p"}),
				st.ApplyItemFields(ctx, model.ItemFieldsEnrichment{ItemID: c.book, PID: c.bkPID, Matched: matched, Provider: "p"}),
			} {
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		count := func(ts []model.EnrichTarget, err error) int {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			return len(ts)
		}
		c.albums = func() int { return count(st.AlbumsNeedingFields(ctx, model.EnrichQueueOptions{}, 0, 10, nil)) }
		c.tr = func() int {
			return count(st.ItemsNeedingFields(ctx, model.EnrichQueueOptions{}, 0, 10, model.KindTrack, nil))
		}
		c.bks = func() int {
			return count(st.ItemsNeedingFields(ctx, model.EnrichQueueOptions{}, 0, 10, model.KindBook, nil))
		}
		return c
	}
	retag := func(c *catalog, f func(*model.Track)) error {
		f(&c.track.Track)
		c.track.File.ContentHash += "+"
		_, err := c.st.PutScannedTrack(ctx, c.track)
		return err
	}
	mergeInto := func(c *catalog, tr model.Track) error {
		in := c.track
		in.File.Path, in.File.DisplayPath, in.File.RelPath = []byte("/lib/b/1.mp3"), "/lib/b/1.mp3", []byte("b/1.mp3")
		in.File.ContentHash, in.File.EssenceHash, in.Item.Title, in.Item.IdentityKey, in.Track = "d", "f", "Other", "essence:f", tr
		res, err := c.st.PutScannedTrack(ctx, in)
		if err != nil {
			return err
		}
		it, err := c.st.ItemByPID(ctx, res.ItemPID)
		if err != nil {
			return err
		}
		_, err = c.st.MergeEntity(ctx, model.MergeAlbum, c.albumPID, it.AlbumPID)
		return err
	}
	for _, tc := range []struct {
		name  string
		lands func(c *catalog) error
		asked func(c *catalog) int
		again bool
	}{
		{"an album matched to a release", func(c *catalog) error {
			return c.st.ApplyAlbumReleaseMatch(ctx, model.AlbumReleaseMatch{AlbumID: c.album, PID: c.albumPID, Matched: true, MBID: release})
		}, func(c *catalog) int { return c.albums() }, true},
		{"an album matched to none", func(c *catalog) error {
			return c.st.ApplyAlbumReleaseMatch(ctx, model.AlbumReleaseMatch{AlbumID: c.album, PID: c.albumPID})
		}, func(c *catalog) int { return c.albums() }, false},
		{"an album given its id", func(c *catalog) error {
			_, err := c.st.EditEntityFields(ctx, model.MergeAlbum, c.albumPID, map[string]string{"mbid": release}, user, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}, func(c *catalog) int { return c.albums() }, true},
		{"an album given a barcode", func(c *catalog) error {
			_, err := c.st.EditEntityFields(ctx, model.MergeAlbum, c.albumPID, map[string]string{"barcode": "0075992739429"}, user, model.LockUnchanged.By(nil), model.ForceNone)
			return err
		}, func(c *catalog) int { return c.albums() }, true},
		{"an album retagged with a catalog number", func(c *catalog) error {
			return retag(c, func(tr *model.Track) { tr.CatalogNumber = "CAT 1" })
		}, func(c *catalog) int { return c.albums() }, true},
		{"an album whose files another program gave an id", func(c *catalog) error {
			return retag(c, func(tr *model.Track) { tr.MBReleaseID = release })
		}, func(c *catalog) int { return c.albums() }, true},
		{"an album whose files another program gave another id", func(c *catalog) error {
			if err := retag(c, func(tr *model.Track) { tr.MBReleaseID = release }); err != nil {
				return err
			}
			c.answer(c.matched)
			return retag(c, func(tr *model.Track) { tr.MBReleaseID = "ec000000-0000-4000-8000-00000000000c" })
		}, func(c *catalog) int { return c.albums() }, true},
		{"an album merged with one that has an id", func(c *catalog) error {
			return mergeInto(c, model.Track{Artist: "Band", AlbumArtist: "Band", Album: "Album (Remaster)", MBReleaseID: release})
		}, func(c *catalog) int { return c.albums() }, true},
		{"an album merged with one that has a barcode", func(c *catalog) error {
			return mergeInto(c, model.Track{Artist: "Band", AlbumArtist: "Band", Album: "Album (Remaster)", Barcode: "0075992739429"})
		}, func(c *catalog) int { return c.albums() }, true},
		{"an album merged with one that has neither", func(c *catalog) error {
			return mergeInto(c, model.Track{Artist: "Band", AlbumArtist: "Band", Album: "Album (Remaster)"})
		}, func(c *catalog) int { return c.albums() }, false},
		{"an album's song retagged with a composer", func(c *catalog) error {
			return retag(c, func(tr *model.Track) { tr.Composer = "Writer" })
		}, func(c *catalog) int { return c.albums() }, false},
		{"a book matched with an ASIN", func(c *catalog) error {
			return c.st.ApplyBookEnrichment(ctx, model.BookEnrichment{BookItemID: c.book, PID: c.bkPID, Matched: true, MBID: release, ASIN: "B000000001"})
		}, func(c *catalog) int { return c.bks() }, true},
		{"a book matched with a publisher alone", func(c *catalog) error {
			return c.st.ApplyBookEnrichment(ctx, model.BookEnrichment{BookItemID: c.book, PID: c.bkPID, Matched: true, MBID: release, Publisher: "House"})
		}, func(c *catalog) int { return c.bks() }, false},
		{"a book given an ASIN", func(c *catalog) error {
			return c.st.EditItemField(ctx, c.bkPID, "asin", "B000000001", user, model.LockUnchanged.By(nil), model.ForceNone)
		}, func(c *catalog) int { return c.bks() }, true},
		{"a book given a subtitle", func(c *catalog) error {
			return c.st.EditItemField(ctx, c.bkPID, "subtitle", "A Novel", user, model.LockUnchanged.By(nil), model.ForceNone)
		}, func(c *catalog) int { return c.bks() }, false},
		{"a song retagged with an ISRC", func(c *catalog) error {
			return retag(c, func(tr *model.Track) { tr.ISRC = "USRC17607839" })
		}, func(c *catalog) int { return c.tr() }, true},
		{"a song retagged with a comment", func(c *catalog) error {
			return retag(c, func(tr *model.Track) { tr.Comment = "hello" })
		}, func(c *catalog) int { return c.tr() }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, matched := range []bool{false, true} {
				c := open(t)
				c.answer(matched)
				if err := tc.lands(c); err != nil {
					t.Fatal(err)
				}
				if again := tc.asked(c) == 1; again != (tc.again && !matched) {
					t.Errorf("answered before %v: asked again %v, want %v", matched, again, tc.again && !matched)
				}
			}
		})
	}
}
