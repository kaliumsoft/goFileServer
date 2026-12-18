package slm

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"strings"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

func ListPolicies(ctx context.Context, d *db.DB) ([]Policy, error) {
	return listPolicies(ctx, d, true)
}

func ListAllPolicies(ctx context.Context, d *db.DB) ([]Policy, error) {
	return listPolicies(ctx, d, false)
}

func listPolicies(ctx context.Context, d *db.DB, enabledOnly bool) ([]Policy, error) {
	query := `SELECT id FROM slm_policies ORDER BY priority DESC, id`
	if enabledOnly {
		query = `SELECT id FROM slm_policies WHERE enabled = TRUE ORDER BY priority DESC, id`
	}
	rows, err := d.Query(ctx, query)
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
		if !enabledOnly {
			if err := populateDeleteState(ctx, d, &p); err != nil {
				return nil, err
			}
		}
		if !enabledOnly && p.Action == "mirror" {
			if err := populateMirrorHealth(ctx, d, &p); err != nil {
				return nil, err
			}
			if p.Retained, err = retainedCopies(ctx, d, p); err != nil {
				return nil, err
			}
			var copies, bytes int64
			for _, r := range p.Retained {
				copies, bytes = copies+r.Copies, bytes+r.Bytes
			}
			if copies > 0 {
				p.Health += fmt.Sprintf(" · %d retained replicas (%d bytes)", copies, bytes)
			}
			if err := populateBreakProgress(ctx, d, &p); err != nil {
				return nil, err
			}
		}
		policies = append(policies, p)
	}
	return policies, rows.Err()
}

type StoredPlan struct {
	Plan
	ApprovedAt    int64 `json:"approved_at"`
	Obsolete      bool  `json:"obsolete"`
	DecisionCount int   `json:"decision_count"`
	JobPending    int
	JobRunning    int
	JobDone       int
	JobFailed     int
	JobSkipped    int
	JobErrors     []string
	RunDate       string `json:"run_date"`
}

func ListPlans(ctx context.Context, d *db.DB) ([]StoredPlan, error) {
	rows, err := d.Query(ctx, `SELECT id, policy_id, policy_revision, scope_digest, approved_at, obsolete_at FROM slm_plans ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	plans := make([]StoredPlan, 0)
	for rows.Next() {
		var p StoredPlan
		var approved sql.NullInt64
		var obsolete int64
		if err := rows.Scan(&p.ID, &p.PolicyID, &p.PolicyRevision, &p.ScopeDigest, &approved, &obsolete); err != nil {
			return nil, err
		}
		p.ApprovedAt = approved.Int64
		p.Obsolete = obsolete != 0
		if approved.Valid {
			p.RunDate = time.Unix(approved.Int64, 0).UTC().Format("2006-01-02 15:04 UTC")
		}
		var summary string
		if err := d.QueryRow(ctx, `SELECT summary FROM slm_plans WHERE id = ?`, p.ID).Scan(&summary); err != nil {
			return nil, err
		}
		var decisions []Decision
		if err := json.Unmarshal([]byte(summary), &decisions); err != nil {
			return nil, err
		}
		p.DecisionCount = len(decisions)
		jobRows, err := d.Query(ctx, `SELECT state, last_error FROM slm_jobs WHERE dedupe_key LIKE ? ORDER BY id`, fmt.Sprintf("slm-plan-%d-%%", p.ID))
		if err != nil {
			return nil, err
		}
		for jobRows.Next() {
			var state, lastError string
			if err := jobRows.Scan(&state, &lastError); err != nil {
				jobRows.Close()
				return nil, err
			}
			switch state {
			case StatePending:
				p.JobPending++
			case StateRunning:
				p.JobRunning++
			case StateDone:
				p.JobDone++
			case StateFailed:
				p.JobFailed++
			}
			if lastError != "" && len(p.JobErrors) < 5 {
				p.JobErrors = append(p.JobErrors, lastError)
			}
		}
		if err := jobRows.Err(); err != nil {
			jobRows.Close()
			return nil, err
		}
		jobRows.Close()
		p.JobSkipped = p.DecisionCount - p.JobPending - p.JobRunning - p.JobDone - p.JobFailed
		if p.JobSkipped < 0 {
			p.JobSkipped = 0
		}
		plans = append(plans, p)
	}
	return plans, rows.Err()
}

func SavePolicy(ctx context.Context, d *db.DB, p Policy) (Policy, error) {
	if err := p.normalizeTargets(); err != nil {
		return Policy{}, err
	}
	if p.SourceScope == "" {
		if p.StorageID != 0 {
			p.SourceScope = "storage"
		} else {
			p.SourceScope = "any"
		}
	}
	if p.SourceScope != "any" && p.SourceScope != "home" && p.SourceScope != "storage" {
		return Policy{}, fmt.Errorf("invalid source scope")
	}
	if p.SourceScope != "storage" {
		p.StorageID = 0
	}
	hasPrefix := strings.TrimSpace(p.PathPrefix) != ""
	hasGlob := strings.TrimSpace(p.Glob) != ""
	if hasPrefix && hasGlob {
		return Policy{}, fmt.Errorf("policy accepts one selector: path prefix or filename glob")
	}
	if p.GraceDays <= 0 {
		p.GraceDays = 14
	}
	excludes, err := json.Marshal(p.Exclude)
	if err != nil {
		return Policy{}, err
	}
	selector, err := json.Marshal(p.Selector)
	if err != nil {
		return Policy{}, err
	}
	targets := p.targets()
	err = d.InTx(ctx, func(tx *db.Tx) error {
		if p.Action == "mirror" {
			if err := lockDestinations(ctx, tx, p); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("destination storage is not marked for SLM use")
				}
				return err
			}
		}
		for i := range targets {
			t := &targets[i]
			if err := validateTarget(ctx, tx, t); err != nil {
				return err
			}
			var duplicate int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(MIN(id), 0) FROM slm_policies
		WHERE action = ? AND source_scope = ? AND COALESCE(storage_id, 0) = ? AND ((COALESCE(destination_storage_id, 0) = ? AND destination_prefix = ?) OR EXISTS(
 SELECT 1 FROM slm_policy_destinations t WHERE t.policy_id=slm_policies.id AND t.storage_id=? AND t.prefix=?)) AND path_prefix = ? AND glob = ? AND size_gte = ? AND exclude_json = ? AND selector_json = ? AND id <> ?`,
				p.Action, p.SourceScope, p.StorageID, t.StorageID, t.Prefix, t.StorageID, t.Prefix, p.PathPrefix, p.Glob, p.SizeGTE, string(excludes), string(selector), p.ID).Scan(&duplicate); err != nil {
				return err
			}
			if duplicate != 0 {
				return fmt.Errorf("policy duplicates policy %d: same source, destination, and selectors", duplicate)
			}
		}
		p.DestinationID, p.DestinationPrefix = targets[0].StorageID, targets[0].Prefix
		if p.ID == 0 {
			p.Revision = 1
			err = tx.QueryRow(ctx, `INSERT INTO slm_policies
			(revision, enabled, source_scope, priority, storage_id, destination_storage_id, destination_prefix, path_prefix, glob, exclude_json, size_gte, action, selector_json, minimum_copies, grace_days, auto_recover)
			VALUES (?, TRUE, ?, ?, NULLIF(?, 0), NULLIF(?, 0), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`, p.Revision, p.SourceScope, p.Priority, p.StorageID, p.DestinationID, p.DestinationPrefix, p.PathPrefix, p.Glob, string(excludes), p.SizeGTE, p.Action, string(selector), p.MinimumCopies, p.GraceDays, p.AutoRecover).Scan(&p.ID)
		} else {
			err = tx.QueryRow(ctx, `UPDATE slm_policies SET revision = revision + 1, scan_cursor = 0, last_scan=0, scan_error='', source_scope = ?, priority = ?, storage_id = NULLIF(?, 0), destination_storage_id = NULLIF(?, 0),
		destination_prefix = ?, path_prefix = ?, glob = ?, exclude_json = ?, size_gte = ?, action = ?, selector_json = ?, minimum_copies = ?, grace_days = ?, auto_recover = ? WHERE id = ? AND NOT deleting RETURNING revision`, p.SourceScope, p.Priority, p.StorageID, p.DestinationID, p.DestinationPrefix, p.PathPrefix, p.Glob, string(excludes), p.SizeGTE, p.Action, string(selector), p.MinimumCopies, p.GraceDays, p.AutoRecover, p.ID).Scan(&p.Revision)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM slm_policy_destinations WHERE policy_id=?", p.ID); err != nil {
			return err
		}
		for _, t := range p.Destinations {
			if err := checkDestinationCleanup(ctx, tx, p.ID, t); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO slm_policy_destinations(policy_id,storage_id,prefix,priority,role) VALUES(?,?,?,?,?)", p.ID, t.StorageID, t.Prefix, t.Priority, t.Role); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Policy{}, err
	}
	return p, nil
}

func LoadPolicy(ctx context.Context, d *db.DB, id int64) (Policy, error) {
	var p Policy
	var storage sql.NullInt64
	var excludes string
	var selector string
	err := d.QueryRow(ctx, `SELECT id, revision, enabled, source_scope, priority, COALESCE(storage_id, 0), COALESCE(destination_storage_id, 0), destination_prefix, COALESCE(approved_revision,0), scan_cursor,last_scan,scan_error,path_prefix, glob, exclude_json, size_gte, action,
		selector_json, minimum_copies, grace_days, auto_recover FROM slm_policies WHERE id = ?`, id).Scan(&p.ID, &p.Revision, &p.Enabled, &p.SourceScope, &p.Priority, &storage, &p.DestinationID, &p.DestinationPrefix, &p.ApprovedRevision, &p.Cursor, &p.LastScan, &p.ScanError, &p.PathPrefix, &p.Glob, &excludes, &p.SizeGTE, &p.Action, &selector, &p.MinimumCopies, &p.GraceDays, &p.AutoRecover)
	if err != nil {
		return Policy{}, err
	}
	p.StorageID = storage.Int64
	if p.SourceScope == "" {
		p.SourceScope = "any"
	}
	if err := json.Unmarshal([]byte(excludes), &p.Exclude); err != nil {
		return Policy{}, err
	}
	if err := json.Unmarshal([]byte(selector), &p.Selector); err != nil {
		return Policy{}, err
	}
	if p.Action == "mirror" {
		if err := p.loadTargets(ctx, d); err != nil {
			return Policy{}, err
		}
	}
	if err := populateDeleteState(ctx, d, &p); err != nil {
		return Policy{}, err
	}
	return p, nil
}

func SetPolicyEnabled(ctx context.Context, d *db.DB, id int64, enabled bool) error {
	result, err := d.Exec(ctx, `UPDATE slm_policies SET enabled = ? WHERE id = ? AND NOT deleting AND NOT EXISTS(SELECT 1 FROM slm_jobs WHERE policy_id=slm_policies.id AND action='break' AND state IN ('pending','running'))`, enabled, id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	return nil
}

// ErrPolicyNotFound means no policy row has the given id (already deleted, being deleted, or a stale page).
var ErrPolicyNotFound = errors.New("policy not found")

func DeletePolicy(ctx context.Context, d *db.DB, id int64) error {
	return d.InTx(ctx, func(tx *db.Tx) error { return deletePolicyTx(ctx, tx, id, false) })
}

// DeleteMirrorKeepFiles removes a mirror policy and its destinations. Verified copies stay on their storage as retained
// replicas; nothing is queued for deletion.
func DeleteMirrorKeepFiles(ctx context.Context, d *db.DB, id int64) error {
	return d.InTx(ctx, func(tx *db.Tx) error { return deletePolicyTx(ctx, tx, id, true) })
}

// deletePolicyTx marks the policy deleted and keeps its record until PurgePolicy. The policy stops at once.
func deletePolicyTx(ctx context.Context, tx *db.Tx, id int64, keepFiles bool) error {
	var plans int
	if err := tx.QueryRow(ctx, "UPDATE slm_policies SET enabled=FALSE, deleting=TRUE, approved_revision=NULL WHERE id=? AND NOT deleting RETURNING id", id).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPolicyNotFound
		}
		return err
	}
	if keepFiles {
		var action string
		if err := tx.QueryRow(ctx, "SELECT action FROM slm_policies WHERE id=?", id).Scan(&action); err != nil {
			return err
		}
		if action != "mirror" {
			return fmt.Errorf("only a mirror policy can keep its files")
		}
		// Queued copies are cancelled. A running one would land after the policy is deleted: refuse until it finishes.
		now := time.Now().Unix()
		if _, err := tx.Exec(ctx, `UPDATE slm_jobs SET state='failed', finished_at=?, last_error='mirror deleted, files kept', lease_owner='', lease_until=0
			WHERE policy_id=? AND action='copy' AND (state='pending' OR (state='running' AND lease_until<=?))`, now, id, now); err != nil {
			return err
		}
		var active int
		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM slm_jobs WHERE policy_id=? AND state IN ('pending','running')", id).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			return fmt.Errorf("mirror policy has %d active copy jobs", active)
		}
		if err := detachMirror(ctx, tx, id); err != nil {
			return err
		}
		// Approved previews of a deleted mirror go with it, as in the delete-with-mirrors path.
		if _, err := tx.Exec(ctx, "DELETE FROM slm_plans WHERE policy_id=?", id); err != nil {
			return err
		}
		// The bytes stay on their storage; the database forgets them.
		if _, err := tx.Exec(ctx, `DELETE FROM slm_copies WHERE role='replica' AND EXISTS (SELECT 1 FROM slm_jobs j
			WHERE j.policy_id=? AND j.action='copy' AND j.generation_id=slm_copies.generation_id
			AND j.destination_id=slm_copies.storage_id AND j.object_key=slm_copies.object_key)`, id); err != nil {
			return err
		}
	}
	// A mirror policy goes only after its destinations are removed: by BreakMirror, QueueMirrorDeletion or keepFiles.
	var mirrorDests int64
	if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM slm_policy_destinations d JOIN slm_policies p ON p.id=d.policy_id WHERE d.policy_id=? AND p.action='mirror'", id).Scan(&mirrorDests); err != nil {
		return err
	}
	if mirrorDests > 0 {
		return fmt.Errorf("mirror policy still has %d destinations: break the mirror first", mirrorDests)
	}
	if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM slm_plans WHERE policy_id=?", id).Scan(&plans); err != nil {
		return err
	}
	if plans != 0 {
		return fmt.Errorf("policy has previews; remove them first")
	}
	_, err := tx.Exec(ctx, "DELETE FROM slm_policy_destinations WHERE policy_id=?", id)
	return err
}

// openJob matches jobs a deleted policy still waits for. A copy cancelled by the deletion stays failed for good.
const openJob = `state<>'done' AND NOT (action='copy' AND state='failed')`

// PurgePolicy removes a deleted policy's record and its job history. Refused until it is deleted and every delete job
// is done, so no replica is left without its record.
func PurgePolicy(ctx context.Context, d *db.DB, id int64) error {
	return d.InTx(ctx, func(tx *db.Tx) error {
		var deleting bool
		if err := tx.QueryRow(ctx, "SELECT deleting FROM slm_policies WHERE id=?", id).Scan(&deleting); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrPolicyNotFound
			}
			return err
		}
		if !deleting {
			return fmt.Errorf("policy is not deleted: delete it first")
		}
		var open int
		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM slm_jobs WHERE policy_id=? AND "+openJob, id).Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return fmt.Errorf("policy still has %d jobs not done", open)
		}
		// Delete jobs are queued only after the copies settle: never forget a replica that has none yet.
		var replicas int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies c JOIN slm_jobs j ON j.generation_id=c.generation_id AND j.destination_id=c.storage_id AND j.object_key=c.object_key
			WHERE j.policy_id=? AND j.action='copy' AND c.role='replica' AND c.state='verified'`, id).Scan(&replicas); err != nil {
			return err
		}
		if replicas > 0 {
			return fmt.Errorf("policy still has %d replicas to delete", replicas)
		}
		if _, err := tx.Exec(ctx, "DELETE FROM slm_plans WHERE policy_id=?", id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE slm_jobs SET policy_id=NULL WHERE policy_id=?", id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "DELETE FROM slm_policies WHERE id=?", id)
		return err
	})
}

// PlanPolicyJSON returns the policy as it was when the plan was created; "" for plans made before snapshots.
func PlanPolicyJSON(ctx context.Context, d *db.DB, planID int64) (string, error) {
	var snapshot string
	err := d.QueryRow(ctx, "SELECT policy_json FROM slm_plans WHERE id=?", planID).Scan(&snapshot)
	return snapshot, err
}

// populateDeleteState sets Deleting, and Deleted once no job of the policy is left open.
func populateDeleteState(ctx context.Context, d *db.DB, p *Policy) error {
	if err := d.QueryRow(ctx, "SELECT deleting FROM slm_policies WHERE id=?", p.ID).Scan(&p.Deleting); err != nil {
		return err
	}
	if !p.Deleting {
		return nil
	}
	var open int
	if err := d.QueryRow(ctx, "SELECT COUNT(*) FROM slm_jobs WHERE policy_id=? AND "+openJob, p.ID).Scan(&open); err != nil {
		return err
	}
	p.Deleted = open == 0
	return nil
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
	// The policy as it was for this run, without runtime state, so two runs can be compared.
	snapshot := p
	snapshot.Retained = nil
	snapshot.Health, snapshot.ScanError, snapshot.Breaking, snapshot.Cursor, snapshot.LastScan = "", "", "", 0, 0
	snapshot.Destinations = append([]Destination(nil), p.Destinations...)
	for i := range snapshot.Destinations {
		snapshot.Destinations[i].Health = ""
	}
	policyJSON, err := json.Marshal(snapshot)
	if err != nil {
		return Plan{}, err
	}
	err = d.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO slm_plans (policy_id, policy_revision, scope_digest, summary, policy_json)
		VALUES (?, ?, ?, ?, ?) RETURNING id`, plan.PolicyID, plan.PolicyRevision, plan.ScopeDigest, string(summary), string(policyJSON)).Scan(&plan.ID); err != nil {
			return err
		}
		// A newer plan replaces every older plan of this policy: mark them obsolete and fail their queued copies.
		now := time.Now().Unix()
		if _, err := tx.Exec(ctx, `UPDATE slm_plans SET obsolete_at=? WHERE policy_id=? AND id<>? AND obsolete_at=0`, now, plan.PolicyID, plan.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE slm_jobs SET state='failed', finished_at=?, last_error=?, lease_owner='', lease_until=0
		WHERE policy_id=? AND action='copy' AND state='pending' AND dedupe_key LIKE ? AND dedupe_key NOT LIKE ?`,
			now, fmt.Sprintf("superseded by plan %d", plan.ID), plan.PolicyID, "slm-plan-%", fmt.Sprintf("slm-plan-%d-%%", plan.ID))
		return err
	})
	if err != nil {
		return Plan{}, err
	}
	return plan, nil
}

func ApprovePlan(ctx context.Context, d *db.DB, planID int64, p Policy, entries []files.Entry, actor int64) error {
	var policyID, revision, obsolete int64
	var digest string
	if err := d.QueryRow(ctx, `SELECT policy_id, policy_revision, scope_digest, obsolete_at FROM slm_plans WHERE id = ?`, planID).Scan(&policyID, &revision, &digest, &obsolete); err != nil {
		return err
	}
	if obsolete != 0 {
		return fmt.Errorf("plan is obsolete: a newer plan exists for this policy")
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
	return d.InTx(ctx, func(tx *db.Tx) error {
		if p.Action == "mirror" {
			if err := lockTarget(ctx, tx, p, false, false); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "UPDATE slm_policies SET approved_revision=revision WHERE id=?", p.ID); err != nil {
				return err
			}
		}
		var id int64
		return tx.QueryRow(ctx, `UPDATE slm_plans SET approved_by=?, approved_at=? WHERE id=? AND approved_at IS NULL RETURNING id`, actor, time.Now().Unix(), planID).Scan(&id)
	})
}

func BuildPinnedPlan(ctx context.Context, d *db.DB, p Policy, entries []files.Entry) (Plan, error) {
	if p.SourceScope == "home" {
		rows, err := d.Query(ctx, `SELECT DISTINCT home_storage_id FROM users WHERE home_storage_id IS NOT NULL`)
		if err != nil {
			return Plan{}, err
		}
		home := map[int64]bool{}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return Plan{}, err
			}
			home[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Plan{}, err
		}
		rows.Close()
		var filtered []files.Entry
		for _, entry := range entries {
			if home[entry.StorageID] {
				filtered = append(filtered, entry)
			}
		}
		entries = filtered
	}
	if p.Action == "mirror" {
		rows, err := d.Query(ctx, "SELECT id FROM storages WHERE slm_only")
		if err != nil {
			return Plan{}, err
		}
		hidden := map[int64]bool{}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return Plan{}, err
			}
			hidden[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Plan{}, err
		}
		var eligible []files.Entry
		for _, e := range entries {
			if !hidden[e.StorageID] {
				eligible = append(eligible, e)
			}
		}
		entries = eligible
	}
	plan, err := BuildPlan(p, entries)
	if err != nil {
		return Plan{}, err
	}
	// Loaded once: a query per file takes minutes on a large tree.
	pins, err := loadPins(ctx, d)
	if err != nil {
		return Plan{}, err
	}
	filtered := plan.Decisions[:0]
	for _, decision := range plan.Decisions {
		if (decision.Action == "tier" || decision.Action == "retire") && pins.covers(decision.Storage, decision.Path) {
			continue
		}
		filtered = append(filtered, decision)
	}
	plan.Decisions = filtered
	if p.Action == "mirror" {
		for _, dst := range p.targets() {
			p.DestinationID, p.DestinationPrefix = dst.StorageID, dst.Prefix
			owners, err := mirrorOwners(ctx, d, p)
			if err != nil {
				return Plan{}, err
			}
			for _, decision := range plan.Decisions {
				if owner := owners[fileKey{decision.Storage, decision.Path}]; owner != 0 {
					return Plan{}, fmt.Errorf("%s already mirrored to storage %d by policy %d; one mirror policy per file and destination", decision.Path, p.DestinationID, owner)
				}
			}
		}
	}
	if p.MinimumCopies > 1 {
		replicas, err := verifiedReplicas(ctx, d)
		if err != nil {
			return Plan{}, err
		}
		for _, decision := range plan.Decisions {
			if decision.Action != "tier" && decision.Action != "retire" {
				continue
			}
			if have := replicas[fileKey{decision.Storage, decision.Path}] + 1; have < p.MinimumCopies {
				return Plan{}, fmt.Errorf("minimum copies unavailable for %s: have %d, need %d", decision.Path, have, p.MinimumCopies)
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

// populateBreakProgress summarises the delete jobs queued by BreakMirror or QueueMirrorDeletion for one policy.
func populateBreakProgress(ctx context.Context, d *db.DB, p *Policy) error {
	rows, err := d.Query(ctx, `SELECT action, state, COUNT(*) FROM slm_jobs WHERE policy_id=? AND action IN ('break','delete') GROUP BY action, state`, p.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var total, done, pending, running, failed int
	verb := "Breaking mirror"
	for rows.Next() {
		var action, state string
		var n int
		if err := rows.Scan(&action, &state, &n); err != nil {
			return err
		}
		if action == "delete" {
			verb = "Deleting policy"
		}
		total += n
		switch state {
		case "done":
			done += n
		case "pending":
			pending += n
		case "running":
			running += n
		case "failed":
			failed += n
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if total > 0 {
		p.Breaking = fmt.Sprintf("%s: %d of %d copies deleted · %d pending · %d running · %d failed", verb, done, total, pending, running, failed)
	}
	return nil
}

func verifiedReplicas(ctx context.Context, d *db.DB) (map[fileKey]int, error) {
	rows, err := d.Query(ctx, `SELECT g.source_storage_id, g.source_path, COUNT(*) FROM slm_copies c JOIN slm_generations g ON g.id = c.generation_id
		WHERE c.state = 'verified' AND g.source_storage_id IS NOT NULL GROUP BY g.source_storage_id, g.source_path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[fileKey]int{}
	for rows.Next() {
		var k fileKey
		var n int
		if err := rows.Scan(&k.storage, &k.path, &n); err != nil {
			return nil, err
		}
		counts[k] = n
	}
	return counts, rows.Err()
}
