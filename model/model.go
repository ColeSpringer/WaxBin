package model

// Library is a registered root and its handling policy. A file belongs to
// exactly one library (roots are validated non-overlapping at config time).
//
// Root is the identity, matched byte-exact first and then by the platform's path
// rule where it folds case, so on Windows one tree is one library however the caller
// spells it. The stored spelling is the one it was first registered with and does not
// move afterwards: every File.Path was built by joining it with a RelPath, and a
// scan selects its rows by a raw byte-range prefix over it. Changing a root means
// relocating it, which rewrites those paths.
type Library struct {
	ID          int64
	PID         PID
	Root        []byte // raw OS path bytes (non-UTF8 safe); see above on identity
	DisplayRoot string // fallback UTF-8 rendering for humans/logs
	Mode        Mode
	// Media is the content class a managed root holds (music/audiobook/mixed).
	// Empty is treated as mixed. The internal podcast library ignores it.
	Media     MediaType
	Profile   string // organization profile name
	CreatedAt int64  // unix nanoseconds
	// ReadOnly keeps WaxBin from writing anything under the root: no tag write-back,
	// organize move, import into or out of it, delete, or trash restore or purge. A file
	// an import would route here waits where it is rather than going to another library.
	// The catalog still records edits. Enrichment and ReplayGain values stay owed and are
	// written by the first pass after the flag clears; an edit's refused write-back is
	// listed for review as unsynced, its values stay listed as tag_write_owed, and it has
	// to be made again.
	ReadOnly bool
	// FolderFallback lets a scan name a track that carries no artist, album artist or
	// album at all from its folders: the grandparent folder as the artist and the parent
	// as the album, less a trailing " (YYYY)". It needs a file two folders down, so a
	// loose file names nothing, and it never applies to a book. Only an in-place library
	// takes it, since a managed one's folders are WaxBin's own rendering of the catalog.
	// Off by default, since a folder layout is a guess a tag is not.
	FolderFallback bool
}

// ReasonLibraryReadOnly is the reason an organize, delete or import plan gives an action
// held by a read-only library, when planned and when a plan applied after the flag rechecks
// it.
const ReasonLibraryReadOnly = "library is read-only"

// RootPath is the library root as a path to open: DisplayRoot, or Root when that is empty.
func (l *Library) RootPath() string {
	if l.DisplayRoot != "" {
		return l.DisplayRoot
	}
	return string(l.Root)
}

// LibrarySize is how many audio files a library holds and how much they take, each counted
// once: every part of a book, a cue rip's one file whatever tracks it holds, and an alternate
// copy beside its primary. The files of a missing item, whose rows wait for them to come
// back, are left out; one part gone from a book whose others stand is not.
type LibrarySize struct {
	LibraryPID PID
	Files      int
	Bytes      int64
}

// RemoveRootReport is what removing a library did: the file rows it detached, the items
// that lost their last file and were archived, and the trash journal entries it dropped.
// Root is the library's display root, where all of those files still are.
type RemoveRootReport struct {
	Root             string
	FilesDetached    int
	ItemsArchived    int
	TrashRowsDropped int
}

// MediaType returns the library's media type, defaulting to mixed when unset so an
// older catalog routes as a single content-classified tree.
func (l *Library) MediaType() MediaType {
	if l.Media == "" {
		return MediaMixed
	}
	return l.Media
}

// TakesBooks reports whether the library's files can be books: a user library whose media
// type accepts them, never the internal podcast library, whose files are episodes.
func (l *Library) TakesBooks() bool {
	return l.Mode != ModePodcast && l.MediaType().Accepts(KindBook)
}

// UserLibraries is libs without the internal podcast library, which no one registers
// and no scan or watch walks.
func UserLibraries(libs []*Library) []*Library {
	var out []*Library
	for _, l := range libs {
		if l.Mode != ModePodcast {
			out = append(out, l)
		}
	}
	return out
}

// File is one file on disk: an audio file or a sidecar. Paths are stored as raw
// bytes (BLOB) to survive non-UTF8 filesystems, with a display string alongside.
type File struct {
	ID          int64
	PID         PID
	LibraryID   int64
	Path        []byte // absolute path, raw bytes
	DisplayPath string
	RelPath     []byte // path relative to the library root, raw bytes
	Kind        FileKind
	Size        int64
	MTimeNS     int64 // modification time, nanosecond precision

	ContentHash string // hash of the whole file (changes on any byte change)
	EssenceHash string // hash of decoder-independent audio essence (tag-stable)

	// AnalyzedEssence and AnalysisVersion decide when analysis must rerun: a
	// changed essence or algorithm version invalidates prior analysis.
	AnalyzedEssence string
	AnalysisVersion int

	Container  string
	Codec      string
	DurationMS int64
	Bitrate    int // kilobits per second
	SampleRate int
	Channels   int
	BitDepth   int

	ScanState ScanState
	FirstSeen int64 // unix nanoseconds
	LastSeen  int64 // unix nanoseconds
	// StagedName is the name an import took the file from, below the folder it was staged in,
	// empty for a file under a name of its own. A scan reads off it what the tags do not state.
	StagedName string
	// ReleaseDate is the date the file's own tags give (Tags.Date), or a rip's sheet, whatever
	// its item's was edited to.
	ReleaseDate string
}

// FileOccupant is a cataloged file as an import weighs it: what stands at a destination,
// or what already holds a staged file's audio. ItemPID is the item the file backs: for a
// cue rip the track that opens the file, whatever role the file plays for it, and
// otherwise the item it is the primary of first. Kind and State are that item's, and all
// three are empty for a file that backs none. OnDisk says the file was there when the store
// looked, and Reachable that its library root was, so a file not on disk under a reachable
// root is gone, while one under a root that is not there (an unplugged drive) is only out of
// sight. FirstSeen is when the catalog first saw it, and ImportedAt when the import that brought
// it in began, 0 for none.
type FileOccupant struct {
	Path        []byte
	DisplayPath string
	FilePID     PID
	LibraryID   int64
	ItemPID     PID
	Kind        Kind
	State       ItemState
	Essence     string
	OnDisk      bool
	Reachable   bool
	FirstSeen   int64
	ImportedAt  int64
}

// PlayableItem is the logical supertype shared by track/book/episode. Its PK is
// shared with the subtype row.
type PlayableItem struct {
	ID    int64
	PID   PID
	Kind  Kind
	State ItemState
	Title string
	// TitleSort is the title's stated sort spelling (a track's TITLESORT, a book's
	// ALBUMSORT, since a book's title is its album tag, or its TITLESORT when it has no
	// album), "" when none. The store keys the item by it, folded through SortKey, or by
	// the title when there is none.
	TitleSort string
	// IdentityKey is the entity-identity key (see package identity) used to
	// dedup and re-link the item across re-scans. Unique per (Kind, IdentityKey).
	IdentityKey string
	CreatedAt   int64 // unix nanoseconds
	UpdatedAt   int64 // unix nanoseconds
}

// Track is the music subtype of a playable_item (shares its ID). It carries the
// denormalized display columns; normalized artist/album/genre entities are
// resolved and linked alongside during persistence.
type Track struct {
	ItemID int64
	Artist string
	// ArtistSort and ComposerSort are the sort spellings the file (ARTISTSORT,
	// COMPOSERSORT) or an edit states, "" when none. The store keeps the key a sorted
	// list compares beside each: the spelling folded through SortKey, or with none the
	// artist (else the album artist) or the composer.
	ArtistSort string
	Album      string
	// AlbumSort and AlbumArtistSort are the album's and the album artist's stated sort
	// spellings (ALBUMSORT, ALBUMARTISTSORT), "" when none. They order no track: the
	// album, its release group and the album artist derive their own spellings from
	// them.
	AlbumSort       string
	AlbumArtist     string
	AlbumArtistSort string
	Composer        string
	ComposerSort    string
	// Credits are the names under each role no field of the track shows (CreditRoles), a
	// performer's with what they play ("Ann (guitar)"). A role that credits nobody is left out.
	Credits map[ContributorRole][]string
	// CreditText is the one value a file gives a credit read as several names ("Lennon/McCartney").
	// The item keeps it as one name where somebody credited it so.
	CreditText map[ContributorRole]string
	Comment    string
	TrackNo    int
	TrackTotal int
	DiscNo     int
	DiscTotal  int
	Year       int
	Date       string   // the release date Year is of (DateOf), a year, a month or a day
	Genre      string   // joined display of Genres (the denormalized column)
	Genres     []string // individual genres, resolved into item_genre links
	// Artists is the credit list someone stated: a repeated ARTIST frame, or a curated
	// credit. Empty means Artist is the whole credit and the store splits it. A stated
	// list is taken verbatim; only a split one can be overruled by a tagged artist id.
	//
	// Artist keeps the file's raw string, or the stated list joined when there are
	// several and no single raw string exists. Rewriting a scanned credit beyond that
	// would change artist_sort and the organize path, unlike book.author which is
	// rebuilt. Album identity does not read it: see resolveAndLinkEntities.
	Artists     []string
	Compilation bool // multi-artist release; uses the Various Artists layout
	// OwnCompilation says a track with the flag that names no album artist is of one artist's best-of, as
	// every such track of its album is by them, and is filed under that artist and not under Various
	// Artists. CompilationArtist is whose it is where the track's own credit goes on from that name
	// ("Prince" for "Prince & The Revolution"), empty where they are its first artist. The store works
	// both out; what a caller sets is not read.
	OwnCompilation    bool
	CompilationArtist string
	ISRC              string
	// BPM is the stated tempo, a whole number (see Tags.BPM). 0 means the file did
	// not state one.
	BPM      int
	Advisory Advisory

	// AlbumArtists is the album credit's list, as Artists is the performing credit's. The
	// first of them anchors the album, so a file stating one more files with the rest.
	AlbumArtists []string

	// External identifiers anchor MBID-first entity identity and enrichment
	// lookups. MBID is the recording id (kept for back-compat); the
	// release/release-group/artist ids populate the matching entity rows.
	MBID             string // MusicBrainz recording id
	MBReleaseID      string
	MBReleaseGroupID string
	MBArtistIDs      []string // see Tags.MBArtistIDs
	MBAlbumArtistIDs []string

	// What the file states of its edition and of when the work first came out. Its album
	// takes the first five from what most of its tracks state, and the album's release
	// group the last. Media and Country describe the edition rather than name it, and are
	// what the enrichment release matcher falls back to when no identifier was printed.
	Barcode       string
	Label         string // every label stated (EditionValues)
	CatalogNumber string // likewise
	Media         string // the medium the track is on, which an item edit sets
	Country       string
	OriginalDate  string // a year, a month or a day (ValidPartialDate)
}

// ItemFile is an edge from a logical item to a backing file. The offsets support a
// single file holding multiple items, as a single-file album rip carved into virtual
// tracks does; they are CD frames (75/sec), the unit the .cue that carved them is
// written in, and 0 for a whole-file edge.
type ItemFile struct {
	ItemID      int64
	FileID      int64
	Role        string // "primary" for the main audio file
	Position    int
	StartFrames int64
	EndFrames   int64
}

// Tags is metadata read from a file's tags, with filename-derived values as a
// fallback. It is the boundary type between metadata readers and the rest of the
// engine. The WaxLabel adapter populates it for every format without decoding
// PCM.
type Tags struct {
	Title       string
	Artist      string   // primary credited artist (display)
	Artists     []string // all credited artists, primary first
	AlbumArtist string
	Album       string
	Composer    string
	Credits     map[ContributorRole][]string // see Track.Credits
	CreditText  map[ContributorRole]string   // see Track.CreditText
	Comment     string
	TrackNo     int
	TrackTotal  int
	DiscNo      int
	DiscTotal   int
	Year        int
	Date        string   // the date Year is of, a year, a month or a day (LeadingDate)
	Genre       string   // joined display of Genres
	Genres      []string // split genres, normalized into entities downstream
	Compilation bool
	ISRC        string
	// BPM is the stated tempo as a whole number. Text formats store whatever a tagger
	// wrote, fractions included, so the reader rounds to nearest on the way in and the
	// catalog holds one number per track whatever the file's format. 0 means the file
	// stated nothing usable.
	BPM      int
	Advisory Advisory // of ITUNESADVISORY, an MP4's rtng atom (AdvisoryOfTag)

	// AlbumArtists are the album artists of a file stating several, AlbumArtist the first.
	AlbumArtists []string

	// What the file states of its edition. Label and CatalogNumber hold every value it
	// states (EditionValues). Media is the physical medium (MEDIA/TMED) and Country the
	// release country (RELEASECOUNTRY); both describe the edition without naming it.
	// OriginalDate is the finest date under ORIGINALDATE (MostPreciseDate).
	Barcode       string
	Label         string
	CatalogNumber string
	Media         string
	Country       string
	OriginalDate  string
	// YearUnstated says that no tag gives the release's date, and Date and Year are the original
	// date's.
	YearUnstated bool

	// Sort spellings from tags. Each orders what it spells (see PlayableItem.TitleSort
	// and Track.AlbumSort), and fills an empty display field when the file states the
	// spelling alone (meta.DisplayFallbacks).
	ArtistSort      string
	AlbumSort       string
	AlbumArtistSort string
	ComposerSort    string
	TitleSort       string

	// External identifiers (MBID-first identity + enrichment fast-path).
	MBID             string // MusicBrainz recording id
	MBReleaseID      string
	MBReleaseGroupID string
	// The artist ids the file lists for the credit, in tag order. Plural because a
	// joint credit ("Jay-Z feat. Alicia Keys") carries one id per artist while the
	// credit resolves to a single artist entity named for the whole string, so no
	// single id describes that entity. Entity resolution takes an id only when there
	// is exactly one; see SoleMBID.
	MBArtistIDs      []string
	MBAlbumArtistIDs []string

	// Audio properties, read from the container without decoding PCM.
	Container  string
	Codec      string
	DurationMS int64
	Bitrate    int
	SampleRate int
	Channels   int
	BitDepth   int

	// BookSignal is what the file's own tags say about it being an audiobook. The
	// scanner decides the kind (scan.EffectiveKind), and the fields below hold for a
	// file it catalogs as a book once meta.PromoteBookFields has run: the reader fills
	// only Description, NarratorRaw, PublisherRaw and Grouping, so a file decided to be a
	// track keeps its book-owned keys (ASIN, SUBTITLE...) as custom tags. Edition disambiguates an
	// abridged release from the same title's unabridged one. Abridged is nil when the
	// tags do not say.
	BookSignal   BookSignal
	NarratorRaw  string // the NARRATOR tag, before a book falls back to the composer
	PublisherRaw string // the first LABEL, which is a book's publisher
	Grouping     string // the GROUPING tag, which carries a book's series
	Subtitle     string
	Narrators    []string
	Series       string
	SeriesSeq    string
	Publisher    string
	ASIN         string
	ISBN         string
	Edition      string
	Abridged     *bool
	Description  string

	// Chapters are the file's embedded navigation chapters (M4B Nero/QuickTime,
	// Matroska, MP3 CHAP), file-relative, in file order. Empty for music.
	Chapters []Chapter

	// Custom holds the tag frames WaxBin's typed model does not map (keyed by canonical
	// uppercase tag key), so they are preserved on scan and searchable rather than
	// dropped. The reserved keys WaxBin owns elsewhere are excluded (see IsReservedTagKey).
	Custom map[string][]string

	// Acquisition is origin provenance carried by the file's own tags, when it has
	// any. It does not feed Year; see TagAcquisition for why.
	Acquisition TagAcquisition
}

// BookSignal is what a file's tags say about it being an audiobook, weakest first.
type BookSignal int

const (
	// NoBookSignal: nothing in the tags names an audiobook.
	NoBookSignal BookSignal = iota
	// BookGenreSignal: an audiobook genre. It names what one file holds, so it makes
	// that file a book without pulling the rest of its folder in.
	BookGenreSignal
	// BookTagSignal: an .m4b name, an audiobook media type (MEDIATYPE 2, iTunes stik)
	// or a narrator credit.
	BookTagSignal
)

// MaxBPM is the largest tempo the catalog stores. It is the MP4 tmpo atom's two-byte
// ceiling, which is the tightest of the formats WaxBin writes, so a value the edit
// surface accepts is one every backing file can hold. It lives here rather than in the
// tag adapter because the store enforces it and must not depend on the tag library;
// meta's TestBPMCeilingMatchesTagLibrary pins the two together.
const MaxBPM = 65535

// TagAcquisition is origin provenance read from a file's own tags, meaning the
// acquisition keys a downloader stamps into what it writes. It is evidence of
// external origin carried by the file itself, as distinct from an acquisition event
// WaxBin performed and recorded.
//
// AcquiredAt does not feed Tags.Year, and must not. Year is the release year of the
// work: it drives the year: query field, the year facet, sort keys, and organize's
// {year} path token. Folding an acquisition date in would catalog a 1975 album
// downloaded in 2019 as year=2019, corrupting the facet and the on-disk layout with it.
type TagAcquisition struct {
	SourceURL  string
	SourceID   string
	AcquiredAt int64 // unix nanoseconds; 0 when absent or unparseable
}

// Present reports whether the tags claim an external origin. It requires a URL or an
// ID. A bare ACQUISITION_DATE is not such a claim, since a local rip can carry one,
// so on its own it must never flip an item off source:local.
func (a TagAcquisition) Present() bool {
	return a.SourceURL != "" || a.SourceID != ""
}

// TagWriteWarning is one non-fatal condition reported by an on-disk tag write,
// projected out of the tag library's own warning vocabulary so the model stays
// independent of it. Key is the canonical tag key the warning concerns, or "" for a
// warning that names no specific key. Message is pre-sanitized for display.
//
// Unrepresented marks the subset that means the write was lossy: it succeeded, but
// the key does not hold what the caller asked for, or the rewrite dropped content
// the file held (a duplicate tag block, an unreadable tag region), in which case Key
// is usually empty and Message names the loss. It is the only field a consumer should
// branch on. An advisory warning, such as a benign format note, carries
// Unrepresented=false and must not gate anything.
type TagWriteWarning struct {
	Key           string
	Code          string
	Message       string
	Unrepresented bool
}

// ItemView is the denormalized read shape returned by queries: a playable_item
// joined with its subtype and primary file. It is what consumers render.
type ItemView struct {
	PID         PID
	Kind        Kind
	State       ItemState
	Title       string
	Artist      string
	AlbumArtist string
	Album       string
	TrackNo     int
	TrackTotal  int
	DiscNo      int
	DiscTotal   int
	Year        int
	// Date is the release date Year is of, as closely as the file or an edit gives it: a year, a
	// month or a day ("2019", "2019-03", "2019-03-08"), "" for none. The date edit field sets it as
	// it stands here. An episode has none, PubDateNS being its date.
	Date        string
	Genre       string
	Compilation bool // a multi-artist compilation (drives Various Artists layout)
	// OwnCompilation is a flagged track of one artist's best-of, filed under that artist though it states
	// no album artist (Track.OwnCompilation).
	OwnCompilation bool

	// ArchiveReason is what took the item's last file, empty unless State is archived:
	// a trash delete (trash, or purge once no trash entry is left to restore it), a prune
	// or permanent delete, a take-back (taken-back, which importing the audio again undoes), or
	// a root removal (root-removed, which adding the root back and scanning undoes under this
	// pid). It does not decide restorability, which
	// Library.RestorableTrash answers on its own: a book a prune archived can still hold a
	// part trashed before, whose entry brings the book back. An item reading prune,
	// permanent or purge with nothing restorable is gone as far as the catalog knows,
	// though a scan meeting its audio again revives it.
	ArchiveReason ArchiveReason

	// Entity handles: the effective artist, album-artist, album, release-group, podcast
	// and series entity pids, projected so a consumer can group an item view by real
	// identity instead of display text. ArtistPID and AlbumArtistPID resolve a track's
	// artist/album-artist or, for a book, its author; AlbumPID and ReleaseGroupPID are
	// track-only and empty for a book or episode, which are not album members;
	// PodcastPID is the reverse, set only for an episode, and SeriesPID only for a book
	// in a series. Each is empty when the entity is absent, and ReleaseGroupPID is
	// additionally empty for a track whose album has no release group, which is its own
	// state rather than a missing album. Genre is intentionally omitted: an item can
	// carry several, so a single genre pid would be lossy; enumerate genres through the
	// genre facet instead.
	ArtistPID       PID
	AlbumArtistPID  PID
	AlbumPID        PID
	ReleaseGroupPID PID
	PodcastPID      PID
	SeriesPID       PID

	// LibraryPID is the registered root the item's primary file sits under, the library
	// the primary_library query field filters by and the primaryLibrary facet buckets by.
	// A copy in another library does not move it; the library field and facet count the
	// item there as well. It resolves through the file rather than a subtype row, so it
	// is empty only for a fileless item and never because an entity is missing, and an
	// empty value selects what `primary_library isMissing` (and `library isMissing`) and
	// both facets' [No File] bucket select.
	LibraryPID PID

	// External identifiers, projected so a consumer can hand an item to a
	// MusicBrainz-keyed service without a lookup per item. MBID is the item's own id: a
	// recording id for a track, a release id for a book. AlbumMBID is the release the
	// item belongs to, and unlike AlbumPID it is filled for a book too, from that same
	// book.mbid, so a Cover Art Archive consumer need not branch on Kind.
	// ReleaseGroupMBID is track-only; the artist pair follows the same resolution as
	// ArtistPID/AlbumArtistPID, so a book resolves its author.
	//
	// Each is empty when unknown, the common case. Enrichment resolves a release group
	// from its title and artist, but a release only from an identifier the album
	// already carries, so a library enriched rather than tagged carries
	// ReleaseGroupMBID everywhere and AlbumMBID only where a barcode or catalog number
	// pinned one release of the group.
	MBID             string
	ISRC             string
	AlbumMBID        string
	ReleaseGroupMBID string
	ArtistMBID       string
	AlbumArtistMBID  string

	// ArtistSort is the artist's sort spelling as stated, "" when none, for track items.
	ArtistSort string
	// TitleSort is the title's sort spelling as stated (PlayableItem.TitleSort says where a
	// book's comes from), and AlbumSort and AlbumArtistSort a track's album and album-artist
	// spellings, "" when none; the item collates by TitleSort, else its title, and its
	// album and album artist by the spellings their members state (see Track.AlbumSort).
	// The title_sort and album_sort query fields read the keys the item and its album
	// collate by, not these spellings, as composer_sort does, so they hold a key wherever
	// there is a title or an album to fold.
	TitleSort       string
	AlbumSort       string
	AlbumArtistSort string
	// Composer and its sort spelling as stated ("" when none; the composer_sort query
	// field orders by the key folded from it), populated for track items (empty for
	// books/episodes; a book with no NARRATOR takes its composer as the narrator when
	// the scan promotes its book fields, and that is not surfaced here).
	Composer     string
	ComposerSort string
	// BPM is the track's stated tempo, whole (see Tags.BPM), and 0 for an item that
	// states none or is not a track.
	BPM int
	// Media is the medium the track is on ("CD", "DVD"), "" for one that states none. An
	// album has its tracks' (read.EntityInfo.Media).
	Media string
	// Label, CatalogNumber, Barcode and Country are what the track's own file, or an edit of the
	// track, says of the edition. They can differ from its album's (read.EntityInfo), which is what
	// most of its tracks say. Label and CatalogNumber hold each value, joined with "; ".
	Label, CatalogNumber, Barcode, Country string
	// OriginalDate is when the track's release group first came out, a year, a month or a
	// day, "" where nothing says: a remaster's Year is its own. The original_date query
	// field has the item's year stand in for one that is missing.
	OriginalDate string
	// DurationMS is how long the item plays: a cue track its window, a trimmed track its
	// trim, and a book all its parts. FileDurationMS leaves the trim out, so it is a trimmed
	// track's whole file and DurationMS for anything else. A ref to the track and an M3U
	// carry it, since another player knows of no trim.
	DurationMS     int64
	FileDurationMS int64

	// Audiobook fields, populated for book items (empty for tracks). Author maps
	// onto Artist for the shared read/organize paths; these carry the extras the
	// audiobook layout and detail view need. AuthorSort is the author's sort spelling
	// as stated, like ComposerSort.
	AuthorSort string
	Narrator   string
	Series     string
	SeriesSeq  string
	Subtitle   string
	ASIN       string
	Edition    string
	// PartTotal is the number of parts the book's primary file says it has (its
	// TRACKTOTAL), 0 when it states none; organize pads part numbers to it.
	PartTotal int

	// Podcast/episode fields, populated only for episode items. Album and Artist
	// carry the podcast title through the shared view; these fields hold the
	// episode-specific values used by layouts and detail views.
	//
	// PodcastExplicit is the show's advisory flag, beside the episode's own (Explicit). The
	// two are independent: a feed may mark itself explicit at the channel level and
	// leave every episode unmarked. Use AdvisoryFlagged rather than either alone.
	Season    int
	PubDateNS int64 // publication time, unix nanoseconds (0 when undated)
	// PubDatePrecision is how closely that time is known (FormatPubDate shows it).
	PubDatePrecision DatePrecision
	PodcastExplicit  bool

	// Advisory is what the item itself says of its words, a track or an episode, "" for a book
	// and for one that says nothing, and Explicit is true where that is AdvisoryExplicit. An
	// episode is explicit or says nothing.
	Advisory Advisory
	Explicit bool

	// Source is the item's acquisition origin (local/rss/youtube/manual). A locally
	// scanned item has no acquisition row and reads back as "local"; an acquired item
	// carries the source type used at ingest. Queries can filter on this field.
	Source SourceType

	// Virtual reports that this item is a virtual track carved out of a shared
	// single-file album rip by a .cue sheet: it plays only a window within the backing
	// file rather than the whole file.
	//
	// The window carries two coordinate systems with different jobs. StartFrames/
	// EndFrames are CD frames (75/sec), the cue sheet's own unit and what is stored:
	// they are the track's content identity, exact to the sample at the CD and hi-res
	// rates (see FramesPerSecond). StartMS/EndMS are the same window in milliseconds,
	// derived through FramesToMS for display and for a player's seek. Read FramesToMS
	// before combining the millisecond pair with anything: each field rounds
	// independently, so the arithmetic across them does not close.
	//
	// All four are 0 for a whole-file item (Virtual is false) that is not Trimmed. EndFrames
	// (and so EndMS) is 0 when the window runs to the end of the file.
	Virtual     bool
	StartFrames int64
	EndFrames   int64
	StartMS     int64
	EndMS       int64
	// Trimmed reports a start and an end somebody gave the track inside a file it has to
	// itself (Library.SetTrim), in StartMS and EndMS, which hold them as given. An EndMS of 0
	// is the file's end. Virtual and the frame pair stay unset.
	Trimmed bool

	FilePID PID
	Path    []byte // raw bytes of the primary file path
	// SampleRate is the backing file's sample rate in Hz as its header declares it, 0
	// when the header did not. A player converts the frame window to sample offsets
	// with it. Placing the window on a waveform takes the peaks row's own rate instead
	// (PeaksData.SampleRate), the decoded one the buckets were built at.
	SampleRate  int
	DisplayPath string
	Container   string
	Codec       string
	// FileSize (bytes) and Bitrate (kilobits per second) are the primary file's, like the
	// rest of this group: every track of a cue rip reads the shared file's, and a book its
	// primary part's (ItemFiles lists each file's). Both are 0 for a fileless item.
	FileSize int64
	Bitrate  int

	// CreatedAt is when the item entered the catalog, unix nanoseconds: the added field.
	CreatedAt int64
}

// ItemFilter admits the items a caller may hold, scoping a resolution to them; a nil one
// admits every item.
type ItemFilter func(*ItemView) bool

// Admit keeps the items f admits, every item when f is nil.
func (f ItemFilter) Admit(items []*ItemView) []*ItemView {
	if f == nil {
		return items
	}
	var out []*ItemView
	for _, v := range items {
		if f(v) {
			out = append(out, v)
		}
	}
	return out
}

// AdvisoryFlagged reports whether the item carries an explicit advisory flag from
// either source: its own, or its show's. The two are independent, since a feed may
// mark itself explicit at the channel level and leave every episode unmarked, so a
// restricted caller must consult both. A track answers by its own (Advisory), and a book,
// which has none, is always false. The receiver is a pointer to match the read path, which
// carries *ItemView; a value receiver would copy the whole view to read two bools.
func (v *ItemView) AdvisoryFlagged() bool { return v.Explicit || v.PodcastExplicit }

// ArtRef is the reference the item's cover is asked for under: the episode slot for an
// episode, the track slot for a track or a book. ResolveArt and ArtFronts take it.
func (v *ItemView) ArtRef() EntityRef {
	if v.Kind == KindEpisode {
		return EntityRef{Type: ArtEpisode, PID: v.PID}
	}
	return EntityRef{Type: ArtTrack, PID: v.PID}
}

// FramesPerSecond is the CD frame rate: a frame is 1/75 s, the disc's own addressing
// quantum and the unit every MM:SS:FF in a .cue sheet is written in. It is a fixed
// property of the CD format, not a tunable.
//
// It is the reason a window is stored in frames at all: the CD and hi-res families
// divide by 75 exactly (44100/75 = 588, 48000/75 = 640, and likewise their
// multiples), so a frame converts to a sample with no rounding, while a millisecond
// quantizes 50 of every 75 frames away. A rate that does not (32000 is one) converts
// as frames*rate/75, multiplied first, which keeps the error under one sample.
const FramesPerSecond = 75

// FramesToMS converts CD frames to milliseconds for display and for a player's seek.
// It is lossy by construction: only frames divisible by 3 land on a whole
// millisecond. Never convert back. A span is content identity and a millisecond is
// not precise enough to carry one.
//
// Every millisecond field derived through it is rounded independently, so arithmetic
// across them does not close: a 1-frame to 3-frame window reports StartMS 13, EndMS
// 40, and DurationMS 26, and 13 + 26 is not 40. Read them; don't combine them.
func FramesToMS(frames int64) int64 { return frames * 1000 / FramesPerSecond }

// Change is one row of the change_log: the single delta vocabulary consumers
// tail to keep their caches current.
type Change struct {
	Seq        int64
	TS         int64 // unix nanoseconds
	EntityType string
	EntityPID  PID
	Op         ChangeOp
	// LibraryPID is where an item or file sits once the change is applied, as the
	// transaction that wrote the row left it: a file's library, and for an item the value
	// ItemView.LibraryPID reads (its primary file's library, which the primary_library
	// field filters by; empty for a fileless item). It is empty for a delete and for every
	// other entity. A consumer placing items per library reads it here rather than off
	// the item, which may have moved again since.
	LibraryPID PID
	// MergedInto is set on a delete whose row went into another of its type rather than
	// away: a merge's loser names its survivor, an item another took in (a copy or a rip
	// folding it, ScanItemResult.Absorbed) names that item, and an item pid another row
	// carries on under (a rip's opening track taking the whole file's, a rebuild's stamp)
	// names that pid. The one named can merge on in a later row, whose delete names where it
	// went in turn. Empty on every other row.
	MergedInto PID
}

// ChangeCatalog is the EntityType of the row a maintenance hand-off appends, with no
// EntityPID, as the last step of reopening a catalog that is not the one it suspended:
// another file at the path, as after a restore, or a feed that no longer runs on from
// where it stopped. The whole catalog may have changed underneath a consumer, so on
// reading it a consumer drops everything it derived, reloads, and resumes from the
// row's Seq. When the new log is at least as long as the consumer's cursor, the rows
// before it describe the new catalog, so a consumer that reloads per row stays correct
// until it reaches this one. A hand-off that reopens the same catalog appends none; its
// feed simply runs on.
const ChangeCatalog = "catalog"
