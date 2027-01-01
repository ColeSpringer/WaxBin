package tests

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testimage"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// owedOn lists the owed keys on an item's files, sorted and without repeats.
func owedOn(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID) []string {
	t.Helper()
	diags, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pid, Code: model.DiagTagWriteOwed})
	if err != nil {
		t.Fatalf("owed rows: %v", err)
	}
	var out []string
	for _, d := range diags {
		if !slices.Contains(out, d.TagKey) {
			out = append(out, d.TagKey)
		}
	}
	slices.Sort(out)
	return out
}

// solidPNG is a 4x4 PNG of one color, so two covers differ by their bytes.
func solidPNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png: %v", err)
	}
	return buf.Bytes()
}

// twoMemberAlbum scans two tracks of one album under root and returns the library and
// the two item pids, the first being "One".
func twoMemberAlbum(t *testing.T, ctx context.Context, txxx []testaudio.TXXXFrame) (*waxbin.Library, string, model.PID, model.PID) {
	t.Helper()
	root := t.TempDir()
	for i, title := range []string{"One", "Two"} {
		writeFile(t, filepath.Join(root, title+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: title, Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: i + 1,
			Audio: testaudio.AudioWithSeed(byte(i + 1)), TXXX: txxx,
		}))
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	return lib, root, itemPIDByTitle(t, ctx, lib, "One"), itemPIDByTitle(t, ctx, lib, "Two")
}

// TestCatalogOnlyRenameOwesItsMembers: a rename without a write-back leaves every
// member's file behind on the keying field it rewrote, until a rename that writes back.
func TestCatalogOnlyRenameOwesItsMembers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, _, one, two := twoMemberAlbum(t, ctx, nil)
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if _, err := lib.RenameEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"album": "New Album"}, waxbin.RenameOptions{}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	for _, pid := range []model.PID{one, two} {
		if got := owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"album"}) {
			t.Fatalf("owed on %s = %v, want [album]", pid, got)
		}
	}
	if _, err := lib.RenameEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"album": "Newer Album"},
		waxbin.RenameOptions{WriteBack: true}); err != nil {
		t.Fatalf("rename with write-back: %v", err)
	}
	for _, pid := range []model.PID{one, two} {
		if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
			t.Fatalf("owed on %s after the write-back = %v, want none", pid, got)
		}
	}
}

// TestCatalogOnlyAcquisitionOwesAWrite: an acquisition set without a write-back owes the
// file its tags until a write-back lands them, and a clear the lock does not hold is
// undone by the next full scan reading the tags back, which pays the row too.
func TestCatalogOnlyAcquisitionOwesAWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Song", Artist: "Band", Album: "Album",
		TXXX: []testaudio.TXXXFrame{{Desc: "SOURCE_URL", Value: "https://tagged.test/a"}},
	}))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	fixed := model.AcquisitionInput{SourceType: model.SourceManual, SourceURL: "https://fixed.test/a"}
	if err := lib.SetAcquisition(ctx, pid, fixed, waxbin.AcquisitionEditOptions{}); err != nil {
		t.Fatalf("set acquisition: %v", err)
	}
	if got := owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"acquisition"}) {
		t.Fatalf("owed = %v, want [acquisition]", got)
	}
	if err := lib.SetAcquisition(ctx, pid, fixed, waxbin.AcquisitionEditOptions{WriteBack: true}); err != nil {
		t.Fatalf("set acquisition with write-back: %v", err)
	}
	if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
		t.Fatalf("owed after the write-back = %v, want none", got)
	}

	if err := lib.ClearAcquisition(ctx, pid, waxbin.AcquisitionEditOptions{Lock: model.LockOff}); err != nil {
		t.Fatalf("clear acquisition: %v", err)
	}
	if got := owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"acquisition"}) {
		t.Fatalf("owed after the clear = %v, want [acquisition]", got)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced scan: %v", err)
	}
	if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
		t.Fatalf("owed after the scan read the tags back = %v, want none", got)
	}
}

// TestCatalogOnlyDetachOwesAWrite: a detach without a write-back leaves the file naming
// the album it left, so the release ids are owed, and a scan that re-resolves the member
// from those ids puts it back on the album, which pays them.
func TestCatalogOnlyDetachOwesAWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root, one, _ := twoMemberAlbum(t, ctx, []testaudio.TXXXFrame{
		{Desc: "MusicBrainz Album Id", Value: "14141414-1414-1414-1414-141414141414"},
		{Desc: "MusicBrainz Release Group Id", Value: "15151515-1515-1515-1515-151515151515"},
	})
	if _, err := lib.Detach(ctx, one, waxbin.DetachOptions{}); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"album.mbid", "release_group.mbid"}) {
		t.Fatalf("owed = %v, want the two release ids", got)
	}
	if _, err := meta.NewWriter().Apply(ctx, filepath.Join(root, "One.mp3"),
		[]meta.TagEdit{{Key: "COMMENT", Values: []string{"touched"}}}); err != nil {
		t.Fatalf("retag: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Fatalf("owed after the member re-joined its album = %v, want none", got)
	}
	if _, err := lib.Detach(ctx, one, waxbin.DetachOptions{WriteBack: true}); err != nil {
		t.Fatalf("detach with write-back: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Fatalf("owed after a detach that wrote back = %v, want none", got)
	}
}

// TestCatalogOnlyEntityEditOwesMemberFiles: an album field edited without a write-back
// owes every member file the fanned tag, and an edit that writes back pays them all.
func TestCatalogOnlyEntityEditOwesMemberFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, _, one, two := twoMemberAlbum(t, ctx, nil)
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"label": "Harvest"}, waxbin.EntityEditOptions{}); err != nil {
		t.Fatalf("edit label: %v", err)
	}
	for _, pid := range []model.PID{one, two} {
		if got := owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"album.label"}) {
			t.Fatalf("owed on %s = %v, want [album.label]", pid, got)
		}
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"label": "Harvest"},
		waxbin.EntityEditOptions{WriteBack: true}); err != nil {
		t.Fatalf("edit label with write-back: %v", err)
	}
	for _, pid := range []model.PID{one, two} {
		if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
			t.Fatalf("owed on %s after the write-back = %v, want none", pid, got)
		}
	}
}

// TestCatalogOnlyCoverOwesAWrite: a cover set without a write-back owes the file its
// picture. A scan re-deriving an unlocked cover from the file undoes the set and pays the
// row; a locked one keeps it owed until a write-back embeds it. An album cover owes every
// member file the same way.
func TestCatalogOnlyCoverOwesAWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root, one, two := twoMemberAlbum(t, ctx, nil)
	red, blue := solidPNG(t, color.RGBA{R: 255, A: 255}), solidPNG(t, color.RGBA{B: 255, A: 255})
	if _, err := meta.NewWriter().ApplyPicture(ctx, filepath.Join(root, "One.mp3"), meta.PictureEdit{Data: red}); err != nil {
		t.Fatalf("embed: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}

	if err := lib.SetItemArt(ctx, one, "", blue, waxbin.ArtEditOptions{}); err != nil {
		t.Fatalf("set cover: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"art"}) {
		t.Fatalf("owed = %v, want [art]", got)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced scan: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Fatalf("owed after the scan re-derived the cover = %v, want none", got)
	}

	if err := lib.SetItemArt(ctx, one, "", blue, waxbin.ArtEditOptions{Lock: model.LockOn}); err != nil {
		t.Fatalf("set locked cover: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced scan: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"art"}) {
		t.Fatalf("owed under a lock = %v, want [art] kept while the file shows another cover", got)
	}
	// Another tool embeds the locked cover, so the file agrees with the catalog.
	if _, err := meta.NewWriter().ApplyPicture(ctx, filepath.Join(root, "One.mp3"), meta.PictureEdit{Data: blue}); err != nil {
		t.Fatalf("embed the catalog's cover: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Fatalf("owed once the file carries the cover = %v, want none", got)
	}
	if err := lib.SetItemArt(ctx, one, "", red, waxbin.ArtEditOptions{Lock: model.LockOn, Force: model.ForceAll}); err != nil {
		t.Fatalf("set another locked cover: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"art"}) {
		t.Fatalf("owed = %v, want [art]", got)
	}
	if err := lib.SetItemArt(ctx, one, "", red, waxbin.ArtEditOptions{Lock: model.LockOn, Force: model.ForceAll, WriteBack: true}); err != nil {
		t.Fatalf("set cover with write-back: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Fatalf("owed after the write-back = %v, want none", got)
	}

	// Two embeds nothing, so a scan takes its cover from cover.png beside it: the set is
	// undone all the same, though the file holds no picture to compare.
	writeFile(t, filepath.Join(root, "cover.png"), red)
	if err := lib.SetItemArt(ctx, two, "", blue, waxbin.ArtEditOptions{}); err != nil {
		t.Fatalf("set cover on two: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced scan: %v", err)
	}
	if got := owedOn(t, ctx, lib, two); len(got) != 0 {
		t.Fatalf("owed on two after the scan took the folder cover = %v, want none", got)
	}

	v, err := lib.Get(ctx, two)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := lib.SetEntityArt(ctx, model.ArtAlbum, v.AlbumPID, "", red, waxbin.ArtEditOptions{}); err != nil {
		t.Fatalf("set album cover: %v", err)
	}
	for _, pid := range []model.PID{one, two} {
		if got := owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"album.art"}) {
			t.Fatalf("owed on %s = %v, want [album.art]", pid, got)
		}
	}
	if err := lib.SetEntityArt(ctx, model.ArtAlbum, v.AlbumPID, "", red, waxbin.ArtEditOptions{WriteBack: true}); err != nil {
		t.Fatalf("set album cover with write-back: %v", err)
	}
	for _, pid := range []model.PID{one, two} {
		if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
			t.Fatalf("owed on %s after the write-back = %v, want none", pid, got)
		}
	}
}

// TestCatalogOnlyAlbumIDClearOwesTheStrip: clearing an album's MusicBrainz id without a
// write-back leaves the id on every member file, so its strip is owed, and a scan that
// re-resolves a member from that id puts it back on an identified album, which pays it.
func TestCatalogOnlyAlbumIDClearOwesTheStrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root, one, two := twoMemberAlbum(t, ctx, []testaudio.TXXXFrame{
		{Desc: "MusicBrainz Album Id", Value: "14141414-1414-1414-1414-141414141414"},
	})
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"mbid": ""}, waxbin.EntityEditOptions{}); err != nil {
		t.Fatalf("clear album id: %v", err)
	}
	for _, pid := range []model.PID{one, two} {
		if got := owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"album.mbid"}) {
			t.Fatalf("owed on %s = %v, want [album.mbid]", pid, got)
		}
	}
	if _, err := meta.NewWriter().Apply(ctx, filepath.Join(root, "One.mp3"),
		[]meta.TagEdit{{Key: "COMMENT", Values: []string{"touched"}}}); err != nil {
		t.Fatalf("retag: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Fatalf("owed on the re-resolved member = %v, want none", got)
	}
	if got := owedOn(t, ctx, lib, two); !slices.Equal(got, []string{"album.mbid"}) {
		t.Fatalf("owed on the untouched member = %v, want [album.mbid] still", got)
	}
}

// TestOwedLockedValueSettlesOnlyOnATag: a locked catalog value that only a fallback
// reproduces (here an album taken from ALBUMSORT) is still owed after a forced rescan,
// since the file's ALBUM tag is empty. An unlocked edit the rescan replaces with the
// fallback value is gone, so its row goes with it.
func TestOwedLockedValueSettlesOnlyOnATag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	p := filepath.Join(root, "song.mp3")
	writeFile(t, p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "Band", Audio: testaudio.AudioWithSeed(4)}))
	if _, err := meta.NewWriter().Apply(ctx, p, []meta.TagEdit{{Key: "ALBUMSORT", Values: []string{"Tome"}}}); err != nil {
		t.Fatalf("stage sort tag: %v", err)
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	edit := func(value string, lock model.LockChange) {
		t.Helper()
		if err := lib.EditField(ctx, pid, "album", value, waxbin.EditOptions{Lock: lock, Force: model.ForceAll}); err != nil {
			t.Fatalf("edit album %q: %v", value, err)
		}
	}
	rescan := func() {
		t.Helper()
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
			t.Fatalf("forced scan: %v", err)
		}
	}

	edit("Other", model.LockOn)
	edit("Tome", model.LockOn)
	rescan()
	if got := owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"album"}) {
		t.Fatalf("owed after a rescan that only a sort tag agrees with = %v, want [album]", got)
	}

	edit("Other", model.LockOff)
	rescan()
	if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
		t.Fatalf("owed after a rescan replaced the unlocked edit = %v, want none", got)
	}
}

// TestUnchangedEditsOweNothing: an edit owes a file only a value it changed, so a form that
// saves every field, a credit set to the names already credited, and an entity value, an
// origin or a cover set to what the catalog holds owe nothing. A write-back that lands
// leaves nothing owed, and one a read-only library refuses leaves its value owed.
func TestUnchangedEditsOweNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, _, one, _ := twoMemberAlbum(t, ctx, nil)
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	owes := func(step, key string, want bool) {
		t.Helper()
		if got := owedOn(t, ctx, lib, one); slices.Contains(got, key) != want {
			t.Errorf("%s: owed = %v, want %s owed %v", step, got, key, want)
		}
	}
	check := func(step string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}

	check("same fields", lib.EditFields(ctx, one, map[string]string{"title": "One", "album": "Both", "track_no": "1"}, waxbin.EditOptions{}))
	for _, f := range []string{"title", "album", "track_no"} {
		owes("same fields", f, false)
	}
	_, _, err = lib.SetCredits(ctx, one, model.RoleArtist, []string{"Alpha"}, waxbin.CreditEditOptions{})
	check("same credit", err)
	owes("same credit", "credit.artist", false)
	_, _, err = lib.SetCredits(ctx, one, model.RoleProducer, []string{"Pat"}, waxbin.CreditEditOptions{WriteBack: true})
	check("producer with write-back", err)
	owes("producer with write-back", "credit.producer", false)

	_, err = lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"label": "Harvest"}, waxbin.EntityEditOptions{WriteBack: true})
	check("label with write-back", err)
	owes("label with write-back", "album.label", false)
	_, err = lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"label": "Harvest"}, waxbin.EntityEditOptions{})
	check("same label", err)
	owes("same label", "album.label", false)

	origin := model.AcquisitionInput{SourceType: model.SourceManual, SourceURL: "https://fixed.test/one", AcquiredAt: 1_700_000_000_000_000_000}
	check("origin with write-back", lib.SetAcquisition(ctx, one, origin, waxbin.AcquisitionEditOptions{WriteBack: true}))
	owes("origin with write-back", "acquisition", false)
	check("same origin", lib.SetAcquisition(ctx, one, origin, waxbin.AcquisitionEditOptions{}))
	owes("same origin", "acquisition", false)

	red := solidPNG(t, color.RGBA{R: 255, A: 255})
	check("cover with write-back", lib.SetItemArt(ctx, one, "", red, waxbin.ArtEditOptions{WriteBack: true}))
	owes("cover with write-back", "art", false)
	check("same cover", lib.SetItemArt(ctx, one, "", red, waxbin.ArtEditOptions{}))
	owes("same cover", "art", false)

	check("genre with write-back", lib.EditField(ctx, one, "genre", "Rock", waxbin.EditOptions{WriteBack: true}))
	owes("genre with write-back", "genre", false)

	libs, err := lib.Libraries(ctx)
	check("libraries", err)
	_, err = lib.SetLibraryReadOnly(ctx, libs[0].PID, true)
	check("read-only", err)
	var wbErr *waxbin.WriteBackError
	if err := lib.EditField(ctx, one, "genre", "Jazz", waxbin.EditOptions{WriteBack: true}); !errors.As(err, &wbErr) {
		t.Fatalf("write-back on a read-only library = %v, want a WriteBackError", err)
	}
	owes("refused write-back", "genre", true)
}

// TestWriteBackPaysBothSpellingsOfAColumn: the scalar and the credit spelling of a column
// are one set of tags on disk (ARTIST, COMPOSER), so a write-back that lands one of them
// pays an owed row about the other, the way a scan that reads the file back does.
func TestWriteBackPaysBothSpellingsOfAColumn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	track := func(t *testing.T) (*waxbin.Library, model.PID) {
		t.Helper()
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "a.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "Band", Album: "Album"}))
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
			t.Fatalf("scan: %v", err)
		}
		return lib, itemPIDByTitle(t, ctx, lib, "Song")
	}

	t.Run("a scalar write pays a credit row", func(t *testing.T) {
		lib, pid := track(t)
		if _, _, err := lib.SetCredits(ctx, pid, model.RoleArtist, []string{"Xavier", "Yolanda"}, waxbin.CreditEditOptions{}); err != nil {
			t.Fatalf("set credit: %v", err)
		}
		if got := owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"credit.artist"}) {
			t.Fatalf("owed after the credit = %v, want [credit.artist]", got)
		}
		if err := lib.EditFields(ctx, pid, map[string]string{"artist": "Scalar Artist"}, waxbin.EditOptions{WriteBack: true}); err != nil {
			t.Fatalf("scalar write-back: %v", err)
		}
		if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
			t.Errorf("owed after the scalar write-back = %v, want none", got)
		}
	})

	t.Run("a credit write pays a scalar row", func(t *testing.T) {
		lib, pid := track(t)
		if err := lib.EditFields(ctx, pid, map[string]string{"composer": "Composer One"}, waxbin.EditOptions{}); err != nil {
			t.Fatalf("set composer: %v", err)
		}
		if got := owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"composer"}) {
			t.Fatalf("owed after the composer = %v, want [composer]", got)
		}
		if _, _, err := lib.SetCredits(ctx, pid, model.RoleComposer, []string{"Composer Two", "Composer Three"},
			waxbin.CreditEditOptions{WriteBack: true}); err != nil {
			t.Fatalf("credit write-back: %v", err)
		}
		if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
			t.Errorf("owed after the credit write-back = %v, want none", got)
		}
	})
}

// bigCoverPNG is a textured picture wider than art.MaxSourceDim and 100 pixels tall,
// distinct per seed.
func bigCoverPNG(t *testing.T, seed uint32) []byte {
	t.Helper()
	return testimage.TexturedPNG(t, art.MaxSourceDim+200, 100, seed)
}

// TestArtWriteBackEmbedsTheBoundedCover: the write-back embeds the cover the catalog
// holds, which for an oversized picture is the scaled copy, so the file and the catalog
// agree byte for byte and the owed write is paid.
func TestArtWriteBackEmbedsTheBoundedCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root, one, _ := twoMemberAlbum(t, ctx, nil)
	if err := lib.SetItemArt(ctx, one, "", bigCoverPNG(t, 1), waxbin.ArtEditOptions{WriteBack: true}); err != nil {
		t.Fatalf("set with write-back: %v", err)
	}
	blob, err := lib.ResolveArt(ctx, model.EntityRef{Type: model.ArtTrack, PID: one}, model.ArtRoleFront, 0)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, w, _, err := art.Probe(blob.Bytes); err != nil || w != art.MaxSourceDim {
		t.Fatalf("the catalog holds a cover %d wide (err %v), want %d", w, err, art.MaxSourceDim)
	}
	fm, err := meta.NewReader().Read(ctx, filepath.Join(root, "One.mp3"))
	if err != nil {
		t.Fatalf("re-read the file: %v", err)
	}
	if fm.CoverArt == nil || !bytes.Equal(fm.CoverArt.Data, blob.Bytes) {
		t.Errorf("the file embeds %d bytes, want the catalog's %d-byte cover", len(fm.CoverArt.Data), len(blob.Bytes))
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Errorf("owed after the write-back = %v, want none", got)
	}
}

// TestOwedArtSettlesWhenTheFileCarriesAnOversizedCover: a locked, catalog-only cover is
// owed until the file carries it. The file may come to carry the very original the
// person chose, which the catalog scaled, or the catalog's own bytes; a scan settles the
// debt either way.
func TestOwedArtSettlesWhenTheFileCarriesAnOversizedCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, root, one, _ := twoMemberAlbum(t, ctx, nil)
	original := bigCoverPNG(t, 7)
	if err := lib.SetItemArt(ctx, one, "", original, waxbin.ArtEditOptions{Lock: model.LockOn}); err != nil {
		t.Fatalf("set a locked cover: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"art"}) {
		t.Fatalf("owed after a catalog-only set = %v, want [art]", got)
	}
	// Another tool embeds the original the person chose.
	if _, err := meta.NewWriter().ApplyPicture(ctx, filepath.Join(root, "One.mp3"), meta.PictureEdit{Data: original}); err != nil {
		t.Fatalf("embed the original: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Fatalf("owed once the file carries the original = %v, want none", got)
	}

	// Another locked cover, and this time the file gets the catalog's own bytes.
	if err := lib.SetItemArt(ctx, one, "", bigCoverPNG(t, 9), waxbin.ArtEditOptions{Lock: model.LockOn, Force: model.ForceAll}); err != nil {
		t.Fatalf("set another locked cover: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"art"}) {
		t.Fatalf("owed after the second set = %v, want [art]", got)
	}
	blob, err := lib.ResolveArt(ctx, model.EntityRef{Type: model.ArtTrack, PID: one}, model.ArtRoleFront, 0)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := meta.NewWriter().ApplyPicture(ctx, filepath.Join(root, "One.mp3"), meta.PictureEdit{Data: blob.Bytes}); err != nil {
		t.Fatalf("embed the catalog's bytes: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Errorf("owed once the file carries the catalog's bytes = %v, want none", got)
	}
}

// fetchedCover stores a front cover on an entity as enrichment would, so a test can see
// whether an edit took it back.
func fetchedCover(t *testing.T, ctx context.Context, lib *waxbin.Library, et model.ArtEntity, pid model.PID) {
	t.Helper()
	if err := lib.SetEntityArt(ctx, et, pid, model.ArtRoleFront, solidPNG(t, color.RGBA{B: 255, A: 255}),
		waxbin.ArtEditOptions{Source: model.SourceEnrichment, Provider: "coverartarchive"}); err != nil {
		t.Fatalf("fetched cover: %v", err)
	}
}

// hasFetchedCover reports whether an entity still holds the cover fetchedCover stored.
func hasFetchedCover(t *testing.T, ctx context.Context, lib *waxbin.Library, et model.ArtEntity, pid model.PID) bool {
	t.Helper()
	roles, err := lib.ArtRoles(ctx, model.EntityRef{Type: et, PID: pid})
	if err != nil {
		t.Fatalf("art roles: %v", err)
	}
	return slices.ContainsFunc(roles, func(r model.ArtRoleInfo) bool {
		return r.Role == model.ArtRoleFront && r.Source == model.SourceEnrichment
	})
}

// owesAny reports whether an item's files owe any of keys. A cover stored through
// SetEntityArt owes its own row, which these tests leave out.
func owesAny(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID, keys ...string) []string {
	t.Helper()
	return slices.DeleteFunc(owedOn(t, ctx, lib, pid), func(k string) bool { return !slices.Contains(keys, k) })
}

// clearAlbumID clears an album's id, with write-back or without, over the lock an earlier
// clear set.
func clearAlbumID(t *testing.T, ctx context.Context, lib *waxbin.Library, album model.PID, writeBack bool) error {
	t.Helper()
	_, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: writeBack, Lock: model.LockOn, Force: model.ForceAll})
	return err
}

// TestRepeatedAlbumClearPaysItsStrip: a catalog-only clear leaves the id owed on every
// member file. The same clear repeated with write-back strips it from each and owes
// nothing more, and the cover enrichment fetched since the first clear stands, since the
// repeat took back no id.
func TestRepeatedAlbumClearPaysItsStrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release = "51515151-5151-5151-5151-515151515151"
	lib, root, one, two := twoMemberAlbum(t, ctx, []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: release}})
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := clearAlbumID(t, ctx, lib, v.AlbumPID, false); err != nil {
		t.Fatalf("catalog-only clear: %v", err)
	}
	fetchedCover(t, ctx, lib, model.ArtAlbum, v.AlbumPID)
	if err := clearAlbumID(t, ctx, lib, v.AlbumPID, true); err != nil {
		t.Fatalf("clear again with write-back: %v", err)
	}
	for _, name := range []string{"One.mp3", "Two.mp3"} {
		if album, _ := fileIDs(t, filepath.Join(root, name)); album != "" {
			t.Errorf("%s still names release %q, want it stripped", name, album)
		}
	}
	for _, pid := range []model.PID{one, two} {
		if got := owesAny(t, ctx, lib, pid, "album.mbid"); len(got) != 0 {
			t.Errorf("owed on %s = %v, want none", pid, got)
		}
	}
	if !hasFetchedCover(t, ctx, lib, model.ArtAlbum, v.AlbumPID) {
		t.Error("the fetched cover went with the repeated clear, want it standing")
	}
}

// TestSettingAnIDPaysAClearsStrip: an album given another id after a catalog-only clear
// pays the owed strip with the set, which replaces the tag whole, so its files name the
// new id alone.
func TestSettingAnIDPaysAClearsStrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release, fixed = "52525252-5252-5252-5252-525252525252", "53535353-5353-5353-5353-535353535353"
	lib, root, one, two := twoMemberAlbum(t, ctx, []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: release}})
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := clearAlbumID(t, ctx, lib, v.AlbumPID, false); err != nil {
		t.Fatalf("catalog-only clear: %v", err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"mbid": fixed},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn, Force: model.ForceAll}); err != nil {
		t.Fatalf("set with write-back: %v", err)
	}
	for _, name := range []string{"One.mp3", "Two.mp3"} {
		if album, _ := fileIDs(t, filepath.Join(root, name)); album != fixed {
			t.Errorf("%s names release %q, want %q alone", name, album, fixed)
		}
	}
	for _, pid := range []model.PID{one, two} {
		if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
			t.Errorf("owed on %s = %v, want none", pid, got)
		}
	}
}

// TestAValueWriteBackLeavesAnOwedStrip: a write-back of another album value after a
// catalog-only clear writes that value and leaves the id, which only a clear or a set
// pays, still on the files and still owed.
func TestAValueWriteBackLeavesAnOwedStrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release = "54545454-5454-5454-5454-545454545454"
	lib, root, one, _ := twoMemberAlbum(t, ctx, []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: release}})
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := clearAlbumID(t, ctx, lib, v.AlbumPID, false); err != nil {
		t.Fatalf("catalog-only clear: %v", err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"label": "Harvest"},
		waxbin.EntityEditOptions{WriteBack: true}); err != nil {
		t.Fatalf("label with write-back: %v", err)
	}
	fm, err := meta.NewReader().Read(ctx, filepath.Join(root, "One.mp3"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if fm.Tags.Label != "Harvest" || fm.Tags.MBReleaseID != release {
		t.Errorf("file label %q and release %q, want Harvest and the id kept", fm.Tags.Label, fm.Tags.MBReleaseID)
	}
	if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"album.mbid"}) {
		t.Errorf("owed = %v, want [album.mbid]", got)
	}
}

// TestARefusedStripIsPaidOnceTheLibraryTakesWrites: a clear whose write-back a read-only
// library refused leaves the strip owed, and repeating the clear once the library takes
// writes strips the files, though the repeat takes back no id.
func TestARefusedStripIsPaidOnceTheLibraryTakesWrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release = "55555555-5656-5656-5656-565656565656"
	lib, root, one, two := twoMemberAlbum(t, ctx, []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: release}})
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	libs, err := lib.Libraries(ctx)
	if err != nil {
		t.Fatalf("libraries: %v", err)
	}
	if _, err := lib.SetLibraryReadOnly(ctx, libs[0].PID, true); err != nil {
		t.Fatalf("read-only: %v", err)
	}
	var wbErr *waxbin.WriteBackError
	if err := clearAlbumID(t, ctx, lib, v.AlbumPID, true); !errors.As(err, &wbErr) {
		t.Fatalf("clear in a read-only library = %v, want a WriteBackError", err)
	}
	if album, _ := fileIDs(t, filepath.Join(root, "One.mp3")); album != release {
		t.Fatalf("file names %q, want the refused strip to leave %q", album, release)
	}
	if _, err := lib.SetLibraryReadOnly(ctx, libs[0].PID, false); err != nil {
		t.Fatalf("writable: %v", err)
	}
	if err := clearAlbumID(t, ctx, lib, v.AlbumPID, true); err != nil {
		t.Fatalf("clear again: %v", err)
	}
	for _, name := range []string{"One.mp3", "Two.mp3"} {
		if album, _ := fileIDs(t, filepath.Join(root, name)); album != "" {
			t.Errorf("%s still names release %q, want it stripped", name, album)
		}
	}
	for _, pid := range []model.PID{one, two} {
		if got := owedOn(t, ctx, lib, pid); len(got) != 0 {
			t.Errorf("owed on %s = %v, want none", pid, got)
		}
	}
}

// TestDetachAgainFinishesACatalogOnlyDetach: detaching a member again with write-back
// after a catalog-only detach strips both release ids from its file and owes nothing more,
// though the member already sits on an album with no id.
func TestDetachAgainFinishesACatalogOnlyDetach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release, group = "57575757-5757-5757-5757-575757575757", "58585858-5858-5858-5858-585858585858"
	lib, root, one, two := twoMemberAlbum(t, ctx, []testaudio.TXXXFrame{
		{Desc: "MusicBrainz Album Id", Value: release}, {Desc: "MusicBrainz Release Group Id", Value: group},
	})
	first, err := lib.Detach(ctx, one, waxbin.DetachOptions{})
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	rep, err := lib.Detach(ctx, one, waxbin.DetachOptions{WriteBack: true})
	if err != nil {
		t.Fatalf("detach again with write-back: %v", err)
	}
	if rep.OldAlbumPID != "" || rep.NewAlbumPID != first.NewAlbumPID {
		t.Errorf("report = %+v, want no album left and the member still on %s", rep, first.NewAlbumPID)
	}
	if a, g := fileIDs(t, filepath.Join(root, "One.mp3")); a != "" || g != "" {
		t.Errorf("file still names %q/%q, want both stripped", a, g)
	}
	if a, _ := fileIDs(t, filepath.Join(root, "Two.mp3")); a != release {
		t.Errorf("the other member names %q, want it untouched", a)
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Errorf("owed = %v, want none", got)
	}
	if got := owedOn(t, ctx, lib, two); len(got) != 0 {
		t.Errorf("owed on the other member = %v, want none", got)
	}
}

// TestDetachPaysAClearsStripForOneFile: after a catalog-only album clear, detaching one
// member with write-back strips the cleared id from that member's file alone.
func TestDetachPaysAClearsStripForOneFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release = "59595959-5959-5959-5959-595959595959"
	lib, root, one, two := twoMemberAlbum(t, ctx, []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: release}})
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := clearAlbumID(t, ctx, lib, v.AlbumPID, false); err != nil {
		t.Fatalf("catalog-only clear: %v", err)
	}
	if _, err := lib.Detach(ctx, one, waxbin.DetachOptions{WriteBack: true}); err != nil {
		t.Fatalf("detach with write-back: %v", err)
	}
	if a, _ := fileIDs(t, filepath.Join(root, "One.mp3")); a != "" {
		t.Errorf("detached file still names %q, want it stripped", a)
	}
	if a, _ := fileIDs(t, filepath.Join(root, "Two.mp3")); a != release {
		t.Errorf("the other member names %q, want the id left for its own payment", a)
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Errorf("owed on the detached member = %v, want none", got)
	}
	if got := owedOn(t, ctx, lib, two); !slices.Equal(got, []string{"album.mbid"}) {
		t.Errorf("owed on the other member = %v, want [album.mbid]", got)
	}
}

// TestReassertingOwedValuesPaysThem: values set catalog-only are owed until the same edit
// is made again with write-back, which writes the id and the label to every member file
// and, the id being the one the album holds, leaves the cover fetched under it.
func TestReassertingOwedValuesPaysThem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release = "5a5a5a5a-5a5a-5a5a-5a5a-5a5a5a5a5a5a"
	lib, root, one, two := twoMemberAlbum(t, ctx, nil)
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	edits := map[string]string{"mbid": release, "label": "Harvest"}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, edits, waxbin.EntityEditOptions{Lock: model.LockOn}); err != nil {
		t.Fatalf("catalog-only set: %v", err)
	}
	if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"album.label", "album.mbid"}) {
		t.Fatalf("owed = %v, want the id and the label", got)
	}
	fetchedCover(t, ctx, lib, model.ArtAlbum, v.AlbumPID)
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, edits,
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn, Force: model.ForceAll}); err != nil {
		t.Fatalf("the same edit with write-back: %v", err)
	}
	r := meta.NewReader()
	for _, name := range []string{"One.mp3", "Two.mp3"} {
		fm, err := r.Read(ctx, filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if fm.Tags.MBReleaseID != release || fm.Tags.Label != "Harvest" {
			t.Errorf("%s names release %q and label %q, want both written", name, fm.Tags.MBReleaseID, fm.Tags.Label)
		}
	}
	for _, pid := range []model.PID{one, two} {
		if got := owesAny(t, ctx, lib, pid, "album.mbid", "album.label"); len(got) != 0 {
			t.Errorf("owed on %s = %v, want none", pid, got)
		}
	}
	if !hasFetchedCover(t, ctx, lib, model.ArtAlbum, v.AlbumPID) {
		t.Error("the fetched cover went with the same id, want it standing")
	}
}

// TestDetachAfterAnAlbumClearStillDetaches: files naming both release ids keep their album
// under the group's id after a catalog-only album clear, so a detach with write-back there
// is a full detach and not the payment of the clear's strip, which the repeated clear is.
func TestDetachAfterAnAlbumClearStillDetaches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib, _, one, _ := twoMemberAlbum(t, ctx, []testaudio.TXXXFrame{
		{Desc: "MusicBrainz Album Id", Value: "62626262-6262-6262-6262-626262626262"},
		{Desc: "MusicBrainz Release Group Id", Value: "63636363-6363-6363-6363-636363636363"},
	})
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := clearAlbumID(t, ctx, lib, v.AlbumPID, false); err != nil {
		t.Fatalf("catalog-only clear: %v", err)
	}
	rep, err := lib.Detach(ctx, one, waxbin.DetachOptions{WriteBack: true})
	if err != nil {
		t.Fatalf("detach with write-back: %v", err)
	}
	if rep.OldAlbumPID != v.AlbumPID || rep.NewAlbumPID == v.AlbumPID {
		t.Errorf("report = %+v, want the member detached off album %s", rep, v.AlbumPID)
	}
}

// TestAClearReportsTheStripsItLeavesOwed: an album clear reports how many member files
// still owe its strip once the call is done. That is every member after a catalog-only
// clear or one whose write-back a read-only library refused, none once a repeat with
// write-back strips them, and none for an album that never had an id.
func TestAClearReportsTheStripsItLeavesOwed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clear := func(t *testing.T, lib *waxbin.Library, pid model.PID, writeBack bool) *model.EntityEditReport {
		t.Helper()
		v, err := lib.Get(ctx, pid)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		rep, err := lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"mbid": ""},
			waxbin.EntityEditOptions{WriteBack: writeBack, Lock: model.LockOn, Force: model.ForceAll})
		var wbErr *waxbin.WriteBackError
		if err != nil && !errors.As(err, &wbErr) {
			t.Fatalf("clear: %v", err)
		}
		return rep
	}
	tagged := []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: "64646464-6464-6464-6464-646464646464"}}

	lib, _, one, _ := twoMemberAlbum(t, ctx, tagged)
	if rep := clear(t, lib, one, false); rep.StripsOwed != 2 {
		t.Errorf("catalog-only clear: strips owed = %d, want both members", rep.StripsOwed)
	}
	if rep := clear(t, lib, one, true); rep.StripsOwed != 0 {
		t.Errorf("repeat with write-back: strips owed = %d, want none", rep.StripsOwed)
	}

	held, _, heldOne, _ := twoMemberAlbum(t, ctx, tagged)
	libs, err := held.Libraries(ctx)
	if err != nil {
		t.Fatalf("libraries: %v", err)
	}
	if _, err := held.SetLibraryReadOnly(ctx, libs[0].PID, true); err != nil {
		t.Fatalf("read-only: %v", err)
	}
	if rep := clear(t, held, heldOne, true); rep.StripsOwed != 2 {
		t.Errorf("refused write-back: strips owed = %d, want both members", rep.StripsOwed)
	}

	plain, _, plainOne, _ := twoMemberAlbum(t, ctx, nil)
	if rep := clear(t, plain, plainOne, false); rep.StripsOwed != 0 {
		t.Errorf("album with no id: strips owed = %d, want none", rep.StripsOwed)
	}
}

// TestARipsClearOwesNoStrip: a cue rip's tracks take no release id from the rip, so the id
// their album holds came from a hand set or enrichment, and clearing it leaves nothing on
// disk that could put it back. No strip is owed, with write-back or without.
func TestARipsClearOwesNoStrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeCueRip(t, filepath.Join(root, "rip"), 11, "One", "Two")
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 2 || !items[0].Virtual {
		t.Fatalf("items = %d (err %v), want the rip's two virtual tracks", len(items), err)
	}
	album := items[0].AlbumPID
	for _, writeBack := range []bool{false, true} {
		if _, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": "65656565-6565-6565-6565-656565656565"},
			waxbin.EntityEditOptions{Lock: model.LockOn, Force: model.ForceAll}); err != nil {
			t.Fatalf("set the id: %v", err)
		}
		rep, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": ""},
			waxbin.EntityEditOptions{WriteBack: writeBack, Lock: model.LockOn, Force: model.ForceAll})
		var wbErr *waxbin.WriteBackError
		if err != nil && !errors.As(err, &wbErr) {
			t.Fatalf("clear (write-back %t): %v", writeBack, err)
		}
		if rep.StripsOwed != 0 {
			t.Errorf("clear (write-back %t): strips owed = %d, want none", writeBack, rep.StripsOwed)
		}
		for _, it := range items {
			if got := owesAny(t, ctx, lib, it.PID, "album.mbid"); len(got) != 0 {
				t.Errorf("clear (write-back %t): %s owes %v, want nothing", writeBack, it.PID, got)
			}
		}
	}
}

// enrichedAlbum scans two tracks of one album whose files name its release group and a
// barcode, and has enrichment match the album's release id against a MusicBrainz stand-in
// with its tag writes off, so the id is in the catalog alone. It returns the library, the
// album, and the two items, "One" first.
func enrichedAlbum(t *testing.T, ctx context.Context, release, group string) (*waxbin.Library, model.PID, model.PID, model.PID) {
	t.Helper()
	const barcode = "0075992739429"
	root := t.TempDir()
	for i, title := range []string{"One", "Two"} {
		writeFile(t, filepath.Join(root, title+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: title, Artist: "Artist One", AlbumArtist: "Artist One", Album: "Album One", Track: i + 1,
			Audio: testaudio.AudioWithSeed(byte(i + 1)),
			TXXX: []testaudio.TXXXFrame{
				{Desc: "MusicBrainz Release Group Id", Value: group},
				{Desc: "BARCODE", Value: barcode},
			},
		}))
	}
	mb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/release-group/"+group:
			_, _ = w.Write([]byte(`{"id":"` + group + `","title":"Album One","primary-type":"Album"}`))
		case r.URL.Path == "/release" && r.URL.Query().Get("query") != "":
			_, _ = w.Write([]byte(`{"releases":[{"id":"` + release + `","title":"Album One","score":100,
				"barcode":"` + barcode + `","release-group":{"id":"` + group + `"}}]}`))
		default:
			_, _ = w.Write([]byte(`{"artists":[],"release-groups":[],"releases":[]}`))
		}
	}))
	t.Cleanup(mb.Close)
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:     filepath.Join(t.TempDir(), "catalog.db"),
		Roots:      []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "waxbin-native"}},
		Enrichment: enrichTestConfig(mb.URL),
	})
	if err != nil {
		t.Fatalf("open library: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if _, err := lib.Enrich(ctx, waxbin.EnrichOptions{}); err != nil {
		t.Fatalf("enrich: %v", err)
	}
	one, two := itemPIDByTitle(t, ctx, lib, "One"), itemPIDByTitle(t, ctx, lib, "Two")
	v, err := lib.Get(ctx, one)
	if err != nil || v.AlbumMBID != release {
		t.Fatalf("item = %+v (err %v), want the matched release %s", v, err, release)
	}
	return lib, v.AlbumPID, one, two
}

// TestAClearOfAnIDNoFileNamesOwesNothing: a release id enrichment matched with its tag
// writes off, or one a person set without write-back, reached no member file, so clearing
// it owes no strip and leaves no owed row. Nothing is written back either, so a library
// refusing writes has nothing to refuse.
func TestAClearOfAnIDNoFileNamesOwesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release, group = "66676667-6667-6667-6667-666766676667", "68696869-6869-6869-6869-686968696869"
	clear := func(t *testing.T, lib *waxbin.Library, album model.PID, writeBack bool, items ...model.PID) {
		t.Helper()
		rep, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": ""},
			waxbin.EntityEditOptions{WriteBack: writeBack, Lock: model.LockOn, Force: model.ForceAll})
		if err != nil {
			t.Fatalf("clear (write-back %t): %v", writeBack, err)
		}
		if rep.StripsOwed != 0 {
			t.Errorf("strips owed = %d, want none", rep.StripsOwed)
		}
		for _, pid := range items {
			if got := owesAny(t, ctx, lib, pid, "album.mbid"); len(got) != 0 {
				t.Errorf("%s owes %v, want nothing", pid, got)
			}
		}
	}

	t.Run("enrichment", func(t *testing.T) {
		t.Parallel()
		lib, album, one, two := enrichedAlbum(t, ctx, release, group)
		clear(t, lib, album, false, one, two)
	})
	t.Run("enrichment, write-back in a read-only library", func(t *testing.T) {
		t.Parallel()
		lib, album, one, two := enrichedAlbum(t, ctx, release, group)
		libs, err := lib.Libraries(ctx)
		if err != nil {
			t.Fatalf("libraries: %v", err)
		}
		if _, err := lib.SetLibraryReadOnly(ctx, libs[0].PID, true); err != nil {
			t.Fatalf("read-only: %v", err)
		}
		clear(t, lib, album, true, one, two)
	})
	t.Run("set by hand", func(t *testing.T) {
		t.Parallel()
		lib, _, one, two := twoMemberAlbum(t, ctx, nil)
		v, err := lib.Get(ctx, one)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if _, err := lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"mbid": release},
			waxbin.EntityEditOptions{}); err != nil {
			t.Fatalf("set by hand: %v", err)
		}
		if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"album.mbid"}) {
			t.Fatalf("owed after the set = %v, want [album.mbid]", got)
		}
		clear(t, lib, v.AlbumPID, false, one, two)
	})
}

// TestADetachOwesWhatItsFileNames: a member leaving an album keyed on its release group's
// id owes that id, which its file names, and not the release id enrichment matched with
// its tag writes off, which no file names. Detaching it again with write-back strips the
// group's tag and leaves nothing owed.
func TestADetachOwesWhatItsFileNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release, group = "6a6b6a6b-6a6b-6a6b-6a6b-6a6b6a6b6a6b", "6c6d6c6d-6c6d-6c6d-6c6d-6c6d6c6d6c6d"
	lib, _, one, _ := enrichedAlbum(t, ctx, release, group)
	rep, err := lib.Detach(ctx, one, waxbin.DetachOptions{})
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	if rep.StripsOwed != 1 {
		t.Errorf("strips owed = %d, want the one file", rep.StripsOwed)
	}
	if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"release_group.mbid"}) {
		t.Errorf("owed = %v, want the group's id alone", got)
	}
	again, err := lib.Detach(ctx, one, waxbin.DetachOptions{WriteBack: true})
	if err != nil {
		t.Fatalf("detach again with write-back: %v", err)
	}
	if again.StripsOwed != 0 || again.OldAlbumPID != "" {
		t.Errorf("report = %+v, want the strip paid and no album left", again)
	}
	if got := owedOn(t, ctx, lib, one); len(got) != 0 {
		t.Errorf("owed after the write-back = %v, want none", got)
	}
}

// TestAnIDAHostSetsAsEnrichmentOwesItsStripOnceWritten: an id a host sets for an album as
// enrichment's, written back to every member file, names them all, so clearing it later
// without write-back owes the strip on each.
func TestAnIDAHostSetsAsEnrichmentOwesItsStripOnceWritten(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release = "696a696a-696a-696a-696a-696a696a696a"
	lib, root, one, _ := twoMemberAlbum(t, ctx, nil)
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"mbid": release}, waxbin.EntityEditOptions{
		Source: model.SourceEnrichment, Provider: "musicbrainz", WriteBack: true, Lock: model.LockOn}); err != nil {
		t.Fatalf("set as enrichment with write-back: %v", err)
	}
	for _, name := range []string{"One.mp3", "Two.mp3"} {
		if album, _ := fileIDs(t, filepath.Join(root, name)); album != release {
			t.Fatalf("%s names %q, want the id written", name, album)
		}
	}
	rep, err := lib.EditEntity(ctx, model.MergeAlbum, v.AlbumPID, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{Lock: model.LockOn, Force: model.ForceAll})
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if rep.StripsOwed != 2 {
		t.Errorf("strips owed = %d, want both member files", rep.StripsOwed)
	}
}

// TestADetachPaysAGroupClearsStripOnAMemberItsTagsKeep: files naming their release group,
// on an album enrichment matched a release id for, owe the group's strip after a
// catalog-only clear of the group. A detach with write-back, as the clear's hint says, takes
// that id off a member's file though the member stays on its album.
func TestADetachPaysAGroupClearsStripOnAMemberItsTagsKeep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const release, group = "6b6c6b6c-6b6c-6b6c-6b6c-6b6c6b6c6b6c", "6d6e6d6e-6d6e-6d6e-6d6e-6d6e6d6e6d6e"
	lib, album, one, _ := enrichedAlbum(t, ctx, release, group)
	v, err := lib.Get(ctx, one)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if _, err := lib.EditEntity(ctx, model.MergeReleaseGroup, v.ReleaseGroupPID, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{Lock: model.LockOn}); err != nil {
		t.Fatalf("catalog-only group clear: %v", err)
	}
	rep, err := lib.Detach(ctx, one, waxbin.DetachOptions{WriteBack: true})
	if err != nil {
		t.Fatalf("detach with write-back: %v", err)
	}
	if rep.OldAlbumPID != "" || rep.NewAlbumPID != album || rep.StripsOwed != 0 {
		t.Errorf("report = %+v, want the member still on %s and nothing owed", rep, album)
	}
	files, err := lib.ItemFiles(ctx, one)
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %v (err %v), want one", files, err)
	}
	if _, g := fileIDs(t, string(files[0].Path)); g != "" {
		t.Errorf("the file still names group %q, want it stripped", g)
	}
}
