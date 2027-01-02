package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file is the entity-rung rename: moving a whole album or release group onto a new
// identity key by editing the keying fields of every member at once.
//
// The machinery it drives already exists. renameEntitiesForEditsTx runs as an implicit
// pre-pass inside the item-edit transaction and moves a chain in place when the batch it
// is given happens to cover every member, silently falling back to split-and-ghost when
// it does not. Nothing guaranteed that coverage and nothing reported which branch ran.
// This verb closes both halves: it derives the member list from the entity itself, so
// coverage is true by construction, and it reports the branch. It deliberately does not
// reimplement the rename; it runs the same transaction body EditItemsFields runs, so the
// two cannot drift.

// renameKeyFields is the field vocabulary each rung owns, which is the keying fields of
// that rung and nothing else. An album and its release group key on the same two fields
// (the album adds only its folder), so a year is refused at both: it keys neither, and an
// edit of the members' years is all it ever was.
var renameKeyFields = map[model.MergeEntity]map[string]bool{
	model.MergeAlbum:        {"album": true, "album_artist": true},
	model.MergeReleaseGroup: {"album": true, "album_artist": true},
	// The artist rung takes one field, because the item-level field a rename writes
	// differs per reference kind: a track credits the artist through artist or
	// album_artist, a book through author. Naming those here would ask the caller which
	// references exist, which is what this verb works out for itself.
	model.MergeArtist: {"name": true},
}

// RenameEntity moves an album or release group onto the identity key its members would
// compute after the given field edits, keeping the row (and so its pid, art, curation,
// stars and enrichment marker) rather than leaving it behind as a ghost.
//
// It enumerates every member itself instead of taking a caller's list. That is the whole
// point: renameAlbumChainTx moves a chain in place only when the batch covers every
// track the album has, and an under-covered batch falls back to splitting the entity in
// two without saying so. Deriving the list from the album or the group makes that count
// unconditionally true.
//
// skipLocked is not a parameter and is forced off. collectEditEntriesTx drops a locked
// target from the entry list when it is set, which would silently break the coverage
// count and produce exactly the split this verb exists to prevent. A locked member is a
// refusal (or a force), never a skip.
//
// Three conditions that today cause a silent split are refused up front instead: a locked
// keying field on any member whose lock force does not pass, a rename to an empty name, and, at the
// release-group rung, a group whose albums do not share a title. See the checks below for
// what each one would otherwise do. A member with no file, one deleted and kept for its play
// history, is renamed with the rest (trackPlace).
//
// The anchor moves with an album_artist rename, and that is not a surprise to hide: a
// blank album_artist anchors the release group on the first credited artist, or on Various
// Artists for a compilation, which is why artist is a keying field at all. So renaming album_artist on an album whose members
// carry no album_artist of their own moves the group anchor underneath it, and the report
// says so through MovedAlbums.
func (s *Store) RenameEntity(ctx context.Context, entityType model.MergeEntity, entityPID model.PID,
	fields map[string]string, attr model.Attribution, lock model.LockWrite, force model.Force) (*model.EntityRenameReport, error) {
	const op = "store.RenameEntity"
	vocab, ok := renameKeyFields[entityType]
	if !ok {
		return nil, waxerr.New(waxerr.CodeUnsupported, op,
			"renaming is not supported for a "+string(entityType)+" entity")
	}
	table, _ := entityTableFor(entityType)
	if len(fields) == 0 {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "no fields to rename")
	}
	for f, v := range fields {
		if !vocab[f] {
			return nil, waxerr.New(waxerr.CodeInvalid, op,
				"field "+f+" does not key a "+string(entityType)+" entity; renamable fields are "+
					strings.Join(sortedKeys(vocab), ", "))
		}
		// A name-bearing key segment cannot go empty. The resulting key would be empty
		// too, which un-groups every member and ghosts the entity, and that is a clear
		// rather than a rename: `waxbin entity edit` owns clearing.
		if strings.TrimSpace(v) == "" {
			return nil, waxerr.New(waxerr.CodeInvalid, op,
				"cannot rename "+f+" to nothing: that un-groups every member rather than moving the entity")
		}
	}
	// A name of dashes, separators or question marks alone survives the check above and then has no
	// key (identity.NameKey), which is not a name this catalog can hold. The artist
	// stage skips such a target, so the row stays put while the applies below still run:
	// resolveArtist drops every name it cannot key, so the credits are deleted and not
	// rebuilt. The member-key check catches this for an artist with field references, and
	// reaches nothing for one held by credits alone.
	name := strings.TrimSpace(fields["name"])
	if entityType == model.MergeArtist {
		if identity.NameKey(name) == "" {
			return nil, waxerr.New(waxerr.CodeInvalid, op,
				"cannot rename to "+strconv.Quote(name)+
					": dashes, separators and question marks alone are nobody's name")
		}
		if err := oneArtistName(name, "credit", identity.SplitPerformerCredit, op); err != nil {
			return nil, err
		}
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

	rep := &model.EntityRenameReport{EntityPID: entityPID}
	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		entityID, err := idByPIDTx(ctx, tx, table, entityPID, op)
		if err != nil {
			return err
		}
		// Every merge below logs its loser's delete after this, which is how the report
		// learns what the rename merged, at whatever rung and on whatever path it ran.
		head, err := changeHeadTx(ctx, tx)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		var targets []editEntry
		var creditTargets []creditEntry
		var renamed *artistRename
		if entityType == model.MergeArtist {
			if renamed, err = artistRenameTx(ctx, tx, entityID, name); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			targets, creditTargets, err = renamed.targetsTx(ctx, tx, force, op)
		} else {
			var members []model.PID
			members, err = entityMemberPIDsTx(ctx, tx, entityType, entityID, op)
			if err == nil {
				targets, err = renameTargetsFor(members, fields, op)
			}
			if err == nil {
				targets, err = guestsKeepNamesTx(ctx, tx, targets, op)
			}
		}
		if err != nil {
			return err
		}
		// The songs Various Artists has by the compilation flag alone spell the name nowhere, and go
		// with the row.
		flagged := false
		if renamed != nil && len(targets) == 0 && len(creditTargets) == 0 {
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM track t WHERE t.album_artist_id = ? AND "+filedByFlag("t")+")", entityID).Scan(&flagged); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if len(targets) == 0 && len(creditTargets) == 0 && !flagged {
			return waxerr.New(waxerr.CodeInvalid, op,
				"entity has no members to carry the rename; its identity comes from its members' tags")
		}
		rep.Members = len(targets)
		members := make([]model.PID, 0, len(targets))
		for _, t := range targets {
			members = append(members, t.pid)
		}
		if entityType == model.MergeReleaseGroup {
			if err := checkRenameTitlesTx(ctx, tx, entityID, entityPID, op); err != nil {
				return err
			}
		}

		before, err := albumGroupsTx(ctx, tx, members)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		curKey, err := entityMatchKeyTx(ctx, tx, table, entityID)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}

		// The same body EditItemsFields runs, over the derived member list. No second
		// implementation of the rename, so the pre-pass cannot drift from a copy of
		// itself, and every provenance row, lock and delta an ordinary edit writes is
		// written here too.
		entries, err := collectEditEntriesTx(ctx, tx, targets, force, false, op, nil)
		if err != nil {
			return err
		}
		keys, err := checkRenameKeysUniformTx(ctx, tx, entityType, entries, op)
		if err != nil {
			return err
		}
		// Read ahead of the pre-pass, which renames the entity in place before any apply.
		valuesBefore, err := entryValuesTx(ctx, tx, entries)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		creditsBefore, err := creditStatesTx(ctx, tx, creditTargets)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		basis := mergeByEntity
		if lock.Change == model.LockOn {
			basis = mergeAsAlias
		}
		affected := newAffectedRollups()
		if err := renameEntitiesForEditsTx(ctx, tx, s.log, entries, creditTargets, renamed, basis, affected, op); err != nil {
			return err
		}
		rep.MemberEdits = make([]model.ItemFieldEdit, 0, len(entries))
		named := itemsOf(entries)
		for i, e := range entries {
			e.named = named
			carries := maps.Clone(e.norm)
			for _, f := range e.spared {
				delete(carries, f)
			}
			if len(carries) > 0 {
				rep.MemberEdits = append(rep.MemberEdits, model.ItemFieldEdit{ItemPID: e.pid, Fields: carries})
			}
			if e.fields = e.writes(); len(e.fields) == 0 {
				if err := renamed.reindexTx(ctx, tx, e.itemID, e.kind); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				continue
			}
			cleared, err := applyItemEditTx(ctx, tx, s.log, e, attr, lock, op, affected)
			if err != nil {
				return err
			}
			if err := noteOwedEntryTx(ctx, tx, e, valuesBefore[i], cleared, attr); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		// The credit half rides the same affected set, so the one maintainRollupsTx below
		// still covers both. applyItemCreditsTx deliberately does not call it itself.
		rep.CreditEdits = make([]model.ItemCreditEdit, 0, len(creditTargets))
		for i, e := range creditTargets {
			if e.settled {
				rep.CreditEdits = append(rep.CreditEdits, model.ItemCreditEdit{ItemPID: e.pid, Role: e.role, Names: e.clean})
				if err := renamed.reindexTx(ctx, tx, e.itemID, e.kind); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				continue
			}
			stored, err := applyItemCreditsTx(ctx, tx, e, creditsBefore[i], attr, lock, affected, op)
			if err != nil {
				return err
			}
			if err := noteOwedCreditTx(ctx, tx, e, creditsBefore[i], attr); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			rep.CreditEdits = append(rep.CreditEdits,
				model.ItemCreditEdit{ItemPID: e.pid, Role: e.role, Names: stored})
		}
		rep.Credits = len(rep.CreditEdits)
		// Ahead of the settle, which can have the album one with others of its new title and of another
		// artist's name.
		if err := checkRenameLandedTx(ctx, tx, entityType, entityID, table, fields, keys, op); err != nil {
			return err
		}
		if !affected.empty() {
			if err := settleFiledTx(ctx, tx, s.log, affected, nowNS()); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		return finishRenameReportTx(ctx, tx, entityType, entityID, table, curKey, head, before, members, rep, op)
	})
	if err != nil {
		return nil, err
	}
	return rep, nil
}

// oneArtistName refuses a new name for an artist that the reader of a credit, splitting it by
// split, takes for several people: each credit spelled that way would file under every one of
// them, and none under the artist.
func oneArtistName(name, credit string, split func(string) []string, op string) error {
	several := split(name)
	if len(several) <= 1 {
		return nil
	}
	quoted := make([]string, len(several))
	for i, n := range several {
		quoted[i] = strconv.Quote(n)
	}
	return waxerr.New(waxerr.CodeInvalid, op, "cannot rename an artist to "+strconv.Quote(name)+": a "+credit+
		" reading that names "+strconv.Itoa(len(several))+" artists, "+strings.Join(quoted, ", "))
}

// entityMemberPIDsTx lists every item the entity is made of, in id order. For an album
// that is its tracks; for a release group, the tracks of all its albums; for an artist,
// the ones that take its sort, which EntityMemberFiles fans an edit onto.
func entityMemberPIDsTx(ctx context.Context, tx *sql.Tx, entityType model.MergeEntity, entityID int64, op string) ([]model.PID, error) {
	q := `SELECT pi.pid FROM track t JOIN playable_item pi ON pi.id = t.item_id
		WHERE t.album_id = ? ORDER BY t.item_id`
	switch entityType {
	case model.MergeReleaseGroup:
		q = `SELECT pi.pid FROM track t
			JOIN album al ON al.id = t.album_id
			JOIN playable_item pi ON pi.id = t.item_id
			WHERE al.release_group_id = ? ORDER BY t.item_id`
	case model.MergeArtist:
		q = `SELECT pi.pid FROM ` + spelledTracks + ` JOIN playable_item pi ON pi.id = t.item_id
			WHERE e.id = ?1 ORDER BY t.item_id`
	}
	rows, err := tx.QueryContext(ctx, q, entityID)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.PID
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, model.PID(pid))
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// artistRename is an artist and the name a rename gives it, with every match key its credits
// may spell it by: its own, and those merges and locked renames folded into it. holder is
// the artist the new name files under now, which the rename merges it into, and 0 for none.
type artistRename struct {
	id, holder int64
	was, name  string
	keys       map[string]bool
}

func artistRenameTx(ctx context.Context, tx *sql.Tx, artistID int64, name string) (*artistRename, error) {
	r := &artistRename{id: artistID, name: name}
	var key string
	if err := tx.QueryRowContext(ctx, "SELECT name, match_key FROM artist WHERE id = ?", artistID).Scan(&r.was, &key); err != nil {
		return nil, err
	}
	var err error
	if r.holder, err = artistByKey(ctx, tx, identity.NameKey(name)); err != nil {
		return nil, err
	}
	spellings, err := artistSpellings(ctx, tx, []string{key})
	if err != nil {
		return nil, err
	}
	r.keys = map[string]bool{}
	for _, k := range spellings[key] {
		r.keys[k] = true
	}
	return r, nil
}

// is reports whether a name in a credit is the artist's, under any of its spellings.
func (r *artistRename) is(name string) bool { return r.keys[identity.NameKey(name)] }

// reindexTx rebuilds the search row of an item whose credits the rename left as they were:
// the row names each credited artist, which now goes by another name.
func (r *artistRename) reindexTx(ctx context.Context, tx *sql.Tx, itemID int64, kind string) error {
	if r == nil || r.was == r.name {
		return nil
	}
	return rebuildItemSearchFTSTx(ctx, tx, itemID, kind)
}

// targetsTx derives the per-item edits the rename needs, one entry per track carrying each
// field that credits the artist, plus one credit entry per contributor role with no track
// field of its own.
//
// An artist is referenced five ways and artistRenameCoveredTx checks all five before the
// pre-pass will move the row: track.artist_id, track.album_artist_id, book.author_id, the
// item_contributor rows, and release_group.primary_artist_id. The first four are covered
// by enumerating them here. The fifth needs nothing of its own: a group is anchored on
// its members' album-artist credit, and those members are in the album_artist set.
//
// Each credit's new value is its own text with the new name where the old one stands, so
// the other names and the marks between them stay as written. A credit that reads the new
// name already is settled: it stays an entry, since the pre-pass counts it and a write-back
// still puts it in the file, and nothing of it is written to the catalog.
//
// A track that states no album artist is deliberately left out of the album_artist set even
// when it points at this artist. It is filed under the first artist it credits, so editing
// artist already moves it, or by the compilation flag under Various Artists, whose row takes it
// along. Writing an album_artist that was never there would say more than the file does.
func (r *artistRename) targetsTx(ctx context.Context, tx *sql.Tx, force model.Force, op string) ([]editEntry, []creditEntry, error) {
	refs, err := contributorRefsTx(ctx, tx, r.id)
	if err != nil {
		return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	byItem := map[int64]map[string]bool{}
	var credits []creditEntry
	for _, c := range refs {
		// A track's two artist credits ride their fields. Every other role, a book's author
		// among them, is written as a list of names.
		if filingRole(model.ContributorRole(c.role)) {
			addRenameField(byItem, c.itemID, c.role)
			continue
		}
		e, err := r.creditEntryTx(ctx, tx, c, force, op)
		if err != nil {
			return nil, nil, err
		}
		credits = append(credits, e)
	}
	for _, ref := range []struct{ q, field string }{
		{"SELECT item_id FROM track WHERE artist_id=?", "artist"},
		{"SELECT t.item_id FROM track t WHERE t.album_artist_id = ? AND NOT " + statesNoAlbumArtist("t"), "album_artist"},
	} {
		ids, err := queryInt64sTx(ctx, tx, ref.q, r.id)
		if err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		for _, id := range ids {
			addRenameField(byItem, id, ref.field)
		}
	}

	out := make([]editEntry, 0, len(byItem))
	for _, itemID := range slices.Sorted(maps.Keys(byItem)) {
		pid, err := pidByIDTx(ctx, tx, "playable_item", itemID)
		if err != nil {
			return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		e := editEntry{pid: pid, fields: slices.Sorted(maps.Keys(byItem[itemID])), norm: map[string]string{}}
		for _, f := range e.fields {
			ok, err := r.fieldTx(ctx, tx, itemID, f, &e)
			if err != nil {
				return nil, nil, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if !ok {
				// The reference says this item credits the artist through this field, but the
				// field's own text does not name it. Writing it back unchanged would leave the
				// reference behind while the entity moved, so the disagreement is a refusal
				// rather than a silent no-op.
				return nil, nil, waxerr.New(waxerr.CodeConflict, op,
					"item "+string(pid)+" credits this artist through "+f+
						", but its "+f+" does not name it, so the rename cannot be written there")
			}
		}
		out = append(out, e)
	}
	return out, credits, nil
}

// fieldTx works out what a track's artist or album artist reads once renamed and adds it to
// e, the field settled where that is what it reads now. It is false for a field that does
// not name the artist.
func (r *artistRename) fieldTx(ctx context.Context, tx *sql.Tx, itemID int64, field string, e *editEntry) (bool, error) {
	var text string
	if err := tx.QueryRowContext(ctx, "SELECT "+field+" FROM track WHERE item_id = ?", itemID).Scan(&text); err != nil {
		return false, err
	}
	value, ok := r.replaced(text)
	settled := value == text
	credited, err := roleCredit(ctx, tx, itemID, model.ContributorRole(field))
	if err != nil {
		return false, err
	}
	derived, err := creditsNames(ctx, tx, credited, identity.SplitPerformerCredit(text))
	if err != nil {
		return false, err
	}
	if len(credited.ids) > 0 && (!derived || !ok) {
		// The credit is a list of its own, so the list is what is renamed, and the text
		// keeps its marks where the old name stands in it once.
		var names []string
		if names, ok = r.renamedList(credited); !ok {
			return false, nil
		}
		if e.lists == nil {
			e.lists = map[string][]string{}
		}
		e.lists[field], value = names, text
		if at := identity.CreditNameSpans(text, r.keys); len(at) == 1 && len(names) == len(credited.names) {
			value = text[:at[0].Start] + r.name + text[at[0].End:]
		} else if !slices.Equal(names, credited.names) {
			value = identity.JoinCredits(names)
		}
		settled = value == text
	}
	e.norm[field] = value
	if settled {
		e.settled = append(e.settled, field)
	}
	return ok, nil
}

// replaced returns a credit's text with the new name wherever the artist's stands, the rest
// left byte for byte, and whether the artist stands in it. The result has to split into the
// names the text did with the new one in place, which the check at the end holds it to.
func (r *artistRename) replaced(text string) (string, bool) {
	spans := identity.PerformerCreditSpans(text)
	want := make([]string, len(spans))
	var b strings.Builder
	end := 0
	for i, sp := range spans {
		if want[i] = sp.Name; r.is(sp.Name) {
			want[i] = r.name
			b.WriteString(text[end:sp.Start])
			b.WriteString(r.name)
			end = sp.End
		}
	}
	b.WriteString(text[end:])
	return b.String(), end > 0 && slices.EqualFunc(identity.PerformerCreditSpans(b.String()), want,
		func(sp identity.CreditSpan, name string) bool { return sp.Name == name })
}

// renamedList is a credit's names with the artist's replaced, false when the credit does not
// hold the artist. Somebody credited beside the artist who has the new name already is one
// with it from then on, and is named once, where the first of the two stood.
func (r *artistRename) renamedList(c creditState) ([]string, bool) {
	names, at, plays := make([]string, 0, len(c.ids)), -1, ""
	for i, id := range c.ids {
		if id != r.id && id != r.holder {
			names = append(names, c.names[i])
			continue
		}
		if at < 0 {
			at, names = len(names), append(names, r.name)
		}
		if c.performers {
			_, instruments := identity.SplitPerformer(c.names[i])
			plays = identity.AddInstruments(plays, instruments)
			names[at] = identity.JoinPerformer(r.name, plays)
		}
	}
	return names, slices.Contains(c.ids, r.id)
}

// creditEntryTx turns one contributor row into the credit-surface entry that moves it, its
// names being the role's current credit list with the artist's replaced so the role's other
// credits survive. It is the credit twin of the field entries.
//
// The lock is checked here rather than at apply because collectEditEntriesTx already
// checks the field half up front, and a rename that refused halfway would have moved some
// of an artist's references and not others. skipLocked has no counterpart: a skipped
// credit leaves a reference behind, which is the split this verb exists to prevent.
func (r *artistRename) creditEntryTx(ctx context.Context, tx *sql.Tx, c contributorRef, force model.Force, op string) (creditEntry, error) {
	pid, err := pidByIDTx(ctx, tx, "playable_item", c.itemID)
	if err != nil {
		return creditEntry{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	e := creditEntry{pid: pid, itemID: c.itemID, role: model.ContributorRole(c.role), renamePriorID: r.id, renameTarget: r.name}
	if err := tx.QueryRowContext(ctx, "SELECT kind FROM playable_item WHERE id=?", c.itemID).Scan(&e.kind); err != nil {
		return creditEntry{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	credited, err := creditStateTx(ctx, tx, e)
	if err == nil {
		credited, err = spelledCredit(ctx, tx, e.role, credited)
	}
	if err != nil {
		return creditEntry{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	// The row being walked is one of the list's, so the list holds the artist.
	e.clean, _ = r.renamedList(credited)
	if at := identity.CreditNameSpans(credited.display, r.keys); len(at) == 1 && len(e.clean) == len(credited.names) {
		e.shown = credited.display[:at[0].Start] + r.name + credited.display[at[0].End:]
	}
	if e.settled = slices.Equal(credited.names, e.clean); e.settled {
		return e, nil
	}
	if e.role == model.RoleAuthor || e.role == model.RoleNarrator {
		if err := oneArtistName(r.name, "book's "+c.role+" credit", identity.SplitCredits, op); err != nil {
			return creditEntry{}, err
		}
	}
	standing, err := fieldLockTx(ctx, tx, c.itemID, model.CreditField(e.role))
	if err != nil {
		return creditEntry{}, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := standing.refusal(force, op, "the "+c.role+" credit of item "+string(pid)); err != nil {
		return creditEntry{}, err
	}
	return e, nil
}

// pidByIDTx is the inverse of idByPIDTx, for the reference enumerations that come back
// as rowids and have to name items to a caller. table is a caller constant.
func pidByIDTx(ctx context.Context, tx *sql.Tx, table string, id int64) (model.PID, error) {
	var pid string
	err := tx.QueryRowContext(ctx, "SELECT pid FROM "+table+" WHERE id = ?", id).Scan(&pid)
	return model.PID(pid), err
}

func addRenameField(byItem map[int64]map[string]bool, itemID int64, field string) {
	if byItem[itemID] == nil {
		byItem[itemID] = map[string]bool{}
	}
	byItem[itemID][field] = true
}

// checkRenameTitlesTx refuses a group rename that would flatten its editions. At the group
// rung the field vocabulary reaches the members' own ALBUM tags, so a title rename is
// per-member album edits, and a group whose editions are deliberately titled apart would come
// out as one album: a merge, not a rename. dependentAlbumsTx contemplates exactly this shape.
func checkRenameTitlesTx(ctx context.Context, tx *sql.Tx, groupID int64, groupPID model.PID, op string) error {
	titles, err := distinctAlbumTitleKeysTx(ctx, tx, groupID)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if len(titles) > 1 {
		return waxerr.New(waxerr.CodeConflict, op,
			"release group "+string(groupPID)+" holds editions titled differently ("+
				strings.Join(titles, ", ")+"), and renaming the group retitles every member, "+
				"which would flatten them into one album; rename each album instead")
	}
	return nil
}

// renameTargetKeys are the identity keys a rename's members compute once their edits are
// overlaid: one album key per current album, and the group key they share. A key the rename
// leaves as it was is not among them.
type renameTargetKeys struct {
	albumKeys map[int64]string
	rgKey     string
}

// checkRenameKeysUniformTx refuses a rename whose members would not land on one key, and
// returns the keys they do land on so the caller can check afterwards that the entity got
// there.
//
// This is the last silent fallback. renameAlbumChainTx moves a chain in place only when
// every member computes the same target album key, and returns without a word when they
// do not, leaving the per-item loop to resolve each member separately and split the
// entity. Coverage alone does not guarantee uniformity: the heuristic album key carries
// the member's folder, so an album whose members live in different folders (one that a
// shared MusicBrainz id united, say) computes a different key per folder no matter how
// complete the batch is. Members a fold joined to the album are no part of that: they go
// where the rest do (keyingMembers).
//
// It derives the keys through buildRenameMember, the same function the pre-pass uses, so
// the condition checked here is the condition tested there rather than a restatement of
// it. That is a second load per member; the reads are the price of refusing before any
// write rather than reporting a split after one. An entity with no track members passes
// with no keys: the artist rung reaches this with book members, whose identity key the
// pre-pass moves by another route.
func checkRenameKeysUniformTx(ctx context.Context, tx *sql.Tx, entityType model.MergeEntity,
	entries []editEntry, op string) (renameTargetKeys, error) {
	out := renameTargetKeys{albumKeys: map[int64]string{}}
	byAlbum := map[int64][]*renameMember{}
	for _, e := range entries {
		if e.kind != string(model.KindTrack) {
			continue
		}
		if !slices.ContainsFunc(e.fields, func(f string) bool { return editKeyFields[f] }) {
			continue
		}
		m, err := buildRenameMember(ctx, tx, e, op)
		if err != nil {
			return out, err
		}
		if m.curAlbumID != 0 {
			byAlbum[m.curAlbumID] = append(byAlbum[m.curAlbumID], m)
		}
	}
	moves := false
	// Ascending album id, so a catalog with more than one offending album names the same
	// pair every run instead of whichever the map happened to yield first.
	for _, albumID := range slices.Sorted(maps.Keys(byAlbum)) {
		group := byAlbum[albumID]
		// Only an album the batch covers entirely is one renameAlbumChainTx will try to
		// move, and only a move can split. An artist rename reaches albums it covers in
		// part (a compilation where the artist has two of twelve tracks); the chain stage
		// leaves those alone, so their members' keys are none of this check's business.
		covered, _, err := coversAlbumTx(ctx, tx, albumID, group, mergeByEntity)
		if err != nil {
			return out, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !covered {
			continue
		}
		group = keyingMembers(group)
		want := group[0]
		// An album no member's key moves on stays where it is, whatever folders its members
		// are keyed by.
		if movesChain(group) {
			moves = true
			if want.keys.album == "" && !want.was.identified {
				return out, waxerr.New(waxerr.CodeInvalid, op,
					"the renamed values leave member "+string(want.entry.pid)+
						" with nothing to group on, which would un-group the whole entity")
			}
			key, uniform, err := renamedAlbumKeyTx(ctx, tx, albumID, group)
			if err != nil {
				return out, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if !uniform {
				other := group[slices.IndexFunc(group, func(m *renameMember) bool { return m.keys.album != want.keys.album })]
				return out, waxerr.New(waxerr.CodeConflict, op,
					"members "+string(want.entry.pid)+" and "+string(other.entry.pid)+
						" would land on different album keys after the rename, which splits the "+
						string(entityType)+" instead of moving it; their files sit in different "+
						"folders, so no single key covers them")
			}
			out.albumKeys[albumID] = key
		}
		// One release group across the whole batch is a chain-rung expectation only. An
		// artist spans as many groups as it has albums, and that is not a split.
		if entityType == model.MergeArtist {
			continue
		}
		var keys []string
		if out.rgKey != "" {
			keys = append(keys, out.rgKey)
		}
		if want.was.identified {
			// Its songs may name different artists, and its group goes with one of them.
			var cur string
			err := tx.QueryRowContext(ctx, "SELECT rg.match_key FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.id = ?", albumID).Scan(&cur)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err == nil {
				cur, _, err = renamedGroupKeyTx(ctx, tx, cur, group)
			}
			if err != nil {
				return out, waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			keys = append(keys, cur)
		} else {
			for _, m := range group {
				keys = append(keys, m.keys.group)
			}
		}
		key, agree, err := oneKeyTx(ctx, tx, keys)
		if err != nil {
			return out, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if out.rgKey = key; !agree {
			return out, waxerr.New(waxerr.CodeConflict, op,
				"member "+string(want.entry.pid)+" would land under a different release group "+
					"than the rest, which splits the "+string(entityType)+" instead of moving it")
		}
	}
	if !moves {
		out.rgKey = ""
	}
	return out, nil
}

// checkRenameLandedTx confirms the entity actually reached the key the rename implies,
// and refuses (rolling the whole transaction back) when it did not.
//
// The pre-pass declines rather than errors on every condition it cannot satisfy, and its
// artist stage has coverage rules of its own that no caller-side check can restate
// without becoming a second implementation of them: a member credit still spelling the
// old name keeps the artist referenced, and artistRenameCoveredTx vetoes the move. Left
// alone that reads as a successful "refreshed" while the entity sat still. Asking where
// the entity ended up catches every such decline at once, whatever caused it, and needs
// no copy of the rules.
//
// A merged entity is not checked here: its row is gone, which is a move by any reading,
// and the survivor is what the report names. An album its files keep in a release group that
// others hold in place has no new key, and answers to the one it was to have by a fold.
func checkRenameLandedTx(ctx context.Context, tx *sql.Tx, entityType model.MergeEntity,
	entityID int64, table string, fields map[string]string, keys renameTargetKeys, op string) error {
	want := keys.rgKey
	switch entityType {
	case model.MergeArtist:
		want = identity.NameKey(fields["name"])
	case model.MergeAlbum:
		want = keys.albumKeys[entityID]
	}
	if want == "" {
		return nil
	}
	got, err := entityMatchKeyTx(ctx, tx, table, entityID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if got == want {
		return nil
	}
	if entityType == model.MergeAlbum {
		if e, err := entityByFoldTx(ctx, tx, entityType, want, 0); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		} else if e.id == entityID {
			return nil
		}
	}
	return waxerr.New(waxerr.CodeConflict, op,
		"the rename did not move "+string(entityType)+" onto its new identity: some reference to it "+
			"is not covered by this batch, most often a member credit that still spells the old name "+
			"or a credit on an item outside the entity. Nothing was written")
}

// distinctAlbumTitleKeysTx returns the normalized titles the group's albums carry, in
// title order, deduped the way identity does so a case difference is not a conflict. An
// album with no tracks is left out: the rename retitles nothing of it.
func distinctAlbumTitleKeysTx(ctx context.Context, tx *sql.Tx, rgID int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT al.title FROM album al WHERE al.release_group_id = ?
		AND EXISTS (SELECT 1 FROM track t WHERE t.album_id = al.id) ORDER BY al.title`, rgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	seen := map[string]bool{}
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			return nil, err
		}
		mk := identity.TitleKey(title)
		if mk == "" || seen[mk] {
			continue
		}
		seen[mk] = true
		out = append(out, title)
	}
	return out, rows.Err()
}

// renameTargetsFor turns one field set into the per-member edit entries the shared body
// takes. Every member gets the same edits, which is what a rename means: one entity, one
// new name, applied to each item that spells it.
func renameTargetsFor(members []model.PID, fields map[string]string, op string) ([]editEntry, error) {
	names, norm, err := normalizeEdits(fields, op)
	if err != nil {
		return nil, err
	}
	out := make([]editEntry, 0, len(members))
	for _, pid := range members {
		out = append(out, editEntry{pid: pid, fields: names, norm: norm})
	}
	return out, nil
}

// guestsKeepNamesTx takes out of the rename of an album what a song put on it goes by of its own. A
// guest (guestTrack) is given the new title, or album artist, where it has the one that the album or
// a song of its own has. On an album with no live song of its own, a song under a title of its own
// (ownTitled) is given neither. The title is the album's alone then where no other live song there goes
// by it (editEntry.spared), and an album artist nobody is left to carry is refused, but for the one it has.
func guestsKeepNamesTx(ctx context.Context, tx *sql.Tx, targets []editEntry, op string) ([]editEntry, error) {
	out := targets[:0]
	for _, e := range targets {
		var album int64
		var guest, apart, carried bool
		var artist string
		err := tx.QueryRowContext(ctx, `SELECT t.album_id, `+guestTrack+`, `+ownTitled+`, t.album_artist, EXISTS (SELECT 1 FROM track o JOIN playable_item oi ON oi.id = o.item_id AND oi.state <> 'archived'
				JOIN album oa ON oa.id = o.album_id WHERE o.album_id = t.album_id AND (o.album_held = 0 OR wb_title_key(o.album) = wb_title_key(oa.title)))
			FROM playable_item pi JOIN track t ON t.item_id = pi.id WHERE pi.pid = ? AND t.album_held = 1`, string(e.pid)).Scan(&album, &guest, &apart, &artist, &carried)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !guest && !apart {
			out = append(out, e)
			continue
		}
		if err != nil {
			return nil, err
		}
		credited := false
		if guest {
			artists, err := queryColumnTx[string](ctx, tx, "SELECT DISTINCT album_artist FROM track WHERE album_id = ? AND album_held = 0", album)
			if err != nil {
				return nil, err
			}
			credited = slices.ContainsFunc(artists, func(a string) bool { return identity.NameKey(a) == identity.NameKey(artist) })
		} else if to, asked := e.norm["album_artist"]; asked && !carried {
			var has string
			if err := tx.QueryRowContext(ctx, "SELECT album_artist FROM album WHERE id = ?", album).Scan(&has); err != nil {
				return nil, err
			}
			if identity.NameKey(to) != identity.NameKey(has) {
				return nil, waxerr.New(waxerr.CodeInvalid, op,
					"no song on the album goes by its title, so none can carry an album artist for it: edit the songs' own")
			}
		}
		spares := !guest && !carried
		e.fields = slices.DeleteFunc(slices.Clone(e.fields), func(f string) bool { return f == "album" && apart && !spares || f == "album_artist" && !credited })
		e.norm = maps.Clone(e.norm)
		maps.DeleteFunc(e.norm, func(f, _ string) bool { return !slices.Contains(e.fields, f) })
		if spares && slices.Contains(e.fields, "album") {
			e.spared = []string{"album"}
		}
		if len(e.fields) > 0 {
			out = append(out, e)
		}
	}
	return out, nil
}

// albumGroupsTx maps each album the given members sit on to the release group it is under,
// in one query. It reads from the members rather than from the entity so it serves all
// three rungs, including the artist one, whose albums are not reachable from the artist
// row. The caller runs it before and after the rename and compares.
func albumGroupsTx(ctx context.Context, tx *sql.Tx, members []model.PID) (map[string]int64, error) {
	out := map[string]int64{}
	if len(members) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(members))
	for _, pid := range members {
		args = append(args, string(pid))
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT al.pid, COALESCE(al.release_group_id,0)
		FROM track t JOIN playable_item pi ON pi.id = t.item_id
		JOIN album al ON al.id = t.album_id
		WHERE pi.pid IN `+placeholders(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pid string
		var rgID int64
		if err := rows.Scan(&pid, &rgID); err != nil {
			return nil, err
		}
		out[pid] = rgID
	}
	return out, rows.Err()
}

// entityMatchKeyTx reads one entity's current identity key.
func entityMatchKeyTx(ctx context.Context, tx *sql.Tx, table string, entityID int64) (string, error) {
	var key string
	err := tx.QueryRowContext(ctx, "SELECT match_key FROM "+table+" WHERE id = ?", entityID).Scan(&key)
	return key, err
}

// finishRenameReportTx reads back which branch the shared body took. It observes the
// result rather than being told: the pre-pass is the same code an ordinary item edit
// runs, and threading an outcome out of it would be a second contract to keep in step
// with the first.
//
// The merges are read from the deletes the transaction logged after head. A row that is
// gone was merged away, and its own merge names the survivor, followed through any merge
// after it.
func finishRenameReportTx(ctx context.Context, tx *sql.Tx, entityType model.MergeEntity, entityID int64,
	table, curKey string, head int64, before map[string]int64, members []model.PID,
	rep *model.EntityRenameReport, op string) error {
	merges, err := entityMergesSinceTx(ctx, tx, head)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	rep.Merges = merges
	newKey, err := entityMatchKeyTx(ctx, tx, table, entityID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		rep.Outcome = model.EntityRenameMerged
		for _, m := range merges {
			if m.EntityType == entityType && m.Loser == rep.EntityPID {
				rep.MergedInto = m.Survivor
			}
		}
		if rep.MergedInto == "" {
			return waxerr.New(waxerr.CodeInternal, op,
				"the rename removed the "+string(entityType)+" without merging it into another")
		}
	case err != nil:
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	case newKey == curKey:
		rep.Outcome = model.EntityRenameRefreshed
	default:
		rep.Outcome = model.EntityRenamed
	}

	moved, err := movedAlbumsTx(ctx, tx, before, members)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	rep.MovedAlbums = moved
	return nil
}

// movedAlbumsTx names the albums whose release group changed across the rename, comparing
// the map albumGroupsTx built beforehand against the same read taken after. An album the
// members left entirely is not "moved": the before map is keyed on album pid, so it simply
// does not appear in the after map, and one that merged away is among the report's merges.
func movedAlbumsTx(ctx context.Context, tx *sql.Tx, before map[string]int64, members []model.PID) ([]model.PID, error) {
	after, err := albumGroupsTx(ctx, tx, members)
	if err != nil {
		return nil, err
	}
	var moved []model.PID
	for _, albumPID := range slices.Sorted(maps.Keys(after)) {
		if prior, known := before[albumPID]; known && prior != after[albumPID] {
			moved = append(moved, model.PID(albumPID))
		}
	}
	return moved, nil
}

// sortedKeys returns a map's keys in order, for a deterministic error message.
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
