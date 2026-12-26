package model

// MergeEntity names an entity type that supports the merge primitive. Two rows
// that heuristic identity kept apart (say "Beatles" vs "The Beatles", or two
// release-groups that late enrichment resolves to one MBID) collapse onto a
// single survivor, which keeps its PID (identity is assigned once; see the
// identity subsystem). The survivor's children (tracks, albums, books, item_genre
// links, contributor credits) are re-pointed onto it, so their play_state and
// provenance ride along untouched. Merge unions state by re-parenting the items
// that carry it, never by duplicating an item.
type MergeEntity string

const (
	MergeArtist       MergeEntity = "artist"
	MergeReleaseGroup MergeEntity = "release_group"
	MergeAlbum        MergeEntity = "album"
	MergeGenre        MergeEntity = "genre"
	MergeSeries       MergeEntity = "series"
)

// Valid reports whether m is a mergeable entity type.
func (m MergeEntity) Valid() bool {
	switch m {
	case MergeArtist, MergeReleaseGroup, MergeAlbum, MergeGenre, MergeSeries:
		return true
	default:
		return false
	}
}

// Starrable reports whether the entity type carries per-user star and rating state.
// It is the narrower vocabulary the entity play-state surfaces speak: series merges
// like the rest but holds no art, curation, or state of its own, and nothing asks to
// star one. Widen it if a consumer appears.
func (m MergeEntity) Starrable() bool {
	switch m {
	case MergeArtist, MergeReleaseGroup, MergeAlbum, MergeGenre:
		return true
	default:
		return false
	}
}

// HasMBID reports whether the entity type carries an mbid column the merge
// unions onto the survivor (genre and series have none).
func (m MergeEntity) HasMBID() bool {
	return m == MergeArtist || m == MergeReleaseGroup || m == MergeAlbum
}

// MergeReport summarizes a completed entity merge.
type MergeReport struct {
	EntityType MergeEntity
	Survivor   PID
	Loser      PID
	// Children is the number of first-class child rows (tracks, albums, books, or
	// item_genre links) re-pointed from the loser onto the survivor.
	Children int
	// Folds lists the keys the merge now folds into the survivor (EntityFold.Key), so a
	// file still spelled the loser's way resolves to it.
	Folds []string
}

// EntityMerge is one entity a write merged into another of its type: the row Loser named
// is gone, and Survivor holds what it held, followed through any later merge in the same
// write. A report lists only entities that stood before the write, since a row it made and
// merged away again had a pid no caller could know.
type EntityMerge struct {
	EntityType MergeEntity
	Loser      PID
	Survivor   PID
}

// EntityFold is one key a merge retired, still naming the entity it folded into: a scan
// resolving that key reaches the entity instead of minting the loser the merge did away
// with. Key is what the type's resolver looks up, the match key (a genre's with its facet
// before it, "genre:hip hop"). Name is the spelling the key was read from, for a person to
// recognize, and for an album Folder is the folder its members sat in below the root of
// the library LibraryPID names (both empty when none sat under one).
//
// An album's own key names one folder, so an organize that puts its files in several folds
// the others into it, until the last file there leaves.
type EntityFold struct {
	EntityType MergeEntity
	Key        string
	EntityPID  PID
	EntityName string
	CreatedAt  int64 // unix nanoseconds
	Name       string
	Folder     string
	LibraryPID PID
}

// EntityFoldPage is a page of an entity type's folds in key order. Next is the key to pass
// as the cursor for the following page; it is empty exactly when HasMore is false.
type EntityFoldPage struct {
	Folds   []EntityFold
	Next    string
	HasMore bool
}
