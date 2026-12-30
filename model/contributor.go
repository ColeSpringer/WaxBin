package model

import "slices"

// Music contributor roles. These credit the people behind a track beyond its
// performing artist: the composer, the producer, and so on. They share the
// role-tagged item_contributor relation with the audiobook roles (author/narrator/
// translator/editor, defined alongside Book), so a credited person is an artist
// entity with the same dedup and browse machinery. Each maps to a canonical tag key
// (meta.RoleTagKey), which a scan reads the credit from and a write-back puts it in.
const (
	// RoleArtist is the track's performing credit, one row per artist the credit
	// names. It is distinct from RolePerformer, which says who played what on the
	// track (Contributor.Instruments) and comes from the PERFORMER tag.
	RoleArtist ContributorRole = "artist"
	// RoleAlbumArtist is the credit of the album a track is on, one row per artist its
	// album artist names, written by the scanner. A track naming no album artist has none.
	RoleAlbumArtist ContributorRole = "album_artist"

	RoleComposer  ContributorRole = "composer"
	RoleLyricist  ContributorRole = "lyricist"
	RoleConductor ContributorRole = "conductor"
	RolePerformer ContributorRole = "performer"
	RoleRemixer   ContributorRole = "remixer"
	RoleProducer  ContributorRole = "producer"
	RoleEngineer  ContributorRole = "engineer"
	RoleMixer     ContributorRole = "mixer"
	RoleArranger  ContributorRole = "arranger"
	RoleWriter    ContributorRole = "writer"
	RoleDJMixer   ContributorRole = "djmixer"
)

// creditRoles are the roles of a track that no field of its own shows, in the order a file's
// tags are read.
var creditRoles = []ContributorRole{
	RoleLyricist, RoleWriter, RoleArranger, RoleConductor, RolePerformer, RoleProducer, RoleEngineer,
	RoleMixer, RoleDJMixer, RoleRemixer,
}

// CreditRoles returns the roles of a track that no field of its own shows, whose credit is all
// there is of them (Track.Credits). The composer is not one, since a scan keeps a track's composers
// as text: one tag often holds several no reading takes apart ("Taylor Swift, Max Martin &
// Shellback"), and an artist made of each would be nobody's.
func CreditRoles() []ContributorRole { return slices.Clone(creditRoles) }

// CrewRoles returns the roles of the people behind a track, who wrote, played and made it, beside
// the artists it is by: CreditRoles and the composer.
func CrewRoles() []ContributorRole { return append(CreditRoles(), RoleComposer) }

// musicRoles is the set of contributor roles that apply to a music track.
var musicRoles = func() map[ContributorRole]bool {
	out := map[ContributorRole]bool{RoleArtist: true, RoleAlbumArtist: true}
	for _, r := range CrewRoles() {
		out[r] = true
	}
	return out
}()

// bookRoles is the set of contributor roles that apply to an audiobook.
var bookRoles = map[ContributorRole]bool{
	RoleAuthor: true, RoleNarrator: true, RoleTranslator: true, RoleEditor: true,
}

// IsMusicRole reports whether r is a music-track contributor role.
func IsMusicRole(r ContributorRole) bool { return musicRoles[r] }

// IsCreditRole reports whether r is one of CreditRoles.
func IsCreditRole(r ContributorRole) bool { return slices.Contains(creditRoles, r) }

// IsBookRole reports whether r is an audiobook contributor role.
func IsBookRole(r ContributorRole) bool { return bookRoles[r] }

// Valid reports whether r is a known contributor role (music or book).
func (r ContributorRole) Valid() bool { return musicRoles[r] || bookRoles[r] }

// RoleValidForKind reports whether the role applies to the given item kind: music
// roles to tracks, book roles to books.
func RoleValidForKind(r ContributorRole, kind Kind) bool {
	switch kind {
	case KindTrack:
		return IsMusicRole(r)
	case KindBook:
		return IsBookRole(r)
	default:
		return false
	}
}

// CreditField is the field name a role's provenance/lock row uses: "credit.<role>"
// (for example "credit.producer"). It keeps credit locks in the item-scoped
// field_provenance table alongside the scalar fields, namespaced so they never
// collide with a scalar field name.
func CreditField(r ContributorRole) string { return "credit." + string(r) }

// CreditWritable reports whether a tag write-back can carry a role's credit into a file:
// every music role has a tag, and of a book's roles the author and narrator do, the two a
// scan reads back. A book's translator and editor stay in the catalog.
func CreditWritable(r ContributorRole) bool {
	return IsMusicRole(r) || r == RoleAuthor || r == RoleNarrator
}
