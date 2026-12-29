package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// This file holds what each file of an item says of its release date (file.release_date) against the
// date the catalog has for the item.

// fileDateExpr is the date a write of an item's date or year leaves the file f with, for each row of
// fileDateFrom. An item dated as its primary file is of its own, before any write of ours, leaves every
// file its own date, so an edit taken back gives each the one it had. That goes for the parts of a book
// at any time, which can come out on days of their own, and for the copies of a song where a write took
// theirs. Any other date is the item's, for every file.
const (
	fileDateExpr = `CASE WHEN ` + itemDateExpr + ` = COALESCE(pf.release_date_was, pf.release_date)
		AND (bk.item_id IS NOT NULL OR f.release_date_was IS NOT NULL OR pf.release_date_was IS NOT NULL)
		THEN COALESCE(NULLIF(COALESCE(f.release_date_was, f.release_date), ''), ` + itemDateExpr + `) ELSE ` + itemDateExpr + ` END`
	fileDateFrom = `item_file jf JOIN file f ON f.id = jf.file_id
		LEFT JOIN track t ON t.item_id = jf.item_id LEFT JOIN book bk ON bk.item_id = jf.item_id
		LEFT JOIN item_file pj ON pj.item_id = jf.item_id AND pj.role = 'primary' LEFT JOIN file pf ON pf.id = pj.file_id`
	// fileDateAgrees is true of a file that says what the owed row d.tag_key asks of it.
	fileDateAgrees = `CASE d.tag_key WHEN 'date' THEN f.release_date = ` + fileDateExpr + `
		ELSE substr(f.release_date, 1, 4) = substr(` + fileDateExpr + `, 1, 4) END`
)

// FileDates returns the date a write of an item's date or year leaves each of its files with, for the
// files where that is another than the item's (fileDateExpr).
func (s *Store) FileDates(ctx context.Context, itemPID model.PID) (map[model.PID]string, error) {
	const op = "store.FileDates"
	out := map[model.PID]string{}
	err := queryEach(ctx, s.rdb(), `SELECT f.pid, `+fileDateExpr+` AS own FROM `+fileDateFrom+`
		JOIN playable_item pi ON pi.id = jf.item_id WHERE pi.pid = ? AND own <> `+itemDateExpr, []any{string(itemPID)}, func(scan func(...any) error) error {
		var file model.PID
		var date string
		err := scan(&file, &date)
		out[file] = date
		return err
	})
	return out, waxerr.Wrap(waxerr.CodeIO, op, err)
}

// settleStatedDatesTx drops the owed years and dates that the files where picks from item_file say
// already.
func settleStatedDatesTx(ctx context.Context, tx *sql.Tx, where string, arg int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM file_diagnostic AS d WHERE d.origin = ?2 AND d.code = ?3 AND d.tag_key IN ('year', 'date')
		AND d.file_id IN (SELECT file_id FROM item_file WHERE `+where+`)
		AND EXISTS (SELECT 1 FROM `+fileDateFrom+` WHERE jf.file_id = d.file_id AND `+fileDateAgrees+`)`,
		arg, string(model.OriginEdit), string(model.DiagTagWriteOwed))
	return err
}

// fileSaysDateTx reports whether a file of an item says the year or the date (field) a write of the
// item's leaves it with.
func fileSaysDateTx(ctx context.Context, tx *sql.Tx, fileID, itemID int64, field string) (bool, error) {
	var agrees bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM (SELECT ?3 AS tag_key) d, `+fileDateFrom+`
		WHERE jf.file_id = ?1 AND jf.item_id = ?2 AND `+fileDateAgrees+`)`, fileID, itemID, field).Scan(&agrees)
	return agrees, err
}

// statedDateTx is the release date an item of year has where its primary file gives one of that year,
// or gave one a write took, else the year alone.
func statedDateTx(ctx context.Context, tx *sql.Tx, itemID int64, year int) (string, error) {
	var stated, was string
	err := tx.QueryRowContext(ctx, `SELECT f.release_date, COALESCE(f.release_date_was, '') FROM item_file jf JOIN file f ON f.id = jf.file_id
		WHERE jf.item_id = ? AND jf.role = 'primary'`, itemID).Scan(&stated, &was)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if model.DateYear(stated) != year {
		stated = was
	}
	return model.DateOf(stated, year), err
}

// wroteDateTx records the release date a write of ours left a file giving, and remembers the one it took
// (file.release_date_was): the first, or a later one of the same year, until the file has it back. A
// date cleared is not remembered, so the next one set goes on every file.
func wroteDateTx(ctx context.Context, tx *sql.Tx, fileID int64, date string) error {
	_, err := tx.ExecContext(ctx, `UPDATE file SET release_date = ?2, release_date_was = CASE
			WHEN ?2 IN ('', release_date_was) THEN NULL
			WHEN release_date_was IS NULL THEN release_date
			WHEN substr(release_date_was, 1, 4) = substr(release_date, 1, 4) THEN release_date
			ELSE release_date_was END
		WHERE id = ?1 AND release_date <> ?2`, fileID, date)
	return err
}

// heldDateTx is the locked field of an item, "date" or "year", that a file's date goes against, and
// who set it, "" for none: a year holds nothing against a date of that year.
func heldDateTx(ctx context.Context, tx *sql.Tx, itemID int64, date string) (field string, by model.Attribution, err error) {
	err = tx.QueryRowContext(ctx, `SELECT fp.field, fp.source, COALESCE(fp.provider, '') FROM field_provenance fp JOIN track t ON t.item_id = fp.item_id
		WHERE fp.item_id = ? AND fp.locked = 1 AND (fp.field = 'date' OR fp.field = 'year' AND COALESCE(t.year, 0) <> ?)
		ORDER BY fp.field LIMIT 1`, itemID, model.DateYear(date)).Scan(&field, &by.Source, &by.Provider)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return field, by, err
}
