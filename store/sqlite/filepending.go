package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// RecordPending records a trash move, a take-back or a delete before the disk changes: what
// finishing it takes, read from the file's row as it stands. An open after a crash between
// the disk's change and the catalog's (TrashFile, DetachFile) settles the record
// (recoverPending). The record covers the file alone: its sidecars and its folder's
// companions go by the run's own reckoning, so a recovered move leaves them where the crash
// did. It is as durable as any write here: the WAL at synchronous NORMAL keeps it through a
// process crash, while a power cut can lose the last writes, this one among them.
func (s *Store) RecordPending(ctx context.Context, in model.FilePending) error {
	const op = "store.RecordPending"
	reason := in.Reason
	switch in.Kind {
	case model.PendingTrash:
		reason = reasonOr(reason)
	case model.PendingTakeBack, model.PendingDelete:
	default:
		return waxerr.New(waxerr.CodeInvalid, op, "no record of a cataloged file is kept as "+string(in.Kind))
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		id, err := fileIDByPID(ctx, tx, in.FilePID, op)
		if err != nil {
			return err
		}
		itemPID, itemKind, err := journalItemTx(ctx, tx, id)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO file_pending
			(pid, kind, file_id, item_pid, item_kind, library_id, orig_path, orig_display, essence_hash, size,
			 dst_path, dst_display, reason, job_pid, created_at)
			SELECT ?, ?, id, ?, ?, library_id, path, display_path, COALESCE(essence_hash, ''), size, ?, ?, ?, NULLIF(?, ''), ?
			FROM file WHERE id = ?`,
			string(in.PID), string(in.Kind), string(itemPID), itemKind, append([]byte{}, in.Dst...), in.DstDisplay, reason,
			string(in.JobPID), nowNS(), id)
		if err != nil || in.Kind != model.PendingTrash {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		edges, _, err := itemLostEdgesTx(ctx, tx, id, "")
		if err == nil {
			err = recordTrashItemsTx(ctx, tx, "file_pending_item", "pending_pid", string(in.PID), edges)
		}
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	})
}

// DropPending drops the record of a move or a delete that did not happen. A missing record
// is no error.
func (s *Store) DropPending(ctx context.Context, pid model.PID) error {
	const op = "store.DropPending"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM file_pending WHERE pid = ?", string(pid))
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	})
}

// RecordImport records a file of an import before it is placed. The record stays until the
// batch ends, or past that for one a crash cut off (UpdateImportBatch), marked by ImportLanded
// once the file is cataloged.
func (s *Store) RecordImport(ctx context.Context, in model.ImportPending) error {
	const op = "store.RecordImport"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO file_pending
			(pid, kind, library_id, orig_path, orig_display, dst_path, dst_display, essence_hash, size, batch_id, detail, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			string(in.PID), string(model.PendingImport), in.LibraryID, in.Src, string(in.Src), in.Dst, string(in.Dst),
			in.Essence, in.Size, in.BatchID, in.Detail, nowNS())
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	})
}

// ImportLanded marks an import's record as of a file the catalog now holds, with the importer's
// account of what cataloging it did, and dates the file from the start of its batch
// (file.imported_at), whenever a later open gets to finish that. The file goes by its pid, since
// a folder respelled by the placement moves its path.
func (s *Store) ImportLanded(ctx context.Context, pid, file model.PID, outcome string) error {
	const op = "store.ImportLanded"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE file_pending SET done = 1, outcome = ? WHERE pid = ?", outcome, string(pid))
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE file SET imported_at = b.started_at FROM file_pending p JOIN import_batch b ON b.id = p.batch_id
				WHERE p.pid = ? AND file.pid = ?`, string(pid), string(file))
		}
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	})
}

// ImportedFiles returns the files an import batch has cataloged, in the order they were taken up:
// so far for one that runs, all of them for one a crash cut off, and none for one that ended
// in its own run.
func (s *Store) ImportedFiles(ctx context.Context, batch model.PID) ([]model.ImportedFile, error) {
	const op = "store.ImportedFiles"
	var id int64
	err := s.rdb().QueryRowContext(ctx, "SELECT id FROM import_batch WHERE pid = ?", string(batch)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, waxerr.New(waxerr.CodeNotFound, op, "no such import batch: "+string(batch))
	}
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	var out []model.ImportedFile
	err = queryEach(ctx, s.rdb(), `SELECT orig_path, dst_path, essence_hash, outcome FROM file_pending
		WHERE batch_id = ? AND done = 1 ORDER BY rowid`, []any{id}, func(scan func(...any) error) error {
		var f model.ImportedFile
		err := scan(&f.Src, &f.Dst, &f.Essence, &f.Outcome)
		out = append(out, f)
		return err
	})
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// CutOffImports returns the import batches still running, oldest first, with their files. Asked
// as a catalog opens for writing, which one process does at a time, those are what a crash
// cut off.
func (s *Store) CutOffImports(ctx context.Context) ([]model.CutOffImport, error) {
	const op = "store.CutOffImports"
	var out []model.CutOffImport
	at := map[int64]int{}
	err := queryEach(ctx, s.rdb(), `SELECT id, pid, source, COALESCE(library_id, 0), state, imported, duplicates, quarantined, errored,
			bytes, started_at, COALESCE(finished_at, 0) FROM import_batch WHERE state = ? ORDER BY id`,
		[]any{string(model.ImportRunning)}, func(scan func(...any) error) error {
			var b model.ImportBatch
			if err := scan(&b.ID, &b.PID, &b.Source, &b.LibraryID, &b.State, &b.Imported, &b.Duplicates, &b.Quarantined, &b.Errored,
				&b.Bytes, &b.StartedAt, &b.FinishedAt); err != nil {
				return err
			}
			at[b.ID] = len(out)
			out = append(out, model.CutOffImport{Batch: b})
			return nil
		})
	if err != nil || len(out) == 0 {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	err = queryEach(ctx, s.rdb(), `SELECT pid, batch_id, library_id, orig_path, dst_path, essence_hash, size, detail, done, outcome
		FROM file_pending WHERE batch_id IN (SELECT id FROM import_batch WHERE state = ?) ORDER BY rowid`,
		[]any{string(model.ImportRunning)}, func(scan func(...any) error) error {
			var f model.ImportPending
			if err := scan(&f.PID, &f.BatchID, &f.LibraryID, &f.Src, &f.Dst, &f.Essence, &f.Size, &f.Detail, &f.Done, &f.Outcome); err != nil {
				return err
			}
			if i, ok := at[f.BatchID]; ok {
				out[i].Files = append(out[i].Files, f)
			}
			return nil
		})
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// pendingFile is a file_pending row of a cataloged file and what recovery found for it on
// disk. fileID is the file's row while that still holds the path the record does; a row the
// audio has since been read at another path with is none of the record's.
type pendingFile struct {
	pid, job           string
	kind               model.PendingKind
	reason             string
	fileID             sql.NullInt64
	root               []byte
	origPath, dst      []byte
	origDisplay, shown string
	finish             bool
}

// recoverPending settles the trash moves, take-backs and deletes a prior owner recorded and
// never finished (see RecordPending). It runs on a read-write open, which holds the write
// flock, so every pending row belongs to a run that is gone. For each row:
//
//   - the file gone from its path, and for a trash move in the trash: the disk changed, so the
//     catalog follows. The file row is detached when it is still there, and a trash move's
//     journal row is written either way (finishPendingTrashTx);
//   - the file at its path and nowhere else, or a trashed file in neither place: it did not
//     happen, and the row is dropped (a scan finds a file that is gone);
//   - both: a move across filesystems copies and then removes, so a crash between, or a
//     source that would not go, leaves both, as does a stranded file copied back by hand.
//     A copy holding the original's bytes, or the start of them, holds nothing the
//     original does not, so it goes and the row is dropped: the move did not happen, and
//     a restore made by hand stands. Any other pair is left for the operator, named in a
//     warning. In the trash the row stays; where a take-back was to go the file is somebody
//     else's, so the row goes.
//
// A row under a library root that does not answer (a drive not mounted, a check that timed
// out), or that is an empty folder, as a mount point without its drive is, says nothing of the
// move and waits for an open that finds the root, as does one whose files cannot be read or
// removed, named in a warning: neither fails the open. The disk is
// settled before the catalog, so a failure part way leaves what the next open settles. It
// returns the number of rows settled.
func (s *Store) recoverPending(ctx context.Context) (int, error) {
	const op = "store.recoverPending"
	var pending []pendingFile
	err := queryEach(ctx, s.rdb(), `SELECT p.pid, p.kind, p.reason, COALESCE(p.job_pid, ''), f.id, l.root, p.orig_path,
			p.orig_display, p.dst_path, p.dst_display
		FROM file_pending p JOIN library l ON l.id = p.library_id LEFT JOIN file f ON f.id = p.file_id AND f.path = p.orig_path
		WHERE p.kind <> ? ORDER BY p.created_at`, []any{string(model.PendingImport)}, func(scan func(...any) error) error {
		var p pendingFile
		err := scan(&p.pid, &p.kind, &p.reason, &p.job, &p.fileID, &p.root, &p.origPath, &p.origDisplay, &p.dst, &p.shown)
		pending = append(pending, p)
		return err
	})
	if err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	var settled []pendingFile
	var hosts fsx.RootGate // the folders take-backs were going to
	roots := recoveryGate(s.log, "file recovery: a library root does not answer; its interrupted moves and deletes wait for an open that finds it")
	for _, p := range pending {
		if roots.Root(ctx, string(p.root)) != nil {
			continue
		}
		ok, err := s.settlePendingOnDisk(ctx, &hosts, &p)
		if err != nil {
			s.log.Warn("file recovery: could not settle an interrupted move; it waits for the next open",
				"kind", p.kind, "file", p.origDisplay, "to", p.shown, "job", p.job, "err", err)
			continue
		}
		if ok {
			settled = append(settled, p)
		}
	}
	if len(settled) == 0 {
		return 0, nil
	}
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		for _, p := range settled {
			if p.finish {
				if err := finishPendingTx(ctx, tx, p); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM file_pending WHERE pid = ?", p.pid); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return len(settled), nil
}

// settlePendingOnDisk decides a pending row from the disk and makes the disk agree: it
// reports whether the row is settled, and marks one to finish. A take-back's destination is on
// a disk of its host's, which hosts asks.
func (s *Store) settlePendingOnDisk(ctx context.Context, hosts *fsx.RootGate, p *pendingFile) (bool, error) {
	orig, dst := string(p.origPath), string(p.dst)
	origHere, trash := pathExists(p.origPath), p.kind == model.PendingTrash
	if p.kind == model.PendingDelete || !origHere && !trash {
		p.finish = !origHere
		return true, nil
	}
	dstHere := trash && pathExists(p.dst)
	if !trash {
		var err error
		if dstHere, err = hosts.Stands(ctx, dst); err != nil {
			return false, err
		}
	}
	fsx.RemovePart(dst)
	switch {
	case !origHere && dstHere:
		p.finish = true
		return true, nil
	case !dstHere:
	default:
		copied, err := fsx.CopyOfStart(orig, dst)
		if err != nil {
			return false, err
		}
		if !copied && trash {
			s.log.Warn("trash recovery: a file is both at its path and in the trash, and the two differ; remove the one not wanted and the next open settles the move",
				"file", p.origDisplay, "trash", p.shown, "job", p.job)
			return false, nil
		}
		if !copied {
			s.log.Warn("take-back recovery: another file stands where one was to be taken back to; both are left as they are",
				"file", p.origDisplay, "to", p.shown, "job", p.job)
			return true, nil
		}
		if err := os.Remove(pathx.Long(dst)); err != nil {
			return false, err
		}
	}
	if trash {
		removeEntryFolder(dst)
	}
	return true, nil
}

// finishPendingTx has the catalog follow a disk change it missed. A take-back or a delete
// detaches the file row, unless that went before the crash.
func finishPendingTx(ctx context.Context, tx *sql.Tx, p pendingFile) error {
	if p.kind == model.PendingTrash {
		return finishPendingTrashTx(ctx, tx, p)
	}
	if !p.fileID.Valid {
		return nil
	}
	b := newDetachBatch(model.ArchiveReason(p.reason))
	if _, err := b.detachTx(ctx, tx, p.fileID.Int64); err != nil {
		return err
	}
	return b.settleTx(ctx, tx)
}

// recoveryGate checks each library root a recovery meets once, bounded in time, and warns
// once, with what, for each that does not answer or holds nothing.
func recoveryGate(log *slog.Logger, what string) *fsx.RootGate {
	return &fsx.RootGate{Holding: true, Down: func(root string, err error) { log.Warn(what, "root", root, "err", err) }}
}

// finishPendingTrashTx writes the journal row a pending move planned, detaching its file
// row when it is still there. Where the file was and where it went are the plan's. What it
// held (its audio, its size, the item the journal names and each item's window) is one
// reading of the file: the row's as the detach finds it, as TrashFile would have written
// it, or with the row gone what the plan recorded, so the essence, the item and the
// windows never come from two readings. A plan no longer there finishes nothing.
func finishPendingTrashTx(ctx context.Context, tx *sql.Tx, p pendingFile) error {
	var trashID int64
	err := tx.QueryRowContext(ctx, `INSERT INTO trash
		(pid, library_id, item_pid, item_kind, orig_path, orig_display, trash_path, trash_display, essence_hash, reason, size, trashed_at)
		SELECT pid, library_id, item_pid, item_kind, orig_path, orig_display, dst_path, dst_display,
			NULLIF(essence_hash, ''), reason, size, created_at
		FROM file_pending WHERE pid = ? RETURNING id`, p.pid).Scan(&trashID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if p.fileID.Valid {
		b := newDetachBatch(model.ArchiveTrash)
		d, err := b.detachTx(ctx, tx, p.fileID.Int64)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			if err := b.settleTx(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE trash SET item_pid = ?, item_kind = ?, essence_hash = ?, size = ?, imported_at = ? WHERE id = ?",
				string(d.itemPID), d.itemKind, d.essence, d.size, d.importedAt, trashID); err != nil {
				return err
			}
			return recordTrashItemsTx(ctx, tx, "trash_item", "trash_id", trashID, d.edges)
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO trash_item(trash_id, item_pid, start_frames, end_frames)
		SELECT ?, item_pid, start_frames, end_frames FROM file_pending_item WHERE pending_pid = ?`, trashID, p.pid)
	return err
}

// removeEntryFolder removes the trash entry folder a move made for path, and the trash
// folder when that leaves it empty.
func removeEntryFolder(path string) {
	entry := filepath.Dir(path)
	_ = os.Remove(pathx.Long(entry))
	_ = os.Remove(pathx.Long(filepath.Dir(entry)))
}
