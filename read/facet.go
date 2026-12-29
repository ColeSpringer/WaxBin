package read

import "github.com/colespringer/waxbin/model"

// Bucket is one group of a faceted aggregation: a key, a human display label,
// and the count of matching items. An entity-keyed dimension also carries the
// entity's public id so a consumer can drill in.
type Bucket struct {
	Key       string // stable machine key (entity pid, year, or kind)
	Display   string // human label; a canonical sentinel when IsUnknown
	Count     int    // matching items in this bucket
	IsUnknown bool   // the dimension was absent (mapped to a sentinel)
	// EntityPID is the bucket's entity pid on the entity-keyed dimensions
	// (genre, artist, creditArtist, albumArtist, album, releaseGroup, library,
	// primaryLibrary, podcast, playlist, series, author, narrator) and "" on the rest,
	// including the unknown bucket of a dimension that has one.
	//
	// It is a pid, not a typed handle, so the dimension is what says how to resolve
	// it. Most pair with an EntityKind and read back through EntityByPID or
	// EntityByPIDs; four do not. library's and primaryLibrary's pid is a
	// model.Library, podcast's reads back through PodcastByPID, and playlist's through
	// PlaylistByPID or PlaylistItems. EntityKind deliberately covers none of the four,
	// so a consumer walking buckets generically has to switch on GroupBy rather than
	// assume every EntityPID is an EntityByPID argument.
	EntityPID model.PID
	// ArtHash is the front cover the bucket's entity resolves to, as EntityInfo.ArtHash
	// is, on the dimensions GroupBy.ArtEntity names. Empty on the rest, on an unknown
	// bucket, and for an entity that resolves no cover.
	ArtHash string
	// Album is what a list of albums is ordered and labelled by, on the album dimension; nil on
	// every other one and on the bucket of items with no album.
	Album *AlbumBucket
}

// AlbumBucket is what an album's bucket carries beside its count.
type AlbumBucket struct {
	// AddedNS is when the latest of the items the bucket counts was added (the added field), so
	// a query kept to one library says nothing of a song in another.
	AddedNS int64
	// The rest is the album's own, as EntityInfo gives it.
	Year         int
	OriginalDate string
	AlbumArtist  string
	AlbumArtists []CreditedArtist
}

// FacetResult is the grouped, counted answer for one Query and dimension.
type FacetResult struct {
	GroupBy GroupBy
	Buckets []Bucket
}

// FacetOrder selects how a facet's buckets are ordered. The empty value means
// FacetOrderLabel, so a caller that does not care passes "" and gets the canonical
// order.
type FacetOrder string

const (
	// FacetOrderLabel is canonical collation order: the dimension's sort key, then
	// its display label, with the unknown bucket last. It is the default.
	FacetOrderLabel FacetOrder = "label"
	// FacetOrderCount is biggest bucket first, ties broken in collation order so the
	// result is deterministic. Paired with a limit it is the "top N artists" shelf.
	FacetOrderCount FacetOrder = "count"
)

// Valid reports whether o is a known facet order. The empty string is valid and
// means FacetOrderLabel.
func (o FacetOrder) Valid() bool {
	switch o {
	case "", FacetOrderLabel, FacetOrderCount:
		return true
	default:
		return false
	}
}

// TagGroupKey reports whether g is a custom-tag faceting dimension ("tag.<KEY>") and,
// if so, returns the canonical tag key to group by. It is the discovery/validation
// point shared by GroupBy.Valid and the store's facet spec: a reserved or malformed
// key is rejected (ok=false), keeping the same fail-closed barrier the query resolver
// uses. Tag keys are open-ended (discovered via TagKeys), so they are not enumerated
// in GroupBys the way the fixed dimensions are.
func TagGroupKey(g GroupBy) (string, bool) {
	raw, ok := model.CutTagPrefix(string(g))
	if !ok {
		return "", false
	}
	canon, ok := model.CanonicalTagKey(raw)
	if !ok || model.IsReservedTagKey(canon) {
		return "", false
	}
	return canon, true
}

// TagKeyCount is one custom-tag key and the number of distinct items carrying it. It
// answers "which tag.<KEY> browse dimensions exist" for a consumer building tag facets.
type TagKeyCount struct {
	Key   string `json:"key"`
	Count int    `json:"count"`
}
