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
	var decisions []Decision
	if err := json.Unmarshal([]byte(summary), &decisions); err != nil {
		return err
	}
	for _, decision := range decisions {
		jobAction := "copy"
		prefix := "slm-mirror"
		if policy.Action == "tier" {
			jobAction, prefix = "tier", "slm-tier"
		}
		if policy.Action == "mirror" {
			var verified int
			if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies c
				JOIN slm_generations g ON g.id = c.generation_id
				JOIN slm_jobs j ON j.generation_id = g.id AND j.policy_id = ?
				WHERE c.storage_id = ? AND c.state = 'verified' AND g.source_storage_id = ? AND g.source_path = ?`, policy.ID, policy.DestinationID, decision.Storage, decision.Path).Scan(&verified); err != nil {
				return err
			}
			if verified > 0 {
				slog.Info("SLM mirror skipped existing verified copy", "plan_id", planID, "source_storage", decision.Storage, "source_path", decision.Path, "destination_storage", policy.DestinationID)
				continue
			}
		}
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
		var generation int64
		if err := d.QueryRow(ctx, `INSERT INTO slm_generations (size, sha256, created_at, state, source_storage_id, source_path) VALUES (?, '', ?, 'ready', ?, ?) RETURNING id`, size, mtime, decision.Storage, decision.Path).Scan(&generation); err != nil {
			return err
		}
		if _, err := (Queue{DB: d}).EnqueueForPolicy(ctx, generation, policy.DestinationID, revision, policy.ID, jobAction, dedupe, fmt.Sprintf("%s-%d-%s", prefix, generation, path.Base(decision.Path))); err != nil {
			return err
		}
	}
	return nil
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
