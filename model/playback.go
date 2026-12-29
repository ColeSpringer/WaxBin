package model

// User is a playback identity. Every catalog has a default user, so single-user
// deployments can use playback state without extra setup.
type User struct {
	ID        int64
	PID       PID
	Name      string
	IsDefault bool
	CreatedAt int64 // unix nanoseconds
}

// PlayState is one user's playback state for one item: resume position, played/
// finished flags, play count, rating, and star. Rating is 0..100 (HasRating
// distinguishes an explicit 0 from unset); Starred carries the star with its set
// time for recency ordering. The changed-at stamps record when the star, rating,
// or played/finished pair last changed value, a clear included, so they survive
// an unstar or a rating clear; a value-identical set never bumps them. They carry
// what a sync replay guard needs to order a local change against a remote one.
// PositionMS is on the clock the item plays by, so a trimmed track's start is 0; an export
// has it on the clock of the item's file.
type PlayState struct {
	UserPID          PID
	ItemPID          PID
	PositionMS       int64
	Played           bool
	Finished         bool
	PlayCount        int
	Rating           int
	HasRating        bool
	Starred          bool
	StarredAt        int64 // unix nanoseconds; 0 when not starred
	LastPlayedAt     int64 // unix nanoseconds
	RatingChangedAt  int64 // unix nanoseconds; 0 = rating never changed
	StarredChangedAt int64 // unix nanoseconds; 0 = star never changed
	// PlayedChangedAt is when played/finished last changed, which unlike its two
	// neighbours also moves on every play, not only on an explicit user action.
	PlayedChangedAt int64 // unix nanoseconds; 0 = never played or changed
	UpdatedAt       int64 // unix nanoseconds
	// LastProgressAt is the last playback write: a progress checkpoint or a play,
	// whichever came last. 0 when the item was never played or checkpointed. A star
	// or a rating moves UpdatedAt but not this, which is what makes it the ordering
	// key for "where was I" and lets a consumer drop the
	// LastPlayedAt-else-UpdatedAt fallback.
	LastProgressAt int64 // unix nanoseconds
}

// EntityPlayState is one user's star/rating state for one catalog entity (an
// artist, release group, album, or genre): the entity-scoped twin of PlayState.
// A migration import that carries album or artist stars (Subsonic getStarred2)
// persists them here as what they are, rather than dropping them for want of an
// item to hang them on. Rating is 0..100 (HasRating distinguishes an explicit 0
// from unset); Starred carries the star with its set time for recency ordering.
// The changed-at stamps record when the star or rating last changed value, a
// clear included, and carry what a sync replay guard needs to order a local
// change against a remote one, exactly as PlayState's do. Kind names which entity
// table EntityPID resolves against.
type EntityPlayState struct {
	Kind             MergeEntity
	UserPID          PID
	EntityPID        PID
	Rating           int
	HasRating        bool
	Starred          bool
	StarredAt        int64 // unix nanoseconds; 0 when not starred
	RatingChangedAt  int64 // unix nanoseconds; 0 = rating never changed
	StarredChangedAt int64 // unix nanoseconds; 0 = star never changed
	UpdatedAt        int64 // unix nanoseconds
}

// Bookmark is a labeled position within an item (audiobooks/podcasts), on the clock the item
// plays by.
type Bookmark struct {
	PID        PID
	ItemPID    PID
	PositionMS int64
	Label      string
	CreatedAt  int64 // unix nanoseconds
}

// PlaySession is one play of an item, the history that feeds stats.
type PlaySession struct {
	PID       PID
	UserPID   PID
	ItemPID   PID
	StartedAt int64 // unix nanoseconds
	EndedAt   int64 // unix nanoseconds; 0 while open
	MsPlayed  int64
	Client    string
}

// RatingBounds clamps a rating into the canonical 0..100 range.
func RatingBounds(r int) int {
	if r < 0 {
		return 0
	}
	if r > 100 {
		return 100
	}
	return r
}
