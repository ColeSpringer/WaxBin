package main

import (
	"fmt"

	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newInitCmd(g *globals) *cobra.Command {
	var allowAbsent bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create the catalog (run migrations) and register library roots",
		Long: "Creates the catalog database if absent, applies migrations, and " +
			"registers the configured library roots. Pass roots with --root path[:mode[:profile]]. " +
			"Each root must be a folder; pass --allow-absent for one mounted later.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if g.readOnly {
				return waxerr.New(waxerr.CodeInvalid, "init", "cannot init in --read-only mode")
			}
			cfg, err := g.loadConfig(cmd)
			if err != nil {
				return err
			}
			for _, r := range cfg.Roots {
				if err := config.CheckFolder(ctx(cmd), r.Path, allowAbsent); err != nil {
					return err
				}
			}
			lib, err := g.openLoaded(cmd, cfg, false)
			if err != nil {
				return err
			}
			defer lib.Close()

			libs, err := lib.Libraries(ctx(cmd))
			if err != nil {
				return err
			}

			if g.jsonOut {
				return printJSON(cmd, struct {
					DBPath        string    `json:"dbPath"`
					SchemaVersion int       `json:"schemaVersion"`
					Libraries     []libView `json:"libraries"`
				}{cfg.DBPath, sqlite.SchemaVersion, libViews(libs)})
			}

			fmt.Fprintf(out(cmd), "Initialized catalog at %s (schema v%d)\n", cfg.DBPath, sqlite.SchemaVersion)
			roots := model.UserLibraries(libs)
			if len(roots) == 0 {
				fmt.Fprintln(out(cmd), "No library roots registered (pass --root path[:mode[:media[:profile]]]).")
			}
			for _, l := range roots {
				fmt.Fprintf(out(cmd), "  %s  %s  [%s, %s, %s]\n", l.PID, l.DisplayRoot, l.Mode, l.MediaType(), l.Profile)
			}
			printPodcastLibraries(cmd, libs, "  ", nil)
			return nil
		},
	}
	cmd.Flags().BoolVar(&allowAbsent, "allow-absent", false, "register roots whose folders do not exist yet (drives mounted later)")
	return cmd
}
