package files

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"time"

	"ncclone/internal/storage"
)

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
		if time.Since(d.MTime) > maxAge { // also plain files: what a stopped upload left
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
	if err := s.settleTiered(ctx, o); err != nil {
		return err
	}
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
				slog.WarnContext(ctx, "interrupted move: the source path is in use again and is kept", "operation", o.ID, "storage", o.SrcSID, "path", o.SrcPath)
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
				return s.forgetGone(ctx, be, o, fmt.Errorf("lost both paths: %w", err))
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

// forgetGone drops a trash or restore row whose two paths are both missing, but only when nothing can bring the item
// back: the storage is there, and neither the index nor the trash nor a tier record knows the file or the paths. Else it
// returns lost and the row stays, as the bytes may be on a disk that is not mounted or the index still promises them.
func (s *Service) forgetGone(ctx context.Context, be storage.Backend, o operation, lost error) error {
	// The trash folder is made before every trash, so without it the disk is not the one that was used.
	// Raw: rows of moved files must not make that folder look present.
	if i, err := Raw(be).Stat(ctx, storage.Internal+"/trash"); err != nil || !i.IsDir {
		return lost
	}
	if _, err := be.Stat(ctx, o.DstPath); !errors.Is(err, fs.ErrNotExist) {
		return lost // only something below it is missing
	}
	srcLo, srcHi := subtree(o.SrcPath)
	dstLo, dstHi := subtree(o.DstPath)
	var known bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM filecache WHERE id = ? OR (storage_id = ? AND path IN (?, ?)))
		OR EXISTS(SELECT 1 FROM trash WHERE root_file_id = ? OR blob_path IN (?, ?))
		OR EXISTS(SELECT 1 FROM slm_tiered WHERE (`+tieredUnder+`) OR (`+tieredUnder+`))`,
		o.FileID, o.DstSID, o.SrcPath, o.DstPath, o.FileID, o.SrcPath, o.DstPath,
		o.DstSID, o.SrcPath, srcLo, srcHi, o.DstSID, o.DstPath, dstLo, dstHi).Scan(&known); err != nil {
		return errors.Join(lost, err)
	}
	if known {
		return lost
	}
	if err := s.forgetOperation(ctx, o); err != nil {
		return errors.Join(lost, err)
	}
	p := o.SrcPath // the path the user knows
	if o.Kind == "restore" {
		p = o.DstPath
	}
	slog.WarnContext(ctx, "interrupted delete or restore: the item is gone and nothing refers to it, the journal entry is dropped", "operation", o.ID, "storage", o.DstSID, "path", p)
	return nil
}

// recoverTrash finishes a trash whose bytes, moved, are in the trash folder. A local rename is one step, so a source
// that still exists there is a newer item. On S3 it can also be the rest of an unfinished copy and delete.
func (s *Service) recoverTrash(ctx context.Context, be storage.Backend, o operation, moved tree, srcExists bool) error {
	local := isLocal(be)
	if srcExists && !local && fingerprint(moved) != o.Details.Fingerprint { // the copy stopped halfway
		if err := sourceWhole(ctx, be, o); err != nil {
			return err
		}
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
		slog.WarnContext(ctx, "interrupted delete: the item is indexed again in the trash", "operation", o.ID, "storage", o.SrcSID, "path", o.SrcPath, "source_kept", srcExists)
		return s.trashUnlisted(ctx, o, moved)
	}
	if srcExists {
		if err := be.Remove(ctx, o.SrcPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return s.finishTrash(ctx, o)
}

// sourceWhole allows the removal of a partial destination: never delete a copy unless the other one is complete.
func sourceWhole(ctx context.Context, be storage.Backend, o operation) error {
	src, err := backendTree(ctx, be, o.SrcPath)
	if err != nil {
		return err
	}
	if fingerprint(src) != o.Details.Fingerprint {
		return bothIncomplete(o)
	}
	return nil
}

func bothIncomplete(o operation) error {
	return fmt.Errorf("%q and %q are both incomplete or changed; both are kept", o.SrcPath, o.DstPath)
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
		if isLocal(be) || cur != nil {
			return s.forgetOperation(ctx, o) // the target is another item, or already visible; the trash is whole
		}
		// S3: finish or undo the copy.
		stale := o.SrcPath
		if !same {
			if err := sourceWhole(ctx, be, o); err != nil {
				return err
			}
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
	slog.WarnContext(ctx, "interrupted restore: the restored item has changed and keeps its new index entry", "operation", o.ID, "storage", o.DstSID, "path", o.DstPath)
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
