package model

// Book is the audiobook subtype of a playable_item (shares its ID). Like Track it
// carries denormalized display columns; normalized author/narrator artists and the
// series entity are resolved and linked alongside during persistence. A book is
// backed by one file (single-file M4B) or many (one part per file).
type Book struct {
	ItemID      int64
	Subtitle    string
	Author      string   // primary author display
	AuthorSort  string   // the primary author's sort spelling as stated, "" when none
	Authors     []string // all authors, primary first (role=author contributors)
	AuthorMBIDs []string // the MusicBrainz ids a file lists beside its authors, set for a scan alone
	Narrators   []string // narrators (role=narrator contributors)
	Narrator    string   // joined narrator display
	Translators []string
	Editors     []string
	Series      string // series name (display)
	SeriesSeq   string // decimal/string sequence within the series ("1", "1.5")
	Year        int
	Date        string // the release date Year is of (DateOf), a year, a month or a day
	Publisher   string
	ASIN        string // Audible identifier
	ISBN        string
	Edition     string
	MBID        string // MusicBrainz release id, when known
	// Abridged is the abridged/unabridged flag: nil when unknown, else true for an
	// abridged edition. A pointer so "unknown" is distinct from "unabridged".
	Abridged    *bool
	Description string
	Genres      []string // resolved into item_genre links, like a track's
	Genre       string   // joined display of Genres (the denormalized column)
	// TrackTotal is the number of parts the primary file's TRACKTOTAL says the book has,
	// 0 when it states none. Organize pads part numbers to it.
	TrackTotal int
}

// Series groups the books of one set, the album abstraction for audiobooks. Books
// order within a series by their decimal/string sequence (Book.SeriesSeq).
type Series struct {
	ID       int64
	PID      PID
	Name     string
	SortKey  string
	MatchKey string
	MBID     string
}

// ContributorRole tags a person's credited role on an item. One role-tagged
// relation serves audiobooks (author/narrator/...) and, later, music credits.
type ContributorRole string

const (
	RoleAuthor     ContributorRole = "author"
	RoleNarrator   ContributorRole = "narrator"
	RoleTranslator ContributorRole = "translator"
	RoleEditor     ContributorRole = "editor"
)

// Contributor is one person credited on an item with a role. The person is an
// artist entity, so authors and narrators get the same dedup, sort keys, and
// browse machinery as performers.
type Contributor struct {
	// ArtistPID is empty for a composer the catalog has no artist of, since a scan keeps
	// composers as text (CreditRoles). Name is then as the file spells it.
	ArtistPID PID
	Name      string
	Role      ContributorRole
	Position  int
	// Instruments is what a performer played or sang on the track, "guitar, lead vocals", empty
	// where the credit does not say and for every other role.
	Instruments string
}

// Credited is the contributor as a credit edit names one: a performer with what they play,
// "Ann (guitar, lead vocals)".
func (c Contributor) Credited() string {
	if c.Instruments == "" {
		return c.Name
	}
	return c.Name + " (" + c.Instruments + ")"
}

// Chapter is a navigation point within a book. It carries two coordinate systems:
// FileStartMS/FileEndMS are offsets within FilePID's file (what is stored), and
// StartMS/EndMS are book-timeline offsets from the start of the whole book (what a
// consumer resumes against). The read path fills the book-timeline pair by
// accumulating the durations of the parts before this chapter's file; on the scan
// input path only the file-relative pair and Title are set. An end of 0 means
// "until the next chapter or the end of the file".
//
// SetChapters (user curation) takes the book-timeline pair as its input, the
// same coordinates Chapters returns, and derives the file-relative pair itself,
// so a multi-file book is curated as one flat timeline.
type Chapter struct {
	Position    int // book-timeline order, 0-based (assigned on read)
	Title       string
	StartMS     int64 // book-timeline offset (read; input to SetChapters)
	EndMS       int64 // book-timeline end offset, 0 if open-ended (read; input to SetChapters)
	FilePID     PID   // the file backing this chapter; empty for an episode's feed chapters with no download
	FileStartMS int64 // offset within FilePID's file (stored)
	FileEndMS   int64 // end offset within FilePID's file, 0 if open-ended (stored)
}

// BookDetail is the full read shape for one book: the item view plus its
// contributors, series placement, and chapter list with book-timeline offsets and
// the total (summed-across-parts) duration.
type BookDetail struct {
	Item            *ItemView
	Subtitle        string
	Authors         []string
	Narrators       []string
	Translators     []string
	Editors         []string
	Series          string
	SeriesPID       PID
	SeriesSeq       string
	Publisher       string
	ASIN            string
	ISBN            string
	Edition         string
	Abridged        *bool
	Description     string
	Contributors    []Contributor
	Chapters        []Chapter
	Files           []BookPart // backing files in reading order
	TotalDurationMS int64
	// IdentityHeld says a host assigned the primary part to the book, so a scan keeps the
	// book's title, author and identifiers as the catalog holds them, with no lock row.
	IdentityHeld bool
}

// BookPart is one backing file of a multi-file book, in reading order. DurationMS is the
// file's measured length; StartMS is where the part starts on the book's timeline and
// EffectiveMS how far it advances it: the measured length, or how far the part's chapters
// run when they pass it (a file whose chapters overrun its audio), so each part starts
// where the one before it ends and the lengths sum to the book's total.
type BookPart struct {
	FilePID     PID
	DisplayPath string
	Position    int
	DurationMS  int64
	StartMS     int64
	EffectiveMS int64
	// Assigned says the part's audio is assigned to the book (ItemFileRef.Assigned).
	Assigned bool
}
