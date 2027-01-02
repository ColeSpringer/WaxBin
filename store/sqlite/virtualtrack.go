package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// PutScannedVirtualTracks persists the virtual tracks a .cue sheet carves out of one
// single-file album rip. Every track is an ordinary playable_item(kind='track') that
// shares the one backing file through its own primary item_file edge, and that edge
// carries the track's [start_frames, end_frames) offset window. The tracks are
// reconciled as a SET keyed by identity_key: a rescan creates new tracks, updates
// changed ones, and deletes stale ones, all against the same file.
//
// This departs deliberately from the single-owner file model the rest of the scan
// path enforces (linkPrimaryFile detaches a file from every other item and deletes
// an item left with no files). Here one file legitimately backs N items, so it uses
// linkVirtualTrackFile, which attaches the shared file without detaching the
// siblings, and it never treats a sibling as an orphan. It is only ever invoked when
// something actually changed: the scan fast-path skips an unchanged rip entirely and
// routes a changed .cue (or changed audio) to the full path, which lands here. A
// per-track comparison then decides which tracks actually changed and emits a delta
// only for those, so a forced rescan of an unchanged rip stays silent.
func (s *Store) PutScannedVirtualTracks(ctx context.Context, in model.PutScannedVirtualTracksInput) (*model.ScanItemResult, error) {
	const op = "store.PutScannedVirtualTracks"
	res := &model.ScanItemResult{}
	cover, err := s.examineArt(ctx, in.CoverArt)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	sidecar, skipped, err := s.examineSidecar(ctx, cover, in.SidecarCover, false)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	seen := scanned(cover, sidecar, in.NoCover, in.TagsUnread)
	seen.sidecarSkipped = skipped
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		now := nowNS()
		if err := dropAssignedTx(ctx, tx, in.DropAssigned, in.File.Path, in.File.EssenceHash); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if in.Withdraw {
			if err := withdrawAssignedTx(ctx, tx, in.File.Path, in.File.EssenceHash); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		// Each track's key is resolved once, for the relink (a relinked rip may be one
		// backing these tracks, or none), the copy check, the overlay and the item write.
		accept := map[int64]bool{}
		keys := make(map[string]*resolvedItem, len(in.Tracks))
		resolveKeys := func() error {
			clear(keys)
			for _, vt := range in.Tracks {
				r, err := resolveItemTx(ctx, tx, s.log, model.KindTrack, vt.Item.IdentityKey, bookAdoptKey{})
				if err != nil {
					return err
				}
				keys[vt.Item.IdentityKey] = r
				if r.id != 0 {
					accept[r.id] = true
				}
			}
			return nil
		}
		if err := resolveKeys(); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		fileID, filePID, _, priorEssence, err := s.resolveScannedFile(ctx, tx, in.LibraryID, in.File, artistIDLists{}, accept, now, res)
		if err != nil {
			return err
		}
		res.FilePID = filePID
		// The tracks' keys name the file's digest, so the same audio under a new one (an
		// extent a tag library bump renamed) moves them onto it in place, as
		// PutScannedTrack re-keys a whole-file item, and a kept rip's tracks, re-put under
		// their stored keys, move with them.
		if essenceRekeyed(priorEssence, in.File.EssenceHash, res.ContentChanged) {
			in.Tracks = slices.Clone(in.Tracks)
			for i := range in.Tracks {
				in.Tracks[i].Item.IdentityKey, _ = identity.RekeyVirtualTrack(in.Tracks[i].Item.IdentityKey, priorEssence, in.File.EssenceHash)
			}
			if err := rekeyVirtualTracksTx(ctx, tx, fileID, priorEssence, in.File.EssenceHash); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := resolveKeys(); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		if err := recordFileFrontTx(ctx, tx, fileID, &seen); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := replaceFileAuxTx(ctx, tx, fileID, in.AuxObservations); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := replaceFileDiagnosticsTx(ctx, tx, fileID, model.OriginScan, in.Diagnostics); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		var named *namedBefore
		if len(in.Tracks) > 0 {
			if named, err = readReleaseIDsTx(ctx, tx, fileID, releaseIDsOf(in.Tracks[0].Track)); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if err := stampDiagVersionTx(ctx, tx, fileID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		affected := newAffectedRollups()
		affected.deferred = in.DeferRollups
		anyCreated := false
		fresh := map[int64]model.PID{} // the tracks this put made, by row id
		// setChanged tracks whether this scan changed the file's virtual-track set at all:
		// a track deleted, a whole-file item detached, or a track created or updated. It
		// has to cover the delete and detach paths too, or a cue edit that only removes a
		// track without shifting any survivor's window (dropping the LEADING track) would
		// report no change and silently skip watch-mode's downstream schedulers.
		setChanged := false

		// The virtual tracks currently backing this file, keyed by identity_key, plus
		// their stored metadata and window for the per-track change comparison.
		existing, err := virtualTracksForFile(ctx, tx, fileID)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		desired := make(map[string]bool, len(in.Tracks))
		for _, vt := range in.Tracks {
			desired[vt.Item.IdentityKey] = true
		}

		// Remove virtual tracks the cue no longer declares. A copy of the rip whose own
		// sheet still declares one takes it over (handVirtualTrackOverTx); one only this
		// file backs is deleted outright.
		lostEdges, _, err := itemLostEdgesTx(ctx, tx, fileID, in.File.EssenceHash)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		source, err := wholeFileHolderTx(ctx, tx, lostEdges)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// The playlists and queues the dropped tracks leave are settled once after the loop.
		var batch entryHolders
		for key, ex := range existing {
			if desired[key] {
				continue
			}
			if err := affected.collect(ctx, tx, ex.itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			p, kept, err := handVirtualTrackOverTx(ctx, tx, ex.itemID, fileID, lostEdges[ex.itemID], affected, in.PreserveLocks)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if kept {
				if p != nil {
					res.Promoted = append(res.Promoted, *p)
				}
				setChanged = true
				continue
			}
			opid, err := deleteItemCascade(ctx, tx, ex.itemID, &batch)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := appendChange(ctx, tx, "item", opid, model.OpDelete); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			setChanged = true
		}
		if err := batch.settleTx(ctx, tx); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		// Detach any NON-virtual item still backing this file (a plain track or a book
		// part catalogued before the .cue existed): the file is now a virtual-track
		// container, so those whole-file edges must go, and an item left with no file folds
		// into the tracks once they are written (foldIntoRipTx). This is the forward
		// conversion plain-track -> virtual-tracks; it is a no-op on every later scan.
		detached, promoted, gone, err := detachWholeFileItems(ctx, tx, fileID, in.File.EssenceHash, affected, in.PreserveLocks)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		res.Promoted = append(res.Promoted, promoted...)
		if detached {
			setChanged = true
		}
		// A rip's file takes no write-back, so what an edit owed the whole-file track it
		// was before can never be paid.
		if _, err := tx.ExecContext(ctx, `DELETE FROM file_diagnostic WHERE file_id = ? AND origin = ? AND code = ?`,
			fileID, string(model.OriginEdit), string(model.DiagTagWriteOwed)); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		// A copy of a rip backs its tracks through alternate edges; one the sheet no longer
		// declares goes.
		dropped, err := dropUndeclaredVirtualAlternatesTx(ctx, tx, fileID, desired, affected, in.PreserveLocks)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		setChanged = setChanged || dropped

		// The tracks of a moved rip went together, whether or not the sheet gives them anything
		// new to resolve, and their albums go with them.
		if res.RelinkedFrom != "" {
			if err := albumFollowsFileTx(ctx, tx, s.log, fileID, []byte(res.RelinkedFrom), in.File.Path); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		var copyOf *standingPrimary
		copies, joined := 0, false
		for _, vt := range in.Tracks {
			ex, had := existing[vt.Item.IdentityKey]
			// A track whose primary is another rip file is a copy of that rip: the file backs
			// it as an alternate over the same window and rewrites nothing, and a missing
			// track is present again. A track reconciliation marked missing whose rip is gone
			// is taken over instead, the way a plain track's copy takes one over.
			if !had {
				primary, err := virtualCopyOfTx(ctx, tx, keys[vt.Item.IdentityKey], fileID)
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				if primary != nil && !pathExists(primary.path) {
					missing, err := itemMissingTx(ctx, tx, primary.itemID)
					if err != nil {
						return waxerr.Wrap(waxerr.CodeIO, op, err)
					}
					if missing {
						primary = nil
					}
				}
				if primary != nil {
					changed, err := linkVirtualAlternateFile(ctx, tx, primary.itemID, fileID, vt.StartFrames, vt.EndFrames)
					if err != nil {
						return waxerr.Wrap(waxerr.CodeIO, op, err)
					}
					revived, err := reviveItemTx(ctx, tx, primary.itemID, now)
					if err != nil {
						return waxerr.Wrap(waxerr.CodeIO, op, err)
					}
					front, err := settleFrontTx(ctx, tx, affected, primary.itemID, seen.pic, seen.read(), in.PreserveLocks)
					if err != nil {
						return waxerr.Wrap(waxerr.CodeIO, op, err)
					}
					joined, res.Revived = joined || changed, res.Revived || revived
					setChanged = setChanged || front
					if changed || revived || front {
						if err := appendChange(ctx, tx, "item", primary.itemPID, model.OpUpdate); err != nil {
							return waxerr.Wrap(waxerr.CodeIO, op, err)
						}
					}
					copyOf = &primary.standingPrimary
					copies++
					continue
				}
			}

			// Overlay locked fields and the fills the sheet says nothing about onto the
			// scanned virtual track before the change comparison, so a forced rescan
			// neither reverts them nor counts them as a reason to rewrite the track. vt is
			// a loop-local copy, so mutating it is safe.
			sheet := vt.Track
			prior, err := overlayStoredTrackTx(ctx, tx, s.log, 0, 0, &vt.Track, &vt.Item, nil, in.PreserveLocks, keys[vt.Item.IdentityKey])
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if _, err := disownReleaseIDsTx(ctx, tx, prior, sheet, &vt.Track, trackPlace{path: in.File.Path}, in.PreserveLocks); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			// Rewriting the track re-derives what the sheet now says, so the provenance of
			// each field it replaces goes the way a plain track's does. A track the file
			// already backs is judged first, over the fields a plain track's put compares,
			// so an unchanged one (a forced rescan of a stable rip) does no entity work and
			// emits no delta.
			var rederived []string
			var prov map[string]rederivable
			if had {
				rederived, prov, err = rederivedTrackTx(ctx, tx, ex.itemID, ex.title, titleOf(vt.Item), vt.Track, in.PreserveLocks, prior)
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
			metaChanged := !had || len(rederived) > 0 || named != nil
			offsetChanged := !had || ex.startFrames != vt.StartFrames || ex.endFrames != vt.EndFrames
			resolve := metaChanged || in.ReResolve
			if !resolve && !in.PreserveLocks {
				// A locked release id holds the track to its album apart from its own fields.
				if resolve, err = onLockedIDTx(ctx, tx, ex.itemID); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
			if !resolve && !offsetChanged {
				// The rip read again at its path brings a missing track back.
				revived, err := reviveItemTx(ctx, tx, ex.itemID, now)
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				// The cover is read on every scan of the rip, as a plain track's is, so
				// one that changed or went while the sheet stood still still lands.
				artChanged, err := settleFrontTx(ctx, tx, affected, ex.itemID, seen.pic, seen.read(), in.PreserveLocks)
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				// Every track shows the file's facts, and the last runs to the file's end.
				if res.FactsChanged {
					if err := affected.collect(ctx, tx, ex.itemID); err != nil {
						return waxerr.Wrap(waxerr.CodeIO, op, err)
					}
				}
				if revived || artChanged || res.FactsChanged {
					if err := appendItemUpdateTx(ctx, tx, ex.itemID); err != nil {
						return waxerr.Wrap(waxerr.CodeIO, op, err)
					}
				}
				if revived || artChanged {
					setChanged, res.Revived = true, res.Revived || revived
				}
				continue
			}

			itemID, itemPID, created, stateChanged, was, err := upsertItem(ctx, tx, s.log, vt.Item, vt.Track.Year, bookAdoptKey{}, now, "", keys[vt.Item.IdentityKey])
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			res.Revived = res.Revived || stateChanged
			if created {
				anyCreated = true
				fresh[itemID] = itemPID
			}
			setChanged = true
			// An item the catalog holds that this file did not back yet (a copy of the rip)
			// has columns this put replaces too.
			if !had && !created {
				rederived, prov, err = rederivedTrackTx(ctx, tx, itemID, was, titleOf(vt.Item), vt.Track, in.PreserveLocks, prior)
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
			held, err := heldTx(ctx, tx, itemID, in.File.Path, stateChanged, named)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := upsertTrack(ctx, tx, itemID, vt.Track); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			// Re-resolve entities and rebuild FTS from the (possibly cue-edited) metadata.
			// The cue carries per-track artist/album/genre, so unlike a plain track this
			// must run whenever the metadata changed, not only when the audio did.
			if err := affected.collect(ctx, tx, itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			// The enrichment write-back never opens a rip's shared file, so no drift of its
			// own can hang on what this retires.
			if _, err := settleRederivedTx(ctx, tx, itemID, rederived, prov, in.PreserveLocks, affected); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if _, err := resolveAndLinkEntities(ctx, tx, s.log, resolveIn{itemID: itemID, tr: vt.Track, place: trackPlace{path: in.File.Path},
				priorPath: res.RelinkedFrom, fileID: fileID, held: held, ignoreLocks: !in.PreserveLocks, restated: named != nil && !res.FileCreated}, affected); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := affected.collect(ctx, tx, itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}

			// Origin provenance from the file's tags, recorded per track when absent.
			if _, err := insertAcquisitionIfAbsentTx(ctx, tx, itemID, in.Acquisition, in.PreserveLocks); err != nil {
				return err
			}

			if _, err := linkVirtualTrackFile(ctx, tx, itemID, fileID, vt.StartFrames, vt.EndFrames); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			// The rip's cover maps onto every virtual track (idempotent), so each browses
			// with its album art. It respects a locked cover like the whole-file scan
			// paths do (catalog.go, book.go), so re-reading the .cue does not undo a
			// chosen cover on one of its tracks. It follows the link, which is what makes
			// this file the track's first.
			if _, err := settleFrontTx(ctx, tx, affected, itemID, seen.pic, seen.read(), in.PreserveLocks); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}

			if err := appendChange(ctx, tx, "item", itemPID, opFor(created)); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		if named != nil {
			path := in.File.Path
			if res.RelinkedFrom != "" {
				path = []byte(res.RelinkedFrom)
			}
			key, err := idAlbumKeyTx(ctx, tx, named.ids, path)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			songs, err := queryInt64sTx(ctx, tx, "SELECT item_id FROM item_file WHERE file_id = ? AND role = 'primary' ORDER BY item_id", fileID)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			for _, song := range songs {
				if err := settleNamedFoldsTx(ctx, tx, song, key, "", affected); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
		}

		absorbed, handedRow, err := foldIntoRipTx(ctx, tx, gone, fileID, fresh, in.PreserveLocks, affected)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if len(absorbed) > 0 {
			res.Absorbed = absorbed
		}
		// The tracks made from nothing: every new track, unless the file was an item's whole,
		// folded into the rip (the opener carrying its pid on, or absorbing it), which the
		// tracks then carry on (the opener as that item, the rest by inheriting its origin),
		// so an import fills their records rather than stamping them anew.
		if handedRow == 0 && len(absorbed) == 0 {
			for _, pid := range fresh {
				res.Made = append(res.Made, pid)
			}
		}
		slices.Sort(res.Made)
		// The tracks a sheet carves out of a file an item held whole are minted from that
		// item, the opener that took its pid aside.
		if source != "" {
			for id, pid := range fresh {
				if id == handedRow {
					continue
				}
				if res.Minted == nil {
					res.Minted = map[model.PID]model.PID{}
				}
				res.Minted[pid] = source
			}
		}
		if err := recordLineageTx(ctx, tx, in.Job, res.Absorbed, res.Minted); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		if !affected.empty() {
			if err := settleFiledTx(ctx, tx, s.log, affected, now); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if err := affected.announceFrontsTx(ctx, tx); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		if res.FileCreated || res.ContentChanged || res.Relinked || res.FactsChanged {
			if err := appendChange(ctx, tx, "file", filePID, opFor(res.FileCreated)); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		if copyOf != nil {
			if err := upsertFileDiagnosticTx(ctx, tx, fileID, model.OriginScan, "",
				copyDiagnostic(in.File.EssenceHash, copyOf), now); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		res.AttachedAsCopy = copies > 0 && copies == len(in.Tracks)
		res.Joined = res.AttachedAsCopy && joined

		res.ItemCreated = anyCreated
		// A set change with no create and no content change is the sidecar-only outcome
		// (a cue-edit that reshaped the tracks over unchanged audio), so the scanner's
		// counters and watch schedulers still see the work.
		res.SidecarsChanged = setChanged && !anyCreated && !res.ContentChanged
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// existingVirtualTrack is a virtual track already backing a file: its id and title plus
// the stored window used to decide whether a rescan moved it.
type existingVirtualTrack struct {
	itemID      int64
	title       itemTitle
	startFrames int64
	endFrames   int64
}

// virtualTracksForFile returns the virtual tracks currently backing fileID, keyed by
// identity_key. A virtual track is identified by its primary item_file edge carrying
// a start offset (start_frames IS NOT NULL), which no whole-file track or book part
// edge ever has. It drains and closes its cursor before returning so the caller can
// write to the same transaction.
func virtualTracksForFile(ctx context.Context, tx *sql.Tx, fileID int64) (map[string]existingVirtualTrack, error) {
	rows, err := tx.QueryContext(ctx, `SELECT pi.identity_key, pi.id, pi.title, pi.title_sort, itf.start_frames, itf.end_frames
		FROM item_file itf
		JOIN playable_item pi ON pi.id = itf.item_id
		WHERE itf.file_id = ? AND itf.role = 'primary' AND itf.start_frames IS NOT NULL`, fileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]existingVirtualTrack)
	for rows.Next() {
		var key sql.NullString
		var ex existingVirtualTrack
		var startFrames, endFrames sql.NullInt64
		if err := rows.Scan(&key, &ex.itemID, &ex.title.title, &ex.title.sort, &startFrames, &endFrames); err != nil {
			return nil, err
		}
		ex.startFrames = startFrames.Int64
		ex.endFrames = endFrames.Int64
		if key.Valid {
			out[key.String] = ex
		}
	}
	return out, rows.Err()
}

// rekeyVirtualTracksTx moves the tracks fileID backs over windows from keys of its prior
// digest to the same keys of next (identity.RekeyVirtualTrack), each where no other item
// holds the new key already.
func rekeyVirtualTracksTx(ctx context.Context, tx *sql.Tx, fileID int64, prior, next string) error {
	moves := map[int64]string{}
	err := func() error {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT pi.id, pi.identity_key FROM item_file itf
			JOIN playable_item pi ON pi.id = itf.item_id
			WHERE itf.file_id = ? AND itf.start_frames IS NOT NULL AND pi.kind = ? AND pi.identity_key IS NOT NULL`,
			fileID, string(model.KindTrack))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var key string
			if err := rows.Scan(&id, &key); err != nil {
				return err
			}
			if to, ok := identity.RekeyVirtualTrack(key, prior, next); ok {
				moves[id] = to
			}
		}
		return rows.Err()
	}()
	if err != nil {
		return err
	}
	for id, to := range moves {
		var other int64
		switch err := tx.QueryRowContext(ctx, "SELECT id FROM playable_item WHERE kind = ? AND identity_key = ? AND id <> ?",
			string(model.KindTrack), to, id).Scan(&other); {
		case err == nil:
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE playable_item SET identity_key = ? WHERE id = ?", to, id); err != nil {
			return err
		}
	}
	return nil
}

// VirtualTracksForPath returns the virtual tracks the file at path backs, in start
// order and with their stored identity keys, the fields a sheet states, the compilation flag and
// the spellings beside them, or none when it backs no rip. A copy of a rip backs its tracks as an
// alternate, over windows of its own, and they count too. A scan that cannot read the
// file's sheet re-puts these tracks instead of collapsing the rip to one whole-file track.
func (s *Store) VirtualTracksForPath(ctx context.Context, path []byte) ([]model.VirtualTrack, error) {
	const op = "store.VirtualTracksForPath"
	rows, err := s.rdb().QueryContext(ctx, `SELECT COALESCE(pi.identity_key,''), pi.title, pi.title_sort,
			COALESCE(t.artist,''), COALESCE(t.artist_sort,''), COALESCE(t.album,''), COALESCE(t.album_sort,''),
			COALESCE(t.album_artist,''), COALESCE(t.album_artist_sort,''), COALESCE(t.genre,''), COALESCE(t.track_no,0),
			COALESCE(t.track_total,0), COALESCE(t.year,0), COALESCE(t.date,''), COALESCE(t.compilation,0), itf.start_frames, COALESCE(itf.end_frames,0)
		FROM file f
		JOIN item_file itf ON itf.file_id = f.id AND itf.role IN ('primary', 'alternate') AND itf.start_frames IS NOT NULL
		JOIN playable_item pi ON pi.id = itf.item_id
		LEFT JOIN track t ON t.item_id = pi.id
		WHERE f.path = ?
		ORDER BY itf.start_frames`, path)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.VirtualTrack
	seen := map[string]bool{}
	for rows.Next() {
		var vt model.VirtualTrack
		if err := rows.Scan(&vt.Item.IdentityKey, &vt.Item.Title, &vt.Item.TitleSort, &vt.Track.Artist, &vt.Track.ArtistSort,
			&vt.Track.Album, &vt.Track.AlbumSort, &vt.Track.AlbumArtist, &vt.Track.AlbumArtistSort, &vt.Track.Genre,
			&vt.Track.TrackNo, &vt.Track.TrackTotal, &vt.Track.Year, &vt.Track.Date, &vt.Track.Compilation, &vt.StartFrames, &vt.EndFrames); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !seen[vt.Item.IdentityKey] {
			seen[vt.Item.IdentityKey] = true
			out = append(out, vt)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// RipTracks returns the tracks a cue sheet carves out of a file, in start order, as the
// items playing a window of it; a file every item plays whole returns none.
func (s *Store) RipTracks(ctx context.Context, filePID model.PID) ([]model.ItemRef, error) {
	const op = "store.RipTracks"
	rows, err := s.rdb().QueryContext(ctx, `SELECT pi.pid, pi.title, pi.kind
		FROM file f JOIN item_file itf ON itf.file_id = f.id AND itf.start_frames IS NOT NULL
		JOIN playable_item pi ON pi.id = itf.item_id
		WHERE f.pid = ? ORDER BY itf.start_frames, pi.id`, string(filePID))
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.ItemRef
	for rows.Next() {
		var r model.ItemRef
		if err := rows.Scan(&r.PID, &r.Title, &r.Kind); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// handVirtualTrackOverTx gives a track its rip no longer declares to another file that
// backs it, a copy of the rip whose sheet still does: this file's edge goes and an
// alternate takes its place (promoteLostTx, then ensurePrimary), and the track's cover is
// settled from the files it keeps. It reports false, with nothing changed, when no other
// file backs the track.
func handVirtualTrackOverTx(ctx context.Context, tx *sql.Tx, itemID, fileID int64, lost lostEdge, affected *affectedRollups, preserveLocks bool) (*model.PromotedFile, bool, error) {
	var others int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM item_file WHERE item_id = ? AND file_id <> ?",
		itemID, fileID).Scan(&others); err != nil || others == 0 {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM item_file WHERE item_id = ? AND file_id = ?", itemID, fileID); err != nil {
		return nil, false, err
	}
	p, err := promoteLostTx(ctx, tx, itemID, false, lost)
	if err == nil && p == nil {
		p, err = ensurePrimary(ctx, tx, itemID)
	}
	if err != nil {
		return nil, false, err
	}
	if err := settleFrontAfterLeaveTx(ctx, tx, affected, itemID, preserveLocks); err != nil {
		return nil, false, err
	}
	marked, err := markUnreachableMissingTx(ctx, tx, itemID, nil)
	if err != nil {
		return nil, false, err
	}
	if !marked {
		if err := appendItemUpdateTx(ctx, tx, itemID); err != nil {
			return nil, false, err
		}
	}
	return p, true, nil
}

// virtualCopy is the standing primary of a virtual track an arriving rip file copies.
type virtualCopy struct {
	standingPrimary
	itemID  int64
	itemPID model.PID
}

// virtualCopyOfTx returns the virtual track a resolved key names when its primary edge is
// on another file, or nil. That file may be missing mid-walk (moved to a folder not
// reached yet), so only the scan's reconciliation, or the track being missing already,
// hands a gone rip's tracks to a copy.
func virtualCopyOfTx(ctx context.Context, tx *sql.Tx, key *resolvedItem, fileID int64) (*virtualCopy, error) {
	if key == nil || key.id == 0 {
		return nil, nil
	}
	id := key.id
	primary, err := primaryFileTx(ctx, tx, id)
	if err != nil || primary == nil || primary.fileID == fileID {
		return nil, err
	}
	vc := &virtualCopy{standingPrimary: *primary, itemID: id}
	if err := tx.QueryRowContext(ctx, "SELECT pid FROM playable_item WHERE id = ?", id).Scan(&vc.itemPID); err != nil {
		return nil, err
	}
	return vc, nil
}

// linkVirtualAlternateFile attaches a copy of a rip to one of its virtual tracks as an
// alternate edge over the track's window, leaving the file's other edges alone. It
// reports whether the edge changed.
func linkVirtualAlternateFile(ctx context.Context, tx *sql.Tx, itemID, fileID, startFrames, endFrames int64) (bool, error) {
	var curStart, curEnd sql.NullInt64
	err := tx.QueryRowContext(ctx, "SELECT start_frames, end_frames FROM item_file WHERE item_id = ? AND file_id = ? AND role = 'alternate'",
		itemID, fileID).Scan(&curStart, &curEnd)
	switch {
	case err == nil:
		if curStart.Valid && curStart.Int64 == startFrames && curEnd.Valid == (endFrames != 0) && curEnd.Int64 == endFrames {
			return false, nil
		}
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM item_file WHERE item_id = ? AND file_id = ?", itemID, fileID); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO item_file(item_id, file_id, role, position, start_frames, end_frames)
		SELECT ?, ?, 'alternate', COALESCE(MAX(position), 0) + 1, ?, ? FROM item_file WHERE item_id = ?`,
		itemID, fileID, startFrames, nullInt64(endFrames), itemID)
	return err == nil, err
}

// dropUndeclaredVirtualAlternatesTx drops the alternate edges a rip copy holds on tracks
// its sheet no longer declares, each track settling its cover and emitting an update. It
// reports whether it dropped any.
func dropUndeclaredVirtualAlternatesTx(ctx context.Context, tx *sql.Tx, fileID int64, desired map[string]bool, affected *affectedRollups, preserveLocks bool) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT pi.id, pi.pid, COALESCE(pi.identity_key, '')
		FROM item_file itf JOIN playable_item pi ON pi.id = itf.item_id
		WHERE itf.file_id = ? AND itf.role = 'alternate' AND itf.start_frames IS NOT NULL`, fileID)
	if err != nil {
		return false, err
	}
	type held struct {
		id  int64
		pid model.PID
	}
	var drop []held
	for rows.Next() {
		var h held
		var key string
		if err := rows.Scan(&h.id, &h.pid, &key); err != nil {
			rows.Close()
			return false, err
		}
		if !desired[key] {
			drop = append(drop, h)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, h := range drop {
		if _, err := tx.ExecContext(ctx, "DELETE FROM item_file WHERE item_id = ? AND file_id = ? AND role = 'alternate'", h.id, fileID); err != nil {
			return false, err
		}
		if err := settleFrontAfterLeaveTx(ctx, tx, affected, h.id, preserveLocks); err != nil {
			return false, err
		}
		if err := appendChange(ctx, tx, "item", h.pid, model.OpUpdate); err != nil {
			return false, err
		}
	}
	return len(drop) > 0, nil
}

// detachWholeFileItems removes any item that backs fileID through a whole-file edge
// (start_frames IS NULL), such as a plain track or a book part catalogued before this
// file became a virtual-track container. It detaches those edges and cleans up: a
// multi-file book that lost a part keeps a primary, refreshes its duration, and gets an
// update delta (symmetric with the attach side), and an item left with no file is
// returned for the caller to fold into the rip's tracks once they exist
// (foldIntoRipTx). The affected entities are collected so their rollups stay current. It
// reports whether it removed anything, so the caller can count the conversion as a
// change, and the files promoted in place of a lost primary.
func detachWholeFileItems(ctx context.Context, tx *sql.Tx, fileID int64, essence string, affected *affectedRollups, preserveLocks bool) (bool, []model.PromotedFile, []int64, error) {
	prev, err := queryInt64sTx(ctx, tx,
		"SELECT DISTINCT item_id FROM item_file WHERE file_id = ? AND start_frames IS NULL", fileID)
	if err != nil || len(prev) == 0 {
		return false, nil, nil, err
	}
	dep, err := departingTx(ctx, tx, fileID, essence, 0, preserveLocks)
	if err != nil {
		return false, nil, nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM item_file WHERE file_id = ? AND start_frames IS NULL", fileID); err != nil {
		return false, nil, nil, err
	}
	var kept, gone []int64
	for _, id := range prev {
		has, err := itemHasAnyFile(ctx, tx, id)
		if err != nil {
			return false, nil, nil, err
		}
		if has {
			kept = append(kept, id)
		} else {
			gone = append(gone, id)
		}
	}
	o, err := reconcileOrphansTx(ctx, tx, kept, dep, affected)
	return true, o.promoted, gone, err
}

// ripWindow is one track's window on a rip's file, in milliseconds; end is -1 for the
// last track, which runs to the end of the file.
type ripWindow struct {
	item       int64
	start, end int64
}

// span is the window as a span of its file, of unknown length when it runs to the end.
func (w ripWindow) span() partSpan {
	s := partSpan{offset: w.start}
	if w.end > w.start {
		s.length = w.end - w.start
	}
	return s
}

// holding returns the window a place in the file falls in and the place as an offset into
// it, by the rule a book's parts follow (spanAt, partSpan.within).
func holding(ws []ripWindow, pos int64) (ripWindow, int64) {
	spans := make([]partSpan, len(ws))
	for i, w := range ws {
		spans[i] = w.span()
	}
	i := spanAt(spans, pos)
	return ws[i], spans[i].within(pos)
}

// foldIntoRipTx folds the items a file's turn into a cue rip left with no file into the
// rip's tracks, so what was done with a book (or a plain track) the file held outlives the
// conversion. A resume position and a bookmark go to the track whose window holds them, as
// an offset into it; everything else foldItemIntoTx carries (plays, stars, the rating,
// sessions, queue and playlist entries, acquisition, kept custom tags) goes to the track
// that opens the file, which also takes the item's pid when this put made it (fresh), so
// a reference to the item names that track from then on. Then each item goes. It returns
// each item folded away with the track that took it in, and the row of the opener that
// took an item's pid instead, 0 for none.
func foldIntoRipTx(ctx context.Context, tx *sql.Tx, gone []int64, fileID int64, fresh map[int64]model.PID, preserveLocks bool, affected *affectedRollups) (map[model.PID]model.PID, int64, error) {
	if len(gone) == 0 {
		return nil, 0, nil
	}
	// A copy of a rip backs its tracks through alternate edges over the same windows, so
	// every windowed edge counts.
	rows, err := tx.QueryContext(ctx, `SELECT item_id, MIN(start_frames), COALESCE(MAX(end_frames), -1) FROM item_file
		WHERE file_id = ? AND start_frames IS NOT NULL GROUP BY item_id ORDER BY 2`, fileID)
	if err != nil {
		return nil, 0, err
	}
	var ws []ripWindow
	for rows.Next() {
		var w ripWindow
		var start, end int64
		if err := rows.Scan(&w.item, &start, &end); err != nil {
			rows.Close()
			return nil, 0, err
		}
		w.start, w.end = model.FramesToMS(start), -1
		if end > 0 {
			w.end = model.FramesToMS(end)
		}
		ws = append(ws, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	var batch entryHolders
	if len(ws) == 0 {
		// Nothing to fold into: the items go as they did before a rip could take them.
		for _, id := range gone {
			if err := affected.collect(ctx, tx, id); err != nil {
				return nil, 0, err
			}
			pid, err := deleteItemCascade(ctx, tx, id, &batch)
			if err != nil {
				return nil, 0, err
			}
			if err := appendChange(ctx, tx, "item", pid, model.OpDelete); err != nil {
				return nil, 0, err
			}
		}
		return nil, 0, batch.settleTx(ctx, tx)
	}
	opener := ws[0].item
	openerPID, made := fresh[opener]
	if !made {
		if err := tx.QueryRowContext(ctx, "SELECT pid FROM playable_item WHERE id = ?", opener).Scan(&openerPID); err != nil {
			return nil, 0, err
		}
	}
	absorbed := map[model.PID]model.PID{}
	handedRow := int64(0)
	tracks := make([]int64, len(ws))
	for i, w := range ws {
		tracks[i] = w.item
	}
	for i, id := range gone {
		if err := movePlacesIntoRipTx(ctx, tx, id, ws); err != nil {
			return nil, 0, err
		}
		// A whole heard to its end heard every track of it; its plays stay with the opener.
		by, err := finishedByTx(ctx, tx, []int64{id})
		if err != nil {
			return nil, 0, err
		}
		if err := finishTx(ctx, tx, tracks, by, nowNS()); err != nil {
			return nil, 0, err
		}
		if err := foldItemIntoTx(ctx, tx, id, opener, fileID, partSpan{}, preserveLocks, &batch); err != nil {
			return nil, 0, err
		}
		if err := affected.collect(ctx, tx, id); err != nil {
			return nil, 0, err
		}
		pid, err := deleteItemCascade(ctx, tx, id, &batch)
		if err != nil {
			return nil, 0, err
		}
		if i == 0 && made {
			took, err := handPIDTx(ctx, tx, openerPID, pid, true)
			if err != nil {
				return nil, 0, err
			}
			if took {
				openerPID, handedRow = pid, opener
				if err := appendChange(ctx, tx, "item", pid, model.OpUpdate); err != nil {
					return nil, 0, err
				}
				continue
			}
		}
		absorbed[pid] = openerPID
		if err := appendMergedChange(ctx, tx, "item", pid, openerPID); err != nil {
			return nil, 0, err
		}
	}
	// The whole's origin went to the opener with the fold; the other tracks carved from it
	// inherit it, since their audio came from that acquisition and no other.
	for id := range fresh {
		if id == opener {
			continue
		}
		if err := inheritAcquisitionTx(ctx, tx, opener, id); err != nil {
			return nil, 0, err
		}
	}
	return absorbed, handedRow, batch.settleTx(ctx, tx)
}

// wholeFileHolderTx is the pid of the item that held a file whole as its primary or a part
// before this put (the lowest row when several did), or "" for none.
func wholeFileHolderTx(ctx context.Context, tx *sql.Tx, lost map[int64]lostEdge) (model.PID, error) {
	holder := int64(0)
	for id, e := range lost {
		if e.role != alternateRole && !e.start.Valid && (holder == 0 || id < holder) {
			holder = id
		}
	}
	if holder == 0 {
		return "", nil
	}
	var pid model.PID
	err := tx.QueryRowContext(ctx, "SELECT pid FROM playable_item WHERE id = ?", holder).Scan(&pid)
	return pid, err
}

// movePlacesIntoRipTx moves an item's resume positions and bookmarks onto the rip
// track whose window holds each, as an offset into it, and announces each track and
// bookmark it moved; a resume position replaces the track's own only when it is the later
// listening. The item goes after, so its own cleared place is not announced.
func movePlacesIntoRipTx(ctx context.Context, tx *sql.Tx, itemID int64, ws []ripWindow) error {
	states, marks, err := itemPlacesTx(ctx, tx, itemID)
	if err != nil {
		return err
	}
	moved := map[int64]bool{}
	for _, p := range states {
		w, off := holding(ws, p.pos)
		r, err := tx.ExecContext(ctx, `INSERT INTO play_state(user_id, item_id, position_ms, last_progress_at, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(user_id, item_id) DO UPDATE SET position_ms = excluded.position_ms,
				last_progress_at = excluded.last_progress_at, updated_at = MAX(play_state.updated_at, excluded.updated_at)
			WHERE play_state.last_progress_at IS NULL OR play_state.last_progress_at < excluded.last_progress_at`,
			p.key, w.item, off, p.at, p.updated)
		if err != nil {
			return err
		}
		n, err := r.RowsAffected()
		if err != nil {
			return err
		}
		moved[w.item] = moved[w.item] || n > 0
	}
	for _, w := range ws {
		if moved[w.item] {
			if err := playStateMovedTx(ctx, tx, w.item); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE play_state SET position_ms = 0, last_progress_at = NULL
		WHERE item_id = ? AND last_progress_at IS NOT NULL`, itemID); err != nil {
		return err
	}
	for _, m := range marks {
		w, off := holding(ws, m.pos)
		if err := bookmarksMovedTx(ctx, tx, "UPDATE bookmark SET item_id = ?, position_ms = ? WHERE id = ? RETURNING pid", w.item, off, m.key); err != nil {
			return err
		}
	}
	return nil
}
