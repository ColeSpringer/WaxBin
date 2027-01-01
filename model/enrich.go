package model

import (
	"strings"

	"github.com/colespringer/waxbin/query"
)

// Enrichment types cross the port between the enrich package (which talks to
// MusicBrainz / Cover Art Archive) and store/sqlite (which persists results). The
// enrich pass reads targets, resolves them against a provider, then hands back a
// typed result the store applies atomically, respecting locks and provenance.

// Enrichment entity-type discriminators for EnrichTarget and entity_enrichment.
const (
	EnrichArtistType       = "artist"
	EnrichReleaseGroupType = "release_group"
	EnrichAlbumType        = "album"
	EnrichBookType         = "book"
)

// Marker labels the store writes into entity_enrichment.provider where a provider's
// name would go: EnrichProviderNone for a lookup no provider answered, and
// EnrichProviderMBEdition for an album release the edition tier decided rather than a
// printed identifier. The curation rows of that id and of what it brought the album name it too.
const (
	EnrichProviderNone      = "none"
	EnrichProviderMBEdition = "musicbrainz:edition"
)

// Artist relation kinds stored in artist_relation.
const (
	RelationMemberOf = "member_of"
	RelationAKA      = "aka"
	RelationSimilar  = "similar"
)

// EnrichSweep names which targets a queue walk selects, so one pass can walk the
// entities nothing has asked about yet and, separately, the ones a past lookup found
// nothing for and whose marker has since expired.
type EnrichSweep int

const (
	// SweepFresh selects targets carrying no marker at all. It is the zero value, so a
	// caller that names no sweep keeps the meaning the queue methods always had.
	SweepFresh EnrichSweep = iota
	// SweepRetry selects targets whose marker records a no-match stamped at or before
	// the cutoff. A matched marker is never selected: the provider answered, and a
	// provider registered later is reached with a phase-scoped force. An art backfill
	// records the front and the auxiliary roles under a marker each, so a half nothing
	// answered is a miss this sweep re-asks beside a matched one; a half no provider
	// serves is never asked and never marked, so a provider serving fronts alone leaves
	// nothing behind for this sweep.
	SweepRetry
	// SweepDue is the union of the fresh, owed and retry sweeps, which is what one run
	// walks: the count reports it, and an art backfill's queue reports each half due under
	// it, so an entity whose halves fall due on different sweeps is walked once, on the
	// first sweep to reach it.
	SweepDue
	// SweepAll selects every target, marker or none. It is the forced run, a scoped
	// run, which implies force, and the phases a phase-scoped force names.
	SweepAll
	// SweepDeferred selects targets whose marker records a lookup as owed: a provider
	// failed on it, or one it needed was out of the pass, so nothing was settled. A run
	// walks them after every phase's fresh sweep and asks them the way a fresh target is
	// asked, so a target a provider keeps failing on can never hold up the ones nothing
	// has asked about yet. Only markers owed since before DeferredBefore are selected
	// (every one when it is zero), so a lookup the run itself deferred waits for the next
	// pass.
	SweepDeferred
)

// EnrichPhase names one phase of the enrichment pass, in the run's own order. The keys
// are the vocabulary a phase-scoped force takes, over the proxy and at the CLI, and the
// heartbeat labels a phase by its key too.
type EnrichPhase string

const (
	EnrichPhaseArtist       EnrichPhase = "artist"
	EnrichPhaseReleaseGroup EnrichPhase = "release-group"
	EnrichPhaseAlbumRelease EnrichPhase = "album-release"
	EnrichPhaseAlbumFacts   EnrichPhase = "album-facts"
	EnrichPhaseGroupArt     EnrichPhase = "group-art"
	EnrichPhaseArtistArt    EnrichPhase = "artist-art"
	EnrichPhaseAlbumArt     EnrichPhase = "album-art"
	EnrichPhaseBook         EnrichPhase = "book"
	EnrichPhaseLyrics       EnrichPhase = "lyrics"
	EnrichPhaseTrackFields  EnrichPhase = "track-fields"
	EnrichPhaseBookFields   EnrichPhase = "book-fields"
	EnrichPhaseAlbumFields  EnrichPhase = "album-fields"
)

// EnrichPhases returns every phase in run order, for validation and help text.
func EnrichPhases() []EnrichPhase {
	return []EnrichPhase{
		EnrichPhaseArtist,
		EnrichPhaseReleaseGroup,
		EnrichPhaseAlbumRelease,
		EnrichPhaseAlbumFacts,
		EnrichPhaseGroupArt,
		EnrichPhaseArtistArt,
		EnrichPhaseAlbumArt,
		EnrichPhaseBook,
		EnrichPhaseLyrics,
		EnrichPhaseTrackFields,
		EnrichPhaseBookFields,
		EnrichPhaseAlbumFields,
	}
}

// Valid reports whether p names a phase. It is a switch rather than a scan of
// EnrichPhases, which hands out a fresh slice per call so a caller cannot edit the
// vocabulary.
func (p EnrichPhase) Valid() bool {
	switch p {
	case EnrichPhaseArtist, EnrichPhaseReleaseGroup, EnrichPhaseAlbumRelease,
		EnrichPhaseAlbumFacts, EnrichPhaseGroupArt, EnrichPhaseArtistArt, EnrichPhaseAlbumArt,
		EnrichPhaseBook, EnrichPhaseLyrics, EnrichPhaseTrackFields,
		EnrichPhaseBookFields, EnrichPhaseAlbumFields:
		return true
	}
	return false
}

// EnrichPhasesOf converts wire or flag keys to phases, unvalidated: the engine refuses
// an unknown one, and both the CLI and the proxy handler take that answer.
func EnrichPhasesOf(keys []string) []EnrichPhase {
	if len(keys) == 0 {
		return nil
	}
	out := make([]EnrichPhase, len(keys))
	for i, k := range keys {
		out[i] = EnrichPhase(k)
	}
	return out
}

// Label renders the phase for a message, the key with its hyphens as spaces.
func (p EnrichPhase) Label() string { return strings.ReplaceAll(string(p), "-", " ") }

// EnrichQueueOptions selects what one queue walk (or the count that mirrors it) should
// return. MissCutoff is a unix-ns instant: a no-match marker stamped at or before it has
// expired and is walked again. Zero means no miss ever expires, so SweepRetry selects
// nothing and SweepDue is the fresh and owed targets alone. DeferredBefore is the instant
// SweepDeferred and SweepDue measure an owed lookup against, which the store hands the
// run at its start; zero draws no line, so every owed lookup counts. Exclude names the
// items the walk leaves out, and with them the entities only such items hold; nil
// leaves nothing out.
type EnrichQueueOptions struct {
	Sweep          EnrichSweep
	MissCutoff     int64
	DeferredBefore int64
	Exclude        *query.Query
}

// EnrichScope narrows one enrichment pass to explicit targets, per phase. The id
// slices are internal store rowids (the same currency the port queries iterate),
// resolved from a public pid by the store's EnrichScopeForItem and
// EnrichScopeForEntity. A nil scope is the full pass; a phase whose id list is
// empty is skipped entirely. A scoped run implies force: the caller pointed at
// these targets deliberately, so a previously-missed lookup is retried instead
// of being skipped by its marker.
type EnrichScope struct {
	ArtistIDs       []int64
	ReleaseGroupIDs []int64
	AlbumIDs        []int64
	BookItemIDs     []int64
	LyricsItemIDs   []int64
	// FieldsItemIDs are the items the fields walks should ask about. Tracks and books
	// share the item id space, so one list covers both walks.
	FieldsItemIDs []int64
}

// EnrichTarget is one entity the enrichment pass should look up. Type selects the
// provider query; MBID (when already known) is the fast path; Name/ArtistName/Year
// disambiguate a text search when there is no MBID. IDs are internal store rowids
// (the enrich Store port is implemented only by store/sqlite, so it exchanges
// rowids like the analyze port does).
type EnrichTarget struct {
	// Type is the entity type or the pass marker this target belongs to: artist,
	// release_group, album, or book for the identity phases, and lyrics, group_art,
	// artist_art, album_art, release_facts, fields, or fields_album for the passes that borrow the
	// marker table for their own granularity.
	Type       string
	ID         int64
	PID        PID
	Name       string // artist name / release-group title / book/track title
	MBID       string // existing MBID, when known
	ArtistName string // release-group primary artist / book author / track artist, for disambiguation
	Album      string // album title, for a per-track lyrics lookup
	// FilePID, FilePath and DurationSec back the optional AcoustID fallback: a
	// representative audio file for a release group with no MBID, fingerprinted to resolve
	// one. They are populated only when the store is asked to include the representative
	// file. DurationSec also disambiguates a per-track lyrics lookup.
	FilePID     PID
	FilePath    string
	DurationSec int

	// The fields walks carry whichever identifiers the item already holds, so a
	// provider keyed on one can use it instead of a text match. ISRC is a recording's,
	// ASIN and ISBN a book's; each is empty when the catalog has none.
	ISRC string
	ASIN string
	ISBN string

	// The album release match keys on these. Barcode and CatalogNumber are the
	// identifiers it searches by, verbatim as a scan stored them, so a consumer
	// normalizes before comparing. Media and Country describe the edition without
	// naming it and feed the weaker third tier, also verbatim and in the tags' own
	// vocabulary ("2xCD", "US & Europe"), so that tier does its own folding.
	// ReleaseGroupMBID is the group the answer must belong to, and is separate from
	// MBID because MBID names the target's own id. The release-match queue leaves that
	// empty by construction, since an album carrying one is not queued there; the art
	// queue fills both, the release id included, because a provider needs it to know
	// whose pressing it is being asked about.
	Barcode          string
	CatalogNumber    string
	Media            string
	Country          string
	ReleaseGroupMBID string
	// HasArt reports whether the target already holds a front image. The release-group
	// identity queue sets it, and that pass refreshes a front only when this is true: a
	// vacant front belongs to the group-art backfill.
	HasArt bool
	// FrontDue and AuxDue say which halves of its lookup an art backfill asks about, and
	// the three art backfill queues set them: the front when the entity holds none and the
	// front's own marker leaves it due anywhere in the run (SweepDue), the auxiliary roles
	// when one of them is empty and their marker does. A half due on a later sweep than
	// the one that reached the entity is asked now, so the run walks the entity once. What
	// counts as a held front differs by rung: an album consumes the art fallback chain, so
	// a member track's embedded cover answers its front and a library whose rips carry
	// embedded art spends no rate-limited requests on covers the store would refuse to
	// fill anyway, while an artist or a release group holds its own row. See ArtHalf.
	FrontDue, AuxDue bool
	// FrontOwed and AuxOwed say a due half is a lookup an earlier pass left owed, getting
	// its one more ask, so the walk settles it rather than owing it again. FrontExpired
	// and AuxExpired say a due half is a miss whose window has expired, so the walk asks
	// with provider caches bypassed. A forced walk sets none of them.
	FrontOwed, AuxOwed       bool
	FrontExpired, AuxExpired bool
	// NeedsGenres reports whether a release group has a member track the genre fill
	// would reach: one with no genre and no genre lock. The release-group queue sets it,
	// and only such a group is owed its genre rider when a genre provider fails.
	NeedsGenres bool
	// ArtLocked reports whether the entity's whole "art" lock stands, the one that gates
	// the front cover and every auxiliary role alike. The release-group identity queue
	// sets it: the store refuses the write, so fetching first would spend a rate-limited
	// request on every locked cover, every forced run. A per-role lock is not a reason to
	// skip the fetch, so it is checked at apply instead. The art backfill queues carry the
	// whole-entity lock in their predicates rather than here, since a locked entity has
	// nothing for them to do.
	ArtLocked bool
	// GroupFrontHash is the content hash of the release group's enrichment front, set by
	// the album-art queue (the parent group's) and the release-group queue (the group's
	// own), and empty when that front is absent or was chosen by hand, so a provider can
	// be offered the reuse of bytes it recognizes, or ask about them conditionally.
	// ReleaseGroupMBID rides beside it for the album ask.
	GroupFrontHash string
}

// ArtistEnrichment is the resolved data for one artist, applied in a single
// transaction. Matched=false records a completed no-result lookup so the artist is
// not retried on the next run. The artist identity has no rider: an artist's art belongs
// to the artist-art backfill (ArtistArtBackfill).
type ArtistEnrichment struct {
	ArtistID int64
	PID      PID
	Matched  bool
	MBID     string
	// ByName is a match a search by the artist's name found, rather than a lookup of the
	// id it holds. Its names and relations land only with its id.
	ByName   bool
	SortName string // MusicBrainz sort-name, stored as a primary alias
	Aliases  []string
	// Relations link this artist to OTHER artists, identified by their MBID. The
	// store resolves each target MBID to an existing catalog artist and skips the
	// ones not present (no stub artists are created).
	Relations []ArtistRelationInput
}

// ArtistRelationInput is one directed artist relation to persist. Inbound reverses
// the edge: normally the enriched artist is the source and TargetMBID the
// destination, but when Inbound is set the target is the source (so a "member of
// band" relation is always stored member -> band regardless of which end was
// enriched, since MusicBrainz reports it from both directions).
type ArtistRelationInput struct {
	TargetMBID string
	Kind       string // RelationMemberOf | RelationAKA | RelationSimilar
	Inbound    bool
}

// ReleaseGroupEnrichment is the resolved data for one release group. Genres are
// added to member items that carry no genre yet (never overwriting a tagged or
// locked genre); Art is the release-group front cover from the Cover Art Archive.
type ReleaseGroupEnrichment struct {
	ReleaseGroupID int64
	PID            PID
	Matched        bool
	MBID           string
	Type           string // album|ep|single|compilation
	OriginalDate   string // when it first came out, a year, a month or a day
	Genres         []string
	// GenreProvider is the provider that supplied the display-primary genre, recorded
	// as field_provenance.provider for the genre field. Empty when no genre was found
	// (or the provider is untracked); "musicbrainz" when the genre came from the
	// identity spine's own release-group genres.
	GenreProvider string
	// Art keeps meaning the front cover. AuxArt carries the role-tagged images
	// excluding front, applied fill-when-empty per role at this entity's own rung and
	// skipped entirely under the entity's art lock.
	Art    *ArtImage
	AuxArt map[ArtRole]*ArtImage
	// Incomplete says a provider asked for the group's genres failed with no genre found,
	// and Unasked that a provider serving them was out of the pass. On a group nothing
	// resolved they say the same of the AcoustID fallback. Either way everything
	// MusicBrainz resolved is applied and the lookup is recorded as owed, so a later pass
	// re-walks the group off the MusicBrainz cache and asks the provider again. That ask
	// settles it even when it fails; a pass that still cannot ask the provider leaves it
	// owed.
	Incomplete bool
	Unasked    bool
}

// ReleaseGroupArtBackfill is the art one group-art backfill pass gathered, the
// release-group twin of ArtistArtBackfill. It is separate from ReleaseGroupEnrichment
// because the two passes ask different questions: that one resolves identity and only
// refreshes a front the group already holds, while this one asks about the group's empty
// slots. Art is nil when the walk did not ask about the front or nothing offered one. Its
// two halves settle apart as ArtHalf says.
type ReleaseGroupArtBackfill struct {
	ReleaseGroupID int64
	PID            PID
	Art            *ArtImage
	AuxArt         map[ArtRole]*ArtImage
	Front, Aux     ArtHalf
}

// ArtHalf is one half of an art backfill's lookup: whether the walk asked about it, and
// how that ask fell short.
//
// Every art backfill has two halves, the front and the auxiliary roles, and each settles
// under its own marker only when the walk asked it. So a front no provider had stays a
// miss the retry window returns to even when an auxiliary role landed, and an entity whose
// front an earlier pass filled is still asked about its auxiliary roles once a provider
// serving them joins. A half matched when an image for it came back. The fill runs on the
// images the caller brought rather than on which halves it asked, so an auxiliary role a
// front provider offered on the way past lands with the front. Provider names whose
// answer settled the half, the supplier of its image, and the half's marker carries it;
// the store substitutes its own label when there is none, since the column is NOT NULL.
//
// Incomplete says a provider the walk called for this half failed with a slot of it still
// open. The store applies what was gathered and records the half as owed rather than
// answered, so a later pass asks again after its new targets. That ask settles it as it
// stands even if it fails again, so a target a provider keeps failing on costs one more
// request, not one per pass.
//
// Unasked says a provider serving an open slot of this half was out of the pass: it had
// failed too many times in a row to be consulted again. What was gathered is applied and
// the half records a miss whatever else answered, so it falls due at the retry window
// rather than resting behind a durable match. Only the engine's breaker sets it.
type ArtHalf struct {
	Asked      bool
	Incomplete bool
	Unasked    bool
	Provider   string
}

// EnrichCountOptions selects what a heartbeat denominator counts: exactly the phases the
// run built, so the denominator cannot drift from the walk. A phase the list leaves out
// contributes nothing, which is what a phase its providers gate off, or one a scoped run
// skips, needs.
type EnrichCountOptions struct {
	// Phases are the keys of the run's built phase list, scoped as the run scoped it.
	Phases []EnrichPhase
	// AlbumArt, GroupArt and ArtistArt count albums, release groups and artists needing an
	// art backfill, per askable slot, when their phase is in Phases. The zero value counts
	// none, mirroring a run whose providers gate the phase off entirely.
	AlbumArt  ArtSlots
	GroupArt  ArtSlots
	ArtistArt ArtSlots
	// Forced names the phases a phase-scoped force walks under SweepAll, so their count
	// takes every target while the rest are counted under the run's own sweep.
	Forced []EnrichPhase
}

// ArtistArtBackfill is the art one artist-art backfill pass gathered, the artist twin of
// ReleaseGroupArtBackfill. It is separate from ArtistEnrichment because that one resolves
// identity and asks about no art at all, which leaves this backfill the one asker for an
// artist's front and auxiliary roles alike. Art is nil when the walk did not ask about the
// front or nothing offered one. Its two halves settle apart as ArtHalf says.
type ArtistArtBackfill struct {
	ArtistID   int64
	PID        PID
	Art        *ArtImage
	AuxArt     map[ArtRole]*ArtImage
	Front, Aux ArtHalf
}

// LyricsEnrichment is the resolved lyrics for one recording (track). Lyrics are
// filled only when the item has none, so a sidecar/embedded copy is never overwritten, or in
// place of a provider's matched before the track was trimmed.
// Matched=false records a completed no-match so the track is not re-queried each run.
type LyricsEnrichment struct {
	ItemID   int64
	PID      PID
	Matched  bool
	Lyrics   *Lyrics
	Provider string // the provider that supplied the lyrics ("lrclib", ...)
	// DurationSec is the length the lookup asked by (EnrichTarget.DurationSec). An answer to
	// another than the track has by now is let go, and the track stays due.
	DurationSec int
	// Incomplete and Unasked settle the marker as they settle a half (ArtHalf).
	Incomplete bool
	Unasked    bool
}

// AlbumReleaseMatch is the release one album was matched to, applied fill-when-empty
// like every other entity MBID. Matched=false records a completed no-match so the
// album is not re-searched every run. Reason names the evidence that decided it
// ("barcode", "catalog number", "medium and country", ...), for the change log and for
// a human reading a log line; nothing branches on it.
//
// Provider is the enrichment marker's provider string, and it carries meaning: the
// weaker edition tier records its own value so an edition match stays findable,
// reviewable, and undoable afterwards. It carries no art: the album-art backfill keys
// on the stored identifiers, so the pressing's own cover is fetched there instead of
// riding the moment an id lands.
type AlbumReleaseMatch struct {
	AlbumID  int64
	PID      PID
	Matched  bool
	MBID     string
	Reason   string
	Provider string
	// Incomplete says no tier reached a verdict for a transient reason, such as an
	// edition browse that came back short. Nothing is filled and the lookup is recorded
	// as owed, replacing a standing marker, so the album is asked again on a later pass
	// rather than waiting out the window.
	Incomplete bool
}

// AlbumFacts is what the release an album is identified as says of its edition. MBID is the id the
// lookup asked by: an album that holds another by the time it is applied takes nothing. Each value
// fills the album's only where it has none and no lock holds it, credited to MusicBrainz, or to
// EnrichProviderMBEdition where that tier guessed the id. Labels and CatalogNumbers are every one
// the release lists, and Media is the format all of its discs have, "" where they differ.
// Matched=false records a completed lookup that found no such release.
type AlbumFacts struct {
	AlbumID int64
	PID     PID
	MBID    string
	Matched bool

	Labels, CatalogNumbers  []string
	Barcode, Country, Media string
}

// ReleaseFacts is what the release MBID names says of its edition, from a host that has it in hand
// (Library.ApplyAlbumFacts). Labels and CatalogNumbers are every one it lists, and Media the format
// all of its discs have, "" where they differ. Whole says these are all the release has to say, so
// enrichment need not ask for it again.
type ReleaseFacts struct {
	MBID                    string
	Labels, CatalogNumbers  []string
	Barcode, Country, Media string
	Whole                   bool
}

// ReleaseGroupFacts is what the release group MBID names says of itself: the day, month or year
// it first came out (Library.ApplyReleaseGroupFacts).
type ReleaseGroupFacts struct {
	MBID         string
	OriginalDate string
}

// FactsReport names the fields that took a value of the facts given, and those whose value is
// malformed and was left out. A field in neither had nothing to take or a value of its own.
type FactsReport struct {
	Filled, Malformed []string
}

// ArtistIDReport is what came of a MusicBrainz id given to an artist as a match
// (Library.ApplyArtistID). MBID is the id the artist holds now, and Landed says it is a new one. Kept
// says what had another id, or none, stay in place of the one given.
type ArtistIDReport struct {
	MBID   string
	Landed bool
	Kept   ArtistIDKept
}

// ArtistIDKept is why an artist did not take an id they were given.
type ArtistIDKept string

const (
	ArtistIDLocked  ArtistIDKept = "locked" // somebody locked the field
	ArtistIDEdited  ArtistIDKept = "edited" // an edit gave the artist the one they have
	ArtistIDInFiles ArtistIDKept = "files"  // their files state the one they have
	ArtistIDGiven   ArtistIDKept = "given"  // the same edit gave them another first
)

// KeptArtistID is an artist who did not take the id an edit gave them by name
// (ItemFieldEdit.ArtistIDs): the name and the id as given, the id the artist has in the catalog, "" for
// none, and why it stayed. With a write-back the edited item's own files list the one given all the same,
// unless an edit or a lock settled the artist's: two artists of one name are one in the catalog.
type KeptArtistID struct {
	Name      string
	ArtistPID PID
	Given     string
	MBID      string
	Kept      ArtistIDKept
}

// AlbumArtBackfill is the art one album-art backfill pass gathered, the album twin of
// ArtistArtBackfill. It is keyed on the album's printed identifiers rather than on a
// name, because the releases of one group share a title and the wrong edition's picture
// is the failure this rung exists to avoid.
//
// It carries a front for the reason the artist backfill does: the album rung has no
// other producer, so an album whose members carry no embedded cover has nothing at all
// there, and the group's cover standing in for every edition is what a per-release ask
// replaces. Art is nil when the walk did not ask about the front or nothing offered one.
// Its two halves settle apart as ArtHalf says, the front matched by an image or by a
// group copy that landed.
type AlbumArtBackfill struct {
	AlbumID int64
	PID     PID
	Art     *ArtImage
	AuxArt  map[ArtRole]*ArtImage
	// FrontFromGroup says the group's enrichment front, the row whose source hash is
	// GroupFrontHash, is this pressing's own per the provider that fetched it, so the
	// store attaches that picture at the album rung from the row it already holds. Art is
	// nil then. A copy that finds no such row (the group's front moved between the queue
	// page and the write) leaves the front half unmatched, since the album is still vacant
	// and a durable match would never ask again.
	FrontFromGroup bool
	GroupFrontHash string
	Front, Aux     ArtHalf
}

// ArtSlots names which art vacancies a backfill walk may ask about at its rung. Front
// needs a provider serving CapCover there (CapArtistFront at the artist rung), which the
// built-in Cover Art Archive does at the release-group and release rungs, so a stock
// install asks it; Aux needs one serving CapAuxArt (CapArtistAuxArt), which no built-in
// does. A slot no provider in the pass can fill is left out of the vacancy test, so a
// stock install never marks a target for a vacancy nothing could have answered. Both
// false means the phase does not run at all.
type ArtSlots struct {
	Front bool
	Aux   bool
}

// Any reports whether either slot is askable, which is the phase's own gate.
func (s ArtSlots) Any() bool { return s.Front || s.Aux }

// BookEnrichment is the resolved data for one audiobook: external identifiers and
// the publisher, filled only when the corresponding field is currently empty so a
// tagged value is never overwritten. MBID is the release id the lookup asked by: a book that
// holds another by the time it is applied takes nothing.
type BookEnrichment struct {
	BookItemID int64
	PID        PID
	Matched    bool
	MBID       string
	ASIN       string
	ISBN       string
	Publisher  string
}

// BookReleaseFields are the fields of a book its release id fills (BookEnrichment). They go with
// the id once the book is given another.
func BookReleaseFields() []string { return []string{"asin", "isbn", "publisher"} }

// ItemFieldsEnrichment is the scalar fields a provider supplied for one item, track or
// book. Fields carries the metadata vocabulary keyed the way an edit does; the store
// keeps only the keys in the kind's EnrichFillFields set that are currently empty and
// unlocked, so a provider returns everything it found and the store decides what lands.
// Matched=false records a completed lookup nothing answered, so the item is not re-asked
// every run.
type ItemFieldsEnrichment struct {
	ItemID  int64
	PID     PID
	Matched bool
	// Provider names the marker's provider: who answered at all. Providers names the
	// provider per field, since two of them commonly split a set (one knows the bpm,
	// another the isrc) and the provenance row is where a consumer attributes a value.
	// A field absent from Providers falls back to Provider.
	Provider  string
	Providers map[string]string
	Fields    map[string]string
	// Incomplete and Unasked settle the marker as they settle a half (ArtHalf).
	Incomplete bool
	Unasked    bool
}

// AlbumFieldsEnrichment is the scalar fields a provider supplied for one album, the
// entity rung of the same walk. Only AlbumFillFields keys are applied: label lands on
// the album row itself, year on each member that has none, and the album's year follows
// its members.
type AlbumFieldsEnrichment struct {
	AlbumID int64
	PID     PID
	Matched bool
	// Provider and Providers split the same way ItemFieldsEnrichment's do: the marker's
	// provider, and the provider behind each field for its curation row.
	Provider  string
	Providers map[string]string
	Fields    map[string]string
	// Incomplete and Unasked settle the marker as they settle a half (ArtHalf).
	Incomplete bool
	Unasked    bool
}

// EnrichFillFields is the set of scalar fields an item-rung enrichment walk may fill for
// a kind, and the port's answer to which keys in a Candidate.Fields map are applied.
//
// The rule is the kind's editable scalar fields minus everything a provider's guess has
// no business deciding: the identity keys (a per-member write forks the entity off its
// album or its author), the title, genre (CapGenres owns that), the recording MBID
// (identity), the positions and flags a file's own tags settle (track_no, disc_no,
// compilation, explicit), the medium, which is the album's release's to say, the derived sort fields (an edit of the display field regenerates them,
// so filling one would be undone and could restore a locked value), and comment, which
// is the listener's own note rather than a fact about the recording. A track's year is
// out too: it is its release's, which the album rung fills (AlbumFillFields), where a
// recording's would be its first release and would then vote in its album's year. The date
// is given under year, whose value can be a whole one.
//
// A kind with no fields walk returns nil.
func EnrichFillFields(kind Kind) map[string]bool {
	switch kind {
	case KindTrack:
		return map[string]bool{"bpm": true, "isrc": true, "composer": true}
	case KindBook:
		return map[string]bool{
			"publisher": true, "year": true, "description": true, "narrator": true,
			"subtitle": true, "edition": true, "asin": true, "isbn": true,
		}
	}
	return nil
}

// AlbumFillFields is the entity-rung twin of EnrichFillFields: the album fields a
// provider may fill. The release identifiers (barcode, catalog number, media, country)
// are refused on purpose, since they are the evidence the MusicBrainz release matcher
// searches by and a provider's guess must not drive it.
func AlbumFillFields() map[string]bool {
	return map[string]bool{"label": true, "year": true}
}

// EnrichmentCoverage reports how far enrichment has got, for doctor and audit.
//
// Artists, ReleaseGroups and Books are how many of their totals a lookup settled or left owed
// its rider, and Matched how many of the three found a match. The totals are what a pass
// under the exclusion rule walks: the artists a live item is by, the release groups one
// holds, and the live books that carry a MusicBrainz release id, the only ones a pass can
// look up. So an entity left with nothing, held by trashed or excluded items alone, or a book
// whose id was cleared counts in neither, whatever an earlier pass recorded of it.
//
// The lyrics counts are held-lyrics coverage over every present track, whatever
// supplied the lyrics (a tag, a sidecar, an edit, a provider), not marker coverage.
// TracksLyricsAsked counts the tracks with no lyrics whose lookup answered that there are
// none (an instrumental answers that way too). The rest of Tracks were never asked, as one whose
// lyrics are locked empty is not, are still owed an answer, or found lyrics since removed. Under an exclusion rule the three
// leave out the present tracks it names, and TracksExcluded counts those.
type EnrichmentCoverage struct {
	Artists, ArtistsTotal             int
	ReleaseGroups, ReleaseGroupsTotal int
	Books, BooksTotal                 int
	Matched                           int

	Tracks            int
	TracksWithLyrics  int
	TracksLyricsAsked int
	TracksExcluded    int
}
