// Package config loads WaxBin's configuration with the precedence
// flag > env (WAXBIN_*) > json > default, and validates that library roots are
// absolute and non-overlapping (a file belongs to exactly one library).
package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// Root is a registered library root and its handling policy.
type Root struct {
	Path string     `json:"path"`
	Mode model.Mode `json:"mode"`
	// Media is the content class a managed root holds (music/audiobook/mixed).
	// Empty defaults to mixed, allowing one root to hold both tracks and books.
	Media   model.MediaType `json:"media,omitempty"`
	Profile string          `json:"profile"`
}

// ProfileDef describes a layout profile from configuration. A profile with the
// same name as a built-in overrides it; empty template fields inherit from the
// built-in or native defaults. The facade converts this config-only shape into
// organize.Profile, keeping config independent of organize.
type ProfileDef struct {
	Name      string `json:"name"`
	Music     string `json:"music,omitempty"`
	Audiobook string `json:"audiobook,omitempty"`
	Podcast   string `json:"podcast,omitempty"`
	TagWrite  bool   `json:"tag_write,omitempty"`
	// CompilationFolder names the folder compilations file under, and the album artist
	// organize's tag write gives them: Various Artists when unset, their own tagged album
	// artist when set empty (Various Artists for one tagged with none). One artist's best-of
	// that is flagged as a compilation goes there too, or under its artist, and keeps the album
	// artist it has, if any.
	CompilationFolder *string `json:"compilation_folder,omitempty"`
}

// PodcastConfig controls podcast downloads and remote fetch limits. Dir is an
// internal library root, validated so it cannot overlap a user root or inbox.
type PodcastConfig struct {
	Dir               string `json:"dir,omitempty"`                 // download directory (downloads require it)
	UserAgent         string `json:"user_agent,omitempty"`          // HTTP User-Agent
	BlockPrivateIPs   bool   `json:"block_private_ips,omitempty"`   // SSRF guard (refuse private/loopback)
	TimeoutSeconds    int    `json:"timeout_seconds,omitempty"`     // per-request timeout; a download's body by its silences (0 = default)
	MaxFeedBytes      int64  `json:"max_feed_bytes,omitempty"`      // cap on a feed/transcript body
	MaxEnclosureBytes int64  `json:"max_enclosure_bytes,omitempty"` // cap on an episode download
	DefaultRetention  int    `json:"default_retention,omitempty"`   // keep newest N per feed (0 = keep all)
}

// EnrichConfig controls the metadata enrichment pass (MusicBrainz + Cover Art
// Archive + optional AcoustID). MusicBrainz requires an identifying contact, so
// enrichment is disabled unless Contact (or an explicit UserAgent) is set. The
// base-URL fields default to the public services and exist mainly for tests and
// private mirrors.
type EnrichConfig struct {
	Contact         string `json:"contact,omitempty"`          // MB contact (email/URL); enables enrichment
	UserAgent       string `json:"user_agent,omitempty"`       // overrides the built User-Agent
	AcoustIDKey     string `json:"acoustid_key,omitempty"`     // enables the AcoustID fallback (needs fpcalc)
	CoverArt        *bool  `json:"cover_art,omitempty"`        // fetch covers from the Cover Art Archive, release-group and per-release alike (default on)
	Lyrics          *bool  `json:"lyrics,omitempty"`           // fill lyrics from LRCLIB (default on)
	CommunityGenres *bool  `json:"community_genres,omitempty"` // fetch community genres from ListenBrainz (default on)
	MatchReleases   *bool  `json:"match_releases,omitempty"`   // resolve album.mbid from a barcode/catalog number (default on)
	// RetryMissesAfterDays is how old a no-match marker has to be before the pass asks
	// about that target again, which is what lets a provider that has since gained
	// coverage be reached without a --force run re-asking about everything. Unset is 30
	// days; 0 never retries. A matched marker is durable either way; `enrich
	// --force-phase` re-asks one phase. A failed lookup is not a miss: the next pass asks
	// it again, and that ask settles it.
	RetryMissesAfterDays *int `json:"retry_misses_after_days,omitempty"`
	BlockPrivateIPs      bool `json:"block_private_ips,omitempty"` // SSRF guard for provider requests
	TimeoutSeconds       int  `json:"timeout_seconds,omitempty"`   // per-request timeout (0 = default)
	// Exclude is a rule document (query.MarshalRule) naming items every unscoped pass
	// leaves out, with the entities only they hold, ORed with a rule a run brings. Open
	// refuses one a pass cannot use.
	Exclude json.RawMessage `json:"exclude,omitempty"`

	MusicBrainzBaseURL  string `json:"musicbrainz_base_url,omitempty"`
	CoverArtBaseURL     string `json:"cover_art_base_url,omitempty"`
	AcoustIDBaseURL     string `json:"acoustid_base_url,omitempty"`
	ListenBrainzBaseURL string `json:"listenbrainz_base_url,omitempty"`
	LRCLibBaseURL       string `json:"lrclib_base_url,omitempty"`
}

// Config is the resolved configuration.
type Config struct {
	DBPath   string `json:"db"`
	Roots    []Root `json:"roots"`
	LogLevel string `json:"log_level"` // debug | info | warn | error

	// Profiles defines additional organization profiles and built-in overrides.
	Profiles []ProfileDef `json:"profiles,omitempty"`
	// Inbox folders are staging directories imported into a managed library.
	Inbox []string `json:"inbox,omitempty"`
	// FreeSpaceReserveBytes is the headroom an import or a podcast download keeps free
	// on the volume it writes to. At 0 each still needs room for its own bytes.
	FreeSpaceReserveBytes int64 `json:"free_space_reserve_bytes,omitempty"`

	// WriteReplayGainTags, when true, makes the analyze pass write computed
	// ReplayGain (track + album) back into files on disk after album aggregation. Off
	// by default: the catalog is always authoritative; this only mirrors it to tags
	// for external players. Never writes a locked-format's audio (essence-verified).
	WriteReplayGainTags bool `json:"write_replaygain_tags,omitempty"`
	// WriteEnrichmentTags, when true, makes the enrich pass write what enrichment filled
	// back into files on disk: every filled field with a tag key, and across an album's
	// members its label, barcode, catalog number and country and the album and release-group
	// ids it matched. Off by default, like
	// its ReplayGain sibling. Unlike that one it is not only a mirror: the scanner
	// rebuilds these columns from tags, so a value that never reaches the file is cleared
	// by the next content-changed rescan. An unlimited, unscoped pass writes every value
	// not yet on its file, so the first such pass with this on catches up on earlier
	// passes, and a write that fails is retried by the next one; a scoped or limited pass
	// writes only within what it looked up, and holds an id while a member owed it lies
	// outside that, since an id goes on every member file at once or waits.
	WriteEnrichmentTags bool `json:"write_enrichment_tags,omitempty"`
	// StampItemPID, when true, makes organize's tag write-back also stamp the backing
	// item's stable WaxBin PID into a WAXBIN_ITEM_PID tag on managed-root files, so a
	// rebuild-from-tags can restore item identity. Off by default and managed-only;
	// identity is never derived from the tag (it is essence-first, PID-as-hint).
	StampItemPID bool `json:"stamp_item_pid,omitempty"`

	// Podcasts configures the podcast engine: download directory and network policy.
	Podcasts PodcastConfig `json:"podcasts"`

	// Enrichment configures the metadata enrichment pass (MusicBrainz/CAA/AcoustID).
	Enrichment EnrichConfig `json:"enrichment"`

	// FpcalcPath names the fpcalc binary (Chromaprint) when it is not on PATH; empty looks
	// it up there.
	FpcalcPath string `json:"fpcalc_path,omitempty"`

	// Storage tuning (applied as SQLite pragmas by store/sqlite).
	BusyTimeoutMS int   `json:"busy_timeout_ms"`
	CacheSizeKB   int   `json:"cache_size_kb"` // SQLite cache_size, in KiB
	MmapSizeBytes int64 `json:"mmap_size_bytes"`
	ReadPoolSize  int   `json:"read_pool_size"` // max concurrent read connections
}

// Default returns the baseline configuration before any overlay.
func Default() *Config {
	return &Config{
		LogLevel:      "info",
		BusyTimeoutMS: 10000,
		CacheSizeKB:   16000,     // ~16 MiB page cache
		MmapSizeBytes: 256 << 20, // 256 MiB mmap window (evaluated per the plan)
		ReadPoolSize:  8,
	}
}

// Overrides carries values resolved from the highest-precedence sources (flags,
// then env at the CLI layer). A nil pointer means "not set, defer to lower
// precedence"; a non-nil Roots slice replaces any roots from the json file.
type Overrides struct {
	ConfigPath string // explicit --config / WAXBIN_CONFIG; "" => no json file
	DBPath     *string
	LogLevel   *string
	Roots      []Root
}

// Load resolves configuration applying defaults, then the optional json file,
// then env vars, then the supplied overrides. getenv is injectable for testing.
func Load(ov Overrides, getenv func(string) string) (*Config, error) {
	cfg := Default()

	if ov.ConfigPath != "" {
		if err := mergeJSON(cfg, ov.ConfigPath); err != nil {
			return nil, err
		}
	}

	// env overlay (lower precedence than explicit flag overrides below)
	if v := getenv("WAXBIN_DB"); v != "" {
		cfg.DBPath = v
	}
	if v := getenv("WAXBIN_LOG_LEVEL"); v != "" {
		cfg.LogLevel = v
	}
	if v := getenv("WAXBIN_PODCAST_DIR"); v != "" {
		cfg.Podcasts.Dir = v
	}
	if v := getenv("WAXBIN_ENRICH_CONTACT"); v != "" {
		cfg.Enrichment.Contact = v
	}
	if v := getenv("WAXBIN_ACOUSTID_KEY"); v != "" {
		cfg.Enrichment.AcoustIDKey = v
	}
	if v := getenv("WAXBIN_FPCALC"); v != "" {
		cfg.FpcalcPath = v
	}

	// flag overrides (highest precedence)
	if ov.DBPath != nil {
		cfg.DBPath = *ov.DBPath
	}
	if ov.LogLevel != nil {
		cfg.LogLevel = *ov.LogLevel
	}
	if ov.Roots != nil {
		cfg.Roots = ov.Roots
	}

	return cfg, nil
}

func mergeJSON(cfg *Config, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return waxerr.Wrapf(waxerr.CodeIO, "config.Load", err, "reading %s", path)
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return waxerr.Wrapf(waxerr.CodeInvalid, "config.Load", err, "parsing %s", path)
	}
	return nil
}

// Validate normalizes roots (absolute + cleaned, default mode/profile) and
// rejects an empty DB path or overlapping/nested roots. It mutates the receiver
// in place so callers see normalized paths. A relative root resolves against the
// working directory, and a root need not exist, since a configured root may be a
// volume mounted after the process starts; the runtime AddRoot and `waxbin init` are
// stricter (CheckFolder).
func (c *Config) Validate() error {
	if strings.TrimSpace(c.DBPath) == "" {
		return waxerr.New(waxerr.CodeInvalid, "config.Validate", "db path is required")
	}
	if abs, err := filepath.Abs(c.DBPath); err == nil {
		c.DBPath = abs
	}

	for i := range c.Roots {
		r := &c.Roots[i]
		if strings.TrimSpace(r.Path) == "" {
			return waxerr.New(waxerr.CodeInvalid, "config.Validate", "library root path is empty")
		}
		abs, err := filepath.Abs(r.Path)
		if err != nil {
			return waxerr.Wrapf(waxerr.CodeInvalid, "config.Validate", err, "resolving root %q", r.Path)
		}
		r.Path = filepath.Clean(abs)
		if r.Mode == "" {
			r.Mode = model.ModeInPlace // conservative default: never move files unless asked
		}
		if !r.Mode.Valid() {
			return waxerr.New(waxerr.CodeInvalid, "config.Validate",
				fmt.Sprintf("root %q has invalid mode %q", r.Path, r.Mode))
		}
		if r.Media == "" {
			r.Media = model.MediaMixed // default: one content-classified tree
		}
		if !r.Media.Valid() {
			return waxerr.New(waxerr.CodeInvalid, "config.Validate",
				fmt.Sprintf("root %q has invalid media type %q", r.Path, r.Media))
		}
		if r.Profile == "" {
			r.Profile = "waxbin-native"
		}
	}

	// Normalize inbox staging folders to absolute, cleaned paths. A file belongs to
	// exactly one place, and an inbox under a root would be re-imported on every scan,
	// which the pairs below refuse.
	for i := range c.Inbox {
		if strings.TrimSpace(c.Inbox[i]) == "" {
			return waxerr.New(waxerr.CodeInvalid, "config.Validate", "inbox folder path is empty")
		}
		abs, err := filepath.Abs(c.Inbox[i])
		if err != nil {
			return waxerr.Wrapf(waxerr.CodeInvalid, "config.Validate", err, "resolving inbox %q", c.Inbox[i])
		}
		c.Inbox[i] = filepath.Clean(abs)
	}

	// Keep podcast downloads outside user roots and inboxes. Scan should never see
	// the podcast cache as ordinary music. A blank dir is none.
	if strings.TrimSpace(c.Podcasts.Dir) == "" {
		c.Podcasts.Dir = ""
	} else {
		abs, err := filepath.Abs(c.Podcasts.Dir)
		if err != nil {
			return waxerr.Wrapf(waxerr.CodeInvalid, "config.Validate", err, "resolving podcast dir %q", c.Podcasts.Dir)
		}
		c.Podcasts.Dir = filepath.Clean(abs)
	}
	for pair := range c.pairs {
		if pathx.Overlap(pair.a, pair.b) {
			return waxerr.New(waxerr.CodeInvalid, "config.Validate", fmt.Sprintf(pair.format, pair.a, pair.b))
		}
	}
	return nil
}

// pathPair is two paths Validate keeps apart, with the message for when they overlap.
type pathPair struct{ format, a, b string }

// pairs yields the pairs Validate keeps apart: each two roots, each inbox and root, the
// podcast dir and each root, and the podcast dir and each inbox.
func (c *Config) pairs(yield func(pathPair) bool) {
	for i := 0; i < len(c.Roots); i++ {
		for j := i + 1; j < len(c.Roots); j++ {
			if !yield(pathPair{"library roots overlap: %q and %q", c.Roots[i].Path, c.Roots[j].Path}) {
				return
			}
		}
	}
	for _, in := range c.Inbox {
		for _, r := range c.Roots {
			if !yield(pathPair{"inbox %q overlaps library root %q", in, r.Path}) {
				return
			}
		}
	}
	if c.Podcasts.Dir == "" {
		return
	}
	for _, r := range c.Roots {
		if !yield(pathPair{"podcast dir %q overlaps library root %q", c.Podcasts.Dir, r.Path}) {
			return
		}
	}
	for _, in := range c.Inbox {
		if !yield(pathPair{"podcast dir %q overlaps inbox %q", c.Podcasts.Dir, in}) {
			return
		}
	}
}

// Paths lists the roots, inbox folders and podcast dir, the paths OverlapThroughLinks
// compares, for a resolution of them (fsx.RootChecker.ResolveAll).
func (c *Config) Paths() []string {
	var out []string
	for _, r := range c.Roots {
		out = append(out, r.Path)
	}
	out = append(out, c.Inbox...)
	if c.Podcasts.Dir != "" {
		out = append(out, c.Podcasts.Dir)
	}
	return out
}

// OverlapThroughLinks applies Validate's overlap rules to the roots, inbox folders and
// podcast dir as the disk resolves them, so a link registered beside the folder it
// reaches is refused as the folder itself would be. resolved maps a path to the folder it
// reaches (fsx.ResolveLinks); a path it lacks is compared as spelled. With candidate set,
// only the pairs that include it are judged, so roots that already overlap through a link
// do not refuse an unrelated one.
func (c *Config) OverlapThroughLinks(resolved map[string]string, candidate string) error {
	for pair := range c.pairs {
		if candidate != "" && !pathx.SamePath(pair.a, candidate) && !pathx.SamePath(pair.b, candidate) {
			continue
		}
		if err := LinkedOverlap(resolved, pair.format, pair.a, pair.b); err != nil {
			return err
		}
	}
	return nil
}

// LinkedOverlap refuses two paths that do not overlap as spelled (Validate's finding)
// but reach overlapping folders on disk, through a link or, on Windows, another spelling
// of a name, with format, Validate's message for the pair, extended by what they reach.
// resolved maps a path to the folder it reaches; a path it lacks is compared as spelled.
func LinkedOverlap(resolved map[string]string, format, a, b string) error {
	reach := func(p string) string {
		if r, ok := resolved[p]; ok {
			return filepath.Clean(r)
		}
		return p
	}
	if pathx.Overlap(a, b) || !pathx.Overlap(reach(a), reach(b)) {
		return nil
	}
	return waxerr.New(waxerr.CodeInvalid, "config.OverlapThroughLinks",
		fmt.Sprintf(format+": on disk they reach %q and %q", a, b, reach(a), reach(b)))
}

// CheckFolder refuses a root a scan could never walk: a path that is not a folder (a link
// to one passes, and a scan walks the folder it reaches), or one that cannot be reached
// unless absent is allowed (a drive or volume mounted later, which may answer a stat with
// an error of its own until it is). The stat is bounded by ctx and fsx.RootCheckTimeout,
// and one that does not answer in time passes only as an absent root.
func CheckFolder(ctx context.Context, path string, absent bool) error {
	return FolderVerdict(path, absent, fsx.RootUnreachableCtx(ctx, path, fsx.RootCheckTimeout))
}

// FolderVerdict is CheckFolder's ruling on what a root check of path answered (reach), for
// a caller that ran the check itself.
func FolderVerdict(path string, absent bool, reach error) error {
	const op = "config.CheckFolder"
	switch {
	case errors.Is(reach, fsx.ErrNotDir):
		return waxerr.New(waxerr.CodeInvalid, op, "library root is not a directory: "+path)
	case reach == nil:
		return nil
	case errors.Is(reach, context.Canceled) || errors.Is(reach, context.DeadlineExceeded):
		return waxerr.FromContext(op, reach, waxerr.CodeIO)
	case absent:
		return nil
	case errors.Is(reach, fs.ErrNotExist) || errors.Is(reach, syscall.ENOTDIR):
		return waxerr.New(waxerr.CodeInvalid, op, "library root does not exist: "+path+" (allow an absent root to register one mounted later)")
	case errors.Is(reach, fsx.ErrUnverified):
		return waxerr.New(waxerr.CodeIO, op, "library root check timed out: "+path+
			" did not answer (allow an absent root to register one that is not mounted now)")
	}
	return waxerr.Wrap(waxerr.CodeIO, op, reach)
}

// ParseRootSpec parses a CLI root spec "path[:mode[:media[:profile]]]" into a Root.
// The suffix is recognized only when a colon-delimited field exactly matches a known
// mode keyword (managed|in-place). If the following slot is a known media keyword
// (music|audiobook|mixed), it is parsed as media; otherwise the whole spec is treated
// as the path. This handles Windows drive letters ("C:\Music") and Unix paths that
// legitimately contain a colon ("/data/My:Music") without a special case.
// A profile literally named after a media keyword must be written with an explicit
// media slot ("path:managed:mixed:mixed").
func ParseRootSpec(spec string) (Root, error) {
	if strings.TrimSpace(spec) == "" {
		return Root{}, waxerr.New(waxerr.CodeInvalid, "config.ParseRootSpec", "empty root spec")
	}

	parts := strings.Split(spec, ":")
	n := len(parts)
	isMode := func(i int) bool { return model.Mode(parts[i]).Valid() }
	isMedia := func(i int) bool { return model.MediaType(parts[i]).Valid() }
	r := Root{Path: spec}
	switch {
	case n >= 4 && isMode(n-3) && isMedia(n-2): // path:mode:media:profile
		r.Mode = model.Mode(parts[n-3])
		r.Media = model.MediaType(parts[n-2])
		r.Profile = parts[n-1]
		r.Path = strings.Join(parts[:n-3], ":")
	case n >= 3 && isMode(n-2) && isMedia(n-1): // path:mode:media
		r.Mode = model.Mode(parts[n-2])
		r.Media = model.MediaType(parts[n-1])
		r.Path = strings.Join(parts[:n-2], ":")
	case n >= 3 && isMode(n-2): // path:mode:profile
		r.Mode = model.Mode(parts[n-2])
		r.Profile = parts[n-1]
		r.Path = strings.Join(parts[:n-2], ":")
	case n >= 2 && isMode(n-1): // path:mode
		r.Mode = model.Mode(parts[n-1])
		r.Path = strings.Join(parts[:n-1], ":")
	}
	return r, nil
}
