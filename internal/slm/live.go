package slm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"ncclone/internal/db"
)

// liveMirrors lists the mirrors as they are running. An edit does not change a running mirror: until a job of the new
// revision is run, it keeps the settings of the job that was run, except for destinations that have been removed.
func liveMirrors(ctx context.Context, d *db.DB) ([]Policy, error) {
	policies, err := ListPolicies(ctx, d)
	if err != nil {
		return nil, err
	}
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
