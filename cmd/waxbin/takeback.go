package main

import (
	"fmt"
	"path/filepath"

	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newImportTakeBackCmd(g *globals) *cobra.Command {
	var essence string
	cmd := &cobra.Command{
		Use:   "take-back <file-pid> <path>",
		Short: "Move an imported file out of the library again",
		Long: "Moves one file of a managed library to a path outside every library, as its import " +
			"undone. <file-pid> is the file's pid, which `show` prints and `import --apply --json` reports. Its " +
			"lyrics, cue sheet and art of the same name go with it, and a folder it leaves with no " +
			"audio is removed, its cover following the file.\n\n" +
			"An item left with no file is archived with its plays, stars and playlist places, and " +
			"importing the same audio brings it back. A file that had joined an item the library " +
			"held leaves that item on the file it had. A file of a read-only library, one that plays " +
			"a cue sheet's tracks, one written to since the last scan, and a path that is taken or " +
			"inside a library are refused. --essence also refuses a file whose audio is not the " +
			"audio the import reported.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			dst, err := filepath.Abs(args[1])
			if err != nil {
				return waxerr.Wrap(waxerr.CodeInvalid, "import.take-back", err)
			}
			lib, _, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			rep, err := lib.TakeBack(ctx(cmd), []inbox.TakeBackFile{{FilePID: model.PID(args[0]), Dst: dst, Essence: essence}})
			if err != nil {
				return err
			}
			f := rep.Files[0]
			if f.Code != "" {
				return waxerr.New(takeBackCode(f.Code), "import.take-back", f.Reason).WithReason(waxerr.Reason(f.Code))
			}
			if g.jsonOut {
				return printJSON(cmd, rep)
			}
			w := out(cmd)
			fmt.Fprintf(w, "Took back %s\n", f.Dst)
			if f.Archived {
				fmt.Fprintf(w, "  item %s is archived; importing the file again brings it back\n", f.ItemPID)
			} else if f.ItemPID != "" {
				fmt.Fprintf(w, "  item %s keeps its other files\n", f.ItemPID)
			}
			if f.Sidecars > 0 || rep.DirsPruned > 0 {
				fmt.Fprintf(w, "  with %s, pruned %s\n", plural(f.Sidecars, "sidecar"), plural(rep.DirsPruned, "folder"))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&essence, "essence", "", "the audio the file has to hold, as the import reported it")
	return cmd
}

// takeBackCode is the error a refused take-back ends the command with.
func takeBackCode(c inbox.TakeBackCode) waxerr.Code {
	switch c {
	case inbox.TakeBackUnknown, inbox.TakeBackGone:
		return waxerr.CodeNotFound
	case inbox.TakeBackReadOnly:
		return waxerr.CodeLocked
	case inbox.TakeBackExists, inbox.TakeBackChanged:
		return waxerr.CodeConflict
	case inbox.TakeBackFailed:
		return waxerr.CodeIO
	}
	return waxerr.CodeInvalid
}
