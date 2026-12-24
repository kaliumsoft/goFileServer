package slm

import (
	"context"
	"strings"

	"ncclone/internal/db"
)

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
