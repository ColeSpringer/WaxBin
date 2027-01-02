// Package scan walks library roots and persists catalog rows. It is I/O-bound
// and never decodes PCM: per file it stats, hashes content and audio essence,
// reads tags, and writes through model.Catalog. PCM decoding belongs to the
// separate analysis pass.
//
// The one call into decode is decode.Probe, for a file whose container no tag
// parser covers. It reads that container's header so the row carries a real
// duration and sample rate instead of zeroes, and it decodes nothing, as the walk
// the reader asks decode for of a file of joined streams does not either.
package scan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/colespringer/waxbin/art"
	"github.com/colespringer/waxbin/decode"
	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// Scanner indexes files into the catalog.
type Scanner struct {
	cat    model.Catalog
	reader meta.Reader
	log    *slog.Logger
	now    func() time.Time // the heartbeat floor's clock; tests swap it
	// The walk, the per-file stat and the root check, which tests swap to make a folder or
	// a file unreadable without changing permissions, or a root that does not answer.
	walk  func(root string, fn fs.WalkDirFunc) error
	stat  func(path string) (fs.FileInfo, error)
	roots fsx.RootChecker

	// unreachable holds the roots found out of reach, so an outage is warned about once
	// rather than by every scheduled rescan that meets it, and held the counts the
	// survival gate last warned of by walked folder, for the same reason.
	reachMu     sync.Mutex
	unreachable map[string]bool
	held        map[string]gateCount

	// RollupSettleEvery is how many of a scan's puts leave their rollups for a settle
	// before the scan settles them (0 means 2,000). The scan settles once more as it ends,
	// so this bounds what a crash can leave for the next open to settle.
	RollupSettleEvery int
}

// rollupCadence settles what a scan's puts left pending (PutScannedTrackInput's
// DeferRollups) each time every more puts have landed. A failed settle is only logged:
// the next one, or the next read-write open, settles what it left.
type rollupCadence struct {
	cat   model.Catalog
	log   *slog.Logger
	every int
	puts  int
}

// put counts one deferred put, settling when the count reaches every.
func (c *rollupCadence) put(ctx context.Context) {
	if c == nil {
		return
	}
	if c.puts++; c.puts >= c.every {
		c.settle(ctx)
	}
}

func (c *rollupCadence) settle(ctx context.Context) {
	c.puts = 0
	if _, err := c.cat.SettleRollups(ctx); err != nil {
		warnUnlessCanceled(ctx, c.log, "scan: settling deferred rollups", err)
	}
}

// warnUnlessCanceled logs a failure a scan carries on past, unless ctx has ended: what the
// cancel cut short did not fail, and the scan ends as canceled.
func warnUnlessCanceled(ctx context.Context, log *slog.Logger, msg string, err error, attrs ...any) {
	if ctx.Err() == nil {
		log.Warn(msg, append(attrs, "err", err)...)
	}
}

// noteReach logs the reachability of lib's root when it changes: a warning when it goes
// out of reach, a note when it is back; a scan meeting an outage already warned about
// says so only at debug level.
func (s *Scanner) noteReach(lib model.PID, root string, err error) {
	s.reachMu.Lock()
	if s.unreachable == nil {
		s.unreachable = map[string]bool{}
	}
	was := s.unreachable[root]
	if err != nil {
		s.unreachable[root] = true
	} else {
		delete(s.unreachable, root)
	}
	s.reachMu.Unlock()
	const msg = "scan: library root is not reachable; nothing under it is marked missing"
	switch {
	case err != nil && !was:
		s.log.Warn(msg, "library", lib, "root", root, "err", err)
	case err != nil:
		s.log.Debug(msg, "library", lib, "root", root, "err", err)
	case was:
		s.log.Info("scan: library root is reachable again", "library", lib, "root", root)
	}
}

// outOfReach marks res's root out of reach for err's reason and notes it.
func (s *Scanner) outOfReach(root string, err error, res *Result) {
	res.RootUnreachable, res.RootReason, res.RootErr = true, fsx.ReasonOf(err), err
	s.noteReach(res.LibraryPID, root, err)
}

// emptyRoot marks res's root out of reach for standing empty where the catalog knows the
// files res.MissingHeld counts.
func (s *Scanner) emptyRoot(root string, res *Result) {
	s.outOfReach(root, fmt.Errorf("%w where the catalog knows %d files (a volume that is not mounted leaves it so)", fsx.ErrEmpty, res.MissingHeld), res)
}

// gateCount is what the survival gate held a walked folder's files on: the files read,
// those known, and those it kept.
type gateCount struct{ read, known, held int }

// gateHeld warns that the survival gate held a walked folder's files in lib, once while
// its counts stand, at debug after.
func (s *Scanner) gateHeld(folder string, lib model.PID, c gateCount) {
	s.reachMu.Lock()
	same := s.held[folder] == c
	if s.held == nil {
		s.held = map[string]gateCount{}
	}
	s.held[folder] = c
	s.reachMu.Unlock()
	level := slog.LevelWarn
	if same {
		level = slog.LevelDebug
	}
	s.log.Log(context.Background(), level, "scan: skipping deletion reconciliation (survival gate): fewer than half of known files were read; "+
		"rows kept in case the root is only transiently unavailable, until a scan is asked to reconcile deletions",
		"library", lib, "root", folder, "read", c.read, "known", c.known, "would_mark_missing", c.held)
}

// gateLet forgets what the survival gate last held the files of a walked folder, and of
// the folders below it, on.
func (s *Scanner) gateLet(folder string) {
	s.reachMu.Lock()
	for held := range s.held {
		if pathx.UnderRoot(folder, held) {
			delete(s.held, held)
		}
	}
	s.reachMu.Unlock()
}

// New builds a scanner over a catalog and metadata reader.
func New(cat model.Catalog, reader meta.Reader, log *slog.Logger) *Scanner {
	if reader == nil {
		reader = meta.NewReader()
	}
	if log == nil {
		log = slog.Default()
	}
	return &Scanner{cat: cat, reader: reader, log: log, now: time.Now, walk: fsx.WalkRoot, stat: os.Stat}
}

// Request describes one scan.
type Request struct {
	Library *model.Library // target library (provides root + id)
	SubPath string         // optional sub-path under the root; empty scans the whole root
	// Force bypasses the incremental fast-path: every file is re-hashed, re-parsed,
	// and re-upserted even when its size and mtime are unchanged. Use it to repair a
	// catalog or after an essence-algorithm change. It does not affect analysis,
	// which re-runs on its own analysis_version.
	Force bool
	// Adoption carries a rebuild's run state across the libraries it scans in turn (see
	// Adoption); nil keeps it for this library's walk alone.
	Adoption *Adoption
	// AdoptStampedPIDs makes the scan pass each file's WAXBIN_ITEM_PID tag to the
	// store as a preferred item PID, so a rebuild restores original identities. The
	// store adopts it only when creating a new item and only when unambiguous. Off for
	// a normal scan (the store owns PID assignment).
	AdoptStampedPIDs bool
	// ForceReconcile bypasses the survival gate's ">=50% of known files must be seen"
	// floor, so a deliberate large deletion is reconciled (deleted items become missing)
	// instead of latching present forever. It still requires the root to be there and
	// readable: an absent or unreadable root is never reconciled. It is an explicit
	// operator action; the watcher never sets it, so a transient mount loss during a
	// scheduled/forced watch rescan can never wipe the catalog.
	ForceReconcile bool
	// IgnoreLocks re-derives every field from the file's tags even when the user has
	// locked it, so a `scan --force --ignore-locks` deliberately discards curated
	// edits. Off by default: a normal or forced scan preserves locked fields.
	IgnoreLocks bool
	// ReResolve reads every file as Force does and resolves each one's artists, album,
	// genres and a book's author and series from its tags again, which a read of
	// unchanged bytes otherwise skips, so files land under the names they state rather
	// than where an earlier resolve or a fold since forgotten put them. Locked fields hold.
	ReResolve bool
}

// Result tallies what a scan did. Every field but Missing counts files, not items: the
// Items* names say what cataloging a file did, not how many items came out of it.
//
// The two diverge for a single-file album rip, where one .cue-carved file becomes N
// virtual-track items and still reports ItemsCreated 1. Nothing here is an item
// count; query the catalog for that.
//
// The outcomes partition the files: each audio file takes exactly one of ItemsCreated,
// ItemsUpdated, SidecarsUpdated, Copies, Unchanged and Errored, so
//
//	AudioFiles == ItemsCreated + ItemsUpdated + SidecarsUpdated + Copies + Unchanged + Errored
//	FilesSeen  == AudioFiles + Skipped
//
// Relinked and Reread ride alongside whichever outcome a file took. Missing counts
// items, Promoted and Dropped count files reconciliation and the scan's writes settled
// outside the walk, MissingHeld and PartsGone the cataloged files it did not find and left
// alone, and WalkErrors and Links count entries the walk could not read at all or did not
// follow, which are in none of the others. Converted, Absorbed and Created sit outside the
// partition too: they say what the scan's writes did to items' pids.
//
// Its JSON, which a job's row holds, leaves out what is zero.
type Result struct {
	FilesSeen int `json:",omitempty"`
	// AudioFiles is every audio file the scan visited, an errored one included.
	AudioFiles int `json:",omitempty"`
	// ItemsCreated is audio files whose scan created at least one item (one rip that
	// created twelve virtual tracks counts once).
	ItemsCreated int `json:",omitempty"`
	// ItemsUpdated is audio files whose content changed, whose rescan re-derived a
	// stored field over unchanged bytes (a forced rescan of a catalog-only edit) or
	// measured them anew (model.ScanItemResult.FactsChanged), that joined an existing
	// item as a new file of it (a book's next part, a better encoding taking the item
	// over), or that brought a missing item back.
	ItemsUpdated int `json:",omitempty"`
	// ArtistArt is the pictures artists took from their folders, or gave up when the file
	// went, one for each role of each artist.
	ArtistArt int `json:",omitempty"`
	// SidecarsUpdated is audio files whose .lrc/.cue or cover change was applied
	// without the audio changing.
	SidecarsUpdated int `json:",omitempty"`
	// Copies is audio files that joined an existing item as alternates: the same audio
	// as its primary, or another encoding of its recording, newly found or given up by
	// another item or a part's place. A copy read again is Unchanged, SidecarsUpdated when
	// its read moved only the item's cover, or ItemsUpdated when its bytes or facts changed
	// or it brought its item back, and one moved with its folder counts in Relinked too.
	Copies int `json:",omitempty"`
	// Unchanged is audio files the scan left as they were: fast-pathed on a size and
	// mtime match, or read in full and found the same.
	Unchanged int `json:",omitempty"`
	Errored   int `json:",omitempty"`
	// Relinked is audio files matched to an existing file row by essence hash (a move
	// or rename).
	Relinked int `json:",omitempty"`
	// Reread is cataloged audio files the scan read in full rather than fast-pathing:
	// every one under Force, else those whose size or mtime moved, whose sidecar changed
	// or that were owed a read, as a copy given its item is until it gets one.
	Reread  int `json:",omitempty"`
	Missing int `json:",omitempty"` // items reconciled to 'missing' (backing files gone from disk, or under a folder the walk passes over)
	// Promoted is files re-read as the scan ends: alternates given the place of a primary
	// or part their item lost (a vanished file, or a primary re-keyed to another item),
	// and other encodings an item's re-key, or a wait on its retagged primary, left read
	// against a stale key.
	Promoted int `json:",omitempty"`
	// Dropped is the rows of gone files reconciliation removed: a gone alternate, or a
	// row no item held.
	Dropped    int `json:",omitempty"`
	Skipped    int `json:",omitempty"` // non-audio files
	WalkErrors int `json:",omitempty"` // entries the walk could not read
	// Links is the symbolic links the walk met below the root, none of them followed: a
	// linked folder's files are not cataloged, and neither is a linked file.
	Links int `json:",omitempty"`
	// SubPathGone says the sub-path asked for was not there, so the scan walked nothing
	// and reconciled what the catalog held under it, unless the root stood empty
	// (model.RootEmpty). SubPathLinked says it is reached through a link below the root,
	// which the whole-library walk never follows, so the scan walked nothing and
	// reconciled what the catalog held under it the same way.
	SubPathGone   bool `json:",omitempty"`
	SubPathLinked bool `json:",omitempty"`
	// RootUnreachable says the library root was not there, not a folder, not readable, or
	// a folder with nothing in it where the catalog knows files, any of which may only be
	// a drive that is not mounted, so nothing under it was marked missing; RootReason says
	// which, and RootErr says it as the scan found it (a job's stored result leaves it
	// out). An absent root is one walk error and is not walked at all.
	RootUnreachable bool             `json:",omitempty"`
	RootReason      model.RootReason `json:",omitempty"`
	RootErr         error            `json:"-"`
	// MissingHeld is the known files the scan did not find that the survival gate kept as
	// they are, fewer than half of the known files having been read or the root standing
	// empty (model.RootEmpty), and that a forced reconcile (Request.ForceReconcile) marks.
	// A root out of reach otherwise holds none here, the scan not having looked.
	MissingHeld int `json:",omitempty"`
	// PartsGone is the parts of books the scan did not find while the rest of their book is
	// there. The book stays present and keeps each one's place, so a scan counts it again
	// until the file is back or the book loses the rest; a forced reconcile marks none.
	PartsGone int `json:",omitempty"`

	// LibraryPID and LibraryName name the library a scan walked, its pid and display
	// root; a total over several libraries leaves them empty, and RootReason and RootErr
	// too.
	LibraryPID  model.PID `json:",omitempty"`
	LibraryName string    `json:",omitempty"`

	// Converted lists the items the scan turned into another kind in place, keeping their
	// pids (a track read as a book, a book's last part read as a track). Absorbed maps
	// each item it folded away to the item that took it in, followed through any chain to
	// where it ended (the tracks a book's root now reads as its parts, the tracks a cue
	// sheet's removal folds back into the whole file). Created maps each item it minted for
	// a file another item held to that item (a part leaving its book, the tracks a sheet
	// carves out of a whole file). An item absorbed in the end is in neither of the others.
	Converted []model.PID             `json:",omitempty"`
	Absorbed  map[model.PID]model.PID `json:",omitempty"`
	Created   map[model.PID]model.PID `json:",omitempty"`
}

// OutOfReach returns why the scan found its library root out of reach, nil when it
// reached it, as a watch.Engine reports it: a root that is gone matches fs.ErrNotExist,
// one that did not answer fsx.ErrUnverified, and one standing empty fsx.ErrEmpty, as a
// check of the root would.
func (r *Result) OutOfReach() error {
	switch {
	case !r.RootUnreachable:
		return nil
	case r.RootErr != nil:
		return r.RootErr
	}
	switch r.RootReason {
	case model.RootGone:
		return &rootError{"the library root is not there", fs.ErrNotExist}
	case model.RootNoAnswer:
		return &rootError{"the library root did not answer in time", fsx.ErrUnverified}
	case model.RootEmpty:
		return &rootError{"the library root is empty where the catalog knows files", fsx.ErrEmpty}
	}
	return &rootError{"the library root could not be read", nil}
}

// rootError is a root out of reach as a scan's result tells it, matching the error a
// check of the root gives for the same reason.
type rootError struct {
	msg string
	is  error
}

func (e *rootError) Error() string { return e.msg }
func (e *rootError) Unwrap() error { return e.is }

// Heartbeat is the progress callback invoked periodically during a scan. progress is the
// fraction of the audio files to visit that the scan has visited, below 1 until the
// closing call.
type Heartbeat func(progress float64, msg string) error

// A heartbeat is due every heartbeatEvery files seen, and sent only when heartbeatFloor
// has passed since the last, since a server writes the job row on each one.
const (
	heartbeatEvery = 50
	heartbeatFloor = 250 * time.Millisecond
)

// Scan walks the request's root (or sub-path) and persists every audio file. A root
// that is itself a link to a folder is walked as that folder, every file spelled under
// the root as registered; a link below the root is counted (Result.Links) and not
// followed, so no loop is walked and no file is cataloged twice through two paths. A
// sub-path reached through one walks nothing and says so (Result.SubPathLinked), and
// what the catalog held under it is reconciled missing, as the next whole-library scan
// would do. hb may be nil.
func (s *Scanner) Scan(ctx context.Context, req Request, hb Heartbeat) (*Result, error) {
	const op = "scan.Scan"
	if req.Library == nil {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "scan request has no library")
	}
	root := string(req.Library.Root)
	walkRoot := root
	if req.SubPath != "" {
		// A relative sub-path is interpreted under the library root; an absolute
		// one is used as-is. Either way it must resolve to within the root.
		walkRoot = req.SubPath
		if !filepath.IsAbs(walkRoot) {
			walkRoot = filepath.Join(root, walkRoot)
		}
		walkRoot = filepath.Clean(walkRoot)
		if !pathx.UnderRoot(root, walkRoot) {
			return nil, waxerr.New(waxerr.CodeInvalid, op, "sub-path is outside the library root (a sub-path is spelled under the root as registered)")
		}
		// Re-anchor on the stored root's spelling. UnderRoot folds case, so on Windows
		// a sub-path may pass the guard while carrying a different casing of the root
		// than the catalog holds. Left alone, scopePrefix would miss the path byte-range
		// in LoadScopedFileIndex and every walked path would miss fileByPathTx, so the
		// whole subtree would re-insert as new file rows.
		//
		// This fixes the root prefix only. Rel returns the remainder as the caller typed
		// it, so a re-cased component below the root still walks and stores that casing;
		// see the note beside fileByPathDB for why that is left alone.
		if rel, err := filepath.Rel(root, walkRoot); err == nil {
			walkRoot = filepath.Join(root, rel)
			if err := passedSubPath(op, rel); err != nil {
				return nil, err
			}
		}
	}

	res := &Result{LibraryPID: req.Library.PID, LibraryName: req.Library.DisplayRoot}
	if err := s.roots.Check(ctx, root); err != nil {
		if ctx.Err() != nil {
			return nil, waxerr.FromContext(op, ctx.Err(), waxerr.CodeIO)
		}
		s.outOfReach(root, err, res)
		res.WalkErrors = 1
		if hb != nil {
			_ = hb(1, "library root is not reachable")
		}
		return res, nil
	}
	// Judged once the root answered, since both stat the sub-path and a mount that does
	// not answer would hold them as it would the root check. A sub-path reached through a
	// link below the root is what the whole-library walk never meets, so it is walked as
	// that walk would walk it, not at all, and what the catalog holds under it is
	// reconciled. Any other is judged as the disk spells it too, since Windows reaches the
	// trash, say, through a short or trailing-dot spelling of its name.
	if walkRoot != root {
		if link, ok := fsx.LinkBelow(root, walkRoot); ok {
			s.log.Debug("scan sub-path is behind a link, which a scan does not follow", "path", walkRoot, "link", link)
			res.SubPathLinked = true
		} else if err := passedSubPath(op, spelledRel(root, walkRoot)); err != nil {
			return nil, err
		}
	}
	sc := &scanCtx{cache: artCacheAt(root), force: req.Force || req.ReResolve, reResolve: req.ReResolve, adopt: req.AdoptStampedPIDs, preserveLocks: !req.IgnoreLocks,
		folders: map[string]*folderState{}, adoption: req.Adoption, ids: &identities{}}
	sc.cache.log = s.log
	if sc.adopt && sc.adoption == nil {
		sc.adoption = &Adoption{}
	}
	// A canceled or failed scan reports what its writes did to pids too.
	defer sc.ids.fill(res)
	every := s.RollupSettleEvery
	if every <= 0 {
		every = 2000
	}
	sc.rollups = &rollupCadence{cat: s.cat, log: s.log, every: every}
	// A canceled or failed scan settles what it put too.
	defer sc.rollups.settle(context.WithoutCancel(ctx))

	// Preload the scope's file index once, so the walk fast-paths an unchanged file
	// (size+mtime match) in memory and reconciles vanished ones at end-of-walk, with
	// no per-file SELECT. A load failure degrades to a full scan with no
	// reconciliation rather than aborting.
	var scopePrefix []byte
	if req.SubPath != "" {
		scopePrefix = append([]byte(walkRoot), filepath.Separator)
	}
	idx, err := s.cat.LoadScopedFileIndex(ctx, req.Library.ID, scopePrefix)
	switch {
	case err == nil:
		sc.index = idx
	case ctx.Err() != nil:
		return res, waxerr.FromContext(op, ctx.Err(), waxerr.CodeIO)
	default:
		s.log.Warn("scan fast-path disabled: could not preload file index", "err", err)
	}
	sc.passOver(root)
	knownCount := len(sc.index)

	// The progress denominator: the files the index expects, or on a first scan a count
	// taken before cataloging starts.
	expected := knownCount
	if expected == 0 && hb != nil {
		expected = countAudio(ctx, walkRoot)
	}
	lastBeat := s.now()
	beat := func() error {
		if t := s.now(); t.Sub(lastBeat) >= heartbeatFloor {
			lastBeat = t
			done := res.AudioFiles
			return hb(float64(done)/float64(max(expected, done+1)), "scanned "+strconv.Itoa(res.FilesSeen)+" files")
		}
		return nil
	}

	// A sub-path removed since it was named (a folder a delete or a move emptied, or one
	// removed by hand) is nothing to walk and no walk error: the reconcile below marks what
	// the catalog held under it missing.
	walk := s.walk
	if walkRoot != root && !res.SubPathLinked && subPathGone(walkRoot) {
		s.log.Debug("scan sub-path is gone", "path", walkRoot)
		res.SubPathGone = true
	}
	if res.SubPathGone || res.SubPathLinked {
		walk = func(string, fs.WalkDirFunc) error { return nil }
	}
	pictures := newArtistPictures()
	walkErr := walk(walkRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				s.outOfReach(root, err, res)
			} else {
				s.log.Warn("walk entry", "path", path, "err", err)
			}
			res.WalkErrors++
			sc.unreadable = append(sc.unreadable, path)
			return nil // keep going past unreadable entries
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			// Never descend into the library's trash: those files were deleted, and
			// re-cataloging them would resurrect the items they backed. Nor into the
			// folders a system keeps: its litter (netatalk's .AppleDouble holds resource
			// forks under the audio's own names), recycle bins and snapshots, whose files
			// are not the library's, and a volume's housekeeping (lost+found).
			if PassedOver(d.Name(), true) {
				return fs.SkipDir
			}
			return nil
		}
		if fsx.EntryIsLink(d) {
			res.Links++
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}

		res.FilesSeen++
		s.leaveFolders(ctx, req.Library, root, walkRoot, path, sc, res)
		// A "._" resource fork macOS leaves beside the audio it copies carries the audio's
		// name and none of its sound.
		if isAudio(path) && !PassedOver(d.Name(), false) {
			res.AudioFiles++
			pictures.song(root, path)
			if err := s.scanAudioFile(ctx, req.Library, root, path, res, sc, ""); err != nil {
				// A file the cancel cut short is no fault of the file's.
				if ctx.Err() != nil {
					return ctx.Err()
				}
				s.log.Warn("scanning file", "path", path, "err", err)
				res.Errored++
			}
		} else {
			res.Skipped++
			pictures.meet(path)
		}
		if hb != nil && res.FilesSeen%heartbeatEvery == 0 {
			return beat()
		}
		return nil
	})
	if walkErr != nil {
		return res, waxerr.FromContext(op, walkErr, waxerr.CodeIO)
	}
	s.leaveFolders(ctx, req.Library, root, walkRoot, "", sc, res)

	// Reconcile deletions: entries still in the index were never walked, so their
	// files are gone from disk. The survival gate refuses to act on a transiently
	// unavailable root, so a momentary mount loss cannot mark the whole library
	// missing.
	unsettled := s.reconcileMissing(ctx, root, walkRoot, sc, knownCount, req.ForceReconcile, res)
	if !res.RootUnreachable {
		s.noteReach(res.LibraryPID, root, nil)
	}
	s.rereadPromoted(ctx, sc, res)
	if unsettled != nil {
		return res, waxerr.FromContext(op, unsettled, waxerr.CodeIO)
	}
	if !res.RootUnreachable {
		look := artistLook{met: pictures, walked: walkRoot, doubted: res.MissingHeld > 0}
		if walkRoot != root && !res.SubPathLinked {
			look.dirs = pictures.lookAbove(root, []string{filepath.Dir(walkRoot)})
		}
		if hb != nil {
			look.beat = beat
		}
		moved, err := s.settleArtistArt(ctx, req.Library, look)
		res.ArtistArt = moved
		if err != nil {
			return res, waxerr.FromContext(op, err, waxerr.CodeIO)
		}
	}

	if hb != nil {
		_ = hb(1, "scanned "+strconv.Itoa(res.FilesSeen)+" files")
	}
	return res, nil
}

// passedSubPath refuses a sub-path, relative to its library root, that is or lies below a
// folder every walk passes over: a walk starting there would never meet the skip.
func passedSubPath(op, rel string) error {
	for name := range strings.SplitSeq(rel, string(filepath.Separator)) {
		switch {
		case model.IsTrashName(name):
			return waxerr.New(waxerr.CodeInvalid, op, "sub-path is inside the library trash")
		case PassedOver(name, true):
			return waxerr.New(waxerr.CodeInvalid, op, "sub-path is inside "+name+", a folder every scan passes over")
		}
	}
	return nil
}

// subPathGone reports whether sub is absent. Scan has found its root reachable by then.
func subPathGone(sub string) bool {
	_, err := os.Lstat(sub)
	return errors.Is(err, fs.ErrNotExist)
}

// scanCtx carries the per-scan fast-path state through the walk. The walk is
// single-goroutine (WalkDir invokes its callback sequentially), so the index map
// needs no locking.
type scanCtx struct {
	index         map[string]model.ScopedFile // path -> known file; entries deleted as visited
	passed        map[string]model.PID        // path -> known file the walk never reads (passOver)
	force         bool                        // bypass the fast-path (re-hash everything)
	reResolve     bool                        // resolve every put's entities again (Request.ReResolve)
	adopt         bool                        // pass WAXBIN_ITEM_PID hints to the store (rebuild)
	adoption      *Adoption                   // the rebuild's run state, set when adopt is
	preserveLocks bool                        // keep user-locked fields from being re-derived from tags
	cache         *artCache
	promoted      []model.PromotedFile  // alternates a write promoted, re-read as the scan ends
	last          *model.ScanItemResult // the store's outcome for the file put last
	unreadable    []string              // entries the walk could not read, whose files are not reconciled
	// The folder rule's state (folder.go): a walk's album folders, the ones it is inside
	// (innermost last), and whether a read is the rule's second look at a file, written
	// only when the file joins a book (adoptOnly) or read with the rule left out
	// (unadopt). folders is nil outside a walk. albums caches the ALBUM of a book's
	// primary file the rule read.
	folders            map[string]*folderState
	open               []string
	adoptOnly, unadopt bool
	albums             map[string]string
	// album, position, pin, pinBy, coverPending, placeholder, assign, withdraw, stagedName and job are FileOptions', for
	// a single-file scan; job reaches the re-reads of the files its puts promote too.
	album        string
	position     *int
	pin          bool
	pinBy        model.Attribution
	coverPending bool
	placeholder  bool
	assign       *Assignment
	withdraw     bool
	stagedName   string
	job          model.PID
	// rollups is the walk's settle cadence, nil outside a walk, where a put recomputes the
	// rollups it touches itself.
	rollups *rollupCadence
	// ids gathers what the scan's puts did to items' pids (Result.Converted, Absorbed,
	// Created), nil where nobody reads it.
	ids *identities
}

// reconcileMissing marks the items behind the index's residual (unwalked) files as
// missing, behind a survival gate. The gate distinguishes a genuine removal (a sub-path
// gone from a root that is there, or a healthy scan that simply saw fewer files) from a
// transient failure (the root absent, or empty/unreadable, or a partial walk that saw
// far fewer files than known), and skips reconciliation entirely on the transient
// cases, logging a degraded warning and keeping every row, so a momentary mount loss
// cannot wipe the catalog. The files under what the walk passes over (sc.passed) go with
// the residual the gate lets go, once the root shows itself a folder holding something or
// the scan is forced, as files that left the library: no scan reads them again. An error,
// the catalog's refusal to mark them or ctx's when it ended first, leaves them as they were.
func (s *Scanner) reconcileMissing(ctx context.Context, root, walkRoot string, sc *scanCtx, knownCount int, forceReconcile bool, res *Result) error {
	if ctx.Err() != nil {
		return ctx.Err() // a canceled scan is incomplete; do not treat unwalked files as missing
	}
	pids, let := s.vanished(ctx, root, walkRoot, sc, knownCount, forceReconcile, res)
	var left []model.PID
	if let && len(sc.passed) > 0 && (forceReconcile || s.roots.Holds(ctx, root) == nil) {
		left = slices.Collect(maps.Values(sc.passed))
	}
	// A look the cancel cut short found nothing gone, which says nothing.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// One call, so an item whose files all went is marked missing rather than handed a
	// passed-over copy in place of a file the gate let go.
	if len(pids)+len(left) == 0 {
		return nil
	}
	mr, err := s.cat.MarkFilesMissing(ctx, pids, left...)
	if err != nil {
		return err
	}
	res.Missing, res.Dropped, res.PartsGone = mr.Marked, mr.Dropped, mr.Kept
	sc.promoted = append(sc.promoted, mr.Promoted...)
	return nil
}

// vanished returns the files of the index's residual the survival gate lets go and true,
// or none and false when it holds them, counting those it held in res.MissingHeld.
func (s *Scanner) vanished(ctx context.Context, root, walkRoot string, sc *scanCtx, knownCount int, forceReconcile bool, res *Result) ([]model.PID, bool) {
	if len(sc.index) == 0 {
		s.gateLet(walkRoot)
		return nil, true // every known file was seen; nothing vanished
	}
	unread := sc.unreadable
	gone := func() []model.PID {
		pids := make([]model.PID, 0, len(sc.index))
		for path, e := range sc.index {
			// A file under a folder the walk could not read was never looked for.
			if slices.ContainsFunc(unread, func(dir string) bool { return pathx.UnderRoot(dir, path) }) {
				continue
			}
			pids = append(pids, e.FilePID)
		}
		return pids
	}
	if res.RootUnreachable {
		return nil, false // the walk could not read the root
	}
	// Bounded, as the root's own check is: a server restarting as the walk ends holds a
	// plain stat until it is back.
	statErr := s.roots.Check(ctx, walkRoot)
	if ctx.Err() != nil {
		return nil, false
	}
	switch {
	case walkRoot != root && res.SubPathLinked:
		// The sub-path is behind a link the library never follows: what it held is gone
		// from the library's point of view, the root having answered already.
		unread = nil
	case errors.Is(statErr, fs.ErrNotExist) && walkRoot != root:
		// The sub-path is gone on its own from a root that holds something, and what it
		// held is reconciled, or with the root, as from a mount point whose drive was
		// unplugged.
		err := s.roots.Holds(ctx, root)
		if forceReconcile && errors.Is(err, fsx.ErrEmpty) {
			err = nil
		}
		switch {
		case ctx.Err() != nil:
			return nil, false
		case errors.Is(err, fsx.ErrEmpty):
			res.MissingHeld = len(gone())
			s.emptyRoot(root, res)
			return nil, false
		case err != nil:
			s.outOfReach(root, err, res)
			return nil, false
		}
		unread = nil
	case errors.Is(statErr, fs.ErrNotExist):
		// The root went while the scan ran, as an unmounted drive does.
		s.outOfReach(root, statErr, res)
		return nil, false
	case statErr != nil:
		if walkRoot == root {
			s.outOfReach(root, statErr, res)
		} else {
			s.log.Warn("scan: sub-path unreadable, skipping deletion reconciliation", "path", walkRoot, "err", statErr)
			// The walk counted a folder it could not read; one lost since counts here.
			res.WalkErrors = max(res.WalkErrors, 1)
		}
		return nil, false
	case forceReconcile:
		// The operator explicitly asked to reconcile deletions (the root is readable),
		// so bypass the floor. This is the recovery path for a genuine >50% deletion that the
		// survival gate would otherwise never reconcile.
	default:
		// Root exists: require a floor. Reading no file, or fewer than half of what we
		// previously knew, reads as a transient empty/unreadable mount rather than a real
		// mass deletion, so keep the rows. A file the scan visited but could not read
		// counts as unread. A genuine large deletion is not reconciled here (the survival
		// gate protects against a mount blip); the operator runs `scan
		// --reconcile-deletions` to force it. A root with nothing in it at all reads as a
		// mount point without its drive, and so out of reach.
		if read := res.AudioFiles - res.Errored; read == 0 || read*2 < knownCount {
			res.MissingHeld = len(gone())
			if walkRoot == root && read == 0 && errors.Is(s.roots.Holds(ctx, root), fsx.ErrEmpty) {
				s.emptyRoot(root, res)
				return nil, false
			}
			s.gateHeld(walkRoot, res.LibraryPID, gateCount{read, knownCount, res.MissingHeld})
			return nil, false
		}
	}
	s.gateLet(walkRoot)
	return gone(), true
}

// passOver moves out of the index into sc.passed the files the walk of root never reads
// (walkSkips): rows scans made before they passed such folders over.
func (sc *scanCtx) passOver(root string) {
	for path, e := range sc.index {
		if walkSkips(root, path) {
			delete(sc.index, path)
			if sc.passed == nil {
				sc.passed = map[string]model.PID{}
			}
			sc.passed[path] = e.FilePID
		}
	}
}

// walkSkips reports whether the walk of root never reads path: a folder above it is one
// the walk passes over, or its name is litter.
func walkSkips(root, path string) bool {
	rest, ok := strings.CutPrefix(path, root)
	if !ok {
		return false
	}
	sep := string(filepath.Separator)
	rest = strings.TrimPrefix(rest, sep)
	for {
		name, below, folder := strings.Cut(rest, sep)
		if !folder {
			return PassedOver(name, false)
		}
		if PassedOver(name, true) {
			return true
		}
		rest = below
	}
}

// rereadPromoted re-reads the files the scan's writes promoted, counting them in the
// result: each was counted on its own visit or belongs to another library, so they take
// no outcome of their own.
func (s *Scanner) rereadPromoted(ctx context.Context, sc *scanCtx, res *Result) {
	res.Promoted += s.reread(ctx, sc.promoted, sc.preserveLocks, sc.rollups, sc.ids, sc.job)
	sc.promoted = nil
}

// RereadPromoted re-reads files a write promoted in place of one their item lost, so each
// item follows the tags of the file that now owns it, and returns how many distinct files
// it was given. Each is read under its own library's root. A file no longer on disk is
// skipped (a later action took it too), and a failure is logged; a promoted file owes its
// read until it gets one, so the next scan reads it in full either way.
func (s *Scanner) RereadPromoted(ctx context.Context, promoted []model.PromotedFile) int {
	return s.reread(ctx, promoted, true, nil, nil, "")
}

func (s *Scanner) reread(ctx context.Context, promoted []model.PromotedFile, preserveLocks bool, rollups *rollupCadence, ids *identities, job model.PID) int {
	seen := map[string]bool{}
	var files []model.PromotedFile
	for _, p := range promoted {
		if !seen[string(p.Path)] {
			seen[string(p.Path)] = true
			files = append(files, p)
		}
	}
	if len(files) == 0 || ctx.Err() != nil {
		return len(files)
	}
	libs, err := s.cat.Libraries(ctx)
	if err != nil {
		warnUnlessCanceled(ctx, s.log, "re-reading promoted files", err)
		return len(files)
	}
	for _, p := range files {
		if ctx.Err() != nil {
			break
		}
		path := string(p.Path)
		i := slices.IndexFunc(libs, func(l *model.Library) bool { return l.ID == p.LibraryID })
		if i < 0 {
			continue
		}
		if _, err := s.stat(path); err != nil {
			continue
		}
		lib := libs[i]
		reread := &scanCtx{cache: artCacheAt(string(lib.Root)), preserveLocks: preserveLocks, rollups: rollups, ids: ids, job: job}
		if err := s.scanAudioFile(ctx, lib, string(lib.Root), path, &Result{}, reread, ""); err != nil {
			warnUnlessCanceled(ctx, s.log, "re-reading a promoted file", err, "path", path)
		}
	}
	return len(files)
}

// ScanFile catalogs a single audio file under its library, classifying its kind by
// EffectiveKind. It is the entry point for re-cataloging one restored or freshly-imported file
// without walking the whole root; it shares the per-file path with the full scan, so
// identity, essence-relink, and change detection behave identically. A non-audio path
// is a no-op.
func (s *Scanner) ScanFile(ctx context.Context, lib *model.Library, path string) (*Result, error) {
	res, _, err := s.ScanFileWith(ctx, lib, path, FileOptions{})
	return res, err
}

// ScanFileAs catalogs a single audio file, forcing its media kind rather than classifying
// it. Use it when the caller already knows the kind, such as an audiobook whose tags do not
// identify it as one; a forced kind the rule would not give the file (its library, its
// tags or its folder) is pinned with a kind lock, so later scans keep it. An empty kind
// classifies by the rule.
// It also returns the store's outcome for the file, nil for a path that is not audio.
func (s *Scanner) ScanFileAs(ctx context.Context, lib *model.Library, path string, kind model.Kind) (*Result, *model.ScanItemResult, error) {
	return s.ScanFileWith(ctx, lib, path, FileOptions{Kind: kind})
}

// FileOptions steers a single-file scan. Kind is ScanFileAs's. Album names the book a
// file whose tags name none belongs to, as an import's folder rule found it in the
// folder the file was staged in: the file joins a book of that title in its folder the
// way a file whose ALBUM names it does, and a book file takes it as its title. Position
// is a book part's position as the staged file gave it (PartPosition), for the disc or
// place the name it was placed under no longer states.
//
// Pin and Job are a kind change's: Pin pins the kind of the item a forced read lands the
// file on in the write that lands it, whatever the library's rule says, as PinBy's (a person's
// where that names nobody), and Job names the
// change, under which the store records what the read's writes fold away and make.
type FileOptions struct {
	Kind     model.Kind
	Album    string
	Position *int
	Pin      bool
	PinBy    model.Attribution
	Job      model.PID
	// ReResolve resolves the file's entities from its tags again (Request.ReResolve).
	ReResolve bool
	// CoverPending says the file's folder cover has yet to arrive, as an import's does,
	// placed once the audio has landed. A read that finds no cover then says nothing
	// about the item's cover, where it would otherwise say the file has none, and the
	// import says what stands beside the file once its covers are placed
	// (SettleFolderCovers).
	CoverPending bool
	// PlaceholderCover says the picture in the file's tags stands in for a cover, as a
	// download's video thumbnail does (model.PutScannedTrackInput.PlaceholderCover).
	PlaceholderCover bool
	// Assign files the file by a host's assignment, which the put records for later reads
	// to follow, in place of one the catalog holds for its audio.
	Assign *Assignment
	// Withdraw reads the file by its own tags and the folder rule, as every later read will,
	// withdrawing the assignment of its audio in the same write.
	Withdraw bool
	// StagedName is the name an import took the file from, below the folder it was staged in
	// (model.File.StagedName).
	StagedName string
}

// Assignment is a host's place for a file in a book: the book BookPID names, or with none
// the book Title by Author keys from those alone (an empty Author leaves the file's own),
// at Position when it is set (model.PartPosition), with Total the parts the book has and
// Encoding saying the file is another encoding of the part at Position (see
// model.AssignedPlace).
type Assignment struct {
	BookPID       model.PID
	Title, Author string
	Total         int
	Position      *int
	Encoding      bool
}

// ScanFileWith is ScanFileAs with the options an import passes. A file whose folder is
// reached through a link below the library root is refused, since the whole-library walk
// would never meet it and the next scan would mark it missing.
func (s *Scanner) ScanFileWith(ctx context.Context, lib *model.Library, path string, opts FileOptions) (*Result, *model.ScanItemResult, error) {
	if lib == nil {
		return nil, nil, waxerr.New(waxerr.CodeInvalid, "scan.ScanFile", "scan request has no library")
	}
	res := &Result{}
	if !isAudio(path) {
		return res, nil, nil
	}
	if link, ok := fsx.LinkBelow(string(lib.Root), path); ok {
		return nil, nil, waxerr.New(waxerr.CodeInvalid, "scan.ScanFile", "the file is reached through a link below the library root, which a scan does not follow: "+link)
	}
	res.FilesSeen++
	res.AudioFiles++
	// A single-file scan has no preloaded index, so it always takes the full path.
	// Preserve user-locked fields by default, like a full scan.
	sc := &scanCtx{cache: artCacheAt(string(lib.Root)), preserveLocks: true, album: strings.TrimSpace(opts.Album), position: opts.Position,
		pin: opts.Pin, pinBy: opts.PinBy, job: opts.Job, reResolve: opts.ReResolve, coverPending: opts.CoverPending,
		placeholder: opts.PlaceholderCover, assign: opts.Assign, withdraw: opts.Withdraw, stagedName: opts.StagedName, ids: &identities{}}
	if err := s.scanAudioFile(ctx, lib, string(lib.Root), path, res, sc, opts.Kind); err != nil {
		res.Errored++
		return res, nil, err
	}
	s.rereadPromoted(ctx, sc, res)
	sc.ids.fill(res)
	return res, sc.last, nil
}

// scanAudioFile hashes, reads tags, and persists one audio file. forceKind overrides
// the tag-based track/book classification when non-empty. When the scan context
// carries a preloaded index and the file's size and mtime match its known entry, it
// takes the fast-path: no content/essence hashing, no tag parse, no upsert, just a
// cheap sidecar re-check, and the file is dropped from the index (marking it seen).
func (s *Scanner) scanAudioFile(ctx context.Context, lib *model.Library, root, path string, res *Result, sc *scanCtx, forceKind model.Kind) error {
	info, err := s.stat(path)
	if err != nil {
		// A file the walk listed but cannot stat for any reason but its absence is still
		// there, so it is not reconciled as gone.
		if sc.index != nil && !errors.Is(err, fs.ErrNotExist) {
			delete(sc.index, path)
		}
		return waxerr.Wrap(waxerr.CodeIO, "scan.file", err)
	}

	// Fast-path: an unchanged file (size+mtime match a preloaded entry) that is owed no
	// read skips all hashing, tag parsing, and the full upsert. Whether or not it matches,
	// a known file is removed from the index so it is never treated as a missing deletion.
	//
	// Trust model / blind spot: size+mtime (git's default heuristic) misses a
	// same-size, mtime-preserving change (rsync --times, cp -p, an in-place external
	// tag edit that keeps the byte length, or bit-rot), and exFAT/FAT round mtime to
	// 2 s, so two same-size edits inside one window can collide. That is the accepted
	// cost of a cheap rescan; the watcher's periodic full-content rescan (Force) and
	// an explicit `scan --force` are the backstops that re-hash everything.
	if sc.index != nil {
		if known, ok := sc.index[path]; ok {
			delete(sc.index, path)
			if !sc.force && !known.Reread && known.Size == info.Size() && known.MTimeNS == info.ModTime().UnixNano() && !kindOwed(lib, known) {
				// Size+mtime match. A sidecar change (a .lrc or .cue edited or gone, a
				// directory cover changed) still needs the full path, which
				// reconcileFastPathSidecars reports.
				if !s.reconcileFastPathSidecars(path, known, sc.cache) {
					counted := &res.Unchanged
					if s.settleUnknownCover(ctx, path, known, sc) {
						counted = &res.SidecarsUpdated
					}
					*counted++
					if f := sc.folderState(bookFolder(root, path), true); f != nil {
						f.unread = append(f.unread, unreadFile{path: path, known: known, counted: counted})
					}
					return nil
				}
			}
			res.Reread++
		}
	}

	contentHash, err := identity.ContentHash(path)
	if err != nil {
		return err
	}
	fm, err := s.reader.Read(ctx, path)
	if err != nil {
		return err
	}
	tags := fm.Tags
	if unsupportedFormat(fm.Diagnostics) {
		if err := s.probeProperties(ctx, path, &tags); err != nil {
			return err
		}
	}
	// essence_hash anchors file identity independently of tags. Files with no
	// hashable essence fall back to the content hash, so they are still cataloged
	// but re-key on any byte change.
	essenceHash := fm.EssenceHash
	if essenceHash == "" {
		essenceHash = contentHash
	}

	// An audiobook takes the book path: it groups by book identity (so a multi-file book
	// collapses its parts into one item) and carries contributors and chapters. Everything
	// else is a music track. The kind is a forced one, a lock's, the library's or the tags'
	// (EffectiveKind), and the folder rule (folder.go) then gives a file whose tags name no
	// book the one it belongs to. A file a folder settle reads again is written only when it
	// joins a book.
	standing, err := s.cat.FileStanding(ctx, lib.ID, []byte(path), essenceHash, contentHash)
	if err != nil {
		return err
	}
	var lock model.Kind
	if forceKind == "" && standing != nil && standing.KindLocked && sc.preserveLocks {
		lock = standing.Kind
	}
	kind := EffectiveKind(&tags, lib, forceKind, lock)
	asg, dropAssigned, err := s.assignedRead(ctx, lib, path, strings.TrimSpace(tags.Album), essenceHash, contentHash, sc, forceKind, lock)
	if err != nil {
		return err
	}
	if asg != nil {
		kind = model.KindBook
	}
	// A sibling .cue is read once, here: a file with no embedded chapters and a sheet
	// beside it is a rip the folder rule leaves alone, and the sheet is applied below.
	var cueRead struct {
		sheet      *meta.CueSheet
		obs        model.AuxObservation
		diags      []model.FileDiagnostic
		refusal    string
		unread, ok bool
	}
	if len(tags.Chapters) == 0 {
		c := &cueRead
		c.sheet, c.obs, c.diags, c.refusal, c.unread, c.ok = scanCueSidecar(path)
	}
	album := strings.TrimSpace(tags.Album)
	folder := bookFolder(root, path)
	loose, looseTrack := joins(kind, forceKind == "" && lock == "", album, lib, cueRead.ok)
	part := album == "" && PartShaped(&tags, path)
	// An import names the book a file it staged with no ALBUM belongs to, which the file's
	// new name no longer shows; the rule then reads it as the file's album.
	albumName, hinted := album, album == "" && sc.album != ""
	if hinted {
		albumName = sc.album
	}
	var adopt *model.FolderBook
	walked, by := false, joinedBy(0)
	if loose && !sc.unadopt && asg == nil {
		if adopt, walked, by, err = s.adoption(ctx, lib, root, folder, sc, looseTrack, part, albumName, standing); err != nil {
			return err
		}
	}
	if sc.adoptOnly && adopt == nil {
		return nil
	}
	// A kind forced against the rule, the folder rule included, is pinned, so a later scan
	// keeps it.
	lockKind := false
	if forceKind != "" {
		rule := EffectiveKind(&tags, lib, "", "")
		if ok, track := joins(rule, true, album, lib, cueRead.ok); ok && rule == model.KindTrack {
			b, _, _, err := s.adoption(ctx, lib, root, folder, sc, track, part, albumName, standing)
			if err != nil {
				return err
			}
			if b != nil {
				rule = model.KindBook
			}
		}
		lockKind = sc.pin || forceKind != rule
	}
	if adopt != nil {
		kind = model.KindBook
	}
	isBook := kind == model.KindBook
	folderTitled := false
	var stated *model.StatedBook
	if isBook {
		if asg != nil {
			stated = statedBook(tags)
		}
		// A numbered part with no album is a part of the book its folder names, so the
		// parts of an untagged book key one book.
		// WaxBin gave a managed file its name and folder, so where they would give a book's
		// primary file its title they state none: the book keeps the one the catalog holds.
		kept := lib.Mode == model.ModeManaged && album == "" && (part && folder != "" || fm.TitleFromName) &&
			standing != nil && standing.Book != nil && standing.Book.Title != "" && bytes.Equal(standing.Book.Primary, []byte(path))
		switch {
		case asg != nil:
			asg.state(&tags)
		case hinted:
			tags.Album, folderTitled = sc.album, true
		case kept:
			tags.Album, folderTitled = standing.Book.Title, true
		case part && folder != "":
			tags.Album, folderTitled = filepath.Base(folder), true
		}
		meta.PromoteBookFields(&tags)
		if asg != nil {
			// Tags that name another book, if any, say nothing of this one's identity.
			tags.ASIN, tags.ISBN, tags.Edition, tags.MBReleaseID = "", "", "", ""
		}
	}

	rel := pathx.RelUnder(root, path)

	file := model.File{
		Path:        []byte(path),
		DisplayPath: path,
		RelPath:     []byte(rel),
		Kind:        model.FileAudio,
		Size:        info.Size(),
		MTimeNS:     info.ModTime().UnixNano(),
		ContentHash: contentHash,
		EssenceHash: essenceHash,
		Container:   tags.Container,
		Codec:       tags.Codec,
		DurationMS:  tags.DurationMS,
		Bitrate:     tags.Bitrate,
		SampleRate:  tags.SampleRate,
		Channels:    tags.Channels,
		BitDepth:    tags.BitDepth,
		ScanState:   model.ScanIndexed,
		StagedName:  sc.stagedName,
		ReleaseDate: tags.Date,
	}
	// A file under another name than the catalog left it was renamed by hand, and goes by that. One
	// whose folder was has the name still.
	if file.StagedName == "" && standing != nil && filepath.Base(string(standing.Path)) == filepath.Base(path) {
		file.StagedName = standing.StagedName
	}

	cover, looked := resolveCover(path, fm.CoverArt, sc.cache)
	sidecar := sidecarFor(path, cover, sc.cache)
	noCover := cover == nil && looked && !sc.coverPending
	// A container the reader has no parser for had no tags read, so what the read found
	// is what stands beside the file and no more.
	tagsUnread := unsupportedFormat(fm.Diagnostics)
	lyrics, aux, sidecarDiags := scanSidecars(path, fm.Lyrics, sc.cache)

	// The reader's own observations (unsupported container, legacy-tag fallback,
	// corrupt audio) plus the sidecar scan's. The store replaces this scan's whole set
	// for the file, so one that comes back clean clears its own stale rows.
	diags := append(fm.Diagnostics, sidecarDiags...)

	// A track's empty display fields fall back to its sort tags, file name and (when the
	// library opts in) folders. derived names what the file's tags do not state, which for
	// a book is its title when no album tag names it, and a date the original one gives.
	var derived []string
	switch {
	case !isBook:
		var d *model.FileDiagnostic
		derived, d = trackNames(&tags, root, path, fm.TitleFromName, file.StagedName)
		if d != nil {
			diags = append(diags, *d)
		}
		if lib.FolderFallback && lib.Mode == model.ModeInPlace {
			derived = append(derived, folderNames(&tags, rel)...)
		}
	case asg != nil && !NamesBook(album, tags.Album):
		derived = []string{"title"}
	case album == "" && (fm.TitleFromName || adopt != nil || folderTitled):
		derived = []string{"title"}
	}
	if isBook && tags.YearUnstated {
		derived = append(derived, "year", "date") // as DisplayFallbacks says of a track
	}
	// A sibling .cue is examined when the file carries no embedded chapters. A book
	// applies its tracks as chapters; a non-book single file with a multi-track .cue is
	// an album rip whose tracks become virtual tracks.
	//
	// The observation has to be recorded either way. The fast path stat-compares only
	// the sidecars it holds an observation for, so a track with a .cue that yields no
	// chapters would read as new on every scan, route to the full path, and re-hash
	// the audio each time. It is the same trap the directory-cover stat fallback
	// already avoids.
	var cueSheet *meta.CueSheet
	// carve is the sheet's windows, one per track that can actually become a virtual
	// track. Its length decides below whether this file is a rip, since a virtual track
	// is nothing but its window. Counting the tracks that named no usable window instead
	// would carve a rip out of a sheet that has none to carve, and a sheet whose every
	// track was unusable would commit the file with no items at all.
	var carve []meta.CueWindow
	var cueDropped []string
	cueUnread, cueRefusal := false, ""
	if len(tags.Chapters) == 0 {
		if cueRead.ok {
			aux = append(aux, cueRead.obs)
			diags = append(diags, cueRead.diags...)
			cueSheet, cueUnread, cueRefusal = cueRead.sheet, cueRead.unread, cueRead.refusal
		}
		switch {
		case cueSheet == nil:
		case isBook:
			cueDropped = cueSheet.ChapterDrops()
		default:
			// Only a lossless file's length is declared rather than estimated, and one
			// that runs long would end the last track past its audio.
			var fileMS int64
			if model.LosslessCodec(tags.Codec) {
				fileMS = tags.DurationMS
			}
			var err error
			if carve, cueDropped, err = cueSheet.Carve(fileMS); err != nil {
				cueRefusal = errMsg(err)
			}
		}
	}

	// A rip is carved only from a sheet that reads clean: the parser skips a line it
	// cannot read, and a skipped TRACK line merges two songs under one title. Such a
	// sheet, like an unread one, says nothing reliable about the tracks, so a rip keeps
	// the windows it was last carved into; a whole-file fallback would delete every
	// virtual track with its plays and stars. A book takes the lines that did read.
	var cueWarnings []meta.CueWarning
	if cueSheet != nil {
		cueWarnings = cueSheet.Warnings
	}
	ripUnread := cueUnread || cueRefusal != "" || len(cueWarnings) > 0
	var cueChapters []model.Chapter
	// rip is the virtual tracks a rip is written as. Fewer than two carvable tracks is
	// not a rip: one window over the whole file is just the file, and it would be
	// strictly worse as a virtual track (its tags become unwritable and it exports no
	// fingerprint), so the file takes the plain whole-file path below.
	var rip []model.VirtualTrack
	disposition := ""
	switch {
	case isBook:
		if cueSheet != nil {
			cueChapters = cueSheet.Chapters()
		}
		switch {
		case len(cueWarnings) > 0 && len(cueChapters) > 0:
			disposition = "the readable lines were applied"
		case len(cueWarnings) > 0 || cueRefusal != "":
			disposition = "the sheet was not applied"
		}
	case ripUnread:
		cueDropped = nil
		kept, err := s.keptRip(ctx, path, tags)
		if err != nil {
			return err
		}
		disposition = "the sheet was not applied"
		if len(kept) >= 2 {
			rip, disposition = kept, "the existing tracks were kept"
			was, err := s.cat.FileByPath(ctx, []byte(path))
			if err != nil {
				return err
			}
			if was != nil {
				file.ReleaseDate = was.ReleaseDate // which the sheet can have given
			}
		}
	case len(carve) >= 2:
		rip = carvedTracks(essenceHash, tags, cueSheet, carve)
		file.ReleaseDate = rip[0].Track.Date // which the sheet can give
	}
	// Reported here rather than on the rip path, so it stays visible whichever path
	// the file then takes: a sheet left with fewer than two carvable tracks never
	// reaches virtualTracksInput at all.
	diags = append(diags, cueSheetDiag(cueSheet, cueDropped, cueRefusal, disposition)...)
	var out *model.ScanItemResult
	var bookKey string
	switch {
	case len(rip) > 0:
		// A single file with a multi-track .cue is a single-file album rip: each cue
		// TRACK is its own virtual track with an offset window, rather than the whole
		// file cataloged as one track.
		out, err = s.cat.PutScannedVirtualTracks(ctx, model.PutScannedVirtualTracksInput{
			LibraryID: lib.ID, File: file, Tracks: rip, CoverArt: cover, NoCover: noCover, TagsUnread: tagsUnread, AuxObservations: aux,
			SidecarCover: sidecar,
			Acquisition:  tags.Acquisition, Diagnostics: diags, PreserveLocks: sc.preserveLocks,
			DeferRollups: sc.rollups != nil, ReResolve: sc.reResolve, Job: sc.job, DropAssigned: dropAssigned, Withdraw: sc.withdraw,
		})
	case isBook:
		bin := bookInput(lib.ID, file, tags, essenceHash, cover, partPlace(&tags, root, path, lib.Mode == model.ModeManaged, sc.position))
		if adopt != nil {
			bin.OwnKey = bin.Item.IdentityKey
			bin.Item.IdentityKey, bin.Adopted = adopt.Key, true
		}
		if asg != nil {
			if asg.book != nil {
				bin.Item.IdentityKey = asg.book.Key
			}
			bin.Assigned, bin.Stated = &model.AssignedPlace{Position: asg.position, Total: asg.total, Encoding: asg.encoding}, stated
			if !slices.Equal(stated.Authors, bin.Book.Authors) {
				bin.Book.AuthorMBIDs = nil // of the authors its tags name
			}
		}
		bin.Withdraw = sc.withdraw
		bookKey = bin.Item.IdentityKey
		// With no embedded chapters, a sibling .cue fills them (marked source='cue' so
		// embedded chapters still win), its observation recorded above whether or not it
		// yielded any. With neither, a file of joined streams has a chapter for each.
		switch {
		case len(cueChapters) > 0:
			bin.Chapters, bin.ChapterSource = cueChapters, "cue"
		case len(tags.Chapters) == 0 && len(fm.Joined) > 0:
			bin.Chapters, bin.ChapterSource = fm.Joined, "joined"
		}
		bin.AuxObservations, bin.NoCover, bin.TagsUnread, bin.PlaceholderCover = aux, noCover, tagsUnread, sc.placeholder
		bin.SidecarCover = sidecar
		bin.PreferredItemPID = adoptedPID(sc, fm)
		bin.Diagnostics = diags
		bin.PreserveLocks = sc.preserveLocks
		bin.Derived = derived
		bin.LockKind, bin.LockKindBy, bin.KindForced = lockKind, sc.pinBy, forceKind != ""
		bin.DeferRollups, bin.ReResolve, bin.Job = sc.rollups != nil, sc.reResolve, sc.job
		out, err = s.cat.PutScannedBook(ctx, bin)
	default:
		in := trackInput(lib.ID, file, tags, essenceHash)
		in.Lyrics, in.CoverArt, in.NoCover, in.TagsUnread, in.AuxObservations = lyrics, cover, noCover, tagsUnread, aux
		in.PlaceholderCover, in.SidecarCover = sc.placeholder, sidecar
		in.PreferredItemPID, in.Diagnostics, in.PreserveLocks = adoptedPID(sc, fm), diags, sc.preserveLocks
		in.Derived, in.LockKind, in.LockKindBy, in.KindForced = derived, lockKind, sc.pinBy, forceKind != ""
		in.DeferRollups, in.ReResolve, in.Job, in.DropAssigned = sc.rollups != nil, sc.reResolve, sc.job, dropAssigned
		in.Withdraw = sc.withdraw
		out, err = s.cat.PutScannedTrack(ctx, in)
	}
	if err != nil {
		return err
	}
	sc.rollups.put(ctx)
	sc.ids.note(out)
	if sc.adopt && len(rip) == 0 {
		if err := s.settleAdoption(ctx, sc, out, adoptedPID(sc, fm)); err != nil {
			return err
		}
	}
	sc.promoted = append(sc.promoted, out.Promoted...)
	sc.last = out
	counted := countOutcome(res, out)

	// What the folder rule needs of the folder later: a book a stated album named, and a
	// file whose tags named no book of its own, unless a book read here took it in by name.
	// A part the folder's only book took as the walk passed is checked again at the settle.
	only := walked && by == byOnly
	if f := sc.folderState(folder, (!walked || only) && (loose || (isBook && album != "") || asg != nil)); f != nil {
		switch {
		case asg != nil:
			// An assigned file is a book its folder holds, never one the rule moves.
			f.addBook(folderBook{
				FolderBook: model.FolderBook{ItemPID: out.ItemPID, Key: bookKey, Title: tags.Album},
				strong:     lib.MediaType() == model.MediaAudiobook || tags.BookSignal == model.BookTagSignal,
			})
		case isBook && album != "" && !walked:
			f.addBook(folderBook{
				FolderBook: model.FolderBook{ItemPID: out.ItemPID, Key: bookKey, Title: cleanBookTitle(album)},
				strong:     lib.MediaType() == model.MediaAudiobook || tags.BookSignal == model.BookTagSignal,
			})
		case loose && (!walked || only):
			f.loose = append(f.loose, looseFile{path: path, album: album, track: looseTrack, part: part, only: only,
				item: out.ItemPID, counted: counted})
		}
	}
	if out.Relinked {
		res.Relinked++
		// The walk only ever looked up sc.index by the path it is currently visiting,
		// which is the file's new path, so the file's old-path entry is still sitting
		// in the index. Left there, end-of-walk reconciliation would read it as a
		// vanished file and mark the very item this scan just relinked as missing. The
		// store reports the path it moved from, which is that entry's key.
		if out.RelinkedFrom != "" {
			delete(sc.index, out.RelinkedFrom)
			delete(sc.passed, out.RelinkedFrom)
		}
	}
	return nil
}

// trackNames fills what a track's tags do not state (meta.DisplayFallbacks) and returns the
// fields they left to it. The name an import gave a file says what it was laid out by, not what
// was delivered, so the title and numbers come off the one it was staged under.
func trackNames(tags *model.Tags, root, path string, titleFromName bool, stagedName string) ([]string, *model.FileDiagnostic) {
	if stagedName == "" {
		return meta.DisplayFallbacks(tags, root, path, titleFromName)
	}
	if titleFromName {
		tags.Title = meta.TitleFromPath(stagedName)
	}
	return meta.DisplayFallbacks(tags, "", stagedName, titleFromName)
}

// countOutcome adds a put's outcome to the result under its verdict's counter and returns
// the counter it took. The outcomes partition the files (see Result).
func countOutcome(res *Result, out *model.ScanItemResult) *int {
	switch VerdictOf(out) {
	case VerdictCreated:
		res.ItemsCreated++
		return &res.ItemsCreated
	case VerdictCopy:
		res.Copies++
		return &res.Copies
	case VerdictJoined, VerdictRevived, VerdictUpdated:
		res.ItemsUpdated++
		return &res.ItemsUpdated
	case VerdictSidecars:
		// A sidecar-only change (an edited .lrc, a new cover) reaches the full path but
		// changes no audio bytes. Without its own counter the scan would report
		// changed=false, and watch mode's downstream schedulers would be skipped.
		res.SidecarsUpdated++
		return &res.SidecarsUpdated
	}
	res.Unchanged++
	return &res.Unchanged
}

// countAudio counts the audio files under root the walk would visit, by its own skip
// rules, for a first scan's progress denominator.
func countAudio(ctx context.Context, root string) int {
	n := 0
	_ = fsx.WalkRoot(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if PassedOver(d.Name(), true) {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && isAudio(path) && !PassedOver(d.Name(), false) {
			n++
		}
		return nil
	})
	return n
}

// yearSuffix is the " (YYYY)" an album folder commonly ends with.
var yearSuffix = regexp.MustCompile(`\s+\(\d{4}\)$`)

// folderNames fills a track's artist and album from the folders above it, for a library
// with the folder fallback on, when its tags name none of artist, album artist or album:
// the grandparent folder is the artist and the parent the album, less a trailing year. A
// disc subfolder names the disc rather than the album, so the album and artist come from
// the two folders above it. rel is the path under the library root, and a file without
// both folders above it names nothing, since one folder cannot say which of the two it
// is. It returns the fields it filled.
func folderNames(tags *model.Tags, rel string) []string {
	if tags.Artist != "" || tags.AlbumArtist != "" || tags.Album != "" {
		return nil
	}
	dirs := strings.Split(filepath.ToSlash(filepath.Dir(rel)), "/")
	if _, ok := identity.DiscFolder(dirs[len(dirs)-1]); ok {
		dirs = dirs[:len(dirs)-1]
	}
	if len(dirs) < 2 {
		return nil
	}
	tags.Artist = dirs[len(dirs)-2]
	tags.Album = yearSuffix.ReplaceAllString(dirs[len(dirs)-1], "")
	return []string{"artist", "album"}
}

// Adoption is a rebuild's run state: the items it made under a fresh pid, because the
// first of their files it read carried no stamp (or one another item held), so that a
// stamped file the walk reaches later can hand such an item the pid it carries. Only an
// item this run made is ever given one, since its fresh pid is known to nothing outside
// the catalog yet. The zero value is ready.
type Adoption struct {
	fresh map[model.PID]bool
}

// settleAdoption records an item a put made under a fresh pid, or gives one the stamp of
// the file that just joined it, so a rebuilt item keeps its stamped identity whichever of
// its files the walk read first. A stamp another item holds changes nothing. The folder
// rule's walk state learns the new pid too, so a book stays one book to it.
func (s *Scanner) settleAdoption(ctx context.Context, sc *scanCtx, out *model.ScanItemResult, stamp model.PID) error {
	a := sc.adoption
	switch {
	case out.ItemCreated && out.ItemPID != stamp:
		if a.fresh == nil {
			a.fresh = map[model.PID]bool{}
		}
		a.fresh[out.ItemPID] = true
	case !out.ItemCreated && stamp != "" && a.fresh[out.ItemPID]:
		adopted, err := s.cat.AdoptItemPID(ctx, out.ItemPID, stamp)
		if err != nil || !adopted {
			return err
		}
		delete(a.fresh, out.ItemPID)
		sc.repid(out.ItemPID, stamp)
		out.ItemPID = stamp
	}
	return nil
}

// repid renames an item in the folder states the walk holds.
func (sc *scanCtx) repid(from, to model.PID) {
	sc.ids.repid(from, to)
	for _, f := range sc.folders {
		for i := range f.books {
			if f.books[i].ItemPID == from {
				f.books[i].ItemPID = to
			}
		}
		for i := range f.catalog {
			if f.catalog[i].ItemPID == from {
				f.catalog[i].ItemPID = to
			}
		}
		for i := range f.loose {
			if f.loose[i].item == from {
				f.loose[i].item = to
			}
		}
	}
}

// adoptedPID returns the file's WAXBIN_ITEM_PID hint when the scan is in adopt mode
// (rebuild), else empty. The store decides whether to actually adopt it.
func adoptedPID(sc *scanCtx, fm *meta.FileMeta) model.PID {
	if !sc.adopt {
		return ""
	}
	return model.PID(fm.ItemPIDHint)
}

// trackInput composes one music file into a track persistence input, the fields the
// file's tags decide; the caller adds what the scan itself knows.
func trackInput(libraryID int64, file model.File, tags model.Tags, essenceHash string) model.PutScannedTrackInput {
	return model.PutScannedTrackInput{
		LibraryID: libraryID,
		File:      file,
		Item: model.PlayableItem{
			Kind:        model.KindTrack,
			State:       model.StatePresent,
			Title:       tags.Title,
			TitleSort:   tags.TitleSort,
			IdentityKey: identity.TrackKey(tags.MBID, essenceHash),
		},
		Track:       TrackFromTags(tags),
		CustomTags:  tags.Custom,
		Acquisition: tags.Acquisition,
	}
}

// bookInput composes one audiobook file into a book persistence input. The book
// title and author are the album/album-artist (the file title/artist hold a
// chapter or part name in multi-file books); the book key groups the parts of one
// work, falling back to the essence hash for an untitled book so a rescan still
// dedups to one item. A file with no embedded chapters contributes a single
// whole-file chapter so a multi-file book still navigates by part.
func bookInput(libraryID int64, file model.File, tags model.Tags, essenceHash string, cover *model.ArtImage, at place) model.PutScannedBookInput {
	title := BookTitle(tags)
	// The store writes the displays as given, so the split names and the display they
	// make are settled here (identity.CreditDisplay), as an edit settles its own.
	authors, author := BookAuthor(tags)
	key := BookIdentityKey(tags)
	if key == "" {
		key = identity.TrackKey("", essenceHash)
	}

	chapters := tags.Chapters
	chapterSource := "embedded"
	if len(chapters) == 0 {
		// No embedded chapters: one whole-file chapter (open-ended) titled by the
		// file, so a multi-file book navigates part-by-part and a single-file book
		// still has one entry. Marked 'synthetic' so an external .cue outranks it.
		chapters = []model.Chapter{{Position: 0, Title: tags.Title}}
		chapterSource = "synthetic"
	}

	authorSort := firstNonEmpty(tags.AlbumArtistSort, tags.ArtistSort)
	authorIDs := tags.MBAlbumArtistIDs
	if strings.TrimSpace(tags.AlbumArtist) == "" {
		authorIDs = tags.MBArtistIDs // the tag the authors came from (BookAuthor)
	}
	return model.PutScannedBookInput{
		LibraryID:   libraryID,
		File:        file,
		MBArtistIDs: tags.MBArtistIDs, MBAlbumArtistIDs: tags.MBAlbumArtistIDs,
		Item: model.PlayableItem{
			Kind:        model.KindBook,
			State:       model.StatePresent,
			Title:       title,
			TitleSort:   bookTitleSort(tags),
			IdentityKey: key,
		},
		Book: model.Book{
			Subtitle:    tags.Subtitle,
			Author:      author,
			AuthorSort:  authorSort,
			Authors:     authors,
			AuthorMBIDs: authorIDs,
			Narrators:   tags.Narrators,
			Narrator:    identity.JoinCredits(tags.Narrators),
			Series:      tags.Series,
			SeriesSeq:   tags.SeriesSeq,
			Year:        tags.Year,
			Date:        tags.Date,
			Publisher:   tags.Publisher,
			ASIN:        tags.ASIN,
			ISBN:        tags.ISBN,
			Edition:     tags.Edition,
			// Stored unvalidated like track.mbid: a scan mirrors what the file says.
			// It is also what gates the book arm of enrichment.
			MBID:        strings.TrimSpace(tags.MBReleaseID),
			Abridged:    tags.Abridged,
			Description: tags.Description,
			Genres:      tags.Genres,
			Genre:       tags.Genre,
			TrackTotal:  tags.TrackTotal,
		},
		Position:      at.position,
		DiscUnstated:  at.discUnstated,
		PlaceUnstated: at.placeUnstated,
		Chapters:      chapters,
		ChapterSource: chapterSource,
		CoverArt:      cover,
		CustomTags:    tags.Custom,
		Acquisition:   tags.Acquisition,
	}
}

// place is where a book part sits in its book, and which of it the file leaves unstated.
type place struct {
	position                    int
	discUnstated, placeUnstated bool
}

// partPlace is a book part's place as the file states it, an import's (given) filling
// what it does not; the catalog keeps what is still unstated for a part it already holds.
func partPlace(tags *model.Tags, root, path string, managed bool, given *int) place {
	disc, discStated := partDisc(tags, root, path, managed)
	at, placeStated := partPosition(tags, path, managed)
	if given != nil {
		givenDisc, givenPlace := model.SplitPartPosition(*given)
		if !discStated {
			disc, discStated = givenDisc, true
		}
		if !placeStated {
			at, placeStated = givenPlace, true
		}
	}
	return place{position: model.PartPosition(disc, at), discUnstated: !discStated, placeUnstated: !placeStated}
}

// carvedTracks composes a rip's windows and its .cue sheet into virtual tracks.
// Album-level fields prefer the cue header and fall back to the file's own tags, which also
// give the day in the year a header states, and each track's performer falls back to the
// album artist. Identity is offset-anchored via VirtualTrackKey, so a rescan re-keys the same
// tracks and a per-track title retag does not fork identity.
func carvedTracks(essenceHash string, tags model.Tags, sheet *meta.CueSheet, windows []meta.CueWindow) []model.VirtualTrack {
	album := firstNonEmpty(sheet.Title, tags.Album, tags.Title)
	albumArtist := firstNonEmpty(sheet.Performer, tags.AlbumArtist, tags.Artist)
	genre := firstNonEmpty(sheet.Genre, tags.Genre)
	date := model.LeadingDate([]string{sheet.Date, tags.Date})

	tracks := make([]model.VirtualTrack, 0, len(windows))
	for _, w := range windows {
		ct := w.Track
		title := ct.Title
		if title == "" {
			title = fmt.Sprintf("Track %02d", ct.Number)
		}
		vt := model.VirtualTrack{
			Item: model.PlayableItem{Title: title, IdentityKey: identity.VirtualTrackKey(essenceHash, ct.Number, w.StartFrames)},
			Track: model.Track{
				Artist: firstNonEmpty(ct.Performer, albumArtist), Album: album, AlbumArtist: albumArtist,
				TrackNo: ct.Number, TrackTotal: sheet.TrackTotal, Year: model.DateYear(date), Date: date, Genre: genre,
				Compilation: tags.Compilation,
			},
			StartFrames: w.StartFrames,
			EndFrames:   w.EndFrames,
		}
		// The file's album spellings spell the carved album and album artist where those
		// are the file's own. Its TITLESORT spells the whole rip, so no track takes it, and
		// a sheet has no spelling of its own.
		if vt.Track.Album == tags.Album {
			vt.Track.AlbumSort = tags.AlbumSort
		}
		if vt.Track.AlbumArtist == tags.AlbumArtist {
			vt.Track.AlbumArtistSort = tags.AlbumArtistSort
		}
		fillRipTrack(&vt, tags)
		tracks = append(tracks, vt)
	}
	return tracks
}

// fillRipTrack completes a virtual track from its own fields and the file's tags.
func fillRipTrack(vt *model.VirtualTrack, tags model.Tags) {
	vt.Item.Kind, vt.Item.State = model.KindTrack, model.StatePresent
	vt.Track.Genres = identity.SplitGenres(vt.Track.Genre)
	// From the file's own tags: a .cue has no vocabulary for these, and without them a
	// carved rip's album has none where a plain rip's does.
	//
	// BPM is left out on purpose. A cue sheet states no tempo, and the file's own value
	// describes the whole rip rather than the track being carved, so copying it down
	// would stamp one number onto every track. A per-track bpm is an edit away for
	// anyone who wants one. So is a track's advisory, which one explicit song gives the file.
	vt.Track.Barcode, vt.Track.Label, vt.Track.CatalogNumber = tags.Barcode, tags.Label, tags.CatalogNumber
	vt.Track.Media, vt.Track.Country, vt.Track.OriginalDate = tags.Media, tags.Country, tags.OriginalDate
	// One rip is one disc, so every track it carves sits on the file's disc.
	vt.Track.DiscNo, vt.Track.DiscTotal = tags.DiscNo, tags.DiscTotal
}

// keptRip returns the virtual tracks a file was last carved into, each with its own
// stored identity key, fields, spellings and window, so re-putting them reconciles as a
// no-op.
// Rebuilding identity from the stored track number would fork a track the user
// renumbered, and one track's album fields would spread its edits to the rest.
func (s *Scanner) keptRip(ctx context.Context, path string, tags model.Tags) ([]model.VirtualTrack, error) {
	vts, err := s.cat.VirtualTracksForPath(ctx, []byte(path))
	if err != nil || len(vts) < 2 {
		return nil, err
	}
	for i := range vts {
		fillRipTrack(&vts[i], tags)
	}
	return vts, nil
}

// BookIdentityKey derives an audiobook's content identity key from its scanned tags: the
// same key PutScannedBook resolves the item by, from the title (ALBUM), author
// (ALBUMARTIST), and any identifiers. It is exported so the on-disk write-back re-anchor
// can recompute a book's identity from its file after a title or author edit lands there,
// keeping the catalog's stored key in step with what a rescan will derive. tags must have
// had meta.PromoteBookFields applied, which is what fills the identifiers and the edition.
// It returns "" for a book with no title, author, or identifier, in which case the scanner
// falls back to the essence hash, an identity a metadata edit does not disturb.
func BookIdentityKey(tags model.Tags) string {
	author := firstNonEmpty(tags.AlbumArtist, tags.Artist)
	return identity.BookKey(tags.ASIN, tags.ISBN, author, BookTitle(tags), tags.Edition)
}

// BookTitle is the title a book takes from a file's tags: the album, else the title, less
// a trailing abridged or unabridged marker.
func BookTitle(tags model.Tags) string {
	return cleanBookTitle(firstNonEmpty(tags.Album, tags.Title))
}

// BookAuthor is the people a book's file names as its authors, in one text or a value each,
// and the display they make.
func BookAuthor(tags model.Tags) (names []string, display string) {
	return identity.CreditDisplay(firstNonEmpty(strings.Join(statedCredit(tags.AlbumArtists), "; "), tags.AlbumArtist,
		strings.Join(statedCredit(tags.Artists), "; "), tags.Artist))
}

// statedBook is what a book file's own tags state of the fields an assignment holds: the
// title its ALBUM names, the author and the identifiers.
func statedBook(tags model.Tags) *model.StatedBook {
	meta.PromoteBookFields(&tags)
	authors, author := BookAuthor(tags)
	title := strings.TrimSpace(tags.Album)
	if title != "" {
		title = cleanBookTitle(title)
	}
	return &model.StatedBook{
		Title: title, TitleSort: tags.AlbumSort,
		Author: author, Authors: authors, AuthorSort: firstNonEmpty(tags.AlbumArtistSort, tags.ArtistSort),
		ASIN: tags.ASIN, ISBN: tags.ISBN, Edition: tags.Edition, MBID: strings.TrimSpace(tags.MBReleaseID),
	}
}

// bookTitleSort is the spelling beside the tag a book's title comes from: its ALBUMSORT,
// or the TITLESORT of a book titled by its TITLE for want of an album. An ALBUMSORT stated
// without an album still wins, since that is where a book's spelling is written back.
func bookTitleSort(tags model.Tags) string {
	if firstNonEmpty(tags.Album, tags.AlbumSort) != "" {
		return tags.AlbumSort
	}
	return tags.TitleSort
}

// cleanBookTitle is a book title less a trailing bracketed abridged or unabridged marker,
// which meta reads as the edition.
func cleanBookTitle(s string) string {
	cut, _ := meta.CutAbridged(s)
	return cut
}

// firstNonEmpty returns the first argument that is non-empty after trimming, with
// surrounding whitespace removed, so it does not leak into stored display columns.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

// TrackFromTags builds the track subtype from the parsed tags. The sort spellings are
// the file's ARTISTSORT and COMPOSERSORT as written, empty when it has none; the store
// folds the keys a sorted list compares from them, or from the names they stand for.
func TrackFromTags(tags model.Tags) model.Track {
	return model.Track{
		Artist:           TrackArtist(tags),
		Artists:          statedCredit(tags.Artists),
		ArtistSort:       tags.ArtistSort,
		Album:            tags.Album,
		AlbumSort:        tags.AlbumSort,
		AlbumArtist:      shownCredit(tags.AlbumArtists, tags.AlbumArtist),
		AlbumArtists:     statedCredit(tags.AlbumArtists),
		AlbumArtistSort:  tags.AlbumArtistSort,
		Composer:         tags.Composer,
		ComposerSort:     tags.ComposerSort,
		Credits:          tags.Credits,
		CreditText:       tags.CreditText,
		Comment:          tags.Comment,
		TrackNo:          tags.TrackNo,
		TrackTotal:       tags.TrackTotal,
		DiscNo:           tags.DiscNo,
		DiscTotal:        tags.DiscTotal,
		Year:             tags.Year,
		Date:             tags.Date,
		Genre:            tags.Genre,
		Genres:           tags.Genres,
		Compilation:      tags.Compilation,
		ISRC:             tags.ISRC,
		BPM:              tags.BPM,
		Advisory:         tags.Advisory,
		MBID:             tags.MBID,
		MBReleaseID:      tags.MBReleaseID,
		MBReleaseGroupID: tags.MBReleaseGroupID,
		MBArtistIDs:      tags.MBArtistIDs,
		MBAlbumArtistIDs: tags.MBAlbumArtistIDs,
		Barcode:          tags.Barcode,
		Label:            tags.Label,
		CatalogNumber:    tags.CatalogNumber,
		Media:            tags.Media,
		Country:          tags.Country,
		OriginalDate:     tags.OriginalDate,
	}
}

// TrackArtist is the artist a track shows from a file's tags. Tags.Artist is the first value
// alone, so a repeated ARTIST is joined whole, as the catalog joins a credit set by name.
func TrackArtist(tags model.Tags) string { return shownCredit(tags.Artists, tags.Artist) }

// AlbumAnchor is the artist the store will file the album of a file with tags under
// (identity.AlbumAnchor).
func AlbumAnchor(tags model.Tags) string {
	return identity.AlbumAnchor(tags.AlbumArtist, statedCredit(tags.AlbumArtists), tags.Compilation,
		identity.PerformerNames(tags.Artist, statedCredit(tags.Artists), tags.MBArtistIDs))
}

// AlbumFiledUnder is the album artist a track's folder is named by, as organize names it: who
// its album is filed under, and nobody for a compilation naming no album artist, whose folder
// is the layout profile's to name.
func AlbumFiledUnder(tags model.Tags) string {
	if tags.Compilation && identity.StatedAlbumArtist(tags.AlbumArtist, statedCredit(tags.AlbumArtists)) == "" {
		return ""
	}
	return AlbumAnchor(tags)
}

func shownCredit(values []string, first string) string {
	if names := statedCredit(values); names != nil {
		return identity.JoinCredits(names)
	}
	return first
}

// statedCredit returns the credit list the file stated, or nil to let the store
// split the combined value. ID3v2.4 and Vorbis both carry true multi-valued tags, so
// a repeated frame is a statement and a split is a guess; the store treats them
// differently.
func statedCredit(values []string) []string {
	if len(values) > 1 {
		return slices.Clone(values)
	}
	return nil
}

// scanSidecars resolves an audio file's structured lyrics and records the on-disk
// observations of its sidecars (the sibling .lrc and the directory cover), so a
// later scan can stat-compare them and re-parse only a changed one.
//
// A sibling .lrc sidecar (read directly and parsed) is authoritative when present
// and carries timed lines; it supersedes the file's embedded lyrics but keeps the
// embedded unsynchronized block when the sidecar has only synced lines. With no
// usable sidecar, the embedded lyrics stand.
//
// It also returns any diagnostics the sidecars warrant (a partly-timed .lrc).
func scanSidecars(audioPath string, embedded *model.Lyrics, cache *artCache) (*model.Lyrics, []model.AuxObservation, []model.FileDiagnostic) {
	lyrics := embedded
	var aux []model.AuxObservation
	var diags []model.FileDiagnostic

	// Stat before reading. The stat bounds the read (maxSidecarBytes) and supplies the
	// observation, so an oversized or vanished .lrc is never pulled into memory.
	lrcPath := sidecarPath(audioPath, ".lrc")
	if info, serr := os.Stat(lrcPath); serr == nil {
		switch {
		case info.Size() > maxSidecarBytes:
			// Skipped, but not in silence: record the skip so it is visible, and a
			// stat-only observation so the fast path does not route here every scan. The
			// embedded lyrics stand, which is the truthful result, since the sidecar that
			// would have superseded them was never read.
			diags = append(diags, model.FileDiagnostic{
				Code: model.DiagSidecarSkipped, Severity: model.SeverityWarn,
				Detail: sidecarSkippedDetail(model.AuxLyrics, info.Size()),
			})
			aux = append(aux, statOnlyObs(model.AuxLyrics, lrcPath, info))
		default:
			if data, err := os.ReadFile(lrcPath); err == nil {
				synced, dropped := meta.ParseLRC(string(data))
				if len(synced) > 0 {
					ly := &model.Lyrics{Source: model.SourceSidecar, Synced: synced}
					if embedded != nil {
						ly.Unsynced = embedded.Unsynced
					}
					lyrics = ly
				}
				if meta.LRCPartial(synced, dropped) {
					diags = append(diags, model.FileDiagnostic{
						Code: model.DiagLyricsPartial, Severity: model.SeverityWarn,
						Detail: meta.LRCPartialDetail(synced, dropped),
					})
				}
				aux = append(aux, model.AuxObservation{
					Kind: model.AuxLyrics, Path: []byte(lrcPath),
					Size: info.Size(), MTimeNS: info.ModTime().UnixNano(), Hash: art.Hash(data),
				})
			}
		}
	}
	// Record the directory cover observation so the fast-path can stat-compare it next
	// time. Prefer the resolved (decodable) cover's hashed observation; otherwise fall
	// back to a stat-only observation of a present-but-undecodable cover file. Without
	// that fallback the fast-path (which detects covers by existence, not decodability)
	// would treat the undecodable file as newly-appeared on every scan and force a full
	// reprocess forever.
	if obs := coverObservation(audioPath, cache); obs != nil {
		aux = append(aux, *obs)
	}
	return lyrics, aux, diags
}

// coverObservation is the observation of the directory cover resolveCover takes for a
// file: the first decodable one across coverDirs, else the first cover file present.
func coverObservation(audioPath string, cache *artCache) *model.AuxObservation {
	dirs := cache.coverDirs(audioPath)
	for _, d := range dirs {
		if obs := cache.dirCoverObs(d); obs != nil {
			return obs
		}
	}
	for _, d := range dirs {
		if obs := cache.dirCoverStat(d); obs != nil {
			return obs
		}
	}
	return nil
}

// coverDirs lists the folders a file's directory cover is looked for in: its own, then
// the album folder above when it sits in a disc subfolder of the library, since an album
// laid out in disc folders keeps its cover beside them. The library root is never taken
// for one, so the search stays inside the library.
func (c *artCache) coverDirs(path string) []string {
	if c == nil {
		return nil
	}
	dir := filepath.Dir(path)
	if _, ok := identity.FolderDisc(c.root, path); ok {
		return []string{dir, filepath.Dir(dir)}
	}
	return []string{dir}
}

// maxSidecarBytes bounds a sidecar read. A .lrc/.cue is a few KiB of text, so a file
// orders of magnitude larger is corrupt or hostile and should not be pulled whole
// into memory during a scan. It guards memory, and is not a limit on content.
//
// The bound belongs on the read rather than the parse. WaxBin pulls the whole sidecar
// in with os.ReadFile before any parser sees it, so a parser-side line cap never
// protected anything.
const maxSidecarBytes = 8 << 20

// statOnlyObs builds a sidecar observation from a stat alone, with no content hash,
// for a file that is on disk but was not read.
//
// Recording one is what keeps a skip from repeating. The fast path stat-compares
// against the stored observation, so without it an oversized sidecar reads as newly
// appeared on every scan, routes to the full path, and re-hashes the audio each time.
// With it, the size and mtime match and the scan short-circuits, while a user who
// shrinks the file changes its size and has it picked up normally. It mirrors the
// stat-only fallback the directory cover uses for an image it cannot decode, for the
// same reason.
func statOnlyObs(kind, path string, info os.FileInfo) model.AuxObservation {
	return model.AuxObservation{
		Kind: kind, Path: []byte(path),
		Size: info.Size(), MTimeNS: info.ModTime().UnixNano(),
	}
}

// sidecarSkippedDetail explains a skipped sidecar in terms the user can act on: its
// size against the bound that rejected it.
func sidecarSkippedDetail(kind string, size int64) string {
	return fmt.Sprintf("%s sidecar is %d bytes, past the %d-byte read limit; not applied",
		kind, size, int64(maxSidecarBytes))
}

// maxCueDropsShown bounds each list in a cue diagnostic, so a wholly malformed sheet
// yields a readable line rather than a hundred clauses.
const maxCueDropsShown = 3

// cueSheetDiag summarizes everything wrong with a sheet as one diagnostic: why it could
// not be applied at all, the lines that could not be read, the tracks dropped, and
// what became of the sheet, which survives the detail cap whole.
//
// One row per finding would be wrong twice over: file_diagnostic is keyed by
// (file_id, origin, code, tag_key), so rows sharing this code collide and all but one
// silently vanish; and an unbounded list is what meta.LRCPartialDetail already declines to
// build for the same reason. Each list reports its count plus the first few.
func cueSheetDiag(sheet *meta.CueSheet, dropped []string, refusal, disposition string) []model.FileDiagnostic {
	var parts []string
	if refusal != "" {
		parts = append(parts, refusal)
	}
	if sheet != nil && len(sheet.Warnings) > 0 {
		lines := make([]string, len(sheet.Warnings))
		for i, w := range sheet.Warnings {
			lines[i] = w.String()
		}
		count := strconv.Itoa(len(lines))
		if sheet.WarningsTruncated {
			count = "at least " + count
		}
		parts = append(parts, fmt.Sprintf("%s line(s) of the cue sheet could not be read: %s",
			count, cueShown(lines, sheet.WarningsTruncated)))
	}
	if len(dropped) > 0 {
		parts = append(parts, fmt.Sprintf("%d cue TRACK(s) dropped from the sheet: %s", len(dropped), cueShown(dropped, false)))
	}
	if len(parts) == 0 {
		return nil
	}
	tail := ""
	if disposition != "" {
		tail = "; " + disposition
	}
	detail := model.CapDetailWithTail(strings.Join(parts, "; "), tail)
	return []model.FileDiagnostic{{Code: model.DiagCueTrackDropped, Severity: model.SeverityWarn, Detail: detail}}
}

// cueShown joins the first maxCueDropsShown entries and counts the rest, as a floor
// when the list itself was cut short.
func cueShown(list []string, cut bool) string {
	if len(list) <= maxCueDropsShown {
		return strings.Join(list, "; ")
	}
	more := strconv.Itoa(len(list) - maxCueDropsShown)
	if cut {
		more = "at least " + more
	}
	return fmt.Sprintf("%s (and %s more)", strings.Join(list[:maxCueDropsShown], "; "), more)
}

// sidecarPath is the same-basename sidecar of an audio file with the given extension.
func sidecarPath(audioPath, ext string) string {
	return strings.TrimSuffix(audioPath, filepath.Ext(audioPath)) + ext
}

// scanCueSidecar reads a sibling .cue for an audio file, parsing it into a cue sheet
// and returning its on-disk observation. The bool reports whether the .cue was
// READABLE, meaning the observation is valid; it does not report whether the .cue
// yielded any tracks. A readable .cue that parses to zero tracks still returns true
// with a nil sheet so the caller can record its observation. Recording it either way
// is what keeps the fast-path, which only stat-compares recorded sidecars, from
// treating a trackless .cue as new on every scan and forcing a full reprocess.
// WaxBin keeps the .cue on disk as an uncatalogued sidecar (it is already in
// organize's set); only the parsed tracks/chapters land in the catalog.
// An oversized .cue yields no sheet but still reports readable, with a stat-only
// observation and a skip diagnostic: the caller records the observation (so the
// fast path stops re-routing here) and applies nothing, while the diagnostic keeps
// the skip from being invisible. It and a sheet that cannot be applied at all (the
// refusal says why) both report unread, which is different from a sheet that parsed
// to no tracks: an unread sheet says nothing about the tracks, so a rip keeps the
// ones it has. A sheet with unread lines is returned as read, carrying its warnings.
func scanCueSidecar(audioPath string) (sheet *meta.CueSheet, obs model.AuxObservation, diags []model.FileDiagnostic, refusal string, unread, ok bool) {
	cuePath := sidecarPath(audioPath, ".cue")
	// Stat before reading, so the same memory guard the .lrc read and the fast path
	// apply also covers the .cue.
	info, serr := os.Stat(cuePath)
	if serr != nil {
		return nil, model.AuxObservation{}, nil, "", false, false
	}
	if info.Size() > maxSidecarBytes {
		diags := []model.FileDiagnostic{{
			Code: model.DiagSidecarSkipped, Severity: model.SeverityWarn,
			Detail: sidecarSkippedDetail(model.AuxCue, info.Size()),
		}}
		return nil, statOnlyObs(model.AuxCue, cuePath, info), diags, "", true, true
	}
	data, err := os.ReadFile(cuePath)
	if err != nil {
		return nil, model.AuxObservation{}, nil, "", false, false
	}
	obs = model.AuxObservation{
		Kind: model.AuxCue, Path: []byte(cuePath), Hash: art.Hash(data),
		Size: info.Size(), MTimeNS: info.ModTime().UnixNano(),
	}
	sheet, perr := meta.ParseCueSheet(string(data))
	if perr != nil {
		return nil, obs, nil, errMsg(perr), true, true
	}
	return sheet, obs, nil, "", false, true
}

// errMsg is an error's message without the op it was raised under.
func errMsg(err error) string {
	var we *waxerr.Error
	if errors.As(err, &we) && we.Msg != "" {
		return we.Msg
	}
	return err.Error()
}

// reconcileFastPathSidecars re-checks an unchanged audio file's sidecars in one pass
// and returns needsFull=true when any of them changed, appeared, or vanished: the full
// path owns re-deriving what a sidecar feeds (lyrics, chapters, the virtual-track set,
// cover precedence) together with the diagnostics each one can raise. Each sidecar is
// stat'd once and none is read here.
func (s *Scanner) reconcileFastPathSidecars(path string, known model.ScopedFile, cache *artCache) (needsFull bool) {
	stored := make(map[string]model.AuxObservation, len(known.Aux))
	for _, o := range known.Aux {
		stored[o.Kind] = o
	}

	// The directory cover is stat-gated (no per-scan read+hash of an unchanged cover);
	// any change routes through the full path so resolveCover keeps embedded precedence.
	if coverChangedFast(path, stored, cache) {
		return true
	}

	// Any .lrc change routes to the full path, whatever the change is.
	//
	// That matters most in the repair direction. Re-deriving the lyrics_partial
	// diagnostic is full-path work, since the store replaces the scan's whole
	// diagnostic set there. Routing only a break would cover half the story: a .lrc
	// edited from partial back to clean would keep its now-false lyrics_partial row
	// indefinitely, which is the staleness the diagnostics design exists to prevent.
	//
	// The cost is bounded. The .lrc just changed, so one re-parse is cheap, and the
	// stat comparison short-circuits every later scan before touching the file again.
	// An oversized .lrc routes here too, once: the full path records its skip and a
	// stat-only observation, and that observation makes the next scan's size and mtime
	// comparison match.
	lrcPath := sidecarPath(path, ".lrc")
	switch statSidecar(lrcPath, model.AuxLyrics, stored) {
	case sidecarVanished, sidecarChanged, sidecarOversized:
		return true
	}

	// A .cue change routes there too, on a book as on a track: only the full path can
	// clear a cue_track_dropped once the sheet is fixed, and for a track it owns the
	// virtual-track set.
	cuePath := sidecarPath(path, ".cue")
	switch statSidecar(cuePath, model.AuxCue, stored) {
	case sidecarChanged, sidecarVanished, sidecarOversized:
		return true
	}
	return false
}

// sidecarState is the result of stat-comparing one sidecar to its last observation.
type sidecarState int

const (
	sidecarUnchanged sidecarState = iota // present and size+mtime match the observation
	sidecarChanged                       // present but changed/new; data + obs are returned
	sidecarVanished                      // was observed before but is now gone from disk
	sidecarAbsent                        // never observed and not present now
	// sidecarOversized: present, new or changed, and past maxSidecarBytes, so it went
	// unread. It is kept apart from sidecarUnchanged so the caller routes it to the
	// full path once, where the skip picks up its stat-only observation and its
	// diagnostic. An already-observed oversized file that has not moved never reaches
	// this state, because the size and mtime match wins first, and that is what keeps
	// the file from routing to the full path on every later scan.
	sidecarOversized
)

// statSidecar stat-compares a sidecar against its stored observation without reading
// it. It is the shared core of the fast-path checks, and the whole answer for a
// caller that needs only to know whether the sidecar changed. Reading and hashing a
// file whose contents the caller discards is wasted work, and the .lrc caller would
// do exactly that: any change routes it to the full path, which reads the file again.
func statSidecar(sidecarPath, kind string, stored map[string]model.AuxObservation) sidecarState {
	prev, had := stored[kind]
	info, err := os.Stat(sidecarPath)
	if err != nil {
		if had {
			return sidecarVanished
		}
		return sidecarAbsent
	}
	if had && prev.Size == info.Size() && prev.MTimeNS == info.ModTime().UnixNano() {
		return sidecarUnchanged
	}
	// The stat is already in hand, so bounding the read is free here. Reported as its
	// own state rather than folded into unchanged: the full path is where the skip is
	// recorded and surfaced, and a silently-ignored sidecar is the failure this whole
	// diagnostic vocabulary exists to prevent.
	if info.Size() > maxSidecarBytes {
		return sidecarOversized
	}
	return sidecarChanged
}

// coverChangedFast reports whether the directory cover changed relative to the stored
// observation, using a cheap stat (no read+hash of an unchanged cover). It stats the
// previously-observed cover file when there was one; otherwise it checks whether a
// cover newly appeared. A newly-added HIGHER-priority candidate beside an existing
// cover is missed until a full rescan (accepted; the periodic full rescan backstops).
func coverChangedFast(path string, stored map[string]model.AuxObservation, cache *artCache) bool {
	prev, had := stored[model.AuxCover]
	if had {
		info, err := os.Stat(string(prev.Path))
		if err != nil {
			return true // the observed cover vanished
		}
		return info.Size() != prev.Size || info.ModTime().UnixNano() != prev.MTimeNS
	}
	// No prior cover: a cover newly appearing is a change. dirCoverStat lists each
	// directory once (cached), without reading/hashing the image.
	for _, d := range cache.coverDirs(path) {
		if cache.dirCoverStat(d) != nil {
			return true
		}
	}
	return false
}

// artCache memoizes per-directory cover-image lookups for one scan run, so an
// album's directory cover is read and hashed once rather than for every track. It
// caches both the resolved image and the cover file's on-disk observation (path,
// size, mtime, hash) for the sidecar fast-path.
type dirCoverEntry struct {
	img *model.ArtImage       // resolved cover (nil = none)
	obs *model.AuxObservation // the cover FILE observation (nil = none)
	// unread marks a nil img that is no finding: the folder could not be listed, or a
	// cover file in it gave no picture.
	unread bool
}

type artCache struct {
	root     string                           // the library root, the edge of the folders a cover is looked for in
	log      *slog.Logger                     // told of a cover file too large to read
	dirs     map[string]dirCoverEntry         // full resolve (image + hashed obs)
	statObs  map[string]*model.AuxObservation // stat-only cover obs (no read/hash)
	statDone map[string]bool                  // whether statObs[dir] has been computed
}

func newArtCache() *artCache {
	return &artCache{
		dirs:     map[string]dirCoverEntry{},
		statObs:  map[string]*model.AuxObservation{},
		statDone: map[string]bool{},
	}
}

// artCacheAt is a cache for a scan of the library rooted at root.
func artCacheAt(root string) *artCache {
	c := newArtCache()
	c.root = root
	return c
}

// dirCoverStat returns the directory cover file's observation from a cheap stat (no
// read or hash), for the fast-path change check. It lists the directory once (cached)
// and stats the highest-priority existing candidate. nil means no cover file exists.
func (c *artCache) dirCoverStat(dir string) *model.AuxObservation {
	if c.statDone[dir] {
		return c.statObs[dir]
	}
	obs := coverStat(dir)
	c.statObs[dir] = obs
	c.statDone[dir] = true
	return obs
}

// resolve probes a directory's cover once, caching the image and its observation.
func (c *artCache) resolve(dir string) dirCoverEntry {
	if e, ok := c.dirs[dir]; ok {
		return e
	}
	// A cover is held while the walk is in its folder, a disc folder or the album folder
	// above, and not for the run, which over a large library would hold every one of them.
	for d := range c.dirs {
		if !pathx.UnderRoot(d, dir) && !pathx.UnderRoot(dir, d) {
			delete(c.dirs, d)
		}
	}
	img, coverPath, unread := findDirCover(dir, c.log)
	var obs *model.AuxObservation
	if img != nil && coverPath != "" {
		if info, err := os.Stat(coverPath); err == nil {
			obs = &model.AuxObservation{
				Kind: model.AuxCover, Path: []byte(coverPath),
				Size: info.Size(), MTimeNS: info.ModTime().UnixNano(), Hash: img.Hash,
			}
		}
	}
	e := dirCoverEntry{img: img, obs: obs, unread: unread}
	c.dirs[dir] = e
	return e
}

// dirCoverObs returns the directory cover file's on-disk observation (nil none).
func (c *artCache) dirCoverObs(dir string) *model.AuxObservation { return c.resolve(dir).obs }

// resolveCover chooses a track's cover, preferring a decodable embedded image,
// then the directory cover image, and only then a non-decodable embedded image as
// a last resort. That keeps an embedded format without a registered decoder
// available to serve, while a corrupt embedded picture does not shadow a valid
// cover.jpg next to the file. An embedded picture the catalog holds a placeholder gives
// way to the cover beside the file too, in the store, which sidecarFor hands it.
//
// looked reports that a nil answer is a finding as far as the folders go: every cover
// folder was listed and holds no cover file. With a folder it could not list, or a cover
// file that gave no picture, the scan does not know what the file's cover is, and says so
// by leaving looked unset. Whether the tags were read at all is the caller's to know.
func resolveCover(path string, embedded *model.ArtImage, cache *artCache) (cover *model.ArtImage, looked bool) {
	// finalizeArt also recognizes an exotic (AVIF/HEIC) embedded image by its magic
	// bytes alone, carrying whatever dimensions its container declared. Only a picture a
	// decoder here read wins at this point, so such an image does not shadow a decodable
	// cover.jpg beside the file. It is still kept by the last-resort branch below.
	if embedded != nil {
		if recognized, decoded := finalizeArt(embedded); recognized && decoded {
			return embedded, true
		}
	}
	looked = true
	for _, d := range cache.coverDirs(path) {
		e := cache.resolve(d)
		if e.img != nil {
			return e.img, true // a valid (decodable) directory cover
		}
		looked = looked && !e.unread
	}
	// No usable directory cover: keep the embedded bytes even if they did not decode,
	// so a format without a local decoder is not dropped (finalizeArt set its hash).
	if embedded != nil && len(embedded.Data) > 0 && embedded.Hash != "" {
		return embedded, true
	}
	return nil, looked
}

// FileCover is the cover a file with nothing beside it states, embedded being the picture
// in its tags: the scan's rule (resolveCover) with no folder to look in, so a picture no
// decoder here reads is kept as a scan keeps it. It fills the picture's hash.
func FileCover(embedded *model.ArtImage) *model.ArtImage {
	cover, _ := resolveCover("", embedded, nil)
	return cover
}

// sidecarFor returns the cover beside the file at path when its cover is a picture from
// its tags, for the catalog to state in that picture's place should it hold the picture
// a placeholder; nil otherwise.
func sidecarFor(path string, cover *model.ArtImage, cache *artCache) *model.ArtImage {
	if cover == nil || cover.Source != model.SourceTag {
		return nil
	}
	for _, d := range cache.coverDirs(path) {
		if img := cache.resolve(d).img; img != nil {
			return img
		}
	}
	return nil
}

// settleUnknownCover tells the catalog what stands beside a file it fast-paths whose cover
// it does not know, and reports whether an item's cover moved. Such a file has no picture
// in its tags, so the folders are all it states and its audio need not be read. The file
// is unchanged whatever comes of it, so a failure is logged and the next scan settles it.
func (s *Scanner) settleUnknownCover(ctx context.Context, path string, known model.ScopedFile, sc *scanCtx) bool {
	if !known.CoverUnknown {
		return false
	}
	moved, err := s.putFolderCover(ctx, PlacedFile{FilePID: known.FilePID, Path: path}, sc.cache, sc.preserveLocks)
	if err != nil {
		warnUnlessCanceled(ctx, s.log, "settling a folder cover", err, "path", path)
	}
	return moved
}

// PlacedFile is a cataloged file and the path it is at on disk.
type PlacedFile struct {
	FilePID model.PID
	Path    string
}

// putFolderCover states the cover beside a file with no picture in its tags, when the
// folders say what it is.
func (s *Scanner) putFolderCover(ctx context.Context, f PlacedFile, cache *artCache, preserveLocks bool) (bool, error) {
	cover, looked := resolveCover(f.Path, nil, cache)
	if cover == nil && !looked {
		return false, nil
	}
	return s.cat.PutFolderCover(ctx, model.FolderCoverInput{
		FilePID: f.FilePID, Cover: model.FileCover{Art: cover, None: cover == nil}, Observed: coverObservation(f.Path, cache),
		PreserveLocks: preserveLocks,
	})
}

// SettleFolderCovers tells the catalog what stands beside each of a library's files whose
// cover it does not know, and returns how many items' covers moved. An import calls it
// once its covers are placed, for the files it cataloged before them. A file is named by
// its row, since a folder respelled after it landed moves the path the catalog holds. A
// file the catalog knows the cover of is left as it is, and a failure is logged and
// skipped: the next scan settles the file.
func (s *Scanner) SettleFolderCovers(ctx context.Context, lib *model.Library, files []PlacedFile) int {
	cache := artCacheAt(string(lib.Root))
	cache.log = s.log
	moved := 0
	for _, f := range files {
		if ctx.Err() != nil {
			break
		}
		changed, err := s.putFolderCover(ctx, f, cache, true)
		if err != nil {
			warnUnlessCanceled(ctx, s.log, "settling a folder cover", err, "path", f.Path)
			continue
		}
		if changed {
			moved++
		}
	}
	return moved
}

// Covers answers what cover a file states from outside a scan, for a write that changed
// the picture in a file's tags. It keeps the folder lookups of one run.
type Covers struct{ caches map[string]*artCache }

// NewCovers returns an empty lookup.
func NewCovers() *Covers { return &Covers{caches: map[string]*artCache{}} }

// Stated is the cover the file at path, in the library rooted at root, states with
// embedded as the picture in its tags (nil for none): what a read of the file would find,
// by the rule a scan applies (resolveCover).
func (c *Covers) Stated(root, path string, embedded *model.ArtImage) model.FileCover {
	cache := c.caches[root]
	if cache == nil {
		cache = artCacheAt(root)
		c.caches[root] = cache
	}
	cover, looked := resolveCover(path, embedded, cache)
	return model.FileCover{Art: cover, None: cover == nil && looked, Sidecar: sidecarFor(path, cover, cache)}
}

// coverFilesByLower lists dir once and returns a lowercase-name -> actual-name map of
// its regular files, so cover-candidate matching is case-insensitive (a "Cover.JPG"
// matches "cover.jpg"). It returns nil when the directory cannot be read.
func coverFilesByLower(dir string) map[string]string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	byLower := make(map[string]string, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			byLower[strings.ToLower(e.Name())] = e.Name()
		}
	}
	return byLower
}

// findDirCover returns the first recognized cover image in dir (case-insensitive,
// in CoverArtNames priority order), finalized, plus its full path, or (nil, "")
// when there is none. The image is stamped "sidecar": it came off a companion file
// beside the audio, not out of the tags. Its path is not carried as a source URL;
// the on-disk location is recorded as the AuxCover observation instead.
//
// unread reports that it found none without knowing there is none: the directory would
// not list, or a cover file is there and gave no picture, because it would not read or
// because its bytes are not one. The second is how a cover caught mid-copy looks, empty
// or cut short, so it is no more a finding of no cover than the first.
func findDirCover(dir string, log *slog.Logger) (img *model.ArtImage, path string, unread bool) {
	byLower := coverFilesByLower(dir)
	unread = byLower == nil
	for _, cand := range model.CoverArtNames {
		name, ok := byLower[cand]
		if !ok {
			continue
		}
		full := filepath.Join(dir, name)
		info, err := os.Stat(full)
		var data []byte
		if err == nil {
			data, err = readPictureFile(full, info)
		}
		if err != nil {
			notePicture(log, full, err)
			unread = true
			continue
		}
		img := &model.ArtImage{Data: data, Attribution: model.Attribution{Source: model.SourceSidecar}}
		if recognized, _ := finalizeArt(img); recognized {
			return img, full, false
		}
		unread = true
	}
	return nil, "", unread
}

// maxPictureBytes bounds the read of a picture beside the music. It guards memory and is far
// past any cover, so none that shows is lost to it.
const maxPictureBytes = 256 << 20

// pictureTooLarge is a picture file past maxPictureBytes.
type pictureTooLarge struct{ size int64 }

func (e *pictureTooLarge) Error() string {
	return fmt.Sprintf("the picture is %d bytes, past the %d-byte read limit", e.size, int64(maxPictureBytes))
}

// readPictureFile reads the picture file at path, which info describes.
func readPictureFile(path string, info fs.FileInfo) ([]byte, error) {
	if info.Size() > maxPictureBytes {
		return nil, &pictureTooLarge{info.Size()}
	}
	return os.ReadFile(path)
}

// notePicture logs a picture file left unread, which one too large to read is until somebody
// changes it.
func notePicture(log *slog.Logger, path string, err error) {
	if log == nil {
		return
	}
	level := slog.LevelDebug
	if _, ok := errors.AsType[*pictureTooLarge](err); ok {
		level = slog.LevelWarn
	}
	log.Log(context.Background(), level, "a picture beside the music was not read", "path", path, "err", err)
}

// coverStat finds the highest-priority existing cover-candidate file in dir and
// stats it (no read/hash), returning its observation, or nil when none exists. It is
// the cheap fast-path check for a newly-appeared cover.
func coverStat(dir string) *model.AuxObservation {
	byLower := coverFilesByLower(dir)
	for _, cand := range model.CoverArtNames {
		name, ok := byLower[cand]
		if !ok {
			continue
		}
		full := filepath.Join(dir, name)
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		return &model.AuxObservation{
			Kind: model.AuxCover, Path: []byte(full),
			Size: info.Size(), MTimeNS: info.ModTime().UnixNano(),
		}
	}
	return nil
}

// finalizeArt fills an image's content hash and, when the bytes are recognized, its
// format and pixel dimensions. It reports whether they were recognized, and whether a
// decoder here read them, which is what separates a picture the catalog can draw from
// one it can only hold. The hash is always set, so undecodable bytes can still be stored
// as a last resort. An AVIF/HEIC cover counts as recognized on its magic alone, which
// keeps a cover.avif from being skipped as unreadable; its dimensions stay whatever the
// container declared, since the decoders have none to offer. Empty bytes return false.
//
// Bytes nothing here recognizes keep whatever format they arrived with: an embedded BMP
// or TIFF picture has no pure-Go decoder, but its own tag frame's MIME already named it,
// and that is the only description the stored cover will ever have.
func finalizeArt(img *model.ArtImage) (recognized, decoded bool) {
	if img == nil || len(img.Data) == 0 {
		return false, false
	}
	info := art.Describe(img.Data)
	img.Hash = info.Hash
	if info.Format == "" {
		return false, false
	}
	img.Format = info.Format
	if info.Width != 0 {
		img.Width, img.Height = info.Width, info.Height
	}
	return true, info.Width != 0
}

// unsupportedFormat reports whether the reader gave up on this file's container.
func unsupportedFormat(diags []model.FileDiagnostic) bool {
	for _, d := range diags {
		if d.Code == model.DiagUnsupportedFormat {
			return true
		}
	}
	return false
}

// probeProperties fills the stream properties no tag parser could read, from the
// decoder's own view of the container header. Left at zero they blank the display,
// drop the file out of duration rollups, and make the upgrade scan rank a 24/96
// file below a 16/44.1 one. A container the decoder cannot open either keeps
// the zeroes; there is nothing better to say about it, and a damaged file must
// still catalog so audit can name it. Only cancellation returns an error: the
// size+mtime fast path would freeze zeroes committed by an interrupted probe, so
// an interrupted file's scan must not commit at all. Other probe failures keep
// the zeroes and log at warn, since they too persist until a forced rescan.
func (s *Scanner) probeProperties(ctx context.Context, path string, tags *model.Tags) error {
	p, err := decode.Probe(ctx, path)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		s.log.Warn("scan: no properties for an unparsed container", "path", path, "err", err)
		return nil
	}
	tags.DurationMS, tags.Bitrate = p.DurationMS, p.Bitrate
	tags.SampleRate, tags.Channels, tags.BitDepth = p.SampleRate, p.Channels, p.BitDepth
	return nil
}

// audioExts is the set of extensions the scanner picks up: what the tag library
// claims, minus excludedExts. A test pins the two against the library's own list, so a
// format added upstream surfaces here instead of being skipped in silence.
var audioExts = map[string]bool{
	".mp3": true, ".mpga": true, ".flac": true, ".wav": true, ".wave": true,
	".ogg": true, ".oga": true, ".opus": true,
	".m4a": true, ".m4b": true, ".m4r": true, ".mp4": true, ".alac": true,
	".aac": true, ".adts": true,
	".wma": true, ".aiff": true, ".aif": true, ".aifc": true, ".afc": true,
	".ape": true, ".wv": true, ".mpc": true, ".mp+": true,
	".mka": true,
}

// excludedExts are extensions the tag library claims that the scanner leaves alone.
// .mkv, .webm, .mk3d, .mks, .mov, and .asf share a container with an audio-only
// spelling but routinely carry video. A format WaxFlow could not decode at all would
// belong here too, since its files would sit in the analyze pass's retry set for good;
// .wma is not one, because every WMA generation the tag library names now decodes.
var excludedExts = map[string]bool{
	".mkv": true, ".webm": true, ".mk3d": true, ".mks": true, ".mov": true, ".asf": true,
}

func isAudio(path string) bool { return audioExts[strings.ToLower(filepath.Ext(path))] }

// IsAudio reports whether a path has a recognized audio extension. It is the one
// source of truth for the audio-file set, shared with the importer.
func IsAudio(path string) bool { return isAudio(path) }

// AudioExtensions lists the extensions IsAudio accepts, lowercase and sorted.
func AudioExtensions() []string { return slices.Sorted(maps.Keys(audioExts)) }

// CueRipTracks reports how many cue tracks a scan would carve from the sheet beside an
// audio file read as a track with no embedded chapters: none when there is no sheet, when
// it does not read clean, or when it carves fewer than two (the file then stays one track).
// codec and durationMS are the file's; a lossless file's length bounds the last track.
func CueRipTracks(audioPath, codec string, durationMS int64) int {
	sheet, _, _, refusal, unread, ok := scanCueSidecar(audioPath)
	if !ok || sheet == nil || unread || refusal != "" || len(sheet.Warnings) > 0 {
		return 0
	}
	var fileMS int64
	if model.LosslessCodec(codec) {
		fileMS = durationMS
	}
	carve, _, err := sheet.Carve(fileMS)
	if err != nil || len(carve) < 2 {
		return 0
	}
	return len(carve)
}

// spelledRel is path relative to root as the disk spells both, or "" when either
// cannot be resolved.
func spelledRel(root, path string) string {
	r, err := filepath.EvalSymlinks(root)
	if err != nil {
		return ""
	}
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(r, p)
	if err != nil {
		return ""
	}
	return rel
}
