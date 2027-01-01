package model

import (
	"strings"

	"github.com/colespringer/waxbin/waxerr"
)

// ProvenanceSource records where a value came from. It is shared by two surfaces
// with different value sets. On a scalar field (field_provenance, entity_curation)
// the absence of a row means the value is plain tag-sourced and unlocked, so a row
// is written only for the non-default cases; ValidForField is that surface's gate.
// On an artifact (an art_map cover, a lyrics row) every row carries a source,
// including the ordinary tag one, because the artifact exists whether or not it was
// curated and a consumer wants to mark where the picture came from.
//
// The neighbouring SourceType constants in enums.go (SourceRSS, SourceYouTube,
// SourceManual, SourceLocal) are a different type, describing how an item was acquired
// rather than where a value came from.
type ProvenanceSource string

const (
	// Scalar fields and artifacts both.
	SourceTag        ProvenanceSource = "tag"        // read from the file's own tags (an APIC frame, an embedded USLT)
	SourceUser       ProvenanceSource = "user"       // set through the curation surface
	SourceEnrichment ProvenanceSource = "enrichment" // supplied by a metadata provider, named in Provider
	// Scalar fields only.
	SourceOrganize  ProvenanceSource = "organize"  // written by an organize tag write-back
	SourceNormalize ProvenanceSource = "normalize" // rewritten by a normalization pass (a canonical spelling, a cleaned title)
	// Artifacts only.
	SourceSidecar ProvenanceSource = "sidecar" // read from a companion file beside the audio (cover.jpg, .lrc)
	SourceFeed    ProvenanceSource = "feed"    // supplied by a podcast feed or its episode metadata
	// SourceGenerated is a picture WaxBin composed from what the catalog already holds,
	// a playlist mosaic being the case that asked for it. Nothing here produces one; the
	// value is for a client composing one through SetEntityArt, which used to store it as
	// a cover a hand chose. Not named derived: ArtProvenance.Derived already means an
	// album answered from a member track's cover, a fact about the resolution chain.
	SourceGenerated ProvenanceSource = "generated"
)

// Valid reports whether s is a known provenance source, across every surface. It is
// the vocabulary half of Attribution.Valid, which adds the provider pairing; a storage
// surface narrows it further through one of the ValidFor* gates.
func (s ProvenanceSource) Valid() bool {
	switch s {
	case SourceTag, SourceUser, SourceEnrichment, SourceOrganize, SourceNormalize, SourceSidecar,
		SourceFeed, SourceGenerated:
		return true
	default:
		return false
	}
}

// ValidForField reports whether s may be stored on a scalar field row. The artifact
// values (sidecar, feed, generated) are excluded: nothing produces a scalar field from
// a cover.jpg, a feed image, or a composition, so accepting one here would only mint
// the junk row IsMetadataField exists to prevent.
func (s ProvenanceSource) ValidForField() bool {
	switch s {
	case SourceTag, SourceUser, SourceEnrichment, SourceOrganize, SourceNormalize:
		return true
	default:
		return false
	}
}

// Attribution is where one stored value or artifact came from, as one value, so a
// write path carries the caller's whole answer instead of taking a source and inventing
// the other two.
type Attribution struct {
	Source    ProvenanceSource
	Provider  string
	SourceURL string
}

// OrUser defaults an empty source to SourceUser: a curation write that names no origin
// is a user edit. It is the one place that default lives.
func (a Attribution) OrUser() Attribution {
	if a.Source == "" {
		a.Source = SourceUser
	}
	return a
}

// Valid reports whether a is storable: a known source, paired the way only the whole
// value can express. An enrichment value names the provider that supplied it, and the
// sources with no external provider carry none. A feed is exempt because a feed is its
// own provider and nothing names one for it. SourceURL takes no pairing rule; it is
// empty for the on-disk sources by convention, and a rule there would only refuse
// legitimate writes.
func (a Attribution) Valid() bool {
	if !a.Source.Valid() {
		return false
	}
	switch a.Source {
	case SourceEnrichment:
		return a.Provider != ""
	case SourceFeed:
		return true
	default:
		return a.Provider == ""
	}
}

// The three ValidFor gates narrow Valid to one storage surface's own vocabulary, each
// matching the schema comment on the column it guards. Adding a ProvenanceSource means
// deciding which of them accept it.

// ValidForField reports whether a may be stored on a scalar field row (field_provenance,
// entity_curation): no artifact-only source, since nothing produces a scalar value from
// a cover.jpg, a feed image, or a composition.
func (a Attribution) ValidForField() bool {
	return a.Valid() && a.Source.ValidForField()
}

// ValidForArt reports whether a may be stored on an art attachment (art_map). Every
// source but organize can produce a picture; nothing organizes one. A generated cover
// needs no pairing rule of its own: Valid's default branch already requires an empty
// Provider, which is the right rule (no external service supplied it, same as user),
// and SourceURL stays unruled there for the same reason it is for user.
func (a Attribution) ValidForArt() bool {
	switch a.Source {
	case SourceTag, SourceSidecar, SourceUser, SourceEnrichment, SourceFeed, SourceGenerated:
		return a.Valid()
	default:
		return false
	}
}

// ValidForLyrics reports whether a may be stored on a lyrics row. A feed publishes
// covers and never words, nothing organizes lyrics, and nothing composes a set of
// words, so none of the three is accepted.
func (a Attribution) ValidForLyrics() bool {
	switch a.Source {
	case SourceTag, SourceSidecar, SourceUser, SourceEnrichment:
		return a.Valid()
	default:
		return false
	}
}

// LockChange is the lock instruction accompanying a curation write: leave the stored
// lock as it stands, set it, or clear it. A bool cannot express the first, so a caller
// that only meant to change a value had to state a lock intent it never formed, and a
// forced write silently rewrote a lock nobody had read.
type LockChange string

const (
	LockUnchanged LockChange = ""       // leave the stored lock alone
	LockOn        LockChange = "lock"   // lock the field
	LockOff       LockChange = "unlock" // clear the lock
)

// LockOf turns the two-state answer a caller already has into a LockChange, for the
// callers that genuinely decided; one that never formed the intent passes LockUnchanged.
func LockOf(lock bool) LockChange {
	if lock {
		return LockOn
	}
	return LockOff
}

// Valid reports whether c is a known lock instruction. The empty string is one.
func (c LockChange) Valid() bool {
	switch c {
	case LockUnchanged, LockOn, LockOff:
		return true
	default:
		return false
	}
}

// By is c as a write carries it: the lock by names, or the write's own where by is nil.
func (c LockChange) By(by *Attribution) LockWrite { return LockWrite{Change: c, By: by} }

// LockWrite is the lock half of a curation write: what it does to the stored lock and,
// where it sets one, whose lock that is.
type LockWrite struct {
	Change LockChange
	By     *Attribution // nil is the write's own attribution
}

// Holder is whose lock a LockOn sets on a write made by own.
func (w LockWrite) Holder(own Attribution) Attribution {
	if w.By != nil {
		return w.By.OrUser()
	}
	return own.OrUser()
}

// ParseLockChange parses a lock instruction at an input boundary (a CLI flag, a proxy
// frame), mirroring ParseArtRole. The empty string means LockUnchanged, so a caller
// that sends nothing leaves the lock alone.
func ParseLockChange(s string) (LockChange, bool) {
	c := LockChange(s)
	return c, c.Valid()
}

// Force says which locks a curation write passes. What it does to the lock on a field it writes is
// LockWrite's to say.
type Force string

const (
	ForceNone     Force = ""         // a lock refuses the write
	ForceServices Force = "services" // passes a lock anyone but a person holds
	ForceAll      Force = "all"      // passes every lock
)

// ForceOf turns a two-state answer into a Force, all or none.
func ForceOf(force bool) Force {
	if force {
		return ForceAll
	}
	return ForceNone
}

// Valid reports whether f is a known force. The empty string is one.
func (f Force) Valid() bool { return f == ForceNone || f == ForceServices || f == ForceAll }

// Passes reports whether f passes a lock that holder holds.
func (f Force) Passes(holder ProvenanceSource) bool {
	return f == ForceAll || f == ForceServices && holder != SourceUser
}

// Refusal is the text of a refusal over the lock holder has on what, which f does not pass.
func (f Force) Refusal(what string, holder Attribution) string {
	by, hint := string(holder.Source), "use force to override"
	if holder.Provider != "" {
		by += "/" + holder.Provider
	}
	if holder.Source == SourceUser {
		by = "a person"
	}
	if f == ForceServices {
		hint = "a force for services does not pass it"
	}
	return what + " is locked by " + by + " (" + hint + ")"
}

// ReasonUserLock is the reason on an edit refused over a lock a person holds, which ForceServices does
// not pass. An edit refused over a lock without it met a service's. A kind change says ReasonKindLocked
// whoever holds the lock, and its text alone says who.
const ReasonUserLock waxerr.Reason = "user_lock"

// MetadataFields enumerates the SCALAR, one-value item fields that can be set by the
// field-edit API (and, per kind, provenance-tracked). It is the whitelist behind
// scalar edits and SetFieldProvenance, and works like the query field whitelist: a
// field outside it is rejected rather than stored, so callers cannot create junk
// provenance rows. Which fields actually apply to a given item is kind-specific, and
// the editor enforces that. This is the union across track/book/episode. The
// structured artifacts (lyrics/chapters/art/acquisition) and credit roles are not here;
// they are only lockable (see IsCuratableField), not scalar-editable.
var MetadataFields = map[string]bool{
	// Shared and track fields.
	"title":         true,
	"title_sort":    true,
	"artist":        true,
	"album_artist":  true,
	"album":         true,
	"album_sort":    true,
	"composer":      true,
	"composer_sort": true,
	"genre":         true,
	"year":          true,
	"date":          true,
	"track_no":      true,
	"track_total":   true,
	"disc_no":       true,
	"disc_total":    true,
	"bpm":           true,
	"comment":       true,
	"isrc":          true,
	"mbid":          true,
	"compilation":   true,
	"media":         true,
	// What a track's own file says of the album's edition, and how it spells its two artists.
	"label":             true,
	"barcode":           true,
	"catalog_number":    true,
	"country":           true,
	"artist_sort":       true,
	"album_artist_sort": true,
	"explicit":          true, // a track's advisory (ParseAdvisory), and an episode's yes or no
	// Audiobook fields.
	"author":      true,
	"author_sort": true,
	"narrator":    true,
	"series":      true,
	"subtitle":    true,
	"asin":        true,
	"isbn":        true,
	"publisher":   true,
	"edition":     true,
	"description": true,
	// Podcast-episode fields (title, description and explicit are shared above).
	"pinned":       true,
	"season":       true,
	"episode_no":   true,
	"episode_type": true,
	"link":         true,
}

// lockOnlyFields are structured artifacts that are lockable but NOT scalar-editable:
// each has its own edit API (SetItemLyrics/SetItemChapters/SetItemArt/SetAcquisition),
// and the whole artifact is locked as a unit. They belong to IsCuratableField (the lock
// whitelist) but never to IsMetadataField (the scalar-edit gate), so a scalar
// `--set art=x` or a SetFieldProvenance("art", ...) call is rejected instead of writing
// a junk row.
//
// Acquisition is the one whose artifact is a whole row in another table rather than a
// value: the lock says the item's recorded origin is curated, so a scan re-deriving
// SOURCE_URL tags and an import event both leave it alone. Kind (KindLockField) is the
// item's kind itself.
var lockOnlyFields = map[string]bool{
	"lyrics":      true,
	"chapters":    true,
	"art":         true,
	"acquisition": true,
	KindLockField: true,
}

// KindLockField is the lock that pins an item's kind (track or book): a scan classifies
// the item's files as that kind whatever the library or their tags say. Its row records
// no value, since the item's own kind is what it pins. An import that forced a kind
// against the rule writes it (source user), as does a kind change (SetItemKind) on every
// item it leaves; a re-kind drops it, the kind it pinned being gone.
const KindLockField = "kind"

// ReasonKindLocked is the reason on a refusal to change the kind of an item whose kind is
// locked, whoever locked it, whether a kind change checked the lock first or a scan's write met a
// lock set after it read the item.
const ReasonKindLocked waxerr.Reason = "kind_locked"

// IsMetadataField reports whether field is a scalar, one-value curatable/editable
// metadata field. The structured artifacts (lyrics/chapters/art/acquisition) and
// namespaced credit keys are NOT scalar fields; use IsCuratableField for the lock
// whitelist.
func IsMetadataField(field string) bool { return MetadataFields[field] }

// IsCuratableField reports whether field may carry a provenance/lock row. It is the
// lock whitelist: the superset of IsMetadataField plus the structured lock-only
// artifacts (lyrics/chapters/art/acquisition), a namespaced credit key
// ("credit.<role>"), a namespaced auxiliary-art key ("art.<role>"), and a namespaced
// custom-tag key ("tag.<KEY>"). The scalar edit path stays on IsMetadataField so a
// credit key, an art lock, an acquisition row, or a custom tag cannot be set as if it
// were a scalar (those go through their own APIs).
func IsCuratableField(field string) bool {
	if MetadataFields[field] || lockOnlyFields[field] {
		return true
	}
	if role, ok := CutCreditPrefix(field); ok {
		return ContributorRole(role).Valid()
	}
	if role, ok := CutArtRolePrefix(field); ok {
		// No art.front: the front cover's lock is the plain "art" field.
		r := ArtRole(role)
		return r.Valid() && r != ArtRoleFront
	}
	if key, ok := CutTagPrefix(field); ok {
		// A custom-tag lock names a canonical, non-reserved key.
		canon, valid := CanonicalTagKey(key)
		return valid && canon == key && !IsReservedTagKey(key)
	}
	return false
}

// CutCreditPrefix returns the role portion of a "credit.<role>" field and whether the
// prefix was present with a non-empty role. It is the one place the credit-field
// namespace convention lives, shared by the model whitelist and the store's kind gate.
func CutCreditPrefix(field string) (string, bool) {
	const p = "credit."
	if len(field) > len(p) && field[:len(p)] == p {
		return field[len(p):], true
	}
	return "", false
}

// CutArtRolePrefix returns the role portion of an "art.<role>" field and whether the
// prefix was present with a non-empty role, mirroring CutCreditPrefix. It is the one
// place the auxiliary-art lock namespace lives, shared by the model whitelist and the
// store's kind gate.
//
// There is no "art.front": the front cover's lock is the plain "art" field, which is
// also the whole-entity gate on enrichment's aux fills, so giving it a second spelling
// would hide that one row does both jobs. IsCuratableField refuses it for that reason.
func CutArtRolePrefix(field string) (string, bool) {
	const p = "art."
	if len(field) > len(p) && field[:len(p)] == p {
		return field[len(p):], true
	}
	return "", false
}

// ParseBoolValue parses a boolean edit value, accepting the common truthy/falsy
// spellings case-insensitively. An empty string is a recognized false (a clear). ok is
// false for a value it does not recognize. It is the single source of the boolean
// vocabulary shared by the store's field validator and the on-disk tag write-back, so
// the two can never disagree about what "yes" means.
func ParseBoolValue(s string) (val, ok bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "0", "false", "no", "off", "n", "f":
		return false, true
	case "1", "true", "yes", "on", "y", "t":
		return true, true
	default:
		return false, false
	}
}

// BatchEditResult reports the outcome of a multi-item field edit: the items whose
// edit applied and, in skip-locked mode, the items skipped because a target field was
// locked. The two lists are disjoint and preserve input order. KeptIDs names each artist the edit
// gave an id that did not take it.
type BatchEditResult struct {
	Edited  []PID
	Skipped []PID
	KeptIDs []KeptArtistID
}

// ItemFieldEdit pairs one item with its own field-edit map, for the per-item-map
// batch edit (EditItemsFields): each item in the batch gets different values,
// where EditManyFields applies one map to every item. Album says which album a track goes on
// with the edit, and an entry that names one, or none, needs no fields.
//
// ArtistIDs gives MusicBrainz ids by name to artists the item credits once the edit is made, as its
// artist, its album artist or a book's author. An entry with ids needs no fields either. Each lands on the
// artist as a lookup's would: one that an edit gave, a lock or the artist's files have in place stays. With a
// write-back the item's own files take the ids of everybody they credit, where each has one that counts,
// and no other file is written or owes them. They are kept for those files until they are in, so a later
// write of the names, a payment of what the files owe included (Library.PayOwed), brings them along.
type ItemFieldEdit struct {
	ItemPID   PID
	Fields    map[string]string
	Album     AlbumTarget
	ArtistIDs map[string]string
}

// AlbumTarget is the album an item edit files a track on. The zero value leaves that to the
// track's names, its folder and the MusicBrainz ids in its file, as any other edit does.
//
// On puts the track on the album it names and holds it there: the track stays when its file is
// read again, moved, organized, or trashed and restored, whatever its names say, and goes along
// when the album is merged. It is a guest there: while the album has a song of its own, the album
// takes no title, year or other value from it, and its cover stands in only until one is found for
// the album. An album title that is neither the track's nor the album's takes it off again, unless the
// edit gives it to every song of an album that has none of its own and one of them went by the
// album's title, which renames the album, and so does another program that writes another release into its file. A track that its own names or ids
// have on that album already goes on being one of its own songs.
//
// A write-back or an enrichment pass puts the album's MusicBrainz ids in the track's file, and they
// come off with the hold. Under an album title of its own the file takes nothing else that an edit or
// a lookup says of the album: no sort name, label, barcode, catalog number, country, original date or
// cover. Organize files the track in a folder of its own artist's, named by the album's title and year,
// so that the pictures in the two folders stay apart.
//
// The track counts as one of the album's when an edit takes others away, and so does one that a merge or
// an organize has there. An edit that gives the album's own songs another title, or another album artist
// where no MusicBrainz id ties them to it, renames the album in place if it names every song on it. One
// that leaves a song out takes the songs it names off the album, and so does one that says Off of them
// alone, unless the new names are those a song merged into the album has: then the album goes along. The
// album stays as it is with the rest, though none of them is its own: its year, label and other values
// are then what their files state, or else what was found. An album left with no song at all keeps its
// star, its cover and its ids, and has them again once a song is put on it. A vacuum sweeps it in time,
// unless a person starred, rated or locked it, or gave it a value or a cover.
//
// Off takes the track off the album it is held on, or that a MusicBrainz id ties it to, and files
// it by its names and folder, which may be on the same album where they are that album's own, or a
// merge made them so. The album keeps its ids and its other songs, those put on it among them. One
// with no other gives its ids up and goes along with the track, as with Library.Detach.
//
// A file that names the album's release names it still, unless the edit writes to it, and the track is
// back there once a scan resolves it again, after a retag, a move or by force
// (Library.ReleaseStripsOwed).
type AlbumTarget struct {
	On  PID
	Off bool
}

// Named reports whether the target says anything.
func (t AlbumTarget) Named() bool { return t.On != "" || t.Off }

// ItemCreditEdit is one entry of a batch credit edit: the item, the contributor role
// being replaced, and the names to credit in it. A batch identifies an entry by the
// (item, role) pair rather than the item alone, since one item legitimately takes an
// author entry and a narrator entry in the same batch.
type ItemCreditEdit struct {
	ItemPID PID
	Role    ContributorRole
	Names   []string
}

// CreditBatchResult reports a batch credit edit's outcome: the entries whose edit
// applied and, in skip-locked mode, the entries skipped because the credit role was
// locked. Both lists name the (item, role) pair, since an item appearing under two roles
// can appear twice in either and a pid alone would not say which slot moved. An applied
// entry carries the names actually stored (trimmed, resolvable, de-duplicated by
// artist), so a caller's tag write-back mirrors what the catalog holds; a skipped entry
// carries no names, since nothing was stored for it.
type CreditBatchResult struct {
	Edited  []ItemCreditEdit
	Skipped []ItemCreditEdit
}

// FieldProvenance is one provenance row: a field's source, lock state, the curated
// value when a user set one, the provider that supplied an enrichment value, and the
// URL it was fetched from where one exists. Only the overlaid artifact rows (art,
// lyrics) ever carry a URL; field_provenance has no column for one.
type FieldProvenance struct {
	ItemPID PID
	Field   string
	Attribution
	Locked bool
	// LockSource and LockProvider are whose lock it is, empty on an unlocked field: the
	// value's own where an edit locked what it set, and a person's or another's where the
	// lock came later.
	LockSource   ProvenanceSource
	LockProvider string
	Value        string
	UpdatedAt    int64 // unix nanoseconds
}
