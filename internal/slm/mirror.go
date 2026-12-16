package slm

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

// EnqueueApprovedPlan turns an approved mirror or tier plan into idempotent durable jobs.
// Every decision is checked before the first insert, so an owner conflict or a disabled policy queues nothing.
func EnqueueApprovedPlan(ctx context.Context, d *db.DB, planID int64) error {
	var policyID int64
	var revision int64
	var summary string
	if err := d.QueryRow(ctx, `SELECT policy_id, policy_revision, summary FROM slm_plans WHERE id = ? AND approved_at IS NOT NULL`, planID).Scan(&policyID, &revision, &summary); err != nil {
		return err
	}
	policy, err := LoadPolicy(ctx, d, policyID)
	if err != nil {
		return err
	}
	if policy.Action != "mirror" && policy.Action != "tier" {
		return nil
	}
	if policy.DestinationID == 0 {
		return fmt.Errorf("policy %d has no destination storage", policyID)
	}
	if policy.Action == "mirror" && !policy.Enabled {
		return fmt.Errorf("mirror policy %d is disabled", policyID)
	}
	var decisions []Decision
	if err := json.Unmarshal([]byte(summary), &decisions); err != nil {
		return err
	}
	type work struct {
		decision    Decision
		size, mtime int64
		dedupe      string
	}
	var queue []work
	for _, decision := range decisions {
		dedupe := fmt.Sprintf("slm-plan-%d-%d", planID, decision.EntryID)
		var exists int
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_jobs WHERE dedupe_key = ?`, dedupe).Scan(&exists); err != nil {
			return err
		}
		if exists != 0 {
			continue
		}
		var size, mtime int64
		if err := d.QueryRow(ctx, `SELECT size, mtime FROM filecache WHERE id = ? AND storage_id = ? AND path = ?`, decision.EntryID, decision.Storage, decision.Path).Scan(&size, &mtime); err != nil {
			return err
		}
		if policy.Action == "mirror" {
			owner, err := mirrorOwner(ctx, d, policy.ID, policy.DestinationID, decision.Storage, decision.Path)
			if err != nil {
				return err
			}
			if owner != 0 {
				return fmt.Errorf("%s already mirrored to storage %d by policy %d", decision.Path, policy.DestinationID, owner)
			}
			covered, err := mirrorCovered(ctx, d, policy.ID, policy.DestinationID, decision.Storage, decision.Path, size, mtime)
			if err != nil {
				return err
			}
			if covered {
				slog.Info("SLM mirror skipped existing copy of current content", "plan_id", planID, "source_storage", decision.Storage, "source_path", decision.Path, "destination_storage", policy.DestinationID)
				continue
			}
		}
		queue = append(queue, work{decision: decision, size: size, mtime: mtime, dedupe: dedupe})
	}
	jobAction, prefix := "copy", "slm-mirror"
	if policy.Action == "tier" {
		jobAction, prefix = "tier", "slm-tier"
	}
	for _, w := range queue {
		var generation int64
		if err := d.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path) VALUES (?, '', ?, 'ready', ?, ?) RETURNING id`, w.size, w.mtime, w.decision.Storage, w.decision.Path).Scan(&generation); err != nil {
			return err
		}
		if _, err := (Queue{DB: d}).EnqueueForPolicy(ctx, generation, policy.DestinationID, revision, policy.ID, jobAction, w.dedupe, fmt.Sprintf("%s-%d-%s", prefix, generation, path.Base(w.decision.Path))); err != nil {
			return err
		}
	}
	return nil
}

// mirrorOwner returns another mirror policy that holds a verified replica or queued copy of this source path at
// destination, or 0. A destination holds one owner per source path; old replicas are never overwritten by another policy.
func mirrorOwner(ctx context.Context, d *db.DB, policyID, destination, sourceStorage int64, sourcePath string) (int64, error) {
	var owner int64
	err := d.QueryRow(ctx, `SELECT COALESCE(MIN(o.owner), 0) FROM (
		SELECT j.policy_id AS owner FROM slm_jobs j JOIN slm_generations g ON g.id = j.generation_id
			WHERE j.destination_id = ? AND j.action = 'copy' AND j.state IN ('pending', 'running') AND j.policy_id IS NOT NULL AND j.policy_id <> ?
			AND g.source_storage_id = ? AND g.source_path = ?
		UNION ALL
		SELECT j.policy_id FROM slm_copies c JOIN slm_generations g ON g.id = c.generation_id JOIN slm_jobs j ON j.generation_id = g.id
			WHERE c.storage_id = ? AND c.state = 'verified' AND j.policy_id IS NOT NULL AND j.policy_id <> ?
			AND g.source_storage_id = ? AND g.source_path = ?
	) o`, destination, policyID, sourceStorage, sourcePath, destination, policyID, sourceStorage, sourcePath).Scan(&owner)
	return owner, err
}

// mirrorCovered reports whether destination already holds, or this policy already queued, the current content of a source path.
// Content is identified by size and mtime: a changed source gets a new replica and the old replica stays.
func mirrorCovered(ctx context.Context, d *db.DB, policyID, destination, sourceStorage int64, sourcePath string, size, mtime int64) (bool, error) {
	var n int
	err := d.QueryRow(ctx, `SELECT
		(SELECT COUNT(*) FROM slm_copies c JOIN slm_generations g ON g.id = c.generation_id
			WHERE c.storage_id = ? AND c.state = 'verified' AND g.source_storage_id = ? AND g.source_path = ? AND g.size = ? AND g.created_at = ?)
		+ (SELECT COUNT(*) FROM slm_jobs j JOIN slm_generations g ON g.id = j.generation_id
			WHERE j.destination_id = ? AND j.policy_id = ? AND j.action = 'copy' AND j.state IN ('pending', 'running')
			AND g.source_storage_id = ? AND g.source_path = ? AND g.size = ? AND g.created_at = ?)`,
		destination, sourceStorage, sourcePath, size, mtime,
		destination, policyID, sourceStorage, sourcePath, size, mtime).Scan(&n)
	return n > 0, err
}

// MirrorScheduler creates one durable copy job per configured destination after a successful primary write.
type MirrorScheduler struct {
	DB             *db.DB
	Destinations   []int64
	PolicyRevision int64
}

func (m MirrorScheduler) Schedule(ctx context.Context, e *files.Entry) error {
	return scheduleCopies(ctx, m.DB, e, m.Destinations, m.PolicyRevision, "copy", "slm-mirror")
}

// TierScheduler queues verified tier copies; source retirement remains a separate approved operation.
type TierScheduler struct {
	DB             *db.DB
	Destination    int64
	PolicyRevision int64
}

func (t TierScheduler) Schedule(ctx context.Context, e *files.Entry) error {
	return scheduleCopies(ctx, t.DB, e, []int64{t.Destination}, t.PolicyRevision, "tier", "slm-tier")
}

func scheduleCopies(ctx context.Context, d *db.DB, e *files.Entry, destinations []int64, revision int64, action, prefix string) error {
	if len(destinations) == 0 || e.IsDir {
		return nil
	}
	now := time.Now().Unix()
	return d.InTx(ctx, func(tx *db.Tx) error {
		var generation int64
		if err := tx.QueryRow(ctx, `INSERT INTO slm_generations
			(size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (?, '', ?, 'ready', ?, ?) RETURNING id`, e.Size, e.MTime, e.StorageID, e.Path).Scan(&generation); err != nil {
			return err
		}
		for _, destination := range destinations {
			key := fmt.Sprintf("%d:%d:%s", generation, destination, e.Path)
			objectKey := fmt.Sprintf("%s-%d-%s", prefix, generation, path.Base(e.Path))
			if _, err := tx.Exec(ctx, `INSERT INTO slm_jobs
				(dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key)
				VALUES (?, ?, ?, ?, ?, 'pending', ?, ?)
				ON CONFLICT (dedupe_key) DO NOTHING`, key, generation, action, destination, revision, now, objectKey); err != nil {
				return err
			}
		}
		return nil
	})
}
