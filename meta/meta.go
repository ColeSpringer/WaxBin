// Package meta reads catalog metadata, cheap audio properties, and the
// tag-independent audio-essence hash without decoding PCM. It adapts WaxLabel,
// which parses tags, artwork, chapters, lyrics, and essence digests for supported
// containers, and asks decode.Walk about a file of joined streams or one whose audio
// goes on past where that parse ends it. PCM decoding belongs to the analyze pass.
package meta

import (
	"context"
	"strings"

	"github.com/colespringer/waxbin/model"
)

// FileMeta is everything the scanner needs from one parse: the tag/property set
// plus the tag-independent essence hash. EssenceHash is empty when the container
// carries no hashable audio essence (e.g. a malformed file); the scanner then
// falls back to the content hash so the file is still cataloged.
type FileMeta struct {
	Tags        model.Tags
	EssenceHash string
	// Lyrics is the file's embedded lyrics (unsynced USLT and/or synced SYLT), or
	// nil when it carries none. A sibling .lrc sidecar, parsed by the scanner, takes
	// precedence over this.
	Lyrics *model.Lyrics
	// CoverArt is the file's embedded front-cover image (raw bytes + format), or nil
	// when it embeds none. The scanner finalizes its hash and dimensions and falls
	// back to a directory cover image when this is absent.
	CoverArt *model.ArtImage
	// TitleFromName says Tags.Title is the file name, since the file states no title of
	// its own. A caller applying DisplayFallbacks passes it on.
	TitleFromName bool
	// ItemPIDHint is the value of the file's WAXBIN_ITEM_PID tag, if present. It is a
	// rebuild-only hint for restoring the backing item's original PID; identity stays
	// essence-first (the tag is copyable), so the store adopts it only when unambiguous.
	ItemPIDHint string
	// Joined is the chapters the streams joined end to end into the file make, as chapters
	// concatenated into one MP3 are: one for each stream, titled by the stream's own tags
	// (empty where it has no title) and open-ended. It is nil for a file of one stream, where
	// the streams have no tags of their own, for the segments of a recorded HLS stream, and
	// where the decoder passes some of the streams over. Read alone fills it. The scanner
	// gives them to a book with no chapters of its own.
	Joined []model.Chapter
	// Diagnostics are observations about the file worth persisting (an unsupported
	// container, truncated audio, a legacy-only tag fallback). They are born here,
	// like Lyrics, rather than in the scanner from an os.Stat like an AuxObservation,
	// so they share only the model-input-to-store leg of the route with those.
	//
	// FilePID and DisplayPath are left unset: the reader is given a path, not a
	// catalog identity. The store fills them.
	Diagnostics []model.FileDiagnostic
}

// Reader reads tags, properties, and the essence hash from a file. It must never
// decode PCM (scanning is I/O-bound by contract).
//
// A container it has no parser for comes back as a FileMeta carrying
// DiagUnsupportedFormat and no properties at all. Filling those in is the
// scanner's job, not a Reader's: it asks decode.Probe, which reads the container
// header and still decodes no PCM.
type Reader interface {
	Read(ctx context.Context, path string) (*FileMeta, error)
}

// Inspector is the parse-only half of Reader: the same parse and its diagnostics with the
// essence hash and the walk for audio that runs on skipped, for a caller that wants a
// verdict on the file rather than its identity.
type Inspector interface {
	Inspect(ctx context.Context, path string) (*FileMeta, error)
}

// TagReader is the half of Reader that leaves the audio alone, for a caller that wants
// tags, pictures, chapters or lyrics: Tags.DurationMS and Bitrate read 0, EssenceHash is
// empty, and damage to the audio may go unreported. A file whose length only its frames
// tell (an MP3 with no VBR header, raw AAC, WMA) is read whole by the other two.
type TagReader interface {
	ReadTags(ctx context.Context, path string) (*FileMeta, error)
}

// ReadTags reads path's tags through r, leaving the audio alone where r can (TagReader).
func ReadTags(ctx context.Context, r Reader, path string) (*FileMeta, error) {
	if tr, ok := r.(TagReader); ok {
		return tr.ReadTags(ctx, path)
	}
	return r.Read(ctx, path)
}

// normalizeCodec folds WaxLabel's canonical codec name to WaxBin's lowercase
// catalog key. WaxLabel reports names such as "PCM", "MP3", and "Vorbis"; the
// catalog stores "pcm", "mp3", and "vorbis".
//
// PCM keeps the plain "pcm" key regardless of container, and the WAVE_FORMAT_EXTENSIBLE
// spelling folds onto it. Nothing routes on the codec any more (WaxFlow sniffs the
// container's content and decodes it directly), so PCM in AIFF or MP4 is "pcm" and
// decodes like any other input. Non-WAV PCM was previously keyed by container to steer
// it to the ffmpeg subprocess; that, and the bug where PCM-in-MP4 keyed to an
// un-analyzable "mp4", are both gone.
//
// The other folds keep the catalog vocabulary stable across the tag library's own
// spellings. Monkey's Audio is "ape", the key the extension fallback always gave it and
// the one the upgrade policy ranks as lossless; the lossy WMA generations the library
// names today are "wma", spelled out rather than matched by prefix so an unfamiliar
// WMA spelling (WMA Lossless among them) passes through unfolded instead of being
// called lossy; a Musepack stream version is "musepack".
func normalizeCodec(c string) string {
	s := strings.ToLower(strings.TrimSpace(c))
	switch {
	// The pre-frame-sync fallback labels fold. "MP2" does not: since 1.8 it names a
	// Layer II stream read from a real header, which is not an MP3.
	case s == "mpeg audio" || s == "mpeg":
		return "mp3"
	case s == "pcm" || s == "pcm (extensible)":
		return "pcm"
	case s == "monkey's audio":
		return "ape"
	case s == "wma v1" || s == "wma v2" || s == "wma pro" || s == "wma voice":
		return "wma"
	case strings.HasPrefix(s, "musepack"):
		return "musepack"
	}
	return s
}

// normalizeContainer lowercases the tag library's container label and folds Monkey's
// Audio onto "ape", matching its codec key and the label extFormat gives the format.
func normalizeContainer(c string) string {
	s := strings.ToLower(strings.TrimSpace(c))
	if s == "monkey's audio" {
		return "ape"
	}
	return s
}

// firstYear returns the leading 4-digit year of the first non-empty date string,
// or 0 when none parse. WaxLabel dates are ISO-8601 partials ("2024",
// "2024-05", "2024-05-03").
func firstYear(dates ...string) int {
	for _, d := range dates {
		if y := leadingYear(d); y > 0 {
			return y
		}
	}
	return 0
}

// leadingYear parses a 4-digit year prefix, requiring exactly four digits before
// any separator so a bare "24" is not misread as the year 24.
func leadingYear(s string) int {
	s = strings.TrimSpace(s)
	if len(s) < 4 {
		return 0
	}
	y := 0
	for i := range 4 {
		c := s[i]
		if c < '0' || c > '9' {
			return 0
		}
		y = y*10 + int(c-'0')
	}
	// A fifth digit means this is not a year (e.g. a raw timestamp).
	if len(s) > 4 && s[4] >= '0' && s[4] <= '9' {
		return 0
	}
	return y
}

// first returns the first element of s, or "" when empty.
func first(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// firstNonEmpty returns the first argument that is non-empty after trimming, with
// surrounding whitespace removed so it does not leak into stored values. It matches
// the same helper in scan and organize.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
