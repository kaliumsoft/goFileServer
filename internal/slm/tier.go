package slm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/storage"
)

// tierPage bounds the files one policy queues, and releases, in one page.
const tierPage = 1000

// coldFile selects files f that a tier policy may move now: no read or write since the cutoff, enough other verified
// copies of this version, and room to gain. Its arguments come from coldArgs.
const coldFile = ` NOT f.is_dir AND f.size > 0 AND f.path NOT LIKE '` + storage.Internal + `/%' AND f.mtime <= ?
 AND (SELECT MAX(b.last_at) FROM slm_access_buckets b WHERE b.file_id = f.id) <= ?
 AND 1 + (SELECT COUNT(DISTINCT m.storage_id) FROM slm_copies m JOIN slm_generations mg ON mg.id = m.generation_id
  WHERE mg.source_storage_id = f.storage_id AND mg.source_path = f.path AND mg.source_etag = f.etag
  AND m.role = 'replica' AND m.state = 'verified' AND m.deleted_at = 0 AND m.storage_id <> ?) >= ?`

func (p Policy) coldArgs(now int64) []any {
	cutoff := now - days(p.GraceDays)
	return []any{cutoff, cutoff, p.DestinationID, p.MinimumCopies}
}

// days converts policy days to seconds.
func days(n int) int64 { return int64(float64(n) * 24 * 60 * 60 / slmTimeScale()) }

// liveTier matches tier policies p that may move files: enabled, and approved as they are now.
const liveTier = `p.action = 'tier' AND p.enabled AND NOT p.deleting AND p.approved_revision = p.revision`

// tier runs every approved tier policy once: it queues copies of cold files, deletes the source of those copied
// before, and removes tier objects nothing refers to.
func (w Worker) tier(ctx context.Context) error {
	d := w.Queue.DB
	// A blocked migration or drain must not stop the other policies.
	migrationErr := w.progressTierSourceMigration(ctx)
	_, drainErr := w.progressTierDrain(ctx)
	errs := []error{migrationErr, drainErr}
	// Access is recorded as long as a tier policy has ever been approved: a pause must not leave a gap in the history.
	var approved bool
	if err := d.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_policies WHERE action = 'tier' AND approved_revision IS NOT NULL)`).Scan(&approved); err != nil {
		return err
	}
	w.Files.SetTiering(approved)
	now := time.Now()
	// A job whose worker stopped is ended too: it is not claimed again while its policy is stopped.
	if _, err := d.Exec(ctx, `UPDATE slm_jobs SET state = 'failed', finished_at = ?, last_error = ?, lease_owner = '', lease_until = 0
		WHERE action = 'tier' AND (state = 'pending' OR state = 'running' AND lease_until <= ?) AND policy_id IS NOT NULL
		AND NOT EXISTS(SELECT 1 FROM slm_policies p WHERE p.id = slm_jobs.policy_id AND p.revision = slm_jobs.policy_revision AND `+liveTier+`)`, now.Unix(), TierStoppedMessage, now.Unix()); err != nil {
		return err
	}
	errs = append(errs, w.sweepTier(ctx))
	if !approved {
		return errors.Join(errs...)
	}
	if _, err := d.Exec(ctx, `UPDATE slm_policies SET tier_since = ? WHERE action = 'tier' AND approved_revision IS NOT NULL AND tier_since = 0`, now.Unix()); err != nil {
		return err
	}
	// A file never seen (added on disk, copied, or from before the recording) starts its idle time now.
	if _, err := d.Exec(ctx, `INSERT INTO slm_access_buckets (file_id, day, reads, last_at)
		SELECT f.id, CAST(? AS TEXT), 0, CAST(? AS BIGINT) FROM filecache f JOIN storages s ON s.id = f.storage_id
		WHERE NOT f.is_dir AND NOT s.slm_only AND s.kind<>'removed' AND f.path NOT LIKE '`+storage.Internal+`/%'
		AND NOT EXISTS(SELECT 1 FROM slm_access_buckets b WHERE b.file_id = f.id)
		ON CONFLICT (file_id, day) DO NOTHING`, now.UTC().Format("2006-01-02"), now.Unix()); err != nil {
		return err
	}
	rows, err := d.Query(ctx, `SELECT p.id, p.tier_since FROM slm_policies p WHERE `+liveTier+` ORDER BY p.priority DESC, p.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var due []int64
	since := map[int64]int64{}
	for rows.Next() {
		var id, at int64
		if err := rows.Scan(&id, &at); err != nil {
			return err
		}
		due, since[id] = append(due, id), at
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, id := range due {
		p, err := LoadPolicy(ctx, d, id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if now.Unix()-since[id] < days(p.targets()[0].IdleDays) {
			continue
		}
		pins, err := loadPins(ctx, d)
		if err != nil {
			return err
		}
		err = errors.Join(w.releaseTier(ctx, p, pins), queueTier(ctx, d, p, pins, now.Unix()))
		if err != nil {
			errs = append(errs, fmt.Errorf("tier policy %d: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// queueTier queues a verified copy of every cold file that has none yet.
func queueTier(ctx context.Context, d *db.DB, p Policy, pins pinSet, now int64) error {
	if len(p.Destinations) > 1 {
		return queueOrderedTier(ctx, d, p, pins, now)
	}
	query := `SELECT f.id, f.storage_id, f.path, f.size, f.mtime, f.etag FROM filecache f JOIN storages s ON s.id = f.storage_id
		WHERE` + coldFile + ` AND NOT s.slm_only AND s.kind<>'removed' AND f.id > ?
		AND NOT EXISTS(SELECT 1 FROM slm_tiered t WHERE t.storage_id = f.storage_id AND t.path = f.path)
		AND NOT EXISTS(SELECT 1 FROM slm_generations g JOIN slm_jobs j ON j.generation_id = g.id
			WHERE g.source_storage_id = f.storage_id AND g.source_path = f.path AND j.action = 'tier' AND j.state IN ('pending','running'))`
	switch p.SourceScope {
	case "home":
		query += " AND EXISTS(SELECT 1 FROM users WHERE home_storage_id = f.storage_id)"
	case "storage":
		query += fmt.Sprintf(" AND f.storage_id = %d", p.StorageID)
	}
	for after := int64(0); ; {
		rows, err := d.Query(ctx, query+fmt.Sprintf(" ORDER BY f.id LIMIT %d", tierPage), append(p.coldArgs(now), after)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		n := 0
		var items []copyItem
		for rows.Next() {
			var e files.Entry
			if err := rows.Scan(&e.ID, &e.StorageID, &e.Path, &e.Size, &e.MTime, &e.ETag); err != nil {
				return err
			}
			n, after = n+1, e.ID
			if matches(p, e) && !pins.covers(e.StorageID, e.Path) {
				items = append(items, copyItem{e, fmt.Sprintf("tier:%d:%d:%s:%s:%d", p.ID, e.ID, e.ETag, e.Path, now)})
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if len(items) > 0 {
			if err := d.InTx(ctx, func(tx *db.Tx) error {
				if err := lockTarget(ctx, tx, p, true, false); err != nil {
					return err
				}
				return insertCopies(ctx, tx, p, items)
			}); err != nil {
				return err
			}
		}
		if n < tierPage {
			return nil
		}
	}
}

// tierLevel returns zero for the source and one-based levels for destinations.
func tierLevel(targets []Destination, current int64) int {
	for i, dst := range targets {
		if dst.StorageID == current {
			return i + 1
		}
	}
	return 0
}

func (p Policy) tierIdleStart(entered, last, mtime int64) int64 {
	if entered == 0 {
		return max(p.tierSince, last, mtime)
	}
	return max(entered, last)
}

func queueOrderedTier(ctx context.Context, d *db.DB, p Policy, pins pinSet, now int64) error {
	targets := p.targets()
	// next is the storage a file moves to from the one it is on, as tierLevel has it; 0 after the last tier. A mirror
	// there is no copy of its own once the file has moved.
	next := "CASE COALESCE(c.storage_id,f.storage_id)"
	for i, dst := range targets {
		var after int64
		if i+1 < len(targets) {
			after = targets[i+1].StorageID
		}
		next += fmt.Sprintf(" WHEN %d THEN %d", dst.StorageID, after)
	}
	next += fmt.Sprintf(" ELSE %d END", targets[0].StorageID)
	query := `SELECT f.id,f.storage_id,f.path,f.size,f.mtime,f.etag,COALESCE(t.entered_at,0),
		COALESCE(c.storage_id,f.storage_id),COALESCE(MAX(b.last_at),0),
		1+(SELECT COUNT(DISTINCT m.storage_id) FROM slm_copies m JOIN slm_generations g ON g.id=m.generation_id
		WHERE g.source_storage_id=f.storage_id AND g.source_path=f.path AND g.source_etag=f.etag AND m.role='replica' AND m.state='verified' AND m.deleted_at=0 AND m.storage_id<>` + next + `)
		FROM filecache f JOIN storages s ON s.id=f.storage_id
		LEFT JOIN slm_tiered t ON t.storage_id=f.storage_id AND t.path=f.path AND t.released
		LEFT JOIN slm_copies c ON c.id=t.copy_id
		LEFT JOIN slm_access_buckets b ON b.file_id=f.id
		WHERE NOT f.is_dir AND f.size>0 AND f.path NOT LIKE '` + storage.Internal + `/%' AND NOT s.slm_only AND s.kind<>'removed' AND f.id>?
		AND NOT EXISTS(SELECT 1 FROM slm_jobs j JOIN slm_generations g ON g.id=j.generation_id
			WHERE g.source_storage_id=f.storage_id AND g.source_path=f.path AND j.action='tier' AND j.state IN ('pending','running'))`
	if p.SourceScope == "home" {
		query += " AND EXISTS(SELECT 1 FROM users WHERE home_storage_id=f.storage_id)"
	} else if p.SourceScope == "storage" {
		query += fmt.Sprintf(" AND f.storage_id=%d", p.StorageID)
	}
	query += " GROUP BY f.id,t.entered_at,c.storage_id ORDER BY f.id LIMIT " + fmt.Sprint(tierPage)
	for after := int64(0); ; {
		rows, err := d.Query(ctx, query, after)
		if err != nil {
			return err
		}
		var items []copyItem
		nextByFile := map[int64]int64{}
		count := 0
		for rows.Next() {
			var e files.Entry
			var entered, current, last, copies int64
			if err := rows.Scan(&e.ID, &e.StorageID, &e.Path, &e.Size, &e.MTime, &e.ETag, &entered, &current, &last, &copies); err != nil {
				rows.Close()
				return err
			}
			count++
			after = e.ID
			if !matches(p, e) || pins.covers(e.StorageID, e.Path) || copies < int64(p.MinimumCopies) {
				continue
			}
			next := tierLevel(targets, current)
			if next >= len(targets) {
				continue
			}
			start := p.tierIdleStart(entered, last, e.MTime)
			if now-start < days(targets[next].IdleDays) {
				continue
			}
			items = append(items, copyItem{e, fmt.Sprintf("tier:%d:%d:%s:%s:%d:%d", p.ID, e.ID, e.ETag, e.Path, targets[next].StorageID, now)})
			nextByFile[e.ID] = targets[next].StorageID
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(items) > 0 {
			for _, dst := range targets {
				batch := make([]copyItem, 0)
				for _, item := range items {
					if nextByFile[item.e.ID] == dst.StorageID {
						batch = append(batch, item)
					}
				}
				if len(batch) == 0 {
					continue
				}
				p.DestinationID, p.DestinationPrefix = dst.StorageID, dst.Prefix
				if err := d.InTx(ctx, func(tx *db.Tx) error {
					if err := lockTarget(ctx, tx, p, true, false); err != nil {
						return err
					}
					return insertCopies(ctx, tx, p, batch)
				}); err != nil {
					return err
				}
			}
		}
		if count < tierPage {
			return nil
		}
	}
}

// releaseTier deletes the source bytes of files whose tier copy is verified, when they are still cold.
func (w Worker) releaseTier(ctx context.Context, p Policy, pins pinSet) error {
	d := w.Queue.DB
	rows, err := d.Query(ctx, `SELECT t.storage_id, t.path, g.source_etag, c.storage_id FROM slm_tiered t JOIN slm_copies c ON c.id = t.copy_id
		JOIN slm_generations g ON g.id = c.generation_id
		WHERE NOT t.released AND c.state = 'verified' AND EXISTS(SELECT 1 FROM slm_jobs j WHERE j.generation_id = g.id AND j.action = 'tier' AND j.policy_id = ?)`, p.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	type item struct {
		sid        int64
		path, etag string
		dst        int64
	}
	var items []item
	for rows.Next() {
		var i item
		if err := rows.Scan(&i.sid, &i.path, &i.etag, &i.dst); err != nil {
			return err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	var errs []error
	for _, i := range items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p2 := p
		for _, dst := range p.targets() {
			if dst.StorageID == i.dst {
				p2.GraceDays = dst.IdleDays
				p2.DestinationID = dst.StorageID
				break
			}
		}
		if err := w.Files.ReleaseTiered(ctx, i.sid, i.path, i.etag, func() (bool, error) {
			if pins.covers(i.sid, i.path) {
				return false, nil
			}
			var ok bool
			err := d.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM filecache f WHERE`+coldFile+` AND f.storage_id = ? AND f.path = ? AND f.etag = ?)
				AND EXISTS(SELECT 1 FROM slm_policies p WHERE p.id = ? AND p.revision = ? AND `+liveTier+`)`,
				append(p2.coldArgs(time.Now().Unix()), i.sid, i.path, i.etag, p.ID, p.Revision)...).Scan(&ok)
			return ok, err
		}); err != nil {
			errs = keepError(errs, fmt.Errorf("%s: %w", i.path, err))
		}
	}
	return errors.Join(errs...)
}

// recordTiered notes, in the transaction that records the tier copy, that the file may now be read from it.
func recordTiered(ctx context.Context, tx *db.Tx, copyID, sid int64, p, etag string) error {
	if err := files.LockTiered(ctx, tx); err != nil {
		return err
	}
	dir := ""
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		dir = p[:i]
	}
	_, err := tx.Exec(ctx, `INSERT INTO slm_tiered (storage_id, path, dir, copy_id, size, mtime, released, entered_at)
		SELECT storage_id, path, CAST(? AS TEXT), CAST(? AS BIGINT), size, storage_mtime, FALSE, ? FROM filecache WHERE storage_id = ? AND path = ? AND etag = ?
		ON CONFLICT (storage_id, path) DO UPDATE SET copy_id=excluded.copy_id,size=excluded.size,mtime=excluded.mtime,released=FALSE,entered_at=excluded.entered_at`, dir, copyID, time.Now().Unix(), sid, p, etag)
	return err
}

const unusedTier = `role = 'tier' AND NOT EXISTS(SELECT 1 FROM slm_tiered t WHERE t.copy_id = slm_copies.id)`

// sweepTier deletes tier objects that no file, version or trash item has used for the policy's keep days.
func (w Worker) sweepTier(ctx context.Context) error {
	d := w.Queue.DB
	now := time.Now().Unix()
	if _, err := d.Exec(ctx, `UPDATE slm_copies SET deleted_at = ? WHERE deleted_at = 0 AND `+unusedTier, now); err != nil {
		return err
	}
	rows, err := d.Query(ctx, `SELECT id, storage_id, object_key, state, deleted_at, COALESCE((SELECT MAX(p.trash_days) FROM slm_jobs j JOIN slm_policies p ON p.id = j.policy_id
		WHERE j.generation_id = slm_copies.generation_id AND j.action = 'tier'), 30) FROM slm_copies WHERE deleted_at > 0 AND `+unusedTier)
	if err != nil {
		return err
	}
	defer rows.Close()
	type object struct {
		id, sid int64
		key     string
	}
	var due []object
	for rows.Next() {
		var o object
		var state string
		var at int64
		var keep int
		if err := rows.Scan(&o.id, &o.sid, &o.key, &state, &at, &keep); err != nil {
			return err
		}
		if state == "deleting" || keep != 0 && now-at >= days(max(keep, 0)) {
			due = append(due, o)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	var errs []error
	for _, o := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := w.dropTierObject(ctx, o.id, o.sid, o.key); err != nil {
			errs = keepError(errs, fmt.Errorf("remove tier object %s: %w", o.key, err))
		}
	}
	return errors.Join(errs...)
}

func (w Worker) dropTierObject(ctx context.Context, id, sid int64, key string) error {
	d := w.Queue.DB
	var claimed bool
	err := d.InTx(ctx, func(tx *db.Tx) error {
		if err := files.LockTiered(ctx, tx); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `UPDATE slm_copies SET state = 'deleting' WHERE id = ? AND `+unusedTier+` RETURNING TRUE`, id).Scan(&claimed)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil // used again
	}
	if err != nil {
		return err
	}
	b, err := w.Files.Backend(ctx, sid)
	if err != nil {
		return err
	}
	if err := b.Remove(ctx, key); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := d.Exec(ctx, `DELETE FROM slm_copies WHERE id = ? AND state = 'deleting'`, id); err != nil {
		return err
	}
	slog.DebugContext(ctx, "unused tier object removed", "storage", sid, "object", key)
	return nil
}

// loadMoved counts the files a tier policy has moved off their source.
func (p *Policy) loadMoved(ctx context.Context, d *db.DB) error {
	return d.QueryRow(ctx, `SELECT COUNT(*), CAST(COALESCE(SUM(t.size), 0) AS BIGINT) FROM slm_tiered t JOIN slm_copies c ON c.id = t.copy_id
		WHERE t.released AND t.path NOT LIKE '`+storage.Internal+`/%'
		AND EXISTS(SELECT 1 FROM slm_jobs j WHERE j.generation_id = c.generation_id AND j.action = 'tier' AND j.policy_id = ?)`, p.ID).Scan(&p.Moved, &p.MovedBytes)
}

// copyRole keeps the copies of a tier policy out of everything that repairs, trashes or deletes mirror replicas.
func copyRole(job *Job) string {
	if job.Action == "tier" && job.PolicyID != 0 {
		return "tier"
	}
	return "replica"
}
