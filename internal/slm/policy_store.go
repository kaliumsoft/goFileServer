package slm

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

func ListPolicies(ctx context.Context, d *db.DB) ([]Policy, error) {
	rows, err := d.Query(ctx, `SELECT id FROM slm_policies WHERE enabled = TRUE ORDER BY priority DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	policies := make([]Policy, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		p, err := LoadPolicy(ctx, d, id)
		if err != nil {
			return nil, err
		}
		policies = append(policies, p)
	}
	return policies, rows.Err()
}

type StoredPlan struct {
	Plan
	ApprovedAt int64 `json:"approved_at"`
}

func ListPlans(ctx context.Context, d *db.DB) ([]StoredPlan, error) {
	rows, err := d.Query(ctx, `SELECT id, policy_id, policy_revision, scope_digest, approved_at FROM slm_plans ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	plans := make([]StoredPlan, 0)
	for rows.Next() {
		var p StoredPlan
		var approved sql.NullInt64
		if err := rows.Scan(&p.ID, &p.PolicyID, &p.PolicyRevision, &p.ScopeDigest, &approved); err != nil {
			return nil, err
		}
		p.ApprovedAt = approved.Int64
		plans = append(plans, p)
	}
	return plans, rows.Err()
}

func SavePolicy(ctx context.Context, d *db.DB, p Policy) (Policy, error) {
	excludes, err := json.Marshal(p.Exclude)
	if err != nil {
		return Policy{}, err
	}
	selector, err := json.Marshal(p.Selector)
	if err != nil {
		return Policy{}, err
	}
	if p.ID == 0 {
		p.Revision = 1
		err = d.QueryRow(ctx, `INSERT INTO slm_policies
			(revision, enabled, priority, storage_id, path_prefix, glob, exclude_json, size_gte, action, selector_json, minimum_copies)
			VALUES (?, TRUE, ?, NULLIF(?, 0), ?, ?, ?, ?, ?, ?, ?) RETURNING id`, p.Revision, p.Priority, p.StorageID, p.PathPrefix, p.Glob, string(excludes), p.SizeGTE, p.Action, string(selector), p.MinimumCopies).Scan(&p.ID)
		return p, err
	}
	p.Revision++
	_, err = d.Exec(ctx, `UPDATE slm_policies SET revision = ?, priority = ?, storage_id = NULLIF(?, 0),
		path_prefix = ?, glob = ?, exclude_json = ?, size_gte = ?, action = ?, selector_json = ?, minimum_copies = ? WHERE id = ?`, p.Revision, p.Priority, p.StorageID, p.PathPrefix, p.Glob, string(excludes), p.SizeGTE, p.Action, string(selector), p.MinimumCopies, p.ID)
	return p, err
}

func LoadPolicy(ctx context.Context, d *db.DB, id int64) (Policy, error) {
	var p Policy
	var storage sql.NullInt64
	var excludes string
	var selector string
	err := d.QueryRow(ctx, `SELECT id, revision, priority, COALESCE(storage_id, 0), path_prefix, glob, exclude_json, size_gte, action,
		selector_json, minimum_copies FROM slm_policies WHERE id = ?`, id).Scan(&p.ID, &p.Revision, &p.Priority, &storage, &p.PathPrefix, &p.Glob, &excludes, &p.SizeGTE, &p.Action, &selector, &p.MinimumCopies)
	if err != nil {
		return Policy{}, err
	}
	p.StorageID = storage.Int64
	if err := json.Unmarshal([]byte(excludes), &p.Exclude); err != nil {
		return Policy{}, err
	}
	if err := json.Unmarshal([]byte(selector), &p.Selector); err != nil {
		return Policy{}, err
	}
	return p, nil
}

func CreatePlan(ctx context.Context, d *db.DB, p Policy, entries []files.Entry) (Plan, error) {
	plan, err := BuildPinnedPlan(ctx, d, p, entries)
	if err != nil {
		return Plan{}, err
	}
	summary, err := json.Marshal(plan.Decisions)
	if err != nil {
		return Plan{}, err
	}
	if err := d.QueryRow(ctx, `INSERT INTO slm_plans (policy_id, policy_revision, scope_digest, summary)
		VALUES (?, ?, ?, ?) RETURNING id`, plan.PolicyID, plan.PolicyRevision, plan.ScopeDigest, string(summary)).Scan(&plan.ID); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

func ApprovePlan(ctx context.Context, d *db.DB, planID int64, p Policy, entries []files.Entry, actor int64) error {
	var policyID, revision int64
	var digest string
	if err := d.QueryRow(ctx, `SELECT policy_id, policy_revision, scope_digest FROM slm_plans WHERE id = ?`, planID).Scan(&policyID, &revision, &digest); err != nil {
		return err
	}
	if policyID != p.ID || revision != p.Revision {
		return fmt.Errorf("stale policy plan")
	}
	current, err := BuildPinnedPlan(ctx, d, p, entries)
	if err != nil {
		return err
	}
	if current.ScopeDigest != digest {
		return fmt.Errorf("stale policy plan")
	}
	_, err = d.Exec(ctx, `UPDATE slm_plans SET approved_by = ?, approved_at = ? WHERE id = ? AND approved_at IS NULL`, actor, time.Now().Unix(), planID)
	return err
}

func BuildPinnedPlan(ctx context.Context, d *db.DB, p Policy, entries []files.Entry) (Plan, error) {
	plan, err := BuildPlan(p, entries)
	if err != nil {
		return Plan{}, err
	}
	filtered := plan.Decisions[:0]
	for _, decision := range plan.Decisions {
		pinned, err := IsPinned(ctx, d, decision.Storage, decision.Path)
		if err != nil {
			return Plan{}, err
		}
		if pinned && (decision.Action == "tier" || decision.Action == "retire") {
			continue
		}
		filtered = append(filtered, decision)
	}
	plan.Decisions = filtered
	if p.MinimumCopies > 1 {
		for _, decision := range plan.Decisions {
			if decision.Action != "tier" && decision.Action != "retire" {
				continue
			}
			var replicas int
			if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies c JOIN slm_generations g ON g.id = c.generation_id
				WHERE g.source_storage_id = ? AND g.source_path = ? AND c.state = 'verified'`, decision.Storage, decision.Path).Scan(&replicas); err != nil {
				return Plan{}, err
			}
			if replicas+1 < p.MinimumCopies {
				return Plan{}, fmt.Errorf("minimum copies unavailable for %s: have %d, need %d", decision.Path, replicas+1, p.MinimumCopies)
			}
		}
	}
	b, err := json.Marshal(plan.Decisions)
	if err != nil {
		return Plan{}, err
	}
	h := sha256.Sum256(b)
	plan.ScopeDigest = hex.EncodeToString(h[:])
	return plan, nil
}
