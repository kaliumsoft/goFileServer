package files

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"ncclone/internal/db"
	"ncclone/internal/storage"
)

// kindRemoved marks the storage of a removed leftover home. The row stays because mirror history refers to it.
const kindRemoved = "removed"

var ErrNotLeftover = errors.New("this is not the home folder of a deleted account")

// LeftoverHome is the home folder of a deleted account.
type LeftoverHome struct {
	StorageID int64
	Root      string // relative to the data directory
	Files     int64  // files in the index, trash included
	Size      int64
	OnDisk    bool // the folder holds something
	Shared    bool // a storage in use covers this folder too, so only the records can go
}

const storageInUse = `(s.slm_only OR EXISTS(SELECT 1 FROM users WHERE home_storage_id = s.id)
	OR EXISTS(SELECT 1 FROM mounts WHERE storage_id = s.id) OR EXISTS(SELECT 1 FROM group_folders WHERE storage_id = s.id))`

// LeftoverHomes lists home folders that no account, mount or group folder uses.
func (s *Service) LeftoverHomes(ctx context.Context) ([]LeftoverHome, error) {
	rows, err := s.DB.Query(ctx, `SELECT s.id, s.config, COUNT(f.id), CAST(COALESCE(SUM(f.size), 0) AS BIGINT)
		FROM storages s LEFT JOIN filecache f ON f.storage_id = s.id AND NOT f.is_dir
		WHERE s.kind = 'local' AND NOT `+storageInUse+` GROUP BY s.id, s.config ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LeftoverHome
	for rows.Next() {
		var h LeftoverHome
		var cfg string
		if err := rows.Scan(&h.StorageID, &cfg, &h.Files, &h.Size); err != nil {
			return nil, err
		}
		var c struct{ Root string }
		if err := json.Unmarshal([]byte(cfg), &c); err != nil {
			return nil, err
		}
		// Only folders that CreateHome made: "home/<name>".
		if h.Root = c.Root; path.Clean(h.Root) != h.Root || path.Dir(h.Root) != "home" {
			continue
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if len(out) == 0 {
		return nil, nil
	}
	used, err := s.rootsInUse(ctx)
	if err != nil {
		return nil, err
	}
	for i := range out {
		h := &out[i]
		root := realPath(storage.LocalRoot(h.Root, s.DataDir))
		_, empty, err := diskState(root)
		h.OnDisk = err != nil || !empty
		for _, u := range used {
			h.Shared = h.Shared || within(root, u) || within(u, root)
		}
	}
	return out, nil
}

func (s *Service) rootsInUse(ctx context.Context) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT s.config FROM storages s WHERE s.kind = 'local' AND `+storageInUse)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cfg string
		if err := rows.Scan(&cfg); err != nil {
			return nil, err
		}
		var c struct{ Root string }
		if err := json.Unmarshal([]byte(cfg), &c); err != nil {
			return nil, err
		}
		if c.Root != "" {
			out = append(out, realPath(storage.LocalRoot(c.Root, s.DataDir)))
		}
	}
	return out, rows.Err()
}

// realPath resolves links so two names of one folder compare equal. A missing folder keeps its absolute name.
func realPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Join(realDir(filepath.Dir(p)), filepath.Base(p))
}

func realDir(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// within reports whether p is dir or below it.
func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// RemoveLeftoverHome permanently deletes the folder of a deleted account with its trash, versions and index rows.
// Mirror copies stay on their storage. The folder goes first: after a failure the home is still listed.
func (s *Service) RemoveLeftoverHome(ctx context.Context, sid int64) error {
	ctx = context.WithoutCancel(ctx) // a closed browser must not leave half a folder
	return s.underLock(ctx, sid, func() error {
		homes, err := s.LeftoverHomes(ctx)
		if err != nil {
			return err
		}
		var home *LeftoverHome
		for i := range homes {
			if homes[i].StorageID == sid {
				home = &homes[i]
			}
		}
		if home == nil {
			return ErrNotLeftover
		}
		var busy bool
		if err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_tiered WHERE storage_id = ?)
			OR EXISTS(SELECT 1 FROM slm_source_migrations WHERE source_storage_id = ? AND state <> 'done')
			OR EXISTS(SELECT 1 FROM file_operations WHERE src_storage_id = ? OR dst_storage_id = ?)
			OR EXISTS(SELECT 1 FROM versions v JOIN filecache f ON f.id = v.file_id WHERE v.storage_id = ? AND f.storage_id <> ?)`,
			sid, sid, sid, sid, sid, sid).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return errors.New("this home still has tiered files, versions used elsewhere or an unfinished operation: finish or drain those first")
		}
		if err := s.InvalidateBackend(sid); err != nil {
			return err
		}
		if !home.Shared {
			root := storage.LocalRoot(home.Root, s.DataDir)
			if i, err := os.Lstat(root); err == nil && !i.IsDir() {
				return errors.New(root + " is a link, not a folder: remove it on the server first")
			} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err := os.RemoveAll(root); err != nil {
				return err
			}
		}
		return s.DB.InTx(ctx, func(tx *db.Tx) error {
			if err := tx.Lock(ctx, sid); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM trash WHERE storage_id = ?`, sid); err != nil {
				return err
			}
			// Records the versions of these files that another storage holds, for Prune to remove.
			if err := deleteTree(ctx, tx, sid, ""); err != nil {
				return err
			}
			// Records of blobs in this folder go: a removed storage cannot be opened to prune them.
			for _, q := range []string{`DELETE FROM dropped_versions WHERE storage_id = ?`,
				`UPDATE storages SET kind = '` + kindRemoved + `' WHERE id = ?`} {
				if _, err := tx.Exec(ctx, q, sid); err != nil {
					return err
				}
			}
			return nil
		})
	})
}
