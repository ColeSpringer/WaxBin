package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// heldLock is the lock standing on a field and whose it is, the zero value for none.
type heldLock struct {
	locked bool
	by     model.Attribution
}

// refusal is the error a write of what, named as the message names it, meets on the lock, nil where there
// is none or force passes it.
func (l heldLock) refusal(force model.Force, op, what string) error {
	if !l.locked || force.Passes(l.by.Source) {
		return nil
	}
	reason := waxerr.Reason("")
	if l.by.Source == model.SourceUser {
		reason = model.ReasonUserLock
	}
	return waxerr.New(waxerr.CodeLocked, op, force.Refusal(what, l.by)).WithReason(reason)
}

// checkForce refuses a force outside the closed vocabulary.
func checkForce(force model.Force, op string) error {
	if !force.Valid() {
		return waxerr.New(waxerr.CodeInvalid, op, "unknown force: "+string(force))
	}
	return nil
}

// fieldLockTx reads the lock on an item field, through its own row or its twin's. Where both are locked
// one holder has them (LockFields).
func fieldLockTx(ctx context.Context, tx *sql.Tx, itemID int64, field string) (heldLock, error) {
	spellings := lockSpellings(field)
	return readLock(tx.QueryRowContext(ctx, "SELECT lock_source, COALESCE(lock_provider, '') FROM field_provenance WHERE item_id = ? AND locked = 1 AND field IN "+
		placeholders(len(spellings))+" LIMIT 1", append([]any{itemID}, anySlice(spellings)...)...))
}

// fieldLocksTx reads the locks on all of an item's fields, a credit's twin included.
func fieldLocksTx(ctx context.Context, tx *sql.Tx, itemID int64) (map[string]heldLock, error) {
	out := map[string]heldLock{}
	rows, err := tx.QueryContext(ctx, "SELECT field, lock_source, COALESCE(lock_provider, '') FROM field_provenance WHERE item_id = ? AND locked = 1", itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var field string
		lock := heldLock{locked: true}
		if err := rows.Scan(&field, &lock.by.Source, &lock.by.Provider); err != nil {
			return nil, err
		}
		for _, spelling := range lockSpellings(field) {
			out[spelling] = lock
		}
	}
	return out, rows.Err()
}

// entityFieldLockTx reads the lock on an entity field.
func entityFieldLockTx(ctx context.Context, tx *sql.Tx, entityType string, entityID int64, field string) (heldLock, error) {
	return readLock(tx.QueryRowContext(ctx,
		"SELECT lock_source, COALESCE(lock_provider, '') FROM entity_curation WHERE entity_type = ? AND entity_id = ? AND field = ? AND locked = 1", entityType, entityID, field))
}

// held is the lock as a write meets it.
func (l artLock) held() heldLock {
	return heldLock{locked: l.Locked, by: model.Attribution{Source: l.LockSource, Provider: l.LockProvider}}
}

func readLock(row *sql.Row) (heldLock, error) {
	lock := heldLock{locked: true}
	err := row.Scan(&lock.by.Source, &lock.by.Provider)
	if errors.Is(err, sql.ErrNoRows) {
		return heldLock{}, nil
	}
	return lock, err
}
