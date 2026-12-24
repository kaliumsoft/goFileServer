package slm

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strconv"
	"time"

	"ncclone/internal/files"
	"ncclone/internal/storage"
)

// recoverPageLimit bounds one read of candidate generations; the cursor walks the rest.
// Keep LIMIT literal so generic PostgreSQL plans avoid JIT for a small page.
const recoverPageLimit = 5000

type recoverCandidate struct {
	eligible                                        bool
	generationID, sourceID, size, copyID, replicaID int64
	sourcePath, sha256, objectKey, state            string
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
			if !c.eligible || !matches(p, files.Entry{StorageID: c.sourceID, Path: c.sourcePath, Size: c.size}) {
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
	// Semi-joins, not a join: the old form ran a correlated MAX per row (2.5 s a page on 200k copies).
	// Project eligibility so LIMIT bounds the checks and skipped rows still advance the cursor.
	query := `SELECT g.id, g.source_storage_id, g.source_path, g.size,
		NOT EXISTS (SELECT 1 FROM slm_generations newer WHERE newer.source_storage_id=g.source_storage_id
			AND newer.source_path=g.source_path AND newer.id>g.id AND NOT EXISTS (SELECT 1 FROM slm_jobs nj
				WHERE nj.generation_id=newer.id AND nj.action='tier'))
		AND EXISTS (SELECT 1 FROM slm_copies c WHERE c.generation_id = g.id AND c.state IN ('verified','quarantined')
			AND EXISTS (SELECT 1 FROM slm_jobs j JOIN slm_policy_destinations d ON d.policy_id=j.policy_id AND d.storage_id=j.destination_id AND d.prefix=j.destination_prefix
				WHERE j.generation_id=g.id AND j.policy_id=? AND j.destination_id=c.storage_id AND j.object_key=c.object_key AND j.action='copy'))` + notMovedOrDeleted + `
		FROM slm_generations g
		WHERE g.source_storage_id IS NOT NULL AND g.sha256 <> '' AND g.id > ?
		AND NOT EXISTS (SELECT 1 FROM storages s WHERE s.id=g.source_storage_id AND s.kind='removed')`
	args := []any{p.ID, after}
	switch p.SourceScope {
	case "storage":
		query += " AND g.source_storage_id = ?"
		args = append(args, p.StorageID)
	case "home":
		query += " AND EXISTS(SELECT 1 FROM users WHERE home_storage_id = g.source_storage_id)"
	}
	rows, err := w.Queue.DB.Query(ctx, query+" ORDER BY g.id LIMIT "+strconv.Itoa(recoverPageLimit), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []recoverCandidate
	for rows.Next() {
		var c recoverCandidate
		if err := rows.Scan(&c.generationID, &c.sourceID, &c.sourcePath, &c.size, &c.eligible); err != nil {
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
		slog.WarnContext(ctx, "auto-recover stat", "storage", c.sourceID, "path", c.sourcePath, "err", err)
		return nil
	}
	var body io.ReadCloser
	priority := 0
	transient := false
	for {
		// Only search history after a proven bad or missing replica.
		var next int64
		err := w.Queue.DB.QueryRow(ctx, `SELECT g.id,g.size,g.sha256,b.id,b.storage_id,b.object_key,b.state,d.priority
			FROM slm_generations g JOIN slm_copies b ON b.generation_id=g.id
			JOIN slm_jobs j ON j.generation_id=g.id AND j.object_key=b.object_key AND j.destination_id=b.storage_id
			JOIN slm_policy_destinations d ON d.policy_id=j.policy_id AND d.storage_id=b.storage_id AND d.prefix=j.destination_prefix
			WHERE g.source_storage_id=? AND g.source_path=? AND g.sha256<>''
			AND ((g.id=? AND d.priority>?) OR (g.id<? AND ?))
			AND b.state IN ('verified','quarantined') AND j.policy_id=? AND j.action='copy'`+notMovedOrDeleted+`
			ORDER BY g.id DESC,d.priority LIMIT 1`, c.sourceID, c.sourcePath, c.generationID, priority, c.generationID, priority > 0 && !transient, p.ID).
			Scan(&next, &c.size, &c.sha256, &c.copyID, &c.replicaID, &c.objectKey, &c.state, &priority)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		c.generationID = next
		if !matches(p, files.Entry{StorageID: c.sourceID, Path: c.sourcePath, Size: c.size}) {
			return nil
		}
		if c.state == "quarantined" {
			continue
		}
		replica, err := w.Files.Backend(ctx, c.replicaID)
		if err != nil {
			transient = true
			continue
		}
		err = verifyReplica(ctx, replica, c)
		if err == nil {
			body, err = replica.Open(ctx, c.objectKey)
			if err == nil {
				break
			}
		}
		slog.WarnContext(ctx, "auto-recover verification failed", "policy", p.ID, "path", c.sourcePath, "copy", c.copyID, "err", err)
		if !errors.Is(err, errReplicaMismatch) && !errors.Is(err, fs.ErrNotExist) {
			transient = true
			continue
		}
		if _, err := w.Queue.DB.Exec(ctx, `UPDATE slm_copies SET state = 'quarantined' WHERE id = ? AND object_key = ? AND state = 'verified'`, c.copyID, c.objectKey); err != nil {
			return err
		}
	}
	defer body.Close()
	if _, err := w.Files.RestoreMissing(ctx, c.sourceID, c.sourcePath, body, c.size, 0, c.sha256); err != nil {
		if errors.Is(err, files.ErrExist) {
			return nil
		}
		slog.WarnContext(ctx, "auto-recover write", "policy", p.ID, "path", c.sourcePath, "err", err)
		return nil
	}
	if _, err := w.Queue.DB.Exec(ctx, `INSERT INTO slm_recovery_events (policy_id, generation_id, copy_id, storage_id, path, size, sha256, recovered_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, p.ID, c.generationID, c.copyID, c.sourceID, c.sourcePath, c.size, c.sha256, time.Now().Unix()); err != nil {
		return fmt.Errorf("record recovery of %s: %w", c.sourcePath, err)
	}
	slog.InfoContext(ctx, "slm auto-recover restored missing file", "policy", p.ID, "storage", c.sourceID, "path", c.sourcePath,
		"generation", c.generationID, "copy", c.copyID, "size", c.size, "sha256", c.sha256)
	return nil
}

// notMovedOrDeleted leaves out a generation whose file is no longer at its recorded path (renamed, not yet followed)
// or was deleted in ncclone, whose copies then sit in the mirror trash. Recovery is for files lost from the source.
// A scalar lookup keeps PostgreSQL from hashing all deleted copies for each page.
const notMovedOrDeleted = ` AND (SELECT 1 FROM slm_copies t WHERE t.generation_id=g.id AND t.deleted_at>0 LIMIT 1) IS NULL
	AND NOT EXISTS(SELECT 1 FROM filecache f WHERE f.id=g.source_file_id AND g.source_file_id<>0 AND (f.storage_id<>g.source_storage_id OR f.path<>g.source_path))`

var errReplicaMismatch = errors.New("replica mismatch")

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
		return fmt.Errorf("%w: size %d, want %d", errReplicaMismatch, n, c.size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != c.sha256 {
		return fmt.Errorf("%w: sha256 %s, want %s", errReplicaMismatch, got, c.sha256)
	}
	return nil
}
