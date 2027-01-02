package model

// DupPolicy is how an import treats a file whose audio essence already exists in
// the catalog.
type DupPolicy string

const (
	// DupSkip leaves a duplicate in the inbox and does not import it (the default).
	DupSkip DupPolicy = "skip"
	// DupAllow imports a duplicate anyway: the file gets its own row and joins the item
	// already holding its audio as an alternate, which keeps that item's metadata and
	// acquisition.
	DupAllow DupPolicy = "allow"
)

// Valid reports whether p is a known policy.
func (p DupPolicy) Valid() bool { return p == DupSkip || p == DupAllow }

// ImportBatchState is the lifecycle of an import batch. A failed one was canceled. A crashed one
// was cut off with its process and finished by a later open; it handed nobody a report, so the
// files it cataloged can still be asked for (Store.ImportedFiles).
type ImportBatchState string

const (
	ImportRunning ImportBatchState = "running"
	ImportDone    ImportBatchState = "done"
	ImportFailed  ImportBatchState = "failed"
	ImportCrashed ImportBatchState = "crashed"
)

// ImportBatch records one import of a staging folder into a managed library, with
// source attribution and per-outcome tallies for later review.
type ImportBatch struct {
	ID          int64
	PID         PID
	Source      string
	LibraryID   int64
	State       ImportBatchState
	Imported    int
	Duplicates  int
	Quarantined int
	Errored     int
	Bytes       int64
	StartedAt   int64 // unix nanoseconds
	FinishedAt  int64 // unix nanoseconds, 0 while running
}

// ImportPending is one file of an import recorded before it is placed (PendingImport), so an
// open after a crash can finish or roll back what the crash cut off. Detail is the
// importer's own account of how the file is cataloged. Done says it was, which leaves only
// what the batch does once its files have landed, and Outcome is then its account of what
// that did.
type ImportPending struct {
	PID       PID
	BatchID   int64
	LibraryID int64
	Src, Dst  []byte
	Essence   string
	Size      int64
	Detail    string
	Done      bool
	Outcome   string
}

// ImportedFile is a file an import cataloged (Store.ImportedFiles): where it was staged, where
// it went, the audio it holds, and the importer's own account of what cataloging it did.
type ImportedFile struct {
	Src, Dst         []byte
	Essence, Outcome string
}

// CutOffImport is an import batch a crash left running, with its files in the order they
// were taken up.
type CutOffImport struct {
	Batch ImportBatch
	Files []ImportPending
}

// AlbumAsk is a file an import is about to place, asked which album it would join (Store.AlbumsLed):
// by the names and ids it is laid out by and the path it would land at, or by the pid of an
// album its host names. Named says the album's names are the host's, who writes them once the
// file has landed, and Given that the release id is: with no album of that release the names
// decide. Names a host writes lead as an edit's do, to an album known by its release id too
// where the songs beside the file have them.
type AlbumAsk struct {
	Track        Track
	Path         []byte
	PID          PID
	Named, Given bool
}

// KnownAudio is a file asked after by its audio (Store.ItemToRestore): the kind it is cataloged as, the
// identity key its tags make, for a book its author and title, and its essence.
type KnownAudio struct {
	Kind          Kind
	Key           string
	Author, Title string
	Essence       string
}

// StandingAlbum is an album as the files beside it are laid out: its title, whom it is filed
// under, its year and whether it is a compilation. AlbumArtists is its whole credit where its
// files list several, AlbumArtist then being the first. InFolder says that only the folder of
// the path asked with leads there, so a file laid out in another starts an album of its own.
// Folder is the one most of its songs in the library asked for lie in, for an album found
// otherwise, "" for none.
//
// Empty says that no song is on it, deleted ones aside, so that no file is laid out by it: the
// row says what the last song to leave left there. PID is then all that is answered beside it.
type StandingAlbum struct {
	PID          PID
	Empty        bool
	Title        string
	AlbumArtist  string
	AlbumArtists []string
	Year         int
	Compilation  bool
	InFolder     bool
	Folder       string
}
