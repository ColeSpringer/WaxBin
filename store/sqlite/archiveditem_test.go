package sqlite

import (
	"context"
	"strings"
	"testing"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
)

// TestADeletedSongReturnsUnderOtherTags: a song deleted, taken back or gone with its library
// and brought in again tagged as another recording is the item it was, with its plays, where
// the key its new tags make names none. The item then goes by the new key, so the old one is
// free for the recording it names.
func TestADeletedSongReturnsUnderOtherTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name string
		gone func(t *testing.T, st *Store, lib *model.Library, file model.PID)
	}{
		{"permanent", func(t *testing.T, st *Store, _ *model.Library, f model.PID) { detach(t, st, f, model.ArchivePermanent) }},
		{"taken back", func(t *testing.T, st *Store, _ *model.Library, f model.PID) { detach(t, st, f, model.ArchiveTakenBack) }},
		{"purged from the trash", func(t *testing.T, st *Store, _ *model.Library, f model.PID) {
			if err := st.DeleteTrashRow(ctx, trashFile(t, st, f)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			const wrong, right = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
			was := putTrack(t, st, lib.ID, trackSpec{path: "/lib/a.mp3", essence: "e1", content: "c1", title: "Wrong", artist: "A", mbRecording: wrong})
			c.gone(t, st, lib, was.FilePID)
			back := putTrack(t, st, lib.ID, trackSpec{path: "/lib/b.mp3", essence: "e1", content: "c2", title: "Right", artist: "B", mbRecording: right})
			if back.ItemPID != was.ItemPID || !back.Revived || back.ItemCreated {
				t.Fatalf("put = %+v, want item %s brought back", back, was.ItemPID)
			}
			if v, err := st.ItemByPID(ctx, was.ItemPID); err != nil || v.Title != "Right" || v.State != model.StatePresent {
				t.Errorf("item = %+v (err %v), want it present under its new title", v, err)
			}
			again := putTrack(t, st, lib.ID, trackSpec{path: "/lib/b.mp3", essence: "e1", content: "c2", title: "Right", artist: "B", mbRecording: right})
			if again.ItemPID != was.ItemPID || again.ItemCreated {
				t.Errorf("read again = %+v, want the same item", again)
			}
			other := putTrack(t, st, lib.ID, trackSpec{path: "/lib/c.mp3", essence: "e2", content: "c3", title: "Wrong", artist: "A", mbRecording: wrong})
			if other.ItemPID == was.ItemPID || !other.ItemCreated {
				t.Errorf("the recording it was first taken for = %+v, want an item of its own", other)
			}
		})
	}
}

// TestADeletedSongLeavesAStandingItemAlone: the audio of a deleted file does not lead to the
// item it backed while that lives on another file, nor does the key a file's tags make give
// way to it.
func TestADeletedSongLeavesAStandingItemAlone(t *testing.T) {
	t.Parallel()
	st, lib := entityFixture(t)
	dir := t.TempDir()
	const one, two = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	flac := putEncoded(t, st, lib.ID, "flac", trackSpec{path: realFile(t, dir+"/a.flac"), essence: "e1", content: "c1", title: "Song", artist: "A", mbRecording: one})
	mp3 := putEncoded(t, st, lib.ID, "mp3", trackSpec{path: realFile(t, dir+"/a.mp3"), essence: "e2", content: "c2", title: "Song", artist: "A", mbRecording: one})
	if flac.ItemPID != mp3.ItemPID {
		t.Fatalf("items = %s and %s, want one", flac.ItemPID, mp3.ItemPID)
	}
	detach(t, st, mp3.FilePID, model.ArchivePermanent)
	retagged := putEncoded(t, st, lib.ID, "mp3", trackSpec{path: realFile(t, dir+"/b.mp3"), essence: "e2", content: "c3", title: "Other", artist: "B", mbRecording: two})
	if retagged.ItemPID == flac.ItemPID || !retagged.ItemCreated {
		t.Errorf("put = %+v, want an item of its own while %s stands", retagged, flac.ItemPID)
	}
	detach(t, st, retagged.FilePID, model.ArchivePermanent)
	joined := putEncoded(t, st, lib.ID, "mp3", trackSpec{path: realFile(t, dir+"/c.mp3"), essence: "e2", content: "c4", title: "Song", artist: "A", mbRecording: one})
	if joined.ItemPID != flac.ItemPID {
		t.Errorf("put = %+v, want the item its recording id names", joined)
	}
}

// TestADeletedRipIsNoWholeSong: the file of a cue rip brought back without its sheet is a song
// of its own, not the rip's first track over the whole file.
func TestADeletedRipIsNoWholeSong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, lib := entityFixture(t)
	in := trackSpecInput(lib.ID, trackSpec{path: "/lib/album.flac", essence: "sha256:VE", content: "c1"})
	rip := model.PutScannedVirtualTracksInput{LibraryID: lib.ID, File: in.File}
	for i, w := range [][2]int64{{0, 9}, {9, 0}} {
		rip.Tracks = append(rip.Tracks, model.VirtualTrack{StartFrames: w[0], EndFrames: w[1], Track: model.Track{Artist: "A", TrackNo: i + 1},
			Item: model.PlayableItem{Kind: model.KindTrack, State: model.StatePresent, Title: "Track", IdentityKey: identity.VirtualTrackKey("sha256:VE", i+1, w[0])}})
	}
	res, err := st.PutScannedVirtualTracks(ctx, rip)
	if err != nil {
		t.Fatal(err)
	}
	var tracks []model.PID
	if err := queryEach(ctx, st.rdb(), "SELECT pid FROM playable_item", nil, func(scan func(...any) error) error {
		var p model.PID
		err := scan(&p)
		tracks = append(tracks, p)
		return err
	}); err != nil || len(tracks) != 2 {
		t.Fatalf("tracks = %v (err %v), want two", tracks, err)
	}
	detach(t, st, res.FilePID, model.ArchivePermanent)
	whole := putTrack(t, st, lib.ID, trackSpec{path: "/lib/album.flac", essence: "sha256:VE", content: "c2", title: "Album", artist: "A"})
	for _, tr := range tracks {
		if whole.ItemPID == tr {
			t.Errorf("the whole file is item %s, one of the rip's tracks", tr)
		}
	}
}

// TestADeletedBookReturnsUnderOtherTags: a book whose parts come back under another title is the
// book it was, all of them joining it.
func TestADeletedBookReturnsUnderOtherTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _ := entityFixture(t)
	lib, file := diskLibrary(t, st)
	var was model.PID
	var files []model.PID
	for i := 1; i <= 2; i++ {
		r, err := st.PutScannedBook(ctx, encodedPart(lib.ID, file("Dune/0"+string(rune('0'+i))+".mp3", string(rune('0'+i))), "bk-"+string(rune('0'+i)), "mp3", i, 1000))
		if err != nil {
			t.Fatal(err)
		}
		was, files = r.ItemPID, append(files, r.FilePID)
	}
	for _, f := range files {
		detach(t, st, f, model.ArchiveTakenBack)
	}
	for i := 1; i <= 2; i++ {
		in := encodedPart(lib.ID, file("Dune Messiah/0"+string(rune('0'+i))+".mp3", string(rune('0'+i))), "bk-"+string(rune('0'+i)), "mp3", i, 1000)
		in.Item.Title, in.Item.IdentityKey = "Dune Messiah", in.Item.IdentityKey+"messiah"
		r, err := st.PutScannedBook(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if r.ItemPID != was {
			t.Errorf("part %d = %+v, want book %s", i, r, was)
		}
	}
}

func detach(t *testing.T, st *Store, file model.PID, reason model.ArchiveReason) {
	t.Helper()
	if _, err := st.DetachFile(context.Background(), file, reason, ""); err != nil {
		t.Fatal(err)
	}
}

func putEncoded(t *testing.T, st *Store, libID int64, codec string, s trackSpec) *model.ScanItemResult {
	t.Helper()
	in := trackSpecInput(libID, s)
	in.File.Codec, in.File.SampleRate = codec, 44100
	return putTrackInput(t, st, in)
}

// TestATakeBackUndoesWhatAHostSaidOfTheImport: a song taken back is not held any more on the
// album it was put on, nor a book's part assigned to the book it was filed in, so the audio
// brought in again goes by what it says then. A deleted one keeps both.
func TestATakeBackUndoesWhatAHostSaidOfTheImport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, reason := range []model.ArchiveReason{model.ArchiveTakenBack, model.ArchivePermanent} {
		t.Run(string(reason), func(t *testing.T) {
			t.Parallel()
			st, lib := entityFixture(t)
			putTrack(t, st, lib.ID, trackSpec{path: "/lib/x/1.mp3", essence: "o1", content: "o1", title: "Own", artist: "X", albumArt: "X", album: "Standing"})
			song := trackSpec{path: "/lib/y/2.mp3", essence: "e1", content: "c1", title: "Song", artist: "Y", albumArt: "Y", album: "Mine"}
			r := putTrack(t, st, lib.ID, song)
			standing := scalarText(t, st, "SELECT pid FROM album WHERE title = 'Standing'")
			if _, err := st.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: r.ItemPID, Album: model.AlbumTarget{On: model.PID(standing)}}},
				model.Attribution{Source: model.SourceUser}, model.LockWrite{}, model.ForceAll, false); err != nil {
				t.Fatal(err)
			}
			detach(t, st, r.FilePID, reason)
			song.content = "c2"
			back := putTrack(t, st, lib.ID, song)
			on := scalarText(t, st, "SELECT al.title FROM track t JOIN album al ON al.id = t.album_id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?", string(back.ItemPID))
			want := map[model.ArchiveReason]string{model.ArchiveTakenBack: "Mine", model.ArchivePermanent: "Standing"}[reason]
			if back.ItemPID != r.ItemPID || on != want {
				t.Errorf("back = %s on %q, want %s on %q", back.ItemPID, on, r.ItemPID, want)
			}

			disk, file := diskLibrary(t, st)
			part := encodedPart(disk.ID, file("Dune/01.mp3", "1"), "bk-1", "mp3", 1, 1000)
			part.Assigned = &model.AssignedPlace{Total: 2}
			p, err := st.PutScannedBook(ctx, part)
			if err != nil {
				t.Fatal(err)
			}
			detach(t, st, p.FilePID, reason)
			if n := scalarInt(t, st, "SELECT COUNT(*) FROM assigned_part"); n != map[model.ArchiveReason]int{model.ArchivePermanent: 1}[reason] {
				t.Errorf("%d assignments left", n)
			}
		})
	}
}

func scalarText(t *testing.T, st *Store, q string, args ...any) string {
	t.Helper()
	var v string
	if err := st.rdb().QueryRowContext(context.Background(), q, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return v
}

// TestATakeBackForgetsLookupsSinceTheImport: what a pass asked about a song and the cover it was given
// since its import go with a take-back, so the next import is asked about anew. What was there
// before stays, and a delete keeps both.
func TestATakeBackForgetsLookupsSinceTheImport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, reason := range []model.ArchiveReason{model.ArchiveTakenBack, model.ArchivePermanent} {
		st, lib := entityFixture(t)
		r := putTrack(t, st, lib.ID, trackSpec{path: "/lib/1.mp3", essence: "e1", content: "c1", title: "Song", artist: "Y"})
		seen := scalarInt(t, st, "SELECT first_seen FROM file WHERE pid = ?", string(r.FilePID))
		for _, q := range []string{
			"INSERT INTO art_source(hash, data, format, size, created_at) VALUES ('h', x'00', 'png', 1, 1)",
			"INSERT INTO art_map(entity_type, entity_id, source_hash, role, source, updated_at) SELECT 'track', id, 'h', 'front', 'user', ?1 + 1 FROM playable_item",
			"INSERT INTO art_map(entity_type, entity_id, source_hash, role, source, updated_at) SELECT 'track', id, 'h', 'back', 'user', ?1 - 1 FROM playable_item",
			"INSERT INTO entity_enrichment(entity_type, entity_id, provider, matched, enriched_at) SELECT 'fields', id, 'musicbrainz', 1, ?1 + 1 FROM playable_item",
			"INSERT INTO entity_enrichment(entity_type, entity_id, provider, matched, enriched_at) SELECT 'lyrics', id, 'lrclib', 1, ?1 - 1 FROM playable_item",
		} {
			var args []any
			if strings.Contains(q, "?1") {
				args = []any{seen}
			}
			if _, err := st.wdb().ExecContext(ctx, q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		detach(t, st, r.FilePID, reason)
		want := "back lyrics"
		if reason == model.ArchivePermanent {
			want = "back,front fields,lyrics"
		}
		got := scalarText(t, st, "SELECT (SELECT group_concat(role) FROM (SELECT role FROM art_map WHERE entity_type = 'track' ORDER BY role)) || ' ' || (SELECT group_concat(entity_type) FROM (SELECT entity_type FROM entity_enrichment ORDER BY entity_type))")
		if got != want {
			t.Errorf("%s: left %q, want %q", reason, got, want)
		}
	}
}
