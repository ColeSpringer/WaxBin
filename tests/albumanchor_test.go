package tests

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/query"
)

// anchorFiles are the songs of albums whose files state no album artist, or a dash for one: a guest
// on some of them, an iTunes compilation, titles of symbols, and a credit the file lists one id
// for. Each is with the folder it belongs in.
var anchorFiles = []struct {
	folder, want string
	spec         testaudio.MP3Spec
	tags         [][]string
}{
	{"guests", "Alpha/Night", testaudio.MP3Spec{Title: "One", Artist: "Alpha", Album: "Night", Track: 1}, nil},
	{"guests", "Alpha/Night", testaudio.MP3Spec{Title: "Two", Artist: "Alpha feat. Beta", AlbumArtist: "-", Album: "Night", Track: 2}, nil},
	{"guests", "Alpha/Night", testaudio.MP3Spec{Title: "Three", Artist: "Alpha (feat. Gamma)", Album: "Night", Track: 3}, nil},
	{"guests", "Alpha/Night", testaudio.MP3Spec{Title: "Four", Artist: "Alpha", Album: "Night", Track: 4}, [][]string{{"ARTIST", "Alpha", "Delta"}}},
	{"itunes", "Various Artists/Hits", testaudio.MP3Spec{Title: "Five", Artist: "Beta", AlbumArtist: "-", Album: "Hits", Track: 1, Compilation: true}, nil},
	{"itunes", "Various Artists/Hits", testaudio.MP3Spec{Title: "Six", Artist: "Gamma feat. Beta", Album: "Hits", Track: 2, Compilation: true}, nil},
	{"divide", "Ed Sheeran/\u00f7", testaudio.MP3Spec{Title: "Seven", Artist: "Ed Sheeran", Album: "\u00f7", Track: 1}, nil},
	{"plus", "Ed Sheeran/+", testaudio.MP3Spec{Title: "Eight", Artist: "Ed Sheeran", Album: "+", Track: 1}, nil},
	{"minus", "Ed Sheeran/-", testaudio.MP3Spec{Title: "Nine", Artist: "Ed Sheeran", AlbumArtist: "Ed Sheeran", Album: "-", Track: 1}, nil},
	{"duo", "Delta vs. Echo/Pair", testaudio.MP3Spec{Title: "Ten", Artist: "Delta vs. Echo", Album: "Pair", Track: 1}, [][]string{{"MUSICBRAINZ_ARTISTID", "e0000000-0000-4000-8000-00000000000a"}}},
}

// TestAnAlbumParkedInTwoFoldersComesTogether: a guest's songs were organized into a folder of
// their own while the whole credit named it. The next organize brings the album together.
func TestAnAlbumParkedInTwoFoldersComesTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	for i, spec := range []testaudio.MP3Spec{
		{Title: "One", Artist: "Alpha", Album: "Night", Track: 1},
		{Title: "Two", Artist: "Alpha feat. Beta", Album: "Night", Track: 2},
	} {
		spec.Audio = testaudio.AudioWithSeed(byte(i + 1))
		writeFile(t, filepath.Join(root, spec.Artist, "Night", spec.Title+".mp3"), testaudio.BuildMP3FromSpec(spec))
	}
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	scanLib(t, ctx, lib)
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{ProfileName: "waxbin-native"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ApplyOrganize(ctx, plan); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"organized", "read again"} {
		items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
		if err != nil || len(items) != 2 {
			t.Fatalf("%s: %d items, %v", step, len(items), err)
		}
		if items[0].AlbumPID == "" || items[0].AlbumPID != items[1].AlbumPID || filepath.Dir(items[0].DisplayPath) != filepath.Dir(items[1].DisplayPath) {
			t.Errorf("%s: the songs are on albums %s and %s, in %s and %s", step, items[0].AlbumPID, items[1].AlbumPID, items[0].DisplayPath, items[1].DisplayPath)
		}
		if _, err := lib.Scan(ctx, waxbin.ScanRequest{Force: true, ReResolve: true}); err != nil {
			t.Fatal(err)
		}
	}
	if rep, err := lib.VerifyDerived(ctx); err != nil || !rep.Consistent() {
		t.Errorf("db verify: %+v, %v", rep, err)
	}
}

// TestAnImportTellsAlbumsApartByTheirFirstArtist: two albums of one title staged in one folder are
// each their artist's, a guest's song with the rest of its album, whose year its folder has.
func TestAnImportTellsAlbumsApartByTheirFirstArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, staging := t.TempDir(), t.TempDir()
	want := map[string]string{"One": "Alpha/Hits (1991)", "Two": "Alpha/Hits (1991)", "Three": "Beta/Hits (2005)",
		"Four": "Various Artists/Hits (1970)", "Five": "Various Artists/Hits (1970)"}
	for i, spec := range []testaudio.MP3Spec{
		{Title: "One", Artist: "Alpha", Year: 1990},
		{Title: "Two", Artist: "Alpha (feat. Beta)", Year: 1991},
		{Title: "Three", Artist: "Beta", Year: 2005},
		{Title: "Four", Artist: "Beta", Year: 1970, Compilation: true},
		{Title: "Five", Artist: "Gamma", Year: 1969, Compilation: true},
	} {
		spec.Album, spec.Track, spec.Audio = "Hits", i+1, testaudio.AudioWithSeed(byte(i+1))
		writeFile(t, filepath.Join(staging, spec.Title+".mp3"), testaudio.BuildMP3FromSpec(spec))
	}
	none := ""
	lib, err := openSeeded(t, ctx, waxbin.Options{DBPath: filepath.Join(t.TempDir(), "catalog.db"),
		Roots:    []config.Root{{Path: root, Mode: model.ModeManaged, Profile: "tagged"}},
		Profiles: []config.ProfileDef{{Name: "tagged", CompilationFolder: &none}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	importAll(t, ctx, lib, staging, len(want))
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if dir := filepath.Dir(it.DisplayPath); dir != filepath.Join(root, filepath.FromSlash(want[it.Title])) {
			t.Errorf("%s is in %s, want %s", it.Title, dir, want[it.Title])
		}
	}
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range plan.Actions {
		if !a.Skip {
			t.Errorf("organize would move %s to %s", a.Src, a.RelDst)
		}
	}
}

// stageAnchorFiles writes them under dir.
func stageAnchorFiles(t *testing.T, ctx context.Context, dir string) {
	t.Helper()
	for i, f := range anchorFiles {
		path := filepath.Join(dir, f.folder, strconv.Itoa(i)+".mp3")
		f.spec.Audio = testaudio.AudioWithSeed(byte(i + 1))
		writeFile(t, path, testaudio.BuildMP3FromSpec(f.spec))
		tagFile(t, ctx, path, f.tags)
	}
}

// checkAnchorFiles checks where the songs are, and that the ones of a folder are one album.
func checkAnchorFiles(t *testing.T, ctx context.Context, lib *waxbin.Library, root string) {
	t.Helper()
	items, err := lib.Query(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil {
		t.Fatal(err)
	}
	albums := map[string]model.PID{}
	for _, f := range anchorFiles {
		i := slices.IndexFunc(items, func(it *model.ItemView) bool { return it.Title == f.spec.Title })
		if i < 0 {
			t.Errorf("%s is not in the catalog", f.spec.Title)
			continue
		}
		if dir := filepath.Dir(items[i].DisplayPath); dir != filepath.Join(root, filepath.FromSlash(f.want)) {
			t.Errorf("%s is in %s, want %s", f.spec.Title, dir, f.want)
		}
		if on := albums[f.want]; items[i].AlbumPID == "" || on != "" && on != items[i].AlbumPID {
			t.Errorf("%s is on album %q, its folder's others on %q", f.spec.Title, items[i].AlbumPID, on)
		}
		albums[f.want] = items[i].AlbumPID
	}
	distinct := map[model.PID]bool{}
	for _, pid := range albums {
		distinct[pid] = true
	}
	if len(distinct) != len(albums) {
		t.Errorf("%d folders hold %d albums", len(albums), len(distinct))
	}
	if rep, err := lib.VerifyDerived(ctx); err != nil || !rep.Consistent() {
		t.Errorf("db verify: %+v, %v", rep, err)
	}
	plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{ProfileName: "waxbin-native"})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range plan.Actions {
		if !a.Skip {
			t.Errorf("organize would move %s to %s", a.Src, a.RelDst)
		}
	}
}

// TestAnAlbumWithNoAlbumArtistIsOneFolder: the scan, the organizer and the importer name the
// artist of an album with no album artist alike.
func TestAnAlbumWithNoAlbumArtistIsOneFolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("organized", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		stageAnchorFiles(t, ctx, filepath.Join(root, "incoming"))
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		scanLib(t, ctx, lib)
		plan, err := lib.PlanOrganize(ctx, query.New(query.EntityItems).Build(), waxbin.OrganizeOptions{ProfileName: "waxbin-native"})
		if err != nil {
			t.Fatal(err)
		}
		if rep, err := lib.ApplyOrganize(ctx, plan); err != nil || rep.Moved != len(anchorFiles) {
			t.Fatalf("organize = %+v (err %v), want %d moved", rep, err, len(anchorFiles))
		}
		checkAnchorFiles(t, ctx, lib, root)
	})
	t.Run("imported", func(t *testing.T) {
		t.Parallel()
		root, staging := t.TempDir(), t.TempDir()
		stageAnchorFiles(t, ctx, staging)
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
		importAll(t, ctx, lib, staging, len(anchorFiles))
		checkAnchorFiles(t, ctx, lib, root)
	})
}

// TestASharedSongIsFoundByItsFirstArtist: another catalog's copy of a song or a book, known by
// its names and length alone, is found though it credits several people.
func TestASharedSongIsFoundByItsFirstArtist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), root)
	for i, spec := range []testaudio.MP3Spec{
		{Title: "Guest", Artist: "Alpha feat. Beta", Album: "Night"},
		{Title: "Symbols", Artist: "!!!", Album: "Louden Up Now"},
		{Title: "Plain", Artist: "Alpha", Album: "Night"},
		{Title: "Listed", Artist: "Alpha", Album: "Night"},
		{Title: "Both", Artist: "Alpha", Album: "Night"},
		{Title: "Both", Artist: "Alpha (feat. Beta)", Album: "Night"},
		{Title: "$$$", Artist: "XX", Album: "?"},
		{Title: "!", Artist: "XX", Album: "?"},
	} {
		spec.Audio = testaudio.AudioWithSeed(byte(i + 1))
		writeFile(t, filepath.Join(root, strconv.Itoa(i)+".mp3"), testaudio.BuildMP3FromSpec(spec))
	}
	tagFile(t, ctx, filepath.Join(root, "3.mp3"), [][]string{{"ARTIST", "Alpha", "Beta"}})
	writeFile(t, filepath.Join(root, "omens.m4b"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Good Omens", Artist: "Neil Gaiman & Terry Pratchett", Album: "Good Omens", Audio: testaudio.AudioWithSeed(9)}))
	scanLib(t, ctx, lib)
	// A song of the same title by the artist alone is another one, whichever is asked for.
	for _, artist := range []string{"Alpha", "Alpha feat. Beta"} {
		m, _, err := lib.ResolveRef(ctx, model.PortableRef{Kind: model.KindTrack, Artist: artist, Title: "Both", Album: "Night"})
		if err != nil || m == nil || strings.Contains(m.Artist, "Beta") != strings.Contains(artist, "Beta") {
			t.Errorf("Both by %s resolves to %+v (err %v)", artist, m, err)
		}
	}
	for _, ref := range []model.PortableRef{
		{Kind: model.KindTrack, Artist: "XX", Title: "$$$", Album: "?"},
		{Kind: model.KindTrack, Artist: "Alpha feat. Beta", Title: "Guest", Album: "Night"},
		{Kind: model.KindTrack, Artist: "!!!", Title: "Symbols", Album: "Louden Up Now"},
		{Kind: model.KindTrack, Artist: "Alpha", Title: "Plain", Album: "Night"},
		{Kind: model.KindTrack, Artist: "Alpha, Beta", Title: "Listed", Album: "Night"},
		{Kind: model.KindBook, Artist: "Neil Gaiman, Terry Pratchett", Title: "Good Omens"},
	} {
		m, _, err := lib.ResolveRef(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		if want := itemPIDByTitle(t, ctx, lib, ref.Title); m == nil || m.PID != want {
			t.Errorf("%s by %s resolves to %+v, want %s", ref.Title, ref.Artist, m, want)
		}
	}
	for _, ref := range []model.PortableRef{
		{Kind: model.KindTrack, Artist: "Alpha, Omega & Co", Title: "Plain"},
		{Kind: model.KindTrack, Artist: "Alpha feat. Omega", Title: "Plain"},
		{Kind: model.KindTrack, Artist: "XX", Title: "$"},
	} {
		if m, _, err := lib.ResolveRef(ctx, ref); err != nil || m != nil {
			t.Errorf("%s by %s resolves to %+v (err %v), want nothing", ref.Title, ref.Artist, m, err)
		}
	}
}
