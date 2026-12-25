package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newWatchCmd(g *globals) *cobra.Command {
	var (
		libraryPID   string
		interval     time.Duration
		fullInterval time.Duration
		syncInterval time.Duration
		live         bool
		writeSettle  time.Duration
		maxWatchDirs int
		doAnalyze    bool
		syncSources  bool
	)
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Keep the catalog in sync with the filesystem (foreground)",
		Long: `Watch runs a foreground loop that rescans the library on a schedule (and,
with --live, on filesystem events), reconciling new, changed, and deleted files.

WATCH IS A FOREGROUND MODE. A read-write WaxBin holds an exclusive lock on the
catalog for its whole lifetime, so while watch runs every other mutating command
in another terminal (organize, analyze, enrich, import, scan --force) is
refused (read-only queries still work). Stop watch (Ctrl-C) to do manual work.

Scheduled rescans are the primary mechanism because filesystem events are
unreliable on WSL2, NFS, SMB, and bind mounts; --live is an optimization layered
on top, and a periodic full-content rescan (--full-interval) catches changes the
fast-path's size+mtime check misses. A root that is out of reach (a drive that is
not mounted, or a mount point standing empty) is rescanned once it is back.

A rescan that finds fewer than half of the files it knows marks none missing, since
that is how a drive coming and going looks. After deleting that much on purpose, stop
watch and run waxbin scan --library <pid> --reconcile-deletions.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			lib, _, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			// Nothing can register a library while watch holds the catalog, so a watch
			// with none would wait for good.
			if libraryPID == "" {
				libs, err := lib.Libraries(ctx(cmd))
				if err != nil {
					return err
				}
				if len(model.UserLibraries(libs)) == 0 {
					return waxerr.New(waxerr.CodeInvalid, "watch", "no library roots configured")
				}
			}

			// Exit cleanly on SIGINT/SIGTERM: cancel the watch context so Run returns a
			// CodeCanceled error, then close (flush + release the lock).
			runCtx, stop := signal.NotifyContext(ctx(cmd), os.Interrupt, syscall.SIGTERM)
			defer stop()

			var onActivity func(waxbin.WatchActivity)
			if g.jsonOut {
				onActivity = func(a waxbin.WatchActivity) {
					_ = printJSON(cmd, struct {
						Event   string `json:"event"`
						Trigger string `json:"trigger"`
						Changed bool   `json:"changed"`
					}{"heartbeat", string(a.Trigger), a.Changed})
				}
			} else {
				every := interval.String()
				if interval <= 0 {
					every = "off"
				}
				fmt.Fprintf(out(cmd), "watching (interval %s, live=%v); Ctrl-C to stop\n", every, live)
			}

			err = lib.Watch(runCtx, waxbin.WatchOptions{
				LibraryPID:         model.PID(libraryPID),
				Interval:           interval,
				FullRescanInterval: fullInterval,
				Live:               live,
				WriteSettle:        writeSettle,
				MaxWatchDirs:       maxWatchDirs,
				Analyze:            doAnalyze,
				SyncSources:        syncSources,
				SyncInterval:       syncInterval,
				OnActivity:         onActivity,
				OnReach:            reachPrinter(cmd, g.jsonOut),
			})
			// A canceled watch is the normal Ctrl-C shutdown path: report it as canceled
			// (exit code 8) but without a usage dump.
			if waxerr.Is(err, waxerr.CodeCanceled) && !g.jsonOut {
				fmt.Fprintln(out(cmd), "watch stopped")
			}
			return err
		},
	}
	cmd.Flags().StringVar(&libraryPID, "library", "", "watch only the library with this pid")
	cmd.Flags().DurationVar(&interval, "interval", 30*time.Second, "time from a root's last whole scan to its scheduled rescan (0 disables)")
	cmd.Flags().DurationVar(&fullInterval, "full-interval", 6*time.Hour, "full-content rescan cadence (0 disables)")
	cmd.Flags().BoolVar(&live, "live", false, "also react to filesystem events (best-effort; scheduled rescans, when on, cover what they miss)")
	cmd.Flags().DurationVar(&writeSettle, "write-settle", 2*time.Second, "quiet window before a live rescan fires")
	cmd.Flags().IntVar(&maxWatchDirs, "max-watch-dirs", 0, "cap live folder watches (0 = unlimited, though macOS and the BSDs stop at three quarters of the open-file limit; excess left to scheduled rescans when --interval is on; unused on Windows, where one watch covers a root)")
	cmd.Flags().BoolVar(&doAnalyze, "analyze", false, "run the analyze pass after a rescan that changed something")
	cmd.Flags().BoolVar(&syncSources, "sync-sources", false, "sync podcast feeds and apply retention once the roots are caught up, then every --sync-interval")
	cmd.Flags().DurationVar(&syncInterval, "sync-interval", 0, "source sync cadence (0 takes --interval, or 30s when that is off)")
	return cmd
}

// reachPrinter says each change in a watched root's reach: every word as a reach event
// under --json, and otherwise a line when a root goes out of reach and when it is back.
func reachPrinter(cmd *cobra.Command, jsonOut bool) func(waxbin.WatchReach) {
	if jsonOut {
		return func(r waxbin.WatchReach) {
			ev := struct {
				Event      string `json:"event"`
				LibraryPID string `json:"libraryPid"`
				Root       string `json:"root"`
				Reachable  bool   `json:"reachable"`
				Reason     string `json:"reason,omitempty"`
				Error      string `json:"error,omitempty"`
			}{Event: "reach", LibraryPID: string(r.LibraryPID), Root: r.Root, Reachable: r.Reachable, Reason: string(r.Reason)}
			if r.Err != nil {
				ev.Error = r.Err.Error()
			}
			_ = printJSON(cmd, ev)
		}
	}
	// The watch tells one word at a time, so the set needs no lock.
	away := map[string]bool{}
	return func(r waxbin.WatchReach) {
		switch {
		case !r.Reachable:
			away[r.Root] = true
			hint := ""
			if r.Reason == model.RootEmpty {
				hint = "; if the library was emptied on purpose, stop this watch and run `" + reconcileCmd(r.LibraryPID) + "`"
			}
			fmt.Fprintf(out(cmd), "root %s is not reachable: %v%s\n", r.Root, r.Err, hint)
		case away[r.Root]:
			delete(away, r.Root)
			fmt.Fprintf(out(cmd), "root %s is reachable again\n", r.Root)
		}
	}
}
