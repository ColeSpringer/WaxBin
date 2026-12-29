package main

import (
	"fmt"
	"math"
	"regexp"
	"strconv"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newTrimCmd(g *globals) *cobra.Command {
	var start, end string
	var clear bool
	cmd := &cobra.Command{
		Use:   "trim <pid> [--start TIME] [--end TIME] | --clear",
		Short: "Give a track a start and an end inside its file",
		Long: "Has a track play from --start to --end of its file, for one that opens with talking or runs " +
			"on after the song. A time is seconds, or minutes or hours and minutes ahead of them: 12.34, " +
			"1:02.5, 1:02:03. One left out is the start or the end of the file. The file is not changed.\n\n" +
			"Resume positions, bookmarks and timed lyrics move with the start, and --clear puts them back. " +
			"The next enrich asks for a provider's lyrics again by the new length, unless they are locked.\n\n" +
			"A trim belongs to the audio: a copy of the file plays trimmed and another encoding whole, and " +
			"it goes when the audio in the file is replaced or the track is made a book. A book, an " +
			"episode and a cue track take none.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var startMS, endMS int64
			for _, t := range []struct {
				flag, given string
				ms          *int64
			}{{"start", start, &startMS}, {"end", end, &endMS}} {
				if !cmd.Flags().Changed(t.flag) {
					continue
				}
				ms, err := parseFileTime(t.given)
				if err != nil {
					return err
				}
				*t.ms = ms
			}
			if cmd.Flags().Changed("clear") && !clear {
				return waxerr.New(waxerr.CodeInvalid, "trim", "--clear=false says nothing to do")
			}
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()
			if err := m.SetTrim(ctx(cmd), model.PID(args[0]), startMS, endMS); err != nil {
				return err
			}
			v, err := trimmedItem(cmd, g, m, model.PID(args[0]))
			if err != nil {
				return err
			}
			text := args[0] + " plays its whole file\n"
			if v.Trimmed {
				text = fmt.Sprintf("%s plays %s\n", args[0], trimLabel(v.StartMS, v.EndMS))
			}
			return reply(cmd, g, struct {
				ItemPID string `json:"itemPid"`
				StartMS int64  `json:"startMs"`
				EndMS   int64  `json:"endMs"` // 0 is the end of the file
			}{args[0], v.StartMS, v.EndMS}, text)
		},
	}
	f := cmd.Flags()
	f.StringVar(&start, "start", "", "where the track starts in its file (default its start)")
	f.StringVar(&end, "end", "", "where the track ends in its file (default its end)")
	f.BoolVar(&clear, "clear", false, "play the whole file again")
	cmd.MarkFlagsOneRequired("start", "end", "clear")
	cmd.MarkFlagsMutuallyExclusive("clear", "start")
	cmd.MarkFlagsMutuallyExclusive("clear", "end")
	return cmd
}

// trimmedItem reads the item back, since what is stored of a trim can differ from what was typed: an
// end that is the file's is 0.
func trimmedItem(cmd *cobra.Command, g *globals, m *mutator, pid model.PID) (*model.ItemView, error) {
	if m.lib != nil {
		return m.lib.Get(ctx(cmd), pid)
	}
	lib, _, err := g.openRead(cmd)
	if err != nil {
		return nil, err
	}
	defer lib.Close()
	return lib.Get(ctx(cmd), pid)
}

var fileTimeRE = regexp.MustCompile(`^(?:(?:(\d{1,6}):)?(\d{1,6}):)?(\d{1,9}(?:\.\d+)?)$`)

// parseFileTime reads a place in a file as fileTimeLabel writes one, in milliseconds. The hours, or the
// hours and the minutes, may be left out, and only the first number given may pass 59.
func parseFileTime(s string) (int64, error) {
	m := fileTimeRE.FindStringSubmatch(s)
	if m == nil {
		return 0, waxerr.New(waxerr.CodeInvalid, "cli", "not a time in a file: "+strconv.Quote(s)+" (use seconds, M:SS or H:MM:SS, as 12.34 or 1:02.5)")
	}
	h, _ := strconv.ParseInt(m[1], 10, 64)
	min, _ := strconv.ParseInt(m[2], 10, 64)
	sec, _ := strconv.ParseFloat(m[3], 64)
	if m[1] != "" && min > 59 || m[2] != "" && sec >= 60 {
		return 0, waxerr.New(waxerr.CodeInvalid, "cli", "not a time in a file: "+strconv.Quote(s)+" (minutes and seconds run to 59)")
	}
	return (h*60+min)*60_000 + int64(math.Round(sec*1000)), nil
}

// fileTimeLabel is a place in a file to the millisecond.
func fileTimeLabel(ms int64) string {
	return fmt.Sprintf("%s.%03d", durationLabel(ms), ms%1000)
}

// trimLabel says what a trim leaves of a file.
func trimLabel(start, end int64) string {
	if end == 0 {
		return fileTimeLabel(start) + " to the end of its file"
	}
	return fileTimeLabel(start) + " to " + fileTimeLabel(end)
}
