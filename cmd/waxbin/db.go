package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/port"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newDBCmd(g *globals) *cobra.Command {
	db := &cobra.Command{
		Use:   "db",
		Short: "Database maintenance",
	}
	db.AddCommand(newDBVerifyCmd(g), newDBVacuumCmd(g), newDBThumbsCmd(g), newDBEnrichCacheCmd(g),
		newDBMigrateCmd(g), newDBResetCmd(g), newDBReSealSecretsCmd(g))
	return db
}

// newDBResetCmd is the recovery a stale-baseline refusal names. It works at the
// file level first because the catalog it resets is the one that will not open.
func newDBResetCmd(g *globals) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Move the catalog aside and create an empty one",
		Long: "Renames the catalog (and its WAL/shm sidecars) to a .stale-<ts>.bak copy " +
			"and creates a fresh one in its place. This is the recovery for a catalog built " +
			"from an older schema baseline, which pre-1.0 is edited in place rather than " +
			"migrated. It discards every play position, rating, star, playlist, curation " +
			"edit, podcast subscription and trash entry; only what is on disk comes back, " +
			"and only through `waxbin rebuild`. The previous catalog is renamed rather than " +
			"deleted, so a mis-fire is recoverable. The thumbnail file beside the catalog " +
			"stays where it is: its thumbnails serve the rebuilt catalog's covers.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if g.readOnly {
				return waxerr.New(waxerr.CodeInvalid, "db reset", "cannot reset in --read-only mode")
			}
			cfg, err := g.loadConfig(cmd)
			if err != nil {
				return err
			}
			if !yes {
				return waxerr.New(waxerr.CodeInvalid, "db reset",
					"this discards all catalog state that is not on disk; pass --yes to confirm")
			}

			if err := ensureNoCatalogOwner(cfg.DBPath); err != nil {
				return err
			}

			// Best-effort: a file too broken to census still resets, it just reports less.
			census, _ := port.ReadCensus(ctx(cmd), cfg.DBPath)

			moved, err := moveCatalogAside(cfg.DBPath)
			if err != nil {
				return err
			}

			lib, _, err := g.open(cmd)
			if err != nil {
				// The catalog is already aside, so the failure has to name where it went.
				// Every later command would otherwise just report an uninitialized
				// catalog.
				if moved != "" {
					return waxerr.Wrapf(waxerr.CodeIO, "db reset", err,
						"the previous catalog was saved to %s but the replacement could not be created; "+
							"fix the cause and rename it back", moved)
				}
				return err
			}
			defer lib.Close()

			// The open above re-registers the configured roots; anything else has to be
			// re-added by hand.
			var extraRoots []string
			if census != nil {
				extraRoots = rootsNotConfigured(census.Roots, cfg)
			}

			if g.jsonOut {
				data := map[string]any{"dbPath": cfg.DBPath, "savedTo": moved, "next": "waxbin rebuild"}
				if census != nil {
					data["discardedUnknown"] = census.Partial
					if !census.Partial {
						data["discarded"] = map[string]int{
							"items": census.Items, "playStates": census.PlayStates, "playSessions": census.PlaySessions,
							"playlists": census.Playlists, "podcasts": census.Podcasts, "trashEntries": census.TrashEntries,
						}
					}
					data["rootsNotInConfig"] = extraRoots
					data["kept"] = map[string]int64{"thumbnailBytes": census.ThumbBytes}
				}
				return printJSON(cmd, data)
			}

			w := out(cmd)
			if moved == "" {
				fmt.Fprintf(w, "Catalog created at %s (nothing to move aside)\n", cfg.DBPath)
			} else {
				fmt.Fprintf(w, "Catalog reset. Previous catalog saved to %s\n", moved)
			}
			switch {
			case census == nil:
			case census.Partial:
				// Zeros here would read as "the catalog was empty", which is the one thing
				// they do not mean.
				fmt.Fprintln(w, "Discarded: contents unknown (the previous catalog could not be read)")
			default:
				fmt.Fprintf(w, "Discarded: %d items, %d play states, %d play sessions, %d playlists, %d podcasts, %d trash entries\n",
					census.Items, census.PlayStates, census.PlaySessions, census.Playlists, census.Podcasts, census.TrashEntries)
			}
			if census != nil && census.ThumbBytes > 0 {
				fmt.Fprintf(w, "Kept: the thumbnail file (%s), whose thumbnails serve the rebuilt catalog\n",
					byteLabel(census.ThumbBytes))
			}
			if len(extraRoots) > 0 {
				fmt.Fprintf(w, "Roots not in config (re-add with `waxbin library add`): %s\n",
					strings.Join(extraRoots, ", "))
			}
			// rebuild, not scan: it adopts WAXBIN_ITEM_PID tags, so stamped items keep
			// their original pid instead of minting a fresh one.
			fmt.Fprintln(w, "Run: waxbin rebuild")
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm discarding the catalog")
	return cmd
}

// moveCatalogAside renames the catalog and its sidecars to a timestamped .bak set,
// keeping the -wal/-shm suffixes so the saved files stay a readable trio. Returns
// the new main-file path, or "" when there was no catalog to move. The set moves
// together or not at all, rolling back what it already renamed, because the -wal
// can hold commits the main file lacks.
func moveCatalogAside(dbPath string) (string, error) {
	// The stamp is second-granular and os.Rename overwrites silently, so a retry
	// within the same second would overwrite the backup it just made. Take the first
	// free name instead.
	base := fmt.Sprintf("%s.stale-%s", dbPath, time.Now().UTC().Format("20060102T150405Z"))
	dest := base + ".bak"
	for n := 2; ; n++ {
		if _, err := os.Stat(dest); os.IsNotExist(err) {
			break
		}
		dest = fmt.Sprintf("%s-%d.bak", base, n)
	}
	return moveCatalogTo(dbPath, dest)
}

// moveCatalogTo is moveCatalogAside with the destination supplied, so a test can
// arrange a failure partway through the set.
func moveCatalogTo(dbPath, dest string) (string, error) {
	const op = "db reset"
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	var done [][2]string
	for _, suffix := range []string{"", "-wal", "-shm"} {
		src, dst := dbPath+suffix, dest+suffix
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := os.Rename(src, dst); err != nil {
			for _, d := range done {
				_ = os.Rename(d[1], d[0])
			}
			return "", waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		done = append(done, [2]string{src, dst})
	}
	return dest, nil
}

// ensureNoCatalogOwner refuses the reset while another process owns the catalog:
// renaming a live owner's file leaves it writing to a path nothing points at. It
// probes the flock rather than opening, because an open would migrate and
// checkpoint the file this command is about to preserve, and only the flock tells
// a live owner from a lockfile a crash left behind.
func ensureNoCatalogOwner(dbPath string) error {
	if _, err := os.Stat(dbPath); err != nil {
		return nil
	}
	return sqlite.ProbeWriteLock(dbPath)
}

// rootsNotConfigured returns the catalog's roots that configuration does not name,
// the ones a reset really loses.
func rootsNotConfigured(catalogRoots []string, cfg *config.Config) []string {
	// Matched with pathx.SamePath, not by bytes: the store matches a root by case fold
	// where the platform does and keeps the first-registered spelling, so a catalog root
	// and the configured root naming it can differ in case. A byte compare would warn
	// that a configured root is about to be lost.
	var out []string
	for _, r := range catalogRoots {
		configured := false
		for _, c := range cfg.Roots {
			if pathx.SamePath(c.Path, r) {
				configured = true
				break
			}
		}
		if !configured {
			out = append(out, r)
		}
	}
	return out
}

func newDBReSealSecretsCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reseal-secrets",
		Short: "Seal any plaintext secrets with the configured cipher",
		Long: "Seals every plaintext secret in the catalog with the configured secret " +
			"cipher, leaving already-sealed values untouched. It is the one-time adoption " +
			"step after a cipher is first configured, and is idempotent. Requires a build " +
			"with a secret cipher wired in; the stock CLI configures none.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			lib, _, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			n, err := lib.ReSealSecrets(ctx(cmd))
			if err != nil {
				return err
			}
			if g.jsonOut {
				return printJSON(cmd, map[string]any{"sealed": n})
			}
			fmt.Fprintf(out(cmd), "sealed %d secret(s)\n", n)
			return nil
		},
	}
	return cmd
}

func newDBVacuumCmd(g *globals) *cobra.Command {
	var (
		integrity   bool
		prune       int
		journalDays int
	)
	cmd := &cobra.Command{
		Use:   "vacuum",
		Short: "Reclaim space and compact the database",
		Long: "Garbage-collects orphaned art and the artists, albums, release groups, genres and series " +
			"that an earlier vacuum, a day or more before, found without items and that have had none since, except an artist, album or release group that somebody " +
			"starred, rated, locked or gave a value or picture. Compacts the database file (VACUUM), and " +
			"optionally runs SQLite's integrity check, trims the change_log, and prunes the " +
			"organize journal of every job whose moves have all settled and were made more " +
			"than --journal-days days ago (a pruned organize can no longer be undone). Takes " +
			"the write lock.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Refused before anything is pruned.
			pruneJournal := cmd.Flags().Changed("journal-days")
			if pruneJournal && journalDays < 0 {
				return usageError(cmd, fmt.Errorf("--journal-days takes a count of days, not %d", journalDays))
			}
			lib, _, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			var pruned, journalPruned int
			if prune > 0 {
				if pruned, err = lib.PruneChangeLog(ctx(cmd), prune); err != nil {
					return err
				}
			}
			if pruneJournal {
				if journalPruned, err = lib.PruneOrganizeJournal(ctx(cmd), daysAge(journalDays)); err != nil {
					return err
				}
			}
			rep, err := lib.Vacuum(ctx(cmd))
			if err != nil {
				return err
			}
			var problems []string
			if integrity {
				if problems, err = lib.IntegrityCheck(ctx(cmd)); err != nil {
					return err
				}
			}
			ok := !integrity || (len(problems) == 1 && problems[0] == "ok")

			if g.jsonOut {
				// Only report integrity fields when the check actually ran, so a
				// consumer can tell "verified healthy" from "never checked".
				data := map[string]any{
					"artSourcesReclaimed": rep.ArtSourcesReclaimed,
					"thumbnailsReclaimed": rep.ThumbnailsReclaimed,
					"orphansDeleted":      rep.OrphansDeleted,
					"orphansPending":      rep.OrphansPending,
					"changeLogPruned":     pruned,
					"journalPruned":       journalPruned,
					"integrityChecked":    integrity,
				}
				if integrity {
					data["integrityOK"] = ok
					data["integrityProblems"] = problems
				}
				if !ok {
					data["error"] = "integrity check failed"
				}
				if err := printJSON(cmd, data); err != nil {
					return err
				}
			} else {
				w := out(cmd)
				fmt.Fprintf(w, "reclaimed art sources: %d\n", rep.ArtSourcesReclaimed)
				fmt.Fprintf(w, "reclaimed thumbnails:  %d\n", rep.ThumbnailsReclaimed)
				fmt.Fprintf(w, "orphan entities gc'd:  %d\n", rep.OrphansDeleted)
				if rep.OrphansPending > 0 {
					fmt.Fprintf(w, "orphans pending:       %d (within grace window)\n", rep.OrphansPending)
				}
				if prune > 0 {
					fmt.Fprintf(w, "change_log pruned:     %d\n", pruned)
				}
				if pruneJournal {
					fmt.Fprintf(w, "journal moves pruned:  %d\n", journalPruned)
				}
				fmt.Fprintln(w, "database compacted")
				if integrity {
					if ok {
						fmt.Fprintln(w, "integrity check:       ok")
					} else {
						fmt.Fprintf(w, "integrity check:       %d problem(s)\n", len(problems))
						for _, p := range problems {
							fmt.Fprintf(w, "  %s\n", p)
						}
					}
				}
			}
			if !ok {
				return waxerr.New(waxerr.CodeInternal, "db vacuum", "integrity check failed")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&integrity, "integrity", false, "also run SQLite's integrity check")
	cmd.Flags().IntVar(&prune, "prune-changelog", 0, "trim the change_log to its newest N rows (0 = keep all)")
	cmd.Flags().IntVar(&journalDays, "journal-days", 0, "prune the organize jobs whose moves have all settled and were made more than N days ago (unset keeps all)")
	return cmd
}

func newDBMigrateCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Upgrade the catalog schema to this build",
		Long: "Opens the catalog read-write, which applies any pending migrations (backing " +
			"up the database first), and reports the resulting schema version.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// A read-write open migrates as a side effect; report the resulting version.
			lib, _, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			rep, err := lib.Doctor(ctx(cmd))
			if err != nil {
				return err
			}
			if g.jsonOut {
				return printJSON(cmd, map[string]any{
					"schemaVersion": rep.SchemaVersion,
					"buildVersion":  rep.BuildSchemaVersion,
				})
			}
			fmt.Fprintf(out(cmd), "catalog schema is at v%d (build supports v%d)\n",
				rep.SchemaVersion, rep.BuildSchemaVersion)
			return nil
		},
	}
	return cmd
}

func newDBVerifyCmd(g *globals) *cobra.Command {
	var fix bool
	var resorted, reindexed int
	var refreshed *model.RefreshReport
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Check derived data (FTS, rollups, sort keys and spellings, book durations and ISBN keys, album and release years, playlist positions) against the source rows",
		Long: "Runs the derived-data consistency check: the writer-maintained FTS, " +
			"rollups, generated sort keys, the sort spellings albums, release groups and " +
			"artists take from their members, book durations and ISBN keys, album and release " +
			"years, whose albums flagged compilation tracks are on and playlist positions are " +
			"compared against a fresh recompute from the " +
			"source rows. Reports drift; --fix files flagged tracks anew, which can rename an album or " +
			"make it one with another of its title and folder, recomputes the maintained rollups, sort spellings, book " +
			"durations and ISBN keys, and album and release years, settles covers from disk to the " +
			"ones the files state, renumbers playlist " +
			"positions, refolds stale sort keys and rebuilds stale search rows first, reporting " +
			"how much each rewrote. Rollups a running scan has yet to settle are reported " +
			"as pending, not as drift, since the scan settles them as it goes. With no scan " +
			"running they read as drift too: a settle that failed, which --fix recomputes, or " +
			"a crashed scan's, which the next read-write open settles. A damaged thumbnail " +
			"file is reported rather than failed, and --fix replaces it. Exits non-zero when " +
			"any drift remains.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// --fix recomputes rollups and reclaims orphaned art, so it needs the
			// write lock; a plain verify is read-only and runs alongside a writer.
			lib, _, err := g.openLib(cmd, !fix)
			if err != nil {
				return err
			}
			defer func() {
				if lib != nil {
					_ = lib.Close()
				}
			}()

			if fix {
				if refreshed, err = lib.RefreshRollups(ctx(cmd)); err != nil {
					return err
				}
				// Rewrites the keys model.SortKey no longer generates, which no rescan
				// reaches.
				n, err := lib.RefreshSortKeys(ctx(cmd))
				if err != nil {
					return err
				}
				resorted = n
				// Sweep entities that have stayed childless past the grace window, then
				// reclaim any art their removal orphaned.
				if _, err := lib.GCOrphans(ctx(cmd)); err != nil {
					return err
				}
				if _, _, err := lib.GCArt(ctx(cmd)); err != nil {
					return err
				}
				// Custom-tag provenance rows under a key that has since become
				// reserved, which no rescan reaches on an item carrying no other tags.
				if _, err := lib.GCReservedTagProvenance(ctx(cmd)); err != nil {
					return err
				}
				// Custom-tag rows and locks under a key the key rule has since stopped
				// accepting, which nothing can reach and a scan leaves alone when locked,
				// and owed rows under a key no write-back can carry.
				if _, err := lib.GCStrandedTagKeys(ctx(cmd)); err != nil {
					return err
				}
				// Book part assignments left on an item that is no book.
				if _, err := lib.GCStrandedAssignments(ctx(cmd)); err != nil {
					return err
				}
				// Last, so it indexes what the steps above left.
				if reindexed, err = lib.RebuildSearchIndex(ctx(cmd)); err != nil {
					return err
				}
			}

			rep, err := lib.VerifyDerived(ctx(cmd))
			if err != nil {
				return err
			}
			var replaced bool
			if fix && rep.ThumbnailsDamaged {
				// A read-write store marks the damaged thumbnail file it meets, and a
				// read-write open replaces a marked file.
				err := lib.Close()
				lib = nil
				if err != nil {
					return err
				}
				if lib, _, err = g.openLib(cmd, false); err != nil {
					return err
				}
				if rep, err = lib.VerifyDerived(ctx(cmd)); err != nil {
					return err
				}
				replaced = !rep.ThumbnailsDamaged
			}

			var verdict error
			if !rep.Consistent() {
				// A rescan rewrites only what changed on disk, so --fix is the remedy.
				verdict = waxerr.New(waxerr.CodeInvalid, "db verify", "derived data is inconsistent; re-run with --fix")
			}
			if g.jsonOut {
				view := toDerivedView(rep)
				view.SortKeysRewritten = resorted
				if refreshed != nil {
					view.SortKeysRewritten += refreshed.SortSpellingKeys
				}
				view.SearchRowsRebuilt = reindexed
				view.ThumbnailsReplaced = replaced
				view.Refreshed = toRefreshView(refreshed)
				view.Error = errText(verdict)
				if err := printJSON(cmd, view); err != nil {
					return err
				}
			} else {
				w := out(cmd)
				fmt.Fprintf(w, "items missing FTS:        %d\n", rep.ItemsMissingFTS)
				fmt.Fprintf(w, "orphan FTS rows:          %d\n", rep.OrphanFTSRows)
				fmt.Fprintf(w, "artist rollup drift:      %d\n", rep.ArtistRollupDrift)
				fmt.Fprintf(w, "genre rollup drift:       %d\n", rep.GenreRollupDrift)
				fmt.Fprintf(w, "release-group drift:      %d\n", rep.ReleaseGroupRollupDrift)
				fmt.Fprintf(w, "sort-key drift:           %d\n", rep.SortKeyDrift)
				fmt.Fprintf(w, "book-duration drift:      %d\n", rep.BookDurationDrift)
				fmt.Fprintf(w, "book-isbn-key drift:      %d\n", rep.BookISBNKeyDrift)
				fmt.Fprintf(w, "album-year drift:         %d\n", rep.AlbumYearDrift)
				fmt.Fprintf(w, "album-credit drift:       %d\n", rep.AlbumCreditDrift)
				fmt.Fprintf(w, "compilation drift:        %d\n", rep.CompilationDrift)
				fmt.Fprintf(w, "album-value drift:        %d\n", rep.AlbumValueDrift)
				fmt.Fprintf(w, "original-date drift:      %d\n", rep.OriginalDateDrift)
				fmt.Fprintf(w, "composer drift:           %d\n", rep.ComposerDrift)
				fmt.Fprintf(w, "release-year drift:       %d\n", rep.ReleaseYearDrift)
				fmt.Fprintf(w, "cover drift:              %d\n", rep.CoverDrift)
				fmt.Fprintf(w, "sort-spelling drift:      %d\n", rep.SortSpellingDrift)
				fmt.Fprintf(w, "playlist-position drift:  %d\n", rep.PlaylistPositionDrift)
				fmt.Fprintf(w, "rollups pending:          %d\n", rep.RollupsPending)
				fmt.Fprintf(w, "orphan art sources:       %d\n", rep.OrphanArtSources)
				if rep.ThumbnailsDamaged {
					fmt.Fprintln(w, "orphan thumbnails:        not counted, the thumbnail file is damaged")
				} else {
					fmt.Fprintf(w, "orphan thumbnails:        %d\n", rep.OrphanThumbnails)
				}
				fmt.Fprintf(w, "orphan tag provenance:    %d\n", rep.OrphanReservedTagProvenance)
				fmt.Fprintf(w, "stranded tag keys:        %d\n", rep.StrandedTagKeyRows)
				fmt.Fprintf(w, "stranded assignments:     %d\n", rep.StrandedAssignments)
				fmt.Fprintf(w, "consistent:               %t\n", rep.Consistent())
				if fix {
					r := refreshed
					fmt.Fprintf(w, "rollups rewritten:        %d artists, %d release groups, %d genres\n",
						r.Artists, r.ReleaseGroups, r.Genres)
					fmt.Fprintf(w, "books rewritten:          %d durations, %d ISBN keys\n", r.BookDurations, r.ISBNKeys)
					fmt.Fprintf(w, "years rewritten:          %d albums, %d items\n", r.AlbumYears, r.ReleaseYears)
					fmt.Fprintf(w, "album artists rewritten:  %d albums\n", r.AlbumCredits)
					fmt.Fprintf(w, "compilations filed anew:  %d tracks\n", r.Compilations)
					fmt.Fprintf(w, "album values rewritten:   %d albums, %d original dates\n", r.AlbumValues, r.OriginalDates)
					fmt.Fprintf(w, "composers rewritten:      %d tracks\n", r.Composers)
					fmt.Fprintf(w, "covers settled:           %d\n", r.Covers)
					fmt.Fprintf(w, "playlists renumbered:     %d\n", r.PlaylistsCompacted)
					fmt.Fprintf(w, "sort keys rewritten:      %d\n", resorted+r.SortSpellingKeys)
					fmt.Fprintf(w, "sort spellings rewritten: %d\n", r.SortSpellings)
					fmt.Fprintf(w, "search rows rebuilt:      %d\n", reindexed)
					if replaced {
						fmt.Fprintln(w, "thumbnail file:           replaced, it was damaged")
					}
					// A refold or a spelling moves the keys page cursors resume against,
					// and a moved release year the newest list's.
					if resorted > 0 || r.ReleaseYears > 0 || r.SortSpellingKeys > 0 {
						fmt.Fprintln(w, "note: sort keys or release years moved; re-page any open cursors")
					}
				}
				// Orphaned art and stranded tag provenance are reclaimable garbage,
				// not corruption, so they do not fail the check; point the operator
				// at --fix to reclaim them.
				if rep.Reclaimable() && !fix {
					fmt.Fprintln(w, "note: orphaned rows can be reclaimed with `db verify --fix`")
				}
				if rep.PlaylistPositionDrift > 0 && !fix {
					fmt.Fprintln(w, "note: playlist positions can be renumbered with `db verify --fix` (indexes read the same either way)")
				}
				switch {
				case rep.ThumbnailsDamaged && fix:
					fmt.Fprintln(w, "note: the damaged thumbnail file could not be replaced; the warning above says why")
				case rep.ThumbnailsDamaged:
					fmt.Fprintln(w, "note: the thumbnail file is damaged; `db verify --fix` replaces it")
				}
			}
			return verdict
		},
	}
	cmd.Flags().BoolVar(&fix, "fix", false, "recompute rollups, book durations and ISBN keys, and album and release years, settle covers from disk, renumber playlist positions, refold stale sort keys, reclaim orphaned art, tag provenance and stranded book part assignments, and rebuild stale search rows before verifying (takes the write lock)")
	return cmd
}
