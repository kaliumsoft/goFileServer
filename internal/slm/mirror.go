package slm

import (
	"context"
	"fmt"
	"path"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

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
