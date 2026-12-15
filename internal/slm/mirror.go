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
	if len(m.Destinations) == 0 || e.IsDir {
		return nil
	}
	now := time.Now().Unix()
	return m.DB.InTx(ctx, func(tx *db.Tx) error {
		var generation int64
		if err := tx.QueryRow(ctx, `INSERT INTO slm_generations
			(size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (?, '', ?, 'ready', ?, ?) RETURNING id`, e.Size, e.MTime, e.StorageID, e.Path).Scan(&generation); err != nil {
			return err
		}
		for _, destination := range m.Destinations {
			key := fmt.Sprintf("%d:%d:%s", generation, destination, e.Path)
			objectKey := fmt.Sprintf("slm-mirror-%d-%s", generation, path.Base(e.Path))
			if _, err := tx.Exec(ctx, `INSERT INTO slm_jobs
				(dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key)
				VALUES (?, ?, 'copy', ?, ?, 'pending', ?, ?)
				ON CONFLICT (dedupe_key) DO NOTHING`, key, generation, destination, m.PolicyRevision, now, objectKey); err != nil {
				return err
			}
		}
		return nil
	})
}
