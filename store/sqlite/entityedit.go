package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file implements entity-level curation: editing a field on a shared entity (an
// artist, release group, or album) rather than on one item. It mirrors the item field
// edit (editfield.go) but writes the entity's own column and records provenance in the
// entity_curation table (the entity-scoped analogue of field_provenance). A lock there
// is what protects the value from an enrichment overwrite; enrich.go consults it before
// the one unconditional entity write (release_group.type). A merge re-points the rows
// (merge.go).

// entityTableFor maps a curatable entity type to its table name. Only the three
// identifier/sort-bearing entities are editable; genre and series are not, even though
// both merge.
func entityTableFor(et model.MergeEntity) (string, bool) {
	switch et {
	case model.MergeArtist:
		return "artist", true
	case model.MergeReleaseGroup:
		return "release_group", true
	case model.MergeAlbum:
		return "album", true
	default:
		return "", false
	}
}

// entityColumnForField maps an entity edit field to the column it writes. "sort" is
// the one indirection (it drives the generated sort_key); every other field names its
// column directly. The field set is validated against a fixed whitelist first, so the
// column name is never attacker-controlled.
func entityColumnForField(field string) string {
	if field == "sort" {
		return "sort_key"
	}
	return field
}

// EditEntityFields applies curation edits to one shared entity (an artist, release
// group, or album) in a single transaction. It writes the entity's own column
// (a sort-name override drives the generated sort_key; identifiers write their own
// columns) and records an entity_curation row per field with the caller's attribution.
// The lock follows the caller's instruction: LockOn protects the value from an
// enrichment overwrite, LockOff releases it, and LockUnchanged leaves whatever was
// there. One item change delta is emitted for every item the entity backs, plus an
// entity delta, so a delta consumer re-resolves the affected rows.
//
// A field that does not apply to the entity type is CodeInvalid; a genre (or any other
// non-curatable entity type) is CodeUnsupported. A locked field is refused with
// CodeLocked unless force passes the lock. On-disk tag write-back of these values fans out
// across the entity's member files and is sequenced separately; this edit is
// DB-only.
//
// Clearing an album's or a release group's mbid also re-keys the entity chain to the
// heuristic form a scan of its members computes. That is what makes the clear a real
// undo: members resolve on the match key, not on the column, so leaving the key would
// keep every member pinned to the identity just disowned. Setting an mbid moves the
// column alone, since re-keying onto mbid: would fork any member whose own file does not
// carry the id on its next scan; a member whose file names the id joins the row through
// its column, which is what lets the facade write the id to the member files. Enrichment
// fills the column the same way.
//
// An mbid edit that moves the id, a set to another one or a clear that takes one back,
// drops the art enrichment fetched for the entity in every role no lock holds, and its art
// backfill marker, so the next pass asks again under the new id rather than keeping
// pictures of what the entity no longer claims to be. A release group's or an artist's
// identity marker goes too, so the group's type and genres, or the artist's names and
// relations, are decided again under the id it holds; enrichment's alternate names and the
// relations naming the artist go with its id, while a spelling a merge or rename kept
// stays. A clear the lock holds empty is still asked by name, and that match lands nothing
// (ApplyArtistEnrichment), nor does the artist-art walk ask by its name
// (artistArtNeededPredicate). A value edited to what the entity
// already holds changes nothing beyond its curation row and the entity's delta, nor its row
// where the files state the field too (editStatedTx), which is
// what lets a caller pay an owed value by making the same edit again with write-back. An
// album's or a release group's id kept by such an edit keeps where it reached: taken over
// from enrichment by another hand, it is owed on the member files enrichment's tag write
// never reached, and kept as enrichment's, the files it reached are stamped as reached.
//
// The undo is only as durable as the tags on disk, but for an album's under a lock, which holds
// its songs whatever they carry (lockedReleaseIDs). The members still carry the release id,
// so the next scan that re-resolves them, meaning a retag, move, or content change rather
// than every scan, computes the mbid key again and forks a fresh identified chain while the
// re-keyed row drains. Stripping those tags is the durable fix and this edit is DB-only:
// the strip belongs to the facade, which fans it across the member files when EditEntity is
// asked for write-back. The clear records the ids it took back on the owed row of each
// member file that can name them (idsNamedTx), so a write-back that comes later still knows
// what to strip, and a file naming none owes nothing.
//
// A release-group clear also settles each dependent album onto the chain its own members
// compute, which sends a differently-titled edition to a group of its own. The report
// names those albums, since their members are no longer under the edited group and a
// caller fanning over its members would miss them.
//
// When that re-key lands on a key a heuristic twin already owns, the entity merges into
// the twin and this edit's own entity ceases to exist. A clear that merges therefore has
// to be the whole edit: any other field in the same call was written to the row the merge
// deletes, and a merge carries curation rows but no column values, so the combination is
// refused with CodeConflict naming the survivor rather than reported as a success that
// wrote half of what it was asked for.
func (s *Store) EditEntityFields(ctx context.Context, entityType model.MergeEntity, entityPID model.PID, edits map[string]string, attr model.Attribution, lock model.LockWrite, force model.Force) (*model.EntityEditReport, error) {
	const op = "store.EditEntityFields"
	table, ok := entityTableFor(entityType)
	if !ok {
		return nil, waxerr.New(waxerr.CodeUnsupported, op, "entity editing is not supported for a "+string(entityType)+" entity")
	}
	if len(edits) == 0 {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "no fields to edit")
	}
	attr, err := checkFieldAttribution(attr, op)
	if err != nil {
		return nil, err
	}
	if err := checkLockWrite(lock, op); err != nil {
		return nil, err
	}
	if err := checkForce(force, op); err != nil {
		return nil, err
	}
	// Validate every field name and value up front so a bad edit is rejected before any
	// write. Iterate in a stable order so the edit is deterministic.
	fields := make([]string, 0, len(edits))
	for f := range edits {
		if err := checkEntityField(entityType, f, op); err != nil {
			return nil, err
		}
		fields = append(fields, f)
	}
	sort.Strings(fields)
	norm := make(map[string]string, len(edits))
	sent := map[string]sentValue{}
	for _, f := range fields {
		v := strings.TrimSpace(edits[f])
		was := v
		switch f {
		case "mbid":
			if err := validateMBIDField(v, op); err != nil {
				return nil, err
			}
			// Folded here, like barcode below, so the column, the duplicate probe two
			// screens down, and any key later derived from it all read the same spelling.
			v = normMBID(v)
		case "type":
			if v != "" && !model.ValidReleaseGroupType(v) {
				return nil, waxerr.New(waxerr.CodeInvalid, op, "invalid release-group type: "+v)
			}
		case "barcode":
			// Normalized before the norm map is built, like the item-edit identifier
			// fields, so the stored column, the curation row, and the fanned tag all
			// carry the canonical digits.
			nv, ok := model.NormalizeBarcode(v)
			if sent[f] = (sentValue{value: was}); !ok {
				sent[f] = sentValue{was, waxerr.New(waxerr.CodeInvalid, op, "invalid barcode value: "+v)}
			}
			v = nv
		case "country":
			// Stricter than the column, which holds whatever a tag said, so the message names
			// the accepted shape. A code no release carries decides nothing (see countryAffirmed).
			nv, ok := model.NormalizeCountry(v)
			if sent[f] = (sentValue{value: was}); !ok {
				sent[f] = sentValue{was, waxerr.New(waxerr.CodeInvalid, op, "invalid country value: "+v+wantCountry)}
			}
			v = nv
		case "label", "catalog_number", "media":
			v = model.JoinEditionValues([]string{v})
		case originalDateField:
			if v != "" && !model.ValidPartialDate(v) {
				return nil, waxerr.New(waxerr.CodeInvalid, op,
					"invalid original_date value: "+v+wantDate)
			}
		}
		norm[f] = v
	}

	rep := &model.EntityEditReport{}
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		entityID, err := entityIDByPID(ctx, tx, table, entityPID, op)
		if err != nil {
			return err
		}
		head, err := changeHeadTx(ctx, tx)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// A value the files state in a form of their own is the one the album has, sent back.
		if len(sent) > 0 {
			held, err := entityPriorValuesTx(ctx, tx, entityType, table, entityID, slices.Sorted(maps.Keys(sent)))
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			for _, f := range fields {
				if s, ok := sent[f]; ok && s.value == held[f] {
					norm[f] = s.value
				} else if s.invalid != nil {
					return s.invalid
				}
			}
		}
		for _, f := range fields {
			standing, err := entityFieldLockTx(ctx, tx, string(entityType), entityID, f)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := standing.refusal(force, op, "entity field "+f); err != nil {
				return err
			}
		}
		// A guess sent back with the rest of a form says nothing of it.
		if v := norm["mbid"]; v != "" && entityType == model.MergeAlbum && len(fields) > 1 && lock.Change == model.LockUnchanged {
			if err := tx.QueryRowContext(ctx, "SELECT COALESCE(al.mbid, '') = ?2 COLLATE NOCASE AND "+idGuessed("al.id")+" FROM album al WHERE al.id = ?1",
				entityID, v).Scan(&rep.IDKept); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if rep.IDKept {
				delete(norm, "mbid")
				fields = slices.DeleteFunc(fields, func(f string) bool { return f == "mbid" })
			}
		}
		rep.Values = maps.Clone(norm)
		// Reject an MBID already held by another entity of this type. Enrichment treats an
		// entity MBID as unique (relation resolution reads a single artist by mbid;
		// setReleaseGroupMBIDTx refuses to set a duplicate), so a user edit must not
		// deliberately create the collision that would make those lookups ambiguous.
		if v := norm["mbid"]; v != "" {
			if other, err := idHolderTx(ctx, tx, entityType, v, entityID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			} else if other != 0 {
				return waxerr.New(waxerr.CodeConflict, op,
					"mbid "+v+" is already used by another "+string(entityType)+"; merge them instead")
			}
		}

		// Owed on the members before the edit: a clear that merges the entity away hands
		// the survivor members whose files never carried what the clear removed. Those
		// members are also the whole of what a write-back writes, for the same reason, and
		// are read only when the edit has something a file carries. Every album or group
		// clear reads them, since the files may still owe the strip of an earlier one.
		v, edited := norm["mbid"]
		cleared := edited && v == ""
		strips := cleared && (entityType == model.MergeAlbum || entityType == model.MergeReleaseGroup)
		var held heldIDs
		if strips {
			if held, err = heldIDsTx(ctx, tx, table, entityID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			rep.ClearedIDs = held.ids()
		}
		// An artist's id goes beside each of the two credits, a guest's place in them included.
		artistID := entityType == model.MergeArtist && edited
		if strips || slices.ContainsFunc(fields, func(f string) bool {
			return model.EntityFieldWritable(entityType, f) && !(artistID && f == "mbid")
		}) {
			if rep.MemberPIDs, err = entityMemberPIDsTx(ctx, tx, entityType, entityID, op); err != nil {
				return err
			}
		}
		prior, err := entityPriorValuesTx(ctx, tx, entityType, table, entityID, fields)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if artistID {
			if rep.CreditedPIDs, err = artistIDPIDsTx(ctx, tx, entityID, normMBID(prior["mbid"])); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// moved reports a field the edit changes, its value now against the one before. An
		// album's or a group's clear changes the id when it takes one back, which the key can
		// hold with the column empty.
		now := maps.Clone(norm)
		moved := func(f string) bool {
			switch {
			case f == "mbid" && strips:
				return len(rep.ClearedIDs) > 0
			case f == "mbid":
				return !strings.EqualFold(prior[f], now[f])
			}
			return prior[f] != now[f]
		}
		var owed, stated []string
		for _, f := range fields {
			if fromFiles(entityType, f) {
				stated = append(stated, f)
				continue
			}
			if model.EntityFieldWritable(entityType, f) && moved(f) && !(f == "mbid" && (strips || artistID)) {
				owed = append(owed, string(entityType)+"."+f)
			}
		}
		if err := noteOwedMembersTx(ctx, tx, entityType, entityID, owed, attr); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// An edit keeping the id keeps where it reached (keepIDReachTx).
		var reached []int64
		if edited && v != "" && !moved("mbid") && (entityType == model.MergeAlbum || entityType == model.MergeReleaseGroup) {
			if reached, err = keepIDReachTx(ctx, tx, entityType, table, entityID, v, attr); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// A file owes the strip of the ids it can name, read before the clear's own
		// curation row replaces the one that says where the column's id came from.
		if strips && moved("mbid") {
			files, err := owableMemberFilesTx(ctx, tx, entityType, entityID)
			var named map[int64][]string
			if err == nil {
				named, err = idsNamedTx(ctx, tx, entityType, held, files)
			}
			if err == nil {
				err = noteNamedStripsTx(ctx, tx, files, named, string(entityType)+".mbid", false, attr)
			}
			if err == nil {
				err = foldByNameTx(ctx, tx, entityType, entityID)
			}
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}

		at := nowNS()
		for _, f := range fields {
			if fromFiles(entityType, f) {
				continue
			}
			if err := applyEntityFieldTx(ctx, tx, entityType, table, entityID, f, norm[f]); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := upsertEntityCurationTx(ctx, tx, string(entityType), entityID, f, attr, norm[f], lock, at, false); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if edited {
			if err := settleValuesOfTx(ctx, tx, entityType, entityID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if edited && entityType == model.MergeAlbum {
			// A value cleared beside the id is not what the pass wrote in the files by it.
			if moved("mbid") {
				err = oweAlbumStripsTx(ctx, tx, entityID, v, attr)
			} else {
				err = confirmFactsTx(ctx, tx, entityID)
			}
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// After the id, which says whose files have a say in them.
		if len(stated) > 0 {
			if err := editStatedTx(ctx, tx, entityType, table, entityID, stated, now, attr, lock, at); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		var newEvidence bool
		for _, f := range fields {
			if lock.Change == model.LockOff && now[f] == "" {
				if err := emptyUnlockedTx(ctx, tx, table, entityID, f); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
			newEvidence = newEvidence || entityType == model.MergeAlbum && now[f] != "" && slices.Contains(albumMatchEvidence, f) && moved(f)
		}
		if err := stampIDTx(ctx, tx, entityType, reached, at); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// Re-queues an album a past pass failed to match, as a value its files bring does; a
		// matched marker is left alone. The art rung's marker goes with it, matched or
		// not, since that walk keys on the identifier just edited, and so does a fields
		// lookup nobody answered. See deriveAlbumsTx.
		if newEvidence {
			if err := clearUnmatchedAlbumMarkerTx(ctx, tx, entityID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := albumEvidenceLandedTx(ctx, tx, entityID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// Every mbid edit that moves the id, not just a clear, takes back an art backfill's
		// marker and the art enrichment fetched. Those queues walk by name, but the id rides
		// the request when there is one, so a corrected or newly-supplied id is an answer no
		// provider has been asked with and a marker naming the old state would suppress it for
		// good. The art was fetched for the entity this one no longer claims to be, and leaving
		// it would close the vacancies the marker delete just opened. Only enrichment's own
		// rows go (clearEnrichmentArtTx), so a hand-set picture and the member tracks'
		// embedded covers are untouched. A release group's or an artist's identity marker goes
		// too, matched or not, so the next pass decides the entity under the id it holds now:
		// the group's type and genres, the artist's names and relations (artistIDMovedTx). An
		// album's release match walks only albums with no id, so a clear alone drops its
		// marker, below.
		// Before the re-key, so the in-place and guard-skip paths are covered too; a merge
		// deletes it again for nothing.
		if edited && moved("mbid") {
			if err := entityIDMovedTx(ctx, tx, entityType, entityID, v, attr); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// An artist's id is owed to their files from the edit on, one the catalog held already
		// included.
		if artistID {
			gone := ""
			if moved("mbid") {
				gone = normMBID(prior["mbid"])
			}
			if err := oweArtistIDTx(ctx, tx, entityID, gone, attr); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// Clearing the id is how a wrong match is undone, which the weak edition tier's own
		// marker exists to make possible. An album's identity marker goes then, matched or
		// not, because the queue skips a marked entity and leaving it would mean the undo
		// silently prevented the album from ever being re-decided. And an album's or a
		// release group's match key goes back to its heuristic form, so the members follow
		// the row rather than staying pinned to the id.
		var survivor model.PID
		var songs []int64 // those the id held
		if cleared && moved("mbid") {
			if of := map[model.MergeEntity]string{model.MergeAlbum: "t.album_id", model.MergeReleaseGroup: "al.release_group_id"}[entityType]; of != "" {
				var err error
				if songs, err = queryInt64sTx(ctx, tx, "SELECT t.item_id FROM track t JOIN album al ON al.id = t.album_id WHERE "+of+" = ? ORDER BY t.item_id", entityID); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
			switch entityType {
			case model.MergeAlbum:
				if err := clearAlbumMarkerTx(ctx, tx, entityID); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				var err error
				affected := newAffectedRollups()
				if survivor, err = rekeyAlbumHeuristicTx(ctx, tx, s.log, entityID, affected); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				// The key it took may be that of songs merged into it, where none of its own
				// is left to state the title it has.
				if survivor == "" {
					if err := titleFollowsRestTx(ctx, tx, s.log, entityID, affected); err != nil {
						return waxerr.Wrap(waxerr.CodeIO, op, err)
					}
				}
				if err := maintainRollupsTx(ctx, tx, affected, nowNS()); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			case model.MergeReleaseGroup:
				var (
					moved []model.PID
					err   error
				)
				if survivor, moved, err = rekeyReleaseGroupHeuristicTx(ctx, tx, s.log, entityID); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				rep.MovedAlbums = moved
			}
			albums, err := settleClearedTx(ctx, tx, entityType, songs)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			// Keyed by its names again, an album is judged with the others of its title and folder, and
			// can be one with them.
			judged := newAffectedRollups()
			for _, id := range albums {
				judged.albums[id] = true
			}
			if err := settleFiledTx(ctx, tx, s.log, judged, nowNS()); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if survivor == "" {
				merges, err := entityMergesSinceTx(ctx, tx, head)
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				if i := slices.IndexFunc(merges, func(m model.EntityMerge) bool { return m.Loser == entityPID }); i >= 0 {
					survivor = merges[i].Survivor
				}
			}
		}
		// The sibling fields of a merging clear were written to a row that no longer
		// exists, so refuse the call rather than commit a partial edit. Returning here
		// rolls the merge back with everything else, which is why the check can run after
		// it: the whole edit is one transaction. The message names the survivor because
		// that is the entity the other fields have to be re-applied to.
		if survivor != "" && len(fields) > 1 {
			return waxerr.New(waxerr.CodeConflict, op,
				"clearing this mbid merges the "+string(entityType)+" into "+string(survivor)+
					", which the other edited fields would not survive: clear the mbid on its own, then edit "+
					string(survivor))
		}
		// The re-key merges at the group rung and the album rung alike, and each merge
		// logged its loser's delete naming where it went, so the report reads them back.
		if cleared {
			if rep.Merges, err = entityMergesSinceTx(ctx, tx, head); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// A merge already wrote the per-item updates, the survivor's update, and this
		// entity's delete, and the row this edit named is gone. The caller is told which
		// row absorbed it, since the pid it asked about no longer names anything.
		if survivor != "" {
			rep.MergedInto = survivor
			return nil
		}

		// Fan a delta out to every item the entity backs, so a delta consumer re-resolves
		// the changed identifier/sort, then an entity delta. Read here rather than before
		// the clear: a merge already repointed these items and wrote their deltas, so the
		// only path that reaches this read is the one where the row is still standing. An
		// edit that moved no value changed no member, and its curation row is the entity's.
		if !slices.ContainsFunc(fields, moved) {
			return appendChange(ctx, tx, table, entityPID, model.OpUpdate)
		}
		members, err := affectedItemPIDs(ctx, tx, entityType, entityID)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		for _, pid := range members {
			if err := appendChange(ctx, tx, "item", pid, model.OpUpdate); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		return appendChange(ctx, tx, table, entityPID, model.OpUpdate)
	})
	if err != nil {
		return nil, err
	}
	return rep, nil
}

// editStatedTx makes the edits of an entity's fields that its files state too (fromFiles), given
// in now, and leaves in now what each came to.
//
// Without a lock, a value that is the one the entity has is no edit of it: it goes on being its
// files' or the pass's, or an earlier edit's, and one that is what the files state is left to
// them. One cleared is what they state again. The tracks that said in rows of their own what the album
// did, or all of them the same, go along with it (takeOwnAlongTx). The files then owe what was given (settleOwedValuesTx),
// a copy, whose tags the catalog does not keep, any value that moved.
func editStatedTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, table string, id int64, fields []string, now map[string]string, attr model.Attribution, lock model.LockWrite, at int64) error {
	read := statedAlbums
	if et == model.MergeReleaseGroup {
		read = statedGroups
	}
	entities, err := read(ctx, tx, []int64{id})
	if err != nil || len(entities) == 0 {
		return err
	}
	var given, moved []string
	for _, f := range entities[0].fields {
		if !slices.Contains(fields, f.name) {
			continue
		}
		value, keep := now[f.name], true
		asked := value
		locks := lock.Change == model.LockOn || lock.Change == model.LockUnchanged && f.row.locked
		switch {
		case locks:
		case value == "":
			if value = f.said; f.aside && f.row.has {
				value = f.raw // the column holds what is cleared
			}
			keep = value == ""
		case value == f.held && !f.row.locked:
			continue
		case value == f.said:
			keep = false
		}
		// A clear gives the songs nothing in place of what they say (LetSongsGo).
		if (asked != "" || locks) && value != f.held && slices.Contains(writtenValueFields, f.name) {
			said := []string{f.held}
			// Under a lock the album can hold another than the one its songs were all given.
			if f.songs != nil && *f.songs != f.held {
				said = append(said, *f.songs)
			}
			for _, was := range said {
				took, err := takeOwnAlongTx(ctx, tx, id, f.name, was, value)
				if err != nil {
					return err
				}
				keep = keep || took // their files owe it
			}
		}
		if value != f.held {
			if err := applyEntityFieldTx(ctx, tx, et, table, id, f.name, value); err != nil {
				return err
			}
			moved = append(moved, string(et)+"."+f.name)
		}
		if now[f.name] = value; !keep {
			if _, err := tx.ExecContext(ctx, "DELETE FROM entity_curation WHERE entity_type = ? AND entity_id = ? AND field = ?", string(et), id, f.name); err != nil {
				return err
			}
			continue
		}
		if err := upsertEntityCurationTx(ctx, tx, string(et), id, f.name, attr, value, lock, at, false); err != nil {
			return err
		}
		if model.EntityFieldWritable(et, f.name) {
			given = append(given, string(et)+"."+f.name)
		}
	}
	files, err := owableValueFilesTx(ctx, tx, et, id)
	if err != nil {
		return err
	}
	// Owed anew, the rows name this edit's setter.
	if err := deleteOwedTx(ctx, tx, "strip = '' AND file_id IN (SELECT file_id FROM item_file WHERE role = 'primary' AND file_id IN "+inArray+")", idArray(files), given); err != nil {
		return err
	}
	copies, err := queryInt64sTx(ctx, tx, "SELECT DISTINCT file_id FROM item_file WHERE role = 'alternate' AND file_id IN "+inArray, idArray(files))
	if err != nil {
		return err
	}
	for _, key := range slices.DeleteFunc(given, func(k string) bool { return !slices.Contains(moved, k) }) {
		if err := noteOwedCopiesTx(ctx, tx, et, copies, strings.TrimPrefix(key, string(et)+"."), attr); err != nil {
			return err
		}
	}
	return settleOwedValuesTx(ctx, tx, et, []int64{id})
}

// entityIDMovedTx takes back what an entity holds on the strength of an id it is losing for now,
// another one or none (EditEntityFields says why).
func entityIDMovedTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64, now string, attr model.Attribution) error {
	switch et {
	case model.MergeArtist:
		return artistIDMovedTx(ctx, tx, id)
	case model.MergeReleaseGroup:
		if err := clearEntityMarkerTx(ctx, tx, model.EnrichReleaseGroupType, id); err != nil {
			return err
		}
		if err := dropFoundTx(ctx, tx, et, id, now, attr); err != nil {
			return err
		}
		if err := deleteArtBackfillMarkerTx(ctx, tx, model.ArtReleaseGroup, id); err != nil {
			return err
		}
		return clearEnrichmentArtTx(ctx, tx, model.ArtReleaseGroup, id)
	case model.MergeAlbum:
		if err := dropFoundTx(ctx, tx, et, id, now, attr); err != nil {
			return err
		}
		if err := albumEvidenceLandedTx(ctx, tx, id); err != nil {
			return err
		}
		return clearEnrichmentArtTx(ctx, tx, model.ArtAlbum, id)
	}
	return nil
}

// mbidKeyPrefix marks an entity key anchored on a MusicBrainz id rather than derived from
// tags and folder. See identity.AlbumKey.
const mbidKeyPrefix = "mbid:"

// heldIDs are the MusicBrainz ids an album or a release group holds: the one its key is
// anchored on, which came from member tags, and its column's. A set by hand moves the
// column alone, and the member files go on naming the key's id.
type heldIDs struct{ key, col string }

// heldIDsTx reads the ids the album or release group id names holds.
func heldIDsTx(ctx context.Context, tx *sql.Tx, table string, id int64) (heldIDs, error) {
	var col sql.NullString
	var key string
	if err := tx.QueryRowContext(ctx, "SELECT mbid, match_key FROM "+table+" WHERE id = ?", id).Scan(&col, &key); err != nil {
		return heldIDs{}, err
	}
	held := heldIDs{col: normMBID(col.String)}
	if k, ok := strings.CutPrefix(key, mbidKeyPrefix); ok {
		held.key = normMBID(k)
	}
	return held, nil
}

// ids lists what an mbid clear takes back: the column's id, and the key's where that is
// another.
func (h heldIDs) ids() []string {
	var out []string
	if h.col != "" {
		out = append(out, h.col)
	}
	if h.key != "" && h.key != h.col {
		out = append(out, h.key)
	}
	return out
}

// rekeyAlbumHeuristicTx rewrites an album whose key is a release id onto the heuristic key
// a scan of its members computes. It returns the surviving album's pid when the re-key
// merged this album away, and an empty pid when the row is still there.
//
// Every guard failure leaves the key standing and returns nil, since the column is cleared
// either way and a wrong key is worse than an outdated one. A childless album has nothing
// to derive from and is GC fodder; a chain whose only grouping evidence was the id itself
// derives no key at all.
//
// The folder in the derived key is the representative member's, so an album whose members
// span folders lands on that one folder's key. The others stay with it by a fold once the id
// is off their files too (writtenReleaseIDsTx).
func rekeyAlbumHeuristicTx(ctx context.Context, tx *sql.Tx, log logger, albumID int64, affected *affectedRollups) (model.PID, error) {
	var curKey string
	if err := tx.QueryRowContext(ctx, "SELECT match_key FROM album WHERE id=?", albumID).Scan(&curKey); err != nil {
		return "", err
	}
	if !strings.HasPrefix(curKey, mbidKeyPrefix) {
		return "", nil
	}
	tr, place, itemID, err := representativeMemberTx(ctx, tx, representativeQ("t.album_id = ?1", "release_mbid"),
		albumID, strings.TrimPrefix(curKey, mbidKeyPrefix))
	if err != nil || tr == nil {
		return "", err
	}
	// Only the release id goes. The group's is carried, so an album under an mbid-keyed
	// release group re-keys to al:mbid:<group>… exactly as a scan of these files would.
	tr.MBReleaseID = ""
	keys, err := albumChainKeys(ctx, tx, *tr, place)
	if err != nil {
		return "", err
	}
	newKey := keys.album
	if newKey == "" || newKey == curKey || albumKeyFolder(newKey) == "" {
		return "", nil
	}
	return fileAlbumTx(ctx, tx, log, albumID, keys, tr.Album, itemID, affected)
}

// fileAlbumTx moves an album onto keys, those its song itemID makes with the album title title. A
// release holds songs of any names together, and its group may be the one another of them made. The
// key names the group of the song it is made from, so the album goes there. It returns the pid of the
// album that answers to the key already, which takes this one in.
func fileAlbumTx(ctx context.Context, tx *sql.Tx, log logger, albumID int64, keys chainKeys, title string, itemID int64, affected *affectedRollups) (model.PID, error) {
	var curKey, pid string
	var groupKey sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT al.match_key, al.pid, rg.match_key FROM album al
		LEFT JOIN release_group rg ON rg.id = al.release_group_id WHERE al.id=?`, albumID).Scan(&curKey, &pid, &groupKey); err != nil {
		return "", err
	}
	stays := !groupKey.Valid || keys.group == ""
	if !stays {
		var err error
		if _, stays, err = oneKeyTx(ctx, tx, []string{groupKey.String, keys.group}); err != nil {
			return "", err
		}
	}
	if stays {
		if keys.album == curKey {
			return "", nil
		}
		return rewriteOrMergeEntityKeyTx(ctx, tx, model.MergeAlbum, albumID, model.PID(pid), keys.album)
	}
	d := dependentAlbum{id: albumID, pid: pid, rgKey: keys.group, rgTitle: title, newKey: keys.album}
	var err error
	if d.albumArtistID, err = trackAnchorArtistTx(ctx, tx, itemID); err != nil {
		return "", err
	}
	// Asked ahead of the move, as rewriteOrMergeEntityKeyTx reports it.
	survivor, err := keyHolderTx(ctx, tx, model.MergeAlbum, keys.album, albumID)
	if err != nil {
		return "", err
	}
	if _, err := settleDependentAlbumTx(ctx, tx, log, d, groupKey.String, affected); err != nil {
		return "", err
	}
	return survivor, nil
}

// rekeyReleaseGroupHeuristicTx rewrites a release group whose key is a MusicBrainz id onto
// the heuristic key a scan of its members computes, and settles every dependent album onto
// the chain its own members compute. Both halves are needed: a heuristic album key embeds
// its group's key, so moving the group alone would leave every album of the group on a key
// no scan ever computes. A dependent whose members name a different group than the
// representative's is re-parented onto that one, since the album title is part of a
// heuristic group key and two titles cannot share it. It returns the surviving group's pid
// when the re-key merged this group away, and an empty pid when the row is still there,
// along with the pids of the albums it moved to a group of their own. Those albums'
// members are no longer under this group, so a caller fanning over its members has to be
// told where they went; one that merged into an album standing there is not among them,
// since its delete in the change log names that album.
func rekeyReleaseGroupHeuristicTx(ctx context.Context, tx *sql.Tx, log logger, rgID int64) (model.PID, []model.PID, error) {
	var curKey, pid string
	if err := tx.QueryRowContext(ctx,
		"SELECT match_key, pid FROM release_group WHERE id=?", rgID).Scan(&curKey, &pid); err != nil {
		return "", nil, err
	}
	if !strings.HasPrefix(curKey, mbidKeyPrefix) {
		return "", nil, nil
	}
	tr, place, _, err := representativeMemberTx(ctx, tx, representativeQ("al.release_group_id = ?1", "release_group_mbid"),
		rgID, strings.TrimPrefix(curKey, mbidKeyPrefix))
	if err != nil || tr == nil {
		return "", nil, err
	}
	tr.MBReleaseGroupID = ""
	keys, err := albumChainKeys(ctx, tx, *tr, place)
	if err != nil {
		return "", nil, err
	}
	newKey := keys.group
	if newKey == "" || newKey == curKey {
		return "", nil, nil
	}
	// Collected before the group moves: a merge repoints the albums onto the incumbent,
	// after which they are no longer this group's to find.
	deps, err := dependentAlbumsTx(ctx, tx, rgID, curKey)
	if err != nil {
		return "", nil, err
	}
	survivor, err := rewriteOrMergeEntityKeyTx(ctx, tx, model.MergeReleaseGroup, rgID, model.PID(pid), newKey)
	if err != nil {
		return "", nil, err
	}
	affected := newAffectedRollups()
	var moved []model.PID
	// A dependent album folding into an incumbent is not this group disappearing, so its
	// own merge is never the caller's answer.
	for _, d := range deps {
		away, err := settleDependentAlbumTx(ctx, tx, log, d, newKey, affected)
		if err != nil {
			return "", nil, err
		}
		if away != "" {
			moved = append(moved, away)
		}
	}
	// Non-empty only when an album changed groups, which moves a track count and a
	// release-group count; a merge maintained its own on the way past.
	if !affected.empty() {
		if err := maintainRollupsTx(ctx, tx, affected, nowNS()); err != nil {
			return "", nil, err
		}
	}
	return survivor, moved, nil
}

// settleDependentAlbumTx moves one dependent album onto the chain its own members
// compute. An album naming the same group as the representative stays under the re-keyed
// row and only its key moves; one naming a different group (a differently-titled edition
// that shared the mbid) has that group found-or-created and is re-parented, since the
// album title lives inside the group key. A key an album twin already owns merges, the
// same as at every other re-key.
//
// It returns the pid of a re-parented album that still stands, and an empty pid for one
// that stayed under the group or merged into a twin, whose merge logs where it went.
// Those members are the ones the caller's own fan-out no longer reaches.
func settleDependentAlbumTx(ctx context.Context, tx *sql.Tx, log logger, d dependentAlbum, groupKey string, affected *affectedRollups) (model.PID, error) {
	reparented := d.rgKey != groupKey
	if reparented {
		var oldParent sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			"SELECT release_group_id FROM album WHERE id=?", d.id).Scan(&oldParent); err != nil {
			return "", err
		}
		newRGID, err := resolveReleaseGroup(ctx, tx, log, d.rgKey, d.rgTitle, d.albumArtistID, "", affected)
		if err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE album SET release_group_id=? WHERE id=?", newRGID, d.id); err != nil {
			return "", err
		}
		if oldParent.Valid {
			if err := addRGChainToAffected(ctx, tx, oldParent.Int64, affected); err != nil {
				return "", err
			}
		}
		if err := addRGChainToAffected(ctx, tx, newRGID, affected); err != nil {
			return "", err
		}
		// An item read serves its release group's pid, so these members changed even
		// though no column of theirs did. The caller's own fan-out runs off the entity
		// being edited and no longer reaches them.
		items, err := affectedItemPIDs(ctx, tx, model.MergeAlbum, d.id)
		if err != nil {
			return "", err
		}
		for _, pid := range items {
			if err := appendChange(ctx, tx, "item", pid, model.OpUpdate); err != nil {
				return "", err
			}
		}
	}
	merged, err := rewriteOrMergeEntityKeyTx(ctx, tx, model.MergeAlbum, d.id, model.PID(d.pid), d.newKey)
	if err != nil || merged != "" {
		// A merge wrote its own deltas and rollups, and took the members with it.
		return "", err
	}
	// The row is still there on a new key, and possibly under a new group, which entity
	// info serves as the album's group pid, so a delta consumer has to refetch it.
	if err := appendChange(ctx, tx, "album", model.PID(d.pid), model.OpUpdate); err != nil {
		return "", err
	}
	if reparented {
		return model.PID(d.pid), nil
	}
	return "", nil
}

// representativeQ picks the member a chain re-key derives its heuristic keys from, of those
// where holds for ?1 that still have a primary file: one whose file names in column the id ?2
// that the key was anchored on, ahead of one that states its album's title, ahead of the
// oldest. A song merged in under another release or title is not what the entity is keyed by, and
// one held there comes after all others.
func representativeQ(where, column string) string {
	return `SELECT t.item_id FROM track t JOIN album al ON al.id = t.album_id
		JOIN item_file f ON f.item_id = t.item_id AND f.role = 'primary' JOIN file fl ON fl.id = f.file_id
		WHERE ` + where + ` ORDER BY t.album_held, fl.` + column + ` <> ?2, t.album <> al.title, t.item_id LIMIT 1`
}

// representativeMemberTx loads the member representativeQ picks. The folder anchoring an album
// key comes from its path, so a member without one derives a key no scan of the restored files
// would compute, and an archived member is not the whole entity's answer while its siblings are
// on disk. A nil track means no member qualified, which leaves the key standing. The item id
// comes back so a caller can read further columns off the same row rather than picking a second
// member.
func representativeMemberTx(ctx context.Context, tx *sql.Tx, q string, args ...any) (*model.Track, trackPlace, int64, error) {
	var itemID int64
	err := tx.QueryRowContext(ctx, q, args...).Scan(&itemID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, trackPlace{}, 0, nil
	}
	if err != nil {
		return nil, trackPlace{}, 0, err
	}
	tr, _, place, err := loadTrackForEditTx(ctx, tx, itemID)
	if err != nil {
		return nil, trackPlace{}, 0, err
	}
	return &tr, place, itemID, nil
}

// dependentAlbum is one album whose key embeds a release group's, with the chain a scan
// of its own members computes once the group id is gone.
type dependentAlbum struct {
	id            int64
	pid           string
	rgKey         string // the release group its own members name
	rgTitle       string // that group's display title, for a row that has to be minted
	albumArtistID int64  // the anchor entity its members already resolved to
	newKey        string
}

// dependentAlbumsTx collects the albums under a release group whose own key embeds the
// group's, each carrying the chain its own members compute with both MusicBrainz ids
// forced empty. An mbid-keyed album carries no group segment and is left alone, which is
// right: its identity is its own release id, not the group's. So is an album with no
// member to derive from, the same skip the group itself takes.
//
// Deriving per album rather than splicing the group's new key into every one of them
// matters because the album title lives inside the group segment: a differently-titled
// edition sharing the mbid group would land on the representative's title, a key nothing
// ever recomputes, and would ghost on the next tag-driven re-resolve.
func dependentAlbumsTx(ctx context.Context, tx *sql.Tx, rgID int64, oldRGKey string) ([]dependentAlbum, error) {
	type candidate struct {
		id  int64
		pid string
	}
	var candidates []candidate
	if err := func() error {
		rows, err := tx.QueryContext(ctx,
			"SELECT id, pid, match_key FROM album WHERE release_group_id=? ORDER BY id", rgID)
		if err != nil {
			return err
		}
		defer rows.Close()
		prefix := heuristicAlbumKeyPrefix + oldRGKey + "\x1f"
		for rows.Next() {
			var c candidate
			var key string
			if err := rows.Scan(&c.id, &c.pid, &key); err != nil {
				return err
			}
			if strings.HasPrefix(key, prefix) {
				candidates = append(candidates, c)
			}
		}
		return rows.Err()
	}(); err != nil {
		return nil, err
	}

	// The per-album derivation queries the same single-connection transaction, so it
	// waits until the cursor above is closed.
	var out []dependentAlbum
	for _, c := range candidates {
		tr, place, itemID, err := representativeMemberTx(ctx, tx, representativeQ("t.album_id = ?1", "release_group_mbid"),
			c.id, strings.TrimPrefix(oldRGKey, mbidKeyPrefix))
		if err != nil {
			return nil, err
		}
		if tr == nil {
			continue
		}
		tr.MBReleaseGroupID, tr.MBReleaseID = "", ""
		keys, err := albumChainKeys(ctx, tx, *tr, place)
		if err != nil {
			return nil, err
		}
		if keys.group == "" || keys.album == "" || albumKeyFolder(keys.album) == "" {
			continue
		}
		anchorID, err := trackAnchorArtistTx(ctx, tx, itemID)
		if err != nil {
			return nil, err
		}
		out = append(out, dependentAlbum{
			id: c.id, pid: c.pid, rgKey: keys.group, rgTitle: tr.Album,
			albumArtistID: anchorID, newKey: keys.album,
		})
	}
	return out, nil
}

// trackAnchorArtistTx reads the album-artist entity one member already resolved to, which
// is the primary a group minted from that member's tags should carry: the clear disowns an
// identifier, not the credit underneath it. It takes the representative item rather than
// the album, since members of an mbid-keyed album can carry different ALBUMARTIST tags and
// only the representative's is the one inside the derived key.
func trackAnchorArtistTx(ctx context.Context, tx *sql.Tx, itemID int64) (int64, error) {
	var id sql.NullInt64
	err := tx.QueryRowContext(ctx,
		"SELECT album_artist_id FROM track WHERE item_id=?", itemID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id.Int64, err
}

// rewriteOrMergeEntityKeyTx moves one entity onto a new match key. A free key is rewritten
// in place, so the row keeps its id, pid, and everything hanging off them; a taken key,
// held by another row or folded into one (keyHolderTx), merges the row into the
// incumbent through mergeEntityTx, since refusing would leave the entity on the key the
// caller is undoing and the clear half-applied. It returns the
// incumbent's pid when the row merged away, and an empty pid when it was rewritten.
//
// The table comes from the entity type rather than the caller, so a mismatched pair
// cannot compile and then rewrite the wrong one.
func rewriteOrMergeEntityKeyTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity,
	id int64, pid model.PID, newKey string) (model.PID, error) {
	table, ok := entityTableFor(et)
	if !ok {
		return "", errors.New("rewriteOrMergeEntityKeyTx: no table for a " + string(et) + " entity")
	}
	incPID, err := keyHolderTx(ctx, tx, et, newKey, id)
	if err != nil {
		return "", err
	}
	if incPID != "" {
		if _, err := mergeEntityTx(ctx, tx, et, table, incPID, pid, mergeByEntity); err != nil {
			return "", err
		}
		return incPID, nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET match_key=? WHERE id=?", newKey, id); err != nil {
		return "", err
	}
	return "", dropFoldTx(ctx, tx, et, newKey)
}

// entityPriorValuesTx reads what each edited field holds before the edit: its column, or
// for a sort override the curation row's value, "" for none.
func entityPriorValuesTx(ctx context.Context, tx *sql.Tx, entityType model.MergeEntity, table string, entityID int64, fields []string) (map[string]string, error) {
	out := make(map[string]string, len(fields))
	var cols []string
	for _, f := range fields {
		if f == "sort" {
			var v sql.NullString
			err := tx.QueryRowContext(ctx, `SELECT value FROM entity_curation
				WHERE entity_type = ? AND entity_id = ? AND field = 'sort'`, string(entityType), entityID).Scan(&v)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			out[f] = v.String
			continue
		}
		cols = append(cols, f)
	}
	if len(cols) == 0 {
		return out, nil
	}
	exprs := make([]string, len(cols))
	vals := make([]sql.NullString, len(cols))
	dests := make([]any, len(cols))
	for i, f := range cols {
		exprs[i], dests[i] = entityColumnForField(f), &vals[i]
	}
	if err := tx.QueryRowContext(ctx, "SELECT "+strings.Join(exprs, ", ")+" FROM "+table+" WHERE id = ?", entityID).
		Scan(dests...); err != nil {
		return nil, err
	}
	for i, f := range cols {
		out[f] = vals[i].String
	}
	return out, nil
}

// applyEntityFieldTx writes one entity field to its column. A sort-name override drives
// the generated, BINARY-sortable sort_key: a non-empty value seeds it, and an empty
// value (a clear) falls back to the entity's derived spelling, else its display name, so
// a cleared override leaves the key matching what db verify recomputes. Every other field
// writes its own column, with an empty value stored as NULL.
func applyEntityFieldTx(ctx context.Context, tx *sql.Tx, entityType model.MergeEntity, table string, entityID int64, field, value string) error {
	if field == "sort" {
		if value != "" {
			_, err := tx.ExecContext(ctx, "UPDATE "+table+" SET sort_key = ? WHERE id = ?", model.SortKey(value), entityID)
			return err
		}
		sp, ok := spellingFor(entityType)
		if !ok {
			return nil
		}
		// The curation row still holds the override here, so the fallback is read past it.
		var name, spelling string
		if err := tx.QueryRowContext(ctx, "SELECT e."+sp.nameCol+", "+sp.derived()+" FROM "+sp.table+" e WHERE e.id = ?",
			entityID).Scan(&name, &spelling); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE "+table+" SET "+sp.col+" = ?, sort_key = ? WHERE id = ?",
			spelling, model.SortKey(cmp.Or(spelling, name)), entityID)
		return err
	}
	col := entityColumnForField(field)
	_, err := tx.ExecContext(ctx, "UPDATE "+table+" SET "+col+" = ? WHERE id = ?", nullStr(value), entityID)
	return err
}

// refreshEntitySortKeyTx rewrites an entity's derived spelling and its sort_key from its
// current curation, members and display name, the same source sortKeyDrift checks. Any
// path that moves a sort override, a name or members without going through
// applyEntityFieldTx or the rollup upkeep has to call it, and emits the entity's delta
// itself. A non-curatable type has no override to inherit and is a no-op.
func refreshEntitySortKeyTx(ctx context.Context, tx *sql.Tx, entityType model.MergeEntity, entityID int64) error {
	sp, ok := spellingFor(entityType)
	if !ok {
		return nil
	}
	_, _, err := refreshSpellingsTx(ctx, tx, sp, []int64{entityID})
	return err
}

// upsertEntityCurationTx writes an entity field's curation row with the caller's
// attribution, the curated value, and the lock the caller asked for. It mirrors
// upsertEditProvenanceTx for the entity scope, LockUnchanged included: the stored lock
// survives a write that formed no lock intent, and a fresh row inserts unlocked. found says the
// enrichment pass filled the value; an edit's row says it did not, whoever it names.
func upsertEntityCurationTx(ctx context.Context, tx *sql.Tx, entityType string, entityID int64, field string, attr model.Attribution, value string, lock model.LockWrite, now int64, found bool) error {
	on, lockSource, lockProvider := lockColumns(lock, attr)
	_, err := tx.ExecContext(ctx, `INSERT INTO entity_curation(entity_type, entity_id, field, source, provider, value, updated_at, found, locked, lock_source, lock_provider)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(entity_type, entity_id, field) DO UPDATE SET
			source=excluded.source, provider=excluded.provider,
			value=excluded.value, updated_at=excluded.updated_at, found=excluded.found`+lockUpsert(lock),
		entityType, entityID, field, string(attr.Source), nullStr(attr.Provider), value, now, found, on, lockSource, lockProvider)
	return err
}

// foundTx records a value the enrichment pass just filled on an entity, naming provider, over
// whatever unlocked row stood there.
func foundTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64, field, value, provider string) error {
	return upsertEntityCurationTx(ctx, tx, string(et), id, field,
		model.Attribution{Source: model.SourceEnrichment, Provider: provider}, value, model.LockUnchanged.By(nil), nowNS(), true)
}

// setEntityCurationLockTx upserts the lock bit on an entity's curation field, carrying
// the attribution of the write that asked for the lock, or drops a pure-lock row when
// unlocking, keeping the table sparse. LockUnchanged writes nothing at all. It is the
// entity-scoped twin of setCurationLockTx, for the artifact fields that have no scalar
// value of their own to carry ("art").
//
// The row it writes is not inert: ArtRoles synthesizes an entity's front entry from it
// when the cover was cleared and locked, so the attribution recorded here is the only
// one that read has to report.
func setEntityCurationLockTx(ctx context.Context, tx *sql.Tx, entityType string, entityID int64, field string, attr model.Attribution, lock model.LockWrite) error {
	switch lock.Change {
	case model.LockUnchanged:
		return nil
	case model.LockOn:
		on, lockSource, lockProvider := lockColumns(lock, attr)
		_, err := tx.ExecContext(ctx, `INSERT INTO entity_curation(entity_type, entity_id, field, source, provider, updated_at, locked, lock_source, lock_provider)
			VALUES (?,?,?,?,?,?,?,?,?)
			ON CONFLICT(entity_type, entity_id, field) DO UPDATE SET
				source=excluded.source, provider=excluded.provider, updated_at=excluded.updated_at`+lockUpsert(lock),
			entityType, entityID, field, string(attr.Source), nullStr(attr.Provider), nowNS(), on, lockSource, lockProvider)
		return err
	}
	_, err := tx.ExecContext(ctx,
		"DELETE FROM entity_curation WHERE entity_type=? AND entity_id=? AND field=? AND (value IS NULL OR value='')",
		entityType, entityID, field)
	return err
}

// LockEntityFields locks fields of an artist, a release group or an album without editing them,
// as by's, in one transaction: the entity-scoped twin of LockFields, over the fields an edit
// takes (model.IsEntityEditField). A sort with no override takes the spelling the entity sorts by
// as one, which the lock holds.
func (s *Store) LockEntityFields(ctx context.Context, entityType model.MergeEntity, entityPID model.PID, by model.Attribution, fields ...string) error {
	const op = "store.LockEntityFields"
	by, err := checkLockHolder(by, op)
	if err != nil {
		return err
	}
	return s.changeEntityLocks(ctx, entityType, entityPID, fields, op, func(tx *sql.Tx, table string, entityID int64, field string, now int64) (bool, error) {
		changed, err := entityFieldKey(string(entityType), entityID, field).lockTx(ctx, tx, model.SourceTag, by, now)
		if err == nil && changed && field == "mbid" {
			if entityType == model.MergeArtist {
				return true, artistIDSettledTx(ctx, tx, entityID)
			}
			return true, settleValuesOfTx(ctx, tx, entityType, entityID)
		}
		sp, ok := spellingFor(entityType)
		if err != nil || !changed || field != "sort" || !ok {
			return changed, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE entity_curation SET source = 'tag', provider = NULL,
				value = (SELECT COALESCE(NULLIF(`+sp.col+`, ''), `+sp.nameCol+`) FROM `+table+` WHERE id = ?2)
			WHERE entity_type = ?1 AND entity_id = ?2 AND field = 'sort' AND COALESCE(value, '') = ''`, string(entityType), entityID)
		return true, err
	})
}

// UnlockEntityFields clears the locks on an entity's fields in one transaction. A row that was
// only there to carry the lock goes, and a field left empty is looked up again by the next
// pass, whose marker says the lookup was answered while the lock refused it.
func (s *Store) UnlockEntityFields(ctx context.Context, entityType model.MergeEntity, entityPID model.PID, fields ...string) error {
	const op = "store.UnlockEntityFields"
	return s.changeEntityLocks(ctx, entityType, entityPID, fields, op, func(tx *sql.Tx, table string, entityID int64, field string, now int64) (bool, error) {
		changed, err := entityFieldKey(string(entityType), entityID, field).unlockTx(ctx, tx)
		if err != nil || !changed {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM entity_curation WHERE entity_type = ? AND entity_id = ? AND field = ?
			AND locked = 0 AND source = 'tag'`, string(entityType), entityID, field); err != nil {
			return false, err
		}
		switch {
		case field == "sort":
			return true, refreshEntitySortKeyTx(ctx, tx, entityType, entityID)
		case field == "mbid" && entityType == model.MergeArtist:
			if err := artistIDSettledTx(ctx, tx, entityID); err != nil {
				return false, err
			}
		case field == "mbid" || fromFiles(entityType, field):
			if err := settleValuesOfTx(ctx, tx, entityType, entityID); err != nil {
				return false, err
			}
		}
		return true, emptyUnlockedTx(ctx, tx, table, entityID, field)
	})
}

// emptyUnlockedTx has the next enrichment pass look up a field an unlock left with no value, or a
// group's type with the one it started as.
func emptyUnlockedTx(ctx context.Context, tx *sql.Tx, table string, entityID int64, field string) error {
	markers := []string{table}
	switch {
	case field == "label":
		markers = []string{enrichEntityAlbumFields, enrichEntityAlbumFacts}
	case slices.Contains(albumValueFields, field):
		markers = []string{enrichEntityAlbumFacts}
	case field != "mbid" && field != "type" && field != originalDateField:
		return nil
	}
	var empty bool
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE("+field+", '') IN ('', CASE ?1 WHEN 'type' THEN 'album' ELSE '' END) FROM "+table+" WHERE id = ?2", field, entityID).Scan(&empty); err != nil || !empty {
		return err
	}
	for _, m := range markers {
		if err := clearEntityMarkerTx(ctx, tx, m, entityID); err != nil {
			return err
		}
	}
	return nil
}

// changeEntityLocks runs change over each of an entity's fields in one transaction and
// announces the entity once if any of them moved. A lock moves no value, so no member changed.
func (s *Store) changeEntityLocks(ctx context.Context, entityType model.MergeEntity, entityPID model.PID, fields []string, op string,
	change func(tx *sql.Tx, table string, entityID int64, field string, now int64) (bool, error)) error {
	table, ok := entityTableFor(entityType)
	if !ok {
		return waxerr.New(waxerr.CodeUnsupported, op, "entity curation is not supported for a "+string(entityType)+" entity")
	}
	for _, f := range fields {
		if err := checkEntityField(entityType, f, op); err != nil {
			return err
		}
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		entityID, err := entityIDByPID(ctx, tx, table, entityPID, op)
		if err != nil {
			return err
		}
		now, changed := nowNS(), false
		for _, f := range fields {
			c, err := change(tx, table, entityID, f, now)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			changed = changed || c
		}
		if !changed {
			return nil
		}
		return appendChange(ctx, tx, table, entityPID, model.OpUpdate)
	})
}

// checkEntityField refuses a field an entity of the type does not have.
func checkEntityField(entityType model.MergeEntity, field, op string) error {
	switch {
	case model.IsEntityEditField(entityType, field):
		return nil
	case field == "art":
		// A real curatable field whose value is bytes, set through SetEntityArt and locked
		// through SetArtLock.
		return waxerr.New(waxerr.CodeInvalid, op,
			"art is bytes, not a scalar field: set, clear, lock or unlock the "+string(entityType)+"'s artwork instead")
	}
	return waxerr.New(waxerr.CodeInvalid, op, "field "+field+" is not editable on a "+string(entityType)+" entity")
}

// entityFieldLockedTx reports whether an entity field is locked in entity_curation. A
// missing row means unlocked. It is the guard enrichment calls before overwriting a
// shared entity field. It takes a queryer so the ArtRoles read can share it with the
// in-transaction writers.
func entityFieldLockedTx(ctx context.Context, q queryer, entityType string, entityID int64, field string) (bool, error) {
	var locked int
	err := q.QueryRowContext(ctx,
		"SELECT locked FROM entity_curation WHERE entity_type=? AND entity_id=? AND field=?",
		entityType, entityID, field).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return locked == 1, nil
}

// EntityCuration returns an entity's curation rows (only the non-default fields are
// present), or CodeNotFound for an unknown entity or an entity type that is not
// curatable.
func (s *Store) EntityCuration(ctx context.Context, entityType model.MergeEntity, entityPID model.PID) ([]model.EntityCuration, error) {
	const op = "store.EntityCuration"
	table, ok := entityTableFor(entityType)
	if !ok {
		return nil, waxerr.New(waxerr.CodeUnsupported, op, "entity curation is not supported for a "+string(entityType)+" entity")
	}
	var entityID int64
	err := s.rdb().QueryRowContext(ctx, "SELECT id FROM "+table+" WHERE pid = ?", string(entityPID)).Scan(&entityID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, waxerr.New(waxerr.CodeNotFound, op, "no such "+string(entityType)+": "+string(entityPID))
	}
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	rows, err := s.rdb().QueryContext(ctx, `SELECT field, source, COALESCE(provider,''), locked,
		COALESCE(lock_source,''), COALESCE(lock_provider,''), COALESCE(value,''), updated_at
		FROM entity_curation WHERE entity_type = ? AND entity_id = ? ORDER BY field`,
		string(entityType), entityID)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.EntityCuration
	for rows.Next() {
		ec := model.EntityCuration{EntityType: entityType, EntityPID: entityPID}
		if err := rows.Scan(&ec.Field, &ec.Source, &ec.Provider, &ec.Locked, &ec.LockSource, &ec.LockProvider, &ec.Value, &ec.UpdatedAt); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, ec)
	}
	return out, rows.Err()
}
