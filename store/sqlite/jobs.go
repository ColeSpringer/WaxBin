package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/colespringer/waxbin/model"
	"github.com/colespringer/waxbin/waxerr"
)

// Compile-time assertion that Store satisfies the job-store port.
var _ model.JobStore = (*Store)(nil)

// AcquireLease takes scope for holder, returning false (no error) when the scope is
// already held. The scope PRIMARY KEY makes this atomic.
func (s *Store) AcquireLease(ctx context.Context, scope, holder string) (bool, error) {
	acquired := false
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx,
			"INSERT INTO lease(scope, holder) VALUES (?,?) ON CONFLICT(scope) DO NOTHING", scope, holder)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, "store.AcquireLease", err)
		}
		n, _ := r.RowsAffected()
		acquired = n > 0
		return nil
	})
	return acquired, err
}

// ReleaseLease drops scope's lease if holder holds it.
func (s *Store) ReleaseLease(ctx context.Context, scope, holder string) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"DELETE FROM lease WHERE scope = ? AND holder = ?", scope, holder)
		return waxerr.Wrap(waxerr.CodeIO, "store.ReleaseLease", err)
	})
}

// CreateJob inserts a new job row, assigning its ID, and its PID when it has none.
func (s *Store) CreateJob(ctx context.Context, j *model.Job) error {
	pid := j.PID
	if pid == "" {
		pid = model.NewPID()
	}
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx,
			`INSERT INTO job(pid, kind, scope, state, owner, progress, message, error, target_type, target_pid,
			   params, started_at, heartbeat_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			string(pid), j.Kind, j.Scope, string(j.State), j.Owner, j.Progress, j.Message, j.Error,
			j.TargetType, string(j.TargetPID), j.Params, j.StartedAt, j.HeartbeatAt)
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, "store.CreateJob", err)
		}
		id, err := r.LastInsertId()
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, "store.CreateJob", err)
		}
		j.ID, j.PID = id, pid
		return appendChange(ctx, tx, "job", pid, model.OpCreate)
	})
}

// FinishJob writes the end of a job whose row still reads running and drops the lease the
// job holds under its pid, in one transaction, so no reader finds the job ended while its
// scope is still held. A row that has ended already (reclaimed, or an end written before)
// is left as it is.
func (s *Store) FinishJob(ctx context.Context, j *model.Job) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx,
			`UPDATE job SET state=?, progress=?, message=?, error=?, error_code=?, error_reason=?, result=?, heartbeat_at=?, finished_at=?
			 WHERE pid=? AND state=?`,
			string(j.State), j.Progress, j.Message, j.Error, string(j.ErrorCode), string(j.ErrorReason), j.Result, j.HeartbeatAt,
			nullInt64(j.FinishedAt), string(j.PID), string(model.JobRunning))
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, "store.FinishJob", err)
		}
		n, err := r.RowsAffected()
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, "store.FinishJob", err)
		}
		if n == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM lease WHERE scope = ? AND holder = ?", j.Scope, string(j.PID)); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, "store.FinishJob", err)
		}
		return appendChange(ctx, tx, "job", j.PID, model.OpUpdate)
	})
}

// Heartbeat bumps a running job's liveness, progress, and message.
func (s *Store) Heartbeat(ctx context.Context, jobID, ts int64, progress float64, msg string) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			"UPDATE job SET heartbeat_at=?, progress=?, message=? WHERE id=?", ts, progress, msg, jobID)
		return waxerr.Wrap(waxerr.CodeIO, "store.Heartbeat", err)
	})
}

// SaveJobResult writes a running job's result so far, a checkpoint a job reclaimed after a
// crash keeps. Like Heartbeat it emits no change row: a tailer reads the job row itself.
func (s *Store) SaveJobResult(ctx context.Context, pid model.PID, result json.RawMessage) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE job SET result = ? WHERE pid = ?", string(result), string(pid))
		return waxerr.Wrap(waxerr.CodeIO, "store.SaveJobResult", err)
	})
}

// SaveJobParams writes what a running job was asked to do, once it knows it, with no
// change row.
func (s *Store) SaveJobParams(ctx context.Context, pid model.PID, params json.RawMessage) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE job SET params = ? WHERE pid = ?", string(params), string(pid))
		return waxerr.Wrap(waxerr.CodeIO, "store.SaveJobParams", err)
	})
}

// UnfinishedJobs returns the jobs of a kind that ended before they finished (failed,
// canceled, or reclaimed as crashed), newest first.
func (s *Store) UnfinishedJobs(ctx context.Context, kind string) ([]*model.Job, error) {
	const op = "store.UnfinishedJobs"
	rows, err := s.rdb().QueryContext(ctx, jobSelect+" WHERE kind = ? AND state IN (?, ?, ?) ORDER BY id DESC", kind,
		string(model.JobFailed), string(model.JobCanceled), string(model.JobCrashed))
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
	}
	defer rows.Close()
	var out []*model.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, op, err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ListJobs returns recent jobs, newest first.
func (s *Store) ListJobs(ctx context.Context, limit int) ([]*model.Job, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.rdb().QueryContext(ctx, jobSelect+" ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, "store.ListJobs", err)
	}
	defer rows.Close()
	var out []*model.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, waxerr.Wrap(waxerr.CodeIO, "store.ListJobs", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// JobByPID returns a single job by public id.
func (s *Store) JobByPID(ctx context.Context, pid model.PID) (*model.Job, error) {
	j, err := scanJob(s.rdb().QueryRowContext(ctx, jobSelect+" WHERE pid = ?", string(pid)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, waxerr.New(waxerr.CodeNotFound, "store.JobByPID", "no such job: "+string(pid))
	}
	if err != nil {
		return nil, waxerr.Wrap(waxerr.CodeIO, "store.JobByPID", err)
	}
	return j, nil
}

// HasRunningJob reports whether any job is currently in the running state. It is
// the guard a maintenance hand-off checks before closing the store: closing it
// while a server-run scan/analyze/enrich/organize is mid-pass would abort that job.
// Orphaned "running" rows from a dead owner are reclaimed to crashed on Open, so a
// running row here means a live in-process job.
func (s *Store) HasRunningJob(ctx context.Context) (bool, error) {
	var exists int
	err := s.rdb().QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM job WHERE state = ?)", string(model.JobRunning)).Scan(&exists)
	if err != nil {
		return false, waxerr.Wrap(waxerr.CodeIO, "store.HasRunningJob", err)
	}
	return exists > 0, nil
}

// ReclaimOrphans is called on Open while holding the exclusive write flock: any
// still-running job belongs to a dead prior owner, so mark it crashed and drop
// every lease. Recovery is based on the flock, not PID checks.
func (s *Store) ReclaimOrphans(ctx context.Context, ts int64) (int, error) {
	var reclaimed int
	err := s.writeTx(ctx, func(tx *sql.Tx) error {
		// Collect the pids first so each transition gets a change_log delta, like
		// every other job mutation (a consumer that cached one as "running" sees
		// it go crashed).
		rows, err := tx.QueryContext(ctx, "SELECT pid FROM job WHERE state = ?", string(model.JobRunning))
		if err != nil {
			return waxerr.Wrap(waxerr.CodeIO, "store.ReclaimOrphans", err)
		}
		var pids []model.PID
		for rows.Next() {
			var pid model.PID
			if err := rows.Scan(&pid); err != nil {
				rows.Close()
				return waxerr.Wrap(waxerr.CodeIO, "store.ReclaimOrphans", err)
			}
			pids = append(pids, pid)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return waxerr.Wrap(waxerr.CodeIO, "store.ReclaimOrphans", err)
		}
		rows.Close()

		if _, err := tx.ExecContext(ctx,
			`UPDATE job SET state=?, finished_at=?, error='reclaimed: owner not live' WHERE state=?`,
			string(model.JobCrashed), ts, string(model.JobRunning)); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, "store.ReclaimOrphans", err)
		}
		reclaimed = len(pids)
		for _, pid := range pids {
			if err := appendChange(ctx, tx, "job", pid, model.OpUpdate); err != nil {
				return waxerr.Wrap(waxerr.CodeIO, "store.ReclaimOrphans", err)
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM lease"); err != nil {
			return waxerr.Wrap(waxerr.CodeIO, "store.ReclaimOrphans", err)
		}
		return nil
	})
	return reclaimed, err
}

const jobSelect = `SELECT id, pid, kind, scope, state, owner, progress, message, error, error_code, error_reason, params,
	result, target_type, target_pid, started_at, heartbeat_at, finished_at FROM job`

func scanJob(sc rowScanner) (*model.Job, error) {
	var j model.Job
	var finished sql.NullInt64
	if err := sc.Scan(&j.ID, &j.PID, &j.Kind, &j.Scope, &j.State, &j.Owner, &j.Progress,
		&j.Message, &j.Error, &j.ErrorCode, &j.ErrorReason, &j.Params, &j.Result, &j.TargetType, &j.TargetPID, &j.StartedAt,
		&j.HeartbeatAt, &finished); err != nil {
		return nil, err
	}
	j.FinishedAt = finished.Int64
	return &j, nil
}
