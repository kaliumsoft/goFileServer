package files

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log/slog"
	"time"

	"ncclone/internal/storage"
)

type Version struct {
	ID, FileID, StorageID int64
	BlobPath              string
	Size, MTime           int64
	Checksum              string
	CreatedAt             int64
}

type TrashEntry struct {
	ID, OwnerID, RootFileID, StorageID int64
	BlobPath, OriginalPath, ViewPath   string
	IsDir                              bool
	Size, DeletedAt                    int64
	NoPurge                            bool // set by vfs: it came from someone else's folder, only they may purge it
}

func ensureDir(ctx context.Context, be storage.Backend, p string) error {
	if p == "" {
		return nil
	}
	if i, err := be.Stat(ctx, p); err == nil {
		if !i.IsDir {
			return ErrNotDir
		}
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := ensureDir(ctx, be, parentOf(p)); err != nil {
		return err
	}
	if err := be.Mkdir(ctx, p); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

func (s *Service) saveVersion(ctx context.Context, e *Entry) (*Version, error) {
	if e.IsDir || internal(e.Path) {
		return nil, ErrInvalid
	}
	be, err := s.Backend(ctx, e.StorageID)
	if err != nil {
		return nil, err
	}
	if err := ensureDir(ctx, be, storage.Internal+"/versions"); err != nil {
		return nil, err
	}
	v := &Version{FileID: e.ID, StorageID: e.StorageID, BlobPath: storage.Internal + "/versions/" + randHex(16),
		Size: e.Size, MTime: e.MTime, Checksum: e.Checksum, CreatedAt: time.Now().Unix()}
	if err := be.Copy(ctx, e.Path, v.BlobPath); err != nil {
		return nil, err
	}
	err = s.DB.QueryRow(ctx, `INSERT INTO versions (file_id, storage_id, blob_path, size, mtime, checksum, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING id`, v.FileID, v.StorageID, v.BlobPath, v.Size, v.MTime, v.Checksum, v.CreatedAt).Scan(&v.ID)
	if err != nil {
		removeBlob(ctx, be, v.BlobPath)
		return nil, err
	}
	return v, nil
}

// removeBlob deletes a blob, retrying a few times. A failure is logged: the bytes stay on disk until someone removes them.
func removeBlob(ctx context.Context, be storage.Backend, p string) {
	var err error
	for range 3 {
		if err = be.Remove(context.WithoutCancel(ctx), p); err == nil || errors.Is(err, fs.ErrNotExist) {
			return
		}
	}
	slog.WarnContext(ctx, "blob not removed", "path", p, "err", err)
}

func (s *Service) removeVersion(ctx context.Context, v Version) error {
	be, err := s.Backend(ctx, v.StorageID)
	if err != nil {
		return err
	}
	if err := be.Remove(ctx, v.BlobPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_, err = s.DB.Exec(ctx, `DELETE FROM versions WHERE id = ?`, v.ID)
	return err
}

// DeleteVersion removes one stored version for good. Authorization belongs to the caller's VFS.
func (s *Service) DeleteVersion(ctx context.Context, fileID, versionID int64) error {
	versions, err := s.Versions(ctx, fileID)
	if err != nil {
		return err
	}
	for _, v := range versions {
		if v.ID == versionID {
			return s.removeVersion(ctx, v)
		}
	}
	return ErrNotExist
}

// Versions returns newest first. Authorization belongs to the caller's VFS.
func (s *Service) Versions(ctx context.Context, fileID int64) ([]Version, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, file_id, storage_id, blob_path, size, mtime, checksum, created_at
		FROM versions WHERE file_id = ? ORDER BY created_at DESC, id DESC`, fileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Version
	for rows.Next() {
		var v Version
		if err := rows.Scan(&v.ID, &v.FileID, &v.StorageID, &v.BlobPath, &v.Size, &v.MTime, &v.Checksum, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Service) RestoreVersion(ctx context.Context, fileID, versionID int64) (*Entry, error) {
	e, err := s.ByID(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if internal(e.Path) || e.IsDir {
		return nil, ErrInvalid
	}
	var v Version
	err = s.DB.QueryRow(ctx, `SELECT id, file_id, storage_id, blob_path, size, mtime, checksum, created_at
		FROM versions WHERE id = ? AND file_id = ?`, versionID, fileID).
		Scan(&v.ID, &v.FileID, &v.StorageID, &v.BlobPath, &v.Size, &v.MTime, &v.Checksum, &v.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	f, err := s.Open(ctx, v.StorageID, v.BlobPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	updated, _, err := s.Put(ctx, e.StorageID, e.Path, f, v.Size, v.MTime, v.Checksum)
	return updated, err
}
