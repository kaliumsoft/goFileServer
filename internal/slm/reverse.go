package slm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

type ReverseItem struct {
	GenerationID int64
	SourceID     int64
	SourcePath   string
	ReplicaID    int64
	ObjectKey    string
	Size         int64
	SHA256       string
}

// BuildReversePlan inventories verified replicas for every generation currently sourced elsewhere.
// It performs no writes and refuses a plan with an uncovered generation.
func BuildReversePlan(ctx context.Context, d *db.DB, destinationID int64) ([]ReverseItem, error) {
	rows, err := d.Query(ctx, `SELECT g.id, g.source_storage_id, g.source_path, g.size, g.sha256,
		c.storage_id, c.object_key
		FROM slm_generations g LEFT JOIN slm_copies c
		ON c.generation_id = g.id AND c.state = 'verified'
		WHERE COALESCE(g.source_storage_id, 0) <> ? ORDER BY g.id`, destinationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReverseItem
	for rows.Next() {
		var item ReverseItem
		var replicaID sql.NullInt64
		var objectKey sql.NullString
		if err := rows.Scan(&item.GenerationID, &item.SourceID, &item.SourcePath, &item.Size, &item.SHA256, &replicaID, &objectKey); err != nil {
			return nil, err
		}
		if !replicaID.Valid || !objectKey.Valid {
			return nil, fmt.Errorf("generation %d has no verified reverse copy", item.GenerationID)
		}
		item.ReplicaID = replicaID.Int64
		item.ObjectKey = objectKey.String
		out = append(out, item)
	}
	return out, rows.Err()
}

// ExecuteReversePlan materializes verified replicas at target storage and verifies every write.
// It does not switch metadata; callers fence writes and commit placement separately.
func ExecuteReversePlan(ctx context.Context, fs *files.Service, items []ReverseItem, targetID int64) error {
	target, err := fs.Backend(ctx, targetID)
	if err != nil {
		return err
	}
	for _, item := range items {
		source, err := fs.Backend(ctx, item.ReplicaID)
		if err != nil {
			return err
		}
		f, err := source.Open(ctx, item.ObjectKey)
		if err != nil {
			return err
		}
		content, readErr := io.ReadAll(f)
		f.Close()
		if readErr != nil {
			return readErr
		}
		digest := sha256.Sum256(content)
		if int64(len(content)) != item.Size || (item.SHA256 != "" && hex.EncodeToString(digest[:]) != item.SHA256) {
			return fmt.Errorf("reverse copy verification failed for generation %d", item.GenerationID)
		}
		if _, err := target.Write(ctx, item.SourcePath, bytes.NewReader(content), int64(len(content)), time.Time{}); err != nil {
			return err
		}
	}
	return nil
}

// CommitReverseCutover switches logical placement after ExecuteReversePlan succeeds.
// It leaves old source bytes intact until an independent reconciliation pass retires them.
func CommitReverseCutover(ctx context.Context, d *db.DB, items []ReverseItem, targetID int64) error {
	return d.InTx(ctx, func(tx *db.Tx) error {
		for _, item := range items {
			if _, err := tx.Exec(ctx, `UPDATE filecache SET storage_id = ? WHERE storage_id = ? AND path = ?`, targetID, item.SourceID, item.SourcePath); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE slm_generations SET source_storage_id = ? WHERE id = ?`, targetID, item.GenerationID); err != nil {
				return err
			}
		}
		return nil
	})
}

// VerifyReverseCutover checks target bytes after metadata cutover and before old storage detachment.
func VerifyReverseCutover(ctx context.Context, fs *files.Service, items []ReverseItem, targetID int64) error {
	target, err := fs.Backend(ctx, targetID)
	if err != nil {
		return err
	}
	for _, item := range items {
		f, err := target.Open(ctx, item.SourcePath)
		if err != nil {
			return err
		}
		content, readErr := io.ReadAll(f)
		f.Close()
		if readErr != nil {
			return readErr
		}
		digest := sha256.Sum256(content)
		if int64(len(content)) != item.Size || (item.SHA256 != "" && hex.EncodeToString(digest[:]) != item.SHA256) {
			return fmt.Errorf("cutover reconciliation failed for generation %d", item.GenerationID)
		}
	}
	return nil
}
