package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"sync"
	"time"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// Client is a connection to a proxy Server over a unix socket. It implements the
// proxied mutation and confirmation-read methods. It is safe for sequential use
// on one goroutine; calls are serialized on the single connection, so a Client is
// not meant to be shared across concurrent callers.
type Client struct {
	conn net.Conn
	// br reads responses a frame at a time, and writeFrame writes requests the same way.
	// Neither half uses encoding/json's stream types: both remember their first I/O error
	// and answer every later call with it, so one canceled call would end a connection
	// with nothing wrong with it. The writer also discards its byte count, which is the
	// only thing that says whether a failed write left a partial frame on the wire.
	br *bufio.Reader
	mu sync.Mutex // serializes request/response round-trips on the one connection
	// callCtx is the context of the call in flight, read by clientReader to tell its
	// own probe expiring apart from the cancel watcher cutting the call short. It is
	// written and read only on the one goroutine c.mu admits.
	callCtx context.Context
	// owed counts responses the server still has to send for calls that gave up
	// waiting. Nothing in the protocol pairs a response with its request, so the next
	// call discards that many frames before reading its own.
	owed int
	// broken records that a request went out in part, which leaves the framing
	// unknowable. owed cannot resynchronize past it.
	broken bool
}

// Dial connects to a proxy server listening on the unix socket at path. A path
// over maxSocketPath is CodeInvalid.
func Dial(path string) (*Client, error) {
	const op = "proxy.Dial"
	// The same length limit binds both ends, and a client reaching an over-long path
	// is the likelier case: the server that advertised it has already failed.
	if err := checkSocketPath(path, op); err != nil {
		return nil, err
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return newClient(conn), nil
}

// newClient wires a Client onto an established connection. The response reader holds a
// back reference to the Client it reads for, so nothing assembles one by hand.
func newClient(conn net.Conn) *Client {
	c := &Client{conn: conn}
	c.br = bufio.NewReader(clientReader{c})
	return c
}

// Close closes the underlying connection. If this connection held a maintenance
// session, closing it signals the server to reopen (the crash-safety path), so a
// clean shutdown should call MaintenanceEnd before Close.
func (c *Client) Close() error { return c.conn.Close() }

// call sends one request and decodes one response, mapping a typed wire error
// back to a waxerr the caller can classify. out, when non-nil, receives the
// response data.
//
// The blocking encode and read honor ctx: a watcher sets an immediate I/O deadline on
// the connection when ctx is canceled, so a wedged or slow server (e.g. one mid
// Reopen) does not hang the caller and a user's Ctrl-C returns promptly. On any
// error after cancellation the result is reported as CodeCanceled; the deadline is
// then cleared so the connection stays usable for the next call. The answer the
// abandoned call never read is discarded by the next one, which is why giving up on a
// call does not retire the Client.
func (c *Client) call(ctx context.Context, method string, params, out any) error {
	if err := ctx.Err(); err != nil {
		return waxerr.FromContext("proxy.call", err, waxerr.CodeCanceled)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.callCtx = ctx

	stop := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			// Unblock any in-flight Read/Write on this connection. SetDeadline is safe to
			// call concurrently with the I/O it interrupts.
			_ = c.conn.SetDeadline(time.Now())
		case <-stop:
		}
	}()

	err := c.roundtrip(method, params, out)
	close(stop)
	// Wait for the watcher to finish before touching the deadline, so its
	// SetDeadline (if ctx fired) cannot land after we clear the deadline below and
	// leave a stale one on a reused connection.
	<-watcherDone
	// Clear any deadline the watcher set before returning on any path. A wire error is
	// an ordinary outcome on a healthy connection (CodeLocked answers a well-formed
	// call), so leaving the clear on the success path alone would strand a canceled
	// call's expired deadline on a Client its embedder goes on using, and every later
	// Encode would fail instantly.
	_ = c.conn.SetDeadline(time.Time{})
	if err != nil {
		if ctx.Err() != nil {
			return waxerr.FromContext("proxy.call", ctx.Err(), waxerr.CodeCanceled)
		}
		return err
	}
	return nil
}

// clientReader gives the response read the same reissue the server's probeReader
// gives its request read, for the same Windows reason: an AF_UNIX read already
// pending when the peer closed can lose its completion, so a server that dies mid
// call would leave roundtrip's Decode blocked for good.
//
// It reissues conditionally where the server's does not, because the deadline here
// serves two purposes. call's watcher arms one to cut a canceled call short, and the
// rearm below clobbers it, so the context is asked directly instead. That happens before
// every read rather than only after a probe expired: a server trickling one byte per
// interval keeps the read returning normally, and a check on the expiry path alone would
// never run. Cancellation is then seen within one readProbeInterval of the watcher firing,
// whatever the peer is doing.
type clientReader struct{ c *Client }

func (r clientReader) Read(p []byte) (int, error) {
	for {
		if err := r.c.callCtxErr(); err != nil {
			return 0, err // call maps this to CodeCanceled.
		}
		// SetReadDeadline, not SetDeadline, so the probe never stomps the write side.
		if err := r.c.conn.SetReadDeadline(time.Now().Add(readProbeInterval)); err != nil {
			// A connection with no deadlines to arm (os.ErrNoDeadline) is read without the
			// probe, which costs it the two things the probe buys: a dropped peer is not
			// turned back into an EOF, and a blocked read cannot be interrupted. Dial's
			// connections all take deadlines, so this is reachable only for a conn some
			// future constructor supplies.
			return r.c.conn.Read(p)
		}
		n, err := r.c.conn.Read(p)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			if n == 0 {
				continue
			}
			// Hand back what arrived and let the next read wait for the rest. Returning a
			// deadline error with bytes in flight is what poisons the reader.
			err = nil
		}
		return n, err
	}
}

// callCtxErr reports the in-flight call's cancellation, if any. A Client that has never
// been called has no context and nothing to report.
func (c *Client) callCtxErr() error {
	if c.callCtx == nil {
		return nil
	}
	return c.callCtx.Err()
}

// roundtrip performs the marshal/encode/read of one call, without ctx handling.
func (c *Client) roundtrip(method string, params, out any) error {
	const op = "proxy.call"
	if c.broken {
		return waxerr.New(waxerr.CodeIO, op,
			"connection framing was lost by an interrupted request; reconnect to use it again")
	}
	// Clear the wire of answers to calls that gave up waiting, or every response from
	// here on arrives one behind the call that asked for it.
	for c.owed > 0 {
		if _, err := c.readFrame(); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		c.owed--
	}
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeInternal, op, err)
		}
		raw = b
	}
	sent, err := c.writeFrame(request{V: ProtocolVersion, Method: method, Params: raw})
	if err != nil {
		// Only a request that reached the wire in part breaks the framing. One the
		// deadline turned away before a byte left leaves the connection as it was, which
		// is the common case for a call canceled between the entry check and the write.
		c.broken = sent
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	c.owed++
	line, err := c.readFrame()
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	c.owed--
	var resp response
	if err := json.Unmarshal(line, &resp); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if !resp.OK {
		return fromWireError(resp.Error)
	}
	if out != nil && len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, out); err != nil {
			return waxerr.Wrap(waxerr.CodeInternal, op, err)
		}
	}
	return nil
}

// writeFrame writes one newline-terminated request frame, reporting whether any of it
// reached the wire. That report is the whole reason this does not use a json.Encoder:
// Encode discards its Write's byte count, so a failure could not be told apart from one
// that left half a frame behind, and it caches that failure for the connection's life.
func (c *Client) writeFrame(v any) (sent bool, err error) {
	b, err := json.Marshal(v)
	if err != nil {
		return false, err
	}
	n, err := c.conn.Write(append(b, '\n'))
	return n > 0, err
}

// readFrame reads one newline-terminated response frame. The server writes each
// through a json.Encoder, which emits one compact line apiece, so a line is a frame.
// An error means the frame was short, and the bytes read so far are dropped: the read
// that follows finishes that same frame off the wire, which is what lets owed count
// whole frames rather than bytes.
func (c *Client) readFrame() ([]byte, error) { return c.br.ReadBytes('\n') }

// Ping checks the server is reachable and speaks the protocol.
func (c *Client) Ping(ctx context.Context) error {
	return c.call(ctx, MethodPing, nil, nil)
}

// EditFields proxies a catalog field edit. A committed edit whose write-back
// partially failed returns a non-nil result with the failed files; the transport
// error stays nil, matching the local semantics where the catalog edit stands.
func (c *Client) EditFields(ctx context.Context, itemPID model.PID, edits map[string]string, writeBack bool, attr model.Attribution, lock model.LockWrite, force model.Force, album model.AlbumTarget, artistIDs map[string]string) (*EditFieldsResult, error) {
	var res EditFieldsResult
	err := c.call(ctx, MethodEditFields, EditFieldsParams{
		ItemPID: string(itemPID), Edits: edits, WriteBack: writeBack,
		Source: string(attr.Source), Provider: attr.Provider, Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force,
		Album: NewAlbumTarget(album), ArtistIDs: artistIDs,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// EditManyFields proxies a multi-item catalog field edit. The catalog batch is
// atomic; per-item write-back failures come back in the result rather than as a
// transport error, matching the local semantics.
func (c *Client) EditManyFields(ctx context.Context, itemPIDs []model.PID, edits map[string]string, writeBack bool, attr model.Attribution, lock model.LockWrite, force model.Force, skipLocked bool, album model.AlbumTarget, artistIDs map[string]string) (*EditManyFieldsResult, error) {
	pids := make([]string, len(itemPIDs))
	for i, p := range itemPIDs {
		pids[i] = string(p)
	}
	var res EditManyFieldsResult
	err := c.call(ctx, MethodEditManyFields, EditManyFieldsParams{
		ItemPIDs: pids, Edits: edits, WriteBack: writeBack, Album: NewAlbumTarget(album), ArtistIDs: artistIDs,
		Source: string(attr.Source), Provider: attr.Provider,
		Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force, SkipLocked: skipLocked,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// EditBatch proxies a per-item-map batch edit: each entry carries its own field
// map, applied atomically as one catalog batch. Per-item write-back failures come
// back in the result rather than as a transport error, matching EditManyFields.
func (c *Client) EditBatch(ctx context.Context, items []ItemFieldsEdit, writeBack bool, attr model.Attribution, lock model.LockWrite, force model.Force, skipLocked bool) (*EditManyFieldsResult, error) {
	var res EditManyFieldsResult
	err := c.call(ctx, MethodEditBatch, EditBatchParams{
		Items: items, WriteBack: writeBack,
		Source: string(attr.Source), Provider: attr.Provider,
		Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force, SkipLocked: skipLocked,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// SetCredits proxies a credit edit. The result carries the stored contributor count,
// whether skipLocked skipped a locked credit instead of setting it, and, for a committed
// edit whose music write-back partially failed, the failed files (the transport error
// stays nil, matching edit_fields).
func (c *Client) SetCredits(ctx context.Context, itemPID model.PID, role string, names []string, writeBack bool, attr model.Attribution, lock model.LockWrite, force model.Force, skipLocked bool) (*SetCreditsResult, error) {
	var res SetCreditsResult
	err := c.call(ctx, MethodSetCredits, SetCreditsParams{
		ItemPID: string(itemPID), Role: role, Names: names, WriteBack: writeBack,
		Source: string(attr.Source), Provider: attr.Provider, Lock: string(lock.Change), LockBy: lockHolder(lock.By),
		Force: force, SkipLocked: skipLocked,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// SetCreditsBatch proxies a batch credit edit: each entry carries its own (item, role)
// pair and names, applied atomically as one catalog batch. The result names the edited
// and skipped entries by that same pair, and per-item write-back failures come back in
// it rather than as a transport error, matching EditBatch.
func (c *Client) SetCreditsBatch(ctx context.Context, items []ItemCreditsEdit, writeBack bool, attr model.Attribution, lock model.LockWrite, force model.Force, skipLocked bool) (*SetCreditsBatchResult, error) {
	var res SetCreditsBatchResult
	err := c.call(ctx, MethodSetCreditsBatch, SetCreditsBatchParams{
		Items: items, WriteBack: writeBack,
		Source: string(attr.Source), Provider: attr.Provider,
		Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force, SkipLocked: skipLocked,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// SetLyrics proxies a lyrics edit.
func (c *Client) SetLyrics(ctx context.Context, itemPID model.PID, ly *model.Lyrics, lock model.LockWrite, force model.Force) error {
	return c.call(ctx, MethodSetLyrics, SetLyricsParams{
		ItemPID: string(itemPID), Lyrics: ly, Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force,
	}, nil)
}

// SetTrim proxies giving a track a start and an end inside its file, both 0 for none.
func (c *Client) SetTrim(ctx context.Context, itemPID model.PID, startMS, endMS int64) error {
	return c.call(ctx, MethodSetTrim, SetTrimParams{ItemPID: string(itemPID), StartMS: startMS, EndMS: endMS}, nil)
}

// SetChapters proxies a chapters edit.
func (c *Client) SetChapters(ctx context.Context, itemPID model.PID, chapters []model.Chapter, lock model.LockWrite, force model.Force) error {
	return c.call(ctx, MethodSetChapters, SetChaptersParams{
		ItemPID: string(itemPID), Chapters: chapters, Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force,
	}, nil)
}

// SetItemArt proxies an item artwork edit for one role (empty = front). format is the
// caller's own name for a picture the bytes cannot name (see SetItemArtParams). A
// committed edit whose on-disk embed partially failed returns the failed files in the
// result; the transport error stays nil, matching edit_fields.
func (c *Client) SetItemArt(ctx context.Context, itemPID model.PID, role model.ArtRole, data []byte, format string, attr model.Attribution, lock model.LockWrite, force model.Force, writeBack bool) (*SetItemArtResult, error) {
	var res SetItemArtResult
	err := c.call(ctx, MethodSetItemArt, SetItemArtParams{
		ItemPID: string(itemPID), Role: string(role), Data: data,
		Source: string(attr.Source), Provider: attr.Provider, SourceURL: attr.SourceURL,
		Format: format, Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force, WriteBack: writeBack,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// SetEntityArt proxies a durable entity artwork edit for one role, with the same format
// hint SetItemArt takes. An album cover fan-out whose embed partially failed returns the
// failed files in the result (transport error stays nil).
func (c *Client) SetEntityArt(ctx context.Context, entityType model.ArtEntity, entityPID model.PID, role model.ArtRole, data []byte, format string, attr model.Attribution, lock model.LockWrite, force model.Force, writeBack bool) (*SetEntityArtResult, error) {
	var res SetEntityArtResult
	err := c.call(ctx, MethodSetEntityArt, SetEntityArtParams{
		EntityType: string(entityType), EntityPID: string(entityPID), Role: string(role), Data: data,
		Source: string(attr.Source), Provider: attr.Provider, SourceURL: attr.SourceURL,
		Format: format, Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force, WriteBack: writeBack,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// SetArtLock proxies an entity art lock change in one role, leaving the image itself
// alone. Unlocking is the way out of a slot that was cleared and locked.
//
// The front cover goes on the wire as an omitted role, whether the caller passed the
// empty role or spelled it out, so a front lock is byte for byte the frame this method
// sent before roles existed. The server refuses a literal "front" and points at the
// omitted form; normalizing here means our own callers never meet that refusal, and it
// still stands for a client that assembles the frame itself.
func (c *Client) SetArtLock(ctx context.Context, entityType model.ArtEntity, entityPID model.PID, role model.ArtRole, lock bool, by model.Attribution) (model.ArtLockChange, error) {
	wireRole := string(role)
	if role == model.ArtRoleFront {
		wireRole = ""
	}
	var res SetArtLockResult
	if err := c.call(ctx, MethodSetArtLock, SetArtLockParams{
		EntityType: string(entityType), EntityPID: string(entityPID),
		Role: wireRole, Lock: lock, By: namedHolder(by),
	}, &res); err != nil {
		return model.ArtLockChange{}, err
	}
	return model.ArtLockChange{Changed: res.Changed, StillLocked: res.StillLocked}, nil
}

// SetArtPlaceholder proxies marking a stored picture as standing in for a cover, or
// unmarking it, and reports whether the mark moved.
func (c *Client) SetArtPlaceholder(ctx context.Context, hash string, on bool) (bool, error) {
	var res SetArtPlaceholderResult
	if err := c.call(ctx, MethodSetArtPlaceholder, SetArtPlaceholderParams{Hash: hash, Placeholder: on}, &res); err != nil {
		return false, err
	}
	return res.Changed, nil
}

// SetTags proxies an edit of several custom tags, returning each key as stored and the
// file rewrites made. A committed edit whose file write-back partially failed returns the
// failed files in the result; the transport error stays nil, matching edit_fields.
func (c *Client) SetTags(ctx context.Context, itemPID model.PID, edits []model.TagEdit, attr model.Attribution, lock model.LockWrite, force model.Force, writeBack bool) (*SetTagsResult, error) {
	wire := make([]TagEdit, len(edits))
	for i, e := range edits {
		wire[i] = TagEdit{Key: e.Key, Values: e.Values}
	}
	var res SetTagsResult
	err := c.call(ctx, MethodSetTags, SetTagsParams{
		ItemPID: string(itemPID), Edits: wire,
		Source: string(attr.Source), Provider: attr.Provider, Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force,
		WriteBack: writeBack,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// EditEntity proxies a curation edit to one shared entity (artist/release_group/
// album). A committed edit whose member-file fan-out partially failed returns the failed
// files in the result; the transport error stays nil, matching edit_fields.
func (c *Client) EditEntity(ctx context.Context, entityType model.MergeEntity, entityPID model.PID, edits map[string]string, writeBack bool, attr model.Attribution, lock model.LockWrite, force model.Force, foundIDs bool) (*EditEntityResult, error) {
	var res EditEntityResult
	err := c.call(ctx, MethodEditEntity, EditEntityParams{
		EntityType: string(entityType), EntityPID: string(entityPID), Edits: edits,
		Source: string(attr.Source), Provider: attr.Provider,
		Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force, WriteBack: writeBack, FoundIDs: foundIDs,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// RenameEntity proxies renaming a whole album or release group by editing the keying
// fields of every member at once. A committed rename whose file write-back partially
// failed returns the failed files in the result; the transport error stays nil, matching
// edit_fields.
func (c *Client) RenameEntity(ctx context.Context, entityType model.MergeEntity, entityPID model.PID,
	fields map[string]string, writeBack bool, attr model.Attribution, lock model.LockWrite, force model.Force) (*RenameEntityResult, error) {
	var res RenameEntityResult
	err := c.call(ctx, MethodRenameEntity, RenameEntityParams{
		EntityType: string(entityType), EntityPID: string(entityPID), Fields: fields,
		Source: string(attr.Source), Provider: attr.Provider,
		Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force, WriteBack: writeBack,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// Detach proxies pulling one member off an album identified by a release id. A
// committed detach whose file write-back partially failed returns the failed files in
// the result; the transport error stays nil, matching edit_fields.
func (c *Client) Detach(ctx context.Context, itemPID model.PID, writeBack bool) (*DetachResult, error) {
	var res DetachResult
	err := c.call(ctx, MethodDetach, DetachParams{ItemPID: string(itemPID), WriteBack: writeBack}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// PayOwed proxies writing what the files of items owe. What could not be written is in the result.
func (c *Client) PayOwed(ctx context.Context, itemPIDs []model.PID) (*PayOwedResult, error) {
	pids := make([]string, len(itemPIDs))
	for i, p := range itemPIDs {
		pids[i] = string(p)
	}
	var res PayOwedResult
	if err := c.call(ctx, MethodPayOwed, PayOwedParams{ItemPIDs: pids}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SetAcquisition proxies an authoritative replace of an item's origin provenance. Every
// field travels, so a correction can empty the url, id, provider or options the standing
// row holds; a zero acquiredAt keeps the stamp the row already carries.
func (c *Client) SetAcquisition(ctx context.Context, itemPID model.PID, in model.AcquisitionInput, lock model.LockWrite, force model.Force, writeBack bool) (*AcquisitionResult, error) {
	var res AcquisitionResult
	err := c.call(ctx, MethodSetAcquisition, SetAcquisitionParams{
		ItemPID: string(itemPID), SourceType: string(in.SourceType), SourceURL: in.SourceURL,
		SourceID: in.SourceID, Provider: in.Provider, ProviderVersion: in.ProviderVersion,
		AcquiredAt: in.AcquiredAt, OptionsJSON: in.OptionsJSON,
		Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force, WriteBack: writeBack,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// ClearAcquisition proxies removing an item's origin provenance. An unchanged lock
// instruction locks the field on the server, which is what keeps the clear across a scan
// of a file still carrying the tags; pass model.LockOff to opt out.
func (c *Client) ClearAcquisition(ctx context.Context, itemPID model.PID, lock model.LockWrite, force model.Force, writeBack bool) (*AcquisitionResult, error) {
	var res AcquisitionResult
	err := c.call(ctx, MethodClearAcquisition, ClearAcquisitionParams{
		ItemPID: string(itemPID), Lock: string(lock.Change), LockBy: lockHolder(lock.By), Force: force, WriteBack: writeBack,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// Lock proxies locking item fields as by's, a person's where it names nobody.
func (c *Client) Lock(ctx context.Context, itemPID model.PID, by model.Attribution, fields []string) error {
	return c.call(ctx, MethodLock, LockParams{ItemPID: string(itemPID), Fields: fields, By: namedHolder(by)}, nil)
}

// Unlock proxies clearing locks on item fields.
func (c *Client) Unlock(ctx context.Context, itemPID model.PID, fields []string) error {
	return c.call(ctx, MethodUnlock, FieldsParams{ItemPID: string(itemPID), Fields: fields}, nil)
}

// LockEntity proxies locking fields of a shared entity as by's.
func (c *Client) LockEntity(ctx context.Context, entityType model.MergeEntity, entityPID model.PID, by model.Attribution, fields []string) error {
	return c.call(ctx, MethodLockEntity, LockEntityParams{
		EntityType: string(entityType), EntityPID: string(entityPID), Fields: fields, By: namedHolder(by),
	}, nil)
}

// UnlockEntity proxies clearing locks on fields of a shared entity.
func (c *Client) UnlockEntity(ctx context.Context, entityType model.MergeEntity, entityPID model.PID, fields []string) error {
	return c.call(ctx, MethodUnlockEntity, EntityFieldsParams{
		EntityType: string(entityType), EntityPID: string(entityPID), Fields: fields,
	}, nil)
}

// CreateUser proxies creating a playback user.
func (c *Client) CreateUser(ctx context.Context, name string) (*model.User, error) {
	var u model.User
	if err := c.call(ctx, MethodCreateUser, CreateUserParams{Name: name}, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// Users proxies listing playback users.
func (c *Client) Users(ctx context.Context) ([]*model.User, error) {
	var users []*model.User
	if err := c.call(ctx, MethodUsers, nil, &users); err != nil {
		return nil, err
	}
	return users, nil
}

// Merge proxies collapsing loser entities onto a survivor.
func (c *Client) Merge(ctx context.Context, entityType model.MergeEntity, survivor model.PID, losers []model.PID) ([]*model.MergeReport, error) {
	ls := make([]string, len(losers))
	for i, l := range losers {
		ls[i] = string(l)
	}
	var reports []*model.MergeReport
	err := c.call(ctx, MethodMerge, MergeParams{
		EntityType: string(entityType), Survivor: string(survivor), Losers: ls,
	}, &reports)
	if err != nil {
		return nil, err
	}
	return reports, nil
}

// UnfoldEntity proxies forgetting folds (Library.UnfoldEntity).
func (c *Client) UnfoldEntity(ctx context.Context, entityType model.MergeEntity, keys []string) error {
	return c.call(ctx, MethodUnfoldEntity, UnfoldEntityParams{EntityType: string(entityType), Keys: keys}, nil)
}

// MarkMissing proxies recording that an item's bytes are gone, returning what the
// call did. Without force the server verifies against its own filesystem, so the
// refusals (files-present, and the dropped-mount CodeIO) reflect the server's view,
// which is the point of proxying it rather than the client deciding alone.
func (c *Client) MarkMissing(ctx context.Context, itemPID model.PID, force bool) (model.MarkMissingOutcome, error) {
	var res MarkMissingResult
	err := c.call(ctx, MethodMarkMissing, MarkMissingParams{
		ItemPID: string(itemPID), Force: force,
	}, &res)
	if err != nil {
		return "", err
	}
	return model.MarkMissingOutcome(res.Outcome), nil
}

// SetRating proxies setting or clearing a user's rating for an item. asOf (nil =
// server now) is the recorded change time; it travels as asOfNs and lets the server
// order a replayed rating by recorded-time last-writer-wins. It reports whether the
// write changed anything, the same bool the local call returns; a server too old to
// send it is rejected by the protocol-version check rather than decoding as false.
func (c *Client) SetRating(ctx context.Context, userPID, itemPID model.PID, rating *int, asOf *int64) (bool, error) {
	var res PlayStateChangeResult
	err := c.call(ctx, MethodSetRating, RatingParams{
		UserPID: string(userPID), ItemPID: string(itemPID), Rating: rating, AsOfNS: asOfToWire(asOf),
	}, &res)
	return res.Changed, err
}

// SetStar proxies starring or unstarring an item for a user. asOf (nil = server now)
// is the recorded flip time; it travels as asOfNs and lets the server order a
// replayed toggle by recorded-time last-writer-wins. It reports whether the write
// changed anything; see SetRating.
func (c *Client) SetStar(ctx context.Context, userPID, itemPID model.PID, starred bool, asOf *int64) (bool, error) {
	var res PlayStateChangeResult
	err := c.call(ctx, MethodSetStar, StarParams{
		UserPID: string(userPID), ItemPID: string(itemPID), Starred: starred, AsOfNS: asOfToWire(asOf),
	}, &res)
	return res.Changed, err
}

// SetPlayed proxies setting a user's played and finished flags for an item
// directly, and optionally its play count (nil keeps it, &0 resets it, &n sets
// it). asOf (nil = server now) is the recorded change time and orders a replay by
// recorded-time last-writer-wins; an interactive un-mark passes nil. It reports
// whether the write changed anything; see SetRating.
func (c *Client) SetPlayed(ctx context.Context, userPID, itemPID model.PID,
	played, finished bool, playCount *int, asOf *int64) (bool, error) {
	var res PlayStateChangeResult
	err := c.call(ctx, MethodSetPlayed, SetPlayedParams{
		UserPID: string(userPID), ItemPID: string(itemPID), Played: played, Finished: finished,
		PlayCount: playCount, AsOfNS: asOfToWire(asOf),
	}, &res)
	return res.Changed, err
}

// SetEntityStar proxies starring or unstarring a catalog entity (artist/release_group/
// album/genre) for a user. asOf (nil = server now) is the recorded flip time; it travels
// as asOfNs and orders a replayed toggle by recorded-time last-writer-wins, matching
// SetStar. It reports whether the write changed anything; see SetRating.
func (c *Client) SetEntityStar(ctx context.Context, userPID model.PID, kind model.MergeEntity, entityPID model.PID, starred bool, asOf *int64) (bool, error) {
	var res PlayStateChangeResult
	err := c.call(ctx, MethodSetEntityStar, EntityStarParams{
		UserPID: string(userPID), Kind: string(kind), EntityPID: string(entityPID), Starred: starred, AsOfNS: asOfToWire(asOf),
	}, &res)
	return res.Changed, err
}

// SetEntityRating proxies setting or clearing a user's rating for a catalog entity. asOf
// (nil = server now) is the recorded change time; see SetEntityStar. It reports whether
// the write changed anything.
func (c *Client) SetEntityRating(ctx context.Context, userPID model.PID, kind model.MergeEntity, entityPID model.PID, rating *int, asOf *int64) (bool, error) {
	var res PlayStateChangeResult
	err := c.call(ctx, MethodSetEntityRating, EntityRatingParams{
		UserPID: string(userPID), Kind: string(kind), EntityPID: string(entityPID), Rating: rating, AsOfNS: asOfToWire(asOf),
	}, &res)
	return res.Changed, err
}

// MarkPlayed proxies marking an item played (and optionally finished) for a user.
// asOf (nil = server now) is the recorded play time; it travels as asOfNs and lets
// the server count a replayed or imported play at its own time without moving any
// stamp backwards.
func (c *Client) MarkPlayed(ctx context.Context, userPID, itemPID model.PID, finished bool, asOf *int64) error {
	return c.call(ctx, MethodMarkPlayed, PlayedParams{
		UserPID: string(userPID), ItemPID: string(itemPID), Finished: finished, AsOfNS: asOfToWire(asOf),
	}, nil)
}

// SetProgress proxies persisting a user's resume position for an item. asOf (nil =
// server now) is the recorded checkpoint time; see MarkPlayed.
func (c *Client) SetProgress(ctx context.Context, userPID, itemPID model.PID, positionMS int64, asOf *int64) error {
	return c.call(ctx, MethodSetProgress, ProgressParams{
		UserPID: string(userPID), ItemPID: string(itemPID), PositionMS: positionMS, AsOfNS: asOfToWire(asOf),
	}, nil)
}

// RecordSession proxies logging a finished session at its recorded times (unix ns; an
// endedAt of 0 is the start plus the play time), returning the session pid. See
// playback.Service.RecordSession.
func (c *Client) RecordSession(ctx context.Context, userPID, itemPID model.PID, client string, startedAt, endedAt, msPlayed int64) (model.PID, error) {
	var res RecordSessionResult
	err := c.call(ctx, MethodRecordSession, RecordSessionParams{
		UserPID: string(userPID), ItemPID: string(itemPID), Client: client,
		StartedAtNS: startedAt, EndedAtNS: endedAt, MsPlayed: msPlayed,
	}, &res)
	if err != nil {
		return "", err
	}
	return model.PID(res.SessionPID), nil
}

// PlayState proxies reading a user's play state for an item.
func (c *Client) PlayState(ctx context.Context, userPID, itemPID model.PID) (*model.PlayState, error) {
	var st model.PlayState
	if err := c.call(ctx, MethodPlayState, StateParams{UserPID: string(userPID), ItemPID: string(itemPID)}, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// Provenance proxies reading an item's field provenance.
func (c *Client) Provenance(ctx context.Context, itemPID model.PID) ([]model.FieldProvenance, error) {
	var rows []model.FieldProvenance
	if err := c.call(ctx, MethodProvenance, ItemParams{ItemPID: string(itemPID)}, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// PlaylistCreate proxies creating a playlist, returning its pid. A nil rule
// creates a static playlist; a marshaled rule document (query.MarshalRule) creates
// a smart one, which the server parses and validates.
func (c *Client) PlaylistCreate(ctx context.Context, name, description string, ownerPID model.PID, visibility string, rule []byte) (model.PID, error) {
	var res PlaylistCreateResult
	err := c.call(ctx, MethodPlaylistCreate, PlaylistCreateParams{
		Name: name, Description: description, OwnerPID: string(ownerPID), Visibility: visibility, Rule: rule,
	}, &res)
	if err != nil {
		return "", err
	}
	return model.PID(res.PlaylistPID), nil
}

// PlaylistDelete proxies deleting a playlist.
func (c *Client) PlaylistDelete(ctx context.Context, playlistPID model.PID) error {
	return c.call(ctx, MethodPlaylistDelete, PlaylistDeleteParams{PlaylistPID: string(playlistPID)}, nil)
}

// PlaylistRename proxies renaming a playlist.
func (c *Client) PlaylistRename(ctx context.Context, playlistPID model.PID, name string) error {
	return c.call(ctx, MethodPlaylistRename, PlaylistRenameParams{PlaylistPID: string(playlistPID), Name: name}, nil)
}

// PlaylistSetDescription proxies replacing a playlist's description.
func (c *Client) PlaylistSetDescription(ctx context.Context, playlistPID model.PID, description string) error {
	return c.call(ctx, MethodPlaylistSetDescription, PlaylistSetDescriptionParams{
		PlaylistPID: string(playlistPID), Description: description,
	}, nil)
}

// PlaylistImportM3U8 proxies creating a static playlist from an M3U8 document,
// returning the new playlist and the entries that matched nothing.
func (c *Client) PlaylistImportM3U8(ctx context.Context, name, description string, ownerPID model.PID, visibility string, document []byte) (*PlaylistImportResult, error) {
	var res PlaylistImportResult
	err := c.call(ctx, MethodPlaylistImport, PlaylistImportParams{
		Name: name, Description: description, OwnerPID: string(ownerPID), Visibility: visibility, Document: document,
	}, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// PlaylistAdd proxies appending items to a static playlist.
func (c *Client) PlaylistAdd(ctx context.Context, playlistPID model.PID, itemPIDs []model.PID) error {
	ids := make([]string, len(itemPIDs))
	for i, p := range itemPIDs {
		ids[i] = string(p)
	}
	return c.call(ctx, MethodPlaylistAdd, PlaylistAddParams{PlaylistPID: string(playlistPID), ItemPIDs: ids}, nil)
}

// PlaylistRemove proxies removing every occurrence of an item from a playlist.
func (c *Client) PlaylistRemove(ctx context.Context, playlistPID, itemPID model.PID) error {
	return c.call(ctx, MethodPlaylistRemove, PlaylistRemoveParams{PlaylistPID: string(playlistPID), ItemPID: string(itemPID)}, nil)
}

// PlaylistRemoveAt proxies removing the single playlist entry at a listing index,
// refused when expect is set and the entry holds another item.
func (c *Client) PlaylistRemoveAt(ctx context.Context, playlistPID model.PID, position int, expect model.PID) error {
	return c.call(ctx, MethodPlaylistRemoveAt, PlaylistRemoveAtParams{
		PlaylistPID: string(playlistPID), Position: position, ExpectPID: string(expect),
	}, nil)
}

// PlaylistRemoveMany proxies removing the entries at several listing indexes at once.
func (c *Client) PlaylistRemoveMany(ctx context.Context, playlistPID model.PID, positions []int, expect []model.PID) error {
	var ids []string
	if expect != nil {
		ids = make([]string, len(expect))
		for i, p := range expect {
			ids[i] = string(p)
		}
	}
	return c.call(ctx, MethodPlaylistRemoveMany, PlaylistRemoveManyParams{
		PlaylistPID: string(playlistPID), Positions: positions, ExpectPIDs: ids,
	}, nil)
}

// PlaylistSetOwner proxies moving a playlist to another user.
func (c *Client) PlaylistSetOwner(ctx context.Context, playlistPID, ownerPID model.PID) error {
	return c.call(ctx, MethodPlaylistSetOwner, PlaylistSetOwnerParams{
		PlaylistPID: string(playlistPID), OwnerPID: string(ownerPID),
	}, nil)
}

// PlaylistSetRule proxies replacing a smart playlist's rule in place. rule is a
// marshaled query rule document (query.MarshalRule); the server parses and
// validates it.
func (c *Client) PlaylistSetRule(ctx context.Context, playlistPID model.PID, rule []byte) error {
	return c.call(ctx, MethodPlaylistSetRule, PlaylistSetRuleParams{PlaylistPID: string(playlistPID), Rule: rule}, nil)
}

// PutTranscript proxies storing a caller-supplied transcript for an episode. The
// server-side service validates the format and size and reduces the body. No
// protocol bump: an older server answers unknown-method rather than misdriving.
func (c *Client) PutTranscript(ctx context.Context, episodePID model.PID, format string, body []byte, sourceURL string) error {
	return c.call(ctx, MethodPutTranscript, PutTranscriptParams{
		EpisodePID: string(episodePID), Format: format, Body: body, SourceURL: sourceURL,
	}, nil)
}

// FetchTranscript proxies an on-demand fetch of an episode's declared transcript;
// the network fetch runs in the server process.
func (c *Client) FetchTranscript(ctx context.Context, episodePID model.PID) error {
	return c.call(ctx, MethodFetchTranscript, FetchTranscriptParams{EpisodePID: string(episodePID)}, nil)
}

// FetchChapters proxies an on-demand fetch of an episode's declared chapters
// document; the network fetch runs in the server process.
func (c *Client) FetchChapters(ctx context.Context, episodePID model.PID) error {
	return c.call(ctx, MethodFetchChapters, FetchChaptersParams{EpisodePID: string(episodePID)}, nil)
}

// RefreshCover proxies fetching a show's image again, reporting whether the cover changed;
// the network fetch runs in the server process.
func (c *Client) RefreshCover(ctx context.Context, podcastPID model.PID) (bool, error) {
	var res RefreshCoverResult
	err := c.call(ctx, MethodRefreshCover, RefreshCoverParams{PodcastPID: string(podcastPID)}, &res)
	return res.Changed, err
}

// Unfetch proxies reclaiming a downloaded episode's bytes, returning what was
// reclaimed. It goes over the socket rather than through the maintenance hand-off,
// which paused the whole server for what is a short leased mutation.
func (c *Client) Unfetch(ctx context.Context, episodePID model.PID) (*UnfetchResult, error) {
	var res UnfetchResult
	if err := c.call(ctx, MethodUnfetch, UnfetchParams{EpisodePID: string(episodePID)}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// PodcastRemove proxies unsubscribing from a show, deleting its episodes and their
// downloaded files.
func (c *Client) PodcastRemove(ctx context.Context, podcastPID model.PID) error {
	return c.call(ctx, MethodPodcastRemove, PodcastRemoveParams{PodcastPID: string(podcastPID)}, nil)
}

// AddRoot proxies registering a library root at runtime, returning the upserted
// library row. The mutation must land in the server's catalog because the server
// is the process that scans; validation against the registered set runs there
// too. No protocol bump: an older server answers unknown-method rather than
// misdriving.
func (c *Client) AddRoot(ctx context.Context, params AddRootParams) (*model.Library, error) {
	var lib model.Library
	if err := c.call(ctx, MethodAddRoot, params, &lib); err != nil {
		return nil, err
	}
	return &lib, nil
}

// SetLibraryReadOnly proxies flagging a library read-only or clearing the flag,
// returning the library row.
func (c *Client) SetLibraryReadOnly(ctx context.Context, params SetLibraryReadOnlyParams) (*model.Library, error) {
	var lib model.Library
	if err := c.call(ctx, MethodSetLibraryReadOnly, params, &lib); err != nil {
		return nil, err
	}
	return &lib, nil
}

// SetLibraryFolderFallback proxies turning a library's folder fallback on or off,
// returning the library row.
func (c *Client) SetLibraryFolderFallback(ctx context.Context, params SetLibraryFolderFallbackParams) (*model.Library, error) {
	var lib model.Library
	if err := c.call(ctx, MethodSetLibraryFolderFallback, params, &lib); err != nil {
		return nil, err
	}
	return &lib, nil
}

// RunScan submits a scan to the server and returns the started job's PID. The
// server runs the job in its own process (staying available); the caller tails the
// job through a read-only catalog handle.
func (c *Client) RunScan(ctx context.Context, params ScanParams) (model.PID, error) {
	return c.runJob(ctx, MethodRunScan, params)
}

// RunAnalyze submits the analyze pass to the server and returns the job PID.
func (c *Client) RunAnalyze(ctx context.Context, params AnalyzeParams) (model.PID, error) {
	return c.runJob(ctx, MethodRunAnalyze, params)
}

// RunEnrich submits the enrichment pass to the server and returns the job PID.
func (c *Client) RunEnrich(ctx context.Context, params EnrichParams) (model.PID, error) {
	return c.runJob(ctx, MethodRunEnrich, params)
}

// RunSetKind submits a kind change to the server and returns the job PID.
func (c *Client) RunSetKind(ctx context.Context, params SetKindParams) (model.PID, error) {
	return c.runJob(ctx, MethodRunSetKind, params)
}

// RunRemoveRoot submits taking a library out of the server's catalog and returns the job
// PID.
func (c *Client) RunRemoveRoot(ctx context.Context, params RemoveRootParams) (model.PID, error) {
	return c.runJob(ctx, MethodRunRemoveRoot, params)
}

// RunBookParts submits filing book parts by assignment to the server and returns the job PID.
func (c *Client) RunBookParts(ctx context.Context, params BookPartsParams) (model.PID, error) {
	return c.runJob(ctx, MethodRunBookParts, params)
}

// RunOrganize submits an organize pass to the server and returns the job PID. rule
// is a marshaled query rule document selecting the items to organize.
func (c *Client) RunOrganize(ctx context.Context, rule []byte, profile string) (model.PID, error) {
	return c.runJob(ctx, MethodRunOrganize, OrganizeParams{Rule: rule, Profile: profile})
}

// RunOrganizeUndo submits an undo of an organize job (Library.RunOrganizeUndo) and returns
// the undo's job PID.
func (c *Client) RunOrganizeUndo(ctx context.Context, jobPID model.PID) (model.PID, error) {
	return c.runJob(ctx, MethodRunOrganizeUndo, OrganizeUndoParams{JobPID: string(jobPID)})
}

// RunUnfold submits an unfold (Library.StartUnfold) and returns its job's PID.
func (c *Client) RunUnfold(ctx context.Context, et model.MergeEntity, keys []string, reResolve bool) (model.PID, error) {
	return c.runJob(ctx, MethodRunUnfold, UnfoldParams{EntityType: string(et), Keys: keys, ReResolve: reResolve})
}

// CancelJob asks the server to cancel a job it runs (Library.CancelJob). It returns once
// the cancel is sent to the job, which the caller follows through the job row.
func (c *Client) CancelJob(ctx context.Context, jobPID model.PID) error {
	return c.call(ctx, MethodCancelJob, CancelJobParams{JobPID: string(jobPID)}, nil)
}

// runJob is the shared submit path for the run_* methods: it returns the started
// job's PID.
func (c *Client) runJob(ctx context.Context, method string, params any) (model.PID, error) {
	var res JobStartResult
	if err := c.call(ctx, method, params, &res); err != nil {
		return "", err
	}
	return model.PID(res.JobPID), nil
}

// MaintenanceBegin asks the server to close its Library and release the write
// lock so this client can take it. The client must keep the connection open for
// the whole hand-off: closing it (or calling MaintenanceEnd) signals the server
// to reopen.
func (c *Client) MaintenanceBegin(ctx context.Context) error {
	return c.call(ctx, MethodMaintenanceBegin, nil, nil)
}

// MaintenanceEnd asks the server to reopen its Library after the client has
// released the write lock.
func (c *Client) MaintenanceEnd(ctx context.Context) error {
	return c.call(ctx, MethodMaintenanceEnd, nil, nil)
}
