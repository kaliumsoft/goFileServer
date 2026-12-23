package slm

import (
	"context"
	"fmt"
	"io/fs"
	"ncclone/internal/db"
	"sort"
	"strings"
)

type Destination struct {
	StorageID int64  `json:"storage_id"`
	Prefix    string `json:"prefix"`
	Priority  int    `json:"priority"`
	Role      string `json:"role"`
	IdleDays  int    `json:"idle_days,omitempty"`
	Health    string `json:"health,omitempty"`
}

func (p Policy) targets() []Destination {
	if (p.Action == "mirror" || p.Action == "tier") && len(p.Destinations) > 0 {
		return p.Destinations
	}
	return []Destination{{StorageID: p.DestinationID, Prefix: p.DestinationPrefix, Priority: 1, Role: "required", IdleDays: p.GraceDays}}
}

func (p *Policy) normalizeTargets() error {
	if p.Action == "tier" {
		if p.GraceDays <= 0 {
			p.GraceDays = 14
		}
		p.Destinations = append([]Destination(nil), p.targets()...)
		if len(p.Destinations) > 10 {
			return fmt.Errorf("tier policy accepts at most 10 destinations")
		}
		seen := map[int64]bool{}
		for i := range p.Destinations {
			t := &p.Destinations[i]
			t.Health = ""
			if t.StorageID <= 0 || seen[t.StorageID] {
				return fmt.Errorf("choose a distinct storage for each tier destination")
			}
			seen[t.StorageID] = true
			if t.Priority == 0 {
				t.Priority = i + 1
			}
			if t.IdleDays <= 0 {
				return fmt.Errorf("tier destination idle days must be positive")
			}
			if t.Role != "" && t.Role != "required" {
				return fmt.Errorf("tier destination role must be required")
			}
			t.Role = "required"
		}
		sort.Slice(p.Destinations, func(i, j int) bool { return p.Destinations[i].Priority < p.Destinations[j].Priority })
		for i, t := range p.Destinations {
			if t.Priority < 1 || i > 0 && t.Priority == p.Destinations[i-1].Priority {
				return fmt.Errorf("destination priorities must be positive and unique")
			}
		}
		if p.MinimumCopies == 0 {
			p.MinimumCopies = 1
		}
		if p.MinimumCopies < 1 {
			return fmt.Errorf("minimum copies must be positive")
		}
		return nil
	}
	if p.Action != "mirror" {
		p.Destinations = nil
		return nil
	}
	p.Destinations = append([]Destination(nil), p.targets()...)
	seen := map[int64]bool{}
	required := 0
	for i := range p.Destinations {
		t := &p.Destinations[i]
		t.Health = ""
		if t.StorageID <= 0 || seen[t.StorageID] {
			return fmt.Errorf("choose a distinct storage for each mirror destination")
		}
		seen[t.StorageID] = true
		if t.Priority == 0 {
			t.Priority = i + 1
		}
		switch t.Role {
		case "", "required":
			t.Role = "required"
			required++
		case "secondary", "optional":
		default:
			return fmt.Errorf("invalid destination role")
		}
	}
	sort.Slice(p.Destinations, func(i, j int) bool { return p.Destinations[i].Priority < p.Destinations[j].Priority })
	for i, t := range p.Destinations {
		if t.Priority < 1 || i > 0 && t.Priority == p.Destinations[i-1].Priority {
			return fmt.Errorf("destination priorities must be positive and unique")
		}
	}
	required = max(1, required)
	if p.MinimumCopies == 0 {
		p.MinimumCopies = required
	}
	if p.MinimumCopies < required || p.MinimumCopies > len(p.Destinations) {
		return fmt.Errorf("minimum copies must be between %d and %d", required, len(p.Destinations))
	}
	return nil
}

func validateTarget(ctx context.Context, tx *db.Tx, t *Destination) error {
	t.Prefix = strings.Trim(strings.TrimSpace(t.Prefix), "/")
	if v := t.Prefix; v != "" && (!fs.ValidPath(v) || strings.ContainsAny(v, "\\:\x00") || strings.Contains("/"+v+"/", "/.ncc/") || v == ".") {
		return fmt.Errorf("invalid destination prefix")
	}
	if t.StorageID != 0 {
		var ok bool
		if err := tx.QueryRow(ctx, "SELECT slm_only FROM storages WHERE id=?", t.StorageID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("destination storage is not marked for SLM use")
		}
	}
	return nil
}

func (p *Policy) loadDestinations(ctx context.Context, d *db.DB) error {
	query := "SELECT storage_id,prefix,priority,role FROM slm_policy_destinations WHERE policy_id=? ORDER BY priority"
	if p.Action == "tier" {
		query = "SELECT storage_id,prefix,priority,role,idle_days FROM slm_policy_destinations WHERE policy_id=? ORDER BY priority"
	}
	rows, err := d.Query(ctx, query, p.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t Destination
		var err error
		if p.Action == "tier" {
			err = rows.Scan(&t.StorageID, &t.Prefix, &t.Priority, &t.Role, &t.IdleDays)
		} else {
			err = rows.Scan(&t.StorageID, &t.Prefix, &t.Priority, &t.Role)
		}
		if err != nil {
			return err
		}
		p.Destinations = append(p.Destinations, t)
	}
	return rows.Err()
}

func (p *Policy) loadTargets(ctx context.Context, d *db.DB) error {
	if err := p.loadDestinations(ctx, d); err != nil {
		return err
	}
	if p.Action == "tier" {
		rows, err := d.Query(ctx, `SELECT c.storage_id,COUNT(*),CAST(COALESCE(SUM(t.size),0) AS BIGINT) FROM slm_tiered t
			JOIN slm_copies c ON c.id=t.copy_id WHERE t.released AND EXISTS(SELECT 1 FROM slm_jobs j WHERE j.generation_id=c.generation_id AND j.action='tier' AND j.policy_id=?) GROUP BY c.storage_id`, p.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, count, size int64
			if err := rows.Scan(&id, &count, &size); err != nil {
				return err
			}
			for i := range p.Destinations {
				if p.Destinations[i].StorageID == id {
					p.Destinations[i].Health = fmt.Sprintf("%d files · %d bytes", count, size)
				}
			}
		}
		return rows.Err()
	}
	return nil
}

func checkTierDestinationRemoval(ctx context.Context, tx *db.Tx, p Policy) error {
	if p.ID == 0 {
		return nil
	}
	var action string
	if err := tx.QueryRow(ctx, `SELECT action FROM slm_policies WHERE id=?`, p.ID).Scan(&action); err != nil {
		return err
	}
	if action != "tier" {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT storage_id,prefix FROM slm_policy_destinations WHERE policy_id=?`, p.ID)
	if err != nil {
		return err
	}
	type target struct {
		id     int64
		prefix string
	}
	var old []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.id, &t.prefix); err != nil {
			rows.Close()
			return err
		}
		old = append(old, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, t := range old {
		kept := action == p.Action && containsTarget(p.Destinations, t.id, t.prefix)
		if kept {
			continue
		}
		var used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_tiered t JOIN slm_copies c ON c.id=t.copy_id WHERE c.storage_id=? AND c.role='tier')`, t.id).Scan(&used); err != nil {
			return err
		}
		if used {
			return fmt.Errorf("tier destination %d still holds tiered data; drain it before removal", t.id)
		}
	}
	return nil
}

func containsTarget(targets []Destination, id int64, prefix string) bool {
	for _, t := range targets {
		if t.StorageID == id && t.Prefix == prefix {
			return true
		}
	}
	return false
}
