package main

import (
	"fmt"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/proxy"
	"github.com/colespringer/waxbin/scan"
	"github.com/spf13/cobra"
)

func newScanCmd(g *globals) *cobra.Command {
	var (
		subPath        string
		libraryPID     string
		force          bool
		reconcileDelet bool
		ignoreLocks    bool
		reResolve      bool
	)
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Index library roots into the catalog (never decodes PCM)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// When a server holds the write lock, submit the scan to it: the server runs
			// the whole pass in its own process and stays available, and we follow the
			// job through the read-only job row rather than pausing it.
			px, err := g.jobServer(cmd)
			if err != nil {
				return err
			}
			if px != nil {
				defer px.Close()
				jobPID, err := px.RunScan(ctx(cmd), proxy.ScanParams{
					LibraryPID: libraryPID, SubPath: subPath, Force: force, ForceReconcile: reconcileDelet,
					IgnoreLocks: ignoreLocks, ReResolve: reResolve,
				})
				if err != nil {
					return err
				}
				job, err := g.tailJob(cmd, jobPID)
				if err != nil {
					return err
				}
				var res struct {
					scan.Result
					Runs []scan.Result
				}
				if err := unmarshalJobResult(job, &res); err != nil {
					return err
				}
				return renderScanResult(cmd, g, jobPID, res.Result, res.Runs)
			}

			lib, _, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			res, err := lib.Scan(ctx(cmd), waxbin.ScanRequest{
				LibraryPID:     model.PID(libraryPID),
				SubPath:        subPath,
				Force:          force,
				ForceReconcile: reconcileDelet,
				IgnoreLocks:    ignoreLocks,
				ReResolve:      reResolve,
			})
			if err != nil {
				return err
			}
			return renderScanResult(cmd, g, res.JobPID, res.Total, res.Runs)
		},
	}
	var full bool
	cmd.Flags().StringVar(&subPath, "sub-path", "", "scan only this folder: a path under a library root, or an absolute one, which picks its library")
	cmd.Flags().StringVar(&libraryPID, "library", "", "scan only the library with this pid")
	cmd.Flags().BoolVar(&force, "force", false, "re-hash and re-parse every file, bypassing the incremental fast-path")
	cmd.Flags().BoolVar(&full, "full", false, "alias for --force")
	cmd.Flags().BoolVar(&reconcileDelet, "reconcile-deletions", false,
		"reconcile deletions even past the survival-gate floor (recovery for a deliberate large deletion)")
	cmd.Flags().BoolVar(&ignoreLocks, "ignore-locks", false,
		"re-derive locked fields from disk too, discarding curated edits (use with --force)")
	cmd.Flags().BoolVar(&reResolve, "re-resolve", false,
		"read every file and file it again under the artists, album and genres its tags name (after an unfold)")
	cmd.PreRun = func(*cobra.Command, []string) { force = force || full }
	return cmd
}

// renderScanResult prints a scan's totals, shared by the direct run and the
// server-run (job-tailed) path. runs is each library's own result, which names a root
// the scan could not reach.
func renderScanResult(cmd *cobra.Command, g *globals, jobPID model.PID, t scan.Result, runs []scan.Result) error {
	unreachable := unreachableRoots(runs)
	if g.jsonOut {
		return printJSON(cmd, struct {
			JobPID           string            `json:"jobPid"`
			FilesSeen        int               `json:"filesSeen"`
			AudioFiles       int               `json:"audioFiles"`
			ItemsCreated     int               `json:"itemsCreated"`
			ItemsUpdated     int               `json:"itemsUpdated"`
			Relinked         int               `json:"relinked"`
			Unchanged        int               `json:"unchanged"`
			SidecarsUpdated  int               `json:"sidecarsUpdated"`
			ArtistArt        int               `json:"artistArt"`
			Missing          int               `json:"missing"`
			MissingHeld      int               `json:"missingHeld"`
			PartsGone        int               `json:"partsGone"`
			Skipped          int               `json:"skipped"`
			Errored          int               `json:"errored"`
			Copies           int               `json:"copies"`
			Reread           int               `json:"reread"`
			Promoted         int               `json:"promoted"`
			Dropped          int               `json:"dropped"`
			WalkErrors       int               `json:"walkErrors"`
			Links            int               `json:"links"`
			SubPathGone      bool              `json:"subPathGone,omitempty"`
			SubPathLinked    bool              `json:"subPathLinked,omitempty"`
			RootUnreachable  bool              `json:"rootUnreachable,omitempty"`
			UnreachableRoots []unreachableRoot `json:"unreachableRoots,omitempty"`
			Converted        []string          `json:"converted"`
			Absorbed         map[string]string `json:"absorbed"`
			Created          map[string]string `json:"created"`
		}{
			string(jobPID), t.FilesSeen, t.AudioFiles, t.ItemsCreated, t.ItemsUpdated,
			t.Relinked, t.Unchanged, t.SidecarsUpdated, t.ArtistArt, t.Missing, t.MissingHeld, t.PartsGone, t.Skipped, t.Errored,
			t.Copies, t.Reread, t.Promoted, t.Dropped, t.WalkErrors, t.Links, t.SubPathGone, t.SubPathLinked, t.RootUnreachable, unreachable,
			nonNil(pidStrings(t.Converted)), nonNilMap(pidMapStrings(t.Absorbed)), nonNilMap(pidMapStrings(t.Created)),
		})
	}
	fmt.Fprintf(out(cmd), "Scan complete (job %s)\n", jobPID)
	fmt.Fprintf(out(cmd), "  files seen:   %d\n", t.FilesSeen)
	fmt.Fprintf(out(cmd), "  audio files:  %d\n", t.AudioFiles)
	fmt.Fprintf(out(cmd), "  created:      %d\n", t.ItemsCreated)
	fmt.Fprintf(out(cmd), "  updated:      %d\n", t.ItemsUpdated)
	fmt.Fprintf(out(cmd), "  unchanged:    %d\n", t.Unchanged)
	if t.SidecarsUpdated > 0 {
		fmt.Fprintf(out(cmd), "  sidecars:     %d updated\n", t.SidecarsUpdated)
	}
	if t.ArtistArt > 0 {
		fmt.Fprintf(out(cmd), "  artist art:   %d (pictures taken from artists' folders, or given up with them)\n", t.ArtistArt)
	}
	if t.Copies > 0 {
		fmt.Fprintf(out(cmd), "  copies:       %d (joined an item as alternate files)\n", t.Copies)
	}
	if t.Reread > 0 {
		fmt.Fprintf(out(cmd), "  re-read:      %d\n", t.Reread)
	}
	fmt.Fprintf(out(cmd), "  re-linked:    %d\n", t.Relinked)
	fmt.Fprintf(out(cmd), "  missing:      %d\n", t.Missing)
	if t.PartsGone > 0 {
		fmt.Fprintf(out(cmd), "  parts gone:   %d (not found, while the rest of their book is there; the book stays)\n", t.PartsGone)
	}
	if t.Promoted > 0 {
		fmt.Fprintf(out(cmd), "  promoted:     %d (alternates given a gone file's place)\n", t.Promoted)
	}
	if t.Dropped > 0 {
		fmt.Fprintf(out(cmd), "  dropped:      %d (gone files no item needs)\n", t.Dropped)
	}
	if len(t.Converted) > 0 {
		fmt.Fprintf(out(cmd), "  converted:    %d (items read as another kind, keeping their pids)\n", len(t.Converted))
	}
	if len(t.Absorbed) > 0 {
		fmt.Fprintf(out(cmd), "  absorbed:     %d (items folded into another; --json maps them)\n", len(t.Absorbed))
	}
	if len(t.Created) > 0 {
		fmt.Fprintf(out(cmd), "  split off:    %d (items made for a file another item held; --json maps them)\n", len(t.Created))
	}
	fmt.Fprintf(out(cmd), "  skipped:      %d\n", t.Skipped)
	fmt.Fprintf(out(cmd), "  errored:      %d\n", t.Errored)
	if t.WalkErrors > 0 {
		fmt.Fprintf(out(cmd), "  unreadable:   %d (entries the walk could not read)\n", t.WalkErrors)
	}
	if t.Links > 0 {
		fmt.Fprintf(out(cmd), "  links:        %d (not followed)\n", t.Links)
	}
	switch {
	case t.SubPathGone && t.RootUnreachable:
		fmt.Fprintln(out(cmd), "  sub-path:     not found")
	case t.SubPathGone:
		fmt.Fprintln(out(cmd), "  sub-path:     not found (what the catalog held there is reconciled)")
	}
	if t.SubPathLinked {
		fmt.Fprintln(out(cmd), "  sub-path:     behind a link, not followed (what the catalog held there is reconciled)")
	}
	runLines(cmd, runs, "marked missing")
	if t.RootUnreachable && len(unreachable) == 0 {
		fmt.Fprintln(out(cmd), "  root:         not reachable (nothing under it was marked missing)")
	}
	return nil
}

// runLines prints each library's root a scan could not reach, why, and how to reconcile
// one emptied on purpose, or the files the survival gate held there; undone says what was
// left undone under a root out of reach.
func runLines(cmd *cobra.Command, runs []scan.Result, undone string) {
	for _, r := range runs {
		switch {
		case r.RootUnreachable:
			hint := ""
			if r.RootReason == model.RootEmpty {
				hint = "; run `" + reconcileCmd(r.LibraryPID) + "` with no `waxbin watch` running if the library was emptied on purpose"
			}
			fmt.Fprintf(out(cmd), "  root:         %s is not reachable%s (nothing under it was %s%s)\n", r.LibraryName, reachText(r), undone, hint)
		case r.MissingHeld > 0:
			fmt.Fprintf(out(cmd), "  held:         %d files under %s were not found and are kept, since the scan read fewer than half "+
				"of the files it knows there (run `%s` with no `waxbin watch` running if they were deleted)\n", r.MissingHeld, r.LibraryName, reconcileCmd(r.LibraryPID))
		}
	}
}

// reconcileCmd is the scan that marks what the survival gate held under lib alone, since
// one run over every library would mark another's unplugged drive empty too.
func reconcileCmd(lib model.PID) string {
	if lib == "" {
		return "waxbin scan --reconcile-deletions"
	}
	return "waxbin scan --library " + string(lib) + " --reconcile-deletions"
}

// reachText says why a scan found a root out of reach, after a colon, or nothing for a
// result that does not say.
func reachText(r scan.Result) string {
	switch r.RootReason {
	case model.RootGone:
		return ": it is not there"
	case model.RootNoAnswer:
		return ": it did not answer in time"
	case model.RootUnreadable:
		return ": it cannot be read as a folder"
	case model.RootEmpty:
		return fmt.Sprintf(": its folder is empty where the catalog knows %d files, as a volume that is not mounted leaves it", r.MissingHeld)
	}
	return ""
}

// unreachableRoot is a root a scan could not reach, and why (model.RootReason).
type unreachableRoot struct {
	Root   string `json:"root"`
	Reason string `json:"reason"`
}

// unreachableRoots names the roots a scan's per-library results say it could not reach.
func unreachableRoots(runs []scan.Result) []unreachableRoot {
	var out []unreachableRoot
	for _, r := range runs {
		if r.RootUnreachable {
			out = append(out, unreachableRoot{r.LibraryName, string(r.RootReason)})
		}
	}
	return out
}
