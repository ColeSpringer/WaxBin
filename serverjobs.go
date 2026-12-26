package waxbin

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/colespringer/waxbin/enrich"
	"github.com/colespringer/waxbin/jobs"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/organize"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
)

// This file holds the server-run-job seam. A long-running mutating pass
// (scan/analyze/enrich/organize) starts asynchronously and its progress is
// followed through the job row. A server that holds the write lock runs the pass
// in its own process and stays fully available: the proxy dispatches a Start*
// here, returns the job PID, and the client tails the read-only job row. The
// server is never closed for one of these jobs, which is what keeps an embedding
// host such as WaxDeck serving while a CLI-submitted scan runs.

// jobFn is the body of a job, sharing the exact work between the synchronous
// facade method and its asynchronous Start* variant.
type jobFn = func(context.Context, *jobs.Handle) error

// startJob starts a job and returns its PID as soon as the job row exists, then
// keeps running it in the background under ctx (a server passes its own lifetime
// context, so the job outlives the client request), until ctx ends, Close begins, or
// CancelJob names it. A failure to even start the job (a scope already leased, or a
// create error) is returned synchronously.
func (l *Library) startJob(ctx context.Context, spec jobs.Spec, work jobFn) (model.PID, error) {
	if l.ReadOnly() {
		return "", waxerr.New(waxerr.CodeUnsupported, "waxbin.startJob", "a background job requires a read-write library")
	}
	type outcome struct {
		pid model.PID
		err error
	}
	ch := make(chan outcome, 1)
	// Track the goroutine so Close drains it: a shutdown must let the job finalize
	// against the still-open store rather than close it out from under the job. The
	// count and the closed check share jobsMu, so a start that loses the race to Close
	// is refused instead of running on after the drain.
	l.jobsMu.Lock()
	if l.jobsClosed {
		l.jobsMu.Unlock()
		return "", waxerr.New(waxerr.CodeUnsupported, "waxbin.startJob", "the library is closed")
	}
	l.jobsWG.Go(func() {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(l.life, cancel)()
		ran := false
		_, err := l.jobs.Run(ctx, spec, func(jctx context.Context, h *jobs.Handle) error {
			// The job row now exists: hand its PID back so the submit call can return
			// while the work runs on.
			ran = true
			ch <- outcome{pid: h.JobPID()}
			return work(jctx, h)
		})
		// Run returned without ever invoking fn: a lease conflict or a create error.
		if !ran {
			ch <- outcome{err: err}
		}
	})
	l.jobsMu.Unlock()
	res := <-ch
	return res.pid, res.err
}

// jsonResult marshals a job's result summary for storage on the job row. A marshal
// failure yields an empty result rather than failing the job, which has already
// done its work by the time the summary is recorded; the (near-impossible, since
// these are plain data structs) failure is logged so a silent empty summary is
// diagnosable rather than mysterious to a tailer.
func (l *Library) jsonResult(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		l.log.Warn("marshaling job result summary; tailer will see no summary", "err", err)
		return ""
	}
	return string(b)
}

// Job returns a job by public id, the read a client uses to tail a server-run job
// it submitted: progress and status while running, the terminal state, and the
// JSON Result summary once done. A job read as ended no longer holds its scope, so
// the next job in that scope can start at once.
func (l *Library) Job(ctx context.Context, pid model.PID) (*model.Job, error) {
	return l.store.JobByPID(ctx, pid)
}

// CancelJob cancels a job this library runs and returns without waiting for it to end; the
// caller follows the job row as it does for any job, which ends canceled on request (or
// done, when the work finished first) with what the job did so far as its result. A job
// that has ended needs nothing and returns nil. An unknown pid is CodeNotFound, a running
// job of another process is CodeConflict (interrupt it there), and a read-only library is
// CodeUnsupported.
//
// What a canceled job leaves is what a shutdown leaves: a scan, analyze or enrichment
// pass picks up where it stopped when it is run again, an organize keeps the moves it made
// (UndoOrganize takes them back), a kind change or root removal finishes when asked
// again, and a watch's scan stops for that tick while the watch carries on.
func (l *Library) CancelJob(ctx context.Context, pid model.PID) error {
	const op = "waxbin.CancelJob"
	if l.ReadOnly() {
		return waxerr.New(waxerr.CodeUnsupported, op, "canceling a job requires a read-write library")
	}
	if l.jobs.Cancel(pid) {
		return nil
	}
	job, err := l.store.JobByPID(ctx, pid)
	if err != nil {
		return err
	}
	if job.State != model.JobRunning {
		return nil
	}
	return waxerr.New(waxerr.CodeConflict, op, "job "+string(pid)+" runs in another process; interrupt it there")
}

// --- scan ---

// scanWork runs the scan across libs, accumulating into out, and records the summary as
// the job's result, the total over every library as a scan.Result at the top level, its
// pid changes there alone, and each library's counters under Runs. It is shared by the
// synchronous Scan and the asynchronous StartScan, so either job row says what the scan
// did, a scan that failed or was canceled partway too. A synchronous scan that was idle
// (scan.Result.Idle), as most watch ticks are, records none, the job table keeping every
// row; always records one whatever the scan found.
func (l *Library) scanWork(libs []*model.Library, req ScanRequest, out *ScanResult, always bool) jobFn {
	return func(ctx context.Context, h *jobs.Handle) (err error) {
		defer func() {
			if !always && err == nil && out.Total.Idle() {
				return
			}
			runs := make([]scan.Result, len(out.Runs))
			for i, r := range out.Runs {
				r.Converted, r.Absorbed, r.Created = nil, nil, nil
				runs[i] = r
			}
			h.SetResult(l.jsonResult(struct {
				scan.Result
				Runs []scan.Result
			}{out.Total, runs}))
		}()
		return l.scanLibraries(ctx, libs, req, out, func(p float64, msg string) error { return h.Heartbeat(ctx, p, msg) })
	}
}

// scanLibraries scans each library in turn, reporting progress through beat. A scan of
// one library names it at the top of out. The closing beat after the last library is
// only a message, so a failure to write it leaves the finished scan standing, as
// scan.Scan treats its own.
func (l *Library) scanLibraries(ctx context.Context, libs []*model.Library, req ScanRequest, out *ScanResult, beat func(float64, string) error) error {
	// One rebuild's run state spans its libraries, since a stamped file and the copy read
	// before it can sit in two roots.
	var adoption *scan.Adoption
	if req.AdoptStampedPIDs {
		adoption = &scan.Adoption{}
	}
	for i, lib := range libs {
		began := time.Now()
		r, err := l.scanner.Scan(ctx, scan.Request{
			Library: lib, SubPath: req.SubPath, Force: req.Force,
			AdoptStampedPIDs: req.AdoptStampedPIDs, Adoption: adoption, ForceReconcile: req.ForceReconcile,
			IgnoreLocks: req.IgnoreLocks, ReResolve: req.ReResolve,
		}, libraryBeat(i, len(libs), beat))
		// A library a cancel or failure cut short still says what its scan did.
		if r != nil {
			out.Runs = append(out.Runs, *r)
			addResult(&out.Total, r)
		}
		if err != nil {
			return err
		}
		if req.SubPath == "" && !r.RootUnreachable {
			l.stampScanned(lib.PID, began)
		}
		l.tellWatches(ctx, lib, req.SubPath, r, began)
	}
	if len(libs) == 1 {
		run := out.Runs[0]
		out.Total.LibraryPID, out.Total.LibraryName, out.Total.RootReason, out.Total.RootErr = run.LibraryPID, run.LibraryName, run.RootReason, run.RootErr
	}
	if len(libs) > 1 {
		if err := beat(1, "scanned "+strconv.Itoa(out.Total.FilesSeen)+" files in "+strconv.Itoa(len(libs))+" libraries"); err != nil {
			l.log.Warn("scan: closing heartbeat", "err", err)
		}
	}
	return nil
}

// scanSpan is when a scan began and ended.
type scanSpan struct{ began, ended time.Time }

// Scanned returns when the last whole scan of the library with pid that reached its root
// began and ended, whoever ran it through this Library, zero when none has since it was
// opened. A host running its own watch.Engine answers Engine.Scanned with it.
func (l *Library) Scanned(pid model.PID) (began, ended time.Time) {
	l.scannedMu.Lock()
	defer l.scannedMu.Unlock()
	span := l.scanned[pid]
	return span.began, span.ended
}

// stampScanned notes that a whole scan of the library with pid, begun at began, reached its
// root and ended now.
func (l *Library) stampScanned(pid model.PID, began time.Time) {
	l.scannedMu.Lock()
	defer l.scannedMu.Unlock()
	if l.scanned == nil {
		l.scanned = map[model.PID]scanSpan{}
	}
	l.scanned[pid] = scanSpan{began, time.Now()}
}

// libraryBeat maps library i of n's own progress onto its share of the whole run, so a
// multi-root scan's progress keeps rising from one root to the next, and names the root
// in its message.
func libraryBeat(i, n int, hb func(float64, string) error) scan.Heartbeat {
	return func(p float64, msg string) error {
		if n > 1 {
			msg += " (library " + strconv.Itoa(i+1) + " of " + strconv.Itoa(n) + ")"
		}
		return hb((float64(i)+p)/float64(n), msg)
	}
}

// ScanParams is what a scan's job row says it was asked to do (model.Job.Params), a
// ScanRequest as JSON: the library it walked, none for every one, the folder in it, and how.
// A scan of an absolute sub-path that named no library names the one it picked. A sub-path
// that is not UTF-8 reads back with U+FFFD for the bytes JSON cannot hold.
type ScanParams struct {
	LibraryPID       model.PID `json:"libraryPid,omitempty"`
	SubPath          string    `json:"subPath,omitempty"`
	Force            bool      `json:"force,omitempty"`
	AdoptStampedPIDs bool      `json:"adoptStampedPids,omitempty"`
	ForceReconcile   bool      `json:"forceReconcile,omitempty"`
	IgnoreLocks      bool      `json:"ignoreLocks,omitempty"`
	ReResolve        bool      `json:"reResolve,omitempty"`
}

// scanSpec names a scan's job, targeting the one library a scoped scan walks.
func scanSpec(req ScanRequest) jobs.Spec {
	spec := jobs.Spec{Kind: "scan", Scope: fsMutateScope, Params: ScanParams(req)}
	if req.LibraryPID != "" {
		spec.TargetType, spec.TargetPID = "library", req.LibraryPID
	}
	return spec
}

// resolveScan returns the libraries a scan request covers and the request, which then names
// the library an absolute sub-path picked: the one whose root holds it, when the request
// named none.
func (l *Library) resolveScan(ctx context.Context, req ScanRequest) ([]*model.Library, ScanRequest, error) {
	if req.LibraryPID == "" && filepath.IsAbs(req.SubPath) {
		all, err := l.store.Libraries(ctx)
		if err != nil {
			return nil, req, err
		}
		lib := libraryForRawPath(all, []byte(req.SubPath))
		if lib == nil {
			return nil, req, waxerr.New(waxerr.CodeInvalid, "Library.Scan",
				"sub-path is outside every library root (a sub-path is spelled under a root as registered)")
		}
		req.LibraryPID = lib.PID
	}
	libs, err := l.resolveLibraries(ctx, req.LibraryPID)
	return libs, req, err
}

// StartScan submits a scan as a background job and returns its PID immediately.
// The job runs to completion in this process; a client follows it through Job and
// reads the summary from the finished job's Result, which this form always records: the
// total over every library as a scan.Result at the top level, with the scan's pid changes,
// and each library's counters under Runs. The row's Params are Scan's.
func (l *Library) StartScan(ctx context.Context, req ScanRequest) (model.PID, error) {
	libs, req, err := l.resolveScan(ctx, req)
	if err != nil {
		return "", err
	}
	return l.startJob(ctx, scanSpec(req), l.scanWork(libs, req, &ScanResult{}, true))
}

// --- analyze ---

// analyzeWork runs the analyze pass into out. Shared by Analyze and StartAnalyze.
func (l *Library) analyzeWork(writeRG bool, out *AnalyzeResult) jobFn {
	return func(ctx context.Context, h *jobs.Handle) error {
		r, err := l.analyzer.Run(ctx, func(p float64, msg string) error { return h.Heartbeat(ctx, p, msg) })
		if r != nil {
			out.Result = *r
		}
		if err != nil {
			// A pass that stopped early, on a cancel most often, still brings album gain up
			// to date with the loudness it measured.
			if out.Result.LoudnessMeasured > 0 {
				if rerr := l.store.RefreshAlbumGain(context.WithoutCancel(ctx)); rerr != nil {
					l.log.Warn("analyze: refreshing album gain after the pass stopped", "err", rerr)
				}
			}
			return err
		}
		if err := l.store.RefreshAlbumGain(ctx); err != nil {
			return err
		}
		if writeRG {
			c, err := l.writeReplayGainTags(ctx)
			if err != nil {
				return err
			}
			out.Result.ReplayGainTagsWritten = c.written
			out.Result.ReplayGainTagsFailed = c.failed
			out.Result.ReplayGainTagsUnrepresented = c.unrepresented
		}
		return nil
	}
}

// StartAnalyze submits the analyze pass as a background job and returns its PID.
func (l *Library) StartAnalyze(ctx context.Context, opts AnalyzeOptions) (model.PID, error) {
	if err := l.fpcalcUsable("waxbin.StartAnalyze"); err != nil {
		return "", err
	}
	writeRG := l.opts.WriteReplayGainTags || opts.WriteReplayGainTags
	return l.startJob(ctx, jobs.Spec{Kind: "analyze", Scope: "analyze"}, func(jctx context.Context, h *jobs.Handle) error {
		out := &AnalyzeResult{}
		err := l.analyzeWork(writeRG, out)(jctx, h)
		h.SetResult(l.jsonResult(out.Result))
		return err
	})
}

// --- enrich ---

// enrichWork runs the enrichment pass into out. Shared by Enrich and StartEnrich,
// which resolve the scope (nil for a full pass) before taking the job lease so a
// bad scope never starts a job.
func (l *Library) enrichWork(opts EnrichOptions, scope *model.EnrichScope, out *EnrichResult) jobFn {
	return func(ctx context.Context, h *jobs.Handle) error {
		r, err := l.enricher.Run(ctx, enrich.RunOptions{Force: opts.Force, Limit: opts.Limit, ForcePhases: opts.ForcePhases,
			Phases: opts.Phases, Scope: scope, Exclude: l.enrichExclusion(opts.Exclude, scope)},
			func(p float64, msg string) error { return h.Heartbeat(ctx, p, msg) })
		if r != nil {
			out.Result = *r
		}
		if err != nil {
			return err
		}
		// After the pass, so it writes what this run filled along with anything still
		// owed within the run's reach: the scope for a scoped run, what a limited or
		// phase-listed run looked up, and everything for an unlimited full run. A
		// write-back failure is reported in the counts, not raised: the values are in the
		// catalog either way.
		if l.opts.WriteEnrichmentTags || opts.WriteTags {
			reach := scope
			if reach == nil && (opts.Limit > 0 || len(opts.Phases) > 0) {
				reach = r.Reach
			}
			c, werr := l.writeEnrichmentTags(ctx, reach)
			if werr != nil {
				return werr
			}
			out.Result.TagsWritten, out.Result.TagsFailed = c.written, c.failed
			out.Result.TagsUnrepresented, out.Result.TagsSkipped = c.unrepresented, c.skipped
			out.Result.TagsReadOnly, out.Result.IDsHeld = c.readOnly, c.idsHeld
		}
		return nil
	}
}

// enrichSpec names an enrichment's job, targeting the item or entity a scoped run
// names.
func enrichSpec(opts EnrichOptions) jobs.Spec {
	spec := jobs.Spec{Kind: "enrich", Scope: "enrich"}
	switch {
	case opts.ItemPID != "":
		spec.TargetType, spec.TargetPID = "item", opts.ItemPID
	case opts.EntityPID != "":
		spec.TargetType, spec.TargetPID = string(opts.EntityType), opts.EntityPID
	}
	return spec
}

// StartEnrich submits the enrichment pass as a background job and returns its PID.
// It refuses (before starting a job) when enrichment is not configured or the
// scoping options do not resolve, matching the synchronous Enrich.
func (l *Library) StartEnrich(ctx context.Context, opts EnrichOptions) (model.PID, error) {
	if !l.enricher.Enabled() {
		return "", waxerr.New(waxerr.CodeUnsupported, "waxbin.StartEnrich", enrichDisabledMessage)
	}
	scope, err := l.enrichScope(ctx, "waxbin.StartEnrich", opts)
	if err != nil {
		return "", err
	}
	// The job runs on after this returns, so it gets its own phase lists and rule.
	opts.Phases, opts.ForcePhases = slices.Clone(opts.Phases), slices.Clone(opts.ForcePhases)
	if opts.Exclude != nil {
		rule := *opts.Exclude
		opts.Exclude = &rule
	}
	return l.startJob(ctx, enrichSpec(opts), func(jctx context.Context, h *jobs.Handle) error {
		out := &EnrichResult{}
		err := l.enrichWork(opts, scope, out)(jctx, h)
		h.SetResult(l.jsonResult(out.Result))
		return err
	})
}

// --- organize ---

// RunOrganize submits an organize pass as a background job and returns its PID. The
// job plans across the managed libraries and executes the moves in this process, so
// a server stays available while it runs. opts overrides each library's configured
// profile as it does for PlanOrganize; a passed profile is checked and copied before
// the job starts, so the job never sees the caller's later changes. The client tails
// the job and reads the organize.Report summary from Result.
func (l *Library) RunOrganize(ctx context.Context, q query.Query, opts OrganizeOptions) (model.PID, error) {
	if err := checkOrganizeRun("waxbin.RunOrganize", opts); err != nil {
		return "", err
	}
	if opts.Profile != nil {
		p := opts.Profile.Clone()
		opts.Profile = &p
	}
	return l.startJob(ctx, jobs.Spec{Kind: "organize", Scope: fsMutateScope}, l.organizeWork(q, opts, new(*organize.RunResult)))
}

// Organize plans an organize pass and applies it at once under one "organize"-scoped job,
// the direct form of RunOrganize: the plan is made inside the job, so its moves need no
// second look. It returns the report with the resolved profile, as the job records it.
func (l *Library) Organize(ctx context.Context, q query.Query, opts OrganizeOptions) (*organize.RunResult, error) {
	if err := checkOrganizeRun("Library.Organize", opts); err != nil {
		return nil, err
	}
	var out *organize.RunResult
	_, err := l.jobs.Run(ctx, jobs.Spec{Kind: "organize", Scope: fsMutateScope}, l.organizeWork(q, opts, &out))
	return out, err
}

// UndoOrganize moves back what an organize job moved, under an "organize-undo" job whose
// own journal runs the other way, so an undo can be undone in turn. Each file goes from
// where it stands to where the job found it, its own sidecars with it, and the covers and
// other folder companions the job carried come back as its journal records them: a move
// goes back and a copy goes, while it still holds its original's bytes. Tags the organize
// wrote stay, and two albums it made one (ApplyOrganize) stay one. A file standing where the
// job found it already is in place; one moved again since, one the catalog no longer holds,
// one whose old place another file now holds and one gone from disk are held, and so is a
// move in a read-only library. The job must be a finished organize or undo with committed
// moves in its journal: CodeNotFound when there is no such job or nothing to undo,
// CodeInvalid for another kind of job and CodeConflict while it still runs, all before the
// undo's job starts. The job reads the journal again for its plan, as it finds it.
func (l *Library) UndoOrganize(ctx context.Context, jobPID model.PID) (*organize.Report, error) {
	if err := l.checkOrganizeUndo(ctx, jobPID); err != nil {
		return nil, err
	}
	var out *organize.RunResult
	_, err := l.jobs.Run(ctx, organizeUndoSpec(jobPID), l.organizeUndoWork(jobPID, &out))
	if out == nil {
		return nil, err
	}
	return &out.Report, err
}

// RunOrganizeUndo submits UndoOrganize as a background job and returns its PID, checking
// the job it undoes first. The client tails it and reads the organize.RunResult summary
// from Result, as for RunOrganize.
func (l *Library) RunOrganizeUndo(ctx context.Context, jobPID model.PID) (model.PID, error) {
	if err := l.checkOrganizeUndo(ctx, jobPID); err != nil {
		return "", err
	}
	return l.startJob(ctx, organizeUndoSpec(jobPID), l.organizeUndoWork(jobPID, new(*organize.RunResult)))
}

func organizeUndoSpec(jobPID model.PID) jobs.Spec {
	return jobs.Spec{Kind: "organize-undo", Scope: fsMutateScope, TargetType: "job", TargetPID: jobPID}
}

// checkOrganizeUndo checks that jobPID names a finished organize or undo whose journal
// holds a committed move to undo, asking only whether one exists.
func (l *Library) checkOrganizeUndo(ctx context.Context, jobPID model.PID) error {
	const op = "Library.UndoOrganize"
	job, err := l.store.JobByPID(ctx, jobPID)
	if err != nil {
		return err
	}
	switch {
	case job.Kind != "organize" && job.Kind != "organize-undo":
		return waxerr.New(waxerr.CodeInvalid, op, "job "+string(jobPID)+" is a "+job.Kind+", not an organize")
	case job.State == model.JobRunning:
		return waxerr.New(waxerr.CodeConflict, op, "job "+string(jobPID)+" is still running")
	}
	moved, err := l.store.OrganizeJobMoved(ctx, jobPID)
	if err != nil {
		return err
	}
	if !moved {
		return waxerr.New(waxerr.CodeNotFound, op,
			"job "+string(jobPID)+" has no committed moves to undo (its journal may have been pruned)")
	}
	return nil
}

// organizeUndoMoves checks the job again (checkOrganizeUndo) and reads its committed
// journal, inside the undo's job.
func (l *Library) organizeUndoMoves(ctx context.Context, jobPID model.PID) ([]model.OrganizeMove, error) {
	if err := l.checkOrganizeUndo(ctx, jobPID); err != nil {
		return nil, err
	}
	return l.store.OrganizeJournalByJob(ctx, jobPID)
}

// organizeUndoWork moves the files of jobPID back inside a job, leaving the run's result
// in out.
func (l *Library) organizeUndoWork(jobPID model.PID, out **organize.RunResult) jobFn {
	return func(jctx context.Context, h *jobs.Handle) error {
		moves, err := l.organizeUndoMoves(jctx, jobPID)
		if err != nil {
			return err
		}
		libs, err := l.store.Libraries(jctx)
		if err != nil {
			return err
		}
		plan := organize.UndoPlan(moves)
		for i := range plan.Actions {
			if a := &plan.Actions[i]; !a.Skip && readOnlyLibraryAt(libs, a.SrcBytes) != nil {
				a.Skip, a.Code, a.Reason = true, organize.HoldReadOnly, model.ReasonLibraryReadOnly
			}
		}
		if err := l.organizer.Hold(jctx, plan); err != nil {
			return err
		}
		rep, err := l.organizer.Execute(jctx, plan, h.JobPID(),
			func(p float64, msg string) error { return h.Heartbeat(jctx, p, msg) })
		if rep != nil {
			*out = &organize.RunResult{Report: *rep}
			h.SetResult(l.jsonResult(**out))
		}
		return err
	}
}

// OrganizeHistory pages the organize and undo runs whose journal holds a file move, the
// newest started first, with their moves counted by state: the job pids UndoOrganize takes.
// after is the previous page's Next, empty for the first page; a non-positive limit takes
// the default page size.
func (l *Library) OrganizeHistory(ctx context.Context, after model.PID, limit int) (model.OrganizeBatchPage, error) {
	return l.store.OrganizeHistory(ctx, after, limit)
}

// OrganizeBatchByJob reads one organize or undo run by its job, as OrganizeHistory lists
// it; CodeNotFound when the job moved no file (or its journal was pruned).
func (l *Library) OrganizeBatchByJob(ctx context.Context, jobPID model.PID) (*model.OrganizeBatch, error) {
	return l.store.OrganizeBatchByJob(ctx, jobPID)
}

// PruneOrganizeJournal deletes the organize journal's rows of every job whose moves have
// all settled and were made at least olderThan ago, keeping a running job's, and returns
// how many went. A pruned job can no longer be undone. A negative age is refused.
func (l *Library) PruneOrganizeJournal(ctx context.Context, olderThan time.Duration) (int, error) {
	if olderThan < 0 {
		return 0, waxerr.New(waxerr.CodeInvalid, "waxbin.PruneOrganizeJournal", "the age to prune past is negative")
	}
	return l.store.PruneOrganizeJournal(ctx, olderThan.Nanoseconds())
}

// checkOrganizeRun is checkOrganizeOptions for a verb that moves what it plans at once,
// which refuses a plan from the catalog alone.
func checkOrganizeRun(op string, opts OrganizeOptions) error {
	if opts.SkipDiskCheck {
		return waxerr.New(waxerr.CodeInvalid, op, "a plan made without the disk check is for a dry run; apply it with ApplyOrganize, which checks the disk")
	}
	return checkOrganizeOptions(op, opts)
}

// organizeWork plans across the managed libraries and executes the plan inside a job,
// leaving the run's result in out.
func (l *Library) organizeWork(q query.Query, opts OrganizeOptions, out **organize.RunResult) jobFn {
	return func(jctx context.Context, h *jobs.Handle) error {
		plan, err := l.PlanOrganize(jctx, q, opts)
		if err != nil {
			return err
		}
		rep, err := l.organizer.Execute(jctx, plan, h.JobPID(),
			func(p float64, msg string) error { return h.Heartbeat(jctx, p, msg) })
		if rep != nil {
			// Record the resolved profile alongside the report so a tailing client prints
			// the same profile name the direct path does, not a placeholder. A canceled run
			// records what it moved before the cancel.
			*out = &organize.RunResult{Profile: plan.Profile, Report: *rep}
			h.SetResult(l.jsonResult(**out))
		}
		return err
	}
}
