package slm

import (
	"context"
	"fmt"
	"strings"
	"time"

	"kaliumstorage/internal/db"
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

type pinSet map[fileKey]bool

func loadPins(ctx context.Context, d *db.DB) (pinSet, error) {
	rows, err := d.Query(ctx, `SELECT storage_id, path FROM slm_pins`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pins := pinSet{}
	for rows.Next() {
		var k fileKey
		if err := rows.Scan(&k.storage, &k.path); err != nil {
			return nil, err
		}
		pins[k] = true
	}
	return pins, rows.Err()
}

// covers reports whether the file or one of its folders is pinned.
func (s pinSet) covers(storageID int64, path string) bool {
	for {
		if s[fileKey{storageID, path}] {
			return true
		}
		i := strings.LastIndexByte(path, '/')
		if i < 0 {
			return false
		}
		path = path[:i]
	}
}
