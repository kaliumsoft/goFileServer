// Package slm owns durable storage-lifecycle job state.
package slm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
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
	PolicyID                          int64
}

type Queue struct{ DB *db.DB }

// RepairQuarantined requeues replicas whose bytes failed read verification.
func (q Queue) RepairQuarantined(ctx context.Context) error {
	rows, err := q.DB.Query(ctx, `SELECT c.id, c.generation_id, c.storage_id, c.object_key,
		g.source_path
		FROM slm_copies c JOIN slm_generations g ON g.id = c.generation_id
		WHERE c.state = 'quarantined' AND g.state <> 'retired'
		AND g.source_storage_id IS NOT NULL AND g.source_path <> ''`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var copyID, generationID, destinationID int64
		var objectKey, sourcePath string
		if err := rows.Scan(&copyID, &generationID, &destinationID, &objectKey, &sourcePath); err != nil {
			return err
		}
		if _, err := q.Enqueue(ctx, generationID, destinationID, 0, "copy",
			fmt.Sprintf("slm-repair:%d", copyID), objectKey); err != nil {
			return err
		}
	}
	return rows.Err()
}

type Upload struct {
	UploadID string
	PartSize int64
}

type Part struct {
	Number int
	Offset int64
	Size   int64
	ETag   string
	SHA256 string
}

func (q Queue) Upload(ctx context.Context, jobID int64) (Upload, error) {
	var u Upload
	err := q.DB.QueryRow(ctx, `SELECT upload_id, part_size FROM slm_job_uploads WHERE job_id = ?`, jobID).Scan(&u.UploadID, &u.PartSize)
	return u, err
}

func (q Queue) SaveUpload(ctx context.Context, jobID int64, u Upload) error {
	_, err := q.DB.Exec(ctx, `INSERT INTO slm_job_uploads (job_id, upload_id, part_size, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (job_id) DO UPDATE SET upload_id = excluded.upload_id, part_size = excluded.part_size`, jobID, u.UploadID, u.PartSize, time.Now().Unix())
	return err
}

func (q Queue) Parts(ctx context.Context, jobID int64) (map[int]Part, error) {
	rows, err := q.DB.Query(ctx, `SELECT part_number, offset_bytes, size, etag, sha256 FROM slm_job_parts WHERE job_id = ? ORDER BY part_number`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]Part{}
	for rows.Next() {
		var p Part
		if err := rows.Scan(&p.Number, &p.Offset, &p.Size, &p.ETag, &p.SHA256); err != nil {
			return nil, err
		}
		out[p.Number] = p
	}
	return out, rows.Err()
}

func (q Queue) SavePart(ctx context.Context, jobID int64, p Part) error {
	_, err := q.DB.Exec(ctx, `INSERT INTO slm_job_parts (job_id, part_number, offset_bytes, size, etag, sha256)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (job_id, part_number) DO UPDATE SET offset_bytes = excluded.offset_bytes,
		size = excluded.size, etag = excluded.etag, sha256 = excluded.sha256`, jobID, p.Number, p.Offset, p.Size, p.ETag, p.SHA256)
	return err
}

func (q Queue) Enqueue(ctx context.Context, generationID, destinationID, policyRevision int64, action, dedupeKey, objectKey string) (*Job, error) {
	return q.enqueue(ctx, generationID, destinationID, policyRevision, 0, action, dedupeKey, objectKey)
}

func (q Queue) EnqueueForPolicy(ctx context.Context, generationID, destinationID, policyRevision, policyID int64, action, dedupeKey, objectKey string) (*Job, error) {
	return q.enqueue(ctx, generationID, destinationID, policyRevision, policyID, action, dedupeKey, objectKey)
}

func (q Queue) enqueue(ctx context.Context, generationID, destinationID, policyRevision, policyID int64, action, dedupeKey, objectKey string) (*Job, error) {
	now := time.Now().Unix()
	var job Job
	err := q.DB.InTx(ctx, func(tx *db.Tx) error {
		var owner any
		if policyID != 0 {
			owner = policyID
		}
		if _, err := tx.Exec(ctx, `INSERT INTO slm_jobs
			(dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, policy_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (dedupe_key) DO NOTHING`, dedupeKey, generationID, action, destinationID, policyRevision, StatePending, now, objectKey, owner); err != nil {
			return err
		}
		return scanJob(tx.QueryRow(ctx, `SELECT id, dedupe_key, generation_id, action, destination_id,
			policy_revision, state, attempts, next_run, lease_owner, lease_until, fence, checkpoint, last_error, object_key, COALESCE(policy_id, 0)
			FROM slm_jobs WHERE dedupe_key = ?`, dedupeKey), &job)
	})
	if err == nil {
		logJob(ctx, q.DB, job, "SLM job enqueued", "")
	}
	return &job, err
}

func (q Queue) Claim(ctx context.Context, owner string, lease time.Duration) (*Job, error) {
	now := time.Now().Unix()
	var job Job
	err := q.DB.InTx(ctx, func(tx *db.Tx) error {
		row := tx.QueryRow(ctx, `SELECT id, dedupe_key, generation_id, action, destination_id,
			policy_revision, state, attempts, next_run, lease_owner, lease_until, fence, checkpoint, last_error, object_key, COALESCE(policy_id, 0)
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
	if err == nil {
		logJob(ctx, q.DB, job, "SLM job claimed", "")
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
	if err == nil {
		level := slog.LevelInfo
		if state == StatePending && message != "" {
			level = slog.LevelWarn
		}
		logJobLevel(ctx, q.DB, *job, level, "SLM job state", state, message)
	}
	return err
}

func logJob(ctx context.Context, d *db.DB, job Job, message, state string) {
	logJobLevel(ctx, d, job, slog.LevelInfo, message, state, "")
}

func logJobLevel(ctx context.Context, d *db.DB, job Job, level slog.Level, message, state, jobError string) {
	var sourcePath string
	_ = d.QueryRow(ctx, `SELECT source_path FROM slm_generations WHERE id = ?`, job.GenerationID).Scan(&sourcePath)
	slog.Log(ctx, level, message, "job_id", job.ID, "action", job.Action, "state", state, "attempt", job.Attempts,
		"generation_id", job.GenerationID, "source_path", sourcePath, "destination_storage", job.DestinationID,
		"destination_object", job.ObjectKey, "policy_revision", job.PolicyRevision, "error", jobError)
}

type scanner interface{ Scan(...any) error }

func scanJob(row scanner, j *Job) error {
	return row.Scan(&j.ID, &j.DedupeKey, &j.GenerationID, &j.Action, &j.DestinationID,
		&j.PolicyRevision, &j.State, &j.Attempts, &j.NextRun, &j.LeaseOwner, &j.LeaseUntil,
		&j.Fence, &j.Checkpoint, &j.LastError, &j.ObjectKey, &j.PolicyID)
}
