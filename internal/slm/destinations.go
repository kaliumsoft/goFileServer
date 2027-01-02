package slm

import (
	"context"
	"fmt"
	"io/fs"
	"kaliumstorage/internal/db"
	"kaliumstorage/internal/storage"
	"sort"
	"strings"
)

type Destination struct {
	StorageID int64  `json:"storage_id"`
	Prefix    string `json:"prefix"`
	Priority  int    `json:"priority"`
	Role      string `json:"role"`
	Health    string `json:"health,omitempty"`
}

func (p Policy) targets() []Destination {
	if p.Action == "mirror" && len(p.Destinations) > 0 {
		return p.Destinations
	}
	return []Destination{{StorageID: p.DestinationID, Prefix: p.DestinationPrefix, Priority: 1, Role: "required"}}
}

func (p *Policy) normalizeTargets() error {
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
	if v := t.Prefix; v != "" && (!fs.ValidPath(v) || strings.ContainsAny(v, "\\:\x00") || strings.Contains("/"+v+"/", "/"+storage.Internal+"/") || strings.Contains("/"+v+"/", "/"+storage.LegacyInternal+"/") || v == ".") {
		return fmt.Errorf("invalid destination prefix")
	}
	if t.StorageID != 0 {
		var ok bool
		if err := tx.QueryRow(ctx, "SELECT slm_only AND kind<>'removed' FROM storages WHERE id=?", t.StorageID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("destination storage is not marked for SLM use")
		}
	}
	return nil
}

func (p *Policy) loadTargets(ctx context.Context, d *db.DB) error {
	rows, err := d.Query(ctx, "SELECT storage_id,prefix,priority,role FROM slm_policy_destinations WHERE policy_id=? ORDER BY priority", p.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t Destination
		if err := rows.Scan(&t.StorageID, &t.Prefix, &t.Priority, &t.Role); err != nil {
			return err
		}
		p.Destinations = append(p.Destinations, t)
	}
	return rows.Err()
}
