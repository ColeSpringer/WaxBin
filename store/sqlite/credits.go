package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// staticCurationFieldKinds maps a non-scalar curation lock field to the item kinds it
// applies to. Lyrics belong to tracks, chapters to books, art to either.
//
// Acquisition is the first to cover episodes, where art deliberately stops. An episode
// reads its show's source type through the COALESCE in the item view, so its own
// acquisition row is not mainly a record of an origin the show lacks: it is the only
// thing that overrides the show's type. Locking it is how that override survives a sync.
var staticCurationFieldKinds = map[string]map[model.Kind]bool{
	"lyrics":      {model.KindTrack: true},
	"chapters":    {model.KindBook: true},
	"art":         {model.KindTrack: true, model.KindBook: true},
	"acquisition": {model.KindTrack: true, model.KindBook: true, model.KindEpisode: true},
	// An episode's kind comes from its feed, never a scan, so it has nothing to pin.
	model.KindLockField: {model.KindTrack: true, model.KindBook: true},
}

// curatableFieldForKind reports whether a provenance/lock field applies to the given
// item kind: a scalar field from the kind's edit whitelist, a credit.<role> whose role
// is valid for the kind, an art.<role> auxiliary-art lock, or a static curation field
// (lyrics/chapters/art/acquisition).
func curatableFieldForKind(kind, field string) bool {
	if allowed := editableFieldsForKind(kind); allowed != nil && allowed[field] {
		return true
	}
	if role, ok := model.CutCreditPrefix(field); ok {
		return model.RoleValidForKind(model.ContributorRole(role), model.Kind(kind))
	}
	if role, ok := model.CutArtRolePrefix(field); ok {
		// An auxiliary slot goes wherever the front cover does, so it follows "art".
		// There is no art.front, for the reason CutArtRolePrefix gives.
		r := model.ArtRole(role)
		return r.Valid() && r != model.ArtRoleFront && staticCurationFieldKinds["art"][model.Kind(kind)]
	}
	if _, ok := model.CutTagPrefix(field); ok {
		// Custom tags live on the items that carry file tags (tracks and books).
		return model.Kind(kind) == model.KindTrack || model.Kind(kind) == model.KindBook
	}
	if kinds, ok := staticCurationFieldKinds[field]; ok {
		return kinds[model.Kind(kind)]
	}
	return false
}

// SetItemCredits replaces the contributors of one role on an item, resolving each
// name to an artist entity. It is SetItemCreditsBatch with a single entry; see there
// for the full contract, including what the rename pre-pass will and will not do. It
// returns the names actually stored (trimmed, resolvable, de-duplicated by artist),
// which is what the denorm column, provenance value, and any tag write-back reflect,
// and whether skipLocked skipped the edit for a locked role instead of applying it.
func (s *Store) SetItemCredits(ctx context.Context, itemPID model.PID, role model.ContributorRole, names []string, attr model.Attribution, lock model.LockWrite, force model.Force, skipLocked bool) ([]string, bool, error) {
	const op = "store.SetItemCredits"
	res, err := s.setItemCreditsBatch(ctx, op,
		[]model.ItemCreditEdit{{ItemPID: itemPID, Role: role, Names: names}}, attr, lock, force, skipLocked)
	if err != nil {
		return nil, false, err
	}
	// The one entry either applied or, with skipLocked, was skipped for a locked role.
	if len(res.Edited) == 0 {
		return nil, true, nil
	}
	return res.Edited[0].Names, false, nil
}

// SetItemCreditsBatch replaces the contributors of one role on each of several items
// in one transaction, so the whole batch commits or rolls back together. Each entry
// rewrites ONLY its target role (not every role, unlike a scan's contributor
// resolution), so setting the producers leaves the composers and the book's author
// untouched. It keeps the denormalized column in step for the roles that have one
// (artist, album artist and composer on a track; author/narrator on a book), records a
// credit.<role> provenance row carrying the caller's attribution and lock instruction,
// rebuilds an item's search row when the role feeds it, and emits one item delta per
// entry. The touched artists' rollups are recomputed once over the union of every entry.
//
// A track's album is filed under its album artist, or under its artist when it names no
// album artist, and goes where a credit of that role says at once, as it does for an edit of
// the field. An album all of whose tracks go keeps its pid, together or one after another.
//
// A performer is named with what they play, "Ann (guitar)", as Contributor.Credited gives one, and
// one named alone is credited with no instrument.
//
// Entries are identified by the (item, role) pair: one item may take an author entry
// and a narrator entry in the same batch, but naming the same pair twice is CodeInvalid.
// A role that does not apply to an item's kind is CodeInvalid; a locked credit role is
// CodeLocked unless force passes the lock, or is skipped and reported when skipLocked is set.
//
// The batch runs the entity rename pre-pass ahead of the rewrites, so an artist whose every
// reference the batch moves is renamed in place (keeping its pid, hand curation, star, and
// the art a hand set) instead of being left behind while a fresh row takes its credits.
// Being a lyricist or a producer, of those items or of others, does not keep an artist from it,
// and such a credit the batch leaves alone goes on naming whom it did. The batch says who
// the items are credited to, not that the old name is another name of the new one, so the
// artist keeps no alias of the old name and gives up an id nobody set by hand. An entry
// naming several people renames onto the first of them and forks the rest, the same rule the
// scalar edit path follows; when that first name's key is already taken the credits go to
// whoever has it and the artist stays as they are without them, found again once the credits
// are given back (keepsArtistTx).
//
// A rename on a role with no round-trippable tag (a book translator or editor) is
// durable through the credit lock alone: no write-back can mirror it, so an unlocked
// forced rescan re-derives those credits from the file and forks the old spelling back.
func (s *Store) SetItemCreditsBatch(ctx context.Context, edits []model.ItemCreditEdit, attr model.Attribution, lock model.LockWrite, force model.Force, skipLocked bool) (model.CreditBatchResult, error) {
	return s.setItemCreditsBatch(ctx, "store.SetItemCreditsBatch", edits, attr, lock, force, skipLocked)
}

// creditEntry is one resolved and validated batch-credit target: the item, the role
// being replaced, and the cleaned names to credit in it.
type creditEntry struct {
	pid    model.PID
	itemID int64
	kind   string
	role   model.ContributorRole
	clean  []string
	// renamePriorID and renameTarget are the rename path's known pair: the artist whose
	// references are all moving, and the one name they move to. The batch surface leaves
	// them zero and the pair is derived from the row instead, under a cardinality rule
	// that cannot answer for a role two artists share. A rename knows which of the two it
	// is moving, so it says rather than leaving the rule to guess.
	renamePriorID int64
	renameTarget  string
	// shown is a rename's: the text showing the credit with the new name in the old one's
	// place, empty where the names make it (creditDisplay).
	shown string
	// settled is a rename's entry whose credit reads the new name already, which counts for
	// the pre-pass and the report and is not applied.
	settled bool
}

// itemRoleKey identifies one credit slot: the item and the role credited on it. The
// rename pre-pass keys a batch's contributor-role targets by it, since an item can
// appear under two roles and a per-item map could only hold one of them.
type itemRoleKey struct {
	itemID int64
	role   string
}

// setItemCreditsBatch is the shared body behind both credit-edit surfaces, with op
// naming the one the caller used so an error reads as coming from it.
func (s *Store) setItemCreditsBatch(ctx context.Context, op string, edits []model.ItemCreditEdit, attr model.Attribution, lock model.LockWrite, force model.Force, skipLocked bool) (model.CreditBatchResult, error) {
	var res model.CreditBatchResult
	if len(edits) == 0 {
		return res, waxerr.New(waxerr.CodeInvalid, op, "no credits to set")
	}
	attr, err := checkFieldAttribution(attr, op)
	if err != nil {
		return res, err
	}
	if err := checkLockWrite(lock, op); err != nil {
		return res, err
	}
	if err := checkForce(force, op); err != nil {
		return res, err
	}
	// Validate and clean every entry before the transaction opens, so a bad role or a
	// repeated pair rejects the batch without a write. The dedupe is on (item, role),
	// not the item: two roles on one item are a legitimate pair of entries.
	type pidRole struct {
		pid  model.PID
		role model.ContributorRole
	}
	targets := make([]creditEntry, 0, len(edits))
	seen := make(map[pidRole]struct{}, len(edits))
	for _, e := range edits {
		if !e.Role.Valid() {
			return res, waxerr.New(waxerr.CodeInvalid, op, "unknown contributor role: "+string(e.Role))
		}
		if _, dup := seen[pidRole{e.ItemPID, e.Role}]; dup {
			return res, waxerr.New(waxerr.CodeInvalid, op,
				"duplicate item and role in batch: "+string(e.ItemPID)+" "+string(e.Role))
		}
		seen[pidRole{e.ItemPID, e.Role}] = struct{}{}
		targets = append(targets, creditEntry{pid: e.ItemPID, role: e.Role, clean: cleanCreditNames(e.Names)})
	}

	err = s.writeTx(ctx, func(tx *sql.Tx) error {
		entries := make([]creditEntry, 0, len(targets))
		for _, t := range targets {
			itemID, kind, err := itemIDKindByPIDTx(ctx, tx, t.pid, op)
			if err != nil {
				return err
			}
			if !model.RoleValidForKind(t.role, model.Kind(kind)) {
				return waxerr.New(waxerr.CodeInvalid, op, "role "+string(t.role)+" does not apply to a "+kind+" item")
			}
			standing, err := fieldLockTx(ctx, tx, itemID, model.CreditField(t.role))
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := standing.refusal(force, op, "credit role "+string(t.role)); err != nil {
				if skipLocked {
					res.Skipped = append(res.Skipped, model.ItemCreditEdit{ItemPID: t.pid, Role: t.role})
					continue
				}
				return err
			}
			t.itemID, t.kind = itemID, kind
			entries = append(entries, t)
		}

		// Read ahead of the pre-pass, which renames an artist in place before any apply.
		before, err := creditStatesTx(ctx, tx, entries)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		items := make([]int64, len(entries))
		for i, e := range entries {
			items[i] = e.itemID
		}
		was, err := heldItemsTx(ctx, tx, items)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		affected := newAffectedRollups()
		if err := renameArtistsForCreditsTx(ctx, tx, entries, affected, op); err != nil {
			return err
		}
		for i, e := range entries {
			stored, err := applyItemCreditsTx(ctx, tx, e, before[i], attr, lock, affected, op)
			if err != nil {
				return err
			}
			if err := noteOwedCreditTx(ctx, tx, e, before[i], attr); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			res.Edited = append(res.Edited, model.ItemCreditEdit{ItemPID: e.pid, Role: e.role, Names: stored})
		}
		if err := fileCreditedTracksTx(ctx, tx, s.log, entries, before, affected); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		for _, e := range entries {
			if filingRole(e.role) || e.role == model.RoleAuthor {
				err := settleArtistIDsOwedTx(ctx, tx, e.itemID)
				if err == nil {
					err = settleArtistSortOwedTx(ctx, tx, e.itemID)
				}
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
		}
		if !affected.empty() {
			err := markEditedTx(ctx, tx, was, affected)
			if err == nil {
				err = settleFiledTx(ctx, tx, s.log, affected, nowNS())
			}
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		return nil
	})
	if err != nil {
		return model.CreditBatchResult{}, err
	}
	return res, nil
}

// cleanCreditNames trims and drops empties, preserving order, so a blank entry never
// resolves to a junk artist. An empty result clears the role.
func cleanCreditNames(names []string) []string {
	clean := make([]string, 0, len(names))
	for _, n := range names {
		if t := strings.TrimSpace(n); t != "" {
			clean = append(clean, t)
		}
	}
	return clean
}

// applyItemCreditsTx rewrites one entry's contributor rows and everything hanging off
// them: the denormalized column, the search row when the role feeds it, the credit's
// provenance, and the item delta. Touched artists land in the caller-supplied set,
// which the caller recomputes once for the whole batch, so this does NOT call
// maintainRollupsTx. It returns the names actually stored.
func applyItemCreditsTx(ctx context.Context, tx *sql.Tx, e creditEntry, before creditState, attr model.Attribution, lock model.LockWrite, affected *affectedRollups, op string) ([]string, error) {
	// The artist role rewrites track.artist_id, and the outgoing artist need not be
	// a prior contributor: a catalog scanned before credits existed has no
	// RoleArtist rows, so its rollup would drift unrecomputed.
	if err := affected.collect(ctx, tx, e.itemID); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	// Collect the role's prior artists so a dropped contributor's rollup is refreshed.
	prior, err := contributorArtistIDsForRole(ctx, tx, e.itemID, e.role)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	for _, aid := range prior {
		affected.artists[aid] = true
	}
	// Two spellings of one artist (or an exact repeat) are one row, so the stored name list,
	// denorm column, and provenance value do not double-count.
	people, resolved, err := creditPeopleTx(ctx, tx, e.role, e.clean, affected)
	var firstID int64
	for i, p := range people {
		affected.artists[p.artistID] = true
		firstID = cmp.Or(firstID, p.artistID)
		if err == nil && !isCrewRole(e.role) {
			err = spellCrewTx(ctx, tx, p.artistID, resolved[i], affected)
		}
	}
	if err == nil {
		err = writeCreditTx(ctx, tx, e.itemID, e.role, people)
	}
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}

	// Keep the denormalized column in step for the roles that carry one, then rebuild
	// the search row, whose credits column names every credited contributor. A rename writes
	// the display even where the credit names the same people, since it is applied only where
	// the display spells one of them another way.
	same := e.renamePriorID == 0 && before.same(resolved)
	display := e.shown
	if display == "" {
		display = creditDisplay(e.role, resolved)
	}
	if err := syncCreditDenormTx(ctx, tx, e.itemID, e.kind, e.role, display, firstID, same); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := rebuildItemSearchFTSTx(ctx, tx, e.itemID, e.kind); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}

	// Record the credit's provenance (value = the display list) under the caller's
	// attribution and lock instruction.
	if err := upsertEditProvenanceTx(ctx, tx, e.itemID, model.CreditField(e.role), attr,
		strings.Join(resolved, "; "), lock, nowNS()); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := supersedeTwinTx(ctx, tx, e.itemID, model.CreditField(e.role), attr, lock, false, affected); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if lock.Change == model.LockOff && len(resolved) == 0 {
		if err := emptyUnlockedItemTx(ctx, tx, e.itemID, e.kind, model.CreditField(e.role)); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return resolved, appendChange(ctx, tx, "item", e.pid, model.OpUpdate)
}

// fileCreditedTracksTx takes the album of each track where the credits just applied to it say,
// as an edit of the fields would. The artist and the album artist settle that between them, so
// it runs once every entry is in.
func fileCreditedTracksTx(ctx context.Context, tx *sql.Tx, log logger, entries []creditEntry, before []creditState, affected *affectedRollups) error {
	filed := map[int64]bool{}
	named := make([]int64, len(entries))
	for i, e := range entries {
		named[i] = e.itemID
	}
	for i, e := range entries {
		if !before[i].files || filed[e.itemID] {
			continue
		}
		filed[e.itemID] = true
		now, _, place, err := loadTrackForEditTx(ctx, tx, e.itemID)
		if err != nil {
			return err
		}
		if err := refileTrackTx(ctx, tx, log, e.itemID, before[i].filed, now, place, named, affected); err != nil {
			return err
		}
	}
	return nil
}

// creditStatesTx reads each entry's credit state (creditStateTx) ahead of the rename
// pre-pass, which renames an artist in place before any apply.
func creditStatesTx(ctx context.Context, tx *sql.Tx, entries []creditEntry) ([]creditState, error) {
	out := make([]creditState, len(entries))
	for i, e := range entries {
		st, err := creditStateTx(ctx, tx, e)
		if err != nil {
			return nil, err
		}
		out[i] = st
	}
	return out, nil
}

// creditState is what a credit write-back would carry for an entry's role: the credited
// artists in order, with the names they held, and the display the role feeds (a track's
// artist, album artist or composer, a book's author or narrator). files says a track's album
// is filed under the credit, its album artist or the artist of a track naming none, and filed
// is how it is filed with it.
type creditState struct {
	ids        []int64
	names      []string
	performers bool // each name says what the performer plays
	display    string
	files      bool
	filed      filing
}

// moved reports whether the credit changed between two states, by its artists and display,
// or by their names in a role with no display, which a rename of the artist changes.
func (c creditState) moved(to creditState) bool {
	return !slices.Equal(c.ids, to.ids) || c.display != to.display ||
		c.display == "" && !slices.Equal(c.names, to.names)
}

// same reports whether names are the people the state's role already named: the artists
// it credited, in order, or those its display spells ("Simon & Garfunkel" names Simon and
// Garfunkel), so saving a credit again leaves the display and its sort spelling as the
// file gave them. Names are compared as written, so a case fix is a change; naming nobody
// clears the role and is never the same.
func (c creditState) same(names []string) bool {
	return len(names) > 0 && (slices.Equal(c.names, names) || slices.Equal(identity.SplitCredits(c.display), names))
}

// roleCredit reads the artists an item credits in one role, in order, as a credit state with
// no display. A performer's name says what they play.
func roleCredit(ctx context.Context, q queryer, itemID int64, role model.ContributorRole) (creditState, error) {
	st := creditState{performers: role == model.RolePerformer}
	rows, err := q.QueryContext(ctx, `SELECT ic.artist_id, a.name, ic.instruments FROM item_contributor ic
		JOIN artist a ON a.id = ic.artist_id WHERE ic.item_id = ? AND ic.role = ? ORDER BY ic.position`,
		itemID, string(role))
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name, instruments string
		if err := rows.Scan(&id, &name, &instruments); err != nil {
			return st, err
		}
		st.ids, st.names = append(st.ids, id), append(st.names, identity.JoinPerformer(name, instruments))
	}
	return st, rows.Err()
}

// creditStateTx reads an entry's credit state.
func creditStateTx(ctx context.Context, tx *sql.Tx, e creditEntry) (creditState, error) {
	st, err := roleCredit(ctx, tx, e.itemID, e.role)
	if err != nil {
		return st, err
	}
	var q string
	if table := twinTable[string(e.role)]; table == e.kind {
		q = "SELECT " + string(e.role) + " FROM " + table + " WHERE item_id = ?"
	}
	var display sql.NullString
	if q != "" {
		if err := tx.QueryRowContext(ctx, q, e.itemID).Scan(&display); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return st, err
		}
	}
	st.display = display.String
	if e.kind == string(model.KindTrack) && filingRole(e.role) {
		tr, _, place, err := loadTrackForEditTx(ctx, tx, e.itemID)
		if err != nil {
			return st, err
		}
		st.files = e.role == model.RoleAlbumArtist || !statesAlbumArtist(tr)
		if st.filed, err = filingTx(ctx, tx, e.itemID, tr, place); err != nil {
			return st, err
		}
	}
	return st, nil
}

// noteOwedCreditTx records an applied credit as owed to the item's files when its state
// moved from before and a write-back can carry its role.
func noteOwedCreditTx(ctx context.Context, tx *sql.Tx, e creditEntry, before creditState, attr model.Attribution) error {
	if !model.CreditWritable(e.role) {
		return nil
	}
	after, err := creditStateTx(ctx, tx, e)
	if err != nil || !before.moved(after) {
		return err
	}
	return noteOwedItemTx(ctx, tx, e.itemID, e.kind, []string{model.CreditField(e.role)}, attr)
}

// creditRenameField reports the rename pre-pass's key field for a credit role, if it
// has one: artist and album_artist for a track's two, author for a book's author. These
// are the only roles that also back an editKeyFields/bookKeyFields entity-key
// column, so they are the only ones the pre-pass plans as a chain member. Every other
// role still participates, through the pair a creditRenameMember forms.
func creditRenameField(role model.ContributorRole) (string, bool) {
	return string(role), filingRole(role) || role == model.RoleAuthor
}

// syncCreditDenormTx updates the denormalized column a role feeds. The roles with a sort
// spelling beside their column (both artists and the composer of a track, author on a
// book) drop it when the display changes, since it spelled the name the edit replaced, and
// the key follows the new display; a locked spelling is curated state the
// credit edit did not name, so it survives, exactly as it does on the scalar edit path
// (the editTrackFieldsTx and editBookFieldsTx probes). With same (creditState.same) the
// display already names these people, so it and its spelling stand and only the entity
// link follows the credit.
func syncCreditDenormTx(ctx context.Context, tx *sql.Tx, itemID int64, kind string, role model.ContributorRole, display string, firstArtistID int64, same bool) error {
	var err error
	if same {
		switch {
		case kind == string(model.KindTrack) && filingRole(role):
			_, err = tx.ExecContext(ctx, "UPDATE track SET "+string(role)+"_id = ? WHERE item_id = ?", nullInt64(firstArtistID), itemID)
		case kind == string(model.KindBook) && role == model.RoleAuthor:
			_, err = tx.ExecContext(ctx, "UPDATE book SET author_id = ? WHERE item_id = ?", nullInt64(firstArtistID), itemID)
		}
		return err
	}
	switch {
	case kind == string(model.KindTrack) && filingRole(role):
		col := string(role)
		sortLocked, lerr := fieldLockedTx(ctx, tx, itemID, col+"_sort")
		if lerr != nil {
			return lerr
		}
		_, err = tx.ExecContext(ctx, `UPDATE track SET `+col+` = ?1,
			`+col+`_sort = CASE WHEN ?4 OR `+col+` = ?1 THEN `+col+`_sort ELSE '' END, `+col+`_id = ?2 WHERE item_id = ?3`,
			display, nullInt64(firstArtistID), itemID, sortLocked)
	case kind == string(model.KindTrack) && role == model.RoleComposer:
		sortLocked, lerr := fieldLockedTx(ctx, tx, itemID, "composer_sort")
		if lerr != nil {
			return lerr
		}
		if sortLocked {
			_, err = tx.ExecContext(ctx, "UPDATE track SET composer=? WHERE item_id=?", display, itemID)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE track SET composer = ?1,
				composer_sort = CASE WHEN composer = ?1 THEN composer_sort ELSE '' END WHERE item_id = ?2`, display, itemID)
		}
		if err == nil {
			err = writeComposersTx(ctx, tx, itemID, display)
		}
	case kind == string(model.KindBook) && role == model.RoleAuthor:
		sortLocked, lerr := fieldLockedTx(ctx, tx, itemID, "author_sort")
		if lerr != nil {
			return lerr
		}
		if sortLocked {
			_, err = tx.ExecContext(ctx, "UPDATE book SET author=?, author_id=? WHERE item_id=?",
				display, nullInt64(firstArtistID), itemID)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE book SET author = ?1,
				author_sort = CASE WHEN author = ?1 THEN author_sort ELSE '' END, author_id = ?2 WHERE item_id = ?3`,
				display, nullInt64(firstArtistID), itemID)
		}
	case kind == string(model.KindBook) && role == model.RoleNarrator:
		_, err := tx.ExecContext(ctx, "UPDATE book SET narrator=? WHERE item_id=?", display, itemID)
		return err
	default:
		// Other roles have no denormalized column.
		return nil
	}
	if err != nil {
		return err
	}
	return refreshSortSpellingKeysTx(ctx, tx, itemID, kind)
}

// creditDisplay is the text a role's column shows names in. It is rebuilt from the names, unlike
// on the scan path, which keeps the file's raw credit string: a person typed these, so there
// is no file text to stay faithful to. A composer column joins them as the reader joins a
// file's several composers.
func creditDisplay(role model.ContributorRole, names []string) string {
	if role == model.RoleComposer {
		return strings.Join(names, "; ")
	}
	return identity.JoinCredits(names)
}

// The credits that denormalize into a column (artist, album artist and composer on a track,
// author and narrator on a book) share it with that column's plain field, and owedTwins pairs
// the two spellings. A scan reads them as one column (trackColumnOf, settleRederivedTx),
// so the rest of the catalog does too: a lock on either spelling holds both
// (lockedFieldSetTx, fieldLockedTx), and a write through one settles the other's
// provenance row (supersedeTwinTx). An item's year and date pair up the same way (twinOf),
// except that a scan tells them apart: a lock on the year lets the file change the day.

// twinTable is the table holding each plain spelling's column, which is the kind of item too.
var twinTable = map[string]string{"artist": "track", "album_artist": "track", "composer": "track", "author": "book", "narrator": "book"}

// supersedeTwinTx settles a write through field, one spelling of a column it shares with
// its twin. The twin's provenance row stops describing the column unless its value
// reproduces what the write left there, so it is retired, as a scan's re-derive retires
// it; its lock moves onto field's row with whoever set it unless the write set field's lock
// itself, so a column locked through either spelling stays locked. A twin row that still
// describes the column stays, and a lock it holds goes when the write unlocked the column
// and is the write's when the write locked it. One on a year holds no day, so a date set
// over it takes the lock too. A composer
// credit retired this way takes its contributor rows (and their names in the search row)
// with it, since a track's composer list only ever comes from that credit
// (settleRederivedTx); the other credits re-split with the plain edit that superseded
// them. kept says the write set the column to the value it held, which retires nothing: a
// credit naming the people the file's own text names leaves that text in the column.
func supersedeTwinTx(ctx context.Context, tx *sql.Tx, itemID int64, field string, own model.Attribution, lock model.LockWrite, kept bool, affected *affectedRollups) error {
	twin, ok := twinOf(field)
	if !ok {
		return nil
	}
	var value sql.NullString
	var locked bool
	var holder model.Attribution
	err := tx.QueryRowContext(ctx, `SELECT value, locked, COALESCE(lock_source, ''), COALESCE(lock_provider, '')
		FROM field_provenance WHERE item_id = ? AND field = ?`, itemID, twin).Scan(&value, &locked, &holder.Source, &holder.Provider)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	col := field
	if _, credit := model.CutCreditPrefix(field); credit {
		col = twin
	}
	q := "SELECT " + col + " FROM " + twinTable[col] + " WHERE item_id = ?1"
	if col == "year" || col == "date" {
		q = "SELECT date FROM track WHERE item_id = ?1 UNION ALL SELECT date FROM book WHERE item_id = ?1"
	}
	var column string
	if err := tx.QueryRowContext(ctx, q, itemID).Scan(&column); err != nil {
		return err
	}
	takeLock := func() error {
		_, err := tx.ExecContext(ctx, `UPDATE field_provenance SET locked = 1, lock_source = ?3, lock_provider = ?4
			WHERE item_id = ?1 AND field = ?2 AND locked = 0`,
			itemID, field, string(holder.Source), nullStr(holder.Provider))
		return err
	}
	if kept || value.Valid && twinReproduces(twin, value.String, column) {
		if !locked {
			return nil
		}
		var err error
		switch {
		case lock.Change == model.LockOff:
			_, err = itemFieldKey(itemID, twin).unlockTx(ctx, tx)
		case lock.Change == model.LockOn:
			_, err = itemFieldKey(itemID, twin).lockTx(ctx, tx, model.SourceTag, lock.Holder(own), nowNS())
		case field == "date" && !kept:
			err = takeLock()
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM field_provenance WHERE item_id = ? AND field = ?", itemID, twin); err != nil {
		return err
	}
	if locked && lock.Change == model.LockUnchanged {
		if err := takeLock(); err != nil {
			return err
		}
	}
	if twin != model.CreditField(model.RoleComposer) {
		return nil
	}
	prior, err := contributorArtistIDsForRole(ctx, tx, itemID, model.RoleComposer)
	if err != nil {
		return err
	}
	for _, aid := range prior {
		affected.artists[aid] = true
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM item_contributor WHERE item_id = ? AND role = ?",
		itemID, string(model.RoleComposer)); err != nil {
		return err
	}
	// The search row names every credited contributor.
	return rebuildItemSearchFTSTx(ctx, tx, itemID, string(model.KindTrack))
}

// twinReproduces reports whether a twin's recorded value writes the column as it
// stands: a credit's "; "-joined list displayed the way syncCreditDenormTx displays it,
// a year of the date there, or a plain field's value as is.
func twinReproduces(twin, value, column string) bool {
	if twin == "year" {
		return yearNumber(value) == model.DateYear(column)
	}
	role, credit := model.CutCreditPrefix(twin)
	if !credit {
		return value == column
	}
	sep := ", "
	if role == string(model.RoleComposer) {
		sep = "; "
	}
	return strings.Join(strings.Split(value, "; "), sep) == column
}

// CreditList returns the artists an item credits in role, one name each, where text, the
// display the credit is stored beside, cannot give them back: a file stating its artists one
// value at a time and a credit set name by name both show as one text no split takes apart,
// and a write of that text alone would leave one artist where there were several. It is nil
// where splitting the text names the same artists, and where the item no longer shows text.
// The role is one with a display of its own that a comma joins: a track's artist or album
// artist, a book's author or narrator.
//
// Each name is spelled as the text spells it, so a merge that renamed the artist changes
// nothing in the file, and the artist's own name where the text is not the names joined.
func (s *Store) CreditList(ctx context.Context, itemPID model.PID, role model.ContributorRole, text string) ([]string, error) {
	const op = "store.CreditList"
	split := identity.SplitCredits
	if filingRole(role) {
		split = identity.SplitPerformerCredit
	}
	table, ok := twinTable[string(role)]
	if !ok || role == model.RoleComposer {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "no display of its own for role "+string(role))
	}
	var itemID int64
	var held string
	err := s.rdb().QueryRowContext(ctx, "SELECT d.item_id, d."+string(role)+" FROM "+table+
		" d JOIN playable_item pi ON pi.id = d.item_id WHERE pi.pid = ?", string(itemPID)).Scan(&itemID, &held)
	if errors.Is(err, sql.ErrNoRows) || err == nil && held != text {
		return nil, nil
	}
	var names []string
	if err == nil {
		names, err = statedList(ctx, s.rdb(), itemID, role, text, split)
	}
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return names, nil
}

// filingRole reports a role a track files under: its artist or its album artist, whose
// column, link and sort spelling carry the role's name.
func filingRole(role model.ContributorRole) bool {
	return role == model.RoleArtist || role == model.RoleAlbumArtist
}

// spellCredit names each artist of a credit as text spells it, where text is their names
// joined (identity.SpelledCredit), else by the artist's own name.
func spellCredit(ctx context.Context, q queryer, text string, st creditState) ([]string, error) {
	if text == identity.JoinCredits(st.names) {
		return st.names, nil
	}
	keys := artistKeys(st.names)
	spellings, err := artistSpellings(ctx, q, keys)
	if err != nil {
		return nil, err
	}
	artists := make([][]string, len(keys))
	for i, key := range keys {
		artists[i] = spellings[key]
	}
	if names := identity.SpelledCredit(text, artists); names != nil {
		return names, nil
	}
	return st.names, nil
}

// spelledCredit is a credit with each artist named as its display names them, one name an
// artist: a display goes on spelling what its file does after a merge renamed an artist.
func spelledCredit(ctx context.Context, q queryer, role model.ContributorRole, st creditState) (creditState, error) {
	names, err := st.names, error(nil)
	if role != model.RoleComposer {
		names, err = spellCredit(ctx, q, st.display, st)
	} else if split := identity.SplitCredits(st.display); len(split) > 0 {
		var given bool
		if given, err = creditsNames(ctx, q, st, split); given {
			names = split
		}
	}
	if err == nil && len(names) == len(st.names) {
		st.names = names
	}
	return st, err
}

// contributorArtistIDsForRole returns the artist ids currently credited in one role, in
// credited order, draining its cursor before returning so the caller can write to the
// same tx.
func contributorArtistIDsForRole(ctx context.Context, tx *sql.Tx, itemID int64, role model.ContributorRole) ([]int64, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT artist_id FROM item_contributor WHERE item_id=? AND role=? ORDER BY position", itemID, string(role))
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

// creditsSelect reads the credits of the items whose playable_item pi meets where, its value bound
// twice, in item, role, then credited order. A credit reads through the artist entity, so each
// carries the artist's pid. The composers a scan read are text (track_composer): each is the artist
// the catalog files the name under, or the name alone where it has none.
func creditsSelect(where string) string {
	return `SELECT pi.id AS item, pi.pid, a.pid, a.name, ic.role AS role, ic.position AS position, ic.instruments
		FROM item_contributor ic JOIN artist a ON a.id = ic.artist_id JOIN playable_item pi ON pi.id = ic.item_id
		WHERE ` + where + `
		UNION ALL
		SELECT pi.id, pi.pid, COALESCE(a.pid, ''), COALESCE(a.name, tc.name), 'composer', tc.position, ''
		FROM track_composer tc JOIN playable_item pi ON pi.id = tc.item_id LEFT JOIN artist a ON a.id = ` + findArtist("tc.match_key") + `
		WHERE ` + where + ` AND NOT EXISTS (SELECT 1 FROM item_contributor ic WHERE ic.item_id = tc.item_id AND ic.role = 'composer')
		ORDER BY item, role, position`
}

// eachCredit hands each the rows of creditsSelect, an artist two names of a composer text file under
// once.
func eachCredit(ctx context.Context, q queryer, stmt string, args []any, each func(item model.PID, c model.Contributor) error) error {
	var last model.PID
	var composers []model.PID
	return queryEach(ctx, q, stmt, args, func(scan func(...any) error) error {
		var id int64
		var item model.PID
		var c model.Contributor
		if err := scan(&id, &item, &c.ArtistPID, &c.Name, &c.Role, &c.Position, &c.Instruments); err != nil {
			return err
		}
		if item != last {
			last, composers = item, composers[:0]
		}
		if c.Role == model.RoleComposer && c.ArtistPID != "" {
			if slices.Contains(composers, c.ArtistPID) {
				return nil
			}
			composers = append(composers, c.ArtistPID)
		}
		return each(item, c)
	})
}

// ItemCredits returns an item's contributors across every role, in role then credited
// order.
func (s *Store) ItemCredits(ctx context.Context, itemPID model.PID) ([]model.Contributor, error) {
	const op = "store.ItemCredits"
	var out []model.Contributor
	err := eachCredit(ctx, s.rdb(), creditsSelect("pi.pid = ?"), []any{string(itemPID), string(itemPID)}, func(_ model.PID, c model.Contributor) error {
		out = append(out, c)
		return nil
	})
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}
