package model

import (
	"context"
	"encoding/json"

	"github.com/colespringer/waxbin/query"
)

// PutScannedTrackInput carries everything needed to persist one scanned audio
// track atomically. The store owns PID assignment: PIDs on File/Item are
// ignored on input and assigned (new) or preserved (existing match) by the
// store, keyed by File.EssenceHash/Path and Item.IdentityKey.
type PutScannedTrackInput struct {
	LibraryID int64
	File      File
	Item      PlayableItem
	Track     Track
	// Lyrics is the track's structured lyrics (sidecar .lrc or embedded), or nil.
	// The store writes them alongside the item; a nil value clears any prior row.
	Lyrics *Lyrics
	// CoverArt is the front-cover image the file states (embedded or directory), or
	// nil. The store dedups it into the content-addressed art store, and it is the
	// track's cover while no file ahead of this one among the item's files states one,
	// the primary first. Album art is derived from current track covers at read time.
	CoverArt *ArtImage
	// NoCover says the scan looked in this file's tags, where it could read them, and in
	// the folders beside it, and there is no cover. A front the catalog holds from a tag
	// or a sidecar then passes to the item's next file that states one, or goes when none
	// does; a front set any other way stays. With CoverArt nil and NoCover unset the tags
	// hold no picture and the folders did not say: a scan that could not read a cover
	// folder or a cover file, or an import whose cover follows the audio. The file's
	// cover is unknown from then on, and the item keeps the cover it has.
	NoCover bool
	// TagsUnread says the reader had no parser for the file, so CoverArt and NoCover
	// speak for the folders beside it alone. A picture its tags stated at an earlier
	// read then stands: the file may hold it still. With neither set the put says
	// nothing about the cover.
	TagsUnread bool
	// PlaceholderCover marks the picture CoverArt carries from the file's tags as a
	// placeholder before the cover settles, as an import does for a download's video
	// thumbnail. A picture found beside the file is not marked.
	PlaceholderCover bool
	// SidecarCover is the cover beside the file when CoverArt is a picture from its tags.
	// The file states it instead while the catalog holds that picture a placeholder.
	SidecarCover *ArtImage
	// AuxObservations records the on-disk state of this file's sidecars (a sibling
	// .lrc, the directory cover) so a later rescan can stat-compare them and re-parse
	// only a changed one instead of re-reading every sidecar every scan.
	AuxObservations []AuxObservation
	// PreferredItemPID is a HINT read from the file's WAXBIN_ITEM_PID tag, used only
	// during a rebuild to restore the backing item's original PID. It is adopted only
	// when creating a new item and only when the PID is valid and not already taken
	// (essence-first, PID-as-hint); on any conflict the store mints a fresh PID. It is
	// ignored on a normal scan, where the store owns PID assignment.
	PreferredItemPID PID
	// Acquisition is origin provenance from the file's own tags. The store records it
	// only when the item has no acquisition row yet, so an event-recorded origin (a
	// podcast download) is never clobbered by a re-derived tag.
	Acquisition TagAcquisition
	// Diagnostics are this file's scan-origin observations. The store replaces the
	// scan's whole set, so a file that comes back clean clears its own stale rows.
	Diagnostics []FileDiagnostic
	// PreserveLocks keeps a field the user has locked from being re-derived from the
	// file's tags: the store overlays the item's current locked-field values onto the
	// scanned track before writing, so a `scan --force` cannot clobber a curated edit.
	// The scanner sets it on every scan except an explicit `--ignore-locks` run.
	PreserveLocks bool
	// Derived names the fields whose scanned value the file's own tags do not state: a
	// title from the file name, a fill from a sort tag, the file name or the folders, or a
	// year and date from the original date, which one enrichment found outlasts.
	// A locked field holding such a value is still owed to the file (DiagTagWriteOwed),
	// except the year and the date: a write leaves the original date to give them.
	Derived []string
	// CustomTags are the file's non-standard tag frames WaxBin's typed model does not
	// map (keyed by canonical uppercase key), persisted into item_tag so they are
	// preserved and searchable. A key the user has locked ("tag.<KEY>") is kept over the
	// scanned value when PreserveLocks is set.
	CustomTags map[string][]string
	// LockKind pins the item's kind (KindLockField) as LockKindBy's, a person's where that names
	// nobody: the caller forced a
	// kind the library and the file's tags would not give it. A file that joins an item
	// as a copy locks nothing.
	LockKind   bool
	LockKindBy Attribution
	// KindForced says the caller forced the put's kind, so an item whose kind a lock pins
	// may still change kind in place. An unforced put over such a lock (one set after the
	// scan read the item) is refused with CodeConflict, for the next scan to read again.
	KindForced bool
	// DeferRollups records the entities the put touches for a later SettleRollups instead
	// of recomputing their rollups and album years in the put, which a scan of many files
	// would otherwise pay once per file for every member an entity has.
	DeferRollups bool
	// ReResolve resolves the item's artists, album, release group and genres from the put's
	// tags even when the file's bytes and the stored metadata are unchanged, which a put
	// otherwise skips; locked fields still hold. An unfold uses it to file what a fold kept
	// under the names the files state.
	ReResolve bool
	// Job names the kind change the put reads its file for, under which the store records
	// each item the put folds away and makes (item_lineage), so a change a crash or a cancel
	// cuts off can still say what it did; empty for any other put, which records none.
	Job PID
	// DropAssigned names the book a host assigned the file's audio to, for a read that
	// forced the file to a track: the put withdraws the assignment when the file is that
	// book's part, and leaves it when the file is only a copy of the part.
	DropAssigned PID
	// Withdraw deletes the assignment of the file's audio in the put's own transaction, for
	// a read that withdraws it (Library.AssignBookParts).
	Withdraw bool
}

// TagWaxbinItemPID is the custom tag key that carries a backing item's stable WaxBin
// PID (stamped by organize when configured). It is a hint for rebuild only; identity
// is essence-first and the tag is copyable, so it is never authoritative.
const TagWaxbinItemPID = "WAXBIN_ITEM_PID"

// PutScannedBookInput carries one scanned audiobook file for atomic persistence.
// A book groups one or many files by Item.IdentityKey (the book key); each file is
// attached as a part in reading order, the first becoming the representative
// primary. The store owns PID assignment (PIDs on input are ignored). Book.Authors
// and Book.Narrators drive the role-tagged contributor links and their artist
// entities.
type PutScannedBookInput struct {
	LibraryID int64
	File      File
	Item      PlayableItem // Kind=KindBook, IdentityKey=identity.BookKey(...)
	Book      Book         // subtype fields
	// MBArtistIDs and MBAlbumArtistIDs are the ids the file lists beside its artist and its
	// album artist, of which Book.AuthorMBIDs are those beside its authors.
	MBArtistIDs, MBAlbumArtistIDs []string
	// Position orders this file among the book's parts (from disc/track tags, else
	// 0; the read path falls back to rel-path order for unnumbered parts).
	Position int
	// Chapters are this file's navigation chapters, file-relative (Title/StartMS/
	// EndMS). The scanner may synthesize a single whole-file chapter for a part with
	// none so multi-file books still navigate by part.
	Chapters []Chapter
	// ChapterSource records where Chapters came from: "embedded" (audio tags), "cue"
	// (a sibling .cue sidecar), "joined" (the streams joined end to end into the file),
	// or "synthetic" (a synthesized single chapter). It sets the chapter rows' source so
	// embedded chapters stay authoritative over cue ones. Empty defaults to "embedded".
	ChapterSource string
	// CoverArt is the book's cover image (embedded or directory), or nil, NoCover says
	// the scan looked and found none, TagsUnread that it could not read the tags,
	// PlaceholderCover that the tags' picture stands in for a cover, and SidecarCover is
	// the cover beside the part, as on PutScannedTrackInput. The book takes the cover of
	// its primary part, or of the first part after it that states one.
	CoverArt         *ArtImage
	NoCover          bool
	TagsUnread       bool
	PlaceholderCover bool
	SidecarCover     *ArtImage
	// AuxObservations records the on-disk state of this file's sidecars for the scan
	// fast-path (see PutScannedTrackInput.AuxObservations).
	AuxObservations []AuxObservation
	// PreferredItemPID is a HINT read from the file's WAXBIN_ITEM_PID tag (see
	// PutScannedTrackInput.PreferredItemPID). organize stamps books too, so rebuild
	// restores a book item's original PID when the hint is valid and unclaimed; any
	// conflict falls back to a fresh PID. Parts of one book share the same stamp, so
	// whichever part first creates the item adopts it and the rest join by book key.
	PreferredItemPID PID
	// Acquisition is origin provenance from this file's own tags (see
	// PutScannedTrackInput.Acquisition). acquisition is item-level while tags are
	// file-level, so for a multi-file book the first part scanned supplies the row and
	// later parts leave it alone.
	Acquisition TagAcquisition
	// Diagnostics are this part's scan-origin observations (see
	// PutScannedTrackInput.Diagnostics). They are per-FILE, so each part carries its
	// own rather than the book carrying a merged set.
	Diagnostics []FileDiagnostic
	// PreserveLocks keeps a user-locked book field from being re-derived from tags on
	// a forced rescan (see PutScannedTrackInput.PreserveLocks).
	PreserveLocks bool
	// Derived is PutScannedTrackInput.Derived; a book's are a title taken from the file
	// name or its folder, and a year and date from the original date.
	Derived []string
	// CustomTags are this file's non-standard tag frames (see
	// PutScannedTrackInput.CustomTags). A multi-file book takes them from the primary
	// part, matching how its other metadata is owned.
	CustomTags map[string][]string
	// Adopted says the scan's folder rule gave the file its book, the file's own tags
	// naming none: Item carries that book's key, and the file sets the book's title only
	// as its only file, though as the primary it owns the rest of the book's metadata.
	// OwnKey is the key the file's own tags give it, which a book the file alone makes up
	// takes in place of its own unless it says less (an identifier, or an author, lost).
	Adopted bool
	OwnKey  string
	// Assigned says a host assigned the file's audio to this book, whose key Item carries,
	// at Assigned.Position when it gave a number. The put records the assignment, and the
	// book keeps the title, author and identifiers the catalog holds for it, which tags that
	// name another book do not get to change.
	Assigned *AssignedPlace
	// Withdraw is PutScannedTrackInput's.
	Withdraw bool
	// Stated is what an assigned file's own tags state of the fields the assignment holds,
	// which Item and Book carry the book's values for; the put settles the file's owed tag
	// writes against it. Nil for a file read by its own tags.
	Stated *StatedBook
	// LockKind, LockKindBy and KindForced are PutScannedTrackInput's.
	LockKind   bool
	LockKindBy Attribution
	KindForced bool
	// DiscUnstated and PlaceUnstated say the file states no disc, or no place on its disc
	// (no track number and no number in its title or name), so a part the catalog already
	// holds keeps the one stored for it: the name organize or an import gave the file has
	// replaced the one that stated it.
	DiscUnstated, PlaceUnstated bool
	// DeferRollups, ReResolve and Job are PutScannedTrackInput's; ReResolve resolves the
	// book's author, narrators, series and genres.
	DeferRollups bool
	ReResolve    bool
	Job          PID
}

// PutScannedVirtualTracksInput carries a single-file album rip and the virtual
// tracks a .cue sheet carves out of it. Every track shares the one backing File
// through its own primary item_file edge, which carries the track's
// [StartFrames, EndFrames) offset window; the tracks are reconciled as a SET, so a
// rescan adds, updates, and removes the whole set against the file at once, without
// the single-owner detach that PutScannedTrack applies to a file. The store owns PID
// assignment.
type PutScannedVirtualTracksInput struct {
	LibraryID int64
	File      File
	// Tracks are the virtual tracks to represent, each carved from File. An entry's
	// Item.IdentityKey is identity.VirtualTrackKey(...) and its Track carries the cue's
	// per-track and album-level display metadata.
	Tracks []VirtualTrack
	// CoverArt is the rip's cover image (embedded or directory), mapped onto each
	// virtual track on every put, or nil, NoCover says the scan looked and found none,
	// TagsUnread that it could not read the tags, and SidecarCover is the cover beside
	// the rip, as on PutScannedTrackInput.
	CoverArt     *ArtImage
	NoCover      bool
	TagsUnread   bool
	SidecarCover *ArtImage
	// AuxObservations records this file's sidecar state (the .cue, a directory cover)
	// for the scan fast-path, exactly as the track/book inputs do.
	AuxObservations []AuxObservation
	// Acquisition is origin provenance from the file's own tags, recorded on each
	// virtual track when it has no acquisition row yet.
	Acquisition TagAcquisition
	// Diagnostics are this file's scan-origin observations, replacing the file's whole
	// scan-origin set.
	Diagnostics []FileDiagnostic
	// PreserveLocks keeps a user-locked field on a virtual track from being re-derived
	// from the .cue on a forced rescan (see PutScannedTrackInput.PreserveLocks).
	PreserveLocks bool
	// DeferRollups, ReResolve, Job, DropAssigned and Withdraw are PutScannedTrackInput's.
	DeferRollups bool
	ReResolve    bool
	Job          PID
	DropAssigned PID
	Withdraw     bool
}

// VirtualTrack is one cue TRACK of a single-file rip: a full track item plus the
// [StartFrames, EndFrames) window it plays within the shared file, in CD frames
// (75/sec), the unit the .cue is written in. EndFrames is 0 for the final track,
// which runs to the end of the file. The sheet names no end for that one, and the
// file's own duration is stored in milliseconds, which cannot be converted back to a
// frame without losing the sample the boundary sits on.
type VirtualTrack struct {
	Item        PlayableItem // Kind=KindTrack, IdentityKey=identity.VirtualTrackKey(...)
	Track       Track
	StartFrames int64
	EndFrames   int64
}

// ScanItemResult reports what the store did for a PutScannedTrack call, enough
// for the scanner to log and for tests to assert identity behavior.
type ScanItemResult struct {
	FilePID     PID
	ItemPID     PID
	ItemCreated bool // a new logical item was created
	FileCreated bool // a new file row was created
	Relinked    bool // an existing file (matched by essence) moved to a new path
	// RelinkedFrom is the path the file row held before an essence relink, empty
	// otherwise. The scanner needs it to drop that path's preloaded index entry, which
	// end-of-walk reconciliation would otherwise read as a vanished file. Every store
	// path that reports Relinked has to set it, tracks and books/virtual tracks alike,
	// since the scanner has no other way back to the old path.
	RelinkedFrom   string
	ContentChanged bool // content_hash changed; if essence is stable this is a tag-only update
	// SidecarsChanged reports that the write changed the item's lyrics or cover art
	// without changing the audio bytes.
	//
	// It exists because ContentChanged cannot stand in for it: a .lrc or cover edit
	// does not touch the audio, so a sidecar-only change routed through the full path
	// would otherwise report every counter zero, and the scan would report
	// changed=false, silently skipping watch mode's downstream schedulers.
	SidecarsChanged bool
	// MetadataChanged reports that the write re-derived a stored field from the file: a
	// catalog-only edit the file does not carry, or a value the reader now derives
	// differently. It can be set over unchanged audio bytes, which is a forced rescan.
	MetadataChanged bool
	// FactsChanged reports that the write stored one of the file's facts (its length,
	// codec, container, bitrate, sample rate, channels or bit depth) otherwise than the
	// catalog held it. Over unchanged bytes that is a tag library measuring the file
	// anew, which a forced rescan after an upgrade finds.
	FactsChanged bool
	// AttachedAsCopy reports that the file is an alternate of an existing item: the same
	// audio as the item's primary, or another encoding of its recording. ItemPID names
	// that item, whose metadata the file's tags did not touch.
	AttachedAsCopy bool
	// Joined reports that this write gave the file an edge it did not hold: a new
	// alternate (a new copy, a row no item held, a part folded into the copy it always
	// was), a book part arriving from another item or moving within the book, or another
	// encoding taking a standing item over. A copy read again, or followed to a new path,
	// is not joined.
	Joined bool
	// Revived reports that the write brought the item back to present from missing (or
	// from the trash, for a trashed item's file put back by hand), the file found again.
	Revived bool
	// Promoted lists files for the caller to read again: alternates the write promoted on
	// another item that lost this file (a re-encoded primary re-keyed away), and the
	// files a re-key or a wait on a retagged primary left resolved against a stale key.
	Promoted []PromotedFile
	// Rekinded reports that the write turned ItemPID's item into another kind in place, a
	// track read as a book or a book as a track, keeping its pid.
	Rekinded bool
	// Absorbed maps each item this write left with no file to the item that took it in
	// (ItemPID's, or for a rip the track that opens the file), its play state and list
	// entries moved there before it was deleted. An item whose pid the taker carries on
	// with (a rip's opening track and the whole file it becomes, either way) is not among
	// them: it is not gone but changed.
	Absorbed map[PID]PID
	// Minted maps each item this write created for a file another item held to that item,
	// which stood on without it: a part leaving its book to be a track of its own, or the
	// tracks a cue sheet carves out of a whole-file item. A minted item inherits that
	// item's origin (its acquisition row) unless its own file's tags gave it one.
	Minted map[PID]PID
	// Made lists the items this write created that took no item in and carry no item's
	// origin on: ItemPID when it made it from nothing, and each new track of a rip whose
	// file no item held whole. An import records its event whole on these; every other
	// item the file backs stood before it, or was minted from one that did, and keeps its
	// origin, its record filled only by an event naming that same acquisition
	// (Store.PutAcquisitionForFile).
	Made []PID
}

// KindTarget is what a kind change reads of an item: its kind, whether a kind lock pins
// it and whose, and its files with their edges.
type KindTarget struct {
	ItemPID    PID
	Kind       Kind
	KindLocked bool
	LockedBy   Attribution
	Files      []KindTargetFile
}

// KindTargetFile is one file of a KindTarget. Windowed marks an edge that is a window of
// the file (a cue track), Shared a file another item also holds an edge on, and Embedded a
// book part whose chapters its own tags give, which a scan prefers to a cue sheet.
type KindTargetFile struct {
	FilePID     PID
	Path        []byte
	DisplayPath string
	Essence     string
	Codec       string
	DurationMS  int64
	Role        string
	Position    int
	LibraryID   int64
	Windowed    bool
	Shared      bool
	Embedded    bool
}

// DiscStride spaces a book's discs in its part positions (item_file.position): a part's
// position is its disc times DiscStride plus its place on the disc.
const DiscStride = 100000

// BackMatterPlace is the place a book's back matter takes ("Epilogue", "Credits"), after
// any chapter a three-digit number can name.
const BackMatterPlace = 1000

// PartPosition is the position of a book part on a disc at a place.
func PartPosition(disc, place int) int { return disc*DiscStride + place }

// SplitPartPosition is the disc and place a book part's position holds. A place of 0 or
// BackMatterPlace is one to sort by, not a number to name the part by (PartNumbered).
func SplitPartPosition(position int) (disc, place int) {
	return position / DiscStride, position % DiscStride
}

// PartNumbered reports whether a part's place is a number, 1 to 999.
func PartNumbered(place int) bool { return place > 0 && place < BackMatterPlace }

// ItemFileRef is one backing file of an item, in reading order. organize uses it
// to move every part of a multi-file book, not just the representative primary,
// so a book is never split across folders.
type ItemFileRef struct {
	FilePID     PID
	Path        []byte // raw bytes of the current path
	DisplayPath string
	Position    int
	// Assigned says this file's audio is assigned to the book (AssignedPart), by a host or as
	// a part that was in the trash while the book took another title, so a scan files it there
	// whatever its tags say, as a part or an alternate.
	Assigned bool
	// Role is the file's edge role: "primary", "part", or "alternate" for a file that
	// backs the item without owning its metadata (a copy of its audio, or a lesser
	// encoding of its recording; a book's copy of a part shares that part's Position).
	// It is not derivable from Position: the primary is whichever part was attached
	// first on the create path, or the lowest-positioned survivor after a primary is
	// detached, so neither rule makes it part one. A consumer needs it to tell which
	// part the primary-file reads (Peaks, Loudness) answered for.
	Role string
	// LibraryPID is the library the file sits in, which for an alternate can differ from
	// its item's (ItemView.LibraryPID follows the primary), so a host can serve a file
	// inside a user's library grant.
	LibraryPID PID
	// Virtual reports that the item plays a window of the file, as a track a cue sheet
	// carves out of a rip does, rather than the whole file.
	Virtual bool

	// The file's own facts, as model.File holds them (Bitrate in kilobits per second,
	// FirstSeen in unix nanoseconds), 0 or empty where its header gave none. DurationMS is
	// the whole file's even when Virtual.
	FirstSeen  int64
	Size       int64
	Bitrate    int
	SampleRate int
	Channels   int
	BitDepth   int
	Codec      string
	Container  string
	DurationMS int64
}

// RelocateInput records a completed filesystem move so the store can update the
// file's path columns and append an organize_journal entry plus a change_log
// row in one transaction.
type RelocateInput struct {
	FilePID        PID
	JobPID         PID
	SrcPath        []byte
	NewPath        []byte
	NewDisplayPath string
	NewRelPath     []byte
}

// Sidecar-observation kinds recorded in file_aux_state. They are the file kinds the
// scanner stat-compares beside an audio file to decide whether to re-parse a sidecar.
const (
	AuxLyrics   = "lrc"      // a sibling .lrc lyrics sidecar; not a ProvenanceSource
	AuxCover    = "cover"    // the directory cover image
	AuxCue      = "cue"      // an external .cue / chapter sidecar
	AuxChapters = "chapters" // a JSON/other external chapter file
)

// AuxObservation records the on-disk state of one sidecar (a .lrc/.cue/chapter file
// or a directory cover) beside an audio file. The scanner os.Stat-compares size and
// mtime against the stored observation and re-parses only on a difference, so an
// untouched file and its sidecars cost one stat each and no hashing or parsing.
type AuxObservation struct {
	Kind    string // one of the Aux* constants
	Path    []byte
	Size    int64
	MTimeNS int64
	Hash    string
	Missing bool // observed before but now absent from disk
}

// ScopedFile is one present file in a library scope, preloaded so the scanner can
// fast-path an unchanged file (size+mtime match) entirely in memory and reconcile a
// vanished one at end-of-walk, without a per-file SELECT. Its known sidecar
// observations let a sidecar change be caught by a stat rather than a read.
type ScopedFile struct {
	FilePID PID
	Size    int64
	MTimeNS int64
	// Reread says the catalog owes the file a full read whatever its size and mtime say.
	Reread bool
	Aux    []AuxObservation
	// ItemPID and Kind are the item the file backs and its kind, empty for a file backing
	// none, and KindLocked whether a kind lock pins it: an audiobook library's rule and the
	// folder rule are checked against them without reading the file.
	ItemPID    PID
	Kind       Kind
	KindLocked bool
	// CoverUnknown says the catalog does not know what cover the file states. Such a file
	// has no picture in its tags, so a look beside it settles that (PutFolderCover).
	CoverUnknown bool
}

// FileStanding is what the catalog holds behind a file a scan reads: the item it backs
// through a whole-file edge (a primary or part first, else an alternate), that item's
// kind, the edge's role, whether a kind lock pins the item, and for a book what the
// folder rule needs of it.
//
// Path is where the catalog has the file, or had it when it left, and StagedName the name an
// import took it from (File.StagedName).
type FileStanding struct {
	Path       []byte
	StagedName string
	ItemPID    PID
	Kind       Kind
	Role       string
	KindLocked bool
	Book       *FolderBook // nil unless the item is a book
}

// FolderBook is a book as the scan's folder rule sees it: its identity key and title, how
// many primary or part files it has, and the path of its primary.
type FolderBook struct {
	ItemPID PID
	Key     string
	Title   string
	Files   int
	Primary []byte
}

// AssignedPart is the place a host assigned an audio in a book: the book, and the part's
// position there, nil when the host gave no number and the file's own tags number it.
// Encoding is AssignedPlace's. LeftTitle is set where no host did, but the book took another
// key while the part was in the trash: the title in the key it left, folded (identity.MatchKey),
// which the part's tags have to say for this to hold.
type AssignedPart struct {
	Book      FolderBook
	Position  *int
	Encoding  bool
	LeftTitle string
}

// StatedBook is what a book file's own tags state of its title and of the fields that name
// its book (PutScannedBookInput.Stated).
type StatedBook struct {
	Title, TitleSort          string
	Author, AuthorSort        string
	Authors                   []string
	ASIN, ISBN, Edition, MBID string
}

// AssignedPlace is what a put records for an assigned part: its position, nil when the
// file's own tags number it, and the parts the assignment says its book has. With no Total
// a standing book keeps the count it holds whatever the part's tags state, and a book the
// put makes takes the count its file states. Encoding says the file is another encoding
// of the part at Position, so the two pair whenever they run as long, in one codec too
// (OtherEncoding); with no part there the file is the part. The store keeps that word while
// the audio stays in the book, whatever a later assignment there says.
type AssignedPlace struct {
	Position *int
	Total    int
	Encoding bool
}

// EnrichedTagRow is one file an enrichment write-back should stamp, carrying the
// values enrichment supplied and the file state the optimistic update checks. One row
// per file: a multi-part book repeats its values across every part, since the parts
// must agree on the identity-bearing ones.
//
// Fields holds only what enrichment actually wrote (field_provenance source), keyed by
// the catalog field name and carrying the live column value, so a tagged value is never
// rewritten back over itself. A field absent from the map is one enrichment did not
// write, which is not the same as one to clear: this pass mirrors what a provider
// supplied and is not the authority on what a file should not contain.
//
// Every field in it has an on-disk tag key the scanner reads back.
type EnrichedTagRow struct {
	ItemPID   PID
	FilePID   PID
	LibraryID int64 // the file's library, which the write loop re-checks for read-only
	Kind      Kind
	Path      []byte
	Size      int64
	MTimeNS   int64
	IsPrimary bool // the part a book re-anchor should read back from
	// Shared reports a file several items back, or one carrying an offset window. Its
	// tags belong to every item that shares it, so the write-back refuses it the way the
	// album pass and the edit write-back do.
	Shared bool
	// Guest says that somebody put the track on an album with songs of its own (AlbumTarget). Its
	// file takes the album's ids where it can, and holds them from no other.
	Guest bool
	// Newest is the unix ns of the newest enrichment value on the item, which is what
	// a settled write records against the file. Fields may be empty when a rescan
	// cleared the values the provenance rows still name; the file is settled either way.
	Newest int64
	// AlbumValues are the values enrichment wrote on the track's album that the file is owed,
	// so the one rewrite carries them; there are none for a book.
	AlbumValues []EnrichedValue
	// SettledAt is the file's own stamp: a value of the item's newer than it is owed, and one
	// not newer is on the file already or was settled as lost.
	SettledAt int64
	// ReleaseMBID is the MusicBrainz release that brought a book the ReleaseFields among Fields.
	ReleaseMBID   string
	ReleaseFields []string
	// AlbumMBID and ReleaseGroupMBID are the ids enrichment matched for the track's
	// album and its group, each empty unless owed: written by a provider other than the
	// edition tier, still the entity's id, newer than the file's stamp for it, and one
	// every member file can take, a guest's aside. AlbumMBIDAt and ReleaseGroupMBIDAt are what a write
	// carrying each settles its stamp at, 0 for an id not owed.
	AlbumMBID          string
	AlbumMBIDAt        int64
	ReleaseGroupMBID   string
	ReleaseGroupMBIDAt int64

	Fields map[string]string
}

// ReplayGainRow is one file's current ReplayGain measurement plus the on-disk file
// state, for the post-analysis tag write-back pass. HasAlbum reports whether an
// album aggregate exists (a standalone track has none).
type ReplayGainRow struct {
	FilePID     PID
	LibraryID   int64 // the file's library, which the write loop re-checks for read-only
	Path        []byte
	Container   string
	Codec       string
	Size        int64
	MTimeNS     int64
	TrackGainDB float64
	TrackPeak   float64
	HasAlbum    bool
	AlbumGainDB float64
	AlbumPeak   float64
}

// OrphanGCReport tallies an orphan-entity sweep: how many childless entities of each
// kind were deleted, and how many are newly recorded as candidates still within the
// grace window (not yet swept).
type OrphanGCReport struct {
	Albums        int
	ReleaseGroups int
	Artists       int
	Genres        int
	Series        int
	Pending       int // candidates recorded but still within the grace window
}

// Total returns the number of entities deleted across all kinds.
func (r OrphanGCReport) Total() int {
	return r.Albums + r.ReleaseGroups + r.Artists + r.Genres + r.Series
}

// ThumbCacheReport is a size census of the generated thumbnail cache: what the
// derivatives cost, the source images they were derived from, and a breakdown by
// ladder rung. The breakdown is the part worth reading. One cover browsed at several
// rungs holds a derivative per rung, and the totals alone report that as a single
// cached cover.
type ThumbCacheReport struct {
	Rows           int
	Bytes          int64
	Sources        int   // source images with at least one derivative, out of ArtSources
	ArtSources     int   // source images held
	ArtSourceBytes int64 // what those originals cost, the figure Bytes is read against
	OldestAt       int64 // unix ns of the oldest entry; 0 when the cache is empty
	NewestAt       int64
	Rungs          []ThumbRung // largest box first
	// Damaged says the thumbnail file could not be read whole, so the counts of it are
	// zero. A read-write store marks such a file, and its next open replaces it.
	Damaged bool
}

// ThumbRung is one ladder rung's share of the thumbnail cache.
type ThumbRung struct {
	Size  int // the rung in px; a requested box rounds up to one of these
	Rows  int
	Bytes int64
}

// EnrichmentCacheReport is a size census of the enrichment response cache: what it
// holds, when it was fetched, and a breakdown by request kind, the key's provider and
// endpoint prefix ("mb:artist-search", "mb:rg-editions", "caa:rg-front"). The kinds are
// what a prune decision reads: searches and edition browses are the bulk, and a matched
// entity's cached lookup is read again only by a forced run.
type EnrichmentCacheReport struct {
	Rows     int
	Bytes    int64
	OldestAt int64 // unix ns of the oldest entry; 0 when the cache is empty
	NewestAt int64
	Kinds    []EnrichmentCacheKind // largest first
	// ExemptRows and ExemptBytes are the share a prune leaves alone: the Cover Art
	// Archive's group records, which are facts about stored covers rather than cached
	// answers. They are counted in Rows and Bytes above and listed among Kinds.
	ExemptRows  int
	ExemptBytes int64
}

// EnrichmentCacheKind is one request kind's share of the enrichment cache.
type EnrichmentCacheKind struct {
	Kind   string
	Rows   int
	Bytes  int64
	Exempt bool // never pruned; see EnrichmentCacheReport.ExemptRows
}

// FileStateUpdate records the result of an on-disk tag write so the catalog's file
// row matches the bytes now on disk. It is applied only when the stored size and
// mtime still match ExpectedSize/ExpectedMTimeNS (optimistic concurrency): a match
// means the writer's read is still current, a mismatch means a concurrent scan/move
// touched the file and the update is skipped, to be reconciled by the next scan.
type FileStateUpdate struct {
	FilePID         PID
	ExpectedSize    int64
	ExpectedMTimeNS int64
	NewSize         int64
	NewMTimeNS      int64
	NewContentHash  string
	// Cover is set by a write that changed the picture the file embeds, and is what the
	// file states from then on, as a read of it would find: the picture written, or after
	// a strip the one beside the file or none. A set Cover that says neither leaves the
	// file's cover unknown. Nil is every other write, which leaves the cover as the last
	// read found it.
	Cover *FileCover
	// ReleaseIDs is set by a write that changed the release ids the file's tags name, and is
	// what they name from then on. The file's songs stay on their albums, though the ids may
	// have been what found them.
	ReleaseIDs *ReleaseIDs
	// Edition is set by a write that changed what the file's tags say of its edition or its
	// original date, and is what they say from then on, as the file's track keeps it.
	Edition *FileEdition
	// Date is set by a write that named a date, and is the release date a scan reads in the
	// file from then on, which the original date gives where it has no other.
	Date *string
	// Credits is what the write did to the lists the file keeps beside its artist credits.
	// They are recorded for a file read since the write too, whose row the update leaves.
	Credits []CreditWrite
}

// ReleaseIDs are the MusicBrainz release and release group a file's tags name, each empty
// for none.
type ReleaseIDs struct{ Release, Group string }

// FileEdition is what a file's tags state of its edition and its original date once a write is
// in, as a scan reads them.
type FileEdition struct {
	Label, CatalogNumber, Barcode, Country, OriginalDate string
}

// FileCover is the cover a file states, in its tags or beside it: a picture, or none.
// With neither set it says nothing. Sidecar is the cover beside the file when Art is a
// picture from its tags, as on PutScannedTrackInput.SidecarCover.
type FileCover struct {
	Art     *ArtImage
	None    bool
	Sidecar *ArtImage
}

// FolderCoverInput is what stands beside a file as its cover, found without reading its
// audio. Observed is the cover file as it was seen, kept with the file's other sidecar
// observations so the next scan does not take it for a cover newly arrived.
type FolderCoverInput struct {
	FilePID  PID
	Cover    FileCover
	Observed *AuxObservation
	// PreserveLocks keeps a locked cover as it is, as on a scan's puts.
	PreserveLocks bool
}

// ArtistFolder says whose folder one is, by what the catalog holds under it as present.
type ArtistFolder struct {
	// ArtistID is the artist the folder is, 0 when it is nobody's: the one it is named for,
	// when that artist is an album artist of something under it, else the one album artist of
	// every track under it. A folder with a book or an episode under it is nobody's.
	ArtistID int64
	// Named says the folder's name says that artist: it folds to the artist's own, or to one
	// merged into it, or is an only album artist's in the same words ("Beatles, The").
	Named bool
	// Above says the folder sits above the album folder (identity.AlbumFolder) of every
	// track under it, so a picture in it is no album's.
	Above bool
	// Empty says nothing is under it, so there is nothing to tell by, and Copies that all of
	// it is copies of items whose own files are elsewhere, as what moved to another library
	// is until the one it left is scanned.
	Empty, Copies bool
}

// ArtistFolderFile is a picture in an artist's folder as a scan saw it, its path relative
// to its library's root.
type ArtistFolderFile struct {
	LibraryID     int64
	RelPath       string
	Size, MTimeNS int64
}

// ArtistArtSlot is one art role of an artist, as a scan of the pictures in artists' folders
// reads it. Open says such a picture may take the role: no lock holds it and no picture a
// person chose is in it. From is the file the picture in it came from, nil when it holds
// none or one from elsewhere.
type ArtistArtSlot struct {
	Open bool
	From *ArtistFolderFile
}

// ArtistFolderArtInput gives an artist the picture of a file in the artist's folder.
type ArtistFolderArtInput struct {
	ArtistID int64
	Role     ArtRole
	File     ArtistFolderFile
	Image    *ArtImage
}

// ArtistPictureFile names an artist and a file, relative to its library's root, that gave
// the artist a picture.
type ArtistPictureFile struct {
	ArtistID int64
	RelPath  string
}

// Catalog is the persistence port for the catalog. store/sqlite implements it;
// scan, organize, and the facade depend on it rather than on SQLite directly.
// Each method is individually atomic (it manages its own write transaction,
// including the matching change_log row).
type Catalog interface {
	EnsureLibrary(ctx context.Context, lib *Library) (*Library, error)
	LibraryByRoot(ctx context.Context, root []byte) (*Library, error)
	Libraries(ctx context.Context) ([]*Library, error)

	PutScannedTrack(ctx context.Context, in PutScannedTrackInput) (*ScanItemResult, error)
	PutScannedBook(ctx context.Context, in PutScannedBookInput) (*ScanItemResult, error)
	// PutScannedVirtualTracks persists the virtual tracks a .cue sheet carves out of
	// one single-file album rip, reconciling them as a set against the shared file
	// (add/update/remove), each with its own offset window. The result summarizes the
	// file-level outcome; ItemCreated reports whether any virtual track was created.
	PutScannedVirtualTracks(ctx context.Context, in PutScannedVirtualTracksInput) (*ScanItemResult, error)
	// AdoptItemPID gives the item at from the pid to, for a rebuild whose stamped file
	// joined an item an unstamped copy made under a fresh pid; it reports false, changing
	// nothing, when to is not a valid pid or another item holds it.
	AdoptItemPID(ctx context.Context, from, to PID) (bool, error)
	// VirtualTracksForPath returns the virtual tracks the file at path backs, in start
	// order and with their stored identity keys, sheet fields and spellings, or none when
	// it is not a rip.
	VirtualTracksForPath(ctx context.Context, path []byte) ([]VirtualTrack, error)
	FileByPath(ctx context.Context, path []byte) (*File, error)
	// FilesByEssence returns the cataloged files holding an audio essence, each saying
	// whether it is on disk and which item it backs.
	FilesByEssence(ctx context.Context, essence string) ([]FileOccupant, error)
	// FileOwner returns the item a file backs and the file's edge on that item: for a
	// rip's file the track that opens it, whatever role that edge has, and otherwise the
	// item it is the primary of first. A file that backs none returns an empty item pid.
	FileOwner(ctx context.Context, filePID PID) (PID, ItemFileRef, error)
	// FilePIDsByPath returns the pid of the file the catalog holds at each path it holds,
	// keyed by the path, in one read however many paths there are.
	FilePIDsByPath(ctx context.Context, paths [][]byte) (map[string]PID, error)

	// LoadScopedFileIndex bulk-loads the present files under a library scope (a raw
	// path prefix; nil/empty spans the whole library) into path->ScopedFile, so the
	// scanner fast-paths unchanged files and reconciles vanished ones without a
	// per-file query.
	LoadScopedFileIndex(ctx context.Context, libraryID int64, scopePrefix []byte) (map[string]ScopedFile, error)
	// FileStanding returns what the catalog holds behind the file at path: its own row,
	// else a row holding the same audio, this library's first, else one holding the same
	// bytes, content (a file moved before its first read under an extent a tag library
	// bump renamed). It is nil when no item holds any.
	FileStanding(ctx context.Context, libraryID int64, path []byte, essence, content string) (*FileStanding, error)
	// AssignedPart returns the book part a host assigned the audio of the file at path to:
	// the assignment of essence, else of the audio the file's row held before it changed
	// in place, else of the audio a row holding the same bytes, content, held. It is nil
	// when none is assigned. An empty content leaves the last out.
	AssignedPart(ctx context.Context, path []byte, essence, content string) (*AssignedPart, error)
	// BookStanding returns the book pid names as the folder rule sees one, nil when no book
	// has the pid.
	BookStanding(ctx context.Context, pid PID) (*FolderBook, error)
	// FolderStanding returns the standing of each cataloged file directly in folder, or in
	// a disc folder under it (identity.AlbumFolder against root), in path order.
	FolderStanding(ctx context.Context, libraryID int64, root, folder string) ([]FileStanding, error)
	// MarkFilesMissing marks the items backing the given files as missing, but only
	// when every file of an item is in the set (so a multi-file book that lost one
	// part stays present). Rows are preserved, so a rescan restores present state. An
	// item that keeps a file on disk instead promotes an alternate in place of a gone
	// primary or part and drops a gone alternate's row; the promoted files are for the
	// caller to re-read. left are further files gone from the library whose bytes stay
	// on disk where no scan reads them, which give up a primary or part place even with
	// nothing to stand in.
	MarkFilesMissing(ctx context.Context, filePIDs []PID, left ...PID) (*MissingResult, error)
	// MarkItemMissing marks one item missing by pid, whatever its files say, for a
	// caller that already knows the bytes are gone. It shares MarkFilesMissing's
	// idempotence and preserved rows, and owns the state rule: present flips and
	// emits a delta, missing is a no-op, and archived or remote are refused with
	// their own outcome rather than downgraded.
	MarkItemMissing(ctx context.Context, itemPID PID) (MarkMissingOutcome, error)
	// UpdateFileStateIfUnchanged updates a file's size/mtime/content_hash only when
	// its stored size and mtime still match the expected values (optimistic
	// concurrency), so an on-disk tag write can record its own result without
	// clobbering a concurrent scan/move. Returns whether the row was updated.
	UpdateFileStateIfUnchanged(ctx context.Context, in FileStateUpdate) (bool, error)
	// PutFolderCover records what stands beside a file as the cover it states, for a
	// file whose cover the catalog does not know, and settles the items it backs. It
	// reports whether an item's cover changed.
	PutFolderCover(ctx context.Context, in FolderCoverInput) (bool, error)
	// ArtistFolderOwner says whose folder one is, strictly below the root of the library
	// holding it.
	ArtistFolderOwner(ctx context.Context, libraryID int64, root, folder string) (*ArtistFolder, error)
	// ArtistPictureFiles lists the files under a folder of a library, relative to its root
	// and "" for all of it, that gave an artist a picture.
	ArtistPictureFiles(ctx context.Context, libraryID int64, under string) ([]ArtistPictureFile, error)
	// ArtistFolders lists the folders of a library holding present tracks of an artist's
	// albums.
	ArtistFolders(ctx context.Context, libraryID, artistID int64) ([]string, error)
	// ArtistArtSlots reads the front and background roles of each artist.
	ArtistArtSlots(ctx context.Context, artistIDs []int64) (map[int64]map[ArtRole]ArtistArtSlot, error)
	// SetArtistFolderArt gives an artist the picture of a file in the artist's folder,
	// unless the role is not open by then, and reports whether the picture changed.
	SetArtistFolderArt(ctx context.Context, in ArtistFolderArtInput) (bool, error)
	// ClearArtistFolderArt takes back the picture a file in the artist's folder gave a role,
	// unless the role is not open or holds another by then, and reports whether it did.
	ClearArtistFolderArt(ctx context.Context, artistID int64, role ArtRole) (bool, error)
	// PutFileDiagnostics replaces one writer's diagnostics for a file. Each writer
	// owns its own origin's rows, so writers never clear each other's findings and a
	// clean re-run clears the writer's own stale rows. It is keyed by FilePID because
	// a path-keyed call would be order-sensitive against organize's retag-then-move
	// window, while file_diagnostic is keyed by file_id and follows a move for free.
	PutFileDiagnostics(ctx context.Context, filePID PID, origin DiagnosticOrigin, ds []FileDiagnostic) error

	// IsFieldLocked reports whether a metadata field is locked, so a writer (organize
	// tag write-back, enrichment) skips it and curated data survives.
	IsFieldLocked(ctx context.Context, itemPID PID, field string) (bool, error)
	// LockedFields returns an item's locked fields in one query, so a writer checking
	// several fields avoids a per-field round trip.
	LockedFields(ctx context.Context, itemPID PID) (map[string]bool, error)
	// CreditList returns the names behind the display of a credit that was stated name by
	// name, nil where splitting the display gives them. text is the display.
	CreditList(ctx context.Context, itemPID PID, role ContributorRole, text string) ([]string, error)
	// StatedBestOf reports whether a flagged track that states an album artist is of a best-of of theirs,
	// and not of somebody's mix or a compilation whose files each state their own artist.
	StatedBestOf(ctx context.Context, itemPID PID) (bool, error)
	// CreditArtists returns each name as the artist it files under, by itself for a name no
	// artist has.
	CreditArtists(ctx context.Context, names []string) ([]CreditArtist, error)
	// FileCredits returns what earlier tag writes took off a file's lists beside its artist
	// credits, and SettleCreditWrites records what one that changed nothing found there. A
	// write that changed the file has them recorded with its new state (FileStateUpdate).
	FileCredits(ctx context.Context, filePID PID) (FileCredits, error)
	SettleCreditWrites(ctx context.Context, filePID PID, contentHash string, writes []CreditWrite) error
	// SettleTagWriteOwed clears a file's DiagTagWriteOwed rows for fields, once a write
	// landed them.
	SettleTagWriteOwed(ctx context.Context, filePID PID, fields []string) error
	// SetFieldProvenance records that a field was set by a non-tag source (e.g.
	// organize), attributed to attr. It refuses a locked field unless force is set.
	SetFieldProvenance(ctx context.Context, itemPID PID, field string, attr Attribution, value string, force bool) error

	// QueryItems/CountItems evaluate q against the item whitelist. If q references a
	// per-user field such as starred, rating, or play_count, it is scoped to userPID's
	// play_state (empty selects the default user). A query with no user-state field is
	// not scoped by user.
	QueryItems(ctx context.Context, q query.Query, userPID PID) ([]*ItemView, error)
	CountItems(ctx context.Context, q query.Query, userPID PID) (int, error)
	ItemByPID(ctx context.Context, pid PID) (*ItemView, error)
	// ItemFiles returns every file backing an item: its parts in reading order (one for
	// a track or single-file book, all parts for a multi-file book), then its alternates.
	ItemFiles(ctx context.Context, pid PID) ([]ItemFileRef, error)

	// Two-phase organize journaling: PlanMove records a 'planned' organize_journal
	// row before the on-disk move (returning its journal pid); CommitMove updates
	// the file's path and marks the row 'committed'; AbortMove marks it
	// 'rolled_back' when the move fails. This leaves a recoverable trail even if a
	// crash interleaves the rename and the catalog update.
	PlanMove(ctx context.Context, in RelocateInput) (PID, error)
	CommitMove(ctx context.Context, journalPID PID, in RelocateInput) error
	AbortMove(ctx context.Context, journalPID PID) error
	// RespellFolder gives the files below a folder renamed between two spellings of its
	// name the new spelling in their paths, returning how many it moved.
	RespellFolder(ctx context.Context, from, to string) (int, error)
	// JournalCompanions records the companion steps an organize job took after its moves,
	// committed, so an undo can take them back.
	JournalCompanions(ctx context.Context, jobPID PID, steps []CompanionMove) error

	ChangesSince(ctx context.Context, seq int64) ([]Change, error)
	LatestChangeSeq(ctx context.Context) (int64, error)

	// RefreshRollups files anew the flagged compilation tracks that are not filed as the
	// others of their albums say, which can rename or merge those, and recomputes the
	// maintained catalog-structural rollups
	// (per artist/release_group/genre), each book's denormalized total duration and ISBN
	// key, each album's year, credit and values, each track's composers and each item's
	// year from the base tables, and renumbers drifted
	// playlist positions, reporting what it rewrote. Writes maintain these as they go (a
	// scan through its settles); this is the repair path for db verify drift, so it must
	// cover every maintained value the drift report names or `db verify --fix` reports
	// drift it cannot clear.
	RefreshRollups(ctx context.Context) (*RefreshReport, error)
	// SettleRollups recomputes the rollups and album years of the entities deferred puts
	// left pending (PutScannedTrackInput.DeferRollups) and clears them, reporting how many
	// of each kind it settled.
	SettleRollups(ctx context.Context) (RollupSettle, error)
}

// JobStore is the persistence port for jobs and leases.
type JobStore interface {
	// AcquireLease takes scope for holder, an id of this one acquisition (a job's pid when
	// the lease is a job's), returning false (without error) if the scope is already held.
	AcquireLease(ctx context.Context, scope, holder string) (bool, error)
	// ReleaseLease drops scope's lease if holder holds it, so a release made again lets go
	// of nothing another acquisition has taken since.
	ReleaseLease(ctx context.Context, scope, holder string) error

	CreateJob(ctx context.Context, j *Job) error // assigns ID, and a PID when j has none
	// FinishJob writes the end of a job whose row still reads running and drops the lease it
	// holds on j.Scope under j.PID, in one transaction, so a job read as ended holds no scope.
	// A row that has ended already is left as it is, so writing an end again changes nothing.
	FinishJob(ctx context.Context, j *Job) error
	Heartbeat(ctx context.Context, jobID, ts int64, progress float64, msg string) error
	// SaveJobResult writes a running job's result so far (a checkpoint), and SaveJobParams
	// what it was asked to do, each with no change row, as Heartbeat writes its progress.
	SaveJobResult(ctx context.Context, pid PID, result json.RawMessage) error
	SaveJobParams(ctx context.Context, pid PID, params json.RawMessage) error
	ListJobs(ctx context.Context, limit int) ([]*Job, error)
	JobByPID(ctx context.Context, pid PID) (*Job, error)

	// ReclaimOrphans is called on Open while the caller holds the exclusive
	// write flock: any still-running job/lease belongs to a dead prior owner, so
	// mark those jobs crashed and drop their leases. Returns the count reclaimed.
	ReclaimOrphans(ctx context.Context, ts int64) (int, error)
}

// EnrichedValue is one edition value enrichment wrote on an album (label, barcode,
// catalog_number or country) that a file is owed. Found says a lookup filled it, so a value the
// file has of its own stands, once Strip, what the file is to give up, is off it; one a host set
// goes over it. Release is the MusicBrainz release it came of, "" for none.
type EnrichedValue struct {
	Field, Value string
	Found        bool
	Release      string
	Strip        []string
}

// SettledValue is a value of its album's or its book's that a tag write settled for a file, by
// the key it is owed under (AlbumValueOwed, or the book's field). Release is the release it came
// of where the write put it in the file, "" where the file had it or could not take it.
type SettledValue struct{ Key, Value, Release string }

// EnrichedAlbumFile is one member file still owed what enrichment wrote on its album or
// release group: the album's values, and the album's and the group's MusicBrainz ids, each
// empty when not owed, with the stamps a write carrying them settles (as on EnrichedTagRow).
// These live on the entity rows rather than on any item, so they have no field_provenance row
// of their own to ride the per-item write-back select on.
type EnrichedAlbumFile struct {
	FilePID   PID
	LibraryID int64 // the file's library, which the write loop re-checks for read-only
	Path      []byte
	Size      int64
	MTimeNS   int64
	// Shared says the file backs several items or carries an offset window, which the
	// write-back refuses rather than rewrites for one of them.
	Shared bool
	Guest  bool // as on EnrichedTagRow

	Values             []EnrichedValue
	AlbumMBID          string
	AlbumMBIDAt        int64
	ReleaseGroupMBID   string
	ReleaseGroupMBIDAt int64
}
