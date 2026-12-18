package tests

import (
	"bytes"
	"context"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testimage"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// staging is one file of a unit as a host hands it over: its bytes, the tags written over
// them when they come untagged, the picture its tags then carry (none when nil), and what
// the host says of it.
type staging struct {
	name        string
	data        []byte
	tags        []meta.TagEdit
	picture     []byte
	placeholder bool
	disc, part  int
}

// stageUnit writes a unit's files into dir and returns them as the host hands them over.
func stageUnit(t *testing.T, ctx context.Context, dir string, unit []staging) []waxbin.AcquiredFile {
	t.Helper()
	out := make([]waxbin.AcquiredFile, len(unit))
	for i, s := range unit {
		path := filepath.Join(dir, s.name)
		writeFile(t, path, s.data)
		if len(s.tags) > 0 {
			if _, err := meta.NewWriter().Apply(ctx, path, s.tags); err != nil {
				t.Fatalf("tag %s: %v", s.name, err)
			}
		}
		if s.picture != nil {
			if _, err := meta.NewWriter().ApplyPicture(ctx, path, meta.PictureEdit{Data: s.picture}); err != nil {
				t.Fatalf("embed the picture in %s: %v", s.name, err)
			}
		}
		out[i] = waxbin.AcquiredFile{Path: path, PlaceholderCover: s.placeholder, Disc: s.disc, Part: s.part}
	}
	return out
}

// song is track n of an album by Band, with audio of its own.
func song(name, title, album string, n int, seed byte, picture []byte, placeholder bool) staging {
	return staging{name: name, data: testaudio.BuildMP3WithAudio(title, "Band", album, n, testaudio.AudioWithSeed(seed)),
		picture: picture, placeholder: placeholder}
}

// mp3Part is part n of total of the book title by Author.
func mp3Part(name, title string, n, total int, seed byte, picture []byte) staging {
	return staging{name: name, picture: picture, data: testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Chapter " + strconv.Itoa(n), Artist: "Author", Album: title, Track: n, TrackTotal: total, Audio: testaudio.AudioWithSeed(seed)})}
}

// encodedPart is the book title by Author encoded as format at rate from two seconds of one
// signal, numbered n when n is above 0.
func encodedPart(t *testing.T, name, format, container, title string, n, rate int, picture []byte) staging {
	t.Helper()
	tags := []meta.TagEdit{{Key: "ALBUM", Values: []string{title}}, {Key: "ARTIST", Values: []string{"Author"}}}
	if n > 0 {
		tags = append(tags, meta.TagEdit{Key: "TRACKNUMBER", Values: []string{strconv.Itoa(n)}})
	}
	return staging{name: name, tags: tags, picture: picture,
		data: testaudio.EncodeAs(t, format, container, rate, testaudio.RichSignal(rate, 2, testaudio.MusicalPartials, int64(40+n)))}
}

// unitFront is what a unit's front should be: the file whose picture the plan's front names
// (want) and the one AcquiredUnitFront names (cheap), indexes into the unit, whether it
// stands in for a cover, whether the plan's answer is a copy the catalog scales (the
// tags-only answer scales nothing), and the standing book or album the files join.
type unitFront struct {
	kind        model.Kind
	meta        waxbin.AcquiredMeta
	want, cheap int
	placeholder bool
	scaled      bool
	book, album model.PID
}

// check plans the unit, takes its front off the plan and from AcquiredUnitFront, files the
// plan, and holds the plan's answer to what ArtFronts and ArtProvenance give the album or
// book it made.
func (u unitFront) check(t *testing.T, ctx context.Context, lib *waxbin.Library, unit []staging, files []waxbin.AcquiredFile) {
	t.Helper()
	res, err := lib.ImportAcquiredUnit(ctx, files, u.kind, u.meta)
	if err != nil {
		t.Fatalf("ImportAcquiredUnit: %v", err)
	}
	cheap, err := lib.AcquiredUnitFront(ctx, files, u.kind, u.meta)
	if err != nil {
		t.Fatalf("AcquiredUnitFront: %v", err)
	}
	u.names(t, "the plan's front", res.Front, files[u.want].Path, unit[u.want].picture, u.scaled)
	u.names(t, "the tags-only front", cheap, files[u.cheap].Path, unit[u.cheap].picture, false)
	for _, f := range res.Files {
		if f.AlbumPID != u.album {
			t.Errorf("%s joins album %q, want %q", filepath.Base(f.Path), f.AlbumPID, u.album)
		}
	}
	rep, err := lib.ApplyImport(ctx, res.Plan)
	if err != nil || rep.Errored != 0 {
		t.Fatalf("ApplyImport = %+v (err %v)", rep, err)
	}
	ref, member := filedAs(t, ctx, lib, res.Plan, rep, files[u.want].Path, u.kind)
	fronts, err := lib.ArtFronts(ctx, []model.EntityRef{ref})
	if got := fronts[ref]; err != nil || got.SourceHash != res.Front.Art.Hash || got.Placeholder != res.Front.Placeholder {
		t.Errorf("filed %s front = %+v (err %v), want the plan's %s (placeholder %v)", ref.Type, got, err, res.Front.Art.Hash, res.Front.Placeholder)
	}
	prov, err := lib.ArtProvenance(ctx, ref, model.ArtRoleFront)
	switch {
	case err != nil || prov.SourceHash != res.Front.Art.Hash || prov.Placeholder != res.Front.Placeholder:
		t.Errorf("filed %s provenance = %+v (err %v), want the plan's %s", ref.Type, prov, err, res.Front.Art.Hash)
	case u.kind == model.KindTrack && (!prov.Derived || prov.MemberPID != member):
		t.Errorf("album answered from member %s (derived %v), want %s, the track the plan named", prov.MemberPID, prov.Derived, member)
	case u.kind == model.KindBook && prov.Level != model.ArtTrack:
		t.Errorf("book answered at level %s, want its own", prov.Level)
	}
	verifyClean(t, ctx, lib)
}

// names checks that an answer names the file at path and its picture, scaled as the catalog
// keeps it or as it arrived.
func (u unitFront) names(t *testing.T, what string, f *waxbin.AcquiredFront, path string, picture []byte, scaled bool) {
	t.Helper()
	switch {
	case f == nil || f.Art == nil:
		t.Fatalf("%s = %+v, want the picture of %s", what, f, filepath.Base(path))
	case f.Path != path || f.Placeholder != u.placeholder || f.BookPID != u.book || f.AlbumPID != u.album:
		t.Errorf("%s names %s (placeholder %v, book %q, album %q), want %s (placeholder %v, book %q, album %q)",
			what, f.Path, f.Placeholder, f.BookPID, f.AlbumPID, path, u.placeholder, u.book, u.album)
	case scaled && (f.Art.Hash == art.Hash(picture) || f.Art.Width != art.MaxSourceDim || art.Hash(f.Art.Data) != f.Art.Hash):
		t.Errorf("%s is %dx%d under %s, want a copy scaled to %d wide, hashed as it is kept", what, f.Art.Width, f.Art.Height, f.Art.Hash, art.MaxSourceDim)
	case !scaled && (f.Art.Hash != art.Hash(picture) || !bytes.Equal(f.Art.Data, picture)):
		t.Errorf("%s holds %s, want the picture of %s as it arrived", what, f.Art.Hash, filepath.Base(path))
	}
}

// filedAs is the album or book the file handed over at path was filed into, and the item
// the file backs.
func filedAs(t *testing.T, ctx context.Context, lib *waxbin.Library, plan *inbox.Plan, rep *inbox.Report, path string, kind model.Kind) (model.EntityRef, model.PID) {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	dst := ""
	for _, a := range plan.Actions {
		if a.Src == abs {
			dst = a.Dst
		}
	}
	for _, f := range rep.Files {
		if f.Path != dst || dst == "" {
			continue
		}
		if kind == model.KindBook {
			return model.EntityRef{Type: model.ArtTrack, PID: f.ItemPID}, f.ItemPID
		}
		v, err := lib.Get(ctx, f.ItemPID)
		if err != nil || v.AlbumPID == "" {
			t.Fatalf("track %s = %+v (err %v), want it on an album", f.ItemPID, v, err)
		}
		return model.EntityRef{Type: model.ArtAlbum, PID: v.AlbumPID}, f.ItemPID
	}
	t.Fatalf("%s was not filed (report %+v)", path, rep.Files)
	return model.EntityRef{}, ""
}

// TestAUnitsFrontIsTheOneItsFilesGiveIt: the front a unit of acquired files would draw once
// filed, read off its plan and from its tags alone, is the front the album or book it makes
// draws: the first real picture its files state in the order the catalog hears them, else
// the first stand-in, as the catalog keeps the picture.
func TestAUnitsFrontIsTheOneItsFilesGiveIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cover := func(side int) []byte { return folderCover(t, side) }
	big := testimage.TexturedPNG(t, art.MaxSourceDim+1000, 150, 5)
	exotic := append([]byte{0, 0, 0, 0x20}, []byte("ftypavif")...)
	track, book := model.KindTrack, model.KindBook
	for _, c := range []struct {
		name  string
		unit  []staging
		front unitFront
	}{
		{"one cover on every track", []staging{
			song("1.mp3", "One", "Record", 1, 1, cover(3), false), song("2.mp3", "Two", "Record", 2, 2, cover(3), false),
			song("3.mp3", "Three", "Record", 3, 3, cover(3), false),
		}, unitFront{kind: track, want: 0, cheap: 0}},
		// The tracks land in the order they came in, which is the order an album draws from.
		{"the first track handed over has none", []staging{
			song("2.mp3", "Two", "Record", 2, 2, nil, false), song("3.mp3", "Three", "Record", 3, 3, cover(5), false),
			song("1.mp3", "One", "Record", 1, 1, cover(4), false),
		}, unitFront{kind: track, want: 1, cheap: 1}},
		{"a playlist of stand-ins", []staging{
			song("1.mp3", "One", "Record", 1, 1, cover(3), true), song("2.mp3", "Two", "Record", 2, 2, cover(4), true),
			song("3.mp3", "Three", "Record", 3, 3, cover(5), true),
		}, unitFront{kind: track, want: 0, cheap: 0, placeholder: true}},
		{"stand-ins ahead of one real cover", []staging{
			song("1.mp3", "One", "Record", 1, 1, cover(3), true), song("2.mp3", "Two", "Record", 2, 2, cover(4), true),
			song("3.mp3", "Three", "Record", 3, 3, cover(5), false),
		}, unitFront{kind: track, want: 2, cheap: 2}},
		{"a cover past the bound", []staging{
			song("1.mp3", "One", "Record", 1, 1, big, false), song("2.mp3", "Two", "Record", 2, 2, big, false),
		}, unitFront{kind: track, want: 0, cheap: 0, scaled: true}},
		{"a picture no decoder reads", []staging{
			song("1.mp3", "One", "Record", 1, 1, exotic, false),
		}, unitFront{kind: track, want: 0, cheap: 0}},
		{"a book whose first part states the cover", []staging{
			mp3Part("c.mp3", "Tome", 3, 3, 3, nil), mp3Part("b.mp3", "Tome", 2, 3, 2, cover(4)), mp3Part("a.mp3", "Tome", 1, 3, 1, cover(3)),
		}, unitFront{kind: book, want: 2, cheap: 2}},
		// The m4b's book signal makes it the part that lands first, the book's primary.
		{"a book of mp3 parts and a later m4b part", []staging{
			mp3Part("1.mp3", "Mixed", 1, 3, 1, cover(3)), mp3Part("2.mp3", "Mixed", 2, 3, 2, cover(4)),
			encodedPart(t, "3.m4b", "aac", "progressive", "Mixed", 3, 22050, cover(5)),
		}, unitFront{kind: book, want: 2, cheap: 2}},
		{"parts placed by disc and part", []staging{
			func() staging { s := mp3Part("x.mp3", "Download", 1, 0, 1, cover(3)); s.disc, s.part = 2, 1; return s }(),
			func() staging { s := mp3Part("y.mp3", "Download", 1, 0, 2, cover(4)); s.disc, s.part = 1, 2; return s }(),
			func() staging { s := mp3Part("z.mp3", "Download", 3, 0, 3, nil); s.disc, s.part = 1, 1; return s }(),
		}, unitFront{kind: book, want: 1, cheap: 1, meta: waxbin.AcquiredMeta{Book: &waxbin.AcquiredBook{Title: "Placed", Author: "Author"}}}},
		// One book shipped as m4b and mp3: the plan pairs the two as one part, the mp3 at the
		// higher rate playing, while read from its tags alone each is a part and the m4b lands
		// first.
		{"a book shipped as m4b and mp3 together", []staging{
			encodedPart(t, "tome.m4b", "aac", "progressive", "Shipped", 0, 22050, cover(3)),
			encodedPart(t, "tome.mp3", "mp3", "", "Shipped", 0, 44100, cover(4)),
		}, unitFront{kind: book, want: 1, cheap: 0}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
			c.front.check(t, ctx, lib, c.unit, stageUnit(t, ctx, t.TempDir(), c.unit))
		})
	}
}

// TestAUnitsFrontLeavesTheCatalogsOwnOut: a unit's front is what its own files state. A part
// joining a standing book says which book it joins, a file whose audio the catalog holds is
// held and states nothing on the plan (read from the tags alone it still counts), and a
// picture the catalog already decided about is a stand-in or a cover as decided, whatever
// the host says of it.
func TestAUnitsFrontLeavesTheCatalogsOwnOut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cover := func(side int) []byte { return folderCover(t, side) }
	file := func(t *testing.T, lib *waxbin.Library, kind model.Kind, unit ...staging) {
		t.Helper()
		res, err := lib.ImportAcquiredUnit(ctx, stageUnit(t, ctx, t.TempDir(), unit), kind, waxbin.AcquiredMeta{})
		if err != nil {
			t.Fatal(err)
		}
		if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != len(unit) {
			t.Fatalf("filing %s = %+v (err %v)", unit[0].name, rep, err)
		}
	}
	// A part stating no place is numbered after the book's last, so it speaks after one
	// that states the last place, though it comes first.
	t.Run("parts joining a standing book", func(t *testing.T) {
		t.Parallel()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
		file(t, lib, model.KindBook, mp3Part("1.mp3", "Standing", 1, 3, 1, nil))
		standing := itemPIDByTitle(t, ctx, lib, "Standing")
		letter := staging{name: "letter.mp3", picture: cover(3), data: testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: "A Letter from the Author", Artist: "Author", Album: "Standing", Audio: testaudio.AudioWithSeed(2)})}
		unit := []staging{letter, mp3Part("3.mp3", "Standing", 3, 3, 3, cover(4))}
		unitFront{kind: model.KindBook, want: 1, cheap: 1, book: standing}.check(t, ctx, lib, unit, stageUnit(t, ctx, t.TempDir(), unit))
	})
	t.Run("a track whose audio the catalog holds", func(t *testing.T) {
		t.Parallel()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
		file(t, lib, model.KindTrack, song("early.mp3", "Early", "Before", 1, 61, nil, false))
		unit := []staging{song("1.mp3", "Again", "Pair", 1, 61, cover(3), false), song("2.mp3", "Fresh", "Pair", 2, 62, cover(4), false)}
		unitFront{kind: model.KindTrack, want: 1, cheap: 0}.check(t, ctx, lib, unit, stageUnit(t, ctx, t.TempDir(), unit))
	})
	// Tracks bought at another time land on the album the catalog holds, which says so; its
	// tracks state no cover here, so the album draws the new one.
	t.Run("tracks joining a standing album", func(t *testing.T) {
		t.Parallel()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
		file(t, lib, model.KindTrack, song("1.mp3", "One", "Record", 1, 65, nil, false))
		standing, err := lib.Get(ctx, itemPIDByTitle(t, ctx, lib, "One"))
		if err != nil || standing.AlbumPID == "" {
			t.Fatalf("standing track = %+v (err %v)", standing, err)
		}
		unit := []staging{song("2.mp3", "Two", "Record", 2, 66, cover(3), false)}
		unitFront{kind: model.KindTrack, want: 0, cheap: 0, album: standing.AlbumPID}.check(t, ctx, lib, unit, stageUnit(t, ctx, t.TempDir(), unit))
	})
	// Let through as a duplicate, the file joins the item that holds its audio as its copy.
	t.Run("a track whose audio the catalog holds, let through", func(t *testing.T) {
		t.Parallel()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
		file(t, lib, model.KindTrack, song("early.mp3", "Early", "Before", 1, 63, nil, false))
		unit := []staging{song("1.mp3", "Again", "Pair", 1, 63, cover(3), false), song("2.mp3", "Fresh", "Pair", 2, 64, cover(4), false)}
		unitFront{kind: model.KindTrack, want: 1, cheap: 0, meta: waxbin.AcquiredMeta{DupPolicy: model.DupAllow}}.
			check(t, ctx, lib, unit, stageUnit(t, ctx, t.TempDir(), unit))
	})
	t.Run("pictures the catalog decided about", func(t *testing.T) {
		t.Parallel()
		lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
		marked, unmarked := cover(3), cover(4)
		file(t, lib, model.KindTrack, song("q.mp3", "Q", "Seeds", 1, 71, marked, false), song("r.mp3", "R", "Seeds", 2, 72, unmarked, false))
		if _, err := lib.SetArtPlaceholder(ctx, art.Hash(marked), true); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.SetArtPlaceholder(ctx, art.Hash(unmarked), false); err != nil {
			t.Fatal(err)
		}
		unit := []staging{song("m.mp3", "Marked", "Marked", 1, 73, marked, false)}
		unitFront{kind: model.KindTrack, want: 0, cheap: 0, placeholder: true}.check(t, ctx, lib, unit, stageUnit(t, ctx, t.TempDir(), unit))
		unit = []staging{song("u.mp3", "Unmarked", "Unmarked", 1, 74, unmarked, true)}
		unitFront{kind: model.KindTrack, want: 0, cheap: 0}.check(t, ctx, lib, unit, stageUnit(t, ctx, t.TempDir(), unit))
	})
}

// TestAUnitsFrontWritesNothing: neither answer writes to the catalog, so the change feed
// stays where it was and another handle sees no commit, and a read-only handle answers the
// tags-only call alike, a cover past the bound included.
func TestAUnitsFrontWritesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "catalog.db")
	lib := openManaged(t, ctx, db, t.TempDir())
	big := testimage.TexturedPNG(t, art.MaxSourceDim+1000, 150, 9)
	first := stageUnit(t, ctx, t.TempDir(), []staging{song("0.mp3", "Zero", "Earlier", 1, 80, nil, false)})
	res, err := lib.ImportAcquiredUnit(ctx, first, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ApplyImport(ctx, res.Plan); err != nil {
		t.Fatal(err)
	}
	ro, err := waxbin.Open(ctx, waxbin.Options{DBPath: db, ReadOnly: true})
	if err != nil {
		t.Fatalf("read-only open: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	files := stageUnit(t, ctx, t.TempDir(), []staging{
		song("1.mp3", "One", "Record", 1, 81, big, false), song("2.mp3", "Two", "Record", 2, 82, folderCover(t, 3), true),
	})
	seq, err := lib.LatestChangeSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	version, err := ro.DataVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	planned, err := lib.ImportAcquiredUnit(ctx, files, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil || planned.Front == nil || planned.Front.Art == nil {
		t.Fatalf("ImportAcquiredUnit front = %+v (err %v)", planned, err)
	}
	cheap, err := lib.AcquiredUnitFront(ctx, files, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil || cheap.Art == nil || cheap.Art.Hash != art.Hash(big) {
		t.Fatalf("AcquiredUnitFront = %+v (err %v), want the picture as it arrived", cheap, err)
	}
	if after, err := lib.LatestChangeSeq(ctx); err != nil || after != seq {
		t.Errorf("change feed head = %d after planning (err %v), want %d", after, err, seq)
	}
	if after, err := ro.DataVersion(ctx); err != nil || after != version {
		t.Errorf("data version = %d after planning (err %v), want %d: something was committed", after, err, version)
	}
	got, err := ro.AcquiredUnitFront(ctx, files, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil || got.Art == nil || got.Art.Hash != cheap.Art.Hash || got.Path != cheap.Path {
		t.Errorf("read-only AcquiredUnitFront = %+v (err %v), want %s from %s", got, err, cheap.Art.Hash, cheap.Path)
	}
}

// TestAUnitsFrontRefusesWhatItsPlanRefuses: the tags-only call takes the arguments the plan
// does and refuses what it refuses.
func TestAUnitsFrontRefusesWhatItsPlanRefuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	files := stageUnit(t, ctx, t.TempDir(), []staging{song("1.mp3", "One", "Record", 1, 1, nil, false)})
	placed := []waxbin.AcquiredFile{{Path: files[0].Path, Part: 2}}
	for _, c := range []struct {
		name  string
		files []waxbin.AcquiredFile
		kind  model.Kind
		meta  waxbin.AcquiredMeta
	}{
		{"an episode", files, model.KindEpisode, waxbin.AcquiredMeta{}},
		{"no files", nil, model.KindTrack, waxbin.AcquiredMeta{}},
		{"a file with no path", []waxbin.AcquiredFile{{}}, model.KindTrack, waxbin.AcquiredMeta{}},
		{"a part number with no book", placed, model.KindBook, waxbin.AcquiredMeta{}},
		{"a book for tracks", files, model.KindTrack, waxbin.AcquiredMeta{Book: &waxbin.AcquiredBook{Title: "Tome"}}},
	} {
		_, planErr := lib.ImportAcquiredUnit(ctx, c.files, c.kind, c.meta)
		_, err := lib.AcquiredUnitFront(ctx, c.files, c.kind, c.meta)
		if !waxerr.Is(planErr, waxerr.CodeInvalid) || !waxerr.Is(err, waxerr.CodeInvalid) {
			t.Errorf("%s: plan refused %v, front refused %v; want both CodeInvalid", c.name, planErr, err)
		}
	}
}

// TestATagsOnlyFrontDecodesNoPicture: the tags-only call, made over every unit of a list each
// time it is drawn, decodes no picture. A cover past the bound comes back as it arrived, and
// once the catalog has kept the same picture, as the catalog keeps it.
func TestATagsOnlyFrontDecodesNoPicture(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lib := openManaged(t, ctx, filepath.Join(t.TempDir(), "catalog.db"), t.TempDir())
	big := testimage.TexturedPNG(t, art.MaxSourceDim+1000, 150, 11)
	first := stageUnit(t, ctx, t.TempDir(), []staging{song("1.mp3", "One", "Record", 1, 1, big, false)})
	cheap, err := lib.AcquiredUnitFront(ctx, first, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil || cheap.Art == nil || cheap.Art.Hash != art.Hash(big) || cheap.Art.Width != art.MaxSourceDim+1000 {
		t.Fatalf("tags-only front = %+v (err %v), want the cover as it arrived", cheap, err)
	}
	res, err := lib.ImportAcquiredUnit(ctx, first, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := lib.ApplyImport(ctx, res.Plan); err != nil || rep.Imported != 1 {
		t.Fatalf("ApplyImport = %+v (err %v)", rep, err)
	}
	second := stageUnit(t, ctx, t.TempDir(), []staging{song("2.mp3", "Two", "Other", 1, 2, big, false)})
	cheap, err = lib.AcquiredUnitFront(ctx, second, model.KindTrack, waxbin.AcquiredMeta{})
	if err != nil || cheap.Art == nil || cheap.Art.Hash != res.Front.Art.Hash || cheap.Art.Width != art.MaxSourceDim {
		t.Errorf("tags-only front of a cover the catalog keeps = %+v (err %v), want its copy %s", cheap, err, res.Front.Art.Hash)
	}
}
