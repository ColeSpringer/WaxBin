package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// lockKindTx pins an item's kind for a put whose caller forced it against the rule, and
// reports whether that changed the row.
func lockKindTx(ctx context.Context, tx *sql.Tx, itemID int64, by model.Attribution, now int64) (bool, error) {
	return itemFieldKey(itemID, model.KindLockField).lockTx(ctx, tx, model.SourceUser, by.OrUser(), now)
}

// windowedTx reports whether an item is a window of a file, a cue track.
func windowedTx(ctx context.Context, tx *sql.Tx, itemID int64) (bool, error) {
	var windowed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM item_file
		WHERE item_id = ? AND role = 'primary' AND start_frames IS NOT NULL)`, itemID).Scan(&windowed)
	return windowed, err
}

// LockKinds pins the kind of each item pids names as by's, emitting an update for
// an item whose lock changed. A cue track is passed over, its kind following its rip.
func (s *Store) LockKinds(ctx context.Context, pids []model.PID, by model.Attribution) error {
	const op = "store.LockKinds"
	by, err := checkLockHolder(by, op)
	if err != nil {
		return err
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		now := nowNS()
		for _, pid := range pids {
			itemID, kind, err := itemIDKindByPIDTx(ctx, tx, pid, op)
			if err != nil {
				return err
			}
			if !curatableFieldForKind(kind, model.KindLockField) {
				return waxerr.New(waxerr.CodeInvalid, op, "a "+kind+" item's kind cannot be locked")
			}
			windowed, err := windowedTx(ctx, tx, itemID)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if windowed {
				continue
			}
			changed, err := lockKindTx(ctx, tx, itemID, by, now)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if changed {
				if err := appendChange(ctx, tx, "item", pid, model.OpUpdate); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
		}
		return nil
	})
}

// KindTargets reads, for each item pids names in order, what a kind change needs: its
// kind, its kind lock and its files, primary and parts in reading order before
// alternates. An unknown pid is CodeNotFound.
func (s *Store) KindTargets(ctx context.Context, pids []model.PID) ([]model.KindTarget, error) {
	const op = "store.KindTargets"
	out := make([]model.KindTarget, 0, len(pids))
	for _, pid := range pids {
		t := model.KindTarget{ItemPID: pid}
		var id int64
		err := s.rdb().QueryRowContext(ctx, `SELECT pi.id, pi.kind, fp.item_id IS NOT NULL, COALESCE(fp.lock_source, ''), COALESCE(fp.lock_provider, '')
			FROM playable_item pi LEFT JOIN field_provenance fp ON fp.item_id = pi.id AND fp.field = 'kind' AND fp.locked = 1
			WHERE pi.pid = ?`, string(pid)).Scan(&id, &t.Kind, &t.KindLocked, &t.LockedBy.Source, &t.LockedBy.Provider)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, waxerr.New(waxerr.CodeNotFound, op, "no such item: "+string(pid))
		}
		if err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		rows, err := s.rdb().QueryContext(ctx, `SELECT f.pid, f.path, f.display_path, COALESCE(f.essence_hash, ''),
				COALESCE(f.codec, ''), COALESCE(f.duration_ms, 0), itf.role,
				itf.position, f.library_id, itf.start_frames IS NOT NULL OR itf.end_frames IS NOT NULL,
				EXISTS(SELECT 1 FROM item_file o WHERE o.file_id = f.id AND o.item_id <> itf.item_id),
				EXISTS(SELECT 1 FROM chapter c WHERE c.book_item_id = itf.item_id AND c.file_id = f.id AND c.source = 'embedded')
			FROM item_file itf JOIN file f ON f.id = itf.file_id
			WHERE itf.item_id = ?
			ORDER BY itf.role = 'alternate', itf.position, f.rel_path, f.id`, id)
		if err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		for rows.Next() {
			var f model.KindTargetFile
			if err := rows.Scan(&f.FilePID, &f.Path, &f.DisplayPath, &f.Essence, &f.Codec, &f.DurationMS, &f.Role,
				&f.Position, &f.LibraryID, &f.Windowed, &f.Shared, &f.Embedded); err != nil {
				rows.Close()
				return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			t.Files = append(t.Files, f)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, t)
	}
	return out, nil
}

// FollowFile makes a file an alternate of the item that anchor, another file, backs as a
// primary or part, at anchor's position, and settles the items the file leaves as a put's
// link does, an item left with no file folding into anchor's. A kind change uses it for a
// copy it cannot read, its file not on disk, so the copy goes where the file it copies
// went, recording the items folded under its job (item_lineage). It returns that item and
// the items folded, and does nothing when anchor backs no whole-file edge or the file is
// that item's alternate already.
func (s *Store) FollowFile(ctx context.Context, filePID, anchorPID, job model.PID) (model.PID, []model.PID, error) {
	const op = "store.FollowFile"
	var into model.PID
	var folded []model.PID
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		var fileID int64
		var essence string
		err := tx.QueryRowContext(ctx, "SELECT id, COALESCE(essence_hash, '') FROM file WHERE pid = ?", string(filePID)).Scan(&fileID, &essence)
		if errors.Is(err, sql.ErrNoRows) {
			return waxerr.New(waxerr.CodeNotFound, op, "no such file: "+string(filePID))
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		var itemID int64
		var position int
		var kind string
		err = tx.QueryRowContext(ctx, `SELECT pi.id, pi.pid, pi.kind, itf.position FROM item_file itf
			JOIN file f ON f.id = itf.file_id JOIN playable_item pi ON pi.id = itf.item_id
			WHERE f.pid = ? AND itf.role IN ('primary', 'part') AND itf.start_frames IS NULL
			ORDER BY itf.role = 'primary' DESC LIMIT 1`, string(anchorPID)).Scan(&itemID, &into, &kind, &position)
		if errors.Is(err, sql.ErrNoRows) {
			into = ""
			return nil
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		var held bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM item_file
			WHERE item_id = ? AND file_id = ? AND role = 'alternate')`, itemID, fileID).Scan(&held); err != nil || held {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		dep, err := departingTx(ctx, tx, fileID, essence, itemID, true)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		orphans, err := queryInt64sTx(ctx, tx, "SELECT DISTINCT item_id FROM item_file WHERE file_id = ? AND item_id <> ?", fileID, itemID)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		link := `INSERT INTO item_file(item_id, file_id, role, position)
			SELECT ?, ?, 'alternate', COALESCE(MAX(position), 0) + 1 FROM item_file WHERE item_id = ?`
		args := []any{itemID, fileID, itemID}
		if kind == string(model.KindBook) {
			link, args = "INSERT INTO item_file(item_id, file_id, role, position) VALUES (?, ?, 'alternate', ?)", []any{itemID, fileID, position}
		}
		for _, st := range []struct {
			q    string
			args []any
		}{{"DELETE FROM item_file WHERE file_id = ?", []any{fileID}}, {link, args}} {
			if _, err := tx.ExecContext(ctx, st.q, st.args...); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		affected := newAffectedRollups()
		o, err := reconcileOrphansTx(ctx, tx, orphans, dep, affected)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		folded = o.folded
		if err := recordLineageTx(ctx, tx, job, absorbedInto(folded, into), nil); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := refreshCopyDiagnosticsTx(ctx, tx, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// The file was not read, so the cover its row holds is what it brings, as a read
		// of it would.
		if _, err := settleFrontTx(ctx, tx, affected, itemID, examinedArt{}, true, true); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !affected.empty() {
			if err := settleFiledTx(ctx, tx, s.log, affected, nowNS()); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if err := affected.announceFrontsTx(ctx, tx); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return waxerr.Wrap(waxerr.CodeIO, op, appendItemUpdateTx(ctx, tx, itemID))
	})
	if err != nil {
		return "", nil, err
	}
	return into, folded, nil
}

// WholeFileOwner returns the item a whole-file edge on the file backs, a primary or part
// before an alternate, or "" when only a cue track's window holds it or nothing does.
func (s *Store) WholeFileOwner(ctx context.Context, filePID model.PID) (model.PID, error) {
	const op = "store.WholeFileOwner"
	var pid model.PID
	err := s.rdb().QueryRowContext(ctx, `SELECT pi.pid FROM file f
		JOIN item_file itf ON itf.file_id = f.id AND itf.start_frames IS NULL
		JOIN playable_item pi ON pi.id = itf.item_id
		WHERE f.pid = ? ORDER BY itf.role = 'alternate', itf.item_id LIMIT 1`, string(filePID)).Scan(&pid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return pid, waxerr.Wrap(waxerr.CodeIO, op, err)
}

// standingItemCols reads what a file's standing takes from its item (alias pi).
const standingItemCols = `pi.pid, pi.kind,
	EXISTS(SELECT 1 FROM field_provenance fp WHERE fp.item_id = pi.id AND fp.field = 'kind' AND fp.locked = 1),
	COALESCE(pi.identity_key, ''), pi.title,
	(SELECT COUNT(*) FROM item_file e WHERE e.item_id = pi.id AND e.role IN ('primary', 'part')),
	(SELECT pf.path FROM item_file pe JOIN file pf ON pf.id = pe.file_id WHERE pe.item_id = pi.id AND pe.role = 'primary' LIMIT 1)`

// standingCols reads a file's standing from its whole-file edge (alias itf) and item (pi).
const standingCols = `f.path, f.staged_name, COALESCE(f.essence_hash, ''), itf.role, ` + standingItemCols

const standingFrom = ` FROM file f
	JOIN item_file itf ON itf.file_id = f.id AND itf.start_frames IS NULL
	JOIN playable_item pi ON pi.id = itf.item_id`

// scanStanding reads a file's standing, which another recording saved over the file (essence, ""
// for one not asked about) has no name of an import's from.
func scanStanding(sc rowScanner, essence string) (*model.FileStanding, error) {
	var st model.FileStanding
	var held string
	var book model.FolderBook
	if err := sc.Scan(&st.Path, &st.StagedName, &held, &st.Role, &st.ItemPID, &st.Kind, &st.KindLocked,
		&book.Key, &book.Title, &book.Files, &book.Primary); err != nil {
		return nil, err
	}
	if st.Kind == model.KindBook {
		book.ItemPID = st.ItemPID
		st.Book = &book
	}
	if essence != "" && held != essence && !essenceRekeyed(held, essence, true) {
		st.StagedName = ""
	}
	return &st, nil
}

// trashStandingQ reads the standing of the item a file backed when the trash took it,
// from the journal's newest active entry, while its pid still names an item of the kind it
// was; %s names the column it matches.
const trashStandingQ = `SELECT t.orig_path, COALESCE((SELECT rf.staged_name FROM removed_file rf WHERE rf.essence_hash = t.essence_hash), ''), COALESCE(t.essence_hash, ''), '', ` + standingItemCols + `
	FROM trash t JOIN playable_item pi ON pi.pid = t.item_pid AND (t.item_kind = '' OR pi.kind = t.item_kind)
	WHERE t.restored_at IS NULL AND t.%s = ? ORDER BY t.library_id IS ? DESC, t.trashed_at DESC LIMIT 1`

// FileStanding returns what the catalog holds behind the file at path: the item its own
// row backs, else the item a row with the same audio backs (a moved file not yet relinked,
// or a copy), a row in this library first, else one holding the same bytes (a file moved
// before its first read under an extent a tag library bump renamed), else the item the
// trash journal says the file backed when the trash took it, so a file put back by hand is
// the item it was, else the item its audio backed when it was deleted or its library removed, so a
// root added back is, but for a file taken back, which was never imported as far as its host
// goes. A primary or part edge outranks an alternate. It is nil when nothing
// holds the file or its audio.
func (s *Store) FileStanding(ctx context.Context, libraryID int64, path []byte, essence, content string) (*model.FileStanding, error) {
	const op = "store.FileStanding"
	lookups := []struct {
		q    string
		args []any
		skip bool
	}{
		{`SELECT ` + standingCols + standingFrom + `
			WHERE f.path = ? ORDER BY itf.role = 'alternate', itf.item_id LIMIT 1`, []any{path}, false},
		{`SELECT ` + standingCols + standingFrom + `
			WHERE f.essence_hash = ? ORDER BY f.library_id = ? DESC, itf.role = 'alternate', f.id, itf.item_id LIMIT 1`,
			[]any{essence, libraryID}, essence == ""},
		{`SELECT ` + standingCols + standingFrom + `
			WHERE f.content_hash = ? ORDER BY f.library_id = ? DESC, itf.role = 'alternate', f.id, itf.item_id LIMIT 1`,
			[]any{content, libraryID}, content == ""},
		{fmt.Sprintf(trashStandingQ, "orig_path"), []any{path, libraryID}, false},
		{fmt.Sprintf(trashStandingQ, "essence_hash"), []any{essence, libraryID}, essence == ""},
		{`SELECT rf.path, rf.staged_name, rf.essence_hash, '', ` + standingItemCols + ` FROM removed_file rf
			JOIN playable_item pi ON pi.id = rf.item_id AND pi.kind = rf.item_kind WHERE rf.essence_hash = ? AND rf.taken_back = 0`, []any{essence}, essence == ""},
	}
	for _, l := range lookups {
		if l.skip {
			continue
		}
		st, err := scanStanding(s.rdb().QueryRowContext(ctx, l.q, l.args...), essence)
		if !errors.Is(err, sql.ErrNoRows) {
			return st, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return nil, nil
}

// folderStandingQ lists the standing of a library's files in a path range. The unary plus
// keeps the planner off file_library, which would walk every file of the library rather
// than seek the range on the path index.
const folderStandingQ = `SELECT ` + standingCols + standingFrom + `
	WHERE +f.library_id = ? AND f.path >= ? AND f.path < ?
	ORDER BY f.path, itf.role = 'alternate', itf.item_id`

// FolderStanding returns the standing of each cataloged file directly in folder or in a
// disc folder under it, in path order, a file's primary or part edge before an alternate.
func (s *Store) FolderStanding(ctx context.Context, libraryID int64, root, folder string) ([]model.FileStanding, error) {
	const op = "store.FolderStanding"
	lo := []byte(folder + string(filepath.Separator))
	rows, err := s.rdb().QueryContext(ctx, folderStandingQ, libraryID, lo, prefixUpperBound(lo))
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.FileStanding
	for rows.Next() {
		st, err := scanStanding(rows, "")
		if err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if n := len(out); n > 0 && string(out[n-1].Path) == string(st.Path) {
			continue
		}
		if pathx.SamePath(identity.AlbumFolder(root, string(st.Path)), folder) {
			out = append(out, *st)
		}
	}
	return out, waxerr.Wrap(waxerr.CodeIO, op, rows.Err())
}

// rekindItemForFileTx turns the item a file is the sole primary of into kind, in place,
// for a put of kind whose key no item holds: the item keeps its pid and everything keyed
// by it (play state, bookmarks, playlist entries, sessions, the queue, acquisition, custom
// tags, cover) and takes key, while what only the old kind had goes: its subtype row (the
// genre and date carry into the new one), contributors, chapters or lyrics, enrichment
// markers, and the provenance and owed rows of any field but genre, year, date, art, acquisition,
// a custom tag or an art role. A title or an mbid means another thing on each kind (a
// song's title against a book's, a recording against a release), and the kind lock pinned
// the kind that is gone. The entities the item leaves are refreshed here; the put that
// follows writes the new kind's fields and links. A file holding part of a book with other
// parts, or a window of a rip, leaves its item instead. With held set (locks honoured, the
// kind not forced) a kind lock on the item refuses the change with CodeLocked and
// model.ReasonKindLocked, as a kind change's own check does: the scan read the item before
// the lock was set, and its next read follows the lock. It returns the item's id, 0 when it
// re-kinded nothing. deferred is the put's DeferRollups.
func rekindItemForFileTx(ctx context.Context, tx *sql.Tx, fileID int64, kind model.Kind, key string, held, deferred bool, now int64) (int64, error) {
	var itemID int64
	var from string
	err := tx.QueryRowContext(ctx, `SELECT pi.id, pi.kind FROM item_file itf JOIN playable_item pi ON pi.id = itf.item_id
		WHERE itf.file_id = ? AND itf.role = 'primary' AND itf.start_frames IS NULL
		  AND pi.kind IN ('track', 'book') AND pi.kind <> ?
		  AND (SELECT COUNT(*) FROM item_file e WHERE e.item_id = pi.id AND e.role IN ('primary', 'part')) = 1`,
		fileID, string(kind)).Scan(&itemID, &from)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if held {
		locked, err := fieldLockedTx(ctx, tx, itemID, model.KindLockField)
		if err != nil {
			return 0, err
		}
		if locked {
			return 0, waxerr.New(waxerr.CodeLocked, "store.rekind", "the item's kind is locked as "+from).WithReason(model.ReasonKindLocked)
		}
	}
	affected := newAffectedRollups()
	affected.deferred = deferred
	if err := affected.collect(ctx, tx, itemID); err != nil {
		return 0, err
	}
	contributors, err := contributorArtistIDs(ctx, tx, itemID)
	if err != nil {
		return 0, err
	}
	for _, id := range contributors {
		affected.artists[id] = true
	}

	var genre, date string
	if err := tx.QueryRowContext(ctx, "SELECT genre, date FROM "+from+" WHERE item_id = ?", itemID).Scan(&genre, &date); err != nil &&
		!errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if from == string(model.KindTrack) {
		if err := endTrimTx(ctx, tx, itemID); err != nil {
			return 0, err
		}
	}
	keepField := `field IN ('genre', 'year', 'date', 'art', 'acquisition') OR field LIKE 'tag.%' OR field LIKE 'art.%'`
	keepOwed := `tag_key IN ('genre', 'year', 'date', 'art', 'acquisition') OR tag_key LIKE 'tag.%'`
	// Leaving a book takes its chapters and assignments, entering one a track's lyrics.
	shed := []string{"DELETE FROM lyrics WHERE item_id = ?"}
	if from == string(model.KindBook) {
		shed = []string{"DELETE FROM chapter WHERE book_item_id = ?", "DELETE FROM assigned_part WHERE item_id = ?"}
	}
	stmts := []struct {
		q    string
		args []any
	}{
		{"DELETE FROM " + from + " WHERE item_id = ?", []any{itemID}},
		{"INSERT INTO " + string(kind) + "(item_id, genre, date) VALUES (?, ?, ?)", []any{itemID, genre, date}},
		{"DELETE FROM item_contributor WHERE item_id = ?", []any{itemID}},
		{"DELETE FROM entity_enrichment WHERE entity_type IN ('book', 'lyrics', 'fields') AND entity_id = ?", []any{itemID}},
		{"DELETE FROM field_provenance WHERE item_id = ? AND NOT (" + keepField + ")", []any{itemID}},
		{`DELETE FROM file_diagnostic WHERE origin = 'edit' AND code = 'tag_write_owed' AND NOT (` + keepOwed + `)
			AND file_id IN (SELECT file_id FROM item_file WHERE item_id = ?)`, []any{itemID}},
		{"UPDATE playable_item SET kind = ?, identity_key = ?, updated_at = ? WHERE id = ?", []any{string(kind), key, now, itemID}},
	}
	for _, q := range shed {
		stmts = append(stmts, struct {
			q    string
			args []any
		}{q, []any{itemID}})
	}
	for _, st := range stmts {
		if _, err := tx.ExecContext(ctx, st.q, st.args...); err != nil {
			return 0, err
		}
	}
	if kind == model.KindBook {
		// A book holds these keys as fields, so a lock cannot keep them as custom tags; the
		// put's tag sync then drops the tags themselves.
		owned := model.BookOwnedTagKeys()
		args := []any{itemID}
		for _, k := range owned {
			args = append(args, "tag."+k)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM field_provenance WHERE item_id = ? AND field IN "+placeholders(len(owned)), args...); err != nil {
			return 0, err
		}
	}
	return itemID, settleFiledTx(ctx, tx, quietLog, affected, now)
}
