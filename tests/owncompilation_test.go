package tests

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/organize"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
)

// TestAFlaggedBestOfThroughTheImporterAndOrganize: one artist's best-of and a compilation, both flagged and
// stating no album artist as iTunes leaves them, are imported or organized with tags written, under the
// profile's compilation folder and under none. The best-of is its artist's in the catalog and in its files,
// a folder follows the profile, and the importer, organize and a later read all agree.
func TestAFlaggedBestOfThroughTheImporterAndOrganize(t *testing.T) {
	t.Parallel()
	specs := []testaudio.MP3Spec{
		{Title: "One", Artist: "Alpha", Album: "Best", Track: 1},
		{Title: "Two", Artist: "Alpha feat. Beta", Album: "Best", Track: 2},
		{Title: "Five", Artist: "Alpha & Beta", Album: "Best", Track: 3},
		{Title: "Three", Artist: "Beta", Album: "Hits", Track: 1},
		{Title: "Four", Artist: "Gamma", Album: "Hits", Track: 2},
	}
	none := ""
	for name, c := range map[string]struct {
		folder *string
		want   map[string]string
	}{
		"the folder for compilations": {nil, map[string]string{"Best": "Various Artists/Best", "Hits": "Various Artists/Hits"}},
		"no folder for them":          {&none, map[string]string{"Best": "Alpha/Best", "Hits": "Various Artists/Hits"}},
	} {
		for _, imported := range []bool{true, false} {
			how := "organized"
			if imported {
				how = "imported"
			}
			t.Run(name+", "+how, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				root, staging := t.TempDir(), t.TempDir()
				into := staging
				if !imported {
					into = filepath.Join(root, "incoming")
				}
				for i, spec := range specs {
					spec.Compilation, spec.Audio = true, testaudio.AudioWithSeed(byte(i+1))
					writeFile(t, filepath.Join(into, spec.Album, spec.Title+".mp3"), testaudio.BuildMP3FromSpec(spec))
				}
				lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
					Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "tagged"}},
					Profiles: []config.ProfileDef{{Name: "tagged", TagWrite: true, CompilationFolder: c.folder}}})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lib.Close() })
				planned := func() *organize.Plan {
					plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
					if err != nil {
						t.Fatal(err)
					}
					return plan
				}
				if imported {
					importAll(t, ctx, lib, staging, len(specs))
				} else {
					scanLib(t, ctx, lib)
					if rep, err := lib.ApplyOrganize(ctx, planned()); err != nil || rep.Moved != len(specs) {
						t.Fatalf("organize = %+v, %v", rep, err)
					}
				}
				for _, step := range []string{"placed", "read again"} {
					items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
					if err != nil || len(items) != len(specs) {
						t.Fatalf("%d items, %v", len(items), err)
					}
					by := map[string]string{}
					for _, it := range items {
						if dir := filepath.Dir(it.DisplayPath); dir != filepath.Join(root, filepath.FromSlash(c.want[it.Album])) {
							t.Errorf("%s: %s is in %s, want %s", step, it.Title, dir, c.want[it.Album])
						}
						filed, err := lib.EntityByPID(ctx, read.EntityArtist, it.AlbumArtistPID)
						if err != nil {
							t.Fatal(err)
						}
						if on, ok := by[it.Album]; ok && on != filed.Name {
							t.Errorf("%s: the songs of %s are filed under %s and %s", step, it.Album, on, filed.Name)
						}
						by[it.Album] = filed.Name
						if it.OwnCompilation != (it.Album == "Best") {
							t.Errorf("%s: %s is said to be one artist's compilation: %v", step, it.Title, it.OwnCompilation)
						}
						fm, err := meta.NewReader().Read(ctx, it.DisplayPath)
						if err != nil {
							t.Fatal(err)
						}
						if it.Album == "Best" && fm.Tags.AlbumArtist != "" {
							t.Errorf("%s: %s states the album artist %q, want none", step, it.Title, fm.Tags.AlbumArtist)
						}
					}
					if by["Best"] != "Alpha" || by["Hits"] != "Various Artists" {
						t.Errorf("%s: filed under %v, want Best under Alpha and Hits under Various Artists", step, by)
					}
					for _, a := range planned().Actions {
						if !a.Skip {
							t.Errorf("%s: organize would move %s to %s", step, a.Src, a.RelDst)
						}
					}
					if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
						t.Fatal(err)
					}
				}
				if rep, err := lib.VerifyDerived(ctx); err != nil || !rep.Consistent() {
					t.Errorf("db verify: %+v, %v", rep, err)
				}
			})
		}
	}
}

// TestOrganizeLeavesAStatedAlbumArtistOnABestOf: some or all of a flagged best-of's files state its artist as
// the album artist. Organize writes no other into any of them, while a mix of other people's songs takes the
// profile's name for compilations whoever it states.
func TestOrganizeLeavesAStatedAlbumArtistOnABestOf(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range map[string]struct{ artists, stated, want []string }{
		"one song":      {[]string{"Alpha", "Alpha", "Alpha"}, []string{"", "", "Alpha"}, []string{"", "", "Alpha"}},
		"every song":    {[]string{"Alpha", "Alpha feat. Beta", "Alpha"}, []string{"Alpha", "Alpha", "Alpha"}, []string{"Alpha", "Alpha", "Alpha"}},
		"a mix by one":  {[]string{"Alpha", "Beta", "Gamma"}, []string{"Alpha", "Alpha", "Alpha"}, []string{"Various Artists", "Various Artists", "Various Artists"}},
		"a compilation": {[]string{"Alpha", "Beta", "Gamma"}, []string{"", "", ""}, []string{"Various Artists", "Various Artists", "Various Artists"}},
		"each its own":  {[]string{"Alpha", "Beta", "Gamma"}, []string{"Alpha", "Beta", "Gamma"}, []string{"Various Artists", "Various Artists", "Various Artists"}},
		"one of theirs": {[]string{"Alpha", "Alpha", "Alpha"}, []string{"Alpha", "Various Artists", ""}, []string{"Various Artists", "Various Artists", "Various Artists"}},
		"with a duet":   {[]string{"Alpha", "Alpha & Beta", "Alpha"}, []string{"Alpha", "Alpha", ""}, []string{"Alpha", "Alpha", ""}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			titles := []string{"A", "B", "C"}
			for i, title := range titles {
				writeFile(t, filepath.Join(root, "incoming", title+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: title, Artist: c.artists[i], AlbumArtist: c.stated[i],
					Album: "Best", Track: i + 1, Compilation: true, Audio: testaudio.AudioWithSeed(byte(i + 1))}))
			}
			lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
				Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "tagged"}},
				Profiles: []config.ProfileDef{{Name: "tagged", TagWrite: true}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			scanLib(t, ctx, lib)
			plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if rep, err := lib.ApplyOrganize(ctx, plan); err != nil || rep.Moved != 3 {
				t.Fatalf("organize = %+v, %v", rep, err)
			}
			if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
				t.Fatal(err)
			}
			album := model.PID("")
			for i, title := range titles {
				it, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, title))
				if err != nil {
					t.Fatal(err)
				}
				fm, err := meta.NewReader().Read(ctx, it.DisplayPath)
				if err != nil {
					t.Fatal(err)
				}
				if fm.Tags.AlbumArtist != c.want[i] {
					t.Errorf("%s states the album artist %q, want %q", title, fm.Tags.AlbumArtist, c.want[i])
				}
				if dir := filepath.Dir(it.DisplayPath); dir != filepath.Join(root, "Various Artists", "Best") {
					t.Errorf("%s is in %s", title, dir)
				}
				if album == "" {
					album = it.AlbumPID
				}
				if it.AlbumPID != album {
					t.Errorf("%s is on album %s, the first on %s", title, it.AlbumPID, album)
				}
			}
		})
	}
}

// TestThePictureInVariousArtistsFolderIsNobodyElses: the folder that a layout puts compilations in holds
// one artist's best-of and a picture. That is no picture of the artist, and with a compilation in the
// catalog it is Various Artists'.
func TestThePictureInVariousArtistsFolderIsNobodyElses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	put := func(dir, artist string, n int) {
		writeFile(t, filepath.Join(root, dir, artist+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: artist, Artist: artist,
			Album: filepath.Base(dir), Track: n, Compilation: true, Audio: testaudio.AudioWithSeed(byte(n))}))
	}
	put("Various Artists/Best", "Alpha", 1)
	writeFile(t, filepath.Join(root, "Various Artists", "artist.png"), folderCover(t, 8))
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: db, Roots: []config.Root{{Path: root, Mode: model.ModeManaged}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	want := func(step string, names ...string) {
		t.Helper()
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true}); err != nil {
			t.Fatal(err)
		}
		var got []string
		catalogRows(t, db, `SELECT a.name FROM art_map am JOIN artist a ON a.id = am.entity_id WHERE am.entity_type = 'artist' AND am.role = 'front'`, func(v []string) { got = append(got, v[0]) })
		if !slices.Equal(got, names) {
			t.Errorf("%s: the picture is of %q, want %q", step, got, names)
		}
	}
	want("a best-of alone")
	put("elsewhere/Party", "Beta", 2)
	put("elsewhere/Party", "Gamma", 3)
	want("a compilation elsewhere", "Various Artists")
}

// TestAnImportAddsToFlaggedAlbums: one more flagged song goes to the best-of of its artist, or to the
// compilation that lies where it would, and a song by somebody else makes a compilation of a best-of.
func TestAnImportAddsToFlaggedAlbums(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	none := ""
	for name, c := range map[string]struct {
		folder *string
		artist string // of the song more, on an album titled as the two
		album  string
		dir    string
		filed  string // who the album is filed under then, and by how many songs
		songs  int
	}{
		"to a best-of":                            {&none, "Alpha", "Best", "Alpha/Best", "Alpha", 3},
		"to a compilation":                        {&none, "Alpha", "Hits", "Various Artists/Hits", "Various Artists", 3},
		"to a compilation, in the folder":         {nil, "Alpha", "Hits", "Various Artists/Hits", "Various Artists", 3},
		"by another, beside a best-of":            {nil, "Beta", "Best", "Various Artists/Best", "Various Artists", 3},
		"by another, with no folder to put it in": {&none, "Beta", "Best", "Various Artists/Best", "Beta", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			stage := func(specs ...testaudio.MP3Spec) string {
				dir := t.TempDir()
				for _, spec := range specs {
					spec.Compilation, spec.Audio = true, testaudio.AudioWithSeed(byte(len(spec.Title)*16+int(spec.Title[0])))
					writeFile(t, filepath.Join(dir, spec.Album, spec.Title+".mp3"), testaudio.BuildMP3FromSpec(spec))
				}
				return dir
			}
			lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
				Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "tagged"}},
				Profiles: []config.ProfileDef{{Name: "tagged", CompilationFolder: c.folder}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			importAll(t, ctx, lib, stage(
				testaudio.MP3Spec{Title: "A", Artist: "Alpha", Album: "Best", Track: 1}, testaudio.MP3Spec{Title: "Bb", Artist: "Alpha", Album: "Best", Track: 2},
				testaudio.MP3Spec{Title: "Ccc", Artist: "Beta", Album: "Hits", Track: 1}, testaudio.MP3Spec{Title: "Dddd", Artist: "Gamma", Album: "Hits", Track: 2}), 4)
			get := func(title string) *model.ItemView {
				it, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, title))
				if err != nil {
					t.Fatal(err)
				}
				return it
			}
			stood := get(map[string]string{"Best": "A", "Hits": "Ccc"}[c.album]).AlbumPID
			importAll(t, ctx, lib, stage(testaudio.MP3Spec{Title: "Eeeee", Artist: c.artist, Album: c.album, Track: 3}), 1)
			it := get("Eeeee")
			if dir := filepath.Dir(it.DisplayPath); dir != filepath.Join(root, filepath.FromSlash(c.dir)) {
				t.Errorf("the song is in %s, want %s", dir, c.dir)
			}
			if (it.AlbumPID == stood) != (c.songs == 3) {
				t.Errorf("the song is on %s, the album of its title is %s, want them one: %v", it.AlbumPID, stood, c.songs == 3)
			}
			filed, err := lib.EntityByPID(ctx, read.EntityArtist, it.AlbumArtistPID)
			if err != nil || filed.Name != c.filed {
				t.Errorf("the song is filed under %+v (%v), want %s", filed, err, c.filed)
			}
			plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range plan.Actions {
				// Alone it may have been of either kind, and the catalog has it as its artist's since.
				if !a.Skip && c.songs != 1 {
					t.Errorf("organize would move %s to %s", a.Src, a.RelDst)
				}
			}
			if rep, err := lib.VerifyDerived(ctx); err != nil || !rep.Consistent() {
				t.Errorf("db verify: %+v, %v", rep, err)
			}
		})
	}
}

// TestACompilationImportedASongAtATime: a flagged song handed over alone may be of a best-of or of a
// compilation, which a profile with no folder for those lays out apart. The songs of either come together
// whichever is first.
func TestACompilationImportedASongAtATime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	none := ""
	for name, c := range map[string]struct {
		artists []string
		filed   string
	}{
		"a compilation": {[]string{"Alpha", "Beta", "Gamma"}, "Various Artists"},
		"a best-of":     {[]string{"Alpha", "Alpha feat. Beta", "Alpha & Beta"}, "Alpha"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
				Roots:    []config.Root{{Path: t.TempDir(), Mode: model.ModeManaged, Profile: "tagged"}},
				Profiles: []config.ProfileDef{{Name: "tagged", CompilationFolder: &none}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lib.Close() })
			for i, artist := range c.artists {
				dir := t.TempDir()
				writeFile(t, filepath.Join(dir, "song.mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: artist, Artist: artist, Album: "Now 47",
					Track: i + 1, Compilation: true, Audio: testaudio.AudioWithSeed(byte(i + 1))}))
				importAll(t, ctx, lib, dir, 1)
			}
			items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
			if err != nil || len(items) != len(c.artists) {
				t.Fatalf("%d items, %v", len(items), err)
			}
			for _, it := range items {
				filed, err := lib.EntityByPID(ctx, read.EntityArtist, it.AlbumArtistPID)
				if err != nil || filed.Name != c.filed || it.AlbumPID != items[0].AlbumPID {
					t.Errorf("%s is on album %s under %+v (%v), want %s under %s", it.Title, it.AlbumPID, filed, err, items[0].AlbumPID, c.filed)
				}
			}
		})
	}
}
