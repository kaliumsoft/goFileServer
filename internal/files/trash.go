package files

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"strings"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/storage"
)

func (s *Service) Trash(ctx context.Context, e *Entry, ownerID int64, viewPath string) (*TrashEntry, error) {
	if e.Path == "" || internal(e.Path) || ownerID <= 0 {
		return nil, ErrInvalid
	}
	be, err := s.Backend(ctx, e.StorageID)
	if err != nil {
		return nil, err
	}
	t, err := backendTree(ctx, be, e.Path)
	if err != nil {
		return nil, err
	}
	if err := ensureDir(ctx, be, storage.Internal+"/trash"); err != nil {
		return nil, err
	}
	o := operation{ID: randHex(16), Kind: "trash", FileID: e.ID, SrcSID: e.StorageID,
		SrcPath: e.Path, DstSID: e.StorageID, ActorID: ownerID,
		Details: operationDetails{ViewPath: viewPath, Fingerprint: fingerprint(t), Old: e}}
	o.DstPath = storage.Internal + "/trash/" + o.ID
	end, err := s.startOperation(ctx, &o)
	if err != nil {
		return nil, err
	}
	defer end()
	ctx = context.WithoutCancel(ctx) // a client that disconnects now must not leave the item between folder and trash
	if err := be.Rename(ctx, e.Path, o.DstPath); err != nil {
		// Keep the intent: a backend may have copied bytes before a failed delete.
		return nil, s.forgetUnmoved(ctx, be, o, err)
	}
	o.readTimes(ctx, be, t)
	if err := s.finishOrUndo(ctx, be, o, s.finishTrash); err != nil {
		return nil, err
	}
	return s.trashByFile(ctx, ownerID, e.ID)
}

const trashCols = `id, owner_id, root_file_id, storage_id, blob_path, original_path, view_path, is_dir, size, deleted_at`

// onOpenStorage leaves out rows of a removed storage: its bucket cannot be reached without the keys.
const onOpenStorage = `storage_id NOT IN (SELECT id FROM storages WHERE kind = 'removed')`

func scanTrash(r scanner) (*TrashEntry, error) {
	t := &TrashEntry{}
	err := r.Scan(&t.ID, &t.OwnerID, &t.RootFileID, &t.StorageID, &t.BlobPath, &t.OriginalPath,
		&t.ViewPath, &t.IsDir, &t.Size, &t.DeletedAt)
	if err == sql.ErrNoRows {
		return nil, ErrNotExist
	}
	return t, err
}

func (s *Service) trashByFile(ctx context.Context, ownerID, fileID int64) (*TrashEntry, error) {
	return scanTrash(s.DB.QueryRow(ctx, `SELECT `+trashCols+` FROM trash WHERE owner_id = ? AND root_file_id = ?`, ownerID, fileID))
}

// TrashItems lists the owner's deleted items plus every item deleted in the given storages (the shared trash of mounts).
func (s *Service) TrashItems(ctx context.Context, ownerID int64, sharedStorages ...int64) ([]TrashEntry, error) {
	q, args := `SELECT `+trashCols+` FROM trash WHERE (owner_id = ?`, []any{ownerID}
	if len(sharedStorages) > 0 {
		q += ` OR storage_id IN (?` + strings.Repeat(`, ?`, len(sharedStorages)-1) + `)`
		for _, id := range sharedStorages {
			args = append(args, id)
		}
	}
	rows, err := s.DB.Query(ctx, q+`) AND `+onOpenStorage+` ORDER BY deleted_at DESC, id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrashEntry
	for rows.Next() {
		t, err := scanTrash(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// finishOrUndo records a trash or restore whose bytes have moved. If that fails it moves them back, so the item stays
// where the index says it is. What it cannot settle keeps its row for Recover.
func (s *Service) finishOrUndo(ctx context.Context, be storage.Backend, o operation, finish func(context.Context, operation) error) error {
	err := finish(ctx, o)
	if err == nil {
		return nil
	}
	var pending bool
	if qerr := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM file_operations WHERE id = ?)`, o.ID).Scan(&pending); qerr != nil {
		return errors.Join(err, qerr)
	}
	if !pending {
		return nil // the commit went through although its answer was lost
	}
	if _, serr := be.Stat(ctx, o.SrcPath); !errors.Is(serr, fs.ErrNotExist) {
		return errors.Join(err, serr) // the old path is taken: do not overwrite it
	}
	if uerr := be.Rename(ctx, o.DstPath, o.SrcPath); uerr != nil {
		return errors.Join(err, uerr)
	}
	return errors.Join(err, s.forgetOperation(ctx, o))
}

// forgetUnmoved drops the journal row of a failed trash or restore rename when nothing has moved: a local rename is one
// step. Any doubt keeps the row for Recover. It returns cause, the error of the rename.
func (s *Service) forgetUnmoved(ctx context.Context, be storage.Backend, o operation, cause error) error {
	if _, local := be.(*storage.Local); !local {
		return cause
	}
	if _, err := be.Stat(ctx, o.SrcPath); err != nil {
		return cause
	}
	if _, err := be.Stat(ctx, o.DstPath); !errors.Is(err, fs.ErrNotExist) {
		return cause
	}
	if err := s.forgetOperation(ctx, o); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

func addTrash(ctx context.Context, tx *db.Tx, o operation, e *Entry, deletedAt int64) error {
	if _, err := tx.Exec(ctx, `INSERT INTO trash
		(owner_id, root_file_id, storage_id, blob_path, original_path, view_path, is_dir, size, deleted_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, o.ActorID, e.ID, e.StorageID, o.DstPath,
		o.SrcPath, o.Details.ViewPath, e.IsDir, e.Size, deletedAt); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM file_operations WHERE id = ?`, o.ID)
	return err
}

func (s *Service) finishTrash(ctx context.Context, o operation) error {
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		e, err := row(ctx, tx, o.SrcSID, o.SrcPath)
		if err != nil {
			return err
		}
		if err := relocate(ctx, tx, e, o.DstSID, o.DstPath, 0); err != nil {
			return err
		}
		if err := keepTimes(ctx, tx, o.DstSID, o.DstPath, o.before, o.after); err != nil {
			return err
		}
		if err := bump(ctx, tx, e.StorageID, parentOf(e.Path), -e.Size); err != nil {
			return err
		}
		return addTrash(ctx, tx, o, e, o.CreatedAt)
	})
}

// trashUnlisted finishes a trash whose index rows a listing has dropped: the bytes get new rows. The item counts as
// deleted now, so that Prune does not remove it before its owner can see it.
func (s *Service) trashUnlisted(ctx context.Context, o operation, t tree) error {
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		root, err := row(ctx, tx, o.DstSID, "")
		if err != nil {
			return err
		}
		if err := insertTree(ctx, tx, o.DstSID, root.ID, o.DstPath, t); err != nil {
			return err
		}
		e, err := row(ctx, tx, o.DstSID, o.DstPath)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE filecache SET parent_id = NULL WHERE id = ?`, e.ID); err != nil {
			return err
		}
		return addTrash(ctx, tx, o, e, time.Now().Unix())
	})
}

func (s *Service) RestoreTrash(ctx context.Context, ownerID, trashID int64) (*Entry, error) {
	t, err := scanTrash(s.DB.QueryRow(ctx, `SELECT `+trashCols+` FROM trash WHERE id = ? AND owner_id = ? AND `+onOpenStorage, trashID, ownerID))
	if err != nil {
		return nil, err
	}
	return s.restoreTrash(ctx, ownerID, t)
}

// TrashItem returns one item whoever deleted it; the caller must have checked the actor may restore it.
func (s *Service) TrashItem(ctx context.Context, trashID int64) (*TrashEntry, error) {
	return scanTrash(s.DB.QueryRow(ctx, `SELECT `+trashCols+` FROM trash WHERE id = ? AND `+onOpenStorage, trashID))
}

// RestoreItem restores an item already authorized by the caller (the shared trash of a mount).
func (s *Service) RestoreItem(ctx context.Context, actorID int64, t *TrashEntry) (*Entry, error) {
	return s.restoreTrash(ctx, actorID, t)
}

func (s *Service) restoreTrash(ctx context.Context, ownerID int64, t *TrashEntry) (*Entry, error) {
	if _, err := s.Get(ctx, t.StorageID, t.OriginalPath); err == nil {
		return nil, ErrExist
	} else if !errors.Is(err, ErrNotExist) {
		return nil, err
	}
	if _, err := s.parentDir(ctx, t.StorageID, t.OriginalPath); err != nil {
		return nil, err
	}
	be, err := s.Backend(ctx, t.StorageID)
	if err != nil {
		return nil, err
	}
	tree, err := backendTree(ctx, be, t.BlobPath)
	if err != nil {
		return nil, err
	}
	o := operation{Kind: "restore", FileID: t.RootFileID, SrcSID: t.StorageID, SrcPath: t.BlobPath,
		DstSID: t.StorageID, DstPath: t.OriginalPath, ActorID: ownerID,
		Details: operationDetails{TrashID: t.ID, Fingerprint: fingerprint(tree)}}
	end, err := s.startOperation(ctx, &o)
	if err != nil {
		return nil, err
	}
	defer end()
	ctx = context.WithoutCancel(ctx) // as in Trash
	if err := be.Rename(ctx, o.SrcPath, o.DstPath); err != nil {
		return nil, s.forgetUnmoved(ctx, be, o, err)
	}
	o.readTimes(ctx, be, tree)
	if err := s.finishOrUndo(ctx, be, o, s.finishRestore); err != nil {
		return nil, err
	}
	s.changed(o.DstSID, o.DstPath, t.IsDir)
	return s.ByID(ctx, o.FileID)
}

func (s *Service) finishRestore(ctx context.Context, o operation) error {
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		e, err := row(ctx, tx, o.SrcSID, o.SrcPath)
		if err != nil {
			return err
		}
		parent, err := row(ctx, tx, o.DstSID, parentOf(o.DstPath))
		if err != nil {
			return err
		}
		// A listing may have indexed the restored bytes already; the original rows carry the shares and versions.
		if listed, err := row(ctx, tx, o.DstSID, o.DstPath); err == nil {
			if err := deleteTree(ctx, tx, o.DstSID, o.DstPath); err != nil {
				return err
			}
			if err := bump(ctx, tx, o.DstSID, parent.Path, -listed.Size); err != nil {
				return err
			}
		} else if !errors.Is(err, ErrNotExist) {
			return err
		}
		if err := relocate(ctx, tx, e, o.DstSID, o.DstPath, parent.ID); err != nil {
			return err
		}
		if err := keepTimes(ctx, tx, o.DstSID, o.DstPath, o.before, o.after); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM trash WHERE id = ?`, o.Details.TrashID); err != nil {
			return err
		}
		if err := bump(ctx, tx, o.DstSID, parent.Path, e.Size); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM file_operations WHERE id = ?`, o.ID)
		return err
	})
}
