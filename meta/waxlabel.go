package meta

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/decode"
	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
	wlerr "github.com/colespringer/waxlabel/waxerr"
)

// Adapter reads metadata through WaxLabel. One open file feeds tag parsing,
// stream properties, and the tag-independent audio-essence digest.
type Adapter struct{}

// NewReader returns the WaxLabel-backed metadata reader.
func NewReader() *Adapter { return &Adapter{} }

var _ Reader = (*Adapter)(nil)
var _ Inspector = (*Adapter)(nil)
var _ TagReader = (*Adapter)(nil)

// fileSource adapts an *os.File to waxlabel.ReaderAtSized (positioned reads plus
// a fixed size), so one open file feeds both the parse and the essence hash.
type fileSource struct {
	f    *os.File
	size int64
}

func (s *fileSource) ReadAt(p []byte, off int64) (int, error) { return s.f.ReadAt(p, off) }
func (s *fileSource) Size() int64                             { return s.size }

// Read parses path with WaxLabel and returns its tags, properties, and essence
// hash. It never decodes PCM. A parse error is returned; a file that parses but
// carries no hashable essence yields a populated FileMeta with an empty
// EssenceHash (the scanner falls back to the content hash).
func (a *Adapter) Read(ctx context.Context, path string) (*FileMeta, error) {
	return a.read(ctx, path, "meta.Read", readAll)
}

// Inspect is Read without the essence hash, which is a read of the whole audio region,
// or the walk (walkAudio), so a file whose audio runs on has the parse's length and no
// unplayed_audio. The audit's corrupt-audio probe wants the parse verdict and the
// diagnostics, not the identity, and it goes on to decode the audio anyway.
func (a *Adapter) Inspect(ctx context.Context, path string) (*FileMeta, error) {
	return a.read(ctx, path, "meta.Inspect", readParse)
}

// ReadTags reads path's tags and none of its audio (TagReader).
func (a *Adapter) ReadTags(ctx context.Context, path string) (*FileMeta, error) {
	return a.read(ctx, path, "meta.ReadTags", readTags)
}

// readDepth is how much of a file a read takes in.
type readDepth int

const (
	readTags  readDepth = iota // the tags alone
	readParse                  // and what a parse says of the audio
	readAll                    // and the essence hash
)

func (a *Adapter) read(ctx context.Context, path, op string, depth readDepth) (*FileMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	src := &fileSource{f: f, size: st.Size()}

	var opts []waxlabel.ParseOption
	if depth == readTags {
		opts = append(opts, waxlabel.WithUnmeasuredAudio())
	}
	doc, err := waxlabel.Parse(ctx, src, opts...)
	if err != nil {
		// Unsupported formats are still cataloged with a filename-derived title and
		// content-hash essence. Other parse failures propagate so corrupted files
		// are reported instead of hidden.
		if errors.Is(err, wlerr.ErrUnsupportedFormat) {
			// Still record a display codec/container from the extension so `show`/
			// `doctor` aren't blank for the file (it has no decoder regardless).
			container, codec := extFormat(path)
			return &FileMeta{
				Tags:          model.Tags{Title: TitleFromPath(path), Container: container, Codec: codec},
				TitleFromName: true,
				// Previously swallowed silently: the file cataloged with a filename title
				// and no tags, and nothing said why.
				Diagnostics: []model.FileDiagnostic{{
					Code:     model.DiagUnsupportedFormat,
					Severity: model.SeverityInfo,
					Detail:   model.CapDetail("no parser for this container; cataloged with a filename-derived title"),
				}},
			}, nil
		}
		return nil, waxerr.Wrapf(waxerr.CodeInvalid, op, err, "parsing %s", path)
	}

	// fields is projected once here and threaded to every consumer. Document.Fields is
	// a full tag.Project walk with no cache, and Document.Tags deep-clones the whole
	// set, so each accessor call is a cost the scan path would pay per file.
	fields := doc.Fields()

	cover, legacyCover := coverFromDoc(doc)
	fm := &FileMeta{Tags: tagsFromDoc(doc, fields), Lyrics: lyricsFromDoc(doc, fields), CoverArt: cover}
	fm.ItemPIDHint = firstTag(doc, tag.Key(model.TagWaxbinItemPID))
	// Before the filename fallback, so a legacy title beats a filename-derived one.
	filled := joinKeys(applyLegacyFallback(&fm.Tags, doc))
	if legacyCover {
		filled = strings.TrimPrefix(filled+", cover", ", ")
	}
	if filled != "" {
		fm.Diagnostics = append(fm.Diagnostics, model.FileDiagnostic{
			Code:     model.DiagLegacyOnlyTags,
			Severity: model.SeverityInfo,
			Detail:   model.CapDetail("filled from a legacy tag container: " + filled),
		})
	}
	fm.TitleFromName = fm.Tags.Title == ""
	if fm.TitleFromName {
		fm.Tags.Title = TitleFromPath(path)
	}
	fm.Tags.Chapters = chaptersFromDoc(doc)
	fm.Tags.BookSignal = bookSignal(fields, path)
	fm.Diagnostics = append(fm.Diagnostics, audioDiagnostics(doc)...)

	if depth != readAll {
		return fm, nil
	}
	if audioRunsOn(doc) {
		if err := walkAudio(ctx, path, src, doc, fm); err != nil {
			return nil, waxerr.FromContext(op, err, waxerr.CodeIO)
		}
		if fm.EssenceHash != "" {
			return fm, nil
		}
	}
	// HashAudioEssence covers encoded packets plus decoder-critical config, making
	// it stable across retags. Files with no audio frames fall back to the content
	// hash through an empty EssenceHash, and so does a chained Ogg file (a stream rip,
	// one link per song), which has no digest since 1.9: its later links count toward
	// its length but not its essence. The string carries the library's algorithm and
	// extent version, so a WaxLabel bump can rename it for a whole format (1.6 moved
	// FLAC to flac-frames-v2, 1.7 Ogg Opus to ogg-opus-packets-v2 so the header gain
	// is masked out, 1.8 ASF to asf-packets-v2, 1.9 MP3, ADTS, WavPack, Monkey's Audio
	// and Musepack to their v2 extents and MP4 to mp4-samples-v4), and the catalog
	// re-keys the file's items in place on its next full parse, retagged or not;
	// currentDiagVersion is bumped alongside so audit points at scan --force.
	if dig, herr := doc.HashAudioEssence(ctx, waxlabel.WithHashSource(src)); herr == nil {
		fm.EssenceHash = dig.String()
	} else if !errors.Is(herr, wlerr.ErrInvalidData) && !errors.Is(herr, wlerr.ErrChainedStream) {
		return nil, waxerr.Wrapf(waxerr.CodeIO, op, herr, "hashing essence of %s", path)
	}

	return fm, nil
}

// audioRunsOn reports whether a file's audio may go on past where the parse ended or
// measured it: an MP3, raw AAC or Ogg file with bytes behind the stream, or joined from
// several. The library reports the tags between joined streams as trailing bytes too.
func audioRunsOn(doc *waxlabel.Document) bool {
	switch doc.Format() {
	case waxlabel.FormatMP3, waxlabel.FormatAAC, waxlabel.FormatOggVorbis, waxlabel.FormatOggOpus, waxlabel.FormatOggFLAC:
		return slices.ContainsFunc(doc.Warnings(), func(w waxlabel.Warning) bool {
			return w.Code == waxlabel.WarnTrailingBytes || w.Code == waxlabel.WarnChainedStream
		})
	}
	return false
}

// walkAudio settles what doc, the parse of the file at path, leaves open where its audio runs
// on (audioRunsOn): from the library's own parts and from decode.Walk its length, its digest
// where the parse fell short, the chapters its joined streams make, and whether some of it
// does not play. Audio the decoder does not read, or passes over where the library did not,
// keeps what that found of it. A read that fails is an error, since the catalog would keep
// what it missed.
func walkAudio(ctx context.Context, path string, src *fileSource, doc *waxlabel.Document, fm *FileMeta) error {
	ext, err := decode.Walk(ctx, path)
	switch {
	case errors.Is(err, decode.ErrUnsupported) || waxerr.Is(err, waxerr.CodeInvalid):
		return nil
	case err != nil:
		return err
	case ext.DurationMS == 0:
		return nil // it settled no length to hold the parse's against
	}
	// Where the parse fell short of the streams the decoder found, those are the parts: each is
	// read alone, where the library can read all of the rest for each of its own. Short of the
	// middle of the last one, the parse ended where that starts or sooner.
	parts := ext.Joined
	if n := len(parts); n == 0 || 2*fm.Tags.DurationMS >= parts[n-1].StartMS+ext.DurationMS {
		var length time.Duration
		if parts, length, err = libraryParts(ctx, src, doc); err != nil {
			return err
		}
		fm.Tags.DurationMS = length.Milliseconds()
	}
	if len(parts) > 1 {
		if fm.EssenceHash, err = joinedEssence(ctx, src, parts); err != nil {
			return err
		}
	}
	unplayed := func(detail string) {
		fm.Diagnostics = append(fm.Diagnostics, model.FileDiagnostic{
			Code: model.DiagUnplayedAudio, Severity: model.SeverityWarn, Detail: detail})
	}
	parsed := fm.Tags.DurationMS
	switch {
	case ext.UnplayedBytes > 0:
		unplayed(fmt.Sprintf("the file goes on for %d bytes in a stream of another codec or format, which does not play", ext.UnplayedBytes))
		fm.Tags.DurationMS = ext.DurationMS
	case ext.DurationMS+walkShortMS < parsed:
		// WaxFlow plays a joined MP3 as far as a stream of another sample rate or channel
		// count, or one that ends inside a frame, where ffmpeg plays it all.
		span := func(ms int64) time.Duration { return (time.Duration(ms) * time.Millisecond).Round(time.Second) }
		unplayed(fmt.Sprintf("only %s of its %s of audio decodes, as happens where one of the files joined into it ends inside a frame or has another sample rate or channel count",
			span(ext.DurationMS), span(parsed)))
		return nil
	default:
		fm.Tags.DurationMS = max(parsed, ext.DurationMS)
	}
	// Streams with no tags of their own say nothing of chapters.
	if !slices.ContainsFunc(ext.Joined, func(j decode.JoinedStream) bool { return j.Tagged }) {
		return nil
	}
	if segments, err := recordedSegments(src, ext.Joined[len(ext.Joined)-1]); err != nil || segments {
		return err
	}
	for i, j := range ext.Joined {
		title, err := streamTitle(ctx, io.NewSectionReader(src, j.Offset, j.Size))
		if err != nil {
			return err
		}
		fm.Joined = append(fm.Joined, model.Chapter{Position: i, Title: title, FileStartMS: j.StartMS})
	}
	return nil
}

// walkShortMS is how far short of the parse's length a walk's may fall and still be of the
// same audio: well under a chapter, where the two agree to the millisecond on whole files.
const walkShortMS = 500

// hlsTimestamp owns the ID3 PRIV frame each packed audio segment of an HLS stream opens on
// (RFC 8216 section 3.4).
const hlsTimestamp = "com.apple.streaming.transportStreamTimestamp"

// recordedSegments reports whether last, the last of a file's joined streams, is a segment of
// a recorded HLS stream, as they all are then. A station can name the song or the ad on every
// one (iHeart does, each ten seconds), so tags alone do not tell them from chapters, and a
// tagger can have written over the first one's.
func recordedSegments(src io.ReaderAt, last decode.JoinedStream) (bool, error) {
	head := make([]byte, min(last.Size, 4<<10))
	if _, err := src.ReadAt(head, last.Offset); err != nil && err != io.EOF {
		return false, err
	}
	return bytes.Contains(head, []byte(hlsTimestamp)), nil
}

// maxParts bounds the parts libraryParts lists, since the parse of each can read all of what
// is left of the file. Few files have more than two.
const maxParts = 9

// libraryParts lists the parts the tag library reads a file in, and how long they play
// together. doc is the parse of the first. The library can end an MP3 or raw AAC file at a
// torn frame, which a joined download that broke off or a gap in a recording leaves, and at a
// stream of another sample rate, and to it the rest is a file of its own. A tag or junk is no
// part.
func libraryParts(ctx context.Context, src waxlabel.ReaderAtSized, doc *waxlabel.Document) (parts []decode.JoinedStream, length time.Duration, err error) {
	for at := int64(0); err == nil && at < src.Size() && len(parts) < maxParts; {
		part := decode.JoinedStream{StartMS: length.Milliseconds(), Offset: at, Size: src.Size() - at}
		// The file's blocks in order, what the library left behind the audio among them.
		if blocks := doc.Native().Describe(); len(blocks) > 0 && blocks[len(blocks)-1].Kind == "trailing bytes" {
			part.Size -= int64(blocks[len(blocks)-1].Size)
		}
		parts, length = append(parts, part), length+doc.Properties().Duration()
		if at += part.Size; at < src.Size() {
			doc, err = waxlabel.Parse(ctx, io.NewSectionReader(src, at, src.Size()-at))
		}
	}
	return parts, length, readFailure(err)
}

// joinedEssence is the audio digest of a file whose parse read only the first of its joined
// streams, made of each one's own: the library's would stand for the part it read, and a
// book would pass for a copy of its first chapter. It is named for the library's extent, so
// a bump that renames that renames this too. It is "" where a stream has no digest, which
// leaves the library's.
func joinedEssence(ctx context.Context, src io.ReaderAt, streams []decode.JoinedStream) (string, error) {
	h, extent := sha256.New(), ""
	for _, s := range streams {
		part := io.NewSectionReader(src, s.Offset, s.Size)
		doc, err := waxlabel.Parse(ctx, part)
		if err != nil {
			return "", readFailure(err)
		}
		dig, err := doc.HashAudioEssence(ctx, waxlabel.WithHashSource(part))
		if err != nil {
			return "", readFailure(err)
		}
		h.Write(dig.Sum)
		extent = dig.ExtentVersion
	}
	return "sha256/joined-" + extent + ":" + hex.EncodeToString(h.Sum(nil)), nil
}

// streamTitle is the title the tags of one joined stream give, "" for none or a stream the
// tag library does not read.
func streamTitle(ctx context.Context, src *io.SectionReader) (string, error) {
	doc, err := waxlabel.Parse(ctx, src, waxlabel.WithUnmeasuredAudio())
	if err != nil {
		return "", readFailure(err)
	}
	t := model.Tags{Title: strings.TrimSpace(doc.Fields().Title)}
	applyLegacyFallback(&t, doc)
	return t.Title, nil
}

// readFailure returns err unless it is the tag library's verdict on the bytes it read, which
// says nothing went wrong reading them.
func readFailure(err error) error {
	for _, verdict := range []error{wlerr.ErrInvalidData, wlerr.ErrUnsupportedFormat, wlerr.ErrChainedStream,
		wlerr.ErrSizeTooLarge, wlerr.ErrTooDeep} {
		if errors.Is(err, verdict) {
			return nil
		}
	}
	return err
}

// tagsFromDoc projects a WaxLabel Document into WaxBin's Tags, normalizing codec
// names, joining the genre list for the denormalized column, and resolving one release
// date from those a file can state. fields is the caller's already-projected tag view.
func tagsFromDoc(doc *waxlabel.Document, fields tag.Tags) model.Tags {
	props := doc.Properties()
	at := props.First()
	albumArtists, _ := doc.Get(tag.AlbumArtist)

	t := model.Tags{
		Title:           strings.TrimSpace(fields.Title),
		Artist:          strings.TrimSpace(first(fields.Artists)),
		Artists:         trimAll(fields.Artists),
		AlbumArtist:     strings.TrimSpace(fields.AlbumArtist),
		AlbumArtists:    trimAll(albumArtists),
		Album:           strings.TrimSpace(fields.Album),
		Composer:        joinValues(fields.Composers),
		Comment:         strings.TrimSpace(first(fields.Comment)),
		TrackNo:         fields.TrackNumber,
		TrackTotal:      fields.TrackTotal,
		DiscNo:          fields.DiscNumber,
		DiscTotal:       fields.DiscTotal,
		Genres:          trimAll(fields.Genres),
		Compilation:     fields.Compilation,
		ISRC:            strings.TrimSpace(fields.ISRC),
		BPM:             bpmFromTag(firstNonEmpty(fields.BPM, firstTag(doc, tbpmKey))),
		Advisory:        model.AdvisoryOfTag(fields.ITunesAdvisory),
		Barcode:         strings.TrimSpace(fields.Barcode),
		Label:           editionTag(doc, tag.Label),
		CatalogNumber:   editionTag(doc, tag.CatalogNumber),
		OriginalDate:    model.MostPreciseDate(allTags(doc, tag.OriginalDate)),
		Media:           strings.TrimSpace(fields.Media),
		Country:         releaseCountryFromDoc(doc),
		ArtistSort:      strings.TrimSpace(fields.ArtistSort),
		AlbumSort:       strings.TrimSpace(fields.AlbumSort),
		AlbumArtistSort: strings.TrimSpace(fields.AlbumArtistSort),
		ComposerSort:    strings.TrimSpace(fields.ComposerSort),
		TitleSort:       strings.TrimSpace(fields.TitleSort),

		NarratorRaw:  strings.TrimSpace(fields.Narrator),
		PublisherRaw: strings.TrimSpace(fields.Label),
		Grouping:     strings.TrimSpace(fields.Grouping),
		Description:  firstNonEmpty(fields.Description, fields.LongDescription),

		MBID:             strings.TrimSpace(fields.MusicBrainz.RecordingID),
		MBReleaseID:      strings.TrimSpace(fields.MusicBrainz.ReleaseID),
		MBReleaseGroupID: strings.TrimSpace(fields.MusicBrainz.ReleaseGroupID),
		MBArtistIDs:      splitIDList(fields.MusicBrainz.ArtistID),
		MBAlbumArtistIDs: splitIDList(fields.MusicBrainz.AlbumArtistID),

		Container:  normalizeContainer(props.Container),
		Codec:      normalizeCodec(at.Codec),
		DurationMS: props.Duration().Milliseconds(),
		SampleRate: at.SampleRate,
		Channels:   at.Channels,
		BitDepth:   at.BitsPerSample,

		Acquisition: model.TagAcquisition{
			SourceURL:  strings.TrimSpace(fields.SourceURL),
			SourceID:   strings.TrimSpace(fields.SourceID),
			AcquiredAt: parseAcquiredAt(fields.AcquisitionDate),
		},
	}
	t.Date, t.YearUnstated = dateFromDoc(doc)
	t.Year = model.DateYear(t.Date)
	t.Genre = joinValues(t.Genres)
	if at.Bitrate > 0 {
		t.Bitrate = at.Bitrate / 1000 // bits/sec -> kbps for display
	}
	readCredits(&t, doc)
	t.Custom = customTagsFromDoc(doc)
	return t
}

// dateFromDoc is releaseDate of a parsed file.
func dateFromDoc(doc *waxlabel.Document) (date string, unstated bool) {
	return releaseDate(allTags(doc, tag.RecordingDate), allTags(doc, tag.ReleaseDate), allTags(doc, tag.OriginalDate))
}

// tbpmKey is the ID3 tempo frame's name, which ffmpeg writes a converted MP3's tempo under
// in Vorbis and Matroska tags. The reader takes it where the file states no BPM, and a
// clear of the bpm field empties it too (TrackFieldClearKeys).
const tbpmKey = "TBPM"

// bpmFromTag projects the BPM tag onto the integer column. WaxLabel hands the value
// over as the text the file holds, and ID3 and Vorbis store it verbatim, so a DJ tool's
// "174.6" arrives as a fraction. It rounds to nearest through tag.BPMStoredWhole, the
// same rule the MP4 tmpo atom applies, so one number on disk reads back as one number
// whatever the container. A value the key does not accept (a sign, a word, anything
// past the two-byte ceiling) reads as absent rather than as a partial parse.
func bpmFromTag(v string) int {
	stored, _, ok := tag.BPMStoredWhole(v)
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(stored)
	if err != nil {
		return 0
	}
	return n
}

// releaseCountryFromDoc reads the release country off the canonical key. WaxLabel folds
// every spelling onto it, including Picard's mixed-case ID3 TXXX description and the MP4
// freeform atom that used not to reach the canonical set at all, so an .m4a or .m4b now
// reads its country like any other format.
//
// A file carrying two spellings of the key surfaces both values, which WaxLabel itself
// lints as single-valued-multi. Two that disagree read as absent here: the file states
// two different things and a guess would feed a matcher that writes a permanent id.
func releaseCountryFromDoc(doc *waxlabel.Document) string {
	vals, ok := doc.Get(tag.ReleaseCountry)
	if !ok || len(vals) == 0 {
		return ""
	}
	first := strings.TrimSpace(vals[0])
	for _, other := range vals[1:] {
		if !strings.EqualFold(first, strings.TrimSpace(other)) {
			return ""
		}
	}
	return first
}

// customTagsFromDoc collects the file's tag frames that WaxBin's typed model does not
// map (and does not own through another surface), so they are preserved on scan rather
// than dropped. It walks the authoritative canonical tag set and keeps every key that
// is not reserved (see model.IsReservedTagKey) and carries at least one non-empty
// value. WaxLabel keys are already canonical uppercase, so they need no normalization.
func customTagsFromDoc(doc *waxlabel.Document) map[string][]string {
	var out map[string][]string
	for key, vals := range doc.Tags().All() {
		// WaxLabel keys are already canonical uppercase, but normalize defensively so the
		// reserved-key check and the stored key can never diverge from the store's own
		// canonicalization (a non-canonical or invalid key is skipped).
		k, ok := model.CanonicalTagKey(string(key))
		if !ok || model.IsReservedTagKey(k) {
			continue
		}
		kept := make([]string, 0, len(vals))
		for _, v := range vals {
			if strings.TrimSpace(v) != "" {
				kept = append(kept, v)
			}
		}
		if len(kept) == 0 {
			continue
		}
		if out == nil {
			out = map[string][]string{}
		}
		out[k] = kept
	}
	return out
}

// joinKeys renders canonical tag keys as a comma-separated list for a diagnostic
// detail.
func joinKeys(keys []tag.Key) string {
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, string(k))
	}
	return strings.Join(parts, ", ")
}

// severityRank orders diagnostic severities so the most serious one wins when a
// single row must stand for several observations.
func severityRank(s model.AuditSeverity) int {
	switch s {
	case model.SeverityError:
		return 3
	case model.SeverityWarn:
		return 2
	case model.SeverityInfo:
		return 1
	}
	return 0
}

// audioDiagnostics projects the parse's audio-integrity warnings into diagnostics.
// They come free from the parse the scan already runs, which yields a corrupt-audio
// signal without the full re-read that --integrity's decode probe costs.
//
// The two warnings get different severities rather than a uniform error. Truncated
// audio means the container declares more audio than the file holds, which is a real
// defect. No-audio-frames is ambiguous by its own definition ("the file may be
// tag-only or truncated"), so an unconditional error would permanently flag a
// legitimately tag-only MP3 as broken.
//
// Since WaxLabel 1.12 every format it reads names a file cut short inside a frame,
// block, page or packet, or short of the length its header declares. Neither signal
// sees damage inside the coded audio, which only a decode finds, so they are true
// positives when they fire and prove nothing when they do not.
func audioDiagnostics(doc *waxlabel.Document) []model.FileDiagnostic {
	// One corrupt_audio row per file at most. The primary key is
	// (file_id, origin, code, tag_key) and neither warning names a key, so two rows
	// would collide and warning order would decide the survivor. Keep the more severe
	// one instead.
	var best *model.FileDiagnostic
	for _, w := range doc.Warnings() {
		var sev model.AuditSeverity
		switch w.Code {
		case waxlabel.WarnTruncatedAudio:
			sev = model.SeverityError
		case waxlabel.WarnNoAudioFrames:
			sev = model.SeverityWarn
		default:
			continue
		}
		if best != nil && severityRank(sev) <= severityRank(best.Severity) {
			continue
		}
		best = &model.FileDiagnostic{
			Code:     model.DiagCorruptAudio,
			Severity: sev,
			Detail:   model.CapDetail(w.String()),
		}
	}
	if best == nil {
		return nil
	}
	return []model.FileDiagnostic{*best}
}

// acquisitionDateLayouts are the ISO-8601 reduced precisions WaxLabel accepts for a
// partial-date key: YYYY-MM-DD, YYYY-MM, YYYY. Most precise first. An exact length
// match enforces the zero-padded canonical form, rejecting "2019-5-3".
var acquisitionDateLayouts = []string{"2006-01-02", "2006-01", "2006"}

// parseAcquiredAt converts an ACQUISITION_DATE tag to unix nanoseconds, returning 0
// when it is absent or unparseable.
//
// A reduced precision resolves to the start of the period in UTC. The tag carries no
// zone, so reading it in the scanning machine's local zone would import the same file
// to a different instant on two machines. Zero is the store's "stamp it for me"
// sentinel, so an unusable value falls back to scan time, which is an approximation
// that says so, rather than to a wrong date stated with confidence.
//
// A malformed date is indistinguishable from a missing one here: both yield 0, the
// store stamps scan time, and because it records origin only when a row is absent it
// never revisits the value. A file naming an unreadable acquisition date therefore
// keeps scan time for good. That is accepted rather than overlooked. The alternative
// is a wider diagnostic vocabulary for a case whose only cost is an approximate date
// on a row that would carry the same approximation if the tag were simply absent.
func parseAcquiredAt(s string) int64 {
	s = strings.TrimSpace(s)
	// Year 0000 parses but is not a meaningful acquisition date. WaxLabel's own
	// partial-date validator rejects it, so agree with it.
	if s == "" || strings.HasPrefix(s, "0000") {
		return 0
	}
	for _, layout := range acquisitionDateLayouts {
		if len(s) != len(layout) {
			continue
		}
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().UnixNano()
		}
	}
	return 0
}

// legacyFallbackKeys is the allowlist of canonical keys a legacy container may fill.
//
// The exclusions are forced rather than stylistic. Every MusicBrainz ID, ISRC,
// ASIN/ISBN, NARRATOR, and MEDIATYPE is withheld because identity.TrackKey returns
// "mbid:"+MBID in preference to "essence:"+hash, and bookSignal makes a book of a file
// off NARRATOR/MEDIATYPE. Promoting a value out of a legacy container into either would
// re-key an existing item on the next full scan, and upsertItem creates a new item on
// an identity miss, orphaning the old item's PID, play state, ratings, and
// provenance. The invariant this preserves is that the fallback fills display and
// entity fields only, and never changes an item's kind or identity key.
var legacyFallbackKeys = func() map[tag.Key]bool {
	out := maps.Clone(creditKeys)
	for _, k := range []tag.Key{
		tag.Title, tag.Artist, tag.Album, tag.AlbumArtist, tag.Composer, tag.Genre, tag.Comment,
		tag.RecordingDate, tag.TrackNumber, tag.TrackTotal, tag.DiscNumber, tag.DiscTotal,
	} {
		out[k] = true
	}
	return out
}()

// legacyFamilyRank orders legacy containers when more than one supplies the same
// legacy-only key: APEv2 > ID3v2 > Lyrics3 > ID3v1. ID3v1 ranks last because its
// fixed 30-byte slots silently truncate a longer value.
//
// The rank never competes with a canonical value. The fallback only fills, so this
// arbitrates among legacy families alone, and only for a key the authoritative tag
// set lacks entirely. ID3v2 appears despite normally being authoritative because
// Legacy is a per-container-role flag rather than a per-format one: ID3v2 is
// canonical for MP3 but legacy as FLAC's leading block.
//
// It switches on the family's string rather than its constant because WaxLabel
// exports no FamilyLyrics3 alias (the enum value exists and stringifies, but no v1.0
// parser emits one). Ranking by name keeps the documented order correct if upstream
// ever produces one, instead of sorting it below ID3v1 as an unranked zero. An
// unknown family ranks lowest and loses to any known one.
func legacyFamilyRank(f waxlabel.Family) int {
	switch f.String() {
	case "apev2":
		return 4
	case "id3v2":
		return 3
	case "lyrics3":
		return 2
	case "id3v1":
		return 1
	}
	return 0
}

// applyLegacyFallback fills empty fields on t from values that exist only in a legacy
// container (an MP3's ID3v1/APEv2 trailer, a FLAC's leading ID3v2 block). WaxLabel
// builds the canonical tag set from the authoritative container alone, so without
// this an MP3 carrying only an ID3v1 trailer catalogs with no artist, no album, and a
// filename-derived title.
//
// It fills and nothing more. A legacy container is non-authoritative by definition,
// so it can never override a canonical value, and legacyFallbackKeys restricts which
// keys it may fill at all.
//
// It returns the keys it filled, in a stable order. The caller reports a diagnostic
// only when that list is non-empty, meaning a fallback was applied, rather than
// whenever LegacyOnlyKeys is non-empty, which fires on a legacy-only ENCODEDBY that
// no consumer reads.
func applyLegacyFallback(t *model.Tags, doc *waxlabel.Document) []tag.Key {
	// LegacyOnlyKeys walks the family list without copying it, while Families deep-
	// copies every entry and its values. Gating on it spares the common clean file,
	// which has no legacy-only values at all, from paying for the copy.
	only := doc.LegacyOnlyKeys()
	if len(only) == 0 {
		return nil
	}
	want := make(map[tag.Key]bool, len(only))
	for _, k := range only {
		if legacyFallbackKeys[k] {
			want[k] = true
		}
	}
	if len(want) == 0 {
		return nil
	}

	// Keep the highest-ranked legacy family per key. Restricting to LegacyOnlyKeys
	// (Legacy, and the canonical set lacks the key) rather than checking Legacy alone
	// is what makes the fill safe: a key the canonical set holds is never a candidate,
	// so t's field and its projected sibling (Artist/Artists) cannot disagree.
	best := make(map[tag.Key]waxlabel.FamilyValue, len(want))
	for _, fv := range doc.Families() {
		if !fv.Legacy || !want[fv.Key] || len(fv.Values) == 0 {
			continue
		}
		if cur, ok := best[fv.Key]; ok && legacyFamilyRank(fv.Family) <= legacyFamilyRank(cur.Family) {
			continue
		}
		best[fv.Key] = fv
	}
	if len(best) == 0 {
		return nil
	}

	// filled records the keys a fill consumed, so the caller's diagnostic reports what
	// changed rather than what happened to be available. It is deduped because one
	// field can read a single key through both accessors (Artist/Artists).
	var filled []tag.Key
	seen := make(map[tag.Key]bool, len(best))
	note := func(k tag.Key, used bool) {
		if used && !seen[k] {
			seen[k] = true
			filled = append(filled, k)
		}
	}

	// A legacy container is not projected through tag.Project, so trim here for the
	// same reason bookSignal does.
	firstVal := func(k tag.Key) string {
		fv, ok := best[k]
		if !ok {
			return ""
		}
		v := strings.TrimSpace(first(fv.Values))
		note(k, v != "")
		return v
	}
	allVals := func(k tag.Key) []string {
		fv, ok := best[k]
		if !ok {
			return nil
		}
		v := trimAll(fv.Values)
		note(k, len(v) > 0)
		return v
	}

	if t.Title == "" {
		t.Title = firstVal(tag.Title)
	}
	if t.Artist == "" {
		t.Artist = firstVal(tag.Artist)
		t.Artists = allVals(tag.Artist)
	}
	if t.AlbumArtist == "" {
		t.AlbumArtist = firstVal(tag.AlbumArtist)
		t.AlbumArtists = allVals(tag.AlbumArtist)
	}
	if t.Album == "" {
		t.Album = firstVal(tag.Album)
	}
	if t.Composer == "" {
		t.Composer = joinValues(allVals(tag.Composer))
	}
	for _, role := range model.CreditRoles() {
		if len(t.Credits[role]) == 0 {
			k := tag.Key(roleTagKeys[role])
			addCredit(t, role, allVals(k), append(slices.Clone(t.Artists), t.AlbumArtists...))
		}
	}
	if t.Comment == "" {
		t.Comment = firstVal(tag.Comment)
	}
	if len(t.Genres) == 0 {
		t.Genres = allVals(tag.Genre)
		t.Genre = joinValues(t.Genres)
	}
	if t.Date == "" {
		t.Date = model.LeadingDate(allVals(tag.RecordingDate))
		t.Year = model.DateYear(t.Date)
	}
	// ParseNumPair matches tag.Project's convention: it trims, and every error
	// (including overflow) yields 0 rather than a partial value.
	if t.TrackNo == 0 && t.TrackTotal == 0 {
		t.TrackNo, t.TrackTotal = tag.ParseNumPair(firstVal(tag.TrackNumber), firstVal(tag.TrackTotal))
	}
	if t.DiscNo == 0 && t.DiscTotal == 0 {
		t.DiscNo, t.DiscTotal = tag.ParseNumPair(firstVal(tag.DiscNumber), firstVal(tag.DiscTotal))
	}
	return filled
}

// lyricsFromDoc projects a Document's embedded lyrics into WaxBin's model: the
// unsynchronized USLT block plus the first non-empty synced (SYLT) set, each timed
// line reduced to a millisecond offset. It returns nil when the file carries no
// lyric content. A sibling .lrc sidecar, read by the scanner, supersedes this.
// fields is the caller's already-projected tag view; doc supplies the SYLT sets.
func lyricsFromDoc(doc *waxlabel.Document, fields tag.Tags) *model.Lyrics {
	unsynced := strings.TrimSpace(fields.Lyrics)
	var synced []model.SyncedLine
	for _, set := range doc.SyncedLyrics() {
		if len(set.Lines) == 0 {
			continue
		}
		synced = make([]model.SyncedLine, 0, len(set.Lines))
		for _, ln := range set.Lines {
			synced = append(synced, model.SyncedLine{TimeMS: ln.Time.Milliseconds(), Text: ln.Text})
		}
		break // first non-empty set; alternate-language sets are ignored
	}
	// A SYLT frame may arrive out of order (the .lrc path is already sorted by ParseLRC).
	synced = model.NormalizeSyncedLines(synced)
	if len(synced) == 0 && unsynced == "" {
		return nil
	}
	return &model.Lyrics{Source: model.SourceTag, Synced: synced, Unsynced: unsynced}
}

// coverFromDoc extracts the embedded front-cover image from a Document: it prefers
// an explicit front-cover picture and otherwise takes the first picture. It returns
// the raw bytes plus a format derived from the picture MIME; the scanner finalizes
// the content hash and dimensions. The image is stamped "tag": it came out of the
// file's own picture frames. It returns nil when the file embeds no usable picture.
// A linked picture ("-->" MIME, whose bytes are a URL) is skipped in both passes, or
// the last-resort pass would store the URL as the cover.
//
// With no picture in the file's own tags, a legacy container's picture (an APEv2 tag on
// an MP3, a stray ID3v2 tag ahead of a FLAC) is the cover, as applyLegacyFallback fills
// text, and fromLegacy says so.
func coverFromDoc(doc *waxlabel.Document) (cover *model.ArtImage, fromLegacy bool) {
	if cover = coverFromPictures(doc.Pictures()); cover != nil {
		return cover, false
	}
	cover = coverFromPictures(legacyPictures(doc))
	return cover, cover != nil
}

// legacyPictures lists the pictures a file's legacy containers hold, in file order. A
// write keeps those containers, so a read after it still meets these.
func legacyPictures(doc *waxlabel.Document) []waxlabel.Picture {
	var out []waxlabel.Picture
	for _, lc := range doc.LegacyContent() {
		out = append(out, lc.Pictures...)
	}
	return out
}

// coverFromPictures is coverFromDoc over a file's pictures, which a picture write also
// applies to the pictures it leaves, to say what a read of the written file will take.
func coverFromPictures(pics []waxlabel.Picture) *model.ArtImage {
	// Prefer a non-empty front cover; otherwise the first picture with bytes. A
	// zero-length entry (e.g. an empty front-cover frame) must not shadow a real one.
	var best *waxlabel.Picture
	for i := range pics {
		if pics[i].Type == waxlabel.PicFrontCover && len(pics[i].Data) > 0 && pics[i].MIME != waxlabel.LinkMIME {
			best = &pics[i]
			break
		}
	}
	if best == nil {
		for i := range pics {
			if len(pics[i].Data) > 0 && pics[i].MIME != waxlabel.LinkMIME {
				best = &pics[i]
				break
			}
		}
	}
	if best == nil {
		return nil
	}
	// Document.Pictures sniffs each picture authoritatively, so MIME and the dimensions
	// describe the bytes rather than what the tag claimed about them, and a FLAC PICTURE
	// block carries its own dimensions besides. Carrying them matters for a format with
	// no decoder here (an embedded AVIF, say): finalizeArt fills dimensions only when
	// art.Describe reads the bytes, so dropping these stored the cover as 0x0.
	return &model.ArtImage{Data: best.Data, Format: art.NormalizeFormat(best.MIME),
		Width: best.Width, Height: best.Height,
		Attribution: model.Attribution{Source: model.SourceTag}}
}

// ParseLRC parses .lrc sidecar text into WaxBin synced lines (millisecond offsets,
// time-ordered), plus the 1-based numbers of the lines the parser dropped: non-blank
// lines that yielded no timed lyric and are not recognized LRC structure, meaning a
// malformed timestamp or plain untimed text. Blank lines, [ar:]/[ti:] metadata,
// [offset:], and bare [section] headers count as structure and are not reported.
//
// It returns nil lines for text with no timed lines.
//
// The dropped list is why this reads through the reporting parser at all: it is the
// only way to tell a partly-broken sidecar from a plain-text one. It uses the
// uncapped variant because WaxBin reads the whole file into memory before parsing,
// so the parser's own line cap never protected anything. The read is bounded instead
// (see maxSidecarBytes).
//
// Upstream counts a bare header as dropped since 1.7 (its --strict refuses what it
// cannot store); here a header is structure, as the contract above says, so those
// are filtered back out.
func ParseLRC(text string) (lines []model.SyncedLine, dropped []int) {
	parsed, dropped := waxlabel.ParseLRCReportFull(text)
	dropped = dropLRCSectionHeaders(text, dropped)
	if len(parsed) == 0 {
		return nil, dropped
	}
	out := make([]model.SyncedLine, 0, len(parsed))
	for _, ln := range parsed {
		out = append(out, model.SyncedLine{TimeMS: ln.Time.Milliseconds(), Text: ln.Text})
	}
	return out, dropped
}

// FormatLRC prints synced lines as .lrc text, one line each, as the catalog stores them
// (model.NormalizeSyncedLines), which is what ParseLRC reads back: a time outside the
// stored range would print as a timestamp no parser takes, or wrap around. A line break
// inside a line's text prints as a space.
func FormatLRC(lines []model.SyncedLine) string {
	lines = model.NormalizeSyncedLines(lines)
	out := make([]waxlabel.SyncedLine, len(lines))
	for i, ln := range lines {
		out[i] = waxlabel.SyncedLine{Time: time.Duration(ln.TimeMS) * time.Millisecond, Text: ln.Text}
	}
	return waxlabel.FormatLRC(out)
}

// dropLRCSectionHeaders removes the 1-based line numbers naming a bare section
// header from dropped. It numbers the lines exactly as the parser does, with the BOM
// stripped and CR and CRLF read as LF, or the two counts would disagree.
func dropLRCSectionHeaders(text string, dropped []int) []int {
	if len(dropped) == 0 {
		return dropped
	}
	text = strings.TrimPrefix(text, "\ufeff")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(strings.ReplaceAll(text, "\r", "\n"), "\n")
	out := dropped[:0]
	for _, n := range dropped {
		if n >= 1 && n <= len(lines) && isLRCSectionHeader(lines[n-1]) {
			continue
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// isLRCSectionHeader reports whether a line is a bare section header such as
// [Chorus]: one bracket group spanning the line and holding a word, which a mistyped
// timestamp ([01.23.45], [01:xx.00]) does not.
func isLRCSectionHeader(line string) bool {
	s := strings.TrimSpace(line)
	if len(s) < 2 || s[0] != '[' || strings.IndexByte(s, ']') != len(s)-1 {
		return false
	}
	inner := s[1 : len(s)-1]
	return !strings.Contains(inner, ":") && strings.ContainsFunc(inner, unicode.IsLetter)
}

// LRCPartial reports whether a .lrc parse is worth acting on, meaning some lines
// were timed and some were dropped.
//
// The guard on len(lines) > 0 carries the weight. A fully untimed .lrc reports every
// line as dropped, and that is the ordinary case of a plain-text file next to the
// audio rather than a broken sidecar. Reporting it would flag a great many normal
// files.
func LRCPartial(lines []model.SyncedLine, dropped []int) bool {
	return len(lines) > 0 && len(dropped) > 0
}

// LRCPartialDetail summarizes a partly-timed .lrc as a count plus the first offending
// line. It leaves the dropped list unserialized: the message needs to stay bounded
// and actionable, and a mostly-untimed file would otherwise carry thousands of
// numbers.
//
// It reports the dropped count and the timed count separately rather than as "N of M
// lines", because the two do not share a denominator. Dropped counts input lines,
// while one input line carrying several leading timestamps yields a timed entry per
// tag, so adding them would state a line total the file does not have.
func LRCPartialDetail(lines []model.SyncedLine, dropped []int) string {
	first := 0
	if len(dropped) > 0 {
		first = dropped[0]
	}
	return fmt.Sprintf("%d line(s) had no usable timestamp (first at line %d); %d timed lyric(s) parsed",
		len(dropped), first, len(lines))
}

// chaptersFromDoc projects a Document's embedded navigation chapters (M4B Nero/
// QuickTime, Matroska, ID3 CHAP, Vorbis CHAPTERxxx, Musepack SV8 packets, and WMA
// markers, read by WaxLabel) into WaxBin's model in start order, as file-relative
// offsets; a start-only form leaves the end open. The scanner persists them only for
// books; a music file with stray chapters keeps them unused. It returns nil for none.
func chaptersFromDoc(doc *waxlabel.Document) []model.Chapter {
	chs := doc.Chapters()
	if len(chs) == 0 {
		return nil
	}
	out := make([]model.Chapter, 0, len(chs))
	for i, c := range chs {
		out = append(out, model.Chapter{
			Position:    i,
			Title:       strings.TrimSpace(c.Title),
			FileStartMS: c.Start.Milliseconds(),
			FileEndMS:   c.End.Milliseconds(),
		})
	}
	return out
}

// audiobookGenres are the genres that say a file is an audiobook, by match key, so a
// spelling such as "Audio Book" counts and ID3's numeric 183 reaches here as its name.
// Speech (ID3's 101) and Spoken Word are not among them: they tag a skit on an album or a
// comedy record as often as a book.
var audiobookGenres = map[string]bool{"audiobook": true, "audiobooks": true, "audio book": true}

// bookSignal reads what a file's canonical tags say about it being an audiobook: an .m4b
// name, an iTunes audiobook media kind (MEDIATYPE 2, the stik atom) or a narrator credit,
// else an audiobook genre. fields is the canonical set, so a genre a legacy container
// filled in never counts.
func bookSignal(fields tag.Tags, path string) model.BookSignal {
	// tag.Project does not trim, and MEDIATYPE is compared exactly while a narrator
	// counts only when non-empty, so both are trimmed here.
	if strings.EqualFold(filepath.Ext(path), ".m4b") || strings.TrimSpace(fields.MediaType) == "2" ||
		strings.TrimSpace(fields.Narrator) != "" {
		return model.BookTagSignal
	}
	for _, raw := range fields.Genres {
		for _, g := range identity.SplitGenres(raw) {
			if audiobookGenres[identity.MatchKey(g)] {
				return model.BookGenreSignal
			}
		}
	}
	return model.NoBookSignal
}

// PromoteBookFields fills the spoken-word fields of a file a caller catalogs as a book,
// from the values the reader kept raw. The narrator falls back to the composer (the
// m4b and Audiobookshelf convention), the series comes from the grouping, and
// abridged/edition from the conventional marker in the album, title or comment.
//
// Publisher rides the frame an album's label does (TPUB, Vorbis and Matroska PUBLISHER), and is
// the first the file states (PublisherRaw); a book consumes no album label, so the two
// never collide. ASIN, ISBN, SUBTITLE and EDITION have no typed key in the tag library and
// arrive as custom tags, as does TIT3, the ID3 subtitle frame other taggers write; they
// move out of the custom map here. They stay reserved for a book alone
// (model.BookOwnedTagKeys is the list the store refuses as custom tags on a book), since
// a music release can carry an ASIN or a subtitle too.
//
// Reading them is what lets a value written back to disk read back on a rescan: a field
// the reader ignores reads as empty however it is tagged, so a rescan would clear a
// written-back edit from it. The custom map is copied before a key moves out of it, so
// the map the caller read stays whole, and a field whose key is gone keeps its value, so
// a second promotion changes nothing.
func PromoteBookFields(t *model.Tags) {
	narrator := t.NarratorRaw
	if narrator == "" {
		narrator = t.Composer
	}
	t.Narrators = SplitCredits(narrator)
	t.Series, t.SeriesSeq = parseSeries(t.Grouping)
	t.Custom = maps.Clone(t.Custom)
	abridged, edition := parseAbridged(t.Album, t.Title, t.Comment)
	if e, ok := takeCustom(t, "EDITION"); ok && e != "" {
		// An explicit edition outranks the one the abridged marker implies, and carries
		// the flag with it when it is the abridged word itself.
		edition = e
		if flag, ok := abridgedWord(e); ok {
			abridged = &flag
		}
	} else if !ok && t.Edition != "" {
		edition, abridged = t.Edition, t.Abridged
	}
	t.Abridged, t.Edition = abridged, edition
	sub, subOK := takeCustom(t, "SUBTITLE")
	tit3, tit3OK := takeCustom(t, "TIT3")
	if subOK || tit3OK {
		t.Subtitle = firstNonEmpty(sub, tit3)
	}
	t.Publisher = t.PublisherRaw
	if v, ok := takeCustom(t, "ASIN"); ok {
		t.ASIN = v
	}
	if v, ok := takeCustom(t, "ISBN"); ok {
		t.ISBN = v
	}
}

// takeCustom promotes a custom tag to a typed field: it returns the key's first
// non-empty value, and whether the key was there, and removes it from the custom map,
// so one value never reports through two surfaces.
func takeCustom(t *model.Tags, key string) (string, bool) {
	vals, ok := t.Custom[key]
	if !ok {
		return "", false
	}
	delete(t.Custom, key)
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s, true
		}
	}
	return "", true
}

// allTags returns the values of a canonical key.
func allTags(doc *waxlabel.Document, key tag.Key) []string {
	v, _ := doc.Get(key)
	return v
}

// editionTag joins the values of a label or a catalog number, which a tagger writes one by one.
func editionTag(doc *waxlabel.Document, key tag.Key) string {
	return model.JoinEditionValues(allTags(doc, key))
}

// firstTag returns the first value of a canonical key, trimmed, or "". It reads
// through Document.Get, which indexes the same map as TagSet.First with no
// normalization on either side, so it reads one key without cloning the whole set.
func firstTag(doc *waxlabel.Document, key tag.Key) string {
	v, ok := doc.Get(key)
	if !ok || len(v) == 0 {
		return ""
	}
	return strings.TrimSpace(v[0])
}

// SplitCredits splits a combined credit string (authors or narrators) into trimmed
// individual names. It delegates to identity.SplitCredits, the canonical shared
// splitter, and stays here for the adapter/scanner callers that reference
// meta.SplitCredits.
func SplitCredits(s string) []string { return identity.SplitCredits(s) }

// seriesSeqRe pulls a trailing sequence off a series/grouping value, but only when
// a clear marker precedes the number ('#' or book/part/vol[ume]), so a series name
// that simply ends in a number ("Area 51") is not split. The number may be decimal
// ("#1.5") for in-between entries.
var seriesSeqRe = regexp.MustCompile(`(?i)^(.+?)\s*(?:#|,?\s*(?:book|bk|part|vol\.?|volume)\s+)\s*([0-9]+(?:\.[0-9]+)?)\s*$`)

// parseSeries splits a grouping tag into a series name and an optional sequence.
// With no recognizable sequence marker the whole value is the series name.
func parseSeries(grouping string) (name, seq string) {
	grouping = strings.TrimSpace(grouping)
	if grouping == "" {
		return "", ""
	}
	if m := seriesSeqRe.FindStringSubmatch(grouping); m != nil {
		return strings.TrimSpace(m[1]), m[2]
	}
	return grouping, ""
}

// PackSeriesGrouping builds the GROUPING tag value that carries a book's series name
// and sequence, the inverse of parseSeries: it uses the "#" marker (the shortest form
// parseSeries recognizes) so a written value re-reads to the same name and sequence on
// a rescan. An empty name yields an empty value (clearing the tag); an empty sequence
// yields the bare name.
func PackSeriesGrouping(name, seq string) string {
	name = strings.TrimSpace(name)
	seq = strings.TrimSpace(seq)
	switch {
	case name == "":
		return ""
	case seq == "":
		return name
	default:
		return name + " #" + seq
	}
}

// abridgedRe matches the conventional bracketed marker "(Unabridged)"/"[Abridged]".
// Requiring the brackets (not a bare word anywhere) keeps a real title that merely
// contains the word, like "An Abridged History of Time", from getting a spurious
// Abridged flag and Edition, which would also pollute the identity key. The optional
// "un" capture decides the flag without depending on match order.
var abridgedRe = regexp.MustCompile(`(?i)[\(\[]\s*(un)?abridged\s*[\)\]]`)

// abridgedMarkerRe matches such a marker at the end of a title.
var abridgedMarkerRe = regexp.MustCompile(`(?i)\s*[\(\[]\s*(?:un)?abridged\s*[\)\]]\s*$`)

// CutAbridged takes the marker audiobook taggers append off the end of a book's title and
// returns both, the title whole where it is nothing but the marker. Requiring the brackets
// keeps a title that genuinely ends in the word, which cutting would also shift the identity
// key of.
func CutAbridged(title string) (cut, marker string) {
	title = strings.TrimSpace(title)
	marker = abridgedMarkerRe.FindString(title)
	if cut = strings.TrimSpace(strings.TrimSuffix(title, marker)); cut == "" {
		return title, ""
	}
	return cut, strings.TrimSpace(marker)
}

// parseAbridged reads the conventional "(Unabridged)"/"(Abridged)" marker that
// audiobook taggers put in the album or title. It returns the abridged flag (nil
// when unmarked) and a matching edition label so the layout's {edition} and the
// abridged/unabridged distinction are real from tags alone.
func parseAbridged(texts ...string) (*bool, string) {
	m := abridgedRe.FindStringSubmatch(strings.Join(texts, " "))
	if m == nil {
		return nil, ""
	}
	if m[1] != "" { // the "un" prefix is present
		no := false
		return &no, "Unabridged"
	}
	yes := true
	return &yes, "Abridged"
}

// abridgedWord reads an edition that is itself the abridged word, so an explicit EDITION
// carries the flag parseAbridged pairs with its marker.
func abridgedWord(edition string) (abridged, ok bool) {
	switch strings.ToLower(strings.TrimSpace(edition)) {
	case "abridged":
		return true, true
	case "unabridged":
		return false, true
	}
	return false, false
}

// joinValues is the values a file states under one key as the one text a column holds them in:
// "; " between them, which the splitters of genres and credits take apart again.
func joinValues(values []string) string { return strings.Join(trimAll(values), "; ") }

// trimAll trims each element and drops the empties, preserving order.
func trimAll(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// extFormat derives a fallback display container/codec from a file extension.
// It is used only when WaxLabel cannot parse the format, keeping `show` and
// `doctor` from displaying a blank codec.
func extFormat(path string) (container, codec string) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".wma":
		return "asf", "wma"
	case ".ape":
		return "ape", "ape"
	case ".wv":
		return "wavpack", "wavpack"
	case ".mpc", ".mp+":
		return "musepack", "musepack"
	default:
		return "", strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	}
}

// fileNumberRe splits a numbered file name into an optional disc, the track, and the
// rest: "1-03 - Title", "03. Title", "03 Title". It is trusted only when the rest is the
// title the tags gave. fileNameNumberRe is the shape demanded when the title is the file
// name itself, so a name that opens with a number of its own ("50 Cent - In Da Club",
// "1-800-273-8255", "3 Libras") keeps it: one or two digits followed by a dash or dot, or
// a zero-padded pair before a space, and a rest that opens with no digit.
var (
	fileNumberRe     = regexp.MustCompile(`^(?:(\d{1,2})-)?(\d{1,3})(?:\s*[-.]\s*|\s+)(.+)$`)
	fileNameNumberRe = regexp.MustCompile(`^(?:(\d{1,2})-)?(?:(\d{1,2})\s*[-.]\s*|(0\d)\s+)(\D.*)$`)
)

// DisplayFallbacks fills a track's empty display fields from its sort tags, an untagged
// number from its file name, and an untagged disc from a disc folder holding the file
// (identity.FolderDisc), looking no higher than root, the library or staging folder the
// file sits in, which is empty when not known. It is for a file the caller has decided is
// a track: a book's title and author are the key its parts group by, and a sort tag or a
// file name lending them would re-key it. titleFromName is FileMeta.TitleFromName, so a
// sort title outranks the file name and the name's number prefix is stripped.
//
// It returns the catalog fields whose value the file's own tags do not state (a title
// from the file name counts, and a year and date the original date gave) and one diagnostic
// reporting what it did, nil when there is nothing to say.
//
// A sort value with a comma is left alone: it is the inverted form ("Paak, Anderson",
// "Wall, The"), and as a display name it would mint the wrong entity. A number is taken
// only when the rest of the file name is the title the file ended up with, so a name
// about something else, or a title that merely starts with a number, numbers nothing.
func DisplayFallbacks(t *model.Tags, root, path string, titleFromName bool) ([]string, *model.FileDiagnostic) {
	var derived, fromSort, fromName, skipped []string
	if titleFromName {
		derived = append(derived, "title")
	}
	if t.YearUnstated {
		derived = append(derived, "year", "date")
	}
	fill := func(field, label string, dst *string, sortValue string) bool {
		switch {
		case sortValue == "":
			return false
		case strings.Contains(sortValue, ","):
			skipped = append(skipped, label+" "+strconv.Quote(sortValue))
			return false
		}
		*dst = sortValue
		fromSort = append(fromSort, label)
		if field != "title" {
			derived = append(derived, field)
		}
		return true
	}
	if titleFromName && fill("title", "title", &t.Title, t.TitleSort) {
		titleFromName = false
	}
	if t.Artist == "" && fill("artist", "artist", &t.Artist, t.ArtistSort) {
		t.Artists = []string{t.Artist}
	}
	if t.Album == "" {
		fill("album", "album", &t.Album, t.AlbumSort)
	}
	if t.AlbumArtist == "" {
		fill("album_artist", "album artist", &t.AlbumArtist, t.AlbumArtistSort)
	}

	base := filepath.Base(path)
	disc, track, rest, ok := fileNameNumber(strings.TrimSuffix(base, filepath.Ext(base)), titleFromName)
	if ok {
		if titleFromName {
			t.Title = rest
		}
		if identity.MatchKey(rest) == identity.MatchKey(t.Title) {
			if t.TrackNo == 0 && track > 0 {
				t.TrackNo = track
				fromName = append(fromName, "track")
				derived = append(derived, "track_no")
			}
			if t.DiscNo == 0 && disc > 0 {
				t.DiscNo = disc
				fromName = append(fromName, "disc")
				derived = append(derived, "disc_no")
			}
		}
	}
	// A disc subfolder names the disc, which keeps an album's discs in order once their
	// folders key one album (identity.AlbumFolder).
	var fromFolder bool
	if t.DiscNo == 0 {
		if disc, ok := identity.FolderDisc(root, path); ok && disc > 0 {
			t.DiscNo, fromFolder = disc, true
			derived = append(derived, "disc_no")
		}
	}

	var parts []string
	if len(fromSort) > 0 {
		parts = append(parts, "filled "+strings.Join(fromSort, ", ")+" from the sort tags")
	}
	if len(fromName) > 0 {
		parts = append(parts, "took the "+strings.Join(fromName, " and ")+" number from the file name")
	}
	if fromFolder {
		parts = append(parts, "took the disc number from its folder")
	}
	if len(skipped) > 0 {
		parts = append(parts, "left the inverted sort value of "+strings.Join(skipped, ", "))
	}
	if len(parts) == 0 {
		return derived, nil
	}
	return derived, &model.FileDiagnostic{
		Code:     model.DiagSortNameFallback,
		Severity: model.SeverityInfo,
		Detail:   model.CapDetail(strings.Join(parts, "; ")),
	}
}

// fileNameNumber splits a numbered file name into disc, track and the rest, under the
// strict shape when the title is the file name itself (see fileNameNumberRe).
func fileNameNumber(name string, strict bool) (disc, track int, rest string, ok bool) {
	if strict {
		m := fileNameNumberRe.FindStringSubmatch(name)
		if m == nil {
			return 0, 0, "", false
		}
		disc, _ = strconv.Atoi(m[1])
		track, _ = strconv.Atoi(m[2] + m[3])
		return disc, track, strings.TrimSpace(m[4]), true
	}
	m := fileNumberRe.FindStringSubmatch(name)
	if m == nil {
		return 0, 0, "", false
	}
	disc, _ = strconv.Atoi(m[1])
	track, _ = strconv.Atoi(m[2])
	return disc, track, strings.TrimSpace(m[3]), true
}

// TitleFromPath derives a display title from the filename (extension stripped),
// the last-resort fallback for a fully untagged file.
func TitleFromPath(path string) string {
	base := filepath.Base(path)
	if ext := filepath.Ext(base); ext != "" {
		base = base[:len(base)-len(ext)]
	}
	if base = strings.TrimSpace(base); base != "" {
		return base
	}
	return "Untitled"
}
