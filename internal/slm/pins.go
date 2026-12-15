package slm

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ncclone/internal/db"
)

func Pin(ctx context.Context, d *db.DB, storageID, actorID int64, path string) error {
	if strings.Trim(path, "/") == "" {
		return fmt.Errorf("pin path is required")
	}
	_, err := d.Exec(ctx, `INSERT INTO slm_pins (storage_id, path, actor_id, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (storage_id, path) DO UPDATE SET actor_id = excluded.actor_id, created_at = excluded.created_at`, storageID, strings.Trim(path, "/"), actorID, time.Now().Unix())
	return err
}

func Unpin(ctx context.Context, d *db.DB, storageID int64, path string) error {
	_, err := d.Exec(ctx, `DELETE FROM slm_pins WHERE storage_id = ? AND path = ?`, storageID, strings.Trim(path, "/"))
	return err
}

func IsPinned(ctx context.Context, d *db.DB, storageID int64, path string) (bool, error) {
	var count int
	err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_pins WHERE storage_id = ? AND (path = ? OR ? LIKE path || '/%')`, storageID, path, path).Scan(&count)
	return count > 0, err
}
