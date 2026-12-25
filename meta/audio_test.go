package meta

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	waxlabel "github.com/colespringer/waxlabel"

	"github.com/colespringer/waxbin/decode"
	"github.com/colespringer/waxbin/internal/testaudio"
	"github.com/colespringer/waxbin/internal/testimage"
	"github.com/colespringer/waxbin/model"
)

// TestReadTagsMeasuresNoAudio: a tags-only read gives the tags, picture, chapters and
// lyrics Read gives, and no length, bit rate or essence, which take reading the audio.
func TestReadTagsMeasuresNoAudio(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mp3 := writeTemp(t, "song.mp3", testaudio.BuildMP3FromSpec(testaudio.MP3Spec{Title: "Song", Artist: "Band", Album: "Record", Track: 3,
		TXXX: []testaudio.TXXXFrame{{Desc: "MOOD", Value: "calm"}}}))
	if _, err := NewWriter().ApplyPicture(ctx, mp3, PictureEdit{Data: testimage.TexturedPNG(t, 6, 6, 3)}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWriter().Apply(ctx, mp3, []TagEdit{{Key: "LYRICS", Values: []string{"la la"}}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{mp3, writeTemp(t, "chapters.wma", testaudio.Fixture(t, "chapters.wma")),
		writeTemp(t, "sample.m4a", testaudio.Fixture(t, "sample.m4a")), writeTemp(t, "rip.ogg", testaudio.Fixture(t, "chained-2link.ogg"))} {
		whole, err := NewReader().Read(ctx, p)
		if err != nil {
			t.Fatalf("Read(%s): %v", p, err)
		}
		got, err := NewReader().ReadTags(ctx, p)
		if err != nil {
			t.Fatalf("ReadTags(%s): %v", p, err)
		}
		if got.Tags.DurationMS != 0 || got.Tags.Bitrate != 0 || got.EssenceHash != "" {
			t.Errorf("%s: length %d ms at %d kbps, essence %q; want none of them", p, got.Tags.DurationMS, got.Tags.Bitrate, got.EssenceHash)
		}
		want := whole.Tags
		want.DurationMS, want.Bitrate = 0, 0
		if !reflect.DeepEqual(got.Tags, want) {
			t.Errorf("%s: ReadTags = %+v, want what Read gives, %+v", p, got.Tags, want)
		}
		if !reflect.DeepEqual(got.CoverArt, whole.CoverArt) {
			t.Errorf("%s: ReadTags gives another cover than Read (one of them none: %v)", p, got.CoverArt == nil || whole.CoverArt == nil)
		}
		if !reflect.DeepEqual(got.Lyrics, whole.Lyrics) {
			t.Errorf("%s: ReadTags gives the lyrics %+v, and Read %+v", p, got.Lyrics, whole.Lyrics)
		}
	}
}

// chapterMP3 is a chapter of secs seconds as an encoder writes one, its own length in its
// first frame, with no tag.
func chapterMP3(t *testing.T, secs int, seed int64) []byte { return chapterAt(t, 44100, secs, seed) }

// chapterAt is chapterMP3 at another sample rate.
func chapterAt(t *testing.T, rate, secs int, seed int64) []byte {
	return testaudio.EncodeAs(t, "mp3", "", rate, testaudio.RichSignal(rate, float64(secs), testaudio.MusicalPartials, seed))
}

// joinedTitles is the chapters a read of the file at p makes of its joined streams, as
// starts in whole seconds and titles.
func joinedTitles(t *testing.T, p string) (starts []int64, titles []string, fm *FileMeta) {
	t.Helper()
	fm, err := NewReader().Read(context.Background(), p)
	if err != nil {
		t.Fatalf("Read(%s): %v", p, err)
	}
	for i, c := range fm.Joined {
		if c.Position != i || c.FileEndMS != 0 {
			t.Errorf("chapter %d = %+v, want it in order and open-ended", i, c)
		}
		starts, titles = append(starts, (c.FileStartMS+500)/1000), append(titles, c.Title)
	}
	return starts, titles, fm
}

// TestReadMakesChaptersOfJoinedStreams: chapters concatenated into one file, as cat and most
// joiners make a book, read as chapters under the title each one's own tag gives, whichever
// kind of tag it is.
func TestReadMakesChaptersOfJoinedStreams(t *testing.T) {
	t.Parallel()
	audio := [][]byte{chapterMP3(t, 1, 1), chapterMP3(t, 2, 2), chapterMP3(t, 1, 3)}
	names := []string{"One", "Two", "Three"}
	join := func(chapter func(i int) []byte) []byte {
		var out []byte
		for i := range audio {
			out = append(out, chapter(i)...)
		}
		return out
	}
	id3v2 := func(i int) []byte { return testaudio.BuildMP3WithAudio(names[i], "Author", "Book", i+1, audio[i]) }
	gain := testaudio.APEv2Tag(testaudio.APEv2Item("MP3GAIN_MINMAX", false, []byte("089,179")))
	for name, data := range map[string][]byte{
		"id3v2.mp3":   join(id3v2),
		"id3v1.mp3":   join(func(i int) []byte { return testaudio.AppendID3v1(audio[i], names[i], "Author", "Book") }),
		"mp3gain.mp3": join(func(i int) []byte { return slices.Concat(id3v2(i), gain) }),
	} {
		starts, titles, fm := joinedTitles(t, writeTemp(t, name, data))
		if !slices.Equal(titles, names) || !slices.Equal(starts, []int64{0, 1, 3}) {
			t.Errorf("%s: chapters %q at %v s, want %q at 0, 1 and 3", name, titles, starts, names)
		}
		if fm.Tags.DurationMS < 3900 || fm.Tags.DurationMS > 4100 || fm.EssenceHash == "" {
			t.Errorf("%s: %d ms, essence %q; want 4 s and an essence", name, fm.Tags.DurationMS, fm.EssenceHash)
		}
	}
	// A chained Ogg rip, each link tagged as a station names its songs.
	var rip []byte
	for i, link := range oggLinks(t) {
		p := writeTemp(t, "link.ogg", link)
		if _, err := NewWriter().Apply(context.Background(), p, []TagEdit{{Key: "TITLE", Values: []string{names[i]}}}); err != nil {
			t.Fatal(err)
		}
		tagged, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		rip = append(rip, tagged...)
	}
	if starts, titles, _ := joinedTitles(t, writeTemp(t, "rip.ogg", rip)); !slices.Equal(starts, []int64{0, 1}) || !slices.Equal(titles, names[:2]) {
		t.Errorf("a chained Ogg's chapters = %q at %v s, want %q at 0 and 1", titles, starts, names[:2])
	}
}

// TestReadTakesNoSegmentsForChapters: a recording of an HLS radio stream is its segments end
// to end, each of a few seconds and opening on a timestamp tag. Those are no chapters, not
// where a station names the song or the ad on each too, as iHeart does in a second tag, nor
// where a tagger has written over the first one's. The links of a rip that names none are no
// chapters either.
func TestReadTakesNoSegmentsForChapters(t *testing.T) {
	t.Parallel()
	const rate = 44100
	audio := testaudio.EncodeAs(t, "aac", "adts", rate, testaudio.ReferenceSignal(rate, time.Second))
	song := func(title string) []byte {
		return slices.Concat(timestampTag(), testaudio.BuildMP3WithAudio(title, "Station", "", 0, nil), audio)
	}
	playing := slices.Concat(song("Song"), song("Song"), song("Spot Block End"), song("Next Song"), song("Next Song"))
	for name, data := range map[string][]byte{
		"hls.aac":      bytes.Repeat(slices.Concat(timestampTag(), audio), 5),
		"iheart.aac":   playing,
		"retagged.aac": slices.Concat(testaudio.BuildMP3WithAudio("Show", "Station", "Radio", 1, audio), playing[len(song("Song")):]),
		"rip.ogg":      testaudio.Fixture(t, "chained-2link.ogg"),
		"one.mp3":      testaudio.BuildMP3WithAudio("One", "Author", "Book", 1, chapterMP3(t, 1, 1)),
		"built.mp3":    testaudio.BuildMP3("T", "A", "Al", 1),
	} {
		_, titles, fm := joinedTitles(t, writeTemp(t, name, data))
		if titles != nil {
			t.Errorf("%s: chapters %q, want none", name, titles)
		}
		if strings.HasSuffix(name, ".aac") && (fm.Tags.DurationMS < 5000 || fm.Tags.DurationMS > 5500) {
			t.Errorf("%s: %d ms, want its five seconds", name, fm.Tags.DurationMS)
		}
	}
}

// timestampTag is the ID3v2 tag each packed audio segment of an HLS stream opens with
// (RFC 8216 section 3.4).
func timestampTag() []byte {
	body := append([]byte("com.apple.streaming.transportStreamTimestamp\x00"), make([]byte, 8)...)
	frame := slices.Concat([]byte("PRIV"), []byte{0, 0, 0, byte(len(body)), 0, 0}, body)
	return slices.Concat([]byte("ID3\x04\x00\x00"), []byte{0, 0, 0, byte(len(frame))}, frame)
}

// oggLinks are the two links of the chained fixture, each a file of its own.
func oggLinks(t *testing.T) [2][]byte {
	t.Helper()
	rip := testaudio.Fixture(t, "chained-2link.ogg")
	opens := []byte("OggS\x00\x02") // a page that begins a stream
	at := bytes.Index(rip[1:], opens) + 1
	if at < 1 {
		t.Fatal("the chained fixture has no second link")
	}
	return [2][]byte{rip[:at], rip[at:]}
}

// failingAt serves b and fails every read that reaches at, as a share that drops does.
type failingAt struct {
	b  []byte
	at int64
}

func (f failingAt) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > f.at {
		return 0, syscall.EIO
	}
	return bytes.NewReader(f.b).ReadAt(p, off)
}

// TestAFailedReadIsNoVerdictOnAStream: a read the source fails is an error, so the file is
// read again by the next scan, while a stream the tag library cannot read has no title and
// leaves the file its library digest.
func TestAFailedReadIsNoVerdictOnAStream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	chapters := oddlyTaggedChapters(t)
	book, first := bytes.Join(chapters, nil), int64(len(chapters[0]))
	streams := []decode.JoinedStream{{Size: first}, {Offset: first, Size: int64(len(chapters[1]))}}
	if e, err := joinedEssence(ctx, failingAt{book, first}, streams); !errors.Is(err, syscall.EIO) || e != "" {
		t.Errorf("digest over a failed read = %q, %v; want the failure", e, err)
	}
	if title, err := streamTitle(ctx, io.NewSectionReader(failingAt{book, first}, first, streams[1].Size)); !errors.Is(err, syscall.EIO) || title != "" {
		t.Errorf("title over a failed read = %q, %v; want the failure", title, err)
	}
	noise := bytes.Repeat([]byte("not a stream of anything "), 400)
	if e, err := joinedEssence(ctx, bytes.NewReader(noise), []decode.JoinedStream{{Size: int64(len(noise))}}); err != nil || e != "" {
		t.Errorf("digest of no audio = %q, %v; want neither", e, err)
	}
	for _, c := range []struct {
		name  string
		rest  []byte
		parts int
	}{{"junk", noise, 1}, {"a chapter of another rate", chaptersOfThreeRates(t)[1], 2}} {
		data := append(chapterMP3(t, 1, 1), c.rest...)
		at := int64(len(data) - len(c.rest))
		doc, err := waxlabel.Parse(ctx, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if parts, _, err := libraryParts(ctx, bytes.NewReader(data), doc); err != nil || len(parts) != c.parts || parts[0].Size != at {
			t.Errorf("%s behind the audio: parts %+v, %v; want %d, the first of %d bytes", c.name, parts, err, c.parts, at)
		}
		if _, _, err := libraryParts(ctx, io.NewSectionReader(failingAt{data, at}, 0, int64(len(data))), doc); !errors.Is(err, syscall.EIO) {
			t.Errorf("%s behind the audio, over a failed read: %v, want the failure", c.name, err)
		}
	}

	// Layer II, which WaxFlow does not decode, with bytes behind it: what the parse says stands.
	fm, err := NewReader().Read(ctx, writeTemp(t, "layer2.mp2", append(testaudio.Fixture(t, "ref-1s-layer2.mp2"), noise...)))
	if err != nil || fm.EssenceHash == "" || fm.Tags.DurationMS < 900 || fm.Tags.DurationMS > 1100 {
		t.Errorf("Layer II with bytes behind it = %+v, %v; want its own second", fm, err)
	}
}

// oddlyTaggedChapters are chapters of 1, 2 and 3 seconds whose ID3v1 tags the tag library
// takes for none, so it reads the first alone of a file they are joined into.
func oddlyTaggedChapters(t *testing.T) [][]byte {
	out := make([][]byte, 3)
	for i := range out {
		out[i] = testaudio.AppendID3v1(chapterMP3(t, i+1, int64(i)), "\x13;020 "+strconv.Itoa(i+1), "Author", "Book")
	}
	return out
}

// TestAJoinedBookIsNotItsFirstChapter: where the tag library reads the first of a file's
// joined streams alone, its digest is that stream's, and the file would read as a copy of
// its own first chapter. The file's digest covers them all, and no retag moves it.
func TestAJoinedBookIsNotItsFirstChapter(t *testing.T) {
	t.Parallel()
	t.Run("tags it takes for none", func(t *testing.T) { testJoinedBook(t, oddlyTaggedChapters(t)) })
	t.Run("sample rates", func(t *testing.T) { testJoinedBook(t, chaptersOfThreeRates(t)) })
}

// chaptersOfThreeRates are tagged chapters of two seconds at 44.1, 48 and 32 kHz.
func chaptersOfThreeRates(t *testing.T) [][]byte {
	out := make([][]byte, 3)
	for i, rate := range []int{44100, 48000, 32000} {
		out[i] = testaudio.BuildMP3WithAudio("Chapter "+strconv.Itoa(i+1), "Author", "Book", i+1, chapterAt(t, rate, 2, int64(i)))
	}
	return out
}

func testJoinedBook(t *testing.T, chapters [][]byte) {
	ctx := context.Background()
	essence := func(p string) string {
		t.Helper()
		fm, err := NewReader().Read(ctx, p)
		if err != nil || fm.EssenceHash == "" {
			t.Fatalf("Read(%s) = %+v, %v; want an essence", p, fm, err)
		}
		return fm.EssenceHash
	}
	book := writeTemp(t, "book.mp3", bytes.Join(chapters, nil))
	whole := essence(book)
	first := essence(writeTemp(t, "one.mp3", chapters[0]))
	if whole == first {
		t.Errorf("the book and its first chapter share the digest %s", whole)
	}
	// Named for the library's own extent, a joined one moves when a bump renames that.
	extent, _, _ := strings.Cut(strings.TrimPrefix(first, "sha256/"), ":")
	if !strings.HasPrefix(whole, "sha256/joined-"+extent+":") {
		t.Errorf("digest %s, want one named for %s", whole, extent)
	}
	if other := essence(writeTemp(t, "other.mp3", slices.Concat(chapters[0], chapters[2], chapters[1]))); whole == other {
		t.Errorf("the chapters in another order share the digest %s", whole)
	}
	if _, err := NewWriter().Apply(ctx, book, []TagEdit{{Key: "TITLE", Values: []string{"Book"}}}); err != nil {
		t.Fatal(err)
	}
	if got := essence(book); got != whole {
		t.Errorf("digest %s after a retag, want %s", got, whole)
	}
}

// TestReadTakesTheLengthThatPlays: where the tag library ends the audio short of what the
// file goes on to play, the length is what plays: chapters whose ID3v1 tags id3v2 wrote (it
// keeps the low byte of each character past Latin-1, a control byte for a Cyrillic capital),
// and an AAC stream recording that lost its connection for a moment.
//
// It asks the library too. When it reads one of these whole, drop that case here and in
// docs/upstream-requests.md.
func TestReadTakesTheLengthThatPlays(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	book := bytes.Join(oddlyTaggedChapters(t), nil)
	const rate = 44100
	aac := testaudio.EncodeAs(t, "aac", "adts", rate, testaudio.ReferenceSignal(rate, 8*time.Second))
	half := len(aac) / 2
	for _, c := range []struct {
		name     string
		data     []byte
		playsMS  int64
		chapters int
	}{
		{"book.mp3", book, 6000, 3},
		{"rip.aac", slices.Concat(aac[:half], aac[half+1501:]), 7900, 0},
	} {
		p := writeTemp(t, c.name, c.data)
		_, titles, fm := joinedTitles(t, p)
		if got := fm.Tags.DurationMS; got < c.playsMS-250 || got > c.playsMS+250 || len(titles) != c.chapters {
			t.Errorf("%s: %d ms and %d chapters, want about %d and %d", c.name, got, len(titles), c.playsMS, c.chapters)
		}
		if !strings.HasPrefix(fm.EssenceHash, "sha256/joined-") {
			t.Errorf("%s: digest %s, want one of all that plays", c.name, fm.EssenceHash)
		}
		doc, err := waxlabel.ParseFile(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		if short := doc.Properties().Duration().Milliseconds(); short > c.playsMS*3/4 {
			t.Errorf("%s: WaxLabel reads %d ms of about %d now", c.name, short, c.playsMS)
		}
	}
}

// TestReadKeepsTheLengthOfEveryChapter: chapters joined into one MP3 run as long as they all
// do where WaxFlow plays only some: those like the first, where several readers' are part mono
// and part stereo or of other sample rates as LibriVox has them, or those up to one that ends
// inside a frame. The read says so, and takes no chapters from a walk that passed some over.
//
// It asks both libraries too. When WaxFlow plays one of these whole, or WaxLabel reads on where
// it stops, drop that case from docs/upstream-requests.md.
func TestReadKeepsTheLengthOfEveryChapter(t *testing.T) {
	t.Parallel()
	tagged := func(title string, audio []byte) []byte {
		return testaudio.BuildMP3WithAudio(title, "Reader", "Book", 1, audio)
	}
	stereo := tagged("Intro", testaudio.FramesAt(128, 77, 1)) // two seconds, whose headers say stereo
	one, two := tagged("One", chapterMP3(t, 2, 1)), tagged("Two", chapterMP3(t, 2, 2))
	for name, data := range map[string][]byte{
		"first.mp3": slices.Concat(stereo, one, two), "middle.mp3": slices.Concat(one, stereo, two), "last.mp3": slices.Concat(one, two, stereo),
		"rates.mp3": bytes.Join(chaptersOfThreeRates(t), nil),
		"torn.mp3":  slices.Concat(one, two[:len(two)-100], one),
	} {
		p := writeTemp(t, name, data)
		_, titles, fm := joinedTitles(t, p)
		if fm.Tags.DurationMS < 5900 || fm.Tags.DurationMS > 6100 || titles != nil {
			t.Errorf("%s: %d ms with chapters %q, want all six seconds and none", name, fm.Tags.DurationMS, titles)
		}
		if len(fm.Diagnostics) != 1 || fm.Diagnostics[0].Code != model.DiagUnplayedAudio || fm.Diagnostics[0].Severity != model.SeverityWarn {
			t.Errorf("%s: diagnostics = %+v, want one unplayed_audio warning", name, fm.Diagnostics)
		}
		if ext, err := decode.Walk(context.Background(), p); err != nil || ext.DurationMS > 4500 {
			t.Errorf("%s: WaxFlow plays %+v (err %v) now", name, ext, err)
		}
		if doc, err := waxlabel.ParseFile(context.Background(), p); err != nil || name == "rates.mp3" && doc.Properties().Duration() > 4500*time.Millisecond {
			t.Errorf("%s: WaxLabel reads on past another sample rate now (err %v)", name, err)
		}
	}
}

// TestACutFirstChapterHidesTheRest asks WaxLabel: where the first of the chapters joined into
// one MP3 is a download that broke off, the length it states is the file's, and nothing warns
// of the others. When this fails, drop it and the ask in docs/upstream-requests.md.
func TestACutFirstChapterHidesTheRest(t *testing.T) {
	t.Parallel()
	cut, next := chapterMP3(t, 4, 1), chapterMP3(t, 4, 2)
	doc, err := waxlabel.Parse(context.Background(), bytes.NewReader(slices.Concat(cut[:len(cut)/2], next, next)))
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Properties().Duration(); got > 5*time.Second || audioRunsOn(doc) {
		t.Errorf("WaxLabel reads %v of ten seconds now, with the warnings %v", got, doc.Warnings())
	}
}

// TestReadReportsAudioThatDoesNotPlay: an Ogg rip of a station that changed its codec reads
// the length that plays and says there is more.
func TestReadReportsAudioThatDoesNotPlay(t *testing.T) {
	t.Parallel()
	opus := testaudio.EncodeAs(t, "opus", "", 48000, testaudio.ReferenceSignal(48000, time.Second))
	_, _, fm := joinedTitles(t, writeTemp(t, "rip.ogg", slices.Concat(testaudio.Fixture(t, "chained-2link.ogg"), opus)))
	if fm.Tags.DurationMS < 1400 || fm.Tags.DurationMS > 1600 {
		t.Errorf("length = %d ms, want the 1.5 s that plays", fm.Tags.DurationMS)
	}
	if len(fm.Diagnostics) != 1 || fm.Diagnostics[0].Code != model.DiagUnplayedAudio || fm.Diagnostics[0].Severity != model.SeverityWarn {
		t.Errorf("diagnostics = %+v, want one unplayed_audio warning", fm.Diagnostics)
	}
}
