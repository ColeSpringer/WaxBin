package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"

	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
)

// SetSecret stores (or replaces) a named secret. When a cipher is configured the
// value is sealed at rest (bound to its key as associated data); otherwise it is
// stored in plaintext. Values are never logged or written to a logical export, but
// a full DB backup contains them. A plaintext-mode value literally beginning with
// the reserved sealed-value marker is refused so it can never be misread as sealed.
func (s *Store) SetSecret(ctx context.Context, key, value string) error {
	const op = "store.SetSecret"
	stored, err := s.storedSecret(op, key, value)
	if err != nil {
		return err
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		return waxerr.Wrap(waxerr.CodeIO, op, putSecretTx(ctx, tx, key, stored))
	})
}

// storedSecret is value as the secret table holds it under key: sealed when a cipher
// is configured, and otherwise refused when it would read as sealed.
func (s *Store) storedSecret(op, key, value string) (string, error) {
	if strings.TrimSpace(key) == "" {
		return "", waxerr.New(waxerr.CodeInvalid, op, "empty secret key")
	}
	if s.cipher != nil {
		sealed, err := sealValue(s.cipher, s.cipherKeyID, key, value)
		if err != nil {
			return "", waxerr.Wrap(waxerr.CodeInternal, op, err)
		}
		return sealed, nil
	}
	if looksSealed(value) {
		return "", waxerr.New(waxerr.CodeInvalid, op, "secret value cannot begin with the reserved "+sealPrefix+" marker")
	}
	return value, nil
}

func putSecretTx(ctx context.Context, tx *sql.Tx, key, stored string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO secret(key, value, updated_at) VALUES (?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		key, stored, nowNS())
	return err
}

// GetSecret returns a secret value, or CodeNotFound. A sealed value is opened with
// the configured cipher; a sealed value with no cipher configured is CodeInvalid, and
// a plaintext value (either plaintext mode, or one not yet adopted by ReSealSecrets)
// is returned as-is.
func (s *Store) GetSecret(ctx context.Context, key string) (string, error) {
	const op = "store.GetSecret"
	var v string
	err := s.rdb().QueryRowContext(ctx, "SELECT value FROM secret WHERE key = ?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", waxerr.New(waxerr.CodeNotFound, op, "no such secret: "+key)
	}
	if err != nil {
		return "", waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if looksSealed(v) {
		if s.cipher == nil {
			return "", waxerr.New(waxerr.CodeInvalid, op, "secret is sealed but no cipher is configured: "+key)
		}
		return openValue(s.cipher, key, v)
	}
	return v, nil
}

// DeleteSecret removes a secret (no error if absent).
func (s *Store) DeleteSecret(ctx context.Context, key string) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM secret WHERE key = ?", key)
		return waxerr.Wrap(waxerr.CodeIO, "store.DeleteSecret", err)
	})
}

// BackupTo writes a self-contained byte copy of the catalog to dest via
// VACUUM INTO (which captures committed state and works on a read-only source, so
// a backup can run concurrently with a writer). The copy contains every table,
// the secret table included; port.TrimBackupFile strips secrets from a copy meant
// to leave the host. VACUUM INTO copies the main schema alone, so the thumbnail file
// attached beside it never reaches the copy.
func (s *Store) BackupTo(ctx context.Context, dest string) error {
	const op = "store.BackupTo"
	if strings.TrimSpace(dest) == "" {
		return waxerr.New(waxerr.CodeInvalid, op, "empty backup destination")
	}
	if _, err := s.rdb().ExecContext(ctx, "VACUUM INTO ?", dest); err != nil {
		return waxerr.Wrapf(waxerr.CodeIO, op, err, "backing up to %s", dest)
	}
	// The backup carries the secret table, so restrict it like the live catalog.
	s.restrictSecretFiles(dest)
	return nil
}

// AllPlayStates returns every user's playback state with user and item pids, for
// the logical export. It is ordered for a stable export, and its positions are as stored, on
// the clock of each item's file.
func (s *Store) AllPlayStates(ctx context.Context) ([]model.PlayState, error) {
	const op = "store.AllPlayStates"
	rows, err := s.rdb().QueryContext(ctx, `
		SELECT u.pid, pi.pid, ps.position_ms, ps.played, ps.finished, ps.play_count,
		       ps.rating, ps.starred_at, ps.last_played_at, ps.last_progress_at,
		       ps.rating_changed_at, ps.starred_changed_at, ps.played_changed_at, ps.updated_at
		FROM play_state ps
		JOIN user u ON u.id = ps.user_id
		JOIN playable_item pi ON pi.id = ps.item_id
		ORDER BY u.pid, pi.pid`)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.PlayState
	for rows.Next() {
		var ps model.PlayState
		var userPID, itemPID string
		var rating sql.NullInt64
		var starredAt, lastPlayed, lastProgress, ratingChanged, starredChanged, playedChanged sql.NullInt64
		if err := rows.Scan(&userPID, &itemPID, &ps.PositionMS, &ps.Played, &ps.Finished,
			&ps.PlayCount, &rating, &starredAt, &lastPlayed, &lastProgress,
			&ratingChanged, &starredChanged, &playedChanged, &ps.UpdatedAt); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		ps.UserPID, ps.ItemPID = model.PID(userPID), model.PID(itemPID)
		ps.Rating, ps.HasRating = int(rating.Int64), rating.Valid
		ps.StarredAt, ps.Starred = starredAt.Int64, starredAt.Valid
		ps.LastPlayedAt, ps.LastProgressAt = lastPlayed.Int64, lastProgress.Int64
		ps.RatingChangedAt, ps.StarredChangedAt = ratingChanged.Int64, starredChanged.Int64
		ps.PlayedChangedAt = playedChanged.Int64
		out = append(out, ps)
	}
	return out, rows.Err()
}

// ExportCounts counts what Export would write, under its filters (no podcast
// library, no episodes, and no play state or session on one), in one statement so
// the four figures come from one snapshot. It is the manifest's source when the
// body is not wanted.
func (s *Store) ExportCounts(ctx context.Context) (read.ExportCounts, error) {
	const op = "store.ExportCounts"
	var c read.ExportCounts
	err := s.rdb().QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM library WHERE mode != ?),
		       (SELECT COUNT(*) FROM playable_item WHERE kind != ?),
		       (SELECT COUNT(*) FROM play_state ps JOIN playable_item pi ON pi.id = ps.item_id WHERE pi.kind != ?),
		       (SELECT COUNT(*) FROM play_session ps JOIN playable_item pi ON pi.id = ps.item_id WHERE pi.kind != ?)`,
		string(model.ModePodcast), string(model.KindEpisode), string(model.KindEpisode), string(model.KindEpisode)).
		Scan(&c.Libraries, &c.Items, &c.PlayStates, &c.PlaySessions)
	if err != nil {
		return read.ExportCounts{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return c, nil
}

// ExportCredits streams every credit of the items keep accepts, in item, role, then
// position order, so the export folds them per item in one query rather than one per
// item. It mirrors ItemCredits' join.
func (s *Store) ExportCredits(ctx context.Context, keep func(itemPID model.PID) bool, each func(itemPID model.PID, c model.Contributor) error) error {
	const op = "store.ExportCredits"
	rows, err := s.rdb().QueryContext(ctx, `SELECT pi.pid, a.pid, a.name, ic.role, ic.position
		FROM item_contributor ic
		JOIN playable_item pi ON pi.id = ic.item_id
		JOIN artist a ON a.id = ic.artist_id
		ORDER BY ic.item_id, ic.role, ic.position`)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	for rows.Next() {
		var itemPID, artistPID, role string
		var c model.Contributor
		if err := rows.Scan(&itemPID, &artistPID, &c.Name, &role, &c.Position); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if keep != nil && !keep(model.PID(itemPID)) {
			continue
		}
		c.ArtistPID = model.PID(artistPID)
		c.Role = model.ContributorRole(role)
		if err := each(model.PID(itemPID), c); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return nil
}

// ExportSessions streams the listening log for the export from one read snapshot.
// counted receives, before any row, the number of sessions keep admits, so the
// manifest can be written ahead of them; each admitted session then arrives in
// export order (user, start, pid), an open one with a zero EndedAt. The count and
// the rows come from one read transaction, so they cannot disagree, and the log is
// never held whole: it is the one exported table that grows with listening rather
// than with the catalog.
func (s *Store) ExportSessions(ctx context.Context, keep func(itemPID model.PID) bool, counted func(n int) error, each func(model.PlaySession) error) error {
	const op = "store.ExportSessions"
	conn, err := s.rdb().Conn(ctx)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer tx.Rollback()
	const from = ` FROM play_session ps
		JOIN user u ON u.id = ps.user_id
		JOIN playable_item pi ON pi.id = ps.item_id
		ORDER BY u.pid, ps.started_at, ps.pid`

	n := 0
	rows, err := tx.QueryContext(ctx, "SELECT pi.pid"+from)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			rows.Close()
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if keep(model.PID(pid)) {
			n++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := counted(n); err != nil {
		return err
	}

	rows, err = tx.QueryContext(ctx,
		"SELECT ps.pid, u.pid, pi.pid, ps.started_at, ps.ended_at, ps.ms_played, ps.client"+from)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	for rows.Next() {
		var ps model.PlaySession
		var ended sql.NullInt64
		if err := rows.Scan(&ps.PID, &ps.UserPID, &ps.ItemPID, &ps.StartedAt, &ended, &ps.MsPlayed, &ps.Client); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !keep(ps.ItemPID) {
			continue
		}
		ps.EndedAt = ended.Int64
		if err := each(ps); err != nil {
			return err
		}
	}
	return waxerr.Wrap(waxerr.CodeIO, op, rows.Err())
}

// RelocateLibraryRoot re-points a library (and every file under it) at a new root
// path, for a portable restore onto a different machine or mount. File rel paths
// are preserved, so path = newRoot/rel. The other paths stored under the old root move
// too: the trash journal's (the trash folder is inside the root), so a restore after the
// move puts a file back under the new one, its files' sidecar observations, the folders its
// album keys name, and the organize journal's moves, those of files deleted since included.
// The new root must be absolute.
func (s *Store) RelocateLibraryRoot(ctx context.Context, libPID model.PID, newRoot string) error {
	const op = "store.RelocateLibraryRoot"
	if !filepath.IsAbs(newRoot) {
		return waxerr.New(waxerr.CodeInvalid, op, "new root must be absolute: "+newRoot)
	}
	newRoot = filepath.Clean(newRoot)
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		var libID int64
		var oldRoot []byte
		var oldDisplay string
		err := tx.QueryRowContext(ctx, "SELECT id, root, display_root FROM library WHERE pid = ?", string(libPID)).
			Scan(&libID, &oldRoot, &oldDisplay)
		if errors.Is(err, sql.ErrNoRows) {
			return waxerr.New(waxerr.CodeNotFound, op, "no such library: "+string(libPID))
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE library SET root=?, display_root=? WHERE id=?",
			[]byte(newRoot), newRoot, libID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		// The keys go first, by the folders the files and the trash still name.
		if err := relocateAlbumKeysTx(ctx, tx, libID, string(oldRoot), newRoot); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		// Collect (id, rel) first; the single write connection cannot update while a
		// query is open.
		type fileRel struct {
			id      int64
			rel     []byte
			display string
		}
		rows, err := tx.QueryContext(ctx, "SELECT id, rel_path, display_path FROM file WHERE library_id = ?", libID)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		var files []fileRel
		for rows.Next() {
			var f fileRel
			if err := rows.Scan(&f.id, &f.rel, &f.display); err != nil {
				rows.Close()
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			files = append(files, f)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		named, err := queryInt64sTx(ctx, tx, `SELECT DISTINCT p.file_id FROM item_file p
			JOIN item_file a ON a.item_id = p.item_id AND a.role = 'alternate'
			JOIN file f ON f.id = p.file_id
			WHERE f.library_id = ? AND p.role IN ('primary', 'part')`, libID)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		renamed := make(map[int64]bool, len(named))
		for _, id := range named {
			renamed[id] = true
		}
		for _, f := range files {
			newPath := filepath.Join(newRoot, string(f.rel))
			if _, err := tx.ExecContext(ctx, "UPDATE file SET path=?, display_path=? WHERE id=?",
				[]byte(newPath), newPath, f.id); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if renamed[f.id] {
				if err := renameCopyDetailsTx(ctx, tx, f.id, f.display, newPath); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
		}
		if err := relocateTrashTx(ctx, tx, "library_id = ?", []any{libID}, string(oldRoot), oldDisplay, newRoot); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := relocateBlobsTx(ctx, tx, `SELECT a.rowid, a.path FROM file_aux_state a
			JOIN file f ON f.id = a.file_id WHERE f.library_id = ?`, []any{libID},
			"UPDATE file_aux_state SET path = ? WHERE rowid = ?", 1, string(oldRoot), newRoot); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// A move whose file is gone names no library; reroot leaves those of other roots.
		if err := relocateBlobsTx(ctx, tx, `SELECT j.id, j.src, j.dst FROM organize_journal j
			LEFT JOIN file f ON f.id = j.file_id WHERE f.library_id = ? OR j.file_id IS NULL`, []any{libID},
			"UPDATE organize_journal SET src = ?, dst = ? WHERE id = ?", 2, string(oldRoot), newRoot); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return appendChange(ctx, tx, "library", libPID, model.OpUpdate)
	})
}

// relocateTrashTx moves the trash journal paths of the rows where selects (with args) from
// under oldRoot to the same places under newRoot, the raw paths by the raw root and the
// display paths by the display root: a library's rows for a root move, the rows below a
// folder for a respell. A path outside the old root stays as it is. It moves the journal
// and the moves still pending alike (trashTables).
func relocateTrashTx(ctx context.Context, tx *sql.Tx, where string, args []any, oldRoot, oldDisplay, newRoot string) error {
	for _, table := range trashTables {
		if err := relocateTrashTableTx(ctx, tx, table.name, table.dst, table.dstShown, where, args, oldRoot, oldDisplay, newRoot); err != nil {
			return err
		}
	}
	return nil
}

// trashTables are the tables holding the path a file left and the one it went to, with the
// columns of the second: the trash journal, and what is pending of moves not yet settled
// (RecordPending).
var trashTables = []struct{ name, dst, dstShown string }{
	{"trash", "trash_path", "trash_display"},
	{"file_pending", "dst_path", "dst_display"},
}

func relocateTrashTableTx(ctx context.Context, tx *sql.Tx, table, dst, dstShown, where string, args []any, oldRoot, oldDisplay, newRoot string) error {
	type entry struct {
		id                    int64
		orig, trashed         []byte
		origShown, trashShown string
	}
	rows, err := tx.QueryContext(ctx,
		"SELECT rowid, orig_path, orig_display, "+dst+", "+dstShown+" FROM "+table+" WHERE "+where, args...)
	if err != nil {
		return err
	}
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.orig, &e.origShown, &e.trashed, &e.trashShown); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, e := range entries {
		orig, trashed := reroot(string(e.orig), oldRoot, newRoot), reroot(string(e.trashed), oldRoot, newRoot)
		origShown, trashShown := reroot(e.origShown, oldDisplay, newRoot), reroot(e.trashShown, oldDisplay, newRoot)
		if orig == string(e.orig) && trashed == string(e.trashed) && origShown == e.origShown && trashShown == e.trashShown {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE "+table+" SET orig_path = ?, orig_display = ?, "+dst+" = ?, "+dstShown+" = ? WHERE rowid = ?",
			[]byte(orig), origShown, []byte(trashed), trashShown, e.id); err != nil {
			return err
		}
	}
	return nil
}

// relocateBlobsTx moves the raw paths a query reads with args (a row id, then paths of
// them) from under oldRoot to newRoot, writing a changed row back through update, which
// takes the paths in order and then the id.
func relocateBlobsTx(ctx context.Context, tx *sql.Tx, query string, args []any, update string, paths int, oldRoot, newRoot string) error {
	type row struct {
		id    int64
		paths [][]byte
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	var found []row
	for rows.Next() {
		r := row{paths: make([][]byte, paths)}
		dest := []any{&r.id}
		for i := range r.paths {
			dest = append(dest, &r.paths[i])
		}
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return err
		}
		found = append(found, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range found {
		args, moved := make([]any, 0, paths+1), false
		for _, p := range r.paths {
			to := reroot(string(p), oldRoot, newRoot)
			moved = moved || to != string(p)
			args = append(args, []byte(to))
		}
		if !moved {
			continue
		}
		if _, err := tx.ExecContext(ctx, update, append(args, r.id)...); err != nil {
			return err
		}
	}
	return nil
}

// reroot returns path moved from under oldRoot to the same place under newRoot, or path
// itself when it is not under oldRoot.
func reroot(path, oldRoot, newRoot string) string {
	if !pathx.UnderRoot(oldRoot, path) {
		return path
	}
	rel, err := filepath.Rel(oldRoot, path)
	if err != nil {
		return path
	}
	return filepath.Join(newRoot, rel)
}
