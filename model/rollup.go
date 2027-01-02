package model

// RollupSettle counts the entities a SettleRollups call recomputed, by kind: an album
// settles its year, credit and values, the others their rollups, a release group its original date
// too, and an album, a release group and an artist their derived sort spellings.
type RollupSettle struct {
	Artists       int
	ReleaseGroups int
	Genres        int
	Albums        int
}

// RefreshReport counts what a RefreshRollups rewrote, each from the drift check that
// reports it, so the report and the check cannot disagree: the flagged tracks it filed under their own
// artist or back under Various Artists (Compilations), the artists, release groups
// and genres whose rollups were not their recompute, the books whose total duration or
// ISBN key had drifted, the albums and items whose year moved, the albums whose album artist did
// (AlbumCredits) and those whose label, barcode, catalog number, country or medium did
// (AlbumValues), the release groups whose original date did, and the static playlists renumbered.
type RefreshReport struct {
	Compilations  int
	Artists       int
	ReleaseGroups int
	Genres        int
	BookDurations int
	ISBNKeys      int
	AlbumYears    int
	AlbumCredits  int
	AlbumValues   int
	OriginalDates int
	// Composers counts the tracks whose composers, kept one to a row beside their text, it
	// rewrote.
	Composers    int
	ReleaseYears int
	// Covers counts the items whose cover from disk it settled to the one their files
	// state.
	Covers             int
	PlaylistsCompacted int
	// SortSpellings counts the albums, release groups and artists whose derived sort
	// spelling it rewrote, and SortSpellingKeys the ones whose sort key it moved, which
	// leaves out a spelling under a curated sort, since that sort holds the key.
	SortSpellings    int
	SortSpellingKeys int
}
