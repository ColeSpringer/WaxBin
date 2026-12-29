package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// trimApplies is true of a track (t) that plays its trim: the audio of its primary file (f, by its
// edge pf) is what the trim was set on. A copy taking the file's place keeps the trim by this alone,
// another encoding plays whole and leaves it for the first, and a cue track goes by its window.
const trimApplies = `(pf.start_frames IS NULL AND t.trim_essence = f.essence_hash)`

// clockJoin binds t to an item id for placeExpr, in a statement that does not go through itemJoins.
func clockJoin(itemID string) string { return ` LEFT JOIN track t ON t.item_id = ` + itemID }

// placeExpr reads a stored place, which is on the clock of the item's file, on the clock the item
// plays by. One outside a trim reads as its nearer end.
func placeExpr(col string) string {
	return `CASE WHEN t.clock_start_ms > 0 OR t.clock_end_ms > 0
		THEN MAX(0, MIN(` + col + `, CASE WHEN t.clock_end_ms > 0 THEN t.clock_end_ms ELSE ` + col + ` END) - t.clock_start_ms) ELSE ` + col + ` END`
}

// clockStartTx is where in its file the item's clock starts, 0 for one that is not trimmed: what a
// place somebody gives is off from the one stored. A place recorded at asOf, 0 for now, is on the
// clock of then.
func clockStartTx(ctx context.Context, tx *sql.Tx, itemID, asOf int64) (start int64, err error) {
	err = tx.QueryRowContext(ctx, "SELECT CASE WHEN ?2 > 0 AND ?2 < clock_at THEN clock_was_ms ELSE clock_start_ms END FROM track WHERE item_id = ?1", itemID, asOf).Scan(&start)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return start, err
}

// SetTrim gives a track a start and an end inside its file, or with both 0 takes them off. The
// range given already is no change. The places it moves are not written, being on the file's clock,
// but announced (settleClockTx).
func (s *Store) SetTrim(ctx context.Context, itemPID model.PID, startMS, endMS int64) error {
	const op = "store.SetTrim"
	refuse := func(reason waxerr.Reason, format string, args ...any) error {
		return waxerr.New(waxerr.CodeInvalid, op, fmt.Sprintf(format, args...)).WithReason(reason)
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		itemID, kind, err := itemIDKindByPIDTx(ctx, tx, itemPID, op)
		if err != nil {
			return err
		}
		switch kind {
		case string(model.KindBook):
			return refuse(model.ReasonTrimBook, "a book cannot be trimmed")
		case string(model.KindEpisode):
			return refuse(model.ReasonTrimEpisode, "an episode cannot be trimmed")
		}
		var held, essence sql.NullString
		var heldStart, heldEnd, duration, rate sql.NullInt64
		var windowed, hasFile bool
		if err := tx.QueryRowContext(ctx, `SELECT t.trim_essence, t.trim_start_ms, t.trim_end_ms, pf.start_frames IS NOT NULL, f.id IS NOT NULL, f.essence_hash, f.duration_ms, f.sample_rate
			FROM track t LEFT JOIN item_file pf ON pf.item_id = t.item_id AND pf.role = 'primary' LEFT JOIN file f ON f.id = pf.file_id
			WHERE t.item_id = ?`, itemID).Scan(&held, &heldStart, &heldEnd, &windowed, &hasFile, &essence, &duration, &rate); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if windowed {
			return refuse(model.ReasonTrimCueTrack, "a cue track starts and ends where its sheet says")
		}
		if startMS != 0 || endMS != 0 {
			end := endMS
			if end == 0 {
				end = duration.Int64
			}
			switch {
			case !hasFile:
				return refuse(model.ReasonTrimNoFile, "the track has no file to be trimmed in")
			case essence.String == "" || duration.Int64 <= 0 || rate.Int64 <= 0:
				return refuse(model.ReasonTrimUnmeasured, "the length or the sample rate of the track's file is not known")
			case startMS < 0 || endMS < 0 || startMS > duration.Int64 || end > duration.Int64:
				if endMS == 0 {
					return refuse(model.ReasonTrimOutside, "a start at %d ms is not inside the file, which runs %d ms", startMS, duration.Int64)
				}
				return refuse(model.ReasonTrimOutside, "%d to %d ms is not inside the file, which runs %d ms", startMS, endMS, duration.Int64)
			case startMS >= end:
				return refuse(model.ReasonTrimEmpty, "nothing is left between %d and %d ms", startMS, end)
			case end == duration.Int64:
				endMS = 0
			}
		}
		if startMS == 0 && endMS == 0 {
			essence.String = ""
		}
		if held.String == essence.String && heldStart.Int64 == startMS && heldEnd.Int64 == endMS {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE track SET trim_essence = ?, trim_start_ms = ?, trim_end_ms = ? WHERE item_id = ?",
			essence.String, startMS, endMS, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		affected := newAffectedRollups()
		if err := affected.collect(ctx, tx, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := maintainRollupsTx(ctx, tx, affected, nowNS()); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := appendChange(ctx, tx, "item", itemPID, model.OpUpdate); err != nil {
			return err
		}
		return waxerr.Wrap(waxerr.CodeIO, op, settleClockTx(ctx, tx, itemID))
	})
}

// clock is the stretch of its file a track plays, 0 to 0 the whole of it. An end of 0 is the file's.
type clock struct{ start, end int64 }

// place is placeExpr of a place in the file.
func (c clock) place(ms int64) int64 {
	if c == (clock{}) {
		return ms
	}
	if c.end > 0 {
		ms = min(ms, c.end)
	}
	return max(ms-c.start, 0)
}

// settleClockTx follows up on a track that plays another stretch of its file than it last did: a trim
// was set or taken off, or a file that came to be its primary started or ended one. Each place that
// reads otherwise is announced, and lyrics, which are looked up by how long the track plays, are due
// again. A track with no file keeps the clock it had, for its file to come back to.
func settleClockTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	var was, now clock
	err := tx.QueryRowContext(ctx, `SELECT t.clock_start_ms, t.clock_end_ms, CASE WHEN `+trimApplies+` THEN t.trim_start_ms ELSE 0 END, CASE WHEN `+trimApplies+` THEN t.trim_end_ms ELSE 0 END
		FROM track t JOIN item_file pf ON pf.item_id = t.item_id AND pf.role = 'primary' JOIN file f ON f.id = pf.file_id
		WHERE t.item_id = ? AND (t.trim_essence <> '' OR t.clock_start_ms <> 0 OR t.clock_end_ms <> 0)`, itemID).
		Scan(&was.start, &was.end, &now.start, &now.end)
	if errors.Is(err, sql.ErrNoRows) || err == nil && was == now {
		return nil
	}
	if err != nil {
		return err
	}
	for _, w := range []struct {
		q    string
		args []any
	}{
		{"UPDATE track SET clock_was_ms = clock_start_ms, clock_start_ms = ?, clock_end_ms = ?, clock_at = ? WHERE item_id = ?", []any{now.start, now.end, nowNS(), itemID}},
		{"UPDATE lyrics SET rematch = 1 WHERE item_id = ? AND source = ?", []any{itemID, string(model.SourceEnrichment)}},
		{"DELETE FROM entity_enrichment WHERE entity_type = ? AND entity_id = ?", []any{enrichEntityLyrics, itemID}},
	} {
		if _, err := tx.ExecContext(ctx, w.q, w.args...); err != nil {
			return err
		}
	}
	places, err := queryInt64sTx(ctx, tx, "SELECT position_ms FROM play_state WHERE item_id = ?", itemID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(places, func(ms int64) bool { return was.place(ms) != now.place(ms) }) {
		if err := playStateMovedTx(ctx, tx, itemID); err != nil {
			return err
		}
	}
	var marks []model.PID
	if err := queryEach(ctx, tx, "SELECT pid, position_ms FROM bookmark WHERE item_id = ? ORDER BY id", []any{itemID}, func(scan func(...any) error) error {
		var pid model.PID
		var ms int64
		err := scan(&pid, &ms)
		if was.place(ms) != now.place(ms) {
			marks = append(marks, pid)
		}
		return err
	}); err != nil {
		return err
	}
	for _, pid := range marks {
		if err := appendChange(ctx, tx, "bookmark", pid, model.OpUpdate); err != nil {
			return err
		}
	}
	return nil
}

// trimFollowsTx settles the trims set on the audio a file held, prior, once it was read holding
// another: under a new digest of the same audio (essenceRekeyed) the trim moves to it, and with
// other audio in the file it goes, unless the item has that audio in another file still. An
// alternate read ahead of a primary of the same audio leaves the trim to the primary's own read.
func trimFollowsTx(ctx context.Context, tx *sql.Tx, fileID int64, prior, next string, contentChanged bool) error {
	if prior == "" || prior == next {
		return nil
	}
	set, role := "trim_essence = '', trim_start_ms = 0, trim_end_ms = 0", ""
	if essenceRekeyed(prior, next, contentChanged) {
		set, role = "trim_essence = ?3", " AND o.role = 'primary'"
	}
	_, err := tx.ExecContext(ctx, `UPDATE track SET `+set+` WHERE trim_essence = ?2
		AND item_id IN (SELECT e.item_id FROM item_file e WHERE e.file_id = ?1)
		AND NOT EXISTS (SELECT 1 FROM item_file o JOIN file f ON f.id = o.file_id
			WHERE o.item_id = track.item_id AND o.file_id <> ?1 AND f.essence_hash = ?2`+role+`)`, fileID, prior, next)
	return err
}

// foldTrimTx brings a track's trim along to the track its file joined, where that one has none or
// has one for audio it does not play while this one's is what it plays now. The put that joined
// them refreshes the survivor's totals.
func foldTrimTx(ctx context.Context, tx *sql.Tx, loser, survivor int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE track SET trim_essence = o.trim_essence, trim_start_ms = o.trim_start_ms, trim_end_ms = o.trim_end_ms
		FROM track o WHERE track.item_id = ?1 AND o.item_id = ?2 AND o.trim_essence <> '' AND (track.trim_essence = ''
			OR track.trim_essence <> o.trim_essence AND o.trim_essence = (SELECT f.essence_hash FROM item_file pf JOIN file f ON f.id = pf.file_id
				WHERE pf.item_id = ?1 AND pf.role = 'primary' AND pf.start_frames IS NULL))`, survivor, loser)
	if err != nil {
		return err
	}
	return settleClockTx(ctx, tx, survivor)
}

// endTrimTx takes a track's trim off as the track goes, for its places to be told of.
func endTrimTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	if _, err := tx.ExecContext(ctx, "UPDATE track SET trim_essence = '', trim_start_ms = 0, trim_end_ms = 0 WHERE item_id = ?", itemID); err != nil {
		return err
	}
	return settleClockTx(ctx, tx, itemID)
}

// dropTrimOfTx takes the trim set on audio a host takes back, since the audio came in, from the items
// that held it, but for one that has the same audio in another file.
func dropTrimOfTx(ctx context.Context, tx *sql.Tx, items []int64, essence string, since int64) error {
	if essence == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE track SET trim_essence = '', trim_start_ms = 0, trim_end_ms = 0 WHERE trim_essence = ?1 AND clock_at >= ?3 AND item_id IN (SELECT value FROM json_each(?2))
		AND NOT EXISTS (SELECT 1 FROM item_file o JOIN file f ON f.id = o.file_id WHERE o.item_id = track.item_id AND f.essence_hash = ?1)`, essence, idArray(items), since)
	return err
}
