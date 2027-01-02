// Package audit inspects a catalog for quality and integrity problems and reports
// severity-ranked findings: duplicate/split entities, inconsistent metadata,
// missing art/ReplayGain, bad filenames, orphaned sidecars, path conflicts,
// invalid feeds, derived-data drift, and (opt-in) on-disk integrity/corruption.
//
// It reads through its own Store port (implemented by store/sqlite) plus two
// injected filesystem helpers, so it depends only on model and never on SQLite.
// Findings are advisory; the repairs live elsewhere (the merge primitive, db
// verify --fix, re-scan/analyze).
package audit

import (
	"context"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/colespringer/waxbin/model"
)

// Store is the read-only persistence port the auditor queries.
type Store interface {
	DuplicateArtists(ctx context.Context) ([]model.DuplicateSet, error)
	DuplicateGenres(ctx context.Context) ([]model.DuplicateSet, error)
	DuplicateAlbums(ctx context.Context) ([]model.DuplicateSet, error)
	DuplicateReleaseGroups(ctx context.Context) ([]model.DuplicateSet, error)
	SplitAlbums(ctx context.Context) ([]model.SplitAlbum, error)
	InconsistentAlbums(ctx context.Context) ([]model.AlbumIssue, error)
	ItemsMissingArt(ctx context.Context, limit int) ([]model.ItemRef, int, error)
	ItemsMissingMBID(ctx context.Context, limit int) ([]model.ItemRef, int, error)
	CountItemsMissingReplayGain(ctx context.Context) (int, error)
	AuditFiles(ctx context.Context) ([]model.AuditFileInfo, error)
	Podcasts(ctx context.Context) ([]*model.Podcast, error)
	Libraries(ctx context.Context) ([]*model.Library, error)
	DerivedDrift(ctx context.Context) (model.DerivedDrift, error)
	// FileDiagnostics returns the diagnostics the scan, the analyze pass's decode, and
	// the tag writers persisted.
	// It is on the port (rather than audit reaching for waxlabel itself) for the same
	// reason AudioProbe is: the audit stays free of the tag library. The audit always
	// passes the zero filter (the full dump); the filter exists for the query surface
	// the store shares with the facade.
	FileDiagnostics(ctx context.Context, filter model.DiagnosticFilter) ([]model.FileDiagnostic, error)
	// DiagnosticCoverage reports how many audio files have not had diagnostics
	// derived under the current rule set, and the total.
	DiagnosticCoverage(ctx context.Context) (stale, total int, err error)
	// FilesDurationMismatch returns a sample (up to limit) of files whose header
	// duration disagrees with their decoded length, plus the total count.
	FilesDurationMismatch(ctx context.Context, limit, offset int) ([]model.FileDurationMismatch, int, error)
	// ItemsWithCopies returns every item holding an alternate file, with all its files.
	ItemsWithCopies(ctx context.Context) ([]model.ItemCopies, error)
}

// Hasher recomputes a file's content hash for the integrity (bitrot) check.
type Hasher func(path string) (string, error)

// AudioProbe reads a file's audio essence. A non-nil error means the file is
// unreadable or corrupt; damage says what the decoder tolerated on its way to the
// end, "" for a clean read, which is a warning rather than a failure.
type AudioProbe func(ctx context.Context, path string) (damage string, err error)

// Config selects which checks run and tunes sampling.
type Config struct {
	// Only, when non-empty, restricts the run to these checks.
	Only []model.AuditCheck
	// Integrity re-reads every audio file to detect bitrot (content-hash mismatch),
	// files missing on disk, and unreadable/corrupt audio. Off by default (I/O heavy)
	// and only runs when a Hasher/AudioProbe was wired in.
	Integrity bool
	// Sample caps the per-check sample size for list-style findings; 0 uses a default.
	Sample int
}

const defaultSample = 50

// Auditor runs quality checks over a catalog.
type Auditor struct {
	store Store
	hash  Hasher
	probe AudioProbe
	log   *slog.Logger
}

// New builds an Auditor. hash/probe may be nil, disabling the integrity and
// corrupt-audio checks respectively.
func New(store Store, hash Hasher, probe AudioProbe, log *slog.Logger) *Auditor {
	if log == nil {
		log = slog.Default()
	}
	return &Auditor{store: store, hash: hash, probe: probe, log: log}
}

// Report is the audit result: findings ordered most-severe first.
type Report struct {
	Findings []model.AuditFinding
	// FilesChecked is how many files the integrity pass read (0 when it did not run).
	FilesChecked int
}

// Errors returns the number of error-severity findings. A non-zero count fails
// the audit (the CLI exits non-zero).
func (r *Report) Errors() int { return r.countSeverity(model.SeverityError) }

// Warnings returns the number of warn-severity findings.
func (r *Report) Warnings() int { return r.countSeverity(model.SeverityWarn) }

func (r *Report) countSeverity(s model.AuditSeverity) int {
	n := 0
	for _, f := range r.Findings {
		if f.Severity == s {
			n++
		}
	}
	return n
}

// Clean reports whether no error- or warn-severity findings were reported.
func (r *Report) Clean() bool { return r.Errors() == 0 && r.Warnings() == 0 }

// Run executes the selected checks and returns their findings, ordered
// most-severe first.
func (a *Auditor) Run(ctx context.Context, cfg Config) (*Report, error) {
	sample := cfg.Sample
	if sample <= 0 {
		sample = defaultSample
	}
	rep := &Report{}
	add := func(f model.AuditFinding) { rep.Findings = append(rep.Findings, f) }

	if a.runs(cfg, model.CheckDuplicateArtist) {
		if err := a.checkDuplicates(ctx, a.store.DuplicateArtists, model.CheckDuplicateArtist, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckDuplicateGenre) {
		if err := a.checkDuplicates(ctx, a.store.DuplicateGenres, model.CheckDuplicateGenre, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckDuplicateAlbum) {
		if err := a.checkDuplicates(ctx, a.store.DuplicateAlbums, model.CheckDuplicateAlbum, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckDuplicateReleaseGroup) {
		if err := a.checkDuplicates(ctx, a.store.DuplicateReleaseGroups, model.CheckDuplicateReleaseGroup, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckSplitAlbum) {
		if err := a.checkSplitAlbums(ctx, albumsOffered(rep.Findings), add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckInconsistentMeta) {
		if err := a.checkInconsistentAlbums(ctx, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckMissingArt) {
		if err := a.checkMissingArt(ctx, sample, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckMissingMBID) {
		if err := a.checkMissingMBID(ctx, sample, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckMissingReplayGain) {
		if err := a.checkMissingReplayGain(ctx, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckInvalidFeed) {
		if err := a.checkInvalidFeeds(ctx, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckDerivedData) {
		if err := a.checkDerived(ctx, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckLibraryConflict) {
		if err := a.checkLibraryConflicts(ctx, sample, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckDurationMismatch) {
		if err := a.checkDurationMismatch(ctx, sample, add); err != nil {
			return nil, err
		}
	}
	if a.runs(cfg, model.CheckDuplicateCopy) {
		if err := a.checkDuplicateCopies(ctx, sample, add); err != nil {
			return nil, err
		}
	}

	// Both diagnostic-backed checks read the same persisted set, so fetch it once.
	// corruptSeen carries corrupt_audio's cheap half into its probe half, so a file
	// both halves flag reports once rather than twice.
	var corruptSeen map[string]bool
	runDiag, runCorrupt := a.runs(cfg, model.CheckFileDiagnostic), a.runs(cfg, model.CheckCorruptAudio)
	if runDiag || runCorrupt {
		ds, err := a.store.FileDiagnostics(ctx, model.DiagnosticFilter{OmitItemPID: true})
		if err != nil {
			return nil, err
		}
		if runDiag {
			a.reportFileDiagnostics(ds, sample, add)
			if err := a.reportDiagnosticCoverage(ctx, add); err != nil {
				return nil, err
			}
		}
		if runCorrupt {
			corruptSeen = a.reportCorruptDiagnostics(ds, sample, add)
		}
	}

	if a.runs(cfg, model.CheckOrphanSidecar) {
		if err := a.checkOrphanFolders(ctx, sample, add); err != nil {
			return nil, err
		}
	}

	// The filesystem-facing checks all iterate the file list, so fetch it once.
	if a.needsFiles(cfg) {
		if err := a.checkFiles(ctx, cfg, sample, rep, add, corruptSeen); err != nil {
			return nil, err
		}
	}

	sortFindings(rep.Findings)
	return rep, nil
}

// runs reports whether check c should run under cfg.
func (a *Auditor) runs(cfg Config, c model.AuditCheck) bool {
	if len(cfg.Only) > 0 {
		return slices.Contains(cfg.Only, c)
	}
	// With no explicit selection, run everything except the heavy file-read checks,
	// which only run when Integrity is requested.
	//
	// CheckCorruptAudio is not gated here, unlike CheckIntegrity, because it has two
	// halves. The cheap half reads the corrupt-audio diagnostics the scan and the
	// analyze pass already recorded, which is one indexed query, so it defaults on and
	// that free visibility is the point. The heavy decode-probe half is gated on
	// cfg.Integrity inside the check.
	if c == model.CheckIntegrity || c == model.CheckOrphanSidecar {
		return cfg.Integrity
	}
	return true
}

// needsFiles reports whether any enabled check reads the file list.
func (a *Auditor) needsFiles(cfg Config) bool {
	return a.runs(cfg, model.CheckBadFilename) ||
		a.runs(cfg, model.CheckPathConflict) ||
		(a.runs(cfg, model.CheckIntegrity) && a.hash != nil) ||
		// The corrupt-audio probe keys off cfg.Integrity directly rather than runs(),
		// which is now unconditionally true for this check: only the probe half reads
		// files, and the diagnostic half is a single indexed query.
		(a.runs(cfg, model.CheckCorruptAudio) && cfg.Integrity && a.probe != nil)
}

// checkDuplicates turns duplicate sets into merge-candidate findings, deduping sets that
// name the same members: the first set wins, and the store lists a type's shared-MBID sets
// first, so a pair found by its id and by its collation key is the id's finding.
func (a *Auditor) checkDuplicates(ctx context.Context, fetch func(context.Context) ([]model.DuplicateSet, error), check model.AuditCheck, add func(model.AuditFinding)) error {
	sets, err := fetch(ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, set := range sets {
		if len(set.Members) < 2 {
			continue
		}
		pids := make([]model.PID, 0, len(set.Members))
		for _, m := range set.Members {
			pids = append(pids, m.PID)
		}
		key := memberKey(pids)
		if seen[key] {
			continue
		}
		seen[key] = true

		names := make([]string, 0, len(set.Members))
		for _, m := range set.Members {
			names = append(names, m.Name)
		}
		advice := ""
		if set.Reason == model.ReasonSameAlbumName {
			advice = oneRelease
		}
		why := string(set.Reason)
		if set.MBID != "" {
			why += " " + set.MBID
		}
		add(model.AuditFinding{
			Check:     check,
			Severity:  model.SeverityWarn,
			Message:   "duplicate " + string(set.EntityType) + " (" + why + "): " + strings.Join(names, " / ") + advice,
			Entities:  pids, // survivor first (store orders by track count)
			MergeType: set.EntityType,
			Reason:    string(set.Reason),
			Members:   set.Members,
		})
	}
	return nil
}

// oneRelease is the advice for albums paired by name, by a duplicate or a split finding.
// One name can be two releases, and what keeps one release's albums apart is its files, a
// folder or tags such as a MusicBrainz id, so a merge lasts only until a scan or an edit
// re-resolves the members from them.
const oneRelease = "; if they are one release, tag their files alike (album, album artist, any MusicBrainz ids) " +
	"and keep them in one folder, which a scan then reads as one album; a merge alone joins them only until a scan or edit re-resolves them"

// albumsOffered names the albums a duplicate_album finding already offers to merge.
func albumsOffered(fs []model.AuditFinding) map[model.PID]bool {
	out := map[model.PID]bool{}
	for _, f := range fs {
		if f.Check == model.CheckDuplicateAlbum {
			for _, pid := range f.Entities {
				out[pid] = true
			}
		}
	}
	return out
}

// checkSplitAlbums reports albums one title by one artist is split across. A split
// naming an album a duplicate_album finding already offers is left to that finding: the
// two would offer one merge twice, and acting on either would leave the other naming an
// album that is gone.
func (a *Auditor) checkSplitAlbums(ctx context.Context, offered map[model.PID]bool, add func(model.AuditFinding)) error {
	splits, err := a.store.SplitAlbums(ctx)
	if err != nil {
		return err
	}
	for _, s := range splits {
		if slices.ContainsFunc(s.Albums, func(al model.DuplicateMember) bool { return offered[al.PID] }) {
			continue
		}
		pids := make([]model.PID, 0, len(s.Albums))
		for _, al := range s.Albums {
			pids = append(pids, al.PID)
		}
		add(model.AuditFinding{
			Check:    model.CheckSplitAlbum,
			Severity: model.SeverityWarn,
			Message: "album \"" + s.Title + "\" by " + s.Artist + " is split across " + strconv.Itoa(len(s.Albums)) +
				" album entities" + oneRelease,
			Entities:  pids,
			MergeType: model.MergeAlbum,
		})
	}
	return nil
}

func (a *Auditor) checkInconsistentAlbums(ctx context.Context, add func(model.AuditFinding)) error {
	issues, err := a.store.InconsistentAlbums(ctx)
	if err != nil {
		return err
	}
	for _, is := range issues {
		msg := "album \"" + is.Title + "\": " + is.Problem
		if is.RepeatedPositions > 0 {
			// Two releases are told apart by their tags, not a folder, since organize
			// files an album's members into one.
			msg += "; repeated track numbers mean two releases share the album (give them distinct album titles or " +
				"MusicBrainz release ids), one release is here twice (keep one copy), or its discs carry no disc numbers (tag them)"
		}
		add(model.AuditFinding{
			Check:    model.CheckInconsistentMeta,
			Severity: model.SeverityInfo,
			Message:  msg,
			Entities: []model.PID{is.AlbumPID},
		})
	}
	return nil
}

// itemLister is a Store method that returns a sample of items plus the full count.
type itemLister func(ctx context.Context, limit int) ([]model.ItemRef, int, error)

// reportSampledItems is the shape the list-style checks share: one info finding per
// sampled item carrying its pid, then a roll-up naming the total when the sample was
// capped. Nothing is reported when the count is zero.
func reportSampledItems(ctx context.Context, list itemLister, check model.AuditCheck,
	sample int, itemMsg func(model.ItemRef) string, rollup func(total, shown int) string,
	add func(model.AuditFinding)) error {
	items, total, err := list(ctx, sample)
	if err != nil || total == 0 {
		return err
	}
	for _, it := range items {
		add(model.AuditFinding{
			Check: check, Severity: model.SeverityInfo,
			Message: itemMsg(it), Entities: []model.PID{it.PID},
		})
	}
	if total > len(items) {
		add(model.AuditFinding{
			Check: check, Severity: model.SeverityInfo,
			Message: rollup(total, len(items)), More: total - len(items),
		})
	}
	return nil
}

func (a *Auditor) checkMissingArt(ctx context.Context, sample int, add func(model.AuditFinding)) error {
	return reportSampledItems(ctx, a.store.ItemsMissingArt, model.CheckMissingArt, sample,
		func(it model.ItemRef) string { return "no cover art: " + it.Title },
		func(total, shown int) string {
			return strconv.Itoa(total) + " items lack cover art (" + strconv.Itoa(shown) + " shown)"
		}, add)
}

// checkMissingMBID reports items nothing can resolve to a MusicBrainz recording,
// release, or release group. Expect it to be the loudest check in a default run. It
// follows missing_art's per-item shape rather than missing_replaygain's bare count
// because the pid is what a caller acts on. Info severity keeps it out of the CLI's
// error exit.
func (a *Auditor) checkMissingMBID(ctx context.Context, sample int, add func(model.AuditFinding)) error {
	return reportSampledItems(ctx, a.store.ItemsMissingMBID, model.CheckMissingMBID, sample,
		func(it model.ItemRef) string { return "no MusicBrainz identity: " + it.Title },
		func(total, shown int) string {
			return strconv.Itoa(total) + " items have no MusicBrainz identity (" + strconv.Itoa(shown) + " shown)"
		}, add)
}

// checkDurationMismatch reports files whose header states a length the decoded audio
// does not have: a finding per sampled file naming both lengths, then a roll-up of the
// total when the sample was capped. The header value is what the catalog shows as the
// track's duration, so a lying header misplaces seeks and scrubbers until a retag or a
// re-mux fixes it and a rescan reads it again.
func (a *Auditor) checkDurationMismatch(ctx context.Context, sample int, add func(model.AuditFinding)) error {
	ms, total, err := a.store.FilesDurationMismatch(ctx, sample, 0)
	if err != nil || total == 0 {
		return err
	}
	for _, m := range ms {
		add(model.AuditFinding{
			Check:    model.CheckDurationMismatch,
			Severity: model.SeverityWarn,
			Message: "header says " + clockMS(m.HeaderMS) + " but the audio decodes to " +
				clockMS(m.DecodedMS) + ": " + m.DisplayPath,
			Path:      m.DisplayPath,
			FilePID:   m.FilePID,
			HeaderMS:  m.HeaderMS,
			DecodedMS: m.DecodedMS,
		})
	}
	if total > len(ms) {
		add(model.AuditFinding{
			Check:    model.CheckDurationMismatch,
			Severity: model.SeverityWarn,
			Message: strconv.Itoa(total) + " files whose header duration disagrees with the decoded audio (" +
				strconv.Itoa(len(ms)) + " shown)",
			More: total - len(ms),
		})
	}
	return nil
}

// checkDuplicateCopies lists the alternate files items hold, at info: one finding per
// alternate up to the sample, naming its path, size and reason and the item's primary,
// then a roll-up of the rest. A copy of a rip backs every one of its tracks and is
// listed once, under the first.
func (a *Auditor) checkDuplicateCopies(ctx context.Context, sample int, add func(model.AuditFinding)) error {
	items, err := a.store.ItemsWithCopies(ctx)
	if err != nil {
		return err
	}
	c := &capped{limit: sample, check: model.CheckDuplicateCopy, sev: model.SeverityInfo, add: add}
	seen := map[model.PID]bool{}
	holders := 0
	for _, it := range items {
		primary := ""
		for _, f := range it.Files {
			if f.Role == "primary" {
				primary = f.DisplayPath
			}
		}
		held := false
		for _, f := range it.Files {
			if f.Reason == "" || seen[f.FilePID] {
				continue
			}
			seen[f.FilePID], held = true, true
			c.emit(model.AuditFinding{
				Check:    model.CheckDuplicateCopy,
				Severity: model.SeverityInfo,
				Message: string(f.Reason) + " of " + it.Title + ": " + f.DisplayPath + " (" + sizeText(f.Size) +
					"), beside the primary " + primary,
				Entities: []model.PID{it.ItemPID},
				Path:     f.DisplayPath,
				FilePID:  f.FilePID,
				Reason:   string(f.Reason),
			})
		}
		if held {
			holders++
		}
	}
	c.summary("copies on " + strconv.Itoa(holders) + " items")
	return nil
}

// sizeText renders a byte count in the largest unit that keeps it at least 1, to one
// decimal place.
func sizeText(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v, u := float64(n), 0
	for v >= 1000 && u < len(units)-1 {
		v, u = v/1000, u+1
	}
	if u == 0 {
		return strconv.FormatInt(n, 10) + " B"
	}
	return strconv.FormatFloat(v, 'f', 1, 64) + " " + units[u]
}

// clockMS renders a length as m:ss, or h:mm:ss from an hour up.
func clockMS(ms int64) string {
	sec := ms / 1000
	h, m, s := sec/3600, sec/60%60, sec%60
	two := func(n int64) string {
		if n < 10 {
			return "0" + strconv.FormatInt(n, 10)
		}
		return strconv.FormatInt(n, 10)
	}
	if h > 0 {
		return strconv.FormatInt(h, 10) + ":" + two(m) + ":" + two(s)
	}
	return strconv.FormatInt(m, 10) + ":" + two(s)
}

func (a *Auditor) checkMissingReplayGain(ctx context.Context, add func(model.AuditFinding)) error {
	n, err := a.store.CountItemsMissingReplayGain(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		add(model.AuditFinding{
			Check:    model.CheckMissingReplayGain,
			Severity: model.SeverityInfo,
			Message:  strconv.Itoa(n) + " audio files have no ReplayGain",
		})
	}
	return nil
}

func (a *Auditor) checkDerived(ctx context.Context, add func(model.AuditFinding)) error {
	d, err := a.store.DerivedDrift(ctx)
	if err != nil {
		return err
	}
	if d.Consistent() {
		return nil
	}
	parts := driftParts(d)
	add(model.AuditFinding{
		Check:    model.CheckDerivedData,
		Severity: model.SeverityError,
		Message:  "derived data is inconsistent (" + strings.Join(parts, ", ") + ")",
	})
	return nil
}

func driftParts(d model.DerivedDrift) []string {
	var p []string
	addPart := func(n int, label string) {
		if n > 0 {
			p = append(p, strconv.Itoa(n)+" "+label)
		}
	}
	addPart(d.ItemsMissingFTS, "items missing FTS")
	addPart(d.OrphanFTSRows, "orphan FTS rows")
	addPart(d.ArtistRollupDrift, "artist rollup")
	addPart(d.GenreRollupDrift, "genre rollup")
	addPart(d.ReleaseGroupRollupDrift, "release-group rollup")
	addPart(d.SortKeyDrift, "sort-key")
	addPart(d.BookDurationDrift, "book-duration")
	addPart(d.BookISBNKeyDrift, "book-isbn-key")
	addPart(d.AlbumYearDrift, "album-year")
	addPart(d.AlbumCreditDrift, "album-credit")
	addPart(d.CompilationDrift, "compilation")
	addPart(d.AlbumValueDrift, "album-value")
	addPart(d.OriginalDateDrift, "original-date")
	addPart(d.ComposerDrift, "composer")
	addPart(d.ReleaseYearDrift, "release-year")
	addPart(d.CoverDrift, "cover")
	return p
}

// memberKey is a stable key over a set of PIDs, for deduping duplicate findings.
func memberKey(pids []model.PID) string {
	s := make([]string, len(pids))
	for i, p := range pids {
		s[i] = string(p)
	}
	sort.Strings(s)
	return strings.Join(s, "\x1f")
}

// severityRank orders findings error > warn > info.
func severityRank(s model.AuditSeverity) int {
	switch s {
	case model.SeverityError:
		return 0
	case model.SeverityWarn:
		return 1
	default:
		return 2
	}
}

func sortFindings(fs []model.AuditFinding) {
	sort.SliceStable(fs, func(i, j int) bool {
		if severityRank(fs[i].Severity) != severityRank(fs[j].Severity) {
			return severityRank(fs[i].Severity) < severityRank(fs[j].Severity)
		}
		return fs[i].Check < fs[j].Check
	})
}
