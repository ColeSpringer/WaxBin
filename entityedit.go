package waxbin

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
)

// This file exposes the entity-curation edit API (identifiers and sort-name overrides
// on a shared artist/release-group/album) on the Library facade. The edit is catalog-
// first: a set records user provenance and, by default, locks the entity field so an
// enrichment pass preserves it. With opts.WriteBack the fanned identifiers/sort are also
// mirrored into every member file's on-disk tags, and an mbid clear strips that id from
// them so the next scan of those files cannot put the identity back.

// EntityEditOptions controls an entity field edit, mirroring EditOptions.
type EntityEditOptions struct {
	// WriteBack also fans the edited identifiers and sort across the entity's member
	// files' on-disk tags: an album's MUSICBRAINZ_ALBUMID, BARCODE, LABEL, CATALOGNUMBER,
	// RELEASECOUNTRY and ALBUMSORT, a release group's MUSICBRAINZ_RELEASEGROUPID and
	// ORIGINALDATE, and an artist's ARTISTSORT and ALBUMARTISTSORT where the credit names nobody
	// else. An id goes on every member file or none
	// (meta.EntityFieldTagKey). An album's medium and a release group's type stay DB-only: a
	// track's own medium is an item edit. A file whose only date is its original date gives the
	// track its year by it, so an original date written there moves that year too. Clearing an
	// mbid strips that one id from the
	// files, which is what makes the clear survive the next scan that re-resolves them, and
	// with it any id an earlier clear left owed on them. Clearing or changing an album's takes off
	// them too what enrichment wrote there by the one it had: a label, a barcode, a catalog number
	// or a country. A file that states another of its own keeps it.
	//
	// An artist's id goes into every file that names the artist as its artist or album
	// artist, a guest included, in the list the file keeps beside that credit
	// (MUSICBRAINZ_ARTISTID, MUSICBRAINZ_ALBUMARTISTID). A list has an id for everybody the
	// credit names or it says nothing, so each file takes the whole of it or none: one that
	// credits somebody whose id neither the file, an edit nor a lock gives (FoundIDs) is left as
	// it was and reported with who that is. Clearing the id takes the list off with it, and the
	// ids of the others go back once the artist has one again. The id is owed to every file the
	// edit did not reach that could list it, and to one that comes to credit the artist later without it
	// (model.OwedArtistMBID).
	//
	// An owed release id (model.OwedAlbumMBID, model.OwedReleaseGroupMBID) is paid by
	// making the edit again with WriteBack, and with Force while the field is locked, as
	// an edit made with LockOn leaves it: an entity that holds an id now has it set again,
	// which replaces the tag whole, and one that holds none has its mbid cleared again,
	// which changes nothing in the catalog and strips what the owed rows say. A member
	// whose album and release group hold no id can have its file paid alone through
	// Detach.
	WriteBack bool
	// Lock is the instruction for each edited field's lock, which guards it against an
	// enrichment overwrite. The zero value leaves the stored lock alone; the CLI states
	// LockOn or LockOff explicitly.
	//
	// A locked mbid of an album, one locked empty included, also holds the songs on it: a scan
	// reads their files as naming it, whatever release or title another program has written into
	// them since, and each file owes it. A song leaves by an edit, a Detach or an unlock. A scan
	// with IgnoreLocks takes the files' word, and the album goes with them, its field still locked.
	//
	// That of a release group holds the albums in it. An album whose files all come to name a
	// release takes the release and stays in the group, and a file that names another group and no
	// release is read as naming this one, where that keeps its song on the album. A song given
	// the release of another album goes to that album, in its own group.
	Lock model.LockChange
	// LockBy is whose lock a LockOn sets, nil for the edit's own.
	LockBy *model.Attribution
	// FoundIDs has the ids found for the others a file credits beside an artist whose id is written, by a
	// lookup or in other files, go in with it though nobody confirmed them. Without it such a file takes
	// no list and is reported (model.ReasonArtistIDUnconfirmed), until an edit or a lock confirms theirs.
	FoundIDs bool
	// Force passes the lock on an entity field, every one or a service's alone.
	Force model.Force
	// Source is where the values came from; empty records a user edit.
	Source model.ProvenanceSource
	// Provider names the service that supplied an enrichment value, and is required
	// with that source and refused with any other.
	Provider string
}

// Attribution is the store-side value Source and Provider describe. See
// EditOptions.Attribution.
func (o EntityEditOptions) Attribution() model.Attribution {
	return model.Attribution{Source: o.Source, Provider: o.Provider}
}

// EditEntity applies curation edits to one shared entity (an artist, release group, or
// album): sort-name overrides and release identifiers (barcode/label/catalog number and
// the entity MBIDs, plus an album's medium and country and a release group's type and
// original date). It records opts.Source (empty means a user edit) and applies opts.Lock to
// each edited field. An album's label, catalog number, barcode, country and medium and a
// group's original date otherwise come from what the most of its files state, which one set
// here stands over, locked or not, and one cleared without a lock falls back to. One sent
// without a lock as the entity or its files have it already is no edit, so a form saved
// whole leaves the rest of its fields to the files. A label or catalog number takes several
// values, parted by ";". The catalog write is atomic. A
// field that does not apply to the entity type, or an invalid value, is rejected; a
// locked field returns CodeLocked unless opts.Force passes the lock. Clearing an mbid re-keys the
// entity chain, and when that lands on a heuristic twin the entity merges into it, which
// the returned report names so a caller does not go on talking about a pid that is gone;
// only such a merging clear is refused alongside another field, with CodeConflict naming
// the survivor to edit instead, since the merge deletes the row those other values were
// written to. An album's mbid sent without a lock beside other fields, as the release matcher
// guessed it, is no edit of the id either: one sent alone or locked is what confirms the guess.
// The report's Merges names every entity the clear merged into another, each
// with the one it went into: the entity itself when it merged into its twin, and every
// album the re-key carried onto a key another album held. Moving an artist's or a release
// group's id, a clear or a correction, takes back what enrichment matched on the old one
// and queues the entity to be decided again under the id it holds, as moving an album's takes
// back its values and cover found by the old one; an artist cleared with
// the lock on is still asked by name, and that match lands nothing on it, nor is a portrait
// fetched for it by name.
//
// With opts.WriteBack the edited values that round-trip through a rescan are also fanned
// out across the entity's member files' on-disk tags, the report's Written counting the files
// rewritten. An artist's id goes with their credits (opts.WriteBack), and one cleared or
// changed is not brought back by a later credit edit either. An album's or a release group's
// mbid clear strips that id from the member files that name it: every file for the id the
// key was anchored on, which member tags gave, and for an id in the column, the files a
// write put it on, enrichment's tag write or a set's write-back. The strip is what makes
// the clear durable: without it those files still name the id, so the linkage returns on
// the next scan that re-resolves them, which is their next retag, move, or content change
// rather than every scan, unless it is an album's and locked (opts.Lock). The songs stay
// on the album without the id, but for one of another title that nothing else had put
// there, which goes to the album its tags name. A clear without write-back, or one whose
// strip a file refused, leaves the strip owed on those files, and the next clear with
// write-back takes it off them too, so repeating the clear (with opts.Force while the
// field is locked) is how it is paid; the report's StripsOwed counts the member files
// still owing it once the call is done. A set id is written only when every member file
// can take it, and is otherwise held from all of them and left owed, but for the file of a song
// somebody put on the album (model.AlbumTarget): one that cannot take it is reported alone, and one
// under another album title takes none of the other fields. A song that an edit gave a label, a catalog
// number, a barcode or a country other than its album's keeps it, and its file is left that value; the
// songs that say what the album said go along with it, a lock on theirs included. Write-back runs after
// the catalog edit committed, so a file that cannot be written, or an id held, is reported
// through a *WriteBackError while the entity edit stands. A value edited to what the
// entity holds changes nothing in the catalog, so the same edit with write-back pays it.
func (l *Library) EditEntity(ctx context.Context, entityType model.MergeEntity, entityPID model.PID, edits map[string]string, opts EntityEditOptions) (*model.EntityEditReport, error) {
	rep, err := l.store.EditEntityFields(ctx, entityType, entityPID, edits,
		opts.Attribution(), opts.Lock.By(opts.LockBy), opts.Force)
	if err != nil {
		return nil, err
	}
	var wbErr error
	edits = rep.Values
	if opts.WriteBack && entityType == model.MergeAlbum && rep.MergedInto == "" {
		var cleared []string
		for f, v := range edits {
			if v == "" {
				cleared = append(cleared, f)
			}
		}
		if err := l.store.LetSongsGo(ctx, entityPID, cleared); err != nil {
			l.log.Warn("songs of a cleared album value", "album", entityPID, "err", err)
		}
	}
	if opts.WriteBack {
		if entityType == model.MergeArtist {
			wbErr = l.writeBackArtist(ctx, entityPID, edits, rep, opts.FoundIDs)
		} else {
			wbErr = l.writeBackEntity(ctx, entityType, entityPID, edits, rep)
		}
	}
	key, clears := entityClearKey(entityType, edits)
	_, editsID := edits["mbid"]
	if clears || editsID && entityType == model.MergeAlbum {
		of := rep.MemberPIDs
		if entityType == model.MergeArtist {
			of = rep.CreditedPIDs
		}
		ctx := context.WithoutCancel(ctx) // a canceled write-back leaves strips to report
		files, err := l.store.MemberFiles(ctx, of)
		if clears {
			rep.StripsOwed = l.stripsOwed(ctx, files, err, key)
		}
		if entityType == model.MergeAlbum {
			rep.ValuesOwed = l.stripsOwed(ctx, files, err, foundValuesOwed...)
		}
	}
	return rep, wbErr
}

// ApplyAlbumFacts gives an album what the release it holds the id of says of its edition, as an
// enrichment pass that looked it up would: a label, a catalog number, a barcode, a country or a medium
// fills only where the album has none and no lock holds it. Each is credited to MusicBrainz, or
// while the id is the release matcher's guess, to that. It is no edit: no file owes it, the next pass
// that writes tags writes it, and it goes when the album comes to hold another id or none. facts.Whole
// keeps later passes from asking for the release.
//
// An album that holds another id than facts.MBID, or none, refuses them (model.ReasonFactsOtherID).
// The report says what landed, and what was left out for being malformed.
func (l *Library) ApplyAlbumFacts(ctx context.Context, albumPID model.PID, facts model.ReleaseFacts) (model.FactsReport, error) {
	return l.store.GiveAlbumFacts(ctx, albumPID, facts)
}

// ApplyReleaseGroupFacts gives a release group the original date of the one it holds the id of, as an
// enrichment pass would: it takes the place of a date found before, and an edit's, a locked one and
// one the files state stand. It stays in the catalog, and goes with the id. A malformed date is
// refused, and so are the facts of another group than it holds the id of (model.ReasonFactsOtherID).
// Passes go on asking for the group, which has a type, genres and a cover to give besides.
func (l *Library) ApplyReleaseGroupFacts(ctx context.Context, groupPID model.PID, facts model.ReleaseGroupFacts) (model.FactsReport, error) {
	return l.store.GiveReleaseGroupFacts(ctx, groupPID, facts)
}

// ApplyArtistID gives an artist the MusicBrainz id they were matched to, as an enrichment pass that found
// it would: credited to MusicBrainz, owed to no file, and followed by a lookup of their names and picture
// on the next pass. It fills an artist who has none and takes the place of one that was found before. One
// an edit gave or a lock holds stays, and so does one the artist's own files state, which the report says
// (model.ArtistIDReport.Kept). Another artist may hold the id too; the duplicates audit then lists both.
//
// An edit that approves names and ids together carries the ids itself (model.ItemFieldEdit.ArtistIDs).
// EditEntity is for an id somebody chose, which every file of the artist then owes.
func (l *Library) ApplyArtistID(ctx context.Context, artistPID model.PID, mbid string) (model.ArtistIDReport, error) {
	return l.store.GiveArtistID(ctx, artistPID, mbid)
}

// stripsOwed counts the files whose owed row for one of keys still carries a strip. A read
// that fails, the one of files included (err), is logged and counts none, since the edit
// it reports on has committed.
func (l *Library) stripsOwed(ctx context.Context, files []model.ItemFileRef, err error, keys ...string) int {
	owing := map[model.PID]bool{}
	if err == nil {
		pids := make([]model.PID, len(files))
		for i, ref := range files {
			pids[i] = ref.FilePID
		}
		for _, key := range keys {
			var strips map[model.PID]model.OwedStrip
			if strips, err = l.store.OwedStrips(ctx, key, pids); err != nil {
				break
			}
			for pid := range strips {
				owing[pid] = true
			}
		}
	}
	if err != nil {
		l.log.Warn("owed strips after an id clear or a detach", "keys", keys, "err", err)
		return 0
	}
	return len(owing)
}

// entityOwedKeys names the owed keys an entity write-back pays on the member files it
// writes (model.DiagTagWriteOwed): "<entity>.<field>" for each edited field it fans out.
// What a clear strips is paid apart (stripOwed).
func entityOwedKeys(entityType model.MergeEntity, edits map[string]string) []string {
	var out []string
	for field, v := range edits {
		if field == "mbid" && strings.TrimSpace(v) == "" {
			continue
		}
		if model.EntityFieldWritable(entityType, field) {
			out = append(out, string(entityType)+"."+field)
		}
	}
	return out
}

// EntityCuration returns an entity's curation rows (only non-default fields have rows,
// so an un-curated entity returns an empty slice).
func (l *Library) EntityCuration(ctx context.Context, entityType model.MergeEntity, entityPID model.PID) ([]model.EntityCuration, error) {
	return l.store.EntityCuration(ctx, entityType, entityPID)
}

// writeBackEntity fans a committed album or release-group edit out across the entity's member
// files' on-disk tags: the values that round-trip through a rescan, and for an mbid clear the
// strip each file owes. Both go into one pass over a file, so a clear carrying sibling edits
// writes each file once. It runs after the catalog edit committed, so a refusal or failure is
// reported as a *WriteBackError rather than a hard error. An edit that touched no
// round-trippable field and cleared no mbid (a type edit) writes nothing to disk and returns
// nil, since that value is DB-only by design.
//
// A set id is held from every file when one of them cannot take it (entityIDHeld): the
// other fields still fan, the id stays owed on every file, and each file is reported with
// the reason under the id's key.
//
// Songs somebody put on an album (model.AlbumTarget) are apart from that. One whose file cannot take
// the id is reported by itself and holds it from no other, and one that goes by an album title of its
// own takes the id and none of the other fields. A song that an edit gave a label, a catalog number, a
// barcode or a country of its own keeps that one in its file.
//
// The files are those of the members the edit found under the entity (rep.MemberPIDs), so
// the fan follows them wherever a clear took them, merged into a twin or settled under a
// group of their own, and never reaches the twin's or that group's other members, which
// were no part of the edit.
func (l *Library) writeBackEntity(ctx context.Context, entityType model.MergeEntity, entityPID model.PID, edits map[string]string, rep *model.EntityEditReport) error {
	tagEdits := entityTagEditsForFields(entityType, edits)
	idKey, clears := entityClearKey(entityType, edits)
	if len(tagEdits) == 0 && !clears {
		return nil
	}
	files, err := l.store.MemberFiles(ctx, rep.MemberPIDs)
	if err != nil {
		return writeBackSetupFailure(entityPID, edits, err)
	}
	// An entity with no present member files has nothing to fan out to; the catalog edit
	// stands, so this is a clean no-op rather than a failure (unlike a single item's
	// write-back, which reports its own missing file).
	if len(files) == 0 {
		return nil
	}
	guests, err := l.store.GuestsAmong(ctx, rep.MemberPIDs)
	if err != nil {
		return writeBackSetupFailure(entityPID, edits, err)
	}
	var own, takers, apart []model.ItemFileRef
	for _, ref := range files {
		titled, guest := guests[ref.FilePID]
		if !guest {
			own = append(own, ref)
		}
		if titled {
			apart = append(apart, ref)
		} else {
			takers = append(takers, ref)
		}
	}
	if len(own) == 0 {
		own = files
	}
	wbErr := &WriteBackError{ItemPID: entityPID, Edits: edits}
	defer func() { rep.Written = wbErr.written }()
	owed := entityOwedKeys(entityType, edits)
	tagKey, writesID := meta.EntityFieldTagKey(entityType, "mbid")
	writesID = writesID && strings.TrimSpace(edits["mbid"]) != ""
	if writesID {
		if reason := l.entityIDHeld(ctx, own, tagEdits, tagKey); reason != "" {
			writesID = false
			reason = "the " + strings.ReplaceAll(string(entityType), "_", " ") + "'s id goes on every member file or none, and " + reason
			tagEdits = slices.DeleteFunc(tagEdits, func(e meta.TagEdit) bool { return e.Key == tagKey })
			owed = slices.DeleteFunc(owed, func(k string) bool { return k == string(entityType)+".mbid" })
			for _, ref := range files {
				wbErr.Failures = append(wbErr.Failures, WriteBackFailure{FilePID: ref.FilePID, Path: string(ref.Path), Key: tagKey, Reason: reason})
			}
		}
	}
	// A file strips what its owed rows hold: the ids this clear took back that it can name, and
	// what enrichment wrote in it by the id an album had before, an earlier edit's among them.
	var strips []string
	if clears {
		strips = append(strips, idKey)
	}
	if _, editsID := edits["mbid"]; editsID && entityType == model.MergeAlbum {
		strips = append(strips, foundValuesOwed...)
	}
	const op = "waxbin.EditEntity"
	// A file whose song speaks for itself in a value is written the others.
	var spoken map[model.PID][]string
	if entityType == model.MergeAlbum {
		if spoken, err = l.store.OwnValues(ctx, rep.MemberPIDs); err != nil {
			return writeBackSetupFailure(entityPID, edits, err)
		}
	}
	bySpoken := map[string][]model.ItemFileRef{}
	for _, ref := range takers {
		said := strings.Join(spoken[ref.FilePID], ",")
		bySpoken[said] = append(bySpoken[said], ref)
	}
	var cut error
	for _, said := range slices.Sorted(maps.Keys(bySpoken)) {
		own := strings.FieldsFunc(said, func(r rune) bool { return r == ',' })
		takes := slices.DeleteFunc(slices.Clone(tagEdits), func(e meta.TagEdit) bool {
			return slices.ContainsFunc(own, func(f string) bool { return e.Key == entityTagKey(entityType, f) })
		})
		pays := slices.DeleteFunc(slices.Clone(owed), func(k string) bool { return slices.Contains(own, strings.TrimPrefix(k, "album.")) })
		if cut = l.stripOwed(ctx, op, bySpoken[said], strips, takes, nil, nil, pays, wbErr); cut != nil {
			break
		}
	}
	if cut == nil {
		id := map[string]string{}
		if writesID {
			id["mbid"] = edits["mbid"]
		}
		cut = l.stripOwed(ctx, op, apart, strips, entityTagEditsForFields(entityType, id), nil, nil, entityOwedKeys(entityType, id), wbErr)
	}
	ctx = context.WithoutCancel(ctx) // what follows from the files written is due after a cancel too
	// A file that took the id names it, which a later clear reads from enrichment's stamp
	// when the id is enrichment's.
	if writesID {
		if err := l.store.SettleEntityIDWrite(ctx, entityType, entityPID, wbErr.landedOf(files)); err != nil {
			l.log.Warn("id stamp after write-back", "entity", string(entityType), "pid", entityPID, "err", err)
		}
	}
	// A track whose file took the album's ALBUMSORT spells its album that way now, as the next
	// scan of the file would read it. A sort edit never rides a clear that merges (the store
	// refuses the pair), so the album is still the one the caller named.
	if v, ok := edits["sort"]; ok && entityType == model.MergeAlbum {
		if err := l.store.FollowAlbumSortWrite(ctx, entityPID, wbErr.landedOf(takers), strings.TrimSpace(v)); err != nil {
			l.log.Warn("sort spelling after write-back", "entity", string(entityType), "pid", entityPID, "err", err)
		}
	}
	if cut != nil {
		return cut
	}
	return wbErr.result()
}

// landedOf lists those of files a write went through on.
func (e *WriteBackError) landedOf(files []model.ItemFileRef) []model.PID {
	var out []model.PID
	for _, ref := range files {
		if e.landed[ref.FilePID] {
			out = append(out, ref.FilePID)
		}
	}
	return out
}

// writeBackArtist is writeBackEntity for an artist. The sort goes into the files of the tracks
// that credit the artist alone, as ARTISTSORT, ALBUMARTISTSORT or both (store.SpelledCredits). The id goes into every file that
// credits the artist, in the list it keeps beside that credit, which holds one for everybody
// credited there: a file crediting somebody whose id is not known takes none and is reported
// with who that is. A file listing an id taken from the artist gives it up with the rest of the
// list, unless the new one goes in its place.
func (l *Library) writeBackArtist(ctx context.Context, artistPID model.PID, edits map[string]string, rep *model.EntityEditReport, foundIDs bool) error {
	const op = "waxbin.EditEntity"
	wbErr := &WriteBackError{ItemPID: artistPID, Edits: edits}
	defer func() { rep.Written = wbErr.written }()
	id, editsID := edits["mbid"]
	id = strings.TrimSpace(id)
	var artist model.CreditArtist
	if editsID {
		info, err := l.EntityByPID(ctx, read.EntityArtist, artistPID)
		if err != nil {
			return writeBackSetupFailure(artistPID, edits, err)
		}
		known, err := l.store.CreditArtists(ctx, []string{info.Name})
		if err != nil {
			return writeBackSetupFailure(artistPID, edits, err)
		}
		artist = known[0]
		artist.Given = artist.Given || id != "" // whoever set it, this edit is of the artist's id
	}
	var sorted map[model.PID][]string
	if _, ok := edits["sort"]; ok {
		var err error
		if sorted, err = l.store.SpelledCredits(ctx, artistPID, rep.MemberPIDs); err != nil {
			return writeBackSetupFailure(artistPID, edits, err)
		}
	}
	credited := map[model.PID]bool{}
	items := slices.Clone(rep.MemberPIDs)
	for _, pid := range rep.CreditedPIDs {
		if credited[pid] = true; len(sorted[pid]) == 0 {
			items = append(items, pid)
		}
	}
	sortEdit := func(field string) meta.TagEdit {
		key, _ := meta.TagKeyForField(field)
		e := meta.TagEdit{Key: key}
		if v := strings.TrimSpace(edits["sort"]); v != "" {
			e.Values = []string{v}
		}
		return e
	}
	seen := map[model.PID]bool{}
	var sortFiles []model.ItemFileRef
	write := func(item model.PID) error {
		files, err := l.store.ItemFiles(ctx, item)
		var lists []meta.Credited
		var in map[string]bool
		if err == nil && credited[item] {
			lists, in, err = l.relistArtist(ctx, item, artistPID, artist)
			for i := range lists {
				lists[i].FoundIDs = foundIDs
			}
		}
		switch {
		case ctx.Err() != nil:
			return waxerr.FromContext(op, ctx.Err(), waxerr.CodeCanceled)
		case waxerr.Is(err, waxerr.CodeNotFound):
			return nil // folded into another item since the edit, which has its files
		case err != nil:
			noteRefusalFailures(files, wbErr, err.Error())
			return nil
		}
		copies := map[model.PID]bool{}
		files = slices.DeleteFunc(files, func(ref model.ItemFileRef) bool {
			dup := seen[ref.FilePID]
			seen[ref.FilePID] = true
			copies[ref.FilePID] = ref.Role == "alternate"
			return dup
		})
		var tagEdits []meta.TagEdit
		var settles []string
		for _, field := range sorted[item] {
			tagEdits = append(tagEdits, sortEdit(field))
		}
		if len(tagEdits) > 0 {
			settles, sortFiles = []string{string(model.MergeArtist) + ".sort"}, append(sortFiles, files...)
		}
		return l.writeBackFiles(ctx, op, model.OriginEdit, files, wbErr, nil, settles,
			func(w *meta.Writer, f *model.File) (fileWrite, error) {
				res, err := l.applyCredited(ctx, w, f, tagEdits, lists)
				if err != nil {
					return fileWrite{}, err
				}
				in, either := in, len(lists) > 0 && lists[0].Book
				if copies[f.PID] {
					in, either = nil, true // its tags are its own, and need not name whom the item credits
				}
				return fileWrite{res: res, refused: idRefusals(res.Credits, artist, in, either)}, nil
			})
	}
	var cut error
	for _, item := range items {
		if cut = write(item); cut != nil {
			break
		}
	}
	// A track whose file took the sort spells its artist that way now, as the next scan of the
	// file would read it, one written before a cancel too.
	if len(sortFiles) > 0 {
		if err := l.store.FollowArtistSortWrite(context.WithoutCancel(ctx), artistPID, wbErr.landedOf(sortFiles), strings.TrimSpace(edits["sort"])); err != nil {
			l.log.Warn("sort spelling after write-back", "entity", string(model.MergeArtist), "pid", artistPID, "err", err)
		}
	}
	if cut != nil {
		return cut
	}
	return wbErr.result()
}

// relistArtist is the lists of ids a file of an item keeps beside its artist and album artist,
// made again for an artist whose id was edited, and the fields in which the catalog credits the
// artist. A book's file names its authors in either, and a file can name the artist in a credit
// the catalog holds for one ("Alpha & Beta").
func (l *Library) relistArtist(ctx context.Context, item, artistPID model.PID, artist model.CreditArtist) ([]meta.Credited, map[string]bool, error) {
	credits, err := l.store.ItemCredits(ctx, item)
	if err != nil {
		return nil, nil, err
	}
	book := slices.ContainsFunc(credits, func(c model.Contributor) bool { return c.Role == model.RoleAuthor })
	var out []meta.Credited
	in := map[string]bool{}
	for _, field := range []string{"artist", "album_artist"} {
		role := model.ContributorRole(field)
		if book {
			role = model.RoleAuthor
		}
		in[field] = slices.ContainsFunc(credits, func(c model.Contributor) bool { return c.Role == role && c.ArtistPID == artistPID })
		c := meta.Credited{Field: field, Book: book, Relist: true, Artists: []model.CreditArtist{artist}, Lookup: l.lookupArtist(ctx)}
		if c.KeepEach, err = l.store.IsFieldLocked(ctx, item, model.TagLockField(model.CreditListTagKey(field))); err != nil {
			return nil, nil, err
		}
		out = append(out, c)
	}
	return out, in, nil
}

// idRefusals names the credits a file could not take an artist's id beside: one that also names
// people no id is known for, or one that does not name the artist though the catalog does (in),
// whose own write is owed. One of the two is enough for a file that can name them in either, a
// book's or a copy.
func idRefusals(credits []model.CreditWrite, artist model.CreditArtist, in map[string]bool, either bool) []keyRefusal {
	took := func(c model.CreditWrite) bool {
		return slices.ContainsFunc(c.Is.IDs, func(have string) bool { return strings.EqualFold(have, artist.MBID) })
	}
	if artist.MBID == "" || either && slices.ContainsFunc(credits, took) {
		return nil
	}
	named := func(name string) bool {
		key := identity.NameKey(name)
		return key == identity.NameKey(artist.Name) || slices.Contains(artist.Keys, key)
	}
	var out []keyRefusal
	for _, c := range credits {
		why := ""
		switch {
		case took(c):
		case slices.ContainsFunc(c.Lacks, named):
			out = append(out, listRefusal("waxbin.EditEntity", c))
		case in[c.Field] && (!either || c.Field == "album_artist"):
			why = "the file does not name the artist there yet: its credit was edited in the catalog and not written"
		}
		if why != "" {
			out = append(out, keyRefusal{key: meta.CreditIDsKey(c.Field), err: waxerr.New(waxerr.CodeUnsupported, "waxbin.EditEntity", why)})
		}
	}
	return out
}

// listRefusals names the credits of a file that a write left without a list of ids for want of somebody's.
// A list in one of the two is enough for a book's file, which can name its authors in either.
func listRefusals(op string, credits []model.CreditWrite, either bool) []keyRefusal {
	if either && slices.ContainsFunc(credits, func(c model.CreditWrite) bool { return len(c.Lacks) == 0 && len(c.Is.IDs) > 0 }) {
		return nil
	}
	var out []keyRefusal
	for _, c := range credits {
		if len(c.Lacks) > 0 {
			out = append(out, listRefusal(op, c))
		}
	}
	return out
}

// listRefusal says who kept a credit's ids out of a file.
func listRefusal(op string, c model.CreditWrite) keyRefusal {
	unknown := slices.DeleteFunc(slices.Clone(c.Without), func(name string) bool { return slices.Contains(c.Found, name) })
	var why []string
	if len(unknown) > 0 {
		why = append(why, "none is known for "+strings.Join(unknown, ", "))
	}
	reason := model.ReasonArtistIDUnknown
	if len(c.Found) > 0 {
		why = append(why, "nobody has confirmed the one found for "+strings.Join(c.Found, ", "))
		if len(unknown) == 0 {
			reason = model.ReasonArtistIDUnconfirmed
		}
	}
	return keyRefusal{key: meta.CreditIDsKey(c.Field), err: waxerr.New(waxerr.CodeUnsupported, op,
		"a file lists an id for everybody it credits or for nobody, and "+strings.Join(why, " and ")).WithReason(reason)}
}

// entityClearKey names the owed key of the id an mbid clear strips from the files. An album
// clear takes MUSICBRAINZ_ALBUMID and a release-group clear MUSICBRAINZ_RELEASEGROUPID, and
// neither touches the other's.
//
// Leaving the other id alone is the point of the rule. A release-group clear re-keys only
// the albums whose own key embeds the group segment and leaves an album keyed on its own
// release id standing (dependentAlbumsTx), so a member that keeps its release id
// re-resolves onto that same intact row. Stripping it as well would mint a heuristic twin
// and drain the identified album of its art and curation. Detach strips the album's id,
// and the release group's when the member left the group too, because it pulls one member
// out of the identified chain, which is a different gesture with a different answer.
func entityClearKey(entityType model.MergeEntity, edits map[string]string) (string, bool) {
	if v, ok := edits["mbid"]; !ok || strings.TrimSpace(v) != "" {
		return "", false
	}
	switch entityType {
	case model.MergeAlbum:
		return model.OwedAlbumMBID, true
	case model.MergeReleaseGroup:
		return model.OwedReleaseGroupMBID, true
	case model.MergeArtist:
		return model.OwedArtistMBID, true
	}
	return "", false
}

// foundValuesOwed are the owed keys of the album values enrichment finds by the album's id and
// writes in the files.
var foundValuesOwed = []string{model.AlbumValueOwed("label"), model.AlbumValueOwed("barcode"),
	model.AlbumValueOwed("catalog_number"), model.AlbumValueOwed("country")}

// stripTags are the tags on disk an owed key whose row can carry a strip names.
func stripTags(key string) []meta.TagEdit {
	switch key {
	case model.OwedAlbumMBID:
		return []meta.TagEdit{{Key: albumIDTagKey}}
	case model.OwedReleaseGroupMBID:
		return []meta.TagEdit{{Key: groupIDTagKey}}
	}
	if field, ok := strings.CutPrefix(key, "album."); ok {
		return []meta.TagEdit{{Key: entityTagKey(model.MergeAlbum, field)}}
	}
	var out []meta.TagEdit
	keys, _ := meta.BookFieldTagKeys(key)
	for _, k := range keys {
		out = append(out, meta.TagEdit{Key: k, Book: true})
	}
	return out
}

// stripOwed writes what files owe the strip of under keys, with the value edits riding along,
// and pays it once a write lands. Each file takes off, per key, what its owed row records, which
// is noted only where the file can hold it, and the lists beside its credits go with credited
// (applyCredited). A strip of every value clears the tag, and any other comes off by value
// (meta.TagEdit.Drop), so a file naming an id nobody took back, such as one a merge brought in,
// keeps it. A tag the value edits set is replaced whole, unless they give it the value the file is
// to give up, as a form sent back whole does: the catalog took that value from the edit. Files taking the same edits are written
// in one pass, and a file with nothing to write is left out.
func (l *Library) stripOwed(ctx context.Context, op string, files []model.ItemFileRef, keys []string,
	values []meta.TagEdit, credited []meta.Credited, refusals, settles []string, wbErr *WriteBackError) error {
	pids := make([]model.PID, len(files))
	for i, ref := range files {
		pids[i] = ref.FilePID
	}
	owed := make(map[string]map[model.PID]model.OwedStrip, len(keys))
	for _, key := range keys {
		strips, err := l.store.OwedStrips(ctx, key, pids)
		if err != nil {
			if ctx.Err() != nil {
				return waxerr.FromContext(op, ctx.Err(), waxerr.CodeCanceled)
			}
			wbErr.Failures = append(wbErr.Failures, WriteBackFailure{Reason: "write-back could not run: " + err.Error()})
			return nil
		}
		owed[key] = strips
	}
	type pass struct {
		edits  []meta.TagEdit
		strips []string
		files  []model.ItemFileRef
	}
	var passes []*pass
	bySignature := map[string]*pass{}
	for _, ref := range files {
		edits := slices.Clone(values)
		var strips []string
		var sig strings.Builder
		for _, key := range keys {
			strip := owed[key][ref.FilePID]
			if strip.Empty() {
				continue
			}
			for _, e := range stripTags(key) {
				if i := slices.IndexFunc(edits, func(v meta.TagEdit) bool { return v.Key == e.Key }); i >= 0 {
					if strip.All || len(edits[i].Values) == 0 || slices.ContainsFunc(edits[i].Values, func(v string) bool {
						return !slices.ContainsFunc(strip.Values, func(s string) bool { return strings.EqualFold(s, v) })
					}) {
						continue
					}
					edits = slices.Delete(edits, i, i+1)
				}
				if !strip.All {
					e.Drop = strip.Values
				}
				edits = append(edits, e)
			}
			strips = append(strips, key)
			fmt.Fprintf(&sig, "%s=%t%q;", key, strip.All, strip.Values)
		}
		if len(edits) == 0 && len(credited) == 0 {
			continue
		}
		p := bySignature[sig.String()]
		if p == nil {
			p = &pass{edits: edits, strips: strips}
			bySignature[sig.String()] = p
			passes = append(passes, p)
		}
		p.files = append(p.files, ref)
	}
	for _, p := range passes {
		if err := l.writeBackFiles(ctx, op, model.OriginEdit, p.files, wbErr, refusals, settles,
			func(w *meta.Writer, f *model.File) (fileWrite, error) {
				res, err := l.applyCredited(ctx, w, f, p.edits, credited)
				if err != nil {
					return fileWrite{}, err
				}
				return fileWrite{res: res, strips: p.strips, refused: listRefusals(op, res.Credits, len(credited) > 0 && credited[0].Book)}, nil
			}); err != nil {
			return err
		}
	}
	return nil
}

// entityTagEditsForFields maps a committed entity edit to the on-disk tags that fan out
// across the member files. A field with no fanned tag is skipped: a type stays DB-only, and
// an artist's id goes beside the artist's credits (writeBackArtist). A cleared id is skipped
// too, since what a clear takes off the files is stripOwed's business, not a value fan.
// Values are in the form the catalog holds them (model.EntityEditReport.Values), a label or catalog
// number going in as a value each. An empty one clears its tag.
func entityTagEditsForFields(entityType model.MergeEntity, edits map[string]string) []meta.TagEdit {
	out := make([]meta.TagEdit, 0, len(edits))
	for field, value := range edits {
		key, ok := meta.EntityFieldTagKey(entityType, field)
		if !ok || field == "mbid" && strings.TrimSpace(value) == "" {
			continue
		}
		e := meta.TagEdit{Key: key}
		v := strings.TrimSpace(value)
		switch {
		case v == "":
		case field == "label" || field == "catalog_number":
			e.Values = model.EditionValues(v)
		default:
			e.Values = []string{v}
		}
		out = append(out, e)
	}
	return out
}

// entityIDHeld is why an album's or a release group's id cannot go on its member files,
// or "" when every one of them can take it: on disk, in a writable library, backing its
// item alone as a whole file, and taking the write's edits with the id's key (idKey)
// stored as given, as the tag writer judges a write prepared and not made (meta.Writer
// Check, which also asks whether the file can be replaced now). The id goes on all of
// them or none, since a catalog rebuilt from a half-written album would key the tagged
// members apart from the rest.
func (l *Library) entityIDHeld(ctx context.Context, files []model.ItemFileRef, edits []meta.TagEdit, idKey string) string {
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return "the libraries could not be read: " + err.Error()
	}
	readOnly := readOnlyIDs(libs)
	w := meta.NewWriter()
	for _, ref := range files {
		file, err := l.store.FileByPID(ctx, ref.FilePID)
		if err != nil {
			return ref.DisplayPath + " could not be read: " + err.Error()
		}
		if readOnly[file.LibraryID] {
			return ref.DisplayPath + " is in a read-only library"
		}
		shared, err := l.store.FileSharedOrVirtual(ctx, ref.FilePID)
		if err != nil {
			return ref.DisplayPath + " could not be read: " + err.Error()
		}
		if shared {
			return ref.DisplayPath + " backs several items or a window of a cue rip"
		}
		if _, err := os.Stat(pathx.Long(string(file.Path))); err != nil {
			return ref.DisplayPath + " is not on disk"
		}
		lost, err := w.Check(ctx, string(file.Path), edits)
		if heldForGood(err, lost) {
			l.noteTagWriteRefused(ctx, ref.FilePID, string(file.Path))
		}
		switch {
		case waxerr.Is(err, waxerr.CodeUnsupported):
			return ref.DisplayPath + " cannot take tag writes in its current form"
		case err != nil:
			return ref.DisplayPath + " cannot be written now: " + err.Error()
		case slices.ContainsFunc(lost, func(k string) bool { return strings.EqualFold(k, idKey) }):
			return ref.DisplayPath + " cannot store it"
		}
	}
	return ""
}
