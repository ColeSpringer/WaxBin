package meta

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testimage"
	"github.com/colespringer/waxbin/model"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
)

func writeTemp(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestReadProjectsTags verifies the adapter projects WaxLabel's canonical tags
// and stream properties into model.Tags.
func TestReadProjectsTags(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "song.mp3", testaudio.BuildMP3("Midnight Drive", "The Foobars", "Night Moves", 3))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	tg := fm.Tags
	if tg.Title != "Midnight Drive" || tg.Artist != "The Foobars" || tg.Album != "Night Moves" || tg.TrackNo != 3 {
		t.Fatalf("tag projection wrong: %+v", tg)
	}
	if tg.Codec != "mp3" {
		t.Errorf("codec = %q, want normalized lowercase mp3", tg.Codec)
	}
	if tg.DurationMS <= 0 || tg.SampleRate != 44100 {
		t.Errorf("audio properties not read: dur=%d rate=%d", tg.DurationMS, tg.SampleRate)
	}
	if fm.EssenceHash == "" {
		t.Error("essence hash empty for a valid MP3")
	}
}

// TestEssenceStableAcrossRetag verifies the essence hash is tag-independent: two
// files with identical audio but different tags hash the same, while different
// audio hashes differently.
func TestEssenceStableAcrossRetag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	audio := testaudio.DefaultAudio()

	a := writeTemp(t, "a.mp3", testaudio.BuildMP3WithAudio("Title A", "Artist A", "Album A", 1, audio))
	b := writeTemp(t, "b.mp3", testaudio.BuildMP3WithAudio("Totally Different", "Other", "Else", 9, audio))
	c := writeTemp(t, "c.mp3", testaudio.BuildMP3WithAudio("Title A", "Artist A", "Album A", 1, testaudio.AudioWithSeed(0x40)))

	read := func(path string) string {
		fm, err := NewReader().Read(ctx, path)
		if err != nil {
			t.Fatalf("Read %s: %v", path, err)
		}
		if fm.EssenceHash == "" {
			t.Fatalf("empty essence for %s", path)
		}
		return fm.EssenceHash
	}

	if read(a) != read(b) {
		t.Error("essence changed across a pure retag; it must be tag-independent")
	}
	if read(a) == read(c) {
		t.Error("essence matched despite different audio; it must depend on the audio")
	}
}

// TestReadMissingFile surfaces an I/O error rather than panicking.
func TestReadMissingFile(t *testing.T) {
	t.Parallel()
	if _, err := NewReader().Read(context.Background(), filepath.Join(t.TempDir(), "nope.mp3")); err == nil {
		t.Fatal("expected an error reading a missing file")
	}
}

// TestReadToleratesUnsupportedFormat verifies a format WaxLabel cannot parse is
// still cataloged with a filename title and content-hash essence.
func TestReadToleratesUnsupportedFormat(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "track.wma", []byte("not a recognized audio container, just bytes"))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read should tolerate an unsupported format, got %v", err)
	}
	if fm.Tags.Title != "track" {
		t.Errorf("title = %q, want the filename-derived 'track'", fm.Tags.Title)
	}
	if fm.EssenceHash != "" {
		t.Errorf("essence = %q, want empty so the scanner falls back to the content hash", fm.EssenceHash)
	}
	if fm.Tags.Codec != "wma" {
		t.Errorf("codec = %q, want the extension-derived 'wma' for display", fm.Tags.Codec)
	}
}

// TestReadChainedOggFallsBackToContentHash: a stream rip is an Ogg file of several links,
// which the tag library measures whole but gives no essence digest. It still reads, at the
// length of every link, with an empty essence so the scanner falls back to the content hash.
func TestReadChainedOggFallsBackToContentHash(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "rip.ogg", testaudio.Fixture(t, "chained-2link.ogg"))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.EssenceHash != "" {
		t.Errorf("essence = %q, want empty so the scanner falls back to the content hash", fm.EssenceHash)
	}
	if fm.Tags.Codec != "vorbis" || fm.Tags.DurationMS < 1400 || fm.Tags.DurationMS > 1600 {
		t.Errorf("codec %q, duration %d ms, want vorbis and both links' 1.5 s", fm.Tags.Codec, fm.Tags.DurationMS)
	}
}

// TestReadWAVEssence verifies a pure-Go-decodable WAV gets a real essence hash
// and the lowercase pcm codec the analyze registry selects on.
func TestReadWAVEssence(t *testing.T) {
	t.Parallel()
	wav := testaudio.EncodeWAV16(22050, testaudio.RichSignal(22050, 2, testaudio.MusicalPartials, 1))
	p := writeTemp(t, "tone.wav", wav)
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.Codec != "pcm" {
		t.Errorf("WAV codec = %q, want pcm", fm.Tags.Codec)
	}
	if fm.EssenceHash == "" {
		t.Error("WAV essence hash empty")
	}
}

// TestReadCommentTakesFirst pins the projection of WaxLabel's multi-valued COMMENT
// onto WaxBin's single Comment field: the first value wins and the rest are dropped.
// Formats that carry several comments (Vorbis, AIFF ANNO, MP4 cmt, ID3 COMM) would
// otherwise have no defined answer for the one column the catalog stores.
func TestReadCommentTakesFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := writeTemp(t, "commented.mp3", testaudio.BuildMP3("T", "A", "Al", 1))
	if _, err := NewWriter().Apply(ctx, p, []TagEdit{{Key: "COMMENT", Values: []string{"  first  ", "second"}}}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	fm, err := NewReader().Read(ctx, p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.Comment != "first" {
		t.Errorf("Comment = %q, want trimmed first value %q", fm.Tags.Comment, "first")
	}
}

// TestReadLegacyOnlyTagsFallback covers the live defect: WaxLabel builds the
// canonical tag set from the authoritative container alone, so an MP3 carrying only
// an ID3v1 trailer used to catalog with no artist, no album, and a filename-derived
// title.
func TestReadLegacyOnlyTagsFallback(t *testing.T) {
	t.Parallel()
	raw := testaudio.AppendID3v1(testaudio.DefaultAudio(), "V1 Title", "V1 Only Artist", "V1 Album")
	p := writeTemp(t, "v1only.mp3", raw)

	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.Title != "V1 Title" {
		t.Errorf("Title = %q, want the ID3v1 title to beat the filename fallback", fm.Tags.Title)
	}
	if fm.Tags.Artist != "V1 Only Artist" {
		t.Errorf("Artist = %q, want the ID3v1 artist", fm.Tags.Artist)
	}
	if fm.Tags.Album != "V1 Album" {
		t.Errorf("Album = %q, want the ID3v1 album", fm.Tags.Album)
	}
	// Artist and Artists are filled together so the display field and the entity
	// list cannot disagree.
	if len(fm.Tags.Artists) != 1 || fm.Tags.Artists[0] != "V1 Only Artist" {
		t.Errorf("Artists = %v, want it filled alongside Artist", fm.Tags.Artists)
	}
}

// TestReadLegacyOnlyDate: foobar2000 dates an MP3 in its APEv2 tag, to the day where it is known.
func TestReadLegacyOnlyDate(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "ape.mp3", append(testaudio.DefaultAudio(), testaudio.APEv2Tag(testaudio.APEv2Item("Year", false, []byte("2019-03-08")))...))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if fm.Tags.Date != "2019-03-08" || fm.Tags.Year != 2019 {
		t.Errorf("dated %q, year %d, want 2019-03-08 and 2019", fm.Tags.Date, fm.Tags.Year)
	}
}

// TestReadLegacyOnlyCover: a cover that only a legacy container holds, an APEv2 tag on
// an MP3 (foobar2000's APEv2 tagging) or a stray ID3v2 tag ahead of a FLAC, is the file's
// cover when its own tags hold none, as a legacy title is its title, and the diagnostic
// says the cover came from there. A cover of its own outranks it.
func TestReadLegacyOnlyCover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	legacy := testimage.TexturedPNG(t, 8, 8, 7)
	flac := testaudio.EncodeAs(t, "flac", "", 8000, testaudio.ReferenceSignal(8000, time.Second))
	apeMP3 := writeTemp(t, "ape.mp3", append(testaudio.DefaultAudio(), testaudio.APEv2Tag(
		testaudio.APEv2Item("Title", false, []byte("Ape Title")),
		testaudio.APEv2Item("Cover Art (Front)", true, append([]byte("cover.png\x00"), legacy...)))...))
	strayFLAC := writeTemp(t, "stray.flac", append(testaudio.ID3v23PictureTag(legacy), flac...))
	for _, p := range []string{apeMP3, strayFLAC} {
		fm, err := NewReader().Read(ctx, p)
		if err != nil {
			t.Fatalf("Read %s: %v", filepath.Base(p), err)
		}
		if fm.CoverArt == nil || !bytes.Equal(fm.CoverArt.Data, legacy) || fm.CoverArt.Source != model.SourceTag {
			t.Errorf("%s: cover = %+v, want the legacy container's picture", filepath.Base(p), fm.CoverArt)
		}
		if !slices.ContainsFunc(fm.Diagnostics, func(d model.FileDiagnostic) bool {
			return d.Code == model.DiagLegacyOnlyTags && strings.Contains(d.Detail, "cover")
		}) {
			t.Errorf("%s: diagnostics = %+v, want the legacy fill to name the cover", filepath.Base(p), fm.Diagnostics)
		}
	}

	own := testimage.TexturedPNG(t, 8, 8, 8)
	doc, err := waxlabel.ParseFile(ctx, strayFLAC)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := doc.Edit().AddPicture(waxlabel.Picture{Type: waxlabel.PicFrontCover, Data: own}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		t.Fatal(err)
	}
	if fm, err := NewReader().Read(ctx, strayFLAC); err != nil || fm.CoverArt == nil || !bytes.Equal(fm.CoverArt.Data, own) {
		t.Errorf("a FLAC with a cover of its own: cover %+v (err %v), want its own picture", fm.CoverArt, err)
	}
}

// TestLegacyFallbackNeverChangesIdentity is the assertion that guards the whole
// item graph. identity.TrackKey prefers "mbid:"+MBID over "essence:"+hash, and
// upsertItem creates a NEW item on an identity miss, so a legacy MBID promoted into
// Tags.MBID would re-key an existing item on the next full scan and orphan its PID,
// play state, ratings, and provenance. The fallback must fill display fields only.
func TestLegacyFallbackNeverChangesIdentity(t *testing.T) {
	t.Parallel()
	raw := testaudio.AppendID3v1(testaudio.DefaultAudio(), "V1 Title", "V1 Only Artist", "V1 Album")
	p := writeTemp(t, "v1only.mp3", raw)

	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.MBID != "" {
		t.Errorf("MBID = %q, want empty: a legacy container must never supply an identity key", fm.Tags.MBID)
	}
	if fm.Tags.BookSignal != model.NoBookSignal {
		t.Error("BookSignal set: a legacy container must never change an item's kind")
	}
	if key := identity.TrackKey(fm.Tags.MBID, fm.EssenceHash); !strings.HasPrefix(key, "essence:") {
		t.Errorf("identity key = %q, want an essence: key", key)
	}

	// The read applies no display fallback, since a caller may force the file to a book:
	// a book's title and author are its key, so a sort tag or a file name lending them
	// would re-key the book its parts group under.
	ctx := context.Background()
	book := writeTemp(t, "08 Part.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		TXXX: []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "Reader"}},
	}))
	bookKey := func() string {
		t.Helper()
		fm, err := NewReader().Read(ctx, book)
		if err != nil {
			t.Fatalf("Read book: %v", err)
		}
		if fm.Tags.BookSignal == model.NoBookSignal {
			t.Fatal("fixture did not classify as a book")
		}
		if d := findDiag(fm, model.DiagSortNameFallback); d != nil {
			t.Errorf("a book took a display fallback: %+v", d)
		}
		PromoteBookFields(&fm.Tags)
		author := fm.Tags.AlbumArtist
		if author == "" {
			author = fm.Tags.Artist
		}
		title := fm.Tags.Album
		if title == "" {
			title = fm.Tags.Title
		}
		return identity.BookKey(fm.Tags.ASIN, fm.Tags.ISBN, author, title, fm.Tags.Edition) + fmt.Sprintf("#%d", fm.Tags.TrackNo)
	}
	before := bookKey()
	if _, err := NewWriter().Apply(ctx, book, []TagEdit{
		{Key: "TITLESORT", Values: []string{"Part"}},
		{Key: "ARTISTSORT", Values: []string{"Writer"}},
		{Key: "ALBUMSORT", Values: []string{"Tome"}},
	}); err != nil {
		t.Fatalf("stage book sort tags: %v", err)
	}
	if after := bookKey(); after != before {
		t.Errorf("book key moved from %q to %q under the display fallbacks", before, after)
	}
}

// readTrack reads a file the way the scanner reads a track: the parse, then the display
// fallbacks, whose diagnostic joins the read's.
func readTrack(t *testing.T, ctx context.Context, path string) (*FileMeta, []string) {
	t.Helper()
	return readTrackIn(t, ctx, "", path)
}

// readTrackIn is readTrack for a file in the library rooted at root.
func readTrackIn(t *testing.T, ctx context.Context, root, path string) (*FileMeta, []string) {
	t.Helper()
	fm, err := NewReader().Read(ctx, path)
	if err != nil {
		t.Fatalf("%s: Read: %v", filepath.Base(path), err)
	}
	derived, d := DisplayFallbacks(&fm.Tags, root, path, fm.TitleFromName)
	if d != nil {
		fm.Diagnostics = append(fm.Diagnostics, *d)
	}
	return fm, derived
}

// findDiag returns the first diagnostic with code c, or nil.
func findDiag(fm *FileMeta, c model.DiagnosticCode) *model.FileDiagnostic {
	for i := range fm.Diagnostics {
		if fm.Diagnostics[i].Code == c {
			return &fm.Diagnostics[i]
		}
	}
	return nil
}

// TestSortTagsFillMissingDisplayFields: a file whose display tags are empty while its
// sort tags are set (iTunes writes sonm, soar and soal) catalogs under the sort
// spellings rather than a file-name title and no artist, and takes its number from the
// file name once the name's remainder is the title it ended up with.
func TestSortTagsFillMissingDisplayFields(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name string
		data []byte
	}{
		{"08 Parking Lot.m4a", testaudio.Fixture(t, "sample.m4a")},
		{"08 Parking Lot.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Genre: "Hip-Hop"})},
	} {
		p := writeTemp(t, c.name, c.data)
		if _, err := NewWriter().Apply(ctx, p, []TagEdit{
			{Key: "TITLE"}, {Key: "ARTIST"}, {Key: "ALBUM"}, {Key: "TRACKNUMBER"}, {Key: "TRACKTOTAL"},
			{Key: "TITLESORT", Values: []string{"Parking Lot"}},
			{Key: "ARTISTSORT", Values: []string{"Anderson .Paak"}},
			{Key: "ALBUMSORT", Values: []string{"Malibu"}},
		}); err != nil {
			t.Fatalf("%s: stage tags: %v", c.name, err)
		}
		fm, derived := readTrack(t, ctx, p)
		if want := []string{"title", "artist", "album", "track_no"}; !slices.Equal(derived, want) {
			t.Errorf("%s: derived = %v, want %v", c.name, derived, want)
		}
		tg := fm.Tags
		if tg.Title != "Parking Lot" || tg.Artist != "Anderson .Paak" || tg.Album != "Malibu" || tg.TrackNo != 8 {
			t.Errorf("%s: title/artist/album/track = %q/%q/%q/%d, want Parking Lot/Anderson .Paak/Malibu/8",
				c.name, tg.Title, tg.Artist, tg.Album, tg.TrackNo)
		}
		if len(tg.Artists) != 1 || tg.Artists[0] != "Anderson .Paak" {
			t.Errorf("%s: Artists = %v, want it filled alongside Artist", c.name, tg.Artists)
		}
		d := findDiag(fm, model.DiagSortNameFallback)
		if d == nil || d.Severity != model.SeverityInfo {
			t.Fatalf("%s: diagnostics = %+v, want an info sort_name_fallback", c.name, fm.Diagnostics)
		}
		for _, f := range []string{"title", "artist", "album", "track"} {
			if !strings.Contains(d.Detail, f) {
				t.Errorf("%s: detail %q does not name %s", c.name, d.Detail, f)
			}
		}
	}
}

// TestSortTagFallbackSkipsInvertedForms: a sort value with a comma is the inverted form
// ("Paak, Anderson", "Wall, The") and would mint the wrong entity as a display name, so
// it is left, and the diagnostic names what was left and why the field stayed empty.
func TestSortTagFallbackSkipsInvertedForms(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song"}))
	if _, err := NewWriter().Apply(ctx, p, []TagEdit{
		{Key: "ARTISTSORT", Values: []string{"Paak, Anderson"}},
		{Key: "ALBUMSORT", Values: []string{"Wall, The"}},
	}); err != nil {
		t.Fatalf("stage tags: %v", err)
	}
	fm, _ := readTrack(t, ctx, p)
	if fm.Tags.Artist != "" || fm.Tags.Album != "" {
		t.Errorf("artist/album = %q/%q, want both left empty", fm.Tags.Artist, fm.Tags.Album)
	}
	d := findDiag(fm, model.DiagSortNameFallback)
	if d == nil {
		t.Fatalf("diagnostics = %+v, want a sort_name_fallback naming the skipped values", fm.Diagnostics)
	}
	for _, v := range []string{"Paak, Anderson", "Wall, The"} {
		if !strings.Contains(d.Detail, v) {
			t.Errorf("detail %q does not name %q", d.Detail, v)
		}
	}
}

// TestFileNameNumberNeedsTheTitle: a leading number is taken from the file name only
// when the rest of the name is the title, so "08 Parking Lot" numbers "Parking Lot" and
// a name about something else numbers nothing; a tagged number always wins.
func TestFileNameNumberNeedsTheTitle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name       string
		spec       testaudio.MP3Spec
		disc, want int
	}{
		{"1-03 - Song Name.mp3", testaudio.MP3Spec{Title: "Song Name"}, 1, 3},
		{"03. song name.mp3", testaudio.MP3Spec{Title: "Song Name"}, 0, 3},
		{"03 Other Thing.mp3", testaudio.MP3Spec{Title: "Song Name"}, 0, 0},
		{"03 Song Name.mp3", testaudio.MP3Spec{Title: "Song Name", Track: 5}, 0, 5},
	} {
		p := writeTemp(t, c.name, testaudio.BuildMP3FromSpec(c.spec))
		fm, _ := readTrack(t, ctx, p)
		if fm.Tags.TrackNo != c.want || fm.Tags.DiscNo != c.disc {
			t.Errorf("%s: disc/track = %d/%d, want %d/%d", c.name, fm.Tags.DiscNo, fm.Tags.TrackNo, c.disc, c.want)
		}
		if fm.Tags.Title != "Song Name" {
			t.Errorf("%s: title = %q, want the tagged title kept", c.name, fm.Tags.Title)
		}
	}
	// A file-name title loses its number prefix with the number taken.
	p := writeTemp(t, "07 - Untagged Song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Genre: "Rock"}))
	fm, _ := readTrack(t, ctx, p)
	if fm.Tags.Title != "Untagged Song" || fm.Tags.TrackNo != 7 {
		t.Errorf("title/track = %q/%d, want Untagged Song/7", fm.Tags.Title, fm.Tags.TrackNo)
	}
}

// TestLegacyFallbackAllowlistExcludesIdentityKeys pins the exclusion as a rule
// rather than as a property of whichever fixture happens to be handy: ID3v1 cannot
// express an MBID, so no MP3 fixture can catch a regression here.
func TestLegacyFallbackAllowlistExcludesIdentityKeys(t *testing.T) {
	t.Parallel()
	forbidden := []tag.Key{
		tag.MBRecordingID, tag.MBReleaseID, tag.MBReleaseGroupID, tag.MBArtistID,
		tag.MBAlbumArtistID, tag.MBReleaseTrackID, tag.MBWorkID, tag.MBDiscID,
		tag.ISRC, tag.Narrator, tag.MediaType,
	}
	for _, k := range forbidden {
		if legacyFallbackKeys[k] {
			t.Errorf("legacyFallbackKeys[%s] = true; it re-keys an item's identity or kind and must stay excluded", k)
		}
	}
}

// TestLegacyFallbackIsFillOnly verifies a legacy container never overrides a
// canonical value: the fallback exists to fill gaps, not to arbitrate.
func TestLegacyFallbackIsFillOnly(t *testing.T) {
	t.Parallel()
	base := testaudio.BuildMP3("V2 Title", "V2 Artist", "V2 Album", 3)
	p := writeTemp(t, "both.mp3", testaudio.AppendID3v1(base, "V1 Title", "V1 Artist", "V1 Album"))

	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.Title != "V2 Title" || fm.Tags.Artist != "V2 Artist" || fm.Tags.Album != "V2 Album" {
		t.Errorf("ID3v1 overrode the canonical ID3v2 set: %+v", fm.Tags)
	}
}

// TestBookFieldsTrimUntrimmedMediaType pins the trap in reading the typed
// projection: tag.Project does not trim, and MediaType is compared exactly, so a
// MEDIATYPE of " 2" would silently stop classifying the file as a book. No narrator
// is set here, so mediaType is the only thing that can classify it.
func TestBookFieldsTrimUntrimmedMediaType(t *testing.T) {
	t.Parallel()
	raw := testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "A Book", Artist: "Author", Album: "A Book",
		TXXX: []testaudio.TXXXFrame{{Desc: "MEDIATYPE", Value: " 2"}},
	})
	p := writeTemp(t, "book.mp3", raw)

	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.BookSignal != model.BookTagSignal {
		t.Error("no book signal for MEDIATYPE=\" 2\"; the projection is untrimmed and must be trimmed at the use site")
	}
}

// TestBookFieldsTrimUntrimmedNarrator covers the other untrimmed use site: a
// whitespace-only NARRATOR must not classify a file as a book.
func TestBookFieldsTrimUntrimmedNarrator(t *testing.T) {
	t.Parallel()
	raw := testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "A Song", Artist: "Band", Album: "An Album",
		TXXX: []testaudio.TXXXFrame{{Desc: "NARRATOR", Value: "   "}},
	})
	p := writeTemp(t, "song.mp3", raw)

	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.BookSignal != model.NoBookSignal {
		t.Error("a whitespace-only NARRATOR signaled a book; the value must be trimmed before the non-empty test")
	}
}

// TestReadTBPMIsTheTempo: ffmpeg carries an MP3's tempo frame into a FLAC, Ogg or
// Matroska file under its frame name, TBPM, which the reader takes as the tempo where the
// file states no BPM; a BPM outranks it.
func TestReadTBPMIsTheTempo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := writeTemp(t, "converted.flac", testaudio.EncodeAs(t, "flac", "", 8000, testaudio.ReferenceSignal(8000, time.Second)))
	stage := func(key, value string) {
		t.Helper()
		doc, err := waxlabel.ParseFile(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := doc.Edit().Set(tag.Key(key), value).Prepare()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
			t.Fatal(err)
		}
	}
	stage("TBPM", "128")
	fm, err := NewReader().Read(ctx, p)
	if err != nil || fm.Tags.BPM != 128 || fm.Tags.Custom["TBPM"] != nil {
		t.Fatalf("TBPM alone: bpm %d, custom %v (err %v), want 128 and no custom tag", fm.Tags.BPM, fm.Tags.Custom, err)
	}
	stage("BPM", "120")
	if fm, err = NewReader().Read(ctx, p); err != nil || fm.Tags.BPM != 120 {
		t.Errorf("BPM beside TBPM: bpm %d (err %v), want BPM's 120", fm.Tags.BPM, err)
	}
}

// TestReadComposerSort verifies a tagged COMPOSERSORT projects into
// Tags.ComposerSort and, the regression half, no longer lands as a custom tag:
// the key is reserved now that the scalar composer_sort surface owns it, so
// double-storing it in item_tag would shadow the modeled value.
func TestReadComposerSort(t *testing.T) {
	t.Parallel()
	raw := testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "A Song", Artist: "Band", Album: "An Album", Composer: "The Composer",
		TXXX: []testaudio.TXXXFrame{{Desc: "COMPOSERSORT", Value: "Composer, The"}},
	})
	p := writeTemp(t, "cs.mp3", raw)

	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.ComposerSort != "Composer, The" {
		t.Errorf("ComposerSort = %q, want the tagged sort name", fm.Tags.ComposerSort)
	}
	if _, ok := fm.Tags.Custom["COMPOSERSORT"]; ok {
		t.Error("COMPOSERSORT still collected as a custom tag; the reserved-key filter must exclude it")
	}
}

// TestReadTitleSortIsReserved: TITLESORT projects into Tags.TitleSort, which orders the
// item, and no longer lands as a custom tag beside it.
func TestReadTitleSortIsReserved(t *testing.T) {
	t.Parallel()
	raw := testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "東京", Artist: "Band", Album: "An Album",
		TXXX: []testaudio.TXXXFrame{{Desc: "TITLESORT", Value: "Tokyo"}},
	})
	fm, err := NewReader().Read(context.Background(), writeTemp(t, "ts.mp3", raw))
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.TitleSort != "Tokyo" {
		t.Errorf("TitleSort = %q, want the tagged spelling", fm.Tags.TitleSort)
	}
	if _, ok := fm.Tags.Custom["TITLESORT"]; ok || !model.IsReservedTagKey("TITLESORT") {
		t.Error("TITLESORT is still a custom tag; the reserved-key set must hold it")
	}
}

func TestParseSeries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in, name, seq string
	}{
		{"Stormlight Archive #2", "Stormlight Archive", "2"},
		{"Wheel of Time, Book 3", "Wheel of Time", "3"},
		{"Discworld #1.5", "Discworld", "1.5"},
		{"The Expanse, Volume 4", "The Expanse", "4"},
		{"Area 51", "Area 51", ""}, // a trailing number with no marker stays in the name
		{"Just A Series", "Just A Series", ""},
		{"", "", ""},
	}
	for _, c := range cases {
		name, seq := parseSeries(c.in)
		if name != c.name || seq != c.seq {
			t.Errorf("parseSeries(%q) = (%q,%q), want (%q,%q)", c.in, name, seq, c.name, c.seq)
		}
	}
}

func TestParseAbridged(t *testing.T) {
	t.Parallel()
	if a, ed := parseAbridged("The Hobbit (Unabridged)", "", ""); a == nil || *a || ed != "Unabridged" {
		t.Errorf("unabridged: got (%v,%q), want (false,Unabridged)", a, ed)
	}
	if a, ed := parseAbridged("Some Book [Abridged]", "", ""); a == nil || !*a || ed != "Abridged" {
		t.Errorf("abridged: got (%v,%q), want (true,Abridged)", a, ed)
	}
	if a, ed := parseAbridged("Plain Title", "", ""); a != nil || ed != "" {
		t.Errorf("unmarked: got (%v,%q), want (nil,\"\")", a, ed)
	}
}

func TestSplitCredits(t *testing.T) {
	t.Parallel()
	// Splits on the unambiguous delimiters ; / &.
	got := SplitCredits("Neil Gaiman & Terry Pratchett")
	if len(got) != 2 || got[0] != "Neil Gaiman" || got[1] != "Terry Pratchett" {
		t.Errorf("SplitCredits(&) = %v", got)
	}
	if got := SplitCredits("A; B / C"); len(got) != 3 {
		t.Errorf("SplitCredits(;/) = %v, want 3", got)
	}
	// Does NOT split a "Last, First" name on the comma, nor an entity containing "and".
	if got := SplitCredits("Tolkien, J.R.R."); len(got) != 1 {
		t.Errorf("SplitCredits(Last, First) = %v, want 1 (comma is not a split)", got)
	}
	if got := SplitCredits("Simon and Schuster"); len(got) != 1 {
		t.Errorf("SplitCredits(and) = %v, want 1 (\"and\" is not a split)", got)
	}
	if SplitCredits("  ") != nil {
		t.Error("blank should split to nil")
	}
}

func TestParseAbridgedBracketedOnly(t *testing.T) {
	t.Parallel()
	// The bracketed marker is detected...
	if a, _ := parseAbridged("The Hobbit (Unabridged)", "", ""); a == nil || *a {
		t.Error("(Unabridged) should yield abridged=false")
	}
	if a, _ := parseAbridged("Dune [Abridged]", "", ""); a == nil || !*a {
		t.Error("[Abridged] should yield abridged=true")
	}
	// ...but a bare word in real prose is NOT (no false positive, no key pollution).
	for _, s := range []string{
		"An Abridged History of Time", // a genuine title containing the word
		"unabridgedness study", "Bridged Worlds",
	} {
		if a, ed := parseAbridged(s, "", ""); a != nil || ed != "" {
			t.Errorf("parseAbridged(%q) = (%v,%q), want no match", s, a, ed)
		}
	}
}

// TestReadProjectsAcquisitionTags verifies the acquisition keys project into the
// model, and, the part that matters, that an acquisition date never reaches Year.
// Year is the release year of the WORK: it drives the year: field, the year facet,
// sort keys, and organize's {year} path token, so folding an acquisition date in
// would catalog a 1975 album downloaded in 2019 as year=2019.
func TestReadProjectsAcquisitionTags(t *testing.T) {
	t.Parallel()
	raw := testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Old Song", Artist: "Band", Album: "Old Album", Year: 1975,
		TXXX: []testaudio.TXXXFrame{
			{Desc: "SOURCE_URL", Value: "https://example.test/track/9"},
			{Desc: "SOURCE_ID", Value: "9"},
			{Desc: "ACQUISITION_DATE", Value: "2019-05-03"},
		},
	})
	p := writeTemp(t, "dl.mp3", raw)

	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	a := fm.Tags.Acquisition
	if a.SourceURL != "https://example.test/track/9" || a.SourceID != "9" {
		t.Errorf("acquisition = %+v", a)
	}
	if !a.Present() {
		t.Error("Present() = false with a source URL and ID")
	}
	want := time.Date(2019, 5, 3, 0, 0, 0, 0, time.UTC).UnixNano()
	if a.AcquiredAt != want {
		t.Errorf("AcquiredAt = %d, want %d (2019-05-03 UTC)", a.AcquiredAt, want)
	}
	if fm.Tags.Year != 1975 {
		t.Errorf("Year = %d, want the release year 1975: an acquisition date must never reach Year", fm.Tags.Year)
	}
}

// TestParseAcquiredAt covers the partial-date precisions WaxLabel accepts and the
// degradation rule: an unusable value yields 0, the store's "stamp it for me"
// sentinel, rather than a confidently wrong date.
func TestParseAcquiredAt(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want int64
	}{
		{"2019-05-03", time.Date(2019, 5, 3, 0, 0, 0, 0, time.UTC).UnixNano()},
		{"2019-05", time.Date(2019, 5, 1, 0, 0, 0, 0, time.UTC).UnixNano()},
		{"2019", time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()},
		{"  2019-05-03  ", time.Date(2019, 5, 3, 0, 0, 0, 0, time.UTC).UnixNano()},
		{"", 0},
		{"not a date", 0},
		{"2019-5-3", 0},             // not zero-padded canonical form
		{"2019-02-31", 0},           // calendar-checked
		{"0000-01-01", 0},           // year 0000 is not meaningful
		{"2019-05-03T10:00:00Z", 0}, // not a partial-date form
	}
	for _, c := range cases {
		if got := parseAcquiredAt(c.in); got != c.want {
			t.Errorf("parseAcquiredAt(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

// TestReadDiagnosesUnsupportedFormat verifies the unsupported-format branch now says
// why a file cataloged with no tags, instead of swallowing it silently.
func TestReadDiagnosesUnsupportedFormat(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "track.wma", []byte("not a recognized audio container, just bytes"))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(fm.Diagnostics) != 1 || fm.Diagnostics[0].Code != model.DiagUnsupportedFormat {
		t.Fatalf("diagnostics = %+v, want one unsupported_format", fm.Diagnostics)
	}
	if fm.Diagnostics[0].Severity != model.SeverityInfo {
		t.Errorf("severity = %q, want info: the file is cataloged, just untagged", fm.Diagnostics[0].Severity)
	}
}

// TestReadDiagnosesNoAudioFrames pins the severity rule for the ambiguous case. The
// upstream code's own doc says a no-audio-frames file "may be tag-only or truncated",
// so an unconditional error would permanently flag a legitimately tag-only MP3 as
// broken. It must be warn.
func TestReadDiagnosesNoAudioFrames(t *testing.T) {
	t.Parallel()
	// An ID3v2-tagged .mp3 whose essence region holds non-MPEG bytes.
	raw := testaudio.BuildMP3WithAudio("T", "A", "Al", 1, []byte("this is plainly not mpeg audio at all"))
	p := writeTemp(t, "notaudio.mp3", raw)

	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	var got *model.FileDiagnostic
	for i := range fm.Diagnostics {
		if fm.Diagnostics[i].Code == model.DiagCorruptAudio {
			got = &fm.Diagnostics[i]
		}
	}
	if got == nil {
		t.Fatalf("no corrupt_audio diagnostic; diagnostics = %+v", fm.Diagnostics)
	}
	if got.Severity != model.SeverityWarn {
		t.Errorf("severity = %q, want warn: the condition is ambiguous (tag-only OR truncated), "+
			"so an error would permanently flag a legitimately tag-only MP3", got.Severity)
	}
}

// TestReadDoesNotFoldWarningsWholesale is the negative control that keeps the
// diagnostic vocabulary curated. A trailing ID3v1 tag makes WaxLabel emit a warning,
// and conditions like it fire on most pre-2005 rips. Folding the warning set in
// wholesale would store millions of rows and leave the audit reporting problems on a
// healthy library. Only the named codes may become diagnostics.
func TestReadDoesNotFoldWarningsWholesale(t *testing.T) {
	t.Parallel()
	// This file provably carries a trailing-id3v1 warning upstream.
	raw := testaudio.AppendID3v1(testaudio.BuildMP3("T", "A", "Al", 1), "V1 T", "V1 A", "V1 Al")
	p := writeTemp(t, "healthy.mp3", raw)

	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	for _, d := range fm.Diagnostics {
		if d.Code == model.DiagCorruptAudio {
			t.Errorf("healthy file got a corrupt_audio diagnostic: %+v", d)
		}
	}
}

// TestParseLRCReportsDropped covers the signal the reporting parser exists for:
// telling a partly-broken sidecar from a plain-text one.
func TestParseLRCReportsDropped(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		text        string
		wantLines   int
		wantDropped int
		wantPartial bool
	}{
		{
			name:        "clean",
			text:        "[00:00.00]one\n[00:01.00]two\n",
			wantLines:   2,
			wantDropped: 0,
			wantPartial: false,
		},
		{
			// The signal: some lines timed, some not.
			name:        "partial",
			text:        "[00:00.00]good\n[bogus]bad timestamp\nuntimed text\n",
			wantLines:   1,
			wantDropped: 2,
			wantPartial: true,
		},
		{
			// The negative that carries the weight. A fully untimed .lrc reports every
			// line as dropped, and that is the ordinary case of plain text rather than
			// synced lyrics. Reporting it would flag a great many normal sidecars.
			name:        "all plain text",
			text:        "just some lyrics\nwith no timestamps at all\n",
			wantLines:   0,
			wantDropped: 2,
			wantPartial: false,
		},
		{
			// Recognized LRC structure is not "dropped".
			name:        "metadata tags are structure",
			text:        "[ar:Artist]\n[ti:Title]\n[offset:+500]\n\n[00:01.00]line\n",
			wantLines:   1,
			wantDropped: 0,
			wantPartial: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lines, dropped := ParseLRC(c.text)
			if len(lines) != c.wantLines {
				t.Errorf("lines = %d, want %d (%+v)", len(lines), c.wantLines, lines)
			}
			if len(dropped) != c.wantDropped {
				t.Errorf("dropped = %d, want %d (%v)", len(dropped), c.wantDropped, dropped)
			}
			if got := LRCPartial(lines, dropped); got != c.wantPartial {
				t.Errorf("LRCPartial = %v, want %v", got, c.wantPartial)
			}
		})
	}
}

// TestParseLRCIgnoresSectionHeaders: a bare [Chorus] is structure, not content, and
// upstream has counted it as a dropped line since 1.7 because its --strict refuses
// content it cannot store. Counting it here would report an ordinary sidecar as
// partly broken. A mistyped timestamp still counts, and so does a header with text
// after it, which the parser really did drop.
func TestParseLRCIgnoresSectionHeaders(t *testing.T) {
	t.Parallel()
	const bom = "\xef\xbb\xbf"
	// The same sheet under every line ending the parser accepts, and behind a BOM:
	// the header filter has to number lines the way the parser does.
	for _, text := range []string{
		"[00:01.00]a\n[Chorus]\n[00:02.00]b\n",
		"[00:01.00]a\r\n[Chorus]\r\n[00:02.00]b\r\n",
		"[00:01.00]a\r[Chorus]\r[00:02.00]b\r",
		bom + "[Chorus]\n[00:01.00]a\n[00:02.00]b\n",
	} {
		lines, dropped := ParseLRC(text)
		if len(lines) != 2 || len(dropped) != 0 || LRCPartial(lines, dropped) {
			t.Errorf("%q: lines = %d, dropped = %v; want 2 lines and no drops", text, len(lines), dropped)
		}
	}
	// Mixed endings: line 2 is the bad one, line 3 the header.
	if _, dropped := ParseLRC("[00:01.00]a\r\nbad line\r[Chorus]\n[00:02.00]b\n"); len(dropped) != 1 || dropped[0] != 2 {
		t.Errorf("dropped = %v, want only line 2", dropped)
	}
	for _, line := range []string{"[01:xx.00]b", "[01.23.45]", "[Chorus] [x2]"} {
		if _, dropped := ParseLRC("[00:01.00]a\n" + line + "\n"); len(dropped) != 1 || dropped[0] != 2 {
			t.Errorf("%q: dropped = %v, want line 2 counted", line, dropped)
		}
	}
}

// TestFormatLRCReadsBackThroughParseLRC: what FormatLRC prints is what ParseLRC reads,
// a line break inside a line's text printed as a space so the line stays one line.
func TestFormatLRCReadsBackThroughParseLRC(t *testing.T) {
	t.Parallel()
	lines := []model.SyncedLine{{TimeMS: 0, Text: "first"}, {TimeMS: 1500, Text: ""},
		{TimeMS: 61234, Text: "past a minute"}, {TimeMS: 61234, Text: "same time"}, {TimeMS: 3723004, Text: "past an hour"}}
	got, dropped := ParseLRC(FormatLRC(lines))
	if !slices.Equal(got, lines) || len(dropped) != 0 {
		t.Errorf("read back %+v (dropped %v), want %+v", got, dropped, lines)
	}
	text := FormatLRC([]model.SyncedLine{{TimeMS: 1000, Text: "two\nlines"}, {TimeMS: 2000, Text: "next"}})
	got, dropped = ParseLRC(text)
	want := []model.SyncedLine{{TimeMS: 1000, Text: "two lines"}, {TimeMS: 2000, Text: "next"}}
	if !slices.Equal(got, want) || len(dropped) != 0 {
		t.Errorf("%q read back as %+v (dropped %v), want %+v", text, got, dropped, want)
	}
	if FormatLRC(nil) != "" {
		t.Errorf("no lines printed %q", FormatLRC(nil))
	}
	// The last time a stored line carries is one the parser reads, and a time no
	// time.Duration holds prints there instead of wrapping around to the start.
	last := []model.SyncedLine{{TimeMS: model.MaxSyncedLineMS, Text: "last"}}
	if got, dropped := ParseLRC(FormatLRC(last)); !slices.Equal(got, last) || len(dropped) != 0 {
		t.Errorf("the last time read back as %+v (dropped %v), want %+v", got, dropped, last)
	}
	for _, ms := range []int64{model.MaxSyncedLineMS + 60_000, 9223372036855, 18446744073710, 1 << 50} {
		got, dropped := ParseLRC(FormatLRC([]model.SyncedLine{{TimeMS: ms, Text: "last"}}))
		if !slices.Equal(got, last) || len(dropped) != 0 {
			t.Errorf("a line at %d ms read back as %+v (dropped %v), want it at the last time", ms, got, dropped)
		}
	}
}

// TestCoverFromDocSkipsALinkedPicture: ID3 spells a URL as a picture with the "-->"
// MIME, whose bytes are the URL text. The last-resort rule takes the first picture
// with bytes whatever its format, so without the skip that URL would be stored as
// the file's cover art.
func TestCoverFromDocSkipsALinkedPicture(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := writeTemp(t, "linked.mp3", testaudio.BuildMP3("T", "A", "Al", 1))
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// Prepare refuses a link without the unrecognized-pictures option.
	plan, err := doc.Edit().
		AddPicture(waxlabel.Picture{Type: waxlabel.PicFrontCover, MIME: waxlabel.LinkMIME, Data: []byte("https://example.com/c.jpg")}).
		Prepare(waxlabel.WithVerifyEssence(), waxlabel.WithUnrecognizedPictures())
	if err != nil {
		t.Fatalf("prepare linked picture: %v", err)
	}
	if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		t.Fatalf("embed linked picture: %v", err)
	}

	fm, err := NewReader().Read(ctx, path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if fm.CoverArt != nil {
		t.Errorf("CoverArt = %+v, want nil; a URL is not a cover", fm.CoverArt)
	}
}

// TestWriteWarningsCapsMessage pins the bound at the seam that actually needs it.
// A tag_write_lost diagnostic's detail is this Message verbatim, and the writers
// that persist it (organize, the ReplayGain pass) do not cap it themselves, so this
// is the one place that can. It is also the case CapDetail's own doc names as its
// reason to exist. Upstream sanitizes the message but does not bound its length.
func TestWriteWarningsCapsMessage(t *testing.T) {
	t.Parallel()
	huge := strings.Repeat("A", 1<<20)
	ws := []waxlabel.Warning{{
		Code:    waxlabel.WarnValueDropped,
		Message: "cannot store " + huge,
		Keys:    []tag.Key{tag.TrackNumber},
	}}
	got := writeWarnings(ws)
	if len(got) != 1 {
		t.Fatalf("warnings = %d, want 1", len(got))
	}
	if len(got[0].Message) > model.MaxDetailBytes {
		t.Errorf("Message is %d bytes, want <= %d: an unbounded file-derived snippet reaches the catalog",
			len(got[0].Message), model.MaxDetailBytes)
	}
	if !got[0].Unrepresented {
		t.Error("value-dropped must be classified unrepresented")
	}
}

// TestWriteWarningsFansOutKeysAndSurvivesKeyless covers the two shapes the warning
// vocabulary allows: a multi-key warning becomes one entry per key, and a keyless
// one is carried rather than indexed into (Keys is documented as empty for warnings
// that name no key, so w.Keys[0] would panic).
func TestWriteWarningsFansOutKeysAndSurvivesKeyless(t *testing.T) {
	t.Parallel()
	ws := []waxlabel.Warning{
		{Code: waxlabel.WarnValueDropped, Message: "two keys", Keys: []tag.Key{tag.TrackNumber, tag.DiscNumber}},
		{Code: waxlabel.WarnValueCoerced, Message: "no key at all"},
	}
	got := writeWarnings(ws)
	if len(got) != 3 {
		t.Fatalf("entries = %d, want 3 (2 fanned out + 1 keyless)", len(got))
	}
	if got[0].Key != string(tag.TrackNumber) || got[1].Key != string(tag.DiscNumber) {
		t.Errorf("fan-out keys = %q/%q", got[0].Key, got[1].Key)
	}
	if got[2].Key != "" || !got[2].Unrepresented {
		t.Errorf("keyless entry = %+v, want an empty key and still unrepresented", got[2])
	}
}

// TestReadsBookIdentifierTags covers the three fields the reader used to drop. They
// matter beyond display: a field the reader ignores is one the scanner clears on
// every content-changed rescan, so nothing written to disk could survive.
func TestReadsBookIdentifierTags(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "book.m4b", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "The Hobbit", Artist: "J.R.R. Tolkien", AlbumArtist: "J.R.R. Tolkien",
		Album: "The Hobbit", Label: "HarperCollins",
		TXXX: []testaudio.TXXXFrame{
			{Desc: "ASIN", Value: "B002V0QUOC"},
			{Desc: "ISBN", Value: "9780261102217"},
		},
	}))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.BookSignal == model.NoBookSignal {
		t.Fatal("fixture did not classify as a book")
	}
	PromoteBookFields(&fm.Tags)
	if fm.Tags.ASIN != "B002V0QUOC" || fm.Tags.ISBN != "9780261102217" {
		t.Errorf("asin/isbn = %q/%q, want the tagged values", fm.Tags.ASIN, fm.Tags.ISBN)
	}
	// A book's PUBLISHER and an album's LABEL are one frame; for a book it is the publisher.
	if fm.Tags.Publisher != "HarperCollins" {
		t.Errorf("publisher = %q, want HarperCollins", fm.Tags.Publisher)
	}
	// Promoted out of the custom map, so one value does not report through two surfaces.
	for _, k := range []string{"ASIN", "ISBN", "LABEL"} {
		if v, ok := fm.Tags.Custom[k]; ok {
			t.Errorf("custom[%s] = %v, want it promoted to the typed field", k, v)
		}
	}
}

// TestReadsBookDescriptiveTags covers subtitle, edition, and description, the last book
// fields the reader left out. SUBTITLE and EDITION ride custom keys the book path
// promotes; DESCRIPTION is the typed key. An explicit EDITION outranks the edition the
// bracketed abridged marker derives, while the marker still decides the flag.
func TestReadsBookDescriptiveTags(t *testing.T) {
	t.Parallel()
	const blurb = "Bilbo Baggins is a hobbit who enjoys a comfortable life."
	p := writeTemp(t, "book.m4b", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "The Hobbit", Artist: "J.R.R. Tolkien", AlbumArtist: "J.R.R. Tolkien",
		Album: "The Hobbit (Unabridged)",
		TXXX: []testaudio.TXXXFrame{
			{Desc: "SUBTITLE", Value: "There and Back Again"},
			{Desc: "EDITION", Value: "75th Anniversary Edition"},
			{Desc: "DESCRIPTION", Value: blurb},
		},
	}))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.BookSignal == model.NoBookSignal {
		t.Fatal("fixture did not classify as a book")
	}
	PromoteBookFields(&fm.Tags)
	if fm.Tags.Subtitle != "There and Back Again" {
		t.Errorf("subtitle = %q, want the SUBTITLE value", fm.Tags.Subtitle)
	}
	if fm.Tags.Edition != "75th Anniversary Edition" {
		t.Errorf("edition = %q, want the explicit EDITION over the marker's Unabridged", fm.Tags.Edition)
	}
	if fm.Tags.Abridged == nil || *fm.Tags.Abridged {
		t.Errorf("abridged = %v, want the marker still read as unabridged", fm.Tags.Abridged)
	}
	if fm.Tags.Description != blurb {
		t.Errorf("description = %q, want the DESCRIPTION value", fm.Tags.Description)
	}
	for _, k := range []string{"SUBTITLE", "EDITION"} {
		if v, ok := fm.Tags.Custom[k]; ok {
			t.Errorf("custom[%s] = %v, want it promoted to the typed field", k, v)
		}
	}

	// A track keeps both as custom tags, as it keeps an ASIN.
	p = writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Airbag", Artist: "Radiohead", Album: "OK Computer",
		TXXX: []testaudio.TXXXFrame{
			{Desc: "SUBTITLE", Value: "Live"},
			{Desc: "EDITION", Value: "Collector's"},
		},
	}))
	fm, err = NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read track: %v", err)
	}
	if fm.Tags.Subtitle != "" || fm.Tags.Edition != "" {
		t.Errorf("track subtitle/edition = %q/%q, want empty (books only)", fm.Tags.Subtitle, fm.Tags.Edition)
	}
	if got := fm.Tags.Custom["SUBTITLE"]; len(got) != 1 || got[0] != "Live" {
		t.Errorf("track custom[SUBTITLE] = %v, want the tagged value preserved", got)
	}
	if got := fm.Tags.Custom["EDITION"]; len(got) != 1 || got[0] != "Collector's" {
		t.Errorf("track custom[EDITION] = %v, want the tagged value preserved", got)
	}
}

// TestBookEditionTagSetsAbridgedFlag: an explicit EDITION that is itself the abridged
// word sets the flag the marker would have, so the pair parseAbridged returns together
// stays a pair; any other edition leaves the flag to the marker.
func TestBookEditionTagSetsAbridgedFlag(t *testing.T) {
	t.Parallel()
	read := func(edition string) model.Tags {
		t.Helper()
		p := writeTemp(t, "book.m4b", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: "The Hobbit", Artist: "J.R.R. Tolkien", AlbumArtist: "J.R.R. Tolkien",
			Album: "The Hobbit",
			TXXX:  []testaudio.TXXXFrame{{Desc: "EDITION", Value: edition}},
		}))
		fm, err := NewReader().Read(context.Background(), p)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		PromoteBookFields(&fm.Tags)
		return fm.Tags
	}
	if got := read("Abridged"); got.Edition != "Abridged" || got.Abridged == nil || !*got.Abridged {
		t.Errorf("EDITION=Abridged read as edition %q, abridged %v; want the flag set", got.Edition, got.Abridged)
	}
	if got := read("unabridged"); got.Edition != "unabridged" || got.Abridged == nil || *got.Abridged {
		t.Errorf("EDITION=unabridged read as edition %q, abridged %v; want the flag cleared", got.Edition, got.Abridged)
	}
	if got := read("75th Anniversary Edition"); got.Abridged != nil {
		t.Errorf("a named edition set abridged=%v, want the flag left unknown", *got.Abridged)
	}
}

// TestBookSubtitleFallsBackToTIT3: Mp3tag and Picard write a SUBTITLE field to the ID3
// TIT3 frame, which the tag library surfaces as a custom key of that name, so a book
// reads it when no SUBTITLE key is present. SUBTITLE wins when both are, since it is the
// key the write-back writes. A track keeps TIT3 as the custom tag it always was.
func TestBookSubtitleFallsBackToTIT3(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "book.m4b", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "The Hobbit", Artist: "J.R.R. Tolkien", AlbumArtist: "J.R.R. Tolkien",
		Album: "The Hobbit", Subtitle: "There and Back Again",
	}))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	PromoteBookFields(&fm.Tags)
	if fm.Tags.Subtitle != "There and Back Again" {
		t.Errorf("subtitle = %q, want the TIT3 value", fm.Tags.Subtitle)
	}
	if v, ok := fm.Tags.Custom["TIT3"]; ok {
		t.Errorf("custom[TIT3] = %v, want it promoted to the subtitle", v)
	}

	p = writeTemp(t, "book.m4b", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "The Hobbit", Artist: "J.R.R. Tolkien", AlbumArtist: "J.R.R. Tolkien",
		Album: "The Hobbit", Subtitle: "From TIT3",
		TXXX: []testaudio.TXXXFrame{{Desc: "SUBTITLE", Value: "From SUBTITLE"}},
	}))
	if fm, err = NewReader().Read(context.Background(), p); err != nil {
		t.Fatalf("Read: %v", err)
	}
	PromoteBookFields(&fm.Tags)
	if fm.Tags.Subtitle != "From SUBTITLE" {
		t.Errorf("subtitle = %q, want SUBTITLE to outrank TIT3", fm.Tags.Subtitle)
	}

	p = writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Airbag", Artist: "Radiohead", Album: "OK Computer", Subtitle: "Live",
	}))
	if fm, err = NewReader().Read(context.Background(), p); err != nil {
		t.Fatalf("Read track: %v", err)
	}
	if got := fm.Tags.Custom["TIT3"]; len(got) != 1 || got[0] != "Live" {
		t.Errorf("track custom[TIT3] = %v, want the frame kept as a custom tag", got)
	}
}

// TestBookOwnedTagKeysPromote ties the reader to model.BookOwnedTagKeys, the list the
// store refuses as custom tags on a book: every key in it must be one PromoteBookFields
// promotes out of the custom map, or the store would refuse a tag the reader then stores.
func TestBookOwnedTagKeysPromote(t *testing.T) {
	t.Parallel()
	keys := model.BookOwnedTagKeys()
	if len(keys) == 0 {
		t.Fatal("BookOwnedTagKeys is empty")
	}
	var frames []testaudio.TXXXFrame
	for _, k := range keys {
		frames = append(frames, testaudio.TXXXFrame{Desc: k, Value: "value for " + k})
	}
	p := writeTemp(t, "book.m4b", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "The Hobbit", Artist: "J.R.R. Tolkien", AlbumArtist: "J.R.R. Tolkien",
		Album: "The Hobbit", TXXX: frames,
	}))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	PromoteBookFields(&fm.Tags)
	for _, k := range keys {
		if v, ok := fm.Tags.Custom[k]; ok {
			t.Errorf("book custom[%s] = %v, want the key promoted to its typed field", k, v)
		}
	}
	p = writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Airbag", Artist: "Radiohead", Album: "OK Computer", TXXX: frames,
	}))
	if fm, err = NewReader().Read(context.Background(), p); err != nil {
		t.Fatalf("Read track: %v", err)
	}
	for _, k := range keys {
		if _, ok := fm.Tags.Custom[k]; !ok {
			t.Errorf("track custom[%s] missing, want a book-owned key kept as a custom tag on a track", k)
		}
	}
}

// TestMP4BookDescriptiveRoundTrip writes the three descriptive keys into a real MP4
// container and reads them back: DESCRIPTION has a dedicated atom, SUBTITLE and EDITION
// go through freeform atoms, and neither path is reached by the MP3 bytes the other book
// fixtures wrap in a .m4b name.
func TestMP4BookDescriptiveRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := writeTemp(t, "book.m4b", testaudio.Fixture(t, "sample.m4a"))
	const blurb = "Bilbo Baggins is a hobbit who enjoys a comfortable life."
	res, err := NewWriter().Apply(ctx, p, []TagEdit{
		{Key: "SUBTITLE", Values: []string{"There and Back Again"}},
		{Key: "EDITION", Values: []string{"75th Anniversary Edition"}},
		{Key: "DESCRIPTION", Values: []string{blurb}},
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Changed {
		t.Fatal("Apply reported no change")
	}
	for _, w := range res.Warnings {
		if w.Unrepresented {
			t.Errorf("unrepresented on MP4: %s %s", w.Key, w.Message)
		}
	}
	fm, err := NewReader().Read(ctx, p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.BookSignal == model.NoBookSignal {
		t.Fatal("fixture did not classify as a book")
	}
	PromoteBookFields(&fm.Tags)
	if fm.Tags.Subtitle != "There and Back Again" || fm.Tags.Edition != "75th Anniversary Edition" || fm.Tags.Description != blurb {
		t.Errorf("subtitle/edition/description = %q/%q/%q, want the written values back from the MP4 atoms",
			fm.Tags.Subtitle, fm.Tags.Edition, fm.Tags.Description)
	}
	for _, k := range []string{"SUBTITLE", "EDITION"} {
		if v, ok := fm.Tags.Custom[k]; ok {
			t.Errorf("custom[%s] = %v, want it promoted", k, v)
		}
	}
}

// TestTrackKeepsLabelAsLabel: the shared frame must still mean "label" for music.
func TestTrackKeepsLabelAsLabel(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Airbag", Artist: "Radiohead", Album: "OK Computer", Label: "Parlophone",
	}))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.BookSignal != model.NoBookSignal {
		t.Fatal("music fixture classified as a book")
	}
	if fm.Tags.Label != "Parlophone" {
		t.Errorf("label = %q, want Parlophone", fm.Tags.Label)
	}
	if fm.Tags.Publisher != "" {
		t.Errorf("publisher = %q on a track, want empty (books only)", fm.Tags.Publisher)
	}
}

// TestTrackKeepsASINAsCustomTag: a music release can carry an ASIN, and only a book
// promotes it to a typed field. Reserving the key globally would drop it from every
// track that has one, since only a caller that has decided the file is a book promotes.
func TestTrackKeepsASINAsCustomTag(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Airbag", Artist: "Radiohead", Album: "OK Computer",
		TXXX: []testaudio.TXXXFrame{{Desc: "ASIN", Value: "B000002UB1"}},
	}))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got := fm.Tags.Custom["ASIN"]; len(got) != 1 || got[0] != "B000002UB1" {
		t.Errorf("track custom[ASIN] = %v, want the tagged value preserved", got)
	}
	if fm.Tags.ASIN != "" {
		t.Errorf("track ASIN typed field = %q, want empty (books only)", fm.Tags.ASIN)
	}
}

// TestReadsMediaAndReleaseCountry covers the scan-side source for the two columns the
// release matcher falls back to. Both are promoted out of the custom-tag map.
func TestReadsMediaAndReleaseCountry(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Airbag", Artist: "Radiohead", Album: "OK Computer",
		TXXX: []testaudio.TXXXFrame{
			{Desc: "MEDIA", Value: `12" Vinyl`},
			{Desc: "RELEASECOUNTRY", Value: "GB"},
		},
	}))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.Media != `12" Vinyl` {
		t.Errorf("media = %q, want the tagged value verbatim", fm.Tags.Media)
	}
	if fm.Tags.Country != "GB" {
		t.Errorf("country = %q, want GB", fm.Tags.Country)
	}
	for _, k := range []string{"MEDIA", "RELEASECOUNTRY"} {
		if v, ok := fm.Tags.Custom[k]; ok {
			t.Errorf("custom[%s] = %v, want it promoted to the typed field", k, v)
		}
	}
}

// TestReadsFoldedWireSpellings: WaxLabel folds the Matroska-native frame spellings onto
// their canonical keys on every format's read path now, not just Matroska's, so an ID3
// TXXX frame under one of them reaches the typed field instead of the custom-tag map.
// The spelling is reserved besides, which is what retires the rows an older scan stored.
func TestReadsFoldedWireSpellings(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Airbag", Artist: "Radiohead", Album: "OK Computer",
		TXXX: []testaudio.TXXXFrame{
			{Desc: "CATALOG_NUMBER", Value: "NODATA 02"},
			{Desc: "TOTAL_PARTS", Value: "12"},
			{Desc: "DATE_RELEASED", Value: "1997-05-21"},
		},
	}))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.CatalogNumber != "NODATA 02" {
		t.Errorf("catalogNumber = %q, want the CATALOG_NUMBER value", fm.Tags.CatalogNumber)
	}
	if fm.Tags.TrackTotal != 12 {
		t.Errorf("trackTotal = %d, want 12 from TOTAL_PARTS", fm.Tags.TrackTotal)
	}
	if fm.Tags.Year != 1997 {
		t.Errorf("year = %d, want 1997 from DATE_RELEASED", fm.Tags.Year)
	}
	for _, k := range []string{"CATALOG_NUMBER", "TOTAL_PARTS", "DATE_RELEASED", "CATALOGNUMBER"} {
		if v, ok := fm.Tags.Custom[k]; ok {
			t.Errorf("custom[%s] = %v, want it folded onto the typed field", k, v)
		}
	}
}

// TestReadsPicardsReleaseCountrySpelling: Picard writes its own TXXX description, which
// WaxLabel folds onto the canonical RELEASECOUNTRY key, so the reader needs to know only
// that one. Neither spelling may leak into the custom-tag map.
func TestReadsPicardsReleaseCountrySpelling(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Airbag", Artist: "Radiohead", Album: "OK Computer",
		TXXX: []testaudio.TXXXFrame{{Desc: "MusicBrainz Album Release Country", Value: "GB"}},
	}))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.Country != "GB" {
		t.Errorf("country = %q, want GB from the Picard spelling", fm.Tags.Country)
	}
	for _, k := range []string{"RELEASECOUNTRY", "MUSICBRAINZ ALBUM RELEASE COUNTRY"} {
		if v, ok := fm.Tags.Custom[k]; ok {
			t.Errorf("custom[%s] = %v, want it promoted to the typed field", k, v)
		}
	}
}

// TestDisagreeingCountrySpellingsReadAsAbsent: both spellings fold onto one key, so a
// file carrying two of them surfaces two values (which WaxLabel lints as
// single-valued-multi). Two that disagree read as absent, because a guess would feed a
// matcher that writes a permanent release id.
func TestDisagreeingCountrySpellingsReadAsAbsent(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Airbag", Artist: "Radiohead", Album: "OK Computer",
		TXXX: []testaudio.TXXXFrame{
			{Desc: "RELEASECOUNTRY", Value: "GB"},
			{Desc: "MusicBrainz Album Release Country", Value: "US"},
		},
	}))
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm.Tags.Country != "" {
		t.Errorf("country = %q, want empty when the two values disagree", fm.Tags.Country)
	}

	// Agreeing values still read, case-insensitively.
	q := writeTemp(t, "agree.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
		Title: "Airbag", Artist: "Radiohead", Album: "OK Computer",
		TXXX: []testaudio.TXXXFrame{
			{Desc: "RELEASECOUNTRY", Value: "GB"},
			{Desc: "MusicBrainz Album Release Country", Value: "gb"},
		},
	}))
	fm2, err := NewReader().Read(context.Background(), q)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if fm2.Tags.Country != "GB" {
		t.Errorf("country = %q, want GB when the values agree", fm2.Tags.Country)
	}
}

// TestReadsBPM covers the numeric projection of a text tag. ID3 stores whatever the
// tagger wrote, so the reader has to fold a fractional value onto the integer column,
// and it rounds to nearest through the same rule the MP4 tmpo atom applies. A value the
// key does not accept reads as absent rather than as a partial parse, and neither the
// canonical key nor the ID3 frame spelling may survive as a custom tag.
func TestReadsBPM(t *testing.T) {
	t.Parallel()
	cases := []struct {
		tagged string
		want   int
	}{
		{"128", 128},
		{"174.6", 175}, // fractional, rounds to nearest
		{"174.4", 174},
		{"0174", 174}, // a respell, not a round
		{"", 0},
		{"fast", 0},
		{"-3", 0},    // no sign: the tmpo atom stores an unsigned magnitude
		{"70000", 0}, // above the two-byte ceiling
		{"1e3", 0},   // scientific notation is not the conventional decimal form
	}
	for _, c := range cases {
		p := writeTemp(t, "bpm.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{
			Title: "Airbag", Artist: "Radiohead", Album: "OK Computer", BPM: c.tagged,
		}))
		fm, err := NewReader().Read(context.Background(), p)
		if err != nil {
			t.Fatalf("Read(%q): %v", c.tagged, err)
		}
		if fm.Tags.BPM != c.want {
			t.Errorf("BPM for TBPM %q = %d, want %d", c.tagged, fm.Tags.BPM, c.want)
		}
		for _, k := range []string{"BPM", "TBPM"} {
			if v, ok := fm.Tags.Custom[k]; ok {
				t.Errorf("custom[%s] = %v, want it folded onto the typed field", k, v)
			}
		}
	}
}

// TestBPMCeilingMatchesTagLibrary keeps model.MaxBPM in step with the value the tag
// library accepts. The store enforces the ceiling and cannot import the tag library, so
// this is what catches a WaxLabel release that moves it.
func TestBPMCeilingMatchesTagLibrary(t *testing.T) {
	t.Parallel()
	if !tag.ValidBPMValue(tag.BPM, strconv.Itoa(model.MaxBPM)) {
		t.Errorf("model.MaxBPM = %d is rejected by tag.ValidBPMValue", model.MaxBPM)
	}
	if tag.ValidBPMValue(tag.BPM, strconv.Itoa(model.MaxBPM+1)) {
		t.Errorf("tag.ValidBPMValue accepts %d, above model.MaxBPM", model.MaxBPM+1)
	}
}

// TestWritesWholeBPMToMP4 pins the MP4 half of the BPM surface. testaudio has no MP4
// tag writer, so the fixture is an encoded m4a tagged through WaxBin's own writer and
// read back. The tmpo atom stores a whole number, so writing one must not report the
// value as unrepresented, and the round-trip must return the number that went in.
func TestWritesWholeBPMToMP4(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const rate = 44100
	sig := testaudio.ReferenceSignal(rate, 1200*time.Millisecond)
	// Progressive, not the format default: a fragmented MP4 refuses a tag rewrite.
	p := writeTemp(t, "tone.m4a", testaudio.EncodeAs(t, "aac", "progressive", rate, sig))

	res, err := NewWriter().Apply(ctx, p, []TagEdit{{Key: "BPM", Values: []string{"128"}}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, w := range res.Warnings {
		if w.Unrepresented {
			t.Errorf("whole-number BPM write reported unrepresented: %+v", w)
		}
	}
	fm, err := NewReader().Read(ctx, p)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if fm.Tags.BPM != 128 {
		t.Errorf("BPM read back = %d, want 128", fm.Tags.BPM)
	}
}

// TestReservedWireSpellingsAreFolded pins the premise the wire-spelling
// reservations rest on: each one is a recognized alias of a canonical key, so a
// value tagged under it folds rather than vanishing, and an edit under it
// retargets the canonical frame. If a WaxLabel bump drops one from its alias
// table, reserving it would strand real values, and this fails at the bump.
// TBPM is absent by design: it is an ID3 frame name the ID3 mapping folds, not a
// global alias, and its read projection is pinned by the BPM tests.
func TestReservedWireSpellingsAreFolded(t *testing.T) {
	t.Parallel()
	spellings := []string{
		"PART_NUMBER", "TOTAL_PARTS", "TOTAL_DISCS", "LEAD_PERFORMER",
		"DATE_RECORDED", "DATE_RELEASED", "DATE_RELEASE", "DATE_ORIGINAL",
		"ORIGINAL_DATE", "ENCODED_BY", "CATALOG_NUMBER", "PUBLISHER",
		"REMIXED_BY", "CONTENT_GROUP",
	}
	for _, s := range spellings {
		k, ok := tag.AliasKey(s)
		if !ok {
			t.Errorf("%s is reserved as a folded spelling but tag.AliasKey no longer recognizes it", s)
			continue
		}
		if strings.EqualFold(string(k), s) {
			t.Errorf("%s aliases onto itself; reserving it would drop the value", s)
		}
		if !model.IsReservedTagKey(s) {
			t.Errorf("%s missing from reservedTagKeys; this list is stale", s)
		}
	}
}

// TestReadFoldsFormatLabels pins the catalog vocabulary for the containers WaxLabel
// 1.6 started parsing. Monkey's Audio reports itself by name; the catalog keeps the
// "ape" key the extension fallback always gave it and the upgrade policy ranks as
// lossless. WavPack already matched. Musepack names its stream version and folds to
// "musepack" on both labels, for the SV7 frame stream and the SV8 packet stream
// alike. The three WMA generations 1.8 decodes all label as ASF, and Lossless is the
// one of them the catalog names apart, since its depth comes from the codec extra
// bytes where the others take the WAVEFORMATEX field. All parse natively, with
// properties and an essence hash from the tag library rather than the decoder's
// header probe.
func TestReadFoldsFormatLabels(t *testing.T) {
	t.Parallel()
	const rate = 8000
	sig := testaudio.ReferenceSignal(rate, time.Second)
	for _, c := range []struct {
		name, container, codec string
		data                   []byte
		rate, channels, depth  int
		durationMS             int64
	}{
		{"a.ape", "ape", "ape", testaudio.EncodeAs(t, "ape", "", rate, sig), rate, 1, 16, 1000},
		{"a.wv", "wavpack", "wavpack", testaudio.EncodeAs(t, "wavpack", "", rate, sig), rate, 1, 16, 1000},
		{"a.mpc", "musepack", "musepack", testaudio.Fixture(t, "ref-2s-sv7.mpc"), 44100, 2, 0, 2000},
		{"a.mp+", "musepack", "musepack", testaudio.Fixture(t, "ref-2s-sv8-chapters.mpc"), 44100, 1, 0, 2000},
		{"lossless.wma", "asf", "wma lossless", testaudio.Fixture(t, "lossless-s16.wma"), 44100, 2, 16, 184},
		{"pro.wma", "asf", "wma", testaudio.Fixture(t, "pro-s16.wma"), 44100, 2, 16, 371},
		{"voice.wma", "asf", "wma", testaudio.Fixture(t, "voice-mono.wma"), 16000, 1, 16, 1000},
		// Named .mp3, as Layer II usually is; 1.8 reads the Layer II header, so the
		// codec is no longer folded onto mp3.
		{"layer2.mp3", "mp3", "mp2", testaudio.Fixture(t, "ref-1s-layer2.mp2"), 44100, 1, 0, 1018},
	} {
		p := writeTemp(t, c.name, c.data)
		fm, err := NewReader().Read(context.Background(), p)
		if err != nil {
			t.Fatalf("Read %s: %v", c.name, err)
		}
		if fm.Tags.Container != c.container || fm.Tags.Codec != c.codec {
			t.Errorf("%s labels = %q/%q, want %q/%q", c.name, fm.Tags.Container, fm.Tags.Codec, c.container, c.codec)
		}
		if fm.Tags.SampleRate != c.rate || fm.Tags.Channels != c.channels || fm.Tags.BitDepth != c.depth ||
			fm.Tags.DurationMS < c.durationMS*9/10 || fm.Tags.DurationMS > c.durationMS*11/10 {
			t.Errorf("%s properties = {rate:%d channels:%d depth:%d dur:%d}, want {%d %d %d ~%d}",
				c.name, fm.Tags.SampleRate, fm.Tags.Channels, fm.Tags.BitDepth, fm.Tags.DurationMS,
				c.rate, c.channels, c.depth, c.durationMS)
		}
		if fm.EssenceHash == "" || len(fm.Diagnostics) != 0 {
			t.Errorf("%s: essence %q, diagnostics %+v; want a native parse", c.name, fm.EssenceHash, fm.Diagnostics)
		}
	}
}

// TestNormalizeFormatLabels covers the folds the fixtures above cannot reach: WaxLabel
// names WMA by generation and Musepack by stream version, and labels an extensible WAV
// header apart from plain PCM.
func TestNormalizeFormatLabels(t *testing.T) {
	t.Parallel()
	codecs := map[string]string{
		"Monkey's Audio": "ape", "WavPack": "wavpack", "WMA v1": "wma", "WMA v2": "wma",
		"WMA Pro": "wma", "WMA Voice": "wma", "WMA Lossless": "wma lossless",
		"Musepack SV7": "musepack", "Musepack SV8": "musepack", "PCM": "pcm", "PCM (extensible)": "pcm",
		"FLAC": "flac", "MPEG Audio": "mp3", "MP2": "mp2", "Vorbis": "vorbis",
	}
	for in, want := range codecs {
		if got := normalizeCodec(in); got != want {
			t.Errorf("normalizeCodec(%q) = %q, want %q", in, got, want)
		}
	}
	containers := map[string]string{
		"Monkey's Audio": "ape", "WavPack": "wavpack", "Musepack": "musepack", "ASF": "asf", "RF64": "rf64", "Ogg": "ogg",
	}
	for in, want := range containers {
		if got := normalizeContainer(in); got != want {
			t.Errorf("normalizeContainer(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestCanonicalTagKeyMatchesTagLibrary pins model.CanonicalTagKey to the tag library's
// key rule byte for byte: whatever passes here must survive an on-disk write, and
// whatever the library accepts must not be refused here. The library stops at 0x7D,
// the Vorbis comment ceiling, so '~' is out on both sides.
func TestCanonicalTagKeyMatchesTagLibrary(t *testing.T) {
	t.Parallel()
	for b := range 256 {
		key := "K" + string([]byte{byte(b)}) + "Y"
		got, ok := model.CanonicalTagKey(key)
		if ok && !tag.Key(got).Valid() {
			t.Errorf("CanonicalTagKey(%q) = %q passes here and fails the tag library", key, got)
		}
		if !ok && tag.Key(key).Valid() {
			t.Errorf("CanonicalTagKey(%q) refuses a key the tag library accepts", key)
		}
	}
}

// TestReadDiagnosesTruncatedFLAC: WaxLabel 1.6 walks a FLAC's frame tail against
// STREAMINFO's declared total, so a file cut short carries the truncated-audio
// warning the MP3 and WAV parsers already raised, and the adapter projects it as an
// error-severity corrupt-audio diagnostic.
func TestReadDiagnosesTruncatedFLAC(t *testing.T) {
	t.Parallel()
	const rate = 8000
	flac := testaudio.EncodeAs(t, "flac", "", rate, testaudio.ReferenceSignal(rate, 4*time.Second))
	fm, err := NewReader().Read(context.Background(), writeTemp(t, "good.flac", flac))
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(fm.Diagnostics) != 0 {
		t.Errorf("intact flac diagnostics = %+v, want none", fm.Diagnostics)
	}
	fm, err = NewReader().Read(context.Background(), writeTemp(t, "cut.flac", flac[:len(flac)*60/100]))
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(fm.Diagnostics) != 1 || fm.Diagnostics[0].Code != model.DiagCorruptAudio ||
		fm.Diagnostics[0].Severity != model.SeverityError {
		t.Fatalf("cut flac diagnostics = %+v, want one error-severity corrupt_audio", fm.Diagnostics)
	}
}

// TestWriteWarningsClassifyRewriteLosses pins the widened allowlist: a keyless
// warning about content the rewrite destroyed is a lossy write and rides with an
// empty Key, a keyed value loss fans out per key, and a picture-removal miss stays
// advisory because ApplyPicture clears the front cover before every embed.
func TestWriteWarningsClassifyRewriteLosses(t *testing.T) {
	t.Parallel()
	got := writeWarnings([]waxlabel.Warning{
		{Code: waxlabel.WarnDuplicateTagBlockDropped, Message: "a second LIST/INFO chunk was dropped"},
		{Code: waxlabel.WarnNumericGenre, Message: "GENRE reads back as a name", Keys: []tag.Key{tag.Genre}},
		{Code: waxlabel.WarnPictureSelectorMiss, Message: "no front picture to remove"},
		{Code: waxlabel.WarnSingleValuedMulti, Message: "ALBUM holds 2 values", Keys: []tag.Key{tag.Album}},
		{Code: waxlabel.WarnSingleValuedMulti, Message: "CONDUCTOR holds 2 values", Keys: []tag.Key{tag.Conductor}},
	})
	if len(got) != 5 {
		t.Fatalf("warnings = %+v, want 5", got)
	}
	if !got[3].Unrepresented || got[3].Key != "ALBUM" {
		t.Errorf("single-valued-multi = %+v, want unrepresented under ALBUM", got[3])
	}
	if got[4].Unrepresented || got[4].Key != "CONDUCTOR" {
		t.Errorf("single-valued-multi = %+v, want it advisory: a scan reads each conductor", got[4])
	}
	if !got[0].Unrepresented || got[0].Key != "" {
		t.Errorf("duplicate-tag-block-dropped = %+v, want unrepresented and keyless", got[0])
	}
	if !got[1].Unrepresented || got[1].Key != "GENRE" {
		t.Errorf("numeric-genre = %+v, want unrepresented under GENRE", got[1])
	}
	if got[2].Unrepresented {
		t.Errorf("picture-selector-miss = %+v, want advisory", got[2])
	}
}

// TestInspectSkipsEssence: Inspect is the parse the audit probe runs, so it must carry
// the same verdict as Read (here a truncated FLAC's corrupt-audio diagnostic) without
// the whole-audio read the essence hash costs.
func TestInspectSkipsEssence(t *testing.T) {
	t.Parallel()
	const rate = 8000
	flac := testaudio.EncodeAs(t, "flac", "", rate, testaudio.ReferenceSignal(rate, 4*time.Second))
	p := writeTemp(t, "cut.flac", flac[:len(flac)*60/100])
	fm, err := NewReader().Inspect(context.Background(), p)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if fm.EssenceHash != "" {
		t.Errorf("Inspect hashed the essence: %q", fm.EssenceHash)
	}
	if len(fm.Diagnostics) != 1 || fm.Diagnostics[0].Code != model.DiagCorruptAudio {
		t.Errorf("Inspect diagnostics = %+v, want the same truncated-audio verdict Read gives", fm.Diagnostics)
	}
	if fm.Tags.Codec != "flac" || fm.Tags.SampleRate != rate {
		t.Errorf("Inspect tags = codec %q rate %d, want flac at %d", fm.Tags.Codec, fm.Tags.SampleRate, rate)
	}
}

// TestMergeKeylessDiagnostics: two keyless losses under one code on one file share a
// file_diagnostic primary key, so they merge into one row that names both, at the worse
// severity, while keyed rows and a different code stay separate.
func TestMergeKeylessDiagnostics(t *testing.T) {
	t.Parallel()
	got := MergeKeylessDiagnostics([]model.FileDiagnostic{
		{Code: model.DiagTagWriteUnsynced, Severity: model.SeverityWarn, Detail: "refused a"},
		{Code: model.DiagTagWriteLost, Severity: model.SeverityWarn, TagKey: "GENRE", Detail: "numeric"},
		{Code: model.DiagTagWriteLost, Severity: model.SeverityWarn, Detail: "dropped a duplicate block"},
		{Code: model.DiagTagWriteLost, Severity: model.SeverityError, Detail: "dropped an unreadable region"},
		{Code: model.DiagTagWriteUnsynced, Severity: model.SeverityWarn, Detail: "refused b"},
	})
	if len(got) != 3 {
		t.Fatalf("merged = %+v, want 3 rows", got)
	}
	if got[0].Code != model.DiagTagWriteUnsynced || got[0].Detail != "refused a; refused b" {
		t.Errorf("unsynced row = %+v, want both refusals joined", got[0])
	}
	if got[1].TagKey != "GENRE" || got[1].Detail != "numeric" {
		t.Errorf("keyed row = %+v, want left alone", got[1])
	}
	if got[2].TagKey != "" || got[2].Detail != "dropped a duplicate block; dropped an unreadable region" ||
		got[2].Severity != model.SeverityError {
		t.Errorf("keyless lost row = %+v, want both losses joined at error severity", got[2])
	}
}

// TestCreditTagValues pins the write shape of a track credit: a value for each person, for a
// conductor too, whom the tag library's typed reading has one of, and a narrator's names joined
// with the separator identity.SplitCredits reads back. A single name is left alone either way.
func TestCreditTagValues(t *testing.T) {
	t.Parallel()
	two := []string{"Ana Conductor", "Ben Conductor"}
	for _, k := range []tag.Key{tag.Performer, tag.Conductor, tag.Remixer} {
		if got := CreditTagValues(string(k), two); !slices.Equal(got, two) {
			t.Errorf("%s values = %v, want one per holder", k, got)
		}
	}
	got := CreditTagValues(string(tag.Narrator), two)
	if len(got) != 1 || got[0] != "Ana Conductor; Ben Conductor" {
		t.Errorf("NARRATOR values = %v, want the names joined", got)
	}
	if back := identity.SplitCredits(got[0]); len(back) != 2 || back[0] != two[0] || back[1] != two[1] {
		t.Errorf("joined value splits back to %v, want %v", back, two)
	}
	if got := CreditTagValues(string(tag.Conductor), two[:1]); len(got) != 1 || got[0] != two[0] {
		t.Errorf("single name = %v, want it untouched", got)
	}
}

// TestACreditOfTwoIsTwoValues writes a two-holder credit through the writer, a conductor's as a
// performer's, on FLAC and MP3 alike, with no lossy-write warning on either.
func TestACreditOfTwoIsTwoValues(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const rate = 8000
	sig := testaudio.ReferenceSignal(rate, time.Second)
	names := []string{"Ana", "Ben"}
	for _, c := range []struct{ name, format string }{{"a.flac", "flac"}, {"a.mp3", "mp3"}} {
		p := writeTemp(t, c.name, testaudio.EncodeAs(t, c.format, "", rate, sig))
		res, err := NewWriter().Apply(ctx, p, []TagEdit{
			{Key: string(tag.Performer), Values: CreditTagValues(string(tag.Performer), names)},
			{Key: string(tag.Conductor), Values: CreditTagValues(string(tag.Conductor), names)},
		})
		if err != nil {
			t.Fatalf("%s: Apply: %v", c.name, err)
		}
		for _, w := range res.Warnings {
			if w.Unrepresented {
				t.Errorf("%s: lossy-write warning on a shaped credit: %+v", c.name, w)
			}
		}
		doc, err := waxlabel.ParseFile(ctx, p)
		if err != nil {
			t.Fatalf("%s: parse back: %v", c.name, err)
		}
		if got, _ := doc.Get(tag.Performer); len(got) != 2 || got[0] != "Ana" || got[1] != "Ben" {
			t.Errorf("%s: PERFORMER on disk = %v, want [Ana Ben]", c.name, got)
		}
		if got, _ := doc.Get(tag.Conductor); !slices.Equal(got, names) {
			t.Errorf("%s: CONDUCTOR on disk = %v, want [Ana Ben]", c.name, got)
		}
	}
}

// TestFileNameTitleNeedsATrackShapedNumber: an untagged file's name is taken for its
// number only when the number is shaped like a track number (two digits with a leading
// zero, or followed by a dash or dot) and the rest starts with no digit, so a title that
// opens with a number keeps it.
func TestFileNameTitleNeedsATrackShapedNumber(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name, title string
		disc, track int
	}{
		{"50 Cent - In Da Club.mp3", "50 Cent - In Da Club", 0, 0},
		{"1-800-273-8255.mp3", "1-800-273-8255", 0, 0},
		{"101 Intro.mp3", "101 Intro", 0, 0},
		{"3 Libras.mp3", "3 Libras", 0, 0},
		{"07 Song.mp3", "Song", 0, 7},
		{"7 - Song.mp3", "Song", 0, 7},
		{"12. Song.mp3", "Song", 0, 12},
		{"1-03 Song.mp3", "Song", 1, 3},
	} {
		p := writeTemp(t, c.name, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Genre: "Rock"}))
		fm, _ := readTrack(t, ctx, p)
		if fm.Tags.Title != c.title || fm.Tags.DiscNo != c.disc || fm.Tags.TrackNo != c.track {
			t.Errorf("%s: title/disc/track = %q/%d/%d, want %q/%d/%d",
				c.name, fm.Tags.Title, fm.Tags.DiscNo, fm.Tags.TrackNo, c.title, c.disc, c.track)
		}
	}
}

// TestDiscFolderNamesTheDisc: a track in a disc folder whose tags state no disc takes the
// folder's, reported as a fallback and marked derived, while a tagged disc wins.
func TestDiscFolderNamesTheDisc(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "Album", "Disc 2")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "song.mp3")
	if err := os.WriteFile(p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Track: 1}), 0o644); err != nil {
		t.Fatal(err)
	}
	fm, derived := readTrack(t, ctx, p)
	if fm.Tags.DiscNo != 2 || !slices.Contains(derived, "disc_no") {
		t.Errorf("disc = %d, derived = %v, want 2 from the folder and disc_no derived", fm.Tags.DiscNo, derived)
	}
	if d := findDiag(fm, model.DiagSortNameFallback); d == nil || !strings.Contains(d.Detail, "folder") {
		t.Errorf("diagnostics = %+v, want the folder's disc reported", fm.Diagnostics)
	}
	if _, err := NewWriter().Apply(ctx, p, []TagEdit{{Key: "DISCNUMBER", Values: []string{"5"}}}); err != nil {
		t.Fatalf("tag the disc: %v", err)
	}
	if fm, _ := readTrack(t, ctx, p); fm.Tags.DiscNo != 5 {
		t.Errorf("disc = %d, want the tagged 5", fm.Tags.DiscNo)
	}

	// A folder naming disc zero names no disc, so it fills nothing and reports nothing.
	zero := filepath.Join(t.TempDir(), "Album", "CD0")
	if err := os.MkdirAll(zero, 0o755); err != nil {
		t.Fatal(err)
	}
	p = filepath.Join(zero, "song.mp3")
	if err := os.WriteFile(p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Track: 1}), 0o644); err != nil {
		t.Fatal(err)
	}
	fm, derived = readTrack(t, ctx, p)
	if slices.Contains(derived, "disc_no") || findDiag(fm, model.DiagSortNameFallback) != nil {
		t.Errorf("CD0: derived = %v, diagnostics = %+v, want neither", derived, fm.Diagnostics)
	}
}

// TestLibraryRootNamesNoDisc: the root of the library holding a file is the edge of the
// folders that can name its disc, so a track loose in a root called "CD2" takes none.
func TestLibraryRootNamesNoDisc(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "CD2")
	if err := os.MkdirAll(filepath.Join(root, "Disc 3"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"song.mp3", filepath.Join("Disc 3", "song.mp3")} {
		p := filepath.Join(root, rel)
		if err := os.WriteFile(p, testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Track: 1}), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if fm, derived := readTrackIn(t, ctx, root, filepath.Join(root, "song.mp3")); fm.Tags.DiscNo != 0 || slices.Contains(derived, "disc_no") {
		t.Errorf("loose in the root: disc = %d, derived = %v, want none", fm.Tags.DiscNo, derived)
	}
	if fm, _ := readTrackIn(t, ctx, root, filepath.Join(root, "Disc 3", "song.mp3")); fm.Tags.DiscNo != 3 {
		t.Errorf("in a disc folder inside the root: disc = %d, want 3", fm.Tags.DiscNo)
	}
}
