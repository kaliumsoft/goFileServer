package slm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

// Worker copies one queued generation and publishes only a fully verified replica.
type Worker struct {
	Queue Queue
	Files *files.Service
	Lease time.Duration
}

func (w Worker) Run(ctx context.Context, owner string) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		_, err := w.RunOnce(ctx, owner)
		if err != nil && ctx.Err() == nil {
			// RunOnce records retryable job errors. Keep the worker alive for later jobs.
			time.Sleep(time.Second)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (w Worker) RunOnce(ctx context.Context, owner string) (bool, error) {
	lease := w.Lease
	if lease <= 0 {
		lease = 10 * time.Minute
	}
	job, err := w.Queue.Claim(ctx, owner, lease)
	if err != nil || job == nil {
		return false, err
	}
	if job.Action != "copy" {
		err := fmt.Errorf("unsupported SLM action %q", job.Action)
		return true, w.Queue.Fail(ctx, job, time.Now().Add(time.Minute), err.Error())
	}
	if err := w.copy(ctx, job); err != nil {
		if failErr := w.Queue.Fail(ctx, job, time.Now().Add(time.Minute), err.Error()); failErr != nil {
			return true, errors.Join(err, failErr)
		}
		return true, err
	}
	return true, w.Queue.Complete(ctx, job)
}

func (w Worker) copy(ctx context.Context, job *Job) error {
	var sourceStorage int64
	var sourcePath, expectedHash string
	var expectedSize int64
	if err := w.Queue.DB.QueryRow(ctx, `SELECT COALESCE(source_storage_id, 0), source_path, size, sha256 FROM slm_generations WHERE id = ?`, job.GenerationID).
		Scan(&sourceStorage, &sourcePath, &expectedSize, &expectedHash); err != nil {
		return err
	}
	if sourceStorage == 0 || sourcePath == "" || job.ObjectKey == "" {
		return fmt.Errorf("SLM job %d has incomplete source or destination", job.ID)
	}
	src, err := w.Files.Open(ctx, sourceStorage, sourcePath)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := w.Files.Backend(ctx, job.DestinationID)
	if err != nil {
		return err
	}
	hash := sha256.New()
	if _, err := dst.Write(ctx, job.ObjectKey, io.TeeReader(src, hash), expectedSize, time.Time{}); err != nil {
		return err
	}
	if err := verify(ctx, dst, job.ObjectKey, expectedSize, expectedHash); err != nil {
		return err
	}
	return w.Queue.DB.InTx(ctx, func(tx *db.Tx) error {
		var copyID int64
		if err := tx.QueryRow(ctx, `INSERT INTO slm_copies
			(generation_id, storage_id, object_key, object_version, role, state, verified_at, method)
			VALUES (?, ?, ?, ?, 'replica', 'verified', ?, 'sha256-readback')
			ON CONFLICT (storage_id, object_key, object_version) DO UPDATE SET state = excluded.state, verified_at = excluded.verified_at, method = excluded.method
			RETURNING id`, job.GenerationID, job.DestinationID, job.ObjectKey, "", time.Now().Unix()).Scan(&copyID); err != nil {
			return err
		}
		var revision int64
		if err := tx.QueryRow(ctx, `UPDATE slm_generations SET manifest_revision = manifest_revision + 1 WHERE id = ? RETURNING manifest_revision`, job.GenerationID).Scan(&revision); err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]any{"copy_id": copyID, "generation_id": job.GenerationID, "storage_id": job.DestinationID, "object_key": job.ObjectKey, "state": "verified"})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO slm_manifest_events (generation_id, revision, payload, published_at) VALUES (?, ?, ?, ?) ON CONFLICT (generation_id, revision) DO NOTHING`, job.GenerationID, revision, string(payload), time.Now().Unix())
		return err
	})
}

func verify(ctx context.Context, b interface {
	Open(context.Context, string) (io.ReadSeekCloser, error)
}, p string, size int64, expected string) error {
	f, err := b.Open(ctx, p)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if n != size || got != expected {
		return fmt.Errorf("SLM copy verification failed: size %d/%d, sha256 %s/%s", n, size, got, expected)
	}
	return nil
}
