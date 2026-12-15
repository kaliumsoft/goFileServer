// Package slm owns durable storage-lifecycle job state.
package slm

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"ncclone/internal/db"
)

const (
	StatePending = "pending"
	StateRunning = "running"
	StateDone    = "done"
	StateFailed  = "failed"
)

var ErrStaleJob = errors.New("stale SLM job")

type Job struct {
	ID, GenerationID, DestinationID   int64
	DedupeKey, Action, State          string
	PolicyRevision, Attempts          int64
	NextRun, LeaseUntil, Fence        int64
	LeaseOwner, Checkpoint, LastError string
	ObjectKey                         string
}

type Queue struct{ DB *db.DB }

func (q Queue) Enqueue(ctx context.Context, generationID, destinationID, policyRevision int64, action, dedupeKey, objectKey string) (*Job, error) {
	now := time.Now().Unix()
	var job Job
	err := q.DB.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO slm_jobs
			(dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (dedupe_key) DO NOTHING`, dedupeKey, generationID, action, destinationID, policyRevision, StatePending, now, objectKey); err != nil {
			return err
		}
		return scanJob(tx.QueryRow(ctx, `SELECT id, dedupe_key, generation_id, action, destination_id,
			policy_revision, state, attempts, next_run, lease_owner, lease_until, fence, checkpoint, last_error, object_key
			FROM slm_jobs WHERE dedupe_key = ?`, dedupeKey), &job)
	})
	return &job, err
}

func (q Queue) Claim(ctx context.Context, owner string, lease time.Duration) (*Job, error) {
	now := time.Now().Unix()
	var job Job
	err := q.DB.InTx(ctx, func(tx *db.Tx) error {
		row := tx.QueryRow(ctx, `SELECT id, dedupe_key, generation_id, action, destination_id,
			policy_revision, state, attempts, next_run, lease_owner, lease_until, fence, checkpoint, last_error, object_key
			FROM slm_jobs WHERE (state = ? AND next_run <= ?) OR (state = ? AND lease_until <= ?)
			ORDER BY id LIMIT 1`, StatePending, now, StateRunning, now)
		if err := scanJob(row, &job); err != nil {
			return err
		}
		job.Fence++
		job.Attempts++
		job.State = StateRunning
		job.LeaseOwner = owner
		job.LeaseUntil = time.Now().Add(lease).Unix()
		_, err := tx.Exec(ctx, `UPDATE slm_jobs SET state = ?, attempts = ?, lease_owner = ?, lease_until = ?, fence = ? WHERE id = ?`,
			job.State, job.Attempts, job.LeaseOwner, job.LeaseUntil, job.Fence, job.ID)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &job, err
}

func (q Queue) Complete(ctx context.Context, job *Job) error {
	return q.updateClaim(ctx, job, StateDone, "")
}

func (q Queue) Fail(ctx context.Context, job *Job, next time.Time, message string) error {
	return q.updateClaimAt(ctx, job, StatePending, next, message)
}

func (q Queue) updateClaim(ctx context.Context, job *Job, state, message string) error {
	return q.updateClaimAt(ctx, job, state, time.Time{}, message)
}

func (q Queue) updateClaimAt(ctx context.Context, job *Job, state string, next time.Time, message string) error {
	nextRun := job.NextRun
	if !next.IsZero() {
		nextRun = next.Unix()
	}
	result, err := q.DB.Exec(ctx, `UPDATE slm_jobs SET state = ?, next_run = ?, lease_owner = '', lease_until = 0, last_error = ?
		WHERE id = ? AND state = ? AND lease_owner = ? AND fence = ?`, state, nextRun, message, job.ID, StateRunning, job.LeaseOwner, job.Fence)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrStaleJob
	}
	return err
}

type scanner interface{ Scan(...any) error }

func scanJob(row scanner, j *Job) error {
	return row.Scan(&j.ID, &j.DedupeKey, &j.GenerationID, &j.Action, &j.DestinationID,
		&j.PolicyRevision, &j.State, &j.Attempts, &j.NextRun, &j.LeaseOwner, &j.LeaseUntil,
		&j.Fence, &j.Checkpoint, &j.LastError, &j.ObjectKey)
}
