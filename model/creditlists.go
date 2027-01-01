package model

// CreditArtist is an artist a credit names, as the catalog knows them.
type CreditArtist struct {
	Name string // as the credit spells it
	// Keys are the match keys of the names the artist goes by, its own and those a merge or a
	// rename left with it, none for a name no artist has.
	Keys []string
	// MBID is the artist's MusicBrainz id. Given says it counts for a file: an edit gave it, or
	// somebody locked the field, on no id too. Found says nobody has confirmed the one there is,
	// which a lookup or a file brought.
	MBID         string
	Given, Found bool
}

// CreditLists is what a file says of the people in its artist or album artist credit, in the
// credit's order.
type CreditLists struct {
	Names []string // the credit, as a scan reads it
	IDs   []string // the MusicBrainz ids beside it, "" for one the catalog gave up since
	Each  []string // the names one by one, under CreditListTagKey
}

// CreditListTagKey is the custom tag in which a file names the people of a credit, "artist" or
// "album_artist", one by one: ARTISTS, which Picard writes, and beets' ALBUMARTISTS. Players
// that know them read them ahead of the credit. It is "" for another field.
func CreditListTagKey(field string) string {
	switch field {
	case "artist":
		return "ARTISTS"
	case "album_artist":
		return "ALBUMARTISTS"
	}
	return ""
}

// OtherCredit is the one of a file's two artist credits that field, "artist" or "album_artist",
// is not.
func OtherCredit(field string) string {
	if field == "artist" {
		return "album_artist"
	}
	return "artist"
}

// CreditWrite is what a tag write did to the lists of one credit, "artist" or "album_artist".
type CreditWrite struct {
	Field   string
	Was, Is CreditLists
	// Relisted says the credit stayed and its ids were made again for an artist's own, which the
	// file is no authority on.
	Relisted bool
	// Lacks are the people of the credit whose known id the list does not have, and Without the
	// ones who kept it out for having none that counts: a file lists one for everybody it credits
	// or none. Found are those of Without the catalog has an unconfirmed id of (CreditArtist.Found).
	Lacks, Without, Found []string
}

// FileCredits is what the catalog remembers of the lists beside a file's credits that the file
// no longer says.
type FileCredits struct {
	// Taken is what tag writes took off each credit, "artist" and "album_artist", the last
	// first, until the file is changed by another program.
	Taken map[string][]CreditLists
	// GaveUp are ids the file still listed when the catalog took them from their artist.
	GaveUp []string
}
