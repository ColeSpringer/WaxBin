// Package trash plans and applies file removal without deleting catalog history.
// User deletes move files to a same-volume per-library trash with an undo
// journal; prune and permanent modes delete from disk immediately. The logical
// item is preserved and archived if it loses its last file. Restore and empty
// live on the facade, which re-scans a restored file.
package trash

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/organize"
	"github.com/colespringer/waxbin/waxerr"
)

// Store is the persistence the deletion service needs (satisfied by store/sqlite).
type Store interface {
	// RecordPending records a trash move or a delete before the disk changes, and DropPending
	// drops the record of one that did not happen; TrashFile and DetachFile drop the record in
	// the transaction that has the catalog follow.
	RecordPending(ctx context.Context, in model.FilePending) error
	DropPending(ctx context.Context, pid model.PID) error
	TrashFile(ctx context.Context, in model.TrashFileInput) (*model.DetachResult, error)
	DetachFile(ctx context.Context, filePID model.PID, reason model.ArchiveReason, pending model.PID) (*model.DetachResult, error)
	// ItemFiles returns every file backing an item, so a multi-file book's parts are
	// all planned for deletion, not just the representative primary.
	ItemFiles(ctx context.Context, itemPID model.PID) ([]model.ItemFileRef, error)
	// RipTracks returns the tracks a cue sheet carves out of a file.
	RipTracks(ctx context.Context, filePID model.PID) ([]model.ItemRef, error)
}

// Service plans and applies deletions.
type Service struct {
	store Store
	log   *slog.Logger
	move  func(src, dst string) error // fsx.Move; tests fail it
}

// New builds a deletion service.
func New(store Store, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{store: store, log: log, move: fsx.Move}
}

// Action is one planned file deletion.
type Action struct {
	ItemPID  model.PID
	FilePID  model.PID
	Src      string // current absolute path
	SrcBytes []byte
	TrashDst string // destination in the trash (trash mode only)
	// Root is the root of the file's library, which no prune of the folders the deletion
	// empties passes, and InPlace marks an in-place library, whose folder companions keep
	// their folder.
	Root    string
	InPlace bool
	Skip    bool
	Code    SkipCode // why a skipped action is skipped
	Reason  string
	// Tracks lists, for the file of a cue rip, every track it plays, which the deletion
	// archives with it; it is empty for any other file.
	Tracks []model.PID
	// Seen is what stood at Src when the plan was made. A run skips a file that is another by
	// then (SkipChanged); nil, as in a plan made by hand, is not checked.
	Seen *Stamp
}

// Stamp is a file's size and time on disk, zero where none stood.
type Stamp struct {
	Size, MTimeNS int64
}

func stampOf(info os.FileInfo) Stamp {
	return Stamp{Size: info.Size(), MTimeNS: info.ModTime().UnixNano()}
}

// changed reports whether another file stands at Src than the plan saw. One that has gone
// since leaves nothing to keep.
func (a *Action) changed() bool {
	if a.Seen == nil {
		return false
	}
	info, err := os.Stat(pathx.Long(a.Src))
	return err == nil && stampOf(info) != *a.Seen
}

// SkipCode says why a delete action is skipped, beside the reason that says it in words.
type SkipCode string

const (
	SkipReadOnly   SkipCode = "read-only"   // the file's library is read-only
	SkipNoRoot     SkipCode = "no-root"     // no library root holds the file
	SkipRipChanged SkipCode = "rip-changed" // the file's cue rip plays other tracks than the plan named
	SkipChanged    SkipCode = "changed"     // the file was written to or replaced since the plan
)

// skip marks an action as not deleting, for code.
func (a *Action) skip(code SkipCode, reason string) {
	a.Skip, a.Code, a.Reason = true, code, reason
}

// Skip is an action a run skipped, with why.
type Skip struct {
	FilePID model.PID `json:"filePid"`
	Src     string    `json:"src"`
	Code    SkipCode  `json:"code"`
	Reason  string    `json:"reason"`
}

// Plan is a set of deletions under one mode. Produced read-only (dry run) and
// applied separately.
type Plan struct {
	Mode    model.DeleteMode
	Actions []Action
	// Reason is what each trash row the plan writes records, in place of the mode's own
	// (see CheckReason); empty takes the mode's. A bypass mode writes no row.
	Reason string
	// JobPID is the job running the plan, recorded on each pending row.
	JobPID model.PID
	// SkippedPodcast counts items a caller dropped before planning because they are
	// podcast episodes, where `podcast unfetch` owns the bytes. Plan never sets it; the
	// caller does (see Library.PlanDelete), and the guard stays there rather than
	// moving into Plan because the two Library entry points need opposite answers:
	// PlanDelete skips so a mixed sweep still runs, while PlanDeletePIDs refuses,
	// because the caller named the item and a silent skip would lie. A Plan-side guard
	// could only ever skip.
	//
	// It is carried through to Report so a sweep can say what it did not cover instead
	// of reporting a smaller total with no explanation. The waxbin CLI has no
	// query-driven delete, so nothing there reads it yet; PlanDelete is a facade API
	// and an embedder driving a sweep is the consumer.
	SkippedPodcast int
	// SkippedReadOnly counts items a caller dropped before planning because their
	// library is read-only, carried to Report like SkippedPodcast.
	SkippedReadOnly int
	// SkippedRipTracks counts tracks a caller dropped before planning because the sweep
	// matched only some of the tracks a cue sheet carves out of their file (DropPartialRips),
	// carried to Report like SkippedPodcast.
	SkippedRipTracks int
}

// MaxReasonBytes bounds a caller's delete reason.
const MaxReasonBytes = 64

// CheckReason validates a caller's delete reason under mode: valid UTF-8, at most
// MaxReasonBytes, and no control, format or line-breaking characters (a right-to-left
// override, a zero-width space or joiner, a line or paragraph separator), since it is a
// label printed in one column of one `trash list` row and those would reorder, hide or
// break what it says; and none at all beside a mode that bypasses the trash, which writes
// no row to record it on.
func CheckReason(mode model.DeleteMode, reason string) error {
	const op = "trash.CheckReason"
	switch {
	case reason != "" && mode.BypassesTrash():
		return waxerr.New(waxerr.CodeInvalid, op, "a delete reason is recorded in the trash, which a "+string(mode)+" delete bypasses")
	case len(reason) > MaxReasonBytes:
		return waxerr.New(waxerr.CodeInvalid, op, fmt.Sprintf("a delete reason is at most %d bytes, got %d", MaxReasonBytes, len(reason)))
	case !utf8.ValidString(reason):
		return waxerr.New(waxerr.CodeInvalid, op, "a delete reason must be valid UTF-8")
	case strings.IndexFunc(reason, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) }) >= 0:
		return waxerr.New(waxerr.CodeInvalid, op, fmt.Sprintf("a delete reason cannot hold a control, format or line-breaking character: %q", reason))
	}
	return nil
}

// reason is what the plan's trash rows record.
func (p *Plan) reason() string {
	if p.Reason != "" {
		return p.Reason
	}
	return p.Mode.Reason()
}

// Pending returns the number of actions that would actually delete.
func (p *Plan) Pending() int {
	n := 0
	for i := range p.Actions {
		if !p.Actions[i].Skip {
			n++
		}
	}
	return n
}

// Report summarizes an applied plan. Skips names each action counted in Skipped.
type Report struct {
	Trashed        int
	Deleted        int
	Skipped        int
	Skips          []Skip
	Errored        int
	ReclaimedBytes int64
	Failures       []Failure
	// SkippedPodcast is the plan's count carried through, so a report reads as a
	// complete account of the matched set. Skipped counts planned actions the
	// execution skipped; these never became actions at all.
	SkippedPodcast   int
	SkippedReadOnly  int
	SkippedRipTracks int
	// Promoted lists the alternates that took a removed file's place, for the caller
	// to re-read once the run is over.
	Promoted []model.PromotedFile
	// Pruned lists the folders the run emptied and removed, with the junk and companions
	// that went with each, and DirsPruned counts them.
	Pruned     []PrunedFolder
	DirsPruned int
}

// PrunedFolder is a folder a run removes once its files are gone, with the junk deleted
// from it and the companions taken out of it: into the trash's folder store, or deleted
// by a mode that bypasses the trash. An in-place library's companions keep their folder.
type PrunedFolder struct {
	Dir        string   `json:"dir"`
	Junk       []string `json:"junk,omitempty"`
	Companions []string `json:"companions,omitempty"`
}

func prunedFolders(dirs []fsx.PrunedDir) []PrunedFolder {
	var out []PrunedFolder
	for _, d := range dirs {
		out = append(out, PrunedFolder{Dir: d.Dir, Junk: d.Junk, Companions: d.Companions})
	}
	return out
}

// Failure records one deletion that could not be applied and where it left the file:
// an action's file, or a sidecar the run could not take with it (Errored counts only the
// actions). TrashPath is where a stranded file now is, or, beside a file in place, where a
// failed move left a copy; the next read-write open settles either.
type Failure struct {
	FilePID   model.PID `json:"filePid"`
	Src       string    `json:"src"`
	Disk      DiskState `json:"disk"`
	TrashPath string    `json:"trashPath,omitempty"`
	Err       string    `json:"error"`
}

// DiskState says where a failed deletion left its file.
type DiskState string

const (
	DiskInPlace DiskState = "in-place" // the file is where it was
	// DiskRemoved is a file that left the disk and that the catalog still holds. Its pending
	// row stays, and the next read-write open has the catalog follow.
	DiskRemoved DiskState = "removed"
	// DiskStranded is a file in the trash whose catalog write and move back both failed.
	// Its pending row stays, and the next read-write open finishes the move, or rolls it
	// back when the file has been put back at its path.
	DiskStranded DiskState = "stranded"
)

// applyError is a failed deletion and where it left the file.
type applyError struct {
	disk      DiskState
	trashPath string
	err       error
}

func (e *applyError) Error() string { return e.err.Error() }

func (e *applyError) Unwrap() error { return e.err }

// Plan computes the deletion for each item under the mode. Every backing file is
// planned, so a multi-file book is removed in full rather than losing only its
// primary part, and an item's alternates go with it. A file in a read-only library is
// planned as a skip, which leaves the item on that file. An item with no backing file
// is skipped; a trashed file's destination is placed in its library's trash directory
// under a unique sub-directory so same-named files never collide. The file of a cue rip
// is planned once for all its tracks, and only when every one of them is deleted, since
// deleting it takes every track it plays: one track alone is refused (CodeInvalid),
// naming the others. Each file's size and time are noted, for the run to tell one written to
// since (Action.Seen).
func (s *Service) Plan(ctx context.Context, libs []*model.Library, items []*model.ItemView, mode model.DeleteMode) (*Plan, error) {
	if !mode.Valid() {
		return nil, waxerr.New(waxerr.CodeInvalid, "trash.Plan", "invalid delete mode: "+string(mode))
	}
	return s.plan(ctx, newReads(s.store), libs, items, mode)
}

// PlanSweep is Plan for a sweep over a query's matches: rather than refuse a track of a cue
// rip whose other tracks the sweep did not match, it leaves out every track of that rip it
// matched, counting them in SkippedRipTracks, and deletes the rest.
func (s *Service) PlanSweep(ctx context.Context, libs []*model.Library, items []*model.ItemView, mode model.DeleteMode) (*Plan, error) {
	if !mode.Valid() {
		return nil, waxerr.New(waxerr.CodeInvalid, "trash.PlanSweep", "invalid delete mode: "+string(mode))
	}
	r := newReads(s.store)
	items, dropped, err := dropPartialRips(ctx, r, items)
	if err != nil {
		return nil, err
	}
	plan, err := s.plan(ctx, r, libs, items, mode)
	if err != nil {
		return nil, err
	}
	plan.SkippedRipTracks = dropped
	return plan, nil
}

func (s *Service) plan(ctx context.Context, r *reads, libs []*model.Library, items []*model.ItemView, mode model.DeleteMode) (*Plan, error) {
	deleting := make(map[model.PID]bool, len(items))
	for _, it := range items {
		deleting[it.PID] = true
	}
	plan := &Plan{Mode: mode}
	planned := map[model.PID]bool{}
	var refused []string
	for _, it := range items {
		files, err := r.itemFiles(ctx, it.PID)
		if err != nil {
			return nil, err
		}
		for _, fl := range files {
			if fl.FilePID == "" || fl.DisplayPath == "" || planned[fl.FilePID] {
				continue
			}
			planned[fl.FilePID] = true
			a := r.planFile(ctx, libs, it.PID, fl, mode)
			if fl.Virtual {
				tracks, kept, err := r.ripTracks(ctx, fl.FilePID, deleting)
				if err != nil {
					return nil, err
				}
				if len(kept) > 0 {
					var names []string
					for _, tr := range kept {
						names = append(names, fmt.Sprintf("%q (%s)", tr.Title, tr.PID))
					}
					refused = append(refused, fmt.Sprintf("%q (%s) plays a window of the cue rip %s, which also plays %s",
						it.Title, it.PID, fl.DisplayPath, strings.Join(names, ", ")))
					continue
				}
				a.Tracks = tracks
			}
			plan.Actions = append(plan.Actions, a)
		}
	}
	if len(refused) > 0 {
		return nil, waxerr.New(waxerr.CodeInvalid, "trash.Plan", "a cue rip's tracks are deleted together or not at all: "+strings.Join(refused, "; "))
	}
	return plan, nil
}

// reads keeps the item files and rip tracks one planning pass reads, so a rip's tracks are
// read once however many of them the pass meets.
type reads struct {
	store  Store
	files  map[model.PID][]model.ItemFileRef
	tracks map[model.PID][]model.ItemRef
	roots  fsx.RootGate
}

func newReads(store Store) *reads {
	return &reads{store: store, files: map[model.PID][]model.ItemFileRef{}, tracks: map[model.PID][]model.ItemRef{}}
}

func (r *reads) itemFiles(ctx context.Context, item model.PID) ([]model.ItemFileRef, error) {
	if files, ok := r.files[item]; ok {
		return files, nil
	}
	files, err := r.store.ItemFiles(ctx, item)
	if err == nil {
		r.files[item] = files
	}
	return files, err
}

// ripTracks returns the tracks a cue sheet carves out of a file, and those of them not in
// deleting.
func (r *reads) ripTracks(ctx context.Context, filePID model.PID, deleting map[model.PID]bool) ([]model.PID, []model.ItemRef, error) {
	refs, ok := r.tracks[filePID]
	if !ok {
		var err error
		if refs, err = r.store.RipTracks(ctx, filePID); err != nil {
			return nil, nil, err
		}
		r.tracks[filePID] = refs
	}
	tracks := make([]model.PID, len(refs))
	var kept []model.ItemRef
	for i, tr := range refs {
		tracks[i] = tr.PID
		if !deleting[tr.PID] {
			kept = append(kept, tr)
		}
	}
	return tracks, kept, nil
}

// dropPartialRips leaves out of a sweep's items every track a cue sheet carves out of a
// file, a copy of the rip included, whose other tracks the sweep did not match, since
// deleting the file takes them all, and counts what it left out.
func dropPartialRips(ctx context.Context, r *reads, items []*model.ItemView) ([]*model.ItemView, int, error) {
	dropped := 0
	for {
		deleting := make(map[model.PID]bool, len(items))
		for _, it := range items {
			deleting[it.PID] = true
		}
		drop := map[model.PID]bool{}
		for _, it := range items {
			if drop[it.PID] {
				continue
			}
			files, err := r.itemFiles(ctx, it.PID)
			if err != nil {
				return nil, 0, err
			}
			for _, fl := range files {
				if !fl.Virtual {
					continue
				}
				tracks, kept, err := r.ripTracks(ctx, fl.FilePID, deleting)
				if err != nil {
					return nil, 0, err
				}
				if len(kept) == 0 {
					continue
				}
				for _, tr := range tracks {
					if deleting[tr] {
						drop[tr] = true
					}
				}
			}
		}
		if len(drop) == 0 {
			return items, dropped, nil
		}
		items = slices.DeleteFunc(slices.Clone(items), func(it *model.ItemView) bool { return drop[it.PID] })
		dropped += len(drop)
	}
}

// FileTarget is one file to delete on its own and the item it backs.
type FileTarget struct {
	ItemPID model.PID
	File    model.ItemFileRef
}

// PlanFiles computes the deletion of single files under the mode: an alternate goes
// alone, and a primary or part gives its place to an alternate when the item has one. The
// file of a cue rip names every track it plays, which its deletion archives.
func (s *Service) PlanFiles(ctx context.Context, libs []*model.Library, targets []FileTarget, mode model.DeleteMode) (*Plan, error) {
	if !mode.Valid() {
		return nil, waxerr.New(waxerr.CodeInvalid, "trash.PlanFiles", "invalid delete mode: "+string(mode))
	}
	plan, r := &Plan{Mode: mode}, newReads(s.store)
	for _, t := range targets {
		a := r.planFile(ctx, libs, t.ItemPID, t.File, mode)
		tracks, err := s.store.RipTracks(ctx, t.File.FilePID)
		if err != nil {
			return nil, err
		}
		for _, tr := range tracks {
			a.Tracks = append(a.Tracks, tr.PID)
		}
		plan.Actions = append(plan.Actions, a)
	}
	return plan, nil
}

// Recheck skips each planned deletion of a file whose cue rip plays other tracks than the
// plan named, a whole file having become a rip or a rip having gained or lost a track since
// the plan was made, since deleting it would archive tracks no one chose.
func (s *Service) Recheck(ctx context.Context, plan *Plan) error {
	for i := range plan.Actions {
		a := &plan.Actions[i]
		if a.Skip {
			continue
		}
		refs, err := s.store.RipTracks(ctx, a.FilePID)
		if err != nil {
			return err
		}
		now := make([]model.PID, len(refs))
		for j, tr := range refs {
			now[j] = tr.PID
		}
		if !slices.Equal(now, a.Tracks) {
			a.skip(SkipRipChanged, "the cue rip's tracks changed since the plan; plan the delete again")
		}
	}
	return nil
}

// planFile plans one file's deletion.
func (r *reads) planFile(ctx context.Context, libs []*model.Library, item model.PID, fl model.ItemFileRef, mode model.DeleteMode) Action {
	a := Action{ItemPID: item, FilePID: fl.FilePID, Src: fl.DisplayPath, SrcBytes: fl.Path}
	lib, ok := libFor(libs, fl.DisplayPath)
	switch {
	case !ok:
		a.skip(SkipNoRoot, "file is not under a known library root")
	case lib.ReadOnly:
		a.skip(SkipReadOnly, model.ReasonLibraryReadOnly)
	default:
		a.Root, a.InPlace = lib.RootPath(), lib.Mode == model.ModeInPlace
		// The root is asked first, bounded, so a mount that is gone does not hang the plan.
		switch info, err := r.roots.Stat(ctx, a.Root, fl.DisplayPath); {
		case err == nil:
			seen := stampOf(info)
			a.Seen = &seen
		case errors.Is(err, fs.ErrNotExist):
			a.Seen = &Stamp{}
		}
		if !mode.BypassesTrash() {
			a.TrashDst = filepath.Join(a.Root, model.TrashDirName, model.NewPID().String(), filepath.Base(fl.DisplayPath))
		}
	}
	return a
}

// Execute applies the plan. A per-action failure is recorded and does not abort
// the run. Trash moves are same-volume renames (the trash lives under the root);
// pruning/permanent deletes remove the file outright and tally reclaimed bytes. The
// folders the run empties are removed once it ends, a canceled run included.
func (s *Service) Execute(ctx context.Context, plan *Plan) (*Report, error) {
	if err := CheckReason(plan.Mode, plan.Reason); err != nil {
		return nil, err
	}
	rep := &Report{SkippedPodcast: plan.SkippedPodcast, SkippedReadOnly: plan.SkippedReadOnly, SkippedRipTracks: plan.SkippedRipTracks}
	emptied := map[string]*Action{}
	// A sidecar the run could not take stays where it was, keeping its folder.
	left := map[string]bool{}
	sib := organize.NewSiblings()
	for i := range plan.Actions {
		if ctx.Err() != nil {
			s.prune(rep, emptied, plan.Mode, left)
			return rep, waxerr.FromContext("trash.Execute", ctx.Err(), waxerr.CodeIO)
		}
		a := &plan.Actions[i]
		if a.Skip {
			rep.Skipped++
			rep.Skips = append(rep.Skips, Skip{FilePID: a.FilePID, Src: a.Src, Code: a.Code, Reason: a.Reason})
			continue
		}
		if a.changed() {
			rep.Skipped++
			rep.Skips = append(rep.Skips, Skip{FilePID: a.FilePID, Src: a.Src, Code: SkipChanged,
				Reason: "the file changed since the delete was planned; plan the delete again"})
			continue
		}
		size, promoted, err := s.apply(ctx, a, plan)
		rep.Promoted = append(rep.Promoted, promoted...)
		if err != nil {
			f := Failure{FilePID: a.FilePID, Src: a.Src, Disk: DiskInPlace, Err: err.Error()}
			if ae, ok := errors.AsType[*applyError](err); ok {
				f.Disk, f.TrashPath = ae.disk, ae.trashPath
			}
			if f.Disk == DiskRemoved {
				rep.ReclaimedBytes += size
			}
			rep.Errored++
			rep.Failures = append(rep.Failures, f)
			s.log.Warn("delete action failed", "src", a.Src, "mode", plan.Mode, "disk", f.Disk, "err", err)
			continue
		}
		for _, f := range s.sidecars(a, plan.Mode, sib) {
			rep.Failures = append(rep.Failures, f)
			left[f.Src] = true
		}
		emptied[filepath.Dir(a.Src)] = a
		if plan.Mode.BypassesTrash() {
			rep.Deleted++
			rep.ReclaimedBytes += size
		} else {
			rep.Trashed++
		}
	}
	s.prune(rep, emptied, plan.Mode, left)
	return rep, nil
}

// Folders lists the folders the run would empty and remove, with the junk and companions
// that would go with each, as they stand now less the files and sidecars the plan takes
// (sidecars, as Sidecars returns them): Execute's prune replayed over every action that
// deletes, touching nothing. A file that arrives or a deletion that fails meanwhile keeps a
// folder the list names.
func (p *Plan) Folders(sidecars [][]string) []PrunedFolder {
	removed, emptied := map[string]bool{}, map[string]*Action{}
	for i := range p.Actions {
		a := &p.Actions[i]
		if a.Skip {
			continue
		}
		removed[a.Src] = true
		for _, sc := range sidecars[i] {
			removed[sc] = true
		}
		emptied[filepath.Dir(a.Src)] = a
	}
	return prunedFolders(fsx.PreviewPrune(slices.Sorted(maps.Keys(emptied)), func(dir string) fsx.PruneOptions {
		return folderPrune(emptied[dir], nil, func() (func(string) error, func(string) error) {
			return func(string) error { return nil }, nil
		})
	}, removed))
}

// folderPrune is the prune a run gives the folder a's file leaves: junk goes with it, an
// in-place library's companions keep it, and a managed library's go where take says. A
// sidecar in left is no companion, so it keeps its folder.
func folderPrune(a *Action, left map[string]bool, take func() (dispose, undo func(string) error)) fsx.PruneOptions {
	opts := organize.PruneOptions(a.Root, nil)
	companion := opts.Companion
	opts.Companion = func(p string) bool { return !left[p] && companion(p) }
	if !a.InPlace {
		opts.Dispose, opts.Undo = take()
	}
	return opts
}

// foldersDir names the trash's store of folder companions, beside the entries. A run keeps
// the companions of the folders it emptied there, under its own key and at their paths
// below the root, so they belong to the folder rather than to any one entry: a restore
// into the folder brings them back from whichever run kept them, and Sweep drops them
// once no active entry came from the folder.
const foldersDir = "folders"

// prune removes the folders a run emptied and every folder above them it leaves empty, up
// to the library root; emptied maps a folder to the last file it gave up. Junk goes with
// a folder. A managed library's companions go into the folder store under the key of that
// file's entry, or in a bypass mode are held there until their folder is gone and then
// deleted, so a folder that stays after all gets them back. An in-place library's
// companions are the user's and keep their folder, and so does a sidecar in left. What
// went is recorded on rep.
func (s *Service) prune(rep *Report, emptied map[string]*Action, mode model.DeleteMode, left map[string]bool) {
	var held []string
	defer func() {
		for _, h := range held {
			_ = os.RemoveAll(pathx.Long(h))
			_ = os.Remove(pathx.Long(filepath.Dir(h)))
			_ = os.Remove(pathx.Long(filepath.Dir(filepath.Dir(h))))
		}
	}()
	pruned := fsx.PruneAll(slices.Sorted(maps.Keys(emptied)), func(dir string) fsx.PruneOptions {
		a := emptied[dir]
		return folderPrune(a, left, func() (func(string) error, func(string) error) {
			key := filepath.Base(filepath.Dir(a.TrashDst))
			if mode.BypassesTrash() {
				key = "pruning-" + model.NewPID().String()
			}
			store := filepath.Join(a.Root, model.TrashDirName, foldersDir, key)
			if mode.BypassesTrash() {
				held = append(held, store)
			}
			return moveUnder(a.Root, store)
		})
	}, func(dir string, err error) { s.log.Warn("pruning an emptied folder", "dir", dir, "err", err) })
	rep.Pruned, rep.DirsPruned = prunedFolders(pruned), len(pruned)
}

// moveUnder returns a Dispose that moves a companion under dir at its path below root,
// and the Undo that moves it back.
func moveUnder(root, dir string) (dispose, undo func(string) error) {
	at := func(p string) (string, error) {
		rel, err := filepath.Rel(root, p)
		return filepath.Join(dir, rel), err
	}
	dispose = func(p string) error {
		q, err := at(p)
		if err != nil {
			return err
		}
		return fsx.Move(p, q)
	}
	undo = func(p string) error {
		q, err := at(p)
		if err != nil {
			return err
		}
		return fsx.Move(q, p)
	}
	return dispose, undo
}

// apply performs one deletion. A failure is an applyError saying where it left the file.
// Once the disk has changed, the catalog write runs on whatever the run's context does,
// since a cancel there would strand the file.
//
// The change to the disk is recorded first (RecordPending), so a crash between it and the
// catalog's leaves a pending row the next open settles. A trash move that failed leaving a
// copy in the trash beside the file keeps the row too, for that open to settle the pair.
// When the catalog write fails after the move, the file is moved back and the pending row
// dropped; when the move back fails too, the row stays as the file's only record. A bypass
// mode removes the file and then detaches it, and a detach that fails keeps the row. It
// returns the alternates promoted in the file's place.
func (s *Service) apply(ctx context.Context, a *Action, plan *Plan) (int64, []model.PromotedFile, error) {
	size := onDiskSize(a.Src)
	settle := context.WithoutCancel(ctx)
	pid := model.NewPID()
	if plan.Mode.BypassesTrash() {
		reason := plan.Mode.ArchiveReason()
		if err := s.store.RecordPending(ctx, model.FilePending{PID: pid, Kind: model.PendingDelete, FilePID: a.FilePID,
			Reason: string(reason), JobPID: plan.JobPID}); err != nil {
			return 0, nil, &applyError{disk: DiskInPlace, err: err}
		}
		if err := os.Remove(pathx.Long(a.Src)); err != nil && !os.IsNotExist(err) {
			if derr := s.store.DropPending(settle, pid); derr != nil {
				s.log.Warn("dropping the record of a delete that did not happen", "file", a.Src, "err", derr)
			}
			return 0, nil, &applyError{disk: DiskInPlace, err: waxerr.Wrap(waxerr.CodeIO, "trash.delete", err)}
		}
		res, err := s.store.DetachFile(settle, a.FilePID, reason, pid)
		if err != nil {
			return size, nil, &applyError{disk: DiskRemoved, err: err}
		}
		return size, res.Promoted, nil
	}

	if err := s.store.RecordPending(ctx, model.FilePending{PID: pid, Kind: model.PendingTrash, FilePID: a.FilePID, Reason: plan.reason(),
		Dst: []byte(a.TrashDst), DstDisplay: a.TrashDst, JobPID: plan.JobPID}); err != nil {
		return 0, nil, &applyError{disk: DiskInPlace, err: err}
	}
	// fsx.Move creates the unique trash sub-directory and is long-path-safe.
	if err := s.move(a.Src, a.TrashDst); err != nil {
		if errors.Is(err, fsx.ErrCopyLeft) {
			return 0, nil, &applyError{disk: DiskInPlace, trashPath: a.TrashDst, err: waxerr.Wrap(waxerr.CodeIO, "trash.move", err)}
		}
		s.abort(settle, pid, a.TrashDst)
		return 0, nil, &applyError{disk: DiskInPlace, err: waxerr.Wrap(waxerr.CodeIO, "trash.move", err)}
	}
	res, err := s.store.TrashFile(settle, model.TrashFileInput{
		PID: pid, FilePID: a.FilePID, Reason: plan.reason(),
		TrashPath: []byte(a.TrashDst), TrashDisplay: a.TrashDst,
	})
	if err != nil {
		if back := fsx.Move(a.TrashDst, a.Src); back != nil {
			s.log.Error("trashed file stranded: catalog write and rollback both failed",
				"file", a.Src, "trash", a.TrashDst, "err", back)
			return 0, nil, &applyError{disk: DiskStranded, trashPath: a.TrashDst, err: err}
		}
		s.abort(settle, pid, a.TrashDst)
		return 0, nil, &applyError{disk: DiskInPlace, err: err}
	}
	return size, res.Promoted, nil
}

// abort drops the pending row of a trash move that did not happen, and the entry folder
// made for it (and the trash folder, when that leaves it empty).
func (s *Service) abort(ctx context.Context, pid model.PID, trashDst string) {
	if err := s.store.DropPending(ctx, pid); err != nil {
		s.log.Warn("dropping the record of a trash move that did not happen", "trash", trashDst, "err", err)
	}
	entry := filepath.Dir(trashDst)
	_ = os.Remove(pathx.Long(entry))
	_ = os.Remove(pathx.Long(filepath.Dir(entry)))
}

// Sidecars lists, for each action, the file's own sidecars its deletion takes, replaying
// the run in order as Execute does: a sidecar another file of its name shares stays while
// that file does, and goes with the last of them the plan deletes.
func (p *Plan) Sidecars() [][]string {
	out := make([][]string, len(p.Actions))
	sib := organize.NewSiblings()
	for i := range p.Actions {
		a := &p.Actions[i]
		if a.Skip {
			continue
		}
		for _, m := range organize.SidecarMoves(a.Src, a.Src, sib) {
			if !m.Shared {
				out[i] = append(out[i], m.Src)
			}
		}
		sib.Left(a.Src)
	}
	return out
}

// sidecars takes a removed file's own sidecars with it: into its trash entry beside it, or
// deleted in a bypass mode. One another file of its name still uses stays, and one the run
// could not take stays where it was, as a failure.
func (s *Service) sidecars(a *Action, mode model.DeleteMode, sib *organize.Siblings) []Failure {
	sib.Left(a.Src)
	dst := a.TrashDst
	if mode.BypassesTrash() {
		dst = a.Src
	}
	var failed []Failure
	for _, m := range organize.SidecarMoves(a.Src, dst, sib) {
		if m.Shared {
			continue
		}
		var err error
		if mode.BypassesTrash() {
			err = os.Remove(pathx.Long(m.Src))
		} else {
			err = fsx.Move(m.Src, m.Dst)
		}
		if err != nil {
			failed = append(failed, Failure{FilePID: a.FilePID, Src: m.Src, Disk: DiskInPlace, Err: err.Error()})
		}
	}
	return failed
}

// Restore ensures a trashed file is back at its original path, with its sidecars and its
// folder's companions. It is idempotent: when the file is already at the original path (a
// retry after a prior restore whose re-scan failed) it only finishes bringing back what
// came with it, and nothing when the file there is not the one the entry trashed (its
// size differs), so the caller can safely re-run a failed restore. It refuses only when
// the original path is occupied by something else, or when the file is gone from both
// places. The caller re-scans the restored path to re-catalog it (un-archiving its item).
func (s *Service) Restore(entry model.TrashEntry) error {
	const op = "trash.Restore"
	orig, trashed := string(entry.OrigPath), string(entry.TrashPath)
	origHere, trashHere := fileExists(orig), fileExists(trashed)
	switch {
	case origHere && !trashHere:
		// Already back, by a restore that stopped before what came with the file; another
		// file at the path is none of this entry's, and keeps the extras out.
		if entry.Size > 0 && onDiskSize(orig) != entry.Size {
			return nil
		}
	case !origHere && trashHere:
		if err := fsx.Move(trashed, orig); err != nil {
			if errors.Is(err, fsx.ErrExist) {
				return waxerr.New(waxerr.CodeConflict, op, "original path is occupied: "+entry.OrigDisplay)
			}
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	case origHere && trashHere:
		return waxerr.New(waxerr.CodeConflict, op, "original path is occupied: "+entry.OrigDisplay)
	default:
		return waxerr.New(waxerr.CodeNotFound, op, "trashed file is gone: "+entry.OrigDisplay)
	}
	s.restoreExtras(orig, trashed)
	return nil
}

// restoreExtras moves back what the trash took with a file: its sidecars, beside it in its
// entry, and the companions of its folder and the folders above it, from the folder store.
// Junk is dropped, a name taken since leaves the file in the trash, and what it empties
// goes.
func (s *Service) restoreExtras(orig, trashed string) {
	entry := filepath.Dir(trashed)
	trash := filepath.Dir(entry)
	if !model.IsTrashName(filepath.Base(trash)) {
		return
	}
	root := filepath.Dir(trash)
	s.restoreFiles(entry, filepath.Dir(orig))
	_ = os.Remove(pathx.Long(entry))
	store := filepath.Join(trash, foldersDir)
	runs, err := os.ReadDir(pathx.Long(store))
	if err != nil {
		return
	}
	for _, run := range runs {
		for dir := filepath.Dir(orig); pathx.UnderRoot(root, dir) && !pathx.SamePath(root, dir); dir = filepath.Dir(dir) {
			rel, err := filepath.Rel(root, dir)
			if err != nil {
				break
			}
			kept := filepath.Join(store, run.Name(), rel)
			s.restoreFiles(kept, dir)
			_ = os.Remove(pathx.Long(kept))
		}
		_ = os.Remove(pathx.Long(filepath.Join(store, run.Name())))
	}
	_ = os.Remove(pathx.Long(store))
}

// restoreFiles moves the files directly in from back into to, never over a file there,
// and deletes the junk among them.
func (s *Service) restoreFiles(from, to string) {
	entries, err := os.ReadDir(pathx.Long(from))
	if err != nil {
		return
	}
	for _, e := range entries {
		p := filepath.Join(from, e.Name())
		switch {
		case !e.Type().IsRegular():
		case fsx.IsJunk(p):
			_ = os.Remove(pathx.Long(p))
		default:
			if err := fsx.Move(p, filepath.Join(to, e.Name())); err != nil {
				s.log.Warn("trash restore left a file in the trash", "file", p, "dst", filepath.Join(to, e.Name()), "err", err)
			}
		}
	}
}

// Sweep drops what the trash under root keeps that the journal is done with: the folders
// of entries it records as restored, which a restore that could not put a file back
// leaves, and stored folder companions no active entry came from. A folder the journal
// does not know may hold a user's only copy (a file whose rollback failed, a catalog
// restored from an older backup or kept by another catalog), so it stays, with what its
// run stored. Folder paths are compared without regard to case or Unicode form, so a
// spelling that differs from the journal's keeps what it holds.
func (s *Service) Sweep(root string, active, restored []model.TrashEntry) {
	trash := filepath.Join(root, model.TrashDirName)
	live, held, done := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, e := range active {
		live[entryName(e)] = true
		for dir := filepath.Dir(e.OrigDisplay); pathx.UnderRoot(root, dir) && !pathx.SamePath(root, dir); dir = filepath.Dir(dir) {
			if rel, err := filepath.Rel(root, dir); err == nil {
				held[pathx.CollisionKey(rel)] = true
			}
		}
	}
	for _, e := range restored {
		if n := entryName(e); !live[n] {
			done[n] = true
		}
	}
	dirs, err := os.ReadDir(pathx.Long(trash))
	if err != nil {
		return
	}
	for _, d := range dirs {
		p := filepath.Join(trash, d.Name())
		switch {
		case !d.IsDir():
		case d.Name() == foldersDir:
			// A run whose entry is still on disk and not restored belongs to an entry that
			// is active, whose folders are held anyway, or one the journal does not know.
			s.sweepStore(p, held, func(run string) bool { return !done[run] && fileExists(filepath.Join(trash, run)) })
		case done[d.Name()]:
			if err := os.RemoveAll(pathx.Long(p)); err != nil {
				s.log.Warn("sweeping a restored trash entry", "dir", p, "err", err)
			}
		}
	}
}

func entryName(e model.TrashEntry) string { return filepath.Base(filepath.Dir(e.TrashDisplay)) }

// sweepStore removes each run's folders that no active entry came from, keeping a run
// whole when keep says so, then the runs and the store once empty.
func (s *Service) sweepStore(store string, held map[string]bool, keep func(run string) bool) {
	runs, err := os.ReadDir(pathx.Long(store))
	if err != nil {
		return
	}
	var sweep func(dir, rel string)
	sweep = func(dir, rel string) {
		entries, err := os.ReadDir(pathx.Long(dir))
		if err != nil {
			return
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			r, p := filepath.Join(rel, e.Name()), filepath.Join(dir, e.Name())
			if !held[pathx.CollisionKey(r)] {
				if err := os.RemoveAll(pathx.Long(p)); err != nil {
					s.log.Warn("sweeping stored folder companions", "dir", p, "err", err)
				}
				continue
			}
			sweep(p, r)
		}
	}
	for _, run := range runs {
		if keep(run.Name()) {
			continue
		}
		p := filepath.Join(store, run.Name())
		sweep(p, "")
		_ = os.Remove(pathx.Long(p))
	}
	_ = os.Remove(pathx.Long(store))
}

// Purge permanently removes a trashed file (and its unique trash sub-directory)
// from disk, returning the bytes reclaimed. A missing file is not an error: the
// goal is that it is gone.
func (s *Service) Purge(entry model.TrashEntry) (int64, error) {
	size := onDiskSize(string(entry.TrashPath))
	// trash_path is <root>/.waxbin-trash/<unique>/<basename>; removing the unique
	// sub-directory cleans up the file and its container in one step.
	if err := os.RemoveAll(pathx.Long(filepath.Dir(string(entry.TrashPath)))); err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, "trash.Purge", err)
	}
	return size, nil
}

// libFor returns the library whose root contains path.
func libFor(libs []*model.Library, path string) (*model.Library, bool) {
	for _, lib := range libs {
		if pathx.UnderRoot(lib.RootPath(), path) {
			return lib, true
		}
	}
	return nil, false
}

func onDiskSize(path string) int64 {
	if info, err := os.Stat(pathx.Long(path)); err == nil {
		return info.Size()
	}
	return 0
}

func fileExists(path string) bool {
	_, err := os.Stat(pathx.Long(path))
	return err == nil
}
