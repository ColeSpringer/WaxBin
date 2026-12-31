package waxbin

import (
	"context"
	"slices"

	"github.com/colespringer/waxbin/model"
)

// This file exposes the per-member detach on the Library facade: pulling one track off
// an album chain a MusicBrainz id pins it to and onto the heuristic chain its own tags
// and folder imply. The whole-entity counterpart is clearing that id through EditEntity, and
// the one for a track put on an album by its pid is an edit that names none (model.AlbumTarget).

// DetachOptions controls a detach.
type DetachOptions struct {
	// WriteBack also strips from the member's own files the release and release-group
	// ids they name of what it left, or that lead back to it by a merge's fold. Without it
	// the catalog change is the whole detach, and a file naming the release still does, so
	// a scan that re-resolves the item adopts it back until a detach with WriteBack strips
	// them.
	WriteBack bool
}

// Detach moves one track off an album chain that a MusicBrainz id ties it to, its album's
// release id or its release group's, and onto the heuristic album chain
// its own tags and folder imply, reporting the album it left and the album and release
// group it landed on. A track that somebody put on the album by its pid comes off it too. A
// non-track item, a member no id ties to its album, and one of several members that the detach
// would leave there (its own tags and folder put it on the album, or lead back to it through a
// fold) are refused with CodeInvalid, each refusal saying what to do
// instead, with a model.ReasonDetach reason of its own and a *model.DetachRefusal naming the
// album and release group and which of them holds the id.
//
// An album's only track takes the album along. It gives up its MusicBrainz id and what was found by
// it, keeps its pid, its star and a cover somebody chose, and goes where the track's names put it,
// which can be the release group it was in or an album those names had already. OldAlbumPID and
// NewAlbumPID are one pid then, but for that last case. A release group that had no other album goes
// along the same way.
//
// With songs put on the album (AlbumTarget) a track is not its only one. The last of its own leaves the
// album to them, with its release id, star, cover and what was found by the id, and goes to
// another of its own names. An album with no release id, which its release group's alone ties the
// track to, is the exception: it has nothing else to be known by, so it goes along with the track, and
// the songs put on it with it. Their files then owe the strip of the ids it lent them, and lose them
// with opts.WriteBack.
//
// A track detached, or taken off by an edit, while its file is in the trash stays off once that is
// restored, and the file owes the strip then.
//
// A member that stays on an album only because its id, or its group's, is locked
// (EntityEditOptions.Lock) goes to the album its files name, which keep their ids.
//
// With opts.WriteBack the member's files also lose the MUSICBRAINZ_ALBUMID tag, and the
// MUSICBRAINZ_RELEASEGROUPID tag when the member left its release group too, was its album's only
// track or had nothing else to tie it, each on a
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
	files, err := l.withGuestFiles(ctx, itemPID)
	rep.StripsOwed = l.stripsOwed(ctx, files, err, releaseIDsOwed...)
	rep.ValuesOwed = l.stripsOwed(ctx, files, err, foundValuesOwed...)
	return rep, wbErr
}

// withGuestFiles returns an item's files and those of the songs put on its album, which it may have
// taken along (store.GuestFiles).
func (l *Library) withGuestFiles(ctx context.Context, item model.PID) ([]model.ItemFileRef, error) {
	files, err := l.store.ItemFiles(ctx, item)
	if err != nil {
		return nil, err
	}
	guests, err := l.store.GuestFiles(ctx, item)
	return append(files, guests...), err
}

// ReleaseStripsOwed returns those of items, in the order given, whose files name a MusicBrainz release
// or release group that the catalog took them off (AlbumTarget.Off, Detach) and could not or was not
// told to write. The next read that resolves such a file, after a retag, a move or a forced scan,
// links the item to that release again, unless a write-back has taken the id off by then.
func (l *Library) ReleaseStripsOwed(ctx context.Context, items []model.PID) ([]model.PID, error) {
	var out []model.PID
	for _, pid := range items {
		files, err := l.store.ItemFiles(ctx, pid)
		if err != nil {
			return nil, err
		}
		pids := make([]model.PID, len(files))
		for i, f := range files {
			pids[i] = f.FilePID
		}
		for _, key := range releaseIDsOwed {
			strips, err := l.store.OwedStrips(ctx, key, pids)
			if err != nil {
				return nil, err
			}
			if len(strips) > 0 {
				out = append(out, pid)
				break
			}
		}
	}
	return out, nil
}

// releaseIDsOwed are the owed keys of the two MusicBrainz release ids a detach takes off
// the files (model.DiagTagWriteOwed).
var releaseIDsOwed = []string{model.OwedAlbumMBID, model.OwedReleaseGroupMBID}

// writeBackDetach takes off a detached member's files the release ids their owed rows
// name: each tag whole that the detach left and the file names, what enrichment wrote in the
// file by the album's, and what an earlier strip still owes, which is all a call that only
// finished one has.
func (l *Library) writeBackDetach(ctx context.Context, rep *model.DetachReport) error {
	files, err := l.withGuestFiles(ctx, rep.ItemPID)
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
