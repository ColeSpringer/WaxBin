package main

import (
	"fmt"
	"os"

	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

// fileTimesUsage is --file-times on the two commands that print or take an .lrc.
const fileTimesUsage = "the times are those of the whole file, as in an .lrc beside it, and not of what a trimmed track plays"

func newLyricsCmd(g *globals) *cobra.Command {
	var fileTimes bool
	cmd := &cobra.Command{
		Use:   "lyrics PID",
		Short: "Show an item's structured lyrics",
		Long: "Prints an item's lyrics: timed (synced) lines when present, otherwise the " +
			"unsynchronized text, under a line naming where they came from (tag|sidecar|" +
			"user|enrichment, with the provider for a fetched lyric).\n\n" +
			"A trimmed track's lines are timed from where it starts, and those outside the trim are left " +
			"out. --file-times prints them all by the whole file, which is what an .lrc beside it has to " +
			"say for a scan to read it back.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			read := lib.Lyrics
			if fileTimes {
				read = lib.FileLyrics
			}
			ly, err := read(ctx(cmd), model.PID(args[0]))
			if err != nil {
				return err
			}
			if g.jsonOut {
				return printJSON(cmd, toLyricsView(ly))
			}
			// stdout carries the lyric text alone: `waxbin lyrics A > song.lrc` feeds
			// `lyrics set B --file song.lrc`, and a header line there would be stored as
			// B's first line of unsynchronized text. --json carries it in the payload.
			fmt.Fprintln(errOut(cmd), "source: "+attribution(ly.Source, ly.Provider, ""))
			if len(ly.Synced) > 0 {
				fmt.Fprintln(out(cmd), meta.FormatLRC(ly.Synced))
				return nil
			}
			fmt.Fprintln(out(cmd), ly.Unsynced)
			return nil
		},
	}
	cmd.Flags().BoolVar(&fileTimes, "file-times", false, fileTimesUsage)
	cmd.AddCommand(newLyricsSetCmd(g))
	return cmd
}

func newLyricsSetCmd(g *globals) *cobra.Command {
	var (
		filePath string
		clear    bool
		noLock   bool
		keepLock bool
		force    bool
		source   string
		provider string
		times    bool
	)
	cmd := &cobra.Command{
		Use:   "set <pid> --file <lrc>",
		Short: "Set (or clear) an item's lyrics from an .lrc file",
		Long: "Sets curated lyrics on a track from an .lrc file, or --clear removes them. Timed " +
			"lines are parsed; a file with none is stored whole as unsynchronized text, and " +
			"untimed lyric lines in a file that has timed ones are left out, with a warning. The times " +
			"are from where a trimmed track starts, which suits an .lrc made for the song, or with " +
			"--file-times from the start of its file, which suits one from beside it. A set locks the " +
			"item's lyrics field by default so a scan does not overwrite it. The words are " +
			"recorded as set by hand unless --source says otherwise, which is what a program " +
			"that fetched them uses to record where they came from. There is no --source-url: " +
			"the lyrics row has no column for one.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			attr, err := parseAttribution("lyrics set", source, provider, "",
				model.Attribution.ValidForLyrics, lyricsSourceList)
			if err != nil {
				return err
			}
			var ly *model.Lyrics
			var dropped []int
			if !clear {
				if filePath == "" {
					return waxerr.New(waxerr.CodeInvalid, "lyrics set", "provide --file or --clear")
				}
				b, err := os.ReadFile(filePath)
				if err != nil {
					return waxerr.Wrapf(waxerr.CodeIO, "lyrics set", err, "reading %s", filePath)
				}
				synced, lost := meta.ParseLRC(string(b))
				ly = &model.Lyrics{Source: attr.Source, Provider: attr.Provider, Synced: synced, OfFile: times}
				if len(synced) == 0 {
					ly.Unsynced = string(b)
				}
				if meta.LRCPartial(synced, lost) {
					dropped = lost
				}
			}
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()
			if err := m.SetLyrics(ctx(cmd), model.PID(args[0]), ly, lockChange(noLock, keepLock).By(nil), force); err != nil {
				return err
			}
			if len(dropped) > 0 {
				fmt.Fprintf(errOut(cmd), "warning: %s: %s\n", filePath, meta.LRCPartialDetail(ly.Synced, dropped))
			}
			text := fmt.Sprintf("set lyrics for %s\n", args[0])
			if clear {
				text = fmt.Sprintf("cleared lyrics for %s\n", args[0])
			}
			return reply(cmd, g, struct {
				ItemPID string `json:"itemPid"`
				Cleared bool   `json:"cleared"`
				// The file's lines that carried no usable time, by 1-based number.
				DroppedLines []int `json:"droppedLines,omitempty"`
			}{args[0], clear, dropped}, text)
		},
	}
	f := cmd.Flags()
	f.StringVar(&filePath, "file", "", ".lrc file to set as the lyrics")
	f.BoolVar(&clear, "clear", false, "remove the lyrics instead of setting them")
	f.BoolVar(&times, "file-times", false, fileTimesUsage)
	f.BoolVar(&noLock, "no-lock", false, "unlock the lyrics field (it defaults to locked)")
	f.BoolVar(&keepLock, "keep-lock", false, keepLockUsage("the lyrics field"))
	cmd.MarkFlagsMutuallyExclusive("no-lock", "keep-lock")
	f.BoolVar(&force, "force", false, "override a locked lyrics field")
	f.StringVar(&source, "source", "", "where the lyrics came from: "+lyricsSourceList+" (default user)")
	f.StringVar(&provider, "provider", "", "service that supplied the lyrics, with --source enrichment")
	// Lyrics provenance rides on the words themselves, and a clear has no words, so
	// there is nothing for a source to attribute. Refuse the combination rather than
	// parsing a value and dropping it.
	cmd.MarkFlagsMutuallyExclusive("clear", "source")
	cmd.MarkFlagsMutuallyExclusive("clear", "provider")
	return cmd
}
