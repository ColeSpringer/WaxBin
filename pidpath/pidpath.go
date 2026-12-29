// Package pidpath resolves an item PID to where its audio lives, cached, with the
// cache invalidated from the catalog's change feed (a cheap DataVersion read, then
// Changes rows).
//
// It exists for a consumer that serves audio by PID and has to turn a "pid:<ULID>"
// reference into a file on disk, plus the window within that file when the item is a
// virtual track. Getting it right means priming a cursor at the feed tail, knowing
// that renames surface as file rows rather than item rows, and refusing to cache a
// lookup that a change row already raced. That reasoning is WaxBin's, so it lives
// here instead of being rediscovered by every consumer.
//
// This package deliberately does not open the file or speak any transcoder's
// vocabulary. Locate returns a Location and the caller opens it. Naming a decoder
// here would bless one, and the glue that names one belongs to whoever chose it; the
// Examples in this package's tests carry the WaxFlow version.
//
// A consumer's own byte identity (a signed URL, a cache key) should stay independent
// of catalog state: a rename must not kill URLs or cache entries for unchanged bytes.
package pidpath

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"sync"
	"time"

	"github.com/colespringer/waxflow/cue"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// DefaultPollInterval is the DataVersion poll cadence: cheap (one pragma read per
// tick) and short enough that a library reorganization is picked up before anyone
// notices stale paths.
const DefaultPollInterval = 5 * time.Second

const (
	// maxEntries bounds the PID-to-location cache; oldest-out beyond it.
	maxEntries = 4096
	// queryTimeout is the upper bound on any single catalog query: the poll loop has
	// no caller context, and a Locate caller's context may be unbounded (a long
	// download), which must not pin a hung database query for its whole life.
	queryTimeout = 10 * time.Second
)

// catalog is the slice of *waxbin.Library this package consumes, narrowed so unit
// tests can fake the catalog without SQLite. Close is deliberately absent: a Cache
// closes only a library it opened itself, and that one is held as an io.Closer.
type catalog interface {
	Get(ctx context.Context, pid model.PID) (*model.ItemView, error)
	GetMany(ctx context.Context, pids []model.PID) ([]*model.ItemView, error)
	DataVersion(ctx context.Context) (int64, error)
	Changes(ctx context.Context, sinceSeq int64) ([]model.Change, error)
	LatestChangeSeq(ctx context.Context) (int64, error)
	Libraries(ctx context.Context) ([]*model.Library, error)
}

// Location is where an item's audio lives: the containing file, plus the window
// within it when the item is a virtual track.
type Location struct {
	// Path is the containing file. For a virtual track it is the whole album rip,
	// shared with the item's siblings, so Path alone is ambiguous.
	Path       string
	FilePID    model.PID
	SampleRate int

	// LibraryPID is the registered root Path sits under, empty for a fileless item.
	// It goes stale on a different signal than Path does: a relocate rewrites every
	// root's paths and leaves the pids alone.
	LibraryPID model.PID
	// Root is that library's folder as the catalog spells it, and RelPath is Path below
	// it, both in the host's own separators. LibraryPID and RelPath name the file to a
	// consumer that reaches the library through a mount of its own, where Path means
	// nothing: a daemon in a container, or one that takes root-relative references and
	// confines each open to its root. Both are empty for a fileless item, and RelPath
	// for a path the catalog does not hold under its library's root.
	Root    string
	RelPath string

	// Virtual reports that the item is a window into Path rather than the whole
	// file. StartFrames/EndFrames are CD frames; EndFrames is 0 when the window
	// runs to the end of the file. Use Span rather than converting these directly.
	Virtual     bool
	StartFrames int64
	EndFrames   int64

	// Trimmed reports that the item plays from StartMS to EndMS of a Path it has to
	// itself (waxbin.Library.SetTrim); an EndMS of 0 is the end of the file. Span
	// converts these too.
	Trimmed bool
	StartMS int64
	EndMS   int64
}

// Span converts a virtual track's window or a track's trim to source-timeline sample
// offsets: from is the window's first sample, to is one past its last, and to is 0 when
// the window runs to the end of the file. A whole-file item has no window and returns
// (0, 0, nil), so a caller omits whichever bound comes back 0 and never has to
// branch on Virtual or Trimmed. Omitting is also the only way to spell "to the end": a
// transcoder reads to=0 as the empty span, not as the whole file.
//
// The conversion is cue.Samples: frames times the rate over 75, exact for every
// CD-family and hi-res rate. It truncates for rates 75 does not divide (32000, 16000,
// 8000), but one track's end and the next's start are the same frame, so no join can
// open a gap. The int conversion is safe: every stored frame count came through
// cue.ParseTime, whose bound fits in 32 bits.
//
// A trim's milliseconds convert the same way, truncated to the sample.
//
// It fails only for a window in a file with no known rate, which WaxLabel leaves 0 for a
// header it could not read. There is deliberately no fallback:
// returning 0 would omit the bounds and serve the whole album in place of one track.
// A whole-file item needs no bounds and so does not care about the rate, which is why
// Virtual and Trimmed are checked first; the other order would reject a perfectly serviceable item
// over a header field it never reads.
func (l Location) Span() (from, to int64, err error) {
	if !l.Virtual && !l.Trimmed {
		return 0, 0, nil
	}
	if l.SampleRate <= 0 {
		return 0, 0, waxerr.New(waxerr.CodeInvalid, "pidpath.Span",
			fmt.Sprintf("file %s declares no sample rate; the window its item plays cannot be converted to samples", l.FilePID))
	}
	if l.Trimmed {
		rate := int64(l.SampleRate)
		return l.StartMS * rate / 1000, l.EndMS * rate / 1000, nil
	}
	return cue.Samples(int(l.StartFrames), l.SampleRate), cue.Samples(int(l.EndFrames), l.SampleRate), nil
}

// Options configures New and Open.
type Options struct {
	// DBPath is the WaxBin catalog database, opened read-only by Open. The file must
	// already exist: WaxBin creates it, so start WaxBin first. New ignores it.
	DBPath string

	// PollInterval is the background DataVersion poll cadence; 0 means
	// DefaultPollInterval, negative disables the background loop (tests drive Poll
	// directly).
	PollInterval time.Duration

	// Logger, nil discards.
	Logger *slog.Logger
}

// Cache resolves item PIDs to locations against a WaxBin catalog, keeping the
// results until the change feed says otherwise. It is safe for concurrent use.
//
// A restore can rename another catalog over the file a read-only handle has open,
// which leaves the handle reading the old file for good. A Cache from Open reopens its
// own handle when that happens. A Cache from New cannot, since the library is the
// caller's: Poll returns the CodeNotFound the library reported, and every lookup
// refuses with CodeUnsupported until the caller reopens its library and builds a new
// Cache.
type Cache struct {
	// libMu guards lib and ownedLib, which an Open cache swaps for a fresh handle when
	// its catalog file is replaced, and libClosed, which stops a swap after Close.
	libMu     sync.Mutex
	lib       catalog
	libClosed bool
	dbPath    string
	log       *slog.Logger

	// queryCtx parents every catalog query (Locate lookups and poll pulls), so Close
	// aborts in-flight work immediately instead of waiting out queryTimeout on a hung
	// database.
	queryCtx    context.Context
	stopQueries context.CancelFunc

	// pollMu serializes poll cycles (the background loop and direct Poll calls); mu
	// guards the cache maps and the change cursor.
	pollMu sync.Mutex
	mu     sync.Mutex
	// entries caches item PID -> resolved location; byFile maps the location's file
	// PID back to the items resolving through it, because renames and moves arrive on
	// the change feed as file-entity rows carrying the file PID. The value is a set
	// because virtual tracks share a file by construction: every cue TRACK of a
	// single-file rip resolves through the one file PID, and a single-value index
	// would let that file's change row invalidate only the sibling stored last.
	entries map[model.PID]*entry
	byFile  map[model.PID]map[model.PID]struct{}
	// invalGen counts item/file invalidation rows. A lookup snapshots it before the
	// catalog query and store refuses to cache a result from before a newer
	// invalidation: otherwise a change row consumed between the lookup and the store
	// would leave a stale location with its invalidating row already spent (the poll
	// never revisits a seq).
	//
	// It is one counter for the whole catalog rather than one per PID, so it is
	// deliberately conservative: a row naming some other item also makes a lookup in
	// flight decline to cache. That costs a repeat query and never a wrong answer, and
	// the window it can fire in is a single catalog lookup, which a poll has to land
	// inside of, so it stays rare even mid-scan and the next Locate caches normally.
	// Tracking invalidations per PID would need either unbounded state or a bounded
	// recent-set with a floor generation, which is a lot of machinery to save an
	// occasional indexed SELECT.
	invalGen uint64
	clock    int64
	sinceSeq int64
	dataVer  int64
	// replaced is the CodeUnsupported error lookups return while the catalog file is
	// known to have been replaced under the handle; nil otherwise.
	replaced error

	stop     chan struct{}
	pollDone chan struct{}
	closed   sync.Once
	closeErr error
	// ownedLib is set when Open created the library itself; a caller-supplied one
	// (New) stays the caller's to close.
	ownedLib io.Closer
}

type entry struct {
	loc  Location
	used int64
}

// New builds a Cache over a library the caller already holds, establishes the change
// cursor at the current feed tail, and starts the background poll. Close stops the
// poll and leaves the library open, because this Cache did not open it.
func New(ctx context.Context, lib *waxbin.Library, opts Options) (*Cache, error) {
	const op = "pidpath.New"
	if lib == nil {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "library is required")
	}
	c, err := newCache(ctx, lib, nil, opts)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return c, nil
}

// Open opens the catalog read-only (never taking WaxBin's write lock, so it coexists
// with a running WaxBin daemon), establishes the change cursor at the current feed
// tail, and starts the background poll. Close releases the handle it opened.
//
// Prefer New when the caller already has a Library: a second read-only handle onto
// the same file is a second connection pool for nothing.
func Open(ctx context.Context, opts Options) (*Cache, error) {
	const op = "pidpath.Open"
	if opts.DBPath == "" {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "catalog DB path is required")
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	lib, err := waxbin.Open(ctx, waxbin.Options{DBPath: opts.DBPath, ReadOnly: true, Logger: log})
	if err != nil {
		return nil, waxerr.Wrapf(waxerr.CodeIO, op, err, "opening catalog %s", opts.DBPath)
	}
	c, err := newCache(ctx, lib, lib, opts)
	if err != nil {
		lib.Close()
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return c, nil
}

// newCache is the shared constructor both entry points funnel through, over the
// narrowed catalog interface, which is also how the unit tests inject a fake without
// SQLite. owned is the handle Open made, which the Cache closes and may reopen from
// opts.DBPath; New passes nil. It returns its error unwrapped so each constructor can
// name itself.
func newCache(ctx context.Context, lib catalog, owned io.Closer, opts Options) (*Cache, error) {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	// The query context outlives ctx (which may be a startup context): it is the
	// Cache's lifetime, ended by Close.
	queryCtx, stopQueries := context.WithCancel(context.Background())
	c := &Cache{
		lib:         lib,
		log:         log,
		queryCtx:    queryCtx,
		stopQueries: stopQueries,
		entries:     make(map[model.PID]*entry),
		byFile:      make(map[model.PID]map[model.PID]struct{}),
	}
	if err := c.initCursor(ctx); err != nil {
		c.Close()
		return nil, fmt.Errorf("reading the catalog change feed: %w", err)
	}
	// Set before the poll loop starts, since a poll that finds the file replaced reads
	// both; on a failed start the caller still owns the handle.
	if owned != nil {
		c.ownedLib, c.dbPath = owned, opts.DBPath
	}
	interval := opts.PollInterval
	if interval == 0 {
		interval = DefaultPollInterval
	}
	if interval > 0 {
		c.stop = make(chan struct{})
		c.pollDone = make(chan struct{})
		go c.pollLoop(interval)
	}
	return c, nil
}

// initCursor starts the change cursor at the feed's tail so the first poll only sees
// changes made after this cache opened; the cache is empty now, so nothing older can
// name a stale entry.
func (c *Cache) initCursor(ctx context.Context) error {
	dv, seq, err := prime(ctx, c.lib)
	if err != nil {
		return err
	}
	c.sinceSeq, c.dataVer = seq, dv
	return nil
}

// prime reads the data version and then the feed's tail, in that order, so a commit
// between the two reads moves the version the next poll compares against.
func prime(ctx context.Context, lib catalog) (dv, seq int64, err error) {
	if dv, err = lib.DataVersion(ctx); err != nil {
		return 0, 0, err
	}
	if seq, err = lib.LatestChangeSeq(ctx); err != nil {
		return 0, 0, err
	}
	return dv, seq, nil
}

// catalog returns the handle queries go to, which an Open cache replaces when its
// catalog file is.
func (c *Cache) catalog() catalog {
	c.libMu.Lock()
	defer c.libMu.Unlock()
	return c.lib
}

// Locate resolves an item PID to its file's location, from the cache when it is
// warm. The catalog lookup honors ctx (a canceled request stops waiting) bounded by
// queryTimeout, and Close still aborts it via the query context.
//
// It propagates the catalog's error unchanged, including CodeNotFound for an unknown
// pid; translating it into a consumer's own vocabulary is the consumer's job. A catalog
// file replaced under the cache's handle is CodeUnsupported instead (see Cache), so it
// never reads as a missing item.
func (c *Cache) Locate(ctx context.Context, pid model.PID) (Location, error) {
	if loc, hit := c.cached(pid); hit {
		return loc, nil
	}
	return c.lookup(ctx, pid)
}

// ErrLibraryDown marks Relocate's refusal when the library an item's file sits in is
// not there to read. Test for it with errors.Is.
var ErrLibraryDown = errors.New("library is not available")

// Relocate drops any cached entry for pid and resolves it fresh. Call it when
// opening a Locate result failed because the path is gone: a rename that landed
// between polls leaves a stale entry, and this heals it without waiting for the next
// tick. One retry is enough, since a second failure means the file is really missing
// rather than the cache being stale.
//
// A path is also gone when its whole library is, as an unplugged drive leaves it.
// Nothing is stale or missing then, so Relocate keeps the entry and returns an error
// matching ErrLibraryDown, which a consumer answers as a wait. The library counts as
// down when its folder is absent, is not a folder, does not answer in time, or holds
// nothing, which is how a mount point without its drive looks. A library emptied on
// purpose looks the same, here as to a scan, which keeps the rows of a root it finds
// empty.
func (c *Cache) Relocate(ctx context.Context, pid model.PID) (Location, error) {
	checked := ""
	if loc, hit := c.cached(pid); hit {
		// Asked first, so a down library costs no catalog query per retry.
		if err := libraryDown(ctx, loc.Root); err != nil {
			return Location{}, err
		}
		checked = loc.Root
	}
	c.drop(pid)
	loc, err := c.lookup(ctx, pid)
	if err != nil {
		return Location{}, err
	}
	if loc.Root != checked {
		if err := libraryDown(ctx, loc.Root); err != nil {
			return Location{}, err
		}
	}
	return loc, nil
}

// libraryDown returns nil when root is a folder holding something, and otherwise an
// error matching ErrLibraryDown, or ctx's own when ctx ended first. A fileless item
// has no root and nothing to be down.
func libraryDown(ctx context.Context, root string) error {
	const op = "pidpath.Relocate"
	if root == "" {
		return nil
	}
	// The scan's own root test, bounded: a dead network mount can hold a stat for minutes.
	err := fsx.RootChecker{}.Holds(ctx, root)
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return waxerr.FromContext(op, ctx.Err(), waxerr.CodeIO)
	}
	return waxerr.Wrapf(waxerr.CodeIO, op, fmt.Errorf("%w: %w", ErrLibraryDown, err), "library root %s", root)
}

// lookup queries the catalog and caches the result.
func (c *Cache) lookup(ctx context.Context, pid model.PID) (Location, error) {
	if err := c.replacedErr(); err != nil {
		return Location{}, err
	}
	gen := c.generation()
	qctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	// Close must still abort an in-flight lookup even when the caller's context lives
	// on; bridge the lifetime context into this query.
	stop := context.AfterFunc(c.queryCtx, cancel)
	defer stop()
	lib := c.catalog()
	iv, err := lib.Get(qctx, pid)
	if err != nil {
		return Location{}, err
	}
	roots, err := libraryRoots(qctx, lib, iv)
	if err != nil {
		return Location{}, err
	}
	loc := locationOf(iv, roots)
	c.store(pid, loc, gen)
	return loc, nil
}

// libraryRoots maps each library the views sit in to its root, and reads nothing when
// none of them has a file. It reads after the views, so a relocate that lands between
// the two reads pairs an old path with the new root. That usually gives no RelPath,
// and the poll drops the entry when it meets the library's change row.
func libraryRoots(ctx context.Context, lib catalog, views ...*model.ItemView) (map[model.PID]string, error) {
	filed := false
	for _, iv := range views {
		filed = filed || iv.LibraryPID != ""
	}
	if !filed {
		return nil, nil
	}
	libs, err := lib.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	roots := make(map[model.PID]string, len(libs))
	for _, l := range libs {
		roots[l.PID] = string(l.Root)
	}
	return roots, nil
}

// LocateMany resolves a batch of item PIDs, keyed by pid in the result: cache
// hits are served warm, and the misses go to the catalog in one GetMany rather
// than a query per pid. A pid with no matching item is omitted from the map (the
// GetMany contract); the error is reserved for the batch query itself failing,
// in which case no partial map is returned, and for a replaced catalog file, as for
// Locate.
//
// Caching follows the Locate discipline with one snapshot for the whole batch: a
// batch raced by an invalidation returns its results but does not cache them.
// Batch results also never evict; see storeBatch.
func (c *Cache) LocateMany(ctx context.Context, pids []model.PID) (map[model.PID]Location, error) {
	out := make(map[model.PID]Location, len(pids))
	seen := make(map[model.PID]struct{}, len(pids))
	var misses []model.PID
	for _, pid := range pids {
		if _, dup := seen[pid]; dup {
			continue
		}
		seen[pid] = struct{}{}
		if loc, hit := c.cached(pid); hit {
			out[pid] = loc
		} else {
			misses = append(misses, pid)
		}
	}
	if len(misses) == 0 {
		return out, nil
	}

	if err := c.replacedErr(); err != nil {
		return nil, err
	}
	gen := c.generation()
	qctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	stop := context.AfterFunc(c.queryCtx, cancel)
	defer stop()
	lib := c.catalog()
	views, err := lib.GetMany(qctx, misses)
	if err != nil {
		return nil, err
	}
	roots, err := libraryRoots(qctx, lib, views...)
	if err != nil {
		return nil, err
	}
	resolved := make([]batchLoc, 0, len(views))
	for _, iv := range views {
		loc := locationOf(iv, roots)
		out[iv.PID] = loc
		resolved = append(resolved, batchLoc{pid: iv.PID, loc: loc})
	}
	c.storeBatch(resolved, gen)
	return out, nil
}

// locationOf projects a catalog item view onto the Location this package serves. roots
// maps a library to its root (libraryRoots).
func locationOf(iv *model.ItemView, roots map[model.PID]string) Location {
	root := roots[iv.LibraryPID]
	loc := Location{
		Path:        string(iv.Path),
		FilePID:     iv.FilePID,
		LibraryPID:  iv.LibraryPID,
		Root:        root,
		RelPath:     relPath(root, string(iv.Path)),
		SampleRate:  iv.SampleRate,
		Virtual:     iv.Virtual,
		StartFrames: iv.StartFrames,
		EndFrames:   iv.EndFrames,
	}
	if iv.Trimmed {
		loc.Trimmed, loc.StartMS, loc.EndMS = true, iv.StartMS, iv.EndMS
	}
	return loc
}

// relPath is p below root as a scan stores it, and "" when p does not sit under root.
func relPath(root, p string) string {
	if root == "" || !pathx.UnderRoot(root, p) {
		return ""
	}
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == "." {
		return ""
	}
	return rel
}

// Poll runs one poll cycle: a cheap DataVersion read and, when it moved, a Changes
// pull that drops the cached locations the changed rows name. The background loop
// calls it every PollInterval; tests call it directly to observe invalidation
// deterministically.
//
// A cursor past the feed's head means the catalog was replaced beneath a writer's
// reopen: Poll drops everything and resumes from the new head. A catalog file replaced
// beneath this cache's own read-only handle is handled as the Cache doc describes.
func (c *Cache) Poll(ctx context.Context) error {
	c.pollMu.Lock()
	defer c.pollMu.Unlock()

	lib := c.catalog()
	dv, err := lib.DataVersion(ctx)
	if waxerr.Is(err, waxerr.CodeNotFound) {
		return c.fileReplaced(ctx, err)
	}
	if err != nil {
		return err
	}
	c.mu.Lock()
	seq, same := c.sinceSeq, dv == c.dataVer
	c.mu.Unlock()
	if same {
		return nil
	}
	dropped := 0
	for {
		rows, err := lib.Changes(ctx, seq)
		if waxerr.Is(err, waxerr.CodeNotFound) {
			if seq, err = lib.LatestChangeSeq(ctx); err != nil {
				return err
			}
			c.mu.Lock()
			c.invalGen++
			dropped += c.dropAllLocked()
			c.mu.Unlock()
			break
		}
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		seq = rows[len(rows)-1].Seq
		dropped += c.invalidate(rows)
	}
	c.mu.Lock()
	c.sinceSeq, c.dataVer = seq, dv
	c.mu.Unlock()
	if dropped > 0 {
		c.log.Debug("catalog changes invalidated cached locations", "dropped", dropped, "seq", seq)
	}
	return nil
}

// fileReplaced handles a DataVersion that says the catalog file was replaced under the
// cache's read-only handle. It drops everything, then reopens the handle when this
// cache owns it, and otherwise refuses lookups with cause from here on, warning once.
func (c *Cache) fileReplaced(ctx context.Context, cause error) error {
	refusal := "catalog file was replaced under the library this cache reads; reopen the library and build a new cache"
	if c.dbPath != "" {
		refusal = "catalog file was replaced; lookups resume once the cache has reopened it"
	}
	c.mu.Lock()
	c.invalGen++
	c.dropAllLocked()
	first := c.replaced == nil
	c.replaced = waxerr.Classifyf(waxerr.CodeUnsupported, "pidpath.Locate", cause, "%s", refusal)
	c.mu.Unlock()
	if c.dbPath == "" {
		if first {
			c.log.Warn(refusal, "err", cause)
		}
		return cause
	}

	lib, err := waxbin.Open(ctx, waxbin.Options{DBPath: c.dbPath, ReadOnly: true, Logger: c.log})
	if err != nil {
		if first {
			c.log.Warn("catalog file was replaced and reopening it failed; lookups are refused until a poll reopens it",
				"path", c.dbPath, "err", err)
		}
		return waxerr.Wrapf(waxerr.CodeIO, "pidpath.Poll", err, "reopening replaced catalog %s", c.dbPath)
	}
	dv, seq, err := prime(ctx, lib)
	if err != nil {
		lib.Close()
		return err
	}
	c.libMu.Lock()
	if c.libClosed {
		c.libMu.Unlock()
		lib.Close()
		return nil
	}
	old := c.ownedLib
	c.lib, c.ownedLib = lib, lib
	c.libMu.Unlock()
	if old != nil {
		old.Close()
	}
	c.mu.Lock()
	c.invalGen++
	c.dropAllLocked()
	c.sinceSeq, c.dataVer, c.replaced = seq, dv, nil
	c.mu.Unlock()
	c.log.Info("catalog file was replaced; reopened it", "path", c.dbPath)
	return nil
}

// invalidate drops the cache entries a batch of change rows names and reports how
// many it dropped. Item rows carry the item PID directly; file rows (how renames and
// moves surface) map back through byFile. A library row is the third rename signal:
// a whole-library relocate rewrites every file.path under the library but emits one
// library delta rather than a per-file delta for each (the per-file churn on a bulk
// move is exactly what the single delta avoids). It drops every cached location on any
// library row rather than only the ones under that root: a Location does carry the
// library pid, so a narrower sweep is possible, but library rows are rare (a root
// added, relocated, or its policy changed) and the full flush costs a handful of
// re-queries, never steady-state churn. Every other entity type (albums, playlists,
// play state) is noise to a location cache.
func (c *Cache) invalidate(rows []model.Change) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	dropped := 0
	for _, ch := range rows {
		switch ch.EntityType {
		case "item":
			c.invalGen++
			dropped += c.dropLocked(ch.EntityPID)
		case "file":
			c.invalGen++
			for itemPID := range c.byFile[ch.EntityPID] {
				dropped += c.dropLocked(itemPID)
			}
		case "library", model.ChangeCatalog:
			c.invalGen++
			dropped += c.dropAllLocked()
		}
	}
	return dropped
}

// dropAllLocked clears every cached location, returning how many it dropped. It
// is the response to a library-level change (a relocate mass-rewrites paths).
func (c *Cache) dropAllLocked() int {
	n := len(c.entries)
	if n == 0 {
		return 0
	}
	c.entries = make(map[model.PID]*entry)
	c.byFile = make(map[model.PID]map[model.PID]struct{})
	return n
}

// generation snapshots the invalidation counter for a store that follows an unlocked
// catalog lookup.
func (c *Cache) generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.invalGen
}

// replacedErr is the error a replaced catalog file left the cache with, or nil.
func (c *Cache) replacedErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.replaced
}

func (c *Cache) cached(pid model.PID) (Location, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[pid]
	if !ok {
		return Location{}, false
	}
	c.clock++
	e.used = c.clock
	return e.loc, true
}

// store caches a resolved location. gen is the invalidation snapshot taken before
// the catalog lookup that produced it; a lookup raced by newer item/file change rows
// is not cached (its invalidating rows are already consumed, so a stale insert would
// survive until the next change).
func (c *Cache) store(pid model.PID, loc Location, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.invalGen != gen {
		return
	}
	if _, exists := c.entries[pid]; !exists && len(c.entries) >= maxEntries {
		c.evictOldestLocked()
	}
	c.insertLocked(pid, loc)
}

// batchLoc is one batch-resolved location bound for storeBatch. A slice of these
// rather than a map keeps the insertion order the catalog returned, so which
// entries land when a batch straddles capacity is deterministic.
type batchLoc struct {
	pid model.PID
	loc Location
}

// storeBatch caches a batch of resolved locations under the same invalidation
// discipline as store, holding the lock and checking the generation once for the
// whole batch: a raced batch caches nothing, rather than the prefix inserted
// before the racing row landed. It never evicts: at capacity an uncached entry
// is simply skipped, because a bulk sweep (a UI hydrating thousands of rows)
// must not flush the warm working set a consumer is actively serving from. The
// results were still returned to the caller, and a pid that stays hot re-enters
// through Locate.
func (c *Cache) storeBatch(batch []batchLoc, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.invalGen != gen {
		return
	}
	for _, e := range batch {
		if _, exists := c.entries[e.pid]; !exists && len(c.entries) >= maxEntries {
			continue
		}
		c.insertLocked(e.pid, e.loc)
	}
}

// insertLocked places one resolved location, maintaining the byFile reverse
// index on both the outgoing entry (a re-resolve may name a new file) and the
// incoming one.
func (c *Cache) insertLocked(pid model.PID, loc Location) {
	if old := c.entries[pid]; old != nil {
		c.unindexLocked(old.loc.FilePID, pid)
	}
	c.clock++
	c.entries[pid] = &entry{loc: loc, used: c.clock}
	if loc.FilePID != "" {
		items, ok := c.byFile[loc.FilePID]
		if !ok {
			items = make(map[model.PID]struct{}, 1)
			c.byFile[loc.FilePID] = items
		}
		items[pid] = struct{}{}
	}
}

// unindexLocked removes one item from a file's reverse index, deleting the set when
// it empties.
func (c *Cache) unindexLocked(filePID, pid model.PID) {
	items, ok := c.byFile[filePID]
	if !ok {
		return
	}
	delete(items, pid)
	if len(items) == 0 {
		delete(c.byFile, filePID)
	}
}

func (c *Cache) drop(pid model.PID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropLocked(pid)
}

func (c *Cache) dropLocked(pid model.PID) int {
	e, ok := c.entries[pid]
	if !ok {
		return 0
	}
	delete(c.entries, pid)
	c.unindexLocked(e.loc.FilePID, pid)
	return 1
}

// evictOldestLocked is the cache bound: linear oldest-out, run only on insert at
// capacity, over entries that are three paths, two PIDs, and three ints each.
func (c *Cache) evictOldestLocked() {
	var oldest model.PID
	minUsed := int64(math.MaxInt64)
	for pid, e := range c.entries {
		if e.used < minUsed {
			minUsed, oldest = e.used, pid
		}
	}
	if oldest != "" {
		c.dropLocked(oldest)
	}
}

// pollLoop ticks Poll until Close. Failures keep serving cached locations (the
// consumer's own byte identity still guards content changes) and log once per
// outage, not once per tick; the outage flag is goroutine-local, no lock.
func (c *Cache) pollLoop(interval time.Duration) {
	defer close(c.pollDone)
	t := time.NewTicker(interval)
	defer t.Stop()
	down := false
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(c.queryCtx, queryTimeout)
			err := c.Poll(ctx)
			cancel()
			switch {
			case err != nil && !down && c.replacedErr() == nil:
				// A replaced catalog file refuses lookups and was logged where it was found.
				c.log.Warn("catalog poll failing; serving cached locations", "err", err)
			case err == nil && down:
				c.log.Info("catalog poll recovered")
			}
			down = err != nil
		}
	}
}

// Close aborts in-flight catalog queries, stops the poll loop, and releases the
// library only if this package opened it. Idempotent.
func (c *Cache) Close() error {
	c.closed.Do(func() {
		c.stopQueries()
		if c.stop != nil {
			close(c.stop)
			<-c.pollDone
		}
		c.libMu.Lock()
		owned := c.ownedLib
		c.libClosed = true
		c.libMu.Unlock()
		if owned != nil {
			c.closeErr = owned.Close()
		}
	})
	return c.closeErr
}
