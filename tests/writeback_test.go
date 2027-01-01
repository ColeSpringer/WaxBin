package tests

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/waxerr"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
	"golang.org/x/image/bmp"
)

// albumPIDByTitle resolves an album's public id by its title via a direct read (the
// facade's item views carry the album name, not its entity pid).
func albumPIDByTitle(t *testing.T, ctx context.Context, db, title string) model.PID {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+db+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer raw.Close()
	var pid string
	if err := raw.QueryRowContext(ctx, "SELECT pid FROM album WHERE title = ?", title).Scan(&pid); err != nil {
		t.Fatalf("album pid for %q: %v", title, err)
	}
	return model.PID(pid)
}

// artistPIDByName resolves an artist entity's public id by name via a direct read.
func artistPIDByName(t *testing.T, ctx context.Context, db, name string) model.PID {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+db+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer raw.Close()
	var pid string
	if err := raw.QueryRowContext(ctx, "SELECT pid FROM artist WHERE name = ?", name).Scan(&pid); err != nil {
		t.Fatalf("artist pid for %q: %v", name, err)
	}
	return model.PID(pid)
}

func coverPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatalf("png: %v", err)
	}
	return buf.Bytes()
}

// TestEditEntityWriteBackFanOut verifies an album identifier/sort edit with --write-back
// fans the values across every member track's on-disk tags (BARCODE, ALBUMSORT), while
// a release-group-style DB-only value would not be written.
func TestEditEntityWriteBackFanOut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	one := filepath.Join(root, "01.mp3")
	two := filepath.Join(root, "02.mp3")
	writeFile(t, one, testaudio.BuildMP3WithAudio("Track One", "The Foobars", "Night Moves", 1, testaudio.AudioWithSeed(1)))
	writeFile(t, two, testaudio.BuildMP3WithAudio("Track Two", "The Foobars", "Night Moves", 2, testaudio.AudioWithSeed(2)))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	albumPID := albumPIDByTitle(t, ctx, db, "Night Moves")

	for _, want := range []int{2, 0} {
		rep, err := lib.EditEntity(ctx, model.MergeAlbum, albumPID, map[string]string{
			"barcode": "0123456789012",
			"sort":    "Night Moves, The",
		}, waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn, Force: model.ForceAll})
		if err != nil {
			t.Fatalf("entity edit write-back: %v", err)
		}
		if rep.Written != want {
			t.Errorf("files written = %d, want %d", rep.Written, want)
		}
	}

	r := meta.NewReader()
	for _, p := range []string{one, two} {
		fm, err := r.Read(ctx, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if fm.Tags.Barcode != "0123456789012" {
			t.Errorf("%s BARCODE = %q, want the fanned barcode", filepath.Base(p), fm.Tags.Barcode)
		}
		if fm.Tags.AlbumSort != "Night Moves, The" {
			t.Errorf("%s ALBUMSORT = %q, want the fanned sort", filepath.Base(p), fm.Tags.AlbumSort)
		}
	}
}

// TestEditEntityArtistSortOnlyPrimaryArtist verifies an artist sort write-back writes
// ARTISTSORT only to files where the artist is the PRIMARY artist, not to files where it
// is merely the album-artist (which would overwrite that track's real primary-artist sort
// on the next scan), and that the tracks it wrote take the spelling in the catalog too.
func TestEditEntityArtistSortOnlyPrimaryArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	// Track A: Xavier is the primary artist. Track B: Yolanda is the primary artist and
	// Xavier is only the album-artist. Both share the album so they group together.
	primary := filepath.Join(root, "a.mp3")
	albumArtistOnly := filepath.Join(root, "b.mp3")
	writeFile(t, primary, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "A", Artist: "Xavier", AlbumArtist: "Xavier", Album: "Split", Track: 1, Audio: testaudio.AudioWithSeed(1),
	}))
	writeFile(t, albumArtistOnly, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "B", Artist: "Yolanda", AlbumArtist: "Xavier", Album: "Split", Track: 2, Audio: testaudio.AudioWithSeed(2),
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	xavier := artistPIDByName(t, ctx, db, "Xavier")

	if _, err := lib.EditEntity(ctx, model.MergeArtist, xavier, map[string]string{"sort": "Xavier, DJ"},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn}); err != nil {
		t.Fatalf("artist sort write-back: %v", err)
	}

	r := meta.NewReader()
	fmA, _ := r.Read(ctx, primary)
	if fmA.Tags.ArtistSort != "Xavier, DJ" {
		t.Errorf("primary-artist track ARTISTSORT = %q, want the fanned sort", fmA.Tags.ArtistSort)
	}
	fmB, _ := r.Read(ctx, albumArtistOnly)
	if fmB.Tags.ArtistSort != "" {
		t.Errorf("album-artist-only track ARTISTSORT = %q, want empty (must not be corrupted with Xavier's sort)", fmB.Tags.ArtistSort)
	}
	// The track whose file took the tag spells its artist that way now, as a scan of the
	// file would read it; the other is untouched.
	for title, want := range map[string]string{"A": "Xavier, DJ", "B": ""} {
		v, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, title))
		if err != nil || v.ArtistSort != want {
			t.Errorf("track %s ArtistSort = %q (err %v), want %q", title, v.ArtistSort, err, want)
		}
	}
	if dr, err := lib.VerifyDerived(ctx); err != nil || !dr.Consistent() {
		t.Errorf("verify after the sort write-back = %+v (err %v), want the keys in step", dr, err)
	}
	// Cleared, the tag goes from the file and the spelling from the track.
	if _, err := lib.EditEntity(ctx, model.MergeArtist, xavier, map[string]string{"sort": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn, Force: model.ForceAll}); err != nil {
		t.Fatalf("artist sort clear: %v", err)
	}
	if fmA, _ := r.Read(ctx, primary); fmA.Tags.ArtistSort != "" {
		t.Errorf("primary-artist track ARTISTSORT after the clear = %q, want none", fmA.Tags.ArtistSort)
	}
	if v, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, "A")); err != nil || v.ArtistSort != "" {
		t.Errorf("track A ArtistSort after the clear = %q (err %v), want none", v.ArtistSort, err)
	}
	if dr, err := lib.VerifyDerived(ctx); err != nil || !dr.Consistent() {
		t.Errorf("verify after the clear = %+v (err %v), want the keys in step", dr, err)
	}
}

// TestEditComposerSortWriteBack verifies a composer/composer_sort edit with
// --write-back lands COMPOSER and COMPOSERSORT in the file's tags, and that the
// locked catalog values survive a forced rescan of the rewritten file.
func TestEditComposerSortWriteBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Song", Artist: "Band", Album: "Album", Composer: "Old Composer", Track: 1,
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Song")

	if err := lib.EditFields(ctx, pid, map[string]string{
		"composer": "Amy Arranger", "composer_sort": "Arranger, Amy",
	}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("edit with write-back: %v", err)
	}

	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if fm.Tags.Composer != "Amy Arranger" {
		t.Errorf("on-disk COMPOSER = %q, want Amy Arranger", fm.Tags.Composer)
	}
	if fm.Tags.ComposerSort != "Arranger, Amy" {
		t.Errorf("on-disk COMPOSERSORT = %q, want Arranger, Amy", fm.Tags.ComposerSort)
	}

	// A forced rescan reads the written spelling back as it stands.
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if v.Composer != "Amy Arranger" || v.ComposerSort != "Arranger, Amy" {
		t.Errorf("after forced rescan = (%q, %q), want the locked literal pair", v.Composer, v.ComposerSort)
	}
}

// TestEditBPMWriteBackRoundTrip walks the bpm column through the whole loop: a scan
// reads TBPM into it, an edit with write-back stamps the new number onto the file, and
// a forced rescan reads that number back rather than reverting.
func TestEditBPMWriteBackRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Song", Artist: "Band", Album: "Album", Track: 1, BPM: "90.4",
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if v.BPM != 90 {
		t.Fatalf("scanned BPM = %d, want the rounded 90", v.BPM)
	}

	if err := lib.EditFields(ctx, pid, map[string]string{"bpm": "128"},
		waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("edit with write-back: %v", err)
	}
	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if fm.Tags.BPM != 128 {
		t.Errorf("on-disk BPM = %d, want 128", fm.Tags.BPM)
	}

	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	if v, err = lib.Get(ctx, pid); err != nil {
		t.Fatalf("get after rescan: %v", err)
	}
	if v.BPM != 128 {
		t.Errorf("BPM after forced rescan = %d, want 128", v.BPM)
	}
}

// TestEditBPMClearReachesTheTBPMSpelling: a file converted by ffmpeg holds its tempo
// under TBPM, which the reader takes where BPM says none, so a cleared bpm clears that
// key too, or the next forced rescan reads the old tempo back.
func TestEditBPMClearReachesTheTBPMSpelling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "song.flac")
	writeFile(t, src, testaudio.EncodeAs(t, "flac", "", 8000, testaudio.ReferenceSignal(8000, time.Second)))
	if _, err := meta.NewWriter().Apply(ctx, src, []meta.TagEdit{{Key: "TITLE", Values: []string{"Song"}}}); err != nil {
		t.Fatalf("stage title: %v", err)
	}
	doc, err := waxlabel.ParseFile(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := doc.Edit().Set("TBPM", "128").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		t.Fatalf("stage TBPM: %v", err)
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Song")
	if v, err := lib.Get(ctx, pid); err != nil || v.BPM != 128 {
		t.Fatalf("scanned bpm = %v (err %v), want TBPM's 128", v, err)
	}

	if err := lib.EditFields(ctx, pid, map[string]string{"bpm": ""}, waxbin.EditOptions{WriteBack: true}); err != nil {
		t.Fatalf("clear bpm with write-back: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	if v, err := lib.Get(ctx, pid); err != nil || v.BPM != 0 {
		t.Errorf("bpm after a forced rescan = %d (err %v), want the clear to stand", v.BPM, err)
	}
}

// TestEditComposerWriteBackClearsStaleSortTag verifies a display-name edit's
// write-back clears the derived sort tags the file carried: without the clears,
// a stale COMPOSERSORT or ARTISTSORT would feed the next scan's derivation and
// revert the regenerated catalog sort (in a fresh catalog always, and in this
// one wherever the field is unlocked). A curated, locked sort keeps its tag.
func TestEditComposerWriteBackClearsStaleSortTag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Song", Artist: "Old Artist", Album: "Album", Composer: "Old Composer", Track: 1,
		TXXX: []testaudio.TXXXFrame{
			{Desc: "COMPOSERSORT", Value: "Composer, Old"},
			{Desc: "ARTISTSORT", Value: "Artist, Old"},
		},
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Song")

	if err := lib.EditFields(ctx, pid, map[string]string{
		"composer": "New Composer", "artist": "New Artist",
	}, waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("edit with write-back: %v", err)
	}

	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if fm.Tags.Composer != "New Composer" || fm.Tags.Artist != "New Artist" {
		t.Fatalf("on-disk names = (%q, %q), want the edited values", fm.Tags.Composer, fm.Tags.Artist)
	}
	if fm.Tags.ComposerSort != "" {
		t.Errorf("on-disk COMPOSERSORT = %q, want cleared (the stale sort would revert the derivation)", fm.Tags.ComposerSort)
	}
	if fm.Tags.ArtistSort != "" {
		t.Errorf("on-disk ARTISTSORT = %q, want cleared", fm.Tags.ArtistSort)
	}

	// A fresh catalog reads no sort spelling, as this catalog holds none after the edit,
	// so both sort by the new names.
	db2 := filepath.Join(t.TempDir(), "catalog2.db")
	lib2 := openManaged(t, ctx, db2, root)
	if _, err := lib2.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("fresh scan: %v", err)
	}
	v2, err := lib2.Get(ctx, itemPIDByTitle(t, ctx, lib2, "Song"))
	if err != nil {
		t.Fatalf("fresh get: %v", err)
	}
	v, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if v.ComposerSort != "" || v2.ComposerSort != "" {
		t.Errorf("composer_sort = %q here and %q in a fresh catalog, want no spelling in either", v.ComposerSort, v2.ComposerSort)
	}

	// A locked composer_sort keeps its tag through a later composer edit: the
	// curated value stays represented on disk.
	if err := lib.EditField(ctx, pid, "composer_sort", "Curated, Sort",
		waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("curate composer_sort: %v", err)
	}
	// Force writes through the composer's own lock from the first edit without releasing
	// it; the subject here is the sort tag, which the locked composer_sort must keep.
	if err := lib.EditField(ctx, pid, "composer", "Third Composer",
		waxbin.EditOptions{Lock: model.LockOn, Force: model.ForceAll, WriteBack: true}); err != nil {
		t.Fatalf("composer edit over locked sort: %v", err)
	}
	fm, err = meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if fm.Tags.ComposerSort != "Curated, Sort" {
		t.Errorf("on-disk COMPOSERSORT = %q, want the locked curated value kept", fm.Tags.ComposerSort)
	}
}

// TestWriteBackOfAnUnchangedNameKeepsItsSortTag: an edit that sets the title, artist and
// composer to what they already were, and a credit edit that does the same, keeps the sort
// tags beside them in the file and their spellings in the catalog, since nothing they
// spell changed.
func TestWriteBackOfAnUnchangedNameKeepsItsSortTag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "The Song", Artist: "The Artist", Album: "Album", Composer: "The Composer", Track: 1,
		TXXX: []testaudio.TXXXFrame{
			{Desc: "TITLESORT", Value: "Song, The"},
			{Desc: "ARTISTSORT", Value: "Artist, The"},
			{Desc: "COMPOSERSORT", Value: "Composer, The"},
		},
	}))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "The Song")
	check := func(when string) {
		t.Helper()
		fm, err := meta.NewReader().Read(ctx, src)
		if err != nil {
			t.Fatalf("read tags: %v", err)
		}
		if fm.Tags.TitleSort != "Song, The" || fm.Tags.ArtistSort != "Artist, The" || fm.Tags.ComposerSort != "Composer, The" {
			t.Errorf("on-disk sort tags after %s = (%q, %q, %q), want all three kept", when,
				fm.Tags.TitleSort, fm.Tags.ArtistSort, fm.Tags.ComposerSort)
		}
		v, err := lib.Get(ctx, pid)
		if err != nil {
			t.Fatal(err)
		}
		if v.ArtistSort != "Artist, The" || v.ComposerSort != "Composer, The" {
			t.Errorf("catalog spellings after %s = (%q, %q), want both kept", when, v.ArtistSort, v.ComposerSort)
		}
	}
	if err := lib.EditFields(ctx, pid, map[string]string{"title": "The Song", "artist": "The Artist", "composer": "The Composer"},
		waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("edit with write-back: %v", err)
	}
	check("an edit to the same names")
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleArtist, []string{"The Artist"},
		waxbin.CreditEditOptions{Lock: model.LockOn, Force: model.ForceAll, WriteBack: true}); err != nil {
		t.Fatalf("credit edit with write-back: %v", err)
	}
	check("a credit edit to the same name")
	// The catalog trims what an edit sets, so a title padded with space is the same title.
	if err := lib.EditFields(ctx, pid, map[string]string{"title": " The Song "},
		waxbin.EditOptions{Lock: model.LockOn, Force: model.ForceAll, WriteBack: true}); err != nil {
		t.Fatalf("padded title edit: %v", err)
	}
	check("a title edit padded with space")
}

// TestEditAuthorWriteBackClearsStaleSortTag is the book variant: an author edit's
// write-back clears a stale ALBUMARTISTSORT so the file's derivation follows the
// new author.
func TestEditAuthorWriteBackClearsStaleSortTag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "book.m4b")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "The Book", Artist: "Old Author", AlbumArtist: "Old Author", Album: "The Book", Track: 1,
		TXXX: []testaudio.TXXXFrame{{Desc: "ALBUMARTISTSORT", Value: "Author, Old"}},
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("book query: %d books (err %v)", len(books), err)
	}

	if err := lib.EditField(ctx, books[0].PID, "author", "New Author",
		waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("author write-back: %v", err)
	}

	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if fm.Tags.AlbumArtist != "New Author" {
		t.Fatalf("on-disk ALBUMARTIST = %q, want New Author", fm.Tags.AlbumArtist)
	}
	if fm.Tags.AlbumArtistSort != "" {
		t.Errorf("on-disk ALBUMARTISTSORT = %q, want cleared", fm.Tags.AlbumArtistSort)
	}

	// A fresh catalog reads no sort spelling, as this catalog holds none after the edit.
	db2 := filepath.Join(t.TempDir(), "catalog2.db")
	lib2 := openManaged(t, ctx, db2, root)
	if _, err := lib2.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("fresh scan: %v", err)
	}
	books2, err := lib2.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books2) != 1 {
		t.Fatalf("fresh book query: %d books (err %v)", len(books2), err)
	}
	edited, err := lib.Get(ctx, books[0].PID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if edited.AuthorSort != "" || books2[0].AuthorSort != "" {
		t.Errorf("author_sort = %q here and %q in a fresh catalog, want no spelling in either", edited.AuthorSort, books2[0].AuthorSort)
	}
}

// TestABookAuthorSortClearHoldsOverItsArtistSort: the scan reads a book's author sort
// from ALBUMARTISTSORT and else ARTISTSORT, so a cleared spelling, and one an author change
// dropped, clear both from the file and stay cleared on the next scan.
func TestABookAuthorSortClearHoldsOverItsArtistSort(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	for i, name := range []string{"cleared.m4b", "renamed.m4b"} {
		writeFile(t, filepath.Join(root, name), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: name, Artist: "Ursula K. Le Guin", AlbumArtist: "Ursula K. Le Guin", Album: name, Track: 1,
			TXXX: []testaudio.TXXXFrame{{Desc: "ARTISTSORT", Value: "Le Guin, Ursula K."}}, Audio: testaudio.AudioWithSeed(byte(70 + i)),
		}))
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	book := func(album string) *model.ItemView {
		t.Helper()
		books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Where("title", query.OpIs, album).Build(), "")
		if err != nil || len(books) != 1 {
			t.Fatalf("book %s: %d (err %v)", album, len(books), err)
		}
		return books[0]
	}
	if got := book("cleared.m4b").AuthorSort; got != "Le Guin, Ursula K." {
		t.Fatalf("author sort read from ARTISTSORT = %q, want the file's", got)
	}
	if err := lib.EditField(ctx, book("cleared.m4b").PID, "author_sort", "", waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatalf("clear author_sort: %v", err)
	}
	if err := lib.EditField(ctx, book("renamed.m4b").PID, "author", "Ursula Le Guin", waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatalf("author edit: %v", err)
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced scan: %v", err)
	}
	for _, album := range []string{"cleared.m4b", "renamed.m4b"} {
		if got := book(album).AuthorSort; got != "" {
			t.Errorf("%s author sort after the write-back and a scan = %q, want none", album, got)
		}
	}
}

// TestEditAuthorSortWriteBack verifies a book author_sort edit with --write-back
// lands ALBUMARTISTSORT (the key the audiobook scanner's author_sort derive reads
// first) in every part's tags.
func TestEditAuthorSortWriteBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "book.m4b")
	writeFile(t, src, testaudio.BuildMP3("The Book", "Jane Author", "The Book", 1))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("book query: %d books (err %v)", len(books), err)
	}

	if err := lib.EditField(ctx, books[0].PID, "author_sort", "Author, Jane",
		waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("author_sort write-back: %v", err)
	}

	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if fm.Tags.AlbumArtistSort != "Author, Jane" {
		t.Errorf("on-disk ALBUMARTISTSORT = %q, want Author, Jane", fm.Tags.AlbumArtistSort)
	}

	// The locked literal survives a forced rescan (an unlocked one would fold the
	// tag through SortKey).
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	v, err := lib.Get(ctx, books[0].PID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if v.AuthorSort != "Author, Jane" {
		t.Errorf("after forced rescan author_sort = %q, want the locked literal", v.AuthorSort)
	}
}

// TestSetItemArtWriteBack verifies an item cover set with --write-back embeds the cover
// into the item's backing file.
func TestSetItemArtWriteBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("Song", "Artist", "Album", 1))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Song")

	stated := func() string {
		t.Helper()
		return catalogScalar[string](t, ctx, db, "SELECT COALESCE(front_hash, 'unknown') FROM file WHERE kind = 'audio'")
	}
	if got := stated(); got != "" {
		t.Fatalf("the scanned file states %q, want a finding of no cover", got)
	}
	if err := lib.SetItemArt(ctx, pid, model.ArtRoleFront, coverPNG(t),
		waxbin.ArtEditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("set item art write-back: %v", err)
	}
	assertFrontCover(t, ctx, src)
	// The catalog records what the file carries now, with no scan to read it back, and a
	// write of another tag leaves that alone.
	ref := model.EntityRef{Type: model.ArtTrack, PID: pid}
	fronts, err := lib.ArtFronts(ctx, []model.EntityRef{ref})
	held := fronts[ref].SourceHash
	if err != nil || held == "" {
		t.Fatalf("the item's cover = %q (err %v), want the one set", held, err)
	}
	if got := stated(); got != held {
		t.Errorf("after the cover write the file states %q, want the cover written %s", got, held)
	}
	if err := lib.EditFields(ctx, pid, map[string]string{"title": "Song Again"},
		waxbin.EditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatalf("edit with write-back: %v", err)
	}
	if got := stated(); got != held {
		t.Errorf("after a title write the file states %q, want its cover %s still", got, held)
	}

	// Only the front cover has an embedded representation, so --write-back with any
	// other role is refused before the catalog write: the back slot stays empty.
	if err := lib.SetItemArt(ctx, pid, model.ArtRoleBack, coverPNG(t),
		waxbin.ArtEditOptions{Lock: model.LockOff, WriteBack: true}); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Fatalf("back + write-back = %v, want CodeInvalid", err)
	}
	if _, err := lib.ResolveArt(ctx, model.EntityRef{Type: model.ArtTrack, PID: pid}, model.ArtRoleBack, 0); !waxerr.Is(err, waxerr.CodeNotFound) {
		t.Errorf("refused write-back still wrote the catalog row: %v", err)
	}
	// Without write-back the back slot sets fine.
	if err := lib.SetItemArt(ctx, pid, model.ArtRoleBack, coverPNG(t),
		waxbin.ArtEditOptions{Lock: model.LockOff}); err != nil {
		t.Errorf("back without write-back: %v", err)
	}
}

// TestSetItemArtWriteBackMultiFileBook verifies an item cover write-back embeds the
// cover into every part of a multi-file book, not just the primary, so an external
// player sees the same cover on each part.
func TestSetItemArtWriteBackMultiFileBook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	parts := make([]string, 3)
	for i, seed := range []byte{21, 22, 23} {
		p := filepath.Join(root, "part"+string(rune('1'+i))+".m4b")
		writeFile(t, p, testaudio.BuildMP3WithAudio("Chapter "+string(rune('1'+i)), "Tolkien", "The Hobbit", i+1, testaudio.AudioWithSeed(seed)))
		parts[i] = p
	}

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("book query: %d books (err %v), want 1", len(books), err)
	}

	if err := lib.SetItemArt(ctx, books[0].PID, model.ArtRoleFront, coverPNG(t),
		waxbin.ArtEditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("set item art write-back: %v", err)
	}
	for _, p := range parts {
		assertFrontCover(t, ctx, p)
	}
}

// TestSetEntityArtAlbumFanOut verifies an album cover set with --write-back embeds the
// cover into every member track's file, while the same on a non-album entity (an artist)
// is a catalog-only no-op that embeds nothing on disk.
func TestSetEntityArtAlbumFanOut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	one := filepath.Join(root, "01.mp3")
	two := filepath.Join(root, "02.mp3")
	writeFile(t, one, testaudio.BuildMP3WithAudio("Track One", "The Foobars", "Night Moves", 1, testaudio.AudioWithSeed(1)))
	writeFile(t, two, testaudio.BuildMP3WithAudio("Track Two", "The Foobars", "Night Moves", 2, testaudio.AudioWithSeed(2)))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	albumPID := albumPIDByTitle(t, ctx, db, "Night Moves")

	if err := lib.SetEntityArt(ctx, model.ArtAlbum, albumPID, model.ArtRoleFront, coverPNG(t),
		waxbin.ArtEditOptions{Lock: model.LockOff, WriteBack: true}); err != nil {
		t.Fatalf("set album art write-back: %v", err)
	}
	assertFrontCover(t, ctx, one)
	assertFrontCover(t, ctx, two)
}

// TestSetCreditsBookWriteBack verifies a book author credit with --write-back embeds
// ALBUMARTIST on the primary part, while a translator credit (which no scan reconstructs
// from a tag) is refused with the catalog edit standing.
func TestSetCreditsBookWriteBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "book.m4b")
	writeFile(t, src, testaudio.BuildMP3("The Hobbit", "JRR Tolkien", "The Hobbit", 1))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("book query: %d books (err %v)", len(books), err)
	}
	pid := books[0].PID

	// An author credit round-trips to ALBUMARTIST.
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleAuthor, []string{"J.R.R. Tolkien"},
		waxbin.CreditEditOptions{WriteBack: true, Lock: model.LockOn}); err != nil {
		t.Fatalf("book author credit write-back: %v", err)
	}
	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if fm.Tags.AlbumArtist != "J.R.R. Tolkien" {
		t.Errorf("on-disk ALBUMARTIST = %q, want the edited author credit", fm.Tags.AlbumArtist)
	}
	// An author credit writes ALBUMARTIST (a book identity field), so a scan --force must
	// resolve the same item (the re-anchor), keeping its pid and locks.
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("scan --force: %v", err)
	}
	if _, err := lib.Book(ctx, pid); err != nil {
		t.Fatalf("book pid did not survive scan --force after author credit write-back: %v", err)
	}

	// A translator credit has no scanner tag, so write-back is refused; the catalog
	// edit still stands.
	_, _, err = lib.SetCredits(ctx, pid, model.RoleTranslator, []string{"A. Translator"},
		waxbin.CreditEditOptions{WriteBack: true, Lock: model.LockOn})
	if _, ok := errors.AsType[*waxbin.WriteBackError](err); !ok {
		t.Fatalf("book translator write-back: want *WriteBackError, got %v", err)
	}
	d, _ := lib.Book(ctx, pid)
	if len(d.Translators) != 1 || d.Translators[0] != "A. Translator" {
		t.Errorf("translators = %v, want [A. Translator] (catalog edit must stand)", d.Translators)
	}
}

// TestSetCreditsBatchWriteBackGroupsRolesPerItem verifies the batch groups its
// write-back by item: a book edited under three roles gets one report holding every
// role's value, with the two roles no scan reconstructs from a tag refused while the
// author's write beside them still lands, and the sibling item's tag written too.
func TestSetCreditsBatchWriteBackGroupsRolesPerItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	song := filepath.Join(root, "song.mp3")
	book := filepath.Join(root, "book.m4b")
	writeFile(t, song, testaudio.BuildMP3("Song", "Artist", "Album", 1))
	writeFile(t, book, testaudio.BuildMP3("The Hobbit", "JRR Tolkien", "The Hobbit", 1))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	songPID := itemPIDByTitle(t, ctx, lib, "Song")
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("book query: %d books (err %v)", len(books), err)
	}
	bookPID := books[0].PID

	res, err := lib.SetCreditsBatch(ctx, []model.ItemCreditEdit{
		{ItemPID: songPID, Role: model.RoleComposer, Names: []string{"Comp One"}},
		{ItemPID: bookPID, Role: model.RoleAuthor, Names: []string{"J.R.R. Tolkien"}},
		{ItemPID: bookPID, Role: model.RoleTranslator, Names: []string{"A. Translator"}},
		{ItemPID: bookPID, Role: model.RoleEditor, Names: []string{"E. Editor"}},
	}, waxbin.CreditEditOptions{WriteBack: true, Lock: model.LockOn})
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if len(res.Edited) != 4 {
		t.Fatalf("edited = %v, want all four (the catalog batch is atomic)", res.Edited)
	}
	// The book's three roles were mirrored in one pass, so it gets one report naming
	// every field the pass covered, with one refusal per untaggable role.
	if len(res.WriteBackErrors) != 1 || res.WriteBackErrors[bookPID] == nil {
		t.Fatalf("write-back errors = %v, want exactly one for the book %s", res.WriteBackErrors, bookPID)
	}
	wbe := res.WriteBackErrors[bookPID]
	if len(wbe.Failures) != 2 {
		t.Fatalf("failures = %+v, want the translator and editor refusals", wbe.Failures)
	}
	for _, field := range []string{"credit.author", "credit.translator", "credit.editor"} {
		if _, ok := wbe.Edits[field]; !ok {
			t.Errorf("edits %v missing %s, want the item's whole pass named", wbe.Edits, field)
		}
	}

	fm, err := meta.NewReader().Read(ctx, song)
	if err != nil {
		t.Fatalf("read song tags: %v", err)
	}
	if fm.Tags.Composer != "Comp One" {
		t.Errorf("on-disk composer = %q, want the edited credit", fm.Tags.Composer)
	}
	// The author's write landed despite the refusals beside it.
	bm, err := meta.NewReader().Read(ctx, book)
	if err != nil {
		t.Fatalf("read book tags: %v", err)
	}
	if bm.Tags.AlbumArtist != "J.R.R. Tolkien" {
		t.Errorf("on-disk ALBUMARTIST = %q, want the edited author", bm.Tags.AlbumArtist)
	}
	// The refused entries' catalog edits still stand.
	d, err := lib.Book(ctx, bookPID)
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	if len(d.Translators) != 1 || d.Translators[0] != "A. Translator" {
		t.Errorf("translators = %v, want [A. Translator] (catalog edit must stand)", d.Translators)
	}
	if len(d.Editors) != 1 || d.Editors[0] != "E. Editor" {
		t.Errorf("editors = %v, want [E. Editor] (catalog edit must stand)", d.Editors)
	}
}

// TestScanSplitCreditRoundTripsThroughCreditWriteBack closes the loop on the track
// artist credit: a scanned "feat." credit splits into one artist per name, an edited
// credit written back lands as a repeated ARTIST frame, and the next scan reads that
// frame verbatim rather than re-splitting it, so the curated list survives.
func TestScanSplitCreditRoundTripsThroughCreditWriteBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("Empire State of Mind", "Jay-Z feat. Alicia Keys", "The Blueprint 3", 1))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Empire State of Mind")

	// The scan split the credit into one artist each.
	credits, err := lib.Credits(ctx, pid)
	if err != nil {
		t.Fatalf("credits: %v", err)
	}
	var scanned []string
	for _, c := range credits {
		if c.Role == model.RoleArtist {
			scanned = append(scanned, c.Name)
		}
	}
	if len(scanned) != 2 || scanned[0] != "Jay-Z" || scanned[1] != "Alicia Keys" {
		t.Fatalf("scanned artist credits = %v, want [Jay-Z Alicia Keys]", scanned)
	}

	// An edited credit writes a repeated ARTIST frame. One of the names carries a
	// splitter marker of its own, which is what makes the rescan below meaningful.
	want := []string{"Jay-Z", "Run-D.M.C. vs. Jason Nevins"}
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleArtist, want,
		waxbin.CreditEditOptions{WriteBack: true, Lock: model.LockOff}); err != nil {
		t.Fatalf("artist credit write-back: %v", err)
	}
	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if len(fm.Tags.Artists) != 2 || fm.Tags.Artists[0] != want[0] || fm.Tags.Artists[1] != want[1] {
		t.Fatalf("on-disk ARTIST values = %v, want %v", fm.Tags.Artists, want)
	}

	// A rescan reads that repeated frame verbatim. Had the splitter run on it, the
	// second name would have become two more artists behind the user's back.
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("scan --force: %v", err)
	}
	credits, err = lib.Credits(ctx, pid)
	if err != nil {
		t.Fatalf("credits after rescan: %v", err)
	}
	var after []string
	for _, c := range credits {
		if c.Role == model.RoleArtist {
			after = append(after, c.Name)
		}
	}
	if len(after) != 2 || after[0] != want[0] || after[1] != want[1] {
		t.Errorf("artist credits after rescan = %v, want %v", after, want)
	}

	// The display survives too. model.Tags.Artist is only the first repeated value, so
	// without joining the list the rescan would silently drop every artist after it,
	// taking artist_sort and the organize path along.
	item, err := lib.Get(ctx, pid)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if item.Artist != strings.Join(want, ", ") {
		t.Errorf("track artist after rescan = %q, want %q", item.Artist, strings.Join(want, ", "))
	}

	// And the file carries no stale ARTISTSORT to revert the regenerated sort key.
	fm, err = meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("re-read tags: %v", err)
	}
	if fm.Tags.ArtistSort != "" {
		t.Errorf("file kept ARTISTSORT %q; it would revert the credit's sort on the next scan", fm.Tags.ArtistSort)
	}
}

// TestSetEntityArtAlbumFanOutRefusesSharedMember verifies the album cover fan-out
// embeds into the writable members and refuses (not fails) a member whose file is shared
// or carries an offset window, reporting it as a *WriteBackError while the catalog cover
// stands.
func TestSetEntityArtAlbumFanOutRefusesSharedMember(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	one := filepath.Join(root, "01.mp3")
	two := filepath.Join(root, "02.mp3")
	writeFile(t, one, testaudio.BuildMP3WithAudio("Track One", "The Foobars", "Night Moves", 1, testaudio.AudioWithSeed(1)))
	writeFile(t, two, testaudio.BuildMP3WithAudio("Track Two", "The Foobars", "Night Moves", 2, testaudio.AudioWithSeed(2)))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	// Mark track two's backing file virtual so its tags are global to the file.
	makeBackingFileVirtual(t, ctx, db, itemPIDByTitle(t, ctx, lib, "Track Two"))
	albumPID := albumPIDByTitle(t, ctx, db, "Night Moves")

	err := lib.SetEntityArt(ctx, model.ArtAlbum, albumPID, model.ArtRoleFront, coverPNG(t),
		waxbin.ArtEditOptions{Lock: model.LockOff, WriteBack: true})
	var wbErr *waxbin.WriteBackError
	if !errors.As(err, &wbErr) {
		t.Fatalf("want *WriteBackError for a shared member, got %v", err)
	}
	if len(wbErr.Failures) != 1 {
		t.Fatalf("fan-out failures = %d, want 1 (the shared member refused)", len(wbErr.Failures))
	}
	// The writable member still got the cover; the catalog cover stands regardless.
	assertFrontCover(t, ctx, one)
}

// assertFrontCover fails unless the file at path carries exactly one embedded front
// cover with non-empty bytes.
func assertFrontCover(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("reparse %s: %v", path, err)
	}
	pics := doc.Pictures()
	if len(pics) != 1 || pics[0].Type != waxlabel.PicFrontCover || len(pics[0].Data) == 0 {
		t.Fatalf("%s embedded pictures = %+v, want one front cover", filepath.Base(path), pics)
	}
}

// TestSetItemArtFormatHint drives the format hint through the facade, which is the one
// place a caller's spelling is normalized. A media type and the bare token both have to
// reach the store as the one token art_source holds, the hint has to stay a fallback,
// and a picture nobody can name has to stay refused: the hint rescues a cover, it does
// not turn every file into one.
func TestSetItemArtFormatHint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3("Song", "Artist", "Album", 1))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Song")

	// Bytes nothing here reads or sniffs, distinct per case: art_source keeps one row per
	// content address, so the first writer's format is the one that sticks.
	exotic := func(tag byte) []byte {
		b := append([]byte("\x00exotic"), make([]byte, 60)...)
		b[2] = tag
		return b
	}
	// A real BMP, which needs no hint at all: x/image decodes it, dimensions and all.
	var bmpBuf bytes.Buffer
	if err := bmp.Encode(&bmpBuf, image.NewRGBA(image.Rect(0, 0, 11, 7))); err != nil {
		t.Fatalf("bmp encode: %v", err)
	}

	for _, tc := range []struct {
		name   string
		role   model.ArtRole
		raw    []byte
		format string
		want   string
		wantW  int
		wantH  int
	}{
		{"media type", model.ArtRoleBack, exotic(1), "image/jxl; charset=binary", "jxl", 0, 0},
		{"token", model.ArtRoleDisc, exotic(2), "jxl", "jxl", 0, 0},
		{"decoded bytes win", model.ArtRoleBooklet, coverPNG(t), "jxl", "png", 4, 4},
		{"bmp needs no hint", model.ArtRoleBackground, bmpBuf.Bytes(), "", "bmp", 11, 7},
	} {
		if err := lib.SetItemArt(ctx, pid, tc.role, tc.raw,
			waxbin.ArtEditOptions{Format: tc.format, Lock: model.LockUnchanged}); err != nil {
			t.Fatalf("%s: set item art: %v", tc.name, err)
		}
		roles, err := lib.ArtRoles(ctx, model.EntityRef{Type: model.ArtTrack, PID: pid})
		if err != nil {
			t.Fatalf("%s: art roles: %v", tc.name, err)
		}
		var got model.ArtRoleInfo
		for _, r := range roles {
			if r.Role == tc.role {
				got = r
			}
		}
		if got.Format != tc.want || got.Width != tc.wantW || got.Height != tc.wantH {
			t.Errorf("%s: stored %s %dx%d, want %s %dx%d",
				tc.name, got.Format, got.Width, got.Height, tc.want, tc.wantW, tc.wantH)
		}
	}

	// Nobody can name it: still refused, which is what keeps a wrong file from storing.
	if err := lib.SetItemArt(ctx, pid, model.ArtRoleBack, exotic(9),
		waxbin.ArtEditOptions{Lock: model.LockUnchanged}); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("unnamed unreadable set = %v, want CodeInvalid", err)
	}
	// And a format that names no image is no hint at all, so the same bytes stay refused
	// however the caller spells the transport's answer.
	for _, f := range []string{"application/octet-stream", "text/html", "image/*", "-->"} {
		if err := lib.SetItemArt(ctx, pid, model.ArtRoleBack, exotic(9),
			waxbin.ArtEditOptions{Format: f, Lock: model.LockUnchanged}); !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("set with format %q = %v, want CodeInvalid", f, err)
		}
	}
}

// catalogScalar reads one scalar from the catalog directly, for the entity state the
// facade's views do not surface (match keys, row counts).
func catalogScalar[T any](t *testing.T, ctx context.Context, db, q string, args ...any) T {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+db+"?mode=ro")
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer raw.Close()
	var v T
	if err := raw.QueryRowContext(ctx, q, args...).Scan(&v); err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	return v
}

// TestEditEntityWriteBackStripsClearedAlbumMBID covers the durable half of the whole-album
// escape hatch. The catalog clear re-keys the chain, but the member files still name the
// release, so the next scan that re-resolves them forks the identity back; with write-back
// the release id comes off every member and a forced rescan lands on the re-keyed row. The
// release group's id stays on disk, since the clear disowned the release alone and the
// re-keyed album carries the group segment.
func TestEditEntityWriteBackStripsClearedAlbumMBID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const relMBID = "17171717-1717-1717-1717-171717171717"
	const rgMBID = "18181818-1818-1818-1818-181818181818"
	mbTags := []testaudio.TXXXFrame{
		{Desc: "MusicBrainz Album Id", Value: relMBID},
		{Desc: "MusicBrainz Release Group Id", Value: rgMBID},
	}
	first := filepath.Join(root, "01.mp3")
	second := filepath.Join(root, "02.mp3")
	writeFile(t, first, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: mbTags,
	}))
	writeFile(t, second, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: 2,
		Audio: testaudio.AudioWithSeed(2), TXXX: mbTags,
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	album := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM album WHERE match_key = ?", "mbid:"+relMBID))

	rep, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn})
	if err != nil {
		t.Fatalf("clear with write-back: %v", err)
	}
	if rep.MergedInto != "" {
		t.Fatalf("report = %+v, want no survivor: no twin owns the derived key", rep)
	}

	r := meta.NewReader()
	for _, p := range []string{first, second} {
		fm, err := r.Read(ctx, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if fm.Tags.MBReleaseID != "" {
			t.Errorf("%s still names release %q, want it stripped", filepath.Base(p), fm.Tags.MBReleaseID)
		}
		if fm.Tags.MBReleaseGroupID != rgMBID {
			t.Errorf("%s release-group id = %q, want it left alone", filepath.Base(p), fm.Tags.MBReleaseGroupID)
		}
	}

	// A forced rescan re-resolves every file, and the stripped tags leave the members on
	// the re-keyed row instead of forking a fresh identified album.
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows after the forced rescan = %d, want the re-keyed row alone", n)
	}
	if p := catalogScalar[string](t, ctx, db, "SELECT pid FROM album"); model.PID(p) != album {
		t.Errorf("surviving album pid = %q, want the re-keyed %q", p, album)
	}
}

// TestEditEntityWriteBackStripsReparentedAlbumFiles: a release-group clear settles each
// dependent album onto the chain its own members compute, which re-parents a
// differently-titled edition out of the group entirely. Those members are gone from the
// group's own fan by the time write-back runs, so the strip has to follow them; a file left
// naming the disowned group forks a fresh identified group on its next re-resolve, which is
// the whole failure the strip exists to prevent.
func TestEditEntityWriteBackStripsReparentedAlbumFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const rgMBID = "31313131-3131-3131-3131-313131313131"
	mbTags := []testaudio.TXXXFrame{{Desc: "MusicBrainz Release Group Id", Value: rgMBID}}
	plain := filepath.Join(root, "01 One", "01.mp3")
	deluxe := filepath.Join(root, "02 Two", "01.mp3")
	writeFile(t, plain, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "One", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: mbTags,
	}))
	writeFile(t, deluxe, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Two", Track: 1,
		Audio: testaudio.AudioWithSeed(2), TXXX: mbTags,
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows = %d, want the two editions under one group", n)
	}
	group := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM release_group WHERE match_key = ?", "mbid:"+rgMBID))

	if _, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn}); err != nil {
		t.Fatalf("clear with write-back: %v", err)
	}

	// Both editions' files lose the id, the one still under the group and the one settled
	// onto a group of its own.
	r := meta.NewReader()
	for _, p := range []string{plain, deluxe} {
		fm, err := r.Read(ctx, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if fm.Tags.MBReleaseGroupID != "" {
			t.Errorf("%s still names group %q, want it stripped", filepath.Base(filepath.Dir(p)), fm.Tags.MBReleaseGroupID)
		}
	}

	// Nothing left on disk names the disowned group, so a forced rescan forks no
	// identified row back into the catalog.
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db,
		"SELECT COUNT(*) FROM release_group WHERE match_key = ?", "mbid:"+rgMBID); n != 0 {
		t.Errorf("identified release groups after the forced rescan = %d, want none", n)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM release_group"); n != 2 {
		t.Errorf("release_group rows after the forced rescan = %d, want one per edition", n)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Errorf("album rows after the forced rescan = %d, want the two editions", n)
	}
	if dr, err := lib.VerifyDerived(ctx); err != nil || !dr.Consistent() {
		t.Errorf("verify derived = %+v (err %v), want clean", dr, err)
	}
}

// TestEditEntityWriteBackFollowsAnEditionMergedAway: the edition a clear re-parents lands
// on the key of an album already standing in its folder and merges into it, so neither the
// group's members nor a moved album reach its file. The report's merges do, and the strip
// follows them.
func TestEditEntityWriteBackFollowsAnEditionMergedAway(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const rgMBID = "33333333-3434-3535-3636-373737373737"
	mbTags := []testaudio.TXXXFrame{{Desc: "MusicBrainz Release Group Id", Value: rgMBID}}
	plain := filepath.Join(root, "01 One", "01.mp3")
	edition := filepath.Join(root, "02 Two", "01.mp3")
	writeFile(t, plain, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "One", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: mbTags,
	}))
	writeFile(t, edition, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Two", Track: 1,
		Audio: testaudio.AudioWithSeed(2), TXXX: mbTags,
	}))
	// No id: an album of its own under a heuristic group, in the edition's folder.
	writeFile(t, filepath.Join(root, "02 Two", "02.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two Again", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Two", Track: 2,
		Audio: testaudio.AudioWithSeed(3),
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 3 {
		t.Fatalf("album rows = %d, want two identified editions and the standing one", n)
	}
	group := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM release_group WHERE match_key = ?", "mbid:"+rgMBID))

	rep, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn})
	if err != nil {
		t.Fatalf("clear with write-back: %v", err)
	}
	if len(rep.MovedAlbums) != 0 || len(rep.Merges) != 1 || rep.Merges[0].EntityType != model.MergeAlbum {
		t.Fatalf("report = %+v, want the edition merged away and nothing moved", rep)
	}

	r := meta.NewReader()
	for _, p := range []string{plain, edition} {
		fm, err := r.Read(ctx, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if fm.Tags.MBReleaseGroupID != "" {
			t.Errorf("%s still names group %q, want it stripped", filepath.Base(filepath.Dir(p)), fm.Tags.MBReleaseGroupID)
		}
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db,
		"SELECT COUNT(*) FROM release_group WHERE match_key = ?", "mbid:"+rgMBID); n != 0 {
		t.Errorf("identified release groups after the forced rescan = %d, want none", n)
	}
	if dr, err := lib.VerifyDerived(ctx); err != nil || !dr.Consistent() {
		t.Errorf("verify derived = %+v (err %v), want clean", dr, err)
	}
}

// TestEditEntityWriteBackWritesOnlyTheClearedMembers: a clear that merges the group into its
// heuristic twin strips the files of the members the group had, and leaves the twin's own
// alone, here one an earlier album merge brought in that names a group of its own.
func TestEditEntityWriteBackWritesOnlyTheClearedMembers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const cleared, other = "34343434-3434-3434-3434-343434343434", "35353535-3535-3535-3535-353535353535"
	spec := func(seed byte, group string) []byte {
		s := testaudio.MP3Spec{Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "One", Track: 1,
			Audio: testaudio.AudioWithSeed(seed)}
		if group != "" {
			s.TXXX = []testaudio.TXXXFrame{{Desc: "MusicBrainz Release Group Id", Value: group}}
		}
		return testaudio.BuildMP3FromSpec(s)
	}
	member, elsewhere := filepath.Join(root, "a", "01.mp3"), filepath.Join(root, "c", "01.mp3")
	writeFile(t, member, spec(1, cleared))
	writeFile(t, filepath.Join(root, "b", "01.mp3"), spec(2, ""))
	writeFile(t, elsewhere, spec(3, other))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	albumKeyed := func(group string) model.PID {
		return model.PID(catalogScalar[string](t, ctx, db, `SELECT al.pid FROM album al
			JOIN release_group rg ON rg.id = al.release_group_id WHERE rg.match_key = ?`, group))
	}
	twinAlbum := albumKeyed(identity.ReleaseGroupKey("", identity.MatchKey("Alpha"), "One"))
	if _, err := lib.Merge(ctx, model.MergeAlbum, twinAlbum, albumKeyed("mbid:"+other)); err != nil {
		t.Fatalf("merge the other group's album into the twin: %v", err)
	}
	group := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM release_group WHERE match_key = ?", "mbid:"+cleared))

	rep, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn})
	if err != nil {
		t.Fatalf("clear with write-back: %v", err)
	}
	if rep.MergedInto == "" {
		t.Fatalf("report = %+v, want the group merged into its twin", rep)
	}
	r := meta.NewReader()
	for path, want := range map[string]string{member: "", elsewhere: other} {
		fm, err := r.Read(ctx, path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if fm.Tags.MBReleaseGroupID != want {
			t.Errorf("%s names group %q, want %q", filepath.Base(filepath.Dir(path)), fm.Tags.MBReleaseGroupID, want)
		}
	}
}

// TestEditEntityWriteBackStripsOnlyTheClearedID: a member an album merge brought into the
// group still names its own group, which the clear never claimed, so the strip takes the
// cleared id from the group's other files and leaves that one alone.
func TestEditEntityWriteBackStripsOnlyTheClearedID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const cleared, other = "36363636-3636-3636-3636-363636363636", "37373737-3737-3737-3737-373737373737"
	own, merged := filepath.Join(root, "a", "01.mp3"), filepath.Join(root, "c", "01.mp3")
	for i, f := range []struct{ path, group string }{{own, cleared}, {merged, other}} {
		writeFile(t, f.path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "One", Track: 1,
			Audio: testaudio.AudioWithSeed(byte(i + 1)), TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Release Group Id", Value: f.group}},
		}))
	}
	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	albumUnder := func(group string) model.PID {
		return model.PID(catalogScalar[string](t, ctx, db, `SELECT al.pid FROM album al
			JOIN release_group rg ON rg.id = al.release_group_id WHERE rg.match_key = ?`, "mbid:"+group))
	}
	if _, err := lib.Merge(ctx, model.MergeAlbum, albumUnder(cleared), albumUnder(other)); err != nil {
		t.Fatalf("merge the other group's album in: %v", err)
	}
	group := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM release_group WHERE match_key = ?", "mbid:"+cleared))

	if _, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn}); err != nil {
		t.Fatalf("clear with write-back: %v", err)
	}
	r := meta.NewReader()
	for path, want := range map[string]string{own: "", merged: other} {
		fm, err := r.Read(ctx, path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if fm.Tags.MBReleaseGroupID != want {
			t.Errorf("%s names group %q, want %q", filepath.Base(filepath.Dir(path)), fm.Tags.MBReleaseGroupID, want)
		}
	}
	// The kept file never named the cleared id, so it is not left owing the clear.
	items, err := lib.Query(ctx, query.New(query.EntityItems).Where("title", query.OpIs, "One").Build(), "")
	if err != nil || len(items) != 2 {
		t.Fatalf("items = %d (err %v), want both members", len(items), err)
	}
	for _, it := range items {
		if owed := owedOn(t, ctx, lib, it.PID); len(owed) != 0 {
			t.Errorf("item %s still owes %v after the write-back", it.PID, owed)
		}
	}
}

// TestEditEntityWriteBackStripsTheKeyedIDUnderAHandSetColumn: a group keyed on the id its
// files name can have its column set to another by hand, which moves the column alone. A
// clear disowns both, so the strip still takes the id the files name, which is what keeps
// them from forking the identity back.
func TestEditEntityWriteBackStripsTheKeyedIDUnderAHandSetColumn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const keyed, handSet = "38383838-3838-3838-3838-383838383838", "39393939-3939-3939-3939-393939393939"
	path := filepath.Join(root, "a", "01.mp3")
	writeFile(t, path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "One", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Release Group Id", Value: keyed}},
	}))
	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	group := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM release_group WHERE match_key = ?", "mbid:"+keyed))
	if _, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": handSet},
		waxbin.EntityEditOptions{}); err != nil {
		t.Fatalf("set the column by hand: %v", err)
	}

	if _, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn}); err != nil {
		t.Fatalf("clear with write-back: %v", err)
	}
	fm, err := meta.NewReader().Read(ctx, path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if fm.Tags.MBReleaseGroupID != "" {
		t.Errorf("file still names group %q, want the keyed id stripped", fm.Tags.MBReleaseGroupID)
	}
}

// TestEditEntityWriteBackStripsAfterGroupMergeAndMove composes the two redirections: the
// clear derives a key a heuristic twin already owns, so the group merges away, and one
// dependent edition is re-parented out in the same transaction. The strip has to cover the
// survivor's members and the moved album's, and a file backing neither the merge nor the
// move is written once and unchanged.
func TestEditEntityWriteBackStripsAfterGroupMergeAndMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const rgMBID = "32323232-3232-3232-3232-323232323232"
	mbTags := []testaudio.TXXXFrame{{Desc: "MusicBrainz Release Group Id", Value: rgMBID}}
	plain := filepath.Join(root, "01 One", "01.mp3")
	other := filepath.Join(root, "02 Two", "01.mp3")
	twinFile := filepath.Join(root, "03 One Alt", "01.mp3")
	writeFile(t, plain, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "One", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: mbTags,
	}))
	writeFile(t, other, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Two", Track: 1,
		Audio: testaudio.AudioWithSeed(2), TXXX: mbTags,
	}))
	// No id at all: this one already sits on the heuristic group key the clear derives.
	writeFile(t, twinFile, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One Again", Artist: "Alpha", AlbumArtist: "Alpha", Album: "One", Track: 1,
		Audio: testaudio.AudioWithSeed(3),
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	group := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM release_group WHERE match_key = ?", "mbid:"+rgMBID))
	twin := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM release_group WHERE match_key <> ?", "mbid:"+rgMBID))

	rep, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn})
	if err != nil {
		t.Fatalf("clear with write-back: %v", err)
	}
	if rep.MergedInto != twin {
		t.Fatalf("report merged into %q, want the heuristic twin %q", rep.MergedInto, twin)
	}

	r := meta.NewReader()
	for _, p := range []string{plain, other, twinFile} {
		fm, err := r.Read(ctx, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if fm.Tags.MBReleaseGroupID != "" {
			t.Errorf("%s still names group %q, want it stripped", filepath.Base(filepath.Dir(p)), fm.Tags.MBReleaseGroupID)
		}
	}

	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db,
		"SELECT COUNT(*) FROM release_group WHERE match_key = ?", "mbid:"+rgMBID); n != 0 {
		t.Errorf("identified release groups after the forced rescan = %d, want none", n)
	}
	if dr, err := lib.VerifyDerived(ctx); err != nil || !dr.Consistent() {
		t.Errorf("verify derived = %+v (err %v), want clean", dr, err)
	}
}

// TestEditEntityWriteBackRefusedKeepsTheMBID: a member whose file sits in a library that
// takes no writes comes back as a *WriteBackError while the catalog clear stands, and its
// file still names the release and still owes the strip, which the report counts. The
// member in a writable library is stripped either way.
func TestEditEntityWriteBackRefusedKeepsTheMBID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	held, open := t.TempDir(), t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const relMBID = "21212121-2121-2121-2121-212121212121"
	mbTags := []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: relMBID}}
	first := filepath.Join(held, "01.mp3")
	second := filepath.Join(open, "02.mp3")
	writeFile(t, first, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: mbTags,
	}))
	writeFile(t, second, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: 2,
		Audio: testaudio.AudioWithSeed(2), TXXX: mbTags,
	}))

	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db, Roots: []config.Root{
		{Path: held, Mode: model.ModeManaged, Profile: "waxbin-native"},
		{Path: open, Mode: model.ModeManaged, Profile: "waxbin-native"},
	}})
	if err != nil {
		t.Fatalf("open library: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	album := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM album WHERE match_key = ?", "mbid:"+relMBID))
	setReadOnly(t, ctx, lib, libraryPIDFor(t, ctx, lib, held), true)

	rep, err := lib.EditEntity(ctx, model.MergeAlbum, album, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn})
	var wbErr *waxbin.WriteBackError
	if !errors.As(err, &wbErr) {
		t.Fatalf("clear with a refused strip = %v, want a *WriteBackError", err)
	}
	if len(wbErr.Failures) != 1 {
		t.Errorf("write-back failures = %+v, want the one refused file", wbErr.Failures)
	}
	if rep == nil || rep.StripsOwed != 1 {
		t.Errorf("report = %+v, want the refused file still owing its strip", rep)
	}
	if k := catalogScalar[string](t, ctx, db, "SELECT match_key FROM album WHERE pid = ?", string(album)); k == "mbid:"+relMBID {
		t.Errorf("album match_key = %q, want the catalog clear to stand", k)
	}

	r := meta.NewReader()
	refused, err := r.Read(ctx, first)
	if err != nil {
		t.Fatalf("read %s: %v", first, err)
	}
	if refused.Tags.MBReleaseID != relMBID {
		t.Errorf("refused member's release id = %q, want it still on disk", refused.Tags.MBReleaseID)
	}
	stripped, err := r.Read(ctx, second)
	if err != nil {
		t.Fatalf("read %s: %v", second, err)
	}
	if stripped.Tags.MBReleaseID != "" {
		t.Errorf("writable member still names release %q, want it stripped", stripped.Tags.MBReleaseID)
	}
}

// TestEditEntityWriteBackStripsClearedReleaseGroupMBID pins the other half of the strip
// rule: a release-group clear takes MUSICBRAINZ_RELEASEGROUPID off the member files and
// leaves MUSICBRAINZ_ALBUMID alone. The album below it is keyed on its own release id, a
// row the clear deliberately leaves standing, so a member that kept that id re-resolves
// onto it. Stripping it too would mint a heuristic twin and drain the identified row.
func TestEditEntityWriteBackStripsClearedReleaseGroupMBID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const relMBID = "19191919-1919-1919-1919-191919191919"
	const rgMBID = "20202020-2020-2020-2020-202020202020"
	mbTags := []testaudio.TXXXFrame{
		{Desc: "MusicBrainz Album Id", Value: relMBID},
		{Desc: "MusicBrainz Release Group Id", Value: rgMBID},
	}
	first := filepath.Join(root, "01.mp3")
	second := filepath.Join(root, "02.mp3")
	writeFile(t, first, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: mbTags,
	}))
	writeFile(t, second, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: 2,
		Audio: testaudio.AudioWithSeed(2), TXXX: mbTags,
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	album := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM album WHERE match_key = ?", "mbid:"+relMBID))
	group := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM release_group WHERE match_key = ?", "mbid:"+rgMBID))

	if _, err := lib.EditEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn}); err != nil {
		t.Fatalf("clear with write-back: %v", err)
	}

	r := meta.NewReader()
	for _, p := range []string{first, second} {
		fm, err := r.Read(ctx, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if fm.Tags.MBReleaseGroupID != "" {
			t.Errorf("%s still names group %q, want it stripped", filepath.Base(p), fm.Tags.MBReleaseGroupID)
		}
		if fm.Tags.MBReleaseID != relMBID {
			t.Errorf("%s release id = %q, want the album's own identity left alone", filepath.Base(p), fm.Tags.MBReleaseID)
		}
	}

	// A forced rescan keeps both rows: the group on the heuristic key the clear derived,
	// the album on the release id nothing disowned.
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows after the forced rescan = %d, want the identified row alone", n)
	}
	if p := catalogScalar[string](t, ctx, db, "SELECT pid FROM album"); model.PID(p) != album {
		t.Errorf("surviving album pid = %q, want the untouched %q", p, album)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM release_group"); n != 1 {
		t.Fatalf("release_group rows after the forced rescan = %d, want the re-keyed row alone", n)
	}
	if p := catalogScalar[string](t, ctx, db, "SELECT pid FROM release_group"); model.PID(p) != group {
		t.Errorf("surviving release_group pid = %q, want the re-keyed %q", p, group)
	}
}

// TestEditEntityWriteBackAfterMBIDClearMerge covers the merging half of the mbid escape
// hatch. A clear that merges the album into its heuristic twin deletes the pid the caller
// named, so the strip has to fan over the survivor's member files instead: the tagged
// member loses the release id, the twin's own member never carried one to lose, and the
// sibling-field combination that would have fanned a value alongside it is refused before
// anything commits.
func TestEditEntityWriteBackAfterMBIDClearMerge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const relMBID = "13131313-1313-1313-1313-131313131313"
	// One track carries the release id and the other does not, so the scan keys them onto
	// an mbid album and a heuristic twin under one release group.
	tagged := filepath.Join(root, "01.mp3")
	untagged := filepath.Join(root, "02.mp3")
	writeFile(t, tagged, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Twin", Track: 1,
		Audio: testaudio.AudioWithSeed(1),
		TXXX:  []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: relMBID}},
	}))
	writeFile(t, untagged, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Twin", Track: 2,
		Audio: testaudio.AudioWithSeed(2),
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows = %d, want the mbid album and its heuristic twin", n)
	}
	identified := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM album WHERE match_key = ?", "mbid:"+relMBID))
	twin := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM album WHERE match_key <> ?", "mbid:"+relMBID))

	// A fannable sibling field alongside the clear is refused, so no tag is written and
	// the catalog is untouched.
	_, err := lib.EditEntity(ctx, model.MergeAlbum, identified,
		map[string]string{"mbid": "", "label": "Blue Note"},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn})
	if !waxerr.Is(err, waxerr.CodeConflict) {
		t.Fatalf("clear plus label with write-back = %v, want CodeConflict", err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 2 {
		t.Fatalf("album rows after the refusal = %d, want 2", n)
	}
	r := meta.NewReader()
	for _, p := range []string{tagged, untagged} {
		fm, err := r.Read(ctx, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		if fm.Tags.Label != "" {
			t.Errorf("%s LABEL = %q, want nothing written by a refused edit", filepath.Base(p), fm.Tags.Label)
		}
	}

	// The lone clear commits and merges the album away. The strip follows the merge onto
	// the survivor, so it never asks the catalog for the deleted pid's files.
	rep, err := lib.EditEntity(ctx, model.MergeAlbum, identified, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn})
	if err != nil {
		t.Fatalf("lone clear with write-back: %v", err)
	}
	if rep.MergedInto != twin {
		t.Fatalf("report merged into %q, want the twin %q", rep.MergedInto, twin)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows after the clear = %d, want the twin alone", n)
	}
	if p := catalogScalar[string](t, ctx, db, "SELECT pid FROM album"); model.PID(p) != twin {
		t.Fatalf("surviving album pid = %q, want the twin %q", p, twin)
	}
	fm, err := r.Read(ctx, tagged)
	if err != nil {
		t.Fatalf("read %s: %v", tagged, err)
	}
	if fm.Tags.MBReleaseID != "" {
		t.Errorf("merged member still names release %q, want it stripped", fm.Tags.MBReleaseID)
	}

	// With the id gone from disk, a forced rescan leaves both members on the twin rather
	// than forking the identified album back into existence.
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Errorf("album rows after the forced rescan = %d, want the twin alone", n)
	}
}

// TestDetachWriteBackStripsMBTags covers the durable half of a per-member detach. The
// catalog re-resolve alone leaves the release ids in the member's own tags, so the next
// scan that re-resolves entities would re-adopt it; with write-back the two ids come off
// the file and a forced rescan leaves the member on its heuristic album.
func TestDetachWriteBackStripsMBTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const relMBID = "14141414-1414-1414-1414-141414141414"
	const rgMBID = "15151515-1515-1515-1515-151515151515"
	mbTags := []testaudio.TXXXFrame{
		{Desc: "MusicBrainz Album Id", Value: relMBID},
		{Desc: "MusicBrainz Release Group Id", Value: rgMBID},
	}
	first := filepath.Join(root, "01.mp3")
	second := filepath.Join(root, "02.mp3")
	writeFile(t, first, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: mbTags,
	}))
	writeFile(t, second, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: 2,
		Audio: testaudio.AudioWithSeed(2), TXXX: mbTags,
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Fatalf("album rows = %d, want the one identified album", n)
	}
	member := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM playable_item WHERE title = ?", "One"))

	rep, err := lib.Detach(ctx, member, waxbin.DetachOptions{WriteBack: true})
	if err != nil {
		t.Fatalf("detach with write-back: %v", err)
	}
	if rep.NewAlbumPID == "" || rep.NewAlbumPID == rep.OldAlbumPID {
		t.Fatalf("report = %+v, want a new album pid", rep)
	}

	r := meta.NewReader()
	fm, err := r.Read(ctx, first)
	if err != nil {
		t.Fatalf("read %s: %v", first, err)
	}
	if fm.Tags.MBReleaseID != "" || fm.Tags.MBReleaseGroupID != "" {
		t.Errorf("detached file still carries %q/%q, want both cleared",
			fm.Tags.MBReleaseID, fm.Tags.MBReleaseGroupID)
	}
	// Only the member's own files are rewritten; the album it left keeps its identity
	// on disk as well as in the catalog.
	fm2, err := r.Read(ctx, second)
	if err != nil {
		t.Fatalf("read %s: %v", second, err)
	}
	if fm2.Tags.MBReleaseID != relMBID {
		t.Errorf("the other member's release id = %q, want it untouched", fm2.Tags.MBReleaseID)
	}

	// A forced rescan re-resolves every file, and the stripped tags leave the member on
	// its heuristic album instead of putting it back.
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	after := catalogScalar[string](t, ctx, db,
		`SELECT al.pid FROM album al JOIN track t ON t.album_id = al.id
			JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(member))
	if model.PID(after) != rep.NewAlbumPID {
		t.Errorf("album after the forced rescan = %q, want the heuristic %q", after, rep.NewAlbumPID)
	}
}

// TestDetachWriteBackRefusedKeepsTheTags: a member whose file sits in a library that takes
// no writes comes back as a *WriteBackError while the catalog detach stands, the release
// id is still on disk, and the report counts the file as still owing its strip, which is
// what the CLI reads to keep the durability caveat.
func TestDetachWriteBackRefusedKeepsTheTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const relMBID = "16161616-1616-1616-1616-161616161616"
	mbTags := []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: relMBID}}
	first := filepath.Join(root, "01.mp3")
	writeFile(t, first, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: mbTags,
	}))
	writeFile(t, filepath.Join(root, "02.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Both", Track: 2,
		Audio: testaudio.AudioWithSeed(2), TXXX: mbTags,
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	member := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM playable_item WHERE title = ?", "One"))
	setReadOnly(t, ctx, lib, libraryPIDFor(t, ctx, lib, root), true)

	rep, err := lib.Detach(ctx, member, waxbin.DetachOptions{WriteBack: true})
	var wbErr *waxbin.WriteBackError
	if !errors.As(err, &wbErr) {
		t.Fatalf("detach with a refused strip = %v, want a *WriteBackError", err)
	}
	if len(wbErr.Failures) == 0 {
		t.Errorf("write-back error carries no failures: %+v", wbErr)
	}
	if rep == nil || rep.NewAlbumPID == "" || rep.NewAlbumPID == rep.OldAlbumPID {
		t.Fatalf("report = %+v, want the catalog detach to stand", rep)
	}
	if rep.StripsOwed != 1 {
		t.Errorf("strips owed = %d, want the refused file", rep.StripsOwed)
	}
	fm, err := meta.NewReader().Read(ctx, first)
	if err != nil {
		t.Fatalf("read %s: %v", first, err)
	}
	if fm.Tags.MBReleaseID != relMBID {
		t.Errorf("release id on disk = %q, want it still there after the refused strip", fm.Tags.MBReleaseID)
	}
}

// TestRenameEntityWriteBackSurvivesRescan is the durable half of an entity rename. The
// catalog move alone leaves the old title in every member's tags, so the next scan that
// re-resolves them splits the album back apart; with write-back the files carry the new
// name and a forced rescan lands on the same row, pid and all.
func TestRenameEntityWriteBackSurvivesRescan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	for i, title := range []string{"One", "Two"} {
		writeFile(t, filepath.Join(root, fmt.Sprintf("0%d.mp3", i+1)), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: title, Artist: "Alpha", AlbumArtist: "Alpha", Album: "Old Title", Track: i + 1,
			Audio: testaudio.AudioWithSeed(byte(i + 1)),
		}))
	}
	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	albumPID := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album"))

	rep, err := lib.RenameEntity(ctx, model.MergeAlbum, albumPID,
		map[string]string{"album": "New Title"}, waxbin.RenameOptions{WriteBack: true})
	if err != nil {
		t.Fatalf("rename with write-back: %v", err)
	}
	if rep.Outcome != model.EntityRenamed || rep.Members != 2 {
		t.Fatalf("report = %+v, want a two-member rename in place", rep)
	}

	r := meta.NewReader()
	for _, name := range []string{"01.mp3", "02.mp3"} {
		fm, err := r.Read(ctx, filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if fm.Tags.Album != "New Title" {
			t.Errorf("%s ALBUM = %q, want the renamed title", name, fm.Tags.Album)
		}
	}

	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM album"); n != 1 {
		t.Errorf("album rows after the rescan = %d, want the one renamed row", n)
	}
	if after := catalogScalar[string](t, ctx, db, "SELECT pid FROM album"); model.PID(after) != albumPID {
		t.Errorf("album pid after the rescan = %q, want the original %q", after, albumPID)
	}
}

// TestRenameArtistWriteBackCarriesTheCreditHalf: an artist performing on a track and
// producing it holds two references, one on a field and one on the credit surface. The
// rename moves both, and with write-back both reach the file, so the forced rescan that
// re-derives them does not fork the old spelling back.
func TestRenameArtistWriteBackCarriesTheCreditHalf(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("One", "Alpha", "Album", 1))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "One")
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleProducer, []string{"Alpha"},
		waxbin.CreditEditOptions{WriteBack: true, Lock: model.LockOff}); err != nil {
		t.Fatalf("producer credit: %v", err)
	}

	artistPID := artistPIDByName(t, ctx, db, "Alpha")
	rep, err := lib.RenameEntity(ctx, model.MergeArtist, artistPID,
		map[string]string{"name": "Alpha Prime"}, waxbin.RenameOptions{WriteBack: true, Lock: model.LockOff})
	if err != nil {
		t.Fatalf("rename with write-back: %v", err)
	}
	if rep.Members != 1 || rep.Credits != 1 {
		t.Fatalf("report = %+v, want one member and one credit", rep)
	}

	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if fm.Tags.Artist != "Alpha Prime" {
		t.Errorf("on-disk ARTIST = %q, want the renamed artist", fm.Tags.Artist)
	}

	// The producer tag has no catalog column, so the rescan is what proves it landed.
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("scan --force: %v", err)
	}
	credits, err := lib.Credits(ctx, pid)
	if err != nil {
		t.Fatalf("credits: %v", err)
	}
	var producers []string
	for _, c := range credits {
		if c.Role == model.RoleProducer {
			producers = append(producers, c.Name)
		}
	}
	if len(producers) != 1 || producers[0] != "Alpha Prime" {
		t.Errorf("producer credits after the rescan = %v, want [Alpha Prime]", producers)
	}
	if n := catalogScalar[int](t, ctx, db, "SELECT COUNT(*) FROM artist WHERE name = 'Alpha'"); n != 0 {
		t.Errorf("%d artist rows still spell the old name after the rescan", n)
	}
}

// TestRenameArtistWriteBackWritesEachFileOnce pins the grouping. An item carrying both a
// field edit and a credit edit is one write-back pass, so an unwritable file is one
// failure; fanning the halves out separately would rewrite the file twice and report the
// same file twice.
func TestRenameArtistWriteBackWritesEachFileOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("One", "Alpha", "Album", 1))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "One")
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleProducer, []string{"Alpha"},
		waxbin.CreditEditOptions{Lock: model.LockOff}); err != nil {
		t.Fatalf("producer credit: %v", err)
	}

	// The write is atomic (a rewrite into the directory), so removing the directory's
	// write bit is what makes it fail. Windows ignores that bit on a directory, so there
	// the blocker is an open handle on the target, which fails the replacing rename.
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	if runtime.GOOS == "windows" {
		h, err := os.Open(src)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
	}

	artistPID := artistPIDByName(t, ctx, db, "Alpha")
	_, err := lib.RenameEntity(ctx, model.MergeArtist, artistPID,
		map[string]string{"name": "Alpha Prime"}, waxbin.RenameOptions{WriteBack: true, Lock: model.LockOff})
	var wbErr *waxbin.WriteBackError
	if !errors.As(err, &wbErr) {
		t.Fatalf("rename into a read-only directory = %v, want *WriteBackError", err)
	}
	if len(wbErr.Failures) != 1 {
		t.Fatalf("failures = %d (%+v), want the one file reported once", len(wbErr.Failures), wbErr.Failures)
	}
}

// TestRenameArtistWriteBackRefusesBookTranslator: a translator credit has no tag a scan
// reconstructs, so the rename's write-back refuses that half while the author's write
// beside it lands and the catalog rename stands.
func TestRenameArtistWriteBackRefusesBookTranslator(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "book.m4b")
	writeFile(t, src, testaudio.BuildMP3("The Hobbit", "Tolkien", "The Hobbit", 1))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("book query: %d books (err %v)", len(books), err)
	}
	pid := books[0].PID
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleTranslator, []string{"Tolkien"},
		waxbin.CreditEditOptions{Lock: model.LockOff}); err != nil {
		t.Fatalf("translator credit: %v", err)
	}

	artistPID := artistPIDByName(t, ctx, db, "Tolkien")
	rep, err := lib.RenameEntity(ctx, model.MergeArtist, artistPID,
		map[string]string{"name": "J.R.R. Tolkien"}, waxbin.RenameOptions{WriteBack: true, Lock: model.LockOff})
	var wbErr *waxbin.WriteBackError
	if !errors.As(err, &wbErr) {
		t.Fatalf("rename over a book translator credit = %v, want *WriteBackError", err)
	}
	if len(wbErr.Failures) != 1 || !strings.Contains(wbErr.Failures[0].Reason, "translator") {
		t.Fatalf("failures = %+v, want the translator role refused", wbErr.Failures)
	}
	// The catalog rename stands, both credits of it.
	if rep == nil || rep.Members != 0 || rep.Credits != 2 {
		t.Fatalf("report = %+v, want the rename to stand with its author and translator credits", rep)
	}
	if got := catalogScalar[string](t, ctx, db, "SELECT name FROM artist WHERE pid = ?", string(artistPID)); got != "J.R.R. Tolkien" {
		t.Errorf("artist name = %q, want the rename to stand", got)
	}
	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if fm.Tags.AlbumArtist != "J.R.R. Tolkien" {
		t.Errorf("on-disk ALBUMARTIST = %q, want the author half written beside the refusal", fm.Tags.AlbumArtist)
	}
	// The refusal has to reach the review queue, not just the returned error. The author
	// write that landed on the same file replaces its edit-origin diagnostics wholesale,
	// so a refusal stamped ahead of that write would be cleared by it and the file would
	// read as fully synced.
	diags, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pid, Code: model.DiagTagWriteUnsynced})
	if err != nil {
		t.Fatalf("file diagnostics: %v", err)
	}
	if len(diags) != 1 || !strings.Contains(diags[0].Detail, "translator") {
		t.Errorf("drift diagnostics = %+v, want the translator refusal still queryable", diags)
	}
}

// TestSetCreditsWritesAValueForEachPerson: a two-holder conductor credit lands on disk as two
// values, as a producer's does, though the tag library calls the key single-valued. A scan reads
// both, so the write reports clean.
func TestSetCreditsWritesAValueForEachPerson(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3("Symphony", "Orchestra", "Live", 1))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Symphony")

	conductors := []string{"Ana Conductor", "Ben Conductor"}
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleConductor, conductors,
		waxbin.CreditEditOptions{WriteBack: true, Lock: model.LockOff}); err != nil {
		t.Fatalf("conductor credit write-back: %v", err)
	}
	producers := []string{"Pat Producer", "Quinn Producer"}
	if _, _, err := lib.SetCredits(ctx, pid, model.RoleProducer, producers,
		waxbin.CreditEditOptions{WriteBack: true, Lock: model.LockOff}); err != nil {
		t.Fatalf("producer credit write-back: %v", err)
	}

	doc, err := waxlabel.ParseFile(ctx, src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got, _ := doc.Get(tag.Conductor); !slices.Equal(got, conductors) {
		t.Errorf("CONDUCTOR on disk = %v, want %v", got, conductors)
	}
	if got, _ := doc.Get(tag.Producer); len(got) != 2 || got[0] != producers[0] || got[1] != producers[1] {
		t.Errorf("PRODUCER on disk = %v, want %v", got, producers)
	}
	diags, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{Code: model.DiagTagWriteLost})
	if err != nil {
		t.Fatalf("diagnostics: %v", err)
	}
	if len(diags) != 0 {
		t.Errorf("tag_write_lost diagnostics = %+v, want none for shaped credits", diags)
	}
}

// TestEditBookDescriptionClearReachesTheLongForm: a file's LONGDESCRIPTION reads as the
// book's description when it has no DESCRIPTION, so clearing the description has to empty
// both keys, or a rescan reads the old blurb back. A set leaves the long form alone.
func TestEditBookDescriptionClearReachesTheLongForm(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "hobbit.m4b")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "The Hobbit", Artist: "J.R.R. Tolkien", AlbumArtist: "J.R.R. Tolkien",
		Album: "The Hobbit",
		TXXX:  []testaudio.TXXXFrame{{Desc: "LONGDESCRIPTION", Value: "A long blurb."}},
	}))

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "The Hobbit")
	d, err := lib.Book(ctx, pid)
	if err != nil {
		t.Fatalf("Book: %v", err)
	}
	if d.Description != "A long blurb." {
		t.Fatalf("description = %q, want the long form read as the description", d.Description)
	}

	if err := lib.EditField(ctx, pid, "description", "Short.", waxbin.EditOptions{WriteBack: true}); err != nil {
		t.Fatalf("set description: %v", err)
	}
	doc, err := waxlabel.ParseFile(ctx, src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if v, ok := doc.Get("LONGDESCRIPTION"); !ok || len(v) != 1 || v[0] != "A long blurb." {
		t.Errorf("LONGDESCRIPTION after a set = %v, want the long form left in place", v)
	}
	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read tags: %v", err)
	}
	if fm.Tags.Description != "Short." {
		t.Errorf("description after a set = %q, want the short key to win", fm.Tags.Description)
	}

	if err := lib.EditField(ctx, pid, "description", "", waxbin.EditOptions{WriteBack: true}); err != nil {
		t.Fatalf("clear description: %v", err)
	}
	db2 := filepath.Join(t.TempDir(), "catalog2.db")
	lib2 := openManaged(t, ctx, db2, root)
	if _, err := lib2.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	d2, err := lib2.Book(ctx, itemPIDByTitle(t, ctx, lib2, "The Hobbit"))
	if err != nil {
		t.Fatalf("Book after the clear: %v", err)
	}
	if d2.Description != "" {
		t.Errorf("description after a clear and a fresh scan = %q, want empty", d2.Description)
	}
}

// TestEditTrackNumberWriteBackClearsStaleTotal: renumbering a track past the total its
// file states clears that total on disk beside the number, so the file does not read
// "7 of 1", and a total edited afterwards lands as the pair.
func TestEditTrackNumberWriteBackClearsStaleTotal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	mp3 := filepath.Join(root, "song.mp3")
	writeFile(t, mp3, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Song", Artist: "Band", Album: "Album", Track: 1, TrackTotal: 1,
	}))
	m4a := filepath.Join(root, "sample.m4a")
	writeFile(t, m4a, testaudio.Fixture(t, "sample.m4a"))
	if _, err := meta.NewWriter().Apply(ctx, m4a, []meta.TagEdit{
		{Key: "TITLE", Values: []string{"Sample"}},
		{Key: "TRACKNUMBER", Values: []string{"1"}}, {Key: "TRACKTOTAL", Values: []string{"1"}},
	}); err != nil {
		t.Fatalf("stage m4a numbering: %v", err)
	}

	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	for _, c := range []struct{ title, path string }{{"Song", mp3}, {"Sample", m4a}} {
		pid := itemPIDByTitle(t, ctx, lib, c.title)
		numbering := func(wantNo, wantTotal int) {
			t.Helper()
			fm, err := meta.NewReader().Read(ctx, c.path)
			if err != nil {
				t.Fatalf("read %s: %v", c.path, err)
			}
			if fm.Tags.TrackNo != wantNo || fm.Tags.TrackTotal != wantTotal {
				t.Fatalf("%s on disk = %d/%d, want %d/%d", c.title, fm.Tags.TrackNo, fm.Tags.TrackTotal, wantNo, wantTotal)
			}
		}
		numbering(1, 1)

		if err := lib.EditFields(ctx, pid, map[string]string{"track_no": "7"},
			waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
			t.Fatalf("%s renumber: %v", c.title, err)
		}
		numbering(7, 0)
		if v, err := lib.Get(ctx, pid); err != nil || v.TrackNo != 7 || v.TrackTotal != 0 {
			t.Fatalf("%s catalog = %+v (err %v), want 7 of nothing", c.title, v, err)
		}
		if c.path == mp3 {
			doc, err := waxlabel.ParseFile(ctx, mp3)
			if err != nil {
				t.Fatalf("parse mp3: %v", err)
			}
			if v, ok := doc.Tags().First(tag.TrackTotal); ok {
				t.Fatalf("mp3 still carries a track total %q, want TRCK to read 7 alone", v)
			}
		}

		if err := lib.EditFields(ctx, pid, map[string]string{"track_total": "12"},
			waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
			t.Fatalf("%s total: %v", c.title, err)
		}
		numbering(7, 12)
	}
}

// TestEditTitleWriteBackClearsStaleTitleSort: a written-back title edit drops the title
// spelling the file stated and clears its TITLESORT, since the next scan would read it
// back as the spelling of the new title; a locked title_sort is curated and stays, in the
// catalog and in the file.
func TestEditTitleWriteBackClearsStaleTitleSort(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, locked := range []bool{false, true} {
		root := t.TempDir()
		src := filepath.Join(root, "song.mp3")
		writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Old", Artist: "Band", Album: "Album"}))
		if _, err := meta.NewWriter().Apply(ctx, src, []meta.TagEdit{{Key: "TITLESORT", Values: []string{"Old Sort"}}}); err != nil {
			t.Fatalf("stage TITLESORT: %v", err)
		}
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
			t.Fatalf("scan: %v", err)
		}
		pid := itemPIDByTitle(t, ctx, lib, "Old")
		if locked {
			if err := lib.Lock(ctx, pid, waxbin.LockOptions{}, "title_sort"); err != nil {
				t.Fatalf("lock the title sort: %v", err)
			}
		}
		if err := lib.EditFields(ctx, pid, map[string]string{"title": "New"},
			waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
			t.Fatalf("edit with write-back: %v", err)
		}
		doc, err := waxlabel.ParseFile(ctx, src)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if v, ok := doc.Tags().First(tag.TitleSort); ok != locked {
			t.Errorf("locked %v: TITLESORT = %q (present %v) after the title write-back", locked, v, ok)
		}
		v, err := lib.Get(ctx, pid)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]string{false: "", true: "Old Sort"}[locked]; v.TitleSort != want {
			t.Errorf("locked %v: catalog title_sort = %q, want %q", locked, v.TitleSort, want)
		}
		if got := owedOn(t, ctx, lib, pid); got != nil {
			t.Errorf("locked %v: owed after the write-back = %v, want none", locked, got)
		}
	}
}

// TestTitleWriteBackPaysAnOwedTitleSortClear: a catalog-only clear of the title spelling
// leaves the file owing it, and a later title write-back that clears TITLESORT pays that
// row along with its own.
func TestTitleWriteBackPaysAnOwedTitleSortClear(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Old", Artist: "Band", Album: "Album"}))
	if _, err := meta.NewWriter().Apply(ctx, src, []meta.TagEdit{{Key: "TITLESORT", Values: []string{"Old Sort"}}}); err != nil {
		t.Fatalf("stage TITLESORT: %v", err)
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Old")
	if err := lib.EditFields(ctx, pid, map[string]string{"title_sort": ""}, waxbin.EditOptions{Lock: model.LockOff}); err != nil {
		t.Fatalf("catalog-only clear: %v", err)
	}
	if got := owedOn(t, ctx, lib, pid); !slices.Equal(got, []string{"title_sort"}) {
		t.Fatalf("owed after the catalog-only clear = %v, want [title_sort]", got)
	}
	if err := lib.EditFields(ctx, pid, map[string]string{"title": "New"},
		waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("edit with write-back: %v", err)
	}
	doc, err := waxlabel.ParseFile(ctx, src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if v, ok := doc.Tags().First(tag.TitleSort); ok {
		t.Fatalf("TITLESORT = %q, want the title write-back to clear it", v)
	}
	if got := owedOn(t, ctx, lib, pid); got != nil {
		t.Errorf("owed after the write-back cleared TITLESORT = %v, want none", got)
	}
}

// TestEditTitleWriteBackAnnouncesTheItemOnce: the title write-back drops the catalog's copy
// of a TITLESORT it cleared only when the catalog holds one, so an item with none is
// announced once, as a write-back of any other field announces it.
func TestEditTitleWriteBackAnnouncesTheItemOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "song.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Old", Artist: "Band", Album: "Album"}))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Old")
	seq, err := lib.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatalf("change seq: %v", err)
	}
	if err := lib.EditFields(ctx, pid, map[string]string{"title": "New"},
		waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("edit with write-back: %v", err)
	}
	changes, err := lib.Changes(ctx, seq)
	if err != nil {
		t.Fatalf("changes: %v", err)
	}
	var announced int
	for _, c := range changes {
		if c.EntityType == "item" && c.EntityPID == pid {
			announced++
		}
	}
	if announced != 1 {
		t.Errorf("item deltas for one title write-back = %d, want 1 (%+v)", announced, changes)
	}
}

// TestEditBookTitleWriteBackKeepsTitleSort: a book's title is written as its ALBUM tag,
// so its write-back has no title sort to clear, and a part's own TITLESORT stays.
func TestEditBookTitleWriteBackKeepsTitleSort(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "book.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Chapter One", Artist: "Writer", Album: "Tome",
		TXXX: []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "Reader"}},
	}))
	if _, err := meta.NewWriter().Apply(ctx, src, []meta.TagEdit{{Key: "TITLESORT", Values: []string{"Chapter One Sort"}}}); err != nil {
		t.Fatalf("stage TITLESORT: %v", err)
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	pid := itemPIDByTitle(t, ctx, lib, "Tome")
	if err := lib.EditFields(ctx, pid, map[string]string{"title": "Tome Renamed"},
		waxbin.EditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("edit with write-back: %v", err)
	}
	doc, err := waxlabel.ParseFile(ctx, src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if v, ok := doc.Tags().First(tag.TitleSort); !ok || v != "Chapter One Sort" {
		t.Errorf("TITLESORT = %q (present %v), want the part's own sort kept", v, ok)
	}
}

// itemTagValues returns an item's values for one custom tag key, nil when it has none.
func itemTagValues(t *testing.T, ctx context.Context, lib *waxbin.Library, pid model.PID, key string) []string {
	t.Helper()
	tags, err := lib.ItemTags(ctx, pid)
	if err != nil {
		t.Fatalf("item tags: %v", err)
	}
	for _, tg := range tags {
		if tg.Key == key {
			return tg.Values
		}
	}
	return nil
}

// TestSetItemTagWriteBackRoundTrips: a custom tag set with write-back reaches the file in
// each container's own spelling, so WaxLabel reads it back and a forced rescan keeps it
// with no lock holding it, and a clear with write-back takes it off the file again.
func TestSetItemTagWriteBackRoundTrips(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	paths := map[string]string{
		"Mp3 Song":  filepath.Join(root, "song.mp3"),
		"Flac Song": filepath.Join(root, "song.flac"),
		"M4a Song":  filepath.Join(root, "song.m4a"),
	}
	writeFile(t, paths["Mp3 Song"], testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Mp3 Song", Artist: "Band", Album: "Album"}))
	writeFile(t, paths["Flac Song"], testaudio.EncodeAs(t, "flac", "", 44100, testaudio.ReferenceSignal(44100, time.Second)))
	writeFile(t, paths["M4a Song"], testaudio.Fixture(t, "sample.m4a"))
	for _, title := range []string{"Flac Song", "M4a Song"} {
		if _, err := meta.NewWriter().Apply(ctx, paths[title], []meta.TagEdit{{Key: "TITLE", Values: []string{title}}}); err != nil {
			t.Fatalf("stage %s: %v", title, err)
		}
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	onDisk := func(path string) (string, bool) {
		t.Helper()
		doc, err := waxlabel.ParseFile(ctx, path)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		return doc.Tags().First(tag.ReleaseStatus)
	}
	pids := map[string]model.PID{}
	for title, path := range paths {
		pids[title] = itemPIDByTitle(t, ctx, lib, title)
		if _, n, err := setItemTag(ctx, lib, pids[title], "releasestatus", []string{"unofficial"},
			waxbin.TagEditOptions{Lock: model.LockOff, WriteBack: true}); err != nil || n != 1 {
			t.Fatalf("%s: set with write-back = (%d, %v), want one value stored and written", title, n, err)
		}
		if v, ok := onDisk(path); !ok || v != "unofficial" {
			t.Fatalf("%s: RELEASESTATUS on disk = %q (present %v), want unofficial", title, v, ok)
		}
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	for title, pid := range pids {
		if got := itemTagValues(t, ctx, lib, pid, "RELEASESTATUS"); !slices.Equal(got, []string{"unofficial"}) {
			t.Errorf("%s: RELEASESTATUS after a forced rescan = %v, want [unofficial] read back from the file", title, got)
		}
	}

	for title, path := range paths {
		if _, n, err := setItemTag(ctx, lib, pids[title], "RELEASESTATUS", nil,
			waxbin.TagEditOptions{WriteBack: true}); err != nil || n != 0 {
			t.Fatalf("%s: clear with write-back = (%d, %v), want a clear written", title, n, err)
		}
		if v, ok := onDisk(path); ok {
			t.Errorf("%s: RELEASESTATUS still on disk as %q after a written clear", title, v)
		}
	}
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
		t.Fatalf("forced rescan: %v", err)
	}
	for title, pid := range pids {
		if got := itemTagValues(t, ctx, lib, pid, "RELEASESTATUS"); got != nil {
			t.Errorf("%s: RELEASESTATUS = %v after the cleared file was rescanned, want none", title, got)
		}
	}
}

// TestSetItemTagWriteBackRefusesAliasSpellings: WaxLabel writes an alias spelling onto the
// field it names (YEAR is the recording date, MUSICBRAINZ_ALBUMSTATUS is RELEASESTATUS),
// so a custom tag under one cannot be written back as itself. The edit is refused whole,
// a clear included, leaving the catalog and the file as they were; the same spelling set
// in the catalog alone still stands and owes the file nothing.
func TestSetItemTagWriteBackRefusesAliasSpellings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Song", Artist: "Band", AlbumArtist: "Band", Album: "Album", Track: 3, Year: 1999,
	}))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Song")

	for _, c := range []struct {
		key    string
		values []string
	}{
		{"YEAR", []string{"2020"}}, {"year", nil}, {"TRACK", []string{"9"}}, {"ALBUM_ARTIST", []string{"Other"}},
		{"TOTALTRACKS", []string{"12"}}, {"MUSICBRAINZ_ALBUMSTATUS", []string{"bootleg"}},
	} {
		_, _, err := setItemTag(ctx, lib, pid, c.key, c.values, waxbin.TagEditOptions{Lock: model.LockOn, WriteBack: true})
		if !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("SetItemTags(%s, %v) with write-back = %v, want CodeInvalid", c.key, c.values, err)
		}
	}
	if tags, err := lib.ItemTags(ctx, pid); err != nil || len(tags) != 0 {
		t.Errorf("custom tags after the refusals = %v (err %v), want none", tags, err)
	}
	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if fm.Tags.Year != 1999 || fm.Tags.TrackNo != 3 || fm.Tags.TrackTotal != 0 || fm.Tags.AlbumArtist != "Band" {
		t.Errorf("file tags = year %d, track %d/%d, album artist %q; want the refused edits to leave 1999, 3, and Band",
			fm.Tags.Year, fm.Tags.TrackNo, fm.Tags.TrackTotal, fm.Tags.AlbumArtist)
	}
	if doc, err := waxlabel.ParseFile(ctx, src); err != nil {
		t.Fatalf("parse: %v", err)
	} else if v, ok := doc.Tags().First(tag.ReleaseStatus); ok {
		t.Errorf("RELEASESTATUS on disk = %q, want the refused alias left unwritten", v)
	}

	if _, n, err := setItemTag(ctx, lib, pid, "YEAR", []string{"2020"}, waxbin.TagEditOptions{Lock: model.LockOn}); err != nil || n != 1 {
		t.Fatalf("catalog-only set of YEAR = (%d, %v), want it stored", n, err)
	}
	if got := owedOn(t, ctx, lib, pid); got != nil {
		t.Errorf("owed after a catalog-only alias spelling = %v, want none", got)
	}
}

// TestSetItemTagWriteBackRefusesAVirtualTrack: a cue rip's file holds every track cut from
// it, so a custom tag set on one of them is refused at the file and recorded as drift,
// while the catalog edit stands.
func TestSetItemTagWriteBackRefusesAVirtualTrack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "rip.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Rip", Artist: "Band", Album: "Album"}))
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Rip")
	makeBackingFileVirtual(t, ctx, db, pid)

	_, n, err := setItemTag(ctx, lib, pid, "MOOD", []string{"calm"}, waxbin.TagEditOptions{Lock: model.LockOn, WriteBack: true})
	var wb *waxbin.WriteBackError
	if !errors.As(err, &wb) || len(wb.Failures) != 1 || !strings.Contains(wb.Failures[0].Reason, "shared by multiple items") {
		t.Fatalf("set on a virtual track = (%d, %v), want the file refused as shared", n, err)
	}
	if n != 1 || !slices.Equal(itemTagValues(t, ctx, lib, pid, "MOOD"), []string{"calm"}) {
		t.Errorf("stored %d values, catalog MOOD = %v; want the catalog edit to stand", n, itemTagValues(t, ctx, lib, pid, "MOOD"))
	}
	if doc, err := waxlabel.ParseFile(ctx, src); err != nil {
		t.Fatalf("parse: %v", err)
	} else if v, ok := doc.Tags().First(tag.Key("MOOD")); ok {
		t.Errorf("MOOD on disk = %q, want the shared file left alone", v)
	}
	ds, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pid, Code: model.DiagTagWriteUnsynced})
	if err != nil || len(ds) != 1 {
		t.Errorf("drift rows = %+v (err %v), want the refusal queued for review", ds, err)
	}
}

// TestSetItemTagWriteBackWritesEveryBookPart: a book keeps one set of tags across its
// parts by convention, so a custom tag written back reaches every part, not only the
// primary whose tags the catalog reads. A key the audiobook reader folds into a book
// field (TIT3 is the subtitle) stays refused on a book, write-back or not.
func TestSetItemTagWriteBackWritesEveryBookPart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	parts := make([]string, 3)
	for i, seed := range []byte{31, 32, 33} {
		parts[i] = filepath.Join(root, fmt.Sprintf("part%d.m4b", i+1))
		writeFile(t, parts[i], testaudio.BuildMP3WithAudio(fmt.Sprintf("Chapter %d", i+1), "Tolkien", "The Hobbit", i+1, testaudio.AudioWithSeed(seed)))
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("book query: %d books (err %v), want 1", len(books), err)
	}
	pid := books[0].PID

	if _, _, err := setItemTag(ctx, lib, pid, "MOOD", []string{"tense", "dark"}, waxbin.TagEditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
		t.Fatalf("set with write-back: %v", err)
	}
	for _, p := range parts {
		doc, err := waxlabel.ParseFile(ctx, p)
		if err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		if got, _ := doc.Tags().Get(tag.Key("MOOD")); !slices.Equal(got, []string{"tense", "dark"}) {
			t.Errorf("%s: MOOD = %v, want [tense dark]", filepath.Base(p), got)
		}
	}
	if got := owedOn(t, ctx, lib, pid); got != nil {
		t.Errorf("owed after the write landed on every part = %v, want none", got)
	}
	if _, _, err := setItemTag(ctx, lib, pid, "TIT3", []string{"A Subtitle"}, waxbin.TagEditOptions{Lock: model.LockOn, WriteBack: true}); !waxerr.Is(err, waxerr.CodeInvalid) {
		t.Errorf("SetItemTags(book, TIT3) with write-back = %v, want CodeInvalid", err)
	}
}

// TestSetItemTagWriteBackRefusesAFormatsOwnSpelling: some custom keys are another field to
// one format only, TCMP (the ID3 compilation frame) on an MP3 or a spaced MusicBrainz name on
// an MP4, so the write-back refuses that file and leaves the field alone. No write-back can
// ever carry the tag there, so the file no longer owes it, and the refusal stays queued as
// drift with its reason. A key the format cannot store (one letter, which no APEv2 item name
// is) is reported as a lost write, never as one that landed.
func TestSetItemTagWriteBackRefusesAFormatsOwnSpelling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	mp3 := filepath.Join(root, "song.mp3")
	m4a := filepath.Join(root, "sample.m4a")
	wv := filepath.Join(root, "pack.wv")
	writeFile(t, mp3, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "Band", Album: "Album"}))
	writeFile(t, m4a, testaudio.Fixture(t, "sample.m4a"))
	writeFile(t, wv, testaudio.EncodeAs(t, "wavpack", "", 8000, testaudio.ReferenceSignal(8000, time.Second)))
	if _, err := meta.NewWriter().Apply(ctx, m4a, []meta.TagEdit{{Key: "TITLE", Values: []string{"Sample"}}}); err != nil {
		t.Fatalf("stage m4a: %v", err)
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	song, sample, pack := itemPIDByTitle(t, ctx, lib, "Song"), itemPIDByTitle(t, ctx, lib, "Sample"), itemPIDByTitle(t, ctx, lib, "pack")

	for _, c := range []struct {
		pid              model.PID
		key, value, path string
	}{{song, "TCMP", "1", mp3}, {sample, "MUSICBRAINZ TRACK ID", "11111111-1111-1111-1111-111111111111", m4a}} {
		_, _, err := setItemTag(ctx, lib, c.pid, c.key, []string{c.value},
			waxbin.TagEditOptions{Lock: model.LockOn, WriteBack: true})
		var wb *waxbin.WriteBackError
		if !errors.As(err, &wb) || len(wb.Failures) != 1 || wb.Failures[0].Path != c.path {
			t.Fatalf("%s write-back = %v, want the file refused", c.key, err)
		}
		if got := owedOn(t, ctx, lib, c.pid); got != nil {
			t.Errorf("%s owed = %v, want nothing owed to a file that cannot carry it", c.key, got)
		}
		ds, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: c.pid, Code: model.DiagTagWriteUnsynced})
		if err != nil || len(ds) != 1 || !strings.Contains(ds[0].Detail, c.key) {
			t.Errorf("%s drift = %+v (err %v), want the refusal and its reason", c.key, ds, err)
		}
	}
	fm, err := meta.NewReader().Read(ctx, mp3)
	if err != nil || fm.Tags.Compilation {
		t.Errorf("mp3 compilation = %v (err %v), want none written", fm.Tags.Compilation, err)
	}
	fm, err = meta.NewReader().Read(ctx, m4a)
	if err != nil || fm.Tags.MBID != "" {
		t.Errorf("m4a recording id = %q (err %v), want none written", fm.Tags.MBID, err)
	}

	_, _, err = setItemTag(ctx, lib, pack, "X", []string{"x"}, waxbin.TagEditOptions{Lock: model.LockOn, WriteBack: true})
	var wb *waxbin.WriteBackError
	if !errors.As(err, &wb) || len(wb.Failures) != 1 {
		t.Fatalf("X write-back = %v, want the dropped value reported", err)
	}
	ds, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pack, Code: model.DiagTagWriteLost})
	if err != nil || len(ds) != 1 || ds[0].TagKey != "X" {
		t.Errorf("lost rows = %+v (err %v), want X recorded as lost", ds, err)
	}
	if _, _, err := setItemTag(ctx, lib, pack, "X", nil, waxbin.TagEditOptions{Lock: model.LockOff, WriteBack: true, Force: model.ForceAll}); err != nil {
		t.Fatalf("clear X: %v", err)
	}
	if ds, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pack, Code: model.DiagTagWriteLost}); err != nil || len(ds) != 0 {
		t.Errorf("lost rows = %+v (err %v) once X is cleared, want none", ds, err)
	}
}

// TestTitleSortClearLandsBesideALossyValue: a title write-back that lands but cannot keep
// another value (a track number past what an MP4 holds) still cleared TITLESORT from the
// file, so the catalog drops it too and nothing owes it.
func TestTitleSortClearLandsBesideALossyValue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	m4a := filepath.Join(root, "sample.m4a")
	writeFile(t, m4a, testaudio.Fixture(t, "sample.m4a"))
	if _, err := meta.NewWriter().Apply(ctx, m4a, []meta.TagEdit{
		{Key: "TITLE", Values: []string{"Sample"}}, {Key: "TITLESORT", Values: []string{"Old Sort"}},
	}); err != nil {
		t.Fatalf("stage m4a: %v", err)
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	pid := itemPIDByTitle(t, ctx, lib, "Sample")

	err := lib.EditFields(ctx, pid, map[string]string{"title": "New", "track_no": "70000"},
		waxbin.EditOptions{Lock: model.LockOn, WriteBack: true})
	var wb *waxbin.WriteBackError
	if !errors.As(err, &wb) || len(wb.Failures) != 1 {
		t.Fatalf("edit = %v, want the lossy track number reported", err)
	}
	fm, err := meta.NewReader().Read(ctx, m4a)
	if err != nil || fm.Tags.Title != "New" || len(fm.Tags.Custom["TITLESORT"]) != 0 {
		t.Fatalf("file tags = %+v (err %v), want the new title and no TITLESORT", fm.Tags, err)
	}
	tags, err := lib.ItemTags(ctx, pid)
	if err != nil || slices.ContainsFunc(tags, func(it model.ItemTag) bool { return it.Key == "TITLESORT" }) {
		t.Errorf("catalog tags = %+v (err %v), want TITLESORT dropped with the file's", tags, err)
	}
	if err := lib.EditFields(ctx, pid, map[string]string{"track_no": "5"}, waxbin.EditOptions{Force: model.ForceAll, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	if ds, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: pid, Code: model.DiagTagWriteLost}); err != nil || len(ds) != 0 {
		t.Errorf("lost rows = %+v (err %v) once a number that fits is written, want none", ds, err)
	}
}

// setItemTag sets one custom tag through SetItemTags, returning its key as stored and how
// many values it holds, beside the write-back's error.
func setItemTag(ctx context.Context, lib *waxbin.Library, pid model.PID, key string, values []string, opts waxbin.TagEditOptions) (string, int, error) {
	res, err := lib.SetItemTags(ctx, pid, []model.TagEdit{{Key: key, Values: values}}, opts)
	if len(res.Tags) == 0 {
		return "", 0, err
	}
	return res.Tags[0].Key, res.Tags[0].Stored, err
}

// TestSetItemTagsRewritesEachFileOnce: several keys written back together rewrite each of
// the item's files once, every part of a book, and leave nothing owed.
func TestSetItemTagsRewritesEachFileOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	parts := make([]string, 2)
	for i, seed := range []byte{41, 42} {
		parts[i] = filepath.Join(root, fmt.Sprintf("part%d.m4b", i+1))
		writeFile(t, parts[i], testaudio.BuildMP3WithAudio(fmt.Sprintf("Chapter %d", i+1), "Tolkien", "The Hobbit", i+1, testaudio.AudioWithSeed(seed)))
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	books, err := lib.Query(ctx, query.New(query.EntityItems).Where("kind", query.OpIs, "book").Build(), "")
	if err != nil || len(books) != 1 {
		t.Fatalf("book query: %d books (err %v), want 1", len(books), err)
	}
	pid := books[0].PID

	res, err := lib.SetItemTags(ctx, pid, []model.TagEdit{
		{Key: "mood", Values: []string{"tense"}}, {Key: "STYLE", Values: []string{"epic"}}, {Key: "Occasion", Values: []string{"night"}},
	}, waxbin.TagEditOptions{Lock: model.LockOn, WriteBack: true})
	if err != nil {
		t.Fatalf("set tags with write-back: %v", err)
	}
	want := []model.StoredTag{{Key: "MOOD", Stored: 1}, {Key: "STYLE", Stored: 1}, {Key: "OCCASION", Stored: 1}}
	if !slices.Equal(res.Tags, want) || res.Written != len(parts) {
		t.Errorf("result = %+v, want %+v and one rewrite per part (%d)", res, want, len(parts))
	}
	for _, p := range parts {
		doc, err := waxlabel.ParseFile(ctx, p)
		if err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		for _, k := range []string{"MOOD", "STYLE", "OCCASION"} {
			if got, _ := doc.Tags().Get(tag.Key(k)); len(got) != 1 {
				t.Errorf("%s: %s = %v, want one value", filepath.Base(p), k, got)
			}
		}
	}
	if got := owedOn(t, ctx, lib, pid); got != nil {
		t.Errorf("owed after the batch landed = %v, want none", got)
	}
}

// TestARefusedKeySettlesAloneInABatch: a key the file's format writes as a field of its own
// is refused and settled alone, its drift row naming it, while the batch's other keys are
// written and paid.
func TestARefusedKeySettlesAloneInABatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	mp3 := filepath.Join(root, "song.mp3")
	writeFile(t, mp3, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "Band", Album: "Album"}))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	song := itemPIDByTitle(t, ctx, lib, "Song")

	res, err := lib.SetItemTags(ctx, song, []model.TagEdit{
		{Key: "MOOD", Values: []string{"calm"}}, {Key: "TCMP", Values: []string{"1"}}, {Key: "STYLE", Values: []string{"lofi"}},
	}, waxbin.TagEditOptions{Lock: model.LockOn, WriteBack: true})
	var wb *waxbin.WriteBackError
	if !errors.As(err, &wb) || len(wb.Failures) != 1 || wb.Failures[0].Key != "TCMP" || wb.Failures[0].Path != mp3 {
		t.Fatalf("write-back = %v, want TCMP alone refused at the file", err)
	}
	if res.Written != 1 || len(res.Tags) != 3 {
		t.Errorf("result = %+v, want the three keys stored and the two the file takes in one rewrite", res)
	}
	fm, err := meta.NewReader().Read(ctx, mp3)
	if err != nil || fm.Tags.Compilation || !slices.Equal(fm.Tags.Custom["MOOD"], []string{"calm"}) ||
		!slices.Equal(fm.Tags.Custom["STYLE"], []string{"lofi"}) {
		t.Errorf("on disk: compilation %v, custom %v (err %v), want MOOD and STYLE alone", fm.Tags.Compilation, fm.Tags.Custom, err)
	}
	if got := owedOn(t, ctx, lib, song); got != nil {
		t.Errorf("owed = %v, want none: two keys landed and the file can never carry TCMP", got)
	}
	ds, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: song, Code: model.DiagTagWriteUnsynced})
	if err != nil || len(ds) != 1 || ds[0].TagKey != "TCMP" {
		t.Errorf("drift = %+v (err %v), want one row naming TCMP", ds, err)
	}
}

// TestSetItemTagsClearsAndSetsTogether: one batch clears a key the file carries and sets
// another, in one rewrite.
func TestSetItemTagsClearsAndSetsTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	mp3 := filepath.Join(root, "song.mp3")
	writeFile(t, mp3, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "Band", Album: "Album"}))
	if _, err := meta.NewWriter().ApplyCustomTags(ctx, mp3, []meta.TagEdit{{Key: "MOOD", Values: []string{"calm"}}}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	song := itemPIDByTitle(t, ctx, lib, "Song")

	res, err := lib.SetItemTags(ctx, song, []model.TagEdit{{Key: "MOOD"}, {Key: "STYLE", Values: []string{"lofi"}}},
		waxbin.TagEditOptions{WriteBack: true})
	if err != nil || res.Written != 1 {
		t.Fatalf("clear and set = %+v (err %v), want one rewrite", res, err)
	}
	fm, err := meta.NewReader().Read(ctx, mp3)
	if err != nil || fm.Tags.Custom["MOOD"] != nil || !slices.Equal(fm.Tags.Custom["STYLE"], []string{"lofi"}) {
		t.Errorf("custom on disk = %v (err %v), want MOOD gone and STYLE set", fm.Tags.Custom, err)
	}
	if got := itemTagValues(t, ctx, lib, song, "MOOD"); got != nil {
		t.Errorf("MOOD in the catalog = %v, want cleared", got)
	}
}

// TestWriteBackErrorCountsFiles: a file that refused two keys is one file in the error's
// words, named once.
func TestWriteBackErrorCountsFiles(t *testing.T) {
	t.Parallel()
	err := &waxbin.WriteBackError{Failures: []waxbin.WriteBackFailure{
		{Path: "/m/a.mp3", Key: "TCMP", Reason: "x"}, {Path: "/m/a.mp3", Key: "X", Reason: "y"}, {Path: "/m/b.mp3", Reason: "z"},
	}}
	if got, want := err.Error(), "catalog updated, but on-disk tag write-back failed for 2 file(s): /m/a.mp3, /m/b.mp3"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// TestALostKeyIsNamedInItsFailure: a key the file's format cannot store (one letter, which
// no APEv2 item name is, on a WavPack file) is reported as a failure naming it, while the
// batch's other key goes in.
func TestALostKeyIsNamedInItsFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	wv := filepath.Join(root, "pack.wv")
	writeFile(t, wv, testaudio.EncodeAs(t, "wavpack", "", 8000, testaudio.ReferenceSignal(8000, time.Second)))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	pack := itemPIDByTitle(t, ctx, lib, "pack")

	_, err := lib.SetItemTags(ctx, pack, []model.TagEdit{
		{Key: "MOOD", Values: []string{"calm"}}, {Key: "X", Values: []string{"Other"}},
	}, waxbin.TagEditOptions{WriteBack: true})
	var wb *waxbin.WriteBackError
	if !errors.As(err, &wb) || len(wb.Failures) != 1 || wb.Failures[0].Key != "X" || !wb.Failures[0].Lost || wb.Failures[0].Path != wv {
		t.Fatalf("write-back = %#v, want one failure naming X as a lost value", err)
	}
	fm, err := meta.NewReader().Read(ctx, wv)
	if err != nil || !slices.Equal(fm.Tags.Custom["MOOD"], []string{"calm"}) {
		t.Errorf("MOOD on disk = %v (err %v), want it written", fm.Tags.Custom["MOOD"], err)
	}
}

// clearGroupID clears a release group's id, with write-back or without, over the lock an
// earlier clear set.
func clearGroupID(t *testing.T, ctx context.Context, lib *waxbin.Library, group model.PID, writeBack bool) (*model.EntityEditReport, error) {
	t.Helper()
	return lib.EditEntity(ctx, model.MergeReleaseGroup, group, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: writeBack, Lock: model.LockOn, Force: model.ForceAll})
}

// TestAMovedEditionsStripIsPaidThroughItsNewGroup: a catalog-only group clear that settles
// a differently-titled edition under a group of its own leaves that edition's files owing
// the strip. The group they sit under now holds no id, so clearing it with write-back pays
// them, and the old group's own repeat pays the rest.
func TestAMovedEditionsStripIsPaidThroughItsNewGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const rgMBID = "5b5b5b5b-5b5b-5b5b-5b5b-5b5b5b5b5b5b"
	mbTags := []testaudio.TXXXFrame{{Desc: "MusicBrainz Release Group Id", Value: rgMBID}}
	plain := filepath.Join(root, "01 One", "01.mp3")
	edition := filepath.Join(root, "02 Two", "01.mp3")
	writeFile(t, plain, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "One", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: mbTags,
	}))
	writeFile(t, edition, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Two", Track: 1,
		Audio: testaudio.AudioWithSeed(2), TXXX: mbTags,
	}))
	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	group := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM release_group WHERE match_key = ?", "mbid:"+rgMBID))
	rep, err := clearGroupID(t, ctx, lib, group, false)
	if err != nil {
		t.Fatalf("catalog-only clear: %v", err)
	}
	if len(rep.MovedAlbums) != 1 {
		t.Fatalf("report = %+v, want the edition moved", rep)
	}
	two := itemPIDByTitle(t, ctx, lib, "Two")
	v, err := lib.Get(ctx, two)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if v.ReleaseGroupPID == group {
		t.Fatalf("the edition still sits under %s", group)
	}
	if _, err := clearGroupID(t, ctx, lib, v.ReleaseGroupPID, true); err != nil {
		t.Fatalf("clear the new group with write-back: %v", err)
	}
	if _, g := fileIDs(t, edition); g != "" {
		t.Errorf("the edition's file still names group %q, want it stripped", g)
	}
	if _, g := fileIDs(t, plain); g != rgMBID {
		t.Errorf("the other edition's file names group %q, want it left for its own group", g)
	}
	if _, err := clearGroupID(t, ctx, lib, group, true); err != nil {
		t.Fatalf("clear the old group again with write-back: %v", err)
	}
	if _, g := fileIDs(t, plain); g != "" {
		t.Errorf("the other edition's file still names group %q, want it stripped", g)
	}
	for _, title := range []string{"One", "Two"} {
		if got := owedOn(t, ctx, lib, itemPIDByTitle(t, ctx, lib, title)); len(got) != 0 {
			t.Errorf("owed on %s = %v, want none", title, got)
		}
	}
}

// TestALaterStripLeavesAMergedMembersOwnID: a group's catalog-only clear owes its strip to
// a member an album merge brought in from another group, and the strip paid later takes
// only the cleared id, so that member keeps the id of its own group.
func TestALaterStripLeavesAMergedMembersOwnID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const cleared, other = "5c5c5c5c-5c5c-5c5c-5c5c-5c5c5c5c5c5c", "5d5d5d5d-5d5d-5d5d-5d5d-5d5d5d5d5d5d"
	own, merged := filepath.Join(root, "a", "01.mp3"), filepath.Join(root, "c", "01.mp3")
	for i, f := range []struct{ path, group string }{{own, cleared}, {merged, other}} {
		writeFile(t, f.path, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "One", Track: 1,
			Audio: testaudio.AudioWithSeed(byte(i + 1)), TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Release Group Id", Value: f.group}},
		}))
	}
	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	albumUnder := func(group string) model.PID {
		return model.PID(catalogScalar[string](t, ctx, db, `SELECT al.pid FROM album al
			JOIN release_group rg ON rg.id = al.release_group_id WHERE rg.match_key = ?`, "mbid:"+group))
	}
	if _, err := lib.Merge(ctx, model.MergeAlbum, albumUnder(cleared), albumUnder(other)); err != nil {
		t.Fatalf("merge the other group's album in: %v", err)
	}
	group := model.PID(catalogScalar[string](t, ctx, db,
		"SELECT pid FROM release_group WHERE match_key = ?", "mbid:"+cleared))
	if _, err := clearGroupID(t, ctx, lib, group, false); err != nil {
		t.Fatalf("catalog-only clear: %v", err)
	}
	if _, err := clearGroupID(t, ctx, lib, group, true); err != nil {
		t.Fatalf("clear again with write-back: %v", err)
	}
	for path, want := range map[string]string{own: "", merged: other} {
		if _, g := fileIDs(t, path); g != want {
			t.Errorf("%s names group %q, want %q", filepath.Base(filepath.Dir(path)), g, want)
		}
	}
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 2 {
		t.Fatalf("items = %d (err %v), want both members", len(items), err)
	}
	for _, it := range items {
		if got := owedOn(t, ctx, lib, it.PID); len(got) != 0 {
			t.Errorf("item %s owes %v, want none", it.PID, got)
		}
	}
}

// TestARetryOnTheSurvivorStripsOnlyTheMovers: a catalog-only clear that merged the album
// into its heuristic twin is paid by clearing the twin, which holds no id, with
// write-back: the members the clear moved in lose the id, and the twin's own file, which
// owes nothing, is not rewritten.
func TestARetryOnTheSurvivorStripsOnlyTheMovers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const release = "5e5e5e5e-5e5e-5e5e-5e5e-5e5e5e5e5e5e"
	tagged, untagged := filepath.Join(root, "01.mp3"), filepath.Join(root, "02.mp3")
	writeFile(t, tagged, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Twin", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: release}},
	}))
	writeFile(t, untagged, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Twin", Track: 2,
		Audio: testaudio.AudioWithSeed(2),
	}))
	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	identified := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album WHERE match_key = ?", "mbid:"+release))
	rep, err := lib.EditEntity(ctx, model.MergeAlbum, identified, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{Lock: model.LockOn})
	if err != nil {
		t.Fatalf("catalog-only clear: %v", err)
	}
	if rep.MergedInto == "" {
		t.Fatalf("report = %+v, want the album merged into its twin", rep)
	}
	before, err := os.ReadFile(untagged)
	if err != nil {
		t.Fatalf("read the twin's file: %v", err)
	}
	// The merge carried the clear's lock onto the survivor, so the repeat forces it.
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, rep.MergedInto, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn, Force: model.ForceAll}); err != nil {
		t.Fatalf("clear the survivor with write-back: %v", err)
	}
	if a, _ := fileIDs(t, tagged); a != "" {
		t.Errorf("the moved member's file still names %q, want it stripped", a)
	}
	after, err := os.ReadFile(untagged)
	if err != nil {
		t.Fatalf("read the twin's file: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the twin's own file was rewritten, want it left alone")
	}
	for _, title := range []string{"One", "Two"} {
		if got := owedOn(t, ctx, lib, itemPIDByTitle(t, ctx, lib, title)); len(got) != 0 {
			t.Errorf("owed on %s = %v, want none", title, got)
		}
	}
}

// TestAStripLandingUnderAHandSetIDLeavesItOwed: a clear that merges the album into a twin
// whose id a person set owes the moved files that id. The write-back strips the cleared id
// from them, and the set id stays owed until it is written.
func TestAStripLandingUnderAHandSetIDLeavesItOwed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	const wrong, right = "5f5f5f5f-5f5f-5f5f-5f5f-5f5f5f5f5f5f", "60606060-6060-6060-6060-606060606060"
	tagged := filepath.Join(root, "01.mp3")
	writeFile(t, tagged, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "One", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Twin", Track: 1,
		Audio: testaudio.AudioWithSeed(1), TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Id", Value: wrong}},
	}))
	writeFile(t, filepath.Join(root, "02.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Two", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Twin", Track: 2,
		Audio: testaudio.AudioWithSeed(2),
	}))
	lib := openManaged(t, ctx, db, root)
	if _, err := lib.Scan(ctx, waxbin.ScanRequest{}); err != nil {
		t.Fatalf("scan: %v", err)
	}
	identified := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album WHERE match_key = ?", "mbid:"+wrong))
	twin := model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM album WHERE match_key <> ?", "mbid:"+wrong))
	if _, err := lib.EditEntity(ctx, model.MergeAlbum, twin, map[string]string{"mbid": right},
		waxbin.EntityEditOptions{Lock: model.LockOn}); err != nil {
		t.Fatalf("set the twin's id: %v", err)
	}
	rep, err := lib.EditEntity(ctx, model.MergeAlbum, identified, map[string]string{"mbid": ""},
		waxbin.EntityEditOptions{WriteBack: true, Lock: model.LockOn})
	if err != nil {
		t.Fatalf("clear with write-back: %v", err)
	}
	if rep.MergedInto != twin {
		t.Fatalf("report merged into %q, want the twin %q", rep.MergedInto, twin)
	}
	if a, _ := fileIDs(t, tagged); a != "" {
		t.Errorf("the moved file names %q, want the cleared id stripped", a)
	}
	one := itemPIDByTitle(t, ctx, lib, "One")
	if got := owedOn(t, ctx, lib, one); !slices.Equal(got, []string{"album.mbid"}) {
		t.Errorf("owed on the moved member = %v, want the twin's id", got)
	}
	diags, err := lib.FileDiagnostics(ctx, model.DiagnosticFilter{ItemPID: one, Code: model.DiagTagWriteOwed})
	if err != nil || len(diags) != 1 || strings.Contains(diags[0].Detail, "gave up") {
		t.Errorf("owed rows = %+v (err %v), want the set's own sentence", diags, err)
	}
}

// TestARecreditWriteBackStripsTheFilesArtistIDs: an edit with write-back that credits a
// file's artist to other people takes off the artist ids the file lists beside the names it
// writes, since the file pairs them with its names by position, and a rescan reading it
// again lands no id on whoever the credit names now. That holds for a catalog-only edit paid
// later by the same edit with write-back, when the catalog already names the new people. A
// respelling names the same people and keeps them. Credited back to the artist, the file lists
// the ids again and the artist holds one.
func TestARecreditWriteBackStripsTheFilesArtistIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const alphaID = "f1f1f1f1-f1f1-f1f1-f1f1-f1f1f1f1f1f1"
	for _, c := range []struct {
		name, to string
		credit   bool // a credit edit, on a file that names no album artist
		later    bool // a catalog-only edit first, paid by the same edit with write-back
		kept     bool
	}{
		{"an edit naming other people", "Gamma", false, false, false},
		{"a credit edit naming other people", "Gamma", true, false, false},
		{"a catalog-only edit paid later", "Gamma", false, true, false},
		{"a respelling", "ALPHA", false, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			db := filepath.Join(t.TempDir(), "catalog.db")
			src := filepath.Join(root, "song.mp3")
			spec := testaudio.MP3Spec{Title: "Song", Artist: "Alpha", AlbumArtist: "Alpha", Album: "One", Track: 1,
				TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Artist Id", Value: alphaID}, {Desc: "MusicBrainz Album Artist Id", Value: alphaID}}}
			if c.credit {
				spec.AlbumArtist, spec.TXXX = "", spec.TXXX[:1]
			}
			writeFile(t, src, testaudio.BuildMP3FromSpec(spec))
			lib := openManaged(t, ctx, db, root)
			scanLib(t, ctx, lib)
			pid := itemPIDByTitle(t, ctx, lib, "Song")
			edit := map[string]string{"artist": c.to, "album_artist": c.to}
			if c.later {
				if err := lib.EditFields(ctx, pid, edit, waxbin.EditOptions{Lock: model.LockOn}); err != nil {
					t.Fatalf("catalog-only edit: %v", err)
				}
			}
			if c.credit {
				if _, _, err := lib.SetCredits(ctx, pid, model.RoleArtist, []string{c.to},
					waxbin.CreditEditOptions{Lock: model.LockOn, WriteBack: true}); err != nil {
					t.Fatalf("credit edit with write-back: %v", err)
				}
			} else if err := lib.EditFields(ctx, pid, edit,
				waxbin.EditOptions{Lock: model.LockOn, Force: model.ForceOf(c.later), WriteBack: true}); err != nil {
				t.Fatalf("edit with write-back: %v", err)
			}
			fm, err := meta.NewReader().Read(ctx, src)
			if err != nil {
				t.Fatalf("read tags: %v", err)
			}
			ids := append(slices.Clone(fm.Tags.MBArtistIDs), fm.Tags.MBAlbumArtistIDs...)
			if c.kept != (len(ids) > 0) {
				t.Errorf("artist ids on disk = %q, want kept %v", ids, c.kept)
			}
			// The write-back's own re-read moves the file's state, so only a re-resolving scan
			// reads its ids again.
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
				t.Fatalf("re-resolving rescan: %v", err)
			}
			want := ""
			if c.kept {
				want = alphaID
			}
			artistID := func() string {
				return catalogScalar[string](t, ctx, db, `SELECT COALESCE(a.mbid, '') FROM track t
				JOIN artist a ON a.id = t.artist_id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.pid = ?`, string(pid))
			}
			if got := artistID(); got != want {
				t.Errorf("artist id after the rescan = %q, want %q", got, want)
			}
			back := map[string]string{"artist": "Alpha"}
			if !c.credit {
				back["album_artist"] = "Alpha"
			}
			if err := lib.EditFields(ctx, pid, back, waxbin.EditOptions{Lock: model.LockOn, Force: model.ForceAll, WriteBack: true}); err != nil {
				t.Fatalf("credit it back: %v", err)
			}
			if fm, err = meta.NewReader().Read(ctx, src); err != nil {
				t.Fatalf("read tags: %v", err)
			}
			ids, all := append(slices.Clone(fm.Tags.MBArtistIDs), fm.Tags.MBAlbumArtistIDs...), slices.Repeat([]string{alphaID}, len(back))
			if !slices.Equal(ids, all) || artistID() != alphaID {
				t.Errorf("credited back: ids on disk %q and the artist's %q, want %q in each", ids, artistID(), alphaID)
			}
		})
	}
}

// TestAnEditToAMergedArtistsOtherNameKeepsTheFilesIDs: "The Alpha" was merged into "Alpha", and
// a song whose file says the first is edited to say the second, with write-back. They are one
// artist, so the ids the file lists beside the credit stay.
func TestAnEditToAMergedArtistsOtherNameKeepsTheFilesIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const alphaID = "f1f1f1f1-f1f1-f1f1-f1f1-f1f1f1f1f1f1"
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "catalog.db")
	src := filepath.Join(root, "song.mp3")
	writeFile(t, src, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "The Alpha", AlbumArtist: "The Alpha", Album: "One", Track: 1,
		TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Artist Id", Value: alphaID}, {Desc: "MusicBrainz Album Artist Id", Value: alphaID}}}))
	writeFile(t, filepath.Join(root, "other.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Other", Artist: "Alpha", AlbumArtist: "Alpha", Album: "Two", Track: 1,
		Audio: testaudio.AudioWithSeed(2)}))
	lib := openManaged(t, ctx, db, root)
	scanLib(t, ctx, lib)
	artist := func(name string) model.PID {
		return model.PID(catalogScalar[string](t, ctx, db, "SELECT pid FROM artist WHERE name = ?", name))
	}
	if _, err := lib.Merge(ctx, model.MergeArtist, artist("Alpha"), artist("The Alpha")); err != nil {
		t.Fatal(err)
	}
	if err := lib.EditFields(ctx, itemPIDByTitle(t, ctx, lib, "Song"), map[string]string{"artist": "Alpha", "album_artist": "Alpha"},
		waxbin.EditOptions{Lock: model.LockUnchanged, WriteBack: true}); err != nil {
		t.Fatal(err)
	}
	fm, err := meta.NewReader().Read(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if fm.Tags.Artist != "Alpha" || fm.Tags.AlbumArtist != "Alpha" {
		t.Errorf("the file says %q and %q, want Alpha", fm.Tags.Artist, fm.Tags.AlbumArtist)
	}
	if got := append(slices.Clone(fm.Tags.MBArtistIDs), fm.Tags.MBAlbumArtistIDs...); !slices.Equal(got, []string{alphaID, alphaID}) {
		t.Errorf("artist ids on disk = %q, want both kept", got)
	}
}
