package slm

import (
	"context"
	"slices"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

// Placement describes a file's current version. Storage IDs are internal.
type Placement struct {
	Mirrors    []int64
	Current    int64
	Tier       int // 0 is the source, -1 is a stored copy whose policy no longer identifies its level.
	Next       int64
	EligibleAt int64
	Status     string
}

// FilePlacement reads metadata only. Opening Info must not reset the idle clock.
func FilePlacement(ctx context.Context, d *db.DB, e *files.Entry) (Placement, error) {
	var out Placement
	rows, err := d.Query(ctx, `SELECT DISTINCT c.storage_id FROM slm_generations g
		JOIN slm_copies c ON c.generation_id=g.id
		WHERE g.source_storage_id=? AND g.source_path=? AND g.source_etag=?
		AND c.role='replica' AND c.state='verified' AND c.deleted_at=0 AND c.storage_id<>g.source_storage_id
		ORDER BY c.storage_id`, e.StorageID, e.Path, e.ETag)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return out, err
		}
		out.Mirrors = append(out.Mirrors, id)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	var entered, last, owner int64
	var pending, pinned, released, verified bool
	err = d.QueryRow(ctx, `SELECT COALESCE(c.storage_id,f.storage_id), COALESCE(t.entered_at,0),
		COALESCE(t.released,TRUE), COALESCE(c.state='verified',TRUE),
		COALESCE((SELECT MAX(j.policy_id) FROM slm_jobs j WHERE j.generation_id=c.generation_id AND j.action='tier'),0),
		COALESCE((SELECT MAX(b.last_at) FROM slm_access_buckets b WHERE b.file_id=f.id),0),
		EXISTS(SELECT 1 FROM slm_jobs j JOIN slm_generations g ON g.id=j.generation_id
			WHERE g.source_storage_id=f.storage_id AND g.source_path=f.path AND g.source_etag=f.etag
			AND j.action='tier' AND j.state IN ('pending','running')),
		EXISTS(SELECT 1 FROM slm_pins p WHERE p.storage_id=f.storage_id
			AND (p.path=f.path OR substr(f.path,1,length(p.path)+1)=p.path || '/'))
		FROM filecache f LEFT JOIN slm_tiered t ON t.storage_id=f.storage_id AND t.path=f.path
		LEFT JOIN slm_copies c ON c.id=t.copy_id WHERE f.id=? AND f.etag=?`, e.ID, e.ETag).
		Scan(&out.Current, &entered, &released, &verified, &owner, &last, &pending, &pinned)
	if err != nil {
		return out, err
	}
	if !released {
		out.Current, out.Status = 0, "Awaiting release of the previous copy"
		return out, nil
	}
	p, err := placementPolicy(ctx, d, e, owner, out.Current)
	if err != nil {
		return out, err
	}
	if p.ID == 0 {
		if out.Current != e.StorageID {
			out.Tier = -1
		}
		out.Status = "No matching tier policy"
		return out, nil
	}
	if err := p.loadDestinations(ctx, d); err != nil {
		return out, err
	}
	targets := p.targets()
	out.Tier = tierLevel(targets, out.Current)
	switch {
	case !verified:
		out.Status = "Tier copy unavailable"
	case !matches(p, *e):
		out.Status = "No matching tier policy"
	case pending:
		out.Status = "Move queued or in progress"
	case out.Tier == len(targets):
		out.Status = "Last tier"
	case !p.Enabled:
		out.Status = "Tier policy paused"
	case p.ApprovedRevision != p.Revision:
		out.Status = "Awaiting policy approval"
	case pinned:
		out.Status = "Pinned"
	case e.Size == 0:
		out.Status = "Empty files stay on the source"
	case p.tierSince == 0 || last == 0:
		out.Status = "Waiting for idle tracking"
	default:
		next := targets[out.Tier]
		copies := 1 + len(out.Mirrors)
		if slices.Contains(out.Mirrors, next.StorageID) {
			copies--
		}
		if copies < p.MinimumCopies {
			out.Status = "Not enough verified copies"
			return out, nil
		}
		draining, err := isDraining(ctx, d, p.ID, next.StorageID)
		if err != nil {
			return out, err
		}
		if draining {
			out.Status = "Destination draining"
			return out, nil
		}
		out.Next = next.StorageID
		out.EligibleAt = p.tierIdleStart(entered, last, e.MTime) + days(next.IdleDays)
		if len(targets) == 1 {
			out.EligibleAt = max(last, e.MTime) + days(p.GraceDays)
		}
		out.EligibleAt = max(out.EligibleAt, p.tierSince+days(targets[0].IdleDays))
	}
	return out, nil
}

// Prefer the policy that placed a released copy. Otherwise follow the worker's priority order.
func placementPolicy(ctx context.Context, d *db.DB, e *files.Entry, owner, current int64) (Policy, error) {
	rows, err := d.Query(ctx, policySelect+` p WHERE action='tier' AND NOT deleting
		AND EXISTS(SELECT 1 FROM storages WHERE id=? AND NOT slm_only AND kind<>'removed')
		AND (source_scope<>'home' OR EXISTS(SELECT 1 FROM users WHERE home_storage_id=?))
		AND (source_scope<>'storage' OR storage_id=?)
		AND (? OR id=?)
		AND (? OR EXISTS(SELECT 1 FROM slm_policy_destinations dst WHERE dst.policy_id=p.id AND dst.storage_id=?))
		ORDER BY CASE WHEN enabled AND approved_revision=revision THEN 0 ELSE 1 END, priority DESC, id`,
		e.StorageID, e.StorageID, e.StorageID, owner == 0, owner, current == e.StorageID, current)
	if err != nil {
		return Policy{}, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanPolicy(rows)
		if err != nil {
			return Policy{}, err
		}
		if owner != 0 || matches(p, *e) {
			return p, nil
		}
	}
	return Policy{}, rows.Err()
}
