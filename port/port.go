// Package port handles catalog backup, restore, redaction, and logical JSON
// export. A byte backup is the disaster-recovery artifact because it preserves
// every table; the logical export is for inspection and cross-tool portability
// and never includes secrets.
package port

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/store/sqlite"
	"github.com/colespringer/waxbin/waxerr"
	_ "modernc.org/sqlite"
)

// ExportFormat tags the logical export so a reader can recognize it.
const ExportFormat = "waxbin-export"

// ExportVersion is the logical export schema version, independent of the storage
// schema. It rises when the export shape changes. Version 2 encodes
// unix-nanosecond timestamps as decimal strings (",string" fields): the values
// exceed IEEE-754 double precision, so the version-1 bare numbers were
// corrupted by any consumer parsing JSON numbers into doubles. A version-1
// file no longer parses (the typed decode rejects the unquoted numbers),
// accepted pre-release. Version 3 adds the item's MusicBrainz id and ISRC and is
// purely additive: it parses identically under any consumer that handled version 2.
// Version 4 adds the played/finished change stamp and is additive the same way.
// Version 5 adds a track's bpm, additive again.
// Version 6 adds the item's acquisition source type, additive again.
// Version 7 adds the listening log (play sessions), additive again.
// Version 8 adds the item's credits, additive again.
// Version 9 adds a track's track and disc totals, a book's part total and the sort
// spellings as stated, additive again.
// Version 10 adds the title spelling and a track's album and album-artist spellings,
// additive again.
// Version 11 adds what archived an archived item, additive again.
// Version 12 adds a track's medium, its release group's original date and its trim, additive
// again.
// Version 13 adds the date a year is of, additive again.
// Version 14 adds what a credited performer plays, and a track's composers among its credits,
// additive again.
// Version 15 adds whether a track or an episode is explicit or the clean version, additive again.
// Version 16 adds a track's own label, catalog number, barcode and country, additive again.
const ExportVersion = 16

// Manifest is the versioned header of a logical export.
type Manifest struct {
	Format        string `json:"format"`
	Version       int    `json:"version"`
	CreatedAt     int64  `json:"createdAt,string"` // unix nanoseconds, as a decimal string
	SchemaVersion int    `json:"schemaVersion"`
	Items         int    `json:"items"`
	Libraries     int    `json:"libraries"`
	PlayStates    int    `json:"playStates"`
	PlaySessions  int    `json:"playSessions"`
}

// NewManifest builds the export header for the given counts, the one place the
// format and version are stamped, whether the manifest heads a written Snapshot or
// answers `waxbin manifest` from counts alone.
func NewManifest(schemaVersion int, createdAt int64, libraries, items, playStates, playSessions int) Manifest {
	return Manifest{
		Format: ExportFormat, Version: ExportVersion, CreatedAt: createdAt,
		SchemaVersion: schemaVersion, Items: items, Libraries: libraries,
		PlayStates: playStates, PlaySessions: playSessions,
	}
}

// Snapshot is a logical export: catalog metadata, per-user playback state, and the
// listening log. It never contains secrets.
type Snapshot struct {
	Manifest     Manifest            `json:"manifest"`
	Libraries    []LibraryExport     `json:"libraries"`
	Items        []ItemExport        `json:"items"`
	PlayState    []PlayStateExport   `json:"playState"`
	PlaySessions []PlaySessionExport `json:"playSessions"`
}

// LibraryExport is a registered root in an export.
type LibraryExport struct {
	PID     string `json:"pid"`
	Root    string `json:"root"`
	Mode    string `json:"mode"`
	Profile string `json:"profile"`
}

// ItemExport is one item's portable metadata.
type ItemExport struct {
	PID         string `json:"pid"`
	Kind        string `json:"kind"`
	State       string `json:"state"`
	Title       string `json:"title"`
	Artist      string `json:"artist,omitempty"`
	AlbumArtist string `json:"albumArtist,omitempty"`
	Album       string `json:"album,omitempty"`
	TrackNo     int    `json:"trackNo,omitempty"`
	TrackTotal  int    `json:"trackTotal,omitempty"`
	DiscNo      int    `json:"discNo,omitempty"`
	DiscTotal   int    `json:"discTotal,omitempty"`
	// ArchiveReason is what archived the item (model.ArchiveReason), absent unless it is.
	ArchiveReason string `json:"archiveReason,omitempty"`
	// PartTotal is the number of parts a book's primary file says it has.
	PartTotal int `json:"partTotal,omitempty"`
	Year      int `json:"year,omitempty"`
	// Date is the release date Year is of, a year, a month or a day.
	Date  string `json:"date,omitempty"`
	Genre string `json:"genre,omitempty"`
	BPM   int    `json:"bpm,omitempty"`
	// Advisory is "explicit" or "clean" (model.Advisory), absent where the item says neither.
	Advisory string `json:"advisory,omitempty"`
	Media    string `json:"media,omitempty"`
	// What the track says of its edition, which can differ from its album's.
	Label         string `json:"label,omitempty"`
	CatalogNumber string `json:"catalogNumber,omitempty"`
	Barcode       string `json:"barcode,omitempty"`
	Country       string `json:"country,omitempty"`
	// OriginalDate is when the item's release group first came out, a year, a month or a day.
	OriginalDate string `json:"originalDate,omitempty"`
	RelPath      string `json:"relPath,omitempty"`
	// The sort spellings as the file or an edit states them, empty when none; the keys a
	// catalog sorts by derive from them.
	TitleSort       string `json:"titleSort,omitempty"`
	ArtistSort      string `json:"artistSort,omitempty"`
	AlbumSort       string `json:"albumSort,omitempty"`
	AlbumArtistSort string `json:"albumArtistSort,omitempty"`
	ComposerSort    string `json:"composerSort,omitempty"`
	AuthorSort      string `json:"authorSort,omitempty"`
	// The item's own external ids, the strongest cross-tool keys there are. Only its
	// own two: this is a flat per-item record carrying no relational handles, and an
	// album or artist id here would denormalize entity identity into every row.
	MBID string `json:"mbid,omitempty"`
	ISRC string `json:"isrc,omitempty"`
	// Where a trimmed track starts and ends inside its file, in milliseconds, an absent end
	// being the file's. The positions of its play states are on the file's clock.
	TrimStartMS int64 `json:"trimStartMs,omitempty"`
	TrimEndMS   int64 `json:"trimEndMs,omitempty"`

	// Source is the acquisition source type and nothing else: not the url, the
	// provider-native id, the provider, the timestamp, or the lock. Those belong to the
	// acquisition row, and this is a flat per-item record with no snapshot importer to
	// consume them; a physical backup already carries every table verbatim.
	//
	// It is omitted for a locally scanned item, which is what "local" means here. The
	// read side is a COALESCE ending in 'local', so the value is never the empty string
	// and omitempty alone would put "source":"local" on every row.
	Source string `json:"source,omitempty"`

	// Artist is the combined display string.
	//
	// Credits are the item's role-tagged contributors (a track's artists, album
	// artists and producers, a book's narrators), in role then position order. They carry what
	// Artist's combined display cannot bring back: a curated credit joins with a comma,
	// which the splitter never splits on, so a consumer re-deriving credits from Artist
	// would collapse it to one name. Omitted when the item has none.
	Credits []CreditExport `json:"credits,omitempty"`
}

// CreditExport is one role-tagged credit of an item.
type CreditExport struct {
	Role string `json:"role"`
	Name string `json:"name"`
	// Instruments is what a performer plays (model.Contributor.Instruments).
	Instruments string `json:"instruments,omitempty"`
}

// PlayStateExport is one user's critical state for one item. The changed-at
// stamps (unix nanoseconds, 0 = never changed) record when the star, rating, or
// played/finished pair last changed value, so a consumer replaying an export can
// order it against state it already holds. They are JSON-encoded as decimal
// strings (",string"): ns epochs exceed IEEE-754 double precision, and an
// ordering token corrupted by a double-based parser would misorder silently.
type PlayStateExport struct {
	UserPID          string `json:"userPid"`
	ItemPID          string `json:"itemPid"`
	PositionMS       int64  `json:"positionMs,omitempty"` // in the item's file, whatever its trim
	Played           bool   `json:"played,omitempty"`
	Finished         bool   `json:"finished,omitempty"`
	PlayCount        int    `json:"playCount,omitempty"`
	Rating           *int   `json:"rating,omitempty"`
	Starred          bool   `json:"starred,omitempty"`
	RatingChangedNS  int64  `json:"ratingChangedNs,string,omitempty"`
	StarredChangedNS int64  `json:"starredChangedNs,string,omitempty"`
	PlayedChangedNS  int64  `json:"playedChangedNs,string,omitempty"`
}

// PlaySessionExport is one entry of the listening log: a user's play of an item, the
// history the year in review is built from. The times are unix nanoseconds as decimal
// strings, like PlayStateExport's stamps; EndedAtNS is absent for a session never
// closed. PID is the row's identity, the key a consumer keeps so a second pass over
// the same export can skip the rows it already took.
type PlaySessionExport struct {
	PID         string `json:"pid"`
	UserPID     string `json:"userPid"`
	ItemPID     string `json:"itemPid"`
	StartedAtNS int64  `json:"startedAtNs,string"`
	EndedAtNS   int64  `json:"endedAtNs,string,omitempty"`
	MsPlayed    int64  `json:"msPlayed,omitempty"`
	Client      string `json:"client,omitempty"`
}

// BuildSnapshot assembles a logical export from already-read data. relPathOf maps an
// item pid to its primary file's rel path (empty if none) and creditsOf to its
// role-tagged credits; pass nil for either to omit it.
func BuildSnapshot(schemaVersion int, createdAt int64, libs []*model.Library, items []*model.ItemView, plays []model.PlayState, sessions []model.PlaySession, relPathOf func(model.PID) string, creditsOf func(model.PID) []CreditExport) *Snapshot {
	snap := &Snapshot{}
	for _, l := range libs {
		root := l.DisplayRoot
		if root == "" {
			root = string(l.Root)
		}
		snap.Libraries = append(snap.Libraries, LibraryExport{
			PID: string(l.PID), Root: root, Mode: string(l.Mode), Profile: l.Profile,
		})
	}
	for _, it := range items {
		ie := ItemExport{
			PID: string(it.PID), Kind: string(it.Kind), State: string(it.State), Title: it.Title,
			ArchiveReason: string(it.ArchiveReason), Artist: it.Artist, AlbumArtist: it.AlbumArtist, Album: it.Album,
			TrackNo: it.TrackNo, TrackTotal: it.TrackTotal, DiscNo: it.DiscNo, DiscTotal: it.DiscTotal,
			PartTotal: it.PartTotal, Year: it.Year, Date: it.Date, Genre: it.Genre, BPM: it.BPM, Advisory: string(it.Advisory), Media: it.Media, OriginalDate: it.OriginalDate,
			Label: it.Label, CatalogNumber: it.CatalogNumber, Barcode: it.Barcode, Country: it.Country,
			MBID: it.MBID, ISRC: it.ISRC,
			TitleSort: it.TitleSort, ArtistSort: it.ArtistSort, AlbumSort: it.AlbumSort, AlbumArtistSort: it.AlbumArtistSort,
			ComposerSort: it.ComposerSort, AuthorSort: it.AuthorSort,
		}
		if it.Trimmed {
			ie.TrimStartMS, ie.TrimEndMS = it.StartMS, it.EndMS
		}
		if it.Source != model.SourceLocal {
			ie.Source = string(it.Source)
		}
		if relPathOf != nil {
			ie.RelPath = relPathOf(it.PID)
		}
		if creditsOf != nil {
			ie.Credits = creditsOf(it.PID)
		}
		snap.Items = append(snap.Items, ie)
	}
	for _, ps := range plays {
		pe := PlayStateExport{
			UserPID: string(ps.UserPID), ItemPID: string(ps.ItemPID), PositionMS: ps.PositionMS,
			Played: ps.Played, Finished: ps.Finished, PlayCount: ps.PlayCount, Starred: ps.Starred,
			RatingChangedNS: ps.RatingChangedAt, StarredChangedNS: ps.StarredChangedAt,
			PlayedChangedNS: ps.PlayedChangedAt,
		}
		if ps.HasRating {
			r := ps.Rating
			pe.Rating = &r
		}
		snap.PlayState = append(snap.PlayState, pe)
	}
	for _, ps := range sessions {
		snap.PlaySessions = append(snap.PlaySessions, SessionExport(ps))
	}
	snap.Manifest = NewManifest(schemaVersion, createdAt, len(snap.Libraries), len(snap.Items), len(snap.PlayState), len(snap.PlaySessions))
	return snap
}

// SessionExport is the export row for one session.
func SessionExport(ps model.PlaySession) PlaySessionExport {
	return PlaySessionExport{
		PID: string(ps.PID), UserPID: string(ps.UserPID), ItemPID: string(ps.ItemPID),
		StartedAtNS: ps.StartedAt, EndedAtNS: ps.EndedAt, MsPlayed: ps.MsPlayed, Client: ps.Client,
	}
}

// WriteSnapshot writes a whole snapshot as indented JSON, through the same writer
// the streaming export uses, so the two produce one document shape.
func WriteSnapshot(w io.Writer, snap *Snapshot) error {
	sw := NewSnapshotWriter(w)
	if err := sw.Begin(snap); err != nil {
		return err
	}
	for _, row := range snap.PlaySessions {
		if err := sw.Session(row); err != nil {
			return err
		}
	}
	return sw.Close()
}

// SnapshotWriter writes a logical export incrementally: the header and the
// catalog-sized arrays at once, then the listening log one session at a time, so
// the one table that grows with listening rather than with the catalog is never
// held whole. The manifest's session count is the caller's to know before the rows,
// and Close refuses a document whose rows disagree with it.
type SnapshotWriter struct {
	w        *bufio.Writer
	err      error
	expected int
	written  int
}

// NewSnapshotWriter returns a writer over w; Begin starts the document.
func NewSnapshotWriter(w io.Writer) *SnapshotWriter {
	return &SnapshotWriter{w: bufio.NewWriter(w)}
}

// Begin writes everything up to the listening log. snap.PlaySessions is not read;
// the rows come through Session, in the number snap.Manifest.PlaySessions announces.
func (sw *SnapshotWriter) Begin(snap *Snapshot) error {
	sw.expected = snap.Manifest.PlaySessions
	sw.write("{\n")
	sw.field("manifest", snap.Manifest)
	sw.field("libraries", snap.Libraries)
	sw.field("items", snap.Items)
	sw.field("playState", snap.PlayState)
	sw.write(`  "playSessions": [`)
	return sw.err
}

// Session writes one listening-log row.
func (sw *SnapshotWriter) Session(row PlaySessionExport) error {
	if sw.written > 0 {
		sw.write(",")
	}
	sw.write("\n    ")
	sw.marshal(row, "    ")
	sw.written++
	return sw.err
}

// Close ends the document and flushes it.
func (sw *SnapshotWriter) Close() error {
	if sw.err != nil {
		return sw.err
	}
	if sw.written != sw.expected {
		return waxerr.New(waxerr.CodeInternal, "port.SnapshotWriter",
			fmt.Sprintf("wrote %d sessions under a manifest announcing %d", sw.written, sw.expected))
	}
	if sw.written > 0 {
		sw.write("\n  ")
	}
	sw.write("]\n}\n")
	if sw.err == nil {
		sw.err = waxerr.Wrap(waxerr.CodeIO, "port.SnapshotWriter", sw.w.Flush())
	}
	return sw.err
}

// field writes one top-level array or object member followed by its separator.
func (sw *SnapshotWriter) field(name string, v any) {
	sw.write("  \"" + name + "\": ")
	sw.marshal(v, "  ")
	sw.write(",\n")
}

// marshal writes v indented as a value nested under prefix, the layout json.Encoder
// gives a member at that depth.
func (sw *SnapshotWriter) marshal(v any, prefix string) {
	if sw.err != nil {
		return
	}
	b, err := json.MarshalIndent(v, prefix, "  ")
	if err != nil {
		sw.err = waxerr.Wrap(waxerr.CodeInternal, "port.SnapshotWriter", err)
		return
	}
	_, err = sw.w.Write(b)
	sw.err = waxerr.Wrap(waxerr.CodeIO, "port.SnapshotWriter", err)
}

func (sw *SnapshotWriter) write(s string) {
	if sw.err != nil {
		return
	}
	_, err := sw.w.WriteString(s)
	sw.err = waxerr.Wrap(waxerr.CodeIO, "port.SnapshotWriter", err)
}

// ReadSnapshot parses a logical export, rejecting an unrecognized format.
func ReadSnapshot(r io.Reader) (*Snapshot, error) {
	var snap Snapshot
	if err := json.NewDecoder(r).Decode(&snap); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeInvalid, "port.ReadSnapshot", err)
	}
	if snap.Manifest.Format != ExportFormat {
		return nil, waxerr.New(waxerr.CodeInvalid, "port.ReadSnapshot", "not a WaxBin export")
	}
	return &snap, nil
}

// BackupOptions says what a backup copy leaves out; the zero value copies everything. A
// backup never holds the generated thumbnails, which live in a file of their own beside
// the catalog (sqlite.ThumbFile) that the copy does not include.
type BackupOptions struct {
	// RedactSecrets strips the secret table, for a copy that will leave the host.
	RedactSecrets bool
}

// WriteBackup writes a backup to dest through dest+".part": the part file is made
// owner-only before copyTo writes the catalog into it (a store's BackupTo, VACUUM INTO,
// which takes an empty file), TrimBackupFile strips what opts leaves out, the part file and
// then its folder are synced (VACUUM INTO never syncs what it writes), a rename publishes
// it, and the folder is synced again (as far as it can be: the backup is complete by then).
// So a backup is at dest whole or not at all, and a failure at any step before the rename
// removes the part file, which may hold secrets half written. A dest
// holding anything is refused (an empty file, a temp name made for the backup, takes it,
// as VACUUM INTO allows); a part file a crashed backup left is replaced.
func WriteBackup(ctx context.Context, dest string, opts BackupOptions, copyTo func(ctx context.Context, path string) error) (err error) {
	const op = "port.WriteBackup"
	if strings.TrimSpace(dest) == "" {
		return waxerr.New(waxerr.CodeInvalid, op, "empty backup destination")
	}
	if err := destinationFree(op, dest); err != nil {
		return err
	}
	part := dest + ".part"
	removeDB(part)
	defer func() {
		if err != nil {
			removeDB(part)
		}
	}()
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := f.Close(); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := copyTo(ctx, part); err != nil {
		return err
	}
	if err := TrimBackupFile(ctx, part, opts); err != nil {
		return err
	}
	dir := filepath.Dir(dest)
	for _, p := range []string{part, dir} {
		if err := syncPath(p); err != nil {
			return waxerr.Wrapf(waxerr.CodeIO, op, err, "syncing %s", p)
		}
	}
	if err := destinationFree(op, dest); err != nil {
		return err
	}
	if err := os.Rename(part, dest); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	// Published whole: a failure to sync the folder now only risks the rename to a power
	// cut, so it does not report a backup that is there as failed.
	_ = syncPath(dir)
	return nil
}

// destinationFree refuses a backup destination that holds anything but an empty file.
func destinationFree(op, dest string) error {
	if fi, err := os.Lstat(dest); err == nil && !(fi.Mode().IsRegular() && fi.Size() == 0) {
		return waxerr.New(waxerr.CodeConflict, op, "backup destination already exists: "+dest)
	}
	return nil
}

// syncPath flushes a file, or a folder's entries, to disk. A file is opened for writing,
// which Windows' flush requires of its handle; Windows cannot sync a folder handle, and its
// folder entries need none.
var syncPath = func(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.IsDir() && runtime.GOOS == "windows" {
		return nil
	}
	flag := os.O_RDONLY
	if !fi.IsDir() {
		flag = os.O_RDWR
	}
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// removeDB removes a database file and what SQLite keeps beside it.
func removeDB(path string) {
	for _, p := range []string{path, path + "-journal", path + "-wal", path + "-shm"} {
		_ = os.Remove(p)
	}
}

// TrimBackupFile strips what opts leaves out from a backup copy. Secrets go with
// secure_delete on, which zeroes the space they took, so no VACUUM has to rewrite the copy
// for their bytes not to linger in free pages. A table the backup's schema lacks is
// skipped, and a copy with nothing to strip is left alone. A copy the trim fails on is
// removed, since it may still hold what it was to lose.
func TrimBackupFile(ctx context.Context, path string, opts BackupOptions) (err error) {
	const op = "port.TrimBackupFile"
	var tables []string
	if opts.RedactSecrets {
		tables = append(tables, "secret")
	}
	if len(tables) == 0 {
		return nil
	}
	// The pragma rides the DSN so every connection of the pool takes it.
	db, err := sql.Open("sqlite", sqlite.FileURI(path)+"?_pragma=secure_delete(1)")
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer func() {
		if cerr := db.Close(); err == nil && cerr != nil {
			err = waxerr.Wrap(waxerr.CodeIO, op, cerr)
		}
		if err != nil {
			removeDB(path)
		}
	}()
	for _, table := range tables {
		if _, err := db.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			if strings.Contains(err.Error(), "no such table") {
				continue
			}
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
	}
	return nil
}

// BaselineStamp is the stamp this build writes into a catalog it creates (its header's
// user_version), the fingerprint of its schema baseline. A catalog or backup holding
// another is one this build refuses to open or restore.
func BaselineStamp() (int32, error) { return sqlite.BaselineFingerprint() }

// ReadStamp reads the baseline stamp from an SQLite database's header, without opening it:
// a CodeInvalid refusal for anything that is not one. The header is reliable for a backup
// or a cleanly closed catalog; a live catalog copied without its WAL can hold a stale one.
func ReadStamp(r io.ReaderAt) (int32, error) {
	const op = "port.ReadStamp"
	var h [100]byte
	if n, err := r.ReadAt(h[:], 0); n < len(h) {
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return 0, waxerr.New(waxerr.CodeInvalid, op, "not an SQLite database: too short for its header")
	}
	if string(h[:16]) != "SQLite format 3\x00" {
		return 0, waxerr.New(waxerr.CodeInvalid, op, "not an SQLite database")
	}
	return int32(binary.BigEndian.Uint32(h[60:64])), nil
}

// CheckStamp refuses a database whose header holds another baseline's stamp, in the words
// ValidateBackup uses; r names the file in them when it is one (an *os.File).
func CheckStamp(r io.ReaderAt) error {
	const op = "port.CheckStamp"
	got, err := ReadStamp(r)
	if err != nil {
		return err
	}
	want, err := BaselineStamp()
	if err != nil {
		return err
	}
	if got != want {
		name := "<file>"
		if f, ok := r.(interface{ Name() string }); ok {
			name = f.Name()
		}
		return staleBaselineError(op, name, got, want)
	}
	return nil
}

// ReasonStaleBackup is the reason a backup made under another schema baseline is refused:
// this build would not open the catalog it restores.
const ReasonStaleBackup waxerr.Reason = "stale_backup"

// staleBaselineError is the refusal of a backup another baseline stamped, which
// ValidateBackup and CheckStamp share so their words cannot drift.
func staleBaselineError(op, path string, got, want int32) error {
	return waxerr.New(waxerr.CodeUnsupported, op, fmt.Sprintf(
		"backup %s was built from a different schema baseline (backup %08x, this build %08x); "+
			"restoring it would leave a catalog this build refuses to open",
		path, uint32(got), uint32(want))).WithReason(ReasonStaleBackup)
}

// ValidateBackup opens a backup read-only and returns its recorded schema
// version, confirming it is a WaxBin catalog built from the same schema baseline
// as this build.
//
// The baseline check is not about protecting the target from a partial copy, which
// Restore's temp-and-rename already covers. It closes the opposite risk: a fully
// successful restore of an incompatible backup leaves a catalog the store refuses
// to open.
func ValidateBackup(ctx context.Context, path string) (int, error) {
	const op = "port.ValidateBackup"
	if _, err := os.Stat(path); err != nil {
		return 0, waxerr.Wrapf(waxerr.CodeNotFound, op, err, "opening backup %s", path)
	}
	db, err := sql.Open("sqlite", sqlite.FileURI(path)+"?mode=ro")
	if err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer db.Close()
	// schema_migrations first, so a file that is not a WaxBin catalog at all says so
	// rather than reporting a baseline it was never going to match.
	var v int
	err = db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version),0) FROM schema_migrations").Scan(&v)
	if err != nil {
		return 0, waxerr.Wrapf(waxerr.CodeInvalid, op, err, "not a WaxBin catalog")
	}
	want, err := sqlite.BaselineFingerprint()
	if err != nil {
		return 0, err
	}
	var stamp int64
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&stamp); err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if int32(stamp) != want {
		return 0, staleBaselineError(op, path, int32(stamp), want)
	}
	return v, nil
}

// Census counts what a catalog file holds, so `db reset` can say what it is about
// to discard.
type Census struct {
	Items        int
	PlayStates   int
	PlaySessions int
	Playlists    int
	Podcasts     int
	TrashEntries int
	// Roots is every user-registered display_root, including ones added at runtime
	// that configuration will not bring back. The internal podcast library is
	// excluded: the next read-write open with a podcast dir makes it again, and it is
	// not a root anyone can re-add.
	Roots []string
	// Partial is set when a table could not be read, so the counts understate what
	// the catalog holds. A hot -wal after a crash fails every read on a mode=ro
	// connection, and reporting those zeros as the contents would tell the operator
	// a full catalog is empty.
	Partial bool
	// ThumbBytes is the size of the thumbnail file beside the catalog, its WAL included,
	// which a reset leaves where it is: its thumbnails serve the rebuilt catalog's
	// covers, and GCArt sweeps the ones nothing holds.
	ThumbBytes int64
}

// ReadCensus opens a catalog file read-only and counts what it holds. It reads only
// counts and display_root, never a column an in-place baseline edit may have added,
// since the catalog is one the store itself will not open. A file too damaged to
// census must still be resettable, so a failed read sets Partial rather than
// failing the call.
func ReadCensus(ctx context.Context, path string) (*Census, error) {
	const op = "port.ReadCensus"
	if _, err := os.Stat(path); err != nil {
		return nil, waxerr.Wrapf(waxerr.CodeNotFound, op, err, "opening catalog %s", path)
	}
	db, err := sql.Open("sqlite", sqlite.FileURI(path)+"?mode=ro")
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer db.Close()

	c := &Census{}
	for _, p := range []string{sqlite.ThumbFile(path), sqlite.ThumbFile(path) + "-wal"} {
		if fi, err := os.Stat(p); err == nil {
			c.ThumbBytes += fi.Size()
		}
	}
	for _, t := range []struct {
		query string
		into  *int
	}{
		{"SELECT COUNT(*) FROM playable_item", &c.Items},
		{"SELECT COUNT(*) FROM play_state", &c.PlayStates},
		{"SELECT COUNT(*) FROM play_session", &c.PlaySessions},
		{"SELECT COUNT(*) FROM playlist", &c.Playlists},
		{"SELECT COUNT(*) FROM podcast", &c.Podcasts},
		// Restorable entries only, matching what `trash list` shows: a restored row
		// is journal history and nothing is at stake in discarding it.
		{"SELECT COUNT(*) FROM trash WHERE restored_at IS NULL", &c.TrashEntries},
	} {
		var n int
		if err := db.QueryRowContext(ctx, t.query).Scan(&n); err != nil {
			c.Partial = true
			continue
		}
		*t.into = n
	}
	rows, err := db.QueryContext(ctx,
		"SELECT display_root FROM library WHERE mode != ? ORDER BY display_root", string(model.ModePodcast))
	if err != nil {
		c.Partial = true
		return c, nil
	}
	defer rows.Close()
	for rows.Next() {
		var root string
		if err := rows.Scan(&root); err != nil {
			c.Partial = true
			return c, nil
		}
		c.Roots = append(c.Roots, root)
	}
	if rows.Err() != nil {
		c.Partial = true
	}
	return c, nil
}

// CheckRestore returns the refusal Restore would give before touching anything: a
// backup that does not validate, or an existing target without force. A caller that
// has to prepare the target first asks here, so a restore bound to fail prepares
// nothing.
func CheckRestore(ctx context.Context, backupPath, targetPath string, force bool) error {
	const op = "port.Restore"
	if _, err := ValidateBackup(ctx, backupPath); err != nil {
		return err
	}
	if _, err := os.Stat(targetPath); err == nil && !force {
		return waxerr.New(waxerr.CodeConflict, op, "target catalog exists (pass force to overwrite): "+targetPath)
	} else if err != nil && !os.IsNotExist(err) {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return nil
}

// Restore byte-copies a validated backup over the target catalog path. It removes
// the target's stale WAL/shm sidecars so the restored file is authoritative, and
// refuses to overwrite an existing catalog unless force is set. The caller must
// ensure no process has the target open.
func Restore(ctx context.Context, backupPath, targetPath string, force bool) error {
	const op = "port.Restore"
	if err := CheckRestore(ctx, backupPath, targetPath, force); err != nil {
		return err
	}
	// Copy to a sibling temp file and atomically rename it into place, so an
	// interrupted copy (out of space, cancellation, I/O error) leaves the existing
	// catalog untouched instead of truncating it. The temp lives in the target's
	// directory so the rename stays on one filesystem (and thus atomic).
	tmp := targetPath + ".restore-tmp"
	if err := copyFile(ctx, backupPath, tmp); err != nil {
		return err // copyFile removes its own partial temp on failure
	}
	// Only now that a complete copy exists do we disturb the target: drop its stale
	// WAL/shm (which would otherwise shadow the restored file) and swap it in.
	_ = os.Remove(targetPath + "-wal")
	_ = os.Remove(targetPath + "-shm")
	if err := os.Rename(tmp, targetPath); err != nil {
		_ = os.Remove(tmp)
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	// The restored catalog carries the secret table, so restrict it to owner-only.
	// This is best-effort: a filesystem without Unix permissions is not a restore
	// failure, and the next read-write open re-applies it anyway.
	_ = os.Chmod(targetPath, 0o600)
	return nil
}

// copyFile copies src to a freshly created dst, honoring context cancellation, and
// removes the partial dst on any failure. The caller is expected to pass a temp
// path so a failure never damages a real target.
func copyFile(ctx context.Context, src, dst string) error {
	const op = "port.copy"
	in, err := os.Open(src)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = out.Close()
			_ = os.Remove(dst)
		}
	}()

	// Copy in bounded chunks, checking the context between them, so a canceled
	// restore stops promptly instead of blocking until EOF on a multi-gigabyte file.
	buf := make([]byte, 1<<20) // 1 MiB
	for {
		if err := ctx.Err(); err != nil {
			return waxerr.FromContext(op, err, waxerr.CodeIO)
		}
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return waxerr.Wrap(waxerr.CodeIO, op, werr)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, rerr)
		}
	}
	if err := out.Sync(); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	if err := out.Close(); err != nil {
		return waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	ok = true
	return nil
}
