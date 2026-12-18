package enrich_test

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
)

// seedTaggedDownload persists one track carrying a host's custom tags, in its own album.
func seedTaggedDownload(t *testing.T, st *sqlite.Store, libID int64, path, essence, title, artist, album string, tags map[string][]string) {
	t.Helper()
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
		Track:      model.Track{Artist: artist, AlbumArtist: artist, Album: album, TrackNo: 1},
		CustomTags: tags,
	}); err != nil {
		t.Fatalf("PutScannedTrack: %v", err)
	}
}

// TestAnExcludedGroupIsNeverAskedAbout: a cover provider keyed by title is asked about the
// group an official track holds and never about the one only a download holds, and the
// heartbeat's denominator leaves the download's group out with it.
func TestAnExcludedGroupIsNeverAskedAbout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, dbPath, lib := openStore(t)
	seedTaggedDownload(t, st, lib.ID, "/lib/dl/1.mp3", "ess-dl", "Song", "Uploader", "Song - Single",
		map[string][]string{"RELEASESTATUS": {"unofficial"}})
	seedTaggedDownload(t, st, lib.ID, "/lib/real/1.mp3", "ess-real", "Hit", "Band", "Real Album", nil)
	seedTaggedDownload(t, st, lib.ID, "/lib/other/1.mp3", "ess-other", "Miss", "Band", "Other Album", nil)

	var mu sync.Mutex
	var asked []string
	cover := &enrich.Mock{ProviderName: "titles", Caps: enrich.CapCover,
		EnrichFunc: func(_ context.Context, req enrich.Request) (*enrich.Candidate, error) {
			if req.Type != enrich.TargetReleaseGroup {
				return nil, nil
			}
			mu.Lock()
			asked = append(asked, req.Title)
			mu.Unlock()
			return &enrich.Candidate{Cover: artImg(t, "front-"+req.Title)}, nil
		}}
	svc := enrich.New(st, enrich.Config{Providers: []enrich.Provider{cover}}, nil)
	rule := query.New(query.EntityItems).Where("tag.RELEASESTATUS", query.OpIs, "unofficial").Build()

	var beats []float64
	res, err := svc.Run(ctx, enrich.RunOptions{Exclude: &rule}, func(p float64, _ string) error {
		beats = append(beats, p)
		return nil
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !slices.Equal(asked, []string{"Real Album", "Other Album"}) {
		t.Errorf("the provider was asked about %v, want the two official groups alone", asked)
	}
	if res.GroupArtEnriched != 2 || res.GroupArtMatched != 2 {
		t.Errorf("group art = %d walked / %d matched, want the two official groups", res.GroupArtEnriched, res.GroupArtMatched)
	}
	// The first walked group is half of a count of two; a count of three would make it a third.
	if len(beats) == 0 || beats[0] != 0.5 || beats[len(beats)-1] != 1 {
		t.Errorf("heartbeat = %v, want the first group as half of the count, then done", beats)
	}
	if n := scalarInt(t, roDB(t, dbPath), `SELECT COUNT(*) FROM art_map WHERE entity_type = 'release_group' AND role = 'front'`); n != 2 {
		t.Errorf("%d group fronts after the run, want the two official groups'", n)
	}

	if _, err := svc.Run(ctx, enrich.RunOptions{Exclude: &rule, Scope: &model.EnrichScope{ReleaseGroupIDs: []int64{1}}}, nil); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("a scoped run given a rule = %v, want CodeInvalid", err)
	}
}
