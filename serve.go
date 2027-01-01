package waxbin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/colespringer/waxbin/config"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/proxy"
	"github.com/colespringer/waxbin/query"
	"github.com/colespringer/waxbin/read"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
)

// The Library satisfies the proxy server's maintenance hook. Asserted here so a
// signature drift is a compile error at the wiring seam.
var _ proxy.Maintainer = (*Library)(nil)

// Serve runs the local control server: it listens on the unix socket at
// socketPath and dispatches proxied catalog mutations (and the reads a mutating
// CLI command needs for its confirmation output) to this Library, plus the
// maintenance-mode hand-off. It blocks until ctx is canceled, then returns nil.
//
// The socket is created owner-only (0600 on Unix; on Windows it inherits its
// directory's DACL): the endpoint drives admin mutations, so a broader mode would
// let any local user issue unauthenticated writes. socketPath should match the
// Options.IPCSocket advertised beside the lockfile so a CLI can discover it.
// Serve refuses on a read-only library.
func (l *Library) Serve(ctx context.Context, socketPath string) error {
	const op = "waxbin.Serve"
	if l.ReadOnly() {
		return waxerr.New(waxerr.CodeUnsupported, op, "serve requires a read-write library")
	}
	if strings.TrimSpace(socketPath) == "" {
		return waxerr.New(waxerr.CodeInvalid, op, "no socket path")
	}
	ln, err := proxy.Listen(socketPath)
	if err != nil {
		return err
	}
	srv := proxy.NewServer(l.proxyHandlers(), l, l.log)
	return srv.Serve(ctx, ln)
}

// BeginMaintenance suspends the Library and releases the write lock so a foreground
// process can take it. It implements proxy.Maintainer; the Library object is kept
// so EndMaintenance can restore it in place.
//
// It refuses while a background job is running: server-run scan/analyze/enrich/
// organize passes run in this process, and closing the store out from under one
// would abort it partway. The foreground caller gets a CodeConflict and should
// retry once the job completes. Unlike Close, it suspends (keeping in-process change
// subscribers alive) so an embedder's subscription survives the hand-off.
func (l *Library) BeginMaintenance(ctx context.Context) error {
	// A reopen still owing its hook is finished first, so the host hears each OnReopen
	// before the next OnSuspend.
	l.reopenMu.Lock()
	err := l.finishReopenLocked(ctx)
	l.reopenMu.Unlock()
	if err != nil {
		return err
	}
	// A job's end the catalog refused may land now, so the job no longer reads running.
	l.jobs.Flush(ctx)
	if err := l.refuseRunningJob(ctx); err != nil {
		return err
	}
	if l.opts.OnSuspend != nil {
		// Read before the hook, so a refusal after it still has a head to hand back.
		head, err := l.store.LatestChangeSeq(ctx)
		if err != nil {
			return err
		}
		l.opts.OnSuspend(ctx)
		// A job the host started while its hook ran would be aborted by the suspend, and
		// the hook may have canceled ctx. Either way the hand-off is refused and nothing
		// will reopen, so the host hears it can resume.
		if err := l.refuseRunningJob(ctx); err != nil {
			if l.opts.OnReopen != nil {
				l.opts.OnReopen(context.WithoutCancel(ctx), ReopenEvent{Seq: head})
			}
			return err
		}
	}
	l.log.Info("entering maintenance mode: releasing the write lock")
	// Flush buffered playback like Close does, then suspend (preserving subscribers).
	if l.playback != nil && !l.ReadOnly() {
		_ = l.playback.Flush(context.Background())
	}
	err = l.store.Suspend()
	// The cached podcast library id is dropped after the store closes, so no download
	// can cache the old id again before the reopen.
	if l.podcasts != nil {
		l.podcasts.ForgetLibrary()
	}
	if err != nil {
		// A failed teardown still leaves the store closed, and no hand-off follows to
		// reopen it, so it reopens here, which also answers OnSuspend.
		if rerr := l.Reopen(context.WithoutCancel(ctx)); rerr != nil {
			return errors.Join(err, rerr)
		}
	}
	return err
}

// refuseRunningJob is CodeConflict while a background job runs, since a hand-off would
// close the store under it.
func (l *Library) refuseRunningJob(ctx context.Context) error {
	running, err := l.store.HasRunningJob(ctx)
	if err != nil {
		return err
	}
	if running {
		return waxerr.New(waxerr.CodeConflict, "waxbin.BeginMaintenance",
			"a background job is running; retry after it completes")
	}
	return nil
}

// EndMaintenance reopens the Library after a maintenance hand-off. It implements
// proxy.Maintainer.
func (l *Library) EndMaintenance(ctx context.Context) error {
	if err := l.Reopen(ctx); err != nil {
		l.log.Error("leaving maintenance mode: reopen failed", "err", err)
		return err
	}
	l.log.Info("left maintenance mode: reacquired the write lock")
	return nil
}

// Reopen restores a Library that was suspended for a maintenance-mode hand-off. It
// reopens the store in place (every subsystem keeps its store handle), re-ensures the
// configured roots and the podcast library, mirroring a read-write Open, appends the model.ChangeCatalog row
// when the catalog was replaced, and runs Options.OnReopen. When a step after the
// store reopened fails, the next Reopen, or the next BeginMaintenance, finishes the
// rest. It refuses on a read-only library.
func (l *Library) Reopen(ctx context.Context) error {
	if l.ReadOnly() {
		return waxerr.New(waxerr.CodeUnsupported, "waxbin.Reopen", "reopen requires a read-write library")
	}
	l.reopenMu.Lock()
	defer l.reopenMu.Unlock()
	res, err := l.store.Reopen(ctx)
	if err != nil {
		return err
	}
	if res.Reopened {
		l.reopenOwed = true
		l.reopenReplaced = l.reopenReplaced || res.Replaced
	}
	return l.finishReopenLocked(ctx)
}

// finishReopenLocked runs the steps a reopen owes once its store is open, leaving them
// owed when one fails. The caller holds reopenMu.
func (l *Library) finishReopenLocked(ctx context.Context) error {
	if !l.reopenOwed {
		return nil
	}
	if err := l.ensureRoots(ctx); err != nil {
		return err
	}
	// A restore can bring in a catalog with no podcast library.
	l.ensurePodcastLibrary(ctx)
	l.warnUnknownProfiles(ctx)
	l.completeCutOffWork(ctx)
	var seq int64
	var err error
	if l.reopenReplaced {
		seq, err = l.store.NoteReopened(ctx)
	} else {
		seq, err = l.store.LatestChangeSeq(ctx)
	}
	if err != nil {
		return err
	}
	ev := ReopenEvent{Seq: seq, Replaced: l.reopenReplaced}
	l.reopenOwed, l.reopenReplaced = false, false
	if l.opts.OnReopen != nil {
		l.opts.OnReopen(ctx, ev)
	}
	return nil
}

// ReadLockOwner reads the write-owner record beside a catalog's lockfile without
// opening the catalog. It is how a CLI discovers whether a server is running and
// on which socket, before deciding to proxy a mutation. It returns an error when
// the record is absent or unreadable (no live owner).
func ReadLockOwner(dbPath string) (sqlite.OwnerInfo, error) {
	return sqlite.ReadOwnerInfo(dbPath + ".waxlock")
}

// wireLock parses a lock instruction off a frame, at the boundary the way an art role
// is parsed, so a bad frame never reaches the store. The store refuses the same value,
// but only after the request has travelled; this is the one place the wire vocabulary is
// spelled out for a client to read in the refusal.
func wireLock(op, lock string) (model.LockChange, error) {
	c, ok := model.ParseLockChange(lock)
	if !ok {
		return "", waxerr.New(waxerr.CodeInvalid, op,
			"unknown lock instruction: "+lock+` (want "", lock, or unlock)`)
	}
	return c, nil
}

// lockOptions is what a lock frame names as whose the lock is, a person's where it names nobody.
func lockOptions(by *proxy.LockHolder) LockOptions {
	if by == nil {
		return LockOptions{}
	}
	return LockOptions{By: *by.Attribution()}
}

// writeBackResponse folds a mutation's outcome into a proxy response. A *WriteBackError
// is a result rather than a transport error: the catalog change committed and only the
// on-disk tags did not follow, so the failures travel in the response and the client
// rebuilds the same typed error the local path raises. Any other error is a real failure
// and goes back as one.
//
// build receives the failures to carry, nil on a clean run, so each method spells its own
// result shape once instead of once per outcome. It is the single place that decision is
// made, which is what keeps a partial on-disk sync from reading as a failed call at one
// method and a clean one at the next.
func writeBackResponse[T any](err error, build func([]proxy.WriteBackFailure) T) (any, error) {
	if wbErr, ok := errors.AsType[*WriteBackError](err); ok {
		return build(toProxyFailures(wbErr.Failures)), nil
	}
	if err != nil {
		return nil, err
	}
	return build(nil), nil
}

// proxyHandlers builds the map of method names to handlers the proxy server
// dispatches. Each handler unmarshals its params, calls the matching Library
// operation, and returns a value to marshal into the response. Handlers run
// concurrently across connections; the Library is safe for concurrent use.
func (l *Library) proxyHandlers() map[string]proxy.Handler {
	return map[string]proxy.Handler{
		proxy.MethodEditFields: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.EditFieldsParams](raw)
			if err != nil {
				return nil, err
			}
			lock, lockErr := wireLock("serve.edit_fields", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			kept, editErr := l.editFields(ctx, model.PID(p.ItemPID), p.Edits,
				EditOptions{
					WriteBack: p.WriteBack, Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force,
					Source: model.ProvenanceSource(p.Source), Provider: p.Provider, Album: p.Album.Target(), ArtistIDs: p.ArtistIDs,
				})
			return writeBackResponse(editErr, func(f []proxy.WriteBackFailure) proxy.EditFieldsResult {
				return proxy.EditFieldsResult{WriteBackFailures: f, KeptIDs: proxy.NewKeptArtistIDs(kept)}
			})
		},
		proxy.MethodEditManyFields: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.EditManyFieldsParams](raw)
			if err != nil {
				return nil, err
			}
			pids := make([]model.PID, len(p.ItemPIDs))
			for i, s := range p.ItemPIDs {
				pids[i] = model.PID(s)
			}
			lock, lockErr := wireLock("serve.edit_many_fields", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			res, err := l.EditManyFields(ctx, pids, p.Edits,
				EditOptions{
					WriteBack: p.WriteBack, Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force, SkipLocked: p.SkipLocked,
					Source: model.ProvenanceSource(p.Source), Provider: p.Provider, Album: p.Album.Target(), ArtistIDs: p.ArtistIDs,
				})
			if err != nil {
				return nil, err
			}
			return toProxyBatchResult(res), nil
		},
		proxy.MethodEditBatch: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.EditBatchParams](raw)
			if err != nil {
				return nil, err
			}
			edits := make([]model.ItemFieldEdit, len(p.Items))
			for i, it := range p.Items {
				edits[i] = model.ItemFieldEdit{ItemPID: model.PID(it.ItemPID), Fields: it.Fields, Album: it.Album.Target(), ArtistIDs: it.ArtistIDs}
			}
			lock, lockErr := wireLock("serve.edit_batch", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			res, err := l.EditItemsFields(ctx, edits,
				EditOptions{
					WriteBack: p.WriteBack, Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force, SkipLocked: p.SkipLocked,
					Source: model.ProvenanceSource(p.Source), Provider: p.Provider,
				})
			if err != nil {
				return nil, err
			}
			return toProxyBatchResult(res), nil
		},
		proxy.MethodSetCredits: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetCreditsParams](raw)
			if err != nil {
				return nil, err
			}
			lock, lockErr := wireLock("serve.set_credits", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			stored, skipped, editErr := l.SetCredits(ctx, model.PID(p.ItemPID), model.ContributorRole(p.Role), p.Names,
				CreditEditOptions{
					WriteBack: p.WriteBack, Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force, SkipLocked: p.SkipLocked,
					Source: model.ProvenanceSource(p.Source), Provider: p.Provider,
				})
			return writeBackResponse(editErr, func(f []proxy.WriteBackFailure) proxy.SetCreditsResult {
				return proxy.SetCreditsResult{Stored: stored, Skipped: skipped, WriteBackFailures: f}
			})
		},
		proxy.MethodSetCreditsBatch: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetCreditsBatchParams](raw)
			if err != nil {
				return nil, err
			}
			edits := make([]model.ItemCreditEdit, len(p.Items))
			for i, it := range p.Items {
				edits[i] = model.ItemCreditEdit{
					ItemPID: model.PID(it.ItemPID), Role: model.ContributorRole(it.Role), Names: it.Names,
				}
			}
			lock, lockErr := wireLock("serve.set_credits_batch", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			res, err := l.SetCreditsBatch(ctx, edits,
				CreditEditOptions{
					WriteBack: p.WriteBack, Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force, SkipLocked: p.SkipLocked,
					Source: model.ProvenanceSource(p.Source), Provider: p.Provider,
				})
			if err != nil {
				return nil, err
			}
			return toProxyCreditBatchResult(res), nil
		},
		proxy.MethodSetLyrics: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetLyricsParams](raw)
			if err != nil {
				return nil, err
			}
			lock, lockErr := wireLock("serve.set_lyrics", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			return nil, l.SetLyrics(ctx, model.PID(p.ItemPID), p.Lyrics, lock.By(p.LockBy.Attribution()), p.Force)
		},
		proxy.MethodSetTrim: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetTrimParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.SetTrim(ctx, model.PID(p.ItemPID), p.StartMS, p.EndMS)
		},
		proxy.MethodSetChapters: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetChaptersParams](raw)
			if err != nil {
				return nil, err
			}
			lock, lockErr := wireLock("serve.set_chapters", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			return nil, l.SetChapters(ctx, model.PID(p.ItemPID), p.Chapters, lock.By(p.LockBy.Attribution()), p.Force)
		},
		proxy.MethodSetItemArt: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetItemArtParams](raw)
			if err != nil {
				return nil, err
			}
			// The wire carries a string; parse at the boundary ("" = front) so an
			// unknown role rejects here rather than minting an unreachable slot.
			role, ok := model.ParseArtRole(p.Role)
			if !ok {
				return nil, waxerr.New(waxerr.CodeInvalid, "serve.set_item_art", "unknown art role: "+p.Role)
			}
			lock, lockErr := wireLock("serve.set_item_art", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			artErr := l.SetItemArt(ctx, model.PID(p.ItemPID), role, p.Data, ArtEditOptions{
				WriteBack: p.WriteBack, Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force,
				Source: model.ProvenanceSource(p.Source), Provider: p.Provider, SourceURL: p.SourceURL,
				Format: p.Format,
			})
			return writeBackResponse(artErr, func(f []proxy.WriteBackFailure) proxy.SetItemArtResult {
				return proxy.SetItemArtResult{WriteBackFailures: f}
			})
		},
		proxy.MethodSetEntityArt: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetEntityArtParams](raw)
			if err != nil {
				return nil, err
			}
			role, ok := model.ParseArtRole(p.Role)
			if !ok {
				return nil, waxerr.New(waxerr.CodeInvalid, "serve.set_entity_art", "unknown art role: "+p.Role)
			}
			lock, lockErr := wireLock("serve.set_entity_art", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			artErr := l.SetEntityArt(ctx, model.ArtEntity(p.EntityType), model.PID(p.EntityPID), role, p.Data, ArtEditOptions{
				WriteBack: p.WriteBack, Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force,
				Source: model.ProvenanceSource(p.Source), Provider: p.Provider, SourceURL: p.SourceURL,
				Format: p.Format,
			})
			return writeBackResponse(artErr, func(f []proxy.WriteBackFailure) proxy.SetEntityArtResult {
				return proxy.SetEntityArtResult{WriteBackFailures: f}
			})
		},
		proxy.MethodSetArtLock: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetArtLockParams](raw)
			if err != nil {
				return nil, err
			}
			// The front cover has no role name of its own here: an omitted role means
			// front, and spelling it out is refused rather than aliased, so a client
			// cannot end up believing the front has a lock separate from the entity's.
			if p.Role == string(model.ArtRoleFront) {
				return nil, waxerr.New(waxerr.CodeInvalid, "serve.set_art_lock",
					`the front cover's lock is the entity's own: omit role instead of sending "front"`)
			}
			role, ok := model.ParseArtRole(p.Role)
			if !ok {
				return nil, waxerr.New(waxerr.CodeInvalid, "serve.set_art_lock", "unknown art role: "+p.Role)
			}
			change, err := l.SetArtLock(ctx, model.ArtEntity(p.EntityType), model.PID(p.EntityPID), role, p.Lock, lockOptions(p.By))
			if err != nil {
				return nil, err
			}
			return proxy.SetArtLockResult{Changed: change.Changed, StillLocked: change.StillLocked}, nil
		},
		proxy.MethodSetArtPlaceholder: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetArtPlaceholderParams](raw)
			if err != nil {
				return nil, err
			}
			changed, err := l.SetArtPlaceholder(ctx, p.Hash, p.Placeholder)
			if err != nil {
				return nil, err
			}
			return proxy.SetArtPlaceholderResult{Changed: changed}, nil
		},
		proxy.MethodEditEntity: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.EditEntityParams](raw)
			if err != nil {
				return nil, err
			}
			lock, lockErr := wireLock("serve.edit_entity", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			rep, editErr := l.EditEntity(ctx, model.MergeEntity(p.EntityType), model.PID(p.EntityPID), p.Edits,
				EntityEditOptions{
					WriteBack: p.WriteBack, Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force,
					Source: model.ProvenanceSource(p.Source), Provider: p.Provider, FoundIDs: p.FoundIDs,
				})
			out := proxy.EditEntityResult{}
			if rep != nil {
				out.MergedInto, out.Merges = string(rep.MergedInto), mergesToWire(rep.Merges)
				out.MovedAlbums, out.StripsOwed, out.ValuesOwed, out.Written = pidStrings(rep.MovedAlbums), rep.StripsOwed, rep.ValuesOwed, rep.Written
			}
			return writeBackResponse(editErr, func(f []proxy.WriteBackFailure) proxy.EditEntityResult {
				out.WriteBackFailures = f
				return out
			})
		},
		proxy.MethodRenameEntity: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.RenameEntityParams](raw)
			if err != nil {
				return nil, err
			}
			lock, lockErr := wireLock("serve.rename_entity", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			rep, renameErr := l.RenameEntity(ctx, model.MergeEntity(p.EntityType), model.PID(p.EntityPID), p.Fields,
				RenameOptions{
					WriteBack: p.WriteBack, Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force,
					Source: model.ProvenanceSource(p.Source), Provider: p.Provider,
				})
			out := proxy.RenameEntityResult{}
			if rep != nil {
				out = proxy.RenameEntityResult{
					Outcome: string(rep.Outcome), MergedInto: string(rep.MergedInto),
					Merges: mergesToWire(rep.Merges), MovedAlbums: pidStrings(rep.MovedAlbums),
					Members: rep.Members, Credits: rep.Credits,
				}
			}
			return writeBackResponse(renameErr, func(f []proxy.WriteBackFailure) proxy.RenameEntityResult {
				out.WriteBackFailures = f
				return out
			})
		},
		proxy.MethodDetach: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.DetachParams](raw)
			if err != nil {
				return nil, err
			}
			rep, detachErr := l.Detach(ctx, model.PID(p.ItemPID), DetachOptions{WriteBack: p.WriteBack})
			return writeBackResponse(detachErr, func(f []proxy.WriteBackFailure) proxy.DetachResult {
				return detachResult(rep, f)
			})
		},
		proxy.MethodPayOwed: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PayOwedParams](raw)
			if err != nil {
				return nil, err
			}
			pids := make([]model.PID, len(p.ItemPIDs))
			for i, s := range p.ItemPIDs {
				pids[i] = model.PID(s)
			}
			rep, err := l.PayOwed(ctx, pids)
			if err != nil {
				return nil, err
			}
			out := proxy.PayOwedResult{Files: make([]proxy.PaidFile, len(rep.Files))}
			for i, f := range rep.Files {
				out.Files[i] = proxy.PaidFile{FilePID: string(f.FilePID), Path: f.Path, Paid: f.Paid}
				for _, u := range f.Unpaid {
					out.Files[i].Unpaid = append(out.Files[i].Unpaid, proxy.UnpaidKey{Key: u.Key, Lost: u.Lost, Reason: u.Reason, Code: string(u.Code)})
				}
			}
			return out, nil
		},
		proxy.MethodSetAcquisition: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetAcquisitionParams](raw)
			if err != nil {
				return nil, err
			}
			lock, lockErr := wireLock("serve.set_acquisition", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			setErr := l.SetAcquisition(ctx, model.PID(p.ItemPID), model.AcquisitionInput{
				SourceType: model.SourceType(p.SourceType), SourceURL: p.SourceURL,
				SourceID: p.SourceID, Provider: p.Provider, ProviderVersion: p.ProviderVersion,
				AcquiredAt: p.AcquiredAt, OptionsJSON: p.OptionsJSON,
			}, AcquisitionEditOptions{Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force, WriteBack: p.WriteBack})
			return writeBackResponse(setErr, func(f []proxy.WriteBackFailure) proxy.AcquisitionResult {
				return proxy.AcquisitionResult{WriteBackFailures: f}
			})
		},
		proxy.MethodClearAcquisition: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.ClearAcquisitionParams](raw)
			if err != nil {
				return nil, err
			}
			lock, lockErr := wireLock("serve.clear_acquisition", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			clearErr := l.ClearAcquisition(ctx, model.PID(p.ItemPID),
				AcquisitionEditOptions{Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force, WriteBack: p.WriteBack})
			return writeBackResponse(clearErr, func(f []proxy.WriteBackFailure) proxy.AcquisitionResult {
				return proxy.AcquisitionResult{WriteBackFailures: f}
			})
		},
		proxy.MethodSetTags: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetTagsParams](raw)
			if err != nil {
				return nil, err
			}
			lock, lockErr := wireLock("serve.set_tags", p.Lock)
			if lockErr != nil {
				return nil, lockErr
			}
			edits := make([]model.TagEdit, len(p.Edits))
			for i, e := range p.Edits {
				edits[i] = model.TagEdit{Key: e.Key, Values: e.Values}
			}
			res, setErr := l.SetItemTags(ctx, model.PID(p.ItemPID), edits, TagEditOptions{
				WriteBack: p.WriteBack, Lock: lock, LockBy: p.LockBy.Attribution(), Force: p.Force,
				Source: model.ProvenanceSource(p.Source), Provider: p.Provider,
			})
			return writeBackResponse(setErr, func(f []proxy.WriteBackFailure) proxy.SetTagsResult {
				tags := make([]proxy.StoredTag, len(res.Tags))
				for i, t := range res.Tags {
					tags[i] = proxy.StoredTag{Key: t.Key, Stored: t.Stored}
				}
				return proxy.SetTagsResult{Tags: tags, Written: res.Written, WriteBackFailures: f}
			})
		},
		proxy.MethodLock: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.LockParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.Lock(ctx, model.PID(p.ItemPID), lockOptions(p.By), p.Fields...)
		},
		proxy.MethodUnlock: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.FieldsParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.Unlock(ctx, model.PID(p.ItemPID), p.Fields...)
		},
		proxy.MethodLockEntity: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.LockEntityParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.LockEntity(ctx, model.MergeEntity(p.EntityType), model.PID(p.EntityPID), lockOptions(p.By), p.Fields...)
		},
		proxy.MethodUnlockEntity: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.EntityFieldsParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.UnlockEntity(ctx, model.MergeEntity(p.EntityType), model.PID(p.EntityPID), p.Fields...)
		},
		proxy.MethodCreateUser: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.CreateUserParams](raw)
			if err != nil {
				return nil, err
			}
			return l.CreateUser(ctx, p.Name)
		},
		proxy.MethodUsers: func(ctx context.Context, _ json.RawMessage) (any, error) {
			return l.Users(ctx)
		},
		proxy.MethodMerge: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.MergeParams](raw)
			if err != nil {
				return nil, err
			}
			losers := make([]model.PID, len(p.Losers))
			for i, s := range p.Losers {
				losers[i] = model.PID(s)
			}
			return l.MergeMany(ctx, model.MergeEntity(p.EntityType), model.PID(p.Survivor), losers)
		},
		proxy.MethodUnfoldEntity: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.UnfoldEntityParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.UnfoldEntity(ctx, model.MergeEntity(p.EntityType), p.Keys...)
		},
		proxy.MethodMarkMissing: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.MarkMissingParams](raw)
			if err != nil {
				return nil, err
			}
			outcome, err := l.MarkMissing(ctx, model.PID(p.ItemPID), MarkMissingOptions{Force: p.Force})
			if err != nil {
				return nil, err
			}
			return proxy.MarkMissingResult{Outcome: string(outcome)}, nil
		},
		// The four star/rating methods answer with PlayStateChangeResult rather than a
		// bare ok, so a proxied caller learns the same "did this change anything" the
		// local call returns. A failure still returns a nil payload with the error.
		proxy.MethodSetRating: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.RatingParams](raw)
			if err != nil {
				return nil, err
			}
			changed, err := l.playback.SetRating(ctx, model.PID(p.UserPID), model.PID(p.ItemPID), p.Rating, proxy.AsOf(p.AsOfNS))
			if err != nil {
				return nil, err
			}
			return proxy.PlayStateChangeResult{Changed: changed}, nil
		},
		proxy.MethodSetStar: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.StarParams](raw)
			if err != nil {
				return nil, err
			}
			changed, err := l.playback.SetStar(ctx, model.PID(p.UserPID), model.PID(p.ItemPID), p.Starred, proxy.AsOf(p.AsOfNS))
			if err != nil {
				return nil, err
			}
			return proxy.PlayStateChangeResult{Changed: changed}, nil
		},
		// Entity star/rating go through the facade, not l.playback: an entity star is a
		// catalog-entity concept with no buffering service in front of it.
		proxy.MethodSetEntityStar: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.EntityStarParams](raw)
			if err != nil {
				return nil, err
			}
			changed, err := l.SetEntityStar(ctx, model.PID(p.UserPID), model.MergeEntity(p.Kind), model.PID(p.EntityPID), p.Starred, proxy.AsOf(p.AsOfNS))
			if err != nil {
				return nil, err
			}
			return proxy.PlayStateChangeResult{Changed: changed}, nil
		},
		proxy.MethodSetEntityRating: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.EntityRatingParams](raw)
			if err != nil {
				return nil, err
			}
			changed, err := l.SetEntityRating(ctx, model.PID(p.UserPID), model.MergeEntity(p.Kind), model.PID(p.EntityPID), p.Rating, proxy.AsOf(p.AsOfNS))
			if err != nil {
				return nil, err
			}
			return proxy.PlayStateChangeResult{Changed: changed}, nil
		},
		proxy.MethodMarkPlayed: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlayedParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.playback.MarkPlayed(ctx, model.PID(p.UserPID), model.PID(p.ItemPID), p.Finished, proxy.AsOf(p.AsOfNS))
		},
		proxy.MethodSetPlayed: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetPlayedParams](raw)
			if err != nil {
				return nil, err
			}
			changed, err := l.playback.SetPlayed(ctx, model.PID(p.UserPID), model.PID(p.ItemPID),
				p.Played, p.Finished, p.PlayCount, proxy.AsOf(p.AsOfNS))
			if err != nil {
				return nil, err
			}
			return proxy.PlayStateChangeResult{Changed: changed}, nil
		},
		proxy.MethodSetProgress: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.ProgressParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.playback.Checkpoint(ctx, model.PID(p.UserPID), model.PID(p.ItemPID), p.PositionMS, proxy.AsOf(p.AsOfNS))
		},
		proxy.MethodRecordSession: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.RecordSessionParams](raw)
			if err != nil {
				return nil, err
			}
			pid, err := l.playback.RecordSession(ctx, model.PID(p.UserPID), model.PID(p.ItemPID), p.Client, p.StartedAtNS, p.EndedAtNS, p.MsPlayed)
			if err != nil {
				return nil, err
			}
			return proxy.RecordSessionResult{SessionPID: string(pid)}, nil
		},
		proxy.MethodPlayState: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.StateParams](raw)
			if err != nil {
				return nil, err
			}
			return l.playback.State(ctx, model.PID(p.UserPID), model.PID(p.ItemPID))
		},
		proxy.MethodProvenance: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.ItemParams](raw)
			if err != nil {
				return nil, err
			}
			return l.Provenance(ctx, model.PID(p.ItemPID))
		},
		proxy.MethodPlaylistCreate: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlaylistCreateParams](raw)
			if err != nil {
				return nil, err
			}
			owner, vis := model.PID(p.OwnerPID), model.PlaylistVisibility(p.Visibility)
			if len(p.Rule) == 0 {
				pid, err := l.playlists.CreateStatic(ctx, p.Name, p.Description, owner, vis)
				if err != nil {
					return nil, err
				}
				return proxy.PlaylistCreateResult{PlaylistPID: string(pid)}, nil
			}
			q, err := query.ParseRule(p.Rule)
			if err != nil {
				return nil, err
			}
			pid, err := l.playlists.CreateSmart(ctx, p.Name, p.Description, owner, vis, q)
			if err != nil {
				return nil, err
			}
			return proxy.PlaylistCreateResult{PlaylistPID: string(pid)}, nil
		},
		proxy.MethodPlaylistDelete: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlaylistDeleteParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.playlists.Delete(ctx, model.PID(p.PlaylistPID))
		},
		proxy.MethodPlaylistRename: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlaylistRenameParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.playlists.Rename(ctx, model.PID(p.PlaylistPID), p.Name)
		},
		proxy.MethodPlaylistSetDescription: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlaylistSetDescriptionParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.playlists.SetDescription(ctx, model.PID(p.PlaylistPID), p.Description)
		},
		proxy.MethodPlaylistImport: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlaylistImportParams](raw)
			if err != nil {
				return nil, err
			}
			res, err := l.playlists.ImportM3U8(ctx, p.Name, p.Description, model.PID(p.OwnerPID),
				model.PlaylistVisibility(p.Visibility), bytes.NewReader(p.Document))
			if err != nil {
				return nil, err
			}
			return proxy.PlaylistImportResult{
				PlaylistPID: string(res.PlaylistPID), Matched: res.Matched, Merged: res.Merged,
				Unmatched: res.Unmatched, UnmatchedPaths: res.UnmatchedPaths,
			}, nil
		},
		proxy.MethodPlaylistAdd: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlaylistAddParams](raw)
			if err != nil {
				return nil, err
			}
			items := make([]model.PID, len(p.ItemPIDs))
			for i, s := range p.ItemPIDs {
				items[i] = model.PID(s)
			}
			return nil, l.playlists.Add(ctx, model.PID(p.PlaylistPID), items...)
		},
		proxy.MethodPlaylistRemove: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlaylistRemoveParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.playlists.Remove(ctx, model.PID(p.PlaylistPID), model.PID(p.ItemPID))
		},
		proxy.MethodPlaylistRemoveAt: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlaylistRemoveAtParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.playlists.RemoveAt(ctx, model.PID(p.PlaylistPID), p.Position, model.PID(p.ExpectPID))
		},
		proxy.MethodPlaylistRemoveMany: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlaylistRemoveManyParams](raw)
			if err != nil {
				return nil, err
			}
			var expect []model.PID
			if p.ExpectPIDs != nil {
				expect = make([]model.PID, len(p.ExpectPIDs))
				for i, e := range p.ExpectPIDs {
					expect[i] = model.PID(e)
				}
			}
			return nil, l.playlists.RemoveAtMany(ctx, model.PID(p.PlaylistPID), p.Positions, expect)
		},
		proxy.MethodPlaylistSetOwner: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlaylistSetOwnerParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.playlists.SetOwner(ctx, model.PID(p.PlaylistPID), model.PID(p.OwnerPID))
		},
		proxy.MethodPlaylistSetRule: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PlaylistSetRuleParams](raw)
			if err != nil {
				return nil, err
			}
			q, err := query.ParseRule(p.Rule)
			if err != nil {
				return nil, err
			}
			return nil, l.playlists.SetRule(ctx, model.PID(p.PlaylistPID), q)
		},
		proxy.MethodPutTranscript: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PutTranscriptParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.podcasts.PutTranscript(ctx, model.PutTranscriptInput{
				EpisodePID: model.PID(p.EpisodePID), Format: p.Format,
				Body: string(p.Body), SourceURL: p.SourceURL,
			})
		},
		proxy.MethodFetchTranscript: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.FetchTranscriptParams](raw)
			if err != nil {
				return nil, err
			}
			// The fetch runs in this (server) process, under its network policy.
			return nil, l.podcasts.FetchTranscript(ctx, model.PID(p.EpisodePID))
		},
		proxy.MethodFetchChapters: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.FetchChaptersParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.podcasts.FetchChapters(ctx, model.PID(p.EpisodePID))
		},
		proxy.MethodRefreshCover: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.RefreshCoverParams](raw)
			if err != nil {
				return nil, err
			}
			changed, err := l.podcasts.RefreshCover(ctx, model.PID(p.PodcastPID))
			if err != nil {
				return nil, err
			}
			return proxy.RefreshCoverResult{Changed: changed}, nil
		},
		proxy.MethodUnfetch: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.UnfetchParams](raw)
			if err != nil {
				return nil, err
			}
			res, err := l.podcasts.Unfetch(ctx, model.PID(p.EpisodePID))
			if err != nil {
				return nil, err
			}
			return proxy.UnfetchResult{Unfetched: res.Unfetched, ReclaimedBytes: res.ReclaimedBytes, DirsPruned: res.DirsPruned}, nil
		},
		proxy.MethodPodcastRemove: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.PodcastRemoveParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.podcasts.Remove(ctx, model.PID(p.PodcastPID))
		},
		proxy.MethodAddRoot: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.AddRootParams](raw)
			if err != nil {
				return nil, err
			}
			// AddRoot validates the spec (mode/media vocabulary, overlaps) against
			// this server's registered set, which is the catalog that matters: this
			// process is the one that scans.
			var opts []RootOption
			if p.AllowAbsent {
				opts = append(opts, AllowAbsent())
			}
			return l.AddRoot(ctx, config.Root{
				Path: p.Path, Mode: model.Mode(p.Mode), Media: model.MediaType(p.Media), Profile: p.Profile,
			}, opts...)
		},
		proxy.MethodSetLibraryReadOnly: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetLibraryReadOnlyParams](raw)
			if err != nil {
				return nil, err
			}
			return l.SetLibraryReadOnly(ctx, model.PID(p.LibraryPID), p.ReadOnly)
		},
		proxy.MethodSetLibraryFolderFallback: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetLibraryFolderFallbackParams](raw)
			if err != nil {
				return nil, err
			}
			return l.SetLibraryFolderFallback(ctx, model.PID(p.LibraryPID), p.On)
		},
		proxy.MethodRunScan: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.ScanParams](raw)
			if err != nil {
				return nil, err
			}
			// ctx is the server's lifetime context, so the job outlives this request and
			// runs in-process while the server stays available.
			pid, err := l.StartScan(ctx, ScanRequest{
				LibraryPID: model.PID(p.LibraryPID), SubPath: p.SubPath, Force: p.Force,
				AdoptStampedPIDs: p.AdoptStampedPIDs, ForceReconcile: p.ForceReconcile,
				IgnoreLocks: p.IgnoreLocks, ReResolve: p.ReResolve,
			})
			if err != nil {
				return nil, err
			}
			return proxy.JobStartResult{JobPID: string(pid)}, nil
		},
		proxy.MethodRunAnalyze: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.AnalyzeParams](raw)
			if err != nil {
				return nil, err
			}
			pid, err := l.StartAnalyze(ctx, AnalyzeOptions{WriteReplayGainTags: p.WriteReplayGainTags})
			if err != nil {
				return nil, err
			}
			return proxy.JobStartResult{JobPID: string(pid)}, nil
		},
		proxy.MethodRunEnrich: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.EnrichParams](raw)
			if err != nil {
				return nil, err
			}
			opts := EnrichOptions{WriteTags: p.WriteTags,
				Force: p.Force, Limit: p.Limit, ForcePhases: model.EnrichPhasesOf(p.ForcePhases), Phases: model.EnrichPhasesOf(p.Phases),
				ItemPID: model.PID(p.ItemPID), EntityType: read.EntityKind(p.EntityType), EntityPID: model.PID(p.EntityPID),
			}
			if !noRuleDoc(p.Exclude) {
				q, err := query.ParseRule(p.Exclude)
				if err != nil {
					return nil, err
				}
				opts.Exclude = &q
			}
			pid, err := l.StartEnrich(ctx, opts)
			if err != nil {
				return nil, err
			}
			return proxy.JobStartResult{JobPID: string(pid)}, nil
		},
		proxy.MethodRunOrganize: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.OrganizeParams](raw)
			if err != nil {
				return nil, err
			}
			q, err := query.ParseRule(p.Rule)
			if err != nil {
				return nil, err
			}
			pid, err := l.RunOrganize(ctx, q, OrganizeOptions{ProfileName: p.Profile})
			if err != nil {
				return nil, err
			}
			return proxy.JobStartResult{JobPID: string(pid)}, nil
		},
		proxy.MethodRunUnfold: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.UnfoldParams](raw)
			if err != nil {
				return nil, err
			}
			pid, err := l.StartUnfold(ctx, model.MergeEntity(p.EntityType), p.Keys, UnfoldOptions{ReResolve: p.ReResolve})
			if err != nil {
				return nil, err
			}
			return proxy.JobStartResult{JobPID: string(pid)}, nil
		},
		proxy.MethodRunOrganizeUndo: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.OrganizeUndoParams](raw)
			if err != nil {
				return nil, err
			}
			pid, err := l.RunOrganizeUndo(ctx, model.PID(p.JobPID))
			if err != nil {
				return nil, err
			}
			return proxy.JobStartResult{JobPID: string(pid)}, nil
		},
		proxy.MethodRunSetKind: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.SetKindParams](raw)
			if err != nil {
				return nil, err
			}
			items := make([]model.PID, len(p.ItemPIDs))
			for i, s := range p.ItemPIDs {
				items[i] = model.PID(s)
			}
			pid, err := l.StartSetItemKind(ctx, items, model.Kind(p.Kind), KindOptions{WriteBack: p.WriteBack, Force: p.Force, LockBy: p.LockBy.Attribution()})
			if err != nil {
				return nil, err
			}
			return proxy.JobStartResult{JobPID: string(pid)}, nil
		},
		proxy.MethodRunRemoveRoot: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.RemoveRootParams](raw)
			if err != nil {
				return nil, err
			}
			pid, err := l.StartRemoveRoot(ctx, model.PID(p.LibraryPID), RemoveRootOptions{Force: p.Force})
			if err != nil {
				return nil, err
			}
			return proxy.JobStartResult{JobPID: string(pid)}, nil
		},
		proxy.MethodRunBookParts: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.BookPartsParams](raw)
			if err != nil {
				return nil, err
			}
			changes := make([]BookPartChange, len(p.Changes))
			for i, c := range p.Changes {
				changes[i] = BookPartChange{FilePID: model.PID(c.FilePID), BookPID: model.PID(c.BookPID), Disc: c.Disc, Part: c.Part}
			}
			pid, err := l.StartAssignBookParts(ctx, changes)
			if err != nil {
				return nil, err
			}
			return proxy.JobStartResult{JobPID: string(pid)}, nil
		},
		proxy.MethodCancelJob: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := decodeParams[proxy.CancelJobParams](raw)
			if err != nil {
				return nil, err
			}
			return nil, l.CancelJob(ctx, model.PID(p.JobPID))
		},
	}
}

// decodeParams unmarshals a request's params frame into T, mapping a malformed
// frame to a CodeInvalid error.
func decodeParams[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, waxerr.Wrap(waxerr.CodeInvalid, "waxbin.proxy", err)
	}
	return v, nil
}

// toProxyFailures converts facade write-back failures into their wire form.
func toProxyFailures(failures []WriteBackFailure) []proxy.WriteBackFailure {
	out := make([]proxy.WriteBackFailure, len(failures))
	for i, f := range failures {
		out[i] = proxy.WriteBackFailure{FilePID: string(f.FilePID), Path: f.Path, Key: f.Key, Lost: f.Lost, Reason: f.Reason, Code: string(f.Code)}
	}
	return out
}

// detachResult converts a detach report and any write-back failures into the wire
// payload. Both callers hold a committed detach, so the report is there.
func detachResult(rep *model.DetachReport, failures []proxy.WriteBackFailure) proxy.DetachResult {
	return proxy.DetachResult{
		OldAlbumPID:        string(rep.OldAlbumPID),
		NewAlbumPID:        string(rep.NewAlbumPID),
		NewReleaseGroupPID: string(rep.NewReleaseGroupPID),
		StripsOwed:         rep.StripsOwed,
		ValuesOwed:         rep.ValuesOwed,
		WriteBackFailures:  failures,
	}
}

// toProxyBatchResult converts a facade batch-edit result into its wire form,
// shared by the edit_many_fields and edit_batch handlers.
func toProxyBatchResult(res *BatchEditResult) proxy.EditManyFieldsResult {
	out := proxy.EditManyFieldsResult{Edited: pidStrings(res.Edited), Skipped: pidStrings(res.Skipped), KeptIDs: proxy.NewKeptArtistIDs(res.KeptIDs)}
	if len(res.WriteBackErrors) > 0 {
		out.WriteBackFailures = make(map[string][]proxy.WriteBackFailure, len(res.WriteBackErrors))
		for pid, wbe := range res.WriteBackErrors {
			out.WriteBackFailures[string(pid)] = toProxyFailures(wbe.Failures)
		}
	}
	return out
}

// toProxyCreditBatchResult converts a facade credit-batch result into its wire form,
// keeping each entry's role: the batch's unit is the (item, role) pair, not the item.
func toProxyCreditBatchResult(res *CreditBatchResult) proxy.SetCreditsBatchResult {
	out := proxy.SetCreditsBatchResult{
		Edited:  creditEntries(res.Edited),
		Skipped: creditEntries(res.Skipped),
	}
	if len(res.WriteBackErrors) > 0 {
		out.WriteBackFailures = make(map[string][]proxy.WriteBackFailure, len(res.WriteBackErrors))
		for pid, wbe := range res.WriteBackErrors {
			out.WriteBackFailures[string(pid)] = toProxyFailures(wbe.Failures)
		}
	}
	return out
}

// creditEntries converts credit entries to their wire form.
func creditEntries(edits []model.ItemCreditEdit) []proxy.ItemCreditsEdit {
	if len(edits) == 0 {
		return nil
	}
	out := make([]proxy.ItemCreditsEdit, len(edits))
	for i, e := range edits {
		out[i] = proxy.ItemCreditsEdit{ItemPID: string(e.ItemPID), Role: string(e.Role), Names: e.Names}
	}
	return out
}

// mergesToWire carries a report's merges on the wire, nil for none.
func mergesToWire(ms []model.EntityMerge) []proxy.EntityMerge {
	if len(ms) == 0 {
		return nil
	}
	out := make([]proxy.EntityMerge, len(ms))
	for i, m := range ms {
		out[i] = proxy.EntityMerge{EntityType: string(m.EntityType), Loser: string(m.Loser), Survivor: string(m.Survivor)}
	}
	return out
}

// pidStrings converts a PID slice to a plain string slice for a wire payload.
func pidStrings(pids []model.PID) []string {
	if len(pids) == 0 {
		return nil
	}
	out := make([]string, len(pids))
	for i, p := range pids {
		out[i] = string(p)
	}
	return out
}
