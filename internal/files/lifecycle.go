package files

import (
	"context"
	"errors"
	"fmt"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"io/fs"
	"log/slog"
	"path"
	"strings"
	"syscall"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/storage"
)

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
// the rename (a writer that skips the locks is caught here). The move is journaled; a later failure undoes or finishes it.
func (s *Service) renameInStorage(ctx context.Context, be storage.Backend, src *Entry, dst string, t tree) (*Entry, bool, error) {
	o := operation{ID: randHex(16), Kind: "move", FileID: src.ID, SrcSID: src.StorageID, SrcPath: src.Path,
		DstSID: src.StorageID, DstPath: dst, Details: operationDetails{Phase: "rename", Fingerprint: fingerprint(t)}}
	end, err := s.startOperation(ctx, &o)
	if err != nil {
		return nil, false, err
	}
	defer end()
	if err := be.Rename(ctx, src.Path, dst); err != nil {
		if errors.Is(err, syscall.EXDEV) { // a disk mounted inside the storage: the caller copies instead
			return nil, false, errors.Join(errCrossDevice, s.forgetOperation(context.WithoutCancel(ctx), o))
		}
		if errors.Is(err, storage.ErrSourceLeft) {
			return s.finishRename(ctx, be, src, o, t, err)
		}
		return s.repairRename(ctx, src, o, err) // an S3 rename can stop halfway
	}
	staged, err := verifyTree(ctx, be, dst, o.Details.Fingerprint)
	if err == nil {
		c := o // a commit that fails must not leave o marked as committed, which the repair would trust
		// A local rename keeps the time, so another one is a change that a listing must notice.
		if _, local := be.(*storage.Local); !local {
			c.before, c.after = t, staged
		}
		err = s.commitTransfer(ctx, &c, staged)
	}
	if err != nil {
		if undo := be.Rename(context.WithoutCancel(ctx), dst, src.Path); undo != nil {
			return s.repairRename(ctx, src, o, errors.Join(err, undo))
		}
		return nil, false, errors.Join(err, s.forgetOperation(context.WithoutCancel(ctx), o))
	}
	s.changed(src.StorageID, dst, src.IsDir)
	// The move is committed: a leftover journal row is cleaned up at the next start, so it is logged, not reported.
	if err := s.forgetOperation(ctx, o); err != nil {
		slog.Warn("move journal not cleared", "op", o.ID, "err", err)
	}
	e, err := s.Get(ctx, src.StorageID, dst)
	return e, true, err
}

// finishRename commits a rename that copied everything but left some of the source. The index must point to the copy
// before a listing sees the half source and drops the history of the files that are gone there.
func (s *Service) finishRename(ctx context.Context, be storage.Backend, src *Entry, o operation, t tree, cause error) (*Entry, bool, error) {
	ctx = context.WithoutCancel(ctx)
	staged, err := verifyTree(ctx, be, o.DstPath, o.Details.Fingerprint)
	if errors.Is(err, ErrInvalid) || errors.Is(err, fs.ErrNotExist) {
		return s.repairRename(ctx, src, o, errors.Join(cause, err))
	}
	if err != nil {
		staged = t // the storage does not answer, but it copied every object
	}
	c := o // as in renameInStorage
	c.before, c.after = t, staged
	if err := s.commitTransfer(ctx, &c, staged); err != nil {
		return s.repairRename(ctx, src, o, errors.Join(cause, err))
	}
	s.changed(o.DstSID, o.DstPath, src.IsDir)
	if err := s.cleanupTransfer(ctx, c, false); err != nil { // the next start cleans up: the row is committed
		slog.WarnContext(ctx, "moved, but the source is not removed yet", "op", o.ID, "path", o.SrcPath, "err", errors.Join(cause, err))
	}
	e, err := s.Get(ctx, o.DstSID, o.DstPath)
	return e, true, err
}

// repairRename settles a failed rename now, as a restart would, and reports success when that finished the move.
func (s *Service) repairRename(ctx context.Context, src *Entry, o operation, cause error) (*Entry, bool, error) {
	ctx = context.WithoutCancel(ctx)
	rerr := s.recoverOperation(ctx, o)
	e, err := row(ctx, s.DB, o.DstSID, o.DstPath)
	if err != nil || e.ID != src.ID {
		return nil, false, errors.Join(cause, rerr)
	}
	slog.WarnContext(ctx, "move finished after a failure", "op", o.ID, "err", errors.Join(cause, rerr))
	s.changed(o.DstSID, o.DstPath, src.IsDir)
	return e, true, nil
}

func (s *Service) MoveTo(ctx context.Context, src *Entry, dstSID int64, dst string, overwrite bool) (*Entry, bool, error) {
	return s.transfer(ctx, src, dstSID, dst, overwrite, true, nil)
}

func (s *Service) CopyTo(ctx context.Context, src *Entry, dstSID int64, dst string, overwrite bool) (*Entry, bool, error) {
	return s.transfer(ctx, src, dstSID, dst, overwrite, false, nil)
}

// ImportHome publishes a private copy and the account change in the same transaction.
// The disabled source retains its own file IDs so its shares never follow the import.
func (s *Service) ImportHome(ctx context.Context, root *Entry, dstSID int64, folder string, finish func(*db.Tx, int64) error) error {
	if root.Path != "" || !root.IsDir || root.StorageID == dstSID || strings.Contains(folder, "/") || finish == nil {
		return ErrInvalid
	}
	_, _, err := s.transfer(ctx, root, dstSID, folder, false, false, finish)
	return err
}

func (s *Service) transfer(ctx context.Context, src *Entry, dstSID int64, dst string, overwrite, move bool, finish func(*db.Tx, int64) error) (e *Entry, created bool, err error) {
	ctx, span := otel.Tracer("kaliumstorage/files").Start(ctx, "files.transfer", trace.WithAttributes(attribute.Bool("move", move)))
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
	// A move deletes its source, and names and sizes do not show a same-size edit: its row's ETag does.
	var indexed *Entry
	if move {
		if indexed, err = row(ctx, s.DB, src.StorageID, src.Path); err != nil {
			return nil, false, err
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
	end, err := s.startOperation(ctx, &o)
	if err != nil {
		return nil, false, err
	}
	defer end()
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
	// The original of a move is deleted, so a copy on a local disk is read back; an S3 write that reports no error is trusted.
	if _, local := dstBE.(*storage.Local); local && err == nil && move {
		err = s.verifyMoved(ctx, srcBE, dstBE, o, staged)
	}
	if gate.Acquire != nil {
		if aerr := gate.Acquire(ctx); aerr != nil {
			return nil, false, errors.Join(err, aerr, s.rollbackOp(context.WithoutCancel(ctx), o, false))
		}
		if err == nil {
			err = s.unchangedSince(ctx, srcBE, src, indexed, dstSID, dst, old, o.Details.Fingerprint)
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
	if o.readTimes(ctx, dstBE, t) { // the rename above copied once more
		staged = o.after // a copy is indexed with these times
	}
	if err := s.commitTransferWith(ctx, &o, staged, finish); err != nil {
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

// verifyMoved compares the content of every staged file with its original, which verifyTree does not.
func (s *Service) verifyMoved(ctx context.Context, srcBE, dstBE storage.Backend, o operation, staged tree) error {
	lo, hi := subtree(o.SrcPath)
	rows, err := s.DB.Query(ctx, `SELECT path, sha256 FROM filecache WHERE storage_id = ? AND sha256 <> ''
		AND (path = ? OR (path >= ? AND path < ?))`, o.SrcSID, o.SrcPath, lo, hi)
	if err != nil {
		return err
	}
	defer rows.Close()
	recorded := map[string]string{}
	for rows.Next() {
		var p, sum string
		if err := rows.Scan(&p, &sum); err != nil {
			return err
		}
		recorded[p] = sum
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close() // the files take long to read: do not hold a database connection meanwhile
	check := func(sp, cp string) error {
		got, err := sha256File(ctx, dstBE, cp)
		if err != nil {
			return err
		}
		want := recorded[sp]
		if got == want {
			return nil
		}
		original, err := sha256File(ctx, srcBE, sp)
		if err != nil {
			return err
		}
		if got != original {
			return &Reason{ErrInvalid, "the copy of " + path.Base(sp) + " does not match the original; the original was kept"}
		}
		if want != "" {
			slog.WarnContext(ctx, "moved file no longer matches its recorded hash: it was damaged or changed before the move",
				"storage", o.SrcSID, "path", sp)
		}
		return nil
	}
	g := storage.NewGroup(ctx)
	var visit func(tree, string)
	visit = func(n tree, rel string) {
		if n.info.IsDir {
			for _, k := range n.kids {
				if g.Failed() {
					return
				}
				visit(k, path.Join(rel, k.info.Name))
			}
			return
		}
		sp, cp := path.Join(o.SrcPath, rel), path.Join(o.stage(), rel)
		if n.size <= storage.SmallFile {
			g.Go(func() error { return check(sp, cp) })
		} else {
			g.Record(check(sp, cp))
		}
	}
	visit(staged, "")
	return g.Wait()
}

// unchangedSince checks, once the lock is back, that neither the source nor the destination was touched during the copy.
func (s *Service) unchangedSince(ctx context.Context, srcBE storage.Backend, src, indexed *Entry, dstSID int64, dst string, old *Entry, fp string) error {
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
	changed := fingerprint(t) != fp
	if indexed != nil {
		now, err := row(ctx, s.DB, src.StorageID, src.Path)
		if err != nil && !errors.Is(err, ErrNotExist) {
			return err
		}
		changed = changed || now == nil || now.ID != indexed.ID || now.ETag != indexed.ETag
	}
	if changed {
		return &Reason{ErrInvalid, "the source changed during the copy; try again"}
	}
	return nil
}

func (s *Service) commitTransfer(ctx context.Context, o *operation, staged tree) error {
	return s.commitTransferWith(ctx, o, staged, nil)
}

func (s *Service) commitTransferWith(ctx context.Context, o *operation, staged tree, finish func(*db.Tx, int64) error) error {
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		// Two moves between the same storages in opposite directions would otherwise update the rows in opposite
		// orders and deadlock. Take the storage locks in id order, as every writer does.
		sids := []int64{o.DstSID}
		if (o.Kind == "move" || finish != nil) && o.SrcSID != o.DstSID {
			sids = []int64{min(o.DstSID, o.SrcSID), max(o.DstSID, o.SrcSID)}
		}
		for _, sid := range sids {
			if err := tx.Lock(ctx, sid); err != nil {
				return err
			}
		}
		if finish != nil {
			if err := finish(tx, staged.size); err != nil {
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
			if err := keepTimes(ctx, tx, o.DstSID, o.DstPath, o.before, o.after); err != nil {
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

// rollbackTransfer undoes a transfer that was not committed, or finishes a rename that cannot be undone. An undo that
// failed while the server ran leaves its row, and users may have saved to DstPath since: then that entry is kept, and
// the item the transfer had set aside returns under a new name.
func (s *Service) rollbackTransfer(ctx context.Context, o operation) error {
	old := o.Details.Old
	if o.Kind == "move" && o.SrcSID == o.DstSID && old == nil {
		be, err := s.Backend(ctx, o.SrcSID)
		if err != nil {
			return err
		}
		if _, err := be.Stat(ctx, o.SrcPath); errors.Is(err, fs.ErrNotExist) {
			staged, err := verifyTree(ctx, be, o.DstPath, o.Details.Fingerprint)
			if err != nil {
				return err
			}
			if err := s.verifyRenameHashes(ctx, be, o); err != nil {
				return err
			}
			if err := s.commitTransfer(ctx, &o, staged); err != nil {
				return err
			}
			s.changed(o.DstSID, o.DstPath, staged.info.IsDir)
			// The rename already removed the source. Never delete a replacement during cleanup.
			return s.cleanupTransfer(ctx, o, true)
		} else if err != nil {
			return err
		}
		if _, err := row(ctx, s.DB, o.DstSID, o.DstPath); errors.Is(err, ErrNotExist) {
			return s.settleHalfRename(ctx, be, o)
		} else if err != nil {
			return err
		}
	}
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

// settleHalfRename handles a rename whose source is still there and whose destination is not indexed. On S3 a rename
// is a copy and then a delete, so either side can be incomplete.
func (s *Service) settleHalfRename(ctx context.Context, be storage.Backend, o operation) error {
	src, err := backendTree(ctx, be, o.SrcPath)
	if err != nil {
		return err
	}
	_, local := be.(*storage.Local)
	if fingerprint(src) == o.Details.Fingerprint {
		if local && o.Details.Phase == "rename" { // one step that never ran: what is at the destination is not ours
			return s.forgetOperation(ctx, o)
		}
		return s.rollbackOp(ctx, o, true)
	}
	dst, err := backendTree(ctx, be, o.DstPath)
	if errors.Is(err, fs.ErrNotExist) { // no copy to finish from or to remove
		return s.rollbackOp(ctx, o, false)
	}
	if err != nil {
		return err
	}
	if fingerprint(dst) != o.Details.Fingerprint {
		return bothIncomplete(o)
	}
	if err := s.verifyRenameHashes(ctx, be, o); err != nil {
		return err
	}
	keep := local
	if !keep {
		rest, err := restOfMove(ctx, be, o.SrcPath, src, be, o.DstPath)
		if err != nil {
			return err
		}
		keep = !rest
	}
	if err := s.commitTransfer(ctx, &o, dst); err != nil {
		return err
	}
	s.changed(o.DstSID, o.DstPath, dst.info.IsDir)
	if keep {
		slog.WarnContext(ctx, "interrupted move: the source holds other data and is kept", "operation", o.ID, "storage", o.SrcSID, "path", o.SrcPath)
	}
	return s.cleanupTransfer(ctx, o, keep)
}

// restOfMove reports whether everything in left, the tree at sp, is also at dp with the same type, size and content:
// only what a move had not deleted yet. It compares no dates, which would need two clocks that agree.
func restOfMove(ctx context.Context, from storage.Backend, sp string, left tree, to storage.Backend, dp string) (bool, error) {
	i, err := to.Stat(ctx, dp)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil || i.IsDir != left.info.IsDir {
		return false, err
	}
	if !i.IsDir {
		if i.Size != left.size {
			return false, nil
		}
		a, err := sha256File(ctx, from, sp)
		if err != nil {
			return false, err
		}
		b, err := sha256File(ctx, to, dp)
		return err == nil && a == b, err
	}
	for _, k := range left.kids {
		ok, err := restOfMove(ctx, from, path.Join(sp, k.info.Name), k, to, path.Join(dp, k.info.Name))
		if !ok || err != nil {
			return false, err
		}
	}
	return true, nil
}

// Only recovery reads file contents. Older rows without a digest still use the tree check.
func (s *Service) verifyRenameHashes(ctx context.Context, be storage.Backend, o operation) error {
	src, err := row(ctx, s.DB, o.SrcSID, o.SrcPath)
	if err != nil {
		return err
	}
	if src.ID != o.FileID {
		return fmt.Errorf("rename source identity changed: %w", ErrInvalid)
	}
	lo, hi := subtree(o.SrcPath)
	rows, err := s.DB.Query(ctx, `SELECT path, sha256 FROM filecache WHERE storage_id = ? AND sha256 <> ''
		AND (path = ? OR (path >= ? AND path < ?))`, o.SrcSID, o.SrcPath, lo, hi)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p, want string
		if err := rows.Scan(&p, &want); err != nil {
			return err
		}
		got, err := sha256File(ctx, be, o.DstPath+strings.TrimPrefix(p, o.SrcPath))
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("renamed file differs from recorded SHA-256: %w", ErrInvalid)
		}
	}
	return rows.Err()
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
// The move took its index rows away, so a row there was saved or listed since. A tree that differs from the fingerprint
// but holds only copies of what is at DstPath is still the leftover.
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
	if err != nil || fingerprint(t) == o.Details.Fingerprint {
		return false, err
	}
	dst, err := s.Backend(ctx, o.DstSID)
	if err != nil {
		return false, err
	}
	rest, err := restOfMove(ctx, be, o.SrcPath, t, dst, o.DstPath)
	return err == nil && !rest, err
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

// SweepStaging removes files and folders under the internal tmp folder of local storages that no file_operations row owns (a rollback
// that failed while the storage was down, a crash before the row was written, or a crash during an upload). Folders
// with a row belong to Recover and are never touched; anything younger than maxAge may still be in use and is kept.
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
