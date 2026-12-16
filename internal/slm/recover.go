package slm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"time"

	"ncclone/internal/files"
	"ncclone/internal/storage"
)

// recoverPageLimit bounds one read of candidate generations; the cursor walks the rest.
const recoverPageLimit = 500

type recoverCandidate struct {
	generationID, sourceID, size, copyID, replicaID int64
	sourcePath, sha256, objectKey                   string
}

// recoverMissing restores mirrored files that are gone from their source storage. Each restore reads a
// verified replica, checks its size and SHA-256 against the generation, and writes only to an empty path.
// An unavailable source storage stops the pass, so an offline disk never triggers mass restores.
func recoverMissing(ctx context.Context, w Worker, p Policy) error {
	var cursor int64
	for {
		page, err := recoverPage(ctx, w, p, cursor)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		for _, c := range page {
			cursor = c.generationID
			if !matches(p, files.Entry{Path: c.sourcePath, Size: c.size}) {
				continue
			}
			if err := restoreOne(ctx, w, p, c); err != nil {
				return err
			}
		}
	}
}

// recoverPage returns the next page of replicated generations, unfiltered by selector, so the cursor always advances.
func recoverPage(ctx context.Context, w Worker, p Policy, after int64) ([]recoverCandidate, error) {
	query := `SELECT g.id, g.source_storage_id, g.source_path, g.size, g.sha256, c.id, c.storage_id, c.object_key
		FROM slm_generations g JOIN slm_copies c ON c.generation_id = g.id AND c.state = 'verified' AND c.storage_id = ?
		WHERE g.source_storage_id IS NOT NULL AND g.sha256 <> '' AND g.id > ?
		AND g.id = (SELECT MAX(x.id) FROM slm_generations x WHERE x.source_storage_id = g.source_storage_id AND x.source_path = g.source_path)`
	args := []any{p.DestinationID, after}
	switch p.SourceScope {
	case "storage":
		query += " AND g.source_storage_id = ?"
		args = append(args, p.StorageID)
	case "home":
		query += " AND EXISTS(SELECT 1 FROM users WHERE home_storage_id = g.source_storage_id)"
	}
	rows, err := w.Queue.DB.Query(ctx, query+" ORDER BY g.id LIMIT ?", append(args, recoverPageLimit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []recoverCandidate
	for rows.Next() {
		var c recoverCandidate
		if err := rows.Scan(&c.generationID, &c.sourceID, &c.sourcePath, &c.size, &c.sha256, &c.copyID, &c.replicaID, &c.objectKey); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// restoreOne returns an error only when the pass must stop; a skipped file is logged and left alone.
func restoreOne(ctx context.Context, w Worker, p Policy, c recoverCandidate) error {
	source, err := w.Files.Backend(ctx, c.sourceID)
	if err != nil {
		return fmt.Errorf("source storage %d unavailable, no restores: %w", c.sourceID, err)
	}
	_, err = source.Stat(ctx, c.sourcePath)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("auto-recover stat", "storage", c.sourceID, "path", c.sourcePath, "err", err)
		return nil
	}
	replica, err := w.Files.Backend(ctx, p.DestinationID)
	if err != nil {
		return err
	}
	if err := verifyReplica(ctx, replica, c); err != nil {
		slog.Warn("auto-recover skipped: replica failed checksum", "policy", p.ID, "path", c.sourcePath, "copy", c.copyID, "err", err)
		if _, qErr := w.Queue.DB.Exec(ctx, `UPDATE slm_copies SET state = 'quarantined' WHERE id = ? AND state = 'verified'`, c.copyID); qErr != nil {
			return qErr
		}
		return nil
	}
	body, err := replica.Open(ctx, c.objectKey)
	if err != nil {
		slog.Warn("auto-recover open replica", "policy", p.ID, "path", c.sourcePath, "err", err)
		return nil
	}
	defer body.Close()
	if _, err := w.Files.RestoreMissing(ctx, c.sourceID, c.sourcePath, body, c.size, 0, c.sha256); err != nil {
		if errors.Is(err, files.ErrExist) {
			return nil
		}
		slog.Warn("auto-recover write", "policy", p.ID, "path", c.sourcePath, "err", err)
		return nil
	}
	if _, err := w.Queue.DB.Exec(ctx, `INSERT INTO slm_recovery_events (policy_id, generation_id, copy_id, storage_id, path, size, sha256, recovered_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, p.ID, c.generationID, c.copyID, c.sourceID, c.sourcePath, c.size, c.sha256, time.Now().Unix()); err != nil {
		return fmt.Errorf("record recovery of %s: %w", c.sourcePath, err)
	}
	slog.Info("slm auto-recover restored missing file", "policy", p.ID, "storage", c.sourceID, "path", c.sourcePath,
		"generation", c.generationID, "copy", c.copyID, "size", c.size, "sha256", c.sha256)
	return nil
}

// verifyReplica reads the whole replica and compares its size and SHA-256 with the generation.
func verifyReplica(ctx context.Context, replica storage.Backend, c recoverCandidate) error {
	body, err := replica.Open(ctx, c.objectKey)
	if err != nil {
		return err
	}
	defer body.Close()
	h := sha256.New()
	n, err := io.Copy(h, body)
	if err != nil {
		return err
	}
	if n != c.size {
		return fmt.Errorf("replica size %d, want %d", n, c.size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != c.sha256 {
		return fmt.Errorf("replica sha256 %s, want %s", got, c.sha256)
	}
	return nil
}
