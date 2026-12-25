package inbox_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"weak"

	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testimage"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// pictured writes data to path, tags it with edits and gives it picture as its front cover.
func pictured(t *testing.T, path string, data []byte, edits []meta.TagEdit, picture []byte) string {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if len(edits) > 0 {
		if _, err := meta.NewWriter().Apply(ctx, path, edits); err != nil {
			t.Fatalf("tag %s: %v", path, err)
		}
	}
	if _, err := meta.NewWriter().ApplyPicture(ctx, path, meta.PictureEdit{Data: picture}); err != nil {
		t.Fatalf("embed the picture in %s: %v", path, err)
	}
	return path
}

// tomePart tags a file as part n of Tome by Author.
func tomePart(n int) []meta.TagEdit {
	return []meta.TagEdit{{Key: "ALBUM", Values: []string{"Tome"}}, {Key: "ARTIST", Values: []string{"Author"}},
		{Key: "TRACKNUMBER", Values: []string{strconv.Itoa(n)}}}
}

func coverSrcs(covers []inbox.Cover) []string {
	out := make([]string, len(covers))
	for i, c := range covers {
		out[i] = filepath.Base(c.Src)
	}
	return out
}

// TestABooksCoversComeInTheOrderTheCatalogHearsThem: a new book's files state their covers
// in the order its item hears them, whatever order they come in: the part that lands first
// and makes the book (the m4b, whose book signal is the strongest, though it is the last
// part), the other parts by position, then another encoding of a part. Read from their tags
// alone, the encoding is one more part, in its place.
func TestABooksCoversComeInTheOrderTheCatalogHearsThem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const rate = 22050
	dir := t.TempDir()
	encoded := func(rate int, seed int64) []byte {
		return testaudio.EncodeAs(t, "mp3", "", rate, testaudio.RichSignal(rate, 2, testaudio.MusicalPartials, seed))
	}
	paths := []string{
		pictured(t, filepath.Join(dir, "part1x.mp3"), encoded(rate/2, 1), tomePart(1), testimage.TexturedPNG(t, 4, 4, 2)),
		pictured(t, filepath.Join(dir, "part2.mp3"), encoded(rate, 2), tomePart(2), testimage.TexturedPNG(t, 4, 4, 3)),
		// An m4b holding mp3 audio carries the book signal of its name.
		pictured(t, filepath.Join(dir, "part3.m4b"), encoded(rate, 3), tomePart(3), testimage.TexturedPNG(t, 4, 4, 4)),
		pictured(t, filepath.Join(dir, "part1.mp3"), encoded(rate, 1), tomePart(1), testimage.TexturedPNG(t, 4, 4, 1)),
	}
	svc := inbox.New(emptyStore{}, nil, nil, nil)
	plan, covers, err := svc.PlanCovers(ctx, importRequest(t, ""), paths, model.KindBook)
	if err != nil {
		t.Fatalf("PlanCovers: %v", err)
	}
	if got, want := coverSrcs(covers), []string{"part3.m4b", "part1.mp3", "part2.mp3", "part1x.mp3"}; !slices.Equal(got, want) {
		t.Errorf("planned covers come from %v, want %v (plan %+v)", got, want, plan.Actions)
	}
	tagsOnly, book, err := svc.Covers(ctx, importRequest(t, ""), paths, model.KindBook)
	if err != nil {
		t.Fatalf("Covers: %v", err)
	}
	if got, want := coverSrcs(tagsOnly), []string{"part3.m4b", "part1.mp3", "part1x.mp3", "part2.mp3"}; !slices.Equal(got, want) || book.BookPID != "" {
		t.Errorf("tags-only covers come from %v in book %q, want %v in none", got, book.BookPID, want)
	}
}

// TestAnAssignedBooksCoversFollowThePlacesGiven: parts an assignment places state their
// covers in the order of the places it gives, whatever their tags say.
func TestAnAssignedBooksCoversFollowThePlacesGiven(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	write := func(name string, seed byte) string {
		return pictured(t, filepath.Join(dir, name), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Artist: "Author",
			Album: "Download", Track: 1, Audio: testaudio.AudioWithSeed(seed)}), nil, testimage.TexturedPNG(t, 4, 4, uint32(seed)))
	}
	x, y, z := write("x.mp3", 1), write("y.mp3", 2), write("z.mp3", 3)
	req := importRequest(t, "")
	req.Assign = &inbox.Assignment{Title: "Placed", Author: "Author",
		Places: map[string]int{x: model.PartPosition(2, 1), y: model.PartPosition(1, 2), z: model.PartPosition(1, 1)}}
	svc := inbox.New(emptyStore{}, nil, nil, nil)
	_, covers, err := svc.PlanCovers(ctx, req, []string{x, y, z}, model.KindBook)
	if err != nil {
		t.Fatalf("PlanCovers: %v", err)
	}
	tagsOnly, _, err := svc.Covers(ctx, req, []string{x, y, z}, model.KindBook)
	if err != nil {
		t.Fatalf("Covers: %v", err)
	}
	want := []string{"z.mp3", "y.mp3", "x.mp3"}
	if got := coverSrcs(covers); !slices.Equal(got, want) {
		t.Errorf("planned covers come from %v, want %v", got, want)
	}
	if got := coverSrcs(tagsOnly); !slices.Equal(got, want) {
		t.Errorf("tags-only covers come from %v, want %v", got, want)
	}
}

// TestAUnitsTracksStateTheirCoversInThePlansOrder: tracks state their covers in the order the
// plan lands them, which is the order they came in. The plan holds a second copy of a
// track's audio as a duplicate and leaves its cover out, where the tags-only read takes every
// file as landing.
func TestAUnitsTracksStateTheirCoversInThePlansOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	same := testimage.TexturedPNG(t, 4, 4, 1)
	write := func(name, title string, n int, seed byte, picture []byte) string {
		return pictured(t, filepath.Join(dir, name), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: title, Artist: "Band",
			Album: "Record", Track: n, Audio: testaudio.AudioWithSeed(seed)}), nil, picture)
	}
	paths := []string{write("b.mp3", "Two", 2, 2, same), write("a.mp3", "One", 1, 1, same),
		write("copy.mp3", "One Again", 1, 1, testimage.TexturedPNG(t, 4, 4, 2))}
	svc := inbox.New(emptyStore{}, nil, nil, nil)
	_, covers, err := svc.PlanCovers(ctx, importRequest(t, ""), paths, model.KindTrack)
	if err != nil {
		t.Fatalf("PlanCovers: %v", err)
	}
	if got, want := coverSrcs(covers), []string{"b.mp3", "a.mp3"}; !slices.Equal(got, want) {
		t.Fatalf("planned covers come from %v, want %v", got, want)
	}
	if covers[0].Hash != art.Hash(same) || covers[1].Hash != art.Hash(same) || covers[0].Mark != nil {
		t.Errorf("covers = %+v, want the picture both state, undecided", covers)
	}
	tagsOnly, _, err := svc.Covers(ctx, importRequest(t, ""), paths, model.KindTrack)
	if err != nil {
		t.Fatalf("Covers: %v", err)
	}
	if got, want := coverSrcs(tagsOnly), []string{"b.mp3", "a.mp3", "copy.mp3"}; !slices.Equal(got, want) {
		t.Errorf("tags-only covers come from %v, want %v", got, want)
	}
}

// TestCoversNamesItselfInARefusal: a refusal of the tags-only read names that call.
func TestCoversNamesItselfInARefusal(t *testing.T) {
	t.Parallel()
	text := filepath.Join(t.TempDir(), "notes.txt")
	_, _, err := inbox.New(emptyStore{}, nil, nil, nil).Covers(context.Background(), importRequest(t, ""), []string{text}, model.KindTrack)
	var we *waxerr.Error
	if !errors.As(err, &we) || we.Op != "inbox.Covers" || we.Code != waxerr.CodeInvalid {
		t.Errorf("Covers of a text file = %v, want CodeInvalid from inbox.Covers", err)
	}
}

// heldReader reads through the real reader and, before each read, counts the pictures of the
// files it read before that something still holds.
type heldReader struct {
	read *meta.Adapter
	pics []weak.Pointer[model.ArtImage]
	held int
}

func (r *heldReader) look(fm *meta.FileMeta, err error) (*meta.FileMeta, error) {
	runtime.GC()
	for _, p := range r.pics {
		if p.Value() != nil {
			r.held++
		}
	}
	if err == nil && fm.CoverArt != nil {
		r.pics = append(r.pics, weak.Make(fm.CoverArt))
	}
	return fm, err
}

func (r *heldReader) Read(ctx context.Context, path string) (*meta.FileMeta, error) {
	return r.look(r.read.Read(ctx, path))
}

func (r *heldReader) ReadTags(ctx context.Context, path string) (*meta.FileMeta, error) {
	return r.look(r.read.ReadTags(ctx, path))
}

// TestPlanningAUnitLetsGoOfThePicturesItRead: a unit is planned, exactly or from its tags
// alone, holding no picture of a file it has read, however many pictures its files carry, as
// a playlist downloaded with each video's thumbnail does.
func TestPlanningAUnitLetsGoOfThePicturesItRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	var paths []string
	for i := 1; i <= 3; i++ {
		paths = append(paths, pictured(t, filepath.Join(dir, strconv.Itoa(i)+".mp3"), testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: "Video " + strconv.Itoa(i), Artist: "Band", Album: "Playlist", Track: i, Audio: testaudio.AudioWithSeed(byte(i))}),
			nil, testimage.TexturedPNG(t, 4, 4, uint32(i))))
	}
	r := &heldReader{read: meta.NewReader()}
	svc := inbox.New(emptyStore{}, r, nil, nil)
	if _, covers, err := svc.PlanCovers(ctx, importRequest(t, ""), paths, model.KindTrack); err != nil || len(covers) != 3 {
		t.Fatalf("PlanCovers = %d covers (err %v)", len(covers), err)
	}
	if covers, _, err := svc.Covers(ctx, importRequest(t, ""), paths, model.KindTrack); err != nil || len(covers) != 3 {
		t.Fatalf("Covers = %d covers (err %v)", len(covers), err)
	}
	if r.held != 0 {
		t.Errorf("planning held a picture of a file it had read %d times, want never", r.held)
	}
}

// pathsReader reads through the real reader and records every path it reads.
type pathsReader struct {
	read  *meta.Adapter
	paths []string
}

func (r *pathsReader) Read(ctx context.Context, path string) (*meta.FileMeta, error) {
	r.paths = append(r.paths, path)
	return r.read.Read(ctx, path)
}

func (r *pathsReader) ReadTags(ctx context.Context, path string) (*meta.FileMeta, error) {
	r.paths = append(r.paths, path)
	return r.read.ReadTags(ctx, path)
}

// TestCoversReadNoFileOfTheLibrary: a part downloaded again, at the place a part of a standing
// book holds, is held by the plan once it reads the standing part's title; read from its tags
// alone it is taken as landing, and nothing of the library is read, which may sit on a disk
// that sleeps or across a network.
func TestCoversReadNoFileOfTheLibrary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	standing := filepath.Join(t.TempDir(), "Dune - 01.mp3")
	stage(t, standing, testaudio.MP3Spec{Title: "Chapter 1", Artist: "Author", Album: "Dune", Track: 1, Audio: testaudio.AudioWithSeed(1)})
	staged := filepath.Join(t.TempDir(), "01.mp3")
	stage(t, staged, testaudio.MP3Spec{Title: "Chapter 1", Artist: "Author", Album: "Dune", Track: 1, Audio: testaudio.FramesAt(128, 200, 2)})
	r := &pathsReader{read: meta.NewReader()}
	svc := inbox.New(bookStore{part: model.File{PID: "F", Path: []byte(standing), DisplayPath: standing, EssenceHash: "e",
		DurationMS: 999_999}}, r, nil, nil)
	plan, _, err := svc.PlanCovers(ctx, importRequest(t, ""), []string{staged}, model.KindBook)
	if err != nil || plan.Actions[0].Code != inbox.HoldPlaceTaken || !slices.Contains(r.paths, standing) {
		t.Fatalf("plan = %+v (err %v), read %v; want the part held once the standing part's title was read", plan.Actions, err, r.paths)
	}
	r.paths = nil
	covers, book, err := svc.Covers(ctx, importRequest(t, ""), []string{staged}, model.KindBook)
	if err != nil || len(covers) != 1 || book.BookPID != "B" {
		t.Fatalf("Covers = %+v in book %q (err %v), want the part's cover in book B", covers, book.BookPID, err)
	}
	if slices.Contains(r.paths, standing) {
		t.Errorf("the tags-only read read %v, want nothing of the library", r.paths)
	}
}
