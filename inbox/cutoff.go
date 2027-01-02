package inbox

import (
	"context"
	"encoding/json"
	"path/filepath"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/organize"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
)

// importDetail is how an import catalogs one file and what its batch does with the folder it
// was staged in, recorded beside the move (model.ImportPending.Detail) so an open after a crash
// can do both.
type importDetail struct {
	Copy     bool `json:"copy,omitempty"`
	Inbox    bool `json:"inbox,omitempty"`
	Acquired bool `json:"acquired,omitempty"`

	Kind        model.Kind              `json:"kind,omitempty"` // forced, else empty
	Album       string                  `json:"album,omitempty"`
	Position    *int                    `json:"position,omitempty"`
	Placeholder bool                    `json:"placeholder,omitempty"`
	Assign      *scan.Assignment        `json:"assign,omitempty"`
	StagedName  string                  `json:"stagedName,omitempty"`
	Acquisition *model.AcquisitionInput `json:"acquisition,omitempty"`
	Restores    model.PID               `json:"restores,omitempty"`
}

func detailOf(plan *Plan, a *Action) importDetail {
	d := importDetail{Copy: plan.Copy, Inbox: plan.Inbox, Acquired: plan.Acquired, Album: a.Album, Placeholder: a.PlaceholderCover,
		Assign: a.Assign, Acquisition: a.Acquisition, Restores: a.Restores}
	if a.stagedIn != "" {
		d.StagedName = pathx.RelUnder(a.stagedIn, a.Src)
	}
	if a.KindForced {
		d.Kind = a.Kind
	}
	if a.Kind == model.KindBook {
		d.Position = &a.Position
	}
	return d
}

// options steers the scan that catalogs the file. The staging folder's cover is placed after
// the batch's audio (settleLandings).
func (d importDetail) options() scan.FileOptions {
	return scan.FileOptions{Kind: d.Kind, Album: d.Album, Position: d.Position, CoverPending: !d.Acquired, PlaceholderCover: d.Placeholder,
		Assign: d.Assign, StagedName: d.StagedName}
}

func (d importDetail) pending(batch int64, lib *model.Library, a *Action) (model.ImportPending, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return model.ImportPending{}, waxerr.Wrap(waxerr.CodeInternal, "inbox.import", err)
	}
	return model.ImportPending{PID: model.NewPID(), BatchID: batch, LibraryID: lib.ID, Src: []byte(a.Src), Dst: []byte(a.Dst),
		Essence: a.Essence, Size: a.Size, Detail: string(b)}, nil
}

// landedFile is what cataloging a file did, as its record keeps it for a host that could not be
// handed it (BatchFiles): a FileOutcome but for the paths and the audio, which the record has raw.
type landedFile struct {
	ItemPID  model.PID               `json:"itemPid,omitempty"`
	FilePID  model.PID               `json:"filePid,omitempty"`
	Copy     bool                    `json:"copy,omitempty"`
	Verdict  scan.Verdict            `json:"verdict"`
	Relinked bool                    `json:"relinked,omitempty"`
	Absorbed map[model.PID]model.PID `json:"absorbed,omitempty"`
	Promoted []model.PromotedFile    `json:"promoted,omitempty"`
	Restores model.PID               `json:"restores,omitempty"`
	Assigned bool                    `json:"assigned,omitempty"`
}

// landed marks a file's record as of one the catalog holds, with what cataloging it did.
func (s *Service) landed(ctx context.Context, record model.PID, o FileOutcome) error {
	b, err := json.Marshal(landedFile{ItemPID: o.ItemPID, FilePID: o.FilePID, Copy: o.AttachedAsCopy, Verdict: o.Verdict,
		Relinked: o.Relinked, Absorbed: o.Absorbed, Promoted: o.Promoted, Restores: o.Restores, Assigned: o.Assigned})
	if err != nil {
		return waxerr.Wrap(waxerr.CodeInternal, "inbox.import", err)
	}
	return s.store.ImportLanded(ctx, record, o.FilePID, string(b))
}

// landedOutcome reads back what landed recorded.
func landedOutcome(f model.ImportedFile) (FileOutcome, error) {
	var l landedFile
	if err := json.Unmarshal([]byte(f.Outcome), &l); err != nil {
		return FileOutcome{}, waxerr.Wrap(waxerr.CodeInternal, "inbox.BatchFiles", err)
	}
	return FileOutcome{Src: string(f.Src), Path: string(f.Dst), EssenceHash: f.Essence, ItemPID: l.ItemPID, FilePID: l.FilePID,
		AttachedAsCopy: l.Copy, Verdict: l.Verdict, Relinked: l.Relinked, Absorbed: l.Absorbed, Promoted: l.Promoted,
		Restores: l.Restores, Assigned: l.Assigned}, nil
}

// BatchFiles says what importing each file of a batch did, for a batch whose report nobody was
// handed (Library.ImportBatchFiles).
func (s *Service) BatchFiles(ctx context.Context, batch model.PID) ([]FileOutcome, error) {
	files, err := s.store.ImportedFiles(ctx, batch)
	if err != nil {
		return nil, err
	}
	out := make([]FileOutcome, len(files))
	for i, f := range files {
		if out[i], err = landedOutcome(f); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// landings gathers the files an import placed, by the library each went to.
type landings struct {
	placed []organize.SidecarMove
	libs   []*model.Library
	files  map[int64][]scan.PlacedFile
}

func (l *landings) add(lib *model.Library, src, dst string, file model.PID) {
	if l.files == nil {
		l.files = map[int64][]scan.PlacedFile{}
	}
	if _, ok := l.files[lib.ID]; !ok {
		l.libs = append(l.libs, lib)
	}
	l.placed = append(l.placed, organize.SidecarMove{Src: src, Dst: dst})
	l.files[lib.ID] = append(l.files[lib.ID], scan.PlacedFile{FilePID: file, Path: dst})
}

// settleLandings does what waits for a batch's audio to have landed, returning how many covers
// it placed and staging folders it removed. The staging directories' covers are planned then,
// so a folder routed to more than one library leaves a cover in each destination. The album
// folders are those below root: the source and the folders below it, or only those below a
// configured inbox, which holds staged imports; files a host handed over carry nothing from
// their folders. It runs for a canceled batch too: the audio already landed, so a staging
// directory emptied before the cancel would otherwise keep a cover with nothing to hold it.
// The staging folders the import emptied are then removed; a copier still writing into one has
// a file there, which keeps it.
//
// Each file was cataloged before its folder's cover landed, so a read that found no picture in
// the tags said nothing of the cover. Once the covers are placed the catalog is told what
// stands beside each file, a cover or none. The pictures already in the artists' folders the
// files landed in are taken last, for a handed-over file too: they are the library's, not the
// staging folder's.
func (s *Service) settleLandings(ctx context.Context, l *landings, source, root string, asCopy, acquired bool) (covers, pruned int) {
	ctx = context.WithoutCancel(ctx)
	if !acquired {
		covers = s.placeCovers(organize.CoverMoves(l.placed, organize.PruneOptions(root, nil)), asCopy)
		pruned = s.pruneStaging(source, l.placed)
		for _, lib := range l.libs {
			s.cataloger.SettleFolderCovers(ctx, lib, l.files[lib.ID])
		}
	}
	for _, lib := range l.libs {
		files := l.files[lib.ID]
		paths := make([]string, len(files))
		for i, f := range files {
			paths[i] = f.Path
		}
		s.cataloger.SettleArtistArt(ctx, lib, paths)
	}
	return covers, pruned
}

// FinishCutOff ends an import batch a crash left running, as an open of the catalog finds it.
// A file that had left its staging folder is cataloged as the import would have, with its kind,
// its origin and its book. One that had not is left there for another import, a copy of it cut
// short removed. The batch then ends as crashed, counting what landed and keeping what became of
// each file that did (BatchFiles). A file under a library root that does not answer, or is empty
// as a mount point without its drive is, keeps the batch as it is for an open that finds the root.
// By then a file can have been moved on or deleted, so each is taken where it is.
func (s *Service) FinishCutOff(ctx context.Context, libs []*model.Library, cut model.CutOffImport) error {
	byID := make(map[int64]*model.Library, len(libs))
	for _, lib := range libs {
		byID[lib.ID] = lib
	}
	gate := fsx.RootGate{Holding: true, Down: func(root string, err error) {
		s.log.Warn("import recovery: a library root does not answer; the import cut off there waits for an open that finds it", "root", root, "err", err)
	}}
	for _, f := range cut.Files {
		if lib := byID[f.LibraryID]; lib != nil && gate.Root(ctx, string(lib.Root)) != nil {
			return ctx.Err()
		}
	}
	known := map[model.PID]bool{} // the files the batch has brought in, as far as it is known
	for _, f := range cut.Files {
		if o, err := landedOutcome(model.ImportedFile{Outcome: f.Outcome}); err == nil {
			known[o.FilePID] = true
		}
	}
	var staging fsx.RootGate
	batch, sib := cut.Batch, organize.NewSiblings()
	var done landings
	var detail importDetail // the batch's own part of it is every file's
	batch.Imported, batch.Bytes, batch.Errored = 0, 0, 0
	for _, f := range cut.Files {
		lib, src, dst := byID[f.LibraryID], string(f.Src), string(f.Dst)
		var d importDetail
		var outcome FileOutcome
		err := json.Unmarshal([]byte(f.Detail), &d)
		if err == nil && f.Done {
			outcome, err = landedOutcome(model.ImportedFile{Outcome: f.Outcome})
		}
		if err != nil || lib == nil {
			s.log.Warn("import recovery: the record of a file cannot be read", "src", src, "dst", dst, "err", err)
			continue
		}
		detail = d
		at := dst
		if f.Done {
			if at, err = s.standsAt(ctx, outcome.FilePID); err != nil {
				return err
			}
		} else {
			landed, err := s.landedCutOff(ctx, &staging, d.Copy, src, dst, batch.StartedAt)
			if err != nil {
				s.log.Warn("import recovery: a file cut off cannot be settled; a scan takes it as it finds it", "src", src, "dst", dst, "err", err)
				batch.Errored++
				continue
			}
			if !landed {
				if at, err = s.movedOn(ctx, &staging, d, f, batch.StartedAt, known); err != nil {
					return err
				}
				if at == "" {
					continue
				}
			}
			meant := d.Assign
			if err := s.yieldToSince(ctx, lib, at, f.Essence, &d); err != nil {
				return err
			}
			outcome = FileOutcome{Path: dst, Src: src, EssenceHash: f.Essence}
			if _, err := s.catalogPlaced(ctx, d, lib, src, at, sib, &outcome); err != nil {
				s.log.Warn("import recovery: a file that landed could not be cataloged", "dst", at, "err", err)
				batch.Errored++
				continue
			}
			if outcome.Assigned, err = s.filedAsMeant(ctx, at, f.Essence, meant); err != nil {
				return err
			}
			if outcome.Verdict, err = s.cameIn(ctx, outcome); err != nil {
				return err
			}
			if err := s.landed(ctx, f.PID, outcome); err != nil {
				return err
			}
			known[outcome.FilePID] = true
			s.log.Info("finished an import a crash cut off", "src", src, "dst", at, "item", outcome.ItemPID)
		}
		batch.Imported++
		batch.Bytes += f.Size
		if at != "" && outcome.FilePID != "" {
			done.add(lib, src, at, outcome.FilePID)
		}
	}
	if len(done.placed) > 0 {
		root := filepath.Dir(batch.Source)
		if detail.Inbox {
			root = batch.Source
		}
		s.settleLandings(ctx, &done, batch.Source, root, detail.Copy, detail.Acquired)
	}
	batch.State, batch.FinishedAt = model.ImportCrashed, nowNS()
	return s.store.UpdateImportBatch(ctx, &batch)
}

// standsAt is where a file the catalog had before the crash is by now, "" once it is gone.
func (s *Service) standsAt(ctx context.Context, file model.PID) (string, error) {
	f, err := s.store.FileByPID(ctx, file)
	if waxerr.Is(err, waxerr.CodeNotFound) {
		return "", nil
	}
	if err != nil || !pathExists(string(f.Path)) {
		return "", err
	}
	return string(f.Path), nil
}

// movedOn is where a file stands that is no longer where its import put it: a scan took it in while the
// batch waited for its drive, and it was moved since. It is the file of its audio that the library
// has come to hold since the import began, for the first time or again, and not one the batch has
// brought in beside it or a later import has. It is "" for a file that never landed and for one
// that is gone.
func (s *Service) movedOn(ctx context.Context, staging *fsx.RootGate, d importDetail, f model.ImportPending, began int64, known map[model.PID]bool) (string, error) {
	if f.Essence == "" {
		return "", nil
	}
	if staged, err := staging.Stands(ctx, string(f.Src)); ctx.Err() != nil || err == nil && staged && !d.Copy {
		return "", ctx.Err()
	}
	held, err := s.store.FilesByEssence(ctx, f.Essence)
	if err != nil {
		return "", err
	}
	for _, h := range held {
		came := h.FirstSeen >= began || d.Restores != "" && h.ItemPID == d.Restores
		if came && h.ImportedAt <= began && !known[h.FilePID] && h.LibraryID == f.LibraryID && h.OnDisk {
			return string(h.Path), nil
		}
	}
	return "", nil
}

// yieldToSince drops from what an import meant for a file the kind and the book somebody gave it
// since. A batch waiting for its drive is finished at a later open, and a scan can have
// cataloged the file by then. What nobody has touched is still the import's to say.
func (s *Service) yieldToSince(ctx context.Context, lib *model.Library, dst, essence string, d *importDetail) error {
	st, err := s.store.FileStanding(ctx, lib.ID, []byte(dst), essence, "")
	if err != nil || st == nil || string(st.Path) != dst {
		return err
	}
	if st.KindLocked {
		d.Kind = ""
	}
	held, err := s.store.AssignedPart(ctx, []byte(dst), essence, "")
	if err != nil {
		return err
	}
	if held != nil {
		d.Assign, d.Position, d.Album = nil, nil, ""
	}
	return nil
}

// filedAsMeant reports whether a file has the place in a book its import assigned it, and not one
// somebody gave it since, or none, its item made a track.
func (s *Service) filedAsMeant(ctx context.Context, dst, essence string, meant *scan.Assignment) (bool, error) {
	if meant == nil {
		return false, nil
	}
	held, err := s.store.AssignedPart(ctx, []byte(dst), essence, "")
	if err != nil || held == nil {
		return false, err
	}
	if meant.BookPID != "" {
		return held.Book.ItemPID == meant.BookPID, nil
	}
	return scan.NamesBook(meant.Title, held.Book.Title), nil
}

// cameIn is what a file did as it came into the catalog. One that was there before its import was
// finished, the crash having come after its put or a scan having read it since, is read again with
// nothing new in it, and what it did then is told by what it is now: a file that made its item was
// first seen as that was made.
func (s *Service) cameIn(ctx context.Context, o FileOutcome) (scan.Verdict, error) {
	switch {
	case o.Verdict != scan.VerdictUnchanged && o.Verdict != scan.VerdictUpdated && o.Verdict != scan.VerdictSidecars:
		return o.Verdict, nil
	case o.Restores != "":
		return scan.VerdictRevived, nil
	case o.AttachedAsCopy:
		return scan.VerdictCopy, nil
	}
	pid, file, err := s.store.FileOwner(ctx, o.FilePID)
	if err != nil || pid == "" {
		return o.Verdict, err
	}
	item, err := s.store.ItemByPID(ctx, pid)
	if err != nil {
		return o.Verdict, err
	}
	if item.CreatedAt == file.FirstSeen {
		return scan.VerdictCreated, nil
	}
	return scan.VerdictJoined, nil
}

// landedCutOff reports whether a file a crash caught between its staging folder and the library
// had landed. A copy takes its name once it is whole (fsx.PartOf), so a file at dst is the file,
// but for one an import has brought there that began later than this one (began): the download was
// approved again while the batch waited for its drive. Only a move whose source has yet to go is
// not made, and its copy is removed: the same bytes still staged. Another file staged since under
// the name, or a staging folder that does not answer, says nothing against it.
func (s *Service) landedCutOff(ctx context.Context, staging *fsx.RootGate, asCopy bool, src, dst string, began int64) (bool, error) {
	fsx.RemovePart(dst)
	if !pathExists(dst) {
		return false, nil
	}
	held, err := s.store.FileOccupants(ctx, dst)
	if err != nil {
		return false, err
	}
	for _, h := range held {
		if string(h.Path) == dst && h.ImportedAt > began {
			return false, nil
		}
	}
	if asCopy {
		return true, nil
	}
	if staged, err := staging.Stands(ctx, src); err != nil || !staged || onDiskSize(src) != onDiskSize(dst) {
		return true, ctx.Err()
	}
	if same, err := fsx.CopyOfStart(src, dst); err != nil || !same {
		return err == nil, err
	}
	return false, fsx.Remove(dst)
}
