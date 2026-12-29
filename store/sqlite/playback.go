package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// SetProgress records a user's resume position for an item. High-frequency
// progress is coalesced by the playback service before it reaches here, so this
// is called on checkpoints, not every tick. It stamps last_progress_at, which is
// what puts a checkpointed-but-never-played item on the in-progress list, and it
// never touches the star/rating change stamps.
//
// asOf (unix nanoseconds, nil = server now) is the recorded time of the checkpoint,
// for a replayed or imported position. The position itself always applies: the
// engine does not order resume points (a further-but-older replay is the right
// answer for an audiobook), so the caller holding the recorded times decides what
// to send, as it did before the stamp existed. What the engine guarantees is that
// the stamp never moves backwards, so an old position cannot put its item at the
// head of the in-progress list.
//
// Positions are given and read on the clock the item plays by and stored on its file's, which
// differ by where a trimmed track starts (placeExpr). One recorded at asOf is on the clock the
// item played by then. A position of 0 is stored as 0: nobody has started, wherever the start
// is moved to.
func (s *Store) SetProgress(ctx context.Context, userPID, itemPID model.PID, positionMS int64, asOf *int64) error {
	_, err := s.playStateWrite(ctx, "store.SetProgress", userPID, itemPID, func(ctx context.Context, tx *sql.Tx, userID, itemID, now int64) (bool, error) {
		if positionMS > 0 {
			recorded, _ := asOfRecorded(asOf)
			start, err := clockStartTx(ctx, tx, itemID, recorded)
			if err != nil {
				return false, err
			}
			positionMS += start
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO play_state(user_id, item_id, position_ms, last_progress_at, updated_at) VALUES (?,?,?,?,?)
			 ON CONFLICT(user_id, item_id) DO UPDATE SET position_ms=excluded.position_ms,
			   last_progress_at=MAX(COALESCE(last_progress_at, 0), excluded.last_progress_at),
			   updated_at=excluded.updated_at`,
			userID, itemID, positionMS, recencyFor(asOf, now), now)
		return true, err
	})
	return err
}

// MarkPlayed records a play: it increments a user's play count for an item, sets
// it played (and finished when finished is true), and stamps last_played_at,
// last_progress_at and played_changed_at. It never touches the star/rating change
// stamps.
//
// asOf (unix nanoseconds, nil = server now) is the recorded time of the play, for
// a replayed offline play or imported listening history; a live play passes nil.
// A replay fills in history without rewriting the present: the count always
// increments, none of the three stamps moves backwards (an old play cannot push
// its item past a later one on the recently-played or in-progress lists), and the
// flags follow SetPlayed's recorded-time ordering, so a play recorded before an
// un-mark that came later does not resurrect the state the user undid. That case
// leaves the cleared flags beside a raised count, the state an un-mark with a kept
// count leaves on purpose. Unlike a SetPlayed replay, a play loses only to a flag
// change recorded strictly after it: a same-time play has no duplicate to guard
// against (the count moves either way), and a caller composing a clear and a play
// at one recorded time means the play to land. The COALESCE is required because
// SQLite's MAX() returns NULL if any argument is NULL, which would wipe a stamp on
// an item's first play; the CASE needs none, since a NULL played_changed_at
// compares as neither newer nor older and falls through to the play.
func (s *Store) MarkPlayed(ctx context.Context, userPID, itemPID model.PID, finished bool, asOf *int64) error {
	_, err := s.playStateWrite(ctx, "store.MarkPlayed", userPID, itemPID, func(ctx context.Context, tx *sql.Tx, userID, itemID, now int64) (bool, error) {
		recorded, _ := asOfRecorded(asOf)
		_, err := tx.ExecContext(ctx,
			`INSERT INTO play_state(user_id, item_id, played, finished, play_count, last_played_at, last_progress_at, played_changed_at, updated_at)
			 VALUES (?1, ?2, 1, ?3, 1, ?4, ?4, ?5, ?6)
			 ON CONFLICT(user_id, item_id) DO UPDATE SET
			   played = CASE WHEN ?7 <> 0 AND played_changed_at > ?7 THEN played ELSE 1 END,
			   finished = CASE WHEN ?7 <> 0 AND played_changed_at > ?7 THEN finished ELSE MAX(finished, excluded.finished) END,
			   play_count = play_count + 1,
			   last_played_at = MAX(COALESCE(last_played_at, 0), excluded.last_played_at),
			   last_progress_at = MAX(COALESCE(last_progress_at, 0), excluded.last_progress_at),
			   played_changed_at = MAX(COALESCE(played_changed_at, 0), excluded.played_changed_at),
			   updated_at = excluded.updated_at`,
			userID, itemID, boolInt(finished), recencyFor(asOf, now), stampFor(asOf, now), now, recorded)
		return true, err
	})
	return err
}

// asOfRecorded reports the recorded time an as-of carries and whether it carries a
// usable one. A nil pointer and a zero value both mean "no recorded time": unix-ns 0
// is the epoch, never a real star/rating change time, and 0 is the not-provided
// sentinel the proxy wire (proxy.AsOf / asOfToWire) and the import seam (0 = unknown)
// already use. Collapsing 0 here keeps the direct, proxied, and imported paths
// identical, rather than letting a lone &0 stamp at the epoch on the direct path
// while the wire treats the same value as absent and stamps at server-now.
func asOfRecorded(asOf *int64) (int64, bool) {
	if asOf == nil || *asOf == 0 {
		return 0, false
	}
	return *asOf, true
}

// stampFor is the change-time stamp a star/rating mutation records: the caller's
// recorded time when one is supplied (so a replayed offline toggle or a migration
// import lands in recorded time, letting the engine order it against an out-of-band
// change), otherwise the server's current time. It is shared by the item and entity
// play-state writes so the two cannot drift.
func stampFor(asOf *int64, now int64) int64 {
	if ns, ok := asOfRecorded(asOf); ok {
		return ns
	}
	return now
}

// recencyFor is the stamp a playback write records on the two recency columns,
// last_played_at and last_progress_at: the recorded time, clamped to now. A play or
// checkpoint cannot have happened after the write reporting it, and a future-skewed
// replay must not pin an item at the head of a recency list until the wall clock
// catches up. played_changed_at keeps the raw stamp (stampFor) so later replays keep
// ordering against it.
func recencyFor(asOf *int64, now int64) int64 { return min(stampFor(asOf, now), now) }

// staleReplay reports whether a value change carrying a recorded time asOf loses to
// the change already recorded at stored: a replay whose recorded time is not newer
// than the stored change is stale and must be skipped, so a replayed offline toggle
// can never undo a later out-of-band change. A NULL stored stamp (validStored false)
// carries no ordering information, so the change applies. With no recorded time the
// caller is stamping at server-now and there is nothing to order against.
func staleReplay(asOf *int64, storedChanged int64, validStored bool) bool {
	ns, ok := asOfRecorded(asOf)
	return ok && validStored && ns <= storedChanged
}

// SetRating sets (0..100) or clears (rating nil) a user's rating for an item.
// A call that would store the value already held is a silent no-op: no write,
// no play_state delta, and the change stamp keeps its time, so an idempotent
// re-rate never masquerades as a newer change to a syncing client. A real value
// change, a clear of a set rating included, bumps rating_changed_at. It leaves
// last_progress_at alone: rating is not playback, and moving it would reorder the
// in-progress list.
//
// asOf (unix nanoseconds, nil = server now) is the recorded time of the change. When
// supplied, the stamp lands in recorded time and the engine enforces recorded-time
// last-writer-wins: a change whose asOf is not newer than the stored
// rating_changed_at is skipped as a stale replay (changed=false, no delta), so a
// replayed offline rating cannot overwrite a later one. A NULL prior stamp has no
// ordering info, so it applies.
//
// The returned bool reports whether the call changed anything, and false is exactly
// "no play_state delta was appended". All three no-op cases report false: the stored
// value is already the requested one, a clear of a rating that was never set, and a
// stale replay. A caller cannot recover this from a follow-up read: a stale replay
// lands the stamp on the value it already held, and a value-identical call leaves
// the stamp untouched. The bool is the only answer to "did this write do anything".
func (s *Store) SetRating(ctx context.Context, userPID, itemPID model.PID, rating *int, asOf *int64) (bool, error) {
	var val any
	want := sql.NullInt64{}
	if rating != nil {
		v := model.RatingBounds(*rating)
		val = v
		want = sql.NullInt64{Int64: int64(v), Valid: true}
	}
	return s.playStateWrite(ctx, "store.SetRating", userPID, itemPID, func(ctx context.Context, tx *sql.Tx, userID, itemID, now int64) (bool, error) {
		var cur, curChanged sql.NullInt64
		err := tx.QueryRowContext(ctx,
			"SELECT rating, rating_changed_at FROM play_state WHERE user_id = ? AND item_id = ?", userID, itemID).
			Scan(&cur, &curChanged)
		noRow := errors.Is(err, sql.ErrNoRows)
		if err != nil && !noRow {
			return false, err
		}
		if noRow {
			// Clearing a rating that was never set creates no row at all.
			if rating == nil {
				return false, nil
			}
			stamp := stampFor(asOf, now)
			_, err := tx.ExecContext(ctx,
				`INSERT INTO play_state(user_id, item_id, rating, rating_changed_at, updated_at) VALUES (?,?,?,?,?)`,
				userID, itemID, val, stamp, now)
			return true, err
		}
		if cur == want {
			return false, nil
		}
		if staleReplay(asOf, curChanged.Int64, curChanged.Valid) {
			return false, nil
		}
		// updated_at is always the server's real row-touch time; only the change
		// stamp records recorded time.
		_, err = tx.ExecContext(ctx,
			`UPDATE play_state SET rating = ?, rating_changed_at = ?, updated_at = ? WHERE user_id = ? AND item_id = ?`,
			val, stampFor(asOf, now), now, userID, itemID)
		return true, err
	})
}

// SetStar stars or unstars an item for a user, recording the star time for
// recency ordering of the starred list. A call that matches the stored state is
// a silent no-op: re-starring a starred item preserves the original starred_at
// (so "starred since" stays truthful), unstarring an unstarred one creates no
// row, and neither emits a play_state delta or bumps the change stamp. A real
// flip, unstar included, bumps starred_changed_at; starred_at goes NULL on
// unstar as before. Like SetRating it leaves last_progress_at alone, so starring
// an old half-heard item does not push it to the head of the in-progress list.
//
// asOf (unix nanoseconds, nil = server now) is the recorded time of the flip. When
// supplied, both starred_changed_at and, on a star, starred_at land in recorded time
// (recency-correct for a migration import), and the engine enforces recorded-time
// last-writer-wins: a flip whose asOf is not newer than the stored starred_changed_at
// is skipped as a stale replay (changed=false, no delta), so a replayed offline
// toggle can never resurrect an undone state. A NULL prior stamp applies.
//
// The returned bool reports whether the call changed anything, and false is exactly
// "no play_state delta was appended": a re-star of a starred item, an unstar of an
// unstarred one, and a stale replay all report false. See SetRating for why a
// follow-up state read cannot substitute for it.
func (s *Store) SetStar(ctx context.Context, userPID, itemPID model.PID, starred bool, asOf *int64) (bool, error) {
	return s.playStateWrite(ctx, "store.SetStar", userPID, itemPID, func(ctx context.Context, tx *sql.Tx, userID, itemID, now int64) (bool, error) {
		var cur, curChanged sql.NullInt64 // starred_at (Valid mirrors the flag), starred_changed_at
		err := tx.QueryRowContext(ctx,
			"SELECT starred_at, starred_changed_at FROM play_state WHERE user_id = ? AND item_id = ?", userID, itemID).
			Scan(&cur, &curChanged)
		noRow := errors.Is(err, sql.ErrNoRows)
		if err != nil && !noRow {
			return false, err
		}
		if cur.Valid == starred { // covers no-row + unstar: cur is zero-valued
			return false, nil
		}
		if staleReplay(asOf, curChanged.Int64, curChanged.Valid) {
			return false, nil
		}
		stamp := stampFor(asOf, now)
		if noRow {
			_, err := tx.ExecContext(ctx,
				`INSERT INTO play_state(user_id, item_id, starred_at, starred_changed_at, updated_at) VALUES (?,?,?,?,?)`,
				userID, itemID, stamp, stamp, now)
			return true, err
		}
		var starredAt any
		if starred {
			starredAt = stamp
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE play_state SET starred_at = ?, starred_changed_at = ?, updated_at = ? WHERE user_id = ? AND item_id = ?`,
			starredAt, stamp, now, userID, itemID)
		return true, err
	})
}

// SetPlayed sets a user's played and finished flags for an item directly, the
// undo MarkPlayed lacks. A value-identical call is a silent no-op, and asOf works
// exactly as it does for SetStar and SetRating, including the returned bool. It
// leaves last_progress_at and last_played_at alone: un-marking a play is a state
// edit, not playback. There is no entity twin (entity_play_state has no
// played/finished columns) and no query field (a change stamp is sync plumbing).
//
// playCount: nil keeps the stored count, &0 resets it, &n sets it exactly. Without
// it an un-mark would leave played=0 beside a play_count of 1 forever, and
// play_count is indexed and orders `browse most-played`. nil alongside played=true
// raises a zero count to 1, since the flag means the item was played at least once.
//
// One hazard the star and rating setters do not have: played_changed_at moves on
// every play, stamped with the server clock, so a client whose clock trails the
// server sends an asOf older than the play it is undoing and has its un-mark
// dropped as stale. An interactive un-mark passes nil; asOf is for replaying
// recorded history.
func (s *Store) SetPlayed(ctx context.Context, userPID, itemPID model.PID,
	played, finished bool, playCount *int, asOf *int64) (bool, error) {
	const op = "store.SetPlayed"
	// Both checks live here, not in the service, so the proxied path gets them too.
	if playCount != nil && *playCount < 0 {
		return false, waxerr.New(waxerr.CodeInvalid, op, "play count cannot be negative")
	}
	// Both flags are query fields, so a finished-but-unplayed row would make
	// `played is 0` match items every UI renders as finished.
	if !played && finished {
		return false, waxerr.New(waxerr.CodeInvalid, op, "an item cannot be finished but not played")
	}
	// played means "played at least once", so it cannot be paired with an explicit
	// zero count; that row would sort as never played in `browse most-played` and is
	// unreachable through MarkPlayed. A caller zeroing the count is un-marking.
	if played && playCount != nil && *playCount == 0 {
		return false, waxerr.New(waxerr.CodeInvalid, op, "a played item cannot have a zero play count")
	}
	return s.playStateWrite(ctx, op, userPID, itemPID, func(ctx context.Context, tx *sql.Tx, userID, itemID, now int64) (bool, error) {
		var curPlayed, curFinished, curCount int
		var curChanged sql.NullInt64
		err := tx.QueryRowContext(ctx,
			"SELECT played, finished, play_count, played_changed_at FROM play_state WHERE user_id = ? AND item_id = ?",
			userID, itemID).Scan(&curPlayed, &curFinished, &curCount, &curChanged)
		noRow := errors.Is(err, sql.ErrNoRows)
		if err != nil && !noRow {
			return false, err
		}
		wantCount := curCount
		if playCount != nil {
			wantCount = *playCount
		} else if played && wantCount == 0 {
			// played means "played at least once", which MarkPlayed keeps true by
			// incrementing. A caller that sets the flag without naming a count gets the
			// smallest count consistent with it, rather than a played row that
			// `browse most-played` sorts as never played.
			wantCount = 1
		}
		if noRow {
			// Clearing flags on an item with no state creates no row at all.
			if !played && !finished && wantCount == 0 {
				return false, nil
			}
			stamp := stampFor(asOf, now)
			_, err := tx.ExecContext(ctx,
				`INSERT INTO play_state(user_id, item_id, played, finished, play_count, played_changed_at, updated_at)
				 VALUES (?,?,?,?,?,?,?)`,
				userID, itemID, boolInt(played), boolInt(finished), wantCount, stamp, now)
			return true, err
		}
		flagsChanged := curPlayed != boolInt(played) || curFinished != boolInt(finished)
		if !flagsChanged && curCount == wantCount {
			return false, nil
		}
		if staleReplay(asOf, curChanged.Int64, curChanged.Valid) {
			return false, nil
		}
		// The stamp belongs to played/finished, so a count-only change leaves it
		// alone: bumping it would let a count reset outrank a genuine flag change
		// recorded earlier. When it does move it never moves backwards, for the reason
		// MarkPlayed spells out - an interactive un-mark stamping at server-now must
		// not undercut a future-skewed stamp a replay already stored.
		stamp := nullableInt64(curChanged)
		if flagsChanged {
			if s := stampFor(asOf, now); !curChanged.Valid || s > curChanged.Int64 {
				stamp = s
			}
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE play_state SET played = ?, finished = ?, play_count = ?, played_changed_at = ?, updated_at = ?
			 WHERE user_id = ? AND item_id = ?`,
			boolInt(played), boolInt(finished), wantCount, stamp, now, userID, itemID)
		return true, err
	})
}

// nullableInt64 renders a NullInt64 as a query argument, so an unset column stays
// NULL rather than being written as 0.
func nullableInt64(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

// playStateWrite resolves the user and item, runs the mutation, and emits the
// play_state delta - the shared envelope for every per-user playback mutation.
// A mutation reporting changed=false wrote nothing and stays silent: no delta is
// appended, aligning value-identical star/rating calls with the repo's
// silent-no-op convention. It returns that same bool so a caller whose write can
// legitimately do nothing (SetStar, SetRating) can report it; a failed write
// returns false with the error.
//
// The delta itself is not that answer, which is the obvious objection and why it is
// worth stating. A consumer already tailing ChangesSince for catalog sync cannot
// reuse it for play state: model.Change carries {Seq, TS, EntityType, EntityPID, Op,
// LibraryPID, MergedInto} with no user dimension, and for a play_state row EntityPID is
// the item pid. So a per-user consumer sees "item X's play state changed" and cannot tell
// whose.
// Routing it would mean reading every user's state for that item on every row and
// diffing, which costs more than the redundant event, and it would wake user B
// because user A starred a shared track. The bool answers per call, for the caller
// that made it.
//
// Only the star and rating mutations expose it, and the asymmetry is deliberate.
// SetProgress and MarkPlayed always write (the position lands unconditionally, and
// the count increments even when a stale play leaves the flags alone), so they
// hardcode changed=true and discard it here; returning a constant would invite a
// branch no call can ever take.
func (s *Store) playStateWrite(ctx context.Context, op string, userPID, itemPID model.PID, mut func(context.Context, *sql.Tx, int64, int64, int64) (bool, error)) (bool, error) {
	var changed bool
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		userID, err := userIDByPID(ctx, tx, userPID, op)
		if err != nil {
			return err
		}
		itemID, err := itemIDByPID(ctx, tx, itemPID, op)
		if err != nil {
			return err
		}
		changed, err = mut(ctx, tx, userID, itemID, nowNS())
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !changed {
			return nil
		}
		return appendChange(ctx, tx, "play_state", itemPID, model.OpUpdate)
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// PlayStateFor returns a user's playback state for an item. A user who has never
// touched the item gets a zero-valued state (not an error), so callers do not
// special-case "no row yet".
func (s *Store) PlayStateFor(ctx context.Context, userPID, itemPID model.PID) (*model.PlayState, error) {
	const op = "store.PlayStateFor"
	userID, err := userIDByPID(ctx, s.rdb(), userPID, op)
	if err != nil {
		return nil, err
	}
	itemID, err := itemIDByPIDRead(ctx, s.rdb(), itemPID, op)
	if err != nil {
		return nil, err
	}
	st := &model.PlayState{UserPID: userPID, ItemPID: itemPID}
	var played, finished int
	var rating, starredAt, lastPlayed, lastProgress, ratingChanged, starredChanged, playedChanged, updatedAt sql.NullInt64
	err = s.rstmts.queryRowContext(ctx, s.rdb(),
		`SELECT `+placeExpr("ps.position_ms")+`, ps.played, ps.finished, ps.play_count, ps.rating, ps.starred_at, ps.last_played_at,
		        ps.last_progress_at, ps.rating_changed_at, ps.starred_changed_at, ps.played_changed_at, ps.updated_at
		 FROM play_state ps`+clockJoin("ps.item_id")+` WHERE ps.user_id = ? AND ps.item_id = ?`, userID, itemID).
		Scan(&st.PositionMS, &played, &finished, &st.PlayCount, &rating, &starredAt, &lastPlayed,
			&lastProgress, &ratingChanged, &starredChanged, &playedChanged, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	st.Played, st.Finished = played == 1, finished == 1
	st.Rating, st.HasRating = int(rating.Int64), rating.Valid
	st.Starred, st.StarredAt = starredAt.Valid, starredAt.Int64
	st.LastPlayedAt, st.UpdatedAt = lastPlayed.Int64, updatedAt.Int64
	st.LastProgressAt = lastProgress.Int64
	st.RatingChangedAt, st.StarredChangedAt = ratingChanged.Int64, starredChanged.Int64
	st.PlayedChangedAt = playedChanged.Int64
	return st, nil
}

// PlayStatesForItems returns every user's playback state for each of the given
// items, keyed by item pid, each item's states ordered by user pid. Items no
// user has touched, and unknown pids, are simply absent from the map. The
// lookup is chunked like ItemsByPIDs to stay under the bound-parameter limit,
// with the same caveat: a batch spanning chunks is not an atomic snapshot.
// Play state is the "is anyone using this" signal a multi-user consumer checks
// before dropping an item; sessions are not consulted because a crashed client
// leaves its session open forever.
func (s *Store) PlayStatesForItems(ctx context.Context, itemPIDs []model.PID) (map[model.PID][]model.PlayState, error) {
	const op = "store.PlayStatesForItems"
	if len(itemPIDs) == 0 {
		return nil, nil
	}
	unique := uniquePIDs(itemPIDs)
	out := make(map[model.PID][]model.PlayState)
	err := chunkSlice(unique, idBatchSize, func(chunk []model.PID) error {
		// Each item's rows land wholly inside its own chunk, so the per-item user
		// order below holds across the whole batch.
		rows, err := s.rstmts.queryContext(ctx, s.rdb(),
			`SELECT u.pid, pi.pid, `+placeExpr("ps.position_ms")+`, ps.played, ps.finished, ps.play_count,
			        ps.rating, ps.starred_at, ps.last_played_at, ps.last_progress_at,
			        ps.rating_changed_at, ps.starred_changed_at, ps.played_changed_at, ps.updated_at
			 FROM play_state ps
			 JOIN user u ON u.id = ps.user_id
			 JOIN playable_item pi ON pi.id = ps.item_id`+clockJoin("ps.item_id")+`
			 WHERE pi.pid IN `+inArray+`
			 ORDER BY pi.pid, u.pid`, pidArray(chunk))
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		defer rows.Close()
		for rows.Next() {
			var ps model.PlayState
			var userPID, itemPID string
			var played, finished int
			var rating, starredAt, lastPlayed, lastProgress, ratingChanged, starredChanged, playedChanged sql.NullInt64
			if err := rows.Scan(&userPID, &itemPID, &ps.PositionMS, &played, &finished, &ps.PlayCount,
				&rating, &starredAt, &lastPlayed, &lastProgress, &ratingChanged, &starredChanged,
				&playedChanged, &ps.UpdatedAt); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			ps.UserPID, ps.ItemPID = model.PID(userPID), model.PID(itemPID)
			ps.Played, ps.Finished = played == 1, finished == 1
			ps.Rating, ps.HasRating = int(rating.Int64), rating.Valid
			ps.Starred, ps.StarredAt = starredAt.Valid, starredAt.Int64
			ps.LastPlayedAt, ps.LastProgressAt = lastPlayed.Int64, lastProgress.Int64
			ps.RatingChangedAt, ps.StarredChangedAt = ratingChanged.Int64, starredChanged.Int64
			ps.PlayedChangedAt = playedChanged.Int64
			out[ps.ItemPID] = append(out[ps.ItemPID], ps)
		}
		if err := rows.Err(); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// AddBookmark records a labeled position within an item for a user, on the clock the item plays
// by, as SetProgress takes one.
func (s *Store) AddBookmark(ctx context.Context, userPID, itemPID model.PID, positionMS int64, label string) (model.PID, error) {
	const op = "store.AddBookmark"
	pid := model.NewPID()
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		userID, err := userIDByPID(ctx, tx, userPID, op)
		if err != nil {
			return err
		}
		itemID, err := itemIDByPID(ctx, tx, itemPID, op)
		if err != nil {
			return err
		}
		start, err := clockStartTx(ctx, tx, itemID, 0)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO bookmark(pid, user_id, item_id, position_ms, label, created_at) VALUES (?,?,?,?,?,?)",
			string(pid), userID, itemID, positionMS+start, label, nowNS()); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return appendChange(ctx, tx, "bookmark", pid, model.OpCreate)
	})
	if err != nil {
		return "", err
	}
	return pid, nil
}

// Bookmarks lists a user's bookmarks for an item, earliest position first.
func (s *Store) Bookmarks(ctx context.Context, userPID, itemPID model.PID) ([]model.Bookmark, error) {
	const op = "store.Bookmarks"
	userID, err := userIDByPID(ctx, s.rdb(), userPID, op)
	if err != nil {
		return nil, err
	}
	itemID, err := itemIDByPIDRead(ctx, s.rdb(), itemPID, op)
	if err != nil {
		return nil, err
	}
	rows, err := s.rstmts.queryContext(ctx, s.rdb(),
		"SELECT b.pid, "+placeExpr("b.position_ms")+", b.label, b.created_at FROM bookmark b"+clockJoin("b.item_id")+
			" WHERE b.user_id=? AND b.item_id=? ORDER BY b.position_ms",
		userID, itemID)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.Bookmark
	for rows.Next() {
		b := model.Bookmark{ItemPID: itemPID}
		if err := rows.Scan(&b.PID, &b.PositionMS, &b.Label, &b.CreatedAt); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// DeleteBookmark removes a bookmark by its pid.
func (s *Store) DeleteBookmark(ctx context.Context, bookmarkPID model.PID) error {
	const op = "store.DeleteBookmark"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, "DELETE FROM bookmark WHERE pid = ?", string(bookmarkPID))
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return waxerr.New(waxerr.CodeNotFound, op, "no such bookmark: "+string(bookmarkPID))
		}
		return appendChange(ctx, tx, "bookmark", bookmarkPID, model.OpDelete)
	})
}

// SetQueue replaces a user's persistent play queue with the given item order.
// Unknown item pids are an error so a queue never silently drops entries.
func (s *Store) SetQueue(ctx context.Context, userPID model.PID, itemPIDs []model.PID) error {
	const op = "store.SetQueue"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		userID, err := userIDByPID(ctx, tx, userPID, op)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM play_queue WHERE user_id = ?", userID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		for pos, pid := range itemPIDs {
			itemID, err := itemIDByPID(ctx, tx, pid, op)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO play_queue(user_id, position, item_id) VALUES (?,?,?)", userID, pos, itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// The delta names the user by pid, as an item delete's queue delta does, so the
		// default user's queue is one key however it was written.
		var pid model.PID
		if err := tx.QueryRowContext(ctx, "SELECT pid FROM user WHERE id = ?", userID).Scan(&pid); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return appendChange(ctx, tx, "play_queue", pid, model.OpUpdate)
	})
}

// Queue returns a user's play queue in order as item views.
func (s *Store) Queue(ctx context.Context, userPID model.PID) ([]*model.ItemView, error) {
	const op = "store.Queue"
	userID, err := userIDByPID(ctx, s.rdb(), userPID, op)
	if err != nil {
		return nil, err
	}
	rows, err := s.rdb().QueryContext(ctx,
		itemSelect+" JOIN play_queue q ON q.item_id = pi.id WHERE q.user_id = ? ORDER BY q.position", userID)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []*model.ItemView
	for rows.Next() {
		v, err := scanItemView(rows)
		if err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// StartSession opens a play_session and returns its pid; EndSession closes it
// with the elapsed play time. Stats are built from session history.
func (s *Store) StartSession(ctx context.Context, userPID, itemPID model.PID, client string) (model.PID, error) {
	return s.insertSession(ctx, "store.StartSession", userPID, itemPID, client, nowNS(), sql.NullInt64{}, 0)
}

// RecordSession logs a session whose times are already known, for a replayed or
// imported listen: startedAt and endedAt are unix nanoseconds and msPlayed the
// milliseconds heard, all taken as recorded, so imported history reaches the log the
// year in review reads instead of landing at the import instant. An endedAt of 0 is
// the start plus the play time, since a scrobble carries a start and a length but no
// end. The row is independent of play_state, as it is for the live pair: the play
// itself goes through MarkPlayed with the same recorded time.
//
// A user cannot start the same item twice in one nanosecond, so a session the log
// already holds for the user, item, and start is the same listen: it is not written
// again and its pid comes back, which keeps a retried call or a re-run import from
// doubling the log. The check runs inside the write transaction, which is the one
// writer, so it needs no index of its own.
func (s *Store) RecordSession(ctx context.Context, userPID, itemPID model.PID, client string, startedAt, endedAt, msPlayed int64) (model.PID, error) {
	const op = "store.RecordSession"
	if startedAt <= 0 {
		return "", waxerr.New(waxerr.CodeInvalid, op, "a recorded session needs its start time (unix nanoseconds after the epoch)")
	}
	if msPlayed < 0 {
		return "", waxerr.New(waxerr.CodeInvalid, op, "play time cannot be negative")
	}
	if endedAt == 0 {
		// The derived end has to fit in the nanosecond range, or the multiplication
		// wraps and a nonsense length lands as a plausible-looking row.
		if msPlayed > (math.MaxInt64-startedAt)/int64(time.Millisecond) {
			return "", waxerr.New(waxerr.CodeInvalid, op, "play time is too long to record")
		}
		endedAt = startedAt + msPlayed*int64(time.Millisecond)
	}
	if endedAt < startedAt {
		return "", waxerr.New(waxerr.CodeInvalid, op, "a session cannot end before it starts")
	}
	return s.insertSession(ctx, op, userPID, itemPID, client, startedAt, sql.NullInt64{Int64: endedAt, Valid: true}, msPlayed)
}

// insertSession resolves the user and item and writes one play_session row, unless
// the log already holds one for the user, item, and start, whose pid it returns
// instead. An invalid endedAt leaves the session open.
func (s *Store) insertSession(ctx context.Context, op string, userPID, itemPID model.PID, client string, startedAt int64, endedAt sql.NullInt64, msPlayed int64) (model.PID, error) {
	pid := model.NewPID()
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		userID, err := userIDByPID(ctx, tx, userPID, op)
		if err != nil {
			return err
		}
		itemID, err := itemIDByPID(ctx, tx, itemPID, op)
		if err != nil {
			return err
		}
		var held string
		err = tx.QueryRowContext(ctx,
			"SELECT pid FROM play_session WHERE user_id = ? AND item_id = ? AND started_at = ?",
			userID, itemID, startedAt).Scan(&held)
		if err == nil {
			pid = model.PID(held)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO play_session(pid, user_id, item_id, started_at, ended_at, ms_played, client) VALUES (?,?,?,?,?,?,?)",
			string(pid), userID, itemID, startedAt, nullableInt64(endedAt), msPlayed, client); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return pid, nil
}

// EndSession closes a session with the milliseconds played and reports whether it
// did. A closed session is history and keeps its end and play time, so a retried
// close cannot move the log and a recorded session cannot be re-stamped at the wall
// clock; closing one again reports false, the only way a caller can learn that a
// corrected play time was dropped, since sessions have no read of their own.
func (s *Store) EndSession(ctx context.Context, sessionPID model.PID, msPlayed int64) (bool, error) {
	const op = "store.EndSession"
	if msPlayed < 0 {
		return false, waxerr.New(waxerr.CodeInvalid, op, "play time cannot be negative")
	}
	var closed bool
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx,
			"UPDATE play_session SET ended_at = ?, ms_played = ? WHERE pid = ? AND ended_at IS NULL",
			nowNS(), msPlayed, string(sessionPID))
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if n, _ := r.RowsAffected(); n > 0 {
			closed = true
			return nil
		}
		var one int
		err = tx.QueryRowContext(ctx, "SELECT 1 FROM play_session WHERE pid = ?", string(sessionPID)).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return waxerr.New(waxerr.CodeNotFound, op, "no such session: "+string(sessionPID))
		}
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	})
	return closed, err
}

// itemIDByPIDRead resolves an item pid to its rowid on a read connection.
func itemIDByPIDRead(ctx context.Context, q queryer, pid model.PID, op string) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx, "SELECT id FROM playable_item WHERE pid = ?", string(pid)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, waxerr.New(waxerr.CodeNotFound, op, "no such item: "+string(pid))
	}
	if err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return id, nil
}
