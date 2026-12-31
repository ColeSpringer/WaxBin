package model

import (
	"maps"
	"slices"
	"strings"
)

// This file defines the vocabulary for custom (non-standard) item tags: the tag frames
// a file carries that WaxBin's typed model does not map to a column, plus the tags a
// user sets directly. They are stored in the item_tag table and lockable under a
// namespaced "tag.<KEY>" field in field_provenance (the same shape as "credit.<role>").

// reservedTagKeys are the canonical tag keys WaxBin already maps into its own model,
// owns through another surface (credits, identifiers, sort names, acquisition, book
// fields, lyrics), or manages as file-own-audio/internal state. A custom tag may never
// use one of these keys: the scalar/credit/identifier edit APIs are the single source
// of truth for them, and preserving them here would double-store or shadow a modeled
// value. Everything else a file carries is a custom tag. Keys are canonical uppercase.
var reservedTagKeys = map[string]bool{
	// Scalar model fields and their write-back keys.
	"TITLE": true, "ARTIST": true, "ALBUM": true, "ALBUMARTIST": true, "COMPOSER": true,
	"GENRE": true, "COMMENT": true, "COMPILATION": true,
	"TRACKNUMBER": true, "TRACKTOTAL": true, "DISCNUMBER": true, "DISCTOTAL": true,
	"RECORDINGDATE": true, "RELEASEDATE": true, "ORIGINALDATE": true, "DATE": true,
	// Identifiers.
	"ISRC": true, "BARCODE": true, "CATALOGNUMBER": true, "LABEL": true,
	"MUSICBRAINZ_TRACKID": true, "MUSICBRAINZ_ALBUMID": true, "MUSICBRAINZ_RELEASEGROUPID": true,
	"MUSICBRAINZ_ARTISTID": true, "MUSICBRAINZ_ALBUMARTISTID": true,
	// Edition description: MEDIA is a track's own field and RELEASECOUNTRY its album's. Only
	// the canonical spellings appear: WaxLabel folds Picard's ID3 and MP4 variants onto
	// RELEASECOUNTRY, so the mixed-case name never reaches a tag set. Newly reserving a
	// key costs a catalog that stored one two things on the next rescan: the item_tag
	// rows go, so a `tag.MEDIA` predicate stops matching, and a locked curated row goes
	// with its lock and provenance. On-disk data is safe (TagEdit is per-key
	// set-or-clear), and the field is where the value now surfaces.
	"MEDIA": true, "RELEASECOUNTRY": true,
	// Sort names. COMPOSERSORT is reserved globally, so an audiobook file carrying
	// it loses the frame as a custom tag even though books do not consume the
	// field (m4b narrator conventionally rides COMPOSER, not its sort). The
	// scalar composer_sort surface owns the spelling for every kind, and title_sort
	// owns TITLESORT.
	"ARTISTSORT": true, "ALBUMSORT": true, "ALBUMARTISTSORT": true, "COMPOSERSORT": true,
	"TITLESORT": true,
	// Contributor roles (owned by the credit surface / item_contributor).
	"LYRICIST": true, "CONDUCTOR": true, "PERFORMER": true, "REMIXER": true, "PRODUCER": true,
	"ENGINEER": true, "MIXER": true, "ARRANGER": true, "WRITER": true, "DJMIXER": true,
	// The names a performer's and a remixer's credit has in one format, the ID3v2.4 list of
	// musicians and the APEv2 item Picard writes.
	"TMCL": true, "MIXARTIST": true,
	// Audiobook fields and lyrics.
	"NARRATOR": true, "GROUPING": true, "DESCRIPTION": true, "LONGDESCRIPTION": true,
	"MEDIATYPE": true, "LYRICS": true,
	// Acquisition provenance.
	"SOURCE_URL": true, "SOURCE_ID": true, "ACQUISITION_DATE": true,
	// File-own-audio and per-user playback state WaxBin manages elsewhere.
	"REPLAYGAIN_TRACK_GAIN": true, "REPLAYGAIN_TRACK_PEAK": true,
	"REPLAYGAIN_ALBUM_GAIN": true, "REPLAYGAIN_ALBUM_PEAK": true,
	"ENCODER": true, "ENCODEDBY": true, "ENCODING_HISTORY": true, "ACOUSTID_FINGERPRINT": true,
	"RATING": true, "PLAYCOUNT": true,
	// Wire-format frame spellings the tag library folds onto the canonical keys above
	// on every format's read path. It folded them for Matroska alone until v1.5.0,
	// which added the ID3 TXXX, MP4 freeform, APEv2, and Vorbis read folds plus global
	// edit aliases, so a catalog scanned before the bump holds them as custom tags from
	// one of those four. Reserving them retires those rows on each item's next scan and
	// stops an edit under the spelling, which the alias would now write onto the
	// canonical frame while the catalog kept believing it stored a custom tag. Most
	// fold onto projected track fields and re-surface there, REMIXED_BY onto the
	// remixer's credit. Two do not: their
	// canonical keys are reserved for owners that give a plain track no surface
	// (CONTENT_GROUP onto book-owned GROUPING, ENCODED_BY onto deliberately dropped
	// ENCODEDBY), so on a plain track those spellings stop surfacing anywhere, the same
	// cost COMPOSERSORT documents above.
	// Spellings the library aliases for edits but does not fold on every read path
	// (YEAR, ALBUM_ARTIST, UNSYNCEDLYRICS and kin) stay deliberately unreserved:
	// reserving one would drop its value entirely on the formats that read it
	// verbatim, so it keeps surfacing as a custom tag there instead.
	"PART_NUMBER": true, "TOTAL_PARTS": true, "TOTAL_DISCS": true, "LEAD_PERFORMER": true,
	"DATE_RECORDED": true, "DATE_RELEASED": true, "DATE_RELEASE": true,
	"DATE_ORIGINAL": true, "ORIGINAL_DATE": true, "ENCODED_BY": true,
	"CATALOG_NUMBER": true, "PUBLISHER": true, "REMIXED_BY": true, "CONTENT_GROUP": true,
	// Tempo, now the track.bpm column. BPM is the canonical key, and TBPM the ID3 frame
	// name ffmpeg carries a converted MP3's tempo under in Vorbis and Matroska tags, which
	// the reader takes where BPM says none. Reserving them costs a catalog that stored
	// either the same two things newly reserving MEDIA cost: the item_tag rows go on the
	// next scan, taking any lock and provenance with them, and a stored rule naming
	// tag.BPM starts erroring instead of quietly matching nothing. The value itself
	// re-enters through the column on that same scan.
	"BPM": true, "TBPM": true,
	// What the file says of its words, now the track.advisory column, at the same cost.
	"ITUNESADVISORY": true,
	// Internal rebuild hint.
	TagWaxbinItemPID: true,
}

// fileStampTagKeys are what tools leave about the file they wrote, reserved because it says
// nothing of the work and would put an "isom" or a "SoundHandler" in every converted file's
// tags: a leveler's figures, an encoder's settings, what ffmpeg carries off the file it
// converts, and the statistics of a Matroska track. It is the list WaxLabel's copy leaves out
// (tag.Key.DescribesOwnAudio), which the tag library keeps to itself; meta checks these
// against it.
var fileStampTagKeys = map[string]bool{
	// mp3gain, metaflac, loudgain and the Opus header's companions, beside REPLAYGAIN_*.
	"MP3GAIN_MINMAX": true, "MP3GAIN_ALBUM_MINMAX": true, "MP3GAIN_UNDO": true,
	"REPLAYGAIN_REFERENCE_LOUDNESS": true, "REPLAYGAIN_TRACK_RANGE": true, "REPLAYGAIN_ALBUM_RANGE": true,
	"R128_TRACK_GAIN": true, "R128_ALBUM_GAIN": true,
	// How it was encoded, as opusenc, flac, dBpoweramp, foobar2000, Mp3tag, Picard and
	// Matroska name that, and the length an ID3 tag states.
	"ENCODER_OPTIONS": true, "WAVEFORMATEXTENSIBLE_CHANNEL_MASK": true, "ENCODER SETTINGS": true,
	"ENCODERSETTINGS": true, "ENCODER_SETTINGS": true, "ENCODING SETTINGS": true, "ENCODING_SETTINGS": true,
	"ENCODED BY": true, "TLEN": true,
	// An MP4's container and iTunes' encode, off a file ffmpeg converted.
	"MAJOR_BRAND": true, "MINOR_VERSION": true, "COMPATIBLE_BRANDS": true, "HANDLER_NAME": true, "VENDOR_ID": true,
	"COM.ANDROID.VERSION": true, "ITUNSMPB": true, "ITUNNORM": true, "ENCODING PARAMS": true, "ENCODING_PARAMS": true,
	// Windows' WMA encoders.
	"MEDIAFOUNDATIONVERSION": true, "ISVBR": true, "WMFSDKVERSION": true, "WMFSDKNEEDED": true,
	"DEVICECONFORMANCETEMPLATE": true, "WMADRCPEAKREFERENCE": true, "WMADRCPEAKTARGET": true,
	"WMADRCAVERAGEREFERENCE": true, "WMADRCAVERAGETARGET": true, "WM/WMADRCPEAKREFERENCE": true,
	"WM/WMADRCPEAKTARGET": true, "WM/WMADRCAVERAGEREFERENCE": true, "WM/WMADRCAVERAGETARGET": true,
	// mkvmerge's and MakeMKV's track statistics, plain and in the language older ones gave
	// them. MakeMKV's SOURCE_ID is one only so: the plain name is an acquisition's.
	"BPS": true, "DURATION": true, "NUMBER_OF_FRAMES": true, "NUMBER_OF_BYTES": true,
	"_STATISTICS_TAGS": true, "_STATISTICS_WRITING_APP": true, "_STATISTICS_WRITING_DATE_UTC": true,
	"BPS-ENG": true, "DURATION-ENG": true, "NUMBER_OF_FRAMES-ENG": true, "NUMBER_OF_BYTES-ENG": true,
	"_STATISTICS_TAGS-ENG": true, "_STATISTICS_WRITING_APP-ENG": true, "_STATISTICS_WRITING_DATE_UTC-ENG": true,
	"SOURCE_ID-ENG": true,
}

// IsFileStampTagKey reports whether key (canonical uppercase) is reserved because it
// describes the file and not the work.
func IsFileStampTagKey(key string) bool { return fileStampTagKeys[key] }

// FileStampTagKeys returns the keys IsFileStampTagKey knows, sorted.
func FileStampTagKeys() []string { return slices.Sorted(maps.Keys(fileStampTagKeys)) }

// retargetedTagKeys are the custom keys a tag write lands on another field on every format:
// the tag library reads each as another spelling of one of its own (YEAR is the recording
// date, MUSICBRAINZ_ALBUMSTATUS is RELEASESTATUS) and writes it there. They stay unreserved
// for the reason given above, so a scan still surfaces one, but no write-back can carry it.
// meta pins the list to the tag library's alias table. A spelling only one format reads as
// a field (TCMP in an ID3 tag) is refused at that file instead.
var retargetedTagKeys = map[string]bool{
	"YEAR": true, "ORIGINALYEAR": true, "TRACK": true, "DISC": true,
	"TOTALTRACKS": true, "TOTALDISCS": true, "ALBUM ARTIST": true, "ALBUM_ARTIST": true,
	"ORGANIZATION": true, "UNSYNCEDLYRICS": true, "USLT": true,
	"DJ MIXER": true, "DJ_MIXER": true, "DJ-MIXER": true,
	"MUSICBRAINZ_ALBUMSTATUS": true, "MUSICBRAINZ_ALBUMTYPE": true,
}

// IsRetargetedTagKey reports whether a tag write under key (canonical uppercase) lands on
// another field, so a custom tag under it cannot be written back and owes its file nothing.
func IsRetargetedTagKey(key string) bool { return retargetedTagKeys[key] }

// RetargetedTagKeys returns the keys IsRetargetedTagKey knows, sorted.
func RetargetedTagKeys() []string {
	out := make([]string, 0, len(retargetedTagKeys))
	for k := range retargetedTagKeys {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// bookOwnedTagKeys are the custom-key spellings the audiobook reader promotes into a
// book's typed fields, each with the field it feeds. They are not reserved globally,
// since a music release carries an ASIN or a subtitle as a plain custom tag and reserving
// the key would drop it from every track; on a book the scalar edit owns the field, so
// SetItemTags refuses them there. TIT3 is the ID3 subtitle frame, which the tag library
// surfaces under its frame id. DESCRIPTION is reserved outright and so is absent here.
var bookOwnedTagKeys = map[string]string{
	"ASIN": "asin", "ISBN": "isbn", "SUBTITLE": "subtitle", "TIT3": "subtitle", "EDITION": "edition",
}

// BookOwnedTagField returns the book field a custom tag key (canonical uppercase) feeds
// on a book, and whether it is one of those keys.
func BookOwnedTagField(key string) (string, bool) {
	f, ok := bookOwnedTagKeys[key]
	return f, ok
}

// BookOwnedTagKeys returns the keys BookOwnedTagField knows, sorted.
func BookOwnedTagKeys() []string {
	out := make([]string, 0, len(bookOwnedTagKeys))
	for k := range bookOwnedTagKeys {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// IsReservedTagKey reports whether key (canonical uppercase) is one WaxBin owns through
// another surface or that describes the file alone (FileStampTagKeys), so it may not be
// used as a custom tag. It is the single source of truth shared by the scan-time
// custom-tag collector (which skips these) and the SetItemTags edit (which rejects them).
func IsReservedTagKey(key string) bool { return reservedTagKeys[key] || fileStampTagKeys[key] }

// ReservedTagKeys returns the reserved keys in sorted order, for the callers that
// need the whole set rather than one lookup: the store names it in SQL to sweep the
// "tag.<KEY>" provenance rows a newly reserved key stranded.
func ReservedTagKeys() []string {
	return slices.Sorted(func(yield func(string) bool) {
		for _, keys := range []map[string]bool{reservedTagKeys, fileStampTagKeys} {
			for k := range keys {
				if !yield(k) {
					return
				}
			}
		}
	})
}

// CanonicalTagKey normalizes a tag key to its canonical uppercase-ASCII form and
// reports whether it is valid, mirroring the tag library's key rules so a key that
// passes here also survives an on-disk write. It trims surrounding whitespace, rejects
// empty or non-ASCII input, uppercases (so "key" and "KEY" dedup), and rejects a byte
// outside 0x20-0x7D or a literal '=' (which the tag wire format reserves). The range
// stops one short of printable ASCII because the Vorbis comment specification does,
// so a '~' would write everywhere except there; meta pins the two rules together.
func CanonicalTagKey(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	b := []byte(s)
	for i := range b {
		c := b[i]
		if c >= 0x80 {
			return "", false // non-ASCII
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A' // uppercase
			b[i] = c
		}
		if c < 0x20 || c > 0x7D || c == '=' {
			return "", false
		}
	}
	return string(b), true
}

// CleanTagValues returns a custom tag's values as they are stored: each trimmed of
// surrounding whitespace, the empty ones dropped, in order.
func CleanTagValues(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// CutTagPrefix returns the key portion of a "tag.<KEY>" field and whether the prefix
// was present with a non-empty key. It is the custom-tag analogue of CutCreditPrefix.
func CutTagPrefix(field string) (string, bool) {
	const p = "tag."
	if len(field) > len(p) && field[:len(p)] == p {
		return field[len(p):], true
	}
	return "", false
}

// TagLockField returns the field_provenance field name a custom tag's lock uses:
// "tag.<KEY>" (for example "tag.MOOD"). It keeps custom-tag locks in the item-scoped
// field_provenance table alongside the scalar and credit fields, namespaced so they
// never collide.
func TagLockField(key string) string { return "tag." + key }

// ItemTag is one custom tag on an item: a canonical key and its ordered values.
type ItemTag struct {
	Key    string
	Values []string
}

// TagEdit is one custom tag's new values in an edit of several (SetItemTags): Key in any
// case, and no values (or only whitespace) clearing it.
type TagEdit struct {
	Key    string
	Values []string
}

// StoredTag is how one TagEdit landed: its canonical key and the number of values it
// holds after trimming, 0 for a clear.
type StoredTag struct {
	Key    string
	Stored int
}
