package files

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"time"

	"ncclone/internal/db"
)

// RestoreMissing writes r to p only when nothing exists there, and returns ErrExist otherwise.
// It saves no version and skips the mirror hook: the caller restores bytes it already holds elsewhere.
func (s *Service) RestoreMissing(ctx context.Context, sid int64, p string, r io.Reader, size, mtime int64, checksum string) (*Entry, error) {
	parent, err := s.parentDir(ctx, sid, p)
	if err != nil {
		return nil, err
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		return nil, err
	}
	if _, err := be.Stat(ctx, p); err == nil {
		return nil, ErrExist
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if mtime == 0 {
		mtime = time.Now().Unix()
	}
	r, digest, err := hashed(r)
	if err != nil {
		return nil, err
	}
	info, err := be.Write(ctx, p, r, size, time.Unix(mtime, 0))
	if err != nil {
		return nil, err
	}
	err = s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, sid); err != nil {
			return err
		}
		old, err := row(ctx, tx, sid, p)
		var delta int64
		switch {
		case errors.Is(err, ErrNotExist):
			delta = info.Size
			_, err = tx.Exec(ctx, `INSERT INTO filecache (storage_id, path, parent_id, name, is_dir, size, mtime, storage_mtime, etag, checksum, sha256)
				VALUES (?, ?, ?, ?, FALSE, ?, ?, ?, ?, ?, ?)`,
				sid, p, parent.ID, path.Base(p), info.Size, mtime, info.MTime.Unix(), newETag(), checksum, digest())
		case err == nil:
			delta = info.Size - old.Size
			_, err = tx.Exec(ctx, `UPDATE filecache SET size = ?, mtime = ?, storage_mtime = ?, etag = ?, checksum = ?, sha256 = ? WHERE id = ?`,
				info.Size, mtime, info.MTime.Unix(), newETag(), checksum, digest(), old.ID)
		}
		if err != nil {
			return err
		}
		return bump(ctx, tx, sid, parent.Path, delta)
	})
	if err != nil {
		return nil, err
	}
	return row(ctx, s.DB, sid, p)
}
