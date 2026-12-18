package sqlite_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// TestAGroupsAcoustIDSampleIsAPresentTrackOfItsOwnLength: the file a group's AcoustID
// fallback fingerprints is read from its start, so a rip carved by a cue sheet is sent
// with its first track's length rather than the whole image's, and a group whose first
// file is gone is sampled from a track still present.
func TestAGroupsAcoustIDSampleIsAPresentTrackOfItsOwnLength(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _, lib := openStoreAt(t)

	// One 45-minute image: the first track runs 200 s (15000 frames), the last to the end.
	windows := [][2]int64{{0, 15000}, {15000, 30000}, {30000, 0}}
	tracks := make([]model.VirtualTrack, len(windows))
	for i, w := range windows {
		tracks[i] = model.VirtualTrack{
			Item: model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: "Part " + string(rune('A'+i)),
				IdentityKey: identity.VirtualTrackKey("ess-rip", i+1, w[0])},
			Track:       model.Track{Artist: "Band", AlbumArtist: "Band", Album: "Image Album", TrackNo: i + 1},
			StartFrames: w[0], EndFrames: w[1],
		}
	}
	if _, err := st.PutScannedVirtualTracks(ctx, model.PutScannedVirtualTracksInput{
		LibraryID: lib.ID,
		File: model.File{Path: []byte("/lib/image/rip.flac"), DisplayPath: "/lib/image/rip.flac", RelPath: []byte("rip.flac"),
			Kind: model.FileAudio, Size: 100, MTimeNS: 1, DurationMS: 2700000,
			ContentHash: "c-rip", EssenceHash: "ess-rip", ScanState: model.ScanIndexed},
		Tracks: tracks,
	}); err != nil {
		t.Fatalf("put rip: %v", err)
	}

	// Two tracks of one album, the first of which has gone missing.
	var gone model.PID
	for i, name := range []string{"one", "two"} {
		path := "/lib/split/" + name + ".mp3"
		res, err := st.PutScannedTrack(ctx, model.PutScannedTrackInput{
			LibraryID: lib.ID,
			File: model.File{Path: []byte(path), DisplayPath: path, RelPath: []byte(filepath.Base(path)),
				Kind: model.FileAudio, Size: 100, MTimeNS: 1, DurationMS: int64(180000 + i*60000),
				ContentHash: "c-" + name, EssenceHash: "ess-" + name, ScanState: model.ScanIndexed},
			Item:  model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: name, IdentityKey: "essence:ess-" + name},
			Track: model.Track{Artist: "Band", AlbumArtist: "Band", Album: "Split Album", TrackNo: i + 1},
		})
		if err != nil {
			t.Fatalf("put %s: %v", name, err)
		}
		if i == 0 {
			gone = res.FilePID
		}
	}
	if _, err := st.MarkFilesMissing(ctx, []model.PID{gone}); err != nil {
		t.Fatal(err)
	}

	groups, err := st.ReleaseGroupsNeedingEnrichment(ctx, model.EnrichQueueOptions{}, 0, 10, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]model.EnrichTarget{}
	for _, g := range groups {
		got[g.Name] = g
	}
	if g := got["Image Album"]; g.FilePath != "/lib/image/rip.flac" || g.DurationSec != 200 {
		t.Errorf("the image's sample = %q for %d s, want the rip sent as its first track's 200 s", g.FilePath, g.DurationSec)
	}
	if g := got["Split Album"]; g.FilePath != "/lib/split/two.mp3" || g.DurationSec != 240 {
		t.Errorf("the split album's sample = %q for %d s, want the present track's file and its 240 s", g.FilePath, g.DurationSec)
	}
}
