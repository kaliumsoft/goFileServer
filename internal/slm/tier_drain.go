package slm

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/storage"
)

type TierDrain struct {
	ID, PolicyID, PolicyRevision     int64
	SourceStorageID, TargetStorageID int64
	TargetPrefix, State, LastError   string
	MovedObjects, MovedBytes         int64
	TotalObjects, TotalBytes         int64
	RemainingObjects, RemainingBytes int64
}

type TierDrainPreview struct {
	PolicyID, PolicyRevision         int64
	SourceStorageID, TargetStorageID int64
	Objects, Bytes                   int64
}

func tierDrainRoute(p Policy, sourceID, targetID int64) (string, error) {
	if p.Action != "tier" || p.SourceScope != "storage" || p.StorageID <= 0 || p.Glob != "" || p.PathPrefix != "" {
		return "", errors.New("drains require an unfiltered whole-storage tier policy")
	}
	from := -1
	for i, dst := range p.Destinations {
		if dst.StorageID == sourceID {
			from = i
			break
		}
	}
	if from < 0 {
		return "", errors.New("storage is not a tier destination")
	}
	if targetID == 0 {
		if from != 0 {
			return "", errors.New("only the first destination can drain to the source")
		}
		return "", nil
	}
	for i, dst := range p.Destinations {
		if dst.StorageID == targetID {
			if i != from-1 && i != from+1 {
				return "", errors.New("choose an adjacent tier")
			}
			return dst.Prefix, nil
		}
	}
	return "", errors.New("choose an adjacent tier")
}

func PreviewTierDrain(ctx context.Context, d *db.DB, policyID, sourceID, targetID int64) (TierDrainPreview, error) {
	p, err := LoadPolicy(ctx, d, policyID)
	if err != nil {
		return TierDrainPreview{}, err
	}
	if _, err := tierDrainRoute(p, sourceID, targetID); err != nil {
		return TierDrainPreview{}, err
	}
	var preview TierDrainPreview
	preview.PolicyID, preview.PolicyRevision = p.ID, p.Revision
	preview.SourceStorageID, preview.TargetStorageID = sourceID, targetID
	err = d.QueryRow(ctx, `SELECT COUNT(*),CAST(COALESCE(SUM(g.size),0) AS BIGINT) FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.storage_id=? AND c.role='tier' AND c.state='verified' AND EXISTS(SELECT 1 FROM slm_jobs j WHERE j.generation_id=c.generation_id AND j.action='tier' AND j.policy_id=?)`, sourceID, policyID).Scan(&preview.Objects, &preview.Bytes)
	return preview, err
}

// StartTierDrain starts a durable move to an adjacent level. targetID zero means the source storage.
func StartTierDrain(ctx context.Context, d *db.DB, policyID, sourceID, targetID int64) (TierDrain, error) {
	return startTierDrain(ctx, d, policyID, sourceID, targetID, 0)
}

func StartTierDrainAtRevision(ctx context.Context, d *db.DB, policyID, sourceID, targetID, revision int64) (TierDrain, error) {
	return startTierDrain(ctx, d, policyID, sourceID, targetID, revision)
}

func startTierDrain(ctx context.Context, d *db.DB, policyID, sourceID, targetID, expectedRevision int64) (TierDrain, error) {
	p, err := LoadPolicy(ctx, d, policyID)
	if err != nil {
		return TierDrain{}, err
	}
	prefix, err := tierDrainRoute(p, sourceID, targetID)
	if err != nil {
		return TierDrain{}, err
	}
	if expectedRevision != 0 && p.Revision != expectedRevision {
		return TierDrain{}, errors.New("policy changed after drain preview")
	}
	var drain TierDrain
	err = d.InTx(ctx, func(tx *db.Tx) error {
		var revision int64
		if err := tx.QueryRow(ctx, `SELECT revision FROM slm_policies WHERE id=?`, policyID).Scan(&revision); err != nil {
			return err
		}
		if revision != p.Revision {
			return errors.New("policy changed before drain started")
		}
		// A drain that an edit of the policy stopped gives way to this one.
		if _, err := tx.Exec(ctx, `UPDATE slm_tier_drains SET state='done' WHERE policy_id=? AND state='blocked' AND policy_revision<>?`, policyID, revision); err != nil {
			return err
		}
		var active int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM slm_tier_drains WHERE policy_id=? AND state IN ('running','blocked')`, policyID).Scan(&active); err != nil {
			return err
		}
		if active != 0 {
			return errors.New("a tier drain is already active")
		}
		var totalObjects, totalBytes int64
		if err := tx.QueryRow(ctx, `SELECT COUNT(*),CAST(COALESCE(SUM(g.size),0) AS BIGINT) FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
			WHERE c.storage_id=? AND c.role='tier' AND c.state='verified' AND EXISTS(SELECT 1 FROM slm_jobs j WHERE j.generation_id=c.generation_id AND j.action='tier' AND j.policy_id=?)`, sourceID, policyID).Scan(&totalObjects, &totalBytes); err != nil {
			return err
		}
		now := time.Now().Unix()
		return tx.QueryRow(ctx, `INSERT INTO slm_tier_drains(policy_id,source_storage_id,target_storage_id,target_prefix,policy_revision,total_objects,total_bytes,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?) RETURNING id,source_storage_id,target_storage_id,target_prefix,state,moved_objects,moved_bytes,last_error,total_objects,total_bytes`, policyID, sourceID, targetID, prefix, p.Revision, totalObjects, totalBytes, now, now).
			Scan(&drain.ID, &drain.SourceStorageID, &drain.TargetStorageID, &drain.TargetPrefix, &drain.State, &drain.MovedObjects, &drain.MovedBytes, &drain.LastError, &drain.TotalObjects, &drain.TotalBytes)
	})
	if err != nil {
		return TierDrain{}, err
	}
	if _, err := d.Exec(ctx, `UPDATE slm_jobs SET state='failed',finished_at=?,last_error='tier destination draining' WHERE policy_id=? AND action='tier' AND destination_id=? AND state='pending'`, time.Now().Unix(), policyID, sourceID); err != nil {
		return TierDrain{}, err
	}
	drain.PolicyID = policyID
	return drain, nil
}

func RetryTierDrain(ctx context.Context, d *db.DB, id int64) error {
	var v TierDrain
	if err := d.QueryRow(ctx, `SELECT policy_id,source_storage_id,target_storage_id,target_prefix FROM slm_tier_drains WHERE id=? AND state='blocked'`, id).Scan(&v.PolicyID, &v.SourceStorageID, &v.TargetStorageID, &v.TargetPrefix); err != nil {
		return err
	}
	p, err := LoadPolicy(ctx, d, v.PolicyID)
	if err != nil {
		return err
	}
	// Other edits of the policy do not matter to a drain.
	if prefix, err := tierDrainRoute(p, v.SourceStorageID, v.TargetStorageID); err != nil || prefix != v.TargetPrefix {
		return errors.Join(errors.New("policy changed during drain; create a new drain after reviewing the route"), err)
	}
	_, err = d.Exec(ctx, `UPDATE slm_tier_drains SET state='running',policy_revision=?,last_error='',updated_at=? WHERE id=? AND state='blocked'`, p.Revision, time.Now().Unix(), id)
	return err
}

func ListTierDrains(ctx context.Context, d *db.DB) (map[int64]TierDrain, error) {
	rows, err := d.Query(ctx, `SELECT id,policy_id,source_storage_id,target_storage_id,target_prefix,state,moved_objects,moved_bytes,total_objects,total_bytes,last_error,policy_revision
		FROM slm_tier_drains WHERE id IN (SELECT MAX(id) FROM slm_tier_drains GROUP BY policy_id)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]TierDrain)
	for rows.Next() {
		var v TierDrain
		if err := rows.Scan(&v.ID, &v.PolicyID, &v.SourceStorageID, &v.TargetStorageID, &v.TargetPrefix, &v.State, &v.MovedObjects, &v.MovedBytes, &v.TotalObjects, &v.TotalBytes, &v.LastError, &v.PolicyRevision); err != nil {
			return nil, err
		}
		v.RemainingObjects = max(v.TotalObjects-v.MovedObjects, 0)
		v.RemainingBytes = max(v.TotalBytes-v.MovedBytes, 0)
		out[v.PolicyID] = v
	}
	return out, rows.Err()
}

func loadTierDrain(ctx context.Context, d *db.DB, policyID int64) (*TierDrain, error) {
	var v TierDrain
	err := d.QueryRow(ctx, `SELECT id,policy_id,policy_revision,source_storage_id,target_storage_id,target_prefix,state,moved_objects,moved_bytes,total_objects,total_bytes,last_error FROM slm_tier_drains WHERE policy_id=? ORDER BY id DESC LIMIT 1`, policyID).
		Scan(&v.ID, &v.PolicyID, &v.PolicyRevision, &v.SourceStorageID, &v.TargetStorageID, &v.TargetPrefix, &v.State, &v.MovedObjects, &v.MovedBytes, &v.TotalObjects, &v.TotalBytes, &v.LastError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// progressTierDrain reports whether another step can run immediately.
func (w Worker) progressTierDrain(ctx context.Context) (bool, error) {
	d := w.Queue.DB
	var drain TierDrain
	var pid, revision, cursor int64
	err := d.QueryRow(ctx, `SELECT id,policy_id,source_storage_id,target_storage_id,target_prefix,policy_revision,cursor_copy_id FROM slm_tier_drains WHERE state='running' ORDER BY id LIMIT 1`).
		Scan(&drain.ID, &pid, &drain.SourceStorageID, &drain.TargetStorageID, &drain.TargetPrefix, &revision, &cursor)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	p, err := LoadPolicy(ctx, d, pid)
	if err != nil {
		return false, err
	}
	if p.Revision != revision {
		return false, w.blockTierDrain(ctx, drain.ID, errors.New("policy changed during drain"))
	}
	var item struct {
		id, generation, size, deleted int64
		key, hash, state              string
	}
	err = d.QueryRow(ctx, `SELECT c.id,c.generation_id,g.size,c.deleted_at,c.object_key,g.sha256,c.state FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.storage_id=? AND c.role='tier' AND c.state IN ('verified','deleting') AND c.id>? AND c.object_key NOT LIKE ? AND EXISTS(SELECT 1 FROM slm_jobs j WHERE j.generation_id=c.generation_id AND j.action='tier' AND j.policy_id=?) ORDER BY c.id LIMIT 1`, drain.SourceStorageID, cursor, path.Join(storage.Internal, "tier-retained", fmt.Sprint(drain.ID))+"/%", pid).
		Scan(&item.id, &item.generation, &item.size, &item.deleted, &item.key, &item.hash, &item.state)
	if errors.Is(err, sql.ErrNoRows) {
		var running, remain int
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_jobs WHERE policy_id=? AND action='tier' AND destination_id=? AND state='running'`, pid, drain.SourceStorageID).Scan(&running); err != nil {
			return false, err
		}
		if running > 0 {
			return false, nil
		}
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies c WHERE c.storage_id=? AND c.role='tier' AND c.state IN ('verified','deleting') AND EXISTS(SELECT 1 FROM slm_jobs j WHERE j.generation_id=c.generation_id AND j.action='tier' AND j.policy_id=?)`, drain.SourceStorageID, pid).Scan(&remain); err != nil {
			return false, err
		}
		if remain > 0 {
			_, err := d.Exec(ctx, `UPDATE slm_tier_drains SET cursor_copy_id=0,updated_at=? WHERE id=?`, time.Now().Unix(), drain.ID)
			return false, err
		}
		err = w.finishTierDrain(ctx, drain.ID, p, drain.SourceStorageID)
	} else if err == nil && item.state == "deleting" { // moved before, but the old object could not be deleted
		err = w.dropTierObject(ctx, item.id, drain.SourceStorageID, item.key)
	} else if err == nil {
		err = w.moveTierDrainObject(ctx, drain, p, item.id, item.generation, item.key, item.size, item.deleted, item.hash)
	}
	if err != nil {
		return false, w.blockTierDrain(ctx, drain.ID, err)
	}
	return true, nil
}

func (w Worker) moveTierDrainObject(ctx context.Context, drain TierDrain, p Policy, copyID, generation int64, key string, size, deleted int64, hash string) error {
	src, err := w.Files.Backend(ctx, drain.SourceStorageID)
	if err != nil {
		return err
	}
	src = files.Raw(src)
	targetID, targetKey := drain.TargetStorageID, path.Join(drain.TargetPrefix, storage.Internal, "tier-drains", fmt.Sprint(drain.ID), fmt.Sprint(copyID))
	toSource := targetID == 0
	if toSource {
		targetID, targetKey = p.StorageID, path.Join(storage.Internal, "tier-retained", fmt.Sprint(drain.ID), fmt.Sprint(copyID))
	}
	dst, err := w.Files.Backend(ctx, targetID)
	if err != nil {
		return err
	}
	dst = files.Raw(dst)
	restored := false
	if toSource {
		if restored, err = w.restoreTierObject(ctx, src, key, dst, targetID, copyID, size, hash); err != nil {
			return err
		}
	}
	moveMu.Lock()
	defer moveMu.Unlock()
	if !restored {
		if _, err := copyVerified(ctx, src, key, dst, targetKey, size, hash, time.Now()); err != nil {
			return err
		}
	}
	err = w.Queue.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := files.LockTiered(ctx, tx); err != nil {
			return err
		}
		if !restored {
			var newID int64
			if err := tx.QueryRow(ctx, `INSERT INTO slm_copies(generation_id,storage_id,object_key,object_version,role,state,verified_at,method,checked_at,deleted_at)
			VALUES(?,?,?,'','tier','verified',?,'sha256-readback',?,?) ON CONFLICT(storage_id,object_key,object_version) DO UPDATE SET state='verified',verified_at=excluded.verified_at,method=excluded.method,checked_at=excluded.checked_at,deleted_at=excluded.deleted_at RETURNING id`, generation, targetID, targetKey, time.Now().Unix(), time.Now().Unix(), deleted).Scan(&newID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE slm_tiered SET copy_id=?,entered_at=? WHERE copy_id=?`, newID, time.Now().Unix(), copyID); err != nil {
				return err
			}
		}
		res, err := tx.Exec(ctx, `UPDATE slm_copies SET state='deleting',deleted_at=? WHERE id=? AND object_key=? AND `+unusedTier, time.Now().Unix(), copyID, key)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, fmt.Errorf("tier object %s changed during the drain", key))
		}
		_, err = tx.Exec(ctx, `UPDATE slm_tier_drains SET cursor_copy_id=?,moved_objects=moved_objects+1,moved_bytes=moved_bytes+?,updated_at=? WHERE id=?`, copyID, size, time.Now().Unix(), drain.ID)
		return err
	})
	if err != nil {
		return err
	}
	return w.dropTierObject(ctx, copyID, drain.SourceStorageID, key)
}

// restoreTierObject puts the object back in the place of every file, version and trash item that refers to it, and
// reports whether there was one. The copy runs without the storage lock, so each item is looked up again after it.
func (w Worker) restoreTierObject(ctx context.Context, src storage.Backend, key string, dst storage.Backend, source, copyID, size int64, hash string) (restored bool, err error) {
	staged := path.Join(storage.Internal, "tmp", fmt.Sprintf("tier-%d", copyID), "new") // SweepStaging removes a forgotten one
	for {
		var sid, mtime int64
		var p string
		err := w.Queue.DB.QueryRow(ctx, `SELECT storage_id,path,mtime FROM slm_tiered WHERE copy_id=? ORDER BY storage_id,path LIMIT 1`, copyID).Scan(&sid, &p, &mtime)
		if errors.Is(err, sql.ErrNoRows) {
			return restored, dst.Remove(ctx, path.Dir(staged))
		}
		if err != nil {
			return restored, err
		}
		if sid != source {
			return restored, fmt.Errorf("tier row %s belongs to storage %d, not source", p, sid)
		}
		if _, err := copyVerified(ctx, src, key, dst, staged, size, hash, time.Unix(mtime, 0)); err != nil {
			return restored, fmt.Errorf("restore %s: %w", p, err)
		}
		done, err := w.Files.RestoreTiered(ctx, sid, p, copyID, staged)
		if err != nil {
			return restored, fmt.Errorf("restore %s: %w", p, err)
		}
		restored = restored || done
	}
}

func (w Worker) finishTierDrain(ctx context.Context, id int64, p Policy, from int64) error {
	return w.Queue.DB.InTx(ctx, func(tx *db.Tx) error {
		var remaining int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies c WHERE c.storage_id=? AND c.role='tier' AND c.state IN ('verified','quarantined','deleting') AND EXISTS(SELECT 1 FROM slm_jobs j WHERE j.generation_id=c.generation_id AND j.action='tier' AND j.policy_id=?)`, from, p.ID).Scan(&remaining); err != nil {
			return err
		}
		if remaining != 0 {
			return fmt.Errorf("%d tier objects still depend on departing storage: repair the quarantined ones, or delete their files for good and wait for the keep days, then retry", remaining)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM slm_policy_destinations WHERE policy_id=? AND storage_id=?`, p.ID, from); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE slm_policy_destinations SET priority=priority+100 WHERE policy_id=?`, p.ID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT storage_id,prefix,priority,role,idle_days FROM slm_policy_destinations WHERE policy_id=? ORDER BY priority`, p.ID)
		if err != nil {
			return err
		}
		type target struct {
			id             int64
			prefix, role   string
			priority, idle int
		}
		var targets []target
		for rows.Next() {
			var t target
			if err := rows.Scan(&t.id, &t.prefix, &t.priority, &t.role, &t.idle); err != nil {
				rows.Close()
				return err
			}
			targets = append(targets, t)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for i, t := range targets {
			if _, err := tx.Exec(ctx, `UPDATE slm_policy_destinations SET priority=? WHERE policy_id=? AND storage_id=?`, i+1, p.ID, t.id); err != nil {
				return err
			}
		}
		if len(targets) == 0 {
			if _, err := tx.Exec(ctx, `UPDATE slm_policies SET destination_storage_id=NULL,destination_prefix='',revision=revision+1,approved_revision=NULL,enabled=FALSE WHERE id=?`, p.ID); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, `UPDATE slm_policies SET destination_storage_id=?,destination_prefix=?,revision=revision+1,approved_revision=NULL,tier_since=0 WHERE id=?`, targets[0].id, targets[0].prefix, p.ID); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE slm_tier_drains SET state='done',last_error='',updated_at=? WHERE id=?`, time.Now().Unix(), id)
		return err
	})
}

func (w Worker) blockTierDrain(ctx context.Context, id int64, cause error) error {
	_, err := w.Queue.DB.Exec(ctx, `UPDATE slm_tier_drains SET state='blocked',last_error=?,updated_at=? WHERE id=?`, cause.Error(), time.Now().Unix(), id)
	return errors.Join(cause, err)
}

func isDraining(ctx context.Context, d *db.DB, policyID, storageID int64) (bool, error) {
	var yes bool
	err := d.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_tier_drains WHERE policy_id=? AND source_storage_id=? AND state='running')`, policyID, storageID).Scan(&yes)
	return yes, err
}

// copyVerified makes dst hold the bytes with this hash at to. A good copy that is already there stays. Bytes that fail
// the check are never left behind.
func copyVerified(ctx context.Context, src storage.Backend, from string, dst storage.Backend, to string, size int64, hash string, mtime time.Time) (storage.Info, error) {
	i, err := dst.Stat(ctx, to)
	if err == nil && verify(ctx, dst, to, size, hash) == nil {
		return i, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return i, err
	}
	if err := mkdirParents(ctx, dst, to); err != nil {
		return i, err
	}
	r, err := src.Open(ctx, from)
	if err != nil {
		return i, err
	}
	defer r.Close()
	h := sha256.New()
	if i, err = dst.Write(ctx, to, io.TeeReader(r, h), size, mtime); err != nil {
		return i, err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != hash {
		err = fmt.Errorf("%s was read with sha256 %s, expected %s: it is damaged, or changed during the copy", from, got, hash)
	} else {
		err = verify(ctx, dst, to, size, hash)
	}
	if err != nil {
		return i, errors.Join(err, dst.Remove(context.WithoutCancel(ctx), to))
	}
	return i, nil
}
