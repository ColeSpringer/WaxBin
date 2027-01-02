// Package inbox imports audio staged outside the library. Planning reads tags,
// renders destinations, checks duplicates and collisions, and totals byte cost.
// Execution performs the free-space preflight, places each file, catalogs it,
// and records an import batch with source attribution.
package inbox

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/colespringer/waxbin/identity"
	"github.com/colespringer/waxbin/internal/diskfree"
	"github.com/colespringer/waxbin/internal/fsx"
	"github.com/colespringer/waxbin/internal/pathx"
	"github.com/colespringer/waxbin/meta"
	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/organize"
	"github.com/colespringer/waxbin/scan"
	"github.com/colespringer/waxbin/waxerr"
)

// Store is the persistence the importer needs (satisfied by store/sqlite).
type Store interface {
	// FilesByEssence returns the cataloged files holding an audio essence, and
	// FileOccupants those at a display path folded for case, each saying whether it is on
	// disk and which item it backs.
	FilesByEssence(ctx context.Context, essence string) ([]model.FileOccupant, error)
	FileOccupants(ctx context.Context, displayPath string) ([]model.FileOccupant, error)
	// ItemToRestore returns the archived item cataloging a file would bring back, "" for none.
	ItemToRestore(ctx context.Context, in model.KnownAudio) (model.PID, error)
	CreateImportBatch(ctx context.Context, b *model.ImportBatch) error
	UpdateImportBatch(ctx context.Context, b *model.ImportBatch) error
	PutAcquisitionForFile(ctx context.Context, path []byte, in model.AcquisitionInput, made []model.PID) (model.PID, error)
	// BookByKey returns the book a library holds under an identity key, with its parts in
	// reading order, or nil.
	BookByKey(ctx context.Context, libraryID int64, key string) (*model.ItemView, []model.ItemFileRef, error)
	FileByPID(ctx context.Context, pid model.PID) (*model.File, error)
	ItemByPID(ctx context.Context, pid model.PID) (*model.ItemView, error)
	// FileStanding returns the item behind a file's path or audio, and AssignedPart the book a
	// host assigned the audio to, each nil for none, as a scan of the file reads them.
	FileStanding(ctx context.Context, libraryID int64, path []byte, essence, content string) (*model.FileStanding, error)
	AssignedPart(ctx context.Context, path []byte, essence, content string) (*model.AssignedPart, error)
	// RecordImport records a file before it is placed, ImportLanded marks it cataloged, with
	// what that did, and DropPending drops the record of one that was not placed. A batch's end
	// takes the rest, but for the files a crashed batch cataloged, which ImportedFiles lists.
	RecordImport(ctx context.Context, in model.ImportPending) error
	ImportLanded(ctx context.Context, pid, file model.PID, outcome string) error
	ImportedFiles(ctx context.Context, batch model.PID) ([]model.ImportedFile, error)
	DropPending(ctx context.Context, pid model.PID) error
	// RecordPending records a take-back before the file moves, and DetachFile has the catalog
	// follow and ends the record. FileOwner names the item a file backs, and RipTracks the
	// tracks a cue sheet carves out of it.
	RecordPending(ctx context.Context, in model.FilePending) error
	DetachFile(ctx context.Context, filePID model.PID, reason model.ArchiveReason, pending model.PID) (*model.DetachResult, error)
	FileOwner(ctx context.Context, filePID model.PID) (model.PID, model.ItemFileRef, error)
	RipTracks(ctx context.Context, filePID model.PID) ([]model.ItemRef, error)
	// RespellFolder follows a folder a placement renamed to another spelling.
	RespellFolder(ctx context.Context, from, to string) (int, error)
	// ArtistNames returns the name the catalog keeps for each artist match key it holds,
	// and AlbumsLed the album each file would join where it is laid out, as its scan would find
	// it, so a staged track lands beside that album under the spellings the catalog files it by.
	ArtistNames(ctx context.Context, matchKeys []string) (map[string]string, error)
	AlbumsLed(ctx context.Context, asks []model.AlbumAsk) ([]model.StandingAlbum, error)
	// KeptArt answers what the catalog would keep for a picture, keeping nothing, and its
	// mark for that picture, nil when it holds the picture undecided or not at all. Without
	// scale it decodes nothing, and a picture it has not scaled before comes back as it
	// arrived.
	KeptArt(ctx context.Context, img *model.ArtImage, scale bool) (*model.ArtImage, *bool, error)
}

// Cataloger catalogs one file after it has been placed in the managed tree, honoring
// a forced media kind (empty classifies from tags), so an acquired book forced with
// --as book is cataloged as a book even when its tags do not say so, and the book the
// import's folder rule found a file with no album a part of.
type Cataloger interface {
	ScanFileWith(ctx context.Context, lib *model.Library, path string, opts scan.FileOptions) (*scan.Result, *model.ScanItemResult, error)
	// SettleFolderCovers says what stands beside files cataloged before their folder's
	// cover was placed.
	SettleFolderCovers(ctx context.Context, lib *model.Library, files []scan.PlacedFile) int
	// SettleArtistArt takes the pictures in the artists' folders the files landed in.
	SettleArtistArt(ctx context.Context, lib *model.Library, paths []string) int
}

// Service plans and applies imports.
type Service struct {
	store     Store
	reader    meta.Reader
	cataloger Cataloger
	log       *slog.Logger
	move      func(src, dst string, still func() error) error // fsx.MoveIf; tests fail it
}

// New builds an import service.
func New(store Store, reader meta.Reader, cataloger Cataloger, log *slog.Logger) *Service {
	if reader == nil {
		reader = meta.NewReader()
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{store: store, reader: reader, cataloger: cataloger, log: log, move: fsx.MoveIf}
}

// Outcome is what an import plan would do with one file.
type Outcome string

const (
	OutcomeImport     Outcome = "import"     // bring it in
	OutcomeDuplicate  Outcome = "duplicate"  // already in the catalog (skipped under DupSkip)
	OutcomeQuarantine Outcome = "quarantine" // unreadable / undestinable / would collide; left in place
)

// HoldCode says why a staged file does not import, beside the reason that says it in
// words. A duplicate carries one too.
type HoldCode string

const (
	HoldUnreadable       HoldCode = "unreadable"         // its tags or audio could not be read
	HoldNoLibrary        HoldCode = "no-library"         // no one managed library takes its kind
	HoldDedupFailed      HoldCode = "dedup-failed"       // the duplicate check could not run
	HoldReadOnlySource   HoldCode = "read-only-source"   // a move would take it out of a read-only library
	HoldNoDestination    HoldCode = "no-destination"     // the layout renders no path for it
	HoldDuplicateCatalog HoldCode = "duplicate"          // a cataloged file on disk holds its audio
	HoldDuplicateBatch   HoldCode = "duplicate-in-batch" // an earlier file of the import holds its audio
	HoldClaimed          HoldCode = "claimed"            // an earlier file of the import takes its destination
	HoldExists           HoldCode = "exists"             // a file stands at its destination
	HoldOccupiedCase     HoldCode = "occupied-case"      // a file named apart only by case or Unicode form stands there
	HoldCataloged        HoldCode = "cataloged"          // the catalog holds its destination for a file not on disk
	HoldCollisionCheck   HoldCode = "collision-check"    // its destination could not be looked at
	HoldLinkedFolder     HoldCode = "linked-folder"      // its destination folder is reached through a link below the root
	HoldBook             HoldCode = "book-held"          // its book's own part will not land
	HoldAlbum            HoldCode = "album-held"         // a track of its album will not land, and the request holds units
	HoldReadOnlyLibrary  HoldCode = "read-only-library"  // its library was flagged read-only since the plan
	HoldLandedSince      HoldCode = "landed-since"       // its audio reached the catalog since the plan
	HoldBookGone         HoldCode = "book-gone"          // the book it is assigned to is no longer one
	HoldPlaceTaken       HoldCode = "place-taken"        // another part of its book holds its assigned place
	HoldNoPart           HoldCode = "no-part"            // an encoding given a place no part holds, in a book with a part at no number
)

// Occupant is what turned an action away: the file at Path (with the catalog's file and
// item when it holds one), or a staged file of the same import, StagedSrc.
type Occupant struct {
	Path      string    `json:"path,omitempty"`
	FilePID   model.PID `json:"filePid,omitempty"`
	ItemPID   model.PID `json:"itemPid,omitempty"`
	StagedSrc string    `json:"stagedSrc,omitempty"`
}

// Action is one planned import. A quarantine keeps the destination it would have taken
// when one was rendered; a duplicate, and a file held with its book or album (HoldUnits),
// have none.
type Action struct {
	Src     string
	Dst     string // destination under the library
	RelDst  string
	Size    int64
	Essence string
	Kind    model.Kind // classified/forced media kind (routes template + library)
	// KindForced says the request forced Kind. The cataloging scan then takes it too,
	// pinning it when the file's tags would say otherwise; a classified kind is left to
	// the scan's own rule at the destination.
	KindForced bool
	Library    *model.Library // target managed library for this file (kind-routed)
	Outcome    Outcome
	Reason     string
	// Code says why a duplicate or a quarantine does not import, and Occupant names what
	// holds its audio or its destination, when something does.
	Code     HoldCode
	Occupant *Occupant
	// Album is the book the import's folder rule found a file whose tags name no album a
	// part of, which the cataloging scan joins it to (scan.FileOptions.Album).
	Album string
	// Unit groups staged files that land together or not at all (HoldUnits): a book's
	// files always, an album's tracks when the request holds units. Joined marks a file
	// the folder rule made a part of a book, and Alternate a copy or another encoding of
	// one of a book's parts.
	Unit              string
	Joined, Alternate bool
	// BookPID names the book the catalog holds under the key a book's file is grouped by,
	// which the file joins or is held from; empty when the import would make the book, and
	// for a file refused before its book is looked up (a duplicate, an unreadable file).
	// AlbumPID names the album the catalog holds that a track of the names it is laid out by
	// joins, by the same rule, and AlbumTitle, AlbumArtist, AlbumYear and AlbumCompilation are
	// what the files beside it are laid out by: a host that placed the file by other names
	// (Place) writes these, since another spelling of the title or the album artist starts a
	// second album there and another year can move an album of one song. AlbumArtists is the
	// album's whole credit where its files list several, which files it alike. An album whose
	// every song is deleted lays nothing out: it is named, and the rest of these are empty. A
	// file its host placed by the pid of one and no name has none to join it by, and goes there
	// by an edit that puts it there (model.AlbumTarget).
	BookPID, AlbumPID       model.PID
	AlbumTitle, AlbumArtist string
	AlbumArtists            []string
	AlbumYear               int
	AlbumCompilation        bool
	// Multipart marks a file of a book that has other parts: parts the catalog holds of
	// it, other files of the plan (every file of an assigned import is a part of its
	// book), or a count of parts above one, as its assignment or the file's tags give it.
	// The one file of an assigned import with no count is marked too, since its book may
	// take more parts in later imports; only a count of one makes it the whole book.
	Multipart bool
	// Position is a book part's position in its book as the staged file gives it
	// (scan.PartPosition), which the cataloging scan keeps where the name the file is
	// placed under no longer states it.
	Position int
	// Restores names the item whose gone file held this audio, which the import brings
	// back, one that was deleted or taken back included: no file of the audio is on disk, so
	// it is no duplicate under either policy.
	Restores model.PID
	// PlaceholderCover says the picture in the file's tags stands in for a cover, which
	// the cataloging scan marks (scan.FileOptions.PlaceholderCover).
	PlaceholderCover bool
	// Assign is the assignment the cataloging scan records for a file of an assigned import
	// (Request.Assign), nil for one whose own tags and name already give its book, its place
	// and the count of parts the assignment gives, unless it is another encoding of a part.
	Assign *scan.Assignment
	// Acquisition is the origin provenance recorded on the item the file imports as, nil
	// for none. A host's acquired import gives each file its own (ImportAcquiredUnit).
	Acquisition *model.AcquisitionInput
	// stagedIn is the edge of what the folders above Src can name (stagingRoot).
	stagedIn string
}

// Assignment files an import's files into one book whatever their tags say, for an
// acquisition that names its book: the standing book BookPID names, keyed Key and titled
// Title by Author, or with no BookPID the book Title by Author keys from those alone (an
// empty Author takes, for every file, the first author a file states). Parts is how many
// parts the book has (see model.AssignedPlace), and Places gives a file its place in the
// book (model.PartPosition) by its absolute path; a file with none takes the place its tags
// and name give it. Encodings says each file Places places is another encoding of the part
// the book holds there (model.AssignedPlace.Encoding): it is named beside that part when
// the two run as long, held with its book when they do not, and a part where none stands
// unless a part of the book stands at no number (HoldNoPart).
type Assignment struct {
	BookPID       model.PID
	Key           string
	Title, Author string
	Parts         int
	Places        map[string]int
	Encodings     bool
}

// Request configures an import.
type Request struct {
	Source       string           // staging folder to import from (or a single file for PlanFile)
	Library      *model.Library   // default target managed library
	Profile      organize.Profile // layout for placed files
	DupPolicy    model.DupPolicy  // how to treat catalog duplicates
	Copy         bool             // copy (keep originals) instead of move
	ReserveBytes int64            // free-space headroom to keep on the destination
	// Route picks the target managed library for a file by its classified kind, for
	// media-typed multi-root import (a book to the audiobook root, a track to the
	// music root). When nil the file targets Library; when it returns nil for a kind
	// (none or several match) the file is quarantined, with the reason Route gives or
	// a default one.
	Route func(kind model.Kind) (*model.Library, string)
	// ProfileFor resolves the layout profile for a routed library, so a multi-root
	// import lays each file out under its own library's profile rather than one shared
	// profile. When nil, Profile is used for every file.
	ProfileFor func(lib *model.Library) organize.Profile
	// ForceKind overrides the kind rule (scan.EffectiveKind). Empty classifies by the
	// rule; the acquired single-file path forces a kind, which the cataloging scan pins
	// with a kind lock when the rule would say otherwise.
	ForceKind model.Kind
	// Inbox says Source is a configured inbox folder, which holds staged imports rather
	// than one book, so a file straight in it is in no book's folder.
	Inbox bool
	// Hold, when set, gives the reason a staged file stays where it is (a read-only
	// library holds it), or "".
	Hold func(src string) string
	// HoldUnits keeps an album's tracks where they are when one of them is quarantined,
	// before or after it has a destination, as a book's files always are when one of its
	// parts will not land, and every file with a unit when a refused file's tags cannot be
	// read (planUnits).
	HoldUnits bool
	// Acquired says the files were handed over by a host (ImportAcquired) rather than
	// staged in a folder the import owns: their folders name no book, and the import
	// carries nothing from them and removes none.
	Acquired bool
	// Assign files every file into the book it names, as its kind, whatever the files' tags
	// say, and the folder rule leaves them alone.
	Assign *Assignment
	// Places gives a track the names it is laid out by, by its absolute path.
	Places map[string]*Place
}

// Plan is a reviewable set of import actions.
type Plan struct {
	Source     string
	Library    *model.Library
	Profile    string
	Copy       bool
	DupPolicy  model.DupPolicy
	Reserve    int64
	TotalBytes int64 // bytes the importable actions would bring in
	Actions    []Action
	// Inbox says Source is a configured inbox folder (Request.Inbox), and Acquired that
	// the files were handed over (Request.Acquired), Source being the folder they share.
	Inbox, Acquired bool
}

// Importable returns the number of actions that would actually import.
func (p *Plan) Importable() int {
	n := 0
	for i := range p.Actions {
		if p.Actions[i].Outcome == OutcomeImport {
			n++
		}
	}
	return n
}

// Report summarizes an applied import. Holds names each file counted in Duplicates and
// Quarantined, the plan's refusals and those the apply's recheck made alike.
type Report struct {
	BatchPID    model.PID
	Imported    int
	Duplicates  int
	Quarantined int
	Holds       []Held
	Errored     int
	Sidecars    int // companion files (lyrics/art/...) carried in with the audio
	// DirsPruned counts the staging folders the import emptied and removed.
	DirsPruned int
	Bytes      int64
	Failures   []Failure
	// Files says what importing each file did (FileOutcome).
	Files []FileOutcome
}

// Held is a file an applied import did not bring in, with why and what held it, and the
// standing book or album it was held from (Action.BookPID, Action.AlbumPID).
type Held struct {
	Src      string    `json:"src"`
	Dst      string    `json:"dst,omitempty"`
	Outcome  Outcome   `json:"outcome"`
	Code     HoldCode  `json:"code"`
	Reason   string    `json:"reason"`
	Occupant *Occupant `json:"occupant,omitempty"`
	BookPID  model.PID `json:"bookPid,omitempty"`
	AlbumPID model.PID `json:"albumPid,omitempty"`
}

// FileOutcome is what importing one file did: the item it backs (empty for a cue rip, whose
// file backs a track per cue entry), what cataloging it did by the scan's own rule
// (scan.Verdict: a new item, a part or encoding joining a standing one, a copy of it, a
// missing one back), whether it took back a gone file's row by its audio (Relinked), the
// items it left with no file, each with the item that took it in (Absorbed), and the
// alternates it promoted on an item it left, which the import read again. AttachedAsCopy
// marks an alternate.
type FileOutcome struct {
	Path           string
	ItemPID        model.PID
	AttachedAsCopy bool
	Verdict        scan.Verdict
	Relinked       bool
	Absorbed       map[model.PID]model.PID
	Promoted       []model.PromotedFile
	// Restores is the item the planned import named (Action.Restores) whose gone file this
	// one brought back, set only when the file landed on that item, its verdict saying what
	// else the put did.
	Restores model.PID
	// Assigned says the file was filed by the import's assignment (Action.Assign).
	Assigned bool
	// Src is where the file was staged and FilePID its row, with EssenceHash the audio the plan
	// read, which is what a host asks for the file back with (Library.TakeBack).
	Src         string
	FilePID     model.PID
	EssenceHash string
}

// Failure records one import that could not be applied. Dst names where the file landed
// when it failed after the move, and is empty when it never left Src.
type Failure struct {
	Src string `json:"src"`
	Dst string `json:"dst,omitempty"`
	Err string `json:"error"`
}

// Plan walks the source folder and classifies every audio file: importable (with
// its rendered destination), a catalog duplicate, or quarantined (unreadable, no
// destination, or a destination that would collide). A source that is a link to a
// folder is walked as that folder, its files spelled under the source; a link below it
// is not followed. It does not touch disk.
func (s *Service) Plan(ctx context.Context, req Request) (*Plan, error) {
	const op = "inbox.Plan"
	if err := checkRequest(op, &req); err != nil {
		return nil, err
	}
	if abs, err := filepath.Abs(req.Source); err == nil {
		req.Source = abs
	}
	var paths []string
	walkErr := fsx.WalkRoot(req.Source, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // skip unreadable entries; the walk continues
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The litter a system leaves holds no audio, though a "._" resource fork, and a
		// netatalk .AppleDouble folder of them, carries the audio's own name; a share's
		// recycle bin holds the downloads deleted from it, and the trash of a folder that was
		// a library what was deleted from that.
		if d.IsDir() {
			if path != req.Source && scan.PassedOver(d.Name(), true) {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		if isAudio(path) && !scan.PassedOver(d.Name(), false) {
			paths = append(paths, path)
		}
		return nil
	})
	if walkErr != nil {
		return nil, waxerr.FromContext(op, walkErr, waxerr.CodeIO)
	}
	return s.PlanPaths(ctx, req, paths, req.ForceKind)
}

// PlanFile plans a single file a host handed over (not a folder) into the request's
// target library, forcing kind: the file is classified against the same duplicate and
// collision rules as a folder import. The caller has already chosen the library, so this
// targets req.Library directly.
func (s *Service) PlanFile(ctx context.Context, req Request, path string, kind model.Kind) (*Plan, error) {
	req.Acquired = true
	return s.PlanPaths(ctx, req, []string{path}, kind)
}

// PlanPaths plans the files at paths as one import, forcing kind unless it is empty: the
// body Plan and PlanFile share, and the way a host plans a unit it acquired (an album's
// tracks, a book's parts) so its files see each other. The folder rule, the artist and
// album spellings, the book numbering and the claims on destinations and audio each read
// every file of the plan at once. Source is req.Source, or for handed-over files
// (req.Acquired) the one file or the deepest folder holding them all. A path that is not
// audio, or is named twice, is refused.
func (s *Service) PlanPaths(ctx context.Context, req Request, paths []string, kind model.Kind) (*Plan, error) {
	plan, _, err := s.planPaths(ctx, "inbox.PlanPaths", req, paths, kind, nil)
	return plan, err
}

// Cover is what a file of a unit states as its cover with nothing beside it
// (scan.FileCover): the picture's hash as the catalog would keep it, empty for none, and the
// catalog's mark for that picture, nil when it holds the picture undecided or not at all.
type Cover struct {
	Src  string
	Hash string
	Mark *bool
}

// PlanCovers plans files a host handed over as one unit, as PlanPaths does, and returns with
// the plan the cover each file the plan lands states, in the order the catalog hears them:
// tracks in the plan's order, and a book's files where its first lands, the part that makes
// a new book first, then the other parts by position, then the copies and other encodings
// of parts. Each picture is looked up once and none is held: KeptCover reads one again.
func (s *Service) PlanCovers(ctx context.Context, req Request, paths []string, kind model.Kind) (*Plan, []Cover, error) {
	req.Acquired = true
	keep := &pictures{}
	plan, files, err := s.planPaths(ctx, "inbox.PlanCovers", req, paths, kind, keep)
	if err == nil {
		err = keep.err
	}
	if err != nil {
		return nil, nil, err
	}
	return plan, coversOf(files, plan.Actions, false), nil
}

// Covers is PlanCovers from the files' tags and pictures alone, with the standing book and
// album the files are filed into. It reads no audio and claims no destination, so it cannot
// tell a file the catalog holds, one held from landing, or another encoding of a part from a
// part: it takes every file it reads as landing, and every file of a book as a part.
func (s *Service) Covers(ctx context.Context, req Request, paths []string, kind model.Kind) ([]Cover, Standing, error) {
	req.Acquired = true
	keep := &pictures{tagsOnly: true}
	_, files, err := s.stage(ctx, "inbox.Covers", &req, paths, kind, keep)
	if err == nil {
		err = keep.err
	}
	if err != nil {
		return nil, Standing{}, err
	}
	actions := make([]Action, len(files))
	for i, f := range files {
		actions[i] = f.Action
	}
	return coversOf(files, actions, true), StandingOf(actions), nil
}

// Standing names the book and the album the catalog holds that a unit's files are filed
// into, the first of each its actions name (Action.BookPID, Action.AlbumPID).
type Standing struct {
	BookPID, AlbumPID model.PID
}

// StandingOf reads Standing off a unit's actions.
func StandingOf(actions []Action) Standing {
	var st Standing
	for i := range actions {
		st.BookPID = cmp.Or(st.BookPID, actions[i].BookPID)
		st.AlbumPID = cmp.Or(st.AlbumPID, actions[i].AlbumPID)
	}
	return st
}

// planPaths is PlanPaths, noting each file's picture in keep when it is set.
func (s *Service) planPaths(ctx context.Context, op string, req Request, paths []string, kind model.Kind, keep *pictures) (*Plan, []*staged, error) {
	plan, files, err := s.stage(ctx, op, &req, paths, kind, keep)
	if err != nil {
		return nil, nil, err
	}
	if req.HoldUnits {
		s.planUnits(ctx, files)
	}
	plan.Actions = s.settle(ctx, req, files)
	for i := range plan.Actions {
		if plan.Actions[i].Outcome == OutcomeImport {
			plan.TotalBytes += plan.Actions[i].Size
		}
	}
	return plan, files, nil
}

// stage is the half of a plan Covers shares: it reads the files at paths as one import,
// forcing kind unless it is empty, and returns the plan with no actions yet and the files in
// the order they land, classified, joined to the books their folders hold, spelled, aligned
// and numbered. keep, when set, notes the picture each file states.
func (s *Service) stage(ctx context.Context, op string, req *Request, paths []string, kind model.Kind, keep *pictures) (*Plan, []*staged, error) {
	if err := checkRequest(op, req); err != nil {
		return nil, nil, err
	}
	if kind != "" {
		req.ForceKind = kind
	}
	if req.Acquired {
		req.Source, req.Inbox = "", false
	}
	if a := req.Assign; a != nil && a.BookPID == "" && a.Author == "" {
		unit := *a
		unit.Author = s.unitAuthor(ctx, paths)
		req.Assign = &unit
	}
	plan := &Plan{
		Source: req.Source, Inbox: req.Inbox, Acquired: req.Acquired, Library: req.Library, Profile: req.Profile.Name,
		Copy: req.Copy, DupPolicy: req.DupPolicy, Reserve: req.ReserveBytes,
	}
	files := make([]*staged, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		if ctx.Err() != nil {
			return nil, nil, waxerr.FromContext(op, ctx.Err(), waxerr.CodeIO)
		}
		if !isAudio(path) {
			return nil, nil, waxerr.New(waxerr.CodeInvalid, op, "not a recognized audio file: "+path)
		}
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		if seen[path] {
			return nil, nil, waxerr.New(waxerr.CodeInvalid, op, "a file is named twice: "+path)
		}
		seen[path] = true
		files = append(files, s.classify(ctx, *req, path, keep))
	}
	if req.Acquired {
		plan.Source = sharedFolder(files)
		if len(files) == 1 {
			plan.Source = files[0].Src
		}
	}
	s.joinFolders(*req, files)
	spelling, err := s.spellings(ctx, files)
	if err != nil {
		return nil, nil, err
	}
	if err := s.alignAlbums(ctx, *req, files, spelling); err != nil {
		return nil, nil, err
	}
	numbered := s.numberBooks(ctx, files, spelling, keep.readsAudio())
	if req.Assign != nil {
		for _, f := range files {
			f.Multipart = f.Multipart || len(files) > 1 || f.partCount() != 1
		}
	}
	return plan, numbered, nil
}

// keptPicture is what the catalog would keep of the picture a file states: its hash, empty
// for none, and its mark (Cover).
type keptPicture struct {
	hash string
	mark *bool
}

// pictures notes what the catalog would keep of the picture each file of a unit states,
// looking each picture up once and holding none (PlanCovers). A tags-only plan reads no more
// of a file than its tags and pictures (Covers). err is the first lookup that failed.
type pictures struct {
	tagsOnly bool
	kept     map[string]keptPicture // by the hash a picture arrived under
	err      error
}

// readsAudio reports whether a plan keeping p reads the files' audio, as all but a
// tags-only one do.
func (p *pictures) readsAudio() bool { return p == nil || !p.tagsOnly }

// note returns what the catalog would keep of img.
func (p *pictures) note(ctx context.Context, store Store, img *model.ArtImage) keptPicture {
	if img == nil || p.err != nil {
		return keptPicture{}
	}
	if k, ok := p.kept[img.Hash]; ok {
		return k
	}
	kept, mark, err := store.KeptArt(ctx, img, false)
	if err != nil {
		p.err = err
		return keptPicture{}
	}
	k := keptPicture{mark: mark}
	if kept != nil {
		k.hash = kept.Hash
	}
	if p.kept == nil {
		p.kept = map[string]keptPicture{}
	}
	p.kept[img.Hash] = k
	return k
}

// KeptCover reads the cover the file at path states with nothing beside it (scan.FileCover)
// from its tags alone, as the catalog would keep it (Store.KeptArt with scale), nil for none.
func (s *Service) KeptCover(ctx context.Context, path string, scale bool) (*model.ArtImage, error) {
	fm, err := s.readTags(ctx, path)
	if err != nil {
		return nil, err
	}
	kept, _, err := s.store.KeptArt(ctx, scan.FileCover(fm.CoverArt), scale)
	return kept, err
}

// coversOf lists the covers the files of a plan state (PlanCovers), actions being the files'
// in the order they land, all taking every file as landing. A book's files are listed where
// its first lands, by the order its item hears them (model.StatedFront): the file that makes
// a new book, its primary, first; then the book's other parts by position, then its copies
// and other encodings by the position of their part, each in the order it lands.
func coversOf(files []*staged, actions []Action, all bool) []Cover {
	lands := func(i int) bool { return all || actions[i].Outcome == OutcomeImport }
	var out []Cover
	listed := map[string]bool{}
	for i := range actions {
		a := &actions[i]
		switch {
		case !lands(i):
		case a.Kind != model.KindBook || !strings.HasPrefix(a.Unit, "book\x00"):
			out = append(out, files[i].said())
		case !listed[a.Unit]:
			listed[a.Unit] = true
			var book []int
			for j := i; j < len(actions); j++ {
				if actions[j].Unit == a.Unit && lands(j) {
					book = append(book, j)
				}
			}
			rest := book
			if a.BookPID == "" {
				rest = book[1:]
			}
			slices.SortStableFunc(rest, func(x, y int) int {
				if actions[x].Alternate != actions[y].Alternate {
					if actions[x].Alternate {
						return 1
					}
					return -1
				}
				return cmp.Compare(actions[x].Position, actions[y].Position)
			})
			for _, j := range book {
				out = append(out, files[j].said())
			}
		}
	}
	return out
}

// unitAuthor is the first author the files at paths state, in order, the one a book named by
// its title alone takes for all of them, so files that disagree still key one book.
func (s *Service) unitAuthor(ctx context.Context, paths []string) string {
	for _, path := range paths {
		fm, err := s.readTags(ctx, path)
		if err != nil {
			continue
		}
		if a := cmp.Or(strings.TrimSpace(fm.Tags.AlbumArtist), strings.TrimSpace(fm.Tags.Artist)); a != "" {
			return a
		}
	}
	return ""
}

// readTags reads a file's tags, leaving its audio unread where the reader can.
func (s *Service) readTags(ctx context.Context, path string) (*meta.FileMeta, error) {
	return meta.ReadTags(ctx, s.reader, path)
}

// resolveLibrary picks the managed library a file targets. When a Route is set it is
// authoritative: a nil result means the kind has no unambiguous managed library (none
// matches, or several do), so the file is quarantined rather than silently sent to the
// default library. With no Route, every file targets the request's default Library.
func resolveLibrary(req Request, kind model.Kind) (*model.Library, string) {
	if req.Route != nil {
		return req.Route(kind)
	}
	return req.Library, ""
}

// Refuse turns an action away under outcome for code, naming what holds it. A refused
// action restores nothing, and it keeps the destination it rendered only when held there
// or by its library or source (keepsDestination), so the plan still says where it would
// have landed; a duplicate, a file held with its unit, and one with no library or no
// destination keep none.
func (a *Action) Refuse(outcome Outcome, code HoldCode, reason string, occ *Occupant) {
	a.Outcome, a.Code, a.Reason, a.Occupant, a.Restores = outcome, code, reason, occ, ""
	if !code.keepsDestination() {
		a.Dst, a.RelDst = "", ""
	}
}

// keepsDestination says whether an action held for c keeps the destination it rendered:
// held by what stands there or the check of it, or by a read-only library or source.
func (c HoldCode) keepsDestination() bool {
	switch c {
	case HoldClaimed, HoldExists, HoldOccupiedCase, HoldCataloged, HoldCollisionCheck, HoldReadOnlySource, HoldReadOnlyLibrary:
		return true
	}
	return false
}

// batchClaims tracks the destinations and essences earlier actions of one import plan
// claimed, each with the staged file that claimed it, and lists destination folders once.
type batchClaims struct {
	dst     map[string]string
	essence map[string]string
	ls      *fsx.Lister
}

// file is the staged file as model.OtherEncoding and model.CompareQuality read it.
func (s *staged) file() model.File {
	return model.File{EssenceHash: s.Essence, Codec: s.tags.Codec, SampleRate: s.tags.SampleRate,
		BitDepth: s.tags.BitDepth, Bitrate: s.tags.Bitrate, DurationMS: s.tags.DurationMS}
}

// encodes says the import assigns the staged file as another encoding of the part at its
// place (Assignment.Encodings).
func (s *staged) encodes() bool { return s.Assign != nil && s.Assign.Encoding }

// staged is a file classified for import before its destination is settled: its tags as
// read and as its destination renders from them and, for a book, the book's key and the
// file's position in it.
type staged struct {
	Action
	raw, tags   model.Tags
	prof        organize.Profile
	book        string
	place       int
	placeStated bool
	placeGiven  bool   // place is the one the import's assignment gives the file
	rel         string // the rendered destination before any part number
	kindLocked  bool   // the item its audio backs has the kind pinned
	at          *Place // the names a host lays the track out by
	// cover is what the catalog would keep of the picture the file states (scan.FileCover),
	// noted for PlanCovers and Covers.
	cover keptPicture
}

// said is the cover the staged file states.
func (s *staged) said() Cover { return Cover{Src: s.Src, Hash: s.cover.hash, Mark: s.cover.mark} }

// classify decides one file's media kind, target library and rendered destination, or
// that it is a catalog duplicate or cannot be imported, noting the picture the file states in
// keep when it is set. A tags-only plan reads no audio, so it looks for no duplicate.
func (s *Service) classify(ctx context.Context, req Request, path string, keep *pictures) *staged {
	st := &staged{Action: Action{Src: path, Size: onDiskSize(path)}}
	a := &st.Action
	if info, err := os.Stat(pathx.Long(path)); err != nil || !info.Mode().IsRegular() {
		reason := "unreadable: not a file"
		if err != nil {
			reason = "unreadable: " + err.Error()
		}
		a.Refuse(OutcomeQuarantine, HoldUnreadable, reason, nil)
		return st
	}

	read := s.reader.Read
	if !keep.readsAudio() {
		read = s.readTags
	}
	fm, err := read(ctx, path)
	if err != nil {
		a.Refuse(OutcomeQuarantine, HoldUnreadable, "unreadable: "+err.Error(), nil)
		return st
	}
	if keep != nil {
		st.cover = keep.note(ctx, s.store, scan.FileCover(fm.CoverArt))
	}
	// Determine the media kind (forced for an acquired file, else by the scan's rule, with
	// the target library when no route picks one by kind) and route to the matching managed
	// library, so a book lands in the audiobook root and a track in the music root.
	kind := req.ForceKind
	if req.Assign != nil {
		kind = model.KindBook
	}
	if kind == "" {
		var target *model.Library
		if req.Route == nil {
			target = req.Library
		}
		// The scan at the destination keeps a kind somebody pinned on the item of the audio.
		var lock model.Kind
		if fm.EssenceHash != "" {
			standing, err := s.store.FileStanding(ctx, req.Library.ID, []byte(path), fm.EssenceHash, "")
			if err != nil {
				a.Refuse(OutcomeQuarantine, HoldDedupFailed, "dedup check failed: "+err.Error(), nil)
				return st
			}
			if standing != nil && standing.KindLocked {
				lock, st.kindLocked = standing.Kind, true
			}
		}
		kind = scan.EffectiveKind(&fm.Tags, target, "", lock)
	}
	a.Kind, a.KindForced = kind, req.ForceKind != ""
	st.raw = fm.Tags
	// A file renders under the names the scan at its destination will catalog it with.
	root := stagingRoot(req.Source, path)
	a.stagedIn = root
	if kind == model.KindTrack {
		meta.DisplayFallbacks(&fm.Tags, root, path, fm.TitleFromName)
		if st.at = req.Places[path]; st.at != nil {
			st.at.lay(&fm.Tags)
		}
	} else {
		own, ownPlace := assignedTags(req.Assign, &fm.Tags, root, path)
		meta.PromoteBookFields(&fm.Tags)
		st.book = scan.BookIdentityKey(fm.Tags)
		st.place, st.placeStated = scan.PartPosition(&fm.Tags, root, path)
		if asg := req.Assign; asg != nil {
			// Tags that name another book, if any, say nothing of this one's identity.
			fm.Tags.ASIN, fm.Tags.ISBN, fm.Tags.Edition, fm.Tags.MBReleaseID = "", "", "", ""
			st.book = cmp.Or(asg.Key, scan.BookIdentityKey(fm.Tags))
			place, numbered := asg.Places[path]
			if numbered {
				st.place, st.placeStated, st.placeGiven = place, true, true
			}
			// An encoding's assignment is recorded whatever its tags say, since it alone pairs
			// the file with its part.
			encoding := asg.Encodings && numbered
			if encoding || own != st.book || numbered && ownPlace != place || asg.Parts > 0 && st.raw.TrackTotal != asg.Parts {
				a.Assign = &scan.Assignment{BookPID: asg.BookPID, Title: asg.Title, Author: asg.Author, Total: asg.Parts, Encoding: encoding}
				if numbered {
					a.Assign.Position = &place
				}
			}
		}
		a.Position = st.place
	}
	st.tags = fm.Tags
	lib, reason := resolveLibrary(req, kind)
	if lib == nil {
		if reason == "" {
			reason = "no unambiguous managed library for kind " + string(kind)
		}
		a.Refuse(OutcomeQuarantine, HoldNoLibrary, reason, nil)
		return st
	}
	a.Library = lib
	if keep.readsAudio() && !s.lookUpAudio(ctx, req, st, fm, path, kind, lib) {
		return st
	}
	if req.Hold != nil {
		if reason := req.Hold(path); reason != "" {
			a.Refuse(OutcomeQuarantine, HoldReadOnlySource, reason, nil)
			return st
		}
	}

	// Render the destination under the routed library's own profile (multi-root import
	// may target several libraries with different profiles), falling back to the shared
	// request profile.
	prof := req.Profile
	if req.ProfileFor != nil {
		prof = req.ProfileFor(lib)
	}
	st.prof = prof
	rel, err := organize.RenderRelPath(prof, acquiredItemView(fm.Tags, path, kind))
	if err != nil {
		a.Refuse(OutcomeQuarantine, HoldNoDestination, "no destination: "+err.Error(), nil)
		return st
	}
	st.rel, a.RelDst, a.Outcome = rel, rel, OutcomeImport
	return st
}

// lookUpAudio keys a classified file by its audio and looks the audio up in the catalog,
// reporting whether the file may still import: a cataloged file of the audio on disk makes
// it a duplicate under DupSkip, and one that is gone is the file of an item the import
// restores, under either policy.
func (s *Service) lookUpAudio(ctx context.Context, req Request, st *staged, fm *meta.FileMeta, path string, kind model.Kind, lib *model.Library) bool {
	a := &st.Action
	// Match the scanner's essence rule so the duplicate check sees the same key the
	// catalog stores: the audio essence, or the content hash when there is none.
	essence := fm.EssenceHash
	if essence == "" {
		if ch, herr := identity.ContentHash(path); herr == nil {
			essence = ch
		}
	}
	a.Essence = essence
	if essence == "" {
		return true
	}
	occ, err := s.store.FilesByEssence(ctx, essence)
	if err != nil {
		a.Refuse(OutcomeQuarantine, HoldDedupFailed, "dedup check failed: "+err.Error(), nil)
		return false
	}
	held, gone := heldAudio(occ, kind, lib.ID)
	switch {
	case held != nil && req.DupPolicy == model.DupSkip:
		a.Refuse(OutcomeDuplicate, HoldDuplicateCatalog, "audio already in the catalog", occupantOf(*held))
		return false
	case held == nil && gone != nil:
		a.Restores = gone.ItemPID
	case held == nil:
		known := model.KnownAudio{Kind: kind, Key: identity.TrackKey(fm.Tags.MBID, essence), Essence: essence}
		if kind == model.KindBook {
			known.Key, known.Title = st.book, scan.BookTitle(fm.Tags)
			_, known.Author = scan.BookAuthor(fm.Tags)
		}
		if a.Restores, err = s.store.ItemToRestore(ctx, known); err != nil {
			a.Refuse(OutcomeQuarantine, HoldDedupFailed, "dedup check failed: "+err.Error(), nil)
			return false
		}
	}
	return true
}

// settle decides each staged file's destination in the order the files will land: a
// second staged copy of audio another file claimed is a duplicate under DupSkip, and a
// destination another staged file claimed, one a file stands at or beside under another
// case, or one the catalog holds for other audio is quarantined, keeping the destination.
func (s *Service) settle(ctx context.Context, req Request, files []*staged) []Action {
	// Claims made within this import: destinations (so two staged files never
	// target the same path) and audio essences (so under DupSkip two staged copies
	// of the same recording don't both import even when their tags, and thus their
	// destinations, differ).
	claims := &batchClaims{dst: map[string]string{}, essence: map[string]string{}, ls: fsx.NewLister()}
	out := make([]Action, len(files))
	for i, f := range files {
		a := f.Action
		if a.Outcome == OutcomeImport {
			s.claim(ctx, req, &a, claims)
		}
		out[i] = a
	}
	HoldUnits(out)
	return out
}

// claim takes an importable action's destination and audio for this import, or turns it
// into a duplicate or a quarantine.
func (s *Service) claim(ctx context.Context, req Request, a *Action, claims *batchClaims) {
	// A second staged copy of the same recording (possibly tagged differently, so a
	// different destination) is still a duplicate under skip.
	if first, ok := claims.essence[a.Essence]; ok && a.Essence != "" && req.DupPolicy == model.DupSkip {
		a.Refuse(OutcomeDuplicate, HoldDuplicateBatch, "duplicate of another file in this import", &Occupant{StagedSrc: first})
		return
	}
	a.Dst = filepath.Join(string(a.Library.Root), a.RelDst)
	key := pathx.CollisionKey(a.Dst)
	if first, ok := claims.dst[key]; ok {
		a.Refuse(OutcomeQuarantine, HoldClaimed, "destination already claimed by another staged file", &Occupant{Path: a.Dst, StagedSrc: first})
		return
	}
	occ, err := s.store.FileOccupants(ctx, a.Dst)
	if err != nil {
		a.Refuse(OutcomeQuarantine, HoldCollisionCheck, "collision check failed: "+err.Error(), nil)
		return
	}
	if code, reason, o := DestinationHold(claims.ls, a, occ); code != "" {
		a.Refuse(OutcomeQuarantine, code, reason, o)
		return
	}
	claims.dst[key] = a.Src
	if a.Essence != "" {
		claims.essence[a.Essence] = a.Src
	}
}

// restored is the item an import planned to restore (Action.Restores) when its file landed
// on it: the item the put names, or for a cue rip's file, whose put names no one item, an
// item the file backs now.
func (s *Service) restored(ctx context.Context, restores model.PID, dst string, out *model.ScanItemResult) model.PID {
	if restores == "" {
		return ""
	}
	if out.ItemPID != "" {
		if out.ItemPID == restores {
			return restores
		}
		return ""
	}
	occ, err := s.store.FileOccupants(ctx, dst)
	if err != nil {
		s.log.Warn("import: reading what a restored rip backs", "dst", dst, "err", err)
		return ""
	}
	for _, o := range occ {
		if o.ItemPID == restores {
			return restores
		}
	}
	return ""
}

// DestinationHold says what holds an action's destination, given the cataloged files at
// it folded for case (Store.FileOccupants): a file standing there or beside it under
// another case, which its folder's listing shows on any filesystem, or a cataloged file
// whose path differs only by case, which would coexist here on Linux but collide on a
// case-insensitive filesystem. A gone file of the staged file's own audio is the row the
// import takes back, while another item's gone file still holds its path, which a
// different file landing there would take over. A destination folder reached through a
// link below the library root is held too, since a scan would never catalog the file
// there. A plan and its apply check alike by it.
func DestinationHold(ls *fsx.Lister, a *Action, occ []model.FileOccupant) (HoldCode, string, *Occupant) {
	if fsx.SameFile(a.Src, a.Dst) {
		return HoldExists, "the file is already at its destination", occupantAt(a.Dst, occ)
	}
	if link, ok := fsx.LinkBelow(a.Library.RootPath(), filepath.Dir(a.Dst)); ok {
		return HoldLinkedFolder, "destination folder is reached through a link below the library root, which a scan does not follow: " + link, &Occupant{Path: a.Dst}
	}
	path, exact, err := ls.Occupant(a.Src, a.Dst)
	switch {
	case err != nil:
		return HoldCollisionCheck, "destination cannot be looked at: " + err.Error(), &Occupant{Path: a.Dst}
	case path != "" && exact:
		return HoldExists, "destination already exists in the library", occupantAt(path, occ)
	case path != "":
		return HoldOccupiedCase, "destination differs only by case from " + path, occupantAt(path, occ)
	}
	for _, o := range occ {
		switch {
		case !o.OnDisk && a.Essence != "" && o.Essence == a.Essence:
		case o.OnDisk:
			return HoldOccupiedCase, "destination case-collides with the cataloged file " + o.DisplayPath, occupantOf(o)
		default:
			return HoldCataloged, "destination is held in the catalog by " + heldBy(o) + ", which is not on disk", occupantOf(o)
		}
	}
	return "", "", nil
}

// Execute applies a plan: a free-space preflight first, then each importable file is
// placed and cataloged, and the import batch is recorded for later review. A per-file
// failure is tallied and does not abort the run.
func (s *Service) Execute(ctx context.Context, plan *Plan) (*Report, error) {
	const op = "inbox.Execute"
	// A plan can span managed roots (a book to the audiobook root, a track to the
	// music root), so each destination volume is checked for what it receives.
	if err := preflightPlan(plan, osVolumes); err != nil {
		return nil, err
	}

	batch := &model.ImportBatch{
		Source: plan.Source, LibraryID: plan.Library.ID,
		State: model.ImportRunning,
	}
	if err := s.store.CreateImportBatch(ctx, batch); err != nil {
		return nil, err
	}
	rep := &Report{BatchPID: batch.PID}

	var done landings
	settle := func() {
		root := filepath.Dir(plan.Source)
		if plan.Inbox {
			root = plan.Source
		}
		covers, pruned := s.settleLandings(ctx, &done, plan.Source, root, plan.Copy, plan.Acquired)
		rep.Sidecars += covers
		rep.DirsPruned += pruned
	}
	sib := organize.NewSiblings()
	spellers := map[int64]*fsx.Speller{}
	speller := func(lib *model.Library) *fsx.Speller {
		if spellers[lib.ID] == nil {
			spellers[lib.ID] = fsx.NewSpeller(string(lib.Root), func(from, to string) error {
				_, err := s.store.RespellFolder(context.WithoutCancel(ctx), from, to)
				return err
			})
		}
		return spellers[lib.ID]
	}
	for i := range plan.Actions {
		if ctx.Err() != nil {
			settle()
			s.finalize(ctx, batch, rep, model.ImportFailed)
			return rep, waxerr.FromContext(op, ctx.Err(), waxerr.CodeIO)
		}
		a := &plan.Actions[i]
		switch a.Outcome {
		case OutcomeDuplicate, OutcomeQuarantine:
			if a.Outcome == OutcomeDuplicate {
				rep.Duplicates++
			} else {
				rep.Quarantined++
			}
			rep.Holds = append(rep.Holds, Held{Src: a.Src, Dst: a.Dst, Outcome: a.Outcome, Code: a.Code, Reason: a.Reason, Occupant: a.Occupant,
				BookPID: a.BookPID, AlbumPID: a.AlbumPID})
		case OutcomeImport:
			lib := a.Library
			if lib == nil {
				lib = plan.Library
			}
			sidecars, outcome, err := s.importOne(ctx, plan, batch.ID, a, lib, speller(lib), sib)
			if err != nil {
				rep.Errored++
				rep.Sidecars += sidecars
				rep.Failures = append(rep.Failures, Failure{Src: a.Src, Dst: outcome.Path, Err: err.Error()})
				s.log.Warn("import failed", "src", a.Src, "dst", a.Dst, "err", err)
				continue
			}
			rep.Files = append(rep.Files, outcome)
			rep.Imported++
			rep.Bytes += a.Size
			rep.Sidecars += sidecars
			done.add(lib, a.Src, a.Dst, outcome.FilePID)
		}
	}
	settle()
	s.finalize(ctx, batch, rep, model.ImportDone)
	return rep, nil
}

// placeCovers carries the staging directories' covers into the managed tree. A
// copy-mode import never removes a staging cover, so the plan's copy flag overrides the
// move the batch plan would otherwise make.
func (s *Service) placeCovers(moves []organize.CoverMove, copyMode bool) int {
	moved := 0
	for _, m := range moves {
		switch err := fsx.MoveOrCopy(m.Src, m.Dst, m.Copy || copyMode); {
		case err == nil:
			moved++
		case errors.Is(err, fsx.ErrExist):
			s.log.Warn("inbox cover not placed: destination exists", "src", m.Src, "dst", m.Dst)
		default:
			s.log.Warn("inbox cover placement failed", "src", m.Src, "dst", m.Dst, "err", err)
		}
	}
	return moved
}

// pruneStaging removes the staging folders the import emptied, and any folder above them
// then empty, below the staging root only; a companion left in one follows its audio as
// organize.FolderDisposal says.
func (s *Service) pruneStaging(root string, placed []organize.SidecarMove) int {
	dirs := make([]string, 0, len(placed))
	for _, m := range placed {
		dirs = append(dirs, filepath.Dir(m.Src))
	}
	dispose, undo := followAudio(placed, func(string) string { return root })
	return len(fsx.PruneAll(dirs, func(string) fsx.PruneOptions {
		opts := organize.PruneOptions(root, dispose)
		opts.Undo = undo
		return opts
	}, func(dir string, err error) { s.log.Warn("pruning an emptied staging folder", "dir", dir, "err", err) }))
}

// carrySidecar carries a file's sidecar with it, copying one it shares. The last of the files
// that shared one finds the copy the first took to where they both went, and drops its own.
func carrySidecar(m organize.SidecarMove) error {
	err := fsx.MoveOrCopy(m.Src, m.Dst, m.Shared)
	if errors.Is(err, fsx.ErrExist) && !m.Shared && sameBytes(m.Src, m.Dst) {
		return fsx.Remove(m.Src)
	}
	return err
}

// sameBytes reports whether two files hold the same bytes, no for one that cannot be read.
func sameBytes(a, b string) bool {
	if onDiskSize(a) != onDiskSize(b) || fsx.SameFile(a, b) {
		return false
	}
	same, err := fsx.CopyOfStart(a, b)
	return err == nil && same
}

// followAudio is organize.FolderDisposal, dropping a companion whose very bytes stand already
// where it would go, as the cover does that an earlier import of part of the folder left there.
func followAudio(placed []organize.SidecarMove, root func(src string) string) (dispose, undo func(string) error) {
	d := organize.FolderDisposal(placed, root)
	dropped := map[string]string{}
	dispose = func(p string) error {
		err := d.Dispose(p)
		if !errors.Is(err, fsx.ErrKeep) {
			return err
		}
		dst, ok := d.Target(p)
		if !ok || !sameBytes(p, dst) {
			return err
		}
		if rerr := fsx.Remove(p); rerr != nil {
			return rerr
		}
		dropped[p] = dst
		return nil
	}
	undo = func(p string) error {
		if dst, ok := dropped[p]; ok {
			return fsx.Copy(dst, p)
		}
		return d.Undo(p)
	}
	return dispose, undo
}

// importOne places one file in the managed tree with its sidecars beside it, catalogs it
// under its target library, and records any acquisition provenance. The sidecars come
// first because cataloging reads them: a cue sheet carves the rip only while it is beside
// the file. What it is about to do is recorded first, so the next open finishes or rolls
// back a file a crash cut off (FinishCutOff). It returns the number of sidecars placed and
// what cataloging the file did, whose Path is set once the file has landed, a failure after
// the move included.
func (s *Service) importOne(ctx context.Context, plan *Plan, batch int64, a *Action, lib *model.Library, sp *fsx.Speller, sib *organize.Siblings) (int, FileOutcome, error) {
	outcome := FileOutcome{Assigned: a.Assign != nil, Src: a.Src, EssenceHash: a.Essence}
	d := detailOf(plan, a)
	pending, err := d.pending(batch, lib, a)
	if err != nil {
		return 0, outcome, err
	}
	// A canceled import stops between files: from here on this one is taken in however the
	// caller has given up on the batch.
	settled := context.WithoutCancel(ctx)
	if err := s.store.RecordImport(settled, pending); err != nil {
		return 0, outcome, err
	}
	err = os.MkdirAll(pathx.Long(filepath.Dir(a.Dst)), 0o755)
	if err != nil {
		err = waxerr.Wrap(waxerr.CodeIO, "inbox.import", err)
	} else {
		err = placeFile(sp, a.Src, a.Dst, plan.Copy)
	}
	if err != nil {
		if derr := s.store.DropPending(settled, pending.PID); derr != nil {
			s.log.Warn("dropping the record of a file that was not placed", "src", a.Src, "err", derr)
		}
		return 0, outcome, err
	}
	outcome.Path = a.Dst
	sidecars, err := s.catalogPlaced(settled, d, lib, a.Src, a.Dst, sib, &outcome)
	if err != nil {
		return sidecars, outcome, err
	}
	if err := s.landed(settled, pending.PID, outcome); err != nil {
		s.log.Warn("recording that a file was cataloged", "dst", a.Dst, "err", err)
	}
	return sidecars, outcome, nil
}

// catalogPlaced catalogs a file that has been placed at dst from src, by the import's detail
// of it, and fills in what that did. It returns the number of sidecars placed with the file.
func (s *Service) catalogPlaced(ctx context.Context, d importDetail, lib *model.Library, src, dst string, sib *organize.Siblings, outcome *FileOutcome) (int, error) {
	// The file's own companions land beside it before it is cataloged, so the scan reads
	// the file as the next one would: a cue sheet carves the rip it describes, and lyrics
	// and per-track art come in with the audio rather than at the next scan.
	if !d.Copy {
		sib.Left(src)
	}
	sidecars := s.relocateSidecars(d.Copy, src, dst, sib)
	res, out, err := s.cataloger.ScanFileWith(ctx, lib, dst, d.options())
	if err != nil {
		return sidecars, err
	}
	var made []model.PID
	if out != nil {
		outcome.ItemPID, outcome.AttachedAsCopy, outcome.FilePID = out.ItemPID, out.AttachedAsCopy, out.FilePID
		outcome.Verdict, outcome.Relinked, outcome.Promoted = scan.VerdictOf(out), out.Relinked, out.Promoted
		outcome.Restores = s.restored(ctx, d.Restores, dst, out)
		made = out.Made
	}
	// The scan's own result settles every fold it made, a promoted alternate's re-read
	// included.
	if res != nil {
		outcome.Absorbed = res.Absorbed
	}
	// Record origin provenance on the item that now backs the placed file. This is
	// attribution only: a failure to record it must not fail an import whose audio
	// already landed and cataloged. A file that joined an existing item as a copy
	// records none, since that item was acquired before it, and an item that stood before
	// the file, or took one in, keeps its origin and takes from the event only what its
	// record lacks of the same acquisition: every item the file backs but those the put
	// made from nothing.
	if d.Acquisition != nil && !outcome.AttachedAsCopy {
		copyOf, err := s.store.PutAcquisitionForFile(ctx, []byte(dst), *d.Acquisition, made)
		if err != nil {
			s.log.Warn("recording acquisition provenance", "dst", dst, "err", err)
		}
		if copyOf != "" {
			outcome.ItemPID, outcome.AttachedAsCopy, outcome.Verdict = copyOf, true, scan.VerdictCopy
		}
	}
	return sidecars, nil
}

// volumes is what the preflight asks of the filesystem: the room left under a folder,
// the device a folder is on, the pool of space a folder draws on, the folders apt to
// report that pool's room (fsx.PoolPeers), and the pool's own report of it (fsx.PoolRoom).
type volumes struct {
	free  func(dir string) (int64, error)
	of    func(dir string) (id string, ok bool)
	pool  func(dir string) (id string, ok bool)
	peers func(dir string) []string
	room  func(dir string) (int64, bool)
}

var osVolumes = volumes{free: diskfree.Available, of: fsx.Volume, pool: fsx.Pool, peers: fsx.PoolPeers, room: fsx.PoolRoom}

// deviceDemand is what an import asks of one device: the folder probed for its room,
// whether files land on it, the bytes that arrive from another device (or are copied),
// and the largest file moved within it.
type deviceDemand struct {
	dir    string
	dest   bool
	arrive int64
	within int64
}

// poolDemand is what an import asks of one pool of space: the bytes that arrive from
// outside it, the largest file moved inside it, and its devices the plan touches.
type poolDemand struct {
	arrive, within int64
	devices        map[string]*deviceDemand
	// members is devices in the order the check reads them: the destinations (the first
	// dests) by folder, then the source folders.
	members []*deviceDemand
	dests   int
}

func (p *poolDemand) sort() {
	p.members = slices.SortedFunc(maps.Values(p.devices), func(a, b *deviceDemand) int {
		if a.dest != b.dest {
			if a.dest {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.dir, b.dir)
	})
	p.dests = 0
	for _, d := range p.members {
		if d.dest {
			p.dests++
		}
	}
}

func (p *poolDemand) first() *deviceDemand { return p.members[0] }

// addPeers reads the room under each of dirs as well, as members nothing lands on.
func (p *poolDemand) addPeers(dirs []string) {
	added := false
	for _, dir := range dirs {
		if !slices.ContainsFunc(p.members, func(d *deviceDemand) bool { return d.dir == dir }) {
			p.devices["\x00peer "+dir] = &deviceDemand{dir: dir}
			added = true
		}
	}
	if added {
		p.sort()
	}
}

// shortfall is one check a pool's rooms failed, the pool's own or one destination's
// under a limit of its own: where it is, and the bytes needed and found.
type shortfall struct {
	where      string
	need, have int64
}

// check reads the pool's rooms and refuses the import when two reads running show a
// shortfall (preflightPlan), naming the second's. The two need not agree on what is
// short: a pool filling between them can turn a destination short under its quota into
// the member with the most room left, and the pool short. Where the platform cannot
// report free space, the import proceeds.
func (p *poolDemand) check(vol volumes, reserve int64) error {
	const op = "inbox.preflight"
	if diskfree.Need(p.arrive+p.within, reserve) == 0 {
		return nil
	}
	// read returns each member's room, and the most room anything nothing lands on shows:
	// a source folder, a peer, or, where two destinations share the pool and those show
	// less than the destinations do, the pool's own report (vol.room).
	read := func() ([]int64, int64, error) {
		rooms := make([]int64, len(p.members))
		destRoom, otherRoom := int64(-1), int64(-1)
		for i, d := range p.members {
			n, err := vol.free(d.dir)
			switch {
			case err == nil:
				rooms[i] = n
			case !d.dest:
				rooms[i] = -1 // a source folder is only a second look at the pool's room
			default:
				return nil, 0, err
			}
			if d.dest {
				destRoom = max(destRoom, rooms[i])
			} else {
				otherRoom = max(otherRoom, rooms[i])
			}
		}
		if p.dests > 1 && otherRoom < destRoom {
			if n, ok := vol.room(p.first().dir); ok {
				otherRoom = max(otherRoom, n)
			}
		}
		return rooms, otherRoom, nil
	}
	shortfalls := func(rooms []int64, otherRoom int64) []shortfall {
		// The pool's room is known when something nothing lands on reports at least what
		// any destination does, or when the destinations report alike, as two under no
		// quota do. Destinations alone that disagree are under quotas of their own, the
		// largest no measure of the pool, and each then answers for its own bytes only.
		destRoom, alike := int64(-1), true
		for i := range p.members[:p.dests] {
			destRoom = max(destRoom, rooms[i])
			alike = alike && rooms[i] == rooms[0]
		}
		known := otherRoom >= destRoom || alike
		room := max(destRoom, otherRoom)
		var out []shortfall
		if need := diskfree.Need(p.arrive+p.within, reserve); known && room < need {
			dirs := make([]string, p.dests)
			for i := range dirs {
				dirs[i] = p.members[i].dir
			}
			out = append(out, shortfall{where: joinDirs(dirs), need: need, have: room})
		}
		for i, d := range p.members[:p.dests] {
			if known && rooms[i] >= room {
				continue // it reports the pool's room, which the pool's check covers
			}
			if need := diskfree.Need(d.arrive+d.within, reserve); rooms[i] < need {
				out = append(out, shortfall{where: d.dir, need: need, have: rooms[i]})
			}
		}
		return out
	}
	var short []shortfall
	for range 2 {
		rooms, otherRoom, err := read()
		if errors.Is(err, diskfree.ErrUnsupported) {
			return nil
		}
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if short = shortfalls(rooms, otherRoom); len(short) == 0 {
			return nil
		}
	}
	return waxerr.New(waxerr.CodeIO, op, "insufficient free space under "+short[0].where+
		" for import (need "+itoa(short[0].need)+" bytes, have "+itoa(short[0].have)+")")
}

// joinDirs names the destinations of one pool for a refusal.
func joinDirs(dirs []string) string {
	if len(dirs) == 1 {
		return dirs[0]
	}
	return strings.Join(dirs[:len(dirs)-1], ", ") + " and " + dirs[len(dirs)-1] + " (one pool)"
}

// preflightPlan refuses an import a destination has no room for with the reserve kept
// free. A file lands on the device of the deepest folder there is above its destination,
// which a disk mounted below a root makes another than the root's. Devices that draw on
// one pool (btrfs subvolumes, ZFS datasets, the volumes of an APFS container) fill each
// other's room, so bytes are counted per pool: those from outside it arrive, and a move
// inside it, across devices or not, needs room for its largest file. A rename takes no
// room, and where it is refused (another device, two mounts of one filesystem, two shares
// of one disk) the file is copied and its source removed before the next. A filesystem
// that shares nothing is a pool of one device; where no device can be read, each root
// answers alone for every byte it is sent.
//
// A pool's room is the most that anything read for it reports: its destinations, a source
// folder inside it, its other mounted datasets or volumes (fsx.PoolPeers), and, where two
// destinations share it and those show less than the destinations, the pool's own report
// (fsx.PoolRoom). A destination reporting less than the pool is held under a limit of its
// own (a quota) that every byte landing on it counts against. With no tool to report the
// pool, destinations that disagree are under quotas and none measures the pool, so each
// answers for its own bytes; ones reporting alike are taken for the pool's room, as two
// under no quota would be. The rooms are read back to back, and an import is refused
// only when a second read shows a shortfall too, so a write between two reads is not
// taken for a quota.
//
// A move inside a pool is charged its largest file by choice: a wrong refusal has no way
// round it and a wrong pass fails one file at a time. The cost is a snapshot that keeps
// the moved files' blocks. statfs cannot see a quota on a dataset above two destinations.
// Sidecars and covers are not counted: which of them a move copies depends on the order
// the audio leaves its folders, which the run works out as it goes, and the reserve is
// their room.
func preflightPlan(plan *Plan, vol volumes) error {
	type answer struct {
		id string
		ok bool
	}
	asked := map[string]answer{}
	deviceOf := func(dir string) (string, bool) {
		v, hit := asked[dir]
		if !hit {
			v.id, v.ok = vol.of(dir)
			asked[dir] = v
		}
		return v.id, v.ok
	}
	poolIDs := map[string]string{}
	poolOf := func(device, dir string) string {
		id, hit := poolIDs[device]
		if !hit {
			var ok bool
			if id, ok = vol.pool(dir); !ok {
				id = device
			}
			poolIDs[device] = id
		}
		return id
	}
	pools := map[string]*poolDemand{}
	member := func(pool, device, dir string, dest bool) (*poolDemand, *deviceDemand) {
		p := pools[pool]
		if p == nil {
			p = &poolDemand{devices: map[string]*deviceDemand{}}
			pools[pool] = p
		}
		d := p.devices[device]
		if d == nil {
			d = &deviceDemand{dir: dir}
			p.devices[device] = d
		}
		if dest && !d.dest {
			d.dir, d.dest = dir, true
		}
		return p, d
	}
	for i := range plan.Actions {
		a := &plan.Actions[i]
		if a.Outcome != OutcomeImport {
			continue
		}
		lib := a.Library
		if lib == nil {
			lib = plan.Library
		}
		root := string(lib.Root)
		dir := root
		if a.Dst != "" {
			dir = filepath.Dir(a.Dst)
		}
		id, known := deviceOf(dir)
		for !known && len(dir) > len(root) && filepath.Dir(dir) != dir {
			dir = filepath.Dir(dir)
			id, known = deviceOf(dir)
		}
		if !known {
			// No device ids start with a NUL, so a root that answers alone is apart from all.
			p, d := member("\x00"+root, "\x00"+root, root, true)
			p.arrive += a.Size
			d.arrive += a.Size
			continue
		}
		if rootID, ok := deviceOf(root); ok && rootID == id {
			dir = root
		}
		pool := poolOf(id, dir)
		p, d := member(pool, id, dir, true)
		srcDir := filepath.Dir(a.Src)
		from, fromKnown := deviceOf(srcDir)
		switch {
		case plan.Copy || !fromKnown:
			p.arrive += a.Size
			d.arrive += a.Size
		case from == id:
			p.within = max(p.within, a.Size)
			d.within = max(d.within, a.Size)
		case poolOf(from, srcDir) == pool:
			member(pool, from, srcDir, false)
			p.within = max(p.within, a.Size)
			d.arrive += a.Size
		default:
			p.arrive += a.Size
			d.arrive += a.Size
		}
	}
	for key, p := range pools {
		p.sort()
		if !strings.HasPrefix(key, "\x00") {
			p.addPeers(vol.peers(p.first().dir))
		}
	}
	ordered := slices.Collect(maps.Values(pools))
	slices.SortFunc(ordered, func(a, b *poolDemand) int { return cmp.Compare(a.first().dir, b.first().dir) })
	for _, p := range ordered {
		if err := p.check(vol, plan.Reserve); err != nil {
			return err
		}
	}
	// An import that brings nothing still answers for the reserve on its default root.
	if len(pools) == 0 && plan.Library != nil {
		return preflight(vol, string(plan.Library.Root), 0, plan.Reserve)
	}
	return nil
}

// relocateSidecars carries a placed file's own companions (same-basename lyrics, cue
// sheets and art) into the managed tree, moving or copying them to match the audio, before
// the file is cataloged. Sidecars are not cataloged on their own, so a conflict or failure
// is logged and skipped, never fatal (the audio is already in place). The same discovery
// as organize is used, so import and organize keep one sidecar set; the directory's own
// cover is carried by placeCovers once the batch is done.
func (s *Service) relocateSidecars(asCopy bool, src, dst string, sib *organize.Siblings) int {
	moved := 0
	for _, m := range organize.SidecarMoves(src, dst, sib) {
		m.Shared = m.Shared || asCopy
		switch err := carrySidecar(m); {
		case err == nil:
			moved++
		case errors.Is(err, fsx.ErrExist):
			s.log.Warn("inbox sidecar not placed: destination exists", "src", m.Src, "dst", m.Dst)
		default:
			s.log.Warn("inbox sidecar placement failed", "src", m.Src, "dst", m.Dst, "err", err)
		}
	}
	return moved
}

func (s *Service) finalize(ctx context.Context, batch *model.ImportBatch, rep *Report, state model.ImportBatchState) {
	batch.State = state
	batch.Imported, batch.Duplicates = rep.Imported, rep.Duplicates
	batch.Quarantined, batch.Errored = rep.Quarantined, rep.Errored
	batch.Bytes, batch.FinishedAt = rep.Bytes, nowNS()
	// Use a cancel-free context: a batch interrupted by cancellation must still be
	// recorded as failed/done rather than left forever "running".
	if err := s.store.UpdateImportBatch(context.WithoutCancel(ctx), batch); err != nil {
		s.log.Warn("finalizing import batch", "err", err)
	}
}

// preflight refuses an import the volume holding dir has no room for with the reserve
// kept free. Where the platform cannot report free space, the import proceeds.
func preflight(vol volumes, dir string, size, reserve int64) error {
	const op = "inbox.preflight"
	need := diskfree.Need(size, reserve)
	if need == 0 {
		return nil
	}
	avail, err := vol.free(dir)
	if errors.Is(err, diskfree.ErrUnsupported) {
		return nil
	}
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if avail < need {
		return waxerr.New(waxerr.CodeIO, op,
			"insufficient free space under "+dir+" for import (need "+itoa(need)+" bytes, have "+itoa(avail)+")")
	}
	return nil
}
