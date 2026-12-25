package main

import (
	"fmt"
	"strings"

	"github.com/colespringer/waxbin"
	"github.com/colespringer/waxbin/audit"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
	"github.com/spf13/cobra"
)

func newAuditCmd(g *globals) *cobra.Command {
	var (
		integrity bool
		checks    []string
		sample    int
	)
	// The valid-names list is generated from the model so it never drifts from the
	// checks the command actually accepts.
	names := make([]string, len(model.AuditChecks()))
	for i, c := range model.AuditChecks() {
		names[i] = string(c)
	}
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Report catalog quality and integrity problems",
		Long: "Runs quality checks over the catalog: duplicate/split entities, inconsistent " +
			"metadata, missing art/ReplayGain, unportable filenames, folders holding only " +
			"companion files (covers, booklets, logs) and no audio, " +
			"case-insensitive path conflicts, library roots that differ only by case, " +
			"invalid feeds, derived-data drift, header durations that disagree with the " +
			"decoded audio, the copies and other encodings items hold beside their primary " +
			"files, and the diagnostics recorded during scanning, analysis, and tag " +
			"write-back. " +
			"Corrupt-audio reporting comes in two halves. The free half reads what was already " +
			"recorded: the scan's parse flags truncation for MP3, FLAC, AIFF, MP4, and WAV and " +
			"missing audio for MP3, AAC, WavPack, Monkey's Audio, and Musepack, and the analyze " +
			"pass's decode flags damage inside the audio of every format it reads. A file " +
			"analyze has not read since it changed has only the parse's word, so a quiet run " +
			"is not a clean bill of health until analyze is current. --integrity adds a fresh " +
			"decode of every file not already reported plus an on-disk bitrot (content-hash) " +
			"pass, both of which re-read the files, and the walk of every library folder that " +
			"finds folders left holding only companion files. " +
			"--check <name> (repeatable) restricts the run; valid " +
			"names: " + strings.Join(names, ", ") + ". Exits non-zero when any error-severity " +
			"finding is reported.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			only := make([]model.AuditCheck, 0, len(checks))
			for _, c := range checks {
				ac := model.AuditCheck(c)
				if !ac.Valid() {
					// Without this, a typo'd check name matches nothing and the audit
					// silently "passes" with no issues found.
					return waxerr.New(waxerr.CodeInvalid, "audit", "unknown check: "+c)
				}
				only = append(only, ac)
			}
			lib, _, err := g.openRead(cmd)
			if err != nil {
				return err
			}
			defer lib.Close()

			rep, err := lib.Audit(ctx(cmd), waxbin.AuditOptions{
				Only: only, Integrity: integrity, Sample: sample,
			})
			if err != nil {
				return err
			}

			var verdict error
			if rep.Errors() > 0 {
				verdict = waxerr.New(waxerr.CodeInvalid, "audit",
					fmt.Sprintf("%d error-severity finding(s)", rep.Errors()))
			}
			if g.jsonOut {
				view := toAuditView(rep)
				view.Error = errText(verdict)
				if err := printJSON(cmd, view); err != nil {
					return err
				}
			} else {
				printAuditText(cmd, rep)
			}
			return verdict
		},
	}
	cmd.Flags().BoolVar(&integrity, "integrity", false, "also re-read every audio file for bitrot and corruption, and walk every library folder (slow)")
	cmd.Flags().StringArrayVar(&checks, "check", nil, "restrict to a specific check (repeatable)")
	cmd.Flags().IntVar(&sample, "sample", 0, "cap the sample size per check (0 = default)")
	return cmd
}

func printAuditText(cmd *cobra.Command, rep *audit.Report) {
	w := out(cmd)
	if len(rep.Findings) == 0 {
		fmt.Fprintln(w, "no issues found")
		return
	}
	for _, f := range rep.Findings {
		msg := f.Message
		if fix := auditFix(f); fix != "" {
			msg += "; " + fix
		}
		fmt.Fprintf(w, "[%s] %s: %s\n", f.Severity, f.Check, msg)
	}
	fmt.Fprintf(w, "\n%d finding(s): %d error, %d warn\n",
		len(rep.Findings), rep.Errors(), rep.Warnings())
	if rep.FilesChecked > 0 {
		fmt.Fprintf(w, "integrity: %d files checked\n", rep.FilesChecked)
	}
}

// auditFix names the command that mends a finding, "" for one no command does.
func auditFix(f model.AuditFinding) string {
	if f.More > 0 {
		return "" // a roll-up, whose findings name their own
	}
	switch f.Check {
	case model.CheckDuplicateArtist, model.CheckDuplicateGenre, model.CheckDuplicateAlbum, model.CheckDuplicateReleaseGroup:
		if f.Reason == string(model.ReasonSameAlbumName) {
			return "" // as for a split album, only its files join one for good, as the message says
		}
		return fmt.Sprintf("merge them with `waxbin merge %s %s`", f.MergeType, strings.Join(pidStrings(f.Entities), " "))
	case model.CheckMissingReplayGain:
		return "run `waxbin analyze`"
	case model.CheckDerivedData:
		return "repair it with `waxbin db verify --fix`"
	case model.CheckFileDiagnostic:
		if f.Reason == model.DiagnosticsNotDerived {
			return "run `waxbin scan --force`"
		}
	case model.CheckLibraryConflict:
		return "if they are one tree, drop one root with `waxbin library remove <pid>`, or start over with `waxbin db reset` and then `waxbin rebuild`"
	}
	return ""
}

type auditFindingView struct {
	Check     string            `json:"check"`
	Severity  string            `json:"severity"`
	Message   string            `json:"message"`
	Entities  []string          `json:"entities,omitempty"`
	Path      string            `json:"path,omitempty"`
	FilePID   string            `json:"filePid,omitempty"`
	HeaderMS  *int64            `json:"headerMs,omitempty"`
	DecodedMS *int64            `json:"decodedMs,omitempty"`
	MergeType string            `json:"mergeType,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	Members   []auditMemberView `json:"members,omitempty"`
	More      int               `json:"more,omitempty"`
	// Fix is the command that mends the finding, for one a command does.
	Fix string `json:"fix,omitempty"`
}

type auditMemberView struct {
	PID        string `json:"pid"`
	Name       string `json:"name"`
	TrackCount int    `json:"trackCount"`
}

type auditView struct {
	Findings     []auditFindingView `json:"findings"`
	Errors       int                `json:"errors"`
	Warnings     int                `json:"warnings"`
	FilesChecked int                `json:"filesChecked"`
	Error        string             `json:"error,omitempty"`
}

func toAuditView(rep *audit.Report) auditView {
	fs := make([]auditFindingView, 0, len(rep.Findings))
	for _, f := range rep.Findings {
		ents := make([]string, 0, len(f.Entities))
		for _, e := range f.Entities {
			ents = append(ents, string(e))
		}
		v := auditFindingView{
			Check:     string(f.Check),
			Severity:  string(f.Severity),
			Message:   f.Message,
			Entities:  ents,
			Path:      f.Path,
			FilePID:   string(f.FilePID),
			MergeType: string(f.MergeType),
			Reason:    f.Reason,
			More:      f.More,
			Fix:       auditFix(f),
		}
		for _, m := range f.Members {
			v.Members = append(v.Members, auditMemberView{string(m.PID), m.Name, m.TrackCount})
		}
		// A mismatch always has a header length, and its decoded length may be zero.
		if f.HeaderMS > 0 {
			v.HeaderMS, v.DecodedMS = &f.HeaderMS, &f.DecodedMS
		}
		fs = append(fs, v)
	}
	return auditView{Findings: fs, Errors: rep.Errors(), Warnings: rep.Warnings(), FilesChecked: rep.FilesChecked}
}
