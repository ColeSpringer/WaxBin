package waxbin

import (
	"context"
	"errors"
	"strconv"

	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/waxerr"
)

// This file exposes the structured-curation edit APIs (lyrics, chapters, artwork) on
// the Library facade. The edit is catalog-first: a set records user provenance and, by
// default, locks the artifact so a scan/enrichment pass preserves it. Artwork also
// supports opt-in on-disk write-back, embedding the cover into the backing file(s).

// SetLyrics replaces an item's lyrics with a curated set. Passing nil clears them. The
// lyrics carry their own provenance on the *model.Lyrics: an unstamped set is recorded
// as a user edit. Synced lines are stored in time order whatever order they are sent
// in, lines sent at one time in the order sent, and a time outside 0 to
// model.MaxSyncedLineMS at the nearer end (model.NormalizeSyncedLines). A trimmed track
// takes them on the clock it plays by, as Lyrics gives them, and the lines it had outside the
// trim go with the rest of the old set: an editor that is to keep them reads FileLyrics and
// sends those back. lock is the
// instruction for the "lyrics" field's lock and whose it is (model.LockOn.By), and its
// zero value leaves whatever is stored alone.
func (l *Library) SetLyrics(ctx context.Context, itemPID model.PID, ly *model.Lyrics, lock model.LockWrite, force model.Force) error {
	return l.store.SetItemLyrics(ctx, itemPID, ly, lock, force)
}

// SetChapters replaces a book's user-curated chapters (which win on read over the
// scanned ones). An empty list clears them. The input is a flat book-timeline list
// (StartMS/EndMS, what Chapters returns); for a multi-file book the store splits it
// across the parts, and a list read and set back stays where it was. An edit that
// changes how long a part runs (one dropping curated chapters that held it past its
// audio, or a last chapter ending past the book) moves resume positions and bookmarks
// with their audio. lock is the instruction for the "chapters" field's lock and whose it
// is, as on SetLyrics.
func (l *Library) SetChapters(ctx context.Context, itemPID model.PID, chapters []model.Chapter, lock model.LockWrite, force model.Force) error {
	return l.store.SetItemChapters(ctx, itemPID, chapters, lock, force)
}

// SetTrim gives a track a start and an end inside its own file, in milliseconds of the file,
// for one that opens with talking or runs on after the song. An end of 0 is the file's, and
// both 0 take the trim off. The file is left alone, so a track of a read-only library takes one.
//
// The track then plays from its start to its end: ItemView.DurationMS, the duration_ms field,
// the totals and Location.Span go by them, and so does the clock of its resume positions,
// bookmarks and timed lyrics, read and written. A place outside the trim reads as its nearer
// end, and taking the trim off gives each back. A provider's lyrics are asked for again by the
// new length on the next enrichment pass, unless they are locked. Ones it found by name alone,
// timed for a recording of a length of its own, do not move with the start.
//
// A trim belongs to the audio it was set on. A copy of it plays trimmed in its place, another
// encoding plays whole, and the trim goes when the file comes to hold other audio or the track
// is made a book. A file whose audio cannot be told from its tags has other audio once another
// program writes to it. What is said of the file stays the whole file's: ItemView.FileDurationMS,
// loudness, peaks, the fingerprint, and the length in a PortableRef or an M3U.
//
// It is refused (CodeInvalid) with a reason for each of a book, an episode, a cue track, a track
// with no file, a file whose length or sample rate is unknown, an empty range, and one that is
// not in the file (model.ReasonTrimBook and the ones beside it).
func (l *Library) SetTrim(ctx context.Context, itemPID model.PID, startMS, endMS int64) error {
	// A position still buffered is on the clock of before. One nobody can place any more
	// (CodeNotFound) is dropped by the flush.
	if err := l.playback.Flush(ctx); err != nil && !waxerr.Is(err, waxerr.CodeNotFound) {
		return err
	}
	return l.store.SetTrim(ctx, itemPID, startMS, endMS)
}

// ArtEditOptions configures an artwork edit, mirroring EditOptions.
type ArtEditOptions struct {
	// WriteBack also embeds a front cover into the backing file(s) on disk. It is off
	// by default, so a cover edit is catalog-only unless the caller opts in.
	WriteBack bool
	// Lock is the instruction for the entity's "art" lock, which guards the front
	// cover alone. The zero value leaves the stored lock exactly as it stands, so a
	// caller that only meant to change the picture cannot clobber a pin it never read;
	// the CLI states LockOn or LockOff explicitly.
	Lock model.LockChange
	// LockBy is whose lock a LockOn sets, nil for the edit's own.
	LockBy *model.Attribution
	// Force passes the lock on the slot for this one write, every one or a service's alone. It
	// skips the lock check and nothing else: the lock itself still follows Lock.
	Force model.Force
	// Source is where the image came from (tag|sidecar|user|enrichment|feed|generated).
	// Empty records a user set, which is what a person at a keyboard is.
	Source model.ProvenanceSource
	// Provider names the service that supplied an enrichment cover. An enrichment
	// source without one is refused; every other source must leave it empty.
	Provider string
	// SourceURL is where a fetched cover was fetched from. Empty otherwise.
	SourceURL string
	// Format names the image's format for bytes no decoder here recognizes, which after
	// jpeg/png/gif/webp/bmp/tiff means an exotic one a caller knows from the transport
	// that handed it over. It is a fallback, never an override: a format read from the
	// bytes always wins, so naming png over JPEG bytes stores jpeg. It is ignored on a
	// clear. Either a short token or an image media type is accepted (see
	// art.NormalizeFormat), and anything that is neither normalizes away to no hint at
	// all.
	//
	// One consequence is worth knowing, because it is not this field's rule: art_source
	// is content-addressed, so the first write of a given picture fixes the format every
	// later attach of those same bytes reports. Naming the same bytes differently a
	// second time is accepted and changes nothing.
	Format string
}

// Attribution is the store-side value the three provenance fields describe. See
// EditOptions.Attribution.
func (o ArtEditOptions) Attribution() model.Attribution {
	return model.Attribution{Source: o.Source, Provider: o.Provider, SourceURL: o.SourceURL}
}

// SetItemArt sets (or, with empty bytes, clears) one artwork role on a track/book
// item from raw image bytes. An empty role means the front cover, whose lock is the
// item's "art" field and also guards the scan's cover re-derive; every other role has
// a lock of its own under "art.<role>", so opts.Lock and opts.Force mean the same
// thing in each. A clear deletes only the named role and records the lock asked for,
// which is how a slot is held empty. The cover is recorded under opts.Source, so a caller that fetched the
// picture itself is not reported as having chosen it by hand, and under opts.Format
// when the bytes cannot name their own format. This facade is where a format hint is
// normalized, for every path (the CLI and the proxy handler both arrive here), so no
// layer below it folds a second time. With opts.WriteBack the
// cover is also embedded into the item's backing file, or into every part of a
// multi-file book so an external player sees the same cover on each part; only the
// front cover has an embedded representation, so write-back with any other role is
// refused with CodeInvalid before anything is written. A file that cannot be written is
// reported through a *WriteBackError while the catalog edit stands.
func (l *Library) SetItemArt(ctx context.Context, itemPID model.PID, role model.ArtRole, raw []byte, opts ArtEditOptions) error {
	if role == "" {
		role = model.ArtRoleFront
	}
	// Validate the role before the write-back refusal below, so an unknown role
	// gets the real diagnosis instead of advice to drop the write-back flag.
	if !role.Valid() {
		return waxerr.New(waxerr.CodeInvalid, "waxbin.SetItemArt", "unknown art role: "+string(role))
	}
	// The refusal happens before any write, because a half-applied case (catalog
	// row committed, embed failed on every file) would otherwise be the normal
	// outcome of this flag combination.
	if opts.WriteBack && role != model.ArtRoleFront {
		return waxerr.New(waxerr.CodeInvalid, "waxbin.SetItemArt",
			"write-back embeds only the front cover; set role "+string(role)+" without it")
	}
	stored, err := l.store.SetItemArt(ctx, itemPID, role, raw, art.NormalizeFormat(opts.Format),
		opts.Attribution(), opts.Lock.By(opts.LockBy), opts.Force)
	if err != nil {
		return err
	}
	if !opts.WriteBack {
		return nil
	}
	return l.writeBackItemArt(ctx, itemPID, stored)
}

// SetEntityArt sets a durable image on a non-item entity (album, artist, release
// group, genre, podcast, or playlist) under one role (empty = front; the closed
// model.ArtRole vocabulary, validated by the store). This makes album art durable:
// ResolveArt prefers it over the read-derived track cover. Every role honours
// opts.Lock, which is what keeps a chosen cover through an enrich --force and a podcast
// feed's next image-URL change, and an auxiliary image through the pass that would
// otherwise fill its slot; a locked slot is refused without opts.Force. The cover
// is recorded under opts.Source, so a generated playlist mosaic no hand ever touched
// does not report itself as a user cover. With opts.WriteBack an album front cover is
// also embedded into every member track's file; other entity covers stay catalog-only
// on disk (they have no single natural file target), and a non-front role is refused
// with write-back for the same reason an item's is.
//
// One consequence of the album write-back is worth knowing. Embedding the chosen cover
// into every member track's file means the next scan reads it back as that track's own
// tag cover, so the track rung reports source "tag" while the album rung still reports
// "user". Both are accurate, since the track's cover genuinely is a tag by then.
func (l *Library) SetEntityArt(ctx context.Context, entityType model.ArtEntity, entityPID model.PID, role model.ArtRole, raw []byte, opts ArtEditOptions) error {
	if role == "" {
		role = model.ArtRoleFront
	}
	// Same ordering as SetItemArt: an unknown role reports itself, not the
	// write-back restriction.
	if !role.Valid() {
		return waxerr.New(waxerr.CodeInvalid, "waxbin.SetEntityArt", "unknown art role: "+string(role))
	}
	if opts.WriteBack && role != model.ArtRoleFront {
		return waxerr.New(waxerr.CodeInvalid, "waxbin.SetEntityArt",
			"write-back embeds only the front cover; set role "+string(role)+" without it")
	}
	stored, err := l.store.SetEntityArt(ctx, entityType, entityPID, role, raw, art.NormalizeFormat(opts.Format),
		opts.Attribution(), opts.Lock.By(opts.LockBy), opts.Force)
	if err != nil {
		return err
	}
	if !opts.WriteBack || entityType != model.ArtAlbum {
		return nil
	}
	return l.writeBackAlbumArt(ctx, entityPID, stored)
}

// ArtLocked reports whether an entity's slot in one role is held against an automatic
// fill, under its own lock or the entity's whole front-cover one; an empty role means
// the front cover. It is what turns a bare "no art" into an explanation, since a cleared
// and locked slot leaves nothing else to see, and it reports the same lock ArtRoles
// does. A hand-set image in an auxiliary role answers to that role's lock alone, so a
// locked reading here does not always mean the next SetEntityArt will be refused.
func (l *Library) ArtLocked(ctx context.Context, entityType model.ArtEntity, entityPID model.PID, role model.ArtRole) (bool, error) {
	return l.store.ArtLocked(ctx, entityType, entityPID, role)
}

// SetArtLock sets or clears an entity's art lock in one role without touching the
// image. SetEntityArt cannot express that, since it always writes the slot as well, so
// this is the way out of a slot that was cleared and locked. An empty role means the
// front cover, whose lock also gates enrichment's fills in the other roles; for a track
// entity that is the same row `Lock(pid, "art")` writes, and an auxiliary role is the
// row `Lock(pid, "art.<role>")` writes.
//
// The report says whether the slot's own pin actually moved and whether the slot is
// still locked afterwards, so a caller can tell an unlock that opened the slot from one
// that released a role's pin while the entity's whole art pin kept it shut. opts.By is whose
// lock it is, which an unlock has no use for.
func (l *Library) SetArtLock(ctx context.Context, entityType model.ArtEntity, entityPID model.PID, role model.ArtRole, lock bool, opts LockOptions) (model.ArtLockChange, error) {
	return l.store.SetArtLock(ctx, entityType, entityPID, role, lock, opts.By)
}

// SetArtPlaceholder marks a stored picture as standing in for a cover, or unmarks it.
// hash is the picture's SourceHash, or the hash it arrived under where it was stored
// scaled down. A track or a book shows a marked picture while no real cover is found up
// to its release group, and the album it is on stays open to a fetched cover. The mark
// is the picture's, so it holds wherever the same bytes are a track's or a book's cover,
// and it is read in that slot alone. A file whose tags hold a marked picture states a
// cover file beside it instead, from the next scan, since only a read sees that file; an
// unmark gives the file its picture back at once. An unmark is remembered: an import
// that would mark the picture again leaves it. It reports whether the mark moved.
func (l *Library) SetArtPlaceholder(ctx context.Context, hash string, on bool) (bool, error) {
	return l.store.SetArtPlaceholder(ctx, hash, on)
}

// writeBackItemArt embeds (or clears) the cover the catalog now holds for an item, the
// bytes its set handed back, into its backing file. It runs after the catalog edit
// committed, so a refusal or failure is reported as a *WriteBackError rather than a hard
// error.
func (l *Library) writeBackItemArt(ctx context.Context, itemPID model.PID, cover []byte) error {
	edits := artEditDesc(cover)
	// Embed into every backing file, not just the primary part: a multi-file audiobook
	// keeps the same cover in each part by convention, so writing only the primary would
	// leave the other parts showing a stale cover to an external player. A track or a
	// single-file book has one file, so this is unchanged for them.
	files, err := l.store.ItemFiles(ctx, itemPID)
	if err != nil {
		return writeBackSetupFailure(itemPID, edits, err)
	}
	if len(files) == 0 {
		return (&WriteBackError{ItemPID: itemPID, Edits: edits}).noFiles()
	}
	return l.writeBackPicture(ctx, "waxbin.SetItemArt", itemPID, edits, files,
		meta.PictureEdit{Clear: len(cover) == 0, Data: cover}, model.OwedArt)
}

// writeBackAlbumArt fans a committed album cover, the bytes its set handed back, across
// every member track's file, less those that take only the album's ids (model.AlbumTarget).
// SetEntityArt calls it for an album alone: an artist, release group, genre, podcast, or
// playlist cover stays durable in the catalog with no on-disk target.
func (l *Library) writeBackAlbumArt(ctx context.Context, albumPID model.PID, cover []byte) error {
	edits := artEditDesc(cover)
	files, err := l.store.EntityMemberFiles(ctx, model.MergeAlbum, albumPID)
	if err != nil {
		return writeBackSetupFailure(albumPID, edits, err)
	}
	return l.writeBackPicture(ctx, "waxbin.SetEntityArt", albumPID, edits, files,
		meta.PictureEdit{Clear: len(cover) == 0, Data: cover}, model.OwedAlbumArt)
}

// writeBackPicture applies a cover embed/clear across files through the shared
// per-file write-back engine, returning a *WriteBackError on any refusal or failure. An
// empty file set is a clean no-op (the album had no member files); a caller that needs
// to report a missing file for a single item does so before calling this.
func (l *Library) writeBackPicture(ctx context.Context, op string, refPID model.PID, edits map[string]string, files []model.ItemFileRef, pedit meta.PictureEdit, owed string) error {
	if len(files) == 0 {
		return nil
	}
	wbErr, err := l.embedPicture(ctx, op, refPID, files, pedit.Data, []string{owed})
	if err != nil {
		return err
	}
	wbErr.Edits = edits
	return wbErr.result()
}

// embedPicture puts cover in files as their front, or takes that out where it is empty, which pays owed.
func (l *Library) embedPicture(ctx context.Context, op string, refPID model.PID, files []model.ItemFileRef, cover []byte, owed []string) (*WriteBackError, error) {
	wbErr := &WriteBackError{ItemPID: refPID}
	return wbErr, l.writeBackFiles(ctx, op, model.OriginEdit, files, wbErr, nil, owed,
		func(w *meta.Writer, f *model.File) (fileWrite, error) {
			res, err := w.ApplyPicture(ctx, string(f.Path), meta.PictureEdit{Clear: len(cover) == 0, Data: cover})
			return fileWrite{res: res, picture: true}, err
		})
}

// artEditDesc is the WriteBackError.Edits record for a cover write-back (art has no
// scalar value; this names the operation for the diagnostic and the error message).
func artEditDesc(raw []byte) map[string]string {
	if len(raw) == 0 {
		return map[string]string{"art": "cleared"}
	}
	return map[string]string{"art": "set (" + strconv.Itoa(len(raw)) + " bytes)"}
}

// TagEditOptions configures a custom-tag edit, mirroring EditOptions.
type TagEditOptions struct {
	// WriteBack also writes the tag into the item's backing files, every part of a book
	// included. It is off by default, so an edit is catalog-only unless the caller opts in.
	WriteBack bool
	// Lock is the instruction for the "tag.<KEY>" field's lock, which guards the tag
	// against a scan re-deriving it from the file. The zero value leaves the stored
	// lock alone; the CLI states LockOn or LockOff explicitly.
	Lock model.LockChange
	// LockBy is whose lock a LockOn sets, nil for the edit's own.
	LockBy *model.Attribution
	// Force passes the lock on a custom tag, every one or a service's alone.
	Force model.Force
	// Source is where the values came from; empty records a user edit, and a bulk
	// cleanup records model.SourceNormalize (see EditOptions.Source).
	Source model.ProvenanceSource
	// Provider names the service that supplied an enrichment value, and is required
	// with that source and refused with any other.
	Provider string
}

// Attribution is the store-side value Source and Provider describe. See
// EditOptions.Attribution.
func (o TagEditOptions) Attribution() model.Attribution {
	return model.Attribution{Source: o.Source, Provider: o.Provider}
}

// TagsResult reports a SetItemTags call.
type TagsResult struct {
	// Tags are the keys as stored, canonical and in the order given, each with the number
	// of values it holds after trimming (0 for a clear).
	Tags []model.StoredTag
	// Written counts the files the write-back rewrote, each once: a file that took none of
	// the keys, or held every value already, is not rewritten.
	Written int
}

// SetItemTags replaces several custom tags' ordered values on an item in one catalog
// write, recording opts.Source (empty means a user edit) and opts.Lock on each
// "tag.<KEY>" field so a scan does not re-derive it from the file. An edit with empty (or
// whitespace-only) values clears its tag. Keys are normalized to canonical uppercase; a
// reserved key (one WaxBin owns through the scalar, credit, or identifier APIs), a key
// given twice, and a locked key without opts.Force refuse the whole call before anything
// changes.
//
// With opts.WriteBack the stored values are also written into the backing files once the
// catalog edit commits, each file rewritten once with every key. A file whose format would
// write a key onto another field (TCMP on an MP3), or change another field writing it, is
// written a key at a time instead, so that key is refused there alone while the others go
// in. A file that cannot take a key is reported the way EditFields reports one: a
// *WriteBackError beside the result, with the edit standing, its failure naming the key
// when the file's other keys went in. A key WaxLabel writes onto another field on every
// format (YEAR is the recording date) is refused with CodeInvalid before anything changes,
// a clear included.
func (l *Library) SetItemTags(ctx context.Context, itemPID model.PID, edits []model.TagEdit, opts TagEditOptions) (TagsResult, error) {
	const op = "waxbin.SetItemTags"
	if opts.WriteBack {
		// The list the store reads to owe such a key nothing decides it here too; WaxLabel
		// only names the field.
		for _, e := range edits {
			canon, ok := model.CanonicalTagKey(e.Key)
			if !ok || !model.IsRetargetedTagKey(canon) {
				continue
			}
			to, _ := meta.RetargetedTagKey(canon)
			msg := "tag key " + canon + " is written to a file as " + to
			if model.IsReservedTagKey(to) {
				msg += ", which WaxBin keeps as a field of its own rather than a custom tag"
			} else {
				msg += "; set the tag as " + to
			}
			return TagsResult{}, waxerr.New(waxerr.CodeInvalid, op, msg)
		}
	}
	stored, err := l.store.SetItemTags(ctx, itemPID, edits, opts.Attribution(), opts.Lock.By(opts.LockBy), opts.Force)
	res := TagsResult{Tags: stored}
	if err != nil || !opts.WriteBack {
		return res, err
	}
	writes := make([]meta.TagEdit, len(stored))
	for i, t := range stored {
		writes[i] = meta.TagEdit{Key: t.Key, Values: model.CleanTagValues(edits[i].Values)}
	}
	settles, apply := customTagWrite(ctx, writes, &res.Written)
	err = l.writeBackItemFiles(ctx, op, itemPID, settles, apply)
	return res, err
}

// customTagWrite is the write of custom tags in one file, which counts in written the files it changed,
// and the owed fields it pays.
func customTagWrite(ctx context.Context, writes []meta.TagEdit, written *int) ([]string, fileApply) {
	settles := make([]string, len(writes))
	for i, w := range writes {
		settles[i] = model.TagLockField(w.Key)
	}
	return settles, func(w *meta.Writer, f *model.File) (fileWrite, error) {
		wr, err := w.ApplyCustomTags(ctx, string(f.Path), writes)
		if err != nil {
			return fileWrite{}, err
		}
		if wr.Changed {
			*written++
		}
		if len(wr.Refused) == 0 {
			return fileWrite{res: &wr.WriteResult}, nil
		}
		return refusedKeys(wr, writes), nil
	}
}

// refusedKeys is the write-back outcome of a file that refused some of writes: the rewrite,
// unless every key was refused, each refusal, and the owed fields the file pays, each key
// that went in and each its format can never carry.
func refusedKeys(wr *meta.CustomTagsResult, writes []meta.TagEdit) fileWrite {
	fw := fileWrite{settles: make([]string, 0, len(writes))}
	if len(wr.Refused) < len(writes) {
		fw.res = &wr.WriteResult
	}
	for _, w := range writes {
		err, refused := wr.Refused[w.Key]
		if !refused || errors.Is(err, meta.ErrNotCustomTag) {
			fw.settles = append(fw.settles, model.TagLockField(w.Key))
		}
		if refused {
			fw.refused = append(fw.refused, keyRefusal{key: w.Key, err: err})
		}
	}
	return fw
}

// ItemTags returns an item's custom tags (the non-standard frames WaxBin's model does
// not map, plus user-set tags), grouped by key.
func (l *Library) ItemTags(ctx context.Context, itemPID model.PID) ([]model.ItemTag, error) {
	return l.store.ItemTags(ctx, itemPID)
}

// TagKeys returns every custom-tag key in the catalog with the number of distinct items
// carrying it, most-used first. It is the discovery primitive for custom-tag browse
// dimensions: list the keys, then facet or filter on tag.<KEY>.
func (l *Library) TagKeys(ctx context.Context) ([]read.TagKeyCount, error) {
	return l.store.TagKeys(ctx)
}
