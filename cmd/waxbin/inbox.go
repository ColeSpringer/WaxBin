package main

import (
	"fmt"
	"text/tabwriter"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/inbox"
	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
	"io/fs"
)

func newInboxCmd(g *globals) *cobra.Command {
	in := &cobra.Command{
		Use:   "inbox",
		Short: "Stage and import files from watched inbox folders",
	}
	in.AddCommand(newInboxListCmd(g), newInboxImportCmd(g), newInboxHistoryCmd(g))
	return in
}

func newInboxListCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured inbox folders and their pending audio file counts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			folders := lib.InboxFolders()
			type folderView struct {
				Path    string `json:"path"`
				Pending int    `json:"pendingAudioFiles"`
			}
			views := make([]folderView, 0, len(folders))
			for _, f := range folders {
				views = append(views, folderView{Path: f, Pending: countAudio(f)})
			}
			if g.jsonOut {
				return printJSON(cmd, views)
			}
			if len(views) == 0 {
				fmt.Fprintln(out(cmd), "No inbox folders configured (set \"inbox\" in the config).")
				return nil
			}
			w := tabwriter.NewWriter(out(cmd), 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "PENDING\tFOLDER")
			for _, v := range views {
				fmt.Fprintf(w, "%d\t%s\n", v.Pending, v.Path)
			}
			return w.Flush()
		},
	}
}

func newInboxImportCmd(g *globals) *cobra.Command {
	var (
		apply   bool
		asCopy  bool
		dup     string
		profile string
		as      string
	)
	cmd := &cobra.Command{
		Use:   "import [folder]",
		Short: "Import a staging folder into the managed library (review unless --apply)",
		Long: "Plans an import of [folder] (or every configured inbox folder) into the " +
			"managed library: which files import where, which are catalog duplicates, and " +
			"which are quarantined. Pass --apply to execute. Files are moved unless --copy. " +
			"Each file is a track or a book by the rule a scan applies, its library's media " +
			"and its tags, and a file whose tags name no book joins the book its folder " +
			"holds. --as track|book forces every file to that kind, pinned with a kind " +
			"lock where the rule would give it another, as `import --as` does.",
		RunE: func(cmd *cobra.Command, args []string) error {
			policy := model.DupPolicy(dup)
			if !policy.Valid() {
				return waxerr.New(waxerr.CodeInvalid, "inbox.import", "invalid --dup policy (use skip|allow)")
			}
			kind := model.Kind(as)
			if kind != "" && kind != model.KindTrack && kind != model.KindBook {
				return waxerr.New(waxerr.CodeInvalid, "inbox.import", "invalid --as (use track|book)")
			}
			lib, _, err := g.open(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			sources := args
			if len(sources) == 0 {
				sources = lib.InboxFolders()
			}
			if len(sources) == 0 {
				return waxerr.New(waxerr.CodeInvalid, "inbox.import",
					"no folder given and no inbox folders configured")
			}
			for _, src := range sources {
				plan, err := lib.PlanImport(ctx(cmd), waxbin.ImportRequest{
					Source: src, Profile: profile, DupPolicy: policy, Copy: asCopy, Kind: kind,
				})
				if err != nil {
					return err
				}
				if !apply {
					if err := emitImportPlan(cmd, g, plan); err != nil {
						return err
					}
					continue
				}
				rep, err := lib.ApplyImport(ctx(cmd), plan)
				if err != nil {
					return err
				}
				if err := emitImportReport(cmd, g, src, rep); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "execute the import (default is a review)")
	cmd.Flags().BoolVar(&asCopy, "copy", false, "copy files (keep inbox originals) instead of moving")
	cmd.Flags().StringVar(&dup, "dup", "skip",
		"duplicate policy: skip leaves audio the catalog holds in the inbox; allow imports it as a copy that joins the item already holding it")
	cmd.Flags().StringVar(&profile, "profile", "", "organization profile (default: the library's configured profile)")
	cmd.Flags().StringVar(&as, "as", "", "force every file to a kind: track|book (default: classify each file)")
	return cmd
}

func newInboxHistoryCmd(g *globals) *cobra.Command {
	var limit int
	var batch string
	cmd := &cobra.Command{
		Use:   "history",
		Short: "List recorded import batches",
		Long: "Lists import batches, newest first. One whose state is crashed was cut off with its " +
			"process and finished by the next command or server to open the catalog for writing, so " +
			"no report of it was given: --batch lists the files it brought in, each with its item and " +
			"where it was staged. A batch still running lists what it has brought in so far, and one " +
			"that ended in its own run lists none, its report having named them. Removing a library " +
			"takes the lists of what was brought into it along.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			if batch != "" {
				files, err := lib.ImportBatchFiles(ctx(cmd), model.PID(batch))
				if err != nil {
					return err
				}
				return emitBatchFiles(cmd, g, files)
			}
			batches, err := lib.ImportBatches(ctx(cmd), limit)
			if err != nil {
				return err
			}
			if g.jsonOut {
				return printJSON(cmd, batchesJSON(batches))
			}
			w := tabwriter.NewWriter(out(cmd), 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "BATCH-PID\tSTATE\tIMPORTED\tDUP\tQUARANTINE\tERR\tSOURCE")
			for _, b := range batches {
				fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%d\t%s\n",
					b.PID, b.State, b.Imported, b.Duplicates, b.Quarantined, b.Errored, b.Source)
			}
			return w.Flush()
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 20, "max batches to show (0 = all)")
	cmd.Flags().StringVar(&batch, "batch", "", "list the files of this batch instead (by its pid)")
	cmd.MarkFlagsMutuallyExclusive("limit", "batch")
	return cmd
}

func emitBatchFiles(cmd *cobra.Command, g *globals, files []inbox.FileOutcome) error {
	if g.jsonOut {
		return printJSON(cmd, importedFiles(files))
	}
	if len(files) == 0 {
		fmt.Fprintln(out(cmd), "No files are kept for this batch.")
		return nil
	}
	w := tabwriter.NewWriter(out(cmd), 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "VERDICT\tITEM-PID\tFILE-PID\tPATH\tSTAGED")
	for _, f := range files {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", f.Verdict, f.ItemPID, f.FilePID, f.Path, f.Src)
	}
	return w.Flush()
}

func emitImportPlan(cmd *cobra.Command, g *globals, plan *inbox.Plan) error {
	if g.jsonOut {
		return printJSON(cmd, importPlanJSON(plan))
	}
	w := out(cmd)
	fmt.Fprintf(w, "Import plan for %s: %d importable, %d total bytes\n", plan.Source, plan.Importable(), plan.TotalBytes)
	for _, a := range plan.Actions {
		switch a.Outcome {
		case inbox.OutcomeImport:
			fmt.Fprintf(w, "  import     %s\n             -> %s\n", a.Src, a.Dst)
			if a.Assign != nil {
				fmt.Fprintln(w, "             filed by its assigned book and place")
			}
			if a.Restores != "" {
				fmt.Fprintf(w, "             restores item %s\n", a.Restores)
			}
		case inbox.OutcomeDuplicate:
			fmt.Fprintf(w, "  duplicate  %s [%s] (%s)\n", a.Src, a.Code, a.Reason)
		case inbox.OutcomeQuarantine:
			fmt.Fprintf(w, "  quarantine %s [%s] (%s)\n", a.Src, a.Code, a.Reason)
			if a.Dst != "" {
				fmt.Fprintf(w, "             -> %s\n", a.Dst)
			}
		}
		if a.BookPID != "" {
			fmt.Fprintf(w, "             book %s\n", a.BookPID)
		}
		if a.AlbumPID != "" {
			fmt.Fprintf(w, "             album %s%s\n", a.AlbumPID, albumLine(a))
		}
	}
	fmt.Fprintln(w, "(review; pass --apply to import)")
	return nil
}

func emitImportReport(cmd *cobra.Command, g *globals, src string, rep *inbox.Report) error {
	if g.jsonOut {
		return printJSON(cmd, struct {
			BatchPID    string          `json:"batchPid"`
			Source      string          `json:"source"`
			Imported    int             `json:"imported"`
			Duplicates  int             `json:"duplicates"`
			Quarantined int             `json:"quarantined"`
			Errored     int             `json:"errored"`
			Sidecars    int             `json:"sidecars"`
			DirsPruned  int             `json:"dirsPruned"`
			Bytes       int64           `json:"bytes"`
			Holds       []inbox.Held    `json:"holds"`
			Failures    []inbox.Failure `json:"failures,omitempty"`
			Files       []importedFile  `json:"files"`
		}{string(rep.BatchPID), src, rep.Imported, rep.Duplicates, rep.Quarantined, rep.Errored, rep.Sidecars, rep.DirsPruned, rep.Bytes,
			nonNil(rep.Holds), rep.Failures, importedFiles(rep.Files)})
	}
	fmt.Fprintf(out(cmd), "Imported %s: %d imported, %d duplicate, %d quarantined, %d errored, %d sidecars (%d bytes), pruned %s\n",
		src, rep.Imported, rep.Duplicates, rep.Quarantined, rep.Errored, rep.Sidecars, rep.Bytes, plural(rep.DirsPruned, "folder"))
	for _, f := range rep.Files {
		// A cue rip's file names no one item.
		item := ""
		if f.ItemPID != "" {
			item = ": item " + string(f.ItemPID)
		}
		if f.Assigned {
			item += " (assigned)"
		}
		switch {
		case f.Restores != "" && f.Verdict != scan.VerdictRevived:
			fmt.Fprintf(out(cmd), "  restored %s: item %s\n", f.Path, f.Restores)
		case f.Verdict != scan.VerdictCreated || f.Assigned:
			fmt.Fprintf(out(cmd), "  %s %s%s\n", f.Verdict, f.Path, item)
		}
	}
	for _, h := range rep.Holds {
		fmt.Fprintf(out(cmd), "  %s %s [%s] (%s)\n", h.Outcome, h.Src, h.Code, h.Reason)
	}
	for _, f := range rep.Failures {
		if f.Dst != "" {
			fmt.Fprintf(out(cmd), "  FAIL %s (now at %s): %s\n", f.Src, f.Dst, f.Err)
			continue
		}
		fmt.Fprintf(out(cmd), "  FAIL %s: %s\n", f.Src, f.Err)
	}
	return nil
}

// albumLine says after an album's pid how the album a track joins is filed, or that it has no song
// to be filed by.
func albumLine(a inbox.Action) string {
	if a.AlbumTitle == "" && a.AlbumArtist == "" {
		return ", which has no song"
	}
	s := a.AlbumTitle
	if a.AlbumArtist != "" {
		s = a.AlbumArtist + " - " + s
	}
	if a.AlbumYear != 0 {
		s += fmt.Sprintf(" (%d)", a.AlbumYear)
	}
	return ": " + s
}

// importedFile is one imported file's outcome in the JSON report.
type importedFile struct {
	Path           string            `json:"path"`
	Src            string            `json:"src"`
	FilePID        string            `json:"filePid,omitempty"`
	EssenceHash    string            `json:"essenceHash,omitempty"`
	ItemPID        string            `json:"itemPid,omitempty"`
	Verdict        string            `json:"verdict"`
	AttachedAsCopy bool              `json:"attachedAsCopy"`
	Relinked       bool              `json:"relinked"`
	Absorbed       map[string]string `json:"absorbed,omitempty"`
	Restores       string            `json:"restores,omitempty"`
	Assigned       bool              `json:"assigned,omitempty"`
}

func importedFiles(fs []inbox.FileOutcome) []importedFile {
	out := make([]importedFile, len(fs))
	for i, f := range fs {
		out[i] = importedFile{Path: f.Path, Src: f.Src, FilePID: string(f.FilePID), EssenceHash: f.EssenceHash, ItemPID: string(f.ItemPID), Verdict: string(f.Verdict),
			AttachedAsCopy: f.AttachedAsCopy, Relinked: f.Relinked, Absorbed: pidMapStrings(f.Absorbed), Restores: string(f.Restores),
			Assigned: f.Assigned}
	}
	return out
}

func importPlanJSON(plan *inbox.Plan) any {
	type actionJSON struct {
		Src      string          `json:"src"`
		Dst      string          `json:"dst,omitempty"`
		Outcome  string          `json:"outcome"`
		Code     string          `json:"code,omitempty"`
		Reason   string          `json:"reason,omitempty"`
		Occupant *inbox.Occupant `json:"occupant,omitempty"`
		Restores string          `json:"restores,omitempty"`
		Assigned bool            `json:"assigned,omitempty"`
		BookPID  string          `json:"bookPid,omitempty"`
		AlbumPID string          `json:"albumPid,omitempty"`
		// How the album is filed, there with its pid.
		AlbumTitle       string   `json:"albumTitle,omitempty"`
		AlbumArtist      string   `json:"albumArtist,omitempty"`
		AlbumArtists     []string `json:"albumArtists,omitempty"`
		AlbumYear        int      `json:"albumYear,omitempty"`
		AlbumCompilation bool     `json:"albumCompilation,omitempty"`
	}
	actions := make([]actionJSON, 0, len(plan.Actions))
	for _, a := range plan.Actions {
		actions = append(actions, actionJSON{Src: a.Src, Dst: a.Dst, Outcome: string(a.Outcome), Code: string(a.Code),
			Reason: a.Reason, Occupant: a.Occupant, Restores: string(a.Restores), Assigned: a.Assign != nil, BookPID: string(a.BookPID),
			AlbumPID: string(a.AlbumPID), AlbumTitle: a.AlbumTitle, AlbumArtist: a.AlbumArtist, AlbumArtists: a.AlbumArtists, AlbumYear: a.AlbumYear, AlbumCompilation: a.AlbumCompilation})
	}
	return struct {
		Source     string `json:"source"`
		Importable int    `json:"importable"`
		TotalBytes int64  `json:"totalBytes"`
		Actions    any    `json:"actions"`
	}{plan.Source, plan.Importable(), plan.TotalBytes, actions}
}

func batchesJSON(batches []*model.ImportBatch) any {
	type batchJSON struct {
		PID         string `json:"pid"`
		Source      string `json:"source"`
		State       string `json:"state"`
		Imported    int    `json:"imported"`
		Duplicates  int    `json:"duplicates"`
		Quarantined int    `json:"quarantined"`
		Errored     int    `json:"errored"`
		Bytes       int64  `json:"bytes"`
	}
	out := make([]batchJSON, 0, len(batches))
	for _, b := range batches {
		out = append(out, batchJSON{
			PID: string(b.PID), Source: b.Source, State: string(b.State),
			Imported: b.Imported, Duplicates: b.Duplicates, Quarantined: b.Quarantined,
			Errored: b.Errored, Bytes: b.Bytes,
		})
	}
	return out
}

// countAudio counts recognized audio files under a folder, for the inbox listing, past
// what an import passes over. A folder given as a link is counted as the folder it
// reaches.
func countAudio(folder string) int {
	n := 0
	_ = fsx.WalkRoot(folder, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != folder && scan.PassedOver(d.Name(), true) {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && scan.IsAudio(path) && !scan.PassedOver(d.Name(), false) {
			n++
		}
		return nil
	})
	return n
}
