package slm

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

// Health reads every file, so a result is reused for a short while. A policy change gets a new key.
const healthTTL = 30 * time.Second

type healthKey struct {
	db           *db.DB
	id, revision int64
	enabled      bool
	scanError    string
}

type healthValue struct {
	at           time.Time
	health       string
	destinations []string
	retained     []Retained
}

var healthCache sync.Map // healthKey -> healthValue

var healthRefreshing sync.Map // healthKey -> in progress

// cachedMirrorHealth fills the health and retained copies of a mirror. Both read every file, so only the first
// request waits for them: afterwards an old value is shown while one refresh runs in the background.
func cachedMirrorHealth(ctx context.Context, d *db.DB, p *Policy) error {
	key := healthKey{d, p.ID, p.Revision, p.Enabled, p.ScanError}
	if v, ok := healthCache.Load(key); ok {
		if c := v.(healthValue); len(c.destinations) == len(p.Destinations) {
			p.Health, p.Retained = c.health, c.retained
			for i := range p.Destinations {
				p.Destinations[i].Health = c.destinations[i]
			}
			if _, busy := healthRefreshing.LoadOrStore(key, true); time.Since(c.at) >= healthTTL && !busy {
				copied := *p
				copied.Destinations = append([]Destination(nil), p.Destinations...)
				go func() {
					defer healthRefreshing.Delete(key)
					if err := storeHealth(context.WithoutCancel(ctx), d, key, &copied); err != nil {
						slog.WarnContext(ctx, "mirror health", "policy", copied.ID, "err", err)
					}
				}()
			} else if !busy {
				healthRefreshing.Delete(key)
			}
			return nil
		}
	}
	return storeHealth(ctx, d, key, p)
}

func storeHealth(ctx context.Context, d *db.DB, key healthKey, p *Policy) error {
	if err := populateMirrorHealth(ctx, d, p); err != nil {
		return err
	}
	var err error
	if p.Retained, err = retainedCopies(ctx, d, *p); err != nil {
		return err
	}
	var copies, bytes int64
	for _, r := range p.Retained {
		copies, bytes = copies+r.Copies, bytes+r.Bytes
	}
	if copies > 0 {
		p.Health += fmt.Sprintf(" · %d retained replicas (%d bytes)", copies, bytes)
	}
	c := healthValue{at: time.Now(), health: p.Health, retained: p.Retained}
	for _, dst := range p.Destinations {
		c.destinations = append(c.destinations, dst.Health)
	}
	healthCache.Store(key, c)
	return nil
}

func populateMirrorHealth(ctx context.Context, d *db.DB, p *Policy) error {
	if p.Action != "mirror" {
		return nil
	}
	query := `SELECT f.id,f.storage_id,f.path,f.size,COALESCE(j.destination_id,0),
 COALESCE(j.destination_prefix,''),c.id IS NOT NULL,COALESCE(j.state,''),
 COALESCE(j.last_error,''),COALESCE(j.finished_at,0),COALESCE(j.next_run,0)
 FROM filecache f JOIN storages s ON s.id=f.storage_id
 LEFT JOIN (slm_generations g JOIN slm_jobs j ON j.generation_id=g.id AND j.policy_id=? AND j.action='copy')
 ON g.source_storage_id=f.storage_id AND g.source_path=f.path AND g.source_etag=f.etag
 LEFT JOIN slm_copies c ON c.generation_id=g.id AND c.storage_id=j.destination_id
 AND c.object_key=j.object_key AND c.state='verified'
 WHERE NOT f.is_dir AND NOT s.slm_only AND s.kind<>'removed'`
	args := []any{p.ID}
	switch p.SourceScope {
	case "home":
		query += " AND EXISTS(SELECT 1 FROM users WHERE home_storage_id=f.storage_id)"
	case "storage":
		query += " AND f.storage_id=?"
		args = append(args, p.StorageID)
	}
	rows, err := d.Query(ctx, query+" ORDER BY f.id", args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	type stats struct {
		files, bytes, pending, failures, last, retry int64
		due                                          bool
	}
	totals := map[int64]*stats{}
	targets := map[int64]Destination{}
	required := 0
	for _, dst := range p.Destinations {
		totals[dst.StorageID] = &stats{}
		targets[dst.StorageID] = dst
		if dst.Role == "required" {
			required++
		}
	}
	seen := map[int64]bool{}
	now := time.Now().Unix()
	var current int64
	var matched, protected, missing, mandatory int
	var requiredMissing bool
	finish := func() {
		if current == 0 {
			return
		}
		matched++
		if len(seen) == 0 {
			missing++
		}
		if mandatory < required {
			requiredMissing = true
		} else if len(seen) >= max(1, p.MinimumCopies) {
			protected++
		}
		clear(seen)
		mandatory = 0
	}
	for rows.Next() {
		var e files.Entry
		var id, sid, finished, next int64
		var prefix, state, message string
		var verified bool
		if err := rows.Scan(&id, &e.StorageID, &e.Path, &e.Size, &sid, &prefix, &verified, &state, &message, &finished, &next); err != nil {
			return err
		}
		if id != current {
			if !matches(*p, e) {
				continue
			}
			finish()
			current = id
		}
		dst, ok := targets[sid]
		if !ok || dst.Prefix != prefix {
			continue
		}
		t := totals[sid]
		if verified {
			t.last = max(t.last, finished)
			if !seen[sid] {
				seen[sid] = true
				t.files++
				t.bytes += e.Size
				if dst.Role == "required" {
					mandatory++
				}
			}
		}
		if state == "pending" || state == "running" {
			t.pending++
		}
		if message != SupersededMessage && message != TierStoppedMessage && state == "pending" {
			if next <= now {
				t.due = true
			} else if t.retry == 0 || next < t.retry {
				t.retry = next
			}
		}
		if message != SupersededMessage && message != TierStoppedMessage && (message != "" || state == "failed") {
			t.failures++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	finish()
	stamp := func(v int64) string {
		if v == 0 {
			return "never"
		}
		return time.Unix(v, 0).UTC().Format(time.RFC3339)
	}
	nextRetry := func(t *stats) string {
		switch {
		case t.pending == 0:
			return "none"
		case t.due:
			return "due now"
		case t.retry > 0:
			return stamp(t.retry)
		}
		return "running"
	}
	status := "healthy"
	for i, dst := range p.Destinations {
		t := totals[dst.StorageID]
		if t.failures > 0 && int(t.files) == matched {
			status = "degraded"
		} else if int(t.files) < matched && status == "healthy" {
			status = "protected"
		}
		p.Destinations[i].Health = fmt.Sprintf("%d files (%d bytes) · %d pending · %d failures · last copy %s · next retry %s", t.files, t.bytes, t.pending, t.failures, stamp(t.last), nextRetry(t))
	}
	switch {
	case !p.Enabled:
		status = "paused"
	case missing > 0:
		status = "unprotected"
	case requiredMissing:
		status = "degraded"
	case protected < matched:
		status = "under-replicated"
	case p.ScanError != "":
		status = "degraded"
	}
	p.Health = fmt.Sprintf("%s · %d/%d protected · last scan %s", status, protected, matched, stamp(p.LastScan))
	return nil
}
