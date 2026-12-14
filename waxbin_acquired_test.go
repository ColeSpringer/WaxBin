package waxbin_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
)

// openMediaTyped opens a library with separate music and audiobook managed roots
// plus a podcast download dir.
func openMediaTyped(t *testing.T, ctx context.Context, db, musicRoot, bookRoot, podDir string) *waxbin.Library {
	t.Helper()
	lib, err := waxbin.OpenSeeded(t, ctx, waxbin.Options{
		DBPath: db,
		Roots: []config.Root{
			{Path: musicRoot, Mode: model.ModeManaged, Media: model.MediaMusic, Profile: "waxbin-native"},
			{Path: bookRoot, Mode: model.ModeManaged, Media: model.MediaAudiobook, Profile: "waxbin-native"},
		},
		Podcasts: config.PodcastConfig{Dir: podDir},
	})
	if err != nil {
		t.Fatalf("open media-typed library: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	return lib
}

// TestImportAcquiredRoutesByKind verifies ImportAcquired routes a track to the
// music-typed root and a book to the audiobook-typed root, records source
// provenance, and surfaces it on the read side.
func TestImportAcquiredRoutesByKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	musicRoot := t.TempDir()
	bookRoot := t.TempDir()
	podDir := t.TempDir()
	acq := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib := openMediaTyped(t, ctx, db, musicRoot, bookRoot, podDir)

	// A track routes to the music root.
	trackFile := filepath.Join(acq, "song.mp3")
	writeFile(t, trackFile, testaudio.BuildMP3WithAudio("Acq Song", "Acq Artist", "Acq Album", 1, testaudio.AudioWithSeed(1)))
	tr, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: trackFile}, model.KindTrack, waxbin.AcquiredMeta{
		SourceType: model.SourceYouTube, SourceURL: "https://y/watch?v=1",
	})
	if err != nil {
		t.Fatalf("ImportAcquired track: %v", err)
	}
	if tr.Plan == nil || tr.Plan.Importable() != 1 {
		t.Fatalf("track plan not a single import: %+v", tr.Plan)
	}
	if rep, err := lib.ApplyImport(ctx, tr.Plan); err != nil || rep.Imported != 1 {
		t.Fatalf("apply track import: rep=%+v err=%v", rep, err)
	}

	// A file forced as a book routes to the audiobook root and is cataloged as a book,
	// even though its tags look like an ordinary MP3 track.
	bookFile := filepath.Join(acq, "chapter.mp3")
	writeFile(t, bookFile, testaudio.BuildMP3WithAudio("Chapter One", "Tolkien", "The Hobbit", 1, testaudio.AudioWithSeed(2)))
	bk, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: bookFile}, model.KindBook, waxbin.AcquiredMeta{
		SourceType: model.SourceManual,
	})
	if err != nil {
		t.Fatalf("ImportAcquired book: %v", err)
	}
	if rep, err := lib.ApplyImport(ctx, bk.Plan); err != nil || rep.Imported != 1 {
		t.Fatalf("apply book import: rep=%+v err=%v", rep, err)
	}

	// The track reads back under the music root, sourced youtube.
	tracks, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "track").Build(), "")
	if err != nil {
		t.Fatalf("query tracks: %v", err)
	}
	if len(tracks) != 1 {
		t.Fatalf("want 1 track, got %d", len(tracks))
	}
	if !strings.HasPrefix(tracks[0].DisplayPath, musicRoot) {
		t.Errorf("track landed at %q, want under the music root %q", tracks[0].DisplayPath, musicRoot)
	}
	if tracks[0].Source != model.SourceYouTube {
		t.Errorf("track source = %q, want youtube", tracks[0].Source)
	}

	// The book reads back under the audiobook root, sourced manual, kind book.
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil {
		t.Fatalf("query books: %v", err)
	}
	if len(books) != 1 {
		t.Fatalf("want 1 book, got %d", len(books))
	}
	if !strings.HasPrefix(books[0].DisplayPath, bookRoot) {
		t.Errorf("book landed at %q, want under the audiobook root %q", books[0].DisplayPath, bookRoot)
	}
	if books[0].Source != model.SourceManual {
		t.Errorf("book source = %q, want manual", books[0].Source)
	}

	// The acquisition provenance is queryable by source and readable per item.
	yt, err := lib.Query(ctx, query.New(query.EntityItems).Where("source", query.OpIs, "youtube").Build(), "")
	if err != nil || len(yt) != 1 || yt[0].PID != tracks[0].PID {
		t.Fatalf("source=youtube filter = %d items (err %v), want the acquired track", len(yt), err)
	}
	acqRow, err := lib.Acquisition(ctx, tracks[0].PID)
	if err != nil {
		t.Fatalf("Acquisition: %v", err)
	}
	if acqRow.SourceType != model.SourceYouTube || acqRow.SourceURL != "https://y/watch?v=1" {
		t.Errorf("acquisition = %+v", acqRow)
	}
}

// TestImportAmbiguousRouteQuarantines verifies a folder import quarantines a file
// whose kind cannot route to a single managed root (two music roots), rather than
// silently placing it in the first one.
func TestImportAmbiguousRouteQuarantines(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	music1 := t.TempDir()
	music2 := t.TempDir()
	inboxDir := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := waxbin.OpenSeeded(t, ctx, waxbin.Options{
		DBPath: db,
		Roots: []config.Root{
			{Path: music1, Mode: model.ModeManaged, Media: model.MediaMusic, Profile: "waxbin-native"},
			{Path: music2, Mode: model.ModeManaged, Media: model.MediaMusic, Profile: "waxbin-native"},
		},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })

	writeFile(t, filepath.Join(inboxDir, "song.mp3"), testaudio.BuildMP3("Song", "Artist", "Album", 1))
	plan, err := lib.PlanImport(ctx, waxbin.ImportRequest{Source: inboxDir})
	if err != nil {
		t.Fatalf("plan import: %v", err)
	}
	if plan.Importable() != 0 {
		t.Fatalf("ambiguous track should quarantine, got %d importable", plan.Importable())
	}
	if fileExists(filepath.Join(music1, "Artist", "Album", "01 - Song.mp3")) {
		t.Error("ambiguous track was placed in music1 instead of being quarantined")
	}
}

// TestImportAcquiredEpisode verifies an acquired episode is ingested into the
// internal podcast library under a manual show, pinned and downloaded, and that an address
// given on its file is the episode's origin and enclosure.
func TestImportAcquiredEpisode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	musicRoot := t.TempDir()
	bookRoot := t.TempDir()
	podDir := t.TempDir()
	acq := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib := openMediaTyped(t, ctx, db, musicRoot, bookRoot, podDir)

	epFile := filepath.Join(acq, "ep.mp3")
	writeFile(t, epFile, testaudio.BuildMP3WithAudio("Bonus Ep", "Host", "Show", 1, testaudio.AudioWithSeed(3)))
	const address = "https://y/watch?v=ep"
	res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: epFile, SourceURL: address}, model.KindEpisode, waxbin.AcquiredMeta{
		ShowTitle: "My Acquired Show", SourceType: model.SourceManual, Title: "Bonus Ep", SourceURL: "https://y/playlist?list=PL",
	})
	if err != nil {
		t.Fatalf("ImportAcquired episode: %v", err)
	}
	if res.EpisodePID == "" || res.Path == "" {
		t.Fatalf("episode not ingested with a file: %+v", res)
	}
	if !strings.HasPrefix(res.Path, podDir) {
		t.Errorf("episode file at %q, want under the podcast dir %q", res.Path, podDir)
	}

	ep, err := lib.Podcasts().Episode(ctx, res.EpisodePID)
	if err != nil {
		t.Fatalf("Episode: %v", err)
	}
	if !ep.Episode.Downloaded || !ep.Episode.Pinned || ep.Episode.EnclosureURL != address {
		t.Fatalf("acquired episode = %+v, want downloaded and pinned, enclosed at %s", ep.Episode, address)
	}
	// The show is a manual show.
	pod, err := lib.Podcasts().Get(ctx, ep.Episode.PodcastPID)
	if err != nil {
		t.Fatalf("Get show: %v", err)
	}
	if pod.SourceType != model.SourceManual || pod.Title != "My Acquired Show" {
		t.Fatalf("acquired show = %+v", pod)
	}
	// The episode's origin provenance is recorded and readable.
	if acqRow, err := lib.Acquisition(ctx, res.EpisodePID); err != nil || acqRow.SourceType != model.SourceManual || acqRow.SourceURL != address {
		t.Fatalf("episode acquisition = %+v err=%v", acqRow, err)
	}
}

// tagAcquisition stamps the three acquisition tags onto a file, so a scan derives an
// origin row from the file's own evidence the way a mis-tagged rip does.
func tagAcquisition(t *testing.T, path, url, id string) {
	t.Helper()
	if _, err := meta.NewWriter().Apply(context.Background(), path, []meta.TagEdit{
		{Key: "SOURCE_URL", Values: []string{url}},
		{Key: "SOURCE_ID", Values: []string{id}},
	}); err != nil {
		t.Fatalf("stamping acquisition tags on %s: %v", path, err)
	}
}

// TestSetAcquisitionCorrectsAWrongOrigin is the facade half of what WaxDeck asked for:
// a mis-tagged rip reads as acquired from wherever its SOURCE_URL pointed, and this is
// the verb that says otherwise.
func TestSetAcquisitionCorrectsAWrongOrigin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("Ripped", "Artist", "Album", 1))
	tagAcquisition(t, src, "https://wrong.test/x", "wrong-1")

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Ripped")
	if a, err := lib.Acquisition(ctx, pid); err != nil || a.SourceURL != "https://wrong.test/x" {
		t.Fatalf("scan did not derive the wrong origin first: %+v (err %v)", a, err)
	}

	if err := lib.SetAcquisition(ctx, pid, model.AcquisitionInput{
		SourceType: model.SourceManual, SourceURL: "https://right.test/y",
	}, waxbin.AcquisitionEditOptions{Lock: model.LockOn}); err != nil {
		t.Fatalf("SetAcquisition: %v", err)
	}
	a, err := lib.Acquisition(ctx, pid)
	if err != nil {
		t.Fatalf("Acquisition: %v", err)
	}
	if a.SourceType != model.SourceManual || a.SourceURL != "https://right.test/y" || a.SourceID != "" {
		t.Errorf("corrected row = %+v, want the authoritative replace", a)
	}
	// The lock is what an import or a later scan has to respect.
	rows, err := lib.Provenance(ctx, pid)
	if err != nil {
		t.Fatalf("Provenance: %v", err)
	}
	var found bool
	for _, r := range rows {
		if r.Field == "acquisition" {
			found = true
			if !r.Locked || r.Source != model.SourceUser {
				t.Errorf("acquisition provenance = %+v, want a locked user row", r)
			}
		}
	}
	if !found {
		t.Error("no acquisition provenance row after a locking set")
	}

	// A forced rescan re-derives the file's tags into every unlocked field, and leaves
	// the locked correction alone.
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if a, _ := lib.Acquisition(ctx, pid); a.SourceURL != "https://right.test/y" {
		t.Errorf("a forced rescan re-derived over the locked correction: %+v", a)
	}
}

// TestClearAcquisitionHoldsAcrossARescan is the durability case. Before the default
// lock, the file's own tags put the wrong origin straight back on the next full scan.
func TestClearAcquisitionHoldsAcrossARescan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("Ripped", "Artist", "Album", 1))
	tagAcquisition(t, src, "https://wrong.test/x", "wrong-1")

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Ripped")

	if err := lib.ClearAcquisition(ctx, pid, waxbin.AcquisitionEditOptions{}); err != nil {
		t.Fatalf("ClearAcquisition: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if _, err := lib.Acquisition(ctx, pid); !waxerr.Is(err, waxerr.CodeNotFound) {
		a, _ := lib.Acquisition(ctx, pid)
		t.Fatalf("the cleared origin came back across a rescan: %+v (err %v)", a, err)
	}
	if v, _ := lib.Get(ctx, pid); v.Source != model.SourceLocal {
		t.Errorf("source after clear = %q, want local", v.Source)
	}
}

// TestClearAcquisitionWriteBackStripsTheTags is the durable half. The lock is the
// catalog agreeing to ignore evidence still sitting in the file; this removes the
// evidence, so the origin stays gone with no lock holding it.
func TestClearAcquisitionWriteBackStripsTheTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("Ripped", "Artist", "Album", 1))
	tagAcquisition(t, src, "https://wrong.test/x", "wrong-1")

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Ripped")
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	path := v.DisplayPath

	if err := lib.ClearAcquisition(ctx, pid, waxbin.AcquisitionEditOptions{
		Lock: model.LockOff, WriteBack: true,
	}); err != nil {
		t.Fatalf("ClearAcquisition with write-back: %v", err)
	}
	fm, err := meta.NewReader().Read(ctx, path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if fm.Tags.Acquisition.Present() {
		t.Errorf("acquisition tags survived the write-back: %+v", fm.Tags.Acquisition)
	}
	// With the lock released, only the stripped tags keep the origin gone.
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if _, err := lib.Acquisition(ctx, pid); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("the origin came back after the tags were stripped: %v", err)
	}
}

// TestSetAcquisitionWriteBackWritesTheTags: the correction goes onto disk too, so an
// export, a copy or a rebuild carries the right origin rather than the wrong one.
func TestSetAcquisitionWriteBackWritesTheTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("Ripped", "Artist", "Album", 1))
	tagAcquisition(t, src, "https://wrong.test/x", "wrong-1")

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Ripped")
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	path := v.DisplayPath

	if err := lib.SetAcquisition(ctx, pid, model.AcquisitionInput{
		SourceType: model.SourceManual, SourceURL: "https://right.test/y",
	}, waxbin.AcquisitionEditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatalf("SetAcquisition with write-back: %v", err)
	}
	fm, err := meta.NewReader().Read(ctx, path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if fm.Tags.Acquisition.SourceURL != "https://right.test/y" {
		t.Errorf("source url on disk = %q, want the corrected one", fm.Tags.Acquisition.SourceURL)
	}
	// The set emptied the id, so the file must lose it too: the replace is authoritative
	// on disk exactly as it is in the catalog.
	if fm.Tags.Acquisition.SourceID != "" {
		t.Errorf("source id on disk = %q, want it emptied with the row", fm.Tags.Acquisition.SourceID)
	}
	// The row's own stamp reached the file, at the day precision the tag can hold.
	if fm.Tags.Acquisition.AcquiredAt == 0 {
		t.Error("acquisition date was not written back")
	}
}

// TestImportAcquiredRespectsACuratedOrigin: the automatic writers skip a locked item in
// silence, so re-importing an episode does not undo a curated origin. An episode is the
// case that matters most, since its acquisition row is the only thing overriding the
// show's source type.
func TestImportAcquiredRespectsACuratedOrigin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	acq := t.TempDir()
	podDir := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib := openMediaTyped(t, ctx, db, t.TempDir(), t.TempDir(), podDir)

	// The show pid is carried on the second import so it lands on the same show, and the
	// enclosure url is the episode's identity within it, so the re-import re-records
	// against the standing episode rather than minting a new one.
	imp := func(name string, showPID model.PID) *waxbin.AcquiredResult {
		t.Helper()
		f := filepath.Join(acq, name)
		writeFile(t, f, testaudio.BuildMP3WithAudio("Bonus Ep", "Host", "Show", 1, testaudio.AudioWithSeed(7)))
		res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: f}, model.KindEpisode, waxbin.AcquiredMeta{
			ShowPID: showPID, ShowTitle: "My Acquired Show", Title: "Bonus Ep",
			SourceType: model.SourceYouTube, SourceURL: "https://y/watch?v=9", Provider: "waxtap",
		})
		if err != nil {
			t.Fatalf("ImportAcquired: %v", err)
		}
		return res
	}
	first := imp("ep.mp3", "")
	pid := first.EpisodePID
	ep, err := lib.Podcasts().Episode(ctx, pid)
	if err != nil {
		t.Fatalf("Episode: %v", err)
	}

	if err := lib.SetAcquisition(ctx, pid, model.AcquisitionInput{
		SourceType: model.SourceManual, SourceURL: "https://right.test/y",
	}, waxbin.AcquisitionEditOptions{Lock: model.LockOn}); err != nil {
		t.Fatalf("SetAcquisition: %v", err)
	}

	if got := imp("ep2.mp3", ep.Episode.PodcastPID).EpisodePID; got != pid {
		t.Fatalf("re-import landed on episode %s, want the standing %s", got, pid)
	}
	a, err := lib.Acquisition(ctx, pid)
	if err != nil {
		t.Fatalf("Acquisition: %v", err)
	}
	if a.SourceType != model.SourceManual || a.SourceURL != "https://right.test/y" || a.Provider != "" {
		t.Errorf("a re-import wrote over the curated row: %+v", a)
	}
	if v, _ := lib.Get(ctx, pid); v.Source != model.SourceManual {
		t.Errorf("episode source = %q, want the curated override of the show's type", v.Source)
	}
}

// TestSetAcquisitionWriteBackWithholdsAMintedStamp: a brand-new row gets scan time,
// which the catalog holds as the approximation it is. A file cannot say that, so the
// write-back leaves ACQUISITION_DATE off rather than stating a wrong date with
// confidence that then outlives the catalog. The same rule insertAcquisitionIfAbsentTx
// refuses file mtime for.
func TestSetAcquisitionWriteBackWithholdsAMintedStamp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("Plain", "Artist", "Album", 1))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Plain")
	// No acquisition tags, so no row: the set below is what creates one.
	if _, err := lib.Acquisition(ctx, pid); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Fatalf("fixture already has a row: %v", err)
	}

	if err := lib.SetAcquisition(ctx, pid, model.AcquisitionInput{
		SourceType: model.SourceManual, SourceURL: "https://right.test/y",
	}, waxbin.AcquisitionEditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatalf("SetAcquisition: %v", err)
	}
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	fm, err := meta.NewReader().Read(ctx, v.DisplayPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if fm.Tags.Acquisition.SourceURL != "https://right.test/y" {
		t.Errorf("source url on disk = %q, want the correction", fm.Tags.Acquisition.SourceURL)
	}
	if fm.Tags.Acquisition.AcquiredAt != 0 {
		t.Error("the minted scan-time stamp reached the file, where it reads as evidence")
	}
	// The catalog keeps it, which is the half that is allowed to be an approximation.
	if a, _ := lib.Acquisition(ctx, pid); a.AcquiredAt == 0 {
		t.Error("the row lost its stamp")
	}

	// A stamp someone actually stated does travel.
	if err := lib.SetAcquisition(ctx, pid, model.AcquisitionInput{
		SourceType: model.SourceManual, AcquiredAt: 1_588_561_321_000_000_000,
	}, waxbin.AcquisitionEditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatalf("SetAcquisition with a stamp: %v", err)
	}
	fm, err = meta.NewReader().Read(ctx, v.DisplayPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if fm.Tags.Acquisition.AcquiredAt == 0 {
		t.Error("a stated stamp did not reach the file")
	}
}

// TestAcquisitionWriteBackRefusesAnEpisode pins the one kind this diff newly admits to
// acquisition curation but that can never take a write-back: retention re-fetches the
// file, so a tag write would be undone by the next download. The refusal is a
// WriteBackError, so the CLI surfaces it as a warning while the catalog change stands.
func TestAcquisitionWriteBackRefusesAnEpisode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	acq := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib := openMediaTyped(t, ctx, db, t.TempDir(), t.TempDir(), t.TempDir())

	f := filepath.Join(acq, "ep.mp3")
	writeFile(t, f, testaudio.BuildMP3WithAudio("Ep", "Host", "Show", 1, testaudio.AudioWithSeed(11)))
	res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: f}, model.KindEpisode, waxbin.AcquiredMeta{
		ShowTitle: "Show", Title: "Ep", SourceType: model.SourceRSS,
	})
	if err != nil {
		t.Fatalf("ImportAcquired: %v", err)
	}

	err = lib.SetAcquisition(ctx, res.EpisodePID, model.AcquisitionInput{SourceType: model.SourceManual},
		waxbin.AcquisitionEditOptions{Force: true, WriteBack: true})
	var wbErr *waxbin.WriteBackError
	if !errors.As(err, &wbErr) {
		t.Fatalf("episode write-back = %v, want a *WriteBackError", err)
	}
	if len(wbErr.Failures) == 0 || !strings.Contains(wbErr.Failures[0].Reason, "episode") {
		t.Errorf("failures = %+v, want the refusal to name the kind", wbErr.Failures)
	}
	// The catalog change stands, which is what makes this a warning rather than a failure.
	if a, aerr := lib.Acquisition(ctx, res.EpisodePID); aerr != nil || a.SourceType != model.SourceManual {
		t.Errorf("acquisition = %+v (err %v), want the committed correction", a, aerr)
	}
}

// TestForcedBookTakesNoDisplayFallback: a file imported as a book takes none of a track's
// display fallbacks, though its tags do not say it is one. A book's title and author are
// the key its parts group by, so neither its destination nor its catalog row takes a sort
// tag in their place.
func TestForcedBookTakesNoDisplayFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	musicRoot, bookRoot, acq := t.TempDir(), t.TempDir(), t.TempDir()
	lib := openMediaTyped(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), musicRoot, bookRoot, t.TempDir())
	src := filepath.Join(acq, "08 Part.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Genre: "Fiction", Audio: testaudio.AudioWithSeed(3)}))
	if _, err := meta.NewWriter().Apply(ctx, src, []meta.TagEdit{
		{Key: "ARTISTSORT", Values: []string{"Writer"}},
		{Key: "ALBUMSORT", Values: []string{"Tome"}},
	}); err != nil {
		t.Fatalf("stage sort tags: %v", err)
	}
	res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: src}, model.KindBook, waxbin.AcquiredMeta{SourceType: model.SourceManual})
	if err != nil {
		t.Fatalf("ImportAcquired: %v", err)
	}
	for _, a := range res.Plan.Actions {
		if strings.Contains(a.RelDst, "Writer") || strings.Contains(a.RelDst, "Tome") {
			t.Errorf("destination %q took a sort tag", a.RelDst)
		}
	}
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 1 {
		t.Fatalf("apply: rep=%+v err=%v", rep, err)
	}
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("books = %d (err %v), want 1", len(books), err)
	}
	if b := books[0]; b.Title == "Tome" || b.Artist == "Writer" {
		t.Errorf("book = title %q author %q, want neither taken from a sort tag", b.Title, b.Artist)
	}
	diags, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: books[0].PID, Code: model.DiagSortNameFallback})
	if err != nil || len(diags) != 0 {
		t.Errorf("fallback diagnostics = %+v (err %v), want none on a book", diags, err)
	}
}

// TestImportedTrackLandsUnderItsFallbackNames: an imported track's destination uses the
// display fallbacks the scan at that destination catalogs it with, so the file lands
// where organize would put it.
func TestImportedTrackLandsUnderItsFallbackNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	musicRoot, acq := t.TempDir(), t.TempDir()
	lib := openMediaTyped(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), musicRoot, t.TempDir(), t.TempDir())
	src := filepath.Join(acq, "08 Parking Lot.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Genre: "Hip-Hop", Audio: testaudio.AudioWithSeed(5)}))
	if _, err := meta.NewWriter().Apply(ctx, src, []meta.TagEdit{
		{Key: "ARTISTSORT", Values: []string{"Anderson .Paak"}},
		{Key: "ALBUMSORT", Values: []string{"Malibu"}},
	}); err != nil {
		t.Fatalf("stage sort tags: %v", err)
	}
	res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: src}, model.KindTrack, waxbin.AcquiredMeta{SourceType: model.SourceManual})
	if err != nil {
		t.Fatalf("ImportAcquired: %v", err)
	}
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 1 {
		t.Fatalf("apply: rep=%+v err=%v", rep, err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %d (err %v), want 1", len(items), err)
	}
	it := items[0]
	if it.Artist != "Anderson .Paak" || it.Album != "Malibu" || it.Title != "Parking Lot" || it.TrackNo != 8 {
		t.Fatalf("item = %q by %q on %q, track %d", it.Title, it.Artist, it.Album, it.TrackNo)
	}
	rel, err := filepath.Rel(musicRoot, it.DisplayPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := res.Plan.Actions[0].RelDst; rel != want || !strings.Contains(rel, "Malibu") {
		t.Errorf("landed at %q, planned %q, want a destination under the fallback album", rel, want)
	}
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
	if err != nil {
		t.Fatalf("plan organize: %v", err)
	}
	for _, a := range plan.Actions {
		if !a.Skip {
			t.Errorf("organize would move %s to %s", a.Src, a.Dst)
		}
	}
}

// TestImportedTrackTakesItsDiscFolder: a disc folder names its disc whether it sits
// inside the staged tree or is the folder an import was handed, one disc of an album
// imported on its own.
func TestImportedTrackTakesItsDiscFolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		staged  func(acq string) (source, file string)
		wantRel string
	}{
		{"a staging folder that is a disc folder", func(acq string) (string, string) {
			dir := filepath.Join(acq, "CD1")
			return dir, filepath.Join(dir, "08 Parking Lot.mp3")
		}, "1-08 - Parking Lot.mp3"},
		{"a disc folder inside the staging folder", func(acq string) (string, string) {
			return acq, filepath.Join(acq, "CD1", "08 Parking Lot.mp3")
		}, "1-08 - Parking Lot.mp3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			musicRoot, acq := t.TempDir(), t.TempDir()
			lib := openMediaTyped(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), musicRoot, t.TempDir(), t.TempDir())
			source, file := tc.staged(acq)
			writeFile(t, file, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
				Title: "Parking Lot", Artist: "Band", Album: "Malibu", Audio: testaudio.AudioWithSeed(5)}))
			plan, err := lib.PlanImport(ctx, waxbin.ImportRequest{Source: source})
			if err != nil || len(plan.Actions) != 1 {
				t.Fatalf("plan = %+v (err %v), want one action", plan, err)
			}
			if got := filepath.Base(plan.Actions[0].RelDst); got != tc.wantRel {
				t.Errorf("destination file = %q, want %q", got, tc.wantRel)
			}
		})
	}
}

// TestDupSkipImportsRaceToOne: two uploads of the same audio planned before either is
// applied both look new, and the second apply finds the first's file and skips its own
// as a duplicate.
func TestDupSkipImportsRaceToOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	var plans []*waxbin.AcquiredResult
	for i, title := range []string{"Upload One", "Upload Two"} {
		src := filepath.Join(t.TempDir(), "up.mp3")
		writeFile(t, src, testaudio.BuildMP3WithAudio(title, "Band", "Album", i+1, testaudio.AudioWithSeed(77)))
		r, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: src}, model.KindTrack, waxbin.AcquiredMeta{DupPolicy: model.DupSkip})
		if err != nil || r.Plan.Importable() != 1 {
			t.Fatalf("plan %d = %+v (err %v), want it importable", i, r, err)
		}
		plans = append(plans, r)
	}
	if rep, err := lib.ApplyImport(ctx, plans[0].Plan); err != nil || rep.Imported != 1 {
		t.Fatalf("first apply = %+v (err %v), want it imported", rep, err)
	}
	rep, err := lib.ApplyImport(ctx, plans[1].Plan)
	if err != nil || rep.Imported != 0 || rep.Duplicates != 1 {
		t.Fatalf("second apply = %+v (err %v), want it skipped as a duplicate", rep, err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Errorf("items = %d (err %v), want one", len(items), err)
	}
}

// TestImportClassifiesASpokenWordGenreAsABook: a folder import classifies by the same rule
// the scan does, so a file tagged with an audiobook genre routes to the audiobook root as
// a book, and a plain file imported into a lone audiobook library is a book there.
func TestImportClassifiesASpokenWordGenreAsABook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	musicRoot, bookRoot, staging := t.TempDir(), t.TempDir(), t.TempDir()
	lib := openMediaTyped(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), musicRoot, bookRoot, t.TempDir())
	writeFile(t, filepath.Join(staging, "01.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Chapter One",
		Artist: "Author", Album: "Tome", Track: 1, Genre: "Audiobook", Composer: "Reader", Audio: testaudio.AudioWithSeed(1)}))
	plan, err := lib.PlanImport(ctx, waxbin.ImportRequest{Source: staging})
	if err != nil {
		t.Fatalf("PlanImport: %v", err)
	}
	if len(plan.Actions) != 1 || plan.Actions[0].Kind != model.KindBook || plan.Actions[0].Library == nil ||
		string(plan.Actions[0].Library.Root) != bookRoot {
		t.Fatalf("actions = %+v, want one book routed to the audiobook root", plan.Actions)
	}
	// The book layout names the narrator, here the composer the scan will promote.
	if !strings.Contains(plan.Actions[0].RelDst, "Tome {Reader}") {
		t.Errorf("destination %q, want the book layout with its narrator", plan.Actions[0].RelDst)
	}

	only := t.TempDir()
	books, err := waxbin.OpenSeeded(t, ctx, waxbin.Options{
		DBPath: filepath.Join(t.TempDir(), "books.db"),
		Roots:  []config.Root{{Path: only, Mode: model.ModeManaged, Media: model.MediaAudiobook, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = books.Close() })
	staging2 := t.TempDir()
	writeFile(t, filepath.Join(staging2, "01.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Chapter One",
		Artist: "Author", Album: "Tome", Track: 1, Genre: "Fiction", Audio: testaudio.AudioWithSeed(2)}))
	plan, err = books.PlanImport(ctx, waxbin.ImportRequest{Source: staging2})
	if err != nil {
		t.Fatalf("PlanImport: %v", err)
	}
	if len(plan.Actions) != 1 || plan.Actions[0].Kind != model.KindBook {
		t.Fatalf("actions = %+v, want the plain file planned as a book", plan.Actions)
	}
}

// importPlainAsBook imports a file whose tags say nothing about being a book as one, into
// a mixed managed root, and returns the library, the item and the placed file's path.
func importPlainAsBook(t *testing.T, ctx context.Context) (*waxbin.Library, model.PID, string) {
	t.Helper()
	root, acq := t.TempDir(), t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	src := filepath.Join(acq, "chapter.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Chapter One", Artist: "Tolkien",
		Album: "The Hobbit", Track: 1, Genre: "Fiction", Audio: testaudio.AudioWithSeed(7)}))
	res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: src}, model.KindBook, waxbin.AcquiredMeta{SourceType: model.SourceManual})
	if err != nil {
		t.Fatalf("ImportAcquired: %v", err)
	}
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 1 {
		t.Fatalf("apply: rep=%+v err=%v", rep, err)
	}
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("books = %d (err %v), want the import", len(books), err)
	}
	return lib, books[0].PID, books[0].DisplayPath
}

// kindRow returns an item's kind provenance row, nil when it has none.
func kindRow(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID) *model.FieldProvenance {
	t.Helper()
	rows, err := lib.Provenance(ctx, pid)
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	for i := range rows {
		if rows[i].Field == model.KindLockField {
			return &rows[i]
		}
	}
	return nil
}

// TestImportedBookKeepsItsKindAcrossScans: a file imported as a book whose tags do not say
// it is one carries a kind lock, so a forced rescan keeps it a book with its pid, play
// state and acquisition row.
func TestImportedBookKeepsItsKindAcrossScans(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, pid, _ := importPlainAsBook(t, ctx)
	if row := kindRow(t, ctx, lib, pid); row == nil || !row.Locked || row.Source != model.SourceUser {
		t.Fatalf("kind row = %+v, want a user lock", row)
	}
	if err := lib.Playback().Checkpoint(ctx, "", pid, 4000, nil); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced scan: %v", err)
	}
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatalf("item after a forced scan: %v", err)
	}
	if v.Kind != model.KindBook || v.State != model.StatePresent {
		t.Errorf("item = %s %s, want a present book", v.Kind, v.State)
	}
	if st, err := lib.Playback().State(ctx, "", pid); err != nil || st.PositionMS != 4000 {
		t.Errorf("play state = %+v (err %v), want the position kept", st, err)
	}
	if a, err := lib.Acquisition(ctx, pid); err != nil || a.SourceType != model.SourceManual {
		t.Errorf("acquisition = %+v (err %v), want the import's manual row", a, err)
	}
	if books, _ := lib.Query(ctx, query.New(query.EntityItems).Build(), ""); len(books) != 1 {
		t.Errorf("items = %d after the scan, want 1", len(books))
	}
}

// TestIgnoreLocksRederivesAnImportedKind: an --ignore-locks scan classifies by the tags
// again, so the imported file is a track, the same item turned into one in place, and its
// stale kind lock goes.
func TestIgnoreLocksRederivesAnImportedKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, pid, path := importPlainAsBook(t, ctx)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, IgnoreLocks: true}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	tracks, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "track").Build(), "")
	if err != nil || len(tracks) != 1 || tracks[0].DisplayPath != path {
		t.Fatalf("tracks = %d (err %v), want the file re-derived as a track", len(tracks), err)
	}
	if tracks[0].PID != pid {
		t.Errorf("track pid = %s, want the book's %s kept", tracks[0].PID, pid)
	}
	if row := kindRow(t, ctx, lib, tracks[0].PID); row != nil {
		t.Errorf("kind row = %+v, want the stale lock gone", row)
	}
}

// TestRestoreKeepsALockedKind: a trashed kind-locked book comes back from the trash as
// the same book, rather than as a new track its tags would make.
func TestRestoreKeepsALockedKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, pid, _ := importPlainAsBook(t, ctx)
	plan, err := lib.PlanDeletePIDs(ctx, []model.PID{pid}, model.DeleteTrash)
	if err != nil {
		t.Fatalf("plan delete: %v", err)
	}
	if _, err := lib.ApplyDelete(ctx, plan); err != nil {
		t.Fatalf("delete: %v", err)
	}
	entries, err := lib.Trash(ctx, false, 0)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash = %d (err %v), want 1", len(entries), err)
	}
	if err := lib.RestoreTrash(ctx, entries[0].PID); err != nil {
		t.Fatalf("restore: %v", err)
	}
	v, err := lib.Get(ctx, pid)
	if err != nil || v.Kind != model.KindBook || v.State != model.StatePresent {
		t.Fatalf("restored item = %+v (err %v), want the present book", v, err)
	}
	if tracks, _ := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "track").Build(), ""); len(tracks) != 0 {
		t.Errorf("tracks = %d after the restore, want none", len(tracks))
	}
}

// TestLockKindField: kind locks and unlocks like any lock-only field, on a track or a book.
func TestLockKindField(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Song", "Band", "Record", 1))
	writeFile(t, filepath.Join(root, "Author", "Tome", "01.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Chapter", Artist: "Author", Album: "Tome", TXXX: []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "Reader"}},
		Audio: testaudio.AudioWithSeed(4)}))
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	for _, title := range []string{"Song", "Tome"} {
		pid := itemPIDByTitle(t, ctx, lib, title)
		if err := lib.Lock(ctx, pid, model.KindLockField); err != nil {
			t.Fatalf("lock %s kind: %v", title, err)
		}
		if row := kindRow(t, ctx, lib, pid); row == nil || !row.Locked {
			t.Fatalf("%s kind row = %+v, want locked", title, row)
		}
		if err := lib.Unlock(ctx, pid, model.KindLockField); err != nil {
			t.Fatalf("unlock %s kind: %v", title, err)
		}
		if row := kindRow(t, ctx, lib, pid); row != nil {
			t.Errorf("%s kind row = %+v after unlock, want none", title, row)
		}
	}
}

// TestMovedFileKeepsItsLockedKind: a kind-locked file moved within its library is found
// by its audio before its new path has a row, so it keeps its kind and its item.
func TestMovedFileKeepsItsLockedKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, pid, path := importPlainAsBook(t, ctx)
	moved := filepath.Join(filepath.Dir(filepath.Dir(path)), "Moved", filepath.Base(path))
	if err := os.MkdirAll(filepath.Dir(moved), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	v, err := lib.Get(ctx, pid)
	if err != nil || v.Kind != model.KindBook || v.DisplayPath != moved {
		t.Fatalf("item = %+v (err %v), want the book at its new path", v, err)
	}
}

// TestUnlockedKindLeavesNoRow: unlocking an imported book's kind drops its row, since the
// next scan derives the kind again and a row would name a choice that no longer holds.
func TestUnlockedKindLeavesNoRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, pid, _ := importPlainAsBook(t, ctx)
	if err := lib.Unlock(ctx, pid, model.KindLockField); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if row := kindRow(t, ctx, lib, pid); row != nil {
		t.Errorf("kind row = %+v after unlock, want none", row)
	}
}

// TestTrashedBookMovedBackByHandKeepsItsKind: a kind-locked book's file put back from the
// trash by hand, at its old path or elsewhere in the library, is found through the trash
// journal and comes back as the same book rather than a new track.
func TestTrashedBookMovedBackByHandKeepsItsKind(t *testing.T) {
	t.Parallel()
	for _, elsewhere := range []bool{false, true} {
		ctx := context.Background()
		lib, pid, path := importPlainAsBook(t, ctx)
		plan, err := lib.PlanDeletePIDs(ctx, []model.PID{pid}, model.DeleteTrash)
		if err != nil {
			t.Fatalf("plan delete: %v", err)
		}
		if _, err := lib.ApplyDelete(ctx, plan); err != nil {
			t.Fatalf("delete: %v", err)
		}
		entries, err := lib.Trash(ctx, false, 0)
		if err != nil || len(entries) != 1 {
			t.Fatalf("trash = %d (err %v), want 1", len(entries), err)
		}
		dst := path
		if elsewhere {
			dst = filepath.Join(filepath.Dir(filepath.Dir(path)), "Back", filepath.Base(path))
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(entries[0].TrashDisplay, dst); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
			t.Fatalf("scan: %v", err)
		}
		v, err := lib.Get(ctx, pid)
		if err != nil || v.Kind != model.KindBook || v.State != model.StatePresent {
			t.Errorf("elsewhere %v: item = %+v (err %v), want the present book", elsewhere, v, err)
		}
		if tracks, _ := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "track").Build(), ""); len(tracks) != 0 {
			t.Errorf("elsewhere %v: tracks = %d, want none", elsewhere, len(tracks))
		}
	}
}

// TestFolderImportClassifiesAgainstItsLibrary: a folder import whose only route is a
// library declared audiobook makes a plain file a book there, by the library's rule and so
// with no kind lock; the same file into a mixed root is a track; and a folder import forced
// to a kind its tags and library would not give the file pins it with a lock.
func TestFolderImportClassifiesAgainstItsLibrary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	plain := func(staging string, seed byte) {
		writeFile(t, filepath.Join(staging, "chapter.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Chapter One",
			Artist: "Author", Album: "Tome", Track: 1, Genre: "Fiction", Audio: testaudio.AudioWithSeed(seed)}))
	}
	imported := func(lib *waxbin.Library, req waxbin.ImportRequest) *model.ItemView {
		t.Helper()
		plan, err := lib.PlanImport(ctx, req)
		if err != nil {
			t.Fatalf("PlanImport: %v", err)
		}
		if rep, err := lib.ApplyImport(ctx, plan); err != nil || rep.Imported != 1 {
			t.Fatalf("ApplyImport: rep=%+v err=%v (actions %+v)", rep, err, plan.Actions)
		}
		items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
		if err != nil || len(items) != 1 {
			t.Fatalf("items = %d (err %v), want the import", len(items), err)
		}
		return items[0]
	}

	books, staging := t.TempDir(), t.TempDir()
	lib, err := waxbin.OpenSeeded(t, ctx, waxbin.Options{
		DBPath: filepath.Join(t.TempDir(), "books.db"),
		Roots:  []config.Root{{Path: books, Mode: model.ModeManaged, Media: model.MediaAudiobook, Profile: "waxbin-native"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	plain(staging, 1)
	if v := imported(lib, waxbin.ImportRequest{Source: staging}); v.Kind != model.KindBook {
		t.Errorf("import into an audiobook library = %s, want a book", v.Kind)
	} else if row := kindRow(t, ctx, lib, v.PID); row != nil {
		t.Errorf("kind row = %+v, want none for a kind the library gives", row)
	}

	mixed := openManaged(t, ctx, filepath.Join(t.TempDir(), "mixed.db"), t.TempDir())
	staging = t.TempDir()
	plain(staging, 2)
	if v := imported(mixed, waxbin.ImportRequest{Source: staging}); v.Kind != model.KindTrack {
		t.Errorf("import into a mixed library = %s, want a track", v.Kind)
	}

	forced := openManaged(t, ctx, filepath.Join(t.TempDir(), "forced.db"), t.TempDir())
	staging = t.TempDir()
	plain(staging, 3)
	v := imported(forced, waxbin.ImportRequest{Source: staging, Kind: model.KindBook})
	if v.Kind != model.KindBook {
		t.Errorf("forced import = %s, want a book", v.Kind)
	}
	if row := kindRow(t, ctx, forced, v.PID); row == nil || !row.Locked || row.Source != model.SourceUser {
		t.Errorf("kind row = %+v, want a user lock for the forced kind", row)
	}
}

// TestAJoinedImportKeepsTheStandingAcquisition: a file acquired into an item that stood
// before it (a book's next part, an encoding taking a track over) keeps the origin the item
// was acquired from, taking nothing from an event for another acquisition.
func TestAJoinedImportKeepsTheStandingAcquisition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	acq := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	apply := func(src string, kind model.Kind, m waxbin.AcquiredMeta) inbox.FileOutcome {
		t.Helper()
		res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: src}, kind, m)
		if err != nil {
			t.Fatalf("ImportAcquired %s: %v", src, err)
		}
		rep, err := lib.ApplyImport(ctx, res.Plan)
		if err != nil || len(rep.Files) != 1 {
			t.Fatalf("ApplyImport %s: %+v, %v", src, rep, err)
		}
		return rep.Files[0]
	}
	partOne, partTwo := filepath.Join(acq, "01.mp3"), filepath.Join(acq, "02.mp3")
	stageBookPart(t, partOne, "Dune", 1, true, 1)
	stageBookPart(t, partTwo, "Dune", 2, true, 2)
	apply(partOne, model.KindBook, waxbin.AcquiredMeta{SourceType: model.SourceYouTube, SourceURL: "https://first.example/1"})
	if f := apply(partTwo, model.KindBook, waxbin.AcquiredMeta{SourceType: model.SourceYouTube,
		SourceURL: "https://second.example/2", Provider: "uploader"}); f.Verdict != scan.VerdictJoined {
		t.Errorf("part 2 = %+v, want it joined to the book", f)
	}
	book := oneBook(t, ctx, lib, 2)
	if row, err := lib.Acquisition(ctx, book.PID); err != nil || row.SourceType != model.SourceYouTube ||
		row.SourceURL != "https://first.example/1" || row.Provider != "" {
		t.Errorf("book acquisition = %+v (err %v), want its own origin, with nothing of a part acquired on its own", row, err)
	}

	samples := testaudio.RichSignal(22050, 2, testaudio.MusicalPartials, 52)
	const rec = "4e2b1b2a-0000-4000-8000-0000000000d2"
	created := apply(stageRecording(t, t.TempDir(), "mp3", samples, rec), model.KindTrack,
		waxbin.AcquiredMeta{SourceType: model.SourceYouTube, SourceURL: "https://first.example/song"})
	if f := apply(stageRecording(t, t.TempDir(), "flac", samples, rec), model.KindTrack,
		waxbin.AcquiredMeta{SourceType: model.SourceManual, SourceURL: "https://second.example/song", Provider: "uploader"}); f.Verdict != scan.VerdictJoined || f.ItemPID != created.ItemPID {
		t.Errorf("flac = %+v, want it to have taken %s over", f, created.ItemPID)
	}
	if row, err := lib.Acquisition(ctx, created.ItemPID); err != nil || row.SourceType != model.SourceYouTube ||
		row.SourceURL != "https://first.example/song" || row.Provider != "" {
		t.Errorf("track acquisition = %+v (err %v), want the origin it was acquired from, untouched by a manual event", row, err)
	}
}

// stageTrack writes one track of an album by a band, with its own audio, and returns it
// as an acquired file.
func stageTrack(t *testing.T, dir, title string, track int, seed byte) waxbin.AcquiredFile {
	t.Helper()
	path := filepath.Join(dir, fmt.Sprintf("%02d.mp3", track))
	writeFile(t, path, testaudio.BuildMP3WithAudio(title, "Band", "Record", track, testaudio.AudioWithSeed(seed)))
	return waxbin.AcquiredFile{Path: path}
}

// TestAcquiredUnitHoldsAnAlbumWhoseTrackCannotLand: a unit asked to land whole keeps every
// track of an album in place when one of them cannot land, and says so for each; asked
// nothing, the others land and only the blocked one waits.
func TestAcquiredUnitHoldsAnAlbumWhoseTrackCannotLand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, whole := range []bool{true, false} {
		root, acq := t.TempDir(), t.TempDir()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		files := []waxbin.AcquiredFile{stageTrack(t, acq, "One", 1, 81), stageTrack(t, acq, "Two", 2, 82), stageTrack(t, acq, "Three", 3, 83)}
		writeFile(t, filepath.Join(root, "Band", "Record", "02 - Two.mp3"), []byte("taken"))
		res, err := lib.ImportAcquiredUnit(ctx, files, model.KindTrack, waxbin.AcquiredMeta{HoldUnits: whole})
		if err != nil {
			t.Fatalf("ImportAcquiredUnit: %v", err)
		}
		codes := []inbox.HoldCode{res.Files[0].Code, res.Files[1].Code, res.Files[2].Code}
		want := []inbox.HoldCode{"", inbox.HoldExists, ""}
		if whole {
			want = []inbox.HoldCode{inbox.HoldAlbum, inbox.HoldExists, inbox.HoldAlbum}
		}
		if !slices.Equal(codes, want) {
			t.Errorf("whole %v: codes = %v, want %v (files %+v)", whole, codes, want, res.Files)
		}
		if got := res.Plan.Importable(); got != map[bool]int{true: 0, false: 2}[whole] {
			t.Errorf("whole %v: importable = %d", whole, got)
		}
	}
}

// TestAcquiredUnitSeesItsOwnDestinations: two files of one unit that render to one place
// are planned together, so the second is held for the first rather than failing when the
// first has landed there.
func TestAcquiredUnitSeesItsOwnDestinations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	acq := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	first := stageTrack(t, filepath.Join(acq, "a"), "Song", 1, 84)
	second := stageTrack(t, filepath.Join(acq, "b"), "Song", 1, 85)
	res, err := lib.ImportAcquiredUnit(ctx, []waxbin.AcquiredFile{first, second}, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil {
		t.Fatalf("ImportAcquiredUnit: %v", err)
	}
	if res.Files[0].Outcome != inbox.OutcomeImport || res.Files[1].Outcome != inbox.OutcomeQuarantine || res.Files[1].Code != inbox.HoldClaimed {
		t.Fatalf("files = %+v, want the first to import and the second held for it", res.Files)
	}
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Imported != 1 || rep.Errored != 0 || rep.Quarantined != 1 {
		t.Errorf("apply = %+v (err %v), want one import and one quarantine", rep, err)
	}
}

// TestAcquiredUnitHoldsAnAlbumWhoseTrackIsRefusedWhilePlanning: an album asked to land whole
// stays where it is when one of its tracks is refused before it has a destination: one
// staged in a read-only library, whose tags still name the album, and one no tag can be read
// from, which holds every unit the request carries.
func TestAcquiredUnitHoldsAnAlbumWhoseTrackIsRefusedWhilePlanning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, refusal := range []inbox.HoldCode{inbox.HoldReadOnlySource, inbox.HoldUnreadable} {
		root, acq, held := t.TempDir(), t.TempDir(), t.TempDir()
		lib, err := waxbin.OpenSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: []config.Root{
			{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}, {Path: held, Mode: model.ModeInPlace}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lib.Close() })
		files := []waxbin.AcquiredFile{stageTrack(t, acq, "One", 1, 81), stageTrack(t, acq, "Two", 2, 82), stageTrack(t, acq, "Three", 3, 83)}
		switch refusal {
		case inbox.HoldReadOnlySource:
			files[1] = stageTrack(t, held, "Two", 2, 82)
			setReadOnly(t, ctx, lib, libraryPIDFor(t, ctx, lib, held), true)
		case inbox.HoldUnreadable:
			// The file turns into a folder: it is there, but no tag can be read from it.
			if err := os.Remove(files[1].Path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(files[1].Path, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		res, err := lib.ImportAcquiredUnit(ctx, files, model.KindTrack, waxbin.AcquiredMeta{HoldUnits: true})
		if err != nil {
			t.Fatalf("ImportAcquiredUnit: %v", err)
		}
		codes := []inbox.HoldCode{res.Files[0].Code, res.Files[1].Code, res.Files[2].Code}
		if want := []inbox.HoldCode{inbox.HoldAlbum, refusal, inbox.HoldAlbum}; !slices.Equal(codes, want) || res.Plan.Importable() != 0 {
			t.Errorf("%s: codes = %v, want %v and nothing importable", refusal, codes, want)
		}
	}
}

// TestAcquiredBookPartsStampTheBookQuietly: a book acquired part by part, or handed over
// as one unit, records its origin on the book the first part made, and every later part,
// which joins the book by a part edge, fills what that record lacks rather than warning
// that no item backs it: a part's event naming the same acquisition in more detail adds
// the detail, and one naming another acquisition leaves the record alone.
func TestAcquiredBookPartsStampTheBookQuietly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		asUnit bool
	}{{"one at a time", false}, {"as a unit", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			acq := t.TempDir()
			logs := &messages{}
			lib, err := waxbin.OpenSeeded(t, ctx, waxbin.Options{
				DBPath: filepath.Join(t.TempDir(), "catalog.db"),
				Roots:  []config.Root{{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "waxbin-native"}},
				Logger: slog.New(logs),
			})
			if err != nil {
				t.Fatalf("open library: %v", err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			// Part two names part one's acquisition with the version part one's event lacked;
			// part three names an acquisition of its own.
			events := []waxbin.AcquiredMeta{
				{SourceType: model.SourceYouTube, SourceURL: "https://y/watch?v=1", Provider: "waxtap"},
				{SourceType: model.SourceYouTube, SourceURL: "https://y/watch?v=1", Provider: "waxtap", ProviderVersion: "2"},
				{SourceType: model.SourceYouTube, SourceURL: "https://y/watch?v=3", Provider: "waxtap", ProviderVersion: "3"},
			}
			var files []waxbin.AcquiredFile
			var outcomes []inbox.FileOutcome
			for i := 1; i <= 3; i++ {
				src := filepath.Join(acq, fmt.Sprintf("part%d.mp3", i))
				writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Chapter", Artist: "Author",
					Album: "Long Book", Track: i, TrackTotal: 3, Audio: testaudio.AudioWithSeed(byte(i))}))
				files = append(files, waxbin.AcquiredFile{Path: src})
				if tc.asUnit {
					continue
				}
				res, err := lib.ImportAcquired(ctx, files[i-1], model.KindBook, events[i-1])
				if err != nil {
					t.Fatalf("ImportAcquired part %d: %v", i, err)
				}
				rep, err := lib.ApplyImport(ctx, res.Plan)
				if err != nil || rep.Imported != 1 {
					t.Fatalf("ApplyImport part %d: rep=%+v err=%v", i, rep, err)
				}
				outcomes = append(outcomes, rep.Files...)
			}
			want := events[0]
			want.ProviderVersion = "2"
			if tc.asUnit {
				res, err := lib.ImportAcquiredUnit(ctx, files, model.KindBook, events[0])
				if err != nil {
					t.Fatalf("ImportAcquiredUnit: %v", err)
				}
				rep, err := lib.ApplyImport(ctx, res.Plan)
				if err != nil || rep.Imported != 3 {
					t.Fatalf("ApplyImport: rep=%+v err=%v", rep, err)
				}
				outcomes, want = rep.Files, events[0]
			}
			books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
			if err != nil || len(books) != 1 {
				t.Fatalf("books = %d (err %v), want one", len(books), err)
			}
			book := books[0]
			parts, err := lib.ItemFiles(ctx, book.PID)
			if err != nil || len(parts) != 3 || parts[0].Role != "primary" || parts[1].Role != "part" || parts[2].Role != "part" {
				t.Fatalf("parts = %+v (err %v), want a primary and two parts on the one book", parts, err)
			}
			if len(outcomes) != 3 {
				t.Fatalf("outcomes = %+v, want one per part", outcomes)
			}
			for i, o := range outcomes {
				verdict := scan.VerdictJoined
				if i == 0 {
					verdict = scan.VerdictCreated
				}
				if o.ItemPID != book.PID || o.Verdict != verdict {
					t.Errorf("part %d = %+v, want %s on the book %s", i+1, o, verdict, book.PID)
				}
			}
			a, err := lib.Acquisition(ctx, book.PID)
			if err != nil {
				t.Fatalf("Acquisition: %v", err)
			}
			if a.SourceType != want.SourceType || a.SourceURL != want.SourceURL || a.Provider != want.Provider ||
				a.ProviderVersion != want.ProviderVersion || a.SourceID != "" {
				t.Errorf("book origin = %+v, want %+v", a, want)
			}
			for _, line := range logs.msgs {
				if strings.Contains(line, "acquisition provenance") {
					t.Errorf("a part's stamp warned: %s", line)
				}
			}
		})
	}
}

// TestAnAcquiredAlbumRecordsEachTracksOwnAddress: a playlist downloaded as an album lands
// as one unit, each track recording the address of its own video beside the acquisition's
// source type and provider, and owing its file nothing. A file naming no address takes the
// acquisition's, and one naming only a url takes no id from it.
func TestAnAcquiredAlbumRecordsEachTracksOwnAddress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	acq := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	files := []waxbin.AcquiredFile{stageTrack(t, acq, "One", 1, 91), stageTrack(t, acq, "Two", 2, 92), stageTrack(t, acq, "Three", 3, 93)}
	files[0].SourceURL, files[0].SourceID = "https://y/watch?v=one", "one"
	files[1].SourceURL = "https://y/watch?v=two"
	res, err := lib.ImportAcquiredUnit(ctx, files, model.KindTrack, waxbin.AcquiredMeta{SourceType: model.SourceYouTube,
		SourceURL: "https://y/playlist?list=PL", SourceID: "PL", Provider: "waxtap", ProviderVersion: "1"})
	if err != nil {
		t.Fatalf("ImportAcquiredUnit: %v", err)
	}
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 3 {
		t.Fatalf("ApplyImport: %+v, %v", rep, err)
	}
	for title, want := range map[string][2]string{
		"One": {"https://y/watch?v=one", "one"}, "Two": {"https://y/watch?v=two", ""}, "Three": {"https://y/playlist?list=PL", "PL"},
	} {
		pid := itemPIDByTitle(t, ctx, lib, title)
		a, err := lib.Acquisition(ctx, pid)
		if err != nil {
			t.Fatalf("Acquisition of %s: %v", title, err)
		}
		if got := [2]string{a.SourceURL, a.SourceID}; got != want || a.SourceType != model.SourceYouTube || a.Provider != "waxtap" || a.ProviderVersion != "1" {
			t.Errorf("%s origin = %+v, want %v by waxtap 1", title, a, want)
		}
		if owed := owedOn(t, ctx, lib, pid); len(owed) != 0 {
			t.Errorf("%s owes its file %v", title, owed)
		}
	}
}

// TestAnAcquiredBookRecordsTheAddressOfTheWholeBook: a book's parts make one item, so a book
// handed over in several parts records the acquisition's address whatever its parts name, or
// with none the address of the part that made it, while a book of one file, as each video of
// a playlist of whole audiobooks is, records its file's own.
func TestAnAcquiredBookRecordsTheAddressOfTheWholeBook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const playlist = "https://y/playlist?list=PL"
	for _, c := range []struct {
		name, unit string
		albums     []string
		total      int
		want       map[string]string
	}{
		{"parts under a playlist", playlist, []string{"Long Book", "Long Book"}, 0, map[string]string{"Long Book": playlist}},
		{"parts under no address", "", []string{"Long Book", "Long Book"}, 2, map[string]string{"Long Book": "https://y/watch?v=1"}},
		{"whole books under a playlist", playlist, []string{"First Book", "Second Book"}, 0,
			map[string]string{"First Book": "https://y/watch?v=1", "Second Book": "https://y/watch?v=2"}},
	} {
		acq := t.TempDir()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
		var files []waxbin.AcquiredFile
		for i, album := range c.albums {
			src := filepath.Join(acq, fmt.Sprintf("part%d.mp3", i+1))
			spec := testaudio.MP3Spec{Title: "Chapter", Artist: "Author", Album: album, Audio: testaudio.AudioWithSeed(byte(i + 1))}
			if c.total > 0 {
				spec.Track, spec.TrackTotal = i+1, c.total
			}
			writeFile(t, src, testaudio.BuildMP3FromSpec(spec))
			files = append(files, waxbin.AcquiredFile{Path: src, SourceURL: fmt.Sprintf("https://y/watch?v=%d", i+1)})
		}
		res, err := lib.ImportAcquiredUnit(ctx, files, model.KindBook, waxbin.AcquiredMeta{SourceType: model.SourceYouTube, SourceURL: c.unit})
		if err != nil {
			t.Fatalf("%s: ImportAcquiredUnit: %v", c.name, err)
		}
		if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != len(files) {
			t.Fatalf("%s: ApplyImport: %+v, %v", c.name, rep, err)
		}
		for title, want := range c.want {
			if a, err := lib.Acquisition(ctx, itemPIDByTitle(t, ctx, lib, title)); err != nil || a.SourceURL != want {
				t.Errorf("%s: %s origin = %+v (err %v), want %s", c.name, title, a, err, want)
			}
		}
	}
}

// TestABookAcquiredPartByPartRecordsTheAcquisitionsAddress: a book whose parts come in one
// call at a time, as each download finishes, records the acquisition's address as it would
// handed over whole, whenever the book has other parts: by the count its assignment or its
// tags give, by the parts the catalog holds of it, or by the files of its import that a
// broken download kept from landing. A part an assignment files with no count may have
// others yet, whether they are planned before it lands or after; only a count of one
// makes it a whole book, which records its own.
func TestABookAcquiredPartByPartRecordsTheAcquisitionsAddress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const playlist = "https://y/playlist?list=PL"
	acquisition := func(book *waxbin.AcquiredBook, version string) waxbin.AcquiredMeta {
		return waxbin.AcquiredMeta{SourceType: model.SourceYouTube, SourceURL: playlist, Provider: "waxtap",
			ProviderVersion: version, Book: book}
	}
	part := func(spec testaudio.MP3Spec, n int) waxbin.AcquiredFile {
		src := filepath.Join(t.TempDir(), fmt.Sprintf("part%d.mp3", n))
		writeFile(t, src, testaudio.BuildMP3FromSpec(spec))
		return waxbin.AcquiredFile{Path: src, SourceURL: fmt.Sprintf("https://y/watch?v=%d", n)}
	}
	plan := func(lib *waxbin.Library, m waxbin.AcquiredMeta, files ...waxbin.AcquiredFile) *waxbin.AcquiredUnitResult {
		t.Helper()
		res, err := lib.ImportAcquiredUnit(ctx, files, model.KindBook, m)
		if err != nil {
			t.Fatalf("ImportAcquiredUnit: %v", err)
		}
		return res
	}
	apply := func(lib *waxbin.Library, res *waxbin.AcquiredUnitResult, want int) {
		t.Helper()
		if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != want {
			t.Fatalf("ApplyImport = %+v (err %v), want %d imported", rep, err, want)
		}
	}
	land := func(lib *waxbin.Library, m waxbin.AcquiredMeta, want int, files ...waxbin.AcquiredFile) {
		t.Helper()
		apply(lib, plan(lib, m, files...), want)
	}
	origin := func(lib *waxbin.Library, parts int) *model.Acquisition {
		t.Helper()
		a, err := lib.Acquisition(ctx, acquiredBook(t, ctx, lib, parts).PID)
		if err != nil {
			t.Fatalf("Acquisition: %v", err)
		}
		return a
	}
	open := func() *waxbin.Library {
		return openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	}
	counted := &waxbin.AcquiredBook{Title: "Long Book", Author: "Author", Parts: 2}

	lib := open()
	first := part(titled("One", 1), 1)
	first.Part = 1
	land(lib, acquisition(counted, ""), 1, first)
	if a := origin(lib, 1); a.SourceURL != playlist {
		t.Errorf("a first part of a book counted two parts: origin = %+v, want %s", a, playlist)
	}
	second := part(titled("Two", 2), 2)
	second.Part = 2
	land(lib, acquisition(&waxbin.AcquiredBook{PID: acquiredBook(t, ctx, lib, 1).PID}, "2"), 1, second)
	if a := origin(lib, 2); a.SourceURL != playlist || a.ProviderVersion != "2" {
		t.Errorf("a later part added by the book's pid: origin = %+v, want %s filled with version 2", a, playlist)
	}

	lib = open()
	land(lib, acquisition(nil, ""), 1, part(testaudio.MP3Spec{Title: "Chapter", Artist: "Author", Album: "Long Book",
		Track: 1, TrackTotal: 2, Audio: testaudio.AudioWithSeed(1)}, 1))
	if a := origin(lib, 1); a.SourceURL != playlist {
		t.Errorf("a first part whose tags count two parts: origin = %+v, want %s", a, playlist)
	}

	lib = open()
	broken := part(titled("Two", 2), 2)
	if err := os.Remove(broken.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(broken.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	land(lib, acquisition(&waxbin.AcquiredBook{Title: "Long Book", Author: "Author"}, ""), 1, part(titled("One", 1), 1), broken)
	if a := origin(lib, 1); a.SourceURL != playlist {
		t.Errorf("a part landing beside a broken download: origin = %+v, want %s", a, playlist)
	}

	named := &waxbin.AcquiredBook{Title: "Long Book", Author: "Author"}
	lib = open()
	land(lib, acquisition(named, ""), 1, part(titled("One", 1), 1))
	if a := origin(lib, 1); a.SourceURL != playlist {
		t.Errorf("a first part its assignment gives no count: origin = %+v, want %s", a, playlist)
	}
	land(lib, acquisition(named, ""), 1, part(titled("Two", 2), 2))
	if a := origin(lib, 2); a.SourceURL != playlist {
		t.Errorf("the next part by the same assignment: origin = %+v, want %s", a, playlist)
	}

	lib = open()
	early := []*waxbin.AcquiredUnitResult{
		plan(lib, acquisition(named, ""), part(titled("One", 1), 1)),
		plan(lib, acquisition(named, ""), part(titled("Two", 2), 2)),
	}
	for _, res := range early {
		apply(lib, res, 1)
	}
	if a := origin(lib, 2); a.SourceURL != playlist {
		t.Errorf("two parts planned before either landed: origin = %+v, want %s", a, playlist)
	}

	lib = open()
	whole := &waxbin.AcquiredBook{Title: "Short Book", Author: "Author", Parts: 1}
	land(lib, acquisition(whole, ""), 1, part(titled("Whole", 1), 1))
	if a := origin(lib, 1); a.SourceURL != "https://y/watch?v=1" {
		t.Errorf("a book its assignment counts one part: origin = %+v, want the file's own address", a)
	}
}

// sortedPIDs is the pids of items, in order.
func sortedPIDs(items []*model.ItemView) []model.PID {
	var out []model.PID
	for _, it := range items {
		out = append(out, it.PID)
	}
	slices.Sort(out)
	return out
}

// TestAnAcquiredRipIsCarvedAtImport: a cue rip handed over with its sheet is cataloged at
// import as the tracks the sheet carves, each with the acquisition, because the file's own
// companions land beside it before it is read; a scan after it finds nothing to reshape.
func TestAnAcquiredRipIsCarvedAtImport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	rip := writeCueRip(t, t.TempDir(), 7, "One", "Two")
	res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: rip}, model.KindTrack, waxbin.AcquiredMeta{
		SourceType: model.SourceYouTube, SourceURL: "https://y/rip", Provider: "waxtap"})
	if err != nil {
		t.Fatalf("ImportAcquired: %v", err)
	}
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Imported != 1 || rep.Sidecars != 1 {
		t.Fatalf("ApplyImport: rep=%+v err=%v, want the file and its sheet carried in", rep, err)
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 2 || !items[0].Virtual || !items[1].Virtual {
		t.Fatalf("items = %+v (err %v), want the rip's two tracks", items, err)
	}
	for _, it := range items {
		if a, err := lib.Acquisition(ctx, it.PID); err != nil || a.SourceURL != "https://y/rip" {
			t.Errorf("%s acquisition = %+v (err %v), want the rip's event", it.Title, a, err)
		}
	}
	if f := rep.Files[0]; f.Verdict != scan.VerdictCreated || f.ItemPID != "" {
		t.Errorf("outcome = %+v, want the tracks created with no one item named", f)
	}
	scanLib(t, ctx, lib)
	after, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || !slices.Equal(sortedPIDs(after), sortedPIDs(items)) {
		t.Errorf("items after a scan = %+v (err %v), want the same two tracks", after, err)
	}
}

// TestReimportOfAGoneRipKeepsItsTracks: a rip whose file went missing, handed back with
// its sheet, is carved again at import, so both tracks come back on their own pids and
// take the event. Read as one whole file first, the second track would be folded into the
// first and minted anew at the next scan, its plays and stars left on the first.
func TestReimportOfAGoneRipKeepsItsTracks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	dir := filepath.Join(root, "Rip Artist", "Rip Album")
	writeCueRip(t, dir, 7, "One", "Two")
	scanLib(t, ctx, lib)
	one, two := itemPIDByTitle(t, ctx, lib, "One"), itemPIDByTitle(t, ctx, lib, "Two")
	acq := t.TempDir()
	for _, n := range []string{"album.wav", "album.cue"} {
		if err := os.Rename(filepath.Join(dir, n), filepath.Join(acq, n)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{ForceReconcile: true}); err != nil {
		t.Fatal(err)
	}
	if v, err := lib.Get(ctx, two); err != nil || v.State != model.StateMissing {
		t.Fatalf("second track after its file left = %+v (err %v), want it missing", v, err)
	}
	res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: filepath.Join(acq, "album.wav")}, model.KindTrack,
		waxbin.AcquiredMeta{SourceType: model.SourceYouTube, SourceURL: "https://y/again", Provider: "waxtap"})
	if err != nil {
		t.Fatalf("ImportAcquired: %v", err)
	}
	if a := res.Plan.Actions[0]; a.Outcome != inbox.OutcomeImport || a.Restores == "" {
		t.Fatalf("action = %+v, want the gone rip restored", a)
	}
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Imported != 1 || rep.Files[0].Restores != res.Plan.Actions[0].Restores {
		t.Fatalf("ApplyImport: rep=%+v err=%v, want the restore reported", rep, err)
	}
	for _, pid := range []model.PID{one, two} {
		v, err := lib.Get(ctx, pid)
		if err != nil || v.State != model.StatePresent {
			t.Errorf("track %s = %+v (err %v), want it back on its own pid", pid, v, err)
			continue
		}
		if a, err := lib.Acquisition(ctx, pid); err != nil || a.SourceURL != "https://y/again" {
			t.Errorf("%s acquisition = %+v (err %v), want the event it came back with", v.Title, a, err)
		}
	}
	scanLib(t, ctx, lib)
	after, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || !slices.Equal(sortedPIDs(after), sortedPIDs([]*model.ItemView{{PID: one}, {PID: two}})) {
		t.Errorf("items after a scan = %+v (err %v), want the same two tracks", after, err)
	}
}

// TestAnImportTakesAFilesOwnLyrics: a staged file's lyrics sidecar is beside it when the
// import catalogs it, so the item has its lyrics without waiting for a scan.
func TestAnImportTakesAFilesOwnLyrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	acq := t.TempDir()
	src := filepath.Join(acq, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3WithAudio("Song", "Band", "Record", 1, testaudio.AudioWithSeed(3)))
	writeFile(t, filepath.Join(acq, "song.lrc"), []byte("[00:00.00]hi\n[00:01.00]there\n"))
	res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: src}, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil {
		t.Fatalf("ImportAcquired: %v", err)
	}
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 1 || rep.Sidecars != 1 {
		t.Fatalf("ApplyImport: rep=%+v err=%v, want the file and its lyrics carried in", rep, err)
	}
	ly, err := lib.Lyrics(ctx, itemPIDByTitle(t, ctx, lib, "Song"))
	if err != nil || len(ly.Synced) != 2 {
		t.Fatalf("lyrics = %+v (err %v), want the sidecar's two lines", ly, err)
	}
}

// TestAnAcquiredCopyOfARipJoinsItsTracks: the same bytes as a cataloged rip, handed over
// with their sheet, read as already present under either policy, named by the rip's first
// track; going ahead, they are carved at import and attached as a copy of every track, so
// the rip keeps its items and its local origin, and the report says the file joined as a
// copy.
func TestAnAcquiredCopyOfARipJoinsItsTracks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	writeCueRip(t, filepath.Join(root, "Rip Artist", "Rip Album"), 7, "One", "Two")
	scanLib(t, ctx, lib)
	before, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(before) != 2 {
		t.Fatalf("items = %+v (err %v), want the rip's two tracks", before, err)
	}
	one := itemPIDByTitle(t, ctx, lib, "One")
	copyOf := writeCueRip(t, t.TempDir(), 7, "One", "Two")
	skipped, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: copyOf}, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil {
		t.Fatalf("ImportAcquired under skip: %v", err)
	}
	if a := skipped.Plan.Actions[0]; a.Outcome != inbox.OutcomeDuplicate || !skipped.AlreadyPresent || skipped.AlreadyPresentPID != one {
		t.Errorf("under skip = %+v with action %+v, want a duplicate already present as %s", skipped, a, one)
	}
	res, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: copyOf}, model.KindTrack, waxbin.AcquiredMeta{
		SourceType: model.SourceYouTube, SourceURL: "https://y/copy", Provider: "waxtap", DupPolicy: model.DupAllow})
	if err != nil {
		t.Fatalf("ImportAcquired: %v", err)
	}
	if !res.AlreadyPresent || res.AlreadyPresentPID != one || res.AttachedTo != one {
		t.Errorf("under allow = %+v, want the rip's first track %s present and attached to", res, one)
	}
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Imported != 1 || len(rep.Files) != 1 {
		t.Fatalf("ApplyImport: rep=%+v err=%v", rep, err)
	}
	if f := rep.Files[0]; !f.AttachedAsCopy || f.Verdict != scan.VerdictCopy {
		t.Errorf("outcome = %+v, want the file attached as a copy", f)
	}
	after, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || !slices.Equal(sortedPIDs(after), sortedPIDs(before)) {
		t.Fatalf("items after the import = %+v (err %v), want the same two tracks", after, err)
	}
	for _, it := range after {
		files, err := lib.ItemFiles(ctx, it.PID)
		if err != nil || len(files) != 2 || files[0].Role != "primary" || files[1].Role != "alternate" {
			t.Errorf("%s files = %+v (err %v), want its own and the copy", it.Title, files, err)
		}
		if _, err := lib.Acquisition(ctx, it.PID); !waxerr.Is(err, waxerr.CodeNotFound) {
			t.Errorf("%s acquisition err = %v, want none recorded on a track that stood", it.Title, err)
		}
	}
}
