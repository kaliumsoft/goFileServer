// Package slm owns durable storage-lifecycle job state.
package slm

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"kaliumstorage/internal/db"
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
	_, err := q.DB.Exec(ctx, `INSERT INTO slm_jobs
		(dedupe_key,generation_id,action,destination_id,policy_revision,state,next_run,object_key,policy_id,destination_prefix)
		SELECT COALESCE(j.dedupe_key,'slm-repair:' || c.id),c.generation_id,'copy',c.storage_id,COALESCE((SELECT revision FROM slm_policies WHERE id=j.policy_id),j.policy_revision,0),
			'pending',0,c.object_key,j.policy_id,COALESCE(j.destination_prefix,'')
		FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
		LEFT JOIN slm_jobs j ON j.id=(SELECT MAX(o.id) FROM slm_jobs o
			WHERE o.generation_id=c.generation_id AND o.destination_id=c.storage_id
			AND o.object_key=c.object_key AND o.action IN ('copy','tier'))
		WHERE c.state IN ('quarantined','missing','corrupt') AND c.role='replica' AND c.deleted_at=0 AND g.state<>'retired'
		AND (j.id IS NULL OR j.state='done')
		AND (j.policy_id IS NULL AND g.source_etag='' OR EXISTS(
			SELECT 1 FROM slm_policies p JOIN slm_policy_destinations d ON d.policy_id=p.id
			WHERE p.id=j.policy_id AND p.enabled AND NOT p.deleting AND p.approved_revision IS NOT NULL
			AND d.storage_id=c.storage_id AND d.prefix=j.destination_prefix))
		ON CONFLICT(dedupe_key) DO UPDATE SET state='pending',policy_revision=excluded.policy_revision,next_run=0,attempts=0,finished_at=0
		WHERE slm_jobs.state='done'`)
	return err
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

// DeleteUpload forgets a job's multipart upload and its parts together: parts left behind would be taken for those
// of the next upload.
func (q Queue) DeleteUpload(ctx context.Context, jobID int64) error {
	return q.DB.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM slm_job_parts WHERE job_id=?", jobID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM slm_job_uploads WHERE job_id=?", jobID)
		return err
	})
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
			(dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, policy_id,destination_prefix)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?,COALESCE((SELECT prefix FROM slm_policy_destinations WHERE policy_id=? AND storage_id=?),''))
			ON CONFLICT (dedupe_key) DO NOTHING`, dedupeKey, generationID, action, destinationID, policyRevision, StatePending, now, objectKey, owner, policyID, destinationID); err != nil {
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

const mirrorTarget = ` FROM slm_jobs j
	LEFT JOIN slm_policies p ON p.id=j.policy_id
	LEFT JOIN slm_policy_destinations d ON d.policy_id=p.id AND d.storage_id=j.destination_id AND d.prefix=j.destination_prefix
	LEFT JOIN (SELECT policy_id, MAX(policy_revision) AS revision FROM slm_plans WHERE approved_at IS NOT NULL GROUP BY policy_id) r ON r.policy_id=p.id `

// An edit does not stop the job that was run: its copies stay current until a job of a newer revision is run.
const currentTarget = `j.policy_revision>=COALESCE(r.revision,p.revision)
	AND NOT p.deleting AND d.storage_id IS NOT NULL`

// claimAhead is how many job ids one ordering query hands out before it runs again.
const claimAhead = 1000

// claimCache holds the next job ids in claim order. Ordering every pending job is slow on a large queue (about a
// second was measured), so a worker does it once per claimAhead jobs; a newly queued higher priority job waits
// up to that many jobs.
type claimCache struct {
	ids     []int64
	expired time.Time
	failed  []int64 // destinations that failed during this drain: their jobs wait for the next one
}

// Claim retires obsolete jobs and leases the next ready one, or returns nil.
func (q Queue) Claim(ctx context.Context, owner string, lease time.Duration) (*Job, error) {
	return q.claim(ctx, &claimCache{}, owner, lease)
}

func (q Queue) claim(ctx context.Context, cache *claimCache, owner string, lease time.Duration) (*Job, error) {
	// Claiming checks eligibility itself; retiring obsolete jobs only has to happen now and then.
	if time.Since(cache.expired) > time.Minute {
		if err := q.expire(ctx); err != nil {
			return nil, err
		}
		cache.expired = time.Now()
	}
	for refilled := false; ; {
		if len(cache.ids) == 0 {
			if refilled {
				return nil, nil
			}
			if err := q.refill(ctx, cache); err != nil {
				return nil, err
			}
			refilled = true
			continue
		}
		id := cache.ids[0]
		cache.ids = cache.ids[1:]
		job, err := q.claimID(ctx, id, owner, lease)
		if err != nil || job != nil {
			return job, err
		}
	}
}

// claimable selects ready jobs; its arguments are the current time, twice.
const claimable = mirrorTarget + `
	WHERE ((j.state='pending' AND j.next_run<=?) OR (j.state='running' AND j.lease_until<=?))
	AND (j.action<>'copy' OR j.policy_id IS NULL OR (p.enabled AND ` + currentTarget + `))`

func (q Queue) refill(ctx context.Context, cache *claimCache) error {
	now := time.Now().Unix()
	args := []any{now, now}
	skip := ""
	for _, d := range cache.failed {
		skip += " AND j.destination_id<>?"
		args = append(args, d)
	}
	rows, err := q.DB.Query(ctx, `SELECT j.id`+claimable+skip+`
		ORDER BY CASE d.role WHEN 'secondary' THEN 1 WHEN 'optional' THEN 2 ELSE 0 END, COALESCE(d.priority,0),j.id LIMIT ?`, append(args, claimAhead)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		cache.ids = append(cache.ids, id)
	}
	return rows.Err()
}

func (q Queue) expire(ctx context.Context) error {
	now := time.Now().Unix()
	// Obsolete jobs must not block mirror deletion. Paused jobs keep their retry state.
	if _, err := q.DB.Exec(ctx, `UPDATE slm_jobs SET state='failed',finished_at=?,last_error='mirror target removed or superseded',
		lease_owner='',lease_until=0 WHERE (state='pending' OR (state='running' AND lease_until<=?)) AND id IN (SELECT j.id`+mirrorTarget+`
		WHERE j.action='copy' AND (j.state='pending' OR (j.state='running' AND j.lease_until<=?))
		AND ((j.policy_id IS NOT NULL AND NOT (`+currentTarget+`))
		OR (j.policy_id IS NULL AND EXISTS(SELECT 1 FROM slm_generations g WHERE g.id=j.generation_id AND g.source_etag<>''))))`, now, now, now); err != nil {
		return err
	}
	return nil
}

// claimID leases job id if it is still ready.
func (q Queue) claimID(ctx context.Context, id int64, owner string, lease time.Duration) (*Job, error) {
	now := time.Now().Unix()
	var job Job
	row := q.DB.QueryRow(ctx, `UPDATE slm_jobs SET state = 'running', attempts = attempts + 1,
		lease_owner = ?, lease_until = ?, fence = fence + 1
		WHERE id = (SELECT j.id`+claimable+` AND j.id=?)
		AND ((state = 'pending' AND next_run <= ?) OR (state = 'running' AND lease_until <= ?))
		RETURNING id, dedupe_key, generation_id, action, destination_id,
		policy_revision, state, attempts, next_run, lease_owner, lease_until, fence, checkpoint, last_error, object_key, COALESCE(policy_id, 0)`,
		owner, leaseEnd(lease), now, now, id, now, now)
	err := scanJob(row, &job)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err == nil {
		logJob(ctx, q.DB, job, "SLM job claimed", "")
	}
	return &job, err
}

// leaseEnd rounds up to the whole second the column holds: rounded down, a short lease could end at once.
func leaseEnd(lease time.Duration) int64 { return time.Now().Add(lease + time.Second - 1).Unix() }

// renew extends the lease of a claimed job and reports whether the job is still this claim's.
func (q Queue) renew(ctx context.Context, job *Job, lease time.Duration) (bool, error) {
	result, err := q.DB.Exec(ctx, `UPDATE slm_jobs SET lease_until=? WHERE id=? AND state=? AND lease_owner=? AND fence=?`,
		leaseEnd(lease), job.ID, StateRunning, job.LeaseOwner, job.Fence)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// takenOver reports whether the job was claimed again since job was, or whether that cannot be told.
func takenOver(ctx context.Context, d *db.DB, job *Job) bool {
	var fence int64
	err := d.QueryRow(ctx, "SELECT fence FROM slm_jobs WHERE id=?", job.ID).Scan(&fence)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	return err != nil || fence != job.Fence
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
	result, err := q.DB.Exec(ctx, `UPDATE slm_jobs SET state = ?, finished_at=?, next_run = ?, lease_owner = '', lease_until = 0, last_error = ?
		WHERE id = ? AND state = ? AND lease_owner = ? AND fence = ?`, state, time.Now().Unix(), nextRun, message, job.ID, StateRunning, job.LeaseOwner, job.Fence)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrStaleJob
	}
	if err == nil {
		level := slog.LevelDebug
		if state == StatePending && message != "" {
			level = slog.LevelWarn
		}
		logJobLevel(ctx, q.DB, *job, level, "SLM job state", state, message)
	}
	return err
}

func logJob(ctx context.Context, d *db.DB, job Job, message, state string) {
	logJobLevel(ctx, d, job, slog.LevelDebug, message, state, "")
}

func logJobLevel(ctx context.Context, d *db.DB, job Job, level slog.Level, message, state, jobError string) {
	if !slog.Default().Enabled(ctx, level) {
		return
	}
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
