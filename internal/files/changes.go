package files

import (
	"context"
	"errors"
	"io/fs"

	"ncclone/internal/db"
)

// Change identifies a committed file or subtree. The periodic scan covers a full channel.
type Change struct {
	StorageID int64
	Path      string
	Directory bool
}

func (s *Service) changed(sid int64, p string, dir bool) {
	select {
	case s.Changes <- Change{sid, p, dir}:
	default:
	}
}

// RefreshLocal updates one watched path without listing all its siblings.
// Write events can carry new content even when size and second-resolution mtime match.
func (s *Service) RefreshLocal(ctx context.Context, c Change, written bool) error {
	if s.Lock != nil {
		unlock, err := s.Lock(ctx, c.StorageID)
		if err != nil {
			return err
		}
		defer unlock()
	}
	e, err := row(ctx, s.DB, c.StorageID, c.Path)
	if errors.Is(err, ErrNotExist) {
		_, err = s.Get(ctx, c.StorageID, c.Path)
		return err
	}
	if err != nil {
		return err
	}
	b, err := s.Backend(ctx, c.StorageID)
	if err != nil {
		return err
	}
	// Watch events describe disk changes. A tier row is a file in the user-facing view,
	// but it is not evidence that bytes exist on disk.
	i, err := Raw(b).Stat(ctx, c.Path)
	if errors.Is(err, fs.ErrNotExist) {
		var tiered bool
		if qerr := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_tiered WHERE storage_id = ? AND path = ?)`, c.StorageID, c.Path).Scan(&tiered); qerr != nil {
			return qerr
		} else if tiered {
			return nil
		}
	}
	if errors.Is(err, fs.ErrNotExist) || err == nil && i.IsDir != e.IsDir {
		parent, err := s.Get(ctx, c.StorageID, parentOf(c.Path))
		if err != nil {
			return err
		}
		return s.Reconcile(ctx, parent)
	}
	if err != nil {
		return err
	}
	if i.IsDir {
		return s.Reconcile(ctx, e)
	}
	if !written && i.Size == e.Size && i.MTime.Unix() == e.StorageMTime {
		return nil
	}
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, c.StorageID); err != nil {
			return err
		}
		mt := i.MTime.Unix()
		res, err := tx.Exec(ctx, `UPDATE filecache SET size=?,mtime=?,storage_mtime=?,etag=?,checksum='',sha256='' WHERE id=? AND etag=?`, i.Size, mt, mt, newETag(), e.ID, e.ETag)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		if err := forgetTiered(ctx, tx, c.StorageID, c.Path); err != nil {
			return err
		}
		return bump(ctx, tx, c.StorageID, parentOf(c.Path), i.Size-e.Size)
	})
}
