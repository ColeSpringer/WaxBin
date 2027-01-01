package sqlite

import (
	"context"
	"database/sql"
	"strings"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// currentDiagVersion is the diagnostic rule-set version. Bump it when the rules
// change what would be derived from the same bytes: the audit's coverage finding
// then reports the affected files as not yet derived, and the user can choose to run
// `scan --force`. A mismatch never triggers a re-derive on its own.
const currentDiagVersion = 15 // 2: WaxLabel 1.6 (FLAC truncation; WavPack, APE, WMA parsed natively); 3: 1.6.2 (WMA marker chapters); 4: 1.7 and 1.8 (hi-res MP4 and HE-AAC rates, QuickTime and AIFF-C codec names, Opus and ASF essence extents); 5: WaxFlow 446ca31 cue sheets (tolerant reading, data-track boundaries, hidden track one audio); 6: display fallbacks from sort tags and file-name numbers; 7: copies and other encodings attached as alternates (duplicate_copy, alternate_encoding); 8: audiobook classification (audiobook genres, an audiobook root's files, the folder rule); 9: WaxLabel 1.9 to 1.13 (MP3, ADTS, WavPack, Monkey's Audio and Musepack essence extents v2, MP4 mp4-samples-v4, lengths as decoders play them, a cut file named in every format, chained Ogg read whole) and cue sheet track totals; 10: WaxLabel 1.14 and 1.15 (recordings that open inside a frame, GStreamer M4A tags, WMA and Matroska lengths by their frames), joined streams as a book's chapters, the length that plays where a parse stops short, unplayed_audio, and file stamps kept out of the custom tags; 11: every composer and album artist a file states and not the first alone, and the album artists as credits; 12: artist ids an ID3v2.3 tag joins in one value, and the ids beside a book's authors; 13: each track's medium and original date, and every label and catalog number; 14: a track's credits for the roles behind it (a lyricist, a producer) and what its performers play; 15: whether a track is explicit or the clean version

// replaceFileDiagnosticsTx makes one writer's diagnostics for a file exactly ds,
// deleting that origin's existing rows and inserting the current set. It touches
// only the given origin's rows, so writers cannot clear each other's findings and a
// retry that comes back clean clears its own stale rows.
func replaceFileDiagnosticsTx(ctx context.Context, tx *sql.Tx, fileID int64, origin model.DiagnosticOrigin, ds []model.FileDiagnostic) error {
	return replaceStampedDiagnosticsTx(ctx, tx, fileID, origin, "", ds)
}

// replaceStampedDiagnosticsTx is replaceFileDiagnosticsTx for a writer that stamps each
// row with the essence it describes, which only the analyze origin does ("" stamps
// none). diagnosticCurrent hides a stamped row once the file's essence moves on.
func replaceStampedDiagnosticsTx(ctx context.Context, tx *sql.Tx, fileID int64, origin model.DiagnosticOrigin, essence string, ds []model.FileDiagnostic) error {
	// The owed ledger is not part of any writer's set: its rows settle field by field
	// (SettleTagWriteOwed), so a write-back replacing its drift rows leaves them be.
	if _, err := tx.ExecContext(ctx, "DELETE FROM file_diagnostic WHERE file_id = ? AND origin = ? AND code <> ?",
		fileID, string(origin), string(model.DiagTagWriteOwed)); err != nil {
		return err
	}
	return addDiagnosticsTx(ctx, tx, fileID, origin, essence, ds)
}

func addDiagnosticsTx(ctx context.Context, tx *sql.Tx, fileID int64, origin model.DiagnosticOrigin, essence string, ds []model.FileDiagnostic) error {
	now := nowNS()
	for _, d := range ds {
		if err := upsertFileDiagnosticTx(ctx, tx, fileID, origin, essence, d, now); err != nil {
			return err
		}
	}
	return nil
}

// upsertFileDiagnosticTx writes one diagnostic row, defaulting the severity to warn and
// the seen time to now, with the detail escaped and capped whoever wrote it. The primary
// key is (file_id, origin, code, tag_key), so one writer reporting the same code for the
// same key twice collapses to the last one rather than failing the whole scan
// transaction.
func upsertFileDiagnosticTx(ctx context.Context, tx *sql.Tx, fileID int64, origin model.DiagnosticOrigin, essence string, d model.FileDiagnostic, now int64) error {
	sev := d.Severity
	if sev == "" {
		sev = model.SeverityWarn
	}
	seen := d.SeenAt
	if seen == 0 {
		seen = now
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO file_diagnostic
		(file_id, origin, code, severity, tag_key, detail, seen_at, essence, source, provider, writes)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(file_id, origin, code, tag_key) DO UPDATE SET
			severity=excluded.severity, detail=excluded.detail, seen_at=excluded.seen_at,
			essence=excluded.essence, source=excluded.source, provider=excluded.provider, writes=excluded.writes`,
		fileID, string(origin), string(d.Code), string(sev), d.TagKey, model.CapDetail(d.Detail), seen, nullStr(essence),
		string(d.Source), d.Provider, d.Writes)
	return err
}

// stampDiagVersionTx records that a file's diagnostics were derived under the
// current rule set. Only the scan path calls it, and it stays out of
// replaceFileDiagnosticsTx on purpose: that helper also backs the writer-origin
// entry point, so a stamp inside it would let an organize run mark a never-scanned
// file as derived, and the scan pass would skip the file from then on.
func stampDiagVersionTx(ctx context.Context, tx *sql.Tx, fileID int64) error {
	_, err := tx.ExecContext(ctx, "UPDATE file SET diag_version = ? WHERE id = ?", currentDiagVersion, fileID)
	return err
}

// PutFileDiagnostics replaces one writer's diagnostics for a file, keyed by FilePID.
//
// The PID key matters. Both callers already hold one, and UpdateFileStateIfUnchanged
// takes a FilePID too. A path key would be wrong for organize, which retags at the
// source path and then moves the file, with CommitMove rewriting the path row in
// between; a path-keyed call would be order-sensitive against that window for no
// benefit. file_diagnostic is keyed by file_id, which follows a move on its own.
//
// The scan path cannot serve as the only entry point, because a no-op write that
// carries a warning never reaches UpdateFileStateIfUnchanged.
func (s *Store) PutFileDiagnostics(ctx context.Context, filePID model.PID, origin model.DiagnosticOrigin, ds []model.FileDiagnostic) error {
	return s.putDiagnostics(ctx, "store.PutFileDiagnostics", filePID, origin, ds, replaceFileDiagnosticsTx)
}

// PutWriteDiagnostics is PutFileDiagnostics for a landed write of some of a file's tags, named as
// its warnings name them. What an earlier write lost of any other tag is lost still, so those rows
// stay, and so does a refusal of artist ids, which goes once the file has them or could take them
// (settleArtistIDOwedTx).
func (s *Store) PutWriteDiagnostics(ctx context.Context, filePID model.PID, origin model.DiagnosticOrigin, named []string, ds []model.FileDiagnostic) error {
	return s.putDiagnostics(ctx, "store.PutWriteDiagnostics", filePID, origin, ds,
		func(ctx context.Context, tx *sql.Tx, fileID int64, origin model.DiagnosticOrigin, ds []model.FileDiagnostic) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM file_diagnostic WHERE file_id = ? AND origin = ? AND code <> ?
				AND (code <> ? OR tag_key = '' OR tag_key IN (SELECT value FROM json_each(?)))
				AND (code <> ? OR tag_key NOT IN (`+quotedList(artistIDTags)+`))`,
				fileID, string(origin), string(model.DiagTagWriteOwed), string(model.DiagTagWriteLost), jsonOf(named), string(model.DiagTagWriteUnsynced)); err != nil {
				return err
			}
			return addDiagnosticsTx(ctx, tx, fileID, origin, "", ds)
		})
}

func (s *Store) putDiagnostics(ctx context.Context, op string, filePID model.PID, origin model.DiagnosticOrigin, ds []model.FileDiagnostic,
	replace func(context.Context, *sql.Tx, int64, model.DiagnosticOrigin, []model.FileDiagnostic) error) error {
	// Callers hand over their whole set on every run so that a clean run clears what a
	// prior one left, which makes the common call "nothing to record for a file that
	// has nothing recorded". One indexed read answers that, and costs far less than a
	// write transaction and its fsync for every organized or retagged file.
	if len(ds) == 0 {
		has, err := s.hasFileDiagnostics(ctx, filePID, origin)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		if !has {
			return nil
		}
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		fileID, err := idByPIDTx(ctx, tx, "file", filePID, op)
		if err != nil {
			return err
		}
		return waxerr.Wrap(waxerr.CodeIO, op, replace(ctx, tx, fileID, origin, ds))
	})
}

// AddFileDiagnostic records one diagnostic for a file under one writer, leaving that
// writer's other rows as they are. It is for a write that failed: a failure lands
// nothing and proves nothing about the file, so what a landed write recorded (a value
// the format could not store) still holds and must not be replaced away with it. The
// same code and key updates in place.
func (s *Store) AddFileDiagnostic(ctx context.Context, filePID model.PID, origin model.DiagnosticOrigin, d model.FileDiagnostic) error {
	const op = "store.AddFileDiagnostic"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		fileID, err := idByPIDTx(ctx, tx, "file", filePID, op)
		if err != nil {
			return err
		}
		if err := upsertFileDiagnosticTx(ctx, tx, fileID, origin, "", d, nowNS()); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return nil
	})
}

// diagnosticFilterSQL lowers a DiagnosticFilter into a WHERE fragment and its
// bind args (both empty for the zero filter, so that path runs today's full-dump
// SQL). The enum dimensions are validated against their vocabularies first, so
// a typo is CodeInvalid rather than a silently empty result, the same
// fail-closed treatment the facet group-by and entity-kind enums get. A library,
// file, or item scope resolves the pid to its rowid first, so an unknown one is
// CodeNotFound before any diagnostic SQL runs.
// The origin/code filters ride the file_diagnostic primary key and
// file_diagnostic_code index, the library filter rides file_library, the file filter
// rides file_diagnostic's own file_id-leading primary key, and the item filter's
// subquery rides item_file's item_id-leading primary key and materializes once; no
// new index is needed at this table's grain.
func (s *Store) diagnosticFilterSQL(ctx context.Context, filter model.DiagnosticFilter, op string) (string, []any, error) {
	conds := []string{diagnosticCurrent}
	var args []any
	if filter.Origin != "" {
		if !filter.Origin.Valid() {
			return "", nil, waxerr.New(waxerr.CodeInvalid, op, "unknown diagnostic origin: "+string(filter.Origin))
		}
		conds = append(conds, "d.origin = ?")
		args = append(args, string(filter.Origin))
	}
	if filter.Code != "" {
		if !filter.Code.Valid() {
			return "", nil, waxerr.New(waxerr.CodeInvalid, op, "unknown diagnostic code: "+string(filter.Code))
		}
		conds = append(conds, "d.code = ?")
		args = append(args, string(filter.Code))
	}
	if filter.Severity != "" {
		if !filter.Severity.Valid() {
			return "", nil, waxerr.New(waxerr.CodeInvalid, op, "unknown severity: "+string(filter.Severity))
		}
		conds = append(conds, "d.severity = ?")
		args = append(args, string(filter.Severity))
	}
	for _, src := range []struct {
		v  model.ProvenanceSource
		eq string
	}{{filter.Source, "="}, {filter.ExcludeSource, "<>"}} {
		if src.v == "" {
			continue
		}
		if !src.v.Valid() {
			return "", nil, waxerr.New(waxerr.CodeInvalid, op, "unknown provenance source: "+string(src.v))
		}
		conds = append(conds, "d.source "+src.eq+" ?")
		args = append(args, string(src.v))
	}
	if filter.LibraryPID != "" {
		ids, err := s.libraryIDsByPIDs(ctx, []model.PID{filter.LibraryPID}, op)
		if err != nil {
			return "", nil, err
		}
		conds = append(conds, "f.library_id = ?")
		args = append(args, ids[0])
	}
	if filter.FilePID != "" {
		id, err := fileIDByPIDRead(ctx, s.rdb(), filter.FilePID, op)
		if err != nil {
			return "", nil, err
		}
		conds = append(conds, "d.file_id = ?")
		args = append(args, id)
	}
	if filter.ItemPID != "" {
		id, err := itemIDByPIDRead(ctx, s.rdb(), filter.ItemPID, op)
		if err != nil {
			return "", nil, err
		}
		conds = append(conds, "d.file_id IN (SELECT itf.file_id FROM item_file itf WHERE itf.item_id = ?)")
		args = append(args, id)
	}
	return " WHERE " + strings.Join(conds, " AND "), args, nil
}

// diagnosticCurrent keeps, reading the row as d and its file as f, every diagnostic but
// an analyze verdict on audio the file no longer holds.
const diagnosticCurrent = "(d.essence IS NULL OR d.essence = f.essence_hash)"

// diagnosticItemPID is the pid of the one item a row's file backs, NULL when it backs
// several or none; item_file_file serves it.
const diagnosticItemPID = `(SELECT CASE WHEN COUNT(DISTINCT itf.item_id) = 1 THEN MIN(pi.pid) END
		FROM item_file itf JOIN playable_item pi ON pi.id = itf.item_id WHERE itf.file_id = d.file_id)`

// FileDiagnostics returns the persisted diagnostics matching the filter, each
// joined to its file's display path. Ordering is deterministic (path, origin,
// code, key) so capped and offset-paged output is stable. The zero filter is the
// full dump the audit reads.
func (s *Store) FileDiagnostics(ctx context.Context, filter model.DiagnosticFilter) ([]model.FileDiagnostic, error) {
	const op = "store.FileDiagnostics"
	where, args, err := s.diagnosticFilterSQL(ctx, filter, op)
	if err != nil {
		return nil, err
	}
	item := diagnosticItemPID
	if filter.OmitItemPID {
		item = "NULL"
	}
	stmt := `SELECT f.pid, f.display_path, d.origin, d.code,
		d.severity, d.tag_key, d.detail, d.seen_at, d.source, d.provider, d.strip, d.writes, ` + item + `
		FROM file_diagnostic d JOIN file f ON f.id = d.file_id` + where + `
		ORDER BY f.display_path, d.origin, d.code, d.tag_key`
	switch {
	case filter.Limit > 0:
		stmt += " LIMIT ?"
		args = append(args, filter.Limit)
		if filter.Offset > 0 {
			stmt += " OFFSET ?"
			args = append(args, filter.Offset)
		}
	case filter.Offset > 0:
		stmt += " LIMIT -1 OFFSET ?" // SQLite requires a LIMIT before OFFSET
		args = append(args, filter.Offset)
	}
	rows, err := s.rdb().QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.FileDiagnostic
	for rows.Next() {
		var d model.FileDiagnostic
		var origin, code, sev, source, strip string
		var item sql.NullString
		if err := rows.Scan(&d.FilePID, &d.DisplayPath, &origin, &code, &sev, &d.TagKey, &d.Detail, &d.SeenAt,
			&source, &d.Provider, &strip, &d.Writes, &item); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		d.Origin, d.Code, d.Severity = model.DiagnosticOrigin(origin), model.DiagnosticCode(code), model.AuditSeverity(sev)
		d.Source, d.ItemPID, d.Strip = model.ProvenanceSource(source), model.PID(item.String), parseOwedStrip(strip)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// DiagnosticSummary returns the matching diagnostics grouped by writer, code,
// and severity, most severe band first (then origin and code for a stable
// order). It answers "what is wrong, roughly how much" without materializing
// per-file rows. The filter's dimensions apply; Limit and Offset do not, since
// a summary is an aggregation over the whole match and its bucket count is
// bounded by the curated code vocabulary. The file join always rides along so
// the one statement serves the library scope too; it is a PK probe per row on a
// table sized by real findings, not by the catalog.
//
// Sharing diagnosticFilterSQL means it takes the file and item scopes as well, which
// is worth knowing: "how bad is this one item" is a real question, and this is where
// it is answered.
func (s *Store) DiagnosticSummary(ctx context.Context, filter model.DiagnosticFilter) ([]model.DiagnosticCount, error) {
	const op = "store.DiagnosticSummary"
	where, args, err := s.diagnosticFilterSQL(ctx, filter, op)
	if err != nil {
		return nil, err
	}
	stmt := `SELECT d.origin, d.code, d.severity, COUNT(*)
		FROM file_diagnostic d JOIN file f ON f.id = d.file_id` + where + `
		GROUP BY d.origin, d.code, d.severity
		ORDER BY CASE d.severity WHEN 'error' THEN 0 WHEN 'warn' THEN 1 ELSE 2 END, d.origin, d.code`
	rows, err := s.rdb().QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []model.DiagnosticCount
	for rows.Next() {
		var c model.DiagnosticCount
		var origin, code, sev string
		if err := rows.Scan(&origin, &code, &sev, &c.Count); err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		c.Origin, c.Code, c.Severity = model.DiagnosticOrigin(origin), model.DiagnosticCode(code), model.AuditSeverity(sev)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return out, nil
}

// hasFileDiagnostics reports whether a file already carries rows for one writer. It
// is the guard that lets a no-op replace skip its write transaction, so it leaves out
// the owed ledger, which a replace never touches. file.pid is unique-indexed and
// file_diagnostic's primary key leads with file_id, so the check costs two index lookups.
func (s *Store) hasFileDiagnostics(ctx context.Context, filePID model.PID, origin model.DiagnosticOrigin) (bool, error) {
	var n int
	err := s.rdb().QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM file_diagnostic d JOIN file f ON f.id = d.file_id
		WHERE f.pid = ? AND d.origin = ? AND d.code <> ?)`,
		string(filePID), string(origin), string(model.DiagTagWriteOwed)).Scan(&n)
	if err != nil {
		return false, err
	}
	return n != 0, nil
}

// CountFileDiagnostics returns how many diagnostics are recorded, without building
// them. Doctor wants only the number, and materializing every row (a join to file
// plus an ORDER BY) just to take its length would scale the cost with how many
// problems a library has.
//
// It takes no filter on purpose, and adding one would be a mistake. This is the
// whole-catalog health count; scoping it would make "how many diagnostics does this
// catalog have" answer a different question per caller. A scoped count wants its own
// method. So does a badge count per row in a list view: that is one
// GROUP BY itf.item_id read over the same join, never a fan-out of ItemPID-filtered
// calls.
func (s *Store) CountFileDiagnostics(ctx context.Context) (int, error) {
	const op = "store.CountFileDiagnostics"
	var n int
	if err := s.rdb().QueryRowContext(ctx, "SELECT COUNT(*) FROM file_diagnostic d JOIN file f ON f.id = d.file_id WHERE "+
		diagnosticCurrent).Scan(&n); err != nil {
		return 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return n, nil
}

// DiagnosticCoverage reports how many audio files have not had diagnostics derived
// under the current rule set, and the total. It is what lets the audit say that no
// rows means clean, and state its coverage alongside. Without it, no rows could mean
// clean, not yet derived, or derived under an older rule set, differently per file.
//
// It runs one aggregate query over the file table. That is a table scan: no index
// covers diag_version, and adding one would tax every scan's writes to speed up a
// count that runs once per audit. The cost worth comparing against is the one it
// replaces, re-reading and re-hashing every file on disk.
func (s *Store) DiagnosticCoverage(ctx context.Context) (stale, total int, err error) {
	const op = "store.DiagnosticCoverage"
	err = s.rdb().QueryRowContext(ctx, `SELECT
		COUNT(*) FILTER (WHERE diag_version < ?), COUNT(*)
		FROM file WHERE kind = ?`, currentDiagVersion, string(model.FileAudio)).Scan(&stale, &total)
	if err != nil {
		return 0, 0, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	return stale, total, nil
}

// PutDecodeVerdict records what the analyze pass's decode found wrong with a file it
// could not analyze at all, under the analyze origin and for the essence it read, so
// the audit reports the file although no analysis landed. A later analysis of the same
// audio replaces it.
func (s *Store) PutDecodeVerdict(ctx context.Context, filePID model.PID, essence string, ds []model.FileDiagnostic) error {
	const op = "store.PutDecodeVerdict"
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		fileID, err := idByPIDTx(ctx, tx, "file", filePID, op)
		if err != nil {
			return err
		}
		if err := replaceStampedDiagnosticsTx(ctx, tx, fileID, model.OriginAnalyze, essence, ds); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		return nil
	})
}
