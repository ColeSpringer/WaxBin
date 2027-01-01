package model

import "strings"

// This file defines the vocabulary for entity-level curation: editing a field on a
// shared entity (an artist, a release group, or an album) rather than on one item.
// The two motivating cases are sort-name overrides (a user-chosen collation name) and
// release identifiers (barcode/label/catalog number and the entity MBIDs). Entity
// edits are recorded in the entity_curation table, the entity-scoped analogue of
// field_provenance, and a lock there protects the value from an enrichment overwrite.

// artistEntityEditFields are the fields editable on an artist entity: a sort-name
// override and the artist MBID.
var artistEntityEditFields = map[string]bool{"sort": true, "mbid": true}

// releaseGroupEntityEditFields are the fields editable on a release group: a sort-name
// override, the group MBID, the original date, and the release-group type
// (album|ep|single|…), the one field enrichment writes unconditionally, so a user edit must
// lock it.
var releaseGroupEntityEditFields = map[string]bool{"sort": true, "mbid": true, "type": true, "original_date": true}

// albumEntityEditFields are the fields editable on an album: a sort-name override, the
// release MBID, the release identifiers (barcode/label/catalog number), and the two
// descriptive edition columns (media/country). A label or a catalog number holds as many as
// the edit gives, parted by ";" (EditionValues).
var albumEntityEditFields = map[string]bool{
	"sort": true, "mbid": true, "barcode": true, "label": true, "catalog_number": true,
	"media": true, "country": true,
}

// entityEditFieldsFor returns the editable-field set for an entity type, or nil for a
// type that supports no entity editing (genre carries no editable identifier).
func entityEditFieldsFor(et MergeEntity) map[string]bool {
	switch et {
	case MergeArtist:
		return artistEntityEditFields
	case MergeReleaseGroup:
		return releaseGroupEntityEditFields
	case MergeAlbum:
		return albumEntityEditFields
	default:
		return nil
	}
}

// EntityEditable reports whether an entity type supports field editing at all.
func EntityEditable(et MergeEntity) bool { return entityEditFieldsFor(et) != nil }

// IsEntityEditField reports whether field is an editable/lockable field on the given
// entity type. It is the entity-scoped analogue of IsMetadataField.
func IsEntityEditField(et MergeEntity, field string) bool {
	fs := entityEditFieldsFor(et)
	return fs != nil && fs[field]
}

// EntityFieldWritable reports whether an entity field's value is written into its member
// files' tags by a write-back: an album's sort, barcode, label, catalog number, country
// and mbid, a release group's mbid and original date, and an artist's sort and mbid. The rest
// stay in the catalog.
func EntityFieldWritable(et MergeEntity, field string) bool {
	switch et {
	case MergeAlbum:
		switch field {
		case "sort", "barcode", "label", "catalog_number", "country", "mbid":
			return true
		}
	case MergeReleaseGroup:
		return field == "mbid" || field == "original_date"
	case MergeArtist:
		return field == "sort" || field == "mbid"
	}
	return false
}

// releaseGroupTypes are the accepted release_group.type values (matching enrichment's
// vocabulary). An empty value clears the type.
var releaseGroupTypes = map[string]bool{
	"album": true, "ep": true, "single": true, "compilation": true, "audiobook": true,
}

// ValidReleaseGroupType reports whether s is an accepted release-group type.
func ValidReleaseGroupType(s string) bool { return releaseGroupTypes[s] }

// ReleaseGroupTypeOf names the type a release group takes from MusicBrainz's primary and
// secondary ones, as the enrichment pass records it. A compilation or a spoken record is one
// whatever its primary type, and a primary type with no word of its own (Broadcast, Other)
// reads as an album. No primary type is "".
func ReleaseGroupTypeOf(primary string, secondary []string) string {
	for _, s := range secondary {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "compilation":
			return "compilation"
		case "audiobook", "audio drama", "spokenword":
			return "audiobook"
		}
	}
	switch p := strings.ToLower(strings.TrimSpace(primary)); p {
	case "", "ep", "single":
		return p
	default:
		return "album"
	}
}

// EntityEditReport records what an entity edit did beyond writing the fields it was
// given. MergedInto names the survivor when clearing an mbid re-keyed the entity onto a
// key a heuristic twin already owned, which is the one case where the entity the caller
// named no longer exists afterwards. It is empty for every other edit.
//
// Merges names every entity an mbid clear merged into another, each with the one it ended
// in: the edited entity when MergedInto is set, and every album the clear carried onto a
// key another album already held. It is empty for every other edit.
//
// MovedAlbums names the albums a release-group clear settled onto a group of their own,
// which a differently-titled edition sharing the id takes because the album title lives
// inside a heuristic group key; one that merged into an album already there is in Merges
// instead. Their members left the edited group, so a caller fanning over that group's
// members no longer reaches them. It is empty for every other edit.
//
// MemberPIDs is the items the edit fans onto, as it found them under the entity before any
// write: an album's or a release group's tracks, and the tracks an artist is the primary
// artist of. Write-back writes their files and no others, wherever a clear took them. It is
// read only for an edit with something a file carries, and for every album or group clear,
// since the files may owe an earlier clear's strip. CreditedPIDs is the items whose files an
// edit of an artist's id reaches: the ones crediting the artist in either credit, a guest's
// place included, and the ones whose file lists the id the artist had.
//
// ClearedIDs is the MusicBrainz ids an album's or a release group's mbid clear took back: the
// column's, and the one its key was anchored on where that was another; it is empty for a
// clear that found no id. The clear records on each member file's owed row those of them the
// file can name, and write-back strips what those rows hold, leaving any other id a file
// names, such as one a merge brought in. A file names the key's id, which member tags gave,
// and a column id where a write put it: enrichment's tag write, or the write-back of a hand
// set. Like EntityRenameReport.MemberEdits, none of the three is carried on the wire.
//
// StripsOwed is how many of those files still owe the strip of the id an mbid clear takes back,
// this clear's or an earlier one's, once the call is done, write-back included. A file naming
// none of the ids never owes one, and neither does a file several items share or a cue rip's: a
// rip's tracks take no id from it. ValuesOwed is how many still hold a value enrichment wrote in
// them by a release id the album no longer has, after an edit of an album's mbid. Such a value
// has no say in the album, and the same edit with write-back takes it off, as the next tag write
// puts another in its place where the release the album has now says one. Written is how many
// files the write-back rewrote, each once; one that held every value already is not.
// Library.EditEntity fills all three, StripsOwed for a clear alone.
type EntityEditReport struct {
	MergedInto   PID
	Merges       []EntityMerge
	MovedAlbums  []PID
	MemberPIDs   []PID
	CreditedPIDs []PID
	ClearedIDs   []string
	StripsOwed   int
	ValuesOwed   int
	Written      int
	// IDKept says the edit left alone an mbid it was given: the guessed one an album has, sent
	// without a lock beside other fields.
	IDKept bool
	// Values are the edit's fields as the catalog took them, less an mbid left alone.
	Values map[string]string
}

// EntityRenamable reports whether an entity type can be renamed, which means it has
// keying fields its members carry. Genre is out: its key is its own name, with no member
// field spelling it.
func EntityRenamable(et MergeEntity) bool {
	switch et {
	case MergeAlbum, MergeReleaseGroup, MergeArtist:
		return true
	default:
		return false
	}
}

// EntityRenameOutcome names what a rename did to the entity's identity key. It is a
// string rather than a bool because a bool would say no more than MergedInto == "", and
// because a fourth outcome is conceivable if split is ever allowed back.
type EntityRenameOutcome string

const (
	// EntityRenamed means the key moved and the row stayed, keeping its pid and
	// everything attached to it.
	EntityRenamed EntityRenameOutcome = "renamed"
	// EntityRenameMerged means the new key was already taken, so the row folded into
	// the incumbent and the named entity no longer exists.
	EntityRenameMerged EntityRenameOutcome = "merged"
	// EntityRenameRefreshed means the new key equals the old one, so only the display
	// columns moved. A case-only rename lands here.
	EntityRenameRefreshed EntityRenameOutcome = "refreshed"
)

// EntityRenameReport records what renaming a whole entity did. Members is how many items
// carried the rename, which is every member the entity had: coverage is what makes the
// in-place branch fire instead of the split an under-covered batch falls back to.
//
// MergedInto names the survivor when Outcome is merged, for the same reason
// EntityEditReport carries it: the caller's pid is gone and it needs somewhere to go on
// talking about. MovedAlbums names albums that came out under a different release group
// than they went in under, which an album rename can do when its new anchor or title
// implies a group the album was not in.
//
// Merges names every entity the rename merged into another, each with the one it ended
// in: the renamed entity when Outcome is merged, and every artist, release group or album
// whose key the members' new values moved onto a key another entity held. An artist
// renamed onto another takes along its release group of a title the other has, and its
// album too where both editions sit in one folder. Somebody who had an artist's new name
// only by credits for work behind tracks is merged into the artist, who stays.
type EntityRenameReport struct {
	EntityPID   PID
	Outcome     EntityRenameOutcome
	MergedInto  PID
	Merges      []EntityMerge
	MovedAlbums []PID
	Members     int
	// Credits is how many contributor-role credits moved with the rename: a book's author and
	// the roles that back no item field of their own (producer, composer, narrator,
	// translator, editor), applied on the credit surface inside the same transaction.
	// Members counts the field half, and an item can be in both. Both count a credit that
	// read the new name already, which the rename left as it was.
	Credits int
	// MemberEdits is what each member holds once renamed: the item and the values of the
	// fields the rename covers. Write-back sends exactly this rather than
	// re-deriving the member list afterwards, which would reach for the surviving entity
	// after a merge and rewrite files that were never part of the rename. It is local to
	// the process that ran the rename and is not carried on the wire; a proxied caller's
	// write-back runs on the server, which has it.
	MemberEdits []ItemFieldEdit
	// CreditEdits is the credit half of the same record: what each contributor role now
	// holds, per item and role. Like MemberEdits it is local to the process that ran the
	// rename and is not carried on the wire, so a proxied caller's write-back runs on the
	// server, which has it. Sending it would silently write back nothing.
	CreditEdits []ItemCreditEdit
}

// DetachReport records a per-member detach: the track pulled off an album that a MusicBrainz
// id tied it to, the album it left, and the album and release group it landed
// on. Both are the same album where the track was its only one and took it along (Library.Detach), or
// where its own names have a track that was put there on it still. The two new pids are empty when the member's
// own tags carry no grouping evidence beyond the release id, which leaves it ungrouped exactly as a
// scan of those tags would. OldAlbumPID is empty when the member sat off any id already and the call only
// stripped what its files still owed; the new pids then name where it sits.
//
// StripsOwed is how many of the member's files, and of those of songs put on the album it is on now,
// still owe the strip of a release id once the call is done, write-back included: a file
// naming an id of the album or release group it left, or one an earlier clear's strip is owed on.
// A file naming none owes nothing, so the detach stands across a rescan without a write-back.
// ValuesOwed is how many still hold a value enrichment wrote in them by the id of an album the
// member is off (EntityEditReport.ValuesOwed). Library.Detach fills both.
type DetachReport struct {
	ItemPID            PID
	OldAlbumPID        PID
	NewAlbumPID        PID
	NewReleaseGroupPID PID
	StripsOwed         int
	ValuesOwed         int
}

// EntityCuration is one entity_curation row: an entity field's source and the provider
// behind it, its lock state, and the curated value when a user set one. It carries no
// SourceURL, because entity_curation has no column for one, which is why Attribution is
// not embedded here the way it is on FieldProvenance.
type EntityCuration struct {
	EntityType MergeEntity
	EntityPID  PID
	Field      string
	Source     ProvenanceSource
	Provider   string // enrichment provider id (empty for a tag or user edit)
	Locked     bool
	// LockSource and LockProvider are whose lock it is, as on FieldProvenance.
	LockSource   ProvenanceSource
	LockProvider string
	Value        string
	UpdatedAt    int64 // unix nanoseconds
}
