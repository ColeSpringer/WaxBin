package model

// GenreFacet distinguishes the two uses of the shared genre entity. Mood uses
// the same table shape as genre, even when a catalog only contains genre rows.
type GenreFacet string

const (
	FacetGenre GenreFacet = "genre"
	FacetMood  GenreFacet = "mood"
)

// Artist is a normalized performer entity. Artists are resolved by MatchKey
// unless metadata supplies stronger external identifiers.
type Artist struct {
	ID       int64
	PID      PID
	Name     string // canonical display casing
	SortKey  string
	MatchKey string
	MBID     string
}

// ReleaseGroup is the album abstraction for browse: it groups the editions of
// one work above the concrete album/release.
type ReleaseGroup struct {
	ID              int64
	PID             PID
	Title           string
	SortKey         string
	PrimaryArtistID int64
	MBID            string
	Type            string // album|ep|single|compilation|audiobook
	MatchKey        string
}

// Album is a concrete release/edition under a ReleaseGroup.
type Album struct {
	ID             int64
	PID            PID
	ReleaseGroupID int64
	Title          string
	SortKey        string
	Year           int
	DiscTotal      int
	MBID           string
	// Release identifiers: what somebody set through the entity-curation surface, else what
	// most of the album's files state, else what enrichment found.
	//
	// Media and Country describe the edition rather than naming it, and like Barcode hold
	// whatever the tags said: "2xCD", "CD, Album, Reissue", "US & Europe". Only an edit
	// normalizes, and only Country has a normalizer.
	Barcode       string // release barcode (UPC/EAN)
	Label         string // every record label (EditionValues)
	CatalogNumber string // every catalog number, likewise
	Media         string // each physical medium in disc order, e.g. "CD; DVD"
	Country       string // release country, e.g. "GB"
	MatchKey      string
}

// Genre is a normalized genre-or-mood entity. The Facet field selects which;
// MatchKey (not Name) carries uniqueness within a facet.
type Genre struct {
	ID       int64
	PID      PID
	Facet    GenreFacet
	Name     string // canonical display, e.g. "Hip-Hop"
	MatchKey string // normalized, e.g. "hip hop"
	SortKey  string
}

// ArtistRollup is the maintained catalog-structural summary for an artist.
type ArtistRollup struct {
	ArtistID          int64
	ReleaseGroupCount int
	TrackCount        int
	TotalDurationMS   int64
	UpdatedAt         int64
}
