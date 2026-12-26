package main

import (
	"fmt"
	"text/tabwriter"

	"github.com/colespringer/waxbin"
	"github.com/spf13/cobra"
)

func newDoctorCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Report catalog health and detected capabilities",
		RunE: func(cmd *cobra.Command, _ []string) error {
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			rep, err := lib.Doctor(ctx(cmd))
			if err != nil {
				return err
			}

			if g.jsonOut {
				return printJSON(cmd, rep)
			}
			w := out(cmd)
			fmt.Fprintf(w, "catalog:        %s (schema v%d)\n", rep.DBPath, rep.SchemaVersion)
			if rep.NeedsMigration() {
				fmt.Fprintf(w, "                build supports v%d; run a read-write command (e.g. scan) to migrate\n",
					rep.BuildSchemaVersion)
			}
			fmt.Fprintf(w, "baseline:       %s (the schema stamp this build writes)\n", rep.BaselineStamp)
			fmt.Fprintf(w, "mode:           %s\n", readOnlyLabel(rep.ReadOnly))
			if rep.Owner.Owner != "" {
				fmt.Fprintf(w, "write owner:    %s (pid %d)\n", rep.Owner.Owner, rep.Owner.PID)
			}
			fmt.Fprintf(w, "libraries:      %d\n", rep.LibraryCount)
			fmt.Fprintf(w, "items:          %d\n", rep.ItemCount)
			fmt.Fprintf(w, "fingerprints:   %d\n", rep.FingerprintCount)
			fmt.Fprintf(w, "replaygain:     %d\n", rep.LoudnessCount)
			fmt.Fprintf(w, "podcasts:       %d\n", rep.PodcastCount)
			fmt.Fprintf(w, "enrichment:     %s (%d of %d entities looked up, %d matched)\n",
				enabledLabel(rep.EnrichmentEnabled), rep.EnrichedEntities, rep.EnrichableEntities, rep.EnrichedMatched)
			if len(rep.EnrichmentPhases) > 0 {
				fmt.Fprintf(w, "                phases: %s\n", phaseKeys(rep.EnrichmentPhases))
			}
			fmt.Fprintf(w, "lyrics:         %d of %d tracks (%d looked up, none found", rep.TracksWithLyrics,
				rep.TrackCount, rep.TracksLyricsAsked)
			if rep.TracksExcluded > 0 {
				fmt.Fprintf(w, "; %d more left out by enrichment.exclude", rep.TracksExcluded)
			}
			fmt.Fprintln(w, ")")
			fmt.Fprintf(w, "fpcalc:         %s\n", fpcalcLabel(rep))
			fmt.Fprintln(w, "analyze decode coverage:")
			tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "  CODEC\tDECODER\tANALYSIS")
			for _, c := range rep.Coverage {
				fmt.Fprintf(tw, "  %s\t%s\t%s\n", c.Codec, c.Decoder, yesNo(c.Analysis))
			}
			return tw.Flush()
		},
	}
}

func readOnlyLabel(ro bool) string {
	if ro {
		return "read-only"
	}
	return "read-write (write lock held)"
}

// fpcalcLabel names the fpcalc in use, says why a configured one is not usable, or says
// the pure-Go fingerprint stands in.
func fpcalcLabel(rep *waxbin.DoctorReport) string {
	switch {
	case rep.FpcalcError != "":
		return "not usable: " + rep.FpcalcError
	case rep.FpcalcPath != "":
		return rep.FpcalcPath
	}
	return "not found (pure-Go baseline only)"
}

func enabledLabel(ok bool) string {
	if ok {
		return "enabled"
	}
	return "disabled (set enrichment.contact, or inject a provider)"
}

func yesNo(ok bool) string {
	if ok {
		return "yes"
	}
	return "no"
}
