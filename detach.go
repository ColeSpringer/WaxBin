package waxbin

import (
	"context"

	"github.com/colespringer/waxbin/model"
)

// This file exposes the per-member detach on the Library facade: pulling one track off
// an album chain a MusicBrainz id pins it to and onto the heuristic chain its own tags
// and folder imply. The whole-entity counterpart is clearing that id through EditEntity.

// DetachOptions controls a detach.
type DetachOptions struct {
	// WriteBack also strips the release and release-group ids from the member's own
	// files. Without it the catalog change is the whole detach, and the file's tags
	// still name the release, so a scan that re-resolves the item adopts it back until a
	// detach with WriteBack strips them.
	WriteBack bool
}

// Detach moves one track off an album chain that carries a MusicBrainz id, its own
// release id or an mbid-keyed release group above it, and onto the heuristic album chain
// its own tags and folder imply, reporting the album it left and the album and release
// group it landed on. A non-track item, a member of a chain with no MusicBrainz id, and
// an album's last member are all refused with CodeInvalid; the last-member refusal names
// the whole-entity mbid clear to use instead.
//
// With opts.WriteBack the member's files also lose their MUSICBRAINZ_ALBUMID and
// MUSICBRAINZ_RELEASEGROUPID tags, which is what makes the detach survive a rescan.
// Write-back runs after the catalog change committed, so a file that cannot be written
// is reported through a *WriteBackError while the detach itself stands.
//
// A member whose album and release group hold no id while its files still owe a strip, a
// detach's or an mbid clear's, is detached again with opts.WriteBack to pay it: the files
// lose what their owed rows say, the catalog is untouched, and the report's OldAlbumPID is
// empty. Without opts.WriteBack that member is refused. A member whose chain still holds an
// id, as an album's do after its clear when their files also name a release group, is
// detached as usual.
func (l *Library) Detach(ctx context.Context, itemPID model.PID, opts DetachOptions) (*model.DetachReport, error) {
	rep, err := l.store.DetachItemFromMBIDAlbum(ctx, itemPID, opts.WriteBack)
	if err != nil {
		return nil, err
	}
	if !opts.WriteBack {
		return rep, nil
	}
	return rep, l.writeBackDetach(ctx, rep)
}

// releaseIDsOwed are the owed keys of the two MusicBrainz release ids a detach takes off
// the files (model.DiagTagWriteOwed).
var releaseIDsOwed = []string{model.OwedAlbumMBID, model.OwedReleaseGroupMBID}

// writeBackDetach takes the release ids a detached member's files owe off them: both
// tags whole after a detach, which also reaches a file the detach could not owe and has it
// refused and reported, and what the owed rows say when the call only finished an earlier
// strip.
func (l *Library) writeBackDetach(ctx context.Context, rep *model.DetachReport) error {
	files, err := l.store.ItemFiles(ctx, rep.ItemPID)
	if err != nil {
		return writeBackSetupFailure(rep.ItemPID, nil, err)
	}
	wbErr := &WriteBackError{ItemPID: rep.ItemPID}
	if len(files) == 0 {
		return wbErr.noFiles()
	}
	var detached map[string]model.OwedStrip
	if rep.OldAlbumPID != "" {
		detached = map[string]model.OwedStrip{model.OwedAlbumMBID: {All: true}, model.OwedReleaseGroupMBID: {All: true}}
	}
	if err := l.stripOwedIDs(ctx, "waxbin.Detach", files, releaseIDsOwed, detached, nil, nil, wbErr); err != nil {
		return err
	}
	return wbErr.result()
}
