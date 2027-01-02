package waxbin

import (
	"context"

	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/jobs"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// TakeBack moves files of a managed library out of it again, each to the path its host names,
// as an import of them undone: a download approved to the wrong release goes back to the review
// queue as if it had never been approved. The files are named by the pids their import gave
// (inbox.FileOutcome.FilePID), and with the audio it gave (EssenceHash) a file replaced since
// is left alone. A file goes to another volume too, with its own lyrics and the like, and a
// folder left with no audio is removed, its cover and what else it held following the file.
//
// An item left with no file is archived as model.ArchiveTakenBack with its plays, stars and
// playlist places, and reads as a deleted one does: out of every count, the trash and the
// missing files. Importing its audio brings it back whatever its tags say then. What it was
// given since the import began goes, as an approval's names, locks, lyrics, cover and origin do, the
// album it was held on and the book its part was assigned to: the next import reads as the first
// did. What somebody gave it before that, while it had another file, stays. The parts of a book, or
// the encodings and copies of a song, can be asked for in any order, in one call or more: the last
// of them takes along what came with the first. The file itself moves as it stands, so a host
// that wrote tags into it writes them back first. A file that had joined an item the library held
// leaves that item on the file it had. Albums, artists and groups left with nothing settle as a
// delete settles them.
//
// It runs as a "take-back" job under the file lease, naming the first file's item as its target.
// A file that cannot go is left where it is with a code and a reason (inbox.TakeBackCode), and
// the others go: one of a read-only library, a cue rip's, one written to or replaced since the
// catalog read it, or one whose destination is relative, taken or inside a library. A crash part
// way through a file is settled by the next open. The report is never nil.
func (l *Library) TakeBack(ctx context.Context, files []inbox.TakeBackFile) (*inbox.TakeBackReport, error) {
	const op = "Library.TakeBack"
	rep := &inbox.TakeBackReport{Files: []inbox.TakenBack{}}
	if len(files) == 0 {
		return rep, waxerr.New(waxerr.CodeInvalid, op, "no files to take back")
	}
	named := map[model.PID]bool{}
	for _, f := range files {
		if named[f.FilePID] {
			return rep, waxerr.New(waxerr.CodeInvalid, op, "a file is named twice: "+string(f.FilePID))
		}
		named[f.FilePID] = true
	}
	spec := jobs.Spec{Kind: "take-back", Scope: fsMutateScope, Params: struct {
		Files []inbox.TakeBackFile `json:"files"`
	}{files}}
	if item, _, err := l.store.FileOwner(ctx, files[0].FilePID); err == nil && item != "" {
		spec.TargetType, spec.TargetPID = "item", item
	}
	_, err := l.jobs.Run(ctx, spec, func(ctx context.Context, h *jobs.Handle) error {
		libs, err := l.store.Libraries(ctx)
		if err != nil {
			return err
		}
		r, err := l.importer.TakeBack(ctx, libs, l.rootHolder(ctx, libs).holding, files, h.JobPID())
		rep = r
		l.rereadPromoted(context.WithoutCancel(ctx), r.Promoted)
		h.SetResult(l.jsonResult(r))
		return err
	})
	return rep, err
}

// completeCutOffImports ends the import batches a crash left running (inbox.Service.FinishCutOff).
// It asks for them under the file lease, which an import holds as long as it runs: a reopen
// whose last steps failed is finished later, when an import may be running, and that one is no
// crash's. With the lease held they wait for the next open.
func (l *Library) completeCutOffImports(ctx context.Context) error {
	if cut, err := l.store.CutOffImports(ctx); err != nil || len(cut) == 0 {
		return err
	}
	return l.jobs.RunLeased(ctx, fsMutateScope, func(ctx context.Context) error {
		cut, err := l.store.CutOffImports(ctx)
		if err != nil || len(cut) == 0 {
			return err
		}
		libs, err := l.store.Libraries(ctx)
		if err != nil {
			return err
		}
		for _, c := range cut {
			if err := l.importer.FinishCutOff(ctx, libs, c); err != nil {
				return err
			}
		}
		return nil
	})
}
