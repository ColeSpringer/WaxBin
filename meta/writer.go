package meta

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	waxlabel "github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
	wlerr "github.com/colespringer/waxlabel/waxerr"
)

// Writer applies tag edits to files on disk through WaxLabel. It builds on
// WaxLabel's file-path parse (ParseFile), which carries the source identity SaveBack
// needs, and enables essence verification so a tag-only write can never silently
// alter the audio: the rewrite re-hashes the copied audio bytes and refuses to
// commit if they changed. WaxBin uses WaxLabel read-only everywhere else; this is
// the one writer seam.
type Writer struct{}

// NewWriter returns a WaxLabel-backed tag writer.
func NewWriter() *Writer { return &Writer{} }

// TagEdit is one set-or-clear of a tag key. Values sets the key (replacing any
// existing values); an empty/nil Values clears it. Key is a canonical tag key name
// (e.g. "ALBUMARTIST", "REPLAYGAIN_TRACK_GAIN", "R128_TRACK_GAIN", a custom
// "WAXBIN_ITEM_PID"); an unknown key round-trips as a native custom field.
type TagEdit struct {
	Key    string
	Values []string
	// Drop narrows a clear (no Values) to these values, matched without case or
	// surrounding space as identifiers are written: the file keeps any other value the key
	// holds, and one naming none of them is left as it was. Apply honors it.
	Drop []string
	// Fill writes Values only where the key holds nothing once Drop is off it.
	Fill bool
	// Book marks an edit of a book's field, which a scan reads by the audiobook conventions.
	// A file naming the same authors or narrators (identity.SplitCredits) keeps its own marks
	// between them, and one saying "(Unabridged)" after its title goes on saying it.
	Book bool
	// people, set by CreditEdit, are the people Values name.
	people []string
	// credited, set by Credited.Edit, makes this the edit of the lists beside a credit.
	credited *Credited
	// year, set by YearEdit, is what the edit says of a date, whatever day Values gives.
	year int
}

// CreditEdit is the edit that credits names on a track under key, a role's (RoleTagKey), or
// clears it for none. A file crediting them already keeps the marks it has between them
// ("feat."), as the catalog keeps the display it shows.
func CreditEdit(key string, names []string) TagEdit {
	return TagEdit{Key: key, Values: CreditTagValues(key, names), people: names}
}

// YearEdit is the edit of a release's year. A file dated in that year already is left as it is, day
// and all. Any other takes date, the one its item has, or the year alone where that is of another.
func YearEdit(year int, date string) TagEdit {
	return TagEdit{Key: DateTagKey, Values: []string{model.DateOf(date, year)}, year: year}
}

// fieldTagKeys maps a catalog metadata field name to its canonical WaxLabel tag key.
// It is the one place that correspondence lives. Both the organize tag-write and the
// catalog field-edit write-back look up their keys through TagKeyForField, so the two
// cannot drift apart.
var fieldTagKeys = map[string]string{
	"title":             "TITLE",
	"title_sort":        "TITLESORT",
	"artist":            "ARTIST",
	"album":             "ALBUM",
	"album_sort":        "ALBUMSORT",
	"album_artist":      "ALBUMARTIST",
	"composer":          "COMPOSER",
	"composer_sort":     "COMPOSERSORT",
	"comment":           "COMMENT",
	"genre":             "GENRE",
	"year":              DateTagKey, // its edit is YearEdit
	"date":              DateTagKey,
	"track_no":          "TRACKNUMBER",
	"track_total":       "TRACKTOTAL",
	"disc_no":           "DISCNUMBER",
	"disc_total":        "DISCTOTAL",
	"bpm":               "BPM",
	"media":             "MEDIA",
	"label":             string(tag.Label),
	"barcode":           string(tag.Barcode),
	"catalog_number":    string(tag.CatalogNumber),
	"country":           string(tag.ReleaseCountry),
	"artist_sort":       string(tag.ArtistSort),
	"album_artist_sort": string(tag.AlbumArtistSort),
	"isrc":              "ISRC",
	"mbid":              "MUSICBRAINZ_TRACKID", // recording MBID (track write-back only)
	"compilation":       "COMPILATION",
	"explicit":          string(tag.ITunesAdvisory),
}

// DateTagKey is the tag a file states its release's date in, DATE in a Vorbis comment.
const DateTagKey = string(tag.RecordingDate)

// The tags a file lists its artist and album artist credits' MusicBrainz ids in, one per
// name in the credit's order.
const (
	ArtistIDTagKey      = string(tag.MBArtistID)
	AlbumArtistIDTagKey = string(tag.MBAlbumArtistID)
)

// TagKeyForField returns the canonical WaxLabel tag key an on-disk write uses for a
// catalog field name, and whether the field has one.
func TagKeyForField(field string) (string, bool) {
	k, ok := fieldTagKeys[field]
	return k, ok
}

// RetargetedTagKey returns the field a tag write under key lands on, on every format, when
// WaxLabel reads key as another spelling of one (YEAR is RECORDINGDATE), and whether it
// does. A custom tag under such a key cannot be written back as itself.
func RetargetedTagKey(key string) (string, bool) {
	k, err := tag.ParseKey(key)
	if err != nil {
		return "", false
	}
	if to := waxlabel.ResolveAlias(k); to != k {
		return string(to), true
	}
	return "", false
}

// AcquisitionTagEdits builds the tag edits for an item's origin provenance: the two
// source keys plus the acquisition date. An empty or zero value clears its key rather
// than writing a blank one, so a correction that emptied a field empties it on disk too
// and a clear passes three zero values.
//
// It lives here, beside the reader that parses these keys back, for the reason
// fieldTagKeys gives: one place for the correspondence so the two cannot drift. The
// date carries that most directly. ACQUISITION_DATE is a partial-date key with no clock
// and no zone, so a file holds day precision in UTC and nothing finer, and the layout
// written is the one parseAcquiredAt reads.
func AcquisitionTagEdits(sourceURL, sourceID string, acquiredAtNS int64) []TagEdit {
	edits := []TagEdit{
		{Key: string(tag.SourceURL)},
		{Key: string(tag.SourceID)},
		{Key: string(tag.AcquisitionDate)},
	}
	if sourceURL != "" {
		edits[0].Values = []string{sourceURL}
	}
	if sourceID != "" {
		edits[1].Values = []string{sourceID}
	}
	if acquiredAtNS != 0 {
		edits[2].Values = []string{time.Unix(0, acquiredAtNS).UTC().Format(acquisitionDateLayouts[0])}
	}
	return edits
}

// DerivedSortPair names a display field whose edit drops the sort spelling beside it:
// the catalog sort field that can carry an explicit value or a lock, and the on-disk tag a
// scan reads the spelling from. The write-back uses it to clear the stale
// sort tag beside a display-name edit; a tag left behind would feed the next scan and
// bring back the spelling of the name the edit replaced. See Library.writeBackFields.
type DerivedSortPair struct {
	Field     string
	SortField string
	TagKey    string
}

// The pairs per kind, each ordered so the produced tag edits are deterministic. A book's
// title is its album tag, so its spelling is ALBUMSORT, and its author is its album
// artist, whose sort is read from ARTISTSORT where ALBUMARTISTSORT says none.
var (
	trackSortPairs = []DerivedSortPair{
		{Field: "title", SortField: "title_sort", TagKey: string(tag.TitleSort)},
		{Field: "artist", SortField: "artist_sort", TagKey: string(tag.ArtistSort)},
		{Field: "album", SortField: "album_sort", TagKey: string(tag.AlbumSort)},
		{Field: "album_artist", SortField: "album_artist_sort", TagKey: string(tag.AlbumArtistSort)},
		{Field: "composer", SortField: "composer_sort", TagKey: string(tag.ComposerSort)},
	}
	bookSortPairs = []DerivedSortPair{
		{Field: "title", SortField: "title_sort", TagKey: string(tag.AlbumSort)},
		{Field: "author", SortField: "author_sort", TagKey: string(tag.AlbumArtistSort)},
		{Field: "author", SortField: "author_sort", TagKey: string(tag.ArtistSort)},
	}
)

// DerivedSortPairs returns a kind's display-field to sort-spelling correspondences, in a
// fixed order; none for a kind with no on-disk write-back.
func DerivedSortPairs(kind model.Kind) []DerivedSortPair {
	switch kind {
	case model.KindTrack:
		return slices.Clone(trackSortPairs)
	case model.KindBook:
		return slices.Clone(bookSortPairs)
	}
	return nil
}

// roleTagKeys maps a contributor role to its canonical WaxLabel tag key, which a scan reads the
// credit of a producer or a lyricist from (readCredits) and a write-back puts it in. The write is
// of a track's credit that the item shows in no text of its own (creditShown in credits.go), and
// of a composer credit set anew. Every credit an item does show is written as an edit of the field that shows it
// (creditsAsFields): a track's artist and album artist, and a book's author and narrator. A
// book's translator and editor are refused. The entries nothing reaches stay so that every
// role with a canonical key is listed.
var roleTagKeys = map[model.ContributorRole]string{
	model.RoleArtist:      string(tag.Artist),
	model.RoleAlbumArtist: string(tag.AlbumArtist),
	model.RoleComposer:    string(tag.Composer),
	model.RoleLyricist:    string(tag.Lyricist),
	model.RoleConductor:   string(tag.Conductor),
	model.RolePerformer:   string(tag.Performer),
	model.RoleRemixer:     string(tag.Remixer),
	model.RoleProducer:    string(tag.Producer),
	model.RoleEngineer:    string(tag.Engineer),
	model.RoleMixer:       string(tag.Mixer),
	model.RoleArranger:    string(tag.Arranger),
	model.RoleWriter:      string(tag.Writer),
	model.RoleDJMixer:     string(tag.DJMixer),
	model.RoleNarrator:    string(tag.Narrator),
}

// RoleTagKey returns the canonical WaxLabel tag key an on-disk write uses for a
// contributor role, and whether the role has one wired for write-back. Only the credits of
// a track that no field of its own shows are written through it.
func RoleTagKey(role model.ContributorRole) (string, bool) {
	k, ok := roleTagKeys[role]
	return k, ok
}

// CreditTagValues shapes a track credit's names for its on-disk key. A multivalued key
// (ARTIST, PERFORMER, PRODUCER) takes one value per holder, which is what the key means and
// what every reader expects. So does ALBUMARTIST, whose values WaxBin reads one by one:
// joined, they would file the album under the whole text rather than its first artist. Any
// credit role takes a value for each person too, CONDUCTOR and REMIXER though the tag library
// calls them single-valued: that is how Picard writes them, and a credit set back to what it
// was leaves the file as it was. PERFORMER takes one for each instrument somebody plays.
// NARRATOR takes the names joined with "; ", which the reader splits back apart. The book path
// joins every key and leaves the writer to keep apart what a file states apart (keptApart), see
// the KindBook arm of Library.writeItem.
func CreditTagValues(key string, names []string) []string {
	k := tag.Key(key)
	if names = creditTagValues(k, names); len(names) <= 1 || k.Multivalued() || k == tag.AlbumArtist || creditKeys[k] {
		return names
	}
	return []string{strings.Join(names, "; ")}
}

// bookFieldTagKeys maps a book metadata field to the on-disk tag key(s) the audiobook
// scanner reads back for it, so a book edit round-trips through a rescan. It is a
// separate map from fieldTagKeys because a book reconstructs the same catalog fields
// from different tags than a track does: a book's title is the ALBUM tag (the file
// TITLE holds a part or chapter name) and its author is ALBUMARTIST, so its author
// sort is ALBUMARTISTSORT (the first key the scanner's author_sort derive reads).
// narrator maps to two keys, NARRATOR and the COMPOSER fallback the scanner also reads
// (the Audiobookshelf convention), so both stay in step. series is deliberately not in
// this map. It packs a name and a sequence into one GROUPING value, so the caller builds
// that through BookSeriesTagKey and PackSeriesGrouping.
//
// Every key here is one PromoteBookFields reads back, and that is the rule for adding one:
// a key only the writer knows is cleared by the next content-changed rescan, which is the
// loss the write-back exists to prevent. publisher writes the LABEL key because that is
// the frame it is read from (TPUB, or PUBLISHER on Vorbis and Matroska), which a book
// does not otherwise use. subtitle and edition have no key in the tag library, so they
// ride custom keys of their own names (a TXXX user frame on ID3, a freeform atom on MP4)
// that the reader promotes for a book alone; description is the typed DESCRIPTION key.
//
// asin, isbn, and edition are identity inputs (identity.BookKey), unlike every other
// entry here except title and author. A caller that writes them must re-anchor the
// book's stored identity key from the file's post-write tags, or the next scan resolves
// a different item; see reanchorBookIdentity and bookIdentityEdited. mbid is not an
// identity input, so it needs no re-anchor.
//
// author_sort round-trips as written: the scanner keeps the ALBUMARTISTSORT spelling, else
// the ARTISTSORT one, and folds the key it orders by beside it, so a clear empties both
// (BookFieldClearKeys).
var bookFieldTagKeys = map[string][]string{
	"title":       {string(tag.Album)},
	"title_sort":  {string(tag.AlbumSort)},
	"author":      {string(tag.AlbumArtist)},
	"author_sort": {string(tag.AlbumArtistSort)},
	"narrator":    {string(tag.Narrator), string(tag.Composer)},
	"genre":       {string(tag.Genre)},
	"year":        {DateTagKey}, // its edit is YearEdit
	"date":        {DateTagKey},
	"asin":        {"ASIN"}, // no tag constant: read back by name in PromoteBookFields
	"isbn":        {"ISBN"},
	"publisher":   {string(tag.Label)},
	"mbid":        {"MUSICBRAINZ_ALBUMID"}, // a book's release id, read back by bookInput
	"subtitle":    {"SUBTITLE"},
	"edition":     {"EDITION"},
	"description": {string(tag.Description)},
}

// BookFieldTagKeys returns the on-disk tag keys the audiobook scanner reads back for a
// book metadata field, and whether the field has any. Only series has none; it is
// handled through BookSeriesTagKey.
func BookFieldTagKeys(field string) ([]string, bool) {
	k, ok := bookFieldTagKeys[field]
	return k, ok
}

// BookFieldClearKeys returns the keys a clear of a book field must empty besides the ones
// it writes. The reader folds DESCRIPTION and LONGDESCRIPTION into one description, reads
// the author sort from ARTISTSORT where ALBUMARTISTSORT is empty, and reads the title
// spelling of a book with no album from TITLESORT where ALBUMSORT is empty and the date from
// RELEASEDATE where DATE is, so clearing the first key alone lets the other read back as the
// old value; a set leaves the other alone, since the key it writes is the one read first. The
// writer sees to a RELEASEDATE that says more than the date set.
func BookFieldClearKeys(field string) []string {
	switch field {
	case "description":
		return []string{string(tag.LongDescription)}
	case "author_sort":
		return []string{string(tag.ArtistSort)}
	case "title_sort":
		return []string{string(tag.TitleSort)}
	case "year", "date":
		return []string{string(tag.ReleaseDate)}
	}
	return nil
}

// TrackFieldClearKeys returns the keys a clear of a track field must empty besides the one
// it writes: the reader takes the tempo from TBPM where BPM says none and the date from
// RELEASEDATE where DATE does, so clearing the first alone would read the old value back. A set
// leaves the other, since the key it writes is read first. The original date stays, and a file
// left with no other gives it.
func TrackFieldClearKeys(field string) []string {
	switch field {
	case "bpm":
		return []string{tbpmKey}
	case "year", "date":
		return []string{string(tag.ReleaseDate)}
	}
	return nil
}

// BookSeriesTagKey is the single tag that carries a book's series and sequence. The
// scanner splits it back into a series name and sequence (parseSeries); PackSeriesGrouping
// is the inverse that builds the value an edit writes.
const BookSeriesTagKey = string(tag.Grouping)

// EntityFieldTagKey returns the on-disk tag key an entity-curation field fans out to
// across the entity's member files, and whether the field has one: an album's release
// identifiers and sort (MUSICBRAINZ_ALBUMID, BARCODE, LABEL, CATALOGNUMBER,
// RELEASECOUNTRY, ALBUMSORT), a release group's id and original date
// (MUSICBRAINZ_RELEASEGROUPID, ORIGINALDATE), and an artist's sort (ARTISTSORT).
//
// An album's or a group's id is safe to write because a scan of a file naming one joins
// the row holding it in its mbid column, so the entity keeps its row though its key does
// not move. Its write is all of the member files or none (the caller's check), since a
// catalog rebuilt from a half-written album would key the tagged members apart from the
// rest. An artist's id has no tag of its own: a file lists it beside each credit that names the
// artist, with one for everybody else named there (Credited.Relist).
//
// An album's media stays DB-only, for a reason that is about the tag rather than
// identity: MEDIA is a per-medium tag while the fan-out writes one value to every member
// file, so an album-level edit would stamp "CD" over a DVD medium's tracks, whose own medium
// is an item's field (fieldTagKeys). Country has no
// such problem, since every disc of a release shares one, and it fans. The two-letter code
// model.NormalizeCountry produces is also what WaxLabel's malformed-country lint accepts,
// so a fanned value is clean on disk. A release group's type stays DB-only.
func EntityFieldTagKey(entityType model.MergeEntity, field string) (string, bool) {
	switch entityType {
	case model.MergeAlbum:
		switch field {
		case "sort":
			return string(tag.AlbumSort), true
		case "barcode":
			return string(tag.Barcode), true
		case "label":
			return string(tag.Label), true
		case "catalog_number":
			return string(tag.CatalogNumber), true
		case "country":
			return string(tag.ReleaseCountry), true
		case "mbid":
			return string(tag.MBReleaseID), true
		}
	case model.MergeReleaseGroup:
		switch field {
		case "mbid":
			return string(tag.MBReleaseGroupID), true
		case "original_date":
			return string(tag.OriginalDate), true
		}
	case model.MergeArtist:
		if field == "sort" {
			return string(tag.ArtistSort), true
		}
	}
	return "", false
}

// WriteResult reports the file's on-disk state after a write. When Changed is false
// the edits were a no-op and the file was not rewritten (Size/MTimeNS/ContentHash
// are left zero, since the caller already holds the current values).
//
// Warnings is independent of Changed: a no-op can still carry a warning, so a
// caller that branches on Changed alone would miss exactly the case where the edit
// had no effect because the format could not store the value.
type WriteResult struct {
	Changed     bool
	Size        int64
	MTimeNS     int64
	ContentHash string
	Warnings    []model.TagWriteWarning
	// Cover is set by ApplyPicture: the picture in the file's tags a read takes as its
	// cover once the write is in, nil for none. After a clear that is a back cover or a
	// booklet scan the file still holds, which a read falls back to.
	Cover *model.ArtImage
	// ReleaseIDs is set by a write that named the tags of the release or its group: the ids
	// a read finds in the file once the write is in.
	ReleaseIDs *model.ReleaseIDs
	// Edition is set by a write that named a tag of the edition or the original date: what a
	// read finds in the file once the write is in.
	Edition *model.FileEdition
	// Date is set by a write that named a date of any kind: the release date a read finds.
	Date *string
	// Credits is what the write did to the lists beside each credit it was given (Credited),
	// and for one that changed nothing what the file lists there.
	Credits []model.CreditWrite
	// Set is set by Apply: the keys it gave a value they did not hold.
	Set []string
	// Named is every tag the edits were of, whether or not they changed it, as Warnings name
	// them.
	Named []string
}

// unrepresentedCodes are the WaxLabel warning codes that mean the write was lossy:
// the key does not hold what was asked for, or the rewrite could not carry content
// the file held. They are the codes WaxLabel's own CLI refuses under --strict,
// narrowed to the edits this writer makes (tag values and a front cover; chapters and
// synced lyrics are never written here). The rest of the vocabulary is advisory (a
// number/total conflict, an MP4 multi-atom note) and carries no loss.
//
// It is an allowlist rather than a denylist for a reason: an unclassified future code
// falls back to today's silence instead of raising a false alarm about a value that
// was written correctly. WarnPictureSelectorMiss stays out on purpose: the CLI
// escalates it for a picture removal that matched nothing, but ApplyPicture removes
// the front cover before every embed, so on a coverless file the miss is the normal
// path rather than a loss.
var unrepresentedCodes = map[waxlabel.WarningCode]bool{
	// The value did not land as given: dropped, normalized, stored with less
	// precision, or a numeric GENRE read back as a name on an ID3-based format.
	// Several values on a key whose canonical reading is one count too: the file
	// keeps them all and every typed reader sees the first alone. WaxBin's own credit
	// write-back joins such names (CreditTagValues), so this guards the other routes.
	waxlabel.WarnValueDropped:      true,
	waxlabel.WarnValueCoerced:      true,
	waxlabel.WarnValueReduced:      true,
	waxlabel.WarnNumericGenre:      true,
	waxlabel.WarnSingleValuedMulti: true,
	// Structure around the value the destination could not keep, or a picture it
	// cannot store at all.
	waxlabel.WarnTagStructureDropped:    true,
	waxlabel.WarnPictureMetadataDropped: true,
	waxlabel.WarnPictureUnsupported:     true,
	// Content the rewrite destroyed that the edit never named. Keyless apart from a
	// legacy strip naming the keys it took, so the diagnostic carries the loss in prose.
	waxlabel.WarnDuplicateTagBlockDropped: true,
	waxlabel.WarnMalformedTagEntryDropped: true,
	waxlabel.WarnLegacyStripDropped:       true,
}

// PostWriteWarningCode marks a write whose bytes landed but whose post-commit step
// (the directory sync, a restored file attribute) failed. WaxLabel v1.4 reports
// that outcome as committed-with-error; the writer folds it into Warnings so the
// caller records the file's new state instead of counting a landed write as
// failed. It is never Unrepresented, since no value was lost; consumers that want
// the event visible log entries carrying this code.
const PostWriteWarningCode = "post-write"

// LegacyCoverWarningCode marks a cover clear that left a front cover in a legacy tag
// container (an APEv2 tag on an MP3, a stray ID3v2 tag ahead of a FLAC), which a write
// keeps and a read still takes. It is Unrepresented: the clear did not reach the file.
const LegacyCoverWarningCode = "legacy-cover-kept"

// writeCode classifies a WaxLabel failure. Cancellation is CodeCanceled wherever
// it surfaces. A write refusal, meaning the file or format cannot take the edit at
// all (a fragmented MP4, a chained or unaligned Ogg stream, an unwritable or
// unparseable container, an unsupported tag, an oversized picture, content past what
// the format holds), is CodeUnsupported, matching ApplyPicture's capability gate. A
// filesystem error reaching the file is CodeIO. Anything else takes fallback: a bad
// edit at parse or prepare, an I/O failure at execute.
func writeCode(err error, fallback waxerr.Code) waxerr.Code {
	var pe *fs.PathError
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return waxerr.CodeCanceled
	case errors.Is(err, wlerr.ErrFragmented) || errors.Is(err, wlerr.ErrUnsupportedFormat) ||
		errors.Is(err, wlerr.ErrUnsupportedTag) || errors.Is(err, wlerr.ErrPictureTooLarge) ||
		errors.Is(err, wlerr.ErrContentTooLarge) ||
		errors.Is(err, wlerr.ErrChainedStream) || errors.Is(err, wlerr.ErrUnalignedStream):
		return waxerr.CodeUnsupported
	case errors.As(err, &pe):
		return waxerr.CodeIO
	}
	return fallback
}

// commitPlan executes the plan in place and reports the file's post-write state.
// A landed write is success even when a post-commit step failed (the plan is
// spent and the bytes are on disk); that failure rides in Warnings under
// PostWriteWarningCode. One narrow exception keeps the reported state truthful: a
// landed write whose content hash cannot be read reports the error anyway, since
// the caller cannot update the file row without the hash, and the next scan
// re-hashes and heals that row. Size and mtime come from WaxLabel's own
// post-commit stat (Dest), so a racing external write cannot skew them.
func commitPlan(ctx context.Context, plan *waxlabel.Plan, op, path, what string, warnings []model.TagWriteWarning) (*WriteResult, error) {
	_, sres, err := plan.Execute(ctx, waxlabel.SaveBack())
	if err != nil && !sres.Committed {
		return nil, waxerr.Classifyf(writeCode(err, waxerr.CodeIO), op, err, "writing %s to %s", what, path)
	}
	if err != nil {
		// Sanitized at the seam like every other warning; the error text embeds the
		// file path, which the terminal must not have to trust.
		warnings = append(warnings, model.TagWriteWarning{
			Code: PostWriteWarningCode, Message: model.CapDetail(tag.SanitizeLine(err.Error())),
		})
	}
	size, mtime := sres.Dest.Size, sres.Dest.ModTimeUnixNano
	if mtime == 0 {
		// Dest's zero mtime is WaxLabel's "unknown" marker; fall back to a stat.
		info, serr := os.Stat(path)
		if serr != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, serr)
		}
		size, mtime = info.Size(), info.ModTime().UnixNano()
	}
	ch, err := identity.ContentHash(path)
	if err != nil {
		return nil, err
	}
	return &WriteResult{Changed: true, Size: size, MTimeNS: mtime, ContentHash: ch, Warnings: warnings}, nil
}

// writeWarnings projects a write plan's warnings into the model. It is the one place
// WaxLabel's warning vocabulary is interpreted, which keeps waxlabel types out of
// model and gives the allowlist a single home.
//
// A warning naming several keys fans out to one entry per key, so a consumer can
// match a warning to a field without parsing prose. Warning.Keys is documented as
// empty for a warning that names no specific key: the value-level codes are keyed
// and the rewrite-loss codes mostly are not, so a keyless warning is carried with an
// empty Key rather than indexed into or dropped.
func writeWarnings(ws []waxlabel.Warning) []model.TagWriteWarning {
	if len(ws) == 0 {
		return nil
	}
	out := make([]model.TagWriteWarning, 0, len(ws))
	for _, w := range ws {
		// Warning.String renders "[code] message" through tag.SanitizeLine. The raw
		// Message is not sanitized, and it can embed a file-derived snippet.
		//
		// The cap goes here, at the seam where waxlabel's vocabulary becomes the model,
		// rather than at each consumer. SanitizeLine escapes the terminal-hijack and
		// newline classes but leaves the length alone, and the writers persist this
		// Message verbatim as a tag_write_lost detail. Capping once at the seam bounds
		// every consumer, including any added later.
		mw := model.TagWriteWarning{
			Code:          w.Code.String(),
			Message:       model.CapDetail(w.String()),
			Unrepresented: unrepresentedCodes[w.Code],
		}
		if len(w.Keys) == 0 {
			out = append(out, mw)
			continue
		}
		for _, k := range w.Keys {
			e := mw
			e.Key = string(k)
			// Several album artists, conductors, labels or catalog numbers are read back, whatever
			// other readers make of them.
			if w.Code == waxlabel.WarnSingleValuedMulti && (k == tag.AlbumArtist || editionList(k) || creditKeys[k]) {
				e.Unrepresented = false
			}
			out = append(out, e)
		}
	}
	return out
}

// ApplyOption tunes one Apply call.
type ApplyOption func(*applyOptions)

type applyOptions struct {
	outputGain *int
}

// WithOutputGain sets the file's header output gain, the gain a player applies
// before it reads any tag, as an absolute Q7.8 integer. Only Ogg Opus stores one:
// anywhere else WaxLabel refuses the whole write, tags included, which writeCode
// reports as CodeUnsupported. A value the file already carries is a no-op.
func WithOutputGain(q78 int) ApplyOption {
	return func(o *applyOptions) { o.outputGain = &q78 }
}

// Apply writes edits to the file at path atomically and in place, preserving the
// audio essence (WithVerifyEssence). It returns the new size, mtime, and content
// hash so the caller can update the catalog's file row through the optimistic
// file-state seam. A no-op edit set reports Changed=false without rewriting.
//
// A tag a scan reads as the value it is given is left as it stands (readsAs), whatever more it
// says, and a list a file states in a value each stays apart (keptApart).
//
// An error means the file was not rewritten, apart from the one narrow exception
// commitPlan documents (a landed write whose hash cannot be read; the next scan
// heals it). A write whose bytes landed but whose post-commit step failed reports
// success with a post-write warning instead.
func (w *Writer) Apply(ctx context.Context, path string, edits []TagEdit, opts ...ApplyOption) (*WriteResult, error) {
	var o applyOptions
	for _, opt := range opts {
		opt(&o)
	}
	if len(edits) == 0 && o.outputGain == nil {
		return &WriteResult{Changed: false}, nil
	}
	var credits []model.CreditWrite
	var keys []string
	res, err := writeTags(ctx, "meta.Writer.Apply", path, applyEdits(edits, o, &credits, &keys), nil)
	if err != nil {
		return nil, err
	}
	res.Credits, res.Set, res.Named = credits, keys, namedTags(edits)
	release, edition, dated := slices.ContainsFunc(edits, namesRelease), slices.ContainsFunc(edits, namesEdition), slices.ContainsFunc(edits, namesDate)
	if !res.Changed || !release && !edition && !dated {
		return res, nil
	}
	// The bytes are in, so a cancel is too late to matter.
	doc, err := waxlabel.ParseFile(context.WithoutCancel(ctx), path, waxlabel.WithUnmeasuredAudio())
	if err != nil {
		// What the file says now is not known. Recorded with a time it does not have, it is read
		// by the next scan, which would pass it over otherwise.
		res.MTimeNS = 0
		return res, nil
	}
	if release {
		ids := doc.Fields().MusicBrainz
		res.ReleaseIDs = &model.ReleaseIDs{Release: strings.TrimSpace(ids.ReleaseID), Group: strings.TrimSpace(ids.ReleaseGroupID)}
	}
	if !edition && !dated {
		return res, nil
	}
	t := tagsFromDoc(doc, doc.Fields())
	applyLegacyFallback(&t, doc)
	if dated {
		res.Date = &t.Date
	}
	if edition {
		res.Edition = &model.FileEdition{Label: t.Label, CatalogNumber: t.CatalogNumber, Barcode: t.Barcode, Country: t.Country, OriginalDate: t.OriginalDate}
	}
	return res, nil
}

func namedTags(edits []TagEdit) []string {
	var out []string
	for _, e := range edits {
		if e.credited != nil {
			out = append(out, string(creditTags[e.credited.Field].each))
		}
		k := waxlabel.ResolveAlias(tag.Key(e.Key))
		if out = append(out, string(k)); secondKeys[k] != "" {
			out = append(out, string(secondKeys[k]))
		}
	}
	return out
}

// editionList reports a key a scan reads every value of, joined (model.EditionValues).
func editionList(k tag.Key) bool { return k == tag.Label || k == tag.CatalogNumber }

// namesEdition reports whether an edit is of a tag a track keeps for its album or the album's
// release group.
func namesEdition(e TagEdit) bool {
	switch tag.Key(e.Key) {
	case tag.Label, tag.CatalogNumber, tag.Barcode, tag.ReleaseCountry, tag.OriginalDate:
		return !e.Book
	}
	return false
}

// namesDate reports whether an edit is of a tag a file's release date is read from (releaseDate).
func namesDate(e TagEdit) bool {
	switch waxlabel.ResolveAlias(tag.Key(e.Key)) {
	case tag.RecordingDate, tag.ReleaseDate, tag.OriginalDate:
		return true
	}
	return false
}

// namesRelease reports whether an edit is of a tag that names the file's release or its group.
func namesRelease(e TagEdit) bool {
	return e.Key == string(tag.MBReleaseID) || e.Key == string(tag.MBReleaseGroupID)
}

// Check prepares the write Apply would make of edits to the file at path and writes
// nothing. Its error is CodeIO for a file it could not replace now (Replaceable), asked
// first since it reads nothing, or the one Apply would return before writing,
// CodeUnsupported for a file or format that cannot take the edits. lost names each edited
// key whose value the format would not store as given, as an unrepresented warning on
// Apply's result would. A write can still fail while it runs, on a disk that fills or a
// file another program takes in between.
func (w *Writer) Check(ctx context.Context, path string, edits []TagEdit) (lost []string, err error) {
	const op = "meta.Writer.Check"
	if err := Replaceable(path); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	_, warnings, err := prepareTags(ctx, op, path, applyEdits(edits, applyOptions{}, nil, nil), nil)
	if err != nil {
		return nil, err
	}
	for _, wn := range warnings {
		if wn.Unrepresented && wn.Key != "" {
			lost = append(lost, wn.Key)
		}
	}
	return lost, nil
}

// FormRefused reports whether err is the tag writer refusing a file in its current
// form, which no other set of edits gets past: a format it reads and never writes, a
// fragmented MP4, a chained or unaligned Ogg stream. A key or a value it will not store
// is not one, since the file still takes the rest.
func FormRefused(err error) bool {
	return errors.Is(err, wlerr.ErrUnsupportedFormat) || errors.Is(err, wlerr.ErrFragmented) ||
		errors.Is(err, wlerr.ErrChainedStream) || errors.Is(err, wlerr.ErrUnalignedStream)
}

// applyEdits records Apply's edits on a parsed file, and where they are set, in credits what they
// do to the lists beside its credits and in keys the ones they give another value.
func applyEdits(edits []TagEdit, o applyOptions, credits *[]model.CreditWrite, keys *[]string) tagEditor {
	return func(doc *waxlabel.Document, ed *waxlabel.Editor) error {
		// What the edits leave a tag holding, for the ones that change it.
		left := map[tag.Key][]string{}
		set := func(k tag.Key, values ...string) {
			ed.Set(k, values...)
			left[k] = values
		}
		clear := func(k tag.Key) {
			ed.Clear(k)
			left[k] = nil
		}
		for _, e := range edits {
			if e.credited != nil {
				continue
			}
			k := waxlabel.ResolveAlias(tag.Key(e.Key))
			held, _ := doc.Get(k)
			if e.Fill {
				if kept, _ := without(k, e, held); len(trimAll(kept)) > 0 {
					e.Values = nil
				} else {
					e.Drop = nil
				}
			}
			switch {
			case e.Fill && len(e.Values) == 0 && len(e.Drop) == 0:
			case creditKeys[k]:
				people := e.people
				if len(people) == 0 {
					people = creditNamesOf(k, e.Values, artistsIn(doc))
				}
				if !slices.Equal(creditNamesOf(k, creditValues(doc, k), artistsIn(doc)), people) {
					putCredit(doc, k, e.Values, set, clear)
				}
			case len(e.people) > 0 && slices.Equal(creditedIn(k, held), e.people):
			case !e.Book && editionList(k) && len(e.Values) > 0:
				if model.JoinEditionValues(held) != model.JoinEditionValues(e.Values) {
					set(k, e.Values...)
				}
			case len(e.Values) == 1 && readsAs(k, readFrom(doc, k, held), e):
			case len(e.Values) == 1 && len(held) > 1 && keptApart(k, e.Book):
				set(k, trimAll(strings.Split(e.Values[0], ";"))...)
			case e.Book && k == tag.Album && len(e.Values) == 1:
				set(k, keepAbridged(e.Values[0], first(held)))
			case len(e.Values) > 0:
				set(k, e.Values...)
				if k == tag.RecordingDate && e.year == 0 && len(e.Values) == 1 {
					// A release date tag that says more would be read for the date set.
					if d, _ := releaseDate(e.Values, allTags(doc, tag.ReleaseDate), nil); d != e.Values[0] {
						clear(tag.ReleaseDate)
					}
				}
			case len(e.Drop) > 0:
				kept, dropped := without(k, e, held)
				switch {
				case !dropped:
				case len(kept) == 0:
					clear(k)
				default:
					set(k, kept...)
				}
			case !saysZero(k, held):
				clear(k)
			}
			if keys != nil && len(left[k]) > 0 {
				*keys = append(*keys, e.Key)
			}
		}
		for _, e := range edits {
			c := e.credited
			if c == nil {
				continue
			}
			was := creditIn(doc, c.Field, c.Book)
			values, changed := left[creditTags[c.Field].credit]
			if !changed {
				values = was.values
			}
			w, err := c.apply(ed, was, creditIn(doc, model.OtherCredit(c.Field), c.Book), trimAll(values))
			if err != nil {
				return err
			}
			if credits != nil {
				*credits = append(*credits, w)
			}
		}
		if o.outputGain != nil {
			ed.SetOutputGain(*o.outputGain)
		}
		return nil
	}
}

// without is the values a tag holds less those an edit drops, and whether it held one. A list
// a scan reads the values of apart is dropped from the same way, however many tags hold it.
func without(k tag.Key, e TagEdit, held []string) (kept []string, dropped bool) {
	values := slices.Clone(held)
	if editionList(k) && !e.Book {
		values = model.EditionValues(model.JoinEditionValues(held))
	}
	kept = slices.DeleteFunc(slices.Clone(values), func(v string) bool {
		return slices.ContainsFunc(e.Drop, func(d string) bool {
			return strings.EqualFold(strings.TrimSpace(v), strings.TrimSpace(d))
		})
	})
	return kept, len(kept) != len(values)
}

// saysZero reports whether held is a number of 0 under k, which a scan reads as none: a hidden track's,
// say, or the advisory iTunes gives a song that has none. A clear leaves it as it is.
func saysZero(k tag.Key, held []string) bool {
	switch k {
	case tag.TrackNumber, tag.TrackTotal, tag.DiscNumber, tag.DiscTotal, tag.BPM:
		n, err := strconv.Atoi(strings.TrimSpace(first(held)))
		return err == nil && n == 0
	case tag.ITunesAdvisory:
		return model.AdvisoryOfTag(first(held)) == ""
	}
	return false
}

// readsAs reports whether a scan of a file holding held under k reads the one value an edit
// gives it already. A tag can say more than the catalog shows of it (the time of a date, a
// second comment, genres in a value each), and a value sent back as it was shown says nothing
// against the rest, nor does a year against the day (YearEdit). A list read value by value, a
// credit's artists or their ids, never does: "Tyler, The Creator" is one artist or two by how many
// values state it.
func readsAs(k tag.Key, held []string, e TagEdit) bool {
	held = trimAll(held)
	if len(held) == 0 {
		return false
	}
	read := held[0]
	switch {
	case keptApart(k, e.Book):
		read = joinValues(held)
	case k == tag.RecordingDate && e.year > 0:
		return model.DateYear(read) == e.year
	case k == tag.OriginalDate:
		read = model.MostPreciseDate(held)
	case k.NumberPair():
		n, _ := tag.ParseNumPair(read, "")
		read = strconv.Itoa(n)
	case k == tag.BPM:
		read = strconv.Itoa(bpmFromTag(read))
	case k == tag.ITunesAdvisory:
		return model.AdvisoryOfTag(read) == model.AdvisoryOfTag(e.Values[0])
	case k == tag.Grouping:
		read = PackSeriesGrouping(parseSeries(read))
	case k == tag.AlbumArtist && len(held) > 1, k != tag.Comment && (!k.Known() || k.Multivalued()):
		return false
	}
	if e.Book && (k == tag.AlbumArtist || k == tag.Narrator || k == tag.Composer) {
		return slices.Equal(SplitCredits(read), SplitCredits(e.Values[0]))
	}
	return read == e.Values[0]
}

// readFrom is the values a scan reads the field of k from: held, those under it, or the ones
// under a key the reader takes the field from where k states none (tagsFromDoc), a tempo from
// TBPM. A date is the one the scan makes of all that a file states (dateFromDoc).
func readFrom(doc *waxlabel.Document, k tag.Key, held []string) []string {
	switch k {
	case tag.RecordingDate:
		if date, _ := dateFromDoc(doc); date != "" {
			return []string{date}
		}
	case tag.BPM:
		if len(trimAll(held)) == 0 {
			held, _ = doc.Get(tbpmKey)
		}
	}
	return held
}

// keptApart reports a key whose list an edit writes as one text, "; " between the names, and
// a scan reads the same whether the file holds that text or a value for each. A track's
// album artist is not one: the text is what its album is filed under, or the first value.
func keptApart(k tag.Key, book bool) bool {
	return k == tag.Genre || k == tag.Composer || book && k == tag.AlbumArtist
}

// keepAbridged is a book's new title with the abridged marker held, the title the file states,
// ends in, unless the new one ends in one of its own.
func keepAbridged(title, held string) string {
	_, marker := CutAbridged(held)
	if _, own := CutAbridged(title); marker == "" || own != "" {
		return title
	}
	return title + " " + marker
}

// creditedIn is the people a track's file credits in the values held under k, an artist credit's or
// the composer's, read as a scan reads them: an artist or album artist by a value each, one value and
// a composer's split. creditNamesOf reads every other role's.
func creditedIn(k tag.Key, held []string) []string {
	if held = trimAll(held); k != tag.Artist && k != tag.AlbumArtist {
		return identity.SplitCredits(joinValues(held))
	}
	if len(held) > 1 {
		return held
	}
	return identity.SplitPerformerCredit(first(held))
}

// ErrNotCustomTag is the cause of an ApplyCustomTags refusal that no later write-back
// changes: the file's format writes the key as one of its own fields.
var ErrNotCustomTag = errors.New("not a custom tag in this file's format")

// CustomTagsResult is what ApplyCustomTags did to one file.
type CustomTagsResult struct {
	// WriteResult is the file as the rewrite left it (Changed false when there was none),
	// with its warnings. There is at most one rewrite.
	WriteResult
	// Refused holds each key that did not go in, with why: wrapping ErrNotCustomTag when
	// the file's format writes the key as a field of its own, a CodeUnsupported refusal
	// when writing it would change another field, or the tag writer refusing its value.
	// The keys not named here went in.
	Refused map[string]error
}

// ApplyCustomTags writes custom tags (distinct keys, no values clearing one) to the file at
// path in one rewrite, each only where it lands as itself. When the file's format writes a
// key onto another field, as TCMP (the ID3 compilation frame) or an MP4 name folded onto a
// MusicBrainz id would be, or the rewrite would change another field besides, or the tag
// writer refuses a value, each key is judged by a plan prepared and not written, beside
// the keys taken so far, and the keys taken go in together, the others named in Refused
// and left as they were. Values the file would not hold as given are reported as an
// unrepresented warning. An error means nothing was written: the file could not be read
// or written, or the writer refused every key's value.
func (w *Writer) ApplyCustomTags(ctx context.Context, path string, edits []TagEdit) (*CustomTagsResult, error) {
	const op = "meta.Writer.ApplyCustomTags"
	out := &CustomTagsResult{}
	res, refused, err := applyCustomTags(ctx, op, path, edits, true)
	switch {
	case err != nil:
		return nil, err
	case refused == nil:
		out.WriteResult = *res
		return out, nil
	case len(edits) == 1:
		if bad, ok := refused.(*badValue); ok {
			return nil, bad.err
		}
		out.refuse(edits[0].Key, refused)
		return out, nil
	}
	var taken []TagEdit
	var bad error // the writer's refusal of a value, kept while every key meets one
	allBad := true
	for _, e := range edits {
		_, refused, err := applyCustomTags(ctx, op, path, append(slices.Clone(taken), e), false)
		if err != nil {
			return nil, err
		}
		if refused == nil {
			taken = append(taken, e)
			allBad = false
			continue
		}
		if len(taken) > 0 {
			// Refused beside the others: its own verdict says why, unless alone it goes in.
			_, alone, err := applyCustomTags(ctx, op, path, []TagEdit{e}, false)
			if err != nil {
				return nil, err
			}
			if alone != nil {
				refused = alone
			}
		}
		if v, ok := refused.(*badValue); ok {
			refused = v.err
			bad = cmp.Or(bad, v.err)
		} else {
			allBad = false
		}
		out.refuse(e.Key, refused)
	}
	if len(taken) == 0 {
		if allBad {
			return nil, bad
		}
		return out, nil
	}
	res, refused, err = applyCustomTags(ctx, op, path, taken, true)
	if err != nil {
		return nil, err
	}
	if refused != nil {
		// The file changed since the keys were judged, and none went in.
		if v, ok := refused.(*badValue); ok {
			refused = v.err
		}
		for _, e := range taken {
			out.refuse(e.Key, refused)
		}
		return out, nil
	}
	out.WriteResult = *res
	return out, nil
}

func (r *CustomTagsResult) refuse(key string, why error) {
	if r.Refused == nil {
		r.Refused = map[string]error{}
	}
	r.Refused[key] = why
}

// badValue is the tag writer refusing to prepare an edit, a value it cannot hold, as
// against a file it cannot read or write.
type badValue struct{ err error }

func (b *badValue) Error() string { return b.err.Error() }

// applyCustomTags makes one plan of edits, judged by judgeCustomTag for one key and
// judgeCustomTags for several, and writes it when commit is set. A judge's refusal, or the
// writer's refusal of the edit as a *badValue, comes back as refused, apart from err, which
// is the file failing to parse or write.
func applyCustomTags(ctx context.Context, op, path string, edits []TagEdit, commit bool) (res *WriteResult, refused, err error) {
	held := make(map[string][]string, len(edits))
	var parsed, judged bool
	edit := func(doc *waxlabel.Document, ed *waxlabel.Editor) error {
		parsed = true
		for _, e := range edits {
			k := tag.Key(e.Key)
			held[e.Key], _ = doc.Tags().Get(k)
			if len(e.Values) == 0 {
				ed.Clear(k)
			} else {
				ed.Set(k, e.Values...)
			}
		}
		return nil
	}
	check := func(plan *waxlabel.Plan, warnings []model.TagWriteWarning) ([]model.TagWriteWarning, error) {
		judged = true
		if len(edits) == 1 {
			warnings, refused = judgeCustomTag(op, edits[0].Key, edits[0].Values, held[edits[0].Key], plan.Changes(), warnings)
		} else {
			warnings, refused = judgeCustomTags(op, edits, held, plan.Changes(), warnings)
		}
		return warnings, refused
	}
	if commit {
		res, err = writeTags(ctx, op, path, edit, check)
	} else {
		_, _, err = prepareTags(ctx, op, path, edit, check)
	}
	switch {
	case refused != nil:
		return nil, refused, nil
	case err != nil && parsed && !judged:
		return nil, &badValue{err}, nil
	}
	if res != nil {
		res.Named = namedTags(edits)
	}
	return res, nil, err
}

// judgeCustomTag decides a custom tag write from the plan's changes, given the values the
// file held under key before. Another tag key changing means the format put the values
// elsewhere when key itself did not end up holding them, and a side effect of the rewrite
// otherwise; either refuses the write. The lowercase pseudo-keys for pictures, chapters and
// the like are not tag keys, and the warnings already report what they lose.
func judgeCustomTag(op, key string, values, held []string, changes []tag.Change, warnings []model.TagWriteWarning) ([]model.TagWriteWarning, error) {
	landed := held
	var others []string
	for _, c := range changes {
		switch {
		case string(c.Key) == key:
			landed = c.New
		case c.Key.Valid():
			others = append(others, tag.SanitizeLine(string(c.Key)))
		}
	}
	asked := slices.Equal(landed, values)
	if len(others) > 0 {
		if !asked {
			return nil, waxerr.Wrapf(waxerr.CodeUnsupported, op, ErrNotCustomTag,
				"%s is written as %s", key, strings.Join(others, ", "))
		}
		return nil, waxerr.New(waxerr.CodeUnsupported, op,
			"writing "+key+" to this file would also change "+strings.Join(others, ", "))
	}
	if !asked {
		warnings = withLostWarning(warnings, key)
	}
	return warnings, nil
}

// judgeCustomTags is judgeCustomTag for several keys written together. Any other tag key
// changing refuses the combined write without saying which key caused it, since writing
// the keys one at a time tells.
func judgeCustomTags(op string, edits []TagEdit, held map[string][]string, changes []tag.Change, warnings []model.TagWriteWarning) ([]model.TagWriteWarning, error) {
	landed := make(map[string][]string, len(edits))
	for _, e := range edits {
		landed[e.Key] = held[e.Key]
	}
	var others []string
	for _, c := range changes {
		if _, ours := landed[string(c.Key)]; ours {
			landed[string(c.Key)] = c.New
		} else if c.Key.Valid() {
			others = append(others, tag.SanitizeLine(string(c.Key)))
		}
	}
	if len(others) > 0 {
		return nil, waxerr.New(waxerr.CodeUnsupported, op,
			"writing these tags together would also change "+strings.Join(others, ", "))
	}
	for _, e := range edits {
		if !slices.Equal(landed[e.Key], e.Values) {
			warnings = withLostWarning(warnings, e.Key)
		}
	}
	return warnings, nil
}

// withLostWarning adds an unrepresented warning for key unless the plan already reported one.
func withLostWarning(warnings []model.TagWriteWarning, key string) []model.TagWriteWarning {
	if slices.ContainsFunc(warnings, func(wn model.TagWriteWarning) bool { return wn.Unrepresented && wn.Key == key }) {
		return warnings
	}
	return append(warnings, model.TagWriteWarning{
		Code: waxlabel.WarnValueDropped.String(), Key: key, Unrepresented: true,
		Message: model.CapDetail("this file does not hold " + key + " as written"),
	})
}

// tagEditor records a write's edits on a parsed file. An error is of the caller's own making and
// leaves the file as it was.
type tagEditor func(*waxlabel.Document, *waxlabel.Editor) error

// prepareTags parses the file at path, records edit on it, and prepares the
// essence-verified rewrite, letting check (when set) judge the plan and its warnings.
// Nothing is written: the audio is read and verified only when the plan is executed.
func prepareTags(ctx context.Context, op, path string, edit tagEditor,
	check func(*waxlabel.Plan, []model.TagWriteWarning) ([]model.TagWriteWarning, error)) (*waxlabel.Plan, []model.TagWriteWarning, error) {
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		return nil, nil, waxerr.Classifyf(writeCode(err, waxerr.CodeInvalid), op, err, "parsing %s for tag write", path)
	}
	ed := doc.Edit()
	if err := edit(doc, ed); err != nil {
		return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}

	// Verify essence: the rewrite re-hashes the audio it copies and fails the write
	// if it differs, so a tag edit can never mutate audio.
	plan, err := ed.Prepare(waxlabel.WithVerifyEssence())
	if err != nil {
		return nil, nil, waxerr.Classifyf(writeCode(err, waxerr.CodeInvalid), op, err, "preparing tag write for %s", path)
	}
	// Read the report before the no-op gate. WaxLabel documents that a no-op can still
	// carry a warning the consumer needs to see: an edit whose only effect was a value
	// the format could not store leaves the bytes unchanged, yet is not what was asked
	// for. Gating on IsNoOp first would report that worst case as the cleanest one.
	warnings := writeWarnings(plan.Report().Warnings)
	if check != nil {
		if warnings, err = check(plan, warnings); err != nil {
			return nil, nil, err
		}
	}
	return plan, warnings, nil
}

// writeTags is the write both Apply and ApplyCustomTags make: prepareTags, then the commit
// unless the plan is a no-op.
func writeTags(ctx context.Context, op, path string, edit tagEditor,
	check func(*waxlabel.Plan, []model.TagWriteWarning) ([]model.TagWriteWarning, error)) (*WriteResult, error) {
	plan, warnings, err := prepareTags(ctx, op, path, edit, check)
	if err != nil {
		return nil, err
	}
	if plan.IsNoOp() {
		return &WriteResult{Changed: false, Warnings: warnings}, nil
	}

	// A committed-with-error write is a landed write. WaxLabel documents that
	// quadrant as a warning: the plan is spent and a retry is refused, so reporting
	// failure would leave every caller skipping the file-state update for a file
	// whose bytes did change (and the enrichment pass abandoning a book whose
	// primary part was in fact written). commitPlan carries that contract.
	return commitPlan(ctx, plan, op, path, "tags", warnings)
}

// PictureEdit is a change to a file's embedded front cover. Clear removes the front
// cover; otherwise Data (raw image bytes) is embedded as the front cover, replacing any
// existing one. Either way only the front cover is touched. Other embedded pictures such
// as a back cover or booklet scan are left intact, matching the catalog's "art" field,
// which models the front cover alone.
type PictureEdit struct {
	Clear bool
	Data  []byte
}

// ApplyPicture embeds (or clears) the front-cover picture on the file at path,
// preserving the audio essence exactly as Apply does (WithVerifyEssence re-hashes the
// copied audio and refuses to commit if it changed). A format that cannot store a
// picture, or a read-only format, is refused with CodeUnsupported so the caller records
// a write-back failure rather than silently dropping the cover. A no-op reports
// Changed=false without rewriting: this covers clearing a file that has no pictures and
// re-embedding the bytes it already carries.
func (w *Writer) ApplyPicture(ctx context.Context, path string, edit PictureEdit) (*WriteResult, error) {
	const op = "meta.Writer.ApplyPicture"

	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		return nil, waxerr.Classifyf(writeCode(err, waxerr.CodeInvalid), op, err, "parsing %s for picture write", path)
	}
	// The gate is a capability check, not a byte check: a read-only file (WaxLabel
	// v1.4 reports ReadOnly per file, so this covers a fragmented MP4) or a format
	// with no picture slot cannot carry the cover, so refuse rather than write a
	// no-op the caller would read as a clean sync.
	caps := doc.Capabilities()
	if caps.ReadOnly || caps.Pictures.Write == waxlabel.AccessNone {
		return nil, waxerr.New(waxerr.CodeUnsupported, op, "this file cannot store an embedded cover")
	}

	ed := doc.Edit()
	opts := []waxlabel.WriteOption{waxlabel.WithVerifyEssence()}
	// Only front covers are touched, never ClearPictures, which would drop a back cover or
	// booklet scan the "art" field does not model. A set takes the first front cover's
	// place and drops the rest, so a player that shows the first picture still shows the
	// front and repeated edits cannot pile covers up.
	front := func(p waxlabel.Picture) bool { return p.Type == waxlabel.PicFrontCover }
	cover := waxlabel.Picture{Type: waxlabel.PicFrontCover, Data: edit.Data}
	// The pictures the file holds once the write is in, in the order a read meets them.
	var left []waxlabel.Picture
	placed := false
	for _, p := range doc.Pictures() {
		switch {
		case !front(p):
			left = append(left, p)
		case !edit.Clear && !placed:
			left, placed = append(left, cover), true
		}
	}
	if edit.Clear {
		ed.RemovePictures(front)
	} else {
		if !placed {
			left = append(left, cover)
		}
		ed.ReplacePictures(front, cover)
		if !waxlabel.IsRecognizedImage(edit.Data) {
			// The sniffer has known HEIF, AVIF and JPEG XL since 1.7, so this now covers
			// a cover the store probed and accepted in a format it still does not read.
			// Allow it explicitly so the embed is not rejected at Prepare.
			opts = append(opts, waxlabel.WithUnrecognizedPictures())
		}
	}

	plan, err := ed.Prepare(opts...)
	if err != nil {
		return nil, waxerr.Classifyf(writeCode(err, waxerr.CodeInvalid), op, err, "preparing picture write for %s", path)
	}
	warnings := writeWarnings(plan.Report().Warnings)
	legacy := legacyPictures(doc)
	after := coverFromPictures(left)
	if after == nil {
		after = coverFromPictures(legacy)
	}
	if edit.Clear && slices.ContainsFunc(legacy, front) {
		warnings = append(warnings, model.TagWriteWarning{Code: LegacyCoverWarningCode, Unrepresented: true,
			Message: "a legacy tag container in the file holds a front cover, which the write keeps"})
	}
	if plan.IsNoOp() {
		return &WriteResult{Changed: false, Warnings: warnings, Cover: after}, nil
	}
	res, err := commitPlan(ctx, plan, op, path, "cover", warnings)
	if err != nil {
		return nil, err
	}
	res.Cover = after
	return res, nil
}

// MergeKeylessDiagnostics folds diagnostics that share a code and name no tag key into
// one row per code, joining their details and keeping the worst severity. The
// file_diagnostic key is (file, origin, code, tag_key), so two keyless losses on one
// file would otherwise collapse to whichever was written last. Keyed rows and the
// order of first appearance are left alone.
func MergeKeylessDiagnostics(ds []model.FileDiagnostic) []model.FileDiagnostic {
	out := make([]model.FileDiagnostic, 0, len(ds))
	at := map[model.DiagnosticCode]int{}
	for _, d := range ds {
		if d.TagKey != "" {
			out = append(out, d)
			continue
		}
		i, seen := at[d.Code]
		if !seen {
			at[d.Code] = len(out)
			out = append(out, d)
			continue
		}
		switch {
		case d.Detail == "":
		case out[i].Detail == "":
			out[i].Detail = d.Detail
		default:
			out[i].Detail = model.CapDetail(out[i].Detail + "; " + d.Detail)
		}
		if severityRank(d.Severity) > severityRank(out[i].Severity) {
			out[i].Severity = d.Severity
		}
	}
	return out
}
