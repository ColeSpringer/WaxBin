package sqlite_test

import (
	"context"
	"path/filepath"
	"slices"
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
	st, _, lib := openStoreAt(t)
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
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyLyricsEnrichment(ctx, model.LyricsEnrichment{
		ItemID: int64(scalarQueryInt(t, db, "SELECT id FROM playable_item WHERE title = 'Bonus'")),
		PID:    model.PID(scalarQueryStr(t, db, "SELECT pid FROM playable_item WHERE title = 'Bonus'")),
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
