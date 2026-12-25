package model

import "github.com/colespringer/waxbin/waxerr"

// The reasons a catalog is refused at open.
const (
	// ReasonNotInitialized is a read-only open of a file that was never made a catalog
	// (CodeInvalid); a read-write open makes it one.
	ReasonNotInitialized waxerr.Reason = "not_initialized"
	// ReasonStaleBaseline is a catalog made under another schema baseline (CodeUnsupported).
	// Until 1.0 the baseline is edited in place, so it has to be made again from its files; a
	// read-only open with AllowStaleBaseline reads what it holds.
	ReasonStaleBaseline waxerr.Reason = "stale_baseline"
)

// The reasons a detach is refused, each CodeInvalid with a DetachRefusal as its cause.
const (
	ReasonDetachNotTrack waxerr.Reason = "detach_not_track" // a book or an episode
	ReasonDetachNoAlbum  waxerr.Reason = "detach_no_album"
	ReasonDetachNoID     waxerr.Reason = "detach_no_id" // no MusicBrainz id ties it to its album
	// The item would stay where it is: its own tags and folder put it on the album, which
	// holds its id in its column alone, or lead back to it through a merge's fold.
	ReasonDetachOwnTags waxerr.Reason = "detach_own_tags"
	ReasonDetachFolded  waxerr.Reason = "detach_folded"
	// ReasonDetachStripOwed is an item that would stay for either of those or for want of an
	// id, whose files still name an id the catalog gave up: a detach with write-back strips it.
	ReasonDetachStripOwed waxerr.Reason = "detach_strip_owed"
	// ReasonDetachLastMember is the album's only item, whose leaving would empty the album:
	// the id is cleared from the whole Holder instead.
	ReasonDetachLastMember waxerr.Reason = "detach_last_member"
	ReasonDetachUnmoved    waxerr.Reason = "detach_unmoved" // the re-resolve left it on its album
)

// DetachRefusal is the cause of a detach's refusal: the item, the album and release group it
// sits under, each empty where there is none, and which of the two holds the MusicBrainz id
// that ties it there, empty when no id does. It stays in process; a proxied refusal carries
// its reason and Msg, which names the album, and the release group only as the Holder.
type DetachRefusal struct {
	ItemPID         PID
	AlbumPID        PID
	ReleaseGroupPID PID
	Holder          MergeEntity
	Msg             string // the refusal in words
}

func (r *DetachRefusal) Error() string { return r.Msg }
