package waxbin

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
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
	// RELEASECOUNTRY and ALBUMSORT, a release group's MUSICBRAINZ_RELEASEGROUPID, and an
	// artist's ARTISTSORT. An id goes on every member file or none (meta.EntityFieldTagKey).
	// A release group's type and an artist's id stay DB-only. Clearing an album's or a
	// release group's mbid strips that one id from the member files, which is what makes
	// the clear survive the next scan that re-resolves them, and with it any id an earlier
	// clear left owed on them.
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
	Lock model.LockChange
	// Force overrides a locked entity field.
	Force bool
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
// the entity MBIDs, plus the release-group type). It records opts.Source (empty means a
// user edit) and applies opts.Lock to each edited field. The catalog write is atomic. A
// field that does not apply to the entity type, or an invalid value, is rejected; a
// locked field returns CodeLocked unless opts.Force is set. Clearing an mbid re-keys the
// entity chain, and when that lands on a heuristic twin the entity merges into it, which
// the returned report names so a caller does not go on talking about a pid that is gone;
// only such a merging clear is refused alongside another field, with CodeConflict naming
// the survivor to edit instead, since the merge deletes the row those other values were
// written to. The report's Merges names every entity the clear merged into another, each
// with the one it went into: the entity itself when it merged into its twin, and every
// album the re-key carried onto a key another album held. Moving an artist's or a release
// group's id, a clear or a correction, takes back what enrichment matched on the old one
// and queues the entity to be decided again under the id it holds; an artist cleared with
// the lock on is still asked by name, and that match lands nothing on it, nor is a portrait
// fetched for it by name.
//
// With opts.WriteBack the edited values that round-trip through a rescan are also fanned
// out across the entity's member files' on-disk tags, and an album's or a release group's
// mbid clear strips that id from the member files that name it: every file for the id the
// key was anchored on, which member tags gave, and for an id in the column, the files a
// write put it on, enrichment's tag write or a set's write-back. The strip is what makes
// the clear durable: without it those files still name the id, so the linkage returns on
// the next scan that re-resolves them, which is their next retag, move, or content change
// rather than every scan. The songs stay on the album without the id, but for one of another
// title that nothing else had put there, which goes to the album its tags name. A clear
// without write-back, or one whose strip a file refused, leaves the strip owed on those files,
// and the next clear with write-back takes it off them too, so repeating the clear (with
// opts.Force while the field is locked) is how it is paid; the report's StripsOwed counts the
// member files still owing it once the call is done. A set
// id is written only when every member file can take it, and is otherwise held from all
// of them and left owed. Write-back runs after the catalog edit committed, so a file that
// cannot be written, or an id held, is reported through a *WriteBackError while the entity
// edit stands. A value edited to what the entity holds changes nothing in the catalog, so
// the same edit with write-back pays it.
func (l *Library) EditEntity(ctx context.Context, entityType model.MergeEntity, entityPID model.PID, edits map[string]string, opts EntityEditOptions) (*model.EntityEditReport, error) {
	rep, err := l.store.EditEntityFields(ctx, entityType, entityPID, edits,
		opts.Attribution(), opts.Lock, opts.Force)
	if err != nil {
		return nil, err
	}
	var wbErr error
	if opts.WriteBack {
		wbErr = l.writeBackEntity(ctx, entityType, entityPID, edits, rep)
	}
	if key, clears := entityClearKey(entityType, edits); clears {
		files, err := l.store.MemberFiles(ctx, rep.MemberPIDs)
		rep.StripsOwed = l.stripsOwed(ctx, files, err, key)
	}
	return rep, wbErr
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
// What a clear strips is paid apart (stripOwedIDs).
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

// writeBackEntity fans a committed entity edit out across the entity's member files'
// on-disk tags: the values that round-trip through a rescan, and for an album's or a
// release group's mbid clear the strip each file owes. Both go into one pass over a file,
// so a clear carrying sibling edits writes each file once. It runs after the catalog edit
// committed, so a refusal or failure is reported as a *WriteBackError rather than a hard
// error. An edit that touched no round-trippable field and cleared no such mbid (a type
// edit, an artist's id) writes nothing to disk and returns nil, since those values are
// DB-only by design.
//
// A set id is held from every file when one of them cannot take it (entityIDHeld): the
// other fields still fan, the id stays owed on every file, and each file is reported with
// the reason under the id's key.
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
	wbErr := &WriteBackError{ItemPID: entityPID, Edits: edits}
	owed := entityOwedKeys(entityType, edits)
	tagKey, writesID := meta.EntityFieldTagKey(entityType, "mbid")
	writesID = writesID && strings.TrimSpace(edits["mbid"]) != ""
	if writesID {
		if reason := l.entityIDHeld(ctx, files, tagEdits, tagKey); reason != "" {
			writesID = false
			reason = "the " + strings.ReplaceAll(string(entityType), "_", " ") + "'s id goes on every member file or none, and " + reason
			tagEdits = slices.DeleteFunc(tagEdits, func(e meta.TagEdit) bool { return e.Key == tagKey })
			owed = slices.DeleteFunc(owed, func(k string) bool { return k == string(entityType)+".mbid" })
			for _, ref := range files {
				wbErr.Failures = append(wbErr.Failures, WriteBackFailure{FilePID: ref.FilePID, Path: string(ref.Path), Key: tagKey, Reason: reason})
			}
		}
	}
	switch {
	case clears:
		// A file strips what its owed row holds: the ids this clear took back that it can
		// name, and an earlier clear's.
		err = l.stripOwedIDs(ctx, "waxbin.EditEntity", files, []string{idKey}, tagEdits, nil, owed, wbErr)
	case len(tagEdits) > 0:
		err = l.writeBackFiles(ctx, "waxbin.EditEntity", model.OriginEdit, files, wbErr, nil, owed,
			wholeFile(func(w *meta.Writer, path string) (*meta.WriteResult, error) {
				return w.Apply(ctx, path, tagEdits)
			}))
	}
	if err != nil {
		return err
	}
	// A file that took the id names it, which a later clear reads from enrichment's stamp
	// when the id is enrichment's.
	if writesID {
		var landed []model.PID
		for _, ref := range files {
			if wbErr.landed[ref.FilePID] {
				landed = append(landed, ref.FilePID)
			}
		}
		if err := l.store.SettleEntityIDWrite(ctx, entityType, entityPID, landed); err != nil {
			l.log.Warn("id stamp after write-back", "entity", string(entityType), "pid", entityPID, "err", err)
		}
	}
	// A track whose file took the artist's ARTISTSORT or the album's ALBUMSORT spells its
	// artist or album that way now, as the next scan of the file would read it.
	if v, ok := edits["sort"]; ok && (entityType == model.MergeArtist || entityType == model.MergeAlbum) {
		var landed []model.PID
		for _, ref := range files {
			if wbErr.landed[ref.FilePID] {
				landed = append(landed, ref.FilePID)
			}
		}
		follow := l.store.FollowArtistSortWrite
		if entityType == model.MergeAlbum {
			follow = l.store.FollowAlbumSortWrite
		}
		// A sort edit never rides a clear that merges (the store refuses the pair), so the
		// entity is still the one the caller named.
		if err := follow(ctx, entityPID, landed, strings.TrimSpace(v)); err != nil {
			l.log.Warn("sort spelling after write-back", "entity", string(entityType), "pid", entityPID, "err", err)
		}
	}
	return wbErr.result()
}

// entityClearKey names the owed key of the id an album's or a release group's mbid clear
// strips from the member files. An album clear takes MUSICBRAINZ_ALBUMID and a
// release-group clear MUSICBRAINZ_RELEASEGROUPID, and neither touches the other's. An
// artist clear re-keys nothing, so it strips nothing.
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
	}
	return "", false
}

// releaseIDTags are the tags the owed release ids name on disk.
var releaseIDTags = map[string]string{
	model.OwedAlbumMBID:        "MUSICBRAINZ_ALBUMID",
	model.OwedReleaseGroupMBID: "MUSICBRAINZ_RELEASEGROUPID",
}

// stripOwedIDs writes what files owe of the release ids keys names, with the value edits
// riding along, and pays it once a write lands. Each file takes off, per key, what its
// owed row records, which a clear or a detach notes only where the file can name the id.
// A strip of every value clears the tag, and ids come off by value (meta.TagEdit.Drop), so
// a file naming an id nobody took back, such as one a merge brought in, keeps it. Files
// taking the same edits are written in one pass, and a file with nothing to write is left
// out.
func (l *Library) stripOwedIDs(ctx context.Context, op string, files []model.ItemFileRef, keys []string,
	values []meta.TagEdit, refusals, settles []string, wbErr *WriteBackError) error {
	pids := make([]model.PID, len(files))
	for i, ref := range files {
		pids[i] = ref.FilePID
	}
	owed := make(map[string]map[model.PID]model.OwedStrip, len(keys))
	for _, key := range keys {
		strips, err := l.store.OwedStrips(ctx, key, pids)
		if err != nil {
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
			e := meta.TagEdit{Key: releaseIDTags[key]}
			if !strip.All {
				e.Drop = strip.IDs
			}
			edits, strips = append(edits, e), append(strips, key)
			fmt.Fprintf(&sig, "%s=%t%q;", key, strip.All, strip.IDs)
		}
		if len(edits) == 0 {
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
			func(w *meta.Writer, path string) (fileWrite, error) {
				res, err := w.Apply(ctx, path, p.edits)
				return fileWrite{res: res, strips: p.strips}, err
			}); err != nil {
			return err
		}
	}
	return nil
}

// entityTagEditsForFields maps a committed entity edit to the on-disk tags that fan out
// across the member files. A field with no fanned tag (a type, an artist's id) is
// skipped: those values stay DB-only. A cleared id is skipped too, since what a clear
// takes off the files is stripOwedIDs' business, not a value fan. Values are
// trimmed and identifier-normalized the way the store normalized them before commit
// (barcode and country both dispatch through NormalizeIdentifierField), so the fanned tag
// always carries the stored form. A value empty after trimming clears its tag.
func entityTagEditsForFields(entityType model.MergeEntity, edits map[string]string) []meta.TagEdit {
	out := make([]meta.TagEdit, 0, len(edits))
	for field, value := range edits {
		key, ok := meta.EntityFieldTagKey(entityType, field)
		if !ok || field == "mbid" && strings.TrimSpace(value) == "" {
			continue
		}
		e := meta.TagEdit{Key: key}
		if v, _ := model.NormalizeIdentifierField(field, strings.TrimSpace(value)); v != "" {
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
