package waxbin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/colespringer/waxbin/analyze"
	"github.com/colespringer/waxbin/audit"
	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/decode"
	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/fingerprint"
	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/caps"
	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/jobs"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/organize"
	"github.com/colespringer/waxbin/playback"
	"github.com/colespringer/waxbin/playlist"
	"github.com/colespringer/waxbin/podcast"
	"github.com/colespringer/waxbin/port"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/trash"
	"github.com/colespringer/waxbin/watch"
	"github.com/colespringer/waxbin/waxerr"
)

// The SQLite store implements the enrichment persistence port. Asserted here so a
// port/store drift is a compile error at the wiring seam.
var _ enrich.Store = (*sqlite.Store)(nil)

// The SQLite store also implements the audit persistence port.
var _ audit.Store = (*sqlite.Store)(nil)

// enrichConfig converts the config-only EnrichConfig into the enrich package's
// Config, resolving the cover-art and lyrics defaults (each on unless explicitly
// disabled) and attaching any injected providers and the hook that orders them. The
// injected providers outrank the key-free built-ins for a value conflict unless the
// hook reorders them.
//
// The retry window is resolved the same way: unset means 30 days, and anything not
// positive means never. The default lives here rather than in enrich.Config so an
// embedder building that struct itself keeps the old behaviour, which is where
// FetchCoverArt puts its default too.
func enrichConfig(c config.EnrichConfig, providers []enrich.Provider, list func([]enrich.Provider) []enrich.Provider) enrich.Config {
	retryMisses := 30 * 24 * time.Hour
	if d := c.RetryMissesAfterDays; d != nil {
		retryMisses = 0
		if *d > 0 {
			retryMisses = time.Duration(*d) * 24 * time.Hour
		}
	}
	return enrich.Config{
		Contact:              c.Contact,
		UserAgent:            c.UserAgent,
		AcoustIDKey:          c.AcoustIDKey,
		FetchCoverArt:        c.CoverArt == nil || *c.CoverArt,
		FetchLyrics:          c.Lyrics == nil || *c.Lyrics,
		FetchCommunityGenres: c.CommunityGenres == nil || *c.CommunityGenres,
		MatchReleases:        c.MatchReleases == nil || *c.MatchReleases,
		RetryMissesAfter:     retryMisses,
		Providers:            providers,
		ProviderList:         list,
		BlockPrivateIPs:      c.BlockPrivateIPs,
		Timeout:              time.Duration(c.TimeoutSeconds) * time.Second,
		MusicBrainzBaseURL:   c.MusicBrainzBaseURL,
		CoverArtBaseURL:      c.CoverArtBaseURL,
		AcoustIDBaseURL:      c.AcoustIDBaseURL,
		ListenBrainzBaseURL:  c.ListenBrainzBaseURL,
		LRCLibBaseURL:        c.LRCLibBaseURL,
	}
}

// Library is the public handle to a WaxBin catalog. It is safe for concurrent
// use. A read-only Library refuses mutating operations.
type Library struct {
	store     *sqlite.Store
	jobs      *jobs.Manager
	scanner   *scan.Scanner
	organizer *organize.Organizer
	trasher   *trash.Service
	importer  *inbox.Service
	analyzer  *analyze.Analyzer
	playback  *playback.Service
	playlists *playlist.Service
	podcasts  *podcast.Service
	enricher  *enrich.Service
	auditor   *audit.Auditor
	decoder   *decode.Engine
	log       *slog.Logger
	opts      Options

	// enrichExclude is the library's enrichment exclusion, parsed from
	// Options.Enrichment.Exclude at Open; nil when it has none.
	enrichExclude *query.Query

	// jobsWG tracks in-flight asynchronous (server-run) jobs started via startJob, so
	// Close drains them against the still-open store instead of tearing it down mid-job.
	// jobsMu orders each start against Close: a job counts in jobsWG before Close sets
	// jobsClosed, or it is refused, so the drain cannot miss one. life ends when Close
	// begins, and each of those jobs with it.
	jobsMu     sync.Mutex
	jobsClosed bool
	jobsWG     sync.WaitGroup
	life       context.Context
	endLife    context.CancelFunc

	// rootMu serializes runtime root-set mutations (AddRoot, RelocateRoot, RemoveRoot) so
	// each validates against the registered set and writes its row atomically. Without
	// it, two concurrent proxy connections could each validate before the other's row
	// lands and both commit overlapping roots, the state Open's validation forbids.
	// SetProfiles holds it too, so a root cannot be added under a profile being removed.
	// It also guards opts.Roots, which a forced RemoveRoot trims and RelocateRoot moves,
	// and removing, the libraries a RemoveRoot is taking out, by pid.
	rootMu   sync.Mutex
	removing map[model.PID]*model.Library

	// profileMu guards profiles, which SetProfiles replaces; read it through profileSet.
	profileMu sync.RWMutex
	profiles  *organize.ProfileSet

	// reopenMu serializes Reopen. reopenOwed marks a reopen whose last steps failed
	// after the store came back, which the next Reopen or hand-off finishes, and
	// reopenReplaced carries what that reopen found. reopenMu guards both.
	reopenMu       sync.Mutex
	reopenOwed     bool
	reopenReplaced bool

	// kindCheckpointEvery and kindCheckpointAfter override a kind change's checkpoint
	// cadence when set (kindCheckpointEvery, kindCheckpointAfter in kind.go).
	kindCheckpointEvery int
	kindCheckpointAfter time.Duration

	// roots checks the roots AddRoot, RelocateRoot and MarkMissing stat, bounded in time;
	// its zero value is the plain bounded stat.
	roots fsx.RootChecker

	// fpcalc is the fpcalc binary this catalog runs, resolved at Open ("" for none), and
	// fpcalcErr why a configured one is not usable, which the analyze pass refuses on.
	fpcalc    string
	fpcalcErr error

	// scanned holds when each library's last whole scan that reached its root began and
	// ended (Scanned).
	scannedMu sync.Mutex
	scanned   map[model.PID]scanSpan

	// watches holds the watches running (Watch), each told what the scans run here find of
	// its roots (tellWatches).
	watchesMu sync.Mutex
	watches   map[*watchEngine]*watch.Watcher
}

// Open opens (creating if needed) the catalog and wires the subsystems. A
// read-write open acquires the write lock, migrates, reclaims orphaned jobs, and
// ensures the configured roots; a read-only open does none of those.
func Open(ctx context.Context, opts Options) (*Library, error) {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	owner := opts.WriteOwner
	if owner == "" {
		owner = defaultOwner()
	}

	// Validate and normalize the roots, the inbox and the podcast dir here so embedders
	// get the same isolation as the CLI. Overlapping roots could otherwise let organize
	// move files from an in-place library, a root inside the podcast dir would scan the
	// downloads as music, and two spellings of one podcast dir would make two libraries.
	// A path that reaches another's folder through a link, or a configured root that
	// overlaps a library stored at runtime, is the same overlap, judged once the catalog
	// is open (checkConfiguredRoots). Validate cleans in place, so it works on copies of
	// the caller's slices.
	cfg := &config.Config{DBPath: opts.DBPath, Roots: slices.Clone(opts.Roots), Inbox: slices.Clone(opts.Inbox),
		Podcasts: opts.Podcasts}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	opts.DBPath, opts.Roots, opts.Inbox, opts.Podcasts.Dir = cfg.DBPath, cfg.Roots, cfg.Inbox, cfg.Podcasts.Dir
	profiles, err := organize.NewProfileSet(toOrganizeProfiles(opts.Profiles))
	if err != nil {
		return nil, err
	}
	for _, r := range opts.Roots {
		if err := knownProfile(profiles, "waxbin.Open", r.Path, r.Mode, r.Profile); err != nil {
			return nil, err
		}
	}
	enrichExclude, err := parseEnrichExclusion(opts.Enrichment.Exclude)
	if err != nil {
		return nil, err
	}
	// A configured fpcalc that is not there leaves the catalog usable; the analyze pass
	// refuses until it is, since without it the fingerprints would change algorithm.
	fpcalc, fpcalcErr := caps.Resolve(opts.FpcalcPath)
	if fpcalcErr != nil {
		log.Warn("the configured fpcalc is not usable; analyze refuses until it is", "err", fpcalcErr)
	}

	st, err := sqlite.Open(ctx, sqlite.OpenOptions{
		Path:               opts.DBPath,
		ReadOnly:           opts.ReadOnly,
		AllowStaleBaseline: opts.AllowStaleBaseline,

		Owner:         owner,
		IPCSocket:     opts.IPCSocket,
		Logger:        log,
		SecretCipher:  opts.SecretCipher,
		SecretKeyID:   opts.SecretKeyID,
		BusyTimeoutMS: opts.BusyTimeoutMS,
		CacheSizeKB:   opts.CacheSizeKB,
		MmapSizeBytes: opts.MmapSizeBytes,
		ReadPoolSize:  opts.ReadPoolSize,
	})
	if err != nil {
		return nil, err
	}

	decoder := decode.New(log)
	ec := enrichConfig(opts.Enrichment, opts.EnrichmentProviders, opts.EnrichmentProviderList)
	ec.FpcalcPath = fpcalc
	ec.Pace = opts.EnrichmentPace
	l := &Library{
		store:     st,
		jobs:      jobs.NewManager(st, owner, log),
		scanner:   scan.New(st, meta.NewReader(), log),
		organizer: organize.New(st, meta.NewWriter(), log),
		profiles:  profiles,
		trasher:   trash.New(st, log),
		analyzer:  analyze.New(st, decoder, fpcalc, log),
		playback:  playback.New(st),
		playlists: playlist.New(st),
		enricher:  enrich.New(st, ec, log),
		decoder:   decoder,
		log:       log,
		opts:      opts,
		fpcalc:    fpcalc,
		fpcalcErr: fpcalcErr,

		enrichExclude: enrichExclude,
	}
	l.life, l.endLife = context.WithCancel(context.Background())
	// The importer catalogs each placed file through the scanner, so it is wired
	// after the struct is built and shares that scanner.
	l.importer = inbox.New(st, meta.NewReader(), l.scanner, log)

	// The podcast service takes a lease adapter closing over l, so it is wired after
	// the struct too.
	l.podcasts = podcast.New(st, meta.NewReader(), podcast.Config{
		Dir:               opts.Podcasts.Dir,
		UserAgent:         opts.Podcasts.UserAgent,
		BlockPrivateIPs:   opts.Podcasts.BlockPrivateIPs,
		Timeout:           time.Duration(opts.Podcasts.TimeoutSeconds) * time.Second,
		MaxFeedBytes:      opts.Podcasts.MaxFeedBytes,
		MaxEnclosureBytes: opts.Podcasts.MaxEnclosureBytes,
		ReserveBytes:      opts.FreeSpaceReserveBytes,
		DefaultRetention:  opts.Podcasts.DefaultRetention,
		Providers:         opts.SourceProviders,
		EnclosurePace:     opts.EnclosurePace,
		Leaser:            fsLeaser{lib: l},
	}, log)

	// The auditor's integrity check re-hashes files (identity.ContentHash); its
	// corrupt-audio check reads essence through the probe below.
	l.auditor = audit.New(st, identity.ContentHash, auditProbe(meta.NewReader(), decoder), log)

	if !opts.ReadOnly {
		if err := l.checkConfiguredRoots(ctx); err != nil {
			l.endLife()
			_ = st.Close()
			return nil, err
		}
		if err := l.ensureRoots(ctx); err != nil {
			l.endLife()
			_ = st.Close()
			return nil, err
		}
		l.ensurePodcastLibrary(ctx)
		l.warnUnknownProfiles(ctx)
		l.completeCutOffWork(ctx)
	}
	return l, nil
}

// completeCutOffWork completes what a crash cut off that the store cannot settle itself: the
// imports it left running (completeCutOffImports), and the reports of the jobs the store
// reclaimed as crashed that can be completed from what the catalog recorded
// (completeCutOffKindChanges). A failure only warns: what is left stays as it was recorded,
// and the next open tries again.
func (l *Library) completeCutOffWork(ctx context.Context) {
	if err := l.completeCutOffImports(ctx); err != nil {
		l.log.Warn("could not finish an import a crash cut off", "err", err)
	}
	if err := l.completeCutOffKindChanges(ctx); err != nil {
		l.log.Warn("could not complete the report of a kind change a crash cut off", "err", err)
	}
}

// knownProfile refuses a managed root whose profile the set does not define. Only
// organize and import lay files out by profile, and both act on managed roots alone,
// so an in-place or podcast root's profile is never checked.
func knownProfile(set *organize.ProfileSet, op, root string, mode model.Mode, profile string) error {
	if mode != model.ModeManaged {
		return nil
	}
	if _, err := set.ByName(profile); err != nil {
		return waxerr.New(waxerr.CodeInvalid, op, "root "+root+": no such organization profile: "+profile)
	}
	return nil
}

// ProfilesFor lists the organization profiles a Library opened with defs would use,
// the built-ins plus defs, sorted by name, without opening a catalog.
func ProfilesFor(defs []config.ProfileDef) ([]organize.Profile, error) {
	set, err := organize.NewProfileSet(toOrganizeProfiles(defs))
	if err != nil {
		return nil, err
	}
	return set.All(), nil
}

// warnUnknownProfiles logs each stored root whose profile the set does not define. The
// configured roots were refused at Open already; a stored one cannot be, since fixing
// it takes an open catalog, and organize and import through it refuse until it is.
func (l *Library) warnUnknownProfiles(ctx context.Context) {
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		l.log.Warn("checking library profiles", "err", err)
		return
	}
	set := l.profileSet()
	for _, lib := range libs {
		if knownProfile(set, "", lib.DisplayRoot, lib.Mode, lib.Profile) != nil {
			l.log.Warn("library names an organization profile that is not defined; organize and import through it refuse until it is",
				"library", lib.PID, "root", lib.DisplayRoot, "profile", lib.Profile)
		}
	}
}

// profileSet returns the organization profiles in effect.
func (l *Library) profileSet() *organize.ProfileSet {
	l.profileMu.RLock()
	defer l.profileMu.RUnlock()
	return l.profiles
}

// libraryProfile resolves the profile lib lays out under: override when one is named,
// else the library's own. A library naming a profile the set lacks is CodeInvalid,
// naming both, rather than laid out under some other profile.
func libraryProfile(set *organize.ProfileSet, op string, lib *model.Library, override string) (organize.Profile, error) {
	if override != "" {
		return set.ByName(override)
	}
	p, err := set.ByName(lib.Profile)
	if err != nil {
		return organize.Profile{}, waxerr.New(waxerr.CodeInvalid, op, fmt.Sprintf(
			"library %s (%s) names organization profile %q, which is not defined", lib.PID, lib.DisplayRoot, lib.Profile))
	}
	return p, nil
}

// auditProbe builds the auditor's corrupt-audio probe: a WaxLabel parse, then a
// decode of whatever the decoder can open.
//
// The parse on its own is a blind spot. It reads headers and tag blocks, so a
// bit-rotted WavPack block or a Monkey's Audio frame cut short sails through it, and
// it used to decode only a container it had no parser for, a set WaxLabel 1.6 emptied.
// Decoding is the only read that fails on damage inside the audio, and --integrity
// promises exactly that read of every file. It is not free: the integrity pass
// already streamed the file to re-hash it, and on anything larger than the page cache
// this decode streams it again. The parse in between skips the essence hash, so the
// file is read twice rather than three times. Every error is treated as a finding,
// whatever its code: damaged bytes come back CodeInvalid and an unreadable source
// CodeIO, and a file the auditor cannot read is worth naming either way. A file
// neither reader can open at all is not evidence of damage, so ErrUnsupported passes.
//
// A parse that succeeds but reports the audio truncated fails the probe too, since
// the decoder tolerates a tail the container's own header says is short. Damage the
// decode did tolerate is returned rather than raised: the file plays, and the
// auditor reports it at warn, in the words the analyze pass would store for it.
func auditProbe(r meta.Inspector, eng *decode.Engine) audit.AudioProbe {
	return func(ctx context.Context, p string) (string, error) {
		fm, err := r.Inspect(ctx, p)
		if err != nil {
			return "", err
		}
		for _, d := range fm.Diagnostics {
			if d.Code == model.DiagCorruptAudio && d.Severity == model.SeverityError {
				return "", waxerr.New(waxerr.CodeInvalid, "audit probe", d.Detail)
			}
		}
		m, err := eng.Measure(ctx, p, nil)
		if err != nil {
			if errors.Is(err, decode.ErrUnsupported) {
				return "", nil
			}
			return "", err
		}
		return m.DamageDetail(), nil
	}
}

// Close flushes buffered playback progress, then releases the catalog and write lock.
// The flush is best effort, since a flush error should not block release, and a
// read-only handle skips it.
//
// It first cancels any in-flight server-run jobs and waits for them to finalize against
// the still-open store; otherwise a shutdown mid-scan leaves a job row stuck "running",
// reclaimed as crashed only on a later open. A job started once Close has begun is
// refused. A job running in a caller's own call is the caller's to end.
func (l *Library) Close() error {
	l.jobsMu.Lock()
	l.jobsClosed = true
	l.jobsMu.Unlock()
	l.endLife()
	l.jobsWG.Wait()
	l.jobs.Flush(context.Background())
	if l.playback != nil && !l.ReadOnly() {
		_ = l.playback.Flush(context.Background())
	}
	return l.store.Close()
}

// ReadOnly reports whether the library was opened read-only.
func (l *Library) ReadOnly() bool { return l.store.ReadOnly() }

// checkConfiguredRoots refuses, at a read-write open, a configured root, inbox folder or
// podcast dir that reaches another's folder through a link, and a configured root that
// overlaps a library registered at runtime and stored, as spelled or through a link,
// naming both: the configuration or the stored library has to change. A configured root
// that is a stored row is that row. The paths are resolved together, bounded like a root
// check, so a mount that does not answer in time is compared as spelled; a read-only open
// registers no root and can neither scan nor organize, so it skips this and pays no stat
// of the roots, as does an open with one path, which overlaps nothing.
func (l *Library) checkConfiguredRoots(ctx context.Context) error {
	const op = "waxbin.Open"
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return err
	}
	cfg := &config.Config{Roots: l.opts.Roots, Inbox: l.opts.Inbox, Podcasts: l.opts.Podcasts}
	paths := cfg.Paths()
	var stored []*model.Library
	for _, lib := range libs {
		if lib.Mode != model.ModePodcast {
			stored = append(stored, lib)
			paths = append(paths, string(lib.Root))
		}
	}
	if len(paths) < 2 {
		return nil
	}
	resolved := fillResolved(map[string]string{}, paths, l.roots.ResolveAll(ctx, paths))
	if err := ctx.Err(); err != nil {
		return waxerr.FromContext(op, err, waxerr.CodeIO)
	}
	if err := cfg.OverlapThroughLinks(resolved, ""); err != nil {
		return err
	}
	for _, r := range l.opts.Roots {
		for _, lib := range stored {
			root := string(lib.Root)
			if pathx.SamePath(root, r.Path) {
				continue
			}
			format := "configured root %q overlaps library " + string(lib.PID) + " at %q"
			if pathx.Overlap(root, r.Path) {
				return waxerr.New(waxerr.CodeInvalid, op, fmt.Sprintf(format, r.Path, root)+
					"; take it out of the configuration, or relocate or remove the library")
			}
			if err := config.LinkedOverlap(resolved, format, r.Path, root); err != nil {
				return err
			}
		}
	}
	return nil
}

// ensureRoots registers the configured roots, under rootMu since RemoveRoot and
// RelocateRoot change them.
func (l *Library) ensureRoots(ctx context.Context) error {
	l.rootMu.Lock()
	defer l.rootMu.Unlock()
	for _, r := range l.opts.Roots {
		if _, err := l.store.EnsureLibrary(ctx, &model.Library{
			Root:        []byte(r.Path),
			DisplayRoot: r.Path,
			Mode:        r.Mode,
			Media:       r.Media,
			Profile:     r.Profile,
		}); err != nil {
			return err
		}
	}
	return nil
}

// ensurePodcastLibrary creates the internal podcast library when a podcast dir is
// configured, so it exists before the first download. One it cannot make, a dir that
// nests with a stored root among them, is warned of and left for the downloads to
// refuse: failing here would refuse every read-write open, the one that removes that
// root included, and every later hand-off.
func (l *Library) ensurePodcastLibrary(ctx context.Context) {
	if l.opts.Podcasts.Dir == "" {
		return
	}
	if _, err := l.podcasts.EnsureLibrary(ctx); err != nil {
		l.log.Warn("the podcast library could not be made", "dir", l.opts.Podcasts.Dir, "err", err)
	}
}

// PodcastLibrary returns the internal library podcast downloads land in, the one at
// Options.Podcasts.Dir, which a read-write Open creates. A read-only open finds it by
// its mode and directory. It is CodeNotFound when no podcast dir is configured or no
// podcast library is at it.
func (l *Library) PodcastLibrary(ctx context.Context) (*model.Library, error) {
	const op = "Library.PodcastLibrary"
	dir := l.opts.Podcasts.Dir
	if dir == "" {
		return nil, waxerr.New(waxerr.CodeNotFound, op, "no podcast download directory is configured")
	}
	lib, err := l.store.LibraryByRoot(ctx, []byte(dir))
	switch {
	case waxerr.Is(err, waxerr.CodeNotFound), err == nil && lib.Mode != model.ModePodcast:
		return nil, waxerr.New(waxerr.CodeNotFound, op, "no podcast library at "+dir)
	case err != nil:
		return nil, err
	}
	return lib, nil
}

// Libraries lists registered library roots.
func (l *Library) Libraries(ctx context.Context) ([]*model.Library, error) {
	return l.store.Libraries(ctx)
}

// LibrarySizes returns how many files each library holds and how much disk they take, the
// podcast library included and one with no files as zeros, in the order Libraries lists them.
// It reads every file row, about half a second over 200,000 files, so a host that shows it
// often keeps the answer.
func (l *Library) LibrarySizes(ctx context.Context) ([]model.LibrarySize, error) {
	return l.store.LibrarySizes(ctx)
}

// SetLibraryReadOnly flags a library read-only or clears the flag (see
// model.Library.ReadOnly) and returns the library. A change appends a library delta;
// the internal podcast library is CodeInvalid.
func (l *Library) SetLibraryReadOnly(ctx context.Context, pid model.PID, readOnly bool) (*model.Library, error) {
	if l.ReadOnly() {
		return nil, waxerr.New(waxerr.CodeUnsupported, "Library.SetLibraryReadOnly", "flagging a library requires a read-write library")
	}
	return l.store.SetLibraryReadOnly(ctx, pid, readOnly)
}

// SetLibraryFolderFallback turns a library's folder fallback on or off (see
// model.Library.FolderFallback) and returns the library. Files already scanned take it
// on their next full read, which for an unchanged file is `scan --force`.
func (l *Library) SetLibraryFolderFallback(ctx context.Context, pid model.PID, on bool) (*model.Library, error) {
	if l.ReadOnly() {
		return nil, waxerr.New(waxerr.CodeUnsupported, "Library.SetLibraryFolderFallback", "setting a library flag requires a read-write library")
	}
	return l.store.SetLibraryFolderFallback(ctx, pid, on)
}

// readOnlyIDs returns the rowids of the libraries in libs flagged read-only.
func readOnlyIDs(libs []*model.Library) map[int64]bool {
	out := map[int64]bool{}
	for _, lib := range libs {
		if lib.ReadOnly {
			out[lib.ID] = true
		}
	}
	return out
}

// RootOption tunes AddRoot and RelocateRoot.
type RootOption func(*rootOptions)

type rootOptions struct{ allowAbsent bool }

// AllowAbsent lets AddRoot register, or RelocateRoot move a library to, a root whose
// folder does not exist yet, such as a drive or volume mounted later, or whose stat does
// not answer within fsx.RootCheckTimeout (5 s). A scan of it reports the root unreachable
// until the folder is there.
func AllowAbsent() RootOption { return func(o *rootOptions) { o.allowAbsent = true } }

// AddRoot registers a library root at runtime, without reopening the Library. The
// spec is validated against every root already registered exactly as Open validates
// the configured set, then upserted: a new path emits a `library` create delta, and
// re-adding an existing path refreshes its mode/media/profile under the same pid.
// Spec defaults match config loading (in-place, mixed, waxbin-native).
//
// Unlike a configured root, which Open resolves against the working directory, the path
// must be absolute, and it must be a folder a scan can walk, or a link to one, which is
// stored as typed and walked as the folder it reaches: a file is refused, and so is a
// path that does not exist unless AllowAbsent is passed. The stat is bounded, and one
// that does not answer in 5 s is CodeIO unless AllowAbsent is passed. A root that reaches
// another root's folder, an inbox folder or the podcast dir through a link is refused as
// the folder itself would be; that resolution is bounded the same way, and a path that
// does not answer in time is compared as spelled.
//
// The store is the single source of truth for roots, so scan, organize, and import
// pick the new root up immediately and the row survives a restart even if the embedder
// never adds it to its own configuration. A running Watch follows it within its root
// refresh.
func (l *Library) AddRoot(ctx context.Context, spec config.Root, opts ...RootOption) (*model.Library, error) {
	if l.ReadOnly() {
		return nil, waxerr.New(waxerr.CodeUnsupported, "Library.AddRoot", "adding a root requires a read-write library")
	}
	if strings.TrimSpace(spec.Path) != "" && !filepath.IsAbs(spec.Path) {
		return nil, waxerr.New(waxerr.CodeInvalid, "Library.AddRoot", "library root must be an absolute path: "+spec.Path)
	}
	var o rootOptions
	for _, opt := range opts {
		opt(&o)
	}
	// Stat the folder before taking rootMu, so a hung mount blocks no other root
	// mutation; its refusal is reported after the overlap checks, which say more.
	resolved, walkable := l.checkAndResolve(ctx, spec.Path, o.allowAbsent)
	// Hold rootMu across validate + upsert so a concurrent root mutation cannot
	// slip an overlapping row in between the two.
	l.rootMu.Lock()
	defer l.rootMu.Unlock()
	normalized, err := l.validateRootSet(ctx, "", spec, resolved)
	if err != nil {
		return nil, err
	}
	for _, lib := range l.removing {
		if pathx.SamePath(string(lib.Root), normalized.Path) {
			return nil, waxerr.New(waxerr.CodeConflict, "Library.AddRoot",
				"library "+string(lib.PID)+" at "+lib.DisplayRoot+" is being removed; add the root again once that is done")
		}
	}
	if err := knownProfile(l.profileSet(), "Library.AddRoot", normalized.Path, normalized.Mode, normalized.Profile); err != nil {
		return nil, err
	}
	if walkable != nil {
		return nil, walkable
	}
	return l.store.EnsureLibrary(ctx, &model.Library{
		Root:        []byte(normalized.Path),
		DisplayRoot: normalized.Path,
		Mode:        normalized.Mode,
		Media:       normalized.Media,
		Profile:     normalized.Profile,
	})
}

// RemoveRootOptions tunes RemoveRoot.
type RemoveRootOptions struct {
	// Force removes a root this Library was opened with (Options.Roots). Every open
	// registers those again, so the caller takes it out of its configuration as well;
	// this handle forgets it, so a reopen after a maintenance hand-off leaves it out.
	Force bool
}

// RemoveRoot takes a library out of the catalog without touching its files. Each file row
// under it is detached: an item with a copy in another library carries on from that copy,
// and an item left with no file is archived as root-removed with its pid, play state and
// playlist entries, so AddRoot of the same path and a scan re-link it. The library's trash
// journal goes too, its trashed files staying in the library's trash folder, which a scan
// never reads, so an item the trash had archived reads purge once none of its entries is
// left. The row is deleted with one library delta. A running Watch drops the root within
// its root refresh, and a Watch of this library alone stops.
//
// It runs as a "remove-root" job under the filesystem lease, so it is CodeConflict while a
// scan, organize, import or delete runs, and while it runs AddRoot of the same path is a
// conflict too. The internal podcast library is refused, and so is a root in Options.Roots
// unless opts.Force is set. StartRemoveRoot is the asynchronous variant a server exposes.
func (l *Library) RemoveRoot(ctx context.Context, libPID model.PID, opts RemoveRootOptions) (*model.RemoveRootReport, error) {
	const op = "Library.RemoveRoot"
	if err := l.checkRemoveRoot(ctx, op, libPID, opts.Force); err != nil {
		return nil, err
	}
	var rep *model.RemoveRootReport
	_, err := l.jobs.Run(ctx, removeRootSpec(libPID), func(jctx context.Context, h *jobs.Handle) error {
		var err error
		rep, err = l.removeRootWork(jctx, op, libPID, opts.Force, h)
		return err
	})
	return rep, err
}

// StartRemoveRoot submits RemoveRoot as a background job and returns its pid; the
// finished job's Result holds the model.RemoveRootReport as JSON. The request is checked
// before the job starts, so a refused one starts none.
func (l *Library) StartRemoveRoot(ctx context.Context, libPID model.PID, opts RemoveRootOptions) (model.PID, error) {
	const op = "waxbin.StartRemoveRoot"
	if err := l.checkRemoveRoot(ctx, op, libPID, opts.Force); err != nil {
		return "", err
	}
	return l.startJob(ctx, removeRootSpec(libPID), func(jctx context.Context, h *jobs.Handle) error {
		_, err := l.removeRootWork(jctx, op, libPID, opts.Force, h)
		return err
	})
}

func removeRootSpec(libPID model.PID) jobs.Spec {
	return jobs.Spec{Kind: "remove-root", Scope: fsMutateScope, TargetType: "library", TargetPID: libPID}
}

// checkRemoveRoot refuses a removal before its job starts, so a refusal leaves no failed
// job behind. The job checks again once it holds the lease.
func (l *Library) checkRemoveRoot(ctx context.Context, op string, libPID model.PID, force bool) error {
	if l.ReadOnly() {
		return waxerr.New(waxerr.CodeUnsupported, op, "removing a root requires a read-write library")
	}
	l.rootMu.Lock()
	defer l.rootMu.Unlock()
	_, err := l.removableRoot(ctx, op, libPID, force)
	return err
}

// removeRootWork removes the library inside its job. The library is marked as being
// removed while the batches run, off rootMu, so a root mutation waits on nothing a slow
// disk can hold up; a removal that finished drops a configured root from this handle.
// What the removal promoted is re-read however it ended, since each batch committed.
func (l *Library) removeRootWork(ctx context.Context, op string, libPID model.PID, force bool, h *jobs.Handle) (*model.RemoveRootReport, error) {
	lib, err := l.beginRemoval(ctx, op, libPID, force)
	if err != nil {
		return nil, err
	}
	rep, promoted, err := l.store.RemoveLibrary(ctx, libPID, func(done, total int) error {
		return h.Heartbeat(ctx, float64(done)/float64(max(total, 1)),
			"detached "+strconv.Itoa(done)+" of "+strconv.Itoa(total)+" files")
	})
	var removed *model.Library
	if err == nil {
		removed = lib
	}
	l.endRemoval(libPID, removed)
	l.rereadPromoted(context.WithoutCancel(ctx), promoted)
	if rep != nil {
		h.SetResult(l.jsonResult(rep))
	}
	return rep, err
}

// beginRemoval checks the library again under rootMu and marks it as being removed, which
// AddRoot reads.
func (l *Library) beginRemoval(ctx context.Context, op string, libPID model.PID, force bool) (*model.Library, error) {
	l.rootMu.Lock()
	defer l.rootMu.Unlock()
	lib, err := l.removableRoot(ctx, op, libPID, force)
	if err != nil {
		return nil, err
	}
	if l.removing == nil {
		l.removing = map[model.PID]*model.Library{}
	}
	l.removing[libPID] = lib
	return lib, nil
}

// endRemoval clears the mark, and for a library that is gone drops its root from the
// configured set.
func (l *Library) endRemoval(libPID model.PID, removed *model.Library) {
	l.rootMu.Lock()
	defer l.rootMu.Unlock()
	delete(l.removing, libPID)
	if removed != nil {
		l.opts.Roots = slices.DeleteFunc(slices.Clone(l.opts.Roots), func(c config.Root) bool {
			return pathx.SamePath(string(removed.Root), c.Path)
		})
	}
}

// removableRoot returns the library RemoveRoot may remove, or why not. The caller holds
// rootMu.
func (l *Library) removableRoot(ctx context.Context, op string, libPID model.PID, force bool) (*model.Library, error) {
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(libs, func(lib *model.Library) bool { return lib.PID == libPID })
	if i < 0 {
		return nil, waxerr.New(waxerr.CodeNotFound, op, "no such library: "+string(libPID))
	}
	lib := libs[i]
	if lib.Mode == model.ModePodcast {
		return nil, waxerr.New(waxerr.CodeInvalid, op,
			"the internal podcast library follows the podcasts dir config and cannot be removed")
	}
	if !force && slices.ContainsFunc(l.opts.Roots, func(c config.Root) bool { return pathx.SamePath(string(lib.Root), c.Path) }) {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "library root "+lib.DisplayRoot+
			" is in the configuration this catalog was opened with, which registers it again at every open;"+
			" take it out of the configuration, or pass force to remove it until then")
	}
	return lib, nil
}

// validateRootSet validates candidate against every registered root except the one
// the mutation lands on, reusing config.Validate so a runtime root mutation obeys the
// same rules as Open. The registered set comes from store.Libraries rather than
// l.opts.Roots, because the store is authoritative once AddRoot can grow it beyond
// the configured set. It returns the candidate normalized.
//
// The excluded row is replaceLibPID for a relocation, and the candidate's own path
// for an add (EnsureLibrary upserts by that key, so a re-add refreshes policy instead
// of colliding with itself). Not combined, deliberately: relocating onto another
// library's exact path is a genuine overlap and must keep that row in the set.
//
// The internal podcast library is not a config.Root, so it cannot ride in cfg.Roots.
// It is checked twice: config validation against cfg.Podcasts, and a direct overlap
// check against the podcast library row's stored root. The row is authoritative and
// covers what the configured dir does not, a process opened with Podcasts.Dir unset
// while a podcast row persists from a prior run.
func (l *Library) validateRootSet(ctx context.Context, replaceLibPID model.PID, candidate config.Root, resolved map[string]string) (config.Root, error) {
	const op = "Library.validateRootSet"
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return config.Root{}, err
	}
	// Registered rows hold Validate-normalized paths, so normalizing the
	// candidate the same way makes the replacement match exact.
	candidatePath := ""
	if replaceLibPID == "" && strings.TrimSpace(candidate.Path) != "" {
		if abs, err := filepath.Abs(candidate.Path); err == nil {
			candidatePath = filepath.Clean(abs)
		}
	}
	roots := make([]config.Root, 0, len(libs)+1)
	var podcastRoots []string
	for _, lib := range libs {
		if lib.Mode == model.ModePodcast {
			podcastRoots = append(podcastRoots, string(lib.Root))
			continue
		}
		if lib.PID == replaceLibPID {
			continue
		}
		// Fold, not byte-compare: the store matches a root the same way
		// (libraryByRootDB), so a re-cased `library add` has to recognize itself here
		// too or it reports "library roots overlap" against the row it would update.
		if candidatePath != "" && pathx.SamePath(string(lib.Root), candidatePath) {
			continue
		}
		roots = append(roots, config.Root{
			Path: string(lib.Root), Mode: lib.Mode, Media: lib.Media, Profile: lib.Profile,
		})
	}
	roots = append(roots, candidate)
	cfg := &config.Config{
		DBPath: l.opts.DBPath,
		Roots:  roots,
		// Copy: Validate normalizes slices in place, and opts must stay untouched.
		Inbox:    append([]string(nil), l.opts.Inbox...),
		Podcasts: l.opts.Podcasts,
	}
	if err := cfg.Validate(); err != nil {
		return config.Root{}, err
	}
	normalized := cfg.Roots[len(cfg.Roots)-1]
	// A path the caller's resolution (resolveRoots, off rootMu) did not cover, a root
	// registered since or the candidate spelled another way, is resolved here, bounded.
	var missing []string
	for _, p := range append(cfg.Paths(), podcastRoots...) {
		if _, ok := resolved[p]; !ok {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		resolved = fillResolved(resolved, missing, l.roots.ResolveAll(ctx, missing))
	}
	if err := cfg.OverlapThroughLinks(resolved, normalized.Path); err != nil {
		return config.Root{}, err
	}
	for _, pr := range podcastRoots {
		if pathx.Overlap(pr, normalized.Path) {
			return config.Root{}, waxerr.New(waxerr.CodeInvalid, op,
				"root "+normalized.Path+" overlaps the internal podcast library at "+pr)
		}
		podcast := &config.Config{Roots: []config.Root{normalized}, Podcasts: config.PodcastConfig{Dir: pr}}
		if err := podcast.OverlapThroughLinks(resolved, ""); err != nil {
			return config.Root{}, err
		}
	}
	return normalized, nil
}

// resolveRoots resolves, bounded, the paths validateRootSet compares through links:
// every registered root, the configured inbox folders and podcast dir, and extra. It
// runs off rootMu, so a mount that does not answer holds up no other root mutation. A
// path that does not resolve is mapped to itself and so compared as spelled.
func (l *Library) resolveRoots(ctx context.Context, extra ...string) map[string]string {
	var paths []string
	for _, p := range extra {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		paths = append(paths, filepath.Clean(p))
	}
	if libs, err := l.store.Libraries(ctx); err == nil {
		for _, lib := range libs {
			paths = append(paths, string(lib.Root))
		}
	}
	paths = append(paths, l.opts.Inbox...)
	if l.opts.Podcasts.Dir != "" {
		paths = append(paths, l.opts.Podcasts.Dir)
	}
	return fillResolved(map[string]string{}, paths, l.roots.ResolveAll(ctx, paths))
}

// fillResolved adds answers to resolved and maps each of paths it did not answer to
// itself.
func fillResolved(resolved map[string]string, paths []string, answers map[string]string) map[string]string {
	if resolved == nil {
		resolved = map[string]string{}
	}
	for _, p := range paths {
		if r, ok := answers[p]; ok {
			resolved[p] = r
		} else {
			resolved[p] = p
		}
	}
	return resolved
}

// Query runs a compiled selection and returns matching item views. A query that
// references a per-user field (starred, rating, play_count, played, finished,
// position_ms, last_played, and the rest) evaluates against userPID's play_state, where
// an empty userPID selects the default user. A query with no user-state field is not
// scoped by user.
//
// position_ms is the in-progress predicate: `position_ms gt 0` with `finished is 0` is
// "continue listening", and the only way to tell a started item from one merely opened.
// Browse the in-progress list for the ordered, paginated form.
func (l *Library) Query(ctx context.Context, q query.Query, userPID model.PID) ([]*model.ItemView, error) {
	return l.store.QueryItems(ctx, q, userPID)
}

// Count returns the number of items matching q. userPID scopes any per-user field
// the same way Query does.
func (l *Library) Count(ctx context.Context, q query.Query, userPID model.PID) (int, error) {
	return l.store.CountItems(ctx, q, userPID)
}

// RuleReadsUserState reports whether q reads per-user state in its filter or its sort, so
// that Query, Count and a smart playlist holding q answer differently from user to user;
// a host caching their results keys them by user only then. A rule that does not compile
// is refused with the compiler's error.
func (l *Library) RuleReadsUserState(q query.Query) (bool, error) {
	return l.store.QueryNeedsUser(q)
}

// Facet groups the items matching q by a dimension and counts each bucket. userPID
// scopes any per-user filter in q, and on a dimension read.GroupBy.UserScoped reports
// (GroupPlaylist alone) it also selects which buckets exist.
//
// order picks the bucket order (empty = collation order) and limit truncates the result
// (<= 0 = every bucket), which together give a top-N shelf. limit bounds only what is
// returned, not what is aggregated, so it is not a way to page a facet. Use EntityPage
// for an index over a large dimension.
func (l *Library) Facet(ctx context.Context, q query.Query, g read.GroupBy, order read.FacetOrder, limit int, userPID model.PID) (*read.FacetResult, error) {
	return l.store.Facet(ctx, q, g, order, limit, userPID)
}

// QueryPage returns one keyset-paginated, collation-correct window of items.
// Pass an empty cursor for the first page and the returned Next cursor for each
// subsequent page; pagination is stable under concurrent mutation. userPID scopes
// any per-user filter in q.
func (l *Library) QueryPage(ctx context.Context, q query.Query, cursor read.Cursor, limit int, desc bool, userPID model.PID) (*read.Page, error) {
	return l.store.QueryPage(ctx, q, cursor, limit, desc, userPID)
}

// Browse returns one keyset-paginated window for a discovery list such as newest,
// recently-added, most-played, random, by-year, or in-progress. Play-derived lists
// read opt.UserPID's play_state (empty selects the default user); by-year, by-genre,
// and random use opt.Year, opt.GenrePID, and opt.Seed. Pagination is stable under
// concurrent mutation.
//
// Most lists span every kind. The two that do not are counterparts, each ordering by
// something only its own kinds carry: newest covers tracks and books by release year,
// recent-episodes covers episodes by publication date. See read.DiscoveryList.Kinds
// to avoid offering a media-type filter a list cannot answer.
//
// opt.Query scopes any list to the items it matches, through the filter engine Query
// uses. The list owns the order, so the query's own sort/limit/offset are ignored.
func (l *Library) Browse(ctx context.Context, list read.DiscoveryList, opt read.BrowseOptions) (*read.Page, error) {
	return l.store.BrowsePage(ctx, list, opt)
}

// Search runs a grouped, BM25-ranked search across tracks, books and episodes
// (transcript-body hits rank below metadata hits) and the entities they belong to:
// artists and albums, authors, narrators and series, and podcasts, each also found by
// its own name. Field weighting puts title hits above artist and album hits.
// opt.MaxCandidates bounds how many matches are ranked, and opt.Libraries,
// opt.PrimaryLibraries, opt.States and opt.Podcasts scope the search; see
// read.SearchOptions for those contracts and read.SearchResult for the groups.
func (l *Library) Search(ctx context.Context, q string, opt read.SearchOptions) (*read.SearchResult, error) {
	return l.store.Search(ctx, q, opt)
}

// ResolveArt resolves artwork for an entity in one role (empty = front). The front
// cover walks the fallback chain (track -> album -> release_group -> artist -> genre,
// or episode -> podcast) to the first level that has one. Every other role (back,
// disc, booklet, background) resolves at the requested level only, since an
// ancestor's auxiliary image would be misleading, and a playlist has no ancestry at
// all. A non-positive size returns the stored image exactly; a positive one is rounded up
// to a ladder rung (art.Rung) and answered there, so the answer can be wider than the size
// asked for and the blob names the rung it was served at in Box. That rounding is what
// stops a client sizing to a layout box from minting a derivative per pixel width the box
// has ever had. The picture is one the caller can draw, fitted to a square box of the rung
// when the source is larger and re-encoded at its own size when the source already fits
// but is held in a format most clients cannot display. Either is generated once and
// cached, including across callers that ask for the same rung at the same moment.
// CodeNotFound means no consulted level has art in that role.
func (l *Library) ResolveArt(ctx context.Context, ref model.EntityRef, role model.ArtRole, size int) (*model.ArtBlob, error) {
	return l.store.ResolveArt(ctx, ref, role, size)
}

// ArtProvenance answers where an entity's art in one role came from without loading
// the picture, which is what a detail screen that draws a provenance mark actually
// needs. It resolves exactly as ResolveArt does and reports the level that answered,
// whether an album's answer was derived from a member track, and the stored source's
// address, format, dimensions, byte size and attribution.
//
// What it does not do: no thumbnail, and no bytes, so the dimensions are always the
// stored source's rather than any generated image's. There is no Locked either, because
// a lock belongs to the entity that was asked about and not to whichever chain level
// answered; read ArtLocked for that. CodeNotFound means the same thing it does for
// ResolveArt.
func (l *Library) ArtProvenance(ctx context.Context, ref model.EntityRef, role model.ArtRole) (*model.ArtProvenance, error) {
	return l.store.ArtProvenance(ctx, ref, role)
}

// ArtFronts answers, for each reference, the front cover it resolves to as ArtProvenance
// reports it, found by the same walk of the fallback chain without loading a picture:
// the SourceHash a ResolveArt of that reference carries, the chain level that answered,
// and whether that answer is an album's cover borrowed from a member track (Derived) or
// a picture standing in for a cover (Placeholder). A listing tells an entity's own cover
// from an inherited one, and a stand-in from a cover, without an ArtProvenance call per
// row. The hash is the version of an entity's cover, and a reference that resolves no
// cover, or names no entity, has no entry, which makes it the has-cover signal as well.
//
// A host puts the hash in the cover's URL and can then cache the response for good, on
// one condition. Nothing fetches by hash: ResolveArt answers with whatever the entity
// draws when it is asked, so a cover that changed between the listing and the fetch
// comes back under the old URL. The host compares ArtBlob.SourceHash with the hash the
// URL carries and gives the response the long lifetime only when they match.
//
// An entity card, a facet bucket, a search hit, a playlist and a podcast carry their
// hash already, as ArtHash, so this is the read for a listing's items (ItemView.ArtRef)
// and for the level behind any of them. The item view is read by far more than draws
// covers, and does not carry the hash. The change log names an entity when its own cover
// is written, an album when the cover it borrows from its tracks moves, and the albums
// and release groups that inherit a release group's or an artist's cover when that one
// changes. An item is not named for a cover it inherits, so a host refreshes the item
// covers under an entity the log names. The hash versions only the picture: Level,
// Derived and Placeholder can change while it stays the same, as when SetArtPlaceholder
// marks the picture, so a host reads them again whenever the log names the entity
// instead of keeping them under an unchanged hash.
//
// References of any mix of types go in one call, so one call answers a page, and
// entities that share a rung cost it once. The walk runs a statement per rung, so an
// answer is not one snapshot of the catalog, as a ResolveArt never was. An unknown
// entity type is CodeInvalid.
func (l *Library) ArtFronts(ctx context.Context, refs []model.EntityRef) (map[model.EntityRef]model.ArtFront, error) {
	return l.store.ArtFronts(ctx, refs)
}

// ArtRoles lists the artwork slots an entity holds at its own level (no chain
// fallback): each stored role with the source image's format, dimensions, and
// content hash.
//
// A Locked entry with an empty SourceHash is a lock with no artifact behind it, so
// check SourceHash before trying to fetch bytes. That is what a cleared and locked
// cover looks like, and reporting it is the only way that state is visible. An entity
// with no art returns an empty list only when it is also unlocked.
//
// Locked is the effective pin and RoleLocked the slot's own, so a per-role pin control
// reads RoleLocked to know whether unpinning that role would change anything.
func (l *Library) ArtRoles(ctx context.Context, ref model.EntityRef) ([]model.ArtRoleInfo, error) {
	return l.store.ArtRoles(ctx, ref)
}

// GCArt reclaims orphaned art: map rows whose entity is gone, then source images
// without live map references and their cached thumbnails. It returns the source
// and thumbnail counts removed. It is the repair for the orphan counts
// VerifyDerived reports.
func (l *Library) GCArt(ctx context.Context) (sources, thumbnails int, err error) {
	return l.store.GCArt(ctx)
}

// GCReservedTagProvenance deletes the custom-tag provenance rows whose key WaxBin has
// since reserved, returning how many went. A scan retires them for an item that carries
// custom tags, but not for one that carries none, so this is the repair for the count
// VerifyDerived reports.
func (l *Library) GCReservedTagProvenance(ctx context.Context) (int, error) {
	return l.store.GCReservedTagProvenance(ctx)
}

// GCStrandedTagKeys deletes the custom-tag rows and locks whose key the key rule no
// longer accepts, and the owed rows no write-back can pay, returning how many went. A scan
// keeps a locked one, since its value has no other home, so this is the repair for the
// count VerifyDerived reports.
func (l *Library) GCStrandedTagKeys(ctx context.Context) (int, error) {
	return l.store.GCStrandedTagKeys(ctx)
}

// GCStrandedAssignments deletes the book part assignments whose item is no book, returning
// how many went: the repair for the count VerifyDerived reports.
func (l *Library) GCStrandedAssignments(ctx context.Context) (int, error) {
	return l.store.GCStrandedAssignments(ctx)
}

// Lyrics returns an item's structured lyrics (synced timed lines and/or an
// unsynchronized block), or CodeNotFound when it has none. Lyrics come from a
// sibling .lrc sidecar or embedded USLT/SYLT tags, captured at scan time, from
// SetLyrics, or from a lyrics provider; Source says which, and the catalog row is
// authoritative for reads. Synced lines are in time order from every one of them. On a
// trimmed track they are on the clock it plays by and those outside the trim are left out
// (CodeNotFound where that is all there was), but for ones a provider found by name alone
// (Lyrics.ByName). FileLyrics has them all.
func (l *Library) Lyrics(ctx context.Context, pid model.PID) (*model.Lyrics, error) {
	return l.store.LyricsByItem(ctx, pid)
}

// FileLyrics is Lyrics timed by the whole file of a trimmed track, with the lines its trim leaves
// out: what an .lrc beside the file has to say. SetLyrics takes them back as they are.
func (l *Library) FileLyrics(ctx context.Context, pid model.PID) (*model.Lyrics, error) {
	return l.store.FileLyricsByItem(ctx, pid)
}

// Get returns a single item by public id.
func (l *Library) Get(ctx context.Context, pid model.PID) (*model.ItemView, error) {
	return l.store.ItemByPID(ctx, pid)
}

// File returns a backing file's identity and quality by its public id: size,
// mtime, content and essence hashes, the analyzed-essence stamp, and the audio
// quality fields (codec, bitrate, sample rate, bit depth), or CodeNotFound. It is
// the file-level companion to Get, so an embedder can pin an item's file identity
// without re-scanning.
func (l *Library) File(ctx context.Context, filePID model.PID) (*model.File, error) {
	return l.store.FileByPID(ctx, filePID)
}

// GetMany returns item views for the given pids in input order, skipping any pid
// with no matching item and collapsing a duplicate pid to its first position. An
// archived item's view says what archived it (ArchiveReason), which with
// RestorableTrash tells a delta consumer a deleted item from one a root removal took.
//
// It is not an atomic snapshot: a pid array longer than the internal batch size is
// read across several SELECTs, so a concurrent write between batches yields a mixed
// view. Fine for a UI list, not for a caller needing every pid at one instant.
func (l *Library) GetMany(ctx context.Context, pids []model.PID) ([]*model.ItemView, error) {
	return l.store.ItemsByPIDs(ctx, pids)
}

// ItemsByEssence returns every item backed by a file with the given audio essence
// hash. The hash survives a retag, which makes it the dedup oracle for "do I already
// hold this audio". A single-file CUE album returns one item per virtual track carved
// from the shared file. A clean miss is an empty slice, not an error.
func (l *Library) ItemsByEssence(ctx context.Context, essence string) ([]*model.ItemView, error) {
	return l.store.ItemsByEssence(ctx, essence)
}

// ItemsByContentHash returns every item backed by a file with the given
// whole-file content hash (identity.ContentHash, "sha256:" plus hex). Unlike
// the essence hash it changes on any byte change, tag writes included, which
// makes it the pre-transfer byte-identity probe: "do I already hold these
// exact bytes". Same result shape as ItemsByEssence.
func (l *Library) ItemsByContentHash(ctx context.Context, hash string) ([]*model.ItemView, error) {
	return l.store.ItemsByContentHash(ctx, hash)
}

// Book returns the full detail for an audiobook: subtitle, series placement,
// role-tagged contributors (author/narrator/...), backing parts in reading order,
// and chapters resolved to book-timeline offsets with the total duration.
// CodeInvalid when pid is not a book.
func (l *Library) Book(ctx context.Context, pid model.PID) (*model.BookDetail, error) {
	return l.store.BookByPID(ctx, pid)
}

// Chapters returns a book's chapters in book-timeline order. CodeInvalid when pid
// is not a book.
func (l *Library) Chapters(ctx context.Context, pid model.PID) ([]model.Chapter, error) {
	return l.store.Chapters(ctx, pid)
}

// CurrentChapter resolves the chapter a resume position is in: the last chapter starting
// at or before it, so a position in a gap between two chapters is in the one before it,
// and one before the first chapter is in the first. It returns nil when the book has no
// chapters.
func (l *Library) CurrentChapter(ctx context.Context, pid model.PID, positionMS int64) (*model.Chapter, error) {
	return l.store.CurrentChapter(ctx, pid, positionMS)
}

// BookResume returns a user's play state for a book together with the chapter their
// resume position is in (CurrentChapter), the chapter-level resume answer. An empty
// userPID selects the default user.
func (l *Library) BookResume(ctx context.Context, userPID, bookPID model.PID) (*model.PlayState, *model.Chapter, error) {
	st, err := l.playback.State(ctx, userPID, bookPID)
	if err != nil {
		return nil, nil, err
	}
	ch, err := l.store.CurrentChapter(ctx, bookPID, st.PositionMS)
	if err != nil {
		return nil, nil, err
	}
	return st, ch, nil
}

// BooksInSeries lists a series' books in sequence order (decimal/string aware).
func (l *Library) BooksInSeries(ctx context.Context, seriesPID model.PID) ([]*model.ItemView, error) {
	return l.store.BooksInSeries(ctx, seriesPID)
}

// EntityByPID returns the summary info for one shared entity (artist, release group,
// album, genre, or series): name, sort key, external identifiers, parent links,
// membership counts, the libraries its members' files live in, and the hash of the
// cover it resolves. It answers the pid a facet bucket or an item view hands out,
// without a facet scan. An unknown kind is CodeInvalid, an unknown pid CodeNotFound.
func (l *Library) EntityByPID(ctx context.Context, kind read.EntityKind, pid model.PID) (*read.EntityInfo, error) {
	return l.store.EntityByPID(ctx, kind, pid)
}

// EntityByPIDs is the batched form of EntityByPID: summary info for many entities of
// one kind keyed by pid, omitting unknown pids and collapsing a repeated one. It
// retires the per-hit cost when a consumer hydrates a page of entity pids. One kind per
// call, and a set larger than one internal chunk is not an atomic snapshot.
func (l *Library) EntityByPIDs(ctx context.Context, kind read.EntityKind, pids []model.PID) (map[model.PID]*read.EntityInfo, error) {
	return l.store.EntityByPIDs(ctx, kind, pids)
}

// FindAlbums returns the albums that answer to each of refs, in the order asked, as pids for
// EntityByPIDs: whether the catalog holds a release, in that edition or another, when all a host
// has is a MusicBrainz id or an album artist and a title. A ref can find several albums, those of
// a release group's editions or of one name in several folders, which come in the order they were
// cataloged, or none. An album whose tracks are all deleted is found too, its ItemCount saying so.
// A ref that asks in two ways at once, or by an id that is no UUID, is CodeInvalid.
func (l *Library) FindAlbums(ctx context.Context, refs []read.AlbumRef) ([][]model.PID, error) {
	return l.store.FindAlbums(ctx, refs)
}

// EntityPage enumerates one kind's entities in collation order, keyset-paginated: an
// empty cursor for the first page, the returned Next for each one after. It is the
// alphabetical index a facet cannot be, since paging a facet would re-run the whole
// aggregation per page. See read.EntityPage for how its rollup-based counts differ from
// a facet's bucket counts, and for the artists it leaves out.
func (l *Library) EntityPage(ctx context.Context, kind read.EntityKind, cursor read.Cursor, limit int) (*read.EntityPage, error) {
	return l.store.EntityPage(ctx, kind, cursor, limit)
}

// Stats returns a library summary using the same Facet grouping as browse plus
// per-user playback state, leaving trashed items out of every figure. An empty userPID
// selects the default user; topN caps the ranked lists.
func (l *Library) Stats(ctx context.Context, userPID model.PID, topN int) (*read.Stats, error) {
	return l.store.Stats(ctx, userPID, topN)
}

// Changes returns change_log rows after seq. A seq the feed can no longer serve is
// CodeNotFound, so the consumer reloads in full and resumes from LatestChangeSeq: one
// past the head (the catalog was replaced under it by a restore or a rebuild through
// the maintenance hand-off) or behind the oldest row a prune left. A
// model.ChangeCatalog row signals a replaced catalog while the new log is at least as
// long as the cursor. A consumer placing items per library reads each row's LibraryPID
// rather than the item's, which may have moved again since the row was written.
func (l *Library) Changes(ctx context.Context, sinceSeq int64) ([]model.Change, error) {
	return l.store.ChangesSince(ctx, sinceSeq)
}

// LatestChangeSeq returns the sequence number at the tail of the change feed, so a
// consumer can find where the feed ends without pulling a page of changes. An empty
// feed is 0.
//
// Read it before a bootstrap read and resume from it afterwards, never the other way
// round. There is no atomic snapshot-plus-seq, so a seq taken after the read
// permanently drops everything committed during it, while one taken before merely
// redelivers those deltas. Same order-first contract as Subscribe.
func (l *Library) LatestChangeSeq(ctx context.Context) (int64, error) {
	return l.store.LatestChangeSeq(ctx)
}

// Subscribe registers an in-process listener for change_log rows after each
// mutating commit. The cancel func unsubscribes. Cross-process consumers should
// poll DataVersion and then call Changes. A subscription survives a maintenance
// hand-off: its reopen publishes the rows another process wrote while the Library
// was suspended, or, when the catalog was replaced, a model.ChangeCatalog row.
func (l *Library) Subscribe() (<-chan model.Change, func()) { return l.store.Subscribe() }

// DataVersion returns a counter that moves whenever another connection commits and
// whenever the Library reopens, so a consumer in another process polls it and pulls
// Changes when it moves. It is the store's own counter, not SQLite's data_version
// pragma, so compare values only for equality. A read-only Library whose catalog file
// was replaced by a restore returns CodeNotFound, since it can only read the old file;
// reopen it.
func (l *Library) DataVersion(ctx context.Context) (int64, error) {
	return l.store.DataVersion(ctx)
}

// Playback returns the playback-state service for progress, played status,
// ratings, stars, bookmarks, queue, and play sessions.
func (l *Library) Playback() *playback.Service { return l.playback }

// PlayStatesForItems returns every user's playback state for each of the given items,
// keyed by item pid and ordered by user pid. Untouched and unknown items are absent.
// It goes through the playback service, so this process's buffered resume positions
// are overlaid while another process sees flushed state only; see
// playback.Service.StatesForItems for the exact contract.
func (l *Library) PlayStatesForItems(ctx context.Context, itemPIDs []model.PID) (map[model.PID][]model.PlayState, error) {
	return l.playback.StatesForItems(ctx, itemPIDs)
}

// Playlists returns the playlist service for static and smart playlists plus
// M3U8 import/export.
func (l *Library) Playlists() *playlist.Service { return l.playlists }

// Podcasts returns the podcast service: subscribe/sync feeds, download episodes,
// store transcripts/artwork, OPML import/export, and retention.
func (l *Library) Podcasts() *podcast.Service { return l.podcasts }

// Users lists the playback users (the default first).
func (l *Library) Users(ctx context.Context) ([]*model.User, error) { return l.store.Users(ctx) }

// CreateUser adds a playback user.
func (l *Library) CreateUser(ctx context.Context, name string) (*model.User, error) {
	return l.store.CreateUser(ctx, name)
}

// DefaultUser returns the seeded default user.
func (l *Library) DefaultUser(ctx context.Context) (*model.User, error) {
	return l.store.DefaultUser(ctx)
}

// Jobs lists recent jobs, newest first.
func (l *Library) Jobs(ctx context.Context, limit int) ([]*model.Job, error) {
	return l.jobs.List(ctx, limit)
}

// OwnerInfo returns the current write-owner metadata from the lockfile.
func (l *Library) OwnerInfo() (sqlite.OwnerInfo, error) { return l.store.OwnerInfo() }

// ScanRequest selects what to scan.
type ScanRequest struct {
	LibraryPID model.PID // empty scans every library
	// SubPath, when set, scans that folder alone: a path under the library's root, or under
	// each library's with none named, or an absolute one, which with none named picks the
	// library whose root holds it. One in a folder every scan passes over (scan.PassedOver) is
	// refused.
	SubPath string
	// Force bypasses the incremental fast-path, re-hashing and re-parsing every file
	// even when its size and mtime are unchanged (repair, or after an essence bump).
	Force bool
	// AdoptStampedPIDs restores item PIDs from WAXBIN_ITEM_PID tags during a rebuild
	// (essence-first, adopted only when unambiguous). Off for a normal scan.
	AdoptStampedPIDs bool
	// ForceReconcile bypasses the survival-gate floor so a deliberate large deletion
	// is reconciled to missing (the recovery path). An explicit operator action; the
	// watcher never sets it.
	ForceReconcile bool
	// IgnoreLocks re-derives every field from disk even when the user locked it, so a
	// `scan --force --ignore-locks` discards curated edits. Off by default: a scan
	// (including --force) preserves locked fields, and write-back is what propagates a
	// DB edit back onto disk. A value enrichment filled, or a normalize pass respelled,
	// that the file says nothing about is kept either way.
	IgnoreLocks bool
	// ReResolve reads every file and resolves its artists, album, genres and a book's
	// author and series from its tags again (scan.Request.ReResolve), so unchanged files
	// land under the names they state, as after an unfold.
	ReResolve bool
}

// fsMutateScope is the shared lease scope held by every job that mutates files on
// disk (scan, organize, import, and trash moves), so at most one filesystem mutator
// runs at a time. Leases are per-scope, so separate scopes here would let a watch
// rescan race an in-flight organize. Read-only passes (analyze, enrich) keep their
// own scopes and can still overlap a scan.
//
// podcastFSScope is its sibling for the podcast download tree. They are separate
// because the trees are disjoint: nothing on fsMutateScope enters the podcast tree,
// so sharing one scope would only make the podcast verbs fail during a scan that
// cannot touch their files. ImportEpisodeFile spans both trees and takes both,
// fsMutateScope first (see fsLeaser.LeaseImport).
const (
	fsMutateScope  = model.FSMutateScope
	podcastFSScope = "podcast-fs"
)

// fsLeaser adapts the job manager to podcast.Leaser, so the podcast package can
// serialize its filesystem verbs without knowing about jobs or scopes.
type fsLeaser struct{ lib *Library }

// Lease takes the podcast scope with no job row. Retention is the tempting exception
// and is deliberately not one: the watch loop runs ApplyRetentionAll every tick, and
// jobs.Run's CreateJob writes a change_log delta, so a row there would advance the
// change feed once per tick on a catalog where nothing happened.
func (f fsLeaser) Lease(ctx context.Context, fn func(context.Context) error) error {
	return f.lib.jobs.RunLeased(ctx, podcastFSScope, fn)
}

func (f fsLeaser) LeaseWait(ctx context.Context, fn func(context.Context) error) error {
	return f.lib.jobs.RunLeasedWait(ctx, podcastFSScope, fn)
}

// LeaseImport takes fsMutateScope then podcastFSScope. That order is fixed and
// nothing acquires them the other way round, so the pair cannot deadlock. A move out
// of a read-only library is refused under the first lease, where the flag is read.
func (f fsLeaser) LeaseImport(ctx context.Context, src string, move bool, fn func(context.Context) error) error {
	return f.lib.jobs.RunLeased(ctx, fsMutateScope, func(ctx context.Context) error {
		if move {
			libs, err := f.lib.store.Libraries(ctx)
			if err != nil {
				return err
			}
			if lib := f.lib.readOnlyHolder(ctx, libs).holding(src); lib != nil {
				return waxerr.New(waxerr.CodeLocked, "podcast.ImportEpisodeFile",
					"cannot move "+src+" out of read-only library "+string(lib.PID)+"; import a copy instead")
			}
		}
		return f.lib.jobs.RunLeased(ctx, podcastFSScope, fn)
	})
}

// ScanResult reports a scan, including the job it ran under.
type ScanResult struct {
	JobPID model.PID
	Total  scan.Result
	Runs   []scan.Result
}

// Scan indexes the selected libraries under a single "scan"-scoped job. The job's row says
// what the scan was asked to do (Params, a ScanParams) and, unless it was idle
// (scan.Result.Idle), what it found (Result). So a row that is done and has no result
// reached every library, or the folder, its params name, read every folder there and every
// audio file its size and time did not show to be unchanged, found every file the catalog
// holds there for an item it has as present, and changed nothing. Rollups are maintained
// transactionally per scanned track, so no whole-catalog refresh is needed here.
// StartScan is the asynchronous variant a server exposes.
func (l *Library) Scan(ctx context.Context, req ScanRequest) (*ScanResult, error) {
	libs, req, err := l.resolveScan(ctx, req)
	if err != nil {
		return nil, err
	}
	out := &ScanResult{}
	job, runErr := l.jobs.Run(ctx, scanSpec(req), l.scanWork(libs, req, out, false))
	if job != nil {
		out.JobPID = job.PID
	}
	return out, runErr
}

// AnalyzeResult reports an analyze run and the job it ran under.
type AnalyzeResult struct {
	JobPID model.PID
	Result analyze.Result
}

// AnalyzeOptions controls one analyze run.
type AnalyzeOptions struct {
	// WriteReplayGainTags mirrors computed ReplayGain into files after aggregation,
	// for this run. It is OR-ed with the library's configured toggle, so a run enables
	// write-back if either the config or this flag asks for it.
	WriteReplayGainTags bool
}

// Analyze runs the resumable analyze pass: it decodes (the only PCM-decoding
// stage), fingerprints, and indexes every audio file whose fingerprint is
// missing or stale, under an "analyze"-scoped job. Files whose codec this build
// cannot decode are reported as skipped, not failed.
func (l *Library) Analyze(ctx context.Context, opts AnalyzeOptions) (*AnalyzeResult, error) {
	if err := l.fpcalcUsable("waxbin.Analyze"); err != nil {
		return nil, err
	}
	out := &AnalyzeResult{}
	writeRG := l.opts.WriteReplayGainTags || opts.WriteReplayGainTags
	job, runErr := l.jobs.Run(ctx, jobs.Spec{Kind: "analyze", Scope: "analyze"}, l.analyzeWork(writeRG, out))
	if job != nil {
		out.JobPID = job.PID
	}
	return out, runErr
}

// fpcalcUsable refuses the analyze pass while a configured fpcalc is not usable: with it
// gone the pass would fingerprint with the pure-Go algorithm, re-analyzing every file.
func (l *Library) fpcalcUsable(op string) error {
	if l.fpcalcErr == nil {
		return nil
	}
	return waxerr.Wrapf(waxerr.CodeInvalid, op, l.fpcalcErr, "the configured fpcalc is not usable")
}

// WatchActivity summarizes one watch cycle for a heartbeat consumer.
type WatchActivity struct {
	Trigger watch.Trigger // what the cycle was for (see watch.Trigger)
	Changed bool
}

// WatchReach is a watched root's reach as the watch found it (see watch.Reach).
type WatchReach struct {
	LibraryPID model.PID
	Root       string
	Reachable  bool
	// Reason and Err say why the root is out of reach, Err in words; both are empty when
	// Reachable.
	Reason model.RootReason
	Err    error
}

// WatchOptions configures a foreground watch (see watch.Options).
type WatchOptions struct {
	LibraryPID model.PID // empty watches every user library root
	// Interval is how long after a root's last whole scan its scheduled rescan is due;
	// zero or negative turns the scheduled rescans off.
	Interval           time.Duration
	FullRescanInterval time.Duration
	SyncInterval       time.Duration // 0 takes Interval, or 30s when that is off
	Live               bool
	WriteSettle        time.Duration
	MaxWatchDirs       int // 0 = unlimited; caps live folder watches (see watch.Options)
	Analyze            bool
	SyncSources        bool
	// OnActivity, when set, is called after each cycle for a CLI heartbeat.
	OnActivity func(WatchActivity)
	// OnReach, when set, is told a root's reach when it is first known and each time it, or
	// the reason a root is out of reach, changes, one word at a time. A Scan of this Library
	// that finds a root out of reach, or back, runs it before Scan returns, so it must not
	// block, run a scan or take a lock its host holds around one.
	OnReach func(WatchReach)
}

// Watch runs a foreground watcher that keeps the catalog in sync with the filesystem
// until ctx is canceled (returning a CodeCanceled error on a clean shutdown). It
// refuses on a read-only library.
//
// It is a foreground mode, and a read-write WaxBin holds the catalog's exclusive
// advisory lock for the process lifetime, so while it runs every other mutating
// command in another terminal is refused (read-only queries are always allowed).
// Stop the watcher to mutate manually, or run waxbin serve, which proxies mutations
// over a local control socket. Idle lock release is deliberately post-1.0.
//
// The watched roots are read again from the catalog within the root refresh (every 30s,
// or Interval when that is shorter), so a root registered through AddRoot, moved by
// RelocateRoot or dropped by RemoveRoot is followed without a restart, and with Live its
// tree is armed or released then too. A watch of every library starts with none
// registered and waits for one. A watch of one library refuses a pid that names none, and
// stops once that library is removed, returning CodeNotFound.
//
// A scan run through this Library while it watches tells the watch what it found of each
// root, so OnReach hears of a drive that scan found unplugged, or back, as the scan ends.
func (l *Library) Watch(ctx context.Context, opts WatchOptions) error {
	if l.ReadOnly() {
		return waxerr.New(waxerr.CodeUnsupported, "Library.Watch", "watch requires a read-write library")
	}
	if opts.LibraryPID != "" {
		if _, err := l.resolveLibraries(ctx, opts.LibraryPID); err != nil {
			return err
		}
	}
	var notify func(watch.Activity)
	if opts.OnActivity != nil {
		notify = func(a watch.Activity) { opts.OnActivity(WatchActivity{Trigger: a.Trigger, Changed: a.Changed}) }
	}
	var reach func(watch.Reach)
	if opts.OnReach != nil {
		reach = func(r watch.Reach) {
			opts.OnReach(WatchReach{LibraryPID: r.Root.LibraryPID, Root: r.Root.Path, Reachable: r.Reachable, Reason: r.Reason, Err: r.Err})
		}
	}
	e := &watchEngine{lib: l, libPID: opts.LibraryPID}
	w := watch.New(e, watch.Options{
		Interval:           opts.Interval,
		FullRescanInterval: opts.FullRescanInterval,
		SyncInterval:       opts.SyncInterval,
		Live:               opts.Live,
		WriteSettle:        opts.WriteSettle,
		MaxWatchDirs:       opts.MaxWatchDirs,
		Analyze:            opts.Analyze,
		SyncSources:        opts.SyncSources,
		Notify:             notify,
		Reach:              reach,
	}, l.log)
	l.watchesMu.Lock()
	if l.watches == nil {
		l.watches = map[*watchEngine]*watch.Watcher{}
	}
	l.watches[e] = w
	l.watchesMu.Unlock()
	defer func() {
		l.watchesMu.Lock()
		delete(l.watches, e)
		l.watchesMu.Unlock()
	}()
	return w.Run(ctx)
}

// askedBy keys, in a scan's context, the watch that asked for it.
type askedBy struct{}

// tellWatches tells the running watches whether a scan of lib, or of subPath in it, that
// began at began reached the root, but for the one that asked for the scan, which has it as
// the answer.
func (l *Library) tellWatches(ctx context.Context, lib *model.Library, subPath string, r *scan.Result, began time.Time) {
	l.watchesMu.Lock()
	watches := maps.Clone(l.watches)
	l.watchesMu.Unlock()
	for e, w := range watches {
		if ctx.Value(askedBy{}) != e {
			w.Report(watchRoot(lib), subPath, r.OutOfReach(), began)
		}
	}
}

// watchEngine adapts the facade to the watch.Engine port, so the watch package need
// not import waxbin. libPID is the scope Watch was given, re-resolved each time the
// watcher asks for its roots.
type watchEngine struct {
	lib    *Library
	libPID model.PID
}

// Roots re-resolves the watched libraries from the catalog, which is where a runtime
// AddRoot, RelocateRoot or RemoveRoot lands. Watching every library, none left is an
// empty set; watching one that is gone is CodeNotFound, which stops the watch.
func (e *watchEngine) Roots(ctx context.Context) ([]watch.Root, error) {
	if e.libPID == "" {
		libs, err := e.lib.store.Libraries(ctx)
		if err != nil {
			return nil, err
		}
		return watchRoots(model.UserLibraries(libs)), nil
	}
	libs, err := e.lib.resolveLibraries(ctx, e.libPID)
	if waxerr.Is(err, waxerr.CodeNotFound) {
		return nil, waxerr.New(waxerr.CodeNotFound, "Library.Watch", "the watched library "+string(e.libPID)+" was removed")
	}
	if err != nil {
		return nil, err
	}
	return watchRoots(libs), nil
}

// watchRoots maps resolved libraries to the watcher's root shape.
func watchRoots(libs []*model.Library) []watch.Root {
	roots := make([]watch.Root, 0, len(libs))
	for _, lib := range libs {
		roots = append(roots, watchRoot(lib))
	}
	return roots
}

func watchRoot(lib *model.Library) watch.Root {
	return watch.Root{LibraryPID: lib.PID, Path: string(lib.Root)}
}

func (e *watchEngine) Rescan(ctx context.Context, req watch.Request) (watch.Outcome, error) {
	res, err := e.lib.Scan(context.WithValue(ctx, askedBy{}, e), ScanRequest{LibraryPID: req.LibraryPID, SubPath: req.SubPath, Force: req.Force})
	if res == nil {
		return watch.Outcome{}, err
	}
	// A live .lrc/.cue edit mutates the catalog without touching the audio bytes, so it
	// counts as a sidecar update, not an item update; Changed includes it, or a sidecar-only
	// change would skip every downstream scheduler. A scan that stopped early says what it
	// changed before it stopped.
	return watch.Outcome{Changed: res.Total.Changed(), OutOfReach: res.Total.OutOfReach()}, err
}

func (e *watchEngine) Scanned(libPID model.PID) (began, ended time.Time) {
	return e.lib.Scanned(libPID)
}

func (e *watchEngine) Analyze(ctx context.Context) error {
	_, err := e.lib.Analyze(ctx, AnalyzeOptions{})
	return err
}

// logTick reports a per-tick failure at the level it deserves. A lease conflict is
// expected flow on a watch tick, not a fault: another mutator holds the scope and the
// next tick retries, so logging it at Warn is noise a healthy server emits routinely.
func (e *watchEngine) logTick(msg string, err error, args ...any) {
	args = append(args, "err", err)
	if jobs.IsLeaseHeld(err) {
		e.lib.log.Debug(msg+" (busy; retrying next tick)", args...)
		return
	}
	e.lib.log.Warn(msg, args...)
}

// SyncSources drives the layered background acquisition on top of the watcher:
// podcast feed sync + retention, and auto-import of any configured inbox staging
// folders. All are thin callers of existing primitives; each is best-effort so one
// failing source (an unreachable feed) does not stop the others or the watcher.
func (e *watchEngine) SyncSources(ctx context.Context) error {
	res, err := e.lib.Podcasts().SyncAll(ctx)
	if err != nil {
		e.lib.log.Warn("watch: podcast sync", "err", err)
	}
	if res != nil {
		for pid, ferr := range res.Failures {
			e.lib.log.Warn("watch: podcast sync failed", "podcast", pid, "err", ferr)
		}
	}
	if _, err := e.lib.Podcasts().ApplyRetentionAll(ctx); err != nil {
		e.logTick("watch: podcast retention", err)
	}
	// Live inbox import: plan then apply each configured staging folder, so a file
	// dropped into the inbox is imported into a managed root and cataloged.
	for _, folder := range e.lib.InboxFolders() {
		plan, err := e.lib.PlanImport(ctx, ImportRequest{Source: folder})
		if waxerr.Is(err, waxerr.CodeLocked) {
			// Every target is read-only, which the user chose; the files wait in the inbox.
			e.lib.log.Debug("watch: inbox waits on a read-only library", "folder", folder, "err", err)
			continue
		}
		if err != nil {
			e.lib.log.Warn("watch: inbox plan", "folder", folder, "err", err)
			continue
		}
		if plan.Importable() == 0 {
			continue
		}
		if _, err := e.lib.ApplyImport(ctx, plan); err != nil {
			e.logTick("watch: inbox import", err, "folder", folder)
		}
	}
	return nil
}

// EnrichOptions controls a metadata enrichment run. ItemPID or EntityType+EntityPID
// (mutually exclusive) scope the pass to one item's or entity's enrichable targets: a
// track to its artist, album artist, release group, and lyrics; a book to its
// contributors and identifier fill; an entity to artist, release_group, or album (an
// album resolves to itself for the release match, the release's facts, the fields walk and
// the art backfill, and to its parent release group). A scoped run implies Force.
type EnrichOptions struct {
	Force bool // re-enrich already-enriched entities
	Limit int  // cap on entities processed (0 = all needing enrichment)
	// ForcePhases re-asks the named phases alone, marker or none; see
	// enrich.RunOptions.ForcePhases. Exclusive with Force and with a scope.
	ForcePhases []model.EnrichPhase
	// Phases limits the run to the named phases (nil walks all of them); see
	// enrich.RunOptions.Phases. A run given a list writes back tags only for the targets
	// it walked, as a limited run does.
	Phases []model.EnrichPhase

	ItemPID    model.PID       // scope to one item's targets ("" = no item scope)
	EntityType read.EntityKind // with EntityPID: scope to one entity
	EntityPID  model.PID

	// Exclude names items the run leaves out, a rule over query.EntityItems with a
	// condition and no sort, limit or offset, ORed with the library's
	// (config.EnrichConfig.Exclude). Every phase passes over the items it names and the
	// entities only they hold; an entity they share with other items is walked, and what
	// it gains reaches every member. A scope refuses it and ignores the library's rule,
	// since it names its targets.
	//
	// The tag write-back is not narrowed by it: it writes what the catalog owes every
	// file, an excluded item's included, since an id goes on every member file of an
	// album or none. EnrichmentCoverage knows the library's rule, not a run's.
	Exclude *query.Query

	// WriteTags writes what enrichment filled back into the backing files: everything
	// not yet on disk for an unlimited full run, the scope's share of it for a scoped
	// one, and what a limited run looked up. That includes the album and release-group
	// ids it matched, each written to all of the member files or held from all of them,
	// and never an id the edition tier guessed. It is ORed with the library's
	// WriteEnrichmentTags option so a run can opt in without config.
	WriteTags bool
}

// EnrichResult reports an enrichment run and the job it ran under.
type EnrichResult struct {
	JobPID model.PID
	Result enrich.Result
}

// enrichScope validates EnrichOptions' scoping fields and resolves them to
// explicit store targets, or returns nil for an unscoped pass. Validation errors
// (both scopes at once, half an entity scope) and resolution errors (unknown pid,
// an episode or unsupported entity kind) surface before any job starts. op is
// the calling method's error attribution (Enrich or StartEnrich).
func (l *Library) enrichScope(ctx context.Context, op string, opts EnrichOptions) (*model.EnrichScope, error) {
	hasItem := opts.ItemPID != ""
	hasEntity := opts.EntityType != "" || opts.EntityPID != ""
	if err := enrich.CheckPhaseOptions(opts.Force, hasItem || hasEntity, opts.Phases, opts.ForcePhases); err != nil {
		return nil, err
	}
	if opts.Exclude != nil {
		if hasItem || hasEntity {
			return nil, waxerr.New(waxerr.CodeInvalid, op, "a scoped run names its targets and takes no exclusion rule")
		}
		if err := sqlite.CheckEnrichExclusion(*opts.Exclude); err != nil {
			return nil, err
		}
	}
	// The engine owns the install gate, since only it knows the registered providers,
	// and it is asked here so the refusal precedes the job.
	if err := l.enricher.CheckPhases(slices.Concat(opts.ForcePhases, opts.Phases)); err != nil {
		return nil, err
	}
	switch {
	case hasItem && hasEntity:
		return nil, waxerr.New(waxerr.CodeInvalid, op, "scope by item or by entity, not both")
	case hasEntity && (opts.EntityType == "" || opts.EntityPID == ""):
		return nil, waxerr.New(waxerr.CodeInvalid, op, "an entity scope needs both a type and a pid")
	case hasItem:
		return l.store.EnrichScopeForItem(ctx, opts.ItemPID)
	case hasEntity:
		return l.store.EnrichScopeForEntity(ctx, opts.EntityType, opts.EntityPID)
	default:
		return nil, nil
	}
}

// enrichDisabledMessage is the refusal when no enrichment phase can run: the engine's
// two routes to a runnable pass, with the environment variable the CLI reads beside the
// config key.
const enrichDisabledMessage = "enrichment needs a MusicBrainz contact " +
	"(set enrichment.contact / WAXBIN_ENRICH_CONTACT) or an injected provider serving one of its phases"

// Enrich runs the metadata enrichment pass under an "enrich"-scoped job: MusicBrainz
// release-group/artist/genre resolution (MBID-first), Cover Art Archive covers, and
// the optional AcoustID fallback. It is resumable and lock-respecting, and caches provider
// responses. A provider that gives no answers, MusicBrainz included, stalls its own phases
// (enrich.Result.Stalled) and fails nothing. It needs a MusicBrainz contact
// (Options.Enrichment.Contact) for the MusicBrainz passes, or an injected provider
// (Options.EnrichmentProviders) for its own; with neither it returns CodeUnsupported.
// A scoped run holds the same lease as a full pass, so the two exclude each other.
func (l *Library) Enrich(ctx context.Context, opts EnrichOptions) (*EnrichResult, error) {
	out := &EnrichResult{}
	if !l.enricher.Enabled() {
		return out, waxerr.New(waxerr.CodeUnsupported, "waxbin.Enrich", enrichDisabledMessage)
	}
	scope, err := l.enrichScope(ctx, "waxbin.Enrich", opts)
	if err != nil {
		return out, err
	}
	job, runErr := l.jobs.Run(ctx, enrichSpec(opts), l.enrichWork(opts, scope, out))
	if job != nil {
		out.JobPID = job.PID
	}
	return out, runErr
}

// EnrichmentBuiltins lists the key-free built-in providers this install registered,
// in the order the fixed provider list carries them: the Cover Art Archive, the
// MusicBrainz genre entry, ListenBrainz and LRCLIB. The genre entry comes with a contact
// and the other three with a contact and their own toggle, so an install without a
// contact has none. A settings screen lists them beside its own providers as ones to
// rank or switch off through Options.EnrichmentProviderList.
func (l *Library) EnrichmentBuiltins() []enrich.Provider { return l.enricher.Builtins() }

// EnrichmentPhases reports the phases an unscoped enrichment run would walk on this
// install now, in run order, for the providers the Library was opened with as the
// provider list hook orders them. A forced phase outside it is refused by Enrich and
// StartEnrich.
func (l *Library) EnrichmentPhases() []model.EnrichPhase { return l.enricher.Phases() }

// EnrichmentCoverage reports how many of the artists, release groups and books a pass looks up
// have been looked up, and how many present tracks hold lyrics or had a lookup find none, for
// doctor. Under the library's enrichment exclusion every figure is of what the rule leaves in.
func (l *Library) EnrichmentCoverage(ctx context.Context) (model.EnrichmentCoverage, error) {
	return l.enricher.Coverage(ctx, l.enrichExclude)
}

// parseEnrichExclusion reads the library's enrichment exclusion, a rule document, nil
// when the configuration gives none.
func parseEnrichExclusion(doc json.RawMessage) (*query.Query, error) {
	const op = "waxbin.Open"
	if noRuleDoc(doc) {
		return nil, nil
	}
	q, err := query.ParseRule(doc)
	if err == nil {
		err = sqlite.CheckEnrichExclusion(q)
	}
	if err != nil {
		return nil, waxerr.Wrapf(waxerr.CodeInvalid, op, err, "enrichment.exclude")
	}
	return &q, nil
}

// noRuleDoc reports whether a rule document field gives no rule: absent, or null.
func noRuleDoc(doc json.RawMessage) bool { return len(doc) == 0 || string(doc) == "null" }

// enrichExclusion is what a run leaves out: nothing for a scoped run, which names its
// targets, else the library's rule and the run's, either one naming an item.
func (l *Library) enrichExclusion(run *query.Query, scope *model.EnrichScope) *query.Query {
	switch {
	case scope != nil:
		return nil
	case l.enrichExclude == nil:
		return run
	case run == nil:
		return l.enrichExclude
	}
	return &query.Query{Entity: query.EntityItems, Where: query.Or{Nodes: []query.Node{l.enrichExclude.Where, run.Where}}}
}

// AltEncoding is one verified alternate encoding of a query item: a different
// file whose fingerprint matches above the similarity threshold.
type AltEncoding struct {
	ItemPID    model.PID
	FilePID    model.PID
	Similarity float64
}

const (
	// altMinSharedTerms is the inverted-index candidate threshold, deliberately low:
	// the index needs recall, and full-fingerprint similarity below is the precision
	// filter. The 30-bit shingle terms are selective enough that the low threshold
	// does not flood verification.
	altMinSharedTerms  = 2
	altSimilarityFloor = 0.7 // full-vector bit-agreement threshold
)

// FindAltEncodings returns other catalog items that are alt encodings of the
// given item: the inverted index proposes candidates (shared terms within the
// duration bucket), then each is verified by full-fingerprint similarity. The
// item must already be analyzed; an unanalyzed item yields no matches. A candidate
// naming no item, or this item (its own alternate encoding), is left out.
func (l *Library) FindAltEncodings(ctx context.Context, itemPID model.PID) ([]AltEncoding, error) {
	item, err := l.store.ItemByPID(ctx, itemPID)
	if err != nil {
		return nil, err
	}
	if item.FilePID == "" {
		return nil, nil
	}
	queryFP, _, err := l.store.LoadFingerprint(ctx, item.FilePID)
	if err != nil {
		if waxerr.Is(err, waxerr.CodeNotFound) {
			return nil, nil // not analyzed yet: nothing to group on
		}
		return nil, err
	}
	candidates, err := l.store.FingerprintCandidates(ctx, item.FilePID, altMinSharedTerms)
	if err != nil {
		return nil, err
	}

	// FingerprintCandidates already returned each candidate's fingerprint vector,
	// so verification is an in-memory comparison with no per-candidate query.
	qSub := fingerprint.Unpack(queryFP)
	var out []AltEncoding
	for _, c := range candidates {
		if c.ItemPID == "" || c.ItemPID == itemPID {
			continue
		}
		// The candidate query guarantees c shares the query file's fingerprint
		// algorithm, so dispatching on the candidate's algo is safe and picks the
		// matching (pure-Go vs Chromaprint) similarity function.
		sim := fingerprint.SimilarByAlgo(c.AlgoVersion, qSub, fingerprint.Unpack(c.FP))
		if sim >= altSimilarityFloor {
			out = append(out, AltEncoding{ItemPID: c.ItemPID, FilePID: c.FilePID, Similarity: sim})
		}
	}
	return out, nil
}

// Loudness returns an item's measured ReplayGain (track and album gain/peak), or
// CodeNotFound when it has not been analyzed for loudness.
func (l *Library) Loudness(ctx context.Context, itemPID model.PID) (*model.Loudness, error) {
	return l.store.LoudnessByItem(ctx, itemPID)
}

// Peaks returns the stored waveform overview of an item's representative primary
// backing file, or CodeNotFound. The overview carries the frames its buckets divide
// and their decoded rate, which is what places a virtual track's window on it.
//
// For a multi-file audiobook that is one part of many, and not necessarily part one:
// the primary is whichever part was attached first, or the lowest-positioned survivor
// after a primary is detached. Use PeaksForItem for a scrubber over the whole book, or
// PeaksForFile with a pid from ItemFiles for a chosen part.
func (l *Library) Peaks(ctx context.Context, itemPID model.PID) (*model.PeaksData, error) {
	return l.store.LoadPeaks(ctx, itemPID)
}

// PeaksForFile returns one file's stored waveform overview, or CodeNotFound when it
// has none or the stored one predates the file's current audio. Every analyzed file
// has its own waveform, including every part of a multi-file book.
func (l *Library) PeaksForFile(ctx context.Context, filePID model.PID) (*model.PeaksData, error) {
	return l.store.LoadPeaksForFile(ctx, filePID)
}

// PeaksForItem returns every backing file's waveform for an item, in reading order:
// one entry for a track, one per analyzed part for a multi-file audiobook. It is one
// call where an ItemFiles plus a PeaksForFile per part would be N+1 round trips.
// Parts with no current waveform are omitted, so the result can be shorter than
// ItemFiles; an unknown item pid is CodeNotFound.
func (l *Library) PeaksForItem(ctx context.Context, itemPID model.PID) ([]model.ItemPeaks, error) {
	return l.store.LoadPeaksForItem(ctx, itemPID)
}

// ItemFiles returns every file backing an item: its parts in reading order (one for a
// track or single-file book, one per part for a multi-file book), then its alternates,
// the copies and other encodings it holds. Each ref carries the file's pid, path, part
// position, and edge role, so a consumer can address a specific part, tell which one the
// primary-file reads answered for, and pass over the alternates.
func (l *Library) ItemFiles(ctx context.Context, itemPID model.PID) ([]model.ItemFileRef, error) {
	return l.store.ItemFiles(ctx, itemPID)
}

// RefreshAlbumGain recomputes album-aware ReplayGain from the per-file loudness.
// Analyze runs it automatically; it is exposed for repair after a manual import.
func (l *Library) RefreshAlbumGain(ctx context.Context) error {
	return l.store.RefreshAlbumGain(ctx)
}

// Coverage reports per-codec analysis decode support for doctor.
func (l *Library) Coverage() []decode.FormatSupport { return decode.Coverage() }

// VerifyDerived runs the derived-data consistency check (FTS, rollups, generated sort
// keys, book durations, album years and playlist positions versus the source rows). It
// is read-only; it reports drift rather than repairing it.
func (l *Library) VerifyDerived(ctx context.Context) (*sqlite.DerivedReport, error) {
	return l.store.VerifyDerived(ctx)
}

// RefreshRollups files anew the flagged compilation tracks that are not filed as the others of
// their albums say, which can rename or merge those, and recomputes the maintained rollups,
// every book's denormalized total duration and ISBN key, every album's year, credit and values, every track's composers
// and every item's year, and renumbers drifted
// playlist positions, reporting what it rewrote: the repair for the drift VerifyDerived
// can report.
func (l *Library) RefreshRollups(ctx context.Context) (*model.RefreshReport, error) {
	return l.store.RefreshRollups(ctx)
}

// RefreshSortKeys rewrites every stored sort key that model.SortKey no longer
// generates, the repair for the sort-key drift VerifyDerived reports, and returns
// the number of keys rewritten, counted as that drift is (a row can hold several).
// A rescan cannot heal one. Page cursors encode a sort key, so a consumer holding
// one should re-page from the start after a run that rewrote any.
func (l *Library) RefreshSortKeys(ctx context.Context) (int, error) {
	return l.store.RefreshSortKeys(ctx)
}

// RebuildSearchIndex rewrites every search row that has drifted from its item's
// stored state, writes the ones items lack and drops the ones no item backs, and
// returns how many it wrote or dropped. VerifyDerived counts search rows but does not
// read them, so this is the only repair for a row gone stale.
func (l *Library) RebuildSearchIndex(ctx context.Context) (int, error) {
	return l.store.RebuildSearchIndex(ctx)
}

// AuditOptions selects which audit checks run.
type AuditOptions struct {
	// Only, when non-empty, restricts the run to these checks.
	Only []model.AuditCheck
	// Integrity re-reads every audio file to detect bitrot, missing files, and
	// corrupt audio. Off by default (I/O heavy).
	Integrity bool
	// Sample caps the per-check finding sample (0 uses a default).
	Sample int
}

// Audit runs the quality/integrity checks and returns their findings. It is
// read-only. The default run covers the catalog checks (duplicates, split albums,
// inconsistent metadata, missing art/ReplayGain, bad filenames, orphan sidecars,
// path conflicts, invalid feeds, derived-data drift); Integrity adds the on-disk
// bitrot and corrupt-audio passes.
func (l *Library) Audit(ctx context.Context, opts AuditOptions) (*audit.Report, error) {
	return l.auditor.Run(ctx, audit.Config{Only: opts.Only, Integrity: opts.Integrity, Sample: opts.Sample})
}

// FileDiagnostics returns the persisted per-file diagnostics matching the filter (the
// zero filter returns everything), joined to each file's display path in a stable
// path/origin/code order. It is the query surface over the rows scan, organize,
// analyze, and edit write-back record, so a consumer can drive a review queue without
// running a full audit.
func (l *Library) FileDiagnostics(ctx context.Context, filter model.DiagnosticFilter) ([]model.FileDiagnostic, error) {
	return l.store.FileDiagnostics(ctx, filter)
}

// DurationMismatches returns the audio files whose header states a length the decoded
// audio does not have, by the margin the duration_mismatch audit applies (two seconds
// and two percent), in path order, plus the total: up to limit of them (0 is all) after
// skipping offset. The rows are computed on each call rather than stored, and cover
// analyzed files only.
func (l *Library) DurationMismatches(ctx context.Context, limit, offset int) ([]model.FileDurationMismatch, int, error) {
	return l.store.FilesDurationMismatch(ctx, limit, offset)
}

// DiagnosticSummary returns the matching diagnostics grouped by writer, code,
// and severity, most severe first. The filter's dimensions apply; its Limit and
// Offset do not (a summary aggregates the whole match).
func (l *Library) DiagnosticSummary(ctx context.Context, filter model.DiagnosticFilter) ([]model.DiagnosticCount, error) {
	return l.store.DiagnosticSummary(ctx, filter)
}

// OrphanGraceWindow is how long an entity must stay childless before the manual
// orphan GC sweeps it. It is the safety backstop to the scanner's survival gate: a
// transient reconciliation blip that briefly orphans an entity will not delete it
// unless it is still orphaned a full window (and a second manual run) later.
const OrphanGraceWindow = 24 * time.Hour

// VacuumReport summarizes a vacuum: the derived garbage reclaimed before the
// on-disk compaction.
type VacuumReport struct {
	ArtSourcesReclaimed int
	ThumbnailsReclaimed int
	OrphansDeleted      int
	OrphansPending      int
}

// GCOrphans deletes childless artist/release_group/album/genre/series rows that have
// stayed orphaned past the grace window, recording the rest for a later sweep. An artist,
// release group or album a person starred, rated, locked or gave a value or picture is kept. It is
// manual-only (invoked by Vacuum and db verify --fix), never the watch loop.
func (l *Library) GCOrphans(ctx context.Context) (*model.OrphanGCReport, error) {
	return l.store.GCOrphans(ctx, OrphanGraceWindow.Nanoseconds())
}

// Vacuum GCs orphaned entities and art, then compacts the database file, returning
// what was reclaimed. It takes the write lock. Orphan entities are swept before art
// so their freed art-map rows are reclaimed in the same pass.
func (l *Library) Vacuum(ctx context.Context) (*VacuumReport, error) {
	orphans, err := l.store.GCOrphans(ctx, OrphanGraceWindow.Nanoseconds())
	if err != nil {
		return nil, err
	}
	srcs, thumbs, err := l.store.GCArt(ctx)
	if err != nil {
		return nil, err
	}
	if err := l.store.Vacuum(ctx); err != nil {
		return nil, err
	}
	return &VacuumReport{
		ArtSourcesReclaimed: srcs, ThumbnailsReclaimed: thumbs,
		OrphansDeleted: orphans.Total(), OrphansPending: orphans.Pending,
	}, nil
}

// IntegrityCheck runs SQLite's PRAGMA integrity_check over the catalog and returns the
// problems it reports (a healthy database returns a single "ok"). The thumbnail file
// beside the catalog is a cache and is not checked. It is read-only.
func (l *Library) IntegrityCheck(ctx context.Context) ([]string, error) {
	return l.store.IntegrityCheck(ctx)
}

// ThumbPrunePolicy bounds a thumbnail-cache prune. Its zero value bounds nothing and
// is refused rather than defaulted, so a caller that forgets to set a bound gets an
// error back instead of an emptied cache. Both bounds are pointers for that reason:
// zero is a meaningful value on either axis (every entry is at least zero old, and
// none fits in zero bytes), so absence needs a value of its own to sit in.
type ThumbPrunePolicy struct {
	OlderThan *time.Duration // drop entries generated at least this long ago; nil leaves the age unbounded
	MaxBytes  *int64         // evict oldest first until the cache fits; nil leaves the size unbounded
}

// ThumbCacheStats censuses the generated thumbnail cache: what it holds, the source
// images behind it, and a breakdown by ladder rung. It is read-only.
func (l *Library) ThumbCacheStats(ctx context.Context) (*model.ThumbCacheReport, error) {
	return l.store.ThumbCacheStats(ctx)
}

// PruneThumbnails drops cached thumbnails to fit the policy, returning how many rows
// went and how many bytes they held. Every entry is regenerated on the next request
// that asks for it, so a prune costs decode time rather than pictures. The thumbnails
// live in a file of their own beside the catalog: a prune gives its freed pages back in
// short steps after it commits, and the file shrinks once those steps are checkpointed.
func (l *Library) PruneThumbnails(ctx context.Context, p ThumbPrunePolicy) (removed int, freed int64, err error) {
	olderThan, maxBytes := int64(-1), int64(-1)
	if p.OlderThan != nil {
		olderThan = p.OlderThan.Nanoseconds()
	}
	if p.MaxBytes != nil {
		maxBytes = *p.MaxBytes
	}
	return l.store.PruneThumbnails(ctx, olderThan, maxBytes)
}

// EnrichmentCachePrunePolicy bounds an enrichment-cache prune. Its bounds are pointers
// and its zero value is refused for ThumbPrunePolicy's reason: zero means something on
// either axis, so absence needs a value of its own.
type EnrichmentCachePrunePolicy struct {
	OlderThan *time.Duration // drop entries fetched at least this long ago; nil leaves the age unbounded
	MaxBytes  *int64         // evict oldest first until the prunable rows fit; nil leaves the size unbounded
}

// EnrichmentCacheStats censuses the enrichment response cache: what it holds, when it
// was fetched, and a breakdown by request kind. It is read-only.
func (l *Library) EnrichmentCacheStats(ctx context.Context) (*model.EnrichmentCacheReport, error) {
	return l.store.EnrichmentCacheStats(ctx)
}

// PruneEnrichmentCache drops cached provider responses to fit the policy, returning how
// many rows went and how many bytes they held. A pruned answer costs one request the
// next time its target is re-asked, never a catalog value; the Cover Art Archive's
// group records are exempt, since losing one costs a cover download. The rows are freed
// inside the catalog file; returning that space to the filesystem takes a vacuum.
func (l *Library) PruneEnrichmentCache(ctx context.Context, p EnrichmentCachePrunePolicy) (removed int, freed int64, err error) {
	olderThan, maxBytes := int64(-1), int64(-1)
	if p.OlderThan != nil {
		olderThan = p.OlderThan.Nanoseconds()
	}
	if p.MaxBytes != nil {
		maxBytes = *p.MaxBytes
	}
	return l.store.PruneEnrichmentCache(ctx, olderThan, maxBytes)
}

// PruneChangeLog trims the change_log to its newest keep rows, returning how many
// were deleted. A consumer that has fallen behind the retained horizon must
// full-resync (the documented delta-sync contract).
func (l *Library) PruneChangeLog(ctx context.Context, keep int) (int, error) {
	return l.store.PruneChangeLog(ctx, keep)
}

// YearInReview returns a per-user listening recap for one calendar year (UTC):
// session/minute/track totals, catalog additions that year, and the top
// artists/genres/tracks by play count, leaving trashed items out of every figure as
// Stats does. An empty userPID uses the default user.
func (l *Library) YearInReview(ctx context.Context, userPID model.PID, year, topN int) (*read.YearReview, error) {
	return l.store.YearInReview(ctx, userPID, year, topN)
}

// Merge collapses the loser entity onto the survivor: children (tracks, albums, books,
// genre links, contributor credits) are re-pointed, the survivor's MBID and enrichment
// marker are unioned when it lacks one, an album's label, barcode, catalog number, medium
// and country come along where the survivor has none or the loser's was set by hand and the
// survivor's was not, less what enrichment found by an id the survivor does not come to hold,
// rollups are recomputed, and the loser is deleted. A value or a picture that a person locked on
// the loser takes the place of the survivor's, lock and all, unless a person locked that one too. The survivor keeps
// its PID, and the loser's key folds into it, as does the MusicBrainz id of an album or a
// release group, so a file still spelled the loser's way, or naming that id, resolves to the
// survivor (MergeReport.Folds, EntityFolds), and an album filed under either artist's
// spelling answers to both. The songs of a merged album stay with it through a move, a rename
// and another artist, and leave it for an album title that is neither theirs nor its own. Files
// on the one album then that name no release owe the ids the others name, which a catalog built
// from the files anew would part them by. It
// repairs audit's duplicate-entity findings, and is the seam enrichment uses to unify two
// heuristic rows that resolve to one MBID.
func (l *Library) Merge(ctx context.Context, entityType model.MergeEntity, survivorPID, loserPID model.PID) (*model.MergeReport, error) {
	return l.store.MergeEntity(ctx, entityType, survivorPID, loserPID)
}

// MergeMany collapses several loser entities onto the survivor in one atomic
// transaction: if any loser fails (e.g. an unknown PID), the whole batch rolls
// back, so a partial merge can never be left behind. Returns one report per loser.
func (l *Library) MergeMany(ctx context.Context, entityType model.MergeEntity, survivorPID model.PID, loserPIDs []model.PID) ([]*model.MergeReport, error) {
	return l.store.MergeEntities(ctx, entityType, survivorPID, loserPIDs)
}

// EntityFolds pages the keys folded into entities of one type, those merges and locked
// renames retired, those of the folders an organize spread an album over and those merged
// songs have come to since, in key order, each with the spelling it was read from and the
// entity it folds into. afterKey is the previous page's Next, empty for the first; a
// non-positive limit takes the default page size.
func (l *Library) EntityFolds(ctx context.Context, entityType model.MergeEntity, afterKey string, limit int) (model.EntityFoldPage, error) {
	return l.store.EntityFolds(ctx, entityType, afterKey, limit)
}

// UnfoldEntity forgets folds, so the next scan of a file carrying one of the keys mints
// its own entity again (a file whose bytes have not changed is not read for it; Unfold with
// ReResolve reads the kept files at once), and an artist's fold takes the alias it was
// read from with it. A scan leaves the songs of an album whose id is locked where they are, so
// those only the fold held there go at once. It is all or nothing: CodeNotFound names the keys
// no fold holds.
func (l *Library) UnfoldEntity(ctx context.Context, entityType model.MergeEntity, keys ...string) error {
	return l.store.UnfoldEntity(ctx, entityType, keys...)
}

// LockOptions says whose a lock is. The zero value is a person's.
type LockOptions struct {
	// By is who the lock is recorded as set by (FieldProvenance.LockSource). A host putting
	// back a lock it took off names who held it.
	By model.Attribution
}

// Lock marks item fields as protected from enrichment and organize tag write-back, all of
// them or, where one is not a field of the item, none. A field locked already is recorded
// as locked by opts.By from then on. A lock on year lets a file change the day within it,
// which one on date holds.
func (l *Library) Lock(ctx context.Context, pid model.PID, opts LockOptions, fields ...string) error {
	return l.store.LockFields(ctx, pid, opts.By, fields...)
}

// Unlock clears the lock on each field, dropping rows that no longer carry any
// curated state so provenance stays sparse. A field that holds no value is looked up again by
// the next enrichment pass.
func (l *Library) Unlock(ctx context.Context, pid model.PID, fields ...string) error {
	return l.store.UnlockFields(ctx, pid, fields...)
}

// LockEntity locks fields of an artist, a release group or an album without editing them, as
// Lock does an item's: an enrichment pass leaves them alone and an edit needs Force. The
// fields are those EditEntity takes. A lock on an album's or a release group's mbid holds
// its songs as well (EntityEditOptions.Lock), and a sort with no override holds the spelling
// the entity sorts by now. As for an item, a pass writes no locked value
// into the files: one it found and has not written yet takes an edit with WriteBack.
func (l *Library) LockEntity(ctx context.Context, entityType model.MergeEntity, pid model.PID, opts LockOptions, fields ...string) error {
	return l.store.LockEntityFields(ctx, entityType, pid, opts.By, fields...)
}

// UnlockEntity clears the lock on each field and leaves its value as it is, but for one the lock
// alone held, which goes by the files again: a sort, an album's label, catalog number, barcode,
// country or medium, a release group's original date. So do the values of an album whose files
// name another release than the id it was locked to. A field that holds no value, or a group's
// type still the "album" it started as, is looked up again by the next enrichment pass.
func (l *Library) UnlockEntity(ctx context.Context, entityType model.MergeEntity, pid model.PID, fields ...string) error {
	return l.store.UnlockEntityFields(ctx, entityType, pid, fields...)
}

// Provenance returns an item's field provenance: the non-default scalar fields, plus
// an "art" row whenever the item carries a cover of its own, which the store overlays
// from the cover's own attribution. A non-empty result therefore does not mean the item
// was curated or locked; read Source and Locked per row. An item with no cover and no
// curated or locked field returns an empty slice.
func (l *Library) Provenance(ctx context.Context, pid model.PID) ([]model.FieldProvenance, error) {
	return l.store.FieldProvenance(ctx, pid)
}

// EditOptions controls a catalog field edit.
type EditOptions struct {
	// WriteBack also writes the new value into each backing file's on-disk tags. It is
	// off by default, so an edit is catalog-only unless the caller opts in.
	WriteBack bool
	// Lock is the instruction for each edited field's lock, which guards it against
	// enrichment and organize overwrites. A user edit is authoritative, so the CLI
	// states LockOn by default; the zero value leaves the stored lock exactly as it
	// stands, so a caller that formed no lock intent cannot clobber one it never read.
	Lock model.LockChange
	// LockBy is whose lock a LockOn sets, nil for the edit's own.
	LockBy *model.Attribution
	// Force passes a lock for this one edit: every one (model.ForceAll), or one anybody but a
	// person holds (model.ForceServices), so that what a person locked stays. Without it, editing a
	// locked field returns CodeLocked, with model.ReasonUserLock where a person holds the lock. It
	// skips the lock check and nothing else: the lock itself still follows Lock. SkipLocked skips
	// what it does not pass.
	Force model.Force
	// Source is where the values came from; empty records a user edit. A hand edit is
	// a user edit, so the CLI sets neither this nor Provider. A bulk cleanup of
	// spellings (canonical casing, a fixed title) records model.SourceNormalize, so a
	// consumer can tell it from a hand edit. An unlocked user value is re-derived from the
	// file by the next scan that reads it, unless the edit was written back; an enrichment
	// or normalize value stays while the file says nothing for that field.
	Source model.ProvenanceSource
	// Provider names the service that supplied an enrichment value, and is required
	// with that source and refused with any other.
	Provider string
	// SkipLocked applies only to a multi-item batch: a locked item is skipped and
	// reported rather than failing the whole batch. Ignored by a single-item edit.
	SkipLocked bool
	// Album is the album a track goes on, or that it goes off, in the same transaction as the
	// fields. An edit that says so needs no fields. In a per-item batch it is for the entries that
	// name none of their own (model.ItemFieldEdit.Album). Off without WriteBack leaves a file that
	// names the release to take the track back at a later scan (ReleaseStripsOwed). Songs put on an
	// album are among those an edit has to name to rename it in place (model.AlbumTarget).
	Album model.AlbumTarget
	// ArtistIDs gives artists the edited item credits MusicBrainz ids by name, with the fields or in
	// their place (model.ItemFieldEdit.ArtistIDs). In a per-item batch it is for the entries that have
	// none of their own. An artist who keeps another is named in the result of a batch
	// (BatchEditResult.KeptIDs), which EditFields has no room for.
	ArtistIDs map[string]string
}

// Attribution is the store-side value Source and Provider describe. Every option struct
// that carries them exposes it under this name, so a caller crossing the socket sends
// the same value the local path stores rather than re-listing the fields.
func (o EditOptions) Attribution() model.Attribution {
	return model.Attribution{Source: o.Source, Provider: o.Provider}
}

// BatchEditResult reports a multi-item edit's outcome: the items whose catalog edit
// applied, the items skipped because a target field was locked (skip-locked mode),
// and, for a write-back batch, the per-item on-disk write-back failures. The catalog
// edit is atomic; a WriteBackErrors entry means that item's catalog edit stands but
// its file tags did not follow. KeptIDs names each artist the edit gave an id
// (EditOptions.ArtistIDs) that did not take it.
type BatchEditResult struct {
	Edited          []model.PID
	Skipped         []model.PID
	KeptIDs         []model.KeptArtistID
	WriteBackErrors map[model.PID]*WriteBackError
}

// CreditBatchResult reports a batch credit edit's outcome, the credit twin of
// BatchEditResult. Its two lists carry entries rather than pids because an entry is an
// (item, role) pair: one item can be edited under two roles, which a pid list could not
// tell apart. The write-back map still keys on the item alone, since an item's roles are
// mirrored into its files in one pass.
type CreditBatchResult struct {
	Edited          []model.ItemCreditEdit
	Skipped         []model.ItemCreditEdit
	WriteBackErrors map[model.PID]*WriteBackError
}

// EditField edits one metadata field on a track or book item. See EditFields.
func (l *Library) EditField(ctx context.Context, itemPID model.PID, field, value string, opts EditOptions) error {
	return l.EditFields(ctx, itemPID, map[string]string{field: value}, opts)
}

// EditFields applies metadata-field edits to a track or book item. It records
// opts.Source (empty means a user edit) and applies opts.Lock to each field, so
// enrichment and organize leave a locked one alone. Which fields are editable depends on
// the kind, and a field that does not apply to the item's kind is rejected.
//
// A track's artist, album artist or album sent back as it stands is recorded, lock and all,
// and files nothing again, so a form that saves every field leaves a credit stated name by
// name as it is, and a track on its album. Such a credit, like a book's authors and
// narrators, shows as its names joined by commas, and text that still holds one of them is
// read as that list edited: "Alpha, Beta" to "Alpha, Gamma" replaces Beta alone.
//
// opts.Album puts a track on an album by its pid, or takes it off the one it is on, in the same
// transaction as the fields, or with none (model.AlbumTarget). With write-back the track's files
// then take the release and release group ids the album's own files name, or lose those that lead
// back to the album it is off. Without it they are owed.
//
// Another album title takes a track to that album. The MusicBrainz release its file is tagged
// with holds it through any other edit, and not through that one: the file is owed the strip of
// those ids, which the write of the title carries. One that names the album those ids lead to,
// or one keyed on a release id with songs of the same names beside it, puts the track there.
//
// year and date name one value, the item's release date (model.ItemView.Date). year says the
// year alone: a date in that year keeps its day, in the catalog and in the file, and one in
// another year is replaced. date sets exactly what it is given, a year, a month or a day, so
// sending back what ItemView.Date held before an edit undoes the edit. Undone by either, it gives
// each file the date that file had, and a book given the date it has leaves its other parts theirs:
// chapters can come out on days of their own. A date cleared first is set on every part.
//
// explicit is what a track says of its words (model.ItemView.Advisory): a yes, "clean" for the clean
// version of a song, or an empty value for neither. A no takes a yes off and leaves a clean track as it
// is, so a form that knows yes and no alone can be saved whole. An episode's is yes or no.
//
// A track's label, catalog_number, barcode and country are its own word on its edition. Its album has what
// most of its tracks say, or what an edit of the album gave it, which goes into the files of the tracks
// that do not say otherwise (EditEntity). One sent without a lock as the track has it already is no word of
// its own, so a form can be saved whole, a country or a barcode as the file spells it included.
//
// With opts.WriteBack set, the values are also written into the backing files' on-disk
// tags. A tag a scan reads as the value sent is left as it stands, since it can say more than
// the catalog shows: a second comment, genres in a value each. Otherwise a track writes every
// edited scalar to its file, the artist and album artist one value per name where the catalog
// credits several that the text does not split into; a book writes the audiobook tags a scan
// reads back (title to ALBUM, author to ALBUMARTIST, narrator to NARRATOR and COMPOSER, series
// and sequence to GROUPING, the rest under the keys meta.BookFieldTagKeys names) across all its
// parts.
//
// The lists a file keeps beside its artist and album artist, the MusicBrainz ids and the names
// one by one (ARTISTS, ALBUMARTISTS), go with the people credited, since a reader pairs them
// by position. The ids stay for the same people under another spelling. Other people take the
// ids the catalog's user gave them or the file has beside their names, all of them or none,
// and what comes off is kept in the catalog: crediting the earlier people again puts it back,
// unless another program changed the file since. Where some of them have one and somebody has none that
// counts, the write reports who (WriteBackFailure). A locked ARTISTS or ALBUMARTISTS is left.
//
// Write-back runs after the catalog edit has committed, so a file that cannot be
// written (a read-only mount, a permission error, an unrepresentable value, a file
// shared by several items) does not roll the edit back. EditFields then returns a
// *WriteBackError naming the failed files and records a per-file drift diagnostic.
// Surface that as "catalog updated, on-disk tag sync failed", not as a failed edit.
func (l *Library) EditFields(ctx context.Context, itemPID model.PID, edits map[string]string, opts EditOptions) error {
	_, err := l.editFields(ctx, itemPID, edits, opts)
	return err
}

// editFields is EditFields with the artists who did not take the id the edit gave them.
func (l *Library) editFields(ctx context.Context, itemPID model.PID, edits map[string]string, opts EditOptions) ([]model.KeptArtistID, error) {
	prior, err := l.priorTitles(ctx, opts.WriteBack, []model.ItemFieldEdit{{ItemPID: itemPID, Fields: edits}})
	if err != nil {
		return nil, err
	}
	var res model.BatchEditResult
	if opts.Album.Named() || len(opts.ArtistIDs) > 0 {
		res, err = l.store.EditItemsFields(ctx, []model.ItemFieldEdit{{ItemPID: itemPID, Fields: edits, Album: opts.Album, ArtistIDs: opts.ArtistIDs}},
			opts.Attribution(), opts.Lock.By(opts.LockBy), opts.Force, false)
	} else {
		err = l.store.EditItemFields(ctx, itemPID, edits, opts.Attribution(), opts.Lock.By(opts.LockBy), opts.Force)
	}
	if err != nil || !opts.WriteBack {
		return res.KeptIDs, err
	}
	return res.KeptIDs, l.writeBackFields(ctx, itemPID, edits, prior, opts.Album, opts.ArtistIDs)
}

// EditManyFields applies the same field edits to several items in one atomic
// transaction, then optionally mirrors each item's new values into its on-disk tags.
// The catalog edit commits or rolls back as a whole. Write-back is per-item and
// best-effort: a failed sync lands in the result's WriteBackErrors rather than failing
// the batch. With opts.SkipLocked a locked item is skipped instead of failing.
//
// The returned *BatchEditResult is meaningful even when err is non-nil, because the
// catalog batch has already committed and err only reports a non-write-back failure
// during the on-disk pass. Inspect the result's Edited list in that case.
func (l *Library) EditManyFields(ctx context.Context, itemPIDs []model.PID, edits map[string]string, opts EditOptions) (*BatchEditResult, error) {
	each := make([]model.ItemFieldEdit, len(itemPIDs))
	for i, pid := range itemPIDs {
		each[i] = model.ItemFieldEdit{ItemPID: pid, Fields: edits}
	}
	prior, err := l.priorTitles(ctx, opts.WriteBack, each)
	if err != nil {
		return nil, err
	}
	var res model.BatchEditResult
	if (opts.Album.Named() || len(opts.ArtistIDs) > 0) && len(itemPIDs) > 0 {
		// One entry an item, however often it is named.
		var once []model.ItemFieldEdit
		seen := make(map[model.PID]bool, len(each))
		for _, e := range each {
			if !seen[e.ItemPID] {
				seen[e.ItemPID], e.Album, e.ArtistIDs = true, opts.Album, opts.ArtistIDs
				once = append(once, e)
			}
		}
		res, err = l.store.EditItemsFields(ctx, once, opts.Attribution(), opts.Lock.By(opts.LockBy), opts.Force, opts.SkipLocked)
	} else {
		res, err = l.store.EditManyFields(ctx, itemPIDs, edits, opts.Attribution(), opts.Lock.By(opts.LockBy), opts.Force, opts.SkipLocked)
	}
	if err != nil {
		return nil, err
	}
	out := &BatchEditResult{Edited: res.Edited, Skipped: res.Skipped, KeptIDs: res.KeptIDs}
	if !opts.WriteBack {
		return out, nil
	}
	return out, l.batchWriteBack(out, func(pid model.PID) error {
		return l.writeBackFields(ctx, pid, edits, prior, opts.Album, opts.ArtistIDs)
	})
}

// EditItemsFields applies a per-item field-edit map to several items in one atomic
// transaction, where EditManyFields applies one map to every item. The batch commits
// or rolls back together; a duplicate pid or any invalid entry rejects it. Write-back
// then mirrors each item's own map into its tags, best-effort, as EditManyFields does;
// see there for the error contract.
//
// An artist the batch moves whole, every item by them, to a name nobody has is renamed in place
// and keeps their pid and star. One whom a retag or a removal left with no item, and no person marked,
// counts as nobody. Where another artist has the name, or the batch gives it to
// several, the items are by whoever has it, or by a new artist, and each artist left stays as they
// are with no item: EntityPage does not list them, and the items credited back are theirs again. A track
// that gives one name to its artist and to another's album renames its artist, and the album artist is left. A
// release group whose albums are given the title of another is left the same way. GCOrphans sweeps
// one in time unless a person starred, rated, locked or gave it something; RenameEntity and
// Merge are the ways to make the two one.
//
// Credits for work behind tracks hold no rename back: one naming the
// artist on an item the batch leaves alone goes on naming whom it did, and somebody who holds
// the new name by such credits alone, with nothing of their own, joins the artist. The edit says who the items are credited to, so an artist renamed leaves
// behind the id enrichment matched on the name the items left, with what came with it, and
// keeps no alias of that name; an id a hand set stays. A name
// merged into the artist before is parted from it too, and a file read later under it is by an
// artist of that name. Credited back to the name they left, the items make the artist who it
// was there, with the id it had in place of one given it since, and its merged names, and whoever
// has that name in between joins them, unless a person starred, rated, locked or gave that one something. Crediting
// them to one of its merged names is no credit to anybody else, and the artist takes the name
// and keeps the rest. A match approved with the names can bring their ids too
// (model.ItemFieldEdit.ArtistIDs). RenameEntity renames the artist itself instead, and keeps its identity.
func (l *Library) EditItemsFields(ctx context.Context, edits []model.ItemFieldEdit, opts EditOptions) (*BatchEditResult, error) {
	if opts.Album.Named() || len(opts.ArtistIDs) > 0 {
		edits = slices.Clone(edits)
		for i := range edits {
			if !edits[i].Album.Named() {
				edits[i].Album = opts.Album
			}
			if len(edits[i].ArtistIDs) == 0 {
				edits[i].ArtistIDs = opts.ArtistIDs
			}
		}
	}
	prior, err := l.priorTitles(ctx, opts.WriteBack, edits)
	if err != nil {
		return nil, err
	}
	res, err := l.store.EditItemsFields(ctx, edits, opts.Attribution(), opts.Lock.By(opts.LockBy), opts.Force, opts.SkipLocked)
	if err != nil {
		return nil, err
	}
	out := &BatchEditResult{Edited: res.Edited, Skipped: res.Skipped, KeptIDs: res.KeptIDs}
	byPID := make(map[model.PID]model.ItemFieldEdit, len(edits))
	for _, e := range edits {
		byPID[e.ItemPID] = e
	}
	if !opts.WriteBack {
		return out, nil
	}
	return out, l.batchWriteBack(out, func(pid model.PID) error {
		return l.writeBackFields(ctx, pid, byPID[pid].Fields, prior, byPID[pid].Album, byPID[pid].ArtistIDs)
	})
}

// priorTitles reads the titles that items a write-back edit retitles hold before the edit,
// so the write-back can tell a title set to what it was, whose sort tag stays
// (writeBackItem). Nothing is read without a write-back or a title edit.
func (l *Library) priorTitles(ctx context.Context, writeBack bool, edits []model.ItemFieldEdit) (map[model.PID]string, error) {
	if !writeBack {
		return nil, nil
	}
	var pids []model.PID
	for _, e := range edits {
		if _, ok := e.Fields["title"]; ok {
			pids = append(pids, e.ItemPID)
		}
	}
	if len(pids) == 0 {
		return nil, nil
	}
	views, err := l.store.ItemsByPIDs(ctx, pids)
	if err != nil {
		return nil, err
	}
	out := make(map[model.PID]string, len(views))
	for _, v := range views {
		out[v.PID] = v.Title
	}
	return out, nil
}

// batchWriteBack mirrors a committed batch into each edited item's on-disk tags,
// recording a per-item WriteBackError on out instead of failing the rest. write is the
// per-item on-disk pass: the writeBackFields closure both field-edit surfaces pass in.
// write carries the context, and only a canceled one aborts the pass. The catalog batch
// has committed either way, so the caller hands out back alongside it.
func (l *Library) batchWriteBack(out *BatchEditResult, write func(model.PID) error) error {
	for _, pid := range out.Edited {
		if err := recordWriteBack(&out.WriteBackErrors, pid, write(pid)); err != nil {
			return err
		}
	}
	return nil
}

// recordWriteBack files one item's write-back outcome in dst, the result's per-item
// error map. A typed write-back failure joins the map, merging with an earlier one for
// the same item rather than dropping it: the failures concatenate and the edits union,
// so a merged report still names every value whose write did not land. Anything else is
// a hard error the caller aborts on.
func recordWriteBack(dst *map[model.PID]*WriteBackError, pid model.PID, wberr error) error {
	if wberr == nil {
		return nil
	}
	var wbe *WriteBackError
	if !errors.As(wberr, &wbe) {
		return wberr
	}
	if *dst == nil {
		*dst = make(map[model.PID]*WriteBackError)
	}
	if prev, ok := (*dst)[pid]; ok {
		prev.Failures = append(prev.Failures, wbe.Failures...)
		if prev.Edits == nil {
			prev.Edits = wbe.Edits
		} else {
			for f, v := range wbe.Edits {
				if _, held := prev.Edits[f]; !held {
					prev.Edits[f] = v
				}
			}
		}
		return nil
	}
	(*dst)[pid] = wbe
	return nil
}

// WriteBackFailure records one backing file whose on-disk tag write-back did not fully
// apply, with a human-readable reason. Lost says the file was rewritten but did not keep a
// value as given, Key naming its tag when the tag writer said which. Without Lost, Key
// names a custom tag the file refused while the write's other keys went in (SetItemTags),
// and a failure with neither is the whole file's: nothing was written to it.
//
// Code says which refusal this is where a host may act on it: model.ReasonArtistIDUnknown or
// model.ReasonArtistIDUnconfirmed for a list of artist ids.
type WriteBackFailure struct {
	FilePID model.PID     `json:"filePid,omitempty"`
	Path    string        `json:"path,omitempty"`
	Key     string        `json:"key,omitempty"`
	Lost    bool          `json:"lost,omitempty"`
	Reason  string        `json:"reason"`
	Code    waxerr.Reason `json:"code,omitempty"`
}

// WriteBackError reports that a catalog edit committed but its on-disk tag write-back
// did not fully apply. The catalog holds the new values. The named files' tags stay
// out of sync until they are re-written, which is also recorded as a per-file
// diagnostic.
type WriteBackError struct {
	ItemPID  model.PID
	Edits    map[string]string
	Failures []WriteBackFailure
	// landed holds the files whose write went through, a lost value or a refused field
	// beside it included, since a failure is reported per value as well as per file, and
	// written counts the ones it rewrote.
	landed  map[model.PID]bool
	written int
}

// noFiles records that the item had no backing file to write to, and returns the error
// to report. The catalog edit already committed, so an archived item's missing file has
// to read as a skipped write-back rather than a silent success. The entity fan-outs, a
// rename's among them, deliberately do not use it: an entity's member with no file is no
// target to miss, so an empty set there is a clean no-op.
func (e *WriteBackError) noFiles() error {
	e.Failures = append(e.Failures, WriteBackFailure{Reason: "no backing files present to write"})
	return e
}

// result is the outcome of a finished fan-out: the typed error when any file was refused
// or failed, and nil when every one was written. It is the single place a partial on-disk
// sync becomes the error a caller reports, so the same outcome cannot read as a success
// at one write-back and a failure at the next.
func (e *WriteBackError) result() error {
	if len(e.Failures) > 0 {
		return e
	}
	return nil
}

// Error names each file once, however many of its keys or values it refused.
func (e *WriteBackError) Error() string {
	paths := make([]string, 0, len(e.Failures))
	for _, f := range e.Failures {
		if !slices.Contains(paths, f.Path) {
			paths = append(paths, f.Path)
		}
	}
	return "catalog updated, but on-disk tag write-back failed for " +
		strconv.Itoa(len(paths)) + " file(s): " + strings.Join(paths, ", ")
}

// writeBackItemTags fans a set of tag edits across an item's own files, reporting a
// missing file rather than a silent success. It is the whole shape of a write-back whose
// edits are already computed and need nothing between the write and the report: the
// detach's id strip and the acquisition tags. A caller with a step of its own in there,
// such as the book identity re-anchor, drives writeBackFiles directly. settles names the
// owed fields a landed write pays.
func (l *Library) writeBackItemTags(ctx context.Context, op string, itemPID model.PID, tagEdits []meta.TagEdit, settles []string) error {
	return l.writeBackItemFiles(ctx, op, itemPID, settles, wholeFile(func(w *meta.Writer, path string) (*meta.WriteResult, error) {
		return w.Apply(ctx, path, tagEdits)
	}))
}

// writeBackItemFiles is writeBackItemTags with the per-file write supplied by the caller.
func (l *Library) writeBackItemFiles(ctx context.Context, op string, itemPID model.PID, settles []string, apply fileApply) error {
	// Everything here runs after the catalog change committed, so a lookup failure is a
	// write-back failure to report rather than a hard error that would hide it.
	files, err := l.store.ItemFiles(ctx, itemPID)
	if err != nil {
		return writeBackSetupFailure(itemPID, nil, err)
	}
	wbErr := &WriteBackError{ItemPID: itemPID}
	if len(files) == 0 {
		return wbErr.noFiles()
	}
	if err := l.writeBackFiles(ctx, op, model.OriginEdit, files, wbErr, nil, settles, apply); err != nil {
		return err
	}
	return wbErr.result()
}

// fileWrite is what a write-back's per-file write did: res is the rewrite that went in, nil
// when none did; refused names each key the file would not take, with why; settles, when
// not nil, are the owed fields the file pays in place of the call's; strips are the owed
// keys whose strip the write carried (stripOwed).
type fileWrite struct {
	res     *meta.WriteResult
	refused []keyRefusal
	settles []string
	strips  []string
	// picture is set by a write of the file's picture, after which the catalog is told
	// what the file states now (model.FileStateUpdate.Cover).
	picture bool
}

type keyRefusal struct {
	key string
	err error
}

// fileApply is a write-back's write of one file.
type fileApply func(w *meta.Writer, f *model.File) (fileWrite, error)

// wholeFile adapts a write that takes or fails a file whole to writeBackFiles.
func wholeFile(apply func(w *meta.Writer, path string) (*meta.WriteResult, error)) fileApply {
	return func(w *meta.Writer, f *model.File) (fileWrite, error) {
		res, err := apply(w, string(f.Path))
		return fileWrite{res: res}, err
	}
}

// writeBackFiles applies a per-file on-disk write across files, recording every refusal
// or failure on wbErr instead of aborting the rest. It is the shared engine behind every
// write-back fan-out. The caller supplies the file set and an apply closure; this handles
// the shared-or-virtual-file guard, the drift diagnostic, the unrepresented-value
// warning, and the optimistic file-state update, and writes a file backing several
// members once. An apply that took some keys and not others names the refused ones in
// its fileWrite, so each is reported and settled on its own. Only a context cancellation
// is a hard error, and op names the caller in it. A file written by then is recorded all the
// same, and wbErr has it, so a caller finishes what follows from the ones that landed.
//
// origin is the diagnostic writer these rows belong to, and it has to be the caller's
// own: a clean write clears that origin's set for the file, all but what an earlier write
// lost of a tag this one does not name, so a pass borrowing another writer's origin would
// wipe drift it knows nothing about and file its own losses where nobody looks for them.
func (l *Library) writeBackFiles(ctx context.Context, op string, origin model.DiagnosticOrigin, files []model.ItemFileRef, wbErr *WriteBackError, refusals, settles []string, apply fileApply) error {
	w := meta.NewWriter()
	seen := make(map[model.PID]bool, len(files))
	libs, roErr := l.store.Libraries(ctx)
	readOnly := readOnlyIDs(libs)
	roots := make(map[int64]string, len(libs))
	for _, lib := range libs {
		roots[lib.ID] = string(lib.Root)
	}
	covers := scan.NewCovers()
	for _, ref := range files {
		if ref.FilePID != "" {
			if seen[ref.FilePID] {
				continue
			}
			seen[ref.FilePID] = true
		}
		// A canceled context aborts the whole write-back rather than being recorded as a
		// per-file failure, so a genuine cancellation is not masked as a soft warning.
		if err := ctx.Err(); err != nil {
			return waxerr.FromContext(op, err, waxerr.CodeCanceled)
		}
		// The catalog edit is already committed, so a per-file store lookup failure is one
		// more write-back failure to record and move past, not a reason to report the
		// whole edit as failed and hide the committed catalog change.
		file, err := l.store.FileByPID(ctx, ref.FilePID)
		if err != nil {
			l.log.Warn("write-back file lookup", "file", ref.FilePID, "err", err)
			l.recordWriteBackDrift(ctx, origin, ref.FilePID, err.Error())
			wbErr.Failures = append(wbErr.Failures, WriteBackFailure{FilePID: ref.FilePID, Path: string(ref.Path), Reason: err.Error()})
			continue
		}
		path := string(file.Path)
		if reason := readOnlyRefusal(readOnly, roErr, file.LibraryID); reason != "" {
			l.recordWriteBackDrift(ctx, origin, ref.FilePID, reason)
			wbErr.Failures = append(wbErr.Failures, WriteBackFailure{FilePID: ref.FilePID, Path: path, Reason: reason})
			continue
		}

		// A file shared by several items, or one carrying offset windows, must not be
		// rewritten for one item, since its tags belong to the whole file. Refuse it,
		// record the drift, and move on.
		shared, err := l.store.FileSharedOrVirtual(ctx, ref.FilePID)
		if err != nil {
			l.log.Warn("write-back share check", "path", path, "err", err)
			l.recordWriteBackDrift(ctx, origin, ref.FilePID, err.Error())
			wbErr.Failures = append(wbErr.Failures, WriteBackFailure{FilePID: ref.FilePID, Path: path, Reason: err.Error()})
			continue
		}
		if shared {
			const reason = "on-disk tag write-back is unavailable for a file shared by multiple items"
			l.recordWriteBackDrift(ctx, origin, ref.FilePID, reason)
			wbErr.Failures = append(wbErr.Failures, WriteBackFailure{FilePID: ref.FilePID, Path: path, Reason: reason})
			continue
		}

		fw, err := apply(w, file)
		if err != nil {
			if ctx.Err() != nil {
				return waxerr.FromContext(op, ctx.Err(), waxerr.CodeCanceled)
			}
			l.log.Warn("tag write-back", "path", path, "err", err)
			l.recordWriteBackDrift(ctx, origin, ref.FilePID, err.Error())
			wbErr.Failures = append(wbErr.Failures, WriteBackFailure{FilePID: ref.FilePID, Path: path, Reason: err.Error()})
			continue
		}
		// The file is as the write left it, so the catalog follows it whatever ctx does.
		ctx := context.WithoutCancel(ctx)
		fileSettles := settles
		if fw.settles != nil {
			fileSettles = fw.settles
		}
		// Each key the file refused is reported under its key, and the file stops owing what
		// went in and what it can never carry (fw.settles).
		keyed := make([]model.FileDiagnostic, 0, len(fw.refused))
		for _, r := range fw.refused {
			l.log.Warn("tag write-back", "path", path, "key", r.key, "err", r.err)
			wbErr.Failures = append(wbErr.Failures, WriteBackFailure{FilePID: ref.FilePID, Path: path, Key: r.key, Reason: r.err.Error(), Code: waxerr.ReasonOf(r.err)})
			keyed = append(keyed, model.FileDiagnostic{
				Code: model.DiagTagWriteUnsynced, Severity: model.SeverityWarn, TagKey: r.key, Detail: r.err.Error(),
			})
		}
		if fw.res == nil {
			// None went in: like a failed write, the file keeps the drift it had.
			if err := l.store.SettleTagWriteOwed(ctx, ref.FilePID, fileSettles); err != nil {
				l.log.Warn("tag write owed settle", "path", path, "err", err)
			}
			for _, d := range keyed {
				if err := l.store.AddFileDiagnostic(ctx, ref.FilePID, origin, d); err != nil {
					l.log.Warn("write-back drift diagnostic", "file", ref.FilePID, "err", err)
				}
			}
			continue
		}
		res := fw.res
		if wbErr.landed == nil {
			wbErr.landed = map[model.PID]bool{}
		}
		wbErr.landed[ref.FilePID] = true
		// The write landed, so the fields it carried are no longer owed to this file. A
		// value the format could not store is reported below as lost instead.
		if err := l.store.SettleTagWriteOwed(ctx, ref.FilePID, fileSettles); err != nil {
			l.log.Warn("tag write owed settle", "path", path, "err", err)
		}
		if err := l.store.SettleOwedStrips(ctx, ref.FilePID, fw.strips); err != nil {
			l.log.Warn("owed strip settle", "path", path, "err", err)
		}
		// A value the on-disk format cannot store leaves the bytes unchanged but is still
		// a real loss, and WaxLabel reports it as an unrepresented warning even on a
		// no-op. Read the warnings before the no-op gate below so a lost value is recorded
		// as a drift diagnostic and a write-back failure instead of cleared as a clean sync.
		// Seeded with what this item refused to write at all, because a clean write below
		// replaces the file's whole edit-origin diagnostic set: stamping the refusals
		// separately would have this clear them again, and the review queue would read a
		// partly-refused file as fully synced. The early continues above keep their own
		// single reason, which still puts the file in the queue.
		lost := make([]model.FileDiagnostic, 0, len(refusals)+len(keyed)+len(res.Warnings))
		for _, reason := range refusals {
			lost = append(lost, model.FileDiagnostic{
				Code: model.DiagTagWriteUnsynced, Severity: model.SeverityWarn, Detail: reason,
			})
		}
		lost = append(lost, keyed...)
		// The keys of the values this write lost, "" standing for those a warning names no
		// key for, each reported once.
		var lostKeys []string
		for _, wn := range res.Warnings {
			// A landed write whose post-commit step failed: worth a log line, but the
			// tags are on disk and match the catalog, so it is neither a lost value
			// nor drift.
			if wn.Code == meta.PostWriteWarningCode {
				l.log.Warn("tag write-back post-write", "path", path, "warning", wn.Message)
			}
			if wn.Unrepresented {
				if !slices.Contains(lostKeys, wn.Key) {
					lostKeys = append(lostKeys, wn.Key)
				}
				lost = append(lost, model.FileDiagnostic{
					Code: model.DiagTagWriteLost, Severity: model.SeverityWarn,
					TagKey: wn.Key, Detail: wn.Message,
				})
			}
		}
		// With nothing lost the tags it wrote match the catalog, and this clears what the writer
		// left of them before.
		if derr := l.store.PutWriteDiagnostics(ctx, ref.FilePID, origin, res.Named, meta.MergeKeylessDiagnostics(lost)); derr != nil {
			l.log.Warn("write-back diagnostics", "path", path, "err", derr)
		}
		// Only a value this write lost is reported here, under its key. A refusal seeded
		// above was already reported by the caller that refused it, and counting it again
		// would name the same file twice for one cause.
		if len(lostKeys) > 0 {
			l.log.Warn("tag value unrepresented", "path", path, "keys", lostKeys)
		}
		for _, k := range lostKeys {
			wbErr.Failures = append(wbErr.Failures, WriteBackFailure{FilePID: ref.FilePID, Path: path, Key: k, Lost: true,
				Reason: "this file's tags could not be written without loss"})
		}
		if !res.Changed {
			if len(lostKeys) == 0 {
				if err := l.store.SettleUnchangedValues(ctx, ref.FilePID, fileSettles); err != nil {
					l.log.Warn("values after a write-back", "path", path, "err", err)
				}
			}
			if err := l.store.SettleCreditWrites(ctx, ref.FilePID, file.ContentHash, res.Credits); err != nil {
				l.log.Warn("credit lists after a write-back", "path", path, "err", err)
			}
			continue
		}
		wbErr.written++
		// Record the re-tagged size/mtime/hash only when a concurrent scan or move has
		// not touched the file since we read it. A stale row heals on the next scan.
		if _, err := l.store.UpdateFileStateIfUnchanged(ctx, model.FileStateUpdate{
			FilePID:         ref.FilePID,
			ExpectedSize:    file.Size,
			ExpectedMTimeNS: file.MTimeNS,
			NewSize:         res.Size,
			NewMTimeNS:      res.MTimeNS,
			NewContentHash:  res.ContentHash,
			Cover:           coverAfterWrite(covers, roots, file, fw),
			ReleaseIDs:      res.ReleaseIDs,
			Edition:         res.Edition,
			Date:            res.Date,
			Credits:         res.Credits,
		}); err != nil {
			l.log.Warn("edit file-state update", "path", path, "err", err)
		}
	}
	return nil
}

// coverAfterWrite is the cover a file states once a write changed the picture in its
// tags, nil for a write that touched no picture: the picture a read of the written file
// takes from its tags (meta.WriteResult.Cover), or with none there whatever stands beside
// the file. roots holds the library roots by rowid. A file whose library is not among
// them cannot be looked beside: it states the picture in its tags, and with none there
// its cover is left unknown, which the next scan settles.
func coverAfterWrite(covers *scan.Covers, roots map[int64]string, file *model.File, fw fileWrite) *model.FileCover {
	if !fw.picture {
		return nil
	}
	root, ok := roots[file.LibraryID]
	if !ok {
		return &model.FileCover{Art: fw.res.Cover}
	}
	c := covers.Stated(root, string(file.Path), fw.res.Cover)
	return &c
}

// writeBackFields mirrors committed catalog field edits into the backing files' tags.
// Each file is written on its own; a refusal or failure records a drift diagnostic and
// joins a WriteBackError rather than aborting the rest, and a clean write clears any
// drift the file carried before.
//
// A track writes every edited scalar to its file (tagEditsForFields). A book writes the
// audiobook tags the scanner reads back (bookTagEditsForFields) across all of its parts,
// because a book's title and author are the key its parts group by and writing them to
// one part alone would split the book on rescan. An episode is refused.
// prior holds the titles the items had before the edit (priorTitles), album what the edit said
// of the item's, and artistIDs the ids it gave by name.
func (l *Library) writeBackFields(ctx context.Context, itemPID model.PID, edits map[string]string, prior map[model.PID]string, album model.AlbumTarget, artistIDs map[string]string) error {
	// The catalog stored the title trimmed, so a title padded with space is the same one.
	var kept []string
	if t, ok := edits["title"]; ok {
		if was, held := prior[itemPID]; held && was == strings.TrimSpace(t) {
			kept = append(kept, "title")
		}
	}
	return l.writeBackItem(ctx, "waxbin.EditFields", itemPID, itemWrite{edits: edits, kept: kept, itemEdit: true, album: album, artistIDs: artistIDs})
}

// itemWrite is what goes from the catalog into one item's files.
type itemWrite struct {
	// edits are field values, and roles the credits beside them. Either may be empty.
	edits map[string]string
	roles []creditRoleEdit
	// kept names display fields the caller found unchanged, whose sort tags stay.
	kept []string
	// itemEdit is an item or credit edit, for which an item without a file is a write that did not
	// happen.
	itemEdit bool
	// album is what the edit said of a track's album: one it was put on lends the file the ids its own
	// files name, and what leads to one it is off comes off the file.
	album model.AlbumTarget
	// artistIDs are the ids the edit gave by name, for which the lists beside an unchanged credit are
	// made too.
	artistIDs map[string]string
	// pay is set for a payment of what files owe (PayOwed), which is no edit.
	pay *payment
}

// writeBackItem mirrors one item's committed field edits and credit edits into its
// backing files, in a single pass per file. The two halves share a pass because an artist
// rename can produce both on one item (its performing credit and its producer credit), and
// writing them separately would rewrite every file twice, doubling the mtime churn and the
// next scan's work. op names the verb for the drift diagnostics. The
// lists a file keeps beside an artist or album artist, or a book's author, go with whom the
// edit credits (creditLists).
func (l *Library) writeBackItem(ctx context.Context, op string, itemPID model.PID, w itemWrite) error {
	wbErr, err := l.writeItem(ctx, op, itemPID, w)
	if err != nil {
		return err
	}
	return wbErr.result()
}

// writeItem is writeBackItem with the files that landed. It fails only where the write could not run.
func (l *Library) writeItem(ctx context.Context, op string, itemPID model.PID, w itemWrite) (*WriteBackError, error) {
	edits, roles, album := w.edits, w.roles, w.album
	// The reported edit map is both halves: a caller reading it back has to see every
	// value the pass meant to write, whichever surface produced it.
	all := make(map[string]string, len(edits)+len(roles))
	maps.Copy(all, edits)
	// sortFields is keyed by the display field a derived sort hangs off ("artist"), not
	// the credit.<role> spelling, so a credit edit clears a stale ARTISTSORT the way a
	// field edit does.
	sortFields := make(map[string]string, len(edits)+len(roles))
	maps.Copy(sortFields, edits)
	for _, r := range roles {
		all[model.CreditField(r.role)] = strings.Join(r.names, "; ")
		sortFields[string(r.role)] = ""
	}

	// Everything below runs after the catalog edit committed. A setup-lookup error is
	// therefore a write-back failure to report, not a hard error that would make the CLI
	// hide the committed catalog change.
	item, err := l.store.ItemByPID(ctx, itemPID)
	if err != nil {
		return nil, writeBackSetupFailure(itemPID, all, err)
	}
	// A sort tag stays beside a name the edit left as it was: one the catalog still spells
	// after the edit (a name set to what it was, or a spelling locked or edited with it),
	// and one the caller kept, a title set to what it was.
	for _, f := range w.kept {
		delete(sortFields, f)
	}
	for f, spelled := range map[string]string{"artist": item.ArtistSort, "composer": item.ComposerSort,
		"author": item.AuthorSort, "title": item.TitleSort, "album": item.AlbumSort, "album_artist": item.AlbumArtistSort} {
		if spelled != "" {
			delete(sortFields, f)
		}
	}

	edits, roles = creditsAsFields(item, edits, roles)
	var tagEdits []meta.TagEdit
	var credited []meta.Credited
	// refusals are the roles no tag can carry; settles are the owed fields a landed write
	// pays (model.DiagTagWriteOwed).
	var refusals, settles []string
	var ids model.ReleaseIDs // those the album the track was put on lends its file
	switch item.Kind {
	case model.KindTrack:
		lists := map[string][]string{}
		if len(edits) > 0 {
			written := withNumberTotals(edits, item)
			tagEdits, err = tagEditsForFields(written, item)
			if err != nil {
				return nil, err
			}
			settles = slices.Collect(maps.Keys(written))
			// The artists of a credit stated one by one go in name by name, which the text of
			// the field cannot say.
			for _, field := range []string{"artist", "album_artist"} {
				v, ok := edits[field]
				if !ok {
					continue
				}
				names, err := l.store.CreditList(ctx, itemPID, model.ContributorRole(field), strings.TrimSpace(v))
				if err != nil {
					return nil, writeBackSetupFailure(itemPID, all, err)
				}
				if names != nil {
					key, _ := meta.TagKeyForField(field)
					i := slices.IndexFunc(tagEdits, func(e meta.TagEdit) bool { return e.Key == key })
					tagEdits[i].Values, lists[field] = meta.CreditTagValues(key, names), names
				}
			}
		}
		for _, r := range roles {
			key, ok := meta.RoleTagKey(r.role)
			if !ok {
				refusals = append(refusals,
					"no on-disk tag key for role "+string(r.role)+"; the catalog edit was applied")
				continue
			}
			tagEdits = append(tagEdits, meta.CreditEdit(key, r.names))
			settles = append(settles, model.CreditField(r.role))
		}
		for _, field := range []string{"artist", "album_artist"} {
			if v, ok := edits[field]; ok {
				if names := lists[field]; names == nil {
					lists[field] = identity.SplitPerformerCredit(v)
				}
				c, err := l.creditLists(ctx, itemPID, field, lists[field], false)
				if err != nil {
					return nil, writeBackSetupFailure(itemPID, all, err)
				}
				credited = append(credited, c)
			}
		}
		if credited, err = l.carryArtistIDs(ctx, itemPID, credited, w, false); err != nil {
			return nil, writeBackSetupFailure(itemPID, all, err)
		}
		if album.On != "" {
			if ids, err = l.store.AlbumFileIDs(ctx, itemPID); err != nil {
				return nil, writeBackSetupFailure(itemPID, all, err)
			}
			for _, id := range []struct{ value, holds, key, owed string }{
				{ids.Release, item.AlbumMBID, albumIDTagKey, model.OwedAlbumMBID}, {ids.Group, item.ReleaseGroupMBID, groupIDTagKey, model.OwedReleaseGroupMBID},
			} {
				if id.value == "" {
					continue
				}
				tagEdits = append(tagEdits, meta.TagEdit{Key: id.key, Values: []string{id.value}})
				// Where the album was given another since its files were written, that is owed still, as
				// by the rest of them.
				if id.holds == "" || strings.EqualFold(id.value, id.holds) {
					settles = append(settles, id.owed)
				}
			}
		}
	case model.KindBook:
		if len(edits) > 0 {
			// The series name shares its GROUPING tag with the sequence, so read the book's
			// current sequence when the series is edited, to write "<series> #<seq>" and keep
			// the sequence on disk.
			seriesSeq := ""
			if _, editingSeries := edits["series"]; editingSeries {
				detail, derr := l.store.BookByPID(ctx, itemPID)
				if derr != nil {
					return nil, writeBackSetupFailure(itemPID, all, derr)
				}
				seriesSeq = detail.SeriesSeq
			}
			// A display joining several people reads back as one, so they go in as the scanner
			// splits them apart.
			written := maps.Clone(edits)
			for _, role := range []model.ContributorRole{model.RoleAuthor, model.RoleNarrator} {
				v, ok := edits[string(role)]
				if !ok {
					continue
				}
				names, err := l.store.CreditList(ctx, itemPID, role, strings.TrimSpace(v))
				if err != nil {
					return nil, writeBackSetupFailure(itemPID, all, err)
				}
				if names != nil {
					written[string(role)] = strings.Join(names, "; ")
				}
				if role != model.RoleAuthor {
					continue
				}
				// The file holds the author as its album artist.
				if names == nil {
					names = identity.SplitCredits(v)
				}
				c, err := l.creditLists(ctx, itemPID, "album_artist", names, true)
				if err != nil {
					return nil, writeBackSetupFailure(itemPID, all, err)
				}
				credited = append(credited, c)
			}
			tagEdits = bookTagEditsForFields(written, seriesSeq, item.Date)
			settles = slices.Collect(maps.Keys(edits))
		}
		if credited, err = l.carryArtistIDs(ctx, itemPID, credited, w, true); err != nil {
			return nil, writeBackSetupFailure(itemPID, all, err)
		}
		for _, r := range roles {
			refusals = append(refusals, "on-disk credit write-back for the "+string(r.role)+
				" role is not supported for books; the catalog edit was applied")
		}
	default:
		what := "tag"
		if len(edits) == 0 {
			what = "credit"
		}
		return nil, l.refuseWriteBack(ctx, itemPID, all,
			"on-disk "+what+" write-back is not supported for "+string(item.Kind)+" items; the catalog edit was applied")
	}

	// Every part of a book, not just the primary: its title and author are the key the
	// scanner groups its parts by, so writing them to one part alone would split a
	// multi-file book on the next rescan. The catalog reads a book's metadata from the
	// primary, so the same tags elsewhere are inert but keep every part on one key.
	files, err := l.store.ItemFiles(ctx, itemPID)
	if err != nil {
		return nil, writeBackSetupFailure(itemPID, all, err)
	}
	wbErr := &WriteBackError{ItemPID: itemPID, Edits: all}
	if len(files) == 0 && !w.itemEdit {
		// A deleted item the rename took along with the rest of its entity.
		return wbErr, nil
	}
	// What a scan takes a book's key from, whichever of its files are written.
	first := model.PID("")
	if len(files) > 0 {
		first = files[0].FilePID
	}
	if w.pay != nil {
		files = slices.DeleteFunc(files, func(ref model.ItemFileRef) bool { return !w.pay.files[ref.FilePID] })
		tagEdits, settles = append(tagEdits, w.pay.values...), append(settles, w.pay.settles...)
	}
	if len(tagEdits) == 0 && len(credited) == 0 && !album.Named() && w.pay == nil {
		// Nothing to write, so the refusals are the whole outcome and stamp their own
		// drift. With a write to follow they instead ride into it, since that write
		// replaces the file's edit-origin diagnostics wholesale.
		for _, reason := range refusals {
			l.noteRefusal(ctx, files, wbErr, reason)
		}
		return wbErr, nil
	}
	for _, reason := range refusals {
		noteRefusalFailures(files, wbErr, reason)
	}
	tagEdits, cleared, err := l.appendDerivedSortClears(ctx, itemPID, item.Kind, sortFields, tagEdits)
	if err != nil {
		return nil, writeBackSetupFailure(itemPID, all, err)
	}
	// A file the write clears a stale spelling from no longer lags a catalog that holds none.
	settles = append(settles, cleared...)
	if len(files) == 0 {
		return nil, wbErr.noFiles()
	}
	// Another album takes along with the old title the ids of the release the file was on, and what
	// enrichment wrote by them. So does another release id of a book's.
	var strips []string
	reanchor := bookIdentityEdited(edits)
	if _, ok := edits["album"]; (ok || album.Named()) && item.Kind == model.KindTrack {
		strips = slices.Concat(releaseIDsOwed, foundValuesOwed)
	} else if _, ok := edits["mbid"]; ok && item.Kind == model.KindBook {
		strips = model.BookReleaseFields()
		reanchor = reanchor || l.stripsOwed(ctx, files, nil, "asin", "isbn") > 0
	}
	if w.pay != nil {
		strips = append(strips, slices.DeleteFunc(slices.Clone(w.pay.strips), func(k string) bool { return slices.Contains(strips, k) })...)
		reanchor = reanchor || item.Kind == model.KindBook && (slices.Contains(strips, "asin") || slices.Contains(strips, "isbn"))
	}
	var dates map[model.PID]string
	_, year := edits["year"]
	if _, date := edits["date"]; year || date {
		if dates, err = l.store.FileDates(ctx, itemPID); err != nil {
			return nil, writeBackSetupFailure(itemPID, all, err)
		}
	}
	// The files that keep a date of their own are written apart from the rest.
	var cut error
	for rest := files; len(rest) > 0 && cut == nil; {
		date, own := dates[rest[0].FilePID]
		var group, after []model.ItemFileRef
		for _, ref := range rest {
			if dates[ref.FilePID] == date {
				group = append(group, ref)
			} else {
				after = append(after, ref)
			}
		}
		written := tagEdits
		if own {
			written = onDate(tagEdits, date)
		}
		cut, rest = l.stripOwed(ctx, op, group, strips, written, credited, refusals, settles, wbErr), after
	}
	if album.Off && cut == nil {
		// An album that its group's id alone tied went along with the last of its own songs, and so did
		// those put on it, whose files give up what it lent them (store.GuestFiles).
		guests, err := l.store.GuestFiles(ctx, itemPID)
		if err != nil {
			return nil, writeBackSetupFailure(itemPID, all, err)
		}
		cut = l.stripOwed(ctx, op, guests, strips, nil, nil, nil, nil, wbErr)
	}
	ctx = context.WithoutCancel(ctx) // what follows from the files written is due after a cancel too

	// A book's title and author are its identity anchor, so writing them to disk would
	// make the next scan --force re-key the book to a new pid and drop its locks. An author
	// credit writes the same ALBUMARTIST. Re-anchor to the file's post-write value instead:
	// it reads the file's actual state, so a partial write-back failure is safe and a part
	// still holding the old value is a no-op.
	if item.Kind == model.KindBook && reanchor {
		l.reanchorBookIdentity(ctx, itemPID, first)
	}
	// A track's recording id is its key, so one that landed in its primary file moves the
	// key with it.
	if v, ok := edits["mbid"]; ok && item.Kind == model.KindTrack && wbErr.landed[item.FilePID] {
		if _, err := l.store.RekeyTrack(ctx, itemPID, strings.TrimSpace(v)); err != nil {
			l.log.Warn("track identity re-key", "item", itemPID, "err", err)
		}
	}
	// An id the album has from enrichment is one its next tag write need not put there.
	for _, id := range []struct {
		et             model.MergeEntity
		pid            model.PID
		written, holds string
	}{{model.MergeAlbum, item.AlbumPID, ids.Release, item.AlbumMBID}, {model.MergeReleaseGroup, item.ReleaseGroupPID, ids.Group, item.ReleaseGroupMBID}} {
		if id.written == "" || !strings.EqualFold(id.written, id.holds) {
			continue
		}
		if err := l.store.SettleEntityIDWrite(ctx, id.et, id.pid, wbErr.landedOf(files)); err != nil {
			l.log.Warn("release id settle", "item", itemPID, "err", err)
		}
	}
	if cut != nil {
		return wbErr, cut
	}
	return wbErr, nil
}

// creditLists is whom an item's edit credits in a field of its file, "artist" or "album_artist",
// for the lists the file keeps beside that credit.
func (l *Library) creditLists(ctx context.Context, itemPID model.PID, field string, names []string, book bool) (meta.Credited, error) {
	c := meta.Credited{Field: field, Book: book, Lookup: l.lookupArtist(ctx)}
	var err error
	if c.Artists, err = l.store.CreditArtists(ctx, names); err != nil {
		return c, err
	}
	c.KeepEach, err = l.store.IsFieldLocked(ctx, itemPID, model.TagLockField(model.CreditListTagKey(field)))
	return c, err
}

// carryArtistIDs has the lists beside an item's credits made for the ids an edit gave by name, or for
// those its files owe, beside the credits it did not change too. An id an edit gave counts for these
// files, whatever the artist has, unless another edit or a lock gave them another or none.
func (l *Library) carryArtistIDs(ctx context.Context, itemPID model.PID, credited []meta.Credited, w itemWrite, book bool) ([]meta.Credited, error) {
	if len(w.artistIDs) == 0 && (w.pay == nil || !w.pay.artistIDs) {
		return credited, nil
	}
	ids := make(map[string]string, len(w.artistIDs))
	for name, id := range w.artistIDs {
		ids[identity.NameKey(name)] = strings.ToLower(strings.TrimSpace(id))
	}
	carry := func(a model.CreditArtist) model.CreditArtist {
		if a.Given {
			return a
		}
		for _, key := range append([]string{identity.NameKey(a.Name)}, a.Keys...) {
			if id := ids[key]; id != "" {
				a.MBID, a.Given, a.Found = id, true, false
				break
			}
		}
		return a
	}
	credits, err := l.store.ItemCredits(ctx, itemPID)
	if err != nil {
		return nil, err
	}
	for _, field := range []string{"artist", "album_artist"} {
		i := slices.IndexFunc(credited, func(c meta.Credited) bool { return c.Field == field })
		if i < 0 {
			role := model.ContributorRole(field)
			if book {
				role = model.RoleAuthor
			}
			var names []string
			for _, c := range credits {
				if c.Role == role {
					names = append(names, c.Name)
				}
			}
			c, err := l.creditLists(ctx, itemPID, field, names, book)
			if err != nil {
				return nil, err
			}
			i, credited = len(credited), append(credited, c)
		}
		c := &credited[i]
		c.Relist = true
		for j, a := range c.Artists {
			c.Artists[j] = carry(a)
		}
		lookup := c.Lookup
		c.Lookup = func(name string) (model.CreditArtist, error) {
			a, err := lookup(name)
			return carry(a), err
		}
	}
	return credited, nil
}

// lookupArtist finds the artist the catalog files one name under (meta.Credited.Lookup).
func (l *Library) lookupArtist(ctx context.Context) func(string) (model.CreditArtist, error) {
	return func(name string) (model.CreditArtist, error) {
		as, err := l.store.CreditArtists(ctx, []string{name})
		if err != nil {
			return model.CreditArtist{}, err
		}
		return as[0], nil
	}
}

// applyCredited writes edits to a file with the lists beside each of credited, which take what
// the catalog remembers of the file.
func (l *Library) applyCredited(ctx context.Context, w *meta.Writer, f *model.File, edits []meta.TagEdit, credited []meta.Credited) (*meta.WriteResult, error) {
	if len(credited) > 0 {
		of, err := l.store.FileCredits(ctx, f.PID)
		if err != nil {
			return nil, err
		}
		edits = slices.Clone(edits)
		for _, c := range credited {
			c.Taken, c.Beside, c.GaveUp = of.Taken[c.Field], of.Taken[model.OtherCredit(c.Field)], of.GaveUp
			edits = append(edits, c.Edit())
		}
	}
	return w.Apply(ctx, string(f.Path), edits)
}

// appendDerivedSortClears adds the tag clears that keep a file's sort spellings in step
// with a display-name edit. Editing a title, an artist, an album, an album artist, a
// composer or a book's author drops the spelling beside it in the catalog, but a stale
// TITLESORT, ARTISTSORT, ALBUMSORT, ALBUMARTISTSORT or COMPOSERSORT left in the file
// would feed it back on the next scan. A sort the caller edited explicitly wins, and a
// locked sort keeps its tag. It returns the sort fields whose cleared tag pays an owed
// row where it lands.
func (l *Library) appendDerivedSortClears(ctx context.Context, itemPID model.PID, kind model.Kind, edits map[string]string, tagEdits []meta.TagEdit) ([]meta.TagEdit, []string, error) {
	var settles []string
	for _, p := range meta.DerivedSortPairs(kind) {
		if _, edited := edits[p.Field]; !edited {
			continue
		}
		if _, explicit := edits[p.SortField]; explicit {
			continue
		}
		locked, err := l.store.IsFieldLocked(ctx, itemPID, p.SortField)
		if err != nil {
			return nil, nil, err
		}
		if locked {
			continue
		}
		if !slices.Contains(settles, p.SortField) {
			settles = append(settles, p.SortField)
		}
		// The sort of the album or the artist of that name can be in the same write (PayOwed).
		if !slices.ContainsFunc(tagEdits, func(e meta.TagEdit) bool { return e.Key == p.TagKey }) {
			tagEdits = append(tagEdits, meta.TagEdit{Key: p.TagKey})
		}
	}
	return tagEdits, settles, nil
}

// bookIdentityEdited reports whether an edit touched a field identity.BookKey reads, so
// its on-disk write-back needs an identity re-anchor. Every one of them reaches disk:
// without the re-anchor an edit stamps a new value onto the files while the stored key
// stays behind, so the next scan resolves a different item and orphans this one's pid,
// play state, and locks.
func bookIdentityEdited(edits map[string]string) bool {
	for _, f := range []string{"title", "author", "asin", "isbn", "edition"} {
		if _, ok := edits[f]; ok {
			return true
		}
	}
	return false
}

// reanchorBookIdentity recomputes a book's identity key from the current on-disk state
// of one of its files, so a later scan --force resolves the same item. It reads the
// file's actual tags, so it self-corrects: a write-back that did not land leaves the old
// title in place and the re-key is a no-op. Best-effort, running after the catalog edit
// committed, so a failure is logged rather than surfaced.
func (l *Library) reanchorBookIdentity(ctx context.Context, itemPID, filePID model.PID) {
	file, err := l.store.FileByPID(ctx, filePID)
	if err != nil {
		l.log.Warn("book re-anchor file lookup", "item", itemPID, "err", err)
		return
	}
	fm, err := meta.NewReader().ReadTags(ctx, string(file.Path))
	if err != nil {
		l.log.Warn("book re-anchor read", "item", itemPID, "err", err)
		return
	}
	// An empty key means the file now has no title/author, so the scanner would fall back
	// to an essence-anchored key. Leave the stored key alone rather than guess the essence
	// fallback here; clearing both identity fields is a degenerate edit. A file whose tags
	// name no book title (no ALBUM) keeps the key it has too: the scan keeps such a file in
	// the book it backs rather than keying it on its own title or file name.
	meta.PromoteBookFields(&fm.Tags)
	// An identifier the file is to give up says nothing of the book, as the scan reads it.
	for field, value := range map[string]*string{"asin": &fm.Tags.ASIN, "isbn": &fm.Tags.ISBN} {
		strips, err := l.store.OwedStrips(ctx, field, []model.PID{filePID})
		if err != nil {
			l.log.Warn("book re-anchor strips", "item", itemPID, "err", err)
			return
		}
		if slices.ContainsFunc(strips[filePID].Values, func(v string) bool { return strings.EqualFold(v, *value) }) {
			*value = ""
		}
	}
	newKey := scan.BookIdentityKey(fm.Tags)
	if newKey == "" || (strings.TrimSpace(fm.Tags.Album) == "" && strings.HasPrefix(newKey, "book:")) {
		return
	}
	if _, err := l.store.RekeyBook(ctx, itemPID, newKey); err != nil {
		l.log.Warn("book identity re-anchor", "item", itemPID, "err", err)
	}
}

// bookTagEditsForFields maps committed book field edits to the on-disk tags the
// audiobook scanner reads back, so a book edit round-trips through a rescan. seriesSeq
// is the book's current sequence, folded into the GROUPING value only when "series" is
// among the edits, and date the one the edit left it with (yearTagEdit). A value empty after
// trimming clears its tag, and with it any key the reader folds into the same field
// (meta.BookFieldClearKeys).
func bookTagEditsForFields(edits map[string]string, seriesSeq, date string) []meta.TagEdit {
	out := make([]meta.TagEdit, 0, len(edits))
	add := func(key, value string) {
		e := meta.TagEdit{Key: key, Book: true}
		if v := strings.TrimSpace(value); v != "" {
			e.Values = []string{v}
		}
		out = append(out, e)
	}
	for field, value := range edits {
		// The catalog stored the normalized form (editfield.go), so write that and not
		// the caller's raw string: a hyphenated ISBN on disk is read back verbatim by
		// the next rescan and undoes the normalization. Same reason the track twin
		// normalizes; a value that fails its check is written as given, matching there.
		if v, ok := model.NormalizeIdentifierField(field, strings.TrimSpace(value)); ok {
			value = v
		}
		if field == "year" && strings.TrimSpace(value) != "" {
			if e, ok := yearTagEdit(edits, date); ok {
				e.Book = true
				out = append(out, e)
			}
			continue
		}
		if field == "series" {
			// The series name and sequence share one GROUPING tag; pack them so a rescan
			// splits them back apart into the same name and sequence.
			add(meta.BookSeriesTagKey, meta.PackSeriesGrouping(value, seriesSeq))
			continue
		}
		keys, ok := meta.BookFieldTagKeys(field)
		if !ok {
			continue
		}
		for _, k := range keys {
			add(k, value)
		}
		if strings.TrimSpace(value) == "" {
			for _, k := range meta.BookFieldClearKeys(field) {
				add(k, "")
			}
		}
	}
	return out
}

// refuseWriteBack reports that write-back was not attempted for an item, such as a
// book whose on-disk tag conventions need their own design. The catalog edit already
// committed, so it records a drift diagnostic on each backing file and returns a
// WriteBackError, the same shape the per-file refusal path returns.
func (l *Library) refuseWriteBack(ctx context.Context, itemPID model.PID, edits map[string]string, reason string) error {
	wbErr := &WriteBackError{ItemPID: itemPID, Edits: edits}
	files, err := l.store.ItemFiles(ctx, itemPID)
	if err != nil {
		// The catalog edit already committed, so report the refusal as a setup failure
		// rather than a hard error that would mask it.
		return writeBackSetupFailure(itemPID, edits, err)
	}
	l.noteRefusal(ctx, files, wbErr, reason)
	return wbErr
}

// noteRefusal records one refusal reason against an item's files: a drift diagnostic
// and a failure per file, or a single file-less failure for an archived item, so the
// caller never reads a refusal as a silent success. It is the body refuseWriteBack
// shares with the credit write-back, which refuses one role while writing another.
func (l *Library) noteRefusal(ctx context.Context, files []model.ItemFileRef, wbErr *WriteBackError, reason string) {
	for _, ref := range files {
		l.recordWriteBackDrift(ctx, model.OriginEdit, ref.FilePID, reason)
	}
	noteRefusalFailures(files, wbErr, reason)
}

// noteRefusalFailures is noteRefusal's reporting half alone, for a caller that goes on to
// write the same files: writeBackFiles replaces a file's edit-origin diagnostics, so the
// drift has to be handed to it rather than stamped ahead of it and cleared.
func noteRefusalFailures(files []model.ItemFileRef, wbErr *WriteBackError, reason string) {
	if len(files) == 0 {
		wbErr.Failures = append(wbErr.Failures, WriteBackFailure{Reason: reason})
		return
	}
	for _, ref := range files {
		wbErr.Failures = append(wbErr.Failures, WriteBackFailure{FilePID: ref.FilePID, Path: string(ref.Path), Reason: reason})
	}
}

// recordWriteBackDrift stamps a queryable diagnostic that a file's on-disk tags are
// out of sync with the catalog because write-back did not apply, so WaxDeck's review
// queue can find it. It is recorded under the writer's origin, beside whatever that
// writer's last landed write left, since a write that did not apply proves nothing
// about the file. It is best-effort, and a diagnostic write failure is logged rather
// than surfaced.
func (l *Library) recordWriteBackDrift(ctx context.Context, origin model.DiagnosticOrigin, filePID model.PID, detail string) {
	d := model.FileDiagnostic{
		Code:     model.DiagTagWriteUnsynced,
		Severity: model.SeverityWarn,
		Detail:   detail,
	}
	if err := l.store.AddFileDiagnostic(ctx, filePID, origin, d); err != nil {
		l.log.Warn("write-back drift diagnostic", "file", filePID, "err", err)
	}
}

// tagEditsForFields turns committed field edits into on-disk tag edits. Each tag key
// comes from meta.TagKeyForField, the source of truth shared with organize. Values are
// trimmed, and an identifier, a label or a country is taken as the edit left the item with it, which can be
// the file's own form of it, so nothing can put the tag out of step with the
// column. An empty value clears the tag, and any other key the reader folds into the
// field (meta.TrackFieldClearKeys). item is the track as the edit left it, whose date goes with
// a year (yearTagEdit) and whose advisory says what a yes or a no came to. An unmapped field is a
// programming error and returns CodeInternal.
func tagEditsForFields(edits map[string]string, item *model.ItemView) ([]meta.TagEdit, error) {
	out := make([]meta.TagEdit, 0, len(edits))
	for field, value := range edits {
		key, ok := meta.TagKeyForField(field)
		if !ok {
			return nil, waxerr.New(waxerr.CodeInternal, "waxbin.EditFields", "no tag key for field: "+field)
		}
		if held, ok := map[string]string{"isrc": item.ISRC, "label": item.Label, "catalog_number": item.CatalogNumber, "barcode": item.Barcode, "country": item.Country}[field]; ok {
			value = held
		} else if v, ok := model.NormalizeIdentifierField(field, strings.TrimSpace(value)); ok {
			value = v
		}
		e := meta.TagEdit{Key: key}
		// compilation is a flag: normalize whatever spelling the user gave to the
		// canonical "1"/"0" the COMPILATION tag expects (the store has already
		// validated it is a boolean), and always write it rather than clearing.
		if field == "compilation" {
			e.Values = []string{compilationTagValue(value)}
		} else if field == "explicit" {
			if v := item.Advisory.TagValue(); v != "" {
				e.Values = []string{v}
			}
		} else if v := strings.TrimSpace(value); v != "" {
			e.Values = []string{v}
			if field == "label" || field == "catalog_number" {
				e.Values = model.EditionValues(v)
			}
			if field == "year" {
				if e, ok = yearTagEdit(edits, item.Date); !ok {
					continue
				}
			}
		}
		out = append(out, e)
		if len(e.Values) == 0 {
			for _, k := range meta.TrackFieldClearKeys(field) {
				out = append(out, meta.TagEdit{Key: k})
			}
		}
	}
	return out, nil
}

// yearTagEdit is the write of an edited year, beside the date the edit left the item with, whose day
// a file of another year takes too. ok is false where the edit gives the date itself, which says it.
func yearTagEdit(edits map[string]string, date string) (e meta.TagEdit, ok bool) {
	if _, dated := edits["date"]; dated {
		return e, false
	}
	year, _ := strconv.Atoi(strings.TrimSpace(edits["year"])) // the store parsed it
	return meta.YearEdit(year, date), true
}

// onDate is an item's edits as a file with a date of its own takes them: that date in place of the
// item's, or of the clear of an item that has none.
func onDate(edits []meta.TagEdit, date string) []meta.TagEdit {
	dates := append(meta.TrackFieldClearKeys("date"), meta.DateTagKey)
	out := slices.DeleteFunc(slices.Clone(edits), func(e meta.TagEdit) bool { return slices.Contains(dates, e.Key) })
	return append(out, meta.TagEdit{Key: meta.DateTagKey, Values: []string{date}})
}

// withNumberTotals adds, beside a written track or disc number, the total the catalog
// now holds for it when the edit did not name one, so the file never keeps a stale pair:
// the store clears a total a renumbering passed, and a file left carrying the old one
// would hand it back on the next rescan. edits is not modified.
func withNumberTotals(edits map[string]string, item *model.ItemView) map[string]string {
	var out map[string]string
	for _, p := range []struct {
		number, total string
		value         int
	}{{"track_no", "track_total", item.TrackTotal}, {"disc_no", "disc_total", item.DiscTotal}} {
		_, renumbered := edits[p.number]
		_, named := edits[p.total]
		if !renumbered || named {
			continue
		}
		if out == nil {
			out = maps.Clone(edits)
		}
		out[p.total] = ""
		if p.value > 0 {
			out[p.total] = strconv.Itoa(p.value)
		}
	}
	if out == nil {
		return edits
	}
	return out
}

// compilationTagValue maps a validated boolean edit value to the "1"/"0" the
// COMPILATION tag uses, via the SAME vocabulary the store validated it against (so a
// spelling the store accepts can never write the wrong tag). The store rejects an
// un-parseable value before write-back, so ok is always true here.
func compilationTagValue(value string) string {
	if v, _ := model.ParseBoolValue(value); v {
		return "1"
	}
	return "0"
}

// writeBackSetupFailure wraps a store-lookup error hit while preparing a write-back
// into a WriteBackError. The catalog edit already committed, so the caller needs to
// learn that the edit stands and only the on-disk sync could not run. A canceled lookup
// is the cancel itself, which ends the write-back.
func writeBackSetupFailure(itemPID model.PID, edits map[string]string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return waxerr.FromContext("waxbin.writeBack", err, waxerr.CodeCanceled)
	}
	return &WriteBackError{
		ItemPID: itemPID, Edits: edits,
		Failures: []WriteBackFailure{{Reason: "write-back could not run: " + err.Error()}},
	}
}

// OrganizeOptions picks the layout an organize uses. With neither field set, each
// library lays out under its own configured profile.
type OrganizeOptions struct {
	// ProfileName lays every library out under the named profile.
	ProfileName string
	// Profile lays every library out under this profile, validated first and never
	// added to the Library's set. It is for an embedder alone: the proxy's run_organize
	// carries a name.
	Profile *organize.Profile
	// SkipDiskCheck makes PlanOrganize plan from the catalog alone
	// (organize.PlanOptions.SkipDiskCheck), for a quick look at where files belong.
	// Organize and RunOrganize refuse it, since they move what they plan with no second
	// look; ApplyOrganize looks at the disk again before it moves anything.
	SkipDiskCheck bool
}

// PlanOrganize computes a dry-run move plan for the selected items across every
// managed library, routing each item to the library whose root already contains it.
// Roots are non-overlapping, so kind routing is implicit in the current file path.
// A single managed library behaves exactly as before. opts overrides each library's
// configured profile; setting both of its fields is CodeInvalid. q selects items with a
// file and scopes libraries by primary_library: `library` is refused and a library the
// rule names must exist (see fileOpItems).
func (l *Library) PlanOrganize(ctx context.Context, q query.Query, opts OrganizeOptions) (*organize.Plan, error) {
	const op = "Library.PlanOrganize"
	if err := checkOrganizeOptions(op, opts); err != nil {
		return nil, err
	}
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	managed, err := managedOf(libs)
	if err != nil {
		return nil, err
	}
	// The album years a plan files tracks under are settled ones, should a scan's settle
	// have failed and left them behind.
	if !l.store.ReadOnly() {
		if _, err := l.store.SettleRollups(ctx); err != nil {
			return nil, err
		}
	}
	// Organize acts on catalog rows; a per-user filter in q resolves against the default
	// user, and the rule scopes libraries by placement (see fileOpItems).
	items, err := l.fileOpItems(ctx, op, q, libs)
	if err != nil {
		return nil, err
	}
	merged := &organize.Plan{Profile: opts.ProfileName, DiskChecked: !opts.SkipDiskCheck}
	if opts.Profile != nil {
		merged.Profile = opts.Profile.Name
	}
	var albums, artists []model.PID
	for _, it := range items {
		if it.AlbumPID != "" {
			albums = append(albums, it.AlbumPID)
		}
		for _, p := range []model.PID{it.ArtistPID, it.AlbumArtistPID} {
			if p != "" {
				artists = append(artists, p)
			}
		}
	}
	years, err := l.store.AlbumYears(ctx, albums)
	if err != nil {
		return nil, err
	}
	names, err := l.store.EntityNames(ctx, read.EntityArtist, artists)
	if err != nil {
		return nil, err
	}
	titles, err := l.store.EntityNames(ctx, read.EntityAlbum, albums)
	if err != nil {
		return nil, err
	}
	maps.Copy(names, titles)
	set := l.profileSet()
	for _, lib := range managed {
		if lib.ReadOnly {
			merged.ReadOnlyLibraries++
			continue
		}
		// Default to the library's configured profile so a root registered
		// `:managed:...:waxbin-native` lays out as waxbin-native without repeating
		// --profile; an explicit profile overrides it for every library.
		var prof organize.Profile
		if opts.Profile != nil {
			prof = *opts.Profile
		} else if prof, err = libraryProfile(set, op, lib, opts.ProfileName); err != nil {
			return nil, err
		}
		// organize.Plan filters items to those under this library's root, so passing the
		// full item set to each library partitions the work by current location.
		p, err := l.organizer.Plan(ctx, lib, prof, items, organize.PlanOptions{AlbumYears: years, Names: names, SkipDiskCheck: opts.SkipDiskCheck})
		if err != nil {
			return nil, err
		}
		merged.Actions = append(merged.Actions, p.Actions...)
		// Enable tag-write on the merged plan if any library's profile enabled it; each
		// action already carries its own (possibly empty) TagFields, so the executor
		// writes tags only where the source library asked for them.
		merged.TagWrite = merged.TagWrite || p.TagWrite
		if len(managed) == 1 {
			merged.Root, merged.LibraryPID, merged.Profile = p.Root, p.LibraryPID, p.Profile
		}
	}
	// PID stamping is a library-wide, managed-only identity feature; organize only
	// ever plans managed-root files, so it is safe to enable across the merged plan.
	merged.StampPID = l.opts.StampItemPID
	return merged, nil
}

// checkOrganizeOptions refuses a profile named and passed at once, and a passed one
// that does not validate.
func checkOrganizeOptions(op string, opts OrganizeOptions) error {
	if opts.Profile == nil {
		return nil
	}
	if opts.ProfileName != "" {
		return waxerr.New(waxerr.CodeInvalid, op, "name a profile or pass one, not both")
	}
	return opts.Profile.Validate()
}

// Profiles lists the organization profiles in effect (the built-ins plus the custom
// profiles from Options.Profiles or the last SetProfiles), each as a plan resolves it,
// sorted by name.
func (l *Library) Profiles() []organize.Profile { return l.profileSet().All() }

// SetProfiles replaces the custom organization profiles, validated exactly as Open
// validates Options.Profiles, and takes effect for the next plan. It refuses,
// keeping the current set, when a registered managed library names a profile the new
// set would not define. Nothing is persisted: pass the same profiles to Open to keep them
// across a restart.
func (l *Library) SetProfiles(ctx context.Context, defs []config.ProfileDef) error {
	const op = "Library.SetProfiles"
	set, err := organize.NewProfileSet(toOrganizeProfiles(defs))
	if err != nil {
		return err
	}
	l.rootMu.Lock()
	defer l.rootMu.Unlock()
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return err
	}
	for _, lib := range libs {
		if knownProfile(set, op, lib.DisplayRoot, lib.Mode, lib.Profile) != nil {
			return waxerr.New(waxerr.CodeInvalid, op, fmt.Sprintf(
				"library %s (%s) names organization profile %q, which the new set does not define",
				lib.PID, lib.DisplayRoot, lib.Profile))
		}
	}
	l.profileMu.Lock()
	l.profiles = set
	l.profileMu.Unlock()
	return nil
}

// toOrganizeProfiles converts config profile defs to organize profiles. The
// organize package validates the templates when building the set.
func toOrganizeProfiles(defs []config.ProfileDef) []organize.Profile {
	if len(defs) == 0 {
		return nil
	}
	out := make([]organize.Profile, 0, len(defs))
	for _, d := range defs {
		out = append(out, organize.Profile{
			Name: d.Name, Music: d.Music, Audiobook: d.Audiobook,
			Podcast: d.Podcast, TagWrite: d.TagWrite, CompilationFolder: d.CompilationFolder,
		})
	}
	return out
}

// ApplyOrganize executes a plan under an "organize"-scoped job and records its report on
// the job. The plan is checked again first, since disk and catalog may have moved on
// since it was made: a hold whose cause has gone is lifted, a move in a library flagged
// read-only since then is held, and so is one whose destination something now holds.
//
// An album goes with its files under the pid it has, and stays one album when they go to
// several folders. One whose files all go to the folder of another album of the same artist
// and title becomes one with it.
func (l *Library) ApplyOrganize(ctx context.Context, plan *organize.Plan) (*organize.Report, error) {
	var rep *organize.Report
	_, err := l.jobs.Run(ctx, jobs.Spec{Kind: "organize", Scope: fsMutateScope}, func(ctx context.Context, h *jobs.Handle) error {
		libs, err := l.store.Libraries(ctx)
		if err != nil {
			return err
		}
		live := *plan
		live.Actions = slices.Clone(plan.Actions)
		live.Reopen()
		for i := range live.Actions {
			a := &live.Actions[i]
			if !a.Skip && readOnlyLibraryAt(libs, a.SrcBytes) != nil {
				a.Skip, a.Code, a.Reason = true, organize.HoldReadOnly, model.ReasonLibraryReadOnly
			}
			// A plan built without roots (by hand, or before actions carried them) takes
			// each file's library, which the cover pass and the prune need.
			if lib := libraryAt(libs, a.SrcBytes); a.Root == "" && lib != nil {
				a.Root = string(lib.Root)
			}
		}
		if err := l.organizer.Hold(ctx, &live); err != nil {
			return err
		}
		r, err := l.organizer.Execute(ctx, &live, h.JobPID(),
			func(p float64, msg string) error { return h.Heartbeat(ctx, p, msg) })
		rep = r
		if r != nil {
			h.SetResult(l.jsonResult(organize.RunResult{Profile: plan.Profile, Report: *r}))
		}
		return err
	})
	return rep, err
}

// fileOpItems selects the items an operation on their own files (organize, a delete by
// query) acts on: those with a file, by a rule that scopes libraries through
// primary_library alone. `library` is refused (CodeInvalid): it matches an item through a
// copy in another library, and a move or a delete takes the whole item, so a sweep of B
// would reach A's primary through B's copy. With the same rule, Query previews exactly
// the selection. Every library the rule names must exist (CodeNotFound), because a rule
// outlives a removed library, and a deny-list over a missing one (isNot, notIn) would
// select the whole catalog, which here means every file.
func (l *Library) fileOpItems(ctx context.Context, op string, q query.Query, libs []*model.Library) ([]*model.ItemView, error) {
	for _, c := range q.Conds() {
		switch c.Field {
		case "library":
			return nil, waxerr.New(waxerr.CodeInvalid, op,
				"a file operation scopes by primary_library, not library: an item another library holds a copy of is not that library's to move or delete")
		case "primary_library":
			for _, pid := range condPIDs(c) {
				if !hasLibraryPID(libs, pid) {
					return nil, waxerr.New(waxerr.CodeNotFound, op, "no such library: "+string(pid))
				}
			}
		}
	}
	return l.store.QueryItemsWithFiles(ctx, q, "")
}

// condPIDs returns the pids a condition names, from its single value or its list; a
// presence operator names none.
func condPIDs(c query.Cond) []model.PID {
	vals := c.Values
	if c.Value != nil {
		vals = []any{c.Value}
	}
	out := make([]model.PID, 0, len(vals))
	for _, v := range vals {
		switch v := v.(type) {
		case model.PID:
			out = append(out, v)
		case string:
			out = append(out, model.PID(v))
		default:
			out = append(out, model.PID(fmt.Sprint(v)))
		}
	}
	return out
}

func hasLibraryPID(libs []*model.Library, pid model.PID) bool {
	for _, lib := range libs {
		if lib.PID == pid {
			return true
		}
	}
	return false
}

// DeleteOption adjusts a delete plan.
type DeleteOption func(*deleteOptions)

type deleteOptions struct{ reason string }

// DeleteReason records reason on each trash row the delete writes, in place of the
// mode's own, so a caller can tell its deletes apart in `trash list` (a book merge's
// leftover duplicates, say). Surrounding space is trimmed and an empty reason keeps the
// mode's; trash.CheckReason says what a reason may hold, and a plan refuses one it
// does not accept, a reason beside a mode that bypasses the trash included.
func DeleteReason(reason string) DeleteOption {
	return func(o *deleteOptions) { o.reason = strings.TrimSpace(reason) }
}

// deleteReason collects the reason a delete's options give, checked against its mode.
func deleteReason(mode model.DeleteMode, opts []DeleteOption) (string, error) {
	var o deleteOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o.reason, trash.CheckReason(mode, o.reason)
}

// PlanDelete computes a dry-run deletion plan for the items matching q under a mode
// (trash|prune|permanent). DeleteTrash moves files to the reversible per-library trash;
// the other modes bypass it to reclaim space. Every mode keeps the logical item,
// archived when it loses its last file, as the mode's DeleteMode.ArchiveReason. q
// selects items with a file and scopes libraries by primary_library: `library` is
// refused and a library the rule names must exist (see fileOpItems).
//
// Items in the internal podcast library are dropped before planning and counted as
// SkippedPodcast, so a sweep over a mixed query does not fail because it matched an
// episode. The count is surfaced rather than dropped, since a silent skip would
// misreport what the sweep covered. So are the tracks of a cue rip the sweep matched only
// some of (SkippedRipTracks), since deleting the rip's file takes every track it plays.
func (l *Library) PlanDelete(ctx context.Context, q query.Query, mode model.DeleteMode, opts ...DeleteOption) (*trash.Plan, error) {
	reason, err := deleteReason(mode, opts)
	if err != nil {
		return nil, err
	}
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	// Delete acts on catalog rows; a per-user filter in q resolves against the default
	// user, and the rule scopes libraries by placement (see fileOpItems), so a sweep of
	// one library never deletes an item another library owns.
	matched, err := l.fileOpItems(ctx, "Library.PlanDelete", q, libs)
	if err != nil {
		return nil, err
	}
	items := make([]*model.ItemView, 0, len(matched))
	skipped, readOnly := 0, 0
	for _, it := range matched {
		if podcastOwned(libs, it) {
			skipped++
			continue
		}
		if readOnlyLibraryAt(libs, it.Path) != nil {
			readOnly++
			continue
		}
		items = append(items, it)
	}
	plan, err := l.trasher.PlanSweep(ctx, libs, items, mode)
	if err != nil {
		return nil, err
	}
	plan.SkippedPodcast, plan.SkippedReadOnly, plan.Reason = skipped, readOnly, reason
	return plan, nil
}

// PlanDeletePIDs computes a deletion plan for explicit item pids. It is the
// `rm <pid>` path; PlanDelete is the query-driven path used by retention/dedup.
//
// An episode is refused here rather than skipped: the caller named the item, so a
// silent skip would lie about what happened. See inPodcastLibrary. So is one of the
// tracks a cue sheet carves out of one file unless the rip's other tracks are named too.
func (l *Library) PlanDeletePIDs(ctx context.Context, pids []model.PID, mode model.DeleteMode, opts ...DeleteOption) (*trash.Plan, error) {
	reason, err := deleteReason(mode, opts)
	if err != nil {
		return nil, err
	}
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]*model.ItemView, 0, len(pids))
	for _, pid := range pids {
		it, err := l.store.ItemByPID(ctx, pid)
		if err != nil {
			return nil, err
		}
		if podcastOwned(libs, it) {
			return nil, waxerr.New(waxerr.CodeInvalid, "Library.PlanDeletePIDs",
				"cannot delete a podcast episode: "+string(pid)+
					"; unfetching it reclaims its bytes and keeps it re-fetchable").WithReason(ReasonPodcastEpisode)
		}
		if lib := readOnlyLibraryAt(libs, it.Path); lib != nil {
			return nil, waxerr.New(waxerr.CodeLocked, "Library.PlanDeletePIDs",
				"cannot delete "+string(pid)+": library "+string(lib.PID)+" is read-only")
		}
		items = append(items, it)
	}
	plan, err := l.trasher.Plan(ctx, libs, items, mode)
	if err != nil {
		return nil, err
	}
	plan.Reason = reason
	return plan, nil
}

// PlanDeleteFiles computes a deletion plan for single files by pid, the `rm --file`
// path. An alternate goes alone, and a primary or part gives its place to an alternate
// when its item has one, so the item is archived only when the file was its last. A
// file in the podcast library or a read-only one is refused, as PlanDeletePIDs refuses
// such an item.
func (l *Library) PlanDeleteFiles(ctx context.Context, filePIDs []model.PID, mode model.DeleteMode, opts ...DeleteOption) (*trash.Plan, error) {
	const op = "Library.PlanDeleteFiles"
	reason, err := deleteReason(mode, opts)
	if err != nil {
		return nil, err
	}
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	targets := make([]trash.FileTarget, 0, len(filePIDs))
	for _, pid := range filePIDs {
		item, ref, err := l.store.FileOwner(ctx, pid)
		if err != nil {
			return nil, err
		}
		if inPodcastLibrary(libs, ref.DisplayPath) {
			return nil, waxerr.New(waxerr.CodeInvalid, op,
				"cannot delete a podcast episode's file: "+string(pid)+
					"; unfetching the episode reclaims its bytes and keeps it re-fetchable").WithReason(ReasonPodcastEpisode)
		}
		if lib := readOnlyLibraryAt(libs, ref.Path); lib != nil {
			return nil, waxerr.New(waxerr.CodeLocked, op,
				"cannot delete "+string(pid)+": library "+string(lib.PID)+" is read-only")
		}
		targets = append(targets, trash.FileTarget{ItemPID: item, File: ref})
	}
	plan, err := l.trasher.PlanFiles(ctx, libs, targets, mode)
	if err != nil {
		return nil, err
	}
	plan.Reason = reason
	return plan, nil
}

// rereadPromoted re-reads each promoted file still at its path, so its item follows the
// tags of the file that now owns it (scan.Scanner.RereadPromoted).
func (l *Library) rereadPromoted(ctx context.Context, promoted []model.PromotedFile) {
	l.scanner.RereadPromoted(ctx, promoted)
}

// ApplyDelete executes a deletion plan under a "delete"-scoped job. An action in a
// library flagged read-only since the plan was built is skipped, and so is one whose file's
// cue rip plays other tracks than the plan named (trash.Recheck). A plan whose Reason
// trash.CheckReason refuses is refused before the job starts.
func (l *Library) ApplyDelete(ctx context.Context, plan *trash.Plan) (*trash.Report, error) {
	if err := trash.CheckReason(plan.Mode, plan.Reason); err != nil {
		return nil, err
	}
	var rep *trash.Report
	_, err := l.jobs.Run(ctx, jobs.Spec{Kind: "delete", Scope: fsMutateScope}, func(ctx context.Context, h *jobs.Handle) error {
		libs, err := l.store.Libraries(ctx)
		if err != nil {
			return err
		}
		live := *plan
		live.Actions = slices.Clone(plan.Actions)
		for i := range live.Actions {
			a := &live.Actions[i]
			if !a.Skip && readOnlyLibraryAt(libs, a.SrcBytes) != nil {
				a.Skip, a.Code, a.Reason = true, trash.SkipReadOnly, model.ReasonLibraryReadOnly
			}
			// A plan built without roots (by hand, or before actions carried them) takes
			// each file's library, which the prune needs to bound itself and to know
			// whose companions it may take.
			if lib := libraryAt(libs, a.SrcBytes); a.Root == "" && lib != nil {
				a.Root, a.InPlace = lib.RootPath(), lib.Mode == model.ModeInPlace
			}
		}
		if err := l.trasher.Recheck(ctx, &live); err != nil {
			return err
		}
		live.JobPID = h.JobPID()
		r, err := l.trasher.Execute(ctx, &live)
		rep = r
		if err != nil {
			return err
		}
		l.rereadPromoted(ctx, r.Promoted)
		return nil
	})
	return rep, err
}

// libraryAt returns the library whose root holds the raw path, or nil.
func libraryAt(libs []*model.Library, raw []byte) *model.Library {
	for _, lib := range libs {
		if pathx.UnderRoot(string(lib.Root), string(raw)) {
			return lib
		}
	}
	return nil
}

// readOnlyLibraryAt returns the library holding the raw path when it is read-only, or
// nil. Every read-only decision over a cataloged path goes through it, at plan time
// and at apply time alike.
func readOnlyLibraryAt(libs []*model.Library, raw []byte) *model.Library {
	if lib := libraryAt(libs, raw); lib != nil && lib.ReadOnly {
		return lib
	}
	return nil
}

// rootHolder is libraryAt for paths a caller typed, which may be relative or reach a root
// through a symlink or another letter case. A path is made absolute, and a directory above
// it that is one of the roots on disk counts as well. Each root and each directory is
// statted once, however many paths it is asked about, and bounded (fsx.RootGate), so a share
// whose server is gone does not hold up a file that has nothing to do with it.
type rootHolder struct {
	ctx   context.Context
	gate  fsx.RootGate
	libs  []*model.Library
	roots []diskRoot
	dirs  map[string]*model.Library
}

type diskRoot struct {
	lib *model.Library
	fi  os.FileInfo
}

func (l *Library) rootHolder(ctx context.Context, libs []*model.Library) *rootHolder {
	h := &rootHolder{ctx: ctx, gate: fsx.RootGate{Checker: l.roots}, libs: libs, dirs: map[string]*model.Library{}}
	for _, lib := range libs {
		if fi, err := h.stat(string(lib.Root)); err == nil {
			h.roots = append(h.roots, diskRoot{lib, fi})
		}
	}
	return h
}

// readOnlyHolder is rootHolder over the read-only libraries.
func (l *Library) readOnlyHolder(ctx context.Context, libs []*model.Library) *rootHolder {
	return l.rootHolder(ctx, slices.DeleteFunc(slices.Clone(libs), func(lib *model.Library) bool { return !lib.ReadOnly }))
}

func (h *rootHolder) stat(dir string) (os.FileInfo, error) { return h.gate.Stat(h.ctx, dir, dir) }

// holding returns the library of the holder's that path is in, or nil.
func (h *rootHolder) holding(path string) *model.Library {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	if lib := libraryAt(h.libs, []byte(abs)); lib != nil {
		return lib
	}
	if len(h.roots) == 0 {
		return nil
	}
	return h.dirHolding(filepath.Dir(abs))
}

// dirHolding returns the library whose root is dir or a directory above it.
func (h *rootHolder) dirHolding(dir string) *model.Library {
	if lib, ok := h.dirs[dir]; ok {
		return lib
	}
	var lib *model.Library
	if fi, err := h.stat(dir); err == nil {
		for _, r := range h.roots {
			if os.SameFile(fi, r.fi) {
				lib = r.lib
				break
			}
		}
	}
	if parent := filepath.Dir(dir); lib == nil && parent != dir {
		lib = h.dirHolding(parent)
	}
	h.dirs[dir] = lib
	return lib
}

// trashEntryLibrary returns the library an entry was trashed from: the one it names,
// or for an entry naming none the one holding its original path. It is nil when
// neither is known.
func trashEntryLibrary(libs []*model.Library, e model.TrashEntry) *model.Library {
	if e.LibraryPID == "" {
		return libraryAt(libs, e.OrigPath)
	}
	for _, lib := range libs {
		if lib.PID == e.LibraryPID {
			return lib
		}
	}
	return nil
}

// MarkMissingOptions tunes a mark-missing.
type MarkMissingOptions struct {
	// Force skips the on-disk verification and the mount gate, for a caller whose view of
	// the filesystem is the authoritative one (one in a different container, say). The
	// store's state rule still applies, so it cannot turn an archived item into a missing
	// one.
	Force bool
}

// MarkMissing records that an item's bytes are gone, for a caller that discovered it
// out of band and would otherwise keep requeuing doomed work. The outcome says what
// happened, refusals included: files-present means the bytes really are on disk and the
// caller's failure is something else.
//
// It verifies before it writes. Each backing file's library root is checked first, once,
// with a bounded stat: a root that is absent, unreadable, not a directory or slow past the
// check's timeout is a dropped mount rather than a deletion, and its files are not stat'ed
// (their stat would wait on the same mount, and could not confirm them gone). The other
// files are stat'ed, and one that comes back absent counts as gone. The gate is on the root
// and not each file's parent directory because the ordinary genuine deletion is a user
// removing an album folder, which a parent gate would refuse. A file under no registered
// root has no mount to check. An item that keeps a file on disk is
// settled (promoted or dropped, see settleGoneFiles) over its gone files only, leaving one
// it cannot confirm gone alone. An item with no file on disk is marked only when every
// file is confirmed gone; a stat failing with anything other than "does not exist", or a
// dropped mount, refuses the call with CodeIO rather than answering from a partial view.
//
// An item with no file rows has nothing to stat and is answered from state alone. Only
// the named item is marked: siblings sharing one file (a rip carved into virtual tracks)
// keep their state, so a caller repairing such a rip passes every pid. It takes no job
// lease. Racing a scan is benign: the last commit wins, missing is recoverable by the
// next scan, and a promoted file the re-read here misses is read in full by that scan.
func (l *Library) MarkMissing(ctx context.Context, itemPID model.PID, opts MarkMissingOptions) (model.MarkMissingOutcome, error) {
	const op = "Library.MarkMissing"
	if !opts.Force {
		files, err := l.store.ItemFiles(ctx, itemPID)
		if err != nil {
			return "", err
		}
		libs, err := l.store.Libraries(ctx)
		if err != nil {
			return "", err
		}
		present := false
		var gone []model.ItemFileRef
		var unsure error
		var unmounted string
		gate := fsx.RootGate{Checker: l.roots}
		for _, ref := range files {
			// A file under a root that does not answer as a folder (a dropped mount, or one
			// whose check timed out) is not statted: that stat would wait on the same mount,
			// and its answer could not confirm the file gone. A file under no root has no
			// mount to check.
			var err error
			if lib := libraryForRawPath(libs, ref.Path); lib != nil {
				_, err = gate.Stat(ctx, rawRoot(lib), string(ref.Path))
				if ctx.Err() != nil {
					return "", waxerr.FromContext(op, ctx.Err(), waxerr.CodeIO)
				}
				if errors.Is(err, fsx.ErrRootDown) {
					if unmounted == "" {
						unmounted = lib.DisplayRoot
					}
					continue
				}
			} else {
				_, err = os.Stat(pathx.Long(string(ref.Path)))
			}
			switch {
			case err == nil:
				present = true
			case errors.Is(err, fs.ErrNotExist):
				gone = append(gone, ref)
			default:
				unsure = waxerr.Wrap(waxerr.CodeIO, op, err)
			}
		}
		if present {
			return l.settleGoneFiles(ctx, itemPID, gone)
		}
		if unsure != nil {
			return "", unsure
		}
		if unmounted != "" {
			return "", waxerr.New(waxerr.CodeIO, op, "library root "+unmounted+
				" is not a readable directory, so its files cannot be confirmed gone;"+
				" remount it, or pass force to record it anyway")
		}
	}
	return l.store.MarkItemMissing(ctx, itemPID)
}

// settleGoneFiles answers mark-missing for an item that keeps a file on disk: its gone
// alternates lose their rows and an alternate takes a gone primary's place, re-read so
// the item follows its tags. Nothing gone, or a gone book part with no copy to stand in,
// is files-present.
func (l *Library) settleGoneFiles(ctx context.Context, itemPID model.PID, gone []model.ItemFileRef) (model.MarkMissingOutcome, error) {
	if len(gone) == 0 {
		return model.OutcomeFilesPresent, nil
	}
	pids := make([]model.PID, len(gone))
	for i, ref := range gone {
		pids[i] = ref.FilePID
	}
	res, err := l.store.MarkItemFilesMissing(ctx, itemPID, pids)
	if err != nil {
		return "", err
	}
	switch {
	case len(res.Promoted) > 0:
		l.rereadPromoted(ctx, res.Promoted)
		return model.OutcomePromoted, nil
	case res.Dropped > 0:
		return model.OutcomeDropped, nil
	}
	return model.OutcomeFilesPresent, nil
}

// libraryForRawPath returns the library whose root contains a raw path, or nil. It
// matches raw bytes on both sides, unlike libraryContaining, because its caller stats
// the result and DisplayRoot is a lossy UTF-8 rendering: a root carrying non-UTF-8
// bytes would stat as absent. Roots are validated non-overlapping, so the first match
// is the only one.
func libraryForRawPath(libs []*model.Library, path []byte) *model.Library {
	for _, lib := range libs {
		if pathx.UnderRoot(rawRoot(lib), string(path)) {
			return lib
		}
	}
	return nil
}

// rawRoot returns a library's root as raw OS bytes, falling back to the display
// rendering only when the raw column is empty.
func rawRoot(lib *model.Library) string {
	if len(lib.Root) > 0 {
		return string(lib.Root)
	}
	return lib.DisplayRoot
}

// Trash lists trash journal entries, newest first. includeRestored controls
// whether already-restored rows are shown; limit 0 returns all. Each entry carries
// the audio its file held and the items it backed, as RestorableTrash describes.
func (l *Library) Trash(ctx context.Context, includeRestored bool, limit int) ([]model.TrashEntry, error) {
	return l.store.TrashEntries(ctx, includeRestored, 0, limit)
}

// RestorableTrash returns the restorable trash entries for each of the given items,
// keyed by item pid, newest first, an entry listed under every item its file backed
// (each track of a trashed rip). An item with nothing restorable is absent, and so is
// an unknown pid, which is what makes it safe against an item purged between a delta
// page and this lookup. It takes no limit deliberately: a bounded listing that missed
// an item would read as permanently removed. The entries do not follow from the item's
// ArchiveReason: one archived by a prune or a root removal can still hold a part
// trashed before.
//
// An entry says what audio it would bring back: EssenceHash is the file's, as
// File.EssenceHash answered before the trash took it, and Items lists every item the
// file backed with the window it played. So a value computed from an item's audio
// (keyed by essence and, for a carved track, its frames) still stands for a trashed
// item when an entry here carries that essence and, through Item(pid), that window.
func (l *Library) RestorableTrash(ctx context.Context, itemPIDs []model.PID) (map[model.PID][]model.TrashEntry, error) {
	return l.store.ActiveTrashForItems(ctx, itemPIDs)
}

// RestoreTrash undoes a delete: it moves the trashed file back to its original path and
// re-scans it so the catalog re-links it, un-archiving its item. An item the rescan does
// not bring back (a file changed in the trash reads as another item) stays archived, as
// purge once no entry is left to restore it. It refuses if the original path is occupied.
//
// The fields and credits set on the item while its file was in the trash stay, locked or not,
// and the file is owed them (model.DiagTagWriteOwed): its tags speak of the time before. A part
// goes back to its book under whatever title that has taken since, as an assigned one
// (AssignBookParts).
//
// A file whose original path is in the internal podcast library is also refused. The
// re-scan goes straight to the scanner and would generic-scan a library
// resolveLibraries exists to keep out, cataloging the episode as a track. Nothing new
// can enter the trash from there, but a pre-1.0 catalog may already hold such an
// entry.
func (l *Library) RestoreTrash(ctx context.Context, trashPID model.PID) error {
	entry, err := l.store.ActiveTrashByPID(ctx, trashPID)
	if err != nil {
		return err
	}
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return err
	}
	lib := libraryContaining(libs, entry.OrigDisplay)
	if lib == nil {
		return waxerr.New(waxerr.CodeInvalid, "Library.RestoreTrash",
			"restore target is not under a known library root")
	}
	if lib.Mode == model.ModePodcast {
		return waxerr.New(waxerr.CodeInvalid, "Library.RestoreTrash",
			"cannot restore a file into the internal podcast library; re-download the episode instead")
	}
	spec := jobs.Spec{Kind: "restore", Scope: fsMutateScope, TargetType: "trash", TargetPID: trashPID}
	_, err = l.jobs.Run(ctx, spec, func(ctx context.Context, h *jobs.Handle) error {
		// Checked under the lease, as PurgeTrash does, against the library the file goes
		// back into and the one the journal says it came from.
		fresh, err := l.store.Libraries(ctx)
		if err != nil {
			return err
		}
		for _, cand := range []*model.Library{libraryAt(fresh, entry.OrigPath), trashEntryLibrary(fresh, *entry)} {
			if cand != nil && cand.ReadOnly {
				return waxerr.New(waxerr.CodeLocked, "Library.RestoreTrash",
					"cannot restore trash entry "+string(trashPID)+": library "+string(cand.PID)+" is read-only")
			}
		}
		// The rescan below refuses a sub-path reached through a link below the root, so a
		// folder that became one since the delete is refused before the file moves and
		// the entry stays restorable.
		if link, ok := fsx.LinkBelow(lib.RootPath(), filepath.Dir(entry.OrigDisplay)); ok {
			return waxerr.New(waxerr.CodeInvalid, "Library.RestoreTrash",
				"cannot restore "+entry.OrigDisplay+": its folder is reached through a link below the root, which a scan does not follow: "+link)
		}
		// Move the file back (idempotent: a retry after a failed re-scan is a no-op).
		if err := l.trasher.Restore(*entry); err != nil {
			return err
		}
		// Re-catalog before marking the entry restored, so a re-scan failure leaves
		// the entry active and the restore retryable rather than flagging it done
		// while the item is still archived. The scan finds the archived item through
		// the active entry, so a kind lock it holds reads the file back as that kind.
		if _, err := l.scanner.Scan(ctx, scan.Request{Library: lib, SubPath: entry.OrigDisplay}, nil); err != nil {
			return err
		}
		return l.store.MarkTrashRestored(ctx, trashPID)
	})
	return err
}

// EmptyReport summarizes an empty-trash pass.
type EmptyReport struct {
	Purged         int
	Errored        int
	ReclaimedBytes int64
	// SkippedReadOnly counts entries left in the trash because their library is
	// read-only.
	SkippedReadOnly int
}

// EmptyTrashOptions scopes an empty-trash pass.
type EmptyTrashOptions struct {
	// OlderThan keeps recently-trashed files: only entries trashed strictly
	// before now-OlderThan are purged, so an undo window survives a routine
	// space-reclaim pass. Zero purges everything; negative is refused.
	OlderThan time.Duration
}

// EmptyTrash permanently removes active trashed files from disk and drops their
// journal rows, reclaiming space. Options.OlderThan narrows the pass to entries
// older than that window. It runs under a "delete"-scoped job. Each purged entry
// announces itself on the change feed as an item update, so a client holding a copy
// of an already-archived item learns those bytes are now unrecoverable, and an item
// left with nothing restorable reads purge (see PurgeTrash).
func (l *Library) EmptyTrash(ctx context.Context, opts EmptyTrashOptions) (*EmptyReport, error) {
	if opts.OlderThan < 0 {
		return nil, waxerr.New(waxerr.CodeInvalid, "Library.EmptyTrash", "older-than window cannot be negative")
	}
	var cutoff int64
	if opts.OlderThan > 0 {
		cutoff = time.Now().Add(-opts.OlderThan).UnixNano()
	}
	rep := &EmptyReport{}
	_, err := l.jobs.Run(ctx, jobs.Spec{Kind: "empty-trash", Scope: fsMutateScope}, func(ctx context.Context, h *jobs.Handle) error {
		entries, err := l.store.TrashJournal(ctx, false, cutoff, 0)
		if err != nil {
			return err
		}
		libs, err := l.store.Libraries(ctx)
		if err != nil {
			return err
		}
		var roots []string
		defer func() { l.sweepTrash(context.WithoutCancel(ctx), roots) }()
		for i := range entries {
			if ctx.Err() != nil {
				return waxerr.FromContext("Library.EmptyTrash", ctx.Err(), waxerr.CodeIO)
			}
			if lib := trashEntryLibrary(libs, entries[i]); lib != nil && lib.ReadOnly {
				rep.SkippedReadOnly++
				continue
			}
			// One entry's failure must not abort the pass: a purge error leaves the entry
			// retryable, and a row-delete failure after a successful purge would strand an
			// active journal row whose file is already gone. Tally it and move on, since a
			// later re-run drops the row.
			size, perr := l.purgeTrashEntry(ctx, entries[i])
			if perr != nil {
				rep.Errored++
				l.log.Warn("purging trash entry", "trash", entries[i].PID, "path", entries[i].TrashDisplay, "err", perr)
				continue
			}
			rep.Purged++
			rep.ReclaimedBytes += size
			if root, ok := trashRoot(entries[i]); ok && !slices.Contains(roots, root) {
				roots = append(roots, root)
			}
		}
		return nil
	})
	return rep, err
}

// PurgeTrash permanently removes a single active trash entry (file and journal row),
// returning the bytes reclaimed, and announces it on the change feed as an item update.
// An item the trash archived reads purge once its last restorable entry goes; for any
// other item the update is the only sign that the entry's bytes are gone. A pid that is
// unknown, already purged, or already restored is CodeNotFound. It runs under an
// fs-mutate job and resolves the entry inside the lease, so a restore racing in cannot
// slip between the check and the purge.
func (l *Library) PurgeTrash(ctx context.Context, trashPID model.PID) (int64, error) {
	var size int64
	spec := jobs.Spec{Kind: "purge-trash", Scope: fsMutateScope, TargetType: "trash", TargetPID: trashPID}
	_, err := l.jobs.Run(ctx, spec, func(ctx context.Context, h *jobs.Handle) error {
		entry, err := l.store.ActiveTrashByPID(ctx, trashPID)
		if err != nil {
			return err
		}
		libs, err := l.store.Libraries(ctx)
		if err != nil {
			return err
		}
		if lib := trashEntryLibrary(libs, *entry); lib != nil && lib.ReadOnly {
			return waxerr.New(waxerr.CodeLocked, "Library.PurgeTrash",
				"trash entry "+string(trashPID)+" came from library "+string(lib.PID)+", which is read-only")
		}
		n, err := l.purgeTrashEntry(ctx, *entry)
		size = n
		if err != nil {
			return err
		}
		if root, ok := trashRoot(*entry); ok {
			l.sweepTrash(ctx, []string{root})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return size, nil
}

// trashRoot returns the root of the library whose trash holds an entry, read from the
// entry's own path.
func trashRoot(e model.TrashEntry) (string, bool) {
	trash := filepath.Dir(filepath.Dir(e.TrashDisplay))
	return filepath.Dir(trash), model.IsTrashName(filepath.Base(trash))
}

// sweepTrash drops what the trash under each root keeps that the journal is done with
// (trash.Sweep). Every entry is passed, whatever its library, so an entry folder is never
// misjudged over a difference in how a root is spelled.
func (l *Library) sweepTrash(ctx context.Context, roots []string) {
	if len(roots) == 0 {
		return
	}
	entries, err := l.store.TrashJournal(ctx, true, 0, 0)
	if err != nil {
		l.log.Warn("sweeping the trash", "err", err)
		return
	}
	var active, restored []model.TrashEntry
	for _, e := range entries {
		if e.RestoredAt != 0 {
			restored = append(restored, e)
		} else {
			active = append(active, e)
		}
	}
	for _, root := range roots {
		l.trasher.Sweep(root, active, restored)
	}
}

// purgeTrashEntry is the shared purge step: remove the trashed file (and its
// unique trash sub-directory) from disk, then drop the journal row. Returns the
// bytes reclaimed.
func (l *Library) purgeTrashEntry(ctx context.Context, e model.TrashEntry) (int64, error) {
	size, err := l.trasher.Purge(e)
	if err != nil {
		return 0, err
	}
	if err := l.store.DeleteTrashRow(ctx, e.PID); err != nil {
		return 0, err
	}
	return size, nil
}

// ImportRequest selects a staging folder and how to import it.
type ImportRequest struct {
	Source     string          // staging folder to import (required)
	LibraryPID model.PID       // target managed library; empty uses the single managed one
	Profile    string          // layout; empty uses the library's configured profile
	DupPolicy  model.DupPolicy // how to treat catalog duplicates (default skip)
	Copy       bool            // copy (keep originals) instead of move
	// Kind forces every file to a kind, track or book, which the cataloging scan pins with
	// a kind lock where the file's tags, library and folder would give it another. Empty
	// classifies each file by that rule.
	Kind model.Kind
}

// PlanImport computes a reviewable import plan for a staging folder: which files
// would be imported (with destinations), which are catalog duplicates, and which
// are quarantined. It is read-only.
func (l *Library) PlanImport(ctx context.Context, req ImportRequest) (*inbox.Plan, error) {
	const op = "Library.PlanImport"
	if strings.TrimSpace(req.Source) == "" {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "no import source folder")
	}
	if req.Kind != "" && req.Kind != model.KindTrack && req.Kind != model.KindBook {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "an import can force track or book, not "+string(req.Kind))
	}
	// One read serves the target, the routes, and the source check.
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	// A configured inbox nesting with a root, one added at runtime included, would have
	// the scan read its staged files as the root's own.
	if l.isInboxFolder(req.Source) {
		for _, lib := range model.UserLibraries(libs) {
			if src, err := filepath.Abs(req.Source); err == nil && pathx.Overlap(string(lib.Root), filepath.Clean(src)) {
				return nil, waxerr.New(waxerr.CodeInvalid, op,
					fmt.Sprintf("inbox %q overlaps library root %q", src, lib.DisplayRoot))
			}
		}
	}
	// Resolve the target and, for multiple media-typed managed roots, a per-file
	// router so a staging folder splits its books into the audiobook root and its
	// tracks into the music root. A named target (LibraryPID) or a single managed
	// library imports everything into that one library (today's behavior).
	var defaultLib *model.Library
	var writable []*model.Library
	var route func(model.Kind) (*model.Library, string)
	if req.LibraryPID != "" {
		lib, err := resolveManagedLibrary(libs, req.LibraryPID)
		if err != nil {
			return nil, err
		}
		defaultLib = lib
	} else {
		managed, err := managedOf(libs)
		if err != nil {
			return nil, err
		}
		if writable, err = writableManaged(managed); err != nil {
			return nil, err
		}
		if len(managed) == 1 {
			defaultLib = writable[0]
		} else {
			// Routes are decided over every managed library, read-only ones included, so
			// the flag never sends a file somewhere else. A file bound for a read-only
			// library is quarantined in place until the flag clears.
			defaultLib = firstMixedOrFirst(writable)
			route = func(kind model.Kind) (*model.Library, string) { return routeWritable(managed, kind) }
		}
	}
	set := l.profileSet()
	prof, err := libraryProfile(set, op, defaultLib, req.Profile)
	if err != nil {
		return nil, err
	}
	// When routing across managed roots, lay each file out under its target library's own
	// configured profile (or the explicit --profile override when given), so a book sent
	// to the audiobook root uses that root's profile, not the default library's. Every
	// library a file can be routed to is resolved up front, so one naming an undefined
	// profile fails the plan rather than laying files out under another.
	var profileFor func(*model.Library) organize.Profile
	if route != nil {
		byLib := make(map[int64]organize.Profile, len(writable))
		for _, lib := range writable {
			p, err := libraryProfile(set, op, lib, req.Profile)
			if err != nil {
				return nil, err
			}
			byLib[lib.ID] = p
		}
		profileFor = func(lib *model.Library) organize.Profile { return byLib[lib.ID] }
	}
	return l.importer.Plan(ctx, inbox.Request{
		Source: req.Source, Library: defaultLib, Route: route, Profile: prof, ProfileFor: profileFor,
		DupPolicy: req.DupPolicy, Copy: req.Copy, ReserveBytes: l.opts.FreeSpaceReserveBytes, ForceKind: req.Kind,
		Inbox: l.isInboxFolder(req.Source), Hold: l.readOnlySources(ctx, libs, req.Copy),
	})
}

// isInboxFolder reports whether path is one of the configured inbox folders.
func (l *Library) isInboxFolder(path string) bool {
	abs := func(p string) string {
		if a, err := filepath.Abs(p); err == nil {
			return a
		}
		return p
	}
	return slices.ContainsFunc(l.opts.Inbox, func(dir string) bool { return pathx.SamePath(abs(dir), abs(path)) })
}

// readOnlySources returns the planner's hold for a move-mode import: a staged file in a
// read-only library stays there, since the move would take the file out of it.
func (l *Library) readOnlySources(ctx context.Context, libs []*model.Library, asCopy bool) func(string) string {
	if asCopy {
		return nil
	}
	held := l.readOnlyHolder(ctx, libs)
	return func(src string) string {
		if lib := held.holding(src); lib != nil {
			return "source is in read-only library " + string(lib.PID) + "; import a copy instead"
		}
		return ""
	}
}

// quarantineReadOnlySources quarantines the move-mode import actions whose source file
// sits in a read-only library, for a plan applied after a library was flagged.
func (l *Library) quarantineReadOnlySources(ctx context.Context, libs []*model.Library, plan *inbox.Plan) {
	hold := l.readOnlySources(ctx, libs, plan.Copy)
	if hold == nil {
		return
	}
	for i := range plan.Actions {
		a := &plan.Actions[i]
		if a.Outcome != inbox.OutcomeImport {
			continue
		}
		if reason := hold(a.Src); reason != "" {
			a.Refuse(inbox.OutcomeQuarantine, inbox.HoldReadOnlySource, reason, nil)
			plan.TotalBytes -= a.Size
		}
	}
}

// firstMixedOrFirst returns a mixed managed library if any, else the first managed
// library. The caller still uses routeManaged to quarantine ambiguous typed routes.
func firstMixedOrFirst(managed []*model.Library) *model.Library {
	for _, lib := range managed {
		if lib.MediaType() == model.MediaMixed {
			return lib
		}
	}
	return managed[0]
}

// ApplyImport executes an import plan under an "import"-scoped job. Each importable file
// is checked again first: one bound for a library flagged read-only since the plan was
// built, or staged in one, is quarantined in place, as is one whose destination something
// took since, by the plan's own check (inbox.DestinationHold: a file there or apart only by
// case, or a cataloged file the catalog holds the path for); under DupSkip a file whose
// audio reached the catalog since (another import applied first) is skipped as a
// duplicate; and a book one of whose parts no longer lands stays where it is with it. The report names each of them (inbox.Report.Holds). It is never nil: a run that
// could not start (its lease held, its preflight refused) returns an empty one with the
// error.
func (l *Library) ApplyImport(ctx context.Context, plan *inbox.Plan) (*inbox.Report, error) {
	rep := &inbox.Report{}
	_, err := l.jobs.Run(ctx, jobs.Spec{Kind: "import", Scope: fsMutateScope}, func(ctx context.Context, h *jobs.Handle) error {
		libs, err := l.store.Libraries(ctx)
		if err != nil {
			return err
		}
		readOnly := readOnlyIDs(libs)
		live := *plan
		live.Actions = slices.Clone(plan.Actions)
		ls := fsx.NewLister()
		for i := range live.Actions {
			a := &live.Actions[i]
			if a.Outcome != inbox.OutcomeImport {
				continue
			}
			target := a.Library
			if target == nil {
				target = plan.Library
			}
			if target != nil && readOnly[target.ID] {
				a.Refuse(inbox.OutcomeQuarantine, inbox.HoldReadOnlyLibrary, model.ReasonLibraryReadOnly, nil)
				continue
			}
			if a.Assign != nil && a.Assign.BookPID != "" {
				st, err := l.store.BookStanding(ctx, a.Assign.BookPID)
				if err != nil {
					return err
				}
				if st == nil {
					a.Refuse(inbox.OutcomeQuarantine, inbox.HoldBookGone, "book "+string(a.Assign.BookPID)+" the file is assigned to is no longer a book", nil)
					continue
				}
			}
			if plan.DupPolicy == model.DupSkip && a.Essence != "" && target != nil {
				occ, err := l.store.FilesByEssence(ctx, a.Essence)
				if err != nil {
					return err
				}
				if o := inbox.HeldAudio(occ, a.Kind, target.ID); o != nil {
					a.Refuse(inbox.OutcomeDuplicate, inbox.HoldLandedSince, "audio reached the catalog since the plan",
						&inbox.Occupant{Path: o.DisplayPath, FilePID: o.FilePID, ItemPID: o.ItemPID})
					continue
				}
			}
			occ, err := l.store.FileOccupants(ctx, a.Dst)
			if err != nil {
				a.Refuse(inbox.OutcomeQuarantine, inbox.HoldCollisionCheck, "collision check failed: "+err.Error(), nil)
				continue
			}
			if code, reason, o := inbox.DestinationHold(ls, a, occ); code != "" {
				a.Refuse(inbox.OutcomeQuarantine, code, reason, o)
			}
		}
		l.quarantineReadOnlySources(ctx, libs, &live)
		inbox.HoldUnits(live.Actions)
		r, err := l.importer.Execute(ctx, &live)
		if r != nil {
			rep = r
		}
		return err
	})
	return rep, err
}

// ImportBatches lists recorded import batches, newest first (limit 0 = all).
func (l *Library) ImportBatches(ctx context.Context, limit int) ([]*model.ImportBatch, error) {
	return l.store.ImportBatches(ctx, limit)
}

// ImportBatchFiles says what importing each file of a batch did, as ApplyImport's report does
// (inbox.Report.Files), for a batch whose report nobody was handed: one cut off with its process,
// which the next open finishes and ends as model.ImportCrashed. A host finds such a batch in
// ImportBatches and tells its files by where it staged them (FileOutcome.Src). One of them that
// is not listed was left in its staging folder, or landed and could not be read, which the batch
// counts as errored and a scan takes up, or had gone from the library again or been imported anew
// before the batch was finished. The paths are where the import put the files; FilePID finds one
// that was moved since.
//
// The crash can fall between a file's landing in the catalog and the import's word of it, and a scan
// can read a file while its batch waits for a drive. Such a file's outcome is told by what it is
// by then: Relinked, Absorbed and Promoted are empty, whatever became of other items being in the
// change log alone (model.Change.MergedInto), and one that gave a missing item other audio than it
// lost reads as joined.
//
// A batch that is running, as one whose drive has yet to come back is, answers the files it has
// cataloged so far, and one that ended in its own run, done or canceled, none. A pid of no batch
// is CodeNotFound.
func (l *Library) ImportBatchFiles(ctx context.Context, batch model.PID) ([]inbox.FileOutcome, error) {
	return l.importer.BatchFiles(ctx, batch)
}

// AcquiredFile is a local media file to ingest as externally-acquired media (for
// example one a source provider already fetched to disk). Path is required for a
// track/book and optional for an episode (an episode may be ingested remote, to be
// downloaded later from its address).
//
// PlaceholderCover says the picture in the file's tags stands in for a cover, as a
// download's video thumbnail does. The import marks it (SetArtPlaceholder), so it shows
// while nothing better does and leaves the album's cover open to a fill. A track or a
// book only; a picture found beside the file is not marked.
type AcquiredFile struct {
	Path             string
	PlaceholderCover bool
	// SourceURL and SourceID are where this file was acquired from when that is not the
	// acquisition's own address (AcquiredMeta's), as for each video of a playlist
	// downloaded as an album. The file's item records them in place of the acquisition's,
	// with the acquisition's source type and provider, unless the file is a part of a book
	// that has others (inbox.Action.Multipart), however many come in this call: a book's
	// parts make one item, which records the acquisition's address, or when that names
	// none, the address of the part that makes the book. A file AcquiredMeta.Book files is
	// taken for such a part even when it comes alone, as parts filed one call at a time
	// do, unless a count of one (AcquiredBook.Parts, or the file's tags) makes it the
	// whole book.
	SourceURL, SourceID string
	// Disc and Part are a book part's place in the book AcquiredMeta.Book names, its whole
	// place being model.PartPosition(Disc, Part) with Part below model.DiscStride. A Part
	// of model.BackMatterPlace on the book's last disc files it after every numbered part,
	// as back matter, a place several parts may share and AcquiredBook.Parts does not
	// bound. Both 0 leave the place to the file's own tags and name, or for an encoding of
	// a book's part (AcquiredBook.Encodings) name the book's only part.
	Disc, Part int
	// Place is what a track is laid out by where its tags say otherwise or nothing, as a
	// download approved to a match is, nil for its own tags. The import puts the file where
	// an organize would once the host has written those names, and changes nothing else.
	Place *AcquiredPlace
}

// AcquiredPlace is the names an acquired track is laid out by (AcquiredFile.Place). The plan
// answers with the album of the library they lead to and how that is filed
// (AcquiredFileResult.AlbumPID, AlbumTitle, AlbumArtist, AlbumYear).
type AcquiredPlace = inbox.Place

// AcquiredBook names the book acquired parts belong to (AcquiredMeta.Book), which the
// import files them into whatever their tags say: the standing book PID names, or the book
// Title by Author keys from those alone (an empty Author taking, for every part, the first
// author a part states), made when none stands under that key; naming a book both ways is
// refused. PID is how a later acquisition adds a part to a book whose key is no longer made
// from its title and author (a catalog-only title edit, a key from an ASIN), which title and
// author alone would not find. Parts is how many parts the book has; with none a standing
// book keeps its count, and a book the import makes takes the count its parts state.
//
// Encodings says the files are other encodings of the parts of the book PID names, as a
// better download of the same edition is, each of the part at the place it is given
// (AcquiredFile.Part, which a file of a book of several parts needs; a file given none
// encodes the book's only part). A file and its part pair as one part when they run as
// long (model.EncodingLengthsMatch), in one codec too, the better encoding playing and the
// other kept as its alternate, and later scans keep the pair (in a managed library, a
// catalog made again over it too, by the names the import gives the two). A file given a
// place no part holds becomes the part there, unless a part of the book stands at no number
// (inbox.HoldNoPart); one given the place of a part that does not run as long is held
// (inbox.HoldPlaceTaken). A file held holds the book's other files with it.
//
// Without Encodings, a file the plan can tell is a standing part downloaded again is held
// (inbox.HoldPlaceTaken) rather than landing beside it as another part: one whose own tags
// or name place it where a part stands and that runs as long as that part or carries its
// title, and one stating no place, or only the first of one part, that runs as long as a
// book of one file under its title. A copy of the part, and an encoding of it in another
// codec, sample rate or bit depth that meets it at its place, is its alternate instead. The
// hold names the part and the book (the occupant's ItemPID, and AcquiredFileResult.BookPID
// on each file of the book the plan lays out), for the host to plan the files again as that
// book's encodings.
type AcquiredBook struct {
	PID       model.PID
	Title     string
	Author    string
	Parts     int
	Encodings bool
}

// AcquiredMeta carries the origin provenance recorded against an acquired item plus
// the per-kind ingest options.
type AcquiredMeta struct {
	// Origin provenance recorded in the acquisition table. An empty SourceType makes no
	// claim about the mechanism: the store writes manual when it first records the row,
	// since an explicitly acquired item is never plain local, and leaves a standing type
	// alone on a re-record. Passing manual is a claim and does replace one. Local is the
	// read-side default for an item with no acquisition row. SourceURL and SourceID are
	// the acquisition's address, which a file's own (AcquiredFile) takes the place of.
	SourceType      model.SourceType
	SourceURL       string
	SourceID        string
	Provider        string
	ProviderVersion string
	OptionsJSON     string

	// Track/book placement.
	Profile   string          // organization profile override (empty = the target library's)
	Copy      bool            // copy instead of move the source file
	DupPolicy model.DupPolicy // catalog-duplicate policy (default skip)
	// HoldUnits keeps an album's tracks of ImportAcquiredUnit, those naming one album
	// title, where they are when one of them cannot land, as a book's parts always are.
	HoldUnits bool
	// Book names the book a book's parts are filed into (AcquiredBook); nil leaves each part
	// to its tags. A part whose own tags and name give that book and its place imports as it
	// would without it, unless it is another encoding of a part (AcquiredBook.Encodings), and
	// the rest keep the assignment for later scans (Library.AssignBookParts).
	Book *AcquiredBook

	// Episode ingest.
	ShowPID   model.PID // existing show to add the episode under; empty creates a manual show
	ShowTitle string    // manual show title when ShowPID is empty (default "Acquired")
	Title     string    // episode title (default the file base name)
	Pinned    *bool     // pinned episode; default true for acquired episodes
}

// AcquiredResult reports an ImportAcquired. For a track/book it carries a reviewable
// import Plan (apply it with ApplyImport); for an episode the ingest is immediate and
// EpisodePID/FilePID/Path name the result.
type AcquiredResult struct {
	Kind       model.Kind
	Plan       *inbox.Plan // track/book: review, then ApplyImport
	EpisodePID model.PID   // episode: the ingested episode
	FilePID    model.PID   // episode: its attached file, when a local file was provided
	Path       string      // episode: the placed file path, when attached

	// AlreadyPresent reports that the acquired file's audio essence is already in the
	// catalog, resolved independent of DupPolicy, so a DupAllow import of a genuine
	// duplicate still reports it. AlreadyPresentPID names the existing item, for a cue
	// rip's file its first track. Set for the track/book path only; the host can pre-check
	// an episode via ResolveRef. Whether the file was skipped or imported is the action's
	// Outcome.
	AlreadyPresent    bool
	AlreadyPresentPID model.PID
	// AttachedTo names the item a DupAllow import going ahead joins as an alternate: the
	// one already holding this audio, which keeps its metadata and takes no acquisition
	// from the file. Empty when nothing would be attached. A file whose tags give it
	// another identity (a different recording id) starts an item of its own instead, so
	// the applied report's Files say what happened.
	AttachedTo model.PID
	// Restores names the item whose gone file held this audio, which the import brings
	// back (inbox.Action.Restores); AlreadyPresent is false then, no file of it being on
	// disk.
	Restores model.PID
	// Assigned says the file is filed by AcquiredMeta.Book (AcquiredFileResult.Assigned),
	// and BookPID names the standing book a book's file joins or is held from.
	Assigned bool
	BookPID  model.PID
	// AlbumPID and the rest name the album a track joins (AcquiredFileResult).
	AlbumPID         model.PID
	AlbumTitle       string
	AlbumArtist      string
	AlbumArtists     []string
	AlbumYear        int
	AlbumCompilation bool
}

// ImportAcquired routes an acquired or manual file by kind. Tracks and books go through
// the import planner for the matching managed library, with duplicate checks,
// destination rendering, free-space checks, and acquisition provenance; a kind the file's
// tags and its library would not give it is pinned on the item with a kind lock. Episodes
// go into the internal podcast library under an existing or manual show, pinned by
// default. WaxBin never performs platform extraction itself.
func (l *Library) ImportAcquired(ctx context.Context, file AcquiredFile, kind model.Kind, meta AcquiredMeta) (*AcquiredResult, error) {
	if kind == model.KindEpisode && (meta.Book != nil || file.Disc != 0 || file.Part != 0 || file.Place != nil) {
		return nil, waxerr.New(waxerr.CodeInvalid, "Library.ImportAcquired", "an episode is filed under its show, not a book or an album")
	}
	switch kind {
	case model.KindTrack, model.KindBook:
		unit, err := l.importAcquiredUnit(ctx, "Library.ImportAcquired", []AcquiredFile{file}, kind, meta, false)
		if err != nil {
			return nil, err
		}
		f := unit.Files[0]
		return &AcquiredResult{Kind: kind, Plan: unit.Plan, AlreadyPresent: f.AlreadyPresentPID != "",
			AlreadyPresentPID: f.AlreadyPresentPID, AttachedTo: f.AttachedTo, Restores: f.Restores, Assigned: f.Assigned, BookPID: f.BookPID,
			AlbumPID: f.AlbumPID, AlbumTitle: f.AlbumTitle, AlbumArtist: f.AlbumArtist, AlbumArtists: f.AlbumArtists, AlbumYear: f.AlbumYear, AlbumCompilation: f.AlbumCompilation}, nil
	case model.KindEpisode:
		return l.importAcquiredEpisode(ctx, file, meta)
	default:
		return nil, waxerr.New(waxerr.CodeInvalid, "Library.ImportAcquired", "unsupported acquired kind: "+string(kind))
	}
}

// AcquiredUnitResult is ImportAcquiredUnit's answer: the one reviewable plan of the unit's
// files (apply it with ApplyImport), what it would do with each file, in the order the
// files were given, and the front cover the files the plan lands would give their album or
// book.
type AcquiredUnitResult struct {
	Plan  *inbox.Plan
	Files []AcquiredFileResult
	Front *AcquiredFront
}

// AcquiredFront is the front cover a unit of acquired files would draw once filed: the
// picture its files state in their tags, as the catalog keeps it (Art.Hash is the
// SourceHash ArtFronts gives once the files are filed), whether it stands in for a cover,
// and the file that states it. The files are read in the order the catalog hears them, an
// album's tracks as they land, a book's primary part first, then its other parts by
// position, then the other encodings of its parts, and the first real picture is the front,
// else the first stand-in. Placeholder is the catalog's mark for the picture when it holds
// one (SetArtPlaceholder), else the host's word (AcquiredFile.PlaceholderCover).
//
// What the catalog holds already is left out: the album or book the files join, an item a
// file joins as a copy of its audio (AcquiredFileResult.AttachedTo), and the covers of a
// release group or an artist. BookPID names the standing book a book's files are filed into
// and AlbumPID the standing album tracks land on, whose own cover ArtFronts answers.
type AcquiredFront struct {
	Art               *model.ArtImage // nil when no file states a picture
	Placeholder       bool
	Path              string // the file that states it, as it was handed over
	BookPID, AlbumPID model.PID
}

// AcquiredFileResult is what a unit's plan would do with one of its files: its outcome and
// hold code, the item it restores, and AcquiredResult's already-present and attach answers.
// BookPID names the standing book a book's file joins or is held from
// (inbox.Action.BookPID), and AlbumPID the standing album a track of the names it is laid out by
// joins, whose title, album artist, year and compilation flag it is laid out by in turn
// (inbox.Action.AlbumTitle), all of them empty for an album left with no song. A file placed by the
// pid of such an album and no name has none to join it by.
type AcquiredFileResult struct {
	Path              string
	Outcome           inbox.Outcome
	Code              inbox.HoldCode
	Restores          model.PID
	AlreadyPresentPID model.PID
	AttachedTo        model.PID
	BookPID           model.PID
	AlbumPID          model.PID
	AlbumTitle        string
	AlbumArtist       string
	AlbumArtists      []string
	AlbumYear         int
	AlbumCompilation  bool
	// Assigned says the file is filed by the book AcquiredMeta.Book names rather than by its
	// own tags, which do not give that book and place, or is another encoding of a part
	// (AcquiredBook.Encodings).
	Assigned bool
}

// ImportAcquiredUnit plans files a host acquired together (an album's tracks, a book's
// parts) as one import of kind, track or book: one pass reads each file once, and the
// folder rule, the book numbering and the claims on destinations and audio see every file
// of the unit at once, so a book's parts number among each other and two files bound for
// one place are told apart before either lands. With meta.HoldUnits an album one of whose
// tracks cannot land stays where it is whole, as a book always does. Each file's action
// carries the origin its item records (inbox.Action.Acquisition), the file's own address
// included. ApplyImport applies the plan, checking it again first. ImportAcquired is the
// one-file form.
func (l *Library) ImportAcquiredUnit(ctx context.Context, files []AcquiredFile, kind model.Kind, meta AcquiredMeta) (*AcquiredUnitResult, error) {
	const op = "Library.ImportAcquiredUnit"
	if kind != model.KindTrack && kind != model.KindBook {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "a unit is tracks or a book, not "+string(kind))
	}
	return l.importAcquiredUnit(ctx, op, files, kind, meta, true)
}

// AcquiredUnitFront answers the front cover acquired files would give their album or book,
// as ImportAcquiredUnit's Front does, from their tags and pictures alone, so it suits a
// list of units waiting to be filed. It takes ImportAcquiredUnit's arguments and refuses
// what that refuses, and writes nothing.
//
// It reads no audio and plans no destination, so it cannot tell a file the catalog holds
// already, one held from landing, or another encoding of a part from a part: it takes every
// file as landing and every file of a book as a part. A release shipping a book as m4b and
// mp3 together is read as parts here, the m4b first, as the part with the strongest book
// signal, where the plan pairs each part with its other encoding and reads the one that
// plays first. It decodes no picture either: a cover past art.MaxSourceDim that the catalog
// has not kept before comes back as it arrived, whose hash is not the one ArtFronts gives
// once the files are filed.
func (l *Library) AcquiredUnitFront(ctx context.Context, files []AcquiredFile, kind model.Kind, meta AcquiredMeta) (*AcquiredFront, error) {
	const op = "Library.AcquiredUnitFront"
	if kind != model.KindTrack && kind != model.KindBook {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "a unit is tracks or a book, not "+string(kind))
	}
	req, paths, err := l.acquiredRequest(ctx, op, files, kind, meta)
	if err != nil {
		return nil, err
	}
	covers, standing, err := l.importer.Covers(ctx, req, paths, kind)
	if err != nil {
		return nil, err
	}
	return l.acquiredFront(ctx, covers, files, standing, false)
}

// acquiredRequest checks acquired files and builds the request that plans them into the
// matching managed library, with their paths.
func (l *Library) acquiredRequest(ctx context.Context, op string, files []AcquiredFile, kind model.Kind, meta AcquiredMeta) (inbox.Request, []string, error) {
	if len(files) == 0 {
		return inbox.Request{}, nil, waxerr.New(waxerr.CodeInvalid, op, "no acquired files")
	}
	paths := make([]string, len(files))
	for i, f := range files {
		if strings.TrimSpace(f.Path) == "" {
			return inbox.Request{}, nil, waxerr.New(waxerr.CodeInvalid, op, "no acquired file path")
		}
		paths[i] = f.Path
	}
	lib, err := l.managedLibraryForKind(ctx, kind)
	if err != nil {
		return inbox.Request{}, nil, err
	}
	assign, err := l.acquiredAssignment(ctx, op, files, kind, meta.Book, lib)
	if err != nil {
		return inbox.Request{}, nil, err
	}
	places, err := l.acquiredPlaces(ctx, op, files, kind, lib)
	if err != nil {
		return inbox.Request{}, nil, err
	}
	prof, err := libraryProfile(l.profileSet(), op, lib, meta.Profile)
	if err != nil {
		return inbox.Request{}, nil, err
	}
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return inbox.Request{}, nil, err
	}
	return inbox.Request{
		Library: lib, Profile: prof, DupPolicy: meta.DupPolicy, Copy: meta.Copy,
		ReserveBytes: l.opts.FreeSpaceReserveBytes, Hold: l.readOnlySources(ctx, libs, meta.Copy),
		HoldUnits: meta.HoldUnits, Acquired: true, Assign: assign, Places: places,
	}, paths, nil
}

// acquiredPlaces checks the names acquired tracks are laid out by (AcquiredFile.Place) and
// returns them by each file's absolute path. An album given by its pid has to be of lib, the
// library the import lands in.
func (l *Library) acquiredPlaces(ctx context.Context, op string, files []AcquiredFile, kind model.Kind, lib *model.Library) (map[string]*AcquiredPlace, error) {
	places := map[string]*AcquiredPlace{}
	albums := map[model.PID]bool{}
	for _, f := range files {
		if f.Place == nil {
			continue
		}
		if kind != model.KindTrack {
			return nil, waxerr.New(waxerr.CodeInvalid, op, f.Path+" is given names to place it by, which only a track takes; a book is named by AcquiredMeta.Book")
		}
		if why := f.Place.Check(); why != "" {
			return nil, waxerr.New(waxerr.CodeInvalid, op, f.Path+": "+why)
		}
		if al := f.Place.AlbumPID; al != "" && !albums[al] {
			if err := l.store.CheckAlbumLibrary(ctx, al, lib.ID); err != nil {
				return nil, err
			}
			albums[al] = true
		}
		path := f.Path
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		places[path] = f.Place
	}
	return places, nil
}

// importAcquiredUnit plans acquired tracks or books into the matching managed library, and
// with front the front cover the files would give their album or book. The returned plan is
// still dry-run; ApplyImport performs the moves and records the acquisition rows.
func (l *Library) importAcquiredUnit(ctx context.Context, op string, files []AcquiredFile, kind model.Kind, meta AcquiredMeta, front bool) (*AcquiredUnitResult, error) {
	req, paths, err := l.acquiredRequest(ctx, op, files, kind, meta)
	if err != nil {
		return nil, err
	}
	var plan *inbox.Plan
	var covers []inbox.Cover
	if front {
		plan, covers, err = l.importer.PlanCovers(ctx, req, paths, kind)
	} else {
		plan, err = l.importer.PlanPaths(ctx, req, paths, kind)
	}
	if err != nil {
		return nil, err
	}
	bySrc := make(map[string]*inbox.Action, len(plan.Actions))
	for i := range plan.Actions {
		bySrc[plan.Actions[i].Src] = &plan.Actions[i]
	}
	res := &AcquiredUnitResult{Plan: plan, Files: make([]AcquiredFileResult, len(files))}
	attaching := map[string]bool{}
	for i, f := range files {
		r := AcquiredFileResult{Path: f.Path}
		src := f.Path
		if abs, err := filepath.Abs(src); err == nil {
			src = abs
		}
		if a := bySrc[src]; a != nil {
			a.PlaceholderCover, a.Acquisition = f.PlaceholderCover, acquiredOrigin(meta, f, a.Multipart)
			r.Outcome, r.Code, r.Restores, r.Assigned, r.BookPID = a.Outcome, a.Code, a.Restores, a.Assign != nil, a.BookPID
			r.AlbumPID, r.AlbumTitle, r.AlbumArtist, r.AlbumYear, r.AlbumCompilation = a.AlbumPID, a.AlbumTitle, a.AlbumArtist, a.AlbumYear, a.AlbumCompilation
			r.AlbumArtists = a.AlbumArtists
			// Already-present is reported whatever the policy, from the cataloged files the
			// plan's duplicate gate read, so a DupAllow import of a genuine duplicate still
			// says so and a duplicate never reads as absent; audio whose only file is gone is
			// not present but restored. A lookup error is not fatal.
			if a.Restores == "" && a.Essence != "" {
				if occ, err := l.store.FilesByEssence(ctx, a.Essence); err == nil {
					if h := presentHolder(occ, kind); h != nil {
						r.AlreadyPresentPID = h.ItemPID
						if a.Outcome == inbox.OutcomeImport && h.Kind == kind {
							r.AttachedTo, attaching[src] = h.ItemPID, true
						}
					}
				}
			}
		}
		res.Files[i] = r
	}
	if !front {
		return res, nil
	}
	// A file joining the item that holds its audio gives the unit's album or book nothing.
	covers = slices.DeleteFunc(covers, func(c inbox.Cover) bool { return attaching[c.Src] })
	if res.Front, err = l.acquiredFront(ctx, covers, files, inbox.StandingOf(plan.Actions), true); err != nil {
		return nil, err
	}
	return res, nil
}

// acquiredFront picks the front a unit's files state from the covers each states in the
// order the catalog hears them (model.StatedFront), each marked as the catalog marked its
// picture, else as the host marked the file, and reads the picked picture again, scaled as
// the catalog would keep it when scale is set.
func (l *Library) acquiredFront(ctx context.Context, covers []inbox.Cover, files []AcquiredFile, standing inbox.Standing, scale bool) (*AcquiredFront, error) {
	given := make(map[string]AcquiredFile, len(files))
	for _, f := range files {
		src := f.Path
		if abs, err := filepath.Abs(src); err == nil {
			src = abs
		}
		given[src] = f
	}
	said := make([]model.FrontStatement, len(covers))
	for i, c := range covers {
		said[i] = model.FrontStatement{Hash: c.Hash, Placeholder: given[c.Src].PlaceholderCover}
		if c.Mark != nil {
			said[i].Placeholder = *c.Mark
		}
	}
	front := &AcquiredFront{BookPID: standing.BookPID, AlbumPID: standing.AlbumPID}
	i, _ := model.StatedFront(said)
	if i < 0 {
		return front, nil
	}
	art, err := l.importer.KeptCover(ctx, covers[i].Src, scale)
	if err != nil {
		return nil, err
	}
	front.Art, front.Placeholder, front.Path = art, said[i].Placeholder, given[covers[i].Src].Path
	return front, nil
}

// acquiredAssignment checks the book an acquisition names (AcquiredMeta.Book) and the places
// its files take, and returns what the import files them by, nil when it names none. The
// book must stand in lib, the library the import lands in, when a pid names it.
func (l *Library) acquiredAssignment(ctx context.Context, op string, files []AcquiredFile, kind model.Kind, b *AcquiredBook, lib *model.Library) (*inbox.Assignment, error) {
	refuse := func(msg string) error { return waxerr.New(waxerr.CodeInvalid, op, msg) }
	if b == nil {
		for _, f := range files {
			if f.Disc != 0 || f.Part != 0 {
				return nil, refuse(f.Path + " is given a part number but no book (AcquiredMeta.Book)")
			}
		}
		return nil, nil
	}
	if kind != model.KindBook {
		return nil, refuse("a book is named only for a book's parts, not a " + string(kind))
	}
	if b.Parts < 0 {
		return nil, refuse("a book has no fewer than 0 parts")
	}
	asg := &inbox.Assignment{Parts: b.Parts, Places: map[string]int{}, Encodings: b.Encodings}
	var own []int // the positions of the parts of the book PID names
	switch {
	case b.PID != "" && (b.Title != "" || b.Author != ""):
		return nil, refuse("a book is named by its pid or by its title and author, not both")
	case b.Encodings && b.PID == "":
		return nil, refuse("a book whose parts are encoded again is named by its pid")
	case b.PID != "":
		st, err := l.store.BookStanding(ctx, b.PID)
		if err != nil {
			return nil, err
		}
		v, err := l.store.ItemByPID(ctx, b.PID)
		if st == nil || waxerr.Is(err, waxerr.CodeNotFound) {
			return nil, refuse("no book has pid " + string(b.PID))
		}
		if err != nil {
			return nil, err
		}
		parts, err := l.store.ItemFiles(ctx, b.PID)
		if err != nil {
			return nil, err
		}
		for _, p := range parts {
			if p.Role == "alternate" {
				continue
			}
			if p.LibraryPID != lib.PID {
				return nil, refuse("book " + string(b.PID) + " has files in another library than " + lib.DisplayRoot)
			}
			own = append(own, p.Position)
		}
		asg.BookPID, asg.Key, asg.Title, asg.Author = b.PID, st.Key, st.Title, v.Artist
	case strings.TrimSpace(b.Title) == "":
		return nil, refuse("a book is named by its pid or its title")
	default:
		asg.Title, asg.Author = strings.TrimSpace(b.Title), strings.TrimSpace(b.Author)
	}
	for _, f := range files {
		p := model.PartPosition(f.Disc, f.Part)
		switch {
		case f.Disc < 0 || f.Part < 0 || f.Part >= model.DiscStride || f.Disc > 0 && f.Part == 0:
			return nil, refuse(fmt.Sprintf("disc %d part %d is no part's place (parts number from 1, below %d)", f.Disc, f.Part, model.DiscStride))
		case f.Part == 0 && !b.Encodings:
			continue
		case f.Part == 0 && len(own) != 1:
			return nil, refuse(f.Path + " is given no part, which an encoding of a part of a book of several names (AcquiredFile.Part)")
		case f.Part == 0:
			p = own[0] // a book's only part, which may stand at no number
		case b.Parts > 0 && f.Part > b.Parts && f.Part != model.BackMatterPlace:
			return nil, refuse(fmt.Sprintf("part %d is past the book's %d parts", f.Part, b.Parts))
		}
		path := f.Path
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		for other, q := range asg.Places {
			if q == p && other != path && f.Part != model.BackMatterPlace {
				return nil, refuse(fmt.Sprintf("two files are given disc %d part %d", f.Disc, f.Part))
			}
		}
		asg.Places[path] = p
	}
	return asg, nil
}

// presentHolder is the cataloged file that holds a staged file's audio, among the files
// holding its essence: one on disk, or out of reach and so not known gone, of the import's
// kind where there is one. It names the item it backs, for a cue rip's file the first
// track. It reads the files by the rule the plan's duplicate gate does (inbox.HeldAudio),
// so the two answers agree.
func presentHolder(occ []model.FileOccupant, kind model.Kind) *model.FileOccupant {
	var held *model.FileOccupant
	for i := range occ {
		o := &occ[i]
		if !o.OnDisk && o.Reachable {
			continue
		}
		if o.Kind == kind {
			return o
		}
		if held == nil {
			held = o
		}
	}
	return held
}

// importAcquiredEpisode ingests an acquired episode into the internal podcast
// library: it resolves or creates the target show, upserts the episode (pinned), and
// attaches the local file when one is provided (else the episode stays remote for a
// later download). It records the origin provenance on the episode item.
func (l *Library) importAcquiredEpisode(ctx context.Context, file AcquiredFile, meta AcquiredMeta) (*AcquiredResult, error) {
	const op = "Library.ImportAcquired"
	if file.PlaceholderCover {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "a placeholder cover is a track's or a book's; an episode's cover is its own")
	}
	if strings.TrimSpace(file.Path) != "" && !meta.Copy {
		libs, err := l.store.Libraries(ctx)
		if err != nil {
			return nil, err
		}
		if lib := l.readOnlyHolder(ctx, libs).holding(file.Path); lib != nil {
			return nil, waxerr.New(waxerr.CodeLocked, op,
				"cannot move "+file.Path+" out of read-only library "+string(lib.PID)+"; import a copy instead")
		}
	}
	showPID := meta.ShowPID
	if showPID == "" {
		title := strings.TrimSpace(meta.ShowTitle)
		if title == "" {
			title = "Acquired"
		}
		pod, err := l.podcasts.AddManual(ctx, title, podcast.ManualOptions{})
		if err != nil {
			return nil, err
		}
		showPID = pod.PID
	}
	origin := acquiredOrigin(meta, file, false)
	epTitle := strings.TrimSpace(meta.Title)
	if epTitle == "" && file.Path != "" {
		epTitle = filepath.Base(file.Path)
	}
	if epTitle == "" && origin.SourceURL == "" {
		return nil, waxerr.New(waxerr.CodeInvalid, op, "acquired episode needs a title, file, or source url")
	}
	pinned := true
	if meta.Pinned != nil {
		pinned = *meta.Pinned
	}
	res, err := l.podcasts.AddEpisode(ctx, showPID, model.FeedEpisode{
		Title: epTitle, EnclosureURL: origin.SourceURL,
	}, pinned)
	if err != nil {
		return nil, err
	}
	out := &AcquiredResult{Kind: model.KindEpisode, EpisodePID: res.EpisodePID}
	if strings.TrimSpace(file.Path) != "" {
		dr, err := l.podcasts.ImportEpisodeFile(ctx, res.EpisodePID, file.Path, meta.Copy)
		if err != nil {
			return nil, err
		}
		out.FilePID, out.Path = dr.FilePID, dr.Path
	}
	// Record origin provenance on the episode item, so reads and queries can report
	// where it came from.
	if err := l.store.PutAcquisition(ctx, res.EpisodePID, *origin); err != nil {
		return nil, err
	}
	return out, nil
}

// acquiredOrigin is the origin a file of an acquisition records on its item: the
// acquisition's, with the file's own address in its place (AcquiredFile) unless the file
// is a part of a book with others and the acquisition names an address of its own.
func acquiredOrigin(meta AcquiredMeta, f AcquiredFile, multipart bool) *model.AcquisitionInput {
	in := acquisitionInput(meta)
	own := f.SourceURL != "" || f.SourceID != ""
	if own && (!multipart || meta.SourceURL == "" && meta.SourceID == "") {
		in.SourceURL, in.SourceID = f.SourceURL, f.SourceID
	}
	return in
}

// acquisitionInput builds the provenance row input from acquired metadata. The source
// type is carried through as given, empty included: the store supplies 'manual' when it
// first records a row, and reads an empty type on a re-record as "no claim about the
// mechanism" rather than as a downgrade. Defaulting here would make an unstated type
// indistinguishable from a stated 'manual' before the store ever saw it.
func acquisitionInput(meta AcquiredMeta) *model.AcquisitionInput {
	return &model.AcquisitionInput{
		SourceType: meta.SourceType, SourceURL: meta.SourceURL, SourceID: meta.SourceID,
		Provider: meta.Provider, ProviderVersion: meta.ProviderVersion, OptionsJSON: meta.OptionsJSON,
	}
}

// Acquisition returns an item's origin provenance, or CodeNotFound when it was
// locally scanned (no acquisition row).
func (l *Library) Acquisition(ctx context.Context, pid model.PID) (*model.Acquisition, error) {
	return l.store.AcquisitionByItem(ctx, pid)
}

// AcquisitionEditOptions governs the two acquisition curation verbs: the lock to leave
// behind, whether a standing lock is overridden, and whether the file's own acquisition
// tags are rewritten to match.
//
// There is no attribution here, unlike the other curation options. AcquisitionInput
// already carries a Provider, meaning the provider that acquired the item, and an
// attribution Provider on the same call would mean the service that supplied the value.
// Two meanings under one flag name on one command is worse than no attribution: the lock
// row's source is model.SourceUser.
type AcquisitionEditOptions struct {
	Lock model.LockChange
	// LockBy is whose lock a LockOn sets, nil for a person's.
	LockBy    *model.Attribution
	Force     model.Force // which locks the write passes, as on EditOptions
	WriteBack bool
}

// SetAcquisition replaces an item's origin provenance with the row given. It is the
// correction the merge-wise recording path cannot express, since that one never lowers a
// field: every column here is written as given, so a wrong url, id or provider can be
// emptied and a wrong type can be moved down.
//
// A zero AcquiredAt preserves the standing stamp and a non-zero one moves it. The lock is
// left alone by default, matching every other curation verb; a standing lock refuses the
// write with CodeLocked unless Force is set. With WriteBack the item's files also get the
// matching SOURCE_URL/SOURCE_ID/ACQUISITION_DATE tags, which is what keeps the correction
// across a rescan without leaning on the lock.
func (l *Library) SetAcquisition(ctx context.Context, pid model.PID, in model.AcquisitionInput, opts AcquisitionEditOptions) error {
	// Read the standing stamp before the write, since a zero AcquiredAt preserves it and
	// the input alone would then strip a date the row still holds. A NotFound is the
	// answer, not a failure: it says the store is about to mint one.
	var priorAt int64
	if opts.WriteBack {
		prior, err := l.store.AcquisitionByItem(ctx, pid)
		if err != nil && !waxerr.Is(err, waxerr.CodeNotFound) {
			return err
		}
		if prior != nil {
			priorAt = prior.AcquiredAt
		}
	}
	if err := l.store.SetAcquisition(ctx, pid, in, opts.Lock.By(opts.LockBy), opts.Force); err != nil {
		return err
	}
	if !opts.WriteBack {
		return nil
	}
	// The stamp only reaches the file when someone actually knows it: the caller stated
	// it, or the row already carried one. A brand-new row gets scan time, which the
	// catalog holds as the approximation it is, and a file cannot say that. Writing it
	// would state a wrong date with confidence and outlive the catalog that knew better,
	// which is the trap insertAcquisitionIfAbsentTx refuses file mtime for.
	acquiredAt := in.AcquiredAt
	if acquiredAt == 0 {
		acquiredAt = priorAt
	}
	return l.writeBackAcquisition(ctx, "waxbin.SetAcquisition", pid,
		meta.AcquisitionTagEdits(in.SourceURL, in.SourceID, acquiredAt))
}

// ClearAcquisition removes an item's origin provenance, so the item falls back to the
// source it reads without a row of its own: its show's type for an episode, and local for
// everything else. Recording is merge-wise and never lowers a field, so this is the way to
// take a wrong row off outright. An item with no row is unaffected.
//
// The signature gained options, and the default lock is what makes a clear stick. The
// break is deliberate but it is not the fix on its own: AcquisitionEditOptions{} is
// LockUnchanged, so a caller who mechanically added an empty struct to quiet the compiler
// would have got the identical non-durable clear in silence. A clear leaves nothing
// behind, and the file still carries the tags the wrong row came from, so the next full
// scan re-derives it. LockUnchanged therefore means LockOn here, and LockOff is the
// explicit opt-out. WriteBack is the other half: it strips the tags themselves, so the
// origin stays gone with no lock holding it.
func (l *Library) ClearAcquisition(ctx context.Context, pid model.PID, opts AcquisitionEditOptions) error {
	if err := l.store.ClearAcquisition(ctx, pid, opts.Lock.By(opts.LockBy), opts.Force); err != nil {
		return err
	}
	if !opts.WriteBack {
		return nil
	}
	return l.writeBackAcquisition(ctx, "waxbin.ClearAcquisition", pid,
		meta.AcquisitionTagEdits("", "", 0))
}

// writeBackAcquisition applies acquisition tag edits across an item's files.
//
// The lock is the catalog agreeing to ignore evidence that is still sitting in the file.
// That evidence outlives the catalog: it survives an export, a copy, a rebuild, and any
// other tool that reads the tags, and it is what makes a bare clear come back. Stripping
// it is the durable half, and it is the same answer edit_entity's write-back gives to a
// cleared MusicBrainz id.
//
// Only the url, id and date travel. The source type and provider have no tag to hold
// them, so a re-derive from a stripped-of-its-row file reads 'manual' with no provider
// whatever the catalog said, which is why a corrected type still wants its lock.
//
// An episode is refused. Its file is machine-owned and re-fetched on retention, so a tag
// write would be undone by the next download while the catalog row is authoritative
// either way. A book fans out across every part, like every other write-back here.
func (l *Library) writeBackAcquisition(ctx context.Context, op string, itemPID model.PID, edits []meta.TagEdit) error {
	// Everything below runs after the catalog write committed, so a lookup failure is a
	// write-back failure to report rather than a hard error that would hide it.
	item, err := l.store.ItemByPID(ctx, itemPID)
	if err != nil {
		return writeBackSetupFailure(itemPID, nil, err)
	}
	if item.Kind != model.KindTrack && item.Kind != model.KindBook {
		return l.refuseWriteBack(ctx, itemPID, nil,
			"on-disk tag write-back is not supported for "+string(item.Kind)+" items; the acquisition change was applied")
	}
	return l.writeBackItemTags(ctx, op, itemPID, edits, []string{model.OwedAcquisition})
}

// Backup writes a self-contained byte copy of the catalog to dest. The copy contains
// every table, the secret table included, less what opts leaves out (secrets for a copy
// that will leave the host); the live catalog is untouched. It is written owner-only
// through dest+".part", synced, and published whole by a rename (port.WriteBackup), and a
// dest holding a file is refused. The generated thumbnails live in a file of their own
// beside the catalog, which no backup copies. A full backup is the disaster-recovery
// artifact.
func (l *Library) Backup(ctx context.Context, dest string, opts port.BackupOptions) error {
	return port.WriteBackup(ctx, dest, opts, l.store.BackupTo)
}

// Export writes a versioned logical JSON export of catalog metadata, critical
// per-user playback state, and the listening log. It never contains secrets and is
// for inspection and cross-tool portability; a byte Backup is the disaster-recovery
// path. It returns the export manifest.
func (l *Library) Export(ctx context.Context, w io.Writer) (*port.Manifest, error) {
	allLibs, err := l.store.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	// Podcast downloads are local cache. The portable record is the subscription
	// list, exported through OPML, not the internal library or remote episode rows.
	libs := make([]*model.Library, 0, len(allLibs))
	for _, lib := range allLibs {
		if lib.Mode != model.ModePodcast {
			libs = append(libs, lib)
		}
	}
	allItems, err := l.store.QueryItems(ctx, query.New(query.EntityItems).Build(), "")
	if err != nil {
		return nil, err
	}
	items := make([]*model.ItemView, 0, len(allItems))
	exported := make(map[model.PID]bool, len(allItems))
	for _, it := range allItems {
		if it.Kind != model.KindEpisode {
			items = append(items, it)
			exported[it.PID] = true
		}
	}
	allPlays, err := l.store.AllPlayStates(ctx)
	if err != nil {
		return nil, err
	}
	// Drop play states for items the export omits (episodes), so the manifest never
	// carries a row referencing an item that is not in it; the session stream below
	// is filtered the same way.
	plays := make([]model.PlayState, 0, len(allPlays))
	for _, ps := range allPlays {
		if exported[ps.ItemPID] {
			plays = append(plays, ps)
		}
	}
	schema, err := l.store.CatalogVersion(ctx)
	if err != nil {
		return nil, err
	}

	// Capture each item's path relative to its library root, so the export carries
	// a portable rel path rather than a machine-specific absolute one.
	relByPID := make(map[model.PID]string, len(items))
	for _, it := range items {
		if it.DisplayPath == "" {
			continue
		}
		if lib := libraryContaining(libs, it.DisplayPath); lib != nil {
			if rel, err := filepath.Rel(lib.RootPath(), it.DisplayPath); err == nil {
				relByPID[it.PID] = rel
			}
		}
	}
	relOf := func(pid model.PID) string { return relByPID[pid] }

	// The credits, folded per item in one query. They are the one relational fan-out the
	// export carries, because a curated credit joins with a comma the splitter never
	// splits on, so Artist alone cannot bring it back.
	creditsByPID := map[model.PID][]port.CreditExport{}
	err = l.store.ExportCredits(ctx,
		func(pid model.PID) bool { return exported[pid] },
		func(pid model.PID, c model.Contributor) error {
			creditsByPID[pid] = append(creditsByPID[pid], port.CreditExport{Role: string(c.Role), Name: c.Name, Instruments: c.Instruments})
			return nil
		})
	if err != nil {
		return nil, err
	}
	creditsOf := func(pid model.PID) []port.CreditExport { return creditsByPID[pid] }

	// The listening log grows with listening rather than with the catalog, so it is
	// not built into the snapshot: the store counts it first, the manifest goes out
	// ahead of the rows with that exact number, and each row is written as it is
	// read.
	snap := port.BuildSnapshot(schema, time.Now().UnixNano(), libs, items, plays, nil, relOf, creditsOf)
	sw := port.NewSnapshotWriter(w)
	err = l.store.ExportSessions(ctx,
		func(pid model.PID) bool { return exported[pid] },
		func(n int) error {
			snap.Manifest.PlaySessions = n
			return sw.Begin(snap)
		},
		func(ps model.PlaySession) error { return sw.Session(port.SessionExport(ps)) })
	if err != nil {
		return nil, err
	}
	if err := sw.Close(); err != nil {
		return nil, err
	}
	return &snap.Manifest, nil
}

// Manifest returns the header an Export would carry, from count queries rather than
// the document: the same format, version, and counts under the same filters, without
// reading every item and the whole listening log to discard them. The store's
// ExportCounts mirrors Export's filters, and a test holds the two together.
func (l *Library) Manifest(ctx context.Context) (*port.Manifest, error) {
	counts, err := l.store.ExportCounts(ctx)
	if err != nil {
		return nil, err
	}
	schema, err := l.store.CatalogVersion(ctx)
	if err != nil {
		return nil, err
	}
	m := port.NewManifest(schema, time.Now().UnixNano(), counts.Libraries, counts.Items, counts.PlayStates, counts.PlaySessions)
	return &m, nil
}

// RelocateRoot re-points a library, every file under it and its trash journal at a new
// root path, for a portable restore onto a different machine or mount. The new path is
// validated with the moved library's entry substituted, so a relocation cannot create the
// overlap Open would refuse, through a link included (a link to the library's own folder
// is allowed), and like AddRoot's it must be an absolute folder a scan can walk, one not
// there yet only with AllowAbsent. It stats the new root, bounded as AddRoot
// does, before it takes the filesystem lease, and then holds the lease, so it is
// CodeConflict while a scan, organize, import or delete runs. The internal podcast
// library is not relocatable: its root follows the podcasts dir config.
func (l *Library) RelocateRoot(ctx context.Context, libPID model.PID, newRoot string, opts ...RootOption) error {
	if !filepath.IsAbs(newRoot) {
		return waxerr.New(waxerr.CodeInvalid, "Library.RelocateRoot", "new library root must be an absolute path: "+newRoot)
	}
	var o rootOptions
	for _, opt := range opts {
		opt(&o)
	}
	// Stat before the lease and rootMu, as AddRoot does, so a hung mount holds up no scan
	// or other root mutation; the refusal is reported after the overlap checks.
	resolved, walkable := l.checkAndResolve(ctx, newRoot, o.allowAbsent)
	if err := ctx.Err(); err != nil {
		return waxerr.FromContext("Library.RelocateRoot", err, waxerr.CodeIO)
	}
	return l.jobs.RunLeased(ctx, fsMutateScope, func(ctx context.Context) error {
		return l.relocateRoot(ctx, libPID, newRoot, walkable, resolved)
	})
}

// checkFolder is config.CheckFolder through the Library's root checker.
func (l *Library) checkFolder(ctx context.Context, path string, absent bool) error {
	path = filepath.Clean(path)
	return config.FolderVerdict(path, absent, l.roots.Check(ctx, path))
}

// checkAndResolve runs checkFolder on a candidate root and resolveRoots over the set it
// joins at once, both bounded, so a candidate that does not answer costs one timeout.
func (l *Library) checkAndResolve(ctx context.Context, path string, absent bool) (resolved map[string]string, walkable error) {
	done := make(chan map[string]string, 1)
	go func() { done <- l.resolveRoots(ctx, path) }()
	walkable = l.checkFolder(ctx, path, absent)
	return <-done, walkable
}

func (l *Library) relocateRoot(ctx context.Context, libPID model.PID, newRoot string, walkable error, resolved map[string]string) error {
	const op = "Library.RelocateRoot"
	// Serialize with AddRoot (and other relocations) so the read-validate-write is
	// atomic against a concurrent root mutation; see rootMu.
	l.rootMu.Lock()
	defer l.rootMu.Unlock()
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return err
	}
	var moved *model.Library
	for _, lib := range libs {
		if lib.PID == libPID {
			moved = lib
			break
		}
	}
	if moved == nil {
		return waxerr.New(waxerr.CodeNotFound, op, "no such library: "+string(libPID))
	}
	if moved.Mode == model.ModePodcast {
		return waxerr.New(waxerr.CodeInvalid, op,
			"the internal podcast library follows the podcasts dir config and cannot be relocated")
	}
	normalized, err := l.validateRootSet(ctx, libPID, config.Root{
		Path: newRoot, Mode: moved.Mode, Media: moved.Media, Profile: moved.Profile,
	}, resolved)
	if err != nil {
		return err
	}
	if walkable != nil {
		return walkable
	}
	if err := l.store.RelocateLibraryRoot(ctx, libPID, normalized.Path); err != nil {
		return err
	}
	// A configured root moves with its library in this handle. A later open still
	// configuring the old path registers it as a library of its own, or is refused where
	// it reaches the moved library's folder (checkConfiguredRoots).
	roots := slices.Clone(l.opts.Roots)
	for i := range roots {
		if pathx.SamePath(string(moved.Root), roots[i].Path) {
			roots[i].Path = normalized.Path
		}
	}
	l.opts.Roots = roots
	return nil
}

// SetSecret stores a named credential in the secret table. Values are never
// logged or written to a logical export, but a full byte Backup contains them
// unless redacted.
func (l *Library) SetSecret(ctx context.Context, key, value string) error {
	return l.store.SetSecret(ctx, key, value)
}

// GetSecret returns a stored credential, or CodeNotFound.
func (l *Library) GetSecret(ctx context.Context, key string) (string, error) {
	return l.store.GetSecret(ctx, key)
}

// DeleteSecret removes a stored credential.
func (l *Library) DeleteSecret(ctx context.Context, key string) error {
	return l.store.DeleteSecret(ctx, key)
}

// ReSealSecrets seals every plaintext secret with the configured cipher, leaving
// already-sealed values untouched, in one transaction. It is the one-time adoption
// step after a secret cipher is first configured and is idempotent. It requires a
// configured cipher (Options.SecretCipher). Returns the number of secrets sealed.
func (l *Library) ReSealSecrets(ctx context.Context) (int, error) {
	return l.store.ReSealSecrets(ctx)
}

// RotateSecrets re-seals every secret from oldCipher to newCipher under newKeyID in
// one transaction, so a crash rolls the whole rotation back rather than leaving a
// mix of key generations. After it succeeds the caller reopens the Library with
// newCipher as Options.SecretCipher. Returns the number of secrets rotated.
func (l *Library) RotateSecrets(ctx context.Context, oldCipher, newCipher model.SecretCipher, newKeyID string) (int, error) {
	return l.store.RotateSecrets(ctx, oldCipher, newCipher, newKeyID)
}

// InboxFolders returns the configured staging folders.
func (l *Library) InboxFolders() []string { return l.opts.Inbox }

// resolveManagedLibrary returns the managed library in libs identified by pid.
func resolveManagedLibrary(libs []*model.Library, pid model.PID) (*model.Library, error) {
	for _, lib := range libs {
		if lib.PID == pid {
			if lib.Mode != model.ModeManaged {
				return nil, waxerr.New(waxerr.CodeInvalid, "Library.import", "target library is not managed")
			}
			if lib.ReadOnly {
				return nil, waxerr.New(waxerr.CodeLocked, "Library.import", "target library "+string(pid)+" is read-only")
			}
			return lib, nil
		}
	}
	return nil, waxerr.New(waxerr.CodeNotFound, "Library.import", "no such library: "+string(pid))
}

// ReasonPodcastEpisode is the reason a delete of a podcast episode, or of its file, is
// refused: unfetching the episode is what takes its bytes off disk.
const ReasonPodcastEpisode waxerr.Reason = "podcast_episode"

// podcastOwned reports whether the trash/delete family must keep its hands off an item.
// `podcast unfetch` is the only verb that removes episode bytes, because `rm` archives
// the item ("files gone, history kept") where an episode's correct end state is remote
// and re-fetchable, and RestoreTrash would re-scan a trashed episode through the generic
// scanner into the library resolveLibraries refuses.
//
// It tests two things, because neither alone covers the set. The library mode catches
// anything ever placed in that tree but needs a path, and a never-downloaded episode has
// none. The kind test closes that, and holds because AttachEpisodeFile always binds the
// podcast library id.
func podcastOwned(libs []*model.Library, it *model.ItemView) bool {
	if it == nil {
		return false
	}
	return it.Kind == model.KindEpisode || inPodcastLibrary(libs, it.DisplayPath)
}

// inPodcastLibrary reports whether path sits under a ModePodcast root.
func inPodcastLibrary(libs []*model.Library, path string) bool {
	if path == "" {
		return false
	}
	lib := libraryContaining(libs, path)
	return lib != nil && lib.Mode == model.ModePodcast
}

// libraryContaining returns the library whose root contains path, or nil.
func libraryContaining(libs []*model.Library, path string) *model.Library {
	for _, lib := range libs {
		if pathx.UnderRoot(lib.RootPath(), path) {
			return lib
		}
	}
	return nil
}

func (l *Library) resolveLibraries(ctx context.Context, pid model.PID) ([]*model.Library, error) {
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	if pid == "" {
		userLibs := model.UserLibraries(libs)
		if len(userLibs) == 0 {
			return nil, waxerr.New(waxerr.CodeInvalid, "Library.Scan", "no library roots configured")
		}
		return userLibs, nil
	}
	for _, lib := range libs {
		if lib.PID == pid {
			// A generic scan would catalog downloaded episodes as tracks, so refuse the
			// internal podcast library even when named directly.
			if lib.Mode == model.ModePodcast {
				return nil, waxerr.New(waxerr.CodeInvalid, "Library.Scan",
					"cannot scan the internal podcast library")
			}
			return []*model.Library{lib}, nil
		}
	}
	return nil, waxerr.New(waxerr.CodeNotFound, "Library.Scan", "no such library: "+string(pid))
}

// managedLibraries returns every managed library, or an error when none exist.
func (l *Library) managedLibraries(ctx context.Context) ([]*model.Library, error) {
	libs, err := l.store.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	return managedOf(libs)
}

// managedOf returns the managed libraries in libs, or an error when there are none.
func managedOf(libs []*model.Library) ([]*model.Library, error) {
	var managed []*model.Library
	for _, lib := range libs {
		if lib.Mode == model.ModeManaged {
			managed = append(managed, lib)
		}
	}
	if len(managed) == 0 {
		return nil, waxerr.New(waxerr.CodeInvalid, "Library.managed", "no managed library configured")
	}
	return managed, nil
}

// routeWritable routes kind over every managed library, read-only ones included, so a
// read-only library never sends its kind elsewhere. When it is the one a kind routes
// to, the answer is nil with a reason naming it.
func routeWritable(managed []*model.Library, kind model.Kind) (*model.Library, string) {
	lib := routeManaged(managed, kind)
	if lib != nil && lib.ReadOnly {
		return nil, "the managed library for " + string(kind) + " media, " + string(lib.PID) + ", is read-only"
	}
	return lib, ""
}

// writableManaged returns the managed libraries not flagged read-only, or CodeLocked
// when every one is.
func writableManaged(managed []*model.Library) ([]*model.Library, error) {
	var out []*model.Library
	for _, lib := range managed {
		if !lib.ReadOnly {
			out = append(out, lib)
		}
	}
	if len(out) == 0 {
		return nil, waxerr.New(waxerr.CodeLocked, "Library.import", "every managed library is read-only")
	}
	return out, nil
}

// managedLibraryForKind picks the managed library for an item kind. A single
// type-specific library (music/audiobook) that accepts the kind wins over a mixed
// root. The choice errors when no library accepts the kind or more than one does, and
// is CodeLocked when the library it picks is read-only.
func (l *Library) managedLibraryForKind(ctx context.Context, kind model.Kind) (*model.Library, error) {
	managed, err := l.managedLibraries(ctx)
	if err != nil {
		return nil, err
	}
	lib, reason := routeWritable(managed, kind)
	if lib != nil {
		return lib, nil
	}
	if reason != "" {
		return nil, waxerr.New(waxerr.CodeLocked, "Library.import", reason)
	}
	return nil, waxerr.New(waxerr.CodeInvalid, "Library.import",
		"no managed library holds "+string(kind)+" media (or the choice is ambiguous); configure a media-typed root")
}

// routeManaged returns the managed library a kind routes to, or nil when there is no
// clear match. A single type-specific library wins; if none exists, a single mixed
// library wins. Any other case is ambiguous.
func routeManaged(managed []*model.Library, kind model.Kind) *model.Library {
	var typed, mixed *model.Library
	typedN, mixedN := 0, 0
	for _, lib := range managed {
		switch {
		case lib.MediaType() == model.MediaMixed:
			mixed, mixedN = lib, mixedN+1
		case lib.MediaType().Accepts(kind):
			typed, typedN = lib, typedN+1
		}
	}
	switch {
	case typedN == 1:
		return typed
	case typedN == 0 && mixedN == 1:
		return mixed
	default:
		return nil
	}
}

func addResult(dst *scan.Result, src *scan.Result) {
	dst.FilesSeen += src.FilesSeen
	dst.AudioFiles += src.AudioFiles
	dst.ItemsCreated += src.ItemsCreated
	dst.ItemsUpdated += src.ItemsUpdated
	dst.Relinked += src.Relinked
	dst.Unchanged += src.Unchanged
	dst.SidecarsUpdated += src.SidecarsUpdated
	dst.ArtistArt += src.ArtistArt
	dst.Missing += src.Missing
	dst.MissingHeld += src.MissingHeld
	dst.PartsGone += src.PartsGone
	dst.Skipped += src.Skipped
	dst.Errored += src.Errored
	dst.Copies += src.Copies
	dst.Reread += src.Reread
	dst.Promoted += src.Promoted
	dst.Dropped += src.Dropped
	dst.WalkErrors += src.WalkErrors
	dst.Links += src.Links
	dst.SubPathGone = dst.SubPathGone || src.SubPathGone
	dst.SubPathLinked = dst.SubPathLinked || src.SubPathLinked
	dst.RootUnreachable = dst.RootUnreachable || src.RootUnreachable
	dst.MergeIdentities(src)
}
