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
	// The item would stay where it is: its own tags and folder put it on the album, beside other
	// songs, or lead back to it through a fold, a merge's or one other songs of the album rest on.
	ReasonDetachOwnTags waxerr.Reason = "detach_own_tags"
	ReasonDetachFolded  waxerr.Reason = "detach_folded"
	// ReasonDetachStripOwed is an item that would stay for either of those or for want of an
	// id, whose files still name an id the catalog gave up: a detach with write-back strips it, and so
	// does Library.PayOwed.
	ReasonDetachStripOwed waxerr.Reason = "detach_strip_owed"
	ReasonDetachUnmoved   waxerr.Reason = "detach_unmoved" // the re-resolve left it on its album
)

// ReasonAlbumOtherLibrary is an edit that puts a track on an album whose songs are in another
// library than its own (AlbumTarget, CodeInvalid).
const ReasonAlbumOtherLibrary waxerr.Reason = "album_other_library"

// ReasonFactsOtherID is facts given of another release or release group than the one the album or the
// group holds the id of, or to one that holds none (Library.ApplyAlbumFacts, CodeConflict).
const ReasonFactsOtherID waxerr.Reason = "facts_other_id"

// ReasonArtistIDUnknown and ReasonArtistIDUnconfirmed are why a file was left without a list of artist
// ids, which names everybody a credit does or nobody: somebody in it has no known id, or the ones they
// have were found and nobody has confirmed them. An edit or a lock of an artist's mbid confirms it, and
// EntityEditOptions.FoundIDs has the found ones count for one edit.
const (
	ReasonArtistIDUnknown     waxerr.Reason = "artist_id_unknown"
	ReasonArtistIDUnconfirmed waxerr.Reason = "artist_id_unconfirmed"
)

// The reasons a trim is refused (Library.SetTrim), each CodeInvalid.
const (
	ReasonTrimBook     waxerr.Reason = "trim_book"
	ReasonTrimEpisode  waxerr.Reason = "trim_episode"
	ReasonTrimCueTrack waxerr.Reason = "trim_cue_track" // its cue sheet says where it starts and ends
	ReasonTrimNoFile   waxerr.Reason = "trim_no_file"   // its file is in the trash or gone
	// ReasonTrimUnmeasured is a file whose length or sample rate is not known.
	ReasonTrimUnmeasured waxerr.Reason = "trim_unmeasured"
	ReasonTrimEmpty      waxerr.Reason = "trim_empty"   // the end is not past the start
	ReasonTrimOutside    waxerr.Reason = "trim_outside" // the start or the end is not in the file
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
