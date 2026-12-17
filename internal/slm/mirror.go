package slm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

// EnqueueApprovedPlan turns an approved mirror or tier plan into idempotent durable jobs.
// Every decision is checked before the first insert, so an owner conflict or a disabled policy queues nothing.
func EnqueueApprovedPlan(ctx context.Context, d *db.DB, planID int64) error {
	var policyID int64
	var revision int64
	var summary string
	if err := d.QueryRow(ctx, `SELECT policy_id, policy_revision, summary FROM slm_plans WHERE id = ? AND approved_at IS NOT NULL`, planID).Scan(&policyID, &revision, &summary); err != nil {
		return err
	}
	policy, err := LoadPolicy(ctx, d, policyID)
	if err != nil {
		return err
	}
	if policy.Action != "mirror" && policy.Action != "tier" {
		return nil
	}
	if policy.DestinationID == 0 {
		return fmt.Errorf("policy %d has no destination storage", policyID)
	}
	if policy.Action == "mirror" && !policy.Enabled {
		return fmt.Errorf("mirror policy %d is disabled", policyID)
	}
	var decisions []Decision
	if err := json.Unmarshal([]byte(summary), &decisions); err != nil {
		return err
	}
	if revision != policy.Revision {
		return fmt.Errorf("stale policy plan")
	}
	return d.InTx(ctx, func(tx *db.Tx) error {
		if err := lockTarget(ctx, tx, policy, false, false); err != nil {
			return err
		}
		for _, dst := range policy.targets() {
			policy.DestinationID, policy.DestinationPrefix = dst.StorageID, dst.Prefix
			for _, decision := range decisions {
				var e files.Entry
				var owner int64
				var covered bool
				err := tx.QueryRow(ctx, candidates+" AND f.id=? AND f.storage_id=? AND f.path=?", policy.DestinationID, policy.DestinationPrefix, policy.ID, policy.ID, policy.DestinationID, policy.DestinationPrefix, decision.EntryID, decision.Storage, decision.Path).Scan(&e.ID, &e.StorageID, &e.Path, &e.Size, &e.MTime, &e.ETag, &owner, &covered)
				if err != nil {
					return err
				}
				if policy.Action == "mirror" {
					if owner != 0 {
						return fmt.Errorf("%s already mirrored by policy %d", e.Path, owner)
					}
					if covered {
						continue
					}
				}
				key := fmt.Sprintf("slm-plan-%d-%d", planID, e.ID)
				if err := insertCopy(ctx, tx, policy, e, key); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Serialize ownership decisions across policies sharing a destination.
func lockDestinations(ctx context.Context, tx *db.Tx, p Policy) error {
	ids := make([]int64, 0, len(p.Destinations))
	for _, t := range p.targets() {
		ids = append(ids, t.StorageID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		if err := tx.Lock(ctx, id); err != nil {
			return err
		}
		var eligible bool
		if err := tx.QueryRow(ctx, "SELECT slm_only FROM storages WHERE id=?", id).Scan(&eligible); err != nil {
			return err
		}
		if !eligible {
			return sql.ErrNoRows
		}
	}
	return nil
}

func lockTarget(ctx context.Context, tx *db.Tx, p Policy, automatic, checkCursor bool) error {
	if err := lockDestinations(ctx, tx, p); err != nil {
		return err
	}
	var id int64
	return tx.QueryRow(ctx, `UPDATE slm_policies SET enabled=enabled WHERE id=? AND revision=? AND enabled
 AND EXISTS(SELECT 1 FROM storages WHERE id=destination_storage_id AND slm_only)
 AND (? OR (approved_revision=revision AND action='mirror' AND (? OR scan_cursor=?)))
 RETURNING id`, p.ID, p.Revision, !automatic, !checkCursor, p.Cursor).Scan(&id)
}

const activeCopies = ` FROM slm_generations g JOIN slm_jobs j ON j.generation_id=g.id
 WHERE j.destination_id=? AND j.destination_prefix=? AND j.action='copy'
 AND j.policy_id IS NOT NULL AND (j.state IN ('pending','running') OR EXISTS(
 SELECT 1 FROM slm_copies c WHERE c.generation_id=j.generation_id AND c.storage_id=j.destination_id AND c.object_key=j.object_key AND c.state='verified'))`

func mirrorOwner(ctx context.Context, d *db.DB, p Policy, sid int64, name string) (int64, error) {
	var owner int64
	err := d.QueryRow(ctx, "SELECT COALESCE(MIN(j.policy_id),0)"+activeCopies+" AND j.policy_id<>? AND g.source_storage_id=? AND g.source_path=?", p.DestinationID, p.DestinationPrefix, p.ID, sid, name).Scan(&owner)
	return owner, err
}

const candidates = `SELECT f.id,f.storage_id,f.path,f.size,f.mtime,f.etag,
 COALESCE((SELECT MIN(j.policy_id)` + activeCopies + ` AND j.policy_id<>? AND g.source_storage_id=f.storage_id AND g.source_path=f.path),0),
 EXISTS(SELECT 1 FROM slm_jobs j
 WHERE j.policy_id=? AND j.action='copy' AND j.destination_id=? AND j.destination_prefix=?
 AND j.generation_id IN (SELECT g.id FROM slm_generations g WHERE g.source_storage_id=f.storage_id AND g.source_path=f.path AND g.source_etag=f.etag)
 AND ((j.state IN ('pending','running') AND j.policy_revision=(SELECT revision FROM slm_policies WHERE id=j.policy_id)) OR EXISTS(SELECT 1 FROM slm_copies c WHERE c.generation_id=j.generation_id AND c.storage_id=j.destination_id AND c.object_key=j.object_key AND c.state='verified')))
 FROM filecache f JOIN storages s ON s.id=f.storage_id WHERE NOT f.is_dir AND NOT s.slm_only`

func insertCopy(ctx context.Context, tx *db.Tx, p Policy, e files.Entry, key string) error {
	var generation int64
	action, prefix, tag := "copy", "slm-mirror", e.ETag
	if p.Action == "tier" {
		action, prefix, tag = "tier", "slm-tier", ""
	}
	if p.Action == "mirror" {
		key = fmt.Sprintf("%s:%d", key, p.DestinationID)
		// Backfill new targets from the same file version without creating a new generation.
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(g.id),0) FROM slm_generations g
 WHERE g.source_storage_id=? AND g.source_path=? AND g.source_etag=? AND g.size=?
 AND EXISTS(SELECT 1 FROM slm_jobs j WHERE j.generation_id=g.id AND j.policy_id=? AND j.action='copy')`, e.StorageID, e.Path, tag, e.Size, p.ID).Scan(&generation); err != nil {
			return err
		}
	}
	if generation == 0 {
		err := tx.QueryRow(ctx, `INSERT INTO slm_generations(size,sha256,created_at,state,source_storage_id,source_path,source_etag)
 SELECT ?,'',?,'ready',?,?,? WHERE NOT EXISTS(SELECT 1 FROM slm_jobs WHERE dedupe_key=?) RETURNING id`, e.Size, e.MTime, e.StorageID, e.Path, tag, key).Scan(&generation)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	object := path.Join(p.DestinationPrefix, fmt.Sprintf("%s-%d-%s", prefix, generation, path.Base(e.Path)))
	_, err := tx.Exec(ctx, `INSERT INTO slm_jobs(dedupe_key,generation_id,action,destination_id,policy_revision,state,next_run,object_key,policy_id,destination_prefix)
 VALUES(?,?,?,?,?,'pending',0,?,?,?) ON CONFLICT(dedupe_key) DO NOTHING`, key, generation, action, p.DestinationID, p.Revision, object, p.ID, p.DestinationPrefix)
	return err
}

// MirrorScheduler creates one durable copy job per configured destination after a successful primary write.
type MirrorScheduler struct {
	DB             *db.DB
	Destinations   []int64
	PolicyRevision int64
}

func (m MirrorScheduler) Schedule(ctx context.Context, e *files.Entry) error {
	return scheduleCopies(ctx, m.DB, e, m.Destinations, m.PolicyRevision, "copy", "slm-mirror")
}

// TierScheduler queues verified tier copies; source retirement remains a separate approved operation.
type TierScheduler struct {
	DB             *db.DB
	Destination    int64
	PolicyRevision int64
}

func (t TierScheduler) Schedule(ctx context.Context, e *files.Entry) error {
	return scheduleCopies(ctx, t.DB, e, []int64{t.Destination}, t.PolicyRevision, "tier", "slm-tier")
}

func scheduleCopies(ctx context.Context, d *db.DB, e *files.Entry, destinations []int64, revision int64, action, prefix string) error {
	if len(destinations) == 0 || e.IsDir {
		return nil
	}
	now := time.Now().Unix()
	return d.InTx(ctx, func(tx *db.Tx) error {
		var generation int64
		if err := tx.QueryRow(ctx, `INSERT INTO slm_generations
			(size, sha256, created_at, state, source_storage_id, source_path)
			VALUES (?, '', ?, 'ready', ?, ?) RETURNING id`, e.Size, e.MTime, e.StorageID, e.Path).Scan(&generation); err != nil {
			return err
		}
		for _, destination := range destinations {
			key := fmt.Sprintf("%d:%d:%s", generation, destination, e.Path)
			objectKey := fmt.Sprintf("%s-%d-%s", prefix, generation, path.Base(e.Path))
			if _, err := tx.Exec(ctx, `INSERT INTO slm_jobs
				(dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key)
				VALUES (?, ?, ?, ?, ?, 'pending', ?, ?)
				ON CONFLICT (dedupe_key) DO NOTHING`, key, generation, action, destination, revision, now, objectKey); err != nil {
				return err
			}
		}
		return nil
	})
}
