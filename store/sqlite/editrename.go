package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file holds the batch-level rename pre-pass inside the edit transaction. It
// detects "every member of an entity moves at once to one new key" and rewrites the
// entity chain in place, so the entity keeps its id, pid, curation, art, play state,
// and enrichment marker instead of ghosting while a fresh row takes its members. On a
// key collision (the rename lands on a key another row already owns) an album, and any
// entity whose own rename it is, auto-merges into the incumbent through mergeEntityTx:
// incumbent survives with its pid, locked-wins curation, survivor-wins art, star fold,
// loser OpDelete. An artist or a release group that an item or credit edit takes there is
// left as it is, without items, and has them back when the edit is undone (keepsArtistTx).
// Every condition failure falls back to today's split-and-ghost behavior. The pre-pass
// runs in chain order, artist stage, then release-group stage, then per-album
// groups; the first two are planned at batch level because one artist or release
// group can back several of the batch's albums. It writes entity rows only, never
// track rows, provenance, or item deltas; the merge branches write what
// mergeEntityTx always wrote.
//
// Books participate too. A book's author is an artist entity like a track credit, so
// an author edit is planned in the same artist stage and covered by the same
// all-references-move checks; the series above the book gets its own stage after it.
// A series carries no art, curation, or play state, so its rename preserves the pid
// and the deltas hanging off it and nothing else, and a taken series key merges into
// the incumbent.
//
// Durability: the rename is DB-only. It survives an unforced rescan (the entity block
// is gated on content change) and a forced rescan when the edited fields are locked
// (the CLI default); an unlocked forced rescan re-derives from tags and re-forks, the
// same contract as any DB edit. Tag write-back closes that gap.
//
// Identifiers: an enrichment-filled album.mbid or release_group.mbid column survives the
// rename untouched, which is right for the typo-fix premise. An artist is the exception
// when an item or credit edit renames it in place (mergeByItems): enrichment matched its id
// on the name the items left, so the id goes unless a hand set it (renameArtistTx). A genuine
// re-identification clears the entity mbid through `waxbin entity`, which is a different
// gesture with a different reach: it takes back the enrichment marker as well and re-keys
// the chain to the heuristic form a scan computes, so the members follow the row instead
// of staying pinned to the disowned id (entityedit.go).
//
// Swaps: when A renames onto B's key while B renames away in the same batch, A's
// group merges into B first and B's group then fails the all-members check (its count
// now includes A's members) and splits, so a swap can produce a merge-then-split, not
// just a plain split for the second group.
//
// A fallback that drains its album is not left to ghost. The per-item resolve behind the
// pre-pass runs the scan-side re-key reconciliation (scanreconcile.go), and an edit moves
// no file, so both keys name the folder the item still sits in and the drained row
// carries onto the new one with its pid and attachments. The swap's second group is not
// one of those: the merge left it holding the first group's members, so it never drains.

// renameMember is one pre-pass participant: the batch entry, the entity chain it
// currently sits on, and the chain its overlaid edit implies.
type renameMember struct {
	entry                                     editEntry
	curArtistID, curAlbumArtistID, curAlbumID int64
	tr                                        model.Track // loaded track with the participating fields overlaid
	was                                       filing      // how the track was filed before the edit
	keys                                      chainKeys   // the chain it implies overlaid
	moved                                     bool        // the edit gives the track other chain keys
	place                                     trackPlace  // where its album key finds its folder
	changed                                   []string    // the key fields the edit gives another value
	creditNames, albumNames                   []string    // the artists of the overlaid performing credit, and of the album artist
	creditPrimary                             string      // first of creditNames ("" for a cleared credit)
	anchorPrimary                             string      // primary of the overlaid anchor credit
	preAnchorPrimary                          string      // primary of the anchor before the overlay
	various                                   bool        // either of those is Various Artists by the compilation flag
}

// movesChain reports whether an edit gives any of an album's keying members other chain
// keys. One that gives none leaves the album and its group on the keys they have, and so does
// one of the artist where all the album has left is songs merged into it, whose folds follow, or
// songs held there that do not all go by its names.
func movesChain(group []*renameMember) bool {
	named := !slices.ContainsFunc(group, func(m *renameMember) bool { return !m.was.named })
	return (hasOwnSong(group) || named || changesField(group, "album")) &&
		slices.ContainsFunc(keyingMembers(group), func(m *renameMember) bool { return m.moved })
}

// coversAlbumTx reports whether a batch holds every track of an album. A deleted track is no
// part of its album (liveMembers) and is not waited for, unless every one is deleted, and neither is
// a guest (votingMembers). live is
// false for that album. The rename of an entity waits for none: of an album or a release group
// it names every track, and of an artist every one the album is keyed by, whatever a merge or a
// release id holds there besides.
func coversAlbumTx(ctx context.Context, tx *sql.Tx, albumID int64, group []*renameMember, basis mergeBasis) (covered, live bool, err error) {
	var all, left int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM track WHERE album_id = ?1),
		(SELECT COUNT(*) FROM track t `+votingMembers+` WHERE t.album_id = ?1)`, albumID).Scan(&all, &left); err != nil {
		return false, false, err
	}
	if left == 0 {
		return len(group) == all, false, nil
	}
	held := 0
	for _, m := range group {
		if len(m.place.path) > 0 {
			held++
		}
	}
	return held == left || basis != mergeByItems, true, nil
}

// hasOwnSong reports whether any of an album's members is there by more than a fold.
func hasOwnSong(group []*renameMember) bool {
	return slices.ContainsFunc(group, func(m *renameMember) bool { return !m.was.folded })
}

// keyingMembers are the members of an album whose keys say where it goes: those with a file,
// or all of them when none has one. A deleted track goes wherever the rest of its album does,
// which can all sit elsewhere than in the folder the album's key names. One that joined the
// album by a fold goes along too, unless they all did (staysFoldedTx): then those whose fold is
// the album's own key in another folder say, which an organize of part of it leaves so.
func keyingMembers(group []*renameMember) []*renameMember {
	some := func(of []*renameMember, keep func(m *renameMember) bool) []*renameMember {
		var out []*renameMember
		for _, m := range of {
			if keep(m) {
				out = append(out, m)
			}
		}
		if len(out) == 0 {
			return of
		}
		return out
	}
	filed := some(group, func(m *renameMember) bool { return len(m.place.path) > 0 })
	if !slices.ContainsFunc(filed, func(m *renameMember) bool { return !m.was.folded }) {
		return some(filed, func(m *renameMember) bool { return m.was.elsewhere })
	}
	return some(filed, func(m *renameMember) bool { return !m.was.folded })
}

// renamedAlbumKeyTx returns the one key an edit of a whole album takes it to, and whether its
// keying members agree on one: the key it has for an album keyed on its release id, which no
// name is part of.
func renamedAlbumKeyTx(ctx context.Context, tx *sql.Tx, albumID int64, group []*renameMember) (string, bool, error) {
	if group[0].was.identified {
		var key string
		err := tx.QueryRowContext(ctx, "SELECT match_key FROM album WHERE id = ?", albumID).Scan(&key)
		return key, err == nil, err
	}
	if !slices.ContainsFunc(group, func(m *renameMember) bool { return !m.was.held }) {
		// Songs somebody put there are found by that and not by the key, so where they agree on all but
		// the folder the first one's will do.
		_, agree, err := groupKeyTx(ctx, tx, group, func(k chainKeys) string { return k.group })
		return keyingMembers(group)[0].keys.album, agree, err
	}
	return groupKeyTx(ctx, tx, group, func(k chainKeys) string { return k.album })
}

// retitledOntoTx finds the album that the title an edit gives a whole album makes it one with:
// another that answers to its names now, or for an album keyed by them one keyed on a release
// id with songs of those names beside its own. Albums naming two releases stay two. An edit
// that gives only the songs merged into it another title has not retitled the album.
func retitledOntoTx(ctx context.Context, tx *sql.Tx, albumID int64, group []*renameMember) (model.PID, error) {
	if !changesField(keyingMembers(group), "album") {
		return "", nil
	}
	m := keyingMembers(group)[0]
	named, err := namedChainKeys(ctx, tx, m.tr, m.place)
	if err != nil || named.album == "" || !m.place.known() {
		return "", err
	}
	pid, err := keyHolderTx(ctx, tx, model.MergeAlbum, named.album, albumID)
	if err != nil {
		return "", err
	}
	if pid == "" && !m.was.identified {
		into, err := identifiedAlbumNamedTx(ctx, tx, named.album)
		if err != nil || into == nil || into.id == albumID {
			return "", err
		}
		pid = model.PID(into.pid)
	}
	if pid == "" {
		return "", nil
	}
	var here, there sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT mbid FROM album WHERE id = ?), (SELECT mbid FROM album WHERE pid = ?)", albumID, string(pid)).
		Scan(&here, &there); err != nil || mbidsConflict(here, there) {
		return "", err
	}
	return pid, nil
}

// albumStaysTx reports whether an item edit that gives an album's own songs other names leaves the album
// standing: for a song somebody put on it that the edit, of the items named, does not name, whatever the
// names, and where they are those of another album for any song put there, by this edit or before. The
// songs then go, or stay, one by one.
func albumStaysTx(ctx context.Context, tx *sql.Tx, albumID int64, group []*renameMember, named []int64, basis mergeBasis) (bool, error) {
	if basis != mergeByItems || !movesChain(group) && !changesField(group, "album") {
		return false, nil
	}
	// The title in another case is the same one, and respells the album.
	retitled := slices.ContainsFunc(group, func(m *renameMember) bool { return identity.TitleKey(m.tr.Album) != m.was.title })
	if movesChain(group) || retitled {
		if holds, err := holdsOthersTx(ctx, tx, albumID, named); err != nil {
			return false, err
		} else if holds {
			// Under the title they have, the ids in their files keep the songs there, and the album goes by
			// whatever else they are called.
			tied := false
			if !retitled {
				if tied, err = tiedTx(ctx, tx, albumID, group); err != nil {
					return false, err
				}
			}
			if !tied {
				return true, nil
			}
		}
	}
	if !slices.ContainsFunc(group, func(m *renameMember) bool { return m.entry.owns != 0 }) {
		if holds, err := holdsSongsTx(ctx, tx, albumID); err != nil || !holds {
			return false, err
		}
	}
	onto, err := retitledOntoTx(ctx, tx, albumID, group)
	if err != nil || onto != "" {
		return onto != "", err
	}
	key, uniform, err := renamedAlbumKeyTx(ctx, tx, albumID, group)
	if err != nil || !uniform || key == "" {
		return false, err
	}
	onto, err = keyHolderTx(ctx, tx, model.MergeAlbum, key, albumID)
	return onto != "", err
}

// tiedTx reports whether an edit takes none of the songs in group off the album their files' ids lead to.
func tiedTx(ctx context.Context, tx *sql.Tx, albumID int64, group []*renameMember) (bool, error) {
	for _, m := range group {
		if m.entry.album.Off {
			return false, nil
		}
		if led, err := albumByIDsTx(ctx, tx, m.was.stated, m.place); err != nil || led == nil || led.id != albumID {
			return false, err
		}
	}
	return true, nil
}

// leftToTx reports whether an album has no track but songs held on it, one of those the edit names, in
// group, goes by the album's title, and the edit gives none a place. It is renamed by them then, as an
// album is by its own songs. One whose own are in the trash waits for them, and a song under a title of
// its own is only called otherwise itself.
func leftToTx(ctx context.Context, tx *sql.Tx, albumID int64, group []*renameMember) (bool, error) {
	if slices.ContainsFunc(group, func(m *renameMember) bool { return m.entry.album.Named() }) {
		return false, nil
	}
	var title string
	var own bool
	if err := tx.QueryRowContext(ctx, "SELECT title, EXISTS(SELECT 1 FROM track WHERE album_id = album.id AND album_held = 0) FROM album WHERE id = ?", albumID).Scan(&title, &own); err != nil {
		return false, err
	}
	title = identity.TitleKey(title)
	return !own && slices.ContainsFunc(group, func(m *renameMember) bool { return m.was.title == title }), nil
}

// renamedGroupKeyTx returns the one key an edit of a whole album takes its release group, keyed
// on cur, to, and whether its keying members agree on one. The songs a release id holds together
// may name different artists: the group goes with those it is keyed by, and stays where the
// edit has none of them.
func renamedGroupKeyTx(ctx context.Context, tx *sql.Tx, cur string, group []*renameMember) (string, bool, error) {
	if !group[0].was.identified {
		return groupKeyTx(ctx, tx, group, func(k chainKeys) string { return k.group })
	}
	for _, m := range group {
		if _, keyed, err := oneKeyTx(ctx, tx, []string{m.was.group, cur}); err != nil {
			return "", false, err
		} else if keyed {
			return m.keys.group, true, nil
		}
	}
	return cur, true, nil
}

// groupKeyTx returns the one key an album's keying members compute, and whether they agree
// on one (oneKeyTx). key picks which.
func groupKeyTx(ctx context.Context, tx *sql.Tx, group []*renameMember, key func(chainKeys) string) (string, bool, error) {
	var keys []string
	for _, m := range keyingMembers(group) {
		keys = append(keys, key(m.keys))
	}
	return oneKeyTx(ctx, tx, keys)
}

// buildRenameMember loads one participant's scan-equivalent state (loadTrackForEditTx,
// after the mbid carryover and derived-credit reconstruction) and derives the chain
// keys its overlaid edit implies. Overlaying only the participating fields through
// applyTrackEdit keeps parse and split semantics identical to the apply loop.
func buildRenameMember(ctx context.Context, tx *sql.Tx, e editEntry, op string) (*renameMember, error) {
	cur, _, place, err := loadTrackForEditTx(ctx, tx, e.itemID)
	if err != nil {
		return nil, err
	}
	m := &renameMember{entry: e, tr: cur}
	var artistID, albumArtistID, albumID sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT artist_id, album_artist_id, album_id FROM track WHERE item_id=?", e.itemID).
		Scan(&artistID, &albumArtistID, &albumID); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	m.curArtistID, m.curAlbumArtistID, m.curAlbumID = artistID.Int64, albumArtistID.Int64, albumID.Int64
	m.place = place
	if m.was, err = filingTx(ctx, tx, e.itemID, cur, place); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	m.various = ofVariousArtists(cur)
	if pres, _ := albumCredit(cur, nil); len(pres) > 0 {
		m.preAnchorPrimary = pres[0]
	}
	for _, f := range e.fields {
		if !editKeyFields[f] {
			continue
		}
		changed, err := e.overlayTrack(&m.tr, f, op)
		if err != nil {
			return nil, err
		}
		if changed {
			m.changed = append(m.changed, f)
		}
	}
	if e.filed != nil {
		e.filed.file(&m.tr)
	} else if as, err := ownAfterTx(ctx, tx, e.itemID, m.was.flagged, m.tr, place); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	} else {
		as.file(&m.tr)
	}
	if m.keys, err = albumChainKeys(ctx, tx, m.tr, place); err != nil {
		return nil, err
	}

	m.moved = !m.keys.same(m.was.chainKeys)

	// The credit primaries the artist stage compares, through the same creditNames
	// the apply loop's resolution uses. The edit path never carries file-stated
	// MusicBrainz artist ids (the track table does not persist them), so passing no
	// ids matches the apply loop exactly.
	m.creditNames, _ = creditNames(m.tr.Artist, m.tr.Artists, nil)
	if len(m.creditNames) > 0 {
		m.creditPrimary = m.creditNames[0]
	}
	m.various = m.various || ofVariousArtists(m.tr)
	anchors, _ := albumCredit(m.tr, nil)
	if len(anchors) > 0 {
		m.anchorPrimary = anchors[0]
	}
	if statesAlbumArtist(m.tr) {
		m.albumNames = anchors
	}
	return m, nil
}

// bookRenameMember is one book pre-pass participant: the batch entry, the author and
// series entities it currently sits on, and the overlaid book its edit implies.
type bookRenameMember struct {
	entry                    editEntry
	curAuthorID, curSeriesID int64
	b                        model.Book // loaded book with the participating fields overlaid
	authorPrimary            string     // primary of the overlaid author credit
	preAuthorPrimary         string     // and of the one the book held
	editsAuthor, editsSeries bool
	newSeries                string // the overlaid series name
}

// buildBookRenameMember loads one book participant through loadBookForEditTx, the same
// reader the apply loop uses, and overlays the participating fields through
// applyBookEdit so the split semantics match what the apply will resolve. Every credit
// field in the batch is overlaid, not just the key-bearing author: the fold-back guard
// reads them, and a batch can hand one name from the author to the narrator.
func buildBookRenameMember(ctx context.Context, tx *sql.Tx, e editEntry, op string) (*bookRenameMember, error) {
	cur, _, err := loadBookForEditTx(ctx, tx, e.itemID)
	if err != nil {
		return nil, err
	}
	m := &bookRenameMember{entry: e, b: cur}
	if len(cur.Authors) > 0 {
		m.preAuthorPrimary = cur.Authors[0]
	}
	var authorID, seriesID sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		"SELECT author_id, series_id FROM book WHERE item_id=?", e.itemID).
		Scan(&authorID, &seriesID); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	m.curAuthorID, m.curSeriesID = authorID.Int64, seriesID.Int64
	for _, f := range e.fields {
		if !bookKeyFields[f] && !bookCreditFields[f] {
			continue
		}
		if err := applyBookEdit(&m.b, f, e.norm[f], op); err != nil {
			return nil, err
		}
		if names := e.lists[f]; f == "author" && len(names) > 0 {
			// The credit path's list is authoritative, as it is for a track (overlayTrack).
			m.b.Authors = names
		}
	}
	m.editsAuthor = slices.Contains(e.fields, "author")
	m.editsSeries = slices.Contains(e.fields, "series")
	if len(m.b.Authors) > 0 {
		m.authorPrimary = m.b.Authors[0]
	}
	m.newSeries = m.b.Series
	return m, nil
}

// overlaidCredits returns every artist name the overlaid book credits, so the fold-back
// guard sees a name the batch moves from one credit to another.
func (m *bookRenameMember) overlaidCredits() []string {
	out := make([]string, 0, len(m.b.Authors)+len(m.b.Narrators))
	out = append(out, m.b.Authors...)
	return append(out, m.b.Narrators...)
}

// creditOverlayByItem is the display a credit batch would store for every role it
// rewrites, per item. A book member built from another entry in the same batch reads it
// so it sees the credits the batch leaves behind rather than the ones it is replacing.
//
// Joined with the separator the overlay's own split understands: applyBookEdit runs the
// value back through identity.SplitCredits, which never splits on a comma, so ", " would
// hand the member one bogus name made of two people.
func creditOverlayByItem(credits []creditEntry) map[int64]map[string]string {
	if len(credits) == 0 {
		return nil
	}
	out := map[int64]map[string]string{}
	for _, e := range credits {
		if out[e.itemID] == nil {
			out[e.itemID] = map[string]string{}
		}
		out[e.itemID][string(e.role)] = strings.Join(e.clean, "; ")
	}
	return out
}

// withCreditRiders copies an edit entry with the batch's other book credits on the same
// item added as fields, so the member built from it overlays them too. bookCreditFields
// is exactly the pair applyBookEdit can overlay; a translator or editor entry has no
// field to ride along on. The copy matters: the entry itself goes on to applyItemEditTx,
// which would otherwise write a scalar the credit surface is already writing.
func withCreditRiders(e editEntry, byItemRole map[int64]map[string]string) editEntry {
	roles := byItemRole[e.itemID]
	if len(roles) == 0 {
		return e
	}
	out := e
	out.fields = slices.Clone(e.fields)
	out.norm = maps.Clone(e.norm)
	for role, v := range roles {
		if !bookCreditFields[role] || slices.Contains(out.fields, role) {
			continue
		}
		out.fields = append(out.fields, role)
		out.norm[role] = v
	}
	// The riders come out of a map, so the sort pins their order.
	slices.Sort(out.fields)
	return out
}

// renameEntitiesForEditsTx runs the pre-pass over the batch: it builds the
// participants (track entries editing a chain-key field, book entries editing an
// author or series), groups the tracks by their current album, and renames or merges
// each whole-set group's chain. Groups execute in ascending album id with fresh
// per-group reads, so an earlier group's rename or merge is visible to later ones; a
// cross-rename swap inside one batch therefore falls back to split for the second
// group (documented above, not optimized).
//
// credits is the contributor-role half of the same batch, which only RenameEntity has:
// roles that back no entity-key column of their own, applied on the credit surface in the
// same transaction. It is nil on the ordinary item-edit path. The roles it carries also
// overlay the book members built here, for the reason renameArtistsForCreditsTx overlays
// its own: without it the fold-back guard reads a narrator list the batch is about to
// replace, still spelling the old name, and refuses a rename that is in fact covered.
//
// basis is what the caller stated (mergeBasis). With mergeAsAlias, an entity rename that
// locks, each rename folds the key it leaves, so a file arriving later under the old
// spelling joins the renamed entity: it says the entity is now called otherwise. An item or
// credit edit (mergeByItems) that happens to cover all of an entity's members renames it in
// place to keep its pid and curation, but it said what those items are, not that the old
// name is an alias, so it folds nothing and an artist leaves its identity behind
// (renameArtistTx).
//
// artist is the one RenameEntity was asked for at the artist rung, nil elsewhere.
func renameEntitiesForEditsTx(ctx context.Context, tx *sql.Tx, log logger, entries []editEntry,
	credits []creditEntry, artist *artistRename, basis mergeBasis, affected *affectedRollups, op string) error {
	byItemRole := creditOverlayByItem(credits)
	var members []*renameMember
	var books []*bookRenameMember
	for i, e := range entries {
		switch e.kind {
		case string(model.KindTrack):
			if e.filed == nil && !slices.ContainsFunc(e.fields, func(f string) bool { return editKeyFields[f] }) {
				continue
			}
			m, err := buildRenameMember(ctx, tx, e, op)
			if err != nil {
				return err
			}
			entries[i].was = &m.was
			members = append(members, m)
		case string(model.KindBook):
			if !slices.ContainsFunc(e.fields, func(f string) bool { return bookKeyFields[f] }) {
				continue
			}
			m, err := buildBookRenameMember(ctx, tx, withCreditRiders(e, byItemRole), op)
			if err != nil {
				return err
			}
			books = append(books, m)
		}
	}
	var creditMembers []*creditRenameMember
	for _, e := range credits {
		m, err := buildCreditRenameMember(ctx, tx, e, op)
		if err != nil {
			return err
		}
		creditMembers = append(creditMembers, m)
	}
	if len(members) == 0 && len(books) == 0 && len(creditMembers) == 0 && artist == nil {
		return nil
	}

	groups, guests := map[int64][]*renameMember{}, map[int64][]*renameMember{}
	for _, m := range members {
		of := groups
		if m.was.held && basis == mergeByItems {
			of = guests
		}
		if m.curAlbumID != 0 {
			of[m.curAlbumID] = append(of[m.curAlbumID], m)
		}
	}
	// What an item edit gives a track held on an album is none of the album's, unless it has no others.
	for id, group := range guests {
		if left, err := leftToTx(ctx, tx, id, group); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		} else if left {
			groups[id] = group
		}
	}
	// Chain order artist -> release_group -> album: the artist stage executes first, then
	// the release-group stage (batch-level, since one group can back several of the
	// batch's albums), then the album groups.
	// The series stage follows the artist stage, the book chain's own second rung.
	if err := renameArtistsForEditsTx(ctx, tx, members, books, creditMembers, artist, basis, affected, op); err != nil {
		return err
	}
	if err := renameSeriesForEditsTx(ctx, tx, books, basis, op); err != nil {
		return err
	}
	all, off := itemsOf(entries), itemsOf(takenOff(entries))
	if len(entries) > 0 && entries[0].filed != nil {
		all = entries[0].named
	}
	for id, group := range groups {
		// An album stays with a song the edit names where the one leaving is taken off it.
		named := all
		if slices.ContainsFunc(group, func(m *renameMember) bool { return m.entry.album.Off }) {
			named = off
		}
		if apart, err := albumStaysTx(ctx, tx, id, group, named, basis); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		} else if apart {
			delete(groups, id)
		}
	}
	if err := renameReleaseGroupsForEditsTx(ctx, tx, groups, basis, op); err != nil {
		return err
	}
	ids := make([]int64, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := renameAlbumChainTx(ctx, tx, log, id, groups[id], basis, affected, op); err != nil {
			return err
		}
	}
	return nil
}

// creditRenameMember is one contributor-role participant in the artist stage: a batch
// credit entry on a role that backs no entity-key column of its own. It carries the
// artist the role credits now and the single name the entry moves it to. That is a pair
// only when exactly one artist holds the role and the entry names exactly one
// replacement: several holders collapsing onto one name is not a rename, and the query
// behind the holders has no order, so nothing could say which of them the pair meant.
type creditRenameMember struct {
	itemID  int64
	role    model.ContributorRole
	priorID int64    // the artist the role credits now, 0 when no pair can form
	target  string   // the name the pair moves it to
	names   []string // every name the entry credits, which the fold-back guard reads
}

// buildCreditRenameMember reads the artists a contributor role credits now and forms
// the entry's rename pair under the cardinality rule above.
func buildCreditRenameMember(ctx context.Context, tx *sql.Tx, e creditEntry, op string) (*creditRenameMember, error) {
	m := &creditRenameMember{itemID: e.itemID, role: e.role, names: namesOf(e.role, e.clean)}
	// A rename states its own pair, so a role two artists share still moves. The
	// cardinality rule below exists because a user-supplied batch names no one artist,
	// which is not a question the rename has to leave open.
	if e.renamePriorID != 0 {
		m.priorID, m.target = e.renamePriorID, e.renameTarget
		return m, nil
	}
	prior, err := contributorArtistIDsForRole(ctx, tx, e.itemID, e.role)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if len(prior) == 1 && len(m.names) == 1 {
		m.priorID, m.target = prior[0], m.names[0]
	}
	return m, nil
}

// renameArtistsForCreditsTx runs the artist stage of the pre-pass over a batch of
// credit entries. The chain stages are absent: applying an entry a track's album is filed
// under files the track again (refileTrackTx), and an album its last track leaves is
// carried to the new key there. The album group is still collected for a track, since the
// artist coverage check reads it to decide whether a release group's own credit moved.
//
// Only the roles backing an entity-key column build a chain member (a track's artist and
// album artist, a book's author), and a track's two make one member between them, so no
// item ever writes two values into the stage's per-item maps. Every other role
// becomes a creditRenameMember, whose target is keyed by the (item, role) pair instead.
func renameArtistsForCreditsTx(ctx context.Context, tx *sql.Tx, entries []creditEntry, affected *affectedRollups, op string) error {
	byItemRole := creditOverlayByItem(entries)

	var members []*renameMember
	var books []*bookRenameMember
	var credits []*creditRenameMember
	var tracks []*editEntry
	byTrack := map[int64]*editEntry{}
	for _, e := range entries {
		renameField, keyed := creditRenameField(e.role)
		if !keyed {
			m, err := buildCreditRenameMember(ctx, tx, e, op)
			if err != nil {
				return err
			}
			credits = append(credits, m)
			continue
		}
		entry := editEntry{
			pid: e.pid, itemID: e.itemID, kind: e.kind,
			fields: []string{renameField},
			norm:   map[string]string{renameField: identity.JoinCredits(e.clean)},
			lists:  map[string][]string{renameField: e.clean},
		}
		if e.kind == string(model.KindBook) {
			// The entry's own role is already the field it rides, so withCreditRiders adds
			// only the batch's other book credits on this item.
			m, err := buildBookRenameMember(ctx, tx, withCreditRiders(entry, byItemRole), op)
			if err != nil {
				return err
			}
			books = append(books, m)
			continue
		}
		if both := byTrack[e.itemID]; both != nil {
			both.fields = append(both.fields, renameField)
			maps.Copy(both.norm, entry.norm)
			maps.Copy(both.lists, entry.lists)
			continue
		}
		tracks = append(tracks, &entry)
		byTrack[e.itemID] = &entry
	}
	for _, entry := range tracks {
		m, err := buildRenameMember(ctx, tx, *entry, op)
		if err != nil {
			return err
		}
		members = append(members, m)
	}
	if len(members) == 0 && len(books) == 0 && len(credits) == 0 {
		return nil
	}

	return renameArtistsForEditsTx(ctx, tx, members, books, credits, nil, mergeByItems, affected, op)
}

// renameReleaseGroupsForEditsTx is the release-group stage of the pre-pass, planned
// at batch level because one release group can back several of the batch's album
// groups (a multi-disc set is one album row per folder, all under one group), and a
// per-group walk would have the first album fork the group off to a fresh pid before
// the second could show the whole set is moving. A release group is rewritten in
// place (or auto-merged into the incumbent on a key collision, where the edit is the
// group's own rename) only when every album
// under it that holds a track is a batch group whose every member moves at once to one
// uniform new RG key; a fully covered group whose key does not move (a case-only fold,
// or an mbid-keyed group) still gets its display title refreshed when every member
// edited the title to one value, since that title is the facet display and the
// MusicBrainz search text. Partial coverage falls through to renameAlbumChainTx's per-album
// fallback, which moves the covered album under a found-or-created group and leaves
// the old one with its remaining albums.
func renameReleaseGroupsForEditsTx(ctx context.Context, tx *sql.Tx, groups map[int64][]*renameMember, basis mergeBasis, op string) error {
	// Qualify each album group for RG purposes: the batch covers every track of the
	// album and every member computes one non-empty new RG key. Album-key uniformity
	// is deliberately not required: the folder is an album-key segment but not an RG
	// one, so a batch that renames an album whose members sit in different folders
	// still moves the group in place and only the album splits.
	type rgIntent struct {
		newRGKey    string
		moved       bool
		live        bool
		titleEdited bool // every member was sent newTitle
		retitled    bool // which is new to one of them
		newTitle    string
	}
	byRG := map[int64][]rgIntent{}
	for albumID, group := range groups {
		covered, live, err := coversAlbumTx(ctx, tx, albumID, group, basis)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !covered {
			continue
		}
		var rgID int64
		var cur string
		err = tx.QueryRowContext(ctx,
			"SELECT rg.id, rg.match_key FROM album al JOIN release_group rg ON rg.id = al.release_group_id WHERE al.id=?", albumID).Scan(&rgID, &cur)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		key, uniform, err := renamedGroupKeyTx(ctx, tx, cur, group)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !uniform || key == "" {
			continue
		}
		titleEdited, newTitle := uniformEditedValue(group, "album", func(m *renameMember) string { return m.tr.Album })
		byRG[rgID] = append(byRG[rgID], rgIntent{key, movesChain(group), live, titleEdited, changesField(group, "album"), newTitle})
	}

	ids := make([]int64, 0, len(byRG))
	for id := range byRG {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, rgID := range ids {
		intents := byRG[rgID]
		// An edition deleted whole says nothing of where the group goes while another stands,
		// in the batch or out of it.
		var standing []rgIntent
		for _, it := range intents {
			if it.live {
				standing = append(standing, it)
			}
		}
		members := ""
		if len(standing) > 0 {
			intents, members = standing, liveMembers
		}
		groupKeys := make([]string, len(intents))
		for i, it := range intents {
			groupKeys[i] = it.newRGKey
		}
		newKey, agree, err := oneKeyTx(ctx, tx, groupKeys)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !agree {
			continue
		}
		// Full coverage: every album under the group is one of the qualified groups. An album
		// left with no tracks has nothing to carry a rename, so it stays under the group for
		// the orphan sweep rather than holding the group back.
		var rgAlbums int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM album al WHERE al.release_group_id=?
			AND EXISTS (SELECT 1 FROM track t `+members+` WHERE t.album_id = al.id)`, rgID).Scan(&rgAlbums); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if rgAlbums != len(intents) {
			continue
		}
		var curKey, pid, curTitle string
		err = tx.QueryRowContext(ctx,
			"SELECT match_key, pid, title FROM release_group WHERE id=?", rgID).Scan(&curKey, &pid, &curTitle)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !slices.ContainsFunc(intents, func(it rgIntent) bool { return it.moved }) {
			newKey = curKey
		}
		titleEdited, retitled := true, false
		newTitle := intents[0].newTitle
		for _, it := range intents {
			if !it.titleEdited || it.newTitle != newTitle {
				titleEdited = false
				break
			}
			retitled = retitled || it.retitled
		}
		titleEdited = titleEdited && takesDisplay(curTitle, newTitle, retitled, basis)
		if newKey == curKey {
			// The key does not move (a case-only fold, or an mbid-keyed group):
			// refresh the display title alone. No marker delete here, matching the
			// artist step: a rename that folds to the same key is not new search
			// evidence.
			if titleEdited && newTitle != curTitle {
				if _, err := tx.ExecContext(ctx,
					"UPDATE release_group SET title=? WHERE id=?", newTitle, rgID); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				if err := refreshEntitySortKeyTx(ctx, tx, model.MergeReleaseGroup, rgID); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				if err := appendChange(ctx, tx, "release_group", model.PID(pid), model.OpUpdate); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
			continue
		}
		incPID, err := keyHolderTx(ctx, tx, model.MergeReleaseGroup, newKey, rgID)
		if err == nil && incPID != "" && basis == mergeByItems {
			// The group that has the key joins this one where it has no track, no person marked it and no edit
			// took its albums, or where this one goes home.
			var way bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM release_group h WHERE h.pid = ?1 AND h.match_key = ?2 AND (h.edited <> 'left' AND NOT "+
				groupHasTracks("h.id")+" AND NOT "+marked(model.MergeReleaseGroup, "h")+" OR "+goesHome(model.MergeReleaseGroup)+"))",
				string(incPID), newKey, rgID).Scan(&way); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if !way {
				// Left without an album it may go home by another name.
				key, err := standInTx(ctx, tx, model.MergeReleaseGroup, rgID, "match_key")
				if err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				if way = key != ""; way {
					newKey, titleEdited = key, true
					if err := tx.QueryRowContext(ctx, "SELECT pid, title FROM release_group WHERE match_key = ?", key).Scan(&incPID, &newTitle); err != nil {
						return waxerr.Wrap(waxerr.CodeIO, op, err)
					}
				}
			}
			if way {
				if _, err := mergeEntityTx(ctx, tx, model.MergeReleaseGroup, "release_group", model.PID(pid), incPID, mergeByEntity); err != nil {
					return err
				}
				incPID = ""
			}
		}
		switch {
		case err != nil:
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		case incPID != "" && basis == mergeByItems:
			// Taken, or folded into another group: the albums move under that one by one
			// (renameAlbumChainTx), and this one stays for an edit that gives them its names back.
			if err := appendChange(ctx, tx, "release_group", model.PID(pid), model.OpUpdate); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		case incPID != "":
			// Taken, or folded into another group: auto-merge into the incumbent, which
			// repoints every album.
			if _, err := mergeEntityTx(ctx, tx, model.MergeReleaseGroup, "release_group",
				incPID, model.PID(pid), basis); err != nil {
				return err
			}
		default:
			// Free: rewrite the row in place. The unmatched enrichment marker is
			// deleted so the rename re-queues an entity that never matched: RG
			// resolution text-searches by title plus artist, and a key move is new
			// evidence (the in-tree precedent is deriveAlbumsTx clearing the
			// unmatched album marker). Matched markers stay, they record real writes.
			// primary_artist_id is left alone; the per-item loop's on-hit adoption
			// corrects it when the credit moved.
			rgTitle := curTitle
			if titleEdited {
				rgTitle = newTitle
			}
			if _, err := tx.ExecContext(ctx,
				"UPDATE release_group SET title=?, match_key=? WHERE id=?", rgTitle, newKey, rgID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := renameFoldsTx(ctx, tx, model.MergeReleaseGroup, curKey, newKey, model.PID(pid), basis == mergeAsAlias, foldSpelling{name: curTitle}); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			_, err := tx.ExecContext(ctx, "DELETE FROM release_group_left WHERE release_group_id = ? AND key = ?", rgID, newKey)
			if err == nil && basis == mergeByItems {
				_, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO release_group_left(release_group_id, key) VALUES (?, ?)", rgID, curKey)
			}
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := refreshEntitySortKeyTx(ctx, tx, model.MergeReleaseGroup, rgID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := appendChange(ctx, tx, "release_group", model.PID(pid), model.OpUpdate); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := clearUnmatchedEntityMarkerTx(ctx, tx, model.EnrichReleaseGroupType, rgID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			// The group-art backfill keys on the title, so a key move is new evidence for
			// it whether or not the group carries an mbid, and its marker is permanent.
			if err := deleteArtBackfillMarkerTx(ctx, tx, model.ArtReleaseGroup, rgID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
	}
	return nil
}

// renameArtistsForEditsTx is the artist stage of the pre-pass. An old artist entity
// renames in place, is left as it is for another who has the name (keepsArtistTx), or by a
// rename of its own auto-merges into that one, only when every reference to it
// moves at once to one uniform target primary name: the pairs come from the artist
// edits (via artist_id), from anchor moves (via album_artist_id where the overlaid
// anchor primary differs from the entity's spelling), from book author edits (via
// book.author_id), and from a credit batch's contributor-role entries (via the artist
// the role credits now), and the coverage checks below require every reference the
// catalog holds to be part of the move, but for credits for work behind tracks of an
// artist who has items of their own. Any failure falls back to today's split-and-ghost
// behavior for that artist.
//
// asked is the artist a RenameEntity names, whose name it states, and then the only one the
// stage moves: the texts it rewrites go on spelling the artists beside it their files' way.
func renameArtistsForEditsTx(ctx context.Context, tx *sql.Tx, members []*renameMember, books []*bookRenameMember, credits []*creditRenameMember, asked *artistRename, basis mergeBasis, affected *affectedRollups, op string) error {
	type artistRow struct {
		name, matchKey, pid string
	}
	cache := map[int64]artistRow{}
	artistOf := func(id int64) (artistRow, error) {
		if r, ok := cache[id]; ok {
			return r, nil
		}
		var r artistRow
		err := tx.QueryRowContext(ctx,
			"SELECT name, match_key, pid FROM artist WHERE id=?", id).Scan(&r.name, &r.matchKey, &r.pid)
		if err == nil {
			cache[id] = r
		}
		return r, err
	}

	// One uniform target name per old artist; a conflicting pair blocks the artist.
	targets := map[int64]string{}
	blocked := map[int64]bool{}
	given := map[string]map[int64]bool{} // the artists the batch gives a name, by its key
	giveName := func(id int64, n string) {
		key := identity.NameKey(n)
		if given[key] == nil {
			given[key] = map[int64]bool{}
		}
		given[key][id] = true
	}
	aim := func(id int64, n string) {
		if cur, ok := targets[id]; ok {
			if cur != n {
				blocked[id] = true
			}
			return
		}
		targets[id] = n
	}
	addPair := func(id int64, n string) {
		if id != 0 {
			giveName(id, n)
			aim(id, n)
		}
	}
	for _, m := range members {
		performer := false // the track's artist is given a name
		// An artist sent back as it stands moves nobody, though it may spell the row's name
		// better (takesDisplay). It still says who the track is credited to, which the
		// coverage below reads.
		if slices.Contains(m.entry.fields, "artist") && m.curArtistID != 0 {
			r, err := artistOf(m.curArtistID)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if takesDisplay(r.name, m.creditPrimary, slices.Contains(m.changed, "artist"), basis) {
				addPair(m.curArtistID, m.creditPrimary)
				performer = true
			}
		}
		// An anchor pair fires only when the edit actually moved the anchor, never
		// on drift between the denormalized column and the entity's own spelling: a
		// merge leaves columns spelling the loser's name, and without this gate a
		// whole-set edit of another keying field (an album retitle) would rename the
		// surviving entity back to the column value through the vacuously-passing
		// coverage checks.
		// Nor does one fire for the compilation flag, which says whose album a track is on and
		// nothing about the artist it was filed under.
		if m.curAlbumArtistID == 0 || m.anchorPrimary == m.preAnchorPrimary || m.various {
			continue
		}
		// A track given one name for its artist and for another's album is the artist's to rename, and
		// the album artist stays as they are. Given both back, it says by its artist who the row was.
		if performer && m.curArtistID != m.curAlbumArtistID && identity.NameKey(m.anchorPrimary) == identity.NameKey(m.creditPrimary) {
			aim(m.curAlbumArtistID, m.anchorPrimary)
			continue
		}
		if performer && m.curArtistID == m.curAlbumArtistID && m.anchorPrimary != m.creditPrimary {
			if home, err := leftNameTx(ctx, tx, m.curArtistID, m.creditPrimary); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			} else if home {
				continue
			}
		}
		addPair(m.curAlbumArtistID, m.anchorPrimary)
	}
	for _, m := range books {
		// An author left as they stand is not renamed by an edit of the one beside them.
		if m.editsAuthor && m.authorPrimary != m.preAuthorPrimary {
			addPair(m.curAuthorID, m.authorPrimary)
		}
	}
	for _, m := range credits {
		// Whom the items are by says who an artist is, whatever else the batch credits them with.
		if _, moves := targets[m.priorID]; moves && isCrewRole(m.role) {
			continue
		}
		addPair(m.priorID, m.target)
	}
	if asked != nil {
		targets, blocked = map[int64]string{asked.id: asked.name}, nil
	}
	if len(targets) == 0 {
		return nil
	}

	// Per-item targets for the coverage checks, and each album group's current RG
	// with its uniform anchor target for the release_group reference check.
	editArtistTarget := map[int64]string{}
	editArtistNames := map[int64][]string{}
	anchorTarget := map[int64]string{}
	albumNames := map[int64][]string{}
	for _, m := range members {
		anchorTarget[m.entry.itemID], albumNames[m.entry.itemID] = m.anchorPrimary, m.albumNames
		if slices.Contains(m.entry.fields, "artist") {
			editArtistTarget[m.entry.itemID] = m.creditPrimary
			editArtistNames[m.entry.itemID] = m.creditNames
		}
	}
	bookAuthorTarget := map[int64]string{}
	bookAuthorNames := map[int64][]string{}
	for _, m := range books {
		if m.editsAuthor {
			bookAuthorTarget[m.entry.itemID] = m.authorPrimary
			bookAuthorNames[m.entry.itemID] = m.b.Authors
		}
	}
	// Contributor-role targets are keyed by the pair, since an item can be in the batch
	// under two roles. Only a formed pair covers: an entry the cardinality rule refused
	// names no single successor, so its credit rows block instead.
	creditTarget := map[itemRoleKey]string{}
	for _, m := range credits {
		if m.priorID != 0 {
			creditTarget[itemRoleKey{m.itemID, string(m.role)}] = m.target
		}
	}
	scope := artistRenameScope{
		members: members, books: books, credits: credits,
		editArtistTarget: editArtistTarget, editArtistNames: editArtistNames,
		anchorTarget: anchorTarget, albumNames: albumNames,
		bookAuthorTarget: bookAuthorTarget, bookAuthorNames: bookAuthorNames,
		creditTarget: creditTarget, whole: asked != nil,
	}
	ids := make([]int64, 0, len(targets))
	for id := range targets {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		n := targets[id]
		if blocked[id] || identity.NameKey(n) == "" {
			continue
		}
		delete(cache, id) // an artist renamed ahead of this one may have taken it in
		r, err := artistOf(id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		ok, behind, err := artistRenameCoveredTx(ctx, tx, id, n, r.matchKey, scope)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !ok {
			continue
		}
		if key := identity.NameKey(n); basis == mergeByItems && key != r.matchKey {
			several := false
			for other := range given[key] {
				o, err := artistOf(other)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				several = several || other != id && o.matchKey != key
			}
			keeps, err := keepsArtistTx(ctx, tx, id, key, r.pid, several)
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if keeps {
				if n, err = standInTx(ctx, tx, model.MergeArtist, id, "name"); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
				if n == "" {
					if err := appendChange(ctx, tx, "artist", model.PID(r.pid), model.OpUpdate); err != nil {
						return waxerr.Wrap(waxerr.CodeIO, op, err)
					}
					continue
				}
			}
		}
		parked, err := parkCreditsTx(ctx, tx, id, behind)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := renameArtistTx(ctx, tx, id, r.name, r.matchKey, r.pid, n, basis, affected, op); err != nil {
			return err
		}
		if err := unparkCreditsTx(ctx, tx, r.name, parked, affected); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return nil
}

// artistRenameScope is the batch view the artist coverage checks read: the
// participants and the per-item target names their overlaid edits imply.
type artistRenameScope struct {
	members          []*renameMember
	books            []*bookRenameMember
	credits          []*creditRenameMember
	editArtistTarget map[int64]string       // item -> overlaid performing-credit primary
	editArtistNames  map[int64][]string     // item -> every name the overlaid performing credit holds
	anchorTarget     map[int64]string       // item -> overlaid release-group anchor primary
	albumNames       map[int64][]string     // item -> every name the overlaid album artist holds
	bookAuthorTarget map[int64]string       // book item -> overlaid author primary
	bookAuthorNames  map[int64][]string     // book item -> every name the overlaid author credit holds
	creditTarget     map[itemRoleKey]string // (item, contributor role) -> the name the pair moves it to
	whole            bool                   // the artist is renamed, and not some of its items credited to another
}

// artistRenameCoveredTx runs the all-references-move checks for one artist rename
// candidate. Every failure means split, never an error.
//
// What an artist is credited with for work behind tracks holds nobody back who has items of their
// own, on the edited items or on others: most singers wrote or played on something, and every item
// by them moving is what a rename is. A credit the edit leaves spelling the old name is returned,
// for the caller to give to whoever has that name then. It does hold an artist no item is by, where
// one such credit is as good as another.
func artistRenameCoveredTx(ctx context.Context, tx *sql.Tx, id int64, n, curKey string, sc artistRenameScope) (covered bool, behind []contributorRef, err error) {
	moves, held := identity.NameKey(n) != curKey, false
	// A new credit that still names this artist keeps it referenced while its
	// curation would move to the new spelling (the "Beta feat. Alpha" case), so a
	// genuine key move requires no member folding a name back onto it, on either the
	// track or the book side. A same-key respelling deliberately keeps every
	// reference.
	if moves {
		for _, m := range sc.members {
			for _, nm := range slices.Concat(m.creditNames, m.albumNames) {
				if identity.NameKey(nm) == curKey {
					return false, nil, nil
				}
			}
		}
		for _, m := range sc.books {
			for _, nm := range m.overlaidCredits() {
				if identity.NameKey(nm) == curKey {
					return false, nil, nil
				}
			}
		}
		for _, m := range sc.credits {
			for _, nm := range m.names {
				if identity.NameKey(nm) != curKey {
					continue
				}
				if !isCrewRole(m.role) {
					return false, nil, nil
				}
				held = true
			}
		}
	}
	// Every performing-credit reference is a participant editing artist to n.
	trackRefs, err := queryInt64sTx(ctx, tx, "SELECT item_id FROM track WHERE artist_id=?", id)
	if err != nil {
		return false, nil, err
	}
	for _, itemID := range trackRefs {
		if sc.editArtistTarget[itemID] != n {
			return false, nil, nil
		}
	}
	// A song by this artist that is left stating no album artist, as undoing a review leaves one,
	// gives up its album artist credit. Where that named somebody else, the row is theirs.
	unstated := func(itemID int64) bool {
		return len(sc.albumNames[itemID]) == 0 && slices.Contains(trackRefs, itemID)
	}
	// Nor does such a song say anything of an artist who goes home by it: the album artist it names
	// then is who it named before both took one name.
	home := false
	if moves && !sc.whole {
		if home, err = leftNameTx(ctx, tx, id, n); err != nil {
			return false, nil, err
		}
	}
	another := func(itemID int64) bool { return home && slices.Contains(trackRefs, itemID) }
	// Every anchor reference is a participant whose overlaid anchor primary is n
	// (an unedited album_artist naming the old spelling blocks here). A compilation's track that
	// states no album artist spells the name nowhere, so a rename of the artist has nothing to
	// write there, and the artist takes it along. One that goes back under Various Artists by its
	// flag has nothing left to say of the artist either. Nor has one on the artist's flagged best-of whose
	// credit goes on from the artist's name.
	anchorRefs, err := queryInt64sTx(ctx, tx, "SELECT t.item_id FROM track t WHERE t.album_artist_id = ? AND NOT (? AND "+filedByFlag("t")+
		") AND NOT (t.own_compilation = 1 AND t.artist_id IS NOT t.album_artist_id)", id, sc.whole)
	if err != nil {
		return false, nil, err
	}
	for _, itemID := range anchorRefs {
		if t := sc.anchorTarget[itemID]; t != n && !(t == identity.VariousArtists && unstated(itemID)) && !another(itemID) {
			return false, nil, nil
		}
	}
	// Every book whose primary author is this artist is a participant editing author
	// to n, through the field or the credit. A book outside the batch, or one editing only
	// its series, blocks.
	bookRefs, err := queryInt64sTx(ctx, tx, "SELECT item_id FROM book WHERE author_id=?", id)
	if err != nil {
		return false, nil, err
	}
	for _, itemID := range bookRefs {
		if sc.bookAuthorTarget[itemID] != n && sc.creditTarget[itemRoleKey{itemID, string(model.RoleAuthor)}] != n {
			return false, nil, nil
		}
	}
	// Contributor rows: a credit covers only when the batch rewrites that exact slot to
	// this name. A performing or album credit on a batch track and an author credit on a
	// batch book are rewritten as a whole field, so the reference moves wherever the artist
	// sits in the new list, primary or not; the check is membership in the overlaid names. Every
	// other role needs a credit-batch entry moving that (item, role) pair, and there the
	// compare is against the pair's single target: membership alone would let a credit row
	// belonging to an item renaming elsewhere pass, and the file behind it still spells the
	// old name, so the next content-changing rescan would fork it straight back while the
	// renamed entity kept curation describing nobody. One not covered so blocks, on an item
	// outside the batch too, unless it is for work behind a track (see above).
	credits, err := contributorRefsTx(ctx, tx, id)
	if err != nil {
		return false, nil, err
	}
	by := len(trackRefs)+len(anchorRefs)+len(bookRefs) > 0
	for _, c := range credits {
		var covered bool
		role := model.ContributorRole(c.role)
		by = by || !isCrewRole(role)
		switch role {
		case model.RoleArtist:
			covered = slices.Contains(sc.editArtistNames[c.itemID], n)
		case model.RoleAlbumArtist:
			covered = slices.Contains(sc.albumNames[c.itemID], n) || unstated(c.itemID) || another(c.itemID)
		case model.RoleAuthor:
			covered = slices.Contains(sc.bookAuthorNames[c.itemID], n) || sc.creditTarget[itemRoleKey(c)] == n
		default:
			covered = sc.creditTarget[itemRoleKey(c)] == n
		}
		switch {
		case covered:
		case !isCrewRole(role):
			return false, nil, nil
		default:
			held = true
			// A respelling leaves the credit where it is, and one the batch gives to others goes with it.
			goes := func(m *creditRenameMember) bool {
				return m.itemID == c.itemID && m.role == role &&
					!slices.ContainsFunc(m.names, func(nm string) bool { return identity.NameKey(nm) == curKey })
			}
			if moves && !slices.ContainsFunc(sc.credits, goes) {
				behind = append(behind, c)
			}
		}
	}
	if held && !by {
		return false, nil, nil
	}
	// A release group's artist is the one most of its tracks are filed under
	// (settleGroupArtistsTx), so one pointing at this artist goes with those tracks, each
	// checked above, to the row renamed or merged. One that none of its tracks is filed under
	// is a reference nothing in the batch moves. A group with no track left under it anchors
	// nothing, and goes on pointing at this row until the orphan sweep.
	var stray bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM release_group rg WHERE rg.primary_artist_id = ?1
		AND EXISTS (SELECT 1 FROM album al JOIN track t ON t.album_id = al.id WHERE al.release_group_id = rg.id)
		AND NOT EXISTS (SELECT 1 FROM album al JOIN track t ON t.album_id = al.id
			WHERE al.release_group_id = rg.id AND t.album_artist_id = ?1))`, id).Scan(&stray)
	return !stray, behind, err
}

// contributorRef is one credit row naming an artist: the item it sits on and the role
// it was credited under.
type contributorRef struct {
	itemID int64
	role   string
}

// contributorRefsTx collects an artist's credit rows, draining and closing its cursor
// before returning so the caller can keep querying the same single-connection
// transaction.
func contributorRefsTx(ctx context.Context, tx *sql.Tx, artistID int64) ([]contributorRef, error) {
	// Ordered for the same reason the field half sorts its targets: a rename derives its
	// credit entries from this, and an unordered walk would name a different item in the
	// refusal, the write-back fan-out, and the report from one run to the next.
	rows, err := tx.QueryContext(ctx,
		"SELECT item_id, role FROM item_contributor WHERE artist_id=? ORDER BY item_id, role", artistID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contributorRef
	for rows.Next() {
		var c contributorRef
		if err := rows.Scan(&c.itemID, &c.role); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// leftNameTx reports whether an edit of its items has taken an artist from name before.
func leftNameTx(ctx context.Context, tx *sql.Tx, id int64, name string) (left bool, err error) {
	err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM artist_left WHERE artist_id = ? AND key = ?)", id, identity.NameKey(name)).Scan(&left)
	return left, err
}

// keepsArtistTx reports whether an item or credit edit that gives every item by an artist to the name of
// newKey leaves the artist as it is, without them, for the items to be credited back to. It renames the
// artist in place where the name is one of its own (a fold), or nobody's and given to no other artist
// by the batch (several), or its holder gives way (givesWayTx).
func keepsArtistTx(ctx context.Context, tx *sql.Tx, id int64, newKey, pid string, several bool) (bool, error) {
	var own bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM entity_fold WHERE entity_type = 'artist' AND key = ? AND entity_pid = ?)",
		newKey, pid).Scan(&own); err != nil || own || several {
		return !own && several, err
	}
	holder, err := keyHolderTx(ctx, tx, model.MergeArtist, newKey, id)
	if err != nil || holder == "" {
		return false, err
	}
	way, _, err := givesWayTx(ctx, tx, id, newKey, holder, mergeByItems)
	return !way, err
}

// givesWayTx reports whether the artist holding the name that all of an artist's items are given joins that
// artist, who has the name from then on, and how the holder is spelled. One who has it by credits for
// work behind tracks alone does, where the artist renamed has items of their own: a song's lyricist is
// no reason for its singer to lose their pid. An edit of the items (mergeByItems) leaves one of those
// standing who has a star, an id, a picture or a value of their own. It takes in one with no credit at all
// that no person marked, as a retag or an edit undone leaves it, and the artist who left the name by an
// edit (goesHome). One whose own items an edit took stays for them to come back to.
func givesWayTx(ctx context.Context, tx *sql.Tx, id int64, newKey string, holder model.PID, basis mergeBasis) (way bool, spelled string, err error) {
	const credited = "EXISTS (SELECT 1 FROM item_contributor hc WHERE hc.artist_id = h.id)"
	rule := credited + " AND " + itemsBy("?3")
	if basis == mergeByItems {
		rule = "h.edited <> 'left' AND (" + rule + " AND " + bareArtist("h") + " OR NOT " + credited + " AND NOT " + marked(model.MergeArtist, "h") + ")"
	}
	rule = "NOT " + itemsBy("h.id") + " AND " + rule
	if basis == mergeByItems {
		rule += " OR " + goesHome(model.MergeArtist)
	}
	err = tx.QueryRowContext(ctx, "SELECT h.name FROM artist h WHERE h.pid = ?1 AND h.match_key = ?2 AND ("+rule+")", string(holder), newKey, id).Scan(&spelled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	return err == nil, spelled, err
}

// leftNames is the table of the names that edits took an entity of type et from, l, and its column for that.
func leftNames(et model.MergeEntity) (table, id string) {
	return string(et) + "_left l", "l." + string(et) + "_id"
}

// goesHome is true where the artist or release group ?3 left the key ?2 by an edit of its items and h, who
// has it now, is to join it there: one made for the first of them to come back, and where a person marked
// ?3 any that nobody marked.
func goesHome(et model.MergeEntity) string {
	table, id := leftNames(et)
	return "(EXISTS (SELECT 1 FROM " + table + " JOIN " + string(et) + " a ON a.id = " + id + " WHERE a.id = ?3 AND l.key = ?2 AND (l.stand_in = h.id OR " +
		marked(et, "a") + ")) AND NOT " + marked(et, "h") + ")"
}

// standInTx finds what an artist or a release group that an edit leaves without items goes home to: a name
// it left by an earlier one, which has been given back to some of its items since, where nobody marked who
// was made for it then. It is named as column has it, "" for none.
func standInTx(ctx context.Context, tx *sql.Tx, et model.MergeEntity, id int64, column string) (name string, err error) {
	table, of := leftNames(et)
	has := itemsBy("h.id")
	if et == model.MergeReleaseGroup {
		has = groupHasTracks("h.id")
	}
	err = tx.QueryRowContext(ctx, "SELECT h."+column+" FROM "+table+" JOIN "+string(et)+" h ON h.id = l.stand_in AND h.match_key = l.key WHERE "+of+" = ? AND "+has+
		" AND NOT "+marked(et, "h")+" ORDER BY h.id DESC LIMIT 1", id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return name, err
}

// heldItems is, for each of the items of a batch, an artist that it credits or the release group it is in.
type heldItems map[model.MergeEntity][][2]int64

// heldItemsTx reads what the items of an edit are of, ahead of it.
func heldItemsTx(ctx context.Context, tx *sql.Tx, items []int64) (heldItems, error) {
	out := heldItems{}
	for et, q := range map[model.MergeEntity]string{
		model.MergeArtist:       "SELECT DISTINCT item_id, artist_id FROM item_contributor WHERE item_id IN " + inArray,
		model.MergeReleaseGroup: "SELECT t.item_id, al.release_group_id FROM track t JOIN album al ON al.id = t.album_id WHERE al.release_group_id IS NOT NULL AND t.item_id IN " + inArray,
	} {
		if err := chunkSlice(items, idBatchSize, func(chunk []int64) error {
			return queryEach(ctx, tx, q, []any{idArray(chunk)}, func(scan func(...any) error) error {
				var p [2]int64
				err := scan(&p[0], &p[1])
				out[et] = append(out[et], p)
				return err
			})
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// markEditedTx records what an item or credit edit did to the artists and release groups its items were of
// (was) and are of now: those it made, which of them stand in for one that left the name before, and
// those it took every item from.
func markEditedTx(ctx context.Context, tx *sql.Tx, was heldItems, affected *affectedRollups) error {
	for et, now := range map[model.MergeEntity]string{
		model.MergeArtist:       "item_contributor ic ON ic.item_id = p.value ->> 0 JOIN artist h ON h.id = ic.artist_id",
		model.MergeReleaseGroup: "track t ON t.item_id = p.value ->> 0 JOIN album al ON al.id = t.album_id JOIN release_group h ON h.id = al.release_group_id",
	} {
		table, has := string(et), itemsBy(string(et)+".id")
		if et == model.MergeReleaseGroup {
			has = groupHasTracks("release_group.id")
		}
		pairs, err := json.Marshal(was[et])
		if err != nil {
			return err
		}
		if made := affected.fresh[table]; len(made) > 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET edited = 'made' WHERE id IN "+inArray, idArray(made)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+"_left AS l SET stand_in = h.id FROM json_each(?) p JOIN "+now+
				" WHERE l."+table+"_id = p.value ->> 1 AND l.key = h.match_key AND h.id <> p.value ->> 1 AND h.id IN "+inArray, string(pairs), idArray(made)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET edited = 'left' WHERE edited = '' AND id IN (SELECT value ->> 1 FROM json_each(?)) AND NOT "+has, string(pairs)); err != nil {
			return err
		}
	}
	return nil
}

// bareArtist is true of an artist row with no MusicBrainz id, play state, curated value or picture.
func bareArtist(alias string) string {
	of := " WHERE entity_type = 'artist' AND entity_id = " + alias + ".id)"
	return "(COALESCE(" + alias + ".mbid, '') = '' AND NOT EXISTS (SELECT 1 FROM entity_play_state" + of +
		" AND NOT EXISTS (SELECT 1 FROM entity_curation" + of + " AND NOT EXISTS (SELECT 1 FROM art_map" + of + ")"
}

// renameArtistTx rewrites one covered artist onto its target name: a same-key respelling
// refreshes the display, a free key renames in place, and a taken key whose holder gives way
// does too and takes the holder in (givesWayTx). By any other the artist auto-merges into the
// incumbent, which keeps its own spelling (consistent with resolveArtist's on-hit behavior)
// unless a tag for work behind a track is all it has it from (spellCrewTx). An item or credit
// edit never comes to that (keepsArtistTx). A respelling keeps everything. A rename of the entity itself keeps its id and the old spelling as an
// alias on either branch, preserving identity being the point. An item or credit edit
// (mergeByItems) said who those items are credited to instead, so the artist keeps no alias
// of the name they left and is parted from who it was under it, until they are credited back
// (leaveIdentityTx); the pid, stars and hand curation stay. One of the artist's own names, by
// a merge or a rename that locked, credits nobody else, so an edit to it is the artist's own
// rename. Only the key-move branch deletes the artist's unmatched enrichment marker, the same
// rule as the RG step: artist resolution text-searches by name, and NameKey folds exactly
// what that search is insensitive to, so a same-key respelling is by construction not new
// evidence and must not re-queue a rate-limited lookup.
func renameArtistTx(ctx context.Context, tx *sql.Tx, id int64, curName, curKey, pid, n string, basis mergeBasis, affected *affectedRollups, op string) error {
	newKey := identity.NameKey(n)
	if newKey == curKey {
		if n == curName {
			return nil
		}
		return respellArtistTx(ctx, tx, id, pid, n, affected, op)
	}
	incPID, err := keyHolderTx(ctx, tx, model.MergeArtist, newKey, id)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	var behind model.PID // who holds the name and gives way
	var spelled string
	if incPID != "" {
		way := false
		if way, spelled, err = givesWayTx(ctx, tx, id, newKey, incPID, basis); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		} else if way {
			behind = incPID
		}
	}
	if incPID != "" && behind == "" {
		var holder int64
		err := tx.QueryRowContext(ctx, "SELECT id FROM artist WHERE pid = ?", string(incPID)).Scan(&holder)
		if err == nil {
			err = spellCrewTx(ctx, tx, holder, n, affected)
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		_, err = mergeEntityTx(ctx, tx, model.MergeArtist, "artist", incPID, model.PID(pid), basis)
		return err
	}
	if basis == mergeByItems {
		var own bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM entity_fold WHERE entity_type = 'artist' AND key = ? AND entity_pid = ?)",
			newKey, pid).Scan(&own); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if own {
			basis = mergeAsAlias
		}
	}
	if basis == mergeByItems {
		err = leaveIdentityTx(ctx, tx, id, model.PID(pid), curKey, newKey)
	} else {
		err = keepArtistSpellingTx(ctx, tx, id, curName)
	}
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if behind != "" {
		if _, err := mergeEntityTx(ctx, tx, model.MergeArtist, "artist", model.PID(pid), behind, mergeByEntity); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE artist SET name=?, name_key=?, match_key=? WHERE id=?", n, model.SortKey(n), newKey, id); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if behind != "" {
		// The merge kept the name as another of the artist's, and it is their own now. What it indexed
		// has the name they left.
		_, err := tx.ExecContext(ctx, "DELETE FROM artist_alias WHERE artist_id = ? AND name IN (?, ?) AND source = ''", id, n, spelled)
		if err == nil {
			err = reindexCreditedTx(ctx, tx, id)
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	if err := renameFoldsTx(ctx, tx, model.MergeArtist, curKey, newKey, model.PID(pid), basis == mergeAsAlias, foldSpelling{name: curName}); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	// Who it was there before is not who it is now that it has the name.
	if _, err := tx.ExecContext(ctx, "DELETE FROM artist_left WHERE artist_id = ? AND key = ?", id, newKey); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return finishArtistRenameTx(ctx, tx, id, pid, true, affected, op)
}

// leaveIdentityTx parts an artist an item edit renames in place from who it was under curKey,
// the name its items left, and remembers that (artist_left). What was matched on the artist
// goes (artistIDMovedTx) and its id with the id's curation row, unless a hand holds the id: a
// user's row naming it, or a lock on the field. A lock holding the id empty stays. None of its
// other names does (leaveOldNamesTx), nor a picture from the folder it left
// (leaveFolderArtTx).
//
// Where newKey is a name it left that way before, its items are credited back, and it is who
// it was there. An id given since was for whoever they were credited to meanwhile, whoever
// holds it, and gives way to the one the artist had, with the row saying who gave and who
// locked that. Its other names come back, but for one that names another artist by now.
func leaveIdentityTx(ctx context.Context, tx *sql.Tx, id int64, pid model.PID, curKey, newKey string) error {
	var mbid string
	var held bool
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(a.mbid, ''), "+idHeldByHand("artist", "a")+" FROM artist a WHERE a.id = ?", id).Scan(&mbid, &held); err != nil {
		return err
	}
	var was struct{ mbid, curation, folds, spellings string }
	err := tx.QueryRowContext(ctx, "SELECT mbid, curation, folds, spellings FROM artist_left WHERE artist_id = ? AND key = ?", id, newKey).
		Scan(&was.mbid, &was.curation, &was.folds, &was.spellings)
	back := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO artist_left(artist_id, key, mbid, curation, folds, spellings) VALUES (?1, ?2, ?3,
			COALESCE((SELECT json_object('source', source, 'provider', provider, 'locked', locked, 'value', value, 'updated_at', updated_at,
				'lock_source', lock_source, 'lock_provider', lock_provider, 'found', found)
				FROM entity_curation WHERE entity_type = 'artist' AND entity_id = ?1 AND field = 'mbid'), ''),
			(SELECT json_group_object(key, name) FROM entity_fold WHERE entity_type = 'artist' AND entity_pid = ?4),
			(SELECT json_group_array(name) FROM artist_alias WHERE artist_id = ?1 AND source = ''))`,
		id, curKey, mbid, string(pid)); err != nil {
		return err
	}
	if err := leaveOldNamesTx(ctx, tx, id); err != nil {
		return err
	}
	if err := leaveFolderArtTx(ctx, tx, id); err != nil {
		return err
	}
	if mbid == "" || !held || back && mbid != was.mbid {
		if mbid != "" || was.mbid != "" {
			if _, err := tx.ExecContext(ctx, "UPDATE artist SET mbid = NULLIF(?, '') WHERE id = ?", was.mbid, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				"DELETE FROM entity_curation WHERE entity_type = 'artist' AND entity_id = ? AND field = 'mbid'", id); err != nil {
				return err
			}
			if was.curation != "" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO entity_curation(entity_type, entity_id, field, source, provider, locked, value, updated_at,
						lock_source, lock_provider, found)
					SELECT 'artist', ?1, 'mbid', r ->> 'source', r ->> 'provider', r ->> 'locked', r ->> 'value', r ->> 'updated_at',
						r ->> 'lock_source', r ->> 'lock_provider', r ->> 'found' FROM (SELECT ?2 AS r)`, id, was.curation); err != nil {
					return err
				}
			}
		}
		if err := artistIDMovedTx(ctx, tx, id); err != nil {
			return err
		}
	}
	if !back {
		return nil
	}
	for _, q := range []struct {
		stmt string
		args []any
	}{
		{`INSERT OR IGNORE INTO entity_fold(entity_type, key, entity_pid, created_at, name)
			SELECT 'artist', j.key, ?, ?, j.value FROM json_each(?) j WHERE NOT EXISTS (SELECT 1 FROM artist a WHERE a.match_key = j.key)`,
			[]any{string(pid), nowNS(), was.folds}},
		{"UPDATE artist_alias SET source = '' WHERE artist_id = ? AND source = 'carried' AND name IN (SELECT value FROM json_each(?))", []any{id, was.spellings}},
	} {
		if _, err := tx.ExecContext(ctx, q.stmt, q.args...); err != nil {
			return err
		}
	}
	return nil
}

// leaveOldNamesTx parts an artist from the names merges and renames gave it, for an item or
// credit edit that credits all of its items to another name. The folds go: a file spelling one of
// them is by whom it says, and not by the artist of the new name. A kept spelling stays on the
// artist, whose it was, and no longer says who the artist is.
func leaveOldNamesTx(ctx context.Context, tx *sql.Tx, id int64) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM entity_fold WHERE entity_type = 'artist' AND entity_pid = (SELECT pid FROM artist WHERE id = ?)", id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE artist_alias SET source = 'carried' WHERE artist_id = ? AND source = ''", id)
	return err
}

// finishArtistRenameTx is the shared tail of the two name-writing branches: sort
// refresh, one artist OpUpdate, and a rollup refresh. requeue deletes the unmatched
// enrichment marker and the art backfill's, since both passes key on the name and a key
// move is new evidence for either; only a key move sets it (see renameArtistTx).
func finishArtistRenameTx(ctx context.Context, tx *sql.Tx, id int64, pid string, requeue bool, affected *affectedRollups, op string) error {
	if err := refreshEntitySortKeyTx(ctx, tx, model.MergeArtist, id); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := appendChange(ctx, tx, "artist", model.PID(pid), model.OpUpdate); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if requeue {
		if err := clearUnmatchedEntityMarkerTx(ctx, tx, model.EnrichArtistType, id); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := deleteArtBackfillMarkerTx(ctx, tx, model.ArtArtist, id); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	affected.artists[id] = true
	return nil
}

// respellArtistTx gives an artist another spelling of the name they have.
func respellArtistTx(ctx context.Context, tx *sql.Tx, id int64, pid, name string, affected *affectedRollups, op string) error {
	_, err := tx.ExecContext(ctx, "UPDATE artist SET name=?, name_key=? WHERE id=?", name, model.SortKey(name), id)
	if err == nil {
		err = reindexCreditedTx(ctx, tx, id)
	}
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return finishArtistRenameTx(ctx, tx, id, pid, false, affected, op)
}

// reindexCreditedTx brings the search rows of the items crediting an artist, which name everybody
// each one credits, in step with the name they have now. Nothing else writes the items an edit or
// a scan of another one respells them on.
func reindexCreditedTx(ctx context.Context, tx *sql.Tx, artistID int64) error {
	items, err := searchItemsTx(ctx, tx, `SELECT DISTINCT ic.item_id, pi.kind FROM item_contributor ic
		JOIN playable_item pi ON pi.id = ic.item_id WHERE ic.artist_id = ?`, artistID)
	if err != nil {
		return err
	}
	for _, it := range items {
		if _, err := refreshSearchRowTx(ctx, tx, it.id, it.kind); err != nil {
			return err
		}
	}
	return nil
}

// renameSeriesForEditsTx is the series stage of the pre-pass. A series is rewritten in
// place only when every book on it is a batch participant editing series to one
// uniform new name and no batch member moves onto the name it is leaving; anything else
// falls back to the split the per-item resolveSeries performs. There is nothing to carry
// but the pid and the deltas that reference it: a series row holds no art, curation,
// play state, or enrichment marker. A taken key folds the old row into the incumbent
// through the series merge primitive.
func renameSeriesForEditsTx(ctx context.Context, tx *sql.Tx, books []*bookRenameMember, basis mergeBasis, op string) error {
	// One uniform target name per old series; a conflicting pair blocks it.
	targets := map[int64]string{}
	blocked := map[int64]bool{}
	seriesTarget := map[int64]string{}
	for _, m := range books {
		if !m.editsSeries {
			continue
		}
		seriesTarget[m.entry.itemID] = m.newSeries
		if m.curSeriesID == 0 {
			continue
		}
		if cur, ok := targets[m.curSeriesID]; ok {
			if cur != m.newSeries {
				blocked[m.curSeriesID] = true
			}
			continue
		}
		targets[m.curSeriesID] = m.newSeries
	}

	ids := make([]int64, 0, len(targets))
	for id := range targets {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		n := targets[id]
		// An empty target clears the series off its books, which un-links rather than
		// renames, so the old row stays where it is and drains.
		if blocked[id] || identity.MatchKey(n) == "" {
			continue
		}
		refs, err := queryInt64sTx(ctx, tx, "SELECT item_id FROM book WHERE series_id=?", id)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		covered := true
		for _, itemID := range refs {
			if t, ok := seriesTarget[itemID]; !ok || t != n {
				covered = false
				break
			}
		}
		if !covered {
			continue
		}
		kept, err := seriesNameKeptByBatchTx(ctx, tx, id, n, books)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if kept {
			continue
		}
		if err := renameSeriesTx(ctx, tx, id, n, basis, op); err != nil {
			return err
		}
	}
	return nil
}

// seriesNameKeptByBatchTx reports whether a batch member's overlaid series folds back
// onto the row's current key, which would leave the name in use while the rename carried
// the row's identity away to the new one. It is the series twin of the artist stage's
// fold-back guard; a same-key respelling keeps every reference by design and is exempt.
func seriesNameKeptByBatchTx(ctx context.Context, tx *sql.Tx, id int64, n string, books []*bookRenameMember) (bool, error) {
	var curKey string
	err := tx.QueryRowContext(ctx, "SELECT match_key FROM series WHERE id=?", id).Scan(&curKey)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if identity.MatchKey(n) == curKey {
		return false, nil
	}
	for _, m := range books {
		if identity.MatchKey(m.newSeries) == curKey {
			return true, nil
		}
	}
	return false, nil
}

// renameSeriesTx rewrites one covered series onto its target name: a same-key
// respelling refreshes the display, a free key renames in place, and a taken key
// auto-merges into the incumbent, the same three branches renameArtistTx has. Either
// write emits one series OpUpdate; the merge branch emits its own deltas instead, the
// loser's being a delete.
func renameSeriesTx(ctx context.Context, tx *sql.Tx, id int64, n string, basis mergeBasis, op string) error {
	var curName, curKey, pid string
	err := tx.QueryRowContext(ctx,
		"SELECT name, match_key, pid FROM series WHERE id=?", id).Scan(&curName, &curKey, &pid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	newKey := identity.MatchKey(n)
	if newKey == curKey {
		if n == curName {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE series SET name=?, sort_key=? WHERE id=?", n, model.SortKey(n), id); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	} else {
		incPID, err := keyHolderTx(ctx, tx, model.MergeSeries, newKey, id)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if incPID != "" {
			// Taken, or folded into another series: fold this row into the incumbent,
			// which re-points every book and emits the loser's delete. Returning here
			// rather than falling through is what keeps the tail from also emitting an
			// update for a deleted pid.
			_, err := mergeEntityTx(ctx, tx, model.MergeSeries, "series", incPID, model.PID(pid), basis)
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE series SET name=?, sort_key=?, match_key=? WHERE id=?",
			n, model.SortKey(n), newKey, id); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := renameFoldsTx(ctx, tx, model.MergeSeries, curKey, newKey, model.PID(pid), basis == mergeAsAlias, foldSpelling{name: curName}); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	if err := appendChange(ctx, tx, "series", model.PID(pid), model.OpUpdate); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return nil
}

// queryInt64sTx collects one integer column (queryColumnTx).
func queryInt64sTx(ctx context.Context, tx *sql.Tx, q string, args ...any) ([]int64, error) {
	return queryColumnTx[int64](ctx, tx, q, args...)
}

// queryColumnTx collects one column, draining and closing its cursor before returning so the
// caller can keep using the same single-connection transaction.
func queryColumnTx[T any](ctx context.Context, q queryer, query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var v T
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// renameAlbumChainTx renames or merges one group's release_group and album when the
// batch moves every member at once to one uniform new key. Any condition failure
// returns nil, and the per-item apply loop afterwards splits the members off exactly
// as it does today; on success that loop is transparent, since it computes the same
// keys through the same helpers and hits the renamed or merged rows.
func renameAlbumChainTx(ctx context.Context, tx *sql.Tx, log logger, albumID int64, group []*renameMember, basis mergeBasis, affected *affectedRollups, op string) error {
	// All-members: the batch must cover every track the album has.
	if covered, _, err := coversAlbumTx(ctx, tx, albumID, group, basis); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	} else if !covered {
		return nil
	}
	// Uniformity: one shared target key. An empty key means the edit un-groups the
	// members (a cleared title, or a cleared anchor through the not-grouped guard),
	// and the old entities ghost as today. An album keyed on its release id keeps that key
	// (renamedAlbumKeyTx). An edit that moves no key asks neither: the row keeps the key it
	// has and only its display can change.
	moves := movesChain(group)
	newAlbumKey, uniform, err := renamedAlbumKeyTx(ctx, tx, albumID, group)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if moves && (!uniform || newAlbumKey == "") {
		return nil
	}

	var curKey, curPID, curTitle string
	var curRGID sql.NullInt64
	err = tx.QueryRowContext(ctx,
		"SELECT match_key, pid, title, release_group_id FROM album WHERE id=?", albumID).
		Scan(&curKey, &curPID, &curTitle, &curRGID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !curRGID.Valid) {
		return nil // no chain resolution ever leaves; fall back
	}
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	var curRGKey, curRGTitle string
	err = tx.QueryRowContext(ctx,
		"SELECT match_key, title FROM release_group WHERE id=?", curRGID.Int64).
		Scan(&curRGKey, &curRGTitle)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}

	// The display value a rename may carry: the title is written only when every member
	// edited it to one identical value, so a case-divergent batch that still folds to one
	// key keeps the current display.
	titleEdited, newTitle := uniformEditedValue(group, "album", func(m *renameMember) string { return m.tr.Album })
	titleEdited = titleEdited && takesDisplay(curTitle, newTitle, changesField(group, "album"), basis)

	// Release-group fallback. The batch-level RG stage already moved (or merged) a
	// fully covered group in place, after which the fresh read above sees the new
	// key and this block is skipped. Reaching it with a uniform differing key means
	// another album under the old group stays behind, so this album alone moves
	// under the found-or-created new group and the old one keeps its other albums
	// (no ghost). primaryArtistID 0: the artist row for a new anchor may not exist
	// yet, so the row inserts with a NULL primary and the per-item on-hit adoption
	// fills it and maintains both rollups, or for an album of held songs the settle of the
	// group (settleGroupArtistsTx); artists are never resolved inside the pre-pass.
	newRGKey, rgUniform, err := renamedGroupKeyTx(ctx, tx, curRGKey, group)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	oldRGID := curRGID.Int64
	finalRGID := oldRGID
	if moves && rgUniform && newRGKey != "" && newRGKey != curRGKey {
		// Files that name the group's id keep the album in it, and on the key it has there, but for one
		// that is to give it up. A song whose file names none finds it by what the edit calls it.
		stays := false
		for _, m := range keyingMembers(group) {
			if stays, err = namesGroupTx(ctx, tx, m.was.stated, oldRGID); err == nil && stays {
				stays, err = keepsGroupIDTx(ctx, tx, m.entry.itemID)
			}
			if err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if stays {
				moves = false
				if holder, err := keyHolderTx(ctx, tx, model.MergeAlbum, newAlbumKey, 0); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				} else if holder == "" {
					if err := foldSongTx(ctx, tx, model.PID(curPID), newAlbumKey, m.tr.Album, m.place); err != nil {
						return waxerr.Wrap(waxerr.CodeIO, op, err)
					}
				}
				break
			}
		}
	}
	if moves && rgUniform && newRGKey != "" && newRGKey != curRGKey {
		rgTitle := curRGTitle
		if titleEdited {
			rgTitle = newTitle
		}
		newID, err := resolveReleaseGroup(ctx, tx, log, newRGKey, rgTitle, 0, group[0].tr.MBReleaseGroupID, affected)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		// resolveAlbumChain on a hit never repoints the FK, so move it explicitly, and
		// say so in the change log: the album's group membership is readable state
		// (entity info serves the group pid), so a consumer needs a delta to refetch.
		if _, err := tx.ExecContext(ctx,
			"UPDATE album SET release_group_id=? WHERE id=?", newID, albumID); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if err := appendChange(ctx, tx, "album", model.PID(curPID), model.OpUpdate); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		finalRGID = newID
	}

	// Album step.
	onto, err := retitledOntoTx(ctx, tx, albumID, group)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if onto == "" && (!moves || newAlbumKey == curKey) {
		// Display refresh: covers case-only renames and mbid-keyed albums. Album
		// markers are not cleared here (or on any album rename): the release match
		// consults identifiers and the RG's mbid, never the album title or year, so a
		// rename is not new evidence at that level.
		if titleEdited && newTitle != curTitle {
			if _, err := tx.ExecContext(ctx, "UPDATE album SET title=?, title_key=?, title_joined_key=? WHERE id=?", newTitle,
				model.SortKey(newTitle), joinedKey(newTitle), albumID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := refreshEntitySortKeyTx(ctx, tx, model.MergeAlbum, albumID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := appendChange(ctx, tx, "album", model.PID(curPID), model.OpUpdate); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
	} else {
		// A member with no folder to be keyed by, no file and none on its album's key,
		// computes a key no scan would, and moving the row (or, through a merge, its
		// attachments) onto it would orphan them on the next re-resolve, so the group falls
		// back to the split the per-item loop performs. The same-key branch above is
		// unaffected, since an mbid key carries no folder segment.
		if slices.ContainsFunc(keyingMembers(group), func(m *renameMember) bool { return !m.place.known() }) {
			return nil
		}
		affected.rekeyed(albumID, curKey)
		incPID := onto
		if incPID == "" {
			if incPID, err = keyHolderTx(ctx, tx, model.MergeAlbum, newAlbumKey, albumID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		switch {
		case incPID != "":
			// Taken, or folded into another album: auto-merge into the incumbent, which
			// repoints the members; the per-item loop then resolves onto it by the shared
			// key, its fold or the release id its files name.
			if _, err := mergeEntityTx(ctx, tx, model.MergeAlbum, "album",
				incPID, model.PID(curPID), basis); err != nil {
				return err
			}
			curPID = string(incPID)
		default:
			// Free: rewrite the row in place; the title keeps its current value unless
			// the batch edited it.
			title := curTitle
			if titleEdited {
				title = newTitle
			}
			left := foldSpelling{name: curTitle}
			fold := basis == mergeAsAlias
			if fold {
				if left, err = albumFoldFolderTx(ctx, tx, albumID, left); err != nil {
					return waxerr.Wrap(waxerr.CodeIO, op, err)
				}
			}
			if _, err := tx.ExecContext(ctx,
				"UPDATE album SET match_key=?, title=?, title_key=?, title_joined_key=? WHERE id=?",
				newAlbumKey, title, model.SortKey(title), joinedKey(title), albumID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := renameFoldsTx(ctx, tx, model.MergeAlbum, curKey, newAlbumKey, model.PID(curPID), fold, left); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := refreshEntitySortKeyTx(ctx, tx, model.MergeAlbum, albumID); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
			if err := appendChange(ctx, tx, "album", model.PID(curPID), model.OpUpdate); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
	}

	if _, err := foldGroupedTx(ctx, tx, model.PID(curPID), true); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	// The chain ids that still exist land in the shared affected set (the merge
	// branches maintained their own rollups and per-item deltas already; the edited
	// members then also emit their item OpUpdate from applyItemEditTx, and duplicate
	// rows in the append-only change_log are harmless).
	for _, rgID := range []int64{oldRGID, finalRGID} {
		if err := addRGChainToAffected(ctx, tx, rgID, affected); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return nil
}

// takesDisplay reports whether an entity showing cur takes sent, a name every member of it was
// sent: one new to a member (changed), one asked for on the entity itself, or cur spelled
// another way. A merge leaves members reading the loser's name, and sent back as it stands
// that is no name for the survivor.
func takesDisplay(cur, sent string, changed bool, basis mergeBasis) bool {
	return changed || basis != mergeByItems || identity.TitleKey(sent) == identity.TitleKey(cur)
}

// changesField reports whether an edit gives any member of a group another value for field.
func changesField(group []*renameMember, field string) bool {
	return slices.ContainsFunc(group, func(m *renameMember) bool { return slices.Contains(m.changed, field) })
}

// uniformEditedValue reports whether every member of a group was sent one field with the
// same value, and that value's projection.
func uniformEditedValue[T comparable](group []*renameMember, field string, proj func(*renameMember) T) (bool, T) {
	var zero T
	for _, m := range group {
		if !slices.Contains(m.entry.fields, field) {
			return false, zero
		}
	}
	want := proj(group[0])
	for _, m := range group[1:] {
		if proj(m) != want {
			return false, zero
		}
	}
	return true, want
}

// addRGChainToAffected marks a release group and its primary artist for a rollup
// recompute, tolerating an id a merge already deleted.
func addRGChainToAffected(ctx context.Context, tx *sql.Tx, rgID int64, affected *affectedRollups) error {
	var primary sql.NullInt64
	err := tx.QueryRowContext(ctx,
		"SELECT primary_artist_id FROM release_group WHERE id=?", rgID).Scan(&primary)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	affected.rgs[rgID] = true
	if primary.Valid {
		affected.artists[primary.Int64] = true
	}
	return nil
}
