// Package proxy is WaxBin's local control channel. It defines a versioned
// JSON-over-unix-socket protocol that lets a waxbin CLI redirect its mutations
// through a server (waxbin serve, or an embedding app such as WaxDeck) that
// already holds the catalog write lock, rather than failing with CodeConflict.
//
// The wire format is newline-delimited JSON frames. A request carries a protocol
// version, a method name, and opaque params. A response carries an ok flag with
// either a data payload or a typed error. Error codes map to and from waxerr.Code
// in both directions, so a proxied failure keeps its class (CodeLocked,
// CodeNotFound, and so on) and the CLI's exit-code mapping is the same whether a
// command ran locally or through the socket.
//
// The package depends only on model and waxerr, not on the waxbin facade. The
// server therefore takes its Library through the Maintainer interface and a
// handler map wired by the caller (waxbin.Serve), which avoids an import cycle and
// lets an embedder mount the handler on its own listener.
package proxy

import (
	"encoding/json"
	"errors"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// ProtocolVersion is the wire protocol version. A request carrying a different
// version is rejected, so a newer client cannot silently misdrive an older
// server. The version moves for a change an older peer would get wrong without
// noticing: an added request field an older server would answer with a default
// that loses what the caller asked for, or a result field an older client would
// read differently. An added method, result field or error field rides on the
// current version, since an older server refuses a method it does not know
// (ReasonUnknownMethod) and an older peer ignores a field it does not read. On 23 an
// error carries its reason, an added field, and fetch_chapters is an added method. On 24
// playlist_create and playlist_import_m3u8 carry a description an older server would
// drop, and playlist_set_description is an added method. On 25 the KindReport a
// run_set_kind job records maps each created item to the item it came from, where an
// older client reads a list, and carries the targets and how many it read. On 26 run_scan
// carries reResolve, which an older server would drop and scan without, and run_unfold
// and set_tags are added methods, set_tags replacing set_tag (a client asking for set_tag
// meets an unknown method); a write-back failure naming the key it is about, or a value
// lost, is an added field. Later on 26, set_art_placeholder, cancel_job and run_book_parts
// are added methods, a detach with write-back of a member whose file still owes a strip,
// which an older server refused, answers with an empty oldAlbumPid, and edit_entity's
// result carries stripsOwed, an added field. So does detach's, which an older server leaves
// out (a client reads none owed); and a detach that would leave the member on its album,
// which an older server answered as done, is refused. On 27 run_enrich carries exclude,
// which an older server would drop and then enrich what the caller asked to leave out;
// refresh_cover is an added method. On 28 lock and set_art_lock carry by, and every edit that
// can lock carries lockBy, whose lock it is: an older server would drop either and record
// somebody else's; lock_entity and unlock_entity are added methods. On 29 edit_fields,
// edit_many_fields and the entries of edit_batch carry album, which an older server would drop and
// then file the track by its names; set_trim is an added method. On 30 the force of every edit that a
// lock can refuse, and of run_set_kind, is a model.Force, a string, where it was true or false,
// and run_set_kind carries lockBy, which an older server would drop and lock the kind as a person's. On 31
// edit_fields, edit_many_fields and the entries of edit_batch carry artistIds, and edit_entity foundIds,
// which an older server would drop and then write names without their ids, or refuse the list; pay_owed is
// an added method, and a write-back failure's code and the three edits' keptIds are added fields.
const ProtocolVersion = 31

// ReasonUnknownMethod is a server's refusal of a method it does not have, which is how a
// client meets a server built before the method was added.
const ReasonUnknownMethod waxerr.Reason = "unknown_method"

// Method names for the proxied operations: the fast request/response catalog
// mutations, the reads a mutating command needs for its confirmation output, the
// two maintenance-mode control methods, and the run_* submitters for long jobs. A
// long job (scan/analyze/enrich/organize) is submitted with run_*, runs in the
// server's own process so the server is not paused, and is then followed by the
// client through the read-only job row. Maintenance mode is a separate escape
// hatch, for the few operations that have no server method such as rebuild and
// restore.
const (
	MethodPing              = "ping"
	MethodEditFields        = "edit_fields"
	MethodEditManyFields    = "edit_many_fields"
	MethodEditBatch         = "edit_batch"
	MethodSetCredits        = "set_credits"
	MethodSetCreditsBatch   = "set_credits_batch"
	MethodSetLyrics         = "set_lyrics"
	MethodSetChapters       = "set_chapters"
	MethodSetTrim           = "set_trim"
	MethodSetItemArt        = "set_item_art"
	MethodSetEntityArt      = "set_entity_art"
	MethodSetArtLock        = "set_art_lock"
	MethodSetArtPlaceholder = "set_art_placeholder"
	MethodEditEntity        = "edit_entity"
	MethodDetach            = "detach"
	MethodPayOwed           = "pay_owed"
	MethodRenameEntity      = "rename_entity"
	MethodSetAcquisition    = "set_acquisition"
	MethodClearAcquisition  = "clear_acquisition"
	MethodSetTags           = "set_tags"
	MethodLock              = "lock"
	MethodUnlock            = "unlock"
	MethodLockEntity        = "lock_entity"
	MethodUnlockEntity      = "unlock_entity"
	MethodCreateUser        = "create_user"
	MethodUsers             = "users"
	MethodMerge             = "merge"
	MethodUnfoldEntity      = "unfold_entity"
	MethodMarkMissing       = "mark_missing"
	MethodSetRating         = "set_rating"
	MethodSetStar           = "set_star"
	MethodSetEntityStar     = "set_entity_star"
	MethodSetEntityRating   = "set_entity_rating"
	MethodMarkPlayed        = "mark_played"
	MethodSetPlayed         = "set_played"
	MethodSetProgress       = "set_progress"
	MethodRecordSession     = "record_session"
	MethodPlayState         = "play_state"
	MethodProvenance        = "provenance"
	MethodPlaylistCreate    = "playlist_create"
	MethodPlaylistDelete    = "playlist_delete"
	MethodPlaylistRename    = "playlist_rename"
	MethodPlaylistImport    = "playlist_import_m3u8"
	MethodPlaylistAdd       = "playlist_add"
	MethodPlaylistRemove    = "playlist_remove"
	MethodPlaylistRemoveAt  = "playlist_remove_at"
	MethodPlaylistSetRule   = "playlist_set_rule"
	MethodPutTranscript     = "put_transcript"
	MethodFetchTranscript   = "fetch_transcript"
	MethodFetchChapters     = "fetch_chapters"
	MethodRefreshCover      = "refresh_cover"
	MethodUnfetch           = "unfetch"
	MethodPodcastRemove     = "podcast_remove"
	MethodAddRoot           = "add_root"
	MethodMaintenanceBegin  = "maintenance_begin"
	MethodMaintenanceEnd    = "maintenance_end"

	MethodSetLibraryReadOnly       = "set_library_read_only"
	MethodSetLibraryFolderFallback = "set_library_folder_fallback"

	MethodPlaylistRemoveMany     = "playlist_remove_many"
	MethodPlaylistSetOwner       = "playlist_set_owner"
	MethodPlaylistSetDescription = "playlist_set_description"

	// Server-run long jobs. The server starts the job in its own process (staying
	// available) and returns the job PID; the client tails the read-only job row.
	MethodRunScan     = "run_scan"
	MethodRunAnalyze  = "run_analyze"
	MethodRunEnrich   = "run_enrich"
	MethodRunOrganize = "run_organize"
	MethodRunSetKind  = "run_set_kind"

	MethodRunOrganizeUndo = "run_organize_undo"
	MethodRunUnfold       = "run_unfold"

	MethodRunRemoveRoot = "run_remove_root"
	MethodRunBookParts  = "run_book_parts"

	// MethodCancelJob cancels a job the server runs, by its pid; the client follows the job
	// row to its end as for any job.
	MethodCancelJob = "cancel_job"
)

// request is one wire frame from client to server.
type request struct {
	V      int             `json:"v"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// response is one wire frame from server to client. Exactly one of Data or Error
// is meaningful, selected by OK.
type response struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error *wireError      `json:"error,omitempty"`
}

// wireError is a serialized waxerr.Error: the stable code and reason plus the operation
// and message, so the client can rebuild an error that carries the same class. A typed
// cause such as a jobs.LeaseHeldError stays in the server's process; its reason is what
// crosses.
type wireError struct {
	Code   string `json:"code"`
	Op     string `json:"op,omitempty"`
	Msg    string `json:"msg"`
	Reason string `json:"reason,omitempty"`
}

// toWireError serializes err for transport, preserving its waxerr class and its text. A
// nil error yields nil.
func toWireError(err error) *wireError {
	if err == nil {
		return nil
	}
	we := &wireError{Code: string(waxerr.CodeOf(err)), Msg: err.Error(), Reason: string(waxerr.ReasonOf(err))}
	if e, ok := errors.AsType[*waxerr.Error](err); ok {
		// The client puts the op back in front of the message, so the message is the
		// error's own text after its op, cause included.
		we.Op = e.Op
		switch {
		case e.Msg != "" && e.Err != nil:
			we.Msg = e.Msg + ": " + e.Err.Error()
		case e.Msg != "":
			we.Msg = e.Msg
		case e.Err != nil:
			we.Msg = e.Err.Error()
		default:
			we.Msg = ""
		}
	}
	return we
}

// fromWireError rebuilds a *waxerr.Error carrying the wire code and reason, so
// waxerr.Is / CodeOf / ReasonOf and the CLI exit-code mapping behave the same as a local
// failure. A nil wireError yields nil.
func fromWireError(we *wireError) error {
	if we == nil {
		return nil
	}
	op := we.Op
	if op == "" {
		op = "proxy.remote"
	}
	return waxerr.New(waxerr.Code(we.Code), op, we.Msg).WithReason(waxerr.Reason(we.Reason))
}

// --- request/response payload DTOs ---

// EditFieldsParams is the edit_fields request payload. Source and Provider record where
// the values came from, so a client that fetched them is not stored as having typed
// them; an empty Source means a user edit. Lock is a model.LockChange, whose empty value
// leaves the stored lock alone, and LockBy names whose lock it sets. Album is the album the
// item goes on or off, nil for an edit that says nothing of it, and ArtistIDs the ids the edit gives
// artists by name (model.ItemFieldEdit.ArtistIDs).
type EditFieldsParams struct {
	ItemPID   string            `json:"itemPid"`
	Edits     map[string]string `json:"edits"`
	WriteBack bool              `json:"writeBack"`
	Source    string            `json:"source,omitempty"`
	Provider  string            `json:"provider,omitempty"`
	Lock      string            `json:"lock"`
	LockBy    *LockHolder       `json:"lockBy,omitempty"`
	Force     model.Force       `json:"force"`
	Album     *AlbumTarget      `json:"album,omitempty"`
	ArtistIDs map[string]string `json:"artistIds,omitempty"`
}

// AlbumTarget is a model.AlbumTarget on the wire: the pid of the album to put a track on, or off
// to take it off the one it is on.
type AlbumTarget struct {
	On  string `json:"on,omitempty"`
	Off bool   `json:"off,omitempty"`
}

// Target is what t says, nothing for a nil one.
func (t *AlbumTarget) Target() model.AlbumTarget {
	if t == nil {
		return model.AlbumTarget{}
	}
	return model.AlbumTarget{On: model.PID(t.On), Off: t.Off}
}

// NewAlbumTarget is t for the wire, nil where it says nothing.
func NewAlbumTarget(t model.AlbumTarget) *AlbumTarget {
	if !t.Named() {
		return nil
	}
	return &AlbumTarget{On: string(t.On), Off: t.Off}
}

// WriteBackFailure names one backing file whose on-disk tag write-back did not fully
// apply during a proxied edit: Lost when it was written but did not keep a value as given,
// Key naming the tag when the failure is about one, and Code which refusal it is where a client may act
// on it. It mirrors the facade's write-back
// failure so the CLI can rebuild the typed error the local path produces.
type WriteBackFailure struct {
	FilePID string `json:"filePid,omitempty"`
	Path    string `json:"path,omitempty"`
	Key     string `json:"key,omitempty"`
	Lost    bool   `json:"lost,omitempty"`
	Reason  string `json:"reason"`
	Code    string `json:"code,omitempty"`
}

// EditFieldsResult is the edit_fields response payload. A committed catalog edit
// whose write-back partially failed returns the failures here rather than as a
// transport error, matching the local semantics where the edit still stands.
type EditFieldsResult struct {
	WriteBackFailures []WriteBackFailure `json:"writeBackFailures,omitempty"`
	KeptIDs           []KeptArtistID     `json:"keptIds,omitempty"`
}

// KeptArtistID is a model.KeptArtistID on the wire: an artist who kept what they had over the id an edit
// gave them.
type KeptArtistID struct {
	Name      string `json:"name"`
	ArtistPID string `json:"artistPid"`
	Given     string `json:"given"`
	MBID      string `json:"mbid,omitempty"`
	Kept      string `json:"kept"`
}

// NewKeptArtistIDs is kept for the wire, and KeptArtistIDs what came over it.
func NewKeptArtistIDs(kept []model.KeptArtistID) []KeptArtistID {
	var out []KeptArtistID
	for _, k := range kept {
		out = append(out, KeptArtistID{Name: k.Name, ArtistPID: string(k.ArtistPID), Given: k.Given, MBID: k.MBID, Kept: string(k.Kept)})
	}
	return out
}

func KeptArtistIDs(kept []KeptArtistID) []model.KeptArtistID {
	var out []model.KeptArtistID
	for _, k := range kept {
		out = append(out, model.KeptArtistID{Name: k.Name, ArtistPID: model.PID(k.ArtistPID), Given: k.Given, MBID: k.MBID, Kept: model.ArtistIDKept(k.Kept)})
	}
	return out
}

// EditManyFieldsParams is the edit_many_fields request payload. Source, Provider, Lock, Album and
// ArtistIDs carry the same meaning as on EditFieldsParams.
type EditManyFieldsParams struct {
	ItemPIDs   []string          `json:"itemPids"`
	Edits      map[string]string `json:"edits"`
	WriteBack  bool              `json:"writeBack"`
	Source     string            `json:"source,omitempty"`
	Provider   string            `json:"provider,omitempty"`
	Lock       string            `json:"lock"`
	LockBy     *LockHolder       `json:"lockBy,omitempty"`
	Force      model.Force       `json:"force"`
	SkipLocked bool              `json:"skipLocked"`
	Album      *AlbumTarget      `json:"album,omitempty"`
	ArtistIDs  map[string]string `json:"artistIds,omitempty"`
}

// EditManyFieldsResult is the edit_many_fields response payload. The catalog batch
// is atomic; per-item write-back failures are reported here (keyed by item pid), not
// as a transport error, matching the local semantics.
type EditManyFieldsResult struct {
	Edited            []string                      `json:"edited,omitempty"`
	Skipped           []string                      `json:"skipped,omitempty"`
	WriteBackFailures map[string][]WriteBackFailure `json:"writeBackFailures,omitempty"`
	KeptIDs           []KeptArtistID                `json:"keptIds,omitempty"`
}

// ItemFieldsEdit is one entry of an edit_batch request: an item, its own field map, the
// album it goes on or off, and the ids it gives artists by name.
type ItemFieldsEdit struct {
	ItemPID   string            `json:"itemPid"`
	Fields    map[string]string `json:"fields"`
	Album     *AlbumTarget      `json:"album,omitempty"`
	ArtistIDs map[string]string `json:"artistIds,omitempty"`
}

// EditBatchParams is the edit_batch request payload: a per-item-map batch edit,
// each item carrying its own fields where edit_many_fields shares one map. The
// response reuses EditManyFieldsResult (the same atomic-batch shape). Source, Provider
// and Lock carry the same meaning as on EditFieldsParams.
type EditBatchParams struct {
	Items      []ItemFieldsEdit `json:"items"`
	WriteBack  bool             `json:"writeBack"`
	Source     string           `json:"source,omitempty"`
	Provider   string           `json:"provider,omitempty"`
	Lock       string           `json:"lock"`
	LockBy     *LockHolder      `json:"lockBy,omitempty"`
	Force      model.Force      `json:"force"`
	SkipLocked bool             `json:"skipLocked"`
}

// SetCreditsParams is the set_credits request payload. Source, Provider, Lock and
// SkipLocked carry the same meaning as on EditFieldsParams.
type SetCreditsParams struct {
	ItemPID    string      `json:"itemPid"`
	Role       string      `json:"role"`
	Names      []string    `json:"names,omitempty"`
	WriteBack  bool        `json:"writeBack"`
	Source     string      `json:"source,omitempty"`
	Provider   string      `json:"provider,omitempty"`
	Lock       string      `json:"lock"`
	LockBy     *LockHolder `json:"lockBy,omitempty"`
	Force      model.Force `json:"force"`
	SkipLocked bool        `json:"skipLocked"`
}

// SetCreditsResult is the set_credits response payload: the number of contributors
// actually stored (after trim/dedup), whether a locked credit was skipped rather than
// set (skipLocked only, where the stored count is 0), and any music write-back failures.
type SetCreditsResult struct {
	Stored            int                `json:"stored"`
	Skipped           bool               `json:"skipped,omitempty"`
	WriteBackFailures []WriteBackFailure `json:"writeBackFailures,omitempty"`
}

// ItemCreditsEdit is one entry of a set_credits_batch request: an item, the role to
// replace, and the names to credit in it.
type ItemCreditsEdit struct {
	ItemPID string   `json:"itemPid"`
	Role    string   `json:"role"`
	Names   []string `json:"names,omitempty"`
}

// SetCreditsBatchParams is the set_credits_batch request payload: several credit edits
// applied as one atomic catalog batch, each entry naming its own (item, role) pair.
// Source, Provider and Lock carry the same meaning as on EditFieldsParams.
type SetCreditsBatchParams struct {
	Items      []ItemCreditsEdit `json:"items"`
	WriteBack  bool              `json:"writeBack"`
	Source     string            `json:"source,omitempty"`
	Provider   string            `json:"provider,omitempty"`
	Lock       string            `json:"lock"`
	LockBy     *LockHolder       `json:"lockBy,omitempty"`
	Force      model.Force       `json:"force"`
	SkipLocked bool              `json:"skipLocked"`
}

// SetCreditsBatchResult is the set_credits_batch response payload. It does not reuse
// EditManyFieldsResult: that shape lists items, and a credit batch is a list of (item,
// role) pairs, so an item edited under two roles would arrive as one pid twice with
// nothing saying which slot each stood for. The entries reuse the request's shape, an
// edited one carrying the names actually stored (after trim/dedup) and a skipped one
// carrying none, so a client's result holds what the local call would have returned.
// Write-back failures stay keyed by item pid, since an item's roles are mirrored into
// its files in one pass.
type SetCreditsBatchResult struct {
	Edited            []ItemCreditsEdit             `json:"edited,omitempty"`
	Skipped           []ItemCreditsEdit             `json:"skipped,omitempty"`
	WriteBackFailures map[string][]WriteBackFailure `json:"writeBackFailures,omitempty"`
}

// SetTrimParams is the set_trim request payload, in milliseconds of the item's file. An end of 0
// is the file's, and both 0 take the trim off.
type SetTrimParams struct {
	ItemPID string `json:"itemPid"`
	StartMS int64  `json:"startMs"`
	EndMS   int64  `json:"endMs"`
}

// SetLyricsParams is the set_lyrics request payload. A nil Lyrics clears the row.
type SetLyricsParams struct {
	ItemPID string        `json:"itemPid"`
	Lyrics  *model.Lyrics `json:"lyrics,omitempty"`
	Lock    string        `json:"lock"`
	LockBy  *LockHolder   `json:"lockBy,omitempty"`
	Force   model.Force   `json:"force"`
}

// SetChaptersParams is the set_chapters request payload. An empty list clears the
// user chapters.
type SetChaptersParams struct {
	ItemPID  string          `json:"itemPid"`
	Chapters []model.Chapter `json:"chapters,omitempty"`
	Lock     string          `json:"lock"`
	LockBy   *LockHolder     `json:"lockBy,omitempty"`
	Force    model.Force     `json:"force"`
}

// SetItemArtParams is the set_item_art request payload. Empty Data clears the
// named role; an empty Role means the front cover. The image bytes travel
// base64-encoded in the JSON frame. Source, Provider and SourceURL record where the
// picture came from, so a client that fetched it itself is not stored as having chosen
// it by hand; an empty Source means a user set. Format names the image's format for a
// picture whose bytes cannot say so themselves (a BMP or TIFF cover); it is a fallback
// the decoded format beats, and it takes a short token, a bare extension, or an image
// media type. Lock is a model.LockChange, whose empty value leaves the stored lock
// alone; it governs the curation lock the named role owns, the item's "art" field for
// the front cover and "art.<role>" for an auxiliary one.
type SetItemArtParams struct {
	ItemPID   string      `json:"itemPid"`
	Role      string      `json:"role,omitempty"`
	Data      []byte      `json:"data,omitempty"`
	Source    string      `json:"source,omitempty"`
	Provider  string      `json:"provider,omitempty"`
	SourceURL string      `json:"sourceUrl,omitempty"`
	Format    string      `json:"format,omitempty"`
	Lock      string      `json:"lock"`
	LockBy    *LockHolder `json:"lockBy,omitempty"`
	Force     model.Force `json:"force"`
	WriteBack bool        `json:"writeBack"`
}

// SetItemArtResult is the set_item_art response payload. A committed cover edit whose
// on-disk embed partially failed returns the failed files here rather than as a
// transport error, matching edit_fields.
type SetItemArtResult struct {
	WriteBackFailures []WriteBackFailure `json:"writeBackFailures,omitempty"`
}

// SetEntityArtParams is the set_entity_art request payload (album/artist/... covers).
// Lock and Force govern the curation lock the named role owns, the entity's "art"
// field for the front cover and "art.<role>" for an auxiliary one, the same way
// SetItemArtParams' do for an item. Source, Provider, SourceURL and Format carry the
// same meaning there too.
type SetEntityArtParams struct {
	EntityType string      `json:"entityType"`
	EntityPID  string      `json:"entityPid"`
	Role       string      `json:"role"`
	Data       []byte      `json:"data,omitempty"`
	Source     string      `json:"source,omitempty"`
	Provider   string      `json:"provider,omitempty"`
	SourceURL  string      `json:"sourceUrl,omitempty"`
	Format     string      `json:"format,omitempty"`
	Lock       string      `json:"lock"`
	LockBy     *LockHolder `json:"lockBy,omitempty"`
	Force      model.Force `json:"force"`
	WriteBack  bool        `json:"writeBack"`
}

// SetEntityArtResult is the set_entity_art response payload: the member files an album
// cover fan-out could not embed into (empty for a non-album cover or a clean fan-out).
type SetEntityArtResult struct {
	WriteBackFailures []WriteBackFailure `json:"writeBackFailures,omitempty"`
}

// SetArtLockParams is the set_art_lock request payload: an entity's art lock in one
// role, set or cleared without touching the image. It is the mutation set_entity_art
// cannot express, since that one always writes the slot too. Lock stays a bool here,
// where it is the write itself rather than an instruction accompanying one.
//
// An omitted Role means the front cover, whose lock is the entity's whole "art" field
// and also gates enrichment's fills in the other roles, so a caller written before
// per-role locks keeps its exact meaning and its exact bytes. Spelling "front" out is
// refused instead of aliased: one lock, one home, and an alias would hide that the
// front lock does the second job.
type SetArtLockParams struct {
	EntityType string      `json:"entityType"`
	EntityPID  string      `json:"entityPid"`
	Role       string      `json:"role,omitempty"`
	Lock       bool        `json:"lock"`
	By         *LockHolder `json:"by,omitempty"`
}

// SetArtLockResult is the set_art_lock response payload: what the call actually did.
// Changed is false when the slot's own pin already said what was asked. StillLocked is
// the effective lock after the call, which on an unlock is what a caller cannot work out
// for itself: releasing one auxiliary role's pin opens nothing while the entity's whole
// "art" pin stands.
//
// The zero value is not a safe fallback, which is why this earned a protocol bump: both
// fields false is a real answer ("nothing moved, nothing holds it"), so a client that got
// no payload at all cannot tell it from one. The version gate is what keeps a peer
// without this from being asked in the first place.
type SetArtLockResult struct {
	Changed     bool `json:"changed"`
	StillLocked bool `json:"stillLocked"`
}

// SetArtPlaceholderParams is the set_art_placeholder request payload: the picture to
// mark as standing in for a cover, or unmark, by its sourceHash (or the hash it arrived
// under where it was stored scaled down).
type SetArtPlaceholderParams struct {
	Hash        string `json:"hash"`
	Placeholder bool   `json:"placeholder"`
}

// SetArtPlaceholderResult is the set_art_placeholder response payload: whether the mark
// moved.
type SetArtPlaceholderResult struct {
	Changed bool `json:"changed"`
}

// SetTagsParams is the set_tags request payload: several custom tags' ordered values on
// an item, set in one catalog write and, with WriteBack, one rewrite of each file. An
// edit with no values clears its tag. Source, Provider and Lock carry the same meaning as
// on EditFieldsParams.
type SetTagsParams struct {
	ItemPID   string      `json:"itemPid"`
	Edits     []TagEdit   `json:"edits"`
	Source    string      `json:"source,omitempty"`
	Provider  string      `json:"provider,omitempty"`
	Lock      string      `json:"lock"`
	LockBy    *LockHolder `json:"lockBy,omitempty"`
	Force     model.Force `json:"force"`
	WriteBack bool        `json:"writeBack"`
}

// TagEdit is one custom tag's new values in a set_tags request.
type TagEdit struct {
	Key    string   `json:"key"`
	Values []string `json:"values,omitempty"`
}

// SetTagsResult is the set_tags response payload: each key as stored, canonical and in
// the order given, with its value count (0 = cleared), and the files the write-back
// rewrote. A committed edit whose write-back partly failed returns the failures here,
// matching edit_fields; a failure names the key it is about, and none when the whole file
// failed.
type SetTagsResult struct {
	Tags              []StoredTag        `json:"tags"`
	Written           int                `json:"written"`
	WriteBackFailures []WriteBackFailure `json:"writeBackFailures,omitempty"`
}

// StoredTag is one key of a SetTagsResult.
type StoredTag struct {
	Key    string `json:"key"`
	Stored int    `json:"stored"`
}

// EditEntityParams is the edit_entity request payload: curation edits to one shared
// entity (artist/release_group/album). With WriteBack the fanned identifiers/sort are
// also mirrored across the entity's member files, and FoundIDs has unconfirmed ids count there
// (EntityEditOptions.FoundIDs). Source, Provider and Lock carry the
// same meaning as on EditFieldsParams.
type EditEntityParams struct {
	EntityType string            `json:"entityType"`
	EntityPID  string            `json:"entityPid"`
	Edits      map[string]string `json:"edits"`
	Source     string            `json:"source,omitempty"`
	Provider   string            `json:"provider,omitempty"`
	Lock       string            `json:"lock"`
	LockBy     *LockHolder       `json:"lockBy,omitempty"`
	Force      model.Force       `json:"force"`
	WriteBack  bool              `json:"writeBack"`
	FoundIDs   bool              `json:"foundIds,omitempty"`
}

// EntityMerge is one entity a write merged into another, model.EntityMerge on the wire.
type EntityMerge struct {
	EntityType string `json:"entityType"`
	Loser      string `json:"loser"`
	Survivor   string `json:"survivor"`
}

// EditEntityResult is the edit_entity response payload. A committed entity edit whose
// member-file fan-out partially failed returns the failed files here rather than as a
// transport error, matching edit_fields. MergedInto names the survivor when clearing an
// mbid re-keyed the entity onto a key a heuristic twin already owned, so the edited pid
// no longer exists; it is empty for every other edit. Merges names every entity the clear
// merged into another, that one included, and MovedAlbums the albums a release-group clear
// settled under a group of their own, which a client refetches to see where they went.
//
// The report's member list and cleared ids are not carried: they steer the member-file
// fan, which runs in the server's own process. StripsOwed counts the member files still
// owing an mbid clear's strip once the call is done, ValuesOwed those still holding what
// enrichment wrote by an id the album no longer has, and Written the files the write-back
// rewrote (model.EntityEditReport).
type EditEntityResult struct {
	MergedInto        string             `json:"mergedInto,omitempty"`
	Merges            []EntityMerge      `json:"merges,omitempty"`
	MovedAlbums       []string           `json:"movedAlbums,omitempty"`
	StripsOwed        int                `json:"stripsOwed,omitempty"`
	ValuesOwed        int                `json:"valuesOwed,omitempty"`
	Written           int                `json:"written,omitempty"`
	WriteBackFailures []WriteBackFailure `json:"writeBackFailures,omitempty"`
}

// RenameEntityParams is the rename_entity request payload: the keying fields of a whole
// album or release group, applied to every one of its members at once so the entity's
// identity key moves and its row stays. With WriteBack the new values are also written
// into each member file's tags. Source, Provider and Lock carry the same meaning as on
// EditFieldsParams. There is no skipLocked: skipping a locked member would break the
// coverage the in-place rename needs and split the entity instead.
type RenameEntityParams struct {
	EntityType string            `json:"entityType"`
	EntityPID  string            `json:"entityPid"`
	Fields     map[string]string `json:"fields"`
	Source     string            `json:"source,omitempty"`
	Provider   string            `json:"provider,omitempty"`
	Lock       string            `json:"lock"`
	LockBy     *LockHolder       `json:"lockBy,omitempty"`
	Force      model.Force       `json:"force"`
	WriteBack  bool              `json:"writeBack"`
}

// RenameEntityResult is the rename_entity response payload. Outcome is renamed, merged
// or refreshed. MergedInto names the survivor when a taken key folded the entity into an
// incumbent, so the pid the caller named no longer exists, and Merges names every entity
// the rename merged into another, that one included. MovedAlbums names albums that
// came out under a different release group than they went in under, which unlike
// EditEntityResult's omission a client does need: those albums' pids are what it has to
// refetch to see where they went. A committed rename whose file write-back partially
// failed returns the failed files here rather than as a transport error, matching
// edit_fields.
type RenameEntityResult struct {
	Outcome     string        `json:"outcome"`
	MergedInto  string        `json:"mergedInto,omitempty"`
	Merges      []EntityMerge `json:"merges,omitempty"`
	MovedAlbums []string      `json:"movedAlbums,omitempty"`
	Members     int           `json:"members"`
	// Credits is how many contributor-role credits moved with the rename. The per-item
	// credit edits behind it are not carried: like MemberEdits they are local to the
	// process that ran the rename, and a proxied write-back runs on the server.
	Credits           int                `json:"credits,omitempty"`
	WriteBackFailures []WriteBackFailure `json:"writeBackFailures,omitempty"`
}

// DetachParams is the detach request payload: one member of an album identified by a
// release id, moved onto the heuristic chain its own tags imply. With WriteBack the
// member's files also lose the two MusicBrainz release tags, which is what keeps the
// detach across a rescan.
type DetachParams struct {
	ItemPID   string `json:"itemPid"`
	WriteBack bool   `json:"writeBack"`
}

// PayOwedParams is the pay_owed request payload: the items whose files are to be written what they
// owe.
type PayOwedParams struct {
	ItemPIDs []string `json:"itemPids"`
}

// PayOwedResult is the pay_owed response payload, a file each for those that owed something: the
// keys it owes no more, and those it owes still with why.
type PayOwedResult struct {
	Files []PaidFile `json:"files"`
}

// PaidFile is one file of a PayOwedResult.
type PaidFile struct {
	FilePID string      `json:"filePid"`
	Path    string      `json:"path"`
	Paid    []string    `json:"paid,omitempty"`
	Unpaid  []UnpaidKey `json:"unpaid,omitempty"`
}

// UnpaidKey is an owed key a payment left, or one that was written and the file could not hold (Lost).
type UnpaidKey struct {
	Key    string `json:"key"`
	Lost   bool   `json:"lost,omitempty"`
	Reason string `json:"reason"`
	Code   string `json:"code,omitempty"`
}

// DetachResult is the detach response payload: the album the member left, the album and
// release group it landed on, and the files a write-back could not rewrite (empty
// without write-back or after a clean one). The two new pids are empty when the member
// grouped on nothing but the release id. OldAlbumPID is empty when the member was off the
// id already and the call only stripped what its file still owed; the new pids then name
// where it sits. StripsOwed counts the member's files still owing the strip of a release
// id, and ValuesOwed those of a value enrichment wrote by one (model.DetachReport).
type DetachResult struct {
	OldAlbumPID        string             `json:"oldAlbumPid"`
	NewAlbumPID        string             `json:"newAlbumPid,omitempty"`
	NewReleaseGroupPID string             `json:"newReleaseGroupPid,omitempty"`
	StripsOwed         int                `json:"stripsOwed,omitempty"`
	ValuesOwed         int                `json:"valuesOwed,omitempty"`
	WriteBackFailures  []WriteBackFailure `json:"writeBackFailures,omitempty"`
}

// SetAcquisitionParams is the set_acquisition request payload: an item's whole origin
// row, replaced authoritatively. Every field travels, an empty one included, since that
// is what separates this from the merge-wise recording path a client cannot reach.
//
// AcquiredAt keeps the "" omitempty off and rides as a decimal string, the way every
// other unix-nanosecond field on this wire does: a JSON consumer parsing numbers as
// float64 corrupts the value, and zero is the meaningful "keep the standing stamp"
// sentinel rather than an absence to elide. Lock carries no omitempty either, so "" is an
// explicit LockUnchanged rather than a field the server has to guess at.
type SetAcquisitionParams struct {
	ItemPID         string      `json:"itemPid"`
	SourceType      string      `json:"sourceType"`
	SourceURL       string      `json:"sourceUrl"`
	SourceID        string      `json:"sourceId"`
	Provider        string      `json:"provider"`
	ProviderVersion string      `json:"providerVersion"`
	AcquiredAt      int64       `json:"acquiredAt,string"`
	OptionsJSON     string      `json:"options"`
	Lock            string      `json:"lock"`
	LockBy          *LockHolder `json:"lockBy,omitempty"`
	Force           model.Force `json:"force"`
	WriteBack       bool        `json:"writeBack"`
}

// ClearAcquisitionParams is the clear_acquisition request payload. An empty Lock is
// LockUnchanged on the wire and resolves to a lock on the server, which is what makes a
// clear survive the next scan of a file that still carries the tags it came from;
// "unlock" is the explicit opt-out. With WriteBack the tags leave the file too.
type ClearAcquisitionParams struct {
	ItemPID   string      `json:"itemPid"`
	Lock      string      `json:"lock"`
	LockBy    *LockHolder `json:"lockBy,omitempty"`
	Force     model.Force `json:"force"`
	WriteBack bool        `json:"writeBack"`
}

// AcquisitionResult is the response payload shared by both acquisition curation verbs:
// the files a write-back could not rewrite, empty without write-back or after a clean
// one. It matches DetachResult, where a partial fan-out is a result rather than a
// transport error because the catalog change stands either way.
type AcquisitionResult struct {
	WriteBackFailures []WriteBackFailure `json:"writeBackFailures,omitempty"`
}

// LockHolder is whose a lock is on the wire. A request that leaves it out sets the edit's own
// lock, or on lock, lock_entity and set_art_lock a person's.
type LockHolder struct {
	Source    string `json:"source,omitempty"`
	Provider  string `json:"provider,omitempty"`
	SourceURL string `json:"sourceUrl,omitempty"`
}

func lockHolder(by *model.Attribution) *LockHolder {
	if by == nil {
		return nil
	}
	return &LockHolder{Source: string(by.Source), Provider: by.Provider, SourceURL: by.SourceURL}
}

// namedHolder leaves a holder that names nobody off a frame that means a person by that.
func namedHolder(by model.Attribution) *LockHolder {
	if by == (model.Attribution{}) {
		return nil
	}
	return lockHolder(&by)
}

// Attribution is the holder a request names, nil where it names none.
func (h *LockHolder) Attribution() *model.Attribution {
	if h == nil {
		return nil
	}
	return &model.Attribution{Source: model.ProvenanceSource(h.Source), Provider: h.Provider, SourceURL: h.SourceURL}
}

// LockParams is the lock request payload.
type LockParams struct {
	ItemPID string      `json:"itemPid"`
	Fields  []string    `json:"fields"`
	By      *LockHolder `json:"by,omitempty"`
}

// FieldsParams is the unlock request payload.
type FieldsParams struct {
	ItemPID string   `json:"itemPid"`
	Fields  []string `json:"fields"`
}

// LockEntityParams is the lock_entity request payload: fields of an artist, a release group
// or an album to lock without an edit of their values.
type LockEntityParams struct {
	EntityType string      `json:"entityType"`
	EntityPID  string      `json:"entityPid"`
	Fields     []string    `json:"fields"`
	By         *LockHolder `json:"by,omitempty"`
}

// EntityFieldsParams is the unlock_entity request payload.
type EntityFieldsParams struct {
	EntityType string   `json:"entityType"`
	EntityPID  string   `json:"entityPid"`
	Fields     []string `json:"fields"`
}

// CreateUserParams is the create_user request payload.
type CreateUserParams struct {
	Name string `json:"name"`
}

// MergeParams is the merge request payload. EntityType is a model.MergeEntity carried
// as a plain string, so a server that predates a newly mergeable type refuses it with
// CodeInvalid rather than mis-reading the frame.
type MergeParams struct {
	EntityType string   `json:"entityType"`
	Survivor   string   `json:"survivor"`
	Losers     []string `json:"losers"`
}

// UnfoldEntityParams is the unfold_entity request payload: the keys whose folds to
// forget, all of them or none.
type UnfoldEntityParams struct {
	EntityType string   `json:"entityType"`
	Keys       []string `json:"keys"`
}

// RatingParams is the set_rating request payload. Rating is nil to clear the
// rating. AsOfNS is the optional recorded-time stamp (see asOfToWire).
type RatingParams struct {
	UserPID string `json:"userPid"`
	ItemPID string `json:"itemPid"`
	Rating  *int   `json:"rating"`
	AsOfNS  int64  `json:"asOfNs,string,omitempty"`
}

// StarParams is the set_star request payload. AsOfNS is the optional recorded-time
// stamp (see asOfToWire).
type StarParams struct {
	UserPID string `json:"userPid"`
	ItemPID string `json:"itemPid"`
	Starred bool   `json:"starred"`
	AsOfNS  int64  `json:"asOfNs,string,omitempty"`
}

// EntityStarParams is the set_entity_star request payload: a per-user star on a catalog
// entity (Kind is a model.MergeEntity, narrowed to the star-able ones:
// artist|release_group|album|genre, which is less than merge accepts). AsOfNS is the
// optional recorded-time stamp, the same encoding as StarParams (see asOfToWire).
type EntityStarParams struct {
	UserPID   string `json:"userPid"`
	Kind      string `json:"kind"`
	EntityPID string `json:"entityPid"`
	Starred   bool   `json:"starred"`
	AsOfNS    int64  `json:"asOfNs,string,omitempty"`
}

// EntityRatingParams is the set_entity_rating request payload. Rating is nil to clear.
// AsOfNS is the optional recorded-time stamp (see asOfToWire).
type EntityRatingParams struct {
	UserPID   string `json:"userPid"`
	Kind      string `json:"kind"`
	EntityPID string `json:"entityPid"`
	Rating    *int   `json:"rating"`
	AsOfNS    int64  `json:"asOfNs,string,omitempty"`
}

// MarkMissingParams is the mark_missing request payload. Force skips the server's
// on-disk verification, for a client whose own view of the filesystem is the
// authoritative one (one in a different container, say, whose mounts differ from
// the server's).
type MarkMissingParams struct {
	ItemPID string `json:"itemPid"`
	Force   bool   `json:"force,omitempty"`
}

// MarkMissingResult is the mark_missing result payload: what the call did, or why
// it did nothing. It carries the outcome rather than a bool because the refusals
// differ in what they tell the caller to do next (see model.MarkMissingOutcome).
type MarkMissingResult struct {
	Outcome string `json:"outcome"`
}

// PlayStateChangeResult is the result payload for the star/rating methods
// (set_rating, set_star, set_entity_star, set_entity_rating): whether the write
// changed anything. A value-identical call or a stale replay reports false,
// matching the store's suppressed change-feed delta. One struct for all four
// because they answer the same question and a consumer switching between the item
// and entity twins should not decode two shapes.
type PlayStateChangeResult struct {
	Changed bool `json:"changed"`
}

// asOfToWire encodes an optional recorded-time stamp for the wire: nil becomes 0,
// which omitempty then drops from the frame. A real value travels as a quoted
// decimal string (the `,string` tag on AsOfNS), matching the RatingChangedNS/
// StarredChangedNS stamp encoding in importer.go: a nanosecond value can exceed
// 2^53, so a bare JSON number is not safe for a JS client, and a plain int64 with
// omitempty (0 = not provided) sidesteps the *int64-with-,string encoding footgun.
func asOfToWire(asOf *int64) int64 {
	if asOf == nil {
		return 0
	}
	return *asOf
}

// AsOf decodes a wire as-of stamp back to the optional recorded time a server hands
// the store: 0 (the omitted/absent value) becomes nil, which stamps at server-now;
// any other value points to itself. It is exported because the server dispatch lives
// outside this package (waxbin.Serve).
func AsOf(ns int64) *int64 {
	if ns == 0 {
		return nil
	}
	return &ns
}

// PlayedParams is the mark_played request payload. AsOfNS is the optional
// recorded-time stamp of the play (see asOfToWire).
type PlayedParams struct {
	UserPID  string `json:"userPid"`
	ItemPID  string `json:"itemPid"`
	Finished bool   `json:"finished"`
	AsOfNS   int64  `json:"asOfNs,string,omitempty"`
}

// SetPlayedParams is the set_played request payload: played/finished set directly
// rather than incremented. PlayCount is nil to keep the stored count, &0 to reset
// it, &n to set it exactly. AsOfNS is the optional recorded-time stamp (see
// asOfToWire); the result is a PlayStateChangeResult.
type SetPlayedParams struct {
	UserPID   string `json:"userPid"`
	ItemPID   string `json:"itemPid"`
	Played    bool   `json:"played"`
	Finished  bool   `json:"finished"`
	PlayCount *int   `json:"playCount,omitempty"`
	AsOfNS    int64  `json:"asOfNs,string,omitempty"`
}

// ProgressParams is the set_progress request payload.
type ProgressParams struct {
	UserPID    string `json:"userPid"`
	ItemPID    string `json:"itemPid"`
	PositionMS int64  `json:"positionMs"`
	AsOfNS     int64  `json:"asOfNs,string,omitempty"` // optional recorded time (see asOfToWire)
}

// RecordSessionParams is the record_session request payload: a finished session at
// its recorded times. StartedAtNS and EndedAtNS are unix nanoseconds as quoted decimal
// strings, the encoding every ns field on the wire uses (asOfToWire says why). Unlike
// an as-of stamp, StartedAtNS is required and a zero is refused rather than read as
// server-now; an EndedAtNS of 0 is omitted and means the start plus the play time.
// The result is a RecordSessionResult.
type RecordSessionParams struct {
	UserPID     string `json:"userPid"`
	ItemPID     string `json:"itemPid"`
	Client      string `json:"client,omitempty"`
	StartedAtNS int64  `json:"startedAtNs,string"`
	EndedAtNS   int64  `json:"endedAtNs,string,omitempty"`
	MsPlayed    int64  `json:"msPlayed"`
}

// RecordSessionResult is the record_session response: the pid of the logged session.
type RecordSessionResult struct {
	SessionPID string `json:"sessionPid"`
}

// StateParams is the play_state request payload.
type StateParams struct {
	UserPID string `json:"userPid"`
	ItemPID string `json:"itemPid"`
}

// ItemParams is the provenance request payload (an item pid alone).
type ItemParams struct {
	ItemPID string `json:"itemPid"`
}

// PlaylistAddParams is the playlist_add request payload.
type PlaylistAddParams struct {
	PlaylistPID string   `json:"playlistPid"`
	ItemPIDs    []string `json:"itemPids"`
}

// PlaylistCreateParams is the playlist_create request payload. A nil Rule creates
// a static playlist and a present one a smart playlist, so the kind is derived
// rather than carried: two fields that have to agree can be sent disagreeing, and
// there is nothing a caller could mean by a static playlist with a rule. Rule is a
// marshaled query rule document (the versioned envelope) like
// PlaylistSetRuleParams.Rule, parsed and validated on the server side.
type PlaylistCreateParams struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	OwnerPID    string          `json:"ownerPid,omitempty"`
	Visibility  string          `json:"visibility,omitempty"`
	Rule        json.RawMessage `json:"rule,omitempty"`
}

// PlaylistCreateResult carries the new playlist's pid, which is the whole point
// of the call: the caller cannot derive it and every follow-up needs it.
type PlaylistCreateResult struct {
	PlaylistPID string `json:"playlistPid"`
}

// PlaylistDeleteParams is the playlist_delete request payload.
type PlaylistDeleteParams struct {
	PlaylistPID string `json:"playlistPid"`
}

// PlaylistRenameParams is the playlist_rename request payload.
type PlaylistRenameParams struct {
	PlaylistPID string `json:"playlistPid"`
	Name        string `json:"name"`
}

// PlaylistSetDescriptionParams is the playlist_set_description request payload; an
// empty description clears it.
type PlaylistSetDescriptionParams struct {
	PlaylistPID string `json:"playlistPid"`
	Description string `json:"description"`
}

// PlaylistImportParams is the playlist_import_m3u8 request payload. The document
// travels whole rather than as a path, since the file is the client's and the
// server may not be able to read it; path matching against the catalog happens on
// the server, which is the half that needs the catalog.
type PlaylistImportParams struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	OwnerPID    string `json:"ownerPid,omitempty"`
	Visibility  string `json:"visibility,omitempty"`
	Document    []byte `json:"document"`
}

// PlaylistImportResult is the playlist_import_m3u8 response: the new playlist and
// what the import could not match. The unmatched paths are the reason this is not
// a bare pid, since an import that silently dropped half a file is the failure a
// caller needs to see. Merged counts lines that joined the entry before them (a book
// listed by its part files).
type PlaylistImportResult struct {
	PlaylistPID    string   `json:"playlistPid"`
	Matched        int      `json:"matched"`
	Merged         int      `json:"merged,omitempty"`
	Unmatched      int      `json:"unmatched"`
	UnmatchedPaths []string `json:"unmatchedPaths,omitempty"`
}

// PlaylistRemoveParams is the playlist_remove request payload.
type PlaylistRemoveParams struct {
	PlaylistPID string `json:"playlistPid"`
	ItemPID     string `json:"itemPid"`
}

// PlaylistRemoveAtParams is the playlist_remove_at request payload. Position is an
// index of the playlist's listing as it stands (0 is the first entry) since version 23,
// which exists for that change: a server at 22 read it as a stored position that
// removals left sparse, and would drop ExpectPID unread. A non-empty ExpectPID refuses
// the removal (conflict) when the entry holds another item or is gone.
type PlaylistRemoveAtParams struct {
	PlaylistPID string `json:"playlistPid"`
	Position    int    `json:"position"`
	ExpectPID   string `json:"expectPid,omitempty"`
}

// PlaylistRemoveManyParams is the playlist_remove_many request payload: listing indexes
// all resolved before any entry goes. ExpectPIDs is null for no guard, else one item
// pid per position that the entry must still hold (an empty pid skips that one), so an
// empty list is sent as one and refused for its length.
type PlaylistRemoveManyParams struct {
	PlaylistPID string   `json:"playlistPid"`
	Positions   []int    `json:"positions"`
	ExpectPIDs  []string `json:"expectPids"`
}

// PlaylistSetOwnerParams is the playlist_set_owner request payload; an empty OwnerPID
// selects the default user.
type PlaylistSetOwnerParams struct {
	PlaylistPID string `json:"playlistPid"`
	OwnerPID    string `json:"ownerPid"`
}

// PlaylistSetRuleParams is the playlist_set_rule request payload. Rule is a
// marshaled query rule document (the versioned envelope), opaque to this
// package; the server parses it with query.ParseRule, so validation lives on
// the server side like run_organize's rule.
type PlaylistSetRuleParams struct {
	PlaylistPID string          `json:"playlistPid"`
	Rule        json.RawMessage `json:"rule"`
}

// PutTranscriptParams is the put_transcript request payload: a caller-supplied
// transcript body for an episode. Body travels base64-encoded in the JSON frame
// (like SetItemArtParams.Data); the server-side service enforces the format
// whitelist and size cap.
type PutTranscriptParams struct {
	EpisodePID string `json:"episodePid"`
	Format     string `json:"format"`
	Body       []byte `json:"body"`
	SourceURL  string `json:"sourceUrl,omitempty"`
}

// FetchTranscriptParams is the fetch_transcript request payload. The fetch of
// the episode's declared transcript URL runs in the server process.
type FetchTranscriptParams struct {
	EpisodePID string `json:"episodePid"`
}

// FetchChaptersParams is the fetch_chapters request payload. The fetch of the
// episode's declared chapters document runs in the server process.
type FetchChaptersParams struct {
	EpisodePID string `json:"episodePid"`
}

// RefreshCoverParams is the refresh_cover request payload: the show whose feed's image is
// fetched again, which runs in the server process.
type RefreshCoverParams struct {
	PodcastPID string `json:"podcastPid"`
}

// RefreshCoverResult says whether the show's cover changed.
type RefreshCoverResult struct {
	Changed bool `json:"changed"`
}

// UnfetchParams is the unfetch request payload: the episode whose downloaded bytes
// are to be reclaimed, leaving it remote and re-fetchable.
type UnfetchParams struct {
	EpisodePID string `json:"episodePid"`
}

// UnfetchResult is the unfetch response. Unfetched is false when the episode held no
// file, which is a no-op rather than an error, so a client needs the flag to tell "I
// reclaimed these bytes" from "there was nothing to reclaim". DirsPruned counts the
// folders the unfetch emptied and removed; it rides on version 22, and an older server
// leaves it out.
type UnfetchResult struct {
	Unfetched      bool  `json:"unfetched"`
	ReclaimedBytes int64 `json:"reclaimedBytes"`
	DirsPruned     int   `json:"dirsPruned,omitempty"`
}

// PodcastRemoveParams is the podcast_remove request payload: the show to unsubscribe
// from, deleting its episodes and their downloaded files.
type PodcastRemoveParams struct {
	PodcastPID string `json:"podcastPid"`
}

// AddRootParams is the add_root request payload: a library root spec to
// register at runtime. The response is the resulting model.Library row. The
// server validates the spec against its own registered set (Library.AddRoot),
// so mode/media/profile vocabulary and defaults live server-side. Path must be
// absolute and name a folder; AllowAbsent registers one that does not exist yet, or
// whose stat does not answer in 5 s (without it such a root is CodeIO). A server that
// predates AllowAbsent registers any path, so the field rides on 22.
type AddRootParams struct {
	Path        string `json:"path"`
	Mode        string `json:"mode,omitempty"`
	Media       string `json:"media,omitempty"`
	Profile     string `json:"profile,omitempty"`
	AllowAbsent bool   `json:"allowAbsent,omitempty"`
}

// SetLibraryReadOnlyParams is the set_library_read_only request payload; the answer
// is the library row.
type SetLibraryReadOnlyParams struct {
	LibraryPID string `json:"libraryPid"`
	ReadOnly   bool   `json:"readOnly"`
}

// SetLibraryFolderFallbackParams is the set_library_folder_fallback request payload;
// the answer is the library row.
type SetLibraryFolderFallbackParams struct {
	LibraryPID string `json:"libraryPid"`
	On         bool   `json:"on"`
}

// RemoveRootParams is the run_remove_root request payload. Force removes a root the
// server was opened with. The server checks the request before starting the job, and the
// finished job's result is the model.RemoveRootReport.
type RemoveRootParams struct {
	LibraryPID string `json:"libraryPid"`
	Force      bool   `json:"force,omitempty"`
}

// ScanParams is the run_scan request payload.
type ScanParams struct {
	LibraryPID       string `json:"libraryPid,omitempty"`
	SubPath          string `json:"subPath,omitempty"`
	Force            bool   `json:"force,omitempty"`
	AdoptStampedPIDs bool   `json:"adoptStampedPids,omitempty"`
	ForceReconcile   bool   `json:"forceReconcile,omitempty"`
	IgnoreLocks      bool   `json:"ignoreLocks,omitempty"`
	ReResolve        bool   `json:"reResolve,omitempty"`
}

// AnalyzeParams is the run_analyze request payload.
type AnalyzeParams struct {
	WriteReplayGainTags bool `json:"writeReplayGainTags,omitempty"`
}

// EnrichParams is the run_enrich request payload. The scoping fields are
// additive and mutually exclusive: ItemPID scopes the pass to one item's
// enrichable targets, EntityType+EntityPID to one entity (artist,
// release_group, or album). The server validates and resolves the scope.
type EnrichParams struct {
	Force      bool   `json:"force,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	ItemPID    string `json:"itemPid,omitempty"`
	EntityType string `json:"entityType,omitempty"`
	EntityPID  string `json:"entityPid,omitempty"`
	// ForcePhases are the phases to re-ask alone, by model.EnrichPhase key; the server
	// validates.
	ForcePhases []string `json:"forcePhases,omitempty"`
	// Phases is the run's phase list, by key (empty walks every phase); the server
	// validates.
	Phases []string `json:"phases,omitempty"`
	// WriteTags asks the server to write what the pass filled back into the files.
	// Additive: an older server drops it and runs without the write-back, which is
	// the same as the default.
	WriteTags bool `json:"writeTags,omitempty"`
	// Exclude is a marshaled query rule document naming items the run leaves out (opaque
	// to this package); the server parses and checks it.
	Exclude json.RawMessage `json:"exclude,omitempty"`
}

// OrganizeParams is the run_organize request payload. Rule is a marshaled query
// rule document (opaque to this package); Profile overrides the library profile.
type OrganizeParams struct {
	Rule    json.RawMessage `json:"rule,omitempty"`
	Profile string          `json:"profile,omitempty"`
}

// OrganizeUndoParams is the run_organize_undo request payload: the organize (or undo) job
// whose moves to move back. The server checks it before starting the job, and the finished
// job's result is an organize RunResult.
type OrganizeUndoParams struct {
	JobPID string `json:"jobPid"`
}

// UnfoldParams is the run_unfold request payload: unfold_entity's, with reResolve to read
// again the files the folds kept (Library.StartUnfold). The job's result is the
// waxbin.UnfoldReport.
type UnfoldParams struct {
	EntityType string   `json:"entityType"`
	Keys       []string `json:"keys"`
	ReResolve  bool     `json:"reResolve,omitempty"`
}

// SetKindParams is the run_set_kind request payload: the items to change and the kind
// to change them to, track or book. The server checks the request before starting the
// job, and the job's result is the KindReport, its checkpoints while it runs.
type SetKindParams struct {
	ItemPIDs  []string    `json:"itemPids"`
	Kind      string      `json:"kind"`
	WriteBack bool        `json:"writeBack,omitempty"`
	Force     model.Force `json:"force,omitempty"`
	LockBy    *LockHolder `json:"lockBy,omitempty"` // whose the lock on the kind is, a person's where absent
}

// BookPartsParams is the run_book_parts request payload: the parts to file (see
// waxbin.AssignBookParts). The server checks them before starting the job, and the finished
// job's result is the waxbin.BookPartsReport.
type BookPartsParams struct {
	Changes []BookPartParams `json:"changes"`
}

// BookPartParams is one part of run_book_parts: a file into a book at a disc and part, both
// 0 for the number the file's own tags give it, or with no book to withdraw its assignment.
type BookPartParams struct {
	FilePID string `json:"filePid"`
	BookPID string `json:"bookPid,omitempty"`
	Disc    int    `json:"disc,omitempty"`
	Part    int    `json:"part,omitempty"`
}

// CancelJobParams is the cancel_job request payload.
type CancelJobParams struct {
	JobPID string `json:"jobPid"`
}

// JobStartResult is the response for a run_* method: the PID of the started job,
// which the client tails through the read-only job row.
type JobStartResult struct {
	JobPID string `json:"jobPid"`
}
