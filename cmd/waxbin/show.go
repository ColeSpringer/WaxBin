package main

import (
	"fmt"
	"io"
	"strconv"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newShowCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "show <pid>",
		Short: "Show one item by public id",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			v, err := lib.Get(ctx(cmd), model.PID(args[0]))
			if err != nil {
				return err
			}

			// ReplayGain is optional (only after analyze); absent loudness is not an
			// error, so a NotFound is simply omitted.
			ld, ldErr := lib.Loudness(ctx(cmd), v.PID)
			if ldErr != nil && !waxerr.Is(ldErr, waxerr.CodeNotFound) {
				return ldErr
			}

			credits, err := lib.Credits(ctx(cmd), v.PID)
			if err != nil {
				return err
			}

			if g.jsonOut {
				return printJSON(cmd, showView{Item: toItemView(v), ReplayGain: loudnessView(ld), Credits: creditViews(credits)})
			}
			w := out(cmd)
			fmt.Fprintf(w, "pid:          %s\n", v.PID)
			if v.ArchiveReason != "" {
				fmt.Fprintf(w, "kind/state:   %s / %s (%s)\n", v.Kind, v.State, v.ArchiveReason)
			} else {
				fmt.Fprintf(w, "kind/state:   %s / %s\n", v.Kind, v.State)
			}
			fmt.Fprintf(w, "title:        %s\n", v.Title)
			fmt.Fprintf(w, "artist:       %s\n", v.Artist)
			fmt.Fprintf(w, "album artist: %s\n", v.AlbumArtist)
			fmt.Fprintf(w, "album:        %s\n", v.Album)
			fmt.Fprintf(w, "track/disc:   %s / %s\n", numberOf(v.TrackNo, v.TrackTotal), numberOf(v.DiscNo, v.DiscTotal))
			fmt.Fprintf(w, "year:         %d\n", v.Year)
			printDay(w, v.Date)
			fmt.Fprintf(w, "genre:        %s\n", v.Genre)
			fmt.Fprintf(w, "codec:        %s\n", v.Codec)
			fmt.Fprintf(w, "duration(ms): %d\n", v.DurationMS)
			if v.Virtual {
				// A cue-carved virtual track plays only this window of the shared file.
				// Frames (75/sec) are what is stored and what converts to an exact sample;
				// the duration above already gives the window's length in ms.
				if v.EndFrames == 0 {
					fmt.Fprintf(w, "window:       frames [%d, end) of a shared file\n", v.StartFrames)
				} else {
					fmt.Fprintf(w, "window:       frames [%d, %d) of a shared file\n", v.StartFrames, v.EndFrames)
				}
			}
			if v.Trimmed {
				if v.EndMS == 0 {
					fmt.Fprintf(w, "trim:         %s to %s, the end of its file\n", fileTimeLabel(v.StartMS), fileTimeLabel(v.FileDurationMS))
				} else {
					fmt.Fprintf(w, "trim:         %s of a file of %s\n", trimLabel(v.StartMS, v.EndMS), fileTimeLabel(v.FileDurationMS))
				}
			}
			if ld != nil {
				fmt.Fprintf(w, "replaygain:   track %+.2f dB (peak %.3f)", ld.TrackGainDB, ld.TrackPeak)
				if ld.HasAlbum {
					fmt.Fprintf(w, ", album %+.2f dB (peak %.3f)", ld.AlbumGainDB, ld.AlbumPeak)
				}
				fmt.Fprintln(w)
			}
			fmt.Fprintf(w, "file pid:     %s\n", v.FilePID)
			fmt.Fprintf(w, "path:         %s\n", v.DisplayPath)
			for _, c := range credits {
				fmt.Fprintf(w, "credit:       %s = %s\n", c.Role, c.Credited())
			}
			return nil
		},
	}
}

// printDay prints a release date under its year, where it says more.
func printDay(w io.Writer, date string) {
	if len(date) > 4 {
		fmt.Fprintf(w, "date:         %s\n", date)
	}
}

// numberOf renders a track or disc number with its total when the item states one.
func numberOf(n, total int) string {
	if total > 0 {
		return fmt.Sprintf("%d of %d", n, total)
	}
	return strconv.Itoa(n)
}
