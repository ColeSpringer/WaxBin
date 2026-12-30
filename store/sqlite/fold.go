package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/model"
)

// departure is a file a put's link takes from the items it backed: the edge it held on
// each and which of them are books, read before the link, the place it held on each
// book's timeline, the item it joins, which an item it leaves with no file folds into (0
// for none), and whether the put honours locks.
type departure struct {
	file  int64
	into  int64
	lost  map[int64]lostEdge
	books map[int64]bool
	spans map[int64]partSpan
	// intoPID is the pid the put minted for into, empty when into stood already, so a rip's
	// opening track folding into it may hand it its own (reconcileOrphansTx).
	intoPID       model.PID
	preserveLocks bool
}

// handPIDTx moves pid to onto the item holding from, unless another item holds to, and
// reports whether it did. It is how an item keeps the identity a client knows across the
// conversions between a whole file and a cue rip, and how a rebuild restores a stamp. A
// from the change log has named goes with a delete there naming to (fromLogged); the
// caller logs to, as an update where a client knew it and as a create where none could.
// Play state the item holds is announced under to: a fold that brought it here named
// from, and what a client holds under to was the state of the item that carried it.
func handPIDTx(ctx context.Context, tx *sql.Tx, from, to model.PID, fromLogged bool) (bool, error) {
	r, err := tx.ExecContext(ctx, `UPDATE playable_item SET pid = ?1 WHERE pid = ?2
		AND NOT EXISTS (SELECT 1 FROM playable_item WHERE pid = ?1)`, string(to), string(from))
	if err != nil {
		return false, err
	}
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	// The lineage names the item by the pid it now carries.
	for _, col := range []string{"pid", "other_pid"} {
		if _, err := tx.ExecContext(ctx, "UPDATE OR REPLACE item_lineage SET "+col+" = ?1 WHERE "+col+" = ?2", string(to), string(from)); err != nil {
			return false, err
		}
	}
	if fromLogged {
		if err := appendMergedChange(ctx, tx, "item", from, to); err != nil {
			return false, err
		}
	}
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM play_state
		WHERE item_id = (SELECT id FROM playable_item WHERE pid = ?))`, string(to)).Scan(&held); err != nil {
		return false, err
	}
	if held {
		if err := appendChange(ctx, tx, "play_state", to, model.OpUpdate); err != nil {
			return false, err
		}
	}
	return true, nil
}

// departingTx reads the edges a file holds before a link moves it to into, and its place
// as a part of any book but into.
func departingTx(ctx context.Context, tx *sql.Tx, fileID int64, essence string, into int64, preserveLocks bool) (departure, error) {
	lost, books, err := itemLostEdgesTx(ctx, tx, fileID, essence)
	if err != nil {
		return departure{}, err
	}
	dep := departure{file: fileID, into: into, lost: lost, books: books, preserveLocks: preserveLocks}
	for id, e := range lost {
		if !books[id] || id == into || e.role == alternateRole || e.start.Valid {
			continue
		}
		span, ok, err := partSpanTx(ctx, tx, id, fileID)
		if err != nil {
			return dep, err
		}
		if ok {
			if dep.spans == nil {
				dep.spans = map[int64]partSpan{}
			}
			dep.spans[id] = span
		}
	}
	return dep, nil
}

// arrived reports whether the file came to item from another item rather than holding a
// part of it already: the merge a book's timeline grows by.
func (d departure) arrived(item int64) bool {
	if e, ok := d.lost[item]; ok && e.role != alternateRole {
		return false
	}
	return len(d.sources(item)) > 0
}

// sources are the items the file leaves for item.
func (d departure) sources(item int64) []int64 {
	var out []int64
	for id := range d.lost {
		if id != item {
			out = append(out, id)
		}
	}
	return out
}

// unfinishForArrivalTx keeps a book finished, as a part joins it from the items in from,
// only for a listener who finished one of them: the book anyone else finished did not hold
// the part. A part new to the catalog (from empty) comes from no one, so the book is
// finished for no one. A finish it clears is announced on its own, since the part may move
// no place that would announce it.
func unfinishForArrivalTx(ctx context.Context, tx *sql.Tx, bookID int64, from []int64, now int64) error {
	q := `UPDATE play_state SET finished = 0, played_changed_at = MAX(COALESCE(played_changed_at, 0), ?)
		WHERE item_id = ? AND finished = 1`
	args := []any{now, bookID}
	if len(from) > 0 {
		q += ` AND NOT EXISTS (SELECT 1 FROM play_state s
			WHERE s.user_id = play_state.user_id AND s.finished = 1 AND s.item_id IN ` + placeholders(len(from)) + `)`
		for _, id := range from {
			args = append(args, id)
		}
	}
	r, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	return playStateMovedIfTx(ctx, tx, bookID, r)
}

// partSpan is a part's place on its book's timeline: where it starts, how long it runs
// (partEffectiveLength), and whether it is the last part. A span holds its start and not
// its end, as playback does: a place where a part starts is that part's.
type partSpan struct {
	offset, length int64
	last           bool
}

// inside places an offset into the span on its timeline, kept inside the span (clamp), so
// it stays with the part or window it came from.
func (s partSpan) inside(off int64) int64 {
	return s.offset + s.clamp(off)
}

// within is the offset into the span of a place on its timeline, kept inside the span.
func (s partSpan) within(pos int64) int64 {
	return s.clamp(pos - s.offset)
}

// clamp keeps an offset into the span inside it: a place before it at its start, and one
// on or past its end at its last moment. A span of unknown length takes the place as it is.
func (s partSpan) clamp(off int64) int64 {
	off = max(off, 0)
	if s.length > 0 {
		off = min(off, s.length-1)
	}
	return off
}

// spanAt returns the index of the span that holds a place on a timeline whose spans run in
// order: the last that starts at or before it, a place where a span starts being that
// span's, and the first for a place before them all.
func spanAt(spans []partSpan, pos int64) int {
	held := 0
	for i, s := range spans {
		if s.offset <= pos {
			held = i
		}
	}
	return held
}

// place is a listener's resume position on an item (key the user, with the times it was
// set at) or a bookmark on it (key its id).
type place struct{ key, pos, at, updated int64 }

// itemPlacesTx reads an item's places: each resume position a listener set and each
// bookmark. Rows are drained before the caller writes, since the single write connection
// cannot interleave a query and an exec.
func itemPlacesTx(ctx context.Context, tx *sql.Tx, itemID int64) (states, marks []place, err error) {
	read := func(q string) ([]place, error) {
		rows, err := tx.QueryContext(ctx, q, itemID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []place
		for rows.Next() {
			var p place
			if err := rows.Scan(&p.key, &p.pos, &p.at, &p.updated); err != nil {
				return nil, err
			}
			out = append(out, p)
		}
		return out, rows.Err()
	}
	if states, err = read(`SELECT user_id, position_ms, last_progress_at, updated_at FROM play_state
		WHERE item_id = ? AND last_progress_at IS NOT NULL`); err != nil {
		return nil, nil, err
	}
	marks, err = read("SELECT id, position_ms, 0, 0 FROM bookmark WHERE item_id = ?")
	return states, marks, err
}

// partSpanTx returns the span of the part a file holds in a book, or for an alternate the
// span of the part at its position; ok is false when the file holds neither.
func partSpanTx(ctx context.Context, tx *sql.Tx, bookID, fileID int64) (partSpan, bool, error) {
	var role string
	var pos int
	err := tx.QueryRowContext(ctx, `SELECT role, position FROM item_file WHERE item_id = ? AND file_id = ?
		ORDER BY role = 'alternate' LIMIT 1`, bookID, fileID).Scan(&role, &pos)
	if errors.Is(err, sql.ErrNoRows) {
		return partSpan{}, false, nil
	}
	if err != nil {
		return partSpan{}, false, err
	}
	parts, err := bookTimelineTx(ctx, tx, bookID, nil)
	if err != nil {
		return partSpan{}, false, err
	}
	for _, p := range parts {
		if p.fileID == fileID || (role == alternateRole && p.position == pos) {
			return p.span, true, nil
		}
	}
	return partSpan{}, false, nil
}

// timelinePart is one part of a book on its timeline.
type timelinePart struct {
	fileID   int64
	position int
	span     partSpan
}

// partWas is where a part stood on its book's timeline before a read moved or resized it:
// its position and the length it ran.
type partWas struct {
	position int
	length   int64
}

// bookTimelineTx returns a book's parts in reading order, each with its span. A file in
// was takes the position and length given there in place of its own, for the timeline as
// it stood before a read changed them.
func bookTimelineTx(ctx context.Context, tx *sql.Tx, bookID int64, was map[int64]partWas) ([]timelinePart, error) {
	parts, err := bookPartsQ(ctx, tx, bookID)
	if err != nil {
		return nil, err
	}
	if len(was) > 0 {
		for i := range parts {
			if w, ok := was[parts[i].fileID]; ok {
				parts[i].Position = w.position
			}
		}
		sortBookParts(parts)
	}
	extents, err := partExtents(ctx, tx, bookID)
	if err != nil {
		return nil, err
	}
	out := make([]timelinePart, len(parts))
	var off int64
	for i, p := range parts {
		length := partEffectiveLength(p.DurationMS, extents[p.fileID])
		if w, ok := was[p.fileID]; ok {
			length = w.length
		}
		out[i] = timelinePart{fileID: p.fileID, position: p.Position, span: partSpan{offset: off, length: length, last: i == len(parts)-1}}
		off += length
	}
	return out, nil
}

// chapterExtentTx is how far a part's chapters run on a book (partExtentExpr), which a
// part's length on the timeline takes when it passes the file's duration.
func chapterExtentTx(ctx context.Context, tx *sql.Tx, bookID, fileID int64) (int64, error) {
	var ext int64
	err := tx.QueryRowContext(ctx, fileExtentQ, bookID, fileID).Scan(&ext)
	return ext, err
}

// remapPlacesTx keeps a book's resume positions and bookmarks with their audio when a put
// or a chapter edit reorders or resizes its parts: each place keeps its offset into the
// part that held it, at that part's start on the timeline after, inside its new length.
// It does nothing unless the same parts stand either side and one of them moved or
// changed length, since a part joining or leaving moves its places itself
// (shiftPositionsTx, moveDepartedPositionsTx).
func remapPlacesTx(ctx context.Context, tx *sql.Tx, bookID int64, before, after []timelinePart) error {
	now := make(map[int64]partSpan, len(after))
	for _, p := range after {
		now[p.fileID] = p.span
	}
	moved := false
	for _, p := range before {
		a, ok := now[p.fileID]
		if !ok {
			return nil
		}
		moved = moved || a.offset != p.span.offset || a.length != p.span.length
	}
	if !moved || len(before) != len(after) {
		return nil
	}
	spans := make([]partSpan, len(before))
	for i, p := range before {
		spans[i] = p.span
	}
	remap := func(pos int64) int64 {
		p := before[spanAt(spans, pos)]
		return now[p.fileID].inside(pos - p.span.offset)
	}
	states, marks, err := itemPlacesTx(ctx, tx, bookID)
	if err != nil {
		return err
	}
	statesMoved := false
	for _, p := range states {
		if pos := remap(p.pos); pos != p.pos {
			if _, err := tx.ExecContext(ctx, "UPDATE play_state SET position_ms = ? WHERE user_id = ? AND item_id = ?",
				pos, p.key, bookID); err != nil {
				return err
			}
			statesMoved = true
		}
	}
	if statesMoved {
		if err := playStateMovedTx(ctx, tx, bookID); err != nil {
			return err
		}
	}
	for _, m := range marks {
		if pos := remap(m.pos); pos != m.pos {
			if err := bookmarksMovedTx(ctx, tx, "UPDATE bookmark SET position_ms = ? WHERE id = ? RETURNING pid", pos, m.key); err != nil {
				return err
			}
		}
	}
	return nil
}

// playStateMovedTx announces play state a write moved on an item without its listener
// setting it (a remap, a part joining or leaving, a fold): a "play_state" delta, as
// SetProgress emits, so a consumer tailing the change feed reads it again.
func playStateMovedTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	pid, err := pidByIDTx(ctx, tx, "playable_item", itemID)
	if err != nil {
		return err
	}
	return appendChange(ctx, tx, "play_state", pid, model.OpUpdate)
}

// bookmarksMovedTx runs q, a bookmark update returning the pid of each bookmark it moved,
// and announces each as updated.
func bookmarksMovedTx(ctx context.Context, tx *sql.Tx, q string, args ...any) error {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	var moved []model.PID
	for rows.Next() {
		var pid model.PID
		if err := rows.Scan(&pid); err != nil {
			rows.Close()
			return err
		}
		moved = append(moved, pid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, pid := range moved {
		if err := appendChange(ctx, tx, "bookmark", pid, model.OpUpdate); err != nil {
			return err
		}
	}
	return nil
}

// playStateMovedIfTx announces play state on an item when r, the write that moved it,
// changed a row.
func playStateMovedIfTx(ctx context.Context, tx *sql.Tx, itemID int64, r sql.Result) error {
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return err
	}
	return playStateMovedTx(ctx, tx, itemID)
}

// shiftPositionsTx moves the resume positions and bookmarks on an item at or past from by
// delta, so they stay with their audio when a part ahead of them joins or leaves.
func shiftPositionsTx(ctx context.Context, tx *sql.Tx, itemID, from, delta int64) error {
	if delta == 0 {
		return nil
	}
	r, err := tx.ExecContext(ctx, `UPDATE play_state SET position_ms = position_ms + ?
		WHERE item_id = ? AND last_progress_at IS NOT NULL AND position_ms >= ?`, delta, itemID, from)
	if err != nil {
		return err
	}
	if err := playStateMovedIfTx(ctx, tx, itemID, r); err != nil {
		return err
	}
	return bookmarksMovedTx(ctx, tx, "UPDATE bookmark SET position_ms = position_ms + ? WHERE item_id = ? AND position_ms >= ? RETURNING pid",
		delta, itemID, from)
}

// moveDepartedPositionsTx keeps a book's resume positions and bookmarks with their audio
// when a part leaves it for into: one inside the part goes with it, as an offset into
// the part where into now holds it (unless the listener has a later place on into), and
// one past the part moves back by its length. With no into to go to (the file now a cue
// rip), a place inside the part moves to where the part started. A part trashed, detached
// or found gone moves no place, so a restore finds every place where it was.
func moveDepartedPositionsTx(ctx context.Context, tx *sql.Tx, bookID, into, fileID int64, span partSpan) error {
	end := span.offset + span.length
	base, ok := int64(0), false
	if into != 0 {
		var kind string
		if err := tx.QueryRowContext(ctx, "SELECT kind FROM playable_item WHERE id = ?", into).Scan(&kind); err != nil {
			return err
		}
		switch kind {
		case string(model.KindTrack):
			ok = true
		case string(model.KindBook):
			s, found, err := partSpanTx(ctx, tx, into, fileID)
			if err != nil {
				return err
			}
			base, ok = s.offset, found
		}
	}
	if ok {
		delta := base - span.offset
		r, err := tx.ExecContext(ctx, `INSERT INTO play_state(user_id, item_id, position_ms, last_progress_at, updated_at)
			SELECT user_id, ?, position_ms + ?, last_progress_at, updated_at FROM play_state
			WHERE item_id = ? AND last_progress_at IS NOT NULL AND position_ms >= ? AND position_ms < ?
			ON CONFLICT(user_id, item_id) DO UPDATE SET position_ms = excluded.position_ms,
				last_progress_at = excluded.last_progress_at
			WHERE play_state.last_progress_at IS NULL OR play_state.last_progress_at < excluded.last_progress_at`,
			into, delta, bookID, span.offset, end)
		if err != nil {
			return err
		}
		if err := playStateMovedIfTx(ctx, tx, into, r); err != nil {
			return err
		}
		if r, err = tx.ExecContext(ctx, `UPDATE play_state SET position_ms = 0, last_progress_at = NULL
			WHERE item_id = ? AND last_progress_at IS NOT NULL AND position_ms >= ? AND position_ms < ?`,
			bookID, span.offset, end); err != nil {
			return err
		}
		if err := playStateMovedIfTx(ctx, tx, bookID, r); err != nil {
			return err
		}
		if err := bookmarksMovedTx(ctx, tx, `UPDATE bookmark SET item_id = ?, position_ms = position_ms + ?
			WHERE item_id = ? AND position_ms >= ? AND position_ms < ? RETURNING pid`, into, delta, bookID, span.offset, end); err != nil {
			return err
		}
	} else {
		r, err := tx.ExecContext(ctx, `UPDATE play_state SET position_ms = ?
			WHERE item_id = ? AND last_progress_at IS NOT NULL AND position_ms > ? AND position_ms < ?`,
			span.offset, bookID, span.offset, end)
		if err != nil {
			return err
		}
		if err := playStateMovedIfTx(ctx, tx, bookID, r); err != nil {
			return err
		}
		if err := bookmarksMovedTx(ctx, tx, `UPDATE bookmark SET position_ms = ?
			WHERE item_id = ? AND position_ms > ? AND position_ms < ? RETURNING pid`, span.offset, bookID, span.offset, end); err != nil {
			return err
		}
	}
	return shiftPositionsTx(ctx, tx, bookID, end, -span.length)
}

// foldItemIntoTx folds an item a put left with no file into the item the file joined (a
// track whose file became a part of a book, a book whose one part joined another, a
// track whose file became a copy of another recording, a rip's track whose file is one
// item again), so what was done with it outlives its pid. Each user's play state merges
// into the survivor's (foldPlayStateTx), the
// custom tags a scan would keep come across (foldItemTagsTx), and the bookmarks, sessions,
// queue and playlist entries and acquisition move across: a queue or playlist that already
// holds the survivor drops the loser's entries instead, so a book made of three tracks is
// listed once, and each playlist and queue changed is settled (entryHolders), here or
// with the caller's batch. When the survivor is a book, a position or bookmark lands inside the file's
// part (partSpan.inside), and a loser that played a window of the file (window, a rip's
// track) lands its places inside that window. Only tracks and books fold, and the caller
// deletes the loser afterwards.
func foldItemIntoTx(ctx context.Context, tx *sql.Tx, loser, survivor, fileID int64, window partSpan, preserveLocks bool, batch *entryHolders) error {
	var lkind, skind string
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT kind FROM playable_item WHERE id = ?),
		(SELECT kind FROM playable_item WHERE id = ?)`, loser, survivor).Scan(&lkind, &skind); err != nil {
		return err
	}
	if !folds(lkind) || !folds(skind) {
		return nil
	}
	book := skind == string(model.KindBook)
	// A book takes the loser's assignments; any other survivor leaves them to go with the
	// loser.
	if book {
		if _, err := tx.ExecContext(ctx, "UPDATE assigned_part SET item_id = ? WHERE item_id = ?", survivor, loser); err != nil {
			return err
		}
	}
	var span partSpan
	if book {
		var err error
		if span, _, err = partSpanTx(ctx, tx, survivor, fileID); err != nil {
			return err
		}
	}
	if window != (partSpan{}) {
		// A window with an open end runs to the end of what holds it, the part or the file.
		length := window.length
		if length == 0 {
			total := span.length
			if !book {
				if err := tx.QueryRowContext(ctx, "SELECT COALESCE(duration_ms, 0) FROM file WHERE id = ?", fileID).Scan(&total); err != nil {
					return err
				}
			}
			if total > window.offset {
				length = total - window.offset
			}
		}
		span = partSpan{offset: span.offset + window.offset, length: length, last: span.last}
	}
	offset := span.offset
	if err := foldPlayStateTx(ctx, tx, loser, survivor, span, book || window != (partSpan{})); err != nil {
		return err
	}
	if err := foldItemTagsTx(ctx, tx, loser, survivor, skind, preserveLocks); err != nil {
		return err
	}
	var own entryHolders
	if batch == nil {
		batch = &own
	}
	if err := batch.addTx(ctx, tx, "item_id = ?", loser); err != nil {
		return err
	}
	// partSpan.inside, set-based.
	if err := bookmarksMovedTx(ctx, tx, `UPDATE bookmark SET item_id = ?, position_ms = ? + CASE WHEN ? > 0 THEN MIN(position_ms, ? - 1) ELSE position_ms END
		WHERE item_id = ? RETURNING pid`, survivor, offset, span.length, span.length, loser); err != nil {
		return err
	}
	stmts := []struct {
		q    string
		args []any
	}{
		{"UPDATE play_session SET item_id = ? WHERE item_id = ?", []any{survivor, loser}},
		{`DELETE FROM play_queue WHERE item_id = ? AND EXISTS (SELECT 1 FROM play_queue s
			WHERE s.user_id = play_queue.user_id AND s.item_id = ?)`, []any{loser, survivor}},
		{"UPDATE play_queue SET item_id = ? WHERE item_id = ?", []any{survivor, loser}},
		{`DELETE FROM playlist_item WHERE item_id = ? AND EXISTS (SELECT 1 FROM playlist_item s
			WHERE s.playlist_id = playlist_item.playlist_id AND s.item_id = ?)`, []any{loser, survivor}},
		{"UPDATE playlist_item SET item_id = ? WHERE item_id = ?", []any{survivor, loser}},
		{"UPDATE OR IGNORE acquisition SET item_id = ? WHERE item_id = ?", []any{survivor, loser}},
	}
	for _, st := range stmts {
		if _, err := tx.ExecContext(ctx, st.q, st.args...); err != nil {
			return err
		}
	}
	return own.settleTx(ctx, tx)
}

// replacedTrackTx is the track that has this file and no other, 0 for none: the one a put is about to
// mint another in the place of, when the file has come to hold other audio.
func replacedTrackTx(ctx context.Context, tx *sql.Tx, fileID int64) (id int64, err error) {
	err = tx.QueryRowContext(ctx, `SELECT jf.item_id FROM item_file jf JOIN playable_item pi ON pi.id = jf.item_id AND pi.kind = 'track'
		WHERE jf.file_id = ? AND jf.start_frames IS NULL AND jf.end_frames IS NULL
			AND NOT EXISTS (SELECT 1 FROM item_file o WHERE o.item_id = jf.item_id AND o.file_id <> jf.file_id)
			AND NOT EXISTS (SELECT 1 FROM item_file o WHERE o.file_id = jf.file_id AND o.item_id <> jf.item_id)`, fileID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return id, err
}

// seedReplacedTx gives a track just minted what a scan of the one it replaces would have kept: its
// locks with the values, credits, lyrics and pictures under them, the fills the put carried over
// (overlayStoredTrackTx, which read was), and the album somebody put it on. The rest follows with the
// fold (foldItemIntoTx).
func seedReplacedTx(ctx context.Context, tx *sql.Tx, was *scanPrior, itemID int64, title itemTitle, tr model.Track, preserveLocks bool) error {
	var fields, roles, pictures []string
	lyrics := false
	for f, r := range was.rows {
		locked := r.locked && preserveLocks
		if _, holds := rowReproduces(f, r.value.String, title, tr); strings.HasPrefix(f, "tag.") || !locked && !(fillSource(r.source) && r.value.Valid && holds) {
			continue
		}
		fields = append(fields, f)
		if !locked {
			continue
		}
		if role, ok := model.CutCreditPrefix(f); ok {
			roles = append(roles, role)
		} else if role, ok := model.CutArtRolePrefix(f); ok {
			pictures = append(pictures, role)
		} else if f == "art" {
			pictures = append(pictures, string(model.ArtRoleFront))
		}
		lyrics = lyrics || f == "lyrics"
	}
	for _, c := range []struct {
		of []string
		q  string
	}{
		{fields, `INSERT INTO field_provenance(item_id, field, source, provider, locked, value, updated_at, lock_source, lock_provider)
			SELECT ?, field, source, provider, locked, value, updated_at, lock_source, lock_provider FROM field_provenance WHERE item_id = ? AND field IN `},
		{roles, `INSERT INTO item_contributor(item_id, artist_id, role, position, instruments)
			SELECT ?, artist_id, role, position, instruments FROM item_contributor WHERE item_id = ? AND role IN `},
		{pictures, `INSERT INTO art_map(entity_type, entity_id, source_hash, role, source, provider, source_url, updated_at)
			SELECT entity_type, ?, source_hash, role, source, provider, source_url, updated_at FROM art_map WHERE entity_type = 'track' AND entity_id = ? AND role IN `},
	} {
		if len(c.of) == 0 {
			continue
		}
		args := []any{itemID, was.itemID}
		for _, v := range c.of {
			args = append(args, v)
		}
		if _, err := tx.ExecContext(ctx, c.q+placeholders(len(c.of)), args...); err != nil {
			return err
		}
	}
	if lyrics {
		if _, err := tx.ExecContext(ctx, `INSERT INTO lyrics(item_id, source, provider, synced, unsynced, lines, by_name, updated_at)
			SELECT ?, source, provider, synced, unsynced, lines, by_name, updated_at FROM lyrics WHERE item_id = ?`, itemID, was.itemID); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE track SET album_id = o.album_id, album_held = 1, held_own_id = o.held_own_id, held_key = o.held_key, held_at = o.held_at
		FROM track o WHERE track.item_id = ? AND o.item_id = ? AND o.album_held = 1 AND o.album_id IS NOT NULL`, itemID, was.itemID)
	return err
}

// foldItemTagsTx brings across the loser's custom tags a scan of the survivor would keep,
// a locked key (unless the put ignores locks) or one a fill wrote with the value still
// held, with their provenance, where the survivor holds nothing under the key. A key a book
// holds as a field stays behind on a book, and a value the loser's own file stated is the
// survivor's files' to state.
func foldItemTagsTx(ctx context.Context, tx *sql.Tx, loser, survivor int64, kind string, preserveLocks bool) error {
	prov, err := tagProvenanceTx(ctx, tx, loser)
	if err != nil || len(prov) == 0 {
		return err
	}
	tags, err := loadItemTagsTx(ctx, tx, loser)
	if err != nil {
		return err
	}
	held, err := loadItemTagsTx(ctx, tx, survivor)
	if err != nil {
		return err
	}
	heldProv, err := tagProvenanceTx(ctx, tx, survivor)
	if err != nil {
		return err
	}
	moved := false
	for key, row := range prov {
		vs := tags[key]
		keep := len(vs) > 0 && ((row.locked && preserveLocks) || (fillSource(row.source) && row.value == strings.Join(vs, "; ")))
		_, has := held[key]
		_, hasRow := heldProv[key]
		if !keep || has || hasRow || model.IsReservedTagKey(key) ||
			(kind == string(model.KindBook) && slices.Contains(model.BookOwnedTagKeys(), key)) {
			continue
		}
		if err := writeItemTagTx(ctx, tx, survivor, key, vs); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO field_provenance(item_id, field, source, provider, locked, value, updated_at, lock_source, lock_provider)
			SELECT ?, field, source, provider, locked, value, updated_at, lock_source, lock_provider FROM field_provenance WHERE item_id = ? AND field = ?`,
			survivor, loser, model.TagLockField(key)); err != nil {
			return err
		}
		moved = true
	}
	if !moved {
		return nil
	}
	return rebuildItemSearchFTSTx(ctx, tx, survivor, kind)
}

func folds(kind string) bool {
	return kind == string(model.KindTrack) || kind == string(model.KindBook)
}

// playRow is a play_state row less its keys.
type playRow struct {
	position, played, finished, count int64
	rating, starredAt, lastPlayed     sql.NullInt64
	lastProgress, ratingChanged       sql.NullInt64
	starredChanged, playedChanged     sql.NullInt64
	updated                           int64
}

const playRowCols = `position_ms, played, finished, play_count, rating, starred_at, last_played_at,
	last_progress_at, rating_changed_at, starred_changed_at, played_changed_at, updated_at`

func (r *playRow) fields() []any {
	return []any{&r.position, &r.played, &r.finished, &r.count, &r.rating, &r.starredAt, &r.lastPlayed,
		&r.lastProgress, &r.ratingChanged, &r.starredChanged, &r.playedChanged, &r.updated}
}

// foldPlayStateTx merges each user's play state on loser into theirs on survivor. Plays
// add up and played holds if either was played. A part of the survivor (a book's part, or
// a rip's track folding into its file) brings its star whenever the survivor is not
// starred, since the whole is starred when any of its parts was, with the later of the two
// change stamps so a replayed unstar older than the survivor's own cannot undo it, and an
// unstar's stamp only where the survivor has none; its rating comes across with its change
// stamp only where the survivor has none, the way an entity merge folds it
// (repointEntityPlayState). Into a track that held the same recording as the loser, the
// later change of each wins. The resume position follows the latest listening: the
// loser's comes across when the survivor has none or an older one, placed by span, the
// part's place in the survivor, always inside that part: a part finished leaves the
// listener at its last moment, so the part after it is heard next. A part finished is not
// its whole finished, so finished comes across only from a whole recording.
func foldPlayStateTx(ctx context.Context, tx *sql.Tx, loser, survivor int64, span partSpan, part bool) error {
	rows, err := tx.QueryContext(ctx, "SELECT user_id, "+playRowCols+" FROM play_state WHERE item_id = ?", loser)
	if err != nil {
		return err
	}
	type userRow struct {
		user int64
		row  playRow
	}
	var los []userRow
	for rows.Next() {
		var u userRow
		if err := rows.Scan(append([]any{&u.user}, u.row.fields()...)...); err != nil {
			rows.Close()
			return err
		}
		los = append(los, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, u := range los {
		lo := u.row
		switch {
		case !lo.lastProgress.Valid:
		case part && lo.finished == 1:
			lo.position = span.inside(span.length)
		default:
			lo.position = span.inside(lo.position)
		}
		if part {
			lo.finished = 0
		}
		var m playRow
		err := tx.QueryRowContext(ctx, "SELECT "+playRowCols+" FROM play_state WHERE user_id = ? AND item_id = ?",
			u.user, survivor).Scan(m.fields()...)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			m = lo
		case err != nil:
			return err
		default:
			m.count += lo.count
			m.played = max(m.played, lo.played)
			m.finished = max(m.finished, lo.finished)
			m.playedChanged = laterStamp(m.playedChanged, lo.playedChanged)
			m.lastPlayed = laterStamp(m.lastPlayed, lo.lastPlayed)
			m.updated = max(m.updated, lo.updated)
			if part {
				if !m.rating.Valid && !m.ratingChanged.Valid {
					m.rating, m.ratingChanged = lo.rating, lo.ratingChanged
				}
				switch {
				case !m.starredAt.Valid && lo.starredAt.Valid:
					m.starredAt, m.starredChanged = lo.starredAt, laterStamp(m.starredChanged, lo.starredChanged)
				case !m.starredAt.Valid && !m.starredChanged.Valid:
					m.starredChanged = lo.starredChanged
				}
			} else {
				if newerChange(lo.ratingChanged, m.ratingChanged) || (!m.rating.Valid && !m.ratingChanged.Valid) {
					m.rating, m.ratingChanged = lo.rating, lo.ratingChanged
				}
				if newerChange(lo.starredChanged, m.starredChanged) || (!m.starredAt.Valid && !m.starredChanged.Valid) {
					m.starredAt, m.starredChanged = lo.starredAt, lo.starredChanged
				}
			}
			if lo.lastProgress.Valid && (!m.lastProgress.Valid || lo.lastProgress.Int64 > m.lastProgress.Int64) {
				m.position, m.lastProgress = lo.position, lo.lastProgress
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO play_state(user_id, item_id, `+playRowCols+`)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(user_id, item_id) DO UPDATE SET position_ms = excluded.position_ms, played = excluded.played,
				finished = excluded.finished, play_count = excluded.play_count, rating = excluded.rating,
				starred_at = excluded.starred_at, last_played_at = excluded.last_played_at,
				last_progress_at = excluded.last_progress_at, rating_changed_at = excluded.rating_changed_at,
				starred_changed_at = excluded.starred_changed_at, played_changed_at = excluded.played_changed_at,
				updated_at = excluded.updated_at`,
			u.user, survivor, m.position, m.played, m.finished, m.count, m.rating, m.starredAt, m.lastPlayed,
			m.lastProgress, m.ratingChanged, m.starredChanged, m.playedChanged, m.updated); err != nil {
			return err
		}
	}
	if len(los) == 0 {
		return nil
	}
	return playStateMovedTx(ctx, tx, survivor)
}

// finishedByTx returns the users who finished every one of items, each with the latest
// stamp their finishes carry.
func finishedByTx(ctx context.Context, tx *sql.Tx, items []int64) (map[int64]sql.NullInt64, error) {
	if len(items) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(items)+1)
	for _, id := range items {
		args = append(args, id)
	}
	rows, err := tx.QueryContext(ctx, `SELECT user_id, MAX(played_changed_at) FROM play_state
		WHERE finished = 1 AND item_id IN `+placeholders(len(items))+` GROUP BY user_id HAVING COUNT(*) = ?`,
		append(args, len(items))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]sql.NullInt64{}
	for rows.Next() {
		var user int64
		var stamp sql.NullInt64
		if err := rows.Scan(&user, &stamp); err != nil {
			return nil, err
		}
		out[user] = stamp
	}
	return out, rows.Err()
}

// finishTx marks each of items played and finished for the users in by, with the stamp
// their finish carried where it is the later one, and announces each item it changed.
func finishTx(ctx context.Context, tx *sql.Tx, items []int64, by map[int64]sql.NullInt64, now int64) error {
	for _, id := range items {
		changed := false
		for user, stamp := range by {
			r, err := tx.ExecContext(ctx, `INSERT INTO play_state(user_id, item_id, played, finished, played_changed_at, updated_at)
				VALUES (?, ?, 1, 1, ?, ?)
				ON CONFLICT(user_id, item_id) DO UPDATE SET played = 1, finished = 1, updated_at = excluded.updated_at,
					played_changed_at = CASE WHEN excluded.played_changed_at > COALESCE(play_state.played_changed_at, 0)
						THEN excluded.played_changed_at ELSE play_state.played_changed_at END
				WHERE play_state.finished = 0 OR excluded.played_changed_at > COALESCE(play_state.played_changed_at, 0)`,
				user, id, stamp, now)
			if err != nil {
				return err
			}
			n, err := r.RowsAffected()
			if err != nil {
				return err
			}
			changed = changed || n > 0
		}
		if changed {
			if err := playStateMovedTx(ctx, tx, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// newerChange reports whether change stamp a is set and later than b.
func newerChange(a, b sql.NullInt64) bool {
	return a.Valid && (!b.Valid || a.Int64 > b.Int64)
}

// laterStamp is the later of two optional stamps.
func laterStamp(a, b sql.NullInt64) sql.NullInt64 {
	if !a.Valid || (b.Valid && b.Int64 > a.Int64) {
		return b
	}
	return a
}
