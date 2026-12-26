package tests

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// stagedAlbum is a library whose album of three songs was scanned in a folder of its own,
// "in", before anything moved it.
type stagedAlbum struct {
	lib   *waxbin.Library
	db    string
	root  string
	album string
}

func newStagedAlbum(t *testing.T, ctx context.Context, profile string) *stagedAlbum {
	t.Helper()
	a := &stagedAlbum{db: filepath.Join(t.TempDir(), "catalog.db"), root: filepath.Join(t.TempDir(), "music")}
	for i, title := range []string{"One", "Two", "Three"} {
		a.song(t, ctx, "in", title, i+1)
	}
	lib, err := openSeeded(t, ctx, waxbin.Options{
		DBPath:   a.db,
		Roots:    []config.Root{{Path: a.root, Mode: model.ModeManaged, Profile: profile}},
		Profiles: []config.ProfileDef{{Name: "by-artist", Music: "{artist}/{album}/{title}.{ext}"}},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	a.lib = lib
	scanLib(t, ctx, a.lib)
	a.album = string(albumPIDByTitle(t, ctx, a.db, "Joint"))
	return a
}

// song writes a song of the album into a folder of the library, or of any other for an
// absolute one.
func (a *stagedAlbum) song(t *testing.T, ctx context.Context, folder, title string, n int) string {
	t.Helper()
	if !filepath.IsAbs(folder) {
		folder = filepath.Join(a.root, folder)
	}
	p := filepath.Join(folder, title+".mp3")
	writeCreditedSong(t, ctx, p, title, "Joint", byte(n), []string{"Alpha"}, nil)
	return p
}

func (a *stagedAlbum) organize(t *testing.T, ctx context.Context) {
	t.Helper()
	plan, err := a.lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if rep, err := a.lib.ApplyOrganize(ctx, plan); err != nil || rep.Errored > 0 || rep.Moved == 0 {
		t.Fatalf("organize = %+v (err %v), want the songs moved", rep, err)
	}
}

// path is where the catalog says a song's file is.
func (a *stagedAlbum) path(t *testing.T, ctx context.Context, title string) string {
	t.Helper()
	return catalogScalar[string](t, ctx, a.db, `SELECT f.display_path FROM file f JOIN item_file i ON i.file_id = f.id
		JOIN playable_item pi ON pi.id = i.item_id WHERE pi.title = ?`, title)
}

// retag has another program change a song's comment, and the next scan read it again.
func (a *stagedAlbum) retag(t *testing.T, ctx context.Context, title string) {
	t.Helper()
	tagFile(t, ctx, a.path(t, ctx, title), [][]string{{"COMMENT", "retagged elsewhere"}})
	scanLib(t, ctx, a.lib)
}

// want checks that the library holds the one album it began with, of n songs.
func (a *stagedAlbum) want(t *testing.T, ctx context.Context, n int) {
	t.Helper()
	got := catalogScalar[string](t, ctx, a.db, `SELECT COALESCE(GROUP_CONCAT(pid || ' ' || n, ', '), '') FROM
		(SELECT al.pid, COUNT(*) AS n FROM track t JOIN album al ON al.id = t.album_id GROUP BY al.id ORDER BY n DESC)`)
	if want := a.album + " " + string(rune('0'+n)); got != want {
		t.Errorf("albums and their songs = %q, want %q", got, want)
	}
	if rep, err := a.lib.VerifyDerived(ctx); err != nil || !rep.Consistent() {
		t.Errorf("verify = %+v (err %v), want consistent", rep, err)
	}
}

// TestAnAlbumFollowsItsFiles: an album is a release's songs in one folder. Whatever moves
// them through the catalog, a song read again where they went, or one added there, finds the
// album they are on, which keeps its pid.
func TestAnAlbumFollowsItsFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range map[string]struct {
		songs int
		do    func(t *testing.T, a *stagedAlbum)
	}{
		"organized, then one song retagged": {3, func(t *testing.T, a *stagedAlbum) {
			a.organize(t, ctx)
			a.retag(t, ctx, "One")
		}},
		"organized, then a song added": {4, func(t *testing.T, a *stagedAlbum) {
			a.organize(t, ctx)
			a.song(t, ctx, filepath.Dir(a.path(t, ctx, "One")), "Four", 4)
			scanLib(t, ctx, a.lib)
		}},
		"organized, then a song imported": {4, func(t *testing.T, a *stagedAlbum) {
			a.organize(t, ctx)
			res, err := a.lib.ImportAcquired(ctx, waxbin.AcquiredFile{Path: a.song(t, ctx, t.TempDir(), "Four", 4)}, model.KindTrack, waxbin.AcquiredMeta{})
			if err != nil {
				t.Fatalf("import: %v", err)
			}
			if rep, err := a.lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 1 {
				t.Fatalf("apply import = %+v (err %v)", rep, err)
			}
		}},
		"organized, then more songs organized after them": {5, func(t *testing.T, a *stagedAlbum) {
			a.organize(t, ctx)
			a.retag(t, ctx, "One")
			a.song(t, ctx, "in", "Four", 4)
			a.song(t, ctx, "in", "Five", 5)
			scanLib(t, ctx, a.lib)
			a.organize(t, ctx)
		}},
		"organized in beside a song added there first": {4, func(t *testing.T, a *stagedAlbum) {
			a.song(t, ctx, filepath.Join("Alpha", "Joint"), "Four", 4)
			scanLib(t, ctx, a.lib)
			a.organize(t, ctx)
		}},
		"organized without a song gone from disk, then one song retagged": {3, func(t *testing.T, a *stagedAlbum) {
			if err := os.Remove(a.path(t, ctx, "Three")); err != nil {
				t.Fatal(err)
			}
			scanLib(t, ctx, a.lib)
			a.organize(t, ctx)
			a.retag(t, ctx, "One")
		}},
		"organized into two folders, then a song of each retagged and one added": {5, func(t *testing.T, a *stagedAlbum) {
			// A layout by the songs' own artists gives one with a guest a folder of its own.
			writeCreditedSong(t, ctx, filepath.Join(a.root, "in", "Four.mp3"), "Four", "Joint", 4, []string{"Alpha", "Beta"}, nil)
			scanLib(t, ctx, a.lib)
			a.want(t, ctx, 4)
			a.organize(t, ctx)
			if filepath.Dir(a.path(t, ctx, "Four")) == filepath.Dir(a.path(t, ctx, "One")) {
				t.Fatal("the four songs went to one folder; the test's premise is gone")
			}
			a.retag(t, ctx, "One")
			a.retag(t, ctx, "Four")
			a.song(t, ctx, filepath.Dir(a.path(t, ctx, "One")), "Five", 5)
			scanLib(t, ctx, a.lib)
		}},
		"organized into two folders, then renamed and a song of each retagged": {4, func(t *testing.T, a *stagedAlbum) {
			writeCreditedSong(t, ctx, filepath.Join(a.root, "in", "Four.mp3"), "Four", "Joint", 4, []string{"Alpha", "Beta"}, nil)
			scanLib(t, ctx, a.lib)
			a.organize(t, ctx)
			if _, err := a.lib.RenameEntity(ctx, model.MergeAlbum, model.PID(a.album), map[string]string{"album": "Uno"}, waxbin.RenameOptions{WriteBack: true}); err != nil {
				t.Fatalf("rename: %v", err)
			}
			a.retag(t, ctx, "One")
			a.retag(t, ctx, "Four")
		}},
		"organized but for a song whose place is taken, then one song retagged": {3, func(t *testing.T, a *stagedAlbum) {
			writeFile(t, filepath.Join(a.root, "Alpha", "Joint", "03 - Three.mp3"), []byte("not a song"))
			a.organize(t, ctx)
			if got := filepath.Dir(a.path(t, ctx, "Three")); got != filepath.Join(a.root, "in") {
				t.Fatalf("Three went to %s; the test's premise is gone", got)
			}
			a.retag(t, ctx, "One")
		}},
		"organized and put back, then one song retagged": {3, func(t *testing.T, a *stagedAlbum) {
			a.organize(t, ctx)
			a.retag(t, ctx, "One")
			job := catalogScalar[string](t, ctx, a.db, "SELECT job_pid FROM organize_journal ORDER BY id DESC LIMIT 1")
			if _, err := a.lib.UndoOrganize(ctx, model.PID(job)); err != nil {
				t.Fatalf("undo: %v", err)
			}
			a.retag(t, ctx, "Two")
		}},
		"moved with the library, then one song retagged": {3, func(t *testing.T, a *stagedAlbum) {
			a.relocate(t, ctx)
			a.retag(t, ctx, "One")
		}},
		"merged from two folders and moved with the library, then a song of each retagged": {5, func(t *testing.T, a *stagedAlbum) {
			a.song(t, ctx, "bonus", "Four", 4)
			a.song(t, ctx, "bonus", "Five", 5)
			scanLib(t, ctx, a.lib)
			other := catalogScalar[string](t, ctx, a.db, "SELECT al.pid FROM track t JOIN album al ON al.id = t.album_id JOIN playable_item pi ON pi.id = t.item_id WHERE pi.title = 'Four'")
			if _, err := a.lib.Merge(ctx, model.MergeAlbum, model.PID(a.album), model.PID(other)); err != nil {
				t.Fatalf("merge: %v", err)
			}
			a.relocate(t, ctx)
			a.retag(t, ctx, "One")
			a.retag(t, ctx, "Four")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			profile := "waxbin-native"
			if strings.Contains(name, "two folders,") {
				profile = "by-artist"
			}
			a := newStagedAlbum(t, ctx, profile)
			c.do(t, a)
			a.want(t, ctx, c.songs)
		})
	}
}

// relocate moves the library's folder and points the catalog at where it went.
func (a *stagedAlbum) relocate(t *testing.T, ctx context.Context) {
	t.Helper()
	to := filepath.Join(filepath.Dir(a.root), "elsewhere")
	if err := os.Rename(a.root, to); err != nil {
		t.Fatal(err)
	}
	libs, err := a.lib.Libraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(libs, func(l *model.Library) bool { return string(l.Root) == a.root })
	if err := a.lib.RelocateRoot(ctx, libs[i].PID, to); err != nil {
		t.Fatalf("relocate: %v", err)
	}
	a.root = to
}
