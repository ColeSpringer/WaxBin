package model

import (
	"path"
	"slices"
	"strings"
)

// CoverArtNames are the directory cover-image filenames WaxBin recognizes, in
// priority order. It is the single registry shared by the scanner (which discovers
// covers) and organize (which carries them with a relocated album), so the two
// cannot drift. Matching is case-insensitive against the directory listing, so a
// mixed-case name like "Cover.JPG" is recognized on a case-sensitive filesystem.
var CoverArtNames = []string{
	"cover.jpg", "cover.jpeg", "cover.png", "cover.webp",
	"cover.avif", "cover.heic", "cover.heif",
	"folder.jpg", "folder.jpeg", "folder.png",
	"front.jpg", "front.jpeg", "front.png",
	"album.jpg", "albumart.jpg",
}

// artistPictureNames are the names, less their extension, of the pictures WaxBin reads in an
// artist's folder, by the role each gives the artist and in the order they are taken.
// Lidarr, Kodi and Jellyfin write folder and fanart or backdrop.
var artistPictureNames = map[ArtRole][]string{
	ArtRoleFront:      {"artist", "folder"},
	ArtRoleBackground: {"fanart", "backdrop"},
}

var artistPictureExts = []string{".jpg", ".jpeg", ".png", ".webp"}

// ArtistPicture is what a file's name says of a picture in an artist's folder.
type ArtistPicture struct {
	Role ArtRole
	// Rank is its place among the names of its role, the lowest taken first.
	Rank int
	// Named says the file is named for an artist, so it is one whatever its folder holds;
	// any other name is as often an album's own picture.
	Named bool
}

// ArtistPictureOf reads a file name as that of a picture in an artist's folder: artist.* or
// folder.* for the front, fanart.* or backdrop.* for the background, in jpg, jpeg, png or
// webp, without regard to case.
func ArtistPictureOf(name string) (ArtistPicture, bool) {
	name = strings.ToLower(name)
	ext := path.Ext(name)
	at := slices.Index(artistPictureExts, ext)
	if at < 0 {
		return ArtistPicture{}, false
	}
	stem := strings.TrimSuffix(name, ext)
	for role, stems := range artistPictureNames {
		if i := slices.Index(stems, stem); i >= 0 {
			return ArtistPicture{Role: role, Rank: i*len(artistPictureExts) + at, Named: stem == "artist"}, true
		}
	}
	return ArtistPicture{}, false
}

// ArtEntity is one level of the art fallback chain. The resolver starts at the
// requested level and walks up toward the root (track -> album -> release_group
// -> artist -> genre for music; episode -> podcast for podcasts), returning the
// first level that has art.
type ArtEntity string

const (
	ArtTrack        ArtEntity = "track"
	ArtAlbum        ArtEntity = "album"
	ArtReleaseGroup ArtEntity = "release_group"
	ArtArtist       ArtEntity = "artist"
	ArtGenre        ArtEntity = "genre"
	// ArtEpisode and ArtPodcast form the podcast art chain: an episode falls back to
	// its podcast's feed image.
	ArtEpisode ArtEntity = "episode"
	ArtPodcast ArtEntity = "podcast"
	// ArtPlaylist is a terminal level: a playlist has no ancestry, so its chain is
	// one rung and even a front cover resolves at the playlist's own level or not at
	// all. A playlist is a user-made list, not a catalog entity, so there is nothing
	// above it to inherit a cover from.
	ArtPlaylist ArtEntity = "playlist"
)

// Valid reports whether e is a known art entity level.
func (e ArtEntity) Valid() bool {
	switch e {
	case ArtTrack, ArtAlbum, ArtReleaseGroup, ArtArtist, ArtGenre, ArtEpisode, ArtPodcast, ArtPlaylist:
		return true
	default:
		return false
	}
}

// EntityRef names one entity by its art level and public id, the input to art
// resolution.
type EntityRef struct {
	Type ArtEntity
	PID  PID
}

// ArtRole is one artwork slot on an entity: the front cover plus the auxiliary
// images a release carries. The vocabulary is closed; an entity holds at most one
// image per role. Only the front role participates in the resolution fallback
// chain and in scan/feed ingestion; the other roles are set explicitly or filled
// by an enrichment pass that fetched art and found a role's slot empty, and they
// resolve at their own level either way. Artist imagery has no separate portrait
// role; it lands under background.
type ArtRole string

const (
	ArtRoleFront      ArtRole = "front"
	ArtRoleBack       ArtRole = "back"
	ArtRoleDisc       ArtRole = "disc"
	ArtRoleBooklet    ArtRole = "booklet"
	ArtRoleBackground ArtRole = "background"
)

// AuxArtRoles returns the auxiliary art roles, which is every role except the front.
// It is the closed vocabulary the enrichment backfill and the vacancy checks key on,
// so a role added to the const block above widens both instead of leaving a hardcoded
// list and count behind. The order is the const block's.
func AuxArtRoles() []ArtRole {
	return []ArtRole{ArtRoleBack, ArtRoleDisc, ArtRoleBooklet, ArtRoleBackground}
}

// AuxArtRolesOf returns the auxiliary roles one entity type carries: background alone
// for an artist, whose imagery has no other auxiliary role, and AuxArtRoles for the
// rest. The art backfills' vacancy tests and gathers key on it, so an artist holding a
// background has nothing left to ask about.
func AuxArtRolesOf(e ArtEntity) []ArtRole {
	if e == ArtArtist {
		return []ArtRole{ArtRoleBackground}
	}
	return AuxArtRoles()
}

// Valid reports whether r is a known art role.
func (r ArtRole) Valid() bool {
	switch r {
	case ArtRoleFront, ArtRoleBack, ArtRoleDisc, ArtRoleBooklet, ArtRoleBackground:
		return true
	default:
		return false
	}
}

// ParseArtRole parses a role name at an input boundary (a CLI flag, a proxy
// frame). The empty string means the front cover, the pre-role default every
// existing caller relied on; anything outside the closed vocabulary reports ok
// false.
func ParseArtRole(s string) (ArtRole, bool) {
	if s == "" {
		return ArtRoleFront, true
	}
	r := ArtRole(s)
	return r, r.Valid()
}

// ArtRoleInfo describes one artwork slot an entity holds at its own level: the
// role plus the stored source's format, dimensions (0 when the image was not
// decodable), and content hash, followed by the attachment's provenance. Locked is
// the effective lock on this role: the entity's whole "art" lock, which is the front
// cover's own lock and also gates enrichment's fills in every role, or the role's own
// "art.<role>" lock, which gates that one slot alone.
//
// RoleLocked is the slot's own pin alone: the "art.<role>" row, or for the front the
// plain "art" row, so a front entry always has RoleLocked equal to Locked. An
// auxiliary entry with Locked and not RoleLocked is held by the whole-artwork pin
// alone, and unpinning the role changes nothing. A per-role pin control reads this
// one rather than Locked.
//
// A Locked entry with an empty SourceHash is a lock with no artifact behind it, which
// is what a cleared and locked slot looks like in any role. Check SourceHash before
// trying to fetch bytes for an entry.
//
// Placeholder marks a track's or a book's own front whose picture stands in for a cover
// (SetArtPlaceholder).
type ArtRoleInfo struct {
	Role        ArtRole
	Format      string
	Width       int
	Height      int
	SourceHash  string
	Placeholder bool
	Attribution
	UpdatedAt  int64 // unix nanoseconds
	Locked     bool
	RoleLocked bool
	// LockSource and LockProvider are whose lock holds the role: the slot's own pin where it
	// has one, else the whole-artwork pin. Empty where neither stands.
	LockSource   ProvenanceSource
	LockProvider string
}

// ArtLockChange is what one SetArtLock call did, so a caller can say whether anything
// moved rather than reporting the request back as if it were the outcome.
//
// Changed is false when the slot's own pin already said what was asked, by whom included,
// which the call treats as a no-op down to the change delta. StillLocked is the effective lock AFTER
// the call: an unlock of one auxiliary role leaves it true when the entity's whole "art"
// pin is standing, since that one gates every role and releasing the role's own pin
// opens nothing. For the front the two pins are one field, so an unlock that changed
// anything always leaves StillLocked false.
type ArtLockChange struct {
	Changed     bool
	StillLocked bool
}

// ArtImage is a source cover image plus its content hash, decoded dimensions, and
// the provenance of this particular ingest. Hash is the content-address key. A producer
// normally fills it and the dimensions before handing the image over; one that fills
// neither has them derived from the bytes at the store's write chokepoints rather than
// losing the write.
//
// Every producer stamps an Attribution, and the store refuses an image whose one is not
// Valid, so an enrichment cover always names the provider that supplied it. SourceURL
// holds the fetch URL for a fetched or feed cover and stays empty otherwise. See art_map
// in 09_curation.sql for why the attachment carries this rather than the
// content-addressed blob.
type ArtImage struct {
	Data   []byte
	Format string // jpeg|png|webp|gif|bmp|tiff, or an undecoded format's own name
	Width  int
	Height int
	Hash   string
	Attribution
}

// ArtProvenance describes what one art resolve would answer with, without loading the
// picture. The dimensions are the stored source's rather than any thumbnail's, which is
// what separates it from ArtBlob, and it carries no Locked because a lock belongs to the
// entity that was asked about rather than to whichever chain level answered.
type ArtProvenance struct {
	Role    ArtRole
	Level   ArtEntity
	Derived bool
	// MemberPID names the track a Derived answer came from, empty otherwise.
	MemberPID PID
	// Placeholder marks an answer that stands in for a cover: a picture marked as one
	// (SetArtPlaceholder), which a track or an album answers with only when no real
	// cover is found up to the release group's.
	Placeholder bool
	SourceHash  string
	Format      string
	Width       int
	Height      int
	Size        int
	Attribution
	UpdatedAt int64 // unix nanoseconds
}

// ArtFront is one answer of ArtFronts: the front cover an entity resolves to, in the four
// fields ArtProvenance reports under the same names for the same reference.
type ArtFront struct {
	SourceHash  string
	Level       ArtEntity
	Derived     bool
	Placeholder bool
}

// FrontStatement is what one of an item's files states about its cover: a picture by its
// hash, none (an empty Hash), or nothing known (Unknown), and whether the picture stands in
// for a cover (SetArtPlaceholder).
type FrontStatement struct {
	Hash        string
	Unknown     bool
	Placeholder bool
}

// StatedFront picks the cover an item's files state, given what each states in the order
// they speak for it: its primary, then a book's other parts by position, then the copies
// and other encodings. Of the files ahead of the first whose cover is unknown, the first
// real picture gives it, else the first stand-in. It returns that file's index, or -1 when
// they state no picture, and unknown when an unknown file comes ahead of any picture, since
// what it states would come first. An album draws on its tracks' covers by the same rule,
// in the order they were cataloged.
func StatedFront(files []FrontStatement) (pick int, unknown bool) {
	stand := -1
	for i, f := range files {
		switch {
		case f.Unknown:
			return stand, stand < 0
		case f.Hash == "":
		case !f.Placeholder:
			return i, false
		case stand < 0:
			stand = i
		}
	}
	return stand, false
}

// ArtBlob is resolved art ready to serve: the stored source image or one generated from
// it. SourceHash is the content hash of the originating source, the SourceHash ArtFronts
// reports for the same reference ahead of the resolve. A host serving a URL that carries
// a hash checks it against this one before caching the response for good, since the
// cover may have changed since the URL was built. Thumbnail is true when
// Bytes were generated from that source rather than being the source itself, whether
// scaled to fit the rung in Box, re-encoded because the source is held in a format most
// clients cannot paint, or both. Level names the chain level that answered (the
// requested entity itself, or the ancestor a front-cover resolve fell back to), and
// Derived marks an album answered from a member track's cover rather than a durable
// album row of its own: the cover of its earliest-cataloged member that has a real one,
// else of its earliest member with a placeholder. MemberPID names that member.
type ArtBlob struct {
	Bytes      []byte
	Format     string
	Width      int
	Height     int
	SourceHash string
	// The ladder rung this resolve answered at, which is the requested box rounded up
	// (art.Rung), or 0 when no box was asked for. Every request rounding to this rung
	// gets these bytes, so a client sizing to a layout can key its own cache on it.
	//
	// The converse does not hold, and Thumbnail is what separates the cases. A false
	// Thumbnail means the stored source came back whole, which is the same bytes at
	// every rung at or above the source's own size, and can be larger than the box in
	// both pixels and bytes. A client holding several such rungs is holding one picture
	// and should fold them on SourceHash rather than keeping a copy per rung.
	Box         int
	Thumbnail   bool
	Level       ArtEntity
	Derived     bool
	MemberPID   PID
	Placeholder bool // as on ArtProvenance
	// Where the answering level's attachment came from. A derived album cover reports
	// the member track's provenance, since that is the picture being served.
	Attribution
	UpdatedAt int64 // unix nanoseconds
}
