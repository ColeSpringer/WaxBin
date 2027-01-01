package sqlite

import (
	"context"
	"math"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// TestAlbumGainDedupsSharedRipFile: an album that mixes a single-file rip (one file,
// N virtual tracks) with a separate per-track file must weight the rip's file ONCE in
// the duration-weighted album gain, not once per virtual track. Counting it per
// virtual track over-weights the rip and skews the aggregate.
func TestAlbumGainDedupsSharedRipFile(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()

	// A 200 ms rip (file A, 15 CD frames) carved into two virtual tracks, plus a
	// separate 100 ms track (file B) in the same album (same album artist / album /
	// folder).
	vt := model.PutScannedVirtualTracksInput{
		LibraryID: lib.ID,
		File: model.File{
			Path: []byte("/lib/Band/Album/rip.flac"), DisplayPath: "/lib/Band/Album/rip.flac",
			RelPath: []byte("rip.flac"), Kind: model.FileAudio, Size: 5, MTimeNS: 1,
			ContentHash: "cripA", EssenceHash: "eripA", DurationMS: 200, ScanState: model.ScanIndexed,
		},
		Tracks: []model.VirtualTrack{
			{
				Item:        model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: "R1", IdentityKey: identity.VirtualTrackKey("eripA", 1, 0)},
				Track:       model.Track{Artist: "Band", ArtistSort: model.SortKey("Band"), AlbumArtist: "Band", Album: "Album", TrackNo: 1},
				StartFrames: 0, EndFrames: 8,
			},
			{
				Item:        model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: "R2", IdentityKey: identity.VirtualTrackKey("eripA", 2, 8)},
				Track:       model.Track{Artist: "Band", ArtistSort: model.SortKey("Band"), AlbumArtist: "Band", Album: "Album", TrackNo: 2},
				StartFrames: 8, EndFrames: 15,
			},
		},
	}
	resA, err := st.PutScannedVirtualTracks(ctx, vt)
	if err != nil {
		t.Fatalf("put virtual tracks: %v", err)
	}
	rB := putTrack(t, st, lib.ID, trackSpec{
		path: "/lib/Band/Album/02.flac", essence: "eB", content: "cB", title: "Two",
		artist: "Band", albumArt: "Band", album: "Album", durationMS: 100,
	})

	putLoudness(t, st, resA.FilePID, "eripA", -6.0, 0.8)
	putLoudness(t, st, rB.FilePID, "eB", -12.0, 0.5)

	if err := st.RefreshAlbumGain(ctx); err != nil {
		t.Fatalf("refresh album gain: %v", err)
	}

	// Correct: file A (gain -6, dur 200) weighted once, file B (gain -12, dur 100)
	// once. Over-weighting A twice would give ~-8.03 dB instead of ~-9.00 dB.
	wantGain := -10 * math.Log10((200*math.Pow(10, 0.6)+100*math.Pow(10, 1.2))/300)
	l, err := st.LoudnessByItem(ctx, rB.ItemPID)
	if err != nil {
		t.Fatalf("loudness: %v", err)
	}
	if !l.HasAlbum {
		t.Fatal("album gain not set after refresh")
	}
	if math.Abs(l.AlbumGainDB-wantGain) > 0.01 {
		t.Errorf("album gain = %.3f dB, want %.3f dB (rip file weighted once, not per virtual track)", l.AlbumGainDB, wantGain)
	}
}

// TestAlbumGainOfARipOnTwoAlbums: a rip's tracks are on two albums, as when one is put on another.
// Each has the gain of its own, a second pass changes nothing, and the rip's one file is written once,
// with the gain of the album most of its tracks are on.
func TestAlbumGainOfARipOnTwoAlbums(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	ctx := context.Background()
	track := func(no, from, to int) model.VirtualTrack {
		return model.VirtualTrack{
			Item:  model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: "R", IdentityKey: identity.VirtualTrackKey("erip", no, int64(from))},
			Track: model.Track{Artist: "Band", ArtistSort: model.SortKey("Band"), AlbumArtist: "Band", Album: "Album", TrackNo: no}, StartFrames: int64(from), EndFrames: int64(to),
		}
	}
	rip, err := st.PutScannedVirtualTracks(ctx, model.PutScannedVirtualTracksInput{
		LibraryID: lib.ID,
		File: model.File{Path: []byte("/lib/Band/Album/rip.flac"), DisplayPath: "/lib/Band/Album/rip.flac", RelPath: []byte("rip.flac"), Kind: model.FileAudio,
			Size: 5, MTimeNS: 1, ContentHash: "crip", EssenceHash: "erip", DurationMS: 100, ScanState: model.ScanIndexed},
		Tracks: []model.VirtualTrack{track(1, 0, 3), track(2, 3, 5), track(3, 5, 8)},
	})
	if err != nil {
		t.Fatal(err)
	}
	other := putTrack(t, st, lib.ID, trackSpec{path: "/lib/Band/Other/01.flac", essence: "eo", content: "co", title: "O", artist: "Band", albumArt: "Band", album: "Other", durationMS: 100})
	putLoudness(t, st, rip.FilePID, "erip", -6, 0.8)
	putLoudness(t, st, other.FilePID, "eo", -12, 0.5)
	v, err := st.ItemByPID(ctx, other.ItemPID)
	if err != nil {
		t.Fatal(err)
	}
	// The first of the rip's tracks, which any order would read first or last.
	first := model.PID(scalarStr(t, st, "SELECT pi.pid FROM playable_item pi JOIN track t ON t.item_id = pi.id WHERE t.track_no = 1 AND t.album = 'Album'"))
	rest := model.PID(scalarStr(t, st, "SELECT pi.pid FROM playable_item pi JOIN track t ON t.item_id = pi.id WHERE t.track_no = 2 AND t.album = 'Album'"))
	if _, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: first, Album: model.AlbumTarget{On: v.AlbumPID}}}, model.Attribution{}, model.LockWrite{}, model.ForceNone, false); err != nil {
		t.Fatal(err)
	}
	both := -10 * math.Log10((math.Pow(10, 0.6)+math.Pow(10, 1.2))/2)
	head := int64(0)
	for pass := range 3 {
		if err := st.RefreshAlbumGain(ctx); err != nil {
			t.Fatal(err)
		}
		for pid, want := range map[model.PID]float64{first: both, rest: -6, other.ItemPID: both} {
			if l, err := st.LoudnessByItem(ctx, pid); err != nil || !l.HasAlbum || math.Abs(l.AlbumGainDB-want) > 0.01 {
				t.Errorf("pass %d: album gain = %+v (err %v), want %.2f", pass, l, err, want)
			}
		}
		now, err := st.LatestChangeSeq(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if pass > 0 && now != head {
			t.Errorf("pass %d logged %d changes, want none", pass, now-head)
		}
		head = now
	}
	rows, err := st.ReplayGainWriteback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("%d files to write, want 2", len(rows))
	}
	for _, r := range rows {
		if want := map[model.PID]float64{rip.FilePID: -6, other.FilePID: both}[r.FilePID]; !r.HasAlbum || math.Abs(r.AlbumGainDB-want) > 0.01 {
			t.Errorf("file %s is to be written album gain %.2f, want %.2f", r.Path, r.AlbumGainDB, want)
		}
	}
}
