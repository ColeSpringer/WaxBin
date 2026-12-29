package inbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/organize"
	"github.com/colespringer/waxbin/waxerr"
)

// TakeBackFile asks for a file of a managed library back at Dst, an absolute path outside every
// library. Essence is the audio it is expected to hold, as the import's outcome gave it
// (FileOutcome.EssenceHash); a file that holds other audio by now is refused, and an empty one
// asks for whatever is there.
type TakeBackFile struct {
	FilePID model.PID `json:"filePid"`
	Dst     string    `json:"dst"`
	Essence string    `json:"essence,omitempty"`
}

// TakeBackCode says why a file was not taken back, beside the reason that says it in words.
type TakeBackCode string

const (
	TakeBackUnknown        TakeBackCode = "unknown-file"           // the catalog holds no such file
	TakeBackReadOnly       TakeBackCode = "read-only-library"      // its library is read-only
	TakeBackNotImported    TakeBackCode = "not-managed"            // its library is one no import files into
	TakeBackRip            TakeBackCode = "cue-rip"                // it plays the tracks of a cue sheet
	TakeBackBadDestination TakeBackCode = "bad-destination"        // the destination is relative
	TakeBackInLibrary      TakeBackCode = "destination-in-library" // the destination is inside a library root
	TakeBackExists         TakeBackCode = "exists"                 // something stands at the destination
	TakeBackGone           TakeBackCode = "gone"                   // the file is not at its path, or its root does not answer
	TakeBackChanged        TakeBackCode = "changed"                // the file was written to or replaced since
	TakeBackFailed         TakeBackCode = "failed"                 // the move or the catalog write failed
)

// TakenBack is what became of one file asked back: taken with an empty Code, else refused and
// left where it is. ItemPID is the item it backed, and Archived says it was that item's last
// file. Sidecars counts the lyrics and the like that went with it.
type TakenBack struct {
	FilePID  model.PID    `json:"filePid"`
	ItemPID  model.PID    `json:"itemPid,omitempty"`
	Src      string       `json:"src,omitempty"`
	Dst      string       `json:"dst"`
	Code     TakeBackCode `json:"code,omitempty"`
	Reason   string       `json:"reason,omitempty"`
	Archived bool         `json:"archived"`
	Sidecars int          `json:"sidecars"`
}

// TakeBackReport is what a take-back did with each file it got to, in the order asked.
type TakeBackReport struct {
	JobPID     model.PID   `json:"jobPid,omitempty"`
	Files      []TakenBack `json:"files"`
	Taken      int         `json:"taken"`
	Refused    int         `json:"refused"`
	DirsPruned int         `json:"dirsPruned"`
	// Promoted lists the alternates that took a file's place, for the caller to re-read.
	Promoted []model.PromotedFile `json:"-"`
}

var errChanged = errors.New("the file was written to or replaced since the catalog read it")

// TakeBack moves files out of the libraries an import put them in, to paths their host names.
// inside returns the library holding a path, nil for none. Each move is recorded before it is
// made, so the next open settles one a crash cut off. A file's own sidecars go with it under
// its new name, and a folder it leaves with no audio gives what is left to the folder the
// file went to and is removed, up to the library root. The item it was the last file of is
// archived as taken back, with its plays, stars and list places, which its audio brings back
// when it is imported again. A file that is refused is left where it is and does not stop the rest.
func (s *Service) TakeBack(ctx context.Context, libs []*model.Library, inside func(path string) *model.Library, files []TakeBackFile, job model.PID) (*TakeBackReport, error) {
	rep := &TakeBackReport{JobPID: job, Files: []TakenBack{}}
	byID := make(map[int64]*model.Library, len(libs))
	for _, lib := range libs {
		byID[lib.ID] = lib
	}
	var placed []organize.SidecarMove
	roots := map[string]string{} // a file's library root by its path
	sib := organize.NewSiblings()
	var gate fsx.RootGate
	var ended error
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			ended = waxerr.FromContext("inbox.TakeBack", err, waxerr.CodeIO)
			break
		}
		out := TakenBack{FilePID: f.FilePID, Dst: f.Dst}
		if ended = s.takeBack(ctx, byID, inside, &gate, f, job, &out, rep); ended != nil {
			break
		}
		if out.Code != "" {
			rep.Refused++
			rep.Files = append(rep.Files, out)
			continue
		}
		rep.Taken++
		sib.Left(out.Src)
		for _, m := range organize.SidecarMoves(out.Src, out.Dst, sib) {
			if err := carrySidecar(m); err != nil {
				s.log.Warn("take-back: a sidecar stays in the library", "src", m.Src, "dst", m.Dst, "err", err)
				continue
			}
			out.Sidecars++
		}
		placed = append(placed, organize.SidecarMove{Src: out.Src, Dst: out.Dst})
		rep.Files = append(rep.Files, out)
		roots[out.Src] = rootOf(libs, out.Src)
	}
	rep.DirsPruned = s.pruneTakenBack(placed, roots)
	return rep, ended
}

// takeBack takes one file back, or says in out why not. An error is one of the catalog's that
// leaves nothing known of the file.
func (s *Service) takeBack(ctx context.Context, libs map[int64]*model.Library, inside func(string) *model.Library, gate *fsx.RootGate, f TakeBackFile, job model.PID, out *TakenBack, rep *TakeBackReport) error {
	refuse := func(code TakeBackCode, reason string) error {
		out.Code, out.Reason = code, reason
		return nil
	}
	file, err := s.store.FileByPID(ctx, f.FilePID)
	if waxerr.Is(err, waxerr.CodeNotFound) {
		return refuse(TakeBackUnknown, "the catalog holds no file "+string(f.FilePID))
	}
	if err != nil {
		return err
	}
	out.Src = string(file.Path)
	if out.ItemPID, _, err = s.store.FileOwner(ctx, f.FilePID); err != nil {
		return err
	}
	rip, err := s.store.RipTracks(ctx, f.FilePID)
	if err != nil {
		return err
	}
	lib := libs[file.LibraryID]
	switch {
	case lib == nil || lib.Mode != model.ModeManaged:
		return refuse(TakeBackNotImported, "the file is in a library no import files into")
	case lib.ReadOnly:
		return refuse(TakeBackReadOnly, model.ReasonLibraryReadOnly)
	case len(rip) > 0:
		return refuse(TakeBackRip, "the file plays the tracks of a cue sheet, which stay in the library with it")
	case !filepath.IsAbs(f.Dst):
		return refuse(TakeBackBadDestination, "the destination is not an absolute path")
	case f.Essence != "" && f.Essence != file.EssenceHash:
		return refuse(TakeBackChanged, "the file holds other audio than was imported")
	}
	out.Dst = filepath.Clean(f.Dst)
	taken, err := gate.Stands(ctx, out.Dst)
	if ctx.Err() != nil {
		return waxerr.FromContext("inbox.TakeBack", ctx.Err(), waxerr.CodeIO)
	}
	if err != nil {
		return refuse(TakeBackFailed, "the destination cannot be looked at: "+err.Error())
	}
	if in := inside(out.Dst); in != nil {
		return refuse(TakeBackInLibrary, "the destination is inside library root "+in.DisplayRoot)
	}
	if taken {
		return refuse(TakeBackExists, "a file stands at the destination")
	}
	still := func() error {
		info, err := os.Stat(pathx.Long(out.Src))
		if err == nil && (info.Size() != file.Size || info.ModTime().UnixNano() != file.MTimeNS) {
			return errChanged
		}
		return err
	}
	if _, err := gate.Stat(ctx, string(lib.Root), out.Src); err != nil {
		if ctx.Err() != nil {
			return waxerr.FromContext("inbox.TakeBack", ctx.Err(), waxerr.CodeIO)
		}
		return refuse(TakeBackGone, "the file cannot be reached: "+err.Error())
	}
	if err := still(); err != nil {
		return refuse(TakeBackChanged, err.Error())
	}

	pid := model.NewPID()
	if err := s.store.RecordPending(ctx, model.FilePending{PID: pid, Kind: model.PendingTakeBack, FilePID: f.FilePID,
		Reason: string(model.ArchiveTakenBack), Dst: []byte(out.Dst), DstDisplay: out.Dst, JobPID: job}); err != nil {
		return err
	}
	// The disk changes from here, so what follows is settled however the caller has given up.
	settled := context.WithoutCancel(ctx)
	drop := func() {
		if err := s.store.DropPending(settled, pid); err != nil {
			s.log.Warn("dropping the record of a take-back that did not happen", "file", out.Src, "err", err)
		}
	}
	if err := s.move(out.Src, out.Dst, still); err != nil {
		if errors.Is(err, fsx.ErrCopyLeft) {
			return refuse(TakeBackFailed, err.Error()+"; the next open removes it")
		}
		drop()
		switch {
		case errors.Is(err, errChanged):
			return refuse(TakeBackChanged, err.Error())
		case errors.Is(err, fsx.ErrExist):
			return refuse(TakeBackExists, "a file stands at the destination")
		}
		return refuse(TakeBackFailed, err.Error())
	}
	res, err := s.store.DetachFile(settled, f.FilePID, model.ArchiveTakenBack, pid)
	if err != nil {
		if back := fsx.Move(out.Dst, out.Src); back != nil {
			s.log.Error("a file taken back is stranded: the catalog write and the move back both failed", "file", out.Src, "at", out.Dst, "err", back)
			return refuse(TakeBackFailed, err.Error()+"; the file is at "+out.Dst+", and the next open has the catalog follow")
		}
		drop()
		return refuse(TakeBackFailed, err.Error())
	}
	out.Archived = res.Archived
	rep.Promoted = append(rep.Promoted, res.Promoted...)
	return nil
}

// pruneTakenBack removes the library folders a take-back left with no audio, and those above them
// then empty, below each library's root. What else such a folder held follows its files as
// organize.FolderDisposal says.
func (s *Service) pruneTakenBack(placed []organize.SidecarMove, roots map[string]string) int {
	byDir := map[string]string{}
	var dirs []string
	for _, m := range placed {
		dir := filepath.Dir(m.Src)
		if _, ok := byDir[dir]; !ok {
			dirs = append(dirs, dir)
		}
		byDir[dir] = roots[m.Src]
	}
	dispose, undo := followAudio(placed, func(src string) string { return roots[src] })
	return len(fsx.PruneAll(dirs, func(dir string) fsx.PruneOptions {
		opts := organize.PruneOptions(byDir[dir], dispose)
		opts.Undo = undo
		return opts
	}, func(dir string, err error) {
		s.log.Warn("pruning a folder a take-back emptied", "dir", dir, "err", err)
	}))
}

// rootOf is the root of the library holding path.
func rootOf(libs []*model.Library, path string) string {
	for _, lib := range libs {
		if pathx.UnderRoot(lib.RootPath(), path) {
			return lib.RootPath()
		}
	}
	return ""
}
