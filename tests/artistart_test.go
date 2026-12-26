package tests

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/scan"
)

// albumArtistFront is the front of the first artist of the item titled title, by its hash and
// where it came from.
func albumArtistFront(t *testing.T, lib *waxbin.Library, title string) *model.ArtRoleInfo {
	t.Helper()
	ctx := context.Background()
	items, err := lib.Query(ctx, query.New(query.EntityItems).Where("title", query.OpIs, title).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items titled %q = %d (err %v), want 1", title, len(items), err)
	}
	roles, err := lib.ArtRoles(ctx, model.EntityRef{Type: model.ArtArtist, PID: items[0].AlbumArtistPID})
	if err != nil {
		t.Fatalf("art roles: %v", err)
	}
	for _, r := range roles {
		if r.Role == model.ArtRoleFront {
			return &r
		}
	}
	return nil
}

// TestAScanCountsArtistsPicturesOverItsLibraries: a scan of two libraries totals the pictures
// it took from artists' folders, its job row says so, and a scan that takes none is idle.
func TestAScanCountsArtistsPicturesOverItsLibraries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	roots := []config.Root{{Path: t.TempDir(), Mode: model.ModeInPlace}, {Path: t.TempDir(), Mode: model.ModeInPlace}}
	for i, name := range []string{"Queen", "Muse"} {
		dir := filepath.Join(roots[i].Path, name)
		writeFile(t, filepath.Join(dir, "Album", "1.mp3"), testaudio.BuildMP3WithAudio(name+" Song", name, "Album", 1, testaudio.AudioWithSeed(byte(i+1))))
		writeFile(t, filepath.Join(dir, "folder.png"), folderCover(t, 8+i))
	}
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"), Roots: roots})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	res, err := lib.Scan(ctx, waxbin.ScanRequest{})
	if err != nil || res.Total.ArtistArt != 2 {
		t.Fatalf("scan took %d artist pictures (err %v), want 2", res.Total.ArtistArt, err)
	}
	for _, name := range []string{"Queen", "Muse"} {
		if f := albumArtistFront(t, lib, name+" Song"); f == nil || f.Source != model.SourceSidecar {
			t.Errorf("%s's front = %+v, want the folder's", name, f)
		}
	}
	again, err := lib.Scan(ctx, waxbin.ScanRequest{})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := lib.Jobs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		switch j.PID {
		case res.JobPID:
			var out scan.Result
			if err := json.Unmarshal([]byte(j.Result), &out); err != nil || out.ArtistArt != 2 {
				t.Errorf("the first scan's row says %s (err %v), want 2 artist pictures", j.Result, err)
			}
		case again.JobPID:
			if j.Result != "" {
				t.Errorf("the second scan's row says %s, want nothing", j.Result)
			}
		}
	}
}

// TestAnImportTakesTheArtistsFoldersPicture: files imported into an artist's folder, from a
// folder or handed over by a host, give the artist the picture that is there.
func TestAnImportTakesTheArtistsFoldersPicture(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"acquired", "from a folder"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			root, stage := t.TempDir(), t.TempDir()
			lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
			bring := func(title, album string, seed byte) {
				t.Helper()
				src := filepath.Join(stage, album, title+".mp3")
				writeFile(t, src, testaudio.BuildMP3WithAudio(title, "Queen", album, 1, testaudio.AudioWithSeed(seed)))
				var plan *inbox.Plan
				if how == "acquired" {
					got, err := lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: src}, model.KindTrack, waxbin.AcquiredMeta{SourceType: model.SourceManual})
					if err != nil {
						t.Fatalf("plan: %v", err)
					}
					plan = got.Plan
				} else {
					var err error
					if plan, err = lib.PlanImport(ctx, waxbin.ImportRequest{Source: filepath.Dir(src)}); err != nil {
						t.Fatalf("plan: %v", err)
					}
				}
				if rep, err := lib.ApplyImport(ctx, plan); err != nil || rep.Imported != 1 {
					t.Fatalf("import: %+v (err %v)", rep, err)
				}
			}
			bring("First", "Jazz", 1)
			if f := albumArtistFront(t, lib, "First"); f != nil {
				t.Fatalf("a front from nowhere: %+v", f)
			}
			writeFile(t, filepath.Join(root, "Queen", "folder.png"), folderCover(t, 8))
			bring("Second", "The Game", 2)
			if f := albumArtistFront(t, lib, "Second"); f == nil || f.Source != model.SourceSidecar || f.Width != 8 {
				t.Errorf("the artist's front after the import = %+v, want the folder's", f)
			}
		})
	}
}

// TestAnOrganizedArtistKeepsTheirPicture: renaming an artist and organizing the library moves
// the albums out of the folder that gave the artist a picture, which stays the artist's
// until the folder the music is in has one.
func TestAnOrganizedArtistKeepsTheirPicture(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Queen", "Jazz", "1.mp3"), testaudio.BuildMP3WithAudio("Song", "Queen", "Jazz", 1, testaudio.AudioWithSeed(1)))
	writeFile(t, filepath.Join(root, "Queen", "folder.png"), folderCover(t, 8))
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	took := func(step string, n, width int) {
		t.Helper()
		res, err := lib.Scan(ctx, waxbin.ScanRequest{})
		if err != nil || res.Total.ArtistArt != n {
			t.Fatalf("%s: a scan moved %d artist pictures (err %v), want %d", step, res.Total.ArtistArt, err, n)
		}
		if f := albumArtistFront(t, lib, "Song"); f == nil || f.Width != width {
			t.Fatalf("%s: the artist's front = %+v, want the one %d wide", step, f, width)
		}
	}
	took("first", 1, 8)
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %d (err %v)", len(items), err)
	}
	if _, err := lib.RenameEntity(ctx, model.MergeArtist, items[0].AlbumArtistPID, map[string]string{"name": "Smile"}, waxbin.RenameOptions{WriteBack: true}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	took("renamed", 0, 8)
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if rep, err := lib.ApplyOrganize(ctx, plan); err != nil || rep.Moved != 1 {
		t.Fatalf("organize: %+v (err %v)", rep, err)
	}
	took("organized", 0, 8)
	writeFile(t, filepath.Join(root, "Smile", "folder.png"), folderCover(t, 9))
	took("a picture beside the music", 1, 9)
	took("both folders with one", 0, 9)
}
