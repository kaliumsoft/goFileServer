package slm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

func (w Worker) reconcile(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	pass := 0
	for ctx.Err() == nil {
		pass++
		policies, err := liveMirrors(ctx, w.Queue.DB)
		if err != nil {
			if ctx.Err() == nil { // not a failure: the server is stopping
				slog.WarnContext(ctx, "list mirror policies", "err", err)
			}
		}
		for _, p := range policies {
			for ctx.Err() == nil {
				next, err := mirrorPage(ctx, w.Queue.DB, p)
				if err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						break
					}
					slog.WarnContext(ctx, "mirror scan", "policy", p.ID, "err", err)
					if _, saveErr := w.Queue.DB.Exec(ctx, "UPDATE slm_policies SET scan_error=? WHERE id=? AND approved_revision=?", err.Error(), p.ID, p.Revision); saveErr != nil {
						slog.WarnContext(ctx, "record mirror error", "err", saveErr)
					}
					break
				}
				if next == 0 {
					break
				}
				p.Cursor = next
			}
			// Recovery reads every mirrored path, so it runs on the first pass and then every tenth.
			if p.AutoRecover && pass%10 == 1 {
				if err := recoverMissing(ctx, w, p); err != nil {
					if ctx.Err() == nil { // not a failure: the server is stopping
						slog.WarnContext(ctx, "auto-recover", "policy", p.ID, "err", err)
					}
				}
			}
		}
		if err := w.tier(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "tier pass", "err", err)
		}
		w.runTierDrains(ctx, ticker.C)
	}
}

// Keep drain moves serialized with tier reconciliation. Yield between objects
// for the next scheduled pass, and poll only when idle or waiting for a job.
func (w Worker) runTierDrains(ctx context.Context, nextPass <-chan time.Time) {
	for ctx.Err() == nil {
		select {
		case <-nextPass:
			return
		default:
		}
		more, err := w.progressTierDrain(ctx)
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "tier drain", "err", err)
		}
		if more {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-nextPass:
			return
		case <-time.After(time.Second):
		}
	}
}

func mirrorPage(ctx context.Context, d *db.DB, p Policy) (int64, error) {
	return scanPage(ctx, d, p, nil, p.Cursor)
}

func scanPage(ctx context.Context, d *db.DB, p Policy, change *files.Change, after int64) (int64, error) {
	const limit = 1000
	var cursor int64
	err := d.InTx(ctx, func(tx *db.Tx) error {
		if p.Action != "mirror" {
			return sql.ErrNoRows
		}
		if err := lockTarget(ctx, tx, p, true, change == nil); err != nil {
			return err
		}
		var conflict string
		var count int
		for _, dst := range p.targets() {
			p.DestinationID, p.DestinationPrefix = dst.StorageID, dst.Prefix
			query := candidates + " AND f.id>?"
			args := []any{p.DestinationID, p.DestinationPrefix, p.ID, p.ID, p.DestinationID, p.DestinationPrefix, after}
			if change != nil {
				query += " AND f.storage_id=?"
				args = append(args, change.StorageID)
				if change.Directory {
					query += " AND f.path>=? AND f.path<?"
					args = append(args, change.Path+"/", change.Path+"0")
				} else {
					query += " AND f.path=?"
					args = append(args, change.Path)
				}
			}
			if p.SourceScope == "home" {
				query += " AND EXISTS(SELECT 1 FROM users WHERE home_storage_id=f.storage_id)"
			}
			if p.SourceScope == "storage" {
				query += " AND f.storage_id=?"
				args = append(args, p.StorageID)
			}
			rows, err := tx.Query(ctx, query+" ORDER BY f.id LIMIT ?", append(args, limit)...)
			if err != nil {
				return err
			}
			defer rows.Close()
			var pending []files.Entry
			count = 0
			for rows.Next() {
				var e files.Entry
				var owner int64
				var covered bool
				if err := rows.Scan(&e.ID, &e.StorageID, &e.Path, &e.Size, &e.MTime, &e.ETag, &owner, &covered); err != nil {
					return err
				}
				count++
				cursor = e.ID
				if !matches(p, e) || covered {
					continue
				}
				if owner != 0 {
					conflict = fmt.Sprintf("%s already mirrored by policy %d", e.Path, owner)
					continue
				}
				pending = append(pending, e)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			items := make([]copyItem, len(pending))
			for i, e := range pending {
				items[i] = copyItem{e, fmt.Sprintf("mirror:%d:%d:%d:%s:%s", p.ID, p.Revision, e.ID, e.ETag, e.Path)}
			}
			if err := insertCopies(ctx, tx, p, items); err != nil {
				return err
			}
		}
		if change != nil {
			if conflict != "" {
				return errors.New(conflict)
			}
			if count < limit {
				cursor = 0
			}
			return nil
		}
		last := p.LastScan
		if count < limit {
			cursor = 0
			last = time.Now().Unix()
		}
		_, err := tx.Exec(ctx, `UPDATE slm_policies SET scan_cursor=?,last_scan=?,scan_error=CASE WHEN scan_cursor=0 OR ?<>'' THEN ? ELSE scan_error END WHERE id=?`, cursor, last, conflict, conflict, p.ID)
		return err
	})
	return cursor, err
}
