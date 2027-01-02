package files

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/storage"
)

// RestoreMissing writes r to p only when nothing exists there, and returns ErrExist otherwise.
// It saves no version and skips the mirror hook: the caller restores bytes it already holds elsewhere.
// The bytes are copied to a staging folder first; the storage lock is held only to put them in place.
// mtime 0 keeps the date the index has for p.
func (s *Service) RestoreMissing(ctx context.Context, sid int64, p string, r io.Reader, size, mtime int64, checksum string) (*Entry, error) {
	if _, err := s.parentDir(ctx, sid, p); err != nil { // before the copy, which can be long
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
		switch old, err := row(ctx, s.DB, sid, p); {
		case err == nil:
			mtime = old.MTime
		case errors.Is(err, ErrNotExist):
			mtime = time.Now().Unix()
		default:
			return nil, err
		}
	}
	r, digest, err := hashed(r)
	if err != nil {
		return nil, err
	}
	// A folder of its own: the sweep goes by modification time, and the staged file may get an old date.
	dir := storage.Internal + "/tmp/" + randHex(16)
	if err := ensureDir(ctx, be, dir); err != nil {
		return nil, err
	}
	defer func() {
		if err := be.Remove(context.WithoutCancel(ctx), dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(ctx, "restore staging folder left", "storage", sid, "path", dir, "err", err)
		}
	}()
	staged := dir + "/restore"
	if _, err := be.Write(ctx, staged, r, size, time.Unix(mtime, 0)); err != nil {
		return nil, err
	}
	var e *Entry
	err = s.underLock(ctx, sid, func() error {
		// The copy can take long: the folder can be moved or recreated meanwhile, and a file saved at p wins.
		parent, err := s.parentDir(ctx, sid, p)
		if err != nil {
			return err
		}
		if _, err := be.Stat(ctx, p); err == nil {
			return ErrExist
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// ErrSourceLeft: the copy at p is complete, and the deferred Remove takes the source.
		if err := be.Rename(ctx, staged, p); err != nil && !errors.Is(err, storage.ErrSourceLeft) {
			return err
		}
		info, err := be.Stat(ctx, p) // S3 changes the date on a rename
		if err != nil {
			return err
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
			return err
		}
		e, err = row(ctx, s.DB, sid, p)
		return err
	})
	if err != nil {
		return nil, err
	}
	return e, nil
}
