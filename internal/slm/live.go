package slm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"kaliumstorage/internal/db"
)

// liveMirrors lists the mirrors as they are running. An edit does not change a running mirror: until a job of the new
// revision is run, it keeps the settings of the job that was run, except for destinations that have been removed.
func liveMirrors(ctx context.Context, d *db.DB) ([]Policy, error) {
	policies, err := ListPolicies(ctx, d)
	if err != nil {
		return nil, err
	}
	return runSettings(ctx, d, policies)
}

// mirrorJobs maps the job each mirror runs on, or would run on after Resume, to the settings it runs with. It includes
// paused policies: only DeletePlan and the status shown to administrators may use it.
func mirrorJobs(ctx context.Context, d *db.DB) (map[int64]Policy, error) {
	policies, err := listPolicies(ctx, d, false, false)
	if err != nil {
		return nil, err
	}
	var mirrors []Policy
	for _, p := range policies {
		one, err := runSettings(ctx, d, []Policy{p})
		// A job from before policy snapshots has no settings to run with: that must not hide every status.
		var noSnapshot *json.SyntaxError
		if errors.As(err, &noSnapshot) {
			continue
		}
		if err != nil {
			return nil, err
		}
		mirrors = append(mirrors, one...)
	}
	jobs := make(map[int64]Policy, len(mirrors))
	for _, p := range mirrors {
		var job int64
		err := d.QueryRow(ctx, `SELECT id FROM slm_plans WHERE policy_id=? AND policy_revision=? AND approved_at IS NOT NULL
			ORDER BY id DESC LIMIT 1`, p.ID, p.ApprovedRevision).Scan(&job)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		jobs[job] = p
	}
	return jobs, nil
}

// runSettings returns the settings each of these policies mirrors with, leaving out those that mirror nothing.
func runSettings(ctx context.Context, d *db.DB, policies []Policy) ([]Policy, error) {
	var live []Policy
	for _, p := range policies {
		if p.Deleting || p.ApprovedRevision == 0 {
			continue
		}
		if p.ApprovedRevision == p.Revision {
			if p.Action == "mirror" {
				live = append(live, p)
			}
			continue
		}
		var raw string
		err := d.QueryRow(ctx, `SELECT policy_json FROM slm_plans WHERE policy_id=? AND policy_revision=? AND approved_at IS NOT NULL
			ORDER BY id DESC LIMIT 1`, p.ID, p.ApprovedRevision).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var old Policy
		if err := json.Unmarshal([]byte(raw), &old); err != nil {
			return nil, err
		}
		current := p.targets()
		var kept []Destination
		for _, t := range old.targets() {
			if slices.ContainsFunc(current, func(c Destination) bool { return c.StorageID == t.StorageID && c.Prefix == t.Prefix }) {
				kept = append(kept, t)
			}
		}
		if old.Action != "mirror" || len(kept) == 0 {
			continue
		}
		old.ID, old.Enabled, old.Cursor, old.LastScan = p.ID, true, p.Cursor, p.LastScan
		old.Revision, old.ApprovedRevision = p.ApprovedRevision, p.ApprovedRevision
		old.Destinations, old.DestinationID, old.DestinationPrefix = kept, kept[0].StorageID, kept[0].Prefix
		live = append(live, old)
	}
	return live, nil
}
