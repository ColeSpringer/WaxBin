package waxbin

import (
	"context"
	"slices"

	"github.com/colespringer/waxbin/model"
)

// This file exposes the per-member detach on the Library facade: pulling one track off
// an album chain a MusicBrainz id pins it to and onto the heuristic chain its own tags
// and folder imply. The whole-entity counterpart is clearing that id through EditEntity.

// DetachOptions controls a detach.
type DetachOptions struct {
	// WriteBack also strips from the member's own files the release and release-group
	// ids they name of what it left, or that lead back to it by a merge's fold. Without it
	// the catalog change is the whole detach, and a file naming the release still does, so
	// a scan that re-resolves the item adopts it back until a detach with WriteBack strips
	// them.
	WriteBack bool
}

// Detach moves one track off an album chain that carries a MusicBrainz id, its own
// release id or an mbid-keyed release group above it, and onto the heuristic album chain
// its own tags and folder imply, reporting the album it left and the album and release
// group it landed on. A non-track item, a member of a chain with no MusicBrainz id, a
// member the detach would leave on its album (its own tags and folder put it on an album
// holding its id in its column alone, or lead back to one through a merge's fold), and an
// album's last member are all refused with CodeInvalid, each refusal saying what to do
// instead, with a model.ReasonDetach reason of its own and a *model.DetachRefusal naming the
// album and release group and which of them holds the id.
//
// A member that stays on an album only because its id, or its group's, is locked
// (EntityEditOptions.Lock) goes to the album its files name, which keep their ids.
//
// With opts.WriteBack the member's files also lose the MUSICBRAINZ_ALBUMID tag, and the
// MUSICBRAINZ_RELEASEGROUPID tag when the member left its release group too, each on a
// file naming an id of what it left, which is what makes the detach survive a rescan. A
// file naming none owes nothing. What enrichment wrote in the files by the id of the album
// goes with it. The report's StripsOwed and ValuesOwed count the files still owing one and the
// other once the call is done. Write-back runs after the catalog change committed, so a file
// that cannot be written is reported through a *WriteBackError while the detach itself
// stands.
//
// A member the detach would leave where it is, its album and release group holding no id
// or its own tags or a merge's fold keeping it on its album, while its files still owe a
// strip, a detach's or an mbid clear's, is detached again with opts.WriteBack to pay it:
// the files lose what their owed rows say, the catalog is untouched, and the report's
// OldAlbumPID is empty.
// Without opts.WriteBack that member is refused. A member whose chain still holds an id
// that it would leave, as an album's do after its clear when their files also name a
// release group, is detached as usual.
func (l *Library) Detach(ctx context.Context, itemPID model.PID, opts DetachOptions) (*model.DetachReport, error) {
	rep, err := l.store.DetachItemFromMBIDAlbum(ctx, itemPID, opts.WriteBack)
	if err != nil {
		return nil, err
	}
	var wbErr error
	if opts.WriteBack {
		wbErr = l.writeBackDetach(ctx, rep)
	}
	ctx = context.WithoutCancel(ctx) // a canceled write-back leaves strips to report
	files, err := l.store.ItemFiles(ctx, itemPID)
	rep.StripsOwed = l.stripsOwed(ctx, files, err, releaseIDsOwed...)
	rep.ValuesOwed = l.stripsOwed(ctx, files, err, foundValuesOwed...)
	return rep, wbErr
}

// releaseIDsOwed are the owed keys of the two MusicBrainz release ids a detach takes off
// the files (model.DiagTagWriteOwed).
var releaseIDsOwed = []string{model.OwedAlbumMBID, model.OwedReleaseGroupMBID}

// writeBackDetach takes off a detached member's files the release ids their owed rows
// name: each tag whole that the detach left and the file names, what enrichment wrote in the
// file by the album's, and what an earlier strip still owes, which is all a call that only
// finished one has.
func (l *Library) writeBackDetach(ctx context.Context, rep *model.DetachReport) error {
	files, err := l.store.ItemFiles(ctx, rep.ItemPID)
	if err != nil {
		return writeBackSetupFailure(rep.ItemPID, nil, err)
	}
	wbErr := &WriteBackError{ItemPID: rep.ItemPID}
	if len(files) == 0 {
		return wbErr.noFiles()
	}
	if err := l.stripOwed(ctx, "waxbin.Detach", files, slices.Concat(releaseIDsOwed, foundValuesOwed), nil, nil, nil, nil, wbErr); err != nil {
		return err
	}
	return wbErr.result()
}
