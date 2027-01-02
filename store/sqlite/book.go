package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// PutScannedBook persists one scanned audiobook file atomically: resolve/insert
// the file (preserving its pid on a path or essence match), resolve/insert the
// book item by (kind, book key), upsert the book subtype with its series and
// role-tagged contributors, attach this file as a part in reading order, store its
// chapters, and write the matching change_log rows. A book groups many files: each
// part call attaches its file to the same book item rather than replacing the
// prior one, so a multi-file book accumulates its parts across scans.
func (s *Store) PutScannedBook(ctx context.Context, in model.PutScannedBookInput) (*model.ScanItemResult, error) {
	const op = "store.PutScannedBook"
	res := &model.ScanItemResult{}
	cover, err := s.examineArt(ctx, in.CoverArt)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	sidecar, skipped, err := s.examineSidecar(ctx, cover, in.SidecarCover, in.PlaceholderCover)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	seen := scanned(cover, sidecar, in.NoCover, in.TagsUnread)
	seen.sidecarSkipped = skipped
	// Asked here, ahead of the write lock, for the keep rule (keepItemForFileTx).
	probe := s.probePrimary(ctx, in.File.Path)
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		now := nowNS()
		if in.Withdraw {
			if err := withdrawAssignedTx(ctx, tx, in.File.Path, in.File.EssenceHash); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		// One resolution of the book key serves the relink, the overlay and the item write,
		// so an ambiguous identifier is looked up and logged once.
		var key *resolvedItem
		if in.Item.IdentityKey, key, err = partKeyTx(ctx, tx, s.log, in); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// An assignment holds the identity of the book that stands under its key, never of an
		// item the file's old row hands the put below (a rekinded track, a kept book).
		heldIdentity := in.Assigned != nil && key.id != 0
		if key, err = archivedItemTx(ctx, tx, model.KindBook, in.Item.IdentityKey, in.File.EssenceHash, key); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		fileID, filePID, priorMS, priorEssence, err := s.resolveScannedFile(ctx, tx, in.LibraryID, in.File, listsOf(in.MBArtistIDs, in.MBAlbumArtistIDs), key.accept(), now, res)
		if err != nil {
			return err
		}
		res.FilePID = filePID

		// A track whose file this is, now read as a book, becomes one in place.
		rekinded := false
		if key.id == 0 {
			id, err := rekindItemForFileTx(ctx, tx, fileID, model.KindBook, in.Item.IdentityKey, in.PreserveLocks && !in.KindForced, in.DeferRollups, now)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if id != 0 {
				key, rekinded = &resolvedItem{id: id}, true
				res.MetadataChanged, res.Rekinded = true, true
			}
		}
		// A book of one file retitled by hand keeps its item.
		if !rekinded {
			kept, others, err := keepItemForFileTx(ctx, tx, fileID, model.KindBook, in.Item.IdentityKey,
				in.File.EssenceHash, priorEssence, res.FileCreated, key, probe)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if kept != 0 {
				key = &resolvedItem{id: kept}
				res.Promoted = append(res.Promoted, others...)
			}
		}

		// Replace the file's sidecar observations (prunes a since-deleted .cue/.lrc so it
		// does not force a full re-hash forever).
		if err := replaceFileAuxTx(ctx, tx, fileID, in.AuxObservations); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := markStatedPlaceholderTx(ctx, tx, seen, in.PlaceholderCover); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := recordFileFrontTx(ctx, tx, fileID, &seen); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		// This scan's own diagnostics, plus the derived-under-current-rules stamp (see
		// PutScannedTrack: the stamp is scan-only and must not live in the helper).
		if err := replaceFileDiagnosticsTx(ctx, tx, fileID, model.OriginScan, in.Diagnostics); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := stampDiagVersionTx(ctx, tx, fileID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		fileTitle, fileBook := titleOf(in.Item), in.Book
		if st := in.Stated; st != nil {
			fileTitle = itemTitle{st.Title, st.TitleSort}
			fileBook.Author, fileBook.AuthorSort, fileBook.Authors = st.Author, st.AuthorSort, st.Authors
			fileBook.ASIN, fileBook.ISBN, fileBook.Edition, fileBook.MBID = st.ASIN, st.ISBN, st.Edition, st.MBID
		}

		if err := settlePartValuesTx(ctx, tx, key.id, fileID, &in.Book, res.FileCreated, res.ContentChanged); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// Overlay locked book fields, and the fills the part says nothing about, onto the
		// scanned values before any writer runs (overlayStoredBookTx).
		var heldPlace *model.AssignedPlace
		if heldIdentity {
			heldPlace = in.Assigned
		}
		if a := in.Assigned; a != nil && a.Total > 0 {
			in.Book.TrackTotal = a.Total
		}
		back := int64(0) // the file, where it has a row only from this put
		if res.FileCreated {
			back = fileID
		}
		prior, err := overlayStoredBookTx(ctx, tx, s.log, fileID, back, &in.Book, &in.Item, in.Derived, in.PreserveLocks, heldPlace, key)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// Read before upsertItem returns the book to present.
		wasMissing := false
		if prior != nil {
			if wasMissing, err = itemMissingTx(ctx, tx, prior.itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		// A rebuild adopts the file's WAXBIN_ITEM_PID stamp (organize stamps books too) to
		// restore the book's original identity; identity stays essence-first, so a taken or
		// invalid hint falls back to a fresh PID. Parts of one book share the stamp: the
		// first to create the item adopts it, the rest join it by book key.
		itemID, itemPID, created, stateChanged, held, err := upsertItem(ctx, tx, s.log, in.Item, in.Book.Year, bookAdoptKey{author: in.Book.Author, title: in.Item.Title}, now, in.PreferredItemPID, key)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		res.ItemPID, res.ItemCreated, res.Revived = itemPID, created, stateChanged

		affected := newAffectedRollups()
		affected.deferred = in.DeferRollups

		position, err := keptPositionTx(ctx, tx, itemID, fileID, in)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// Attach this file as a part FIRST, so its role (the first part is the
		// representative 'primary', the rest are 'part', and a copy of a part on disk is
		// an 'alternate') is known before deciding whether it owns the book's metadata,
		// and detach it from any other item.
		dep, err := departingTx(ctx, tx, fileID, in.File.EssenceHash, itemID, in.PreserveLocks)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if created {
			dep.intoPID = itemPID
		}
		// A track turned into a book has one part, so every alternate it kept copies or
		// encodes that part and sits at its position.
		if rekinded {
			if _, err := tx.ExecContext(ctx, "UPDATE item_file SET position = ? WHERE item_id = ? AND role = 'alternate'",
				position, itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// A part read again under another number or at another length moves within the
		// book, and its places go with it and with the parts after it (remapPlacesTx). Its
		// old place is noted here, and the timelines are read only when it moved.
		var was *partWas
		if e, ok := dep.lost[itemID]; ok && e.role != alternateRole && !e.start.Valid {
			was = &partWas{position: e.position}
		}
		encoding, err := encodingAssignedTx(ctx, tx, in.Assigned, itemID, in.File.EssenceHash, priorEssence)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		link, err := linkBookFile(ctx, tx, itemID, fileID, position, in.File, in.LibraryID, wasMissing, encoding)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		role := link.role
		encoding = encoding || link.named
		switch {
		case in.Assigned != nil:
			place := *in.Assigned
			place.Encoding = encoding
			if err := recordAssignedTx(ctx, tx, in.File.EssenceHash, priorEssence, itemID, &place); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		case link.named:
			// The word a catalog made again over the library lost with the import's record,
			// kept so later reads pair the two whatever the files come to be named.
			if err := recordNamedTx(ctx, tx, in.File.EssenceHash, priorEssence, itemID, position); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if was != nil && role != alternateRole && position != was.position {
			if err := carryAlternatesTx(ctx, tx, itemID, in.File, encoding, was.position, position); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// Chapters sync OUTSIDE the audio-change gate (idempotent): an external .cue can
		// change independently of the audio, and a forced rescan must re-import chapters
		// even when the content is unchanged. It no-ops when the stored chapters already
		// match, so a true no-op rescan stays silent. A part's chapters can set its length,
		// so they sync before anything places a position on the book's timeline. A copy of
		// a part keeps none.
		chaptersChanged, priorExtent := false, int64(0)
		if role != alternateRole {
			if chaptersChanged, priorExtent, err = syncChaptersForFile(ctx, tx, itemID, fileID, in.ChapterSource, in.Chapters); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// The part's lengths are read only when its number, its duration or its chapters
		// changed, which a plain re-read changes none of.
		if was != nil && role != alternateRole && (position != was.position || priorMS != in.File.DurationMS || chaptersChanged) {
			extent, err := chapterExtentTx(ctx, tx, itemID, fileID)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			was.length = partEffectiveLength(priorMS, extent)
			if chaptersChanged {
				was.length = partEffectiveLength(priorMS, priorExtent)
			}
			if length := partEffectiveLength(in.File.DurationMS, extent); position != was.position || length != was.length {
				before, err := bookTimelineTx(ctx, tx, itemID, map[int64]partWas{fileID: *was})
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				after, err := bookTimelineTx(ctx, tx, itemID, nil)
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				if err := remapPlacesTx(ctx, tx, itemID, before, after); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
		}
		res.Joined = link.changed
		res.Promoted = append(res.Promoted, link.promoted...)
		if link.demoted {
			if err := refreshCopyDiagnosticsTx(ctx, tx, itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// A part another item brought in, or a file new to the catalog joining a book that
		// stood before this put, moves the places from where it lands on, so they keep
		// their audio, a place where a part starts being that part's. One landing at the
		// end moves nothing: a place at the old end has heard the book, and the new part
		// comes next. The places the other item held come across with the fold below, each
		// inside its own part, and the book stays finished only for a listener who
		// finished that item too, so for no one when the part is new.
		arrived := dep.arrived(itemID) || (len(dep.lost) == 0 && !created)
		if link.changed && role != alternateRole && !link.replaced && arrived {
			span, ok, err := partSpanTx(ctx, tx, itemID, fileID)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if ok && !span.last {
				if err := shiftPositionsTx(ctx, tx, itemID, span.offset, span.length); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
			if err := unfinishForArrivalTx(ctx, tx, itemID, dep.sources(itemID), now); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// A surviving item lost a file (e.g. a multi-file book whose part was retagged
		// into another book): it keeps a primary and its rollups and total are refreshed.
		o, err := reconcileOrphansTx(ctx, tx, link.orphans, dep, affected)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		res.Promoted = append(res.Promoted, o.promoted...)
		handed := carryHandedPID(res, &itemPID, o.handed)
		res.Absorbed = absorbedInto(o.folded, itemPID)
		if res.ItemCreated && o.kept != "" {
			res.Minted = map[model.PID]model.PID{itemPID: o.kept}
			if err := inheritAcquisitionTx(ctx, tx, o.keptID, itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if res.ItemCreated && len(res.Absorbed) == 0 && res.Minted == nil {
			res.Made = []model.PID{itemPID}
		}
		if err := recordLineageTx(ctx, tx, in.Job, res.Absorbed, res.Minted); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// A book a file the folder rule kept alone makes up takes the key the file's tags
		// give it now (a retitled book with no ALBUM, one named for a renamed folder), so a
		// book found later under the old key is a book of its own.
		if in.Adopted && in.OwnKey != "" && role == bookPrimaryRole && in.Assigned == nil {
			rekeyed, err := rekeyOwnBookTx(ctx, tx, itemID, in.OwnKey, now)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			res.MetadataChanged = res.MetadataChanged || rekeyed
		}

		// upsertItem rewrote the title from this part, but the primary part owns the book's
		// metadata, so any other part puts the title back, as does a file the folder rule
		// brought in, whose tags name no book, unless it is the book's only file. On the
		// primary a title the put re-derives settles its provenance here; the other fields
		// settle below.
		ownsMeta := created || role == bookPrimaryRole
		if !ownsMeta { // the year the newest list goes by is the book's too
			if _, err := tx.ExecContext(ctx, "UPDATE playable_item SET release_year = COALESCE((SELECT year FROM book WHERE item_id = ?1), 0) WHERE id = ?1", itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		ownsTitle := created || (ownsMeta && !in.Adopted)
		if ownsMeta && !ownsTitle {
			parts, err := queryInt64sTx(ctx, tx, "SELECT file_id FROM item_file WHERE item_id = ? AND role IN ('primary', 'part')", itemID)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			ownsTitle = len(parts) == 1
		}
		title := titleOf(in.Item)
		switch {
		case !ownsTitle && (held.title != in.Item.Title || held.sort != in.Item.TitleSort):
			if _, err := tx.ExecContext(ctx, "UPDATE playable_item SET title=?, title_sort=?, sort_key=?, title_key=? WHERE id=?",
				held.title, held.sort, itemSortKey(held.title, held.sort), model.SortKey(held.title), itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			title = held
		case ownsTitle && !created:
			var rows map[string]rederivable
			if known := prior.priorFor(itemID); known != nil {
				rows = known.rederivable(in.PreserveLocks)
			} else if rows, err = rederivableRowsTx(ctx, tx, itemID, in.PreserveLocks); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			// The title and its spelling, each re-derived when the put moved it or its row
			// records a value the put does not write.
			var moved []string
			if r, ok := rows["title"]; held.title != in.Item.Title || (ok && r.value != in.Item.Title) {
				moved = append(moved, "title")
			}
			if r, ok := rows["title_sort"]; held.sort != in.Item.TitleSort || (ok && r.value != in.Item.TitleSort) {
				moved = append(moved, "title_sort")
			}
			if len(moved) > 0 {
				if _, err := retireProvenanceTx(ctx, tx, itemID, moved, in.PreserveLocks); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				res.MetadataChanged = true
				// The retire rewrote the title's row, which the overlay's read still holds.
				prior = nil
			}
		}

		// A copy of a part still on disk adds nothing to the book: no metadata, chapters,
		// cover or acquisition, only its own file row and the alternate edge.
		if role == alternateRole {
			return s.attachBookCopyTx(ctx, tx, in, fileID, filePID, itemID, itemPID, link, stateChanged, fileTitle, title, fileBook, affected, res, now, seen)
		}

		// Custom tags are owned by the primary part, like the book's other metadata.
		// Overlay them onto item_tag every scan (idempotent, honoring per-key locks),
		// before upsertBook so its FTS rebuild picks up the tag values.
		tagsChanged := false
		var tagsReplaced []string
		if ownsMeta {
			c, r, err := syncItemTagsTx(ctx, tx, itemID, in.CustomTags, in.PreserveLocks)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			tagsChanged, tagsReplaced = c, r
		}

		// Only the primary part writes the book's metadata/series/contributors/genres/FTS,
		// on a real change or when its tags disagree with the catalog. Gating the metadata
		// on the primary makes one part the owner, so an asymmetrically-tagged later part
		// can't clobber the book's narrator/series/etc. by scan order. The genres are still
		// collected for every changed part so the genre rollup's summed-across-parts
		// duration reflects a newly attached part.
		changed := created || res.FileCreated || res.ContentChanged || res.Relinked || link.changed || rekinded || in.ReResolve
		// The fields the primary part's put re-derives, judged before upsertBook replaces
		// them. Any read of the primary re-derives, a forced rescan of unchanged bytes
		// included, the way a track's put does.
		var rederived []string
		if ownsMeta && !created {
			if err := dropBookFactsTx(ctx, tx, itemID, &in.Book, nil, &fileBook, fileID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if rederived, err = rederivedBookTx(ctx, tx, itemID, in.Book, in.PreserveLocks, prior); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		rewrite := ownsMeta && (changed || len(rederived) > 0)
		if changed || rewrite {
			if err := affected.collect(ctx, tx, itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if rewrite {
			if err := upsertBook(ctx, tx, itemID, in.Book, affected); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := affected.collect(ctx, tx, itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := settleRederivedBookTx(ctx, tx, itemID, rederived, in.PreserveLocks); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			res.MetadataChanged = res.MetadataChanged || len(rederived) > 0
		}
		if !rewrite && (tagsChanged || res.MetadataChanged) {
			// upsertBook (which rebuilds the FTS row) did not run, so refresh the search row
			// directly or a custom-tag change on the primary part, or a re-derived title,
			// would not be searchable until the next audio change. tagsChanged is only ever
			// set for the primary part.
			if err := rebuildItemSearchFTSTx(ctx, tx, itemID, string(model.KindBook)); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if changed || chaptersChanged || res.FactsChanged {
			// The book row exists now (the primary created it); refresh its denormalized
			// total duration so a new part, a changed chapter span or a part measured anew
			// is reflected, and its genres' running times, which count it.
			if err := refreshBookDuration(ctx, tx, itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := affected.collectGenres(ctx, tx, itemID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		// Cover art comes from the primary part (like the rest of the book's metadata),
		// so a later, differently-covered part can't replace it, and from the first part
		// after it that states one when it states none. It runs every scan (idempotent)
		// to still catch a directory cover added later, and for every part, since any
		// part's read can be the one that shows the cover is gone from all of them. Its
		// changed flag feeds the item delta so a cover-only change is not silent.
		artChanged, err := settleFrontTx(ctx, tx, affected, itemID, seen.pic, seen.read(), in.PreserveLocks)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// A book's .cue-sourced chapters are the sidecar analogue of a track's lyrics:
		// both change without the audio bytes changing, so both must reach the scanner's
		// counters rather than reporting as no change at all.
		res.SidecarsChanged = artChanged || chaptersChanged

		// Origin evidence from this part's own tags, recorded only when the book has no
		// acquisition row yet. acquisition is item-level while tags are file-level, so
		// for a multi-file book whichever part is scanned first supplies the row.
		acqAdded, err := insertAcquisitionIfAbsentTx(ctx, tx, itemID, in.Acquisition, in.PreserveLocks)
		if err != nil {
			return err
		}
		if err := oweUnreadTx(ctx, tx, itemID, fileID, prior); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := settleOwedByScanTx(ctx, tx, fileID, itemID, scanSettle{
			isBook: true, fileTitle: fileTitle, title: title, fileBook: fileBook,
			bookRederived: rewrite, preserveLocks: in.PreserveLocks, derived: in.Derived,
			cover: cover, acquisitionRecorded: acqAdded,
			fileTags: in.CustomTags, tagsReplaced: tagsReplaced,
		}); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		if !affected.empty() {
			if err := settleFiledTx(ctx, tx, s.log, affected, now); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		kindLocked := false
		if in.LockKind {
			if kindLocked, err = lockKindTx(ctx, tx, itemID, in.LockKindBy, now); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		if res.FileCreated || res.ContentChanged || res.Relinked || res.FactsChanged {
			if err := appendChange(ctx, tx, "file", filePID, opFor(res.FileCreated)); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// A book also changes when a NEW part is attached or a part is re-linked (its
		// part list, chapters, and total duration move), not only when it is created or
		// a part's bytes change. Attaching the second file of a multi-file book has
		// created=false and ContentChanged=false, so without FileCreated/Relinked here a
		// change_log tailer would never refresh the existing book. An externally-changed
		// .cue (chaptersChanged with unchanged audio) also warrants a delta, as does any part
		// measured anew, whose facts the book's total and its file list read.
		if created || res.ContentChanged || res.FileCreated || res.Relinked || link.changed || res.MetadataChanged || res.FactsChanged || chaptersChanged || stateChanged || artChanged || acqAdded || tagsChanged || kindLocked {
			if err := appendChange(ctx, tx, "item", itemPID, putItemOp(created, handed)); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// resolveScannedFile finds-or-creates the file row for a scanned audio file,
// preserving the pid on a path match (rescan/retag) or an essence match whose old
// path is gone (a move). The book and virtual-track paths share it. It also returns the
// duration the row held before this read (0 for a new row), where a book part's old place
// on its timeline ends, and the essence it held, which the book path's keep and
// assignment rules read and a rip's tracks re-key from when the same audio arrives under a
// new digest (essenceRekeyed).
func (s *Store) resolveScannedFile(ctx context.Context, tx *sql.Tx, libraryID int64, file model.File, ids artistIDLists, accept map[int64]bool, now int64, res *model.ScanItemResult) (int64, model.PID, int64, string, error) {
	if existing, err := fileByPathTx(ctx, tx, file.Path); err != nil {
		return 0, "", 0, "", err
	} else if existing != nil {
		res.ContentChanged = existing.ContentHash != file.ContentHash
		res.FactsChanged = factsMoved(existing, file)
		if err := updateFileRow(ctx, tx, existing.ID, file, ids, res.ContentChanged, now); err != nil {
			return 0, "", 0, "", err
		}
		return existing.ID, existing.PID, existing.DurationMS, existing.EssenceHash, nil
	}
	if file.EssenceHash != "" {
		relink, err := fileByEssenceGoneTx(ctx, tx, file.EssenceHash, file.ContentHash, libraryID, accept)
		if err != nil {
			return 0, "", 0, "", err
		}
		if relink != nil {
			res.Relinked = true
			res.RelinkedFrom = string(relink.Path)
			res.ContentChanged = relink.ContentHash != file.ContentHash
			res.FactsChanged = factsMoved(relink, file)
			if err := updateFileRow(ctx, tx, relink.ID, file, ids, res.ContentChanged, now); err != nil {
				return 0, "", 0, "", err
			}
			if err := renameCopyDetailsTx(ctx, tx, relink.ID, relink.DisplayPath, file.DisplayPath); err != nil {
				return 0, "", 0, "", err
			}
			return relink.ID, relink.PID, relink.DurationMS, relink.EssenceHash, nil
		}
	}
	res.FileCreated = true
	pid := model.NewPID()
	id, err := insertFileRow(ctx, tx, libraryID, pid, file, ids, now)
	if err != nil {
		return 0, "", 0, "", err
	}
	return id, pid, 0, "", nil
}

// upsertBook writes the book subtype row, resolving its series and contributor
// artists first so their ids land on the row, then refreshing the item genres and
// the FTS row. Touched author/narrator artists and genres are recorded in affected
// so their rollups stay consistent (an author is an artist with zero tracks, which
// the rollup recompute represents as a zero row).
func upsertBook(ctx context.Context, tx *sql.Tx, itemID int64, b model.Book, affected *affectedRollups) error {
	seriesID, err := resolveSeries(ctx, tx, b.Series)
	if err != nil {
		return err
	}
	authorID, err := resolveContributors(ctx, tx, itemID, b, affected)
	if err != nil {
		return err
	}
	// The author and narrator displays are stored as given. Whoever builds the split
	// lists from text joins them into the display beside them (the scanner's bookInput,
	// applyBookEdit, syncCreditDenormTx), while the edit and lock-overlay paths carry
	// the stored display next to lists of the linked entities' own names. Deriving the
	// display here from those names would respell a locked author on a rescan and move
	// the column on an edit of another field, since a credit folds onto an entity
	// spelled otherwise ("FRANK HERBERT" on the file, "Frank Herbert" in the catalog).
	// A put handing split names with no display at all gets the display those names
	// make, so a column never disagrees with the credits beside it.
	author := b.Author
	if author == "" {
		author = identity.JoinCredits(b.Authors)
	}
	if b.Narrator == "" {
		b.Narrator = identity.JoinCredits(b.Narrators)
	}
	// A pass looks a book up by its release id, so one given another is asked about afresh, and
	// its fields by any of the three, so a lookup nobody answered is asked again once it gains
	// one.
	if _, err := tx.ExecContext(ctx, `DELETE FROM entity_enrichment WHERE entity_id = ?1 AND entity_type IN (?2, ?3)
		AND EXISTS (SELECT 1 FROM book WHERE item_id = ?1 AND CASE entity_type WHEN ?2 THEN COALESCE(mbid, '') <> ?4 COLLATE NOCASE
			ELSE matched = 0 AND (?4 <> '' AND COALESCE(mbid, '') <> ?4 COLLATE NOCASE OR ?5 <> '' AND asin <> ?5 OR ?6 <> '' AND isbn <> ?6) END)`,
		itemID, model.EnrichBookType, enrichEntityFields, b.MBID, b.ASIN, b.ISBN); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO book
		(item_id, subtitle, author, author_sort, author_sort_key, author_id, narrator, series_id, series_seq,
		 series_seq_sort, date, publisher, asin, isbn, isbn_key, edition, abridged, description, genre, mbid,
		 track_total)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(item_id) DO UPDATE SET
			subtitle=excluded.subtitle, author=excluded.author, author_sort=excluded.author_sort,
			author_sort_key=excluded.author_sort_key,
			author_id=excluded.author_id, narrator=excluded.narrator, series_id=excluded.series_id,
			series_seq=excluded.series_seq, series_seq_sort=excluded.series_seq_sort, date=excluded.date,
			publisher=excluded.publisher, asin=excluded.asin, isbn=excluded.isbn,
			isbn_key=excluded.isbn_key, edition=excluded.edition,
			abridged=excluded.abridged, description=excluded.description, genre=excluded.genre, mbid=excluded.mbid,
			track_total=excluded.track_total`,
		itemID, b.Subtitle, author, b.AuthorSort, authorSortKey(b.AuthorSort, author), nullInt64(authorID), b.Narrator, nullInt64(seriesID),
		b.SeriesSeq, model.SortKey(b.SeriesSeq), model.DateOf(b.Date, b.Year), b.Publisher, b.ASIN, b.ISBN,
		identity.ISBNKey(b.ISBN), b.Edition, nullBool(b.Abridged), b.Description, b.Genre,
		nullStr(b.MBID), nullInt(b.TrackTotal)); err != nil {
		return err
	}
	if err := settleBookStripsTx(ctx, tx, itemID); err != nil {
		return err
	}
	if err := settleArtistIDsOwedTx(ctx, tx, itemID); err != nil {
		return err
	}
	if err := syncItemGenres(ctx, tx, itemID, b.Genres, b.Genre); err != nil {
		return err
	}
	return syncBookSearchFTS(ctx, tx, itemID, b, author)
}

// resolveContributors replaces an item's role-tagged contributors from the book's
// author/narrator/translator/editor lists, creating each person's artist entity.
// An author with no MusicBrainz id takes the one the file lists beside them (resolveArtist).
// It returns the primary (first) author's artist id for the book row. Both the old
// and the new contributor artists are recorded in affected so a retag that swaps an
// author refreshes both rollups.
func resolveContributors(ctx context.Context, tx *sql.Tx, itemID int64, b model.Book, affected *affectedRollups) (int64, error) {
	// Collect the contributors this item currently has, so an author/narrator that
	// the retag drops still has its rollup refreshed. The read fully drains and
	// closes its cursor before the writes below, since an open cursor on this single
	// tx connection would block the DELETE/INSERTs that follow.
	priorArtists, err := contributorArtistIDs(ctx, tx, itemID)
	if err != nil {
		return 0, err
	}
	for _, aid := range priorArtists {
		affected.artists[aid] = true
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM item_contributor WHERE item_id = ?", itemID); err != nil {
		return 0, err
	}

	add := func(names, ids []string, role model.ContributorRole) (int64, error) {
		var firstID int64
		ids = model.CreditMBIDs(names, ids)
		for pos, name := range names {
			aid, err := resolveArtist(ctx, tx, name, ids[pos], affected)
			if err != nil {
				return 0, err
			}
			if aid == 0 {
				continue
			}
			if !slices.Contains(priorArtists, aid) {
				if err := spellCrewTx(ctx, tx, aid, name, affected); err != nil {
					return 0, err
				}
			}
			affected.artists[aid] = true
			if firstID == 0 {
				firstID = aid
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT OR IGNORE INTO item_contributor(item_id, artist_id, role, position) VALUES (?,?,?,?)",
				itemID, aid, string(role), pos); err != nil {
				return 0, err
			}
		}
		return firstID, nil
	}

	authors := b.Authors
	if len(authors) == 0 && b.Author != "" {
		authors = []string{b.Author}
	}
	authorID, err := add(authors, b.AuthorMBIDs, model.RoleAuthor)
	if err != nil {
		return 0, err
	}
	if _, err := add(b.Narrators, nil, model.RoleNarrator); err != nil {
		return 0, err
	}
	if _, err := add(b.Translators, nil, model.RoleTranslator); err != nil {
		return 0, err
	}
	if _, err := add(b.Editors, nil, model.RoleEditor); err != nil {
		return 0, err
	}
	return authorID, nil
}

// contributorArtistIDs returns the artist ids currently credited on an item. It
// drains and closes its cursor before returning, so the caller can safely write to
// the same transaction afterward.
func contributorArtistIDs(ctx context.Context, tx *sql.Tx, itemID int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, "SELECT artist_id FROM item_contributor WHERE item_id = ?", itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var aid int64
		if err := rows.Scan(&aid); err != nil {
			return nil, err
		}
		out = append(out, aid)
	}
	return out, rows.Err()
}

// resolveSeries finds-or-creates a series by its normalized match key, mirroring
// resolveArtist. It returns 0 when the name is blank. A new series is emitted to
// the change_log.
func resolveSeries(ctx context.Context, tx *sql.Tx, name string) (int64, error) {
	mk := identity.MatchKey(name)
	if mk == "" {
		return 0, nil
	}
	var id int64
	err := tx.QueryRowContext(ctx, "SELECT id FROM series WHERE match_key = ?", mk).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if folded, err := foldedEntityTx(ctx, tx, model.MergeSeries, mk); err != nil || folded != 0 {
		return folded, err
	}
	pid := model.NewPID()
	r, err := tx.ExecContext(ctx,
		"INSERT INTO series(pid, name, sort_key, match_key) VALUES (?,?,?,?)",
		string(pid), name, model.SortKey(name), mk)
	if err != nil {
		return 0, err
	}
	id, err = r.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, appendChange(ctx, tx, "series", pid, model.OpCreate)
}

// Book part roles in item_file. The first part attached to a book is the
// representative 'primary' (so the shared item view and rollups find a backing
// file); the rest are 'part'.
const (
	bookPrimaryRole = "primary"
	bookPartRole    = "part"
)

// bookLink is what linkBookFile did: the role the file holds in the book, whether the
// edge changed, the items the detach left behind, the part an alternate copies or encodes,
// whether a part became an alternate (the file took the place of a gone part, or of a
// lesser encoding, or yielded its own to a better one), whether the file took another
// file's place in the book's timeline, and an alternate it promoted in its own place.
type bookLink struct {
	role     string
	changed  bool
	orphans  []int64
	twin     *bookTwin
	encoding *bookTwin
	// named says the file pairs with its part in one codec by its copy name alone
	// (partEncodingTx).
	named    bool
	demoted  bool
	replaced bool
	promoted []model.PromotedFile
}

// bookTwin is a part of a book on another file with the same audio as an arriving file.
type bookTwin struct {
	fileID   int64
	role     string
	position int
	path     []byte
	display  string
}

// linkBookFile attaches fileID to the book at the given part position and detaches
// it from any other item (a file belongs to exactly one item). An existing part keeps
// its role. A file that holds no part of the book and has the audio of one of its parts
// is a copy, an alternate at that part's position, even while the part's path is missing:
// mid-walk the part may have moved to a folder not reached yet, so a copy takes a gone
// part's place only once reconciliation has marked the book missing (bookMissing), the
// part staying as an alternate. A part whose audio the book's primary or a lower file id
// also holds is a copy cataloged as a part of its own before copies became alternates,
// and folds into one now.
//
// Another encoding of the part at its position (model.OtherEncoding) is that part's alternate
// unless it ranks ahead of it the way a track's encodings rank (outranksPrimaryTx); then
// it takes the part's place and the part becomes its alternate, the replacement leaving
// the book's timeline as it was. A part read again yields its place the same way to a
// better encoding the book holds on disk (outrankingAlternateTx), so the walk order does
// not decide which one is the part. A part off disk is replaced only once the book is
// missing, since it may have moved. encoding says a host assigned the file as another
// encoding of the part at position, and a file a host assigned so pairs with the files
// there in one codec too.
func linkBookFile(ctx context.Context, tx *sql.Tx, bookItemID, fileID int64, position int, f model.File, libraryID int64, bookMissing, encoding bool) (*bookLink, error) {
	essence := f.EssenceHash
	prev, err := queryInt64sTx(ctx, tx,
		"SELECT DISTINCT item_id FROM item_file WHERE file_id = ? AND item_id <> ?", fileID, bookItemID)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM item_file WHERE file_id = ? AND item_id <> ?", fileID, bookItemID); err != nil {
		return nil, err
	}
	link := &bookLink{orphans: prev, changed: len(prev) > 0}

	var curRole string
	curPos := -1
	err = tx.QueryRowContext(ctx,
		"SELECT role, position FROM item_file WHERE item_id = ? AND file_id = ? LIMIT 1", bookItemID, fileID).Scan(&curRole, &curPos)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	role := curRole
	if role != bookPrimaryRole {
		var twin *bookTwin
		if essence != "" {
			if twin, err = bookTwinTx(ctx, tx, bookItemID, fileID, essence); err != nil {
				return nil, err
			}
		}
		switch {
		case twin != nil && role != bookPartRole && bookMissing && !pathExists(twin.path):
			if err := demoteBookPartTx(ctx, tx, bookItemID, twin.fileID); err != nil {
				return nil, err
			}
			role, position, link.demoted, link.replaced = twin.role, twin.position, true, true
		case twin != nil && (role != bookPartRole || twin.role == bookPrimaryRole || twin.fileID < fileID):
			role, position, link.twin = alternateRole, twin.position, twin
		case role == alternateRole:
			// Another encoding of a part (a track's encoding alternate the item kept when
			// it turned into a book): it copies no part's audio, and stays a copy.
			position = curPos
		case role != bookPartRole:
			role = ""
		}
	}
	switch role {
	case "":
		enc, encRole, named, err := partEncodingTx(ctx, tx, bookItemID, fileID, position, f, encoding)
		if err != nil {
			return nil, err
		}
		if enc == nil {
			break
		}
		link.named = named
		take := bookMissing
		if pathExists(enc.path) {
			if take, err = outranksPrimaryTx(ctx, tx, libraryID, f, enc); err != nil {
				return nil, err
			}
		}
		if !take {
			role, link.encoding = alternateRole, &bookTwin{fileID: enc.fileID, role: encRole, position: position, path: enc.path, display: enc.display}
			break
		}
		if err := demoteBookPartTx(ctx, tx, bookItemID, enc.fileID); err != nil {
			return nil, err
		}
		role, link.demoted, link.replaced = encRole, true, true
	case bookPrimaryRole, bookPartRole:
		better, err := outrankingAlternateTx(ctx, tx, bookItemID, libraryID, f, func(c altCandidate) bool {
			return c.position == position && model.OtherEncoding(f, c.file(), encoding || c.encoding)
		})
		if err != nil || better == nil {
			if err != nil {
				return nil, err
			}
			break
		}
		if _, err := tx.ExecContext(ctx, "UPDATE item_file SET role = ? WHERE item_id = ? AND file_id = ?",
			role, bookItemID, better.fileID); err != nil {
			return nil, err
		}
		if err := unstampTx(ctx, tx, better.fileID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM chapter WHERE book_item_id = ? AND file_id = ?", bookItemID, fileID); err != nil {
			return nil, err
		}
		link.promoted = append(link.promoted, model.PromotedFile{FilePID: better.pid, LibraryID: better.libraryID, Path: better.path})
		role, link.demoted = alternateRole, true
		link.encoding = &bookTwin{fileID: better.fileID, role: role, position: position, path: better.path, display: better.display}
	}
	if role == "" {
		var hasPrimary int
		if err := tx.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM item_file WHERE item_id = ? AND role = 'primary')", bookItemID).Scan(&hasPrimary); err != nil {
			return nil, err
		}
		role = bookPrimaryRole
		if hasPrimary == 1 {
			role = bookPartRole
		}
	}
	link.role = role
	if role == curRole && position == curPos {
		return link, nil
	}
	link.changed = true
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM item_file WHERE item_id = ? AND file_id = ?", bookItemID, fileID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO item_file(item_id, file_id, role, position) VALUES (?,?,?,?)",
		bookItemID, fileID, role, position); err != nil {
		return nil, err
	}
	return link, nil
}

// encodingAssignedTx says whether a put holds the file as another encoding of its part: by
// its assignment's own word, or by the word the audio took in this book before (under prior,
// for a file encoded again in place), a host's or its copy name's, which a later assignment
// here leaves standing.
func encodingAssignedTx(ctx context.Context, tx *sql.Tx, place *model.AssignedPlace, itemID int64, essence, prior string) (bool, error) {
	if place != nil && place.Encoding {
		return true, nil
	}
	var held bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM assigned_part
		WHERE essence_hash IN (?, ?) AND item_id = ? AND encoding > 0)`, essence, prior, itemID).Scan(&held)
	return held, err
}

// carryAlternatesTx moves to a part's new place in its book the alternates it left at the
// old one: its copies and its other encodings (model.OtherEncoding, encoding being the
// part's own word), each with the place a host assigned it there.
func carryAlternatesTx(ctx context.Context, tx *sql.Tx, bookItemID int64, f model.File, encoding bool, from, to int) error {
	rows, err := tx.QueryContext(ctx, `SELECT itf.file_id, COALESCE(f.essence_hash, ''), `+lostFileCols+`
		FROM item_file itf JOIN file f ON f.id = itf.file_id
		WHERE itf.item_id = ? AND itf.role = 'alternate' AND itf.position = ? AND itf.start_frames IS NULL`, bookItemID, from)
	if err != nil {
		return err
	}
	type alternate struct {
		fileID int64
		edge   lostEdge
	}
	var alts []alternate
	for rows.Next() {
		var a alternate
		if err := rows.Scan(append([]any{&a.fileID, &a.edge.file.EssenceHash}, a.edge.fileFields()...)...); err != nil {
			rows.Close()
			return err
		}
		alts = append(alts, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range alts {
		essence := a.edge.file.EssenceHash
		if (f.EssenceHash == "" || essence != f.EssenceHash) && !model.OtherEncoding(f, a.edge.file, encoding || a.edge.encoding) {
			continue
		}
		if _, err := tx.ExecContext(ctx, "UPDATE item_file SET position = ? WHERE item_id = ? AND file_id = ? AND role = 'alternate'",
			to, bookItemID, a.fileID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE assigned_part SET position = ? WHERE essence_hash = ? AND item_id = ? AND position = ?",
			to, essence, bookItemID, from); err != nil {
			return err
		}
	}
	return nil
}

// keptPositionTx is the position a book part takes: the one a host assigned it, else the one
// the scan read, with the disc or the place the file does not state
// (PutScannedBookInput.DiscUnstated, PlaceUnstated) kept from the position the catalog holds
// for the file, in this book first.
func keptPositionTx(ctx context.Context, tx *sql.Tx, bookItemID, fileID int64, in model.PutScannedBookInput) (int, error) {
	if in.Assigned != nil && in.Assigned.Position != nil {
		return *in.Assigned.Position, nil
	}
	if !in.DiscUnstated && !in.PlaceUnstated {
		return in.Position, nil
	}
	var stored int
	err := tx.QueryRowContext(ctx, `SELECT position FROM item_file WHERE file_id = ?
		ORDER BY item_id = ? DESC, role = 'alternate' LIMIT 1`, fileID, bookItemID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return in.Position, nil
	}
	if err != nil {
		return 0, err
	}
	disc, place := model.SplitPartPosition(in.Position)
	storedDisc, storedPlace := model.SplitPartPosition(stored)
	if in.DiscUnstated {
		disc = storedDisc
	}
	if in.PlaceUnstated {
		place = storedPlace
	}
	return model.PartPosition(disc, place), nil
}

// rekeyOwnBookTx gives a book of one part the key its file's own tags give it, unless
// another book holds that key or it says less than the book's own (bookKeyRank).
func rekeyOwnBookTx(ctx context.Context, tx *sql.Tx, itemID int64, own string, now int64) (bool, error) {
	var cur string
	var parts int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(identity_key, ''),
		(SELECT COUNT(*) FROM item_file WHERE item_id = ? AND role IN ('primary', 'part'))
		FROM playable_item WHERE id = ?`, itemID, itemID).Scan(&cur, &parts); err != nil {
		return false, err
	}
	if parts != 1 || own == cur || bookKeyRank(own) < bookKeyRank(cur) {
		return false, nil
	}
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM playable_item
		WHERE kind = 'book' AND identity_key = ? AND id <> ?)`, own, itemID).Scan(&held); err != nil || held {
		return false, err
	}
	_, err := tx.ExecContext(ctx, "UPDATE playable_item SET identity_key = ?, updated_at = ? WHERE id = ?", own, now, itemID)
	return err == nil, err
}

// bookKeyRank orders book keys by what they say: an identifier, then a title with an
// author, then a title alone, then an essence fallback.
func bookKeyRank(key string) int {
	switch {
	case strings.HasPrefix(key, "asin:"), strings.HasPrefix(key, "isbn:"):
		return 3
	case strings.HasPrefix(key, "book:"):
		if author, _, _ := strings.Cut(strings.TrimPrefix(key, "book:"), "\x1f"); author != "" {
			return 2
		}
		return 1
	}
	return 0
}

// bookTwinTx returns the book's part on another file with the given essence, the primary
// first and then the lowest file id, or nil.
func bookTwinTx(ctx context.Context, tx *sql.Tx, bookItemID, fileID int64, essence string) (*bookTwin, error) {
	var tw bookTwin
	err := tx.QueryRowContext(ctx, `SELECT f.id, itf.role, itf.position, f.path, f.display_path
		FROM item_file itf JOIN file f ON f.id = itf.file_id
		WHERE itf.item_id = ? AND itf.file_id <> ? AND itf.role IN ('primary', 'part') AND f.essence_hash = ?
		ORDER BY itf.role = 'primary' DESC, f.id LIMIT 1`, bookItemID, fileID, essence).Scan(&tw.fileID, &tw.role, &tw.position, &tw.path, &tw.display)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &tw, nil
}

// demoteBookPartTx makes a book's part on fileID an alternate, dropping the chapters it
// held as a part.
func demoteBookPartTx(ctx context.Context, tx *sql.Tx, bookItemID, fileID int64) error {
	if _, err := tx.ExecContext(ctx, "UPDATE item_file SET role = 'alternate' WHERE item_id = ? AND file_id = ?",
		bookItemID, fileID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "DELETE FROM chapter WHERE book_item_id = ? AND file_id = ?", bookItemID, fileID)
	return err
}

// partEncodingTx returns the book's part at position that f is another encoding of
// (model.OtherEncoding, by a host's word when it assigned either one so: encoding for f),
// primary first, with its role, or nil. In a managed library a part whose name f carries
// with a copy mark or another extension (model.CopyNamed) is taken first and holds the same
// word, since the import names a part's other encodings so (organize.CopyRelPath); named
// says the pair in one codec rests on that name.
func partEncodingTx(ctx context.Context, tx *sql.Tx, bookItemID, fileID int64, position int, f model.File, encoding bool) (*standingPrimary, string, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT f.id, f.path, f.display_path, COALESCE(f.essence_hash, ''), itf.role,
			COALESCE(f.codec, ''), COALESCE(f.bitrate, 0), COALESCE(f.sample_rate, 0), COALESCE(f.bit_depth, 0),
			COALESCE(f.duration_ms, 0), l.read_only, l.mode = ?, `+encodingCol+`
		FROM item_file itf JOIN file f ON f.id = itf.file_id JOIN library l ON l.id = f.library_id
		WHERE itf.item_id = ? AND itf.file_id <> ? AND itf.position = ? AND itf.role IN ('primary', 'part')
		ORDER BY itf.role = 'primary' DESC, f.id`, string(model.ModeManaged), bookItemID, fileID, position)
	if err != nil {
		return nil, "", false, err
	}
	defer rows.Close()
	var byWord *standingPrimary
	var wordRole string
	for rows.Next() {
		var sp standingPrimary
		var role string
		var managed, assigned bool
		q := &sp.quality
		if err := rows.Scan(&sp.fileID, &sp.path, &sp.display, &sp.essence, &role,
			&q.Codec, &q.Bitrate, &q.SampleRate, &q.BitDepth, &q.DurationMS, &sp.readOnly, &managed, &assigned); err != nil {
			return nil, "", false, err
		}
		q.EssenceHash = sp.essence
		if managed && model.CopyNamed(string(f.Path), string(sp.path)) && model.OtherEncoding(f, *q, true) {
			return &sp, role, !model.OtherEncoding(f, *q, false), nil
		}
		if byWord == nil && model.OtherEncoding(f, *q, encoding || assigned) {
			byWord, wordRole = &sp, role
		}
	}
	return byWord, wordRole, false, rows.Err()
}

// attachBookCopyTx is PutScannedBook's copy branch: the file is an alternate of the part
// it copies, so the book's metadata, chapters and acquisition are left alone. Its cover
// is the book's only while no file ahead of it states one, and its read finding none can
// be what shows the book's front is on disk nowhere. Any chapters a former part edge stored for the file go, and the owed rows its
// tags pay are settled against the stored book. The book emits an update when the edge
// changed, the put brought it back from missing (stateChanged), or its front moved.
func (s *Store) attachBookCopyTx(ctx context.Context, tx *sql.Tx, in model.PutScannedBookInput, fileID int64, filePID model.PID,
	itemID int64, itemPID model.PID, link *bookLink, stateChanged bool, fileTitle, title itemTitle, fileBook model.Book, affected *affectedRollups, res *model.ScanItemResult, now int64, seen scannedCover) error {
	const op = "store.PutScannedBook"
	res.AttachedAsCopy, res.Joined = true, link.changed
	d := model.FileDiagnostic{Code: model.DiagDuplicateCopy, Severity: model.SeverityInfo}
	if link.twin != nil {
		d.Detail = link.twin.display
	} else if link.encoding != nil {
		d.Code, d.Detail = model.DiagAlternateEncoding, link.encoding.display
	} else if primary, err := primaryFileTx(ctx, tx, itemID); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	} else if primary != nil {
		d = copyDiagnostic(in.File.EssenceHash, primary)
	}
	if err := upsertFileDiagnosticTx(ctx, tx, fileID, model.OriginScan, "", d, now); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM chapter WHERE book_item_id = ? AND file_id = ?", itemID, fileID); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if link.changed {
		if err := affected.collect(ctx, tx, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := refreshBookDuration(ctx, tx, itemID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	if !affected.empty() {
		if err := settleFiledTx(ctx, tx, s.log, affected, now); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	// Ahead of the owed rows, which read the front as the put leaves it.
	front, err := settleFrontTx(ctx, tx, affected, itemID, seen.pic, seen.read(), in.PreserveLocks)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	res.SidecarsChanged = front
	authors := fileBook.Authors
	if len(authors) == 0 {
		authors = identity.SplitCredits(fileBook.Author)
	}
	names, err := readCopyTagsTx(ctx, tx, statedNames{authors, slices.Concat(in.MBArtistIDs, in.MBAlbumArtistIDs)})
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := settleOwedByScanTx(ctx, tx, fileID, itemID, scanSettle{
		isBook: true, fileTitle: fileTitle, title: title, fileBook: fileBook,
		preserveLocks: in.PreserveLocks, derived: in.Derived, cover: seen.pic, fileTags: in.CustomTags, copyTags: names,
	}); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if res.FileCreated || res.ContentChanged || res.Relinked || res.FactsChanged {
		if err := appendChange(ctx, tx, "file", filePID, opFor(res.FileCreated)); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	if link.changed || stateChanged || front {
		if err := appendChange(ctx, tx, "item", itemPID, model.OpUpdate); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return nil
}

// partEffectiveLength is how far a part advances its book's timeline: its measured length,
// or the extent of its chapters (partExtentExpr) when they run past it, so a part of
// unknown length with real chapters still counts and no chapter falls past the total.
// Every reader and writer of the timeline lays a part out by this one rule: the chapter
// list, the stored total, the spans places are remapped against, the chapter edit's
// split, and a scan's resize.
func partEffectiveLength(measured, extent int64) int64 { return max(measured, extent) }

// derivedExtentRel is how far a file's preferred derived chapter source runs on a book,
// as a relation of at most one row (e): the furthest start or end of the source the file
// shows first (chapterSourcesByRank), each source's rows grouped once. %[1]s is the book's
// item id and %[2]s the file's id.
var derivedExtentRel = `SELECT e FROM (SELECT MAX(MAX(d.start_ms, d.end_ms)) AS e, d.source AS s FROM chapter d
		WHERE d.book_item_id = %[1]s AND d.file_id = %[2]s AND d.source <> 'user'
		GROUP BY d.source ORDER BY ` + chapterRankSQL("s") + `, s LIMIT 1)`

// partExtentExpr is how far a part's chapters run on its book: the further of the user's
// chapters and the file's preferred derived source, the chapters the read shows or floors
// the timeline with (bookChapters, which reads the same rule in Go over the rows it shows,
// chapterExtent). Another derived source the file also carries is hidden and counts for
// nothing. Each arm reads a part's rows once; a subquery picking the source per row made
// reading a 2,000-chapter book take seconds. %[1]s is the book's item id and %[2]s the
// file's id.
var partExtentExpr = `COALESCE((SELECT MAX(e) FROM (
	SELECT MAX(MAX(c.start_ms, c.end_ms)) AS e FROM chapter c
		WHERE c.book_item_id = %[1]s AND c.file_id = %[2]s AND c.source = 'user'
	UNION ALL ` + derivedExtentRel + `)), 0)`

// partExtentsQ is partExtentExpr for each file holding chapters on the book ?1, fileExtentQ
// for the one file ?2, and derivedExtentQ its derived source's alone.
var (
	partExtentsQ = `SELECT x.file_id, ` + fmt.Sprintf(partExtentExpr, "?1", "x.file_id") + `
		FROM (SELECT DISTINCT file_id FROM chapter WHERE book_item_id = ?1 AND file_id IS NOT NULL) x`
	fileExtentQ    = "SELECT " + fmt.Sprintf(partExtentExpr, "?1", "?2")
	derivedExtentQ = "SELECT COALESCE((" + fmt.Sprintf(derivedExtentRel, "?1", "?2") + "), 0)"
)

// partExtents reads how far each file's chapters run on a book (partExtentExpr), by file
// id; a file with none is absent.
func partExtents(ctx context.Context, q queryer, bookID int64) (map[int64]int64, error) {
	rows, err := q.QueryContext(ctx, partExtentsQ, bookID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, ext int64
		if err := rows.Scan(&id, &ext); err != nil {
			return nil, err
		}
		out[id] = ext
	}
	return out, rows.Err()
}

// bookEffectiveDurationSum is the SQL subquery for a book's total running time: the
// sum of its parts' effective lengths (partEffectiveLength). The "%s" is the correlated
// book item id.
var bookEffectiveDurationSum = `(
	SELECT COALESCE(SUM(MAX(COALESCE(f.duration_ms, 0), ` + fmt.Sprintf(partExtentExpr, "itf.item_id", "itf.file_id") + `)), 0)
	FROM item_file itf JOIN file f ON f.id = itf.file_id
	WHERE itf.item_id = %s AND itf.role IN ('primary', 'part'))`

// refreshBookDuration recomputes a book's denormalized total_duration_ms from its
// current parts (effective durations). It is a no-op for a non-book item (the UPDATE
// matches no book row), so callers on the shared track/book detach paths can call it
// unconditionally.
func refreshBookDuration(ctx context.Context, tx *sql.Tx, itemID int64) error {
	_, err := tx.ExecContext(ctx, refreshBookDurationQ, itemID)
	return err
}

// refreshBookDurationQ and refreshAllBookDurationsQ write the stored totals from
// bookEffectiveDurationSum: one book's, and every book's whose total moved, returning
// those books.
var (
	refreshBookDurationQ     = "UPDATE book SET total_duration_ms = " + fmt.Sprintf(bookEffectiveDurationSum, "book.item_id") + " WHERE item_id = ?"
	refreshAllBookDurationsQ = `UPDATE book SET total_duration_ms = s.total
		FROM (SELECT b.item_id AS id, ` + fmt.Sprintf(bookEffectiveDurationSum, "b.item_id") + ` AS total FROM book b) s
		WHERE book.item_id = s.id AND book.total_duration_ms <> s.total
		RETURNING book.item_id`
)

// refreshAllBookDurations recomputes every book's total from its current parts. The
// per-write refreshes keep the column current; this whole-catalog pass is the repair
// for drift `db verify` reports, which a plain rescan leaves alone, since a put refreshes
// a book's total only when one of its parts changes. It writes only the books whose total
// moved, each sum computed once, and returns how many. A book's item view reads its
// length from the total, so each book it moves gets an update delta.
func refreshAllBookDurations(ctx context.Context, tx *sql.Tx) (int, error) {
	moved, err := queryInt64sTx(ctx, tx, refreshAllBookDurationsQ)
	if err != nil {
		return 0, err
	}
	slices.Sort(moved)
	for _, id := range moved {
		if err := appendItemUpdateTx(ctx, tx, id); err != nil {
			return 0, err
		}
	}
	return len(moved), nil
}

// isbnKeyMove is a book whose stored isbn_key is not the key its ISBN folds to, with the
// key it should hold.
type isbnKeyMove struct {
	id  int64
	key string
}

// bookISBNKeyMoves lists the books whose isbn_key has drifted from identity.ISBNKey of
// their ISBN. Like the sort keys the key is generated in Go, so the comparison streams
// rather than running in SQL, and only rows with something in either column are read.
// The drift check counts these and the repair writes them, from this one query.
func bookISBNKeyMoves(ctx context.Context, q queryer) ([]isbnKeyMove, error) {
	rows, err := q.QueryContext(ctx, "SELECT item_id, isbn, isbn_key FROM book WHERE isbn <> '' OR isbn_key <> ''")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var moves []isbnKeyMove
	for rows.Next() {
		var id int64
		var isbn, key string
		if err := rows.Scan(&id, &isbn, &key); err != nil {
			return nil, err
		}
		if want := identity.ISBNKey(isbn); want != key {
			moves = append(moves, isbnKeyMove{id, want})
		}
	}
	return moves, rows.Err()
}

// refreshAllISBNKeysTx sets each drifted book's isbn_key to identity.ISBNKey of its ISBN,
// the repair for the drift VerifyDerived reports. A rescan rewrites the key only for a
// book whose file changed. Nothing an item view shows reads the key, so no delta is
// emitted.
func refreshAllISBNKeysTx(ctx context.Context, tx *sql.Tx) (int, error) {
	moves, err := bookISBNKeyMoves(ctx, tx)
	if err != nil {
		return 0, err
	}
	for _, m := range moves {
		if _, err := tx.ExecContext(ctx, "UPDATE book SET isbn_key = ? WHERE item_id = ?", m.key, m.id); err != nil {
			return 0, err
		}
	}
	return len(moves), nil
}

// chapterSourceRank orders chapter sources by precedence (lower wins). A remote
// podcast:chapters JSON is richest and outranks embedded chapters (the documented
// episode contract); for books (which never carry podcast_url) embedded chapters are
// authoritative over an external .cue, which is over the streams joined into the file,
// and a synthesized single chapter ranks below a real source. One ordering serves both
// kinds because their source sets are disjoint (books: embedded/cue/joined/synthetic;
// episodes: podcast_url).
// These literals are not model.ProvenanceSource: they name a derivation method, which
// is what the ranking is over, so unifying the two vocabularies would break it.
func chapterSourceRank(source string) int {
	if source == "user" {
		// A user-curated chapter list is authoritative over any derived source.
		return -1
	}
	if i := slices.Index(chapterSourcesByRank, source); i >= 0 {
		return i
	}
	return len(chapterSourcesByRank)
}

// chapterSourcesByRank lists the derived chapter sources, the one a file shows first.
var chapterSourcesByRank = []string{"podcast_url", "embedded", "cue", "joined", "synthetic"}

// chapterRankSQL is chapterSourceRank for a derived source column, for a statement to
// order by.
func chapterRankSQL(col string) string {
	var b strings.Builder
	b.WriteString("CASE ")
	b.WriteString(col)
	for i, s := range chapterSourcesByRank {
		fmt.Fprintf(&b, " WHEN '%s' THEN %d", s, i)
	}
	fmt.Fprintf(&b, " ELSE %d END", len(chapterSourcesByRank))
	return b.String()
}

// preferredChapters returns the chapters of the single highest-precedence source
// present for a file (embedded over cue), so a file that briefly carries both does
// not read back a merged, doubled chapter list. Two sources of one rank go by name, as
// partExtentExpr orders them.
func preferredChapters(bySource map[string][]model.Chapter) []model.Chapter {
	best, bestRank := "", 1<<30
	for source := range bySource {
		if r := chapterSourceRank(source); r < bestRank || r == bestRank && source < best {
			best, bestRank = source, r
		}
	}
	return bySource[best]
}

// syncChaptersForFile is the authoritative book-scan chapter write: it replaces ALL
// of a file's chapters (every source) with the scanned set, tagged with source, so a
// source that no longer applies (a synthetic single chapter superseded by embedded
// chapters, or vice versa) is cleared. It is idempotent, so the book scan can call it
// unconditionally (a forced rescan or an externally-changed .cue re-imports chapters
// even when the audio is unchanged) without churning a true no-op rescan. When it changes
// them it also returns how far the file's chapters ran before (chapterExtentTx).
func syncChaptersForFile(ctx context.Context, tx *sql.Tx, bookItemID, fileID int64, source string, chapters []model.Chapter) (bool, int64, error) {
	if source == "" {
		source = "embedded"
	}
	return syncChapters(ctx, tx, bookItemID, fileKey(fileID), source, chapters, false, true)
}

// syncChaptersForFileSource replaces only ONE source's chapters for a file, leaving a
// multi-file book's other parts (and this part's chapters from a richer source)
// intact. It serves the sources that arrive without a scan of the audio: a podcast's
// chapter URL and a user's own chapters.
func syncChaptersForFileSource(ctx context.Context, tx *sql.Tx, bookItemID, fileID int64, source string, chapters []model.Chapter) (bool, error) {
	changed, _, err := syncChapters(ctx, tx, bookItemID, fileKey(fileID), source, chapters, true, false)
	return changed, err
}

// syncChaptersForItemSourceTx replaces one source's chapters kept on an item rather than
// on one of its files (file_id NULL), which no file's removal touches: an episode's feed
// chapters, known before any download and kept across them.
func syncChaptersForItemSourceTx(ctx context.Context, tx *sql.Tx, itemID int64, source string, chapters []model.Chapter) (bool, error) {
	changed, _, err := syncChapters(ctx, tx, itemID, sql.NullInt64{}, source, chapters, true, false)
	return changed, err
}

// fileKey is the chapter rows of the file with id: the file_id they are stored under.
func fileKey(id int64) sql.NullInt64 { return sql.NullInt64{Int64: id, Valid: true} }

// The statements over one file's chapter rows, or an item's own, completed by
// chapterRowsOf.
const (
	chapterRowsSelect = "SELECT position, title, start_ms, end_ms, source FROM chapter"
	chapterRowsDelete = "DELETE FROM chapter"
)

// chapterRowsOf completes prefix to the chapter rows of file on the item, or the item's own
// rows for a null file, either one seek on chapter_book_file.
func chapterRowsOf(prefix string, itemID int64, file sql.NullInt64) (string, []any) {
	if !file.Valid {
		return prefix + " WHERE book_item_id = ? AND file_id IS NULL", []any{itemID}
	}
	return prefix + " WHERE book_item_id = ? AND file_id = ?", []any{itemID, file.Int64}
}

// syncChapters replaces a file's chapters with the desired set tagged with source,
// reporting whether it changed anything and, when it did and measure is set, how far
// the file's chapters ran before. scopeToSource limits the replace (and the no-op
// comparison) to rows of that source; otherwise it replaces every source's rows for the
// file. It no-ops (no write, no change) when the stored rows already match, so a no-op
// rescan stays change_log-silent. A null file is the rows kept on the item itself.
func syncChapters(ctx context.Context, tx *sql.Tx, bookItemID int64, file sql.NullInt64, source string, chapters []model.Chapter, scopeToSource, measure bool) (bool, int64, error) {
	chapters = normalizeChapterStarts(chapters)
	if same, err := chaptersInSync(ctx, tx, bookItemID, file, source, chapters, scopeToSource); err != nil {
		return false, 0, err
	} else if same {
		return false, 0, nil
	}
	var prior int64
	if measure {
		var err error
		if prior, err = chapterExtentTx(ctx, tx, bookItemID, file.Int64); err != nil {
			return false, 0, err
		}
	}
	del, args := chapterRowsOf(chapterRowsDelete, bookItemID, file)
	if scopeToSource {
		del += " AND source = ?"
		args = append(args, source)
	} else {
		// An all-source scan replace never touches user-curated chapters, so a
		// `scan --force` cannot discard them (they win on read via chapterSourceRank).
		del += " AND source <> 'user'"
	}
	if _, err := tx.ExecContext(ctx, del, args...); err != nil {
		return false, 0, err
	}
	for _, c := range chapters {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO chapter(book_item_id, file_id, position, title, start_ms, end_ms, source) VALUES (?,?,?,?,?,?,?)",
			bookItemID, file, c.Position, c.Title, c.FileStartMS, c.FileEndMS, source); err != nil {
			return false, 0, err
		}
	}
	return true, prior, nil
}

// normalizeChapterStarts puts one file's chapters in start order and collapses any
// that share a start, keeping the last of them. The read path spans each chapter to
// the next start, so an earlier chapter at the same instant would have no span, and
// at offset 0 it would read back as open-ended. Start-only sources make the collision
// real (an ASF marker inside the preroll lands at 0 beside the first real one), and
// SetItemChapters refuses such a list, so the stored rows must never hold one. A
// curated list arrives already ordered and distinct, so this leaves it as it is.
func normalizeChapterStarts(chs []model.Chapter) []model.Chapter {
	out := slices.Clone(chs)
	slices.SortStableFunc(out, func(a, b model.Chapter) int { return cmp.Compare(a.FileStartMS, b.FileStartMS) })
	n := 0
	for _, c := range out {
		if n > 0 && out[n-1].FileStartMS == c.FileStartMS {
			out[n-1] = c
			continue
		}
		out[n] = c
		n++
	}
	out = out[:n]
	for i := range out {
		out[i].Position = i
	}
	return out
}

// chaptersInSync reports whether the stored chapters already equal want (count,
// order, title, offsets), all under source. scopeToSource compares only that
// source's rows; otherwise it compares every row for the file and requires each to
// carry source (so an all-source replace no-ops only when nothing at all differs).
func chaptersInSync(ctx context.Context, tx *sql.Tx, bookItemID int64, file sql.NullInt64, source string, want []model.Chapter, scopeToSource bool) (bool, error) {
	q, args := chapterRowsOf(chapterRowsSelect, bookItemID, file)
	if scopeToSource {
		q += " AND source = ?"
		args = append(args, source)
	} else {
		// Mirror the all-source replace, which never deletes user chapters, so the
		// no-op comparison ignores them too (a scan stays silent when only its own
		// derived sources are unchanged).
		q += " AND source <> 'user'"
	}
	q += " ORDER BY position"
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	type have struct {
		c   model.Chapter
		src string
	}
	var stored []have
	for rows.Next() {
		var h have
		if err := rows.Scan(&h.c.Position, &h.c.Title, &h.c.FileStartMS, &h.c.FileEndMS, &h.src); err != nil {
			return false, err
		}
		stored = append(stored, h)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(stored) != len(want) {
		return false, nil
	}
	for i, w := range want {
		h := stored[i]
		if h.src != source || h.c.Position != w.Position || h.c.Title != w.Title ||
			h.c.FileStartMS != w.FileStartMS || h.c.FileEndMS != w.FileEndMS {
			return false, nil
		}
	}
	return true, nil
}

// syncBookSearchFTS rebuilds a book's search row (bookSearchRowTx) from the values
// the caller just stored, author being the display the book row holds.
func syncBookSearchFTS(ctx context.Context, tx *sql.Tx, itemID int64, b model.Book, author string) error {
	r, err := bookSearchRowTx(ctx, tx, itemID, b, author)
	if err != nil {
		return err
	}
	return writeSearchRowTx(ctx, tx, itemID, r)
}

// nullBool renders an optional bool as a nullable INTEGER (NULL when unknown).
func nullBool(b *bool) any {
	if b == nil {
		return nil
	}
	if *b {
		return 1
	}
	return 0
}

// BookByPID returns the full read shape for a book: its item view plus subtitle,
// series placement, contributors, backing parts (in reading order), and chapters
// resolved to book-timeline offsets, with the total summed-across-parts duration.
func (s *Store) BookByPID(ctx context.Context, pid model.PID) (*model.BookDetail, error) {
	const op = "store.BookByPID"
	item, err := s.ItemByPID(ctx, pid)
	if err != nil {
		return nil, err
	}
	if item.Kind != model.KindBook {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "item is not a book: "+string(pid))
	}

	d := &model.BookDetail{Item: item}
	var seriesPID sql.NullString
	var abridged sql.NullInt64
	var bookItemID int64
	if err := s.rdb().QueryRowContext(ctx,
		`SELECT pi.id, b.subtitle, b.series_seq, b.publisher, b.asin, b.isbn, b.edition, b.abridged,
			b.description, srs.pid
		 FROM playable_item pi JOIN book b ON b.item_id = pi.id
		 LEFT JOIN series srs ON srs.id = b.series_id
		 WHERE pi.pid = ?`, string(pid)).
		Scan(&bookItemID, &d.Subtitle, &d.SeriesSeq, &d.Publisher, &d.ASIN, &d.ISBN, &d.Edition,
			&abridged, &d.Description, &seriesPID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, waxerr.New(waxerr.CodeNotFound, op, "no such book: "+string(pid))
		}
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	d.Series = item.Series
	d.SeriesPID = model.PID(seriesPID.String)
	if abridged.Valid {
		v := abridged.Int64 != 0
		d.Abridged = &v
	}

	contribs, err := s.bookContributors(ctx, bookItemID)
	if err != nil {
		return nil, err
	}
	d.Contributors = contribs
	for _, c := range contribs {
		switch c.Role {
		case model.RoleAuthor:
			d.Authors = append(d.Authors, c.Name)
		case model.RoleNarrator:
			d.Narrators = append(d.Narrators, c.Name)
		case model.RoleTranslator:
			d.Translators = append(d.Translators, c.Name)
		case model.RoleEditor:
			d.Editors = append(d.Editors, c.Name)
		}
	}

	parts, err := s.bookParts(ctx, bookItemID)
	if err != nil {
		return nil, err
	}
	// The total is the book-timeline length from bookChapters (the sum of effective
	// part durations), so it always covers the chapter span and matches the
	// denormalized book.total_duration_ms used by the list view.
	chapters, total, err := s.bookChapters(ctx, bookItemID, parts)
	if err != nil {
		return nil, err
	}
	d.Files = make([]model.BookPart, len(parts))
	for i, p := range parts {
		d.Files[i] = p.BookPart
		d.IdentityHeld = d.IdentityHeld || (p.role == bookPrimaryRole && p.Assigned)
	}
	d.Chapters = chapters
	d.TotalDurationMS = total
	return d, nil
}

// bookContributors returns a book's role-tagged contributors ordered by role then
// credited position.
func (s *Store) bookContributors(ctx context.Context, bookItemID int64) ([]model.Contributor, error) {
	const op = "store.BookByPID"
	rows, err := s.rdb().QueryContext(ctx,
		`SELECT a.pid, a.name, ic.role, ic.position
		 FROM item_contributor ic JOIN artist a ON a.id = ic.artist_id
		 WHERE ic.item_id = ? ORDER BY ic.role, ic.position`, bookItemID)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.Contributor
	for rows.Next() {
		var c model.Contributor
		var role string
		if err := rows.Scan(&c.ArtistPID, &c.Name, &role, &c.Position); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		c.Role = model.ContributorRole(role)
		out = append(out, c)
	}
	return out, rows.Err()
}

// bookPart pairs the public part shape with internals the reads need (the file's
// rowid for the chapter lookup, its raw path bytes for organize, and a numeric-
// aware sort key over its rel_path), since the model boundary exposes only the
// file pid.
type bookPart struct {
	model.BookPart
	fileID     int64
	path       []byte
	sortKey    string
	role       string // the item_file edge role: primary or part
	libraryPID model.PID
	virtual    bool              // the edge plays a window of the file
	facts      model.ItemFileRef // the file's facts alone (fileFactCols)
}

// bookParts returns a book's parts in reading order, leaving out alternates. It is the
// single source for both the chapter timeline (bookChapters) and organize (ItemFiles).
// Parts order by the stored part position, then a numeric-aware key over the rel
// path, so an unnumbered set ("p2", "p10") sorts naturally rather than
// lexicographically (which would place "p10" before "p2" and corrupt the timeline).
func (s *Store) bookParts(ctx context.Context, bookItemID int64) ([]bookPart, error) {
	return bookPartsQ(ctx, s.rdb(), bookItemID)
}

// bookPartsQ is bookParts over an explicit queryer, so the user-chapter write
// path can read the parts inside its own transaction (the same reading order the
// read timeline uses).
func bookPartsQ(ctx context.Context, q queryer, bookItemID int64) ([]bookPart, error) {
	const op = "store.bookParts"
	rows, err := q.QueryContext(ctx,
		`SELECT f.id, f.pid, f.path, f.display_path, itf.position, f.rel_path, itf.role,
			(SELECT l.pid FROM library l WHERE l.id = f.library_id), itf.start_frames IS NOT NULL,
			`+assignedCol+`, `+fileFactCols+`
		 FROM item_file itf JOIN file f ON f.id = itf.file_id
		 WHERE itf.item_id = ? AND itf.role IN ('primary', 'part')`, bookItemID)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []bookPart
	for rows.Next() {
		var p bookPart
		var rel []byte
		if err := rows.Scan(append([]any{&p.fileID, &p.FilePID, &p.path, &p.DisplayPath, &p.Position, &rel, &p.role,
			&p.libraryPID, &p.virtual, &p.Assigned}, fileFactDests(&p.facts)...)...); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		p.DurationMS = p.facts.DurationMS
		// model.SortKey zero-pads digit runs, so a plain string compare of the keys is
		// numeric-aware ("p0000000002" < "p0000000010").
		p.sortKey = model.SortKey(string(rel))
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	sortBookParts(out)
	return out, nil
}

// sortBookParts puts a book's parts in reading order: position, then part name, then file
// id. The query has no ORDER BY, and folding can give two part names one key, so the file
// id breaks the last tie rather than leaving reading order to row order.
func sortBookParts(parts []bookPart) {
	sort.SliceStable(parts, func(i, j int) bool {
		if parts[i].Position != parts[j].Position {
			return parts[i].Position < parts[j].Position
		}
		if parts[i].sortKey != parts[j].sortKey {
			return parts[i].sortKey < parts[j].sortKey
		}
		return parts[i].fileID < parts[j].fileID
	})
}

// bookChapters resolves a book's chapters into book-timeline order and offsets. It
// walks the parts in reading order, each advancing the timeline by its effective length
// (partEffectiveLength), so a chapter's stored file-relative offset becomes an offset
// from the start of the whole book, and it sets each part's StartMS and EffectiveMS. An
// open (zero) end is filled from the next chapter's start, and the final open end from
// the total, which it returns too, so BookByPID's reported total can never fall short of
// the chapter span. CurrentChapter ignores the returned total.
func (s *Store) bookChapters(ctx context.Context, bookItemID int64, parts []bookPart) ([]model.Chapter, int64, error) {
	const op = "store.BookByPID"
	// One query for the whole book's chapters, grouped by file in memory, then a walk of
	// the parts in reading order. Iterating parts (not the chapter rows) is what lets a
	// part with no chapters still advance the cumulative book-timeline offset, and it
	// avoids a per-part round trip on a heavily split book.
	bySource, err := s.chaptersBySource(ctx, bookItemID)
	if err != nil {
		return nil, 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	// User chapters are authored against the whole book timeline (SetItemChapters
	// splits one flat list across the parts), so their presence on any part
	// suppresses the derived sources book-wide: a part the user's list leaves
	// uncovered stays empty rather than falling back to its scanned chapters,
	// which would interleave two navigations. Derived sources keep per-file
	// precedence, since different parts can legitimately carry different sources
	// (one part embedded, another cue). A suppressed source still sets its part's
	// length (partExtentExpr), so the timeline the curation was split against stands.
	userCurated := false
	for _, srcs := range bySource {
		if len(srcs["user"]) > 0 {
			userCurated = true
			break
		}
	}
	var out []model.Chapter
	var cum int64
	pos := 0
	for i := range parts {
		part := &parts[i]
		shown := bySource[part.fileID]["user"]
		if !userCurated {
			shown = preferredChapters(bySource[part.fileID])
		}
		for _, c := range shown {
			c.FilePID = part.FilePID
			c.Position = pos
			c.StartMS = cum + c.FileStartMS
			if c.FileEndMS > 0 {
				c.EndMS = cum + c.FileEndMS
			}
			pos++
			out = append(out, c)
		}
		part.StartMS = cum
		part.EffectiveMS = partEffectiveLength(part.DurationMS, chapterExtent(bySource[part.fileID]))
		cum += part.EffectiveMS
	}
	fillOpenEnds(out, cum)
	// A last chapter the book does not run past (a marker where it ends) has no end of
	// its own, as an episode's has none, so it reads open rather than as a span ending
	// where it starts, which no chapter list could set back.
	if n := len(out); n > 0 && out[n-1].EndMS <= out[n-1].StartMS {
		out[n-1].EndMS = 0
	}
	return out, cum, nil
}

// chaptersBySource reads a book's file chapters grouped by file and then by source, since
// a file may briefly carry chapters from more than one source (podcast_url chapters beside
// embedded ones, say) and the read shows one per file (preferredChapters).
func (s *Store) chaptersBySource(ctx context.Context, bookItemID int64) (map[int64]map[string][]model.Chapter, error) {
	rows, err := s.rdb().QueryContext(ctx,
		`SELECT file_id, title, start_ms, end_ms, source FROM chapter
		 WHERE book_item_id = ? AND file_id IS NOT NULL ORDER BY position, start_ms`, bookItemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bySource := map[int64]map[string][]model.Chapter{}
	for rows.Next() {
		var fid int64
		var source string
		var c model.Chapter
		if err := rows.Scan(&fid, &c.Title, &c.FileStartMS, &c.FileEndMS, &source); err != nil {
			return nil, err
		}
		if bySource[fid] == nil {
			bySource[fid] = map[string][]model.Chapter{}
		}
		bySource[fid][source] = append(bySource[fid][source], c)
	}
	return bySource, rows.Err()
}

// chapterExtent is partExtentExpr over one file's rows as chaptersBySource groups them,
// so the read takes a part's length from the very rows it shows: the furthest start or
// end among the user's rows and the preferred derived source's.
func chapterExtent(bySource map[string][]model.Chapter) int64 {
	var ext int64
	reach := func(chs []model.Chapter) {
		for _, c := range chs {
			ext = max(ext, c.FileStartMS, c.FileEndMS)
		}
	}
	reach(bySource["user"])
	derived := make(map[string][]model.Chapter, len(bySource))
	for src, chs := range bySource {
		if src != "user" {
			derived[src] = chs
		}
	}
	reach(preferredChapters(derived))
	return ext
}

// fillOpenEnds gives each open-ended chapter the next chapter's start for its end, and
// the last the total, so each chapter has a concrete [start, end) span. Starts are
// distinct within a file (normalizeChapterStarts), so only a last chapter at the total
// has an empty one, which bookChapters reads as open.
func fillOpenEnds(chs []model.Chapter, total int64) {
	for i := range chs {
		if chs[i].EndMS != 0 {
			continue
		}
		if i+1 < len(chs) {
			chs[i].EndMS = chs[i+1].StartMS
		} else {
			chs[i].EndMS = total
		}
	}
}

// Chapters returns a book's chapters in book-timeline order, the read backing the
// CLI chapter listing and chapter-level resume. CodeNotFound when pid is not a book.
func (s *Store) Chapters(ctx context.Context, pid model.PID) ([]model.Chapter, error) {
	const op = "store.Chapters"
	bookItemID, kind, err := s.itemIDKindByPID(ctx, pid, op)
	if err != nil {
		return nil, err
	}
	if kind != string(model.KindBook) {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "item is not a book: "+string(pid))
	}
	parts, err := s.bookParts(ctx, bookItemID)
	if err != nil {
		return nil, err
	}
	chs, _, err := s.bookChapters(ctx, bookItemID, parts)
	return chs, err
}

// CurrentChapter returns the chapter a book-timeline position (the resume position) is
// in: the last chapter starting at or before it, so a position in a gap between two
// chapters is in the one before, as a listener there last heard it, and a position at a
// chapter's start is that chapter's (spanAt's rule). A position before the first chapter
// names the first, and one past the end the last. It returns nil when the book has no
// chapters.
func (s *Store) CurrentChapter(ctx context.Context, pid model.PID, positionMS int64) (*model.Chapter, error) {
	chs, err := s.Chapters(ctx, pid)
	if err != nil || len(chs) == 0 {
		return nil, err
	}
	at := 0
	for i := range chs {
		if chs[i].StartMS <= positionMS {
			at = i
		}
	}
	return &chs[at], nil
}

// BooksInSeries returns the books of a series in sequence order (the zero-padded
// series_seq_sort, then title), demonstrating decimal/string series ordering.
func (s *Store) BooksInSeries(ctx context.Context, seriesPID model.PID) ([]*model.ItemView, error) {
	const op = "store.BooksInSeries"
	seriesID, err := s.idByPID(ctx, "series", seriesPID, op)
	if err != nil {
		return nil, err
	}
	rows, err := s.rdb().QueryContext(ctx,
		itemSelect+" WHERE bk.series_id = ? ORDER BY bk.series_seq_sort, pi.sort_key, pi.pid", seriesID)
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

// ItemFiles returns every file backing an item: its parts in the same natural reading
// order the chapter timeline uses (one row for a track or single-file book, every part
// for a multi-file book), so organize moves a book's parts in order, then its
// alternates by position.
//
// Each ref carries its item_file edge role alongside the position. The two are
// independent: the primary is whichever part was attached first, or the
// lowest-positioned survivor after a primary is detached, so it is not reading-order
// part one and cannot be inferred from Position. A caller that needs to know which
// part the primary-file reads (LoadPeaks, LoudnessByItem) answered for has to read
// Role.
func (s *Store) ItemFiles(ctx context.Context, pid model.PID) ([]model.ItemFileRef, error) {
	const op = "store.ItemFiles"
	itemID, _, err := s.itemIDKindByPID(ctx, pid, op)
	if err != nil {
		return nil, err
	}
	parts, err := s.bookParts(ctx, itemID)
	if err != nil {
		return nil, err
	}
	out := make([]model.ItemFileRef, len(parts))
	for i, p := range parts {
		ref := p.facts
		ref.FilePID, ref.Path, ref.DisplayPath, ref.Position, ref.Role = p.FilePID, p.path, p.DisplayPath, p.Position, p.role
		ref.LibraryPID, ref.Virtual, ref.Assigned = p.libraryPID, p.virtual, p.Assigned
		out[i] = ref
	}
	rows, err := s.rdb().QueryContext(ctx, `SELECT f.pid, f.path, f.display_path, itf.position, l.pid, itf.start_frames IS NOT NULL,
			`+assignedCol+`, `+fileFactCols+`
		FROM item_file itf JOIN file f ON f.id = itf.file_id JOIN library l ON l.id = f.library_id
		WHERE itf.item_id = ? AND itf.role = 'alternate' ORDER BY itf.position, f.id`, itemID)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	for rows.Next() {
		ref := model.ItemFileRef{Role: alternateRole}
		if err := rows.Scan(append([]any{&ref.FilePID, &ref.Path, &ref.DisplayPath, &ref.Position, &ref.LibraryPID,
			&ref.Virtual, &ref.Assigned}, fileFactDests(&ref)...)...); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// itemIDKindByPID resolves an item pid to its internal id and kind.
func (s *Store) itemIDKindByPID(ctx context.Context, pid model.PID, op string) (int64, string, error) {
	var id int64
	var kind string
	err := s.rdb().QueryRowContext(ctx, "SELECT id, kind FROM playable_item WHERE pid = ?", string(pid)).Scan(&id, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", waxerr.New(waxerr.CodeNotFound, op, "no such item: "+string(pid))
	}
	if err != nil {
		return 0, "", waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return id, kind, nil
}

// BookByKey returns the book a library holds under an identity key, its primary file in
// the library, with its parts in reading order (no alternates), or nil when it holds none.
func (s *Store) BookByKey(ctx context.Context, libraryID int64, key string) (*model.ItemView, []model.ItemFileRef, error) {
	const op = "store.BookByKey"
	var pid string
	err := s.rdb().QueryRowContext(ctx, `SELECT pi.pid FROM playable_item pi
		JOIN item_file itf ON itf.item_id = pi.id AND itf.role = 'primary'
		JOIN file f ON f.id = itf.file_id
		WHERE pi.kind = 'book' AND pi.identity_key = ? AND f.library_id = ? LIMIT 1`, key, libraryID).Scan(&pid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	view, err := s.ItemByPID(ctx, model.PID(pid))
	if err != nil {
		return nil, nil, err
	}
	files, err := s.ItemFiles(ctx, model.PID(pid))
	if err != nil {
		return nil, nil, err
	}
	return view, slices.DeleteFunc(files, func(f model.ItemFileRef) bool { return f.Role == alternateRole }), nil
}
