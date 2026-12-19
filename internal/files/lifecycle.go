package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"io/fs"
	"log/slog"
	"path"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"ncclone/internal/db"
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
	slog.Warn("blob not removed", "path", p, "err", err)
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

type operationDetails struct {
	Phase       string `json:"phase"`
	ViewPath    string `json:"view_path,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	BackupPath  string `json:"backup_path,omitempty"`
	Old         *Entry `json:"old,omitempty"`
	TrashID     int64  `json:"trash_id,omitempty"`
	VersionID   int64  `json:"version_id,omitempty"`
	NewID       int64  `json:"new_id,omitempty"`
}

type operation struct {
	ID, Kind         string
	FileID           int64
	SrcSID, DstSID   int64
	SrcPath, DstPath string
	ActorID          int64
	CreatedAt        int64
	Details          operationDetails
}

func (o operation) stage() string { return storage.Internal + "/tmp/" + o.ID + "/new" }

func (s *Service) beginOperation(ctx context.Context, o *operation) error {
	if o.ID == "" {
		o.ID = randHex(16)
	}
	o.CreatedAt = time.Now().Unix()
	b, err := json.Marshal(o.Details)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO file_operations
		(id, kind, file_id, src_storage_id, src_path, dst_storage_id, dst_path, actor_id, created_at, details)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		o.ID, o.Kind, o.FileID, o.SrcSID, o.SrcPath, o.DstSID, o.DstPath, o.ActorID, o.CreatedAt, string(b))
	return err
}

func operationPhase(ctx context.Context, tx *db.Tx, o *operation, phase string) error {
	o.Details.Phase = phase
	b, err := json.Marshal(o.Details)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE file_operations SET details = ? WHERE id = ?`, string(b), o.ID)
	return err
}

func (s *Service) forgetOperation(ctx context.Context, o operation) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM file_operations WHERE id = ?`, o.ID)
	return err
}

func fingerprint(t tree) string {
	h := sha256.New()
	var visit func(tree, string)
	visit = func(n tree, p string) {
		fmt.Fprintf(h, "%q:%t:%d\n", p, n.info.IsDir, n.size)
		sort.Slice(n.kids, func(i, j int) bool { return n.kids[i].info.Name < n.kids[j].info.Name })
		for _, k := range n.kids {
			visit(k, path.Join(p, k.info.Name))
		}
	}
	visit(t, "")
	return hex.EncodeToString(h.Sum(nil))
}

func backendTree(ctx context.Context, be storage.Backend, p string) (tree, error) {
	i, err := be.Stat(ctx, p)
	if err != nil {
		return tree{}, err
	}
	return walk(ctx, be, p, i, nil)
}

func verifyTree(ctx context.Context, be storage.Backend, p, expected string) (tree, error) {
	t, err := backendTree(ctx, be, p)
	if err != nil {
		return tree{}, err
	}
	if fingerprint(t) != expected {
		return tree{}, fmt.Errorf("copied tree does not match source: %w", ErrInvalid)
	}
	return t, nil
}

// relocate keeps IDs while moving a subtree, including a detached internal trash root.
func relocate(ctx context.Context, tx *db.Tx, e *Entry, dstSID int64, dst string, parentID int64) error {
	lo, hi := subtree(e.Path)
	if _, err := tx.Exec(ctx, `UPDATE filecache SET storage_id = ?, path = CAST(? AS TEXT) || substr(path, CAST(? AS INTEGER))
		WHERE storage_id = ? AND path >= ? AND path < ?`,
		dstSID, dst, utf8.RuneCountInString(e.Path)+1, e.StorageID, lo, hi); err != nil {
		return err
	}
	var parent any
	if parentID != 0 {
		parent = parentID
	}
	_, err := tx.Exec(ctx, `UPDATE filecache SET storage_id = ?, path = ?, name = ?, parent_id = ? WHERE id = ?`,
		dstSID, dst, path.Base(dst), parent, e.ID)
	return err
}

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
	if err := s.beginOperation(ctx, &o); err != nil {
		return nil, err
	}
	ctx = context.WithoutCancel(ctx) // a client that disconnects now must not leave the item between folder and trash
	if err := be.Rename(ctx, e.Path, o.DstPath); err != nil {
		// Keep the intent: a backend may have copied bytes before a failed delete.
		return nil, err
	}
	if err := s.finishOrUndo(ctx, be, o, s.finishTrash); err != nil {
		return nil, err
	}
	return s.trashByFile(ctx, ownerID, e.ID)
}

const trashCols = `id, owner_id, root_file_id, storage_id, blob_path, original_path, view_path, is_dir, size, deleted_at`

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
	q, args := `SELECT `+trashCols+` FROM trash WHERE owner_id = ?`, []any{ownerID}
	if len(sharedStorages) > 0 {
		q += ` OR storage_id IN (?` + strings.Repeat(`, ?`, len(sharedStorages)-1) + `)`
		for _, id := range sharedStorages {
			args = append(args, id)
		}
	}
	rows, err := s.DB.Query(ctx, q+` ORDER BY deleted_at DESC, id DESC`, args...)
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
	t, err := scanTrash(s.DB.QueryRow(ctx, `SELECT `+trashCols+` FROM trash WHERE id = ? AND owner_id = ?`, trashID, ownerID))
	if err != nil {
		return nil, err
	}
	return s.restoreTrash(ctx, ownerID, t)
}

// TrashItem returns one item whoever deleted it; the caller must have checked the actor may restore it.
func (s *Service) TrashItem(ctx context.Context, trashID int64) (*TrashEntry, error) {
	return scanTrash(s.DB.QueryRow(ctx, `SELECT `+trashCols+` FROM trash WHERE id = ?`, trashID))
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
	if err := s.beginOperation(ctx, &o); err != nil {
		return nil, err
	}
	ctx = context.WithoutCancel(ctx) // as in Trash
	if err := be.Rename(ctx, o.SrcPath, o.DstPath); err != nil {
		return nil, err
	}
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

func copyBetween(ctx context.Context, src storage.Backend, sp string, dst storage.Backend, dp string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	i, err := src.Stat(ctx, sp)
	if err != nil {
		return err
	}
	if !i.IsDir {
		f, err := src.Open(ctx, sp)
		if err != nil {
			return err
		}
		_, writeErr := dst.Write(ctx, dp, f, i.Size, i.MTime)
		if writeErr == nil {
			storage.Report(ctx, i.Size)
		}
		return errors.Join(writeErr, f.Close())
	}
	if err := dst.Mkdir(ctx, dp); err != nil {
		return err
	}
	kids, err := src.List(ctx, sp)
	if err != nil {
		return err
	}
	g := storage.NewGroup(ctx)
	for _, k := range kids {
		if g.Failed() {
			break
		}
		sp, dp := path.Join(sp, k.Name), path.Join(dp, k.Name)
		if !k.IsDir && k.Size <= storage.SmallFile {
			g.Go(func() error { return copyBetween(ctx, src, sp, dst, dp) })
		} else if err := copyBetween(ctx, src, sp, dst, dp); err != nil {
			g.Record(err)
		}
	}
	return g.Wait()
}

// errCrossDevice means the rename crossed a mounted disk; the move then copies, as before renames existed.
var errCrossDevice = errors.New("rename crosses a mounted disk")

// renameInStorage moves src to dst inside its storage by renaming it. The caller holds the path locks of src and
// dst, which cover the folder's contents, so nothing inside it changes meanwhile. The tree is checked again after
// the rename (a writer that skips the locks is caught here). The move is journaled and undone on any later failure.
func (s *Service) renameInStorage(ctx context.Context, be storage.Backend, src *Entry, dst string, t tree) (*Entry, bool, error) {
	o := operation{ID: randHex(16), Kind: "move", FileID: src.ID, SrcSID: src.StorageID, SrcPath: src.Path,
		DstSID: src.StorageID, DstPath: dst, Details: operationDetails{Fingerprint: fingerprint(t)}}
	if err := s.beginOperation(ctx, &o); err != nil {
		return nil, false, err
	}
	if err := be.Rename(ctx, src.Path, dst); err != nil {
		if errors.Is(err, syscall.EXDEV) { // a disk mounted inside the storage: the caller copies instead
			return nil, false, errors.Join(errCrossDevice, s.forgetOperation(context.WithoutCancel(ctx), o))
		}
		return nil, false, errors.Join(err, s.forgetOperation(context.WithoutCancel(ctx), o))
	}
	staged, err := verifyTree(ctx, be, dst, o.Details.Fingerprint)
	if err == nil {
		err = s.commitTransfer(ctx, &o, staged)
	}
	if err != nil {
		undo := be.Rename(context.WithoutCancel(ctx), dst, src.Path)
		return nil, false, errors.Join(err, undo, s.forgetOperation(context.WithoutCancel(ctx), o))
	}
	s.changed(src.StorageID, dst, src.IsDir)
	// The move is committed: a leftover journal row is cleaned up at the next start, so it is logged, not reported.
	if err := s.forgetOperation(ctx, o); err != nil {
		slog.Warn("move journal not cleared", "op", o.ID, "err", err)
	}
	e, err := s.Get(ctx, src.StorageID, dst)
	return e, true, err
}

func (s *Service) MoveTo(ctx context.Context, src *Entry, dstSID int64, dst string, overwrite bool) (*Entry, bool, error) {
	return s.transfer(ctx, src, dstSID, dst, overwrite, true)
}

func (s *Service) CopyTo(ctx context.Context, src *Entry, dstSID int64, dst string, overwrite bool) (*Entry, bool, error) {
	return s.transfer(ctx, src, dstSID, dst, overwrite, false)
}

func (s *Service) transfer(ctx context.Context, src *Entry, dstSID int64, dst string, overwrite, move bool) (e *Entry, created bool, err error) {
	ctx, span := otel.Tracer("ncclone/files").Start(ctx, "files.transfer", trace.WithAttributes(attribute.Bool("move", move)))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "transfer failed")
		}
		span.End()
	}()
	// A storage root (a mount) can be copied to another storage, never moved.
	if (src.Path == "" && move) || internal(src.Path) || dst == "" || internal(dst) {
		return nil, false, ErrInvalid
	}
	if src.StorageID == dstSID && (src.Path == "" || dst == src.Path || strings.HasPrefix(dst, src.Path+"/") || strings.HasPrefix(src.Path, dst+"/")) {
		return nil, false, &Reason{ErrInvalid, "an item cannot be moved or copied onto itself or into its own subfolder"}
	}
	if _, err := s.parentDir(ctx, dstSID, dst); err != nil {
		return nil, false, err
	}
	old, err := s.Get(ctx, dstSID, dst)
	if err != nil && !errors.Is(err, ErrNotExist) {
		return nil, false, err
	}
	if old != nil && !overwrite {
		return nil, false, ErrExist
	}
	srcBE, err := s.Backend(ctx, src.StorageID)
	if err != nil {
		return nil, false, err
	}
	dstBE, err := s.Backend(ctx, dstSID)
	if err != nil {
		return nil, false, err
	}
	t, err := backendTree(ctx, srcBE, src.Path)
	if err != nil {
		return nil, false, err
	}
	// A move inside one storage that replaces nothing is a rename: no bytes are copied, so a big folder needs no space.
	if move && src.StorageID == dstSID && old == nil {
		e, created, err := s.renameInStorage(ctx, srcBE, src, dst, t)
		if !errors.Is(err, errCrossDevice) {
			return e, created, err
		}
	}
	o := operation{ID: randHex(16), Kind: "copy", FileID: src.ID, SrcSID: src.StorageID, SrcPath: src.Path,
		DstSID: dstSID, DstPath: dst, Details: operationDetails{Old: old, Fingerprint: fingerprint(t)}}
	if move {
		o.Kind = "move"
	}
	if old != nil {
		o.Details.BackupPath = storage.Internal + "/tmp/" + o.ID + "/old"
		if !old.IsDir && !src.IsDir {
			o.Details.BackupPath = storage.Internal + "/versions/" + o.ID + "-replaced"
		}
	}
	if err := ensureDir(ctx, dstBE, parentOf(o.stage())); err != nil {
		return nil, false, err
	}
	if old != nil {
		if err := ensureDir(ctx, dstBE, parentOf(o.Details.BackupPath)); err != nil {
			return nil, false, err
		}
	}
	if err := s.beginOperation(ctx, &o); err != nil {
		return nil, false, err
	}
	gate, _ := ctx.Value(gateKey{}).(Gate)
	ctx = trackTransfer(ctx, t)
	ctx = storage.WithWorkers(ctx, copyWorkers)
	ctx, syncs := storage.WithSyncBatch(ctx) // small files are fsynced in groups; flushed before the copy is trusted
	if gate.Release != nil {
		gate.Release() // the slow byte copy runs without the storage lock
	}
	if src.StorageID == dstSID {
		err = srcBE.Copy(ctx, src.Path, o.stage())
	} else {
		err = copyBetween(ctx, srcBE, src.Path, dstBE, o.stage())
	}
	var staged tree
	if err == nil {
		err = syncs.Flush()
	}
	if err == nil {
		staged, err = verifyTree(ctx, dstBE, o.stage(), o.Details.Fingerprint)
	}
	if gate.Acquire != nil {
		if aerr := gate.Acquire(ctx); aerr != nil {
			return nil, false, errors.Join(err, aerr, s.rollbackOp(context.WithoutCancel(ctx), o, false))
		}
		if err == nil {
			err = s.unchangedSince(ctx, srcBE, src, dstSID, dst, old, o.Details.Fingerprint)
		}
	}
	if err != nil {
		return nil, false, errors.Join(err, s.rollbackOp(context.WithoutCancel(ctx), o, false))
	}
	if old != nil {
		if err := dstBE.Rename(ctx, dst, o.Details.BackupPath); err != nil {
			return nil, false, errors.Join(err, s.rollbackOp(context.WithoutCancel(ctx), o, false))
		}
	}
	if err := dstBE.Rename(ctx, o.stage(), dst); err != nil {
		return nil, false, errors.Join(err, s.rollbackOp(context.WithoutCancel(ctx), o, false))
	}
	if err := s.commitTransfer(ctx, &o, staged); err != nil {
		return nil, false, errors.Join(err, s.rollbackOp(context.WithoutCancel(ctx), o, true))
	}
	s.changed(dstSID, dst, src.IsDir)
	// The move is saved: a client that disconnects now must not leave the source behind.
	if err := s.cleanupTransfer(context.WithoutCancel(ctx), o, false); err != nil {
		return nil, false, err
	}
	e, err = s.Get(ctx, dstSID, dst)
	return e, old == nil, err
}

// unchangedSince checks, once the lock is back, that neither the source nor the destination was touched during the copy.
func (s *Service) unchangedSince(ctx context.Context, srcBE storage.Backend, src *Entry, dstSID int64, dst string, old *Entry, fp string) error {
	cur, err := s.Get(ctx, dstSID, dst)
	if err != nil && !errors.Is(err, ErrNotExist) {
		return err
	}
	if (cur == nil) != (old == nil) || (cur != nil && (cur.ID != old.ID || cur.ETag != old.ETag)) {
		return fmt.Errorf("the destination changed during the copy; try again: %w", ErrExist)
	}
	t, err := backendTree(ctx, srcBE, src.Path)
	if err != nil {
		return err
	}
	if fingerprint(t) != fp {
		return &Reason{ErrInvalid, "the source changed during the copy; try again"}
	}
	return nil
}

func (s *Service) commitTransfer(ctx context.Context, o *operation, staged tree) error {
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		// Two moves between the same storages in opposite directions would otherwise update the rows in opposite
		// orders and deadlock. Take the storage locks in id order, as every writer does.
		sids := []int64{o.DstSID}
		if o.Kind == "move" && o.SrcSID != o.DstSID {
			sids = []int64{min(o.DstSID, o.SrcSID), max(o.DstSID, o.SrcSID)}
		}
		for _, sid := range sids {
			if err := tx.Lock(ctx, sid); err != nil {
				return err
			}
		}
		parent, err := row(ctx, tx, o.DstSID, parentOf(o.DstPath))
		if err != nil {
			return err
		}
		var moved *Entry
		if o.Kind == "move" {
			moved, err = row(ctx, tx, o.SrcSID, o.SrcPath)
			if err != nil {
				return err
			}
		}
		var previous []Version
		if old := o.Details.Old; old != nil {
			if !old.IsDir && !staged.info.IsDir {
				rows, err := tx.Query(ctx, `SELECT id, file_id, storage_id, blob_path, size, mtime, checksum, created_at FROM versions WHERE file_id = ?`, old.ID)
				if err != nil {
					return err
				}
				for rows.Next() {
					var v Version
					if err := rows.Scan(&v.ID, &v.FileID, &v.StorageID, &v.BlobPath, &v.Size, &v.MTime, &v.Checksum, &v.CreatedAt); err != nil {
						rows.Close()
						return err
					}
					previous = append(previous, v)
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return err
				}
				rows.Close()
			}
			if err := deleteTree(ctx, tx, o.DstSID, o.DstPath); err != nil {
				return err
			}
		}
		if moved != nil {
			if err := relocate(ctx, tx, moved, o.DstSID, o.DstPath, parent.ID); err != nil {
				return err
			}
			o.Details.NewID = moved.ID
			if err := bump(ctx, tx, o.SrcSID, parentOf(o.SrcPath), -moved.Size); err != nil {
				return err
			}
		} else {
			if err := insertTree(ctx, tx, o.DstSID, parent.ID, o.DstPath, staged); err != nil {
				return err
			}
			e, err := row(ctx, tx, o.DstSID, o.DstPath)
			if err != nil {
				return err
			}
			o.Details.NewID = e.ID
		}
		delta := staged.size
		if old := o.Details.Old; old != nil {
			delta -= old.Size
			if !old.IsDir && !staged.info.IsDir {
				previous = append(previous, Version{StorageID: o.DstSID, BlobPath: o.Details.BackupPath,
					Size: old.Size, MTime: old.MTime, Checksum: old.Checksum, CreatedAt: time.Now().Unix()})
				for _, v := range previous {
					if _, err := tx.Exec(ctx, `INSERT INTO versions (file_id, storage_id, blob_path, size, mtime, checksum, created_at)
						VALUES (?, ?, ?, ?, ?, ?, ?)`, o.Details.NewID, v.StorageID, v.BlobPath, v.Size, v.MTime, v.Checksum, v.CreatedAt); err != nil {
						return err
					}
				}
			}
		}
		if err := bump(ctx, tx, o.DstSID, parent.Path, delta); err != nil {
			return err
		}
		return operationPhase(ctx, tx, o, "committed")
	})
}

// rollbackTransfer undoes a transfer at startup. An undo that failed while the server ran leaves its row, and users may
// have saved to DstPath since: then that entry is kept, and the item the transfer had set aside returns under a new name.
func (s *Service) rollbackTransfer(ctx context.Context, o operation) error {
	old := o.Details.Old
	cur, err := row(ctx, s.DB, o.DstSID, o.DstPath)
	if err != nil && !errors.Is(err, ErrNotExist) {
		return err
	}
	if cur == nil || old != nil && cur.ID == old.ID && cur.ETag == old.ETag {
		return s.rollbackOp(ctx, o, true)
	}
	slog.Warn("interrupted transfer: the destination is newer and is kept", "operation", o.ID, "storage", o.DstSID, "path", o.DstPath)
	if old != nil {
		be, err := s.Backend(ctx, o.DstSID)
		if err != nil {
			return err
		}
		ext := path.Ext(o.DstPath)
		recovered := strings.TrimSuffix(o.DstPath, ext) + " (recovered " + o.ID + ")" + ext
		if _, err := be.Stat(ctx, o.Details.BackupPath); err == nil {
			if err := be.Rename(ctx, o.Details.BackupPath, recovered); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return s.rollbackOp(ctx, o, false)
}

// rollbackOp undoes a transfer. ownDst says the transfer may have written DstPath (it renamed the stage there). A
// failure before that point must not remove DstPath: with no stage, the path may hold a file another request created
// while the storage lock was released for the copy.
func (s *Service) rollbackOp(ctx context.Context, o operation, ownDst bool) error {
	be, err := s.Backend(ctx, o.DstSID)
	if err != nil {
		return err
	}
	if old := o.Details.Old; old != nil {
		if _, err := be.Stat(ctx, o.Details.BackupPath); err == nil {
			if err := be.Remove(ctx, o.DstPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err := be.Rename(ctx, o.Details.BackupPath, o.DstPath); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else if _, err := be.Stat(ctx, o.stage()); ownDst && errors.Is(err, fs.ErrNotExist) {
		if err := be.Remove(ctx, o.DstPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := be.Remove(ctx, parentOf(o.stage())); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.forgetOperation(ctx, o)
}

// sourceReused reports whether the source path of a committed move holds something other than the moved item's leftover.
// The move took its index rows away, so a row there was saved or listed since. The fingerprint has only names and sizes.
func (s *Service) sourceReused(ctx context.Context, o operation) (bool, error) {
	if _, err := row(ctx, s.DB, o.SrcSID, o.SrcPath); !errors.Is(err, ErrNotExist) {
		return err == nil, err
	}
	be, err := s.Backend(ctx, o.SrcSID)
	if err != nil {
		return false, err
	}
	t, err := backendTree(ctx, be, o.SrcPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && fingerprint(t) != o.Details.Fingerprint, err
}

// removeSource deletes the source of a committed move. A local source first leaves its path in one step, so a crash
// cannot leave half a folder there.
func removeSource(ctx context.Context, be storage.Backend, o operation) error {
	if _, local := be.(*storage.Local); local {
		if err := ensureDir(ctx, be, parentOf(o.stage())); err != nil {
			return err
		}
		if err := be.Rename(ctx, o.SrcPath, parentOf(o.stage())+"/source"); err == nil || errors.Is(err, fs.ErrNotExist) {
			return nil // cleanupTransfer removes the staging folder
		}
		// Another file system mounted inside the storage cannot be renamed out of it.
	}
	if err := be.Remove(ctx, o.SrcPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Service) cleanupTransfer(ctx context.Context, o operation, keepSource bool) error {
	be, err := s.Backend(ctx, o.DstSID)
	if err != nil {
		return err
	}
	if o.Kind == "move" {
		src, err := s.Backend(ctx, o.SrcSID)
		if err != nil {
			return err
		}
		if !keepSource {
			if err := removeSource(ctx, src, o); err != nil {
				return err
			}
		}
		if err := src.Remove(ctx, parentOf(o.stage())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := be.Remove(ctx, parentOf(o.stage())); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.forgetOperation(ctx, o)
}

// SweepStaging removes staging folders under .ncc/tmp of local storages that no file_operations row owns (a rollback
// that failed while the storage was down, or a crash before the row was written). Folders with a row belong to
// Recover and are never touched; folders younger than maxAge may be about to get their row and are kept.
func (s *Service) SweepStaging(ctx context.Context, maxAge time.Duration) error {
	rows, err := s.DB.Query(ctx, `SELECT id FROM storages WHERE kind = 'local'`)
	if err != nil {
		return err
	}
	var sids []int64
	for rows.Next() {
		var sid int64
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			return err
		}
		sids = append(sids, sid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	var errs []error
	for _, sid := range sids {
		errs = append(errs, s.sweepStaging(ctx, sid, maxAge))
	}
	return errors.Join(errs...)
}

func (s *Service) sweepStaging(ctx context.Context, sid int64, maxAge time.Duration) error {
	be, err := s.Backend(ctx, sid)
	if err != nil {
		return err
	}
	dirs, err := be.List(ctx, storage.Internal+"/tmp")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var stale []string
	for _, d := range dirs {
		if d.IsDir && time.Since(d.MTime) > maxAge {
			stale = append(stale, d.Name)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	rows, err := s.DB.Query(ctx, `SELECT id FROM file_operations`)
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		live[id] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	var errs []error
	for _, name := range stale {
		if live[name] {
			continue
		}
		if err := be.Remove(ctx, path.Join(storage.Internal, "tmp", name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Recover completes committed transfers and repairs byte/metadata transitions interrupted by a restart. An operation
// that fails keeps its row for the next start and does not stop the others.
func (s *Service) Recover(ctx context.Context) error {
	rows, err := s.DB.Query(ctx, `SELECT id, kind, file_id, src_storage_id, src_path, dst_storage_id, dst_path, actor_id, created_at, details
		FROM file_operations ORDER BY created_at, id`)
	if err != nil {
		return err
	}
	var pending []operation
	var errs []error
	for rows.Next() {
		var o operation
		var details string
		if err := rows.Scan(&o.ID, &o.Kind, &o.FileID, &o.SrcSID, &o.SrcPath, &o.DstSID, &o.DstPath, &o.ActorID, &o.CreatedAt, &details); err != nil {
			rows.Close()
			return err
		}
		if err := json.Unmarshal([]byte(details), &o.Details); err != nil {
			errs = append(errs, fmt.Errorf("operation %s: %w", o.ID, err))
			continue
		}
		pending = append(pending, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, o := range pending {
		if err := s.recoverOperation(ctx, o); err != nil {
			errs = append(errs, fmt.Errorf("recover %s %s: %w", o.Kind, o.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) recoverOperation(ctx context.Context, o operation) error {
	switch o.Kind {
	case "move", "copy":
		if o.Details.Phase != "committed" {
			return s.rollbackTransfer(ctx, o)
		}
		keep := false
		if o.Kind == "move" {
			var err error
			if keep, err = s.sourceReused(ctx, o); err != nil {
				return err
			}
			if keep {
				slog.Warn("interrupted move: the source path is in use again and is kept", "operation", o.ID, "storage", o.SrcSID, "path", o.SrcPath)
			}
		}
		return s.cleanupTransfer(ctx, o, keep)
	case "trash", "restore":
		be, err := s.Backend(ctx, o.DstSID)
		if err != nil {
			return err
		}
		_, err = be.Stat(ctx, o.SrcPath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		srcExists := err == nil
		moved, err := backendTree(ctx, be, o.DstPath)
		if errors.Is(err, fs.ErrNotExist) {
			if !srcExists {
				return fmt.Errorf("lost both paths: %w", err)
			}
			return s.forgetOperation(ctx, o)
		}
		if err != nil {
			return err
		}
		if o.Kind == "trash" {
			return s.recoverTrash(ctx, be, o, moved, srcExists)
		}
		return s.recoverRestore(ctx, be, o, moved, srcExists)
	}
	return fmt.Errorf("unknown operation %q", o.Kind)
}

// recoverTrash finishes a trash whose bytes, moved, are in the trash folder. A local rename is one step, so a source
// that still exists there is a newer item. On S3 it can also be the rest of an unfinished copy and delete.
func (s *Service) recoverTrash(ctx context.Context, be storage.Backend, o operation, moved tree, srcExists bool) error {
	_, local := be.(*storage.Local)
	if srcExists && !local && fingerprint(moved) != o.Details.Fingerprint { // the copy stopped halfway
		if err := be.Remove(ctx, o.DstPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return s.forgetOperation(ctx, o)
	}
	cur, err := row(ctx, s.DB, o.SrcSID, o.SrcPath)
	if err != nil && !errors.Is(err, ErrNotExist) {
		return err
	}
	old := o.Details.Old // nil in operations from before it was recorded
	if cur == nil || cur.ID != o.FileID || srcExists && (local || old == nil || cur.ETag != old.ETag) {
		slog.Warn("interrupted delete: the item is indexed again in the trash", "operation", o.ID, "storage", o.SrcSID, "path", o.SrcPath, "source_kept", srcExists)
		return s.trashUnlisted(ctx, o, moved)
	}
	if srcExists {
		if err := be.Remove(ctx, o.SrcPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return s.finishTrash(ctx, o)
}

// recoverRestore finishes a restore whose target path holds moved. srcExists says the bytes are still in the trash too.
func (s *Service) recoverRestore(ctx context.Context, be storage.Backend, o operation, moved tree, srcExists bool) error {
	if _, err := s.parentDir(ctx, o.DstSID, o.DstPath); err != nil { // before the lookup: it may index the target
		return err
	}
	cur, err := row(ctx, s.DB, o.DstSID, o.DstPath)
	if err != nil && !errors.Is(err, ErrNotExist) {
		return err
	}
	same := fingerprint(moved) == o.Details.Fingerprint
	if srcExists {
		if _, local := be.(*storage.Local); local || cur != nil {
			return s.forgetOperation(ctx, o) // the target is another item, or already visible; the trash is whole
		}
		// S3: finish or undo the copy.
		stale := o.SrcPath
		if !same {
			stale = o.DstPath
		}
		if err := be.Remove(ctx, stale); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if !same {
			return s.forgetOperation(ctx, o)
		}
		return s.finishRestore(ctx, o)
	}
	t, err := s.TrashItem(ctx, o.Details.TrashID)
	if errors.Is(err, ErrNotExist) {
		return s.forgetOperation(ctx, o) // purged meanwhile; the restored bytes stay as a new item
	}
	if err != nil {
		return err
	}
	if cur == nil {
		return s.finishRestore(ctx, o)
	}
	if same {
		lo, hi := subtree(o.DstPath)
		const inTree = ` JOIN filecache f ON f.id = x.file_id WHERE f.storage_id = ? AND (f.path = ? OR (f.path >= ? AND f.path < ?)))`
		var used bool
		if err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM shares x`+inTree+` OR EXISTS(SELECT 1 FROM versions x`+inTree,
			o.DstSID, o.DstPath, lo, hi, o.DstSID, o.DstPath, lo, hi).Scan(&used); err != nil {
			return err
		}
		if !used {
			return s.finishRestore(ctx, o)
		}
	}
	slog.Warn("interrupted restore: the restored item has changed and keeps its new index entry", "operation", o.ID, "storage", o.DstSID, "path", o.DstPath)
	if !t.IsDir && !cur.IsDir { // the old version history still belongs to this file
		if _, err := s.DB.Exec(ctx, `UPDATE versions SET file_id = ? WHERE file_id = ?`, cur.ID, t.RootFileID); err != nil {
			return err
		}
	}
	if err := s.PurgeTrash(ctx, *t); err != nil {
		return err
	}
	return s.forgetOperation(ctx, o)
}

// Prune removes expired history in rounds of pruneBatch items (each round walks on by id, so an item that always
// fails does not block newer ones), at most pruneRounds rounds per kind per call. The rest waits for the next call:
// a big backlog is cleared over several hourly runs instead of holding storage locks for a long time.
// shortcut: the caps are fixed; make them config if a store has millions of expired items.
var pruneBatch, pruneRounds = 500, 20

// Prune permanently removes expired history. Nonpositive ages disable that class of retention. One failing item does
// not stop the others; the errors are returned together (see pruneEach).
func (s *Service) Prune(ctx context.Context, versionAge, trashAge time.Duration) error {
	var errs []error
	if versionAge > 0 {
		errs = append(errs, s.pruneEach(ctx, s.expiredVersions(time.Now().Add(-versionAge).Unix())))
	}
	if trashAge > 0 {
		errs = append(errs, s.pruneEach(ctx, s.expiredTrash(time.Now().Add(-trashAge).Unix())))
	}
	return errors.Join(errs...)
}

// pruneItem is one expired thing and how to remove it.
type pruneItem struct {
	id     int64
	remove func() error
}

// pruneEach removes batches of items: load(after) returns up to pruneBatch items with id > after, in id order.
// A failing item does not stop the walk, so newer items are still reached. A round in which every item failed means
// the backend is down: stop there instead of waiting on a timeout per item. The error names the first 3 failures and
// counts the rest, so one bad hour is one short log line.
func (s *Service) pruneEach(ctx context.Context, load func(ctx context.Context, after int64) ([]pruneItem, error)) error {
	var errs []error
	failed := 0
	fail := func(err error) {
		if failed++; failed <= 3 {
			errs = append(errs, err)
		}
	}
	for round, last := 0, int64(0); round < pruneRounds && ctx.Err() == nil; round++ {
		batch, err := load(ctx, last)
		if err != nil {
			fail(err)
			break
		}
		roundFailed := 0
		for _, it := range batch {
			last = it.id
			if err := it.remove(); err != nil {
				roundFailed++
				fail(err)
			}
			if ctx.Err() != nil {
				break
			}
		}
		if len(batch) < pruneBatch || roundFailed == len(batch) {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		fail(err)
	}
	if failed > 3 {
		errs = append(errs, fmt.Errorf("... and %d more failures", failed-3))
	}
	return errors.Join(errs...)
}

func (s *Service) expiredVersions(before int64) func(context.Context, int64) ([]pruneItem, error) {
	return func(ctx context.Context, after int64) ([]pruneItem, error) {
		rows, err := s.DB.Query(ctx, `SELECT id, file_id, storage_id, blob_path, size, mtime, checksum, created_at FROM versions WHERE created_at < ? AND id > ? ORDER BY id LIMIT ?`, before, after, pruneBatch)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []pruneItem
		for rows.Next() {
			var v Version
			if err := rows.Scan(&v.ID, &v.FileID, &v.StorageID, &v.BlobPath, &v.Size, &v.MTime, &v.Checksum, &v.CreatedAt); err != nil {
				return nil, err
			}
			out = append(out, pruneItem{v.ID, func() error {
				return s.underLock(ctx, v.StorageID, func() error { return s.removeVersion(ctx, v) })
			}})
		}
		return out, rows.Err()
	}
}

func (s *Service) expiredTrash(before int64) func(context.Context, int64) ([]pruneItem, error) {
	return func(ctx context.Context, after int64) ([]pruneItem, error) {
		rows, err := s.DB.Query(ctx, `SELECT `+trashCols+` FROM trash WHERE deleted_at < ? AND id > ? ORDER BY id LIMIT ?`, before, after, pruneBatch)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []pruneItem
		for rows.Next() {
			tp, err := scanTrash(rows)
			if err != nil {
				return nil, err
			}
			t := *tp
			out = append(out, pruneItem{t.ID, func() error {
				return s.underLock(ctx, t.StorageID, func() error { return s.PurgeTrash(ctx, t) })
			}})
		}
		return out, rows.Err()
	}
}

// underLock runs fn holding the storage's lock when the VFS has set one.
func (s *Service) underLock(ctx context.Context, sid int64, fn func() error) error {
	if s.Lock == nil {
		return fn()
	}
	unlock, err := s.Lock(ctx, sid)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

// PurgeTrash permanently removes one trash item: its blobs, versions and cache rows. Authorization belongs to the caller's VFS.
func (s *Service) PurgeTrash(ctx context.Context, t TrashEntry) error {
	be, err := s.Backend(ctx, t.StorageID)
	if err != nil {
		return err
	}
	if err := be.Remove(ctx, t.BlobPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	lo, hi := subtree(t.BlobPath)
	vr, err := s.DB.Query(ctx, `SELECT versions.id, versions.file_id, versions.storage_id, versions.blob_path, versions.size, versions.mtime, versions.checksum, versions.created_at
		FROM versions JOIN filecache ON versions.file_id = filecache.id WHERE filecache.storage_id = ? AND (filecache.path = ? OR (filecache.path >= ? AND filecache.path < ?))`, t.StorageID, t.BlobPath, lo, hi)
	if err != nil {
		return err
	}
	var versions []Version
	for vr.Next() {
		var v Version
		if err := vr.Scan(&v.ID, &v.FileID, &v.StorageID, &v.BlobPath, &v.Size, &v.MTime, &v.Checksum, &v.CreatedAt); err != nil {
			vr.Close()
			return err
		}
		versions = append(versions, v)
	}
	if err := vr.Err(); err != nil {
		vr.Close()
		return err
	}
	vr.Close()
	for _, v := range versions {
		if err := s.removeVersion(ctx, v); err != nil {
			return err
		}
	}
	if err := s.DB.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM trash WHERE id = ?`, t.ID); err != nil {
			return err
		}
		return deleteTree(ctx, tx, t.StorageID, t.BlobPath)
	}); err != nil {
		return err
	}
	return nil
}
