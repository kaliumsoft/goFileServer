package slm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"ncclone/internal/db"
	"ncclone/internal/storage"
)

// A mirror copy keeps its source's folders and name: <prefix>/<source label>/<path>. A copy is written and checked
// under .staging and only then renamed into place; the version it replaces moves to .versions/<...>.<generation>.
const (
	stagingDir  = ".staging"
	versionsDir = ".versions"
)

// flatKey reports the older one-folder names, still used by tier copies and by jobs queued before the tree layout.
func flatKey(key string, generation int64) bool {
	base := path.Base(key)
	return strings.HasPrefix(base, fmt.Sprintf("slm-mirror-%d-", generation)) || strings.HasPrefix(base, fmt.Sprintf("slm-tier-%d-", generation))
}

func stagingKey(prefix string, job int64) string {
	return path.Join(prefix, stagingDir, fmt.Sprint(job))
}

func versionKey(prefix, key string, generation int64) string {
	if prefix = path.Join(prefix); prefix != "" {
		key = strings.TrimPrefix(key, prefix+"/")
	}
	return path.Join(prefix, versionsDir, fmt.Sprintf("%s.%d", key, generation))
}

// sourceLabels names the top folder of each source storage on a mirror: its mount, group folder or home user.
func sourceLabels(ctx context.Context, tx *db.Tx, ids []any) (map[int64]string, error) {
	labels := map[int64]string{}
	in := "(" + marks("?", len(ids)) + ")"
	for _, q := range []string{
		`SELECT storage_id, 'groups/' || name FROM group_folders WHERE storage_id IN ` + in,
		`SELECT home_storage_id, 'home/' || username FROM users WHERE home_storage_id IN ` + in,
		// Two mounts of one name (for different users) get the storage id appended.
		`SELECT m.storage_id, CASE WHEN EXISTS(SELECT 1 FROM mounts o WHERE o.mount_point=m.mount_point AND o.storage_id<>m.storage_id AND o.folder_id IS NULL)
			THEN m.mount_point || '-' || CAST(m.storage_id AS TEXT) ELSE m.mount_point END
			FROM mounts m WHERE m.folder_id IS NULL AND m.storage_id IN ` + in + ` ORDER BY m.id`,
	} {
		rows, err := tx.Query(ctx, q, ids...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var label string
			if err := rows.Scan(&id, &label); err != nil {
				return nil, err
			}
			if labels[id] == "" {
				labels[id] = label
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()
	}
	return labels, nil
}

// mkdirParents creates the folders above key; only local storage needs them.
func mkdirParents(ctx context.Context, b storage.Backend, key string) error {
	if _, local := b.(*storage.Local); !local || path.Dir(key) == "." {
		return nil
	}
	var dir string
	for _, part := range strings.Split(path.Dir(key), "/") {
		dir = path.Join(dir, part)
		if err := b.Mkdir(ctx, dir); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// exists reports whether something is stored at key.
func exists(ctx context.Context, b storage.Backend, key string) (bool, error) {
	_, err := b.Stat(ctx, key)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// publish renames the checked copy at written into its place and returns that key. Every step can be repeated, so a
// crash before the commit is finished by the retried job.
func publish(ctx context.Context, tx *db.Tx, job *Job, dst storage.Backend, written, prefix string) (string, error) {
	if err := tx.Lock(ctx, job.DestinationID); err != nil {
		return "", err
	}
	// The source may have been renamed while this job copied it: take the key as it is now.
	var key string
	if err := tx.QueryRow(ctx, "SELECT object_key FROM slm_jobs WHERE id=?", job.ID).Scan(&key); err != nil {
		return "", err
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT generation_id FROM slm_copies WHERE storage_id=? AND object_key=? AND generation_id<>?`, job.DestinationID, key, job.GenerationID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var older []int64
	newer := false
	for rows.Next() {
		var g int64
		if err := rows.Scan(&g); err != nil {
			return "", err
		}
		if g > job.GenerationID {
			newer = true
		} else {
			older = append(older, g)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	rows.Close()
	move := func(generation int64, from, to string) error {
		for _, table := range []string{"slm_copies SET object_key=? WHERE storage_id=?", "slm_jobs SET object_key=? WHERE destination_id=?"} {
			if _, err := tx.Exec(ctx, "UPDATE "+table+" AND object_key=? AND generation_id=?", to, job.DestinationID, from, generation); err != nil {
				return err
			}
		}
		return nil
	}
	if newer { // a late copy of an old version never takes the place of a newer one
		to := versionKey(prefix, key, job.GenerationID)
		if err := move(job.GenerationID, key, to); err != nil {
			return "", err
		}
		key = to
	} else {
		for _, g := range older {
			to := versionKey(prefix, key, g)
			moved, err := exists(ctx, dst, to)
			if err != nil {
				return "", err
			}
			present, err := exists(ctx, dst, key)
			if err != nil {
				return "", err
			}
			if !moved && present {
				if err := mkdirParents(ctx, dst, to); err != nil {
					return "", err
				}
				if err := dst.Rename(ctx, key, to); err != nil {
					return "", err
				}
			}
			if err := move(g, key, to); err != nil {
				return "", err
			}
		}
	}
	if err := mkdirParents(ctx, dst, key); err != nil {
		return "", err
	}
	if err := dst.Rename(ctx, written, key); err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, "UPDATE slm_jobs SET object_key=? WHERE id=?", key, job.ID)
	return key, err
}
