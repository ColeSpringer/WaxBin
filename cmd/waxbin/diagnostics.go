package main

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/model"
	"github.com/spf13/cobra"
)

// diagnosticFlags are the shared filter flags of the diagnostics subcommands.
type diagnosticFlags struct {
	origin        string
	code          string
	severity      string
	library       string
	file          string
	item          string
	source        string
	excludeSource string
}

func (df *diagnosticFlags) register(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&df.origin, "origin", "", "filter by writer: scan|organize|replaygain|edit|enrichment|analyze")
	f.StringVar(&df.code, "code", "", "filter by diagnostic code (e.g. tag_write_unsynced)")
	f.StringVar(&df.severity, "severity", "", "filter by severity: info|warn|error")
	f.StringVar(&df.library, "library", "", "filter to files under this library, by pid or registered root path")
	f.StringVar(&df.file, "file", "", "filter to one file pid")
	f.StringVar(&df.item, "item", "", "filter to every file backing this item pid (all parts of a book)")
	f.StringVar(&df.source, "source", "", "keep the owed values this setter set: user|enrichment|normalize|organize|...")
	f.StringVar(&df.excludeSource, "exclude-source", "", "leave out the owed values this setter set")
}

// resolvedFilter builds the filter, turning --library's pid-or-root-path into a pid so
// this command spells the flag the way query, facet, and search do.
func (df *diagnosticFlags) resolvedFilter(ctx context.Context, lister libraryLister) (model.DiagnosticFilter, error) {
	f := model.DiagnosticFilter{
		Origin:   model.DiagnosticOrigin(df.origin),
		Code:     model.DiagnosticCode(df.code),
		Severity: model.AuditSeverity(df.severity),
		FilePID:  model.PID(df.file),
		ItemPID:  model.PID(df.item),

		Source:        model.ProvenanceSource(df.source),
		ExcludeSource: model.ProvenanceSource(df.excludeSource),
	}
	if df.library == "" {
		return f, nil
	}
	pids, err := resolveLibraryRefs(ctx, lister, "diagnostics", []string{df.library})
	if err != nil {
		return model.DiagnosticFilter{}, err
	}
	f.LibraryPID = pids[0]
	return f, nil
}

func newDiagnosticsCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "diagnostics",
		Short: "Query the persisted per-file diagnostics",
		Long: "Reads the diagnostics recorded per file by the scan, organize, the ReplayGain tag " +
			"write-back (replaygain), edits, the enrichment write-back, and the analyze pass's " +
			"decode (analyze): unsupported formats, dropped cue tracks, unsynced tags, edited " +
			"values not yet written to the file (tag_write_owed, one row per value), names filled from " +
			"sort tags or file names, damaged audio, audio that does not play (unplayed_audio), files " +
			"fpcalc could not fingerprint, copies and other encodings attached to an item " +
			"(duplicate_copy, alternate_encoding), and the rest, " +
			"filtered by writer, code, severity, library, file, or item. An owed value names who set it " +
			"(user, enrichment and its provider, normalize, ...), which --source and --exclude-source filter by. " +
			"An owed row says whether paying it writes the catalog's value, takes off what the catalog gave up, or both. " +
			"`list` prints the rows; `summary` prints grouped counts, most severe first; `pay` writes what the files of items owe.",
	}
	cmd.AddCommand(newDiagnosticsListCmd(g), newDiagnosticsSummaryCmd(g), newDiagnosticsPayCmd(g))
	return cmd
}

func newDiagnosticsPayCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "pay <item>...",
		Short: "Write what the files of items owe",
		Long: "Writes into the files of the items what their tag_write_owed rows name: what the catalog holds now, or " +
			"what it gave up taken off. It is no edit, so no value, lock or provenance changes and a locked field is " +
			"paid like any other.\n\n" +
			"An album's or a release group's MusicBrainz id goes on every file of its own tracks or on none, so name " +
			"all the tracks that owe it in one call. What could not be written stays owed and is listed with why: a " +
			"read-only library, a file that cannot take the tag, an id somebody else in the credit has none beside.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, _, err := g.openMutator(cmd)
			if err != nil {
				return err
			}
			defer m.Close()
			// One cut short says what it had paid by then.
			rep, failure := m.PayOwed(ctx(cmd), toPIDs(args))
			if rep == nil {
				return failure
			}
			if g.jsonOut {
				if rep.Files == nil {
					rep.Files = []waxbin.PaidFile{}
				}
				return cmp.Or(printJSON(cmd, struct {
					*waxbin.PayReport
					Error string `json:"error,omitempty"`
				}{rep, errText(failure)}), failure)
			}
			if len(rep.Files) == 0 && failure == nil {
				fmt.Fprintln(out(cmd), "nothing owed")
				return nil
			}
			for _, f := range rep.Files {
				if len(f.Paid) > 0 {
					fmt.Fprintf(out(cmd), "%s: paid %s\n", f.Path, strings.Join(f.Paid, ", "))
				}
				for _, u := range f.Unpaid {
					what := "owes " + u.Key + " still"
					switch {
					case u.Lost:
						what = "could not hold " + u.Key
					case strings.ToUpper(u.Key) == u.Key:
						what = "lists nothing under " + u.Key // a tag beside what was paid
					}
					fmt.Fprintf(errOut(cmd), "warning: %s %s: %s\n", f.Path, what, u.Reason)
				}
			}
			return failure
		},
	}
}

func newDiagnosticsListCmd(g *globals) *cobra.Command {
	var (
		df     diagnosticFlags
		limit  int
		offset int
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List persisted diagnostics, filtered and paged",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			filter, err := df.resolvedFilter(ctx(cmd), lib)
			if err != nil {
				return err
			}
			filter.Limit, filter.Offset = limit, offset
			ds, err := lib.FileDiagnostics(ctx(cmd), filter)
			if err != nil {
				return err
			}
			if g.jsonOut {
				return printJSON(cmd, diagnosticViews(ds))
			}
			if len(ds) == 0 {
				fmt.Fprintln(out(cmd), "(no diagnostics)")
				return nil
			}
			tw := tabwriter.NewWriter(out(cmd), 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "SEVERITY\tORIGIN\tCODE\tPATH\tDETAIL")
			for _, d := range ds {
				detail := d.Detail
				if d.TagKey != "" {
					detail = "[" + d.TagKey + "] " + detail
				}
				if does := owedDoes(d); does != "" {
					detail += " (" + does + ")"
				}
				if d.Source != "" {
					detail += " (set by " + setterOf(d) + ")"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", d.Severity, d.Origin, d.Code, d.DisplayPath, detail)
			}
			return tw.Flush()
		},
	}
	df.register(cmd)
	cmd.Flags().IntVar(&limit, "limit", 0, "max rows (0 = all)")
	cmd.Flags().IntVar(&offset, "offset", 0, "rows to skip (paging over the stable order)")
	return cmd
}

func newDiagnosticsSummaryCmd(g *globals) *cobra.Command {
	var df diagnosticFlags
	cmd := &cobra.Command{
		Use:   "summary",
		Short: "Grouped diagnostic counts by writer, code, and severity",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()
			filter, err := df.resolvedFilter(ctx(cmd), lib)
			if err != nil {
				return err
			}
			counts, err := lib.DiagnosticSummary(ctx(cmd), filter)
			if err != nil {
				return err
			}
			if g.jsonOut {
				return printJSON(cmd, diagnosticCountViews(counts))
			}
			if len(counts) == 0 {
				fmt.Fprintln(out(cmd), "(no diagnostics)")
				return nil
			}
			tw := tabwriter.NewWriter(out(cmd), 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "SEVERITY\tORIGIN\tCODE\tCOUNT")
			for _, c := range counts {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d\n", c.Severity, c.Origin, c.Code, c.Count)
			}
			return tw.Flush()
		},
	}
	df.register(cmd)
	return cmd
}

// owedDoes says what paying an owed row does to the file, "" for a row of another code.
func owedDoes(d model.FileDiagnostic) string {
	var does []string
	if d.Code == model.DiagTagWriteOwed && d.Writes {
		does = append(does, "to write")
	}
	switch {
	case d.Strip.All:
		does = append(does, "to take off whole")
	case len(d.Strip.Values) > 0:
		does = append(does, "to take off "+strings.Join(d.Strip.Values, ", "))
	}
	return strings.Join(does, ", ")
}

// setterOf names who set an owed value, with the provider that supplied it if any.
func setterOf(d model.FileDiagnostic) string {
	if d.Provider != "" {
		return string(d.Source) + " " + d.Provider
	}
	return string(d.Source)
}

// diagnosticView is the JSON shape for one persisted diagnostic row.
type diagnosticView struct {
	FilePID  string `json:"filePid"`
	Path     string `json:"path"`
	ItemPID  string `json:"itemPid,omitempty"`
	Origin   string `json:"origin"`
	Code     string `json:"code"`
	Severity string `json:"severity"`
	TagKey   string `json:"tagKey,omitempty"`
	Detail   string `json:"detail,omitempty"`
	SeenAt   int64  `json:"seenAt,string"` // unix ns; a string, see playStateView
	Source   string `json:"source,omitempty"`
	Provider string `json:"provider,omitempty"`
	// Of an owed row: whether paying it writes the catalog's value, and what it takes off the file's
	// tag, each value or all of them.
	Writes   bool     `json:"writes,omitempty"`
	Strip    []string `json:"strip,omitempty"`
	StripAll bool     `json:"stripAll,omitempty"`
}

func diagnosticViews(ds []model.FileDiagnostic) []diagnosticView {
	out := make([]diagnosticView, len(ds))
	for i, d := range ds {
		out[i] = diagnosticView{
			FilePID: string(d.FilePID), Path: d.DisplayPath, ItemPID: string(d.ItemPID),
			Origin: string(d.Origin), Code: string(d.Code), Severity: string(d.Severity),
			TagKey: d.TagKey, Detail: d.Detail, SeenAt: d.SeenAt,
			Source: string(d.Source), Provider: d.Provider,
			Writes: d.Writes, Strip: d.Strip.Values, StripAll: d.Strip.All,
		}
	}
	return out
}

// diagnosticCountView is the JSON shape for one summary bucket.
type diagnosticCountView struct {
	Origin   string `json:"origin"`
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Count    int    `json:"count"`
}

func diagnosticCountViews(counts []model.DiagnosticCount) []diagnosticCountView {
	out := make([]diagnosticCountView, len(counts))
	for i, c := range counts {
		out[i] = diagnosticCountView{
			Origin: string(c.Origin), Code: string(c.Code), Severity: string(c.Severity), Count: c.Count,
		}
	}
	return out
}
