package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// lyricLineJSON is the stored shape of one synced lyric line.
type lyricLineJSON struct {
	MS   int64  `json:"ms"`
	Text string `json:"text"`
}

// putLyricsTx writes (or clears) an item's lyrics row. It is idempotent: it
// compares the desired lyrics against the stored row (source and provider included,
// so a re-attribution is a real change) and writes only on a difference, so it can
// run on every scan (catching an added/edited .lrc sidecar) without churning a no-op
// rescan. Empty/nil lyrics delete any existing row so the table stays sparse; synced
// lines, on the clock of the item's file, are stored as a JSON array in the order model.NormalizeSyncedLines gives them,
// whatever order the writer sent, so every read is in time order and lines sent again
// with their times in another order are no change. It reports whether it changed the
// stored row, so the sidecar-update seam can emit a delta only on a real change.
// preserveLock, when true, makes a would-be change to a user-locked lyrics row a
// no-op, so a scan/enrich pass never overwrites a curated edit. SetItemLyrics passes
// false (it is the authoritative user write). keepFill is a scan's: lyrics enrichment
// fetched stay while neither the file nor a sidecar carries any, the rule a scalar fill
// follows (overlayStoredTrackTx).
func putLyricsTx(ctx context.Context, tx *sql.Tx, itemID int64, ly *model.Lyrics, preserveLock, keepFill bool) (bool, error) {
	// Desired row (empty source means "no lyrics row").
	var wantSource, wantProvider, wantUnsynced, wantLines string
	wantSynced, wantByName := 0, foundByName(ly)
	if ly.HasContent() {
		// Refuse a source this column cannot hold, the way setEntityArtRoleTx refuses an
		// unstorable cover. Without it an unstamped producer falls through to
		// wantSource == "", which reads as "no lyrics desired" and drops the words with no
		// error, and a fetched lyric could be stored without naming who fetched it.
		attr := model.Attribution{Source: ly.Source, Provider: ly.Provider}
		if err := checkAttribution(attr, attr.ValidForLyrics, "store.putLyrics"); err != nil {
			return false, err
		}
		wantSource, wantProvider, wantUnsynced = string(ly.Source), ly.Provider, ly.Unsynced
		if len(ly.Synced) > 0 {
			wantSynced = 1
			arr := make([]lyricLineJSON, len(ly.Synced))
			for i, l := range model.NormalizeSyncedLines(ly.Synced) {
				arr[i] = lyricLineJSON{MS: l.TimeMS, Text: l.Text}
			}
			b, err := json.Marshal(arr)
			if err != nil {
				return false, err
			}
			wantLines = string(b)
		}
	}

	// Stored row (NULL columns scan as empty strings, matching the want defaults).
	var curSource, curProvider, curUnsynced, curLines sql.NullString
	var curSynced, curByName sql.NullInt64
	err := tx.QueryRowContext(ctx,
		"SELECT source, provider, synced, unsynced, lines, by_name FROM lyrics WHERE item_id = ?", itemID).
		Scan(&curSource, &curProvider, &curSynced, &curUnsynced, &curLines, &curByName)
	exists := !errors.Is(err, sql.ErrNoRows)
	if err != nil && exists {
		return false, err
	}
	if wantSource == "" && keepFill && curSource.String == string(model.SourceEnrichment) {
		return false, nil
	}

	// Decide whether a write is even needed before consulting the lock, so an
	// unchanged rescan neither writes nor pays a lock lookup.
	changeNeeded := exists
	if wantSource != "" {
		changeNeeded = !(exists && curSource.String == wantSource && curProvider.String == wantProvider &&
			int(curSynced.Int64) == wantSynced && (curByName.Int64 == 1) == wantByName &&
			curUnsynced.String == wantUnsynced && curLines.String == wantLines)
	}
	if !changeNeeded {
		return false, nil
	}
	// A user-locked lyrics row is preserved against scan/enrich re-derivation.
	if preserveLock {
		locked, err := fieldLockedTx(ctx, tx, itemID, "lyrics")
		if err != nil {
			return false, err
		}
		if locked {
			return false, nil
		}
	}

	if wantSource == "" { // no lyrics desired
		_, derr := tx.ExecContext(ctx, "DELETE FROM lyrics WHERE item_id = ?", itemID)
		return derr == nil, derr
	}

	var linesArg any
	if wantLines != "" {
		linesArg = wantLines
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO lyrics(item_id, source, provider, synced, unsynced, lines, by_name, updated_at) VALUES (?,?,?,?,?,?,?,?)
		 ON CONFLICT(item_id) DO UPDATE SET
		   source=excluded.source, provider=excluded.provider, synced=excluded.synced,
		   unsynced=excluded.unsynced, lines=excluded.lines, by_name=excluded.by_name, rematch=0, updated_at=excluded.updated_at`,
		itemID, wantSource, wantProvider, wantSynced, nullStr(wantUnsynced), linesArg, boolInt(wantByName), nowNS())
	if err != nil {
		return false, err
	}
	return true, nil
}

// foundByName reports whether the times of a provider's lines are tied to no length.
func foundByName(ly *model.Lyrics) bool {
	return ly != nil && ly.ByName && ly.Source == model.SourceEnrichment
}

// lyricsMatchedTx has an item's lyrics answer for the length it has now, the same words given again
// included, which putLyricsTx writes nothing for.
func lyricsMatchedTx(ctx context.Context, tx *sql.Tx, itemID int64) error {
	_, err := tx.ExecContext(ctx, "UPDATE lyrics SET rematch = 0 WHERE item_id = ? AND rematch = 1", itemID)
	return err
}

// onTrimClock reads lines timed by a track's file on the clock of its trim. Those outside it are
// left out, but for what is still up as the track starts, which is at 0.
func onTrimClock(lines []model.SyncedLine, start, end int64) []model.SyncedLine {
	first := 0
	for i, l := range lines {
		if l.TimeMS > start {
			break
		}
		if l.TimeMS > lines[first].TimeMS {
			first = i
		}
	}
	var out []model.SyncedLine
	for _, l := range lines[first:] {
		if end > 0 && l.TimeMS >= end {
			break
		}
		out = append(out, model.SyncedLine{TimeMS: max(l.TimeMS-start, 0), Text: l.Text})
	}
	return out
}

// onFileClock is lines timed by a trim that starts at start as the file's clock has them.
func onFileClock(lines []model.SyncedLine, start int64) []model.SyncedLine {
	out := slices.Clone(model.NormalizeSyncedLines(lines))
	for i := range out {
		out[i].TimeMS += start
	}
	return out
}

// LyricsByItem returns an item's stored lyrics on the clock it plays by, or CodeNotFound when it
// has none, or its trim leaves none.
func (s *Store) LyricsByItem(ctx context.Context, itemPID model.PID) (*model.Lyrics, error) {
	return s.lyrics(ctx, "store.LyricsByItem", itemPID, false)
}

// FileLyricsByItem is LyricsByItem on the clock of the item's file, with the lines a trim leaves out.
func (s *Store) FileLyricsByItem(ctx context.Context, itemPID model.PID) (*model.Lyrics, error) {
	return s.lyrics(ctx, "store.FileLyricsByItem", itemPID, true)
}

func (s *Store) lyrics(ctx context.Context, op string, itemPID model.PID, ofFile bool) (*model.Lyrics, error) {
	var source, provider string
	var synced int
	var updatedAt int64
	var unsynced, lines sql.NullString
	var c clock
	out := &model.Lyrics{ItemPID: itemPID, OfFile: ofFile}
	none := func() error { return waxerr.New(waxerr.CodeNotFound, op, "no lyrics for item: "+string(itemPID)) }
	err := s.rdb().QueryRowContext(ctx,
		`SELECT ly.source, ly.provider, ly.synced, ly.unsynced, ly.lines, ly.by_name, ly.updated_at,
		        COALESCE(t.clock_start_ms, 0), COALESCE(t.clock_end_ms, 0)
		 FROM lyrics ly JOIN playable_item pi ON pi.id = ly.item_id`+clockJoin("ly.item_id")+`
		 WHERE pi.pid = ?`, string(itemPID)).Scan(&source, &provider, &synced, &unsynced, &lines, &out.ByName, &updatedAt, &c.start, &c.end)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, none()
	}
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	out.Source, out.Provider, out.Unsynced, out.UpdatedAt = model.ProvenanceSource(source), provider, unsynced.String, updatedAt
	if lines.Valid && lines.String != "" {
		var arr []lyricLineJSON
		if err := json.Unmarshal([]byte(lines.String), &arr); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeInternal, op, err)
		}
		out.Synced = make([]model.SyncedLine, len(arr))
		for i, l := range arr {
			out.Synced[i] = model.SyncedLine{TimeMS: l.MS, Text: l.Text}
		}
	}
	switch {
	case ofFile && out.ByName:
		// Heard now at the times they have, they are of the file from here on.
		out.Synced, out.ByName = onFileClock(out.Synced, c.start), false
	case !ofFile && !out.ByName && c != (clock{}):
		if out.Synced = onTrimClock(out.Synced, c.start, c.end); !out.HasContent() {
			return nil, none()
		}
	}
	return out, nil
}
