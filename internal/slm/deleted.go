package slm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/storage"
)

// A mirror copy follows its source file. A rename or move renames the copy. A deleted file's copies go to
// <prefix>/.trash and are removed after the policy's trash_days; a restored file takes them back.
const trashDir = ".trash"

// followMu keeps two followers in one process from moving the same copy at once.
var followMu sync.Mutex

type sourceFile struct {
	storage int64
	path    string
	file    int64 // filecache ID; 0 when not known
}

// follower applies renames and deletions to the mirrors: at once when a change signals it, and every minute.
func (w Worker) follower(ctx context.Context, signal <-chan struct{}) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	paced(ctx, signal, ticker.C, func() {
		// shortcut: the query reads every mirrored copy, follow only the changed files when a run takes seconds
		if err := w.followSources(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "mirror follow sources", "err", err)
		}
	}, func() {
		if err := w.purgeDeleted(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "mirror purge deleted", "err", err)
		}
	})
}

// followPause is how long signals wait after a run that took d, so a backlog of changes cannot keep a core busy.
func followPause(d time.Duration) time.Duration { return min(10*d, time.Minute) }

// paced calls follow on every signal and tick, and purge on every tick. During a pause the signal is not read,
// so the channel keeps it for the run after the pause.
func paced(ctx context.Context, signal <-chan struct{}, tick <-chan time.Time, follow, purge func()) {
	next := signal
	var resume <-chan time.Time
	for {
		ticked := false
		select {
		case <-ctx.Done():
			return
		case <-resume:
			next, resume = signal, nil
			continue
		case <-next:
		case <-tick:
			ticked = true
		}
		start := time.Now()
		follow()
		next, resume = nil, time.After(followPause(time.Since(start)))
		if ticked {
			purge()
		}
	}
}

// keepError records the first few failures; one bad file or destination must not stop the others.
func keepError(errs []error, err error) []error {
	if len(errs) < 10 {
		errs = append(errs, err)
	}
	return errs
}

type mirrored struct {
	id, generation, dst int64
	key, prefix         string
	policy              int64
	deletedAt           int64
}

// ownedCopies selects copies of an approved mirror policy together with their source generation.
const ownedCopies = ` FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
 JOIN slm_jobs j ON j.generation_id=c.generation_id AND j.destination_id=c.storage_id AND j.object_key=c.object_key AND j.action='copy'
 JOIN slm_policy_destinations d ON d.policy_id=j.policy_id AND d.storage_id=c.storage_id AND d.prefix=j.destination_prefix
 JOIN slm_policies p ON p.id=j.policy_id
 WHERE p.enabled AND p.approved_revision IS NOT NULL AND NOT p.deleting AND g.source_storage_id IS NOT NULL`

const notTrashed = ` AND NOT f.is_dir AND f.path NOT LIKE '` + storage.Internal + `/%'`

// followSources renames, trashes and restores mirror copies whose source file moved, went or came back.
func (w Worker) followSources(ctx context.Context) error {
	followMu.Lock()
	defer followMu.Unlock()
	const byID = `SELECT 1 FROM filecache f WHERE f.id=g.source_file_id` + notTrashed
	const atPath = `SELECT 1 FROM filecache f WHERE f.storage_id=g.source_storage_id AND f.path=g.source_path`
	// Changed: the file left its path (moved, or gone with nothing in its place), or a deleted one is back.
	rows, err := w.Queue.DB.Query(ctx, `SELECT DISTINCT g.source_storage_id, g.source_path, g.source_file_id`+ownedCopies+`
 AND (c.deleted_at=0 AND NOT EXISTS(`+atPath+` AND (g.source_file_id=0 OR f.id=g.source_file_id))
  AND (EXISTS(`+byID+`) OR NOT EXISTS(`+atPath+`))
 OR c.deleted_at>0 AND EXISTS(`+byID+`))`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var changed []sourceFile
	for rows.Next() {
		var s sourceFile
		if err := rows.Scan(&s.storage, &s.path, &s.file); err != nil {
			return err
		}
		changed = append(changed, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	days, err := trashDays(ctx, w.Queue.DB)
	if err != nil {
		return err
	}
	online := map[int64]bool{}
	var errs []error
	for _, s := range changed {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := w.follow(ctx, s, online, days); err != nil {
			errs = keepError(errs, fmt.Errorf("%s: %w", s.path, err))
		}
	}
	return errors.Join(errs...)
}

// sourceOnline guards against an unmounted disk or wrong bucket, which looks as if every file was deleted.
func (w Worker) sourceOnline(ctx context.Context, sid int64, seen map[int64]bool) bool {
	if on, ok := seen[sid]; ok {
		return on
	}
	seen[sid] = false
	b, err := w.Files.Backend(ctx, sid)
	if err != nil {
		return false
	}
	list, err := b.List(ctx, "")
	for _, i := range list {
		if i.Name != storage.Internal {
			seen[sid] = err == nil
		}
	}
	if !seen[sid] {
		slog.WarnContext(ctx, "mirror source is empty or unreadable: deletions are not applied", "storage", sid, "err", err)
	}
	return seen[sid]
}

func (w Worker) follow(ctx context.Context, s sourceFile, online map[int64]bool, days map[int64]int) error {
	// The file is where its ID now is.
	var target sourceFile
	err := w.Queue.DB.QueryRow(ctx, `SELECT f.storage_id, f.path FROM filecache f WHERE f.id=?`+notTrashed, s.file).Scan(&target.storage, &target.path)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !found {
		// A file deleted in ncclone, alone or with its folder, is in its trash: an empty source is then no unplugged disk.
		var trashed bool
		if err := w.Queue.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM filecache WHERE id=? AND path LIKE '`+storage.Internal+`/trash/%')`, s.file).Scan(&trashed); err != nil {
			return err
		}
		if !trashed && !w.sourceOnline(ctx, s.storage, online) {
			return nil
		}
	}
	moveMu.Lock()
	defer moveMu.Unlock()
	rows, err := w.Queue.DB.Query(ctx, `SELECT DISTINCT c.id,c.generation_id,c.storage_id,c.object_key,j.destination_prefix,p.id,c.deleted_at`+
		ownedCopies+` AND g.source_storage_id=? AND g.source_path=? AND g.source_file_id=? ORDER BY c.generation_id`, s.storage, s.path, s.file)
	if err != nil {
		return err
	}
	defer rows.Close()
	var copies []mirrored
	for rows.Next() {
		var c mirrored
		if err := rows.Scan(&c.id, &c.generation, &c.dst, &c.key, &c.prefix, &c.policy, &c.deletedAt); err != nil {
			return err
		}
		copies = append(copies, c)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	label := ""
	if found {
		if err := w.Queue.DB.InTx(ctx, func(tx *db.Tx) error {
			labels, err := sourceLabels(ctx, tx, []any{target.storage})
			label = labels[target.storage]
			return err
		}); err != nil {
			return err
		}
		if label == "" {
			label = fmt.Sprintf("storage-%d", target.storage)
		}
	}
	// The newest copy on each destination takes the file's name; older ones are its versions.
	type place struct {
		dst    int64
		prefix string
	}
	newest := map[place]int64{}
	for _, c := range copies {
		newest[place{c.dst, c.prefix}] = c.generation
	}
	// Each copy is recorded as it moves. A failing destination is left for the next run and does not stop the others.
	failed := map[int64]error{}
	var errs []error
	for _, c := range copies {
		if failed[c.dst] != nil {
			continue
		}
		if err := w.followCopy(ctx, c, found, label, target.path, c.generation == newest[place{c.dst, c.prefix}], days[c.policy]); err != nil {
			failed[c.dst] = err
			errs = append(errs, fmt.Errorf("destination %d: %w", c.dst, err))
		}
	}
	if len(errs) > 0 || !found {
		return errors.Join(errs...)
	}
	return w.Queue.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := retargetJobs(ctx, tx, s, label, target.path); err != nil {
			return err
		}
		// Every version of this file now belongs to the new name.
		_, err := tx.Exec(ctx, "UPDATE slm_generations SET source_storage_id=?, source_path=? WHERE source_storage_id=? AND source_path=? AND source_file_id=?",
			target.storage, target.path, s.storage, s.path, s.file)
		return err
	})
}

// followCopy moves one copy after its source: to the file's new name when found, else to the trash of the mirror.
func (w Worker) followCopy(ctx context.Context, c mirrored, found bool, label, target string, newest bool, days int) error {
	dst, err := w.Files.Backend(ctx, c.dst)
	if err != nil {
		return err
	}
	prefix := path.Join(c.prefix)
	to, deletedAt := c.key, c.deletedAt
	switch {
	case found:
		deletedAt = 0
		if !flatKey(c.key, prefix, c.generation) {
			to = path.Join(prefix, label, target)
			if !newest {
				to = versionKey(prefix, to, c.generation)
			}
			if err := makeRoom(ctx, w.Queue.DB, dst, c, to, prefix); err != nil {
				return err
			}
		}
	case c.deletedAt > 0:
		return nil
	case days < 0:
		// trash_days < 0: remove the replica at once, queue it as a job like any copy
		return w.enqueueTrashPurge(ctx, c)
	default:
		// source deleted: move the replica to .trash/, queue it as a job like any copy
		return w.enqueueTrashMove(ctx, c)
	}
	if to == c.key && deletedAt == c.deletedAt {
		return nil // done by an earlier run
	}
	if err := shift(ctx, w.Queue.DB, dst, c, to, deletedAt); err != nil {
		return err
	}
	slog.DebugContext(ctx, "mirror copy followed its source", "destination_storage", c.dst, "from", c.key, "to", to, "deleted", deletedAt > 0)
	return nil
}

// enqueueTrashMove queues a job to move replica c to .trash/ on its destination.
// It is idempotent: re-enqueuing an existing pending or failed job resets it.
func (w Worker) enqueueTrashMove(ctx context.Context, c mirrored) error {
	prefix := path.Join(c.prefix)
	rel := c.key
	if prefix != "" {
		rel = strings.TrimPrefix(c.key, prefix+"/")
	}
	var to string
	if version, ok := strings.CutPrefix(rel, versionsDir+"/"); ok {
		to = path.Join(prefix, trashDir, version)
	} else {
		to = path.Join(prefix, trashDir, fmt.Sprintf("%s.%d", rel, c.generation))
	}
	_, err := w.Queue.DB.Exec(ctx, `INSERT INTO slm_jobs
		(dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, policy_id, destination_prefix, checkpoint)
		VALUES (?, ?, 'trash-move', ?, 0, 'pending', 0, ?, ?, ?, ?)
		ON CONFLICT (dedupe_key) DO UPDATE SET state='pending', next_run=0, attempts=0, finished_at=0, checkpoint=excluded.checkpoint
		WHERE slm_jobs.state IN ('failed', 'done')`,
		fmt.Sprintf("slm-trash-move-%d", c.id), c.generation, c.dst, c.key, c.policy, prefix, to)
	return err
}

// enqueueTrashPurge queues a job to remove replica c from its destination.
// It is idempotent: re-enqueuing an existing pending or failed job resets it.
func (w Worker) enqueueTrashPurge(ctx context.Context, c mirrored) error {
	prefix := path.Join(c.prefix)
	_, err := w.Queue.DB.Exec(ctx, `INSERT INTO slm_jobs
		(dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key, policy_id, destination_prefix)
		VALUES (?, ?, 'trash-purge', ?, 0, 'pending', 0, ?, ?, ?)
		ON CONFLICT (dedupe_key) DO NOTHING`,
		fmt.Sprintf("slm-trash-purge-%d", c.id), c.generation, c.dst, c.key, c.policy, prefix)
	return err
}

// retargetJobs points a file's unfinished copy jobs at its new name.
func retargetJobs(ctx context.Context, tx *db.Tx, s sourceFile, label, target string) error {
	rows, err := tx.Query(ctx, `SELECT j.id,j.generation_id,j.destination_id,j.object_key,j.destination_prefix FROM slm_jobs j
 JOIN slm_generations g ON g.id=j.generation_id
 WHERE g.source_storage_id=? AND g.source_path=? AND g.source_file_id=? AND j.action='copy' AND j.state<>'done'`, s.storage, s.path, s.file)
	if err != nil {
		return err
	}
	defer rows.Close()
	var jobs []mirrored
	var ids []int64
	for rows.Next() {
		var id int64
		var c mirrored
		if err := rows.Scan(&id, &c.generation, &c.dst, &c.key, &c.prefix); err != nil {
			return err
		}
		ids, jobs = append(ids, id), append(jobs, c)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for i, c := range jobs {
		if flatKey(c.key, c.prefix, c.generation) {
			continue
		}
		if err := tx.Lock(ctx, c.dst); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE slm_jobs SET object_key=? WHERE id=?", path.Join(c.prefix, label, target), ids[i]); err != nil {
			return err
		}
	}
	return nil
}

// makeRoom moves another file's copy, or an unrecorded file, at to into .versions, as when a file is renamed over
// another one. The caller holds moveMu.
func makeRoom(ctx context.Context, d *db.DB, dst storage.Backend, c mirrored, to, prefix string) error {
	if to == c.key {
		return nil
	}
	other := mirrored{dst: c.dst, key: to}
	err := d.QueryRow(ctx, "SELECT id,generation_id,deleted_at FROM slm_copies WHERE storage_id=? AND object_key=? AND generation_id<>? ORDER BY id LIMIT 1", c.dst, to, c.generation).
		Scan(&other.id, &other.generation, &other.deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		// With c.key gone, an interrupted run already moved c's own file to to.
		present, err := exists(ctx, dst, c.key)
		if err != nil || !present {
			return err
		}
		return keepUnknown(ctx, d, dst, c.dst, prefix, to, fmt.Sprintf("existing-r%d", c.id))
	}
	if err != nil {
		return err
	}
	old := versionKey(prefix, to, other.generation)
	// Already there after an interrupted run: the file now at to is c's and must not replace it.
	moved, err := exists(ctx, dst, old)
	if err != nil {
		return err
	}
	if moved {
		return d.InTx(ctx, func(tx *db.Tx) error { return repoint(ctx, tx, other, old) })
	}
	return shift(ctx, d, dst, other, old, other.deletedAt)
}

// shift moves one copy and records its key and deletion time. It can be repeated: a move already done only updates the rows.
func shift(ctx context.Context, d *db.DB, dst storage.Backend, c mirrored, to string, deletedAt int64) error {
	record := func(tx *db.Tx) error {
		if err := repoint(ctx, tx, c, to); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE slm_copies SET deleted_at=? WHERE id=?", deletedAt, c.id)
		return err
	}
	if to != c.key {
		present, err := exists(ctx, dst, c.key)
		if err != nil {
			return err
		}
		if present {
			return moveObject(ctx, d, dst, c.key, to, record)
		}
	}
	return d.InTx(ctx, record)
}

// repoint records the new key of one copy.
func repoint(ctx context.Context, tx *db.Tx, c mirrored, to string) error {
	if err := tx.Lock(ctx, c.dst); err != nil {
		return err
	}
	for _, table := range []string{"slm_copies SET object_key=? WHERE storage_id=?", "slm_jobs SET object_key=? WHERE destination_id=?"} {
		if _, err := tx.Exec(ctx, "UPDATE "+table+" AND object_key=? AND generation_id=?", to, c.dst, c.key, c.generation); err != nil {
			return err
		}
	}
	return nil
}

// renamedFile reports whether a changed path holds a file mirrored under another name, or is a folder.
func (w Worker) renamedFile(ctx context.Context, c files.Change) bool {
	var renamed bool
	err := w.Queue.DB.QueryRow(ctx, `SELECT f.is_dir OR EXISTS(SELECT 1 FROM slm_generations g WHERE g.source_file_id=f.id
 AND (g.source_storage_id<>f.storage_id OR g.source_path<>f.path)) FROM filecache f WHERE f.storage_id=? AND f.path=?`, c.StorageID, c.Path).Scan(&renamed)
	return err == nil && renamed
}

// forget drops the rows of a removed copy. The copy jobs go too: left behind, they would stop a restored file
// from being copied again.
func forget(ctx context.Context, tx *db.Tx, c mirrored) error {
	if _, err := tx.Exec(ctx, "DELETE FROM slm_jobs WHERE generation_id=? AND destination_id=? AND object_key=? AND action='copy'", c.generation, c.dst, c.key); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "DELETE FROM slm_copies WHERE id=?", c.id)
	return err
}

// trashDays is the keep time of each running mirror.
func trashDays(ctx context.Context, d *db.DB) (map[int64]int, error) {
	live, err := liveMirrors(ctx, d)
	if err != nil {
		return nil, err
	}
	days := map[int64]int{}
	for _, p := range live {
		days[p.ID] = p.TrashDays
	}
	return days, nil
}

// purgeDeleted removes copies of deleted files whose keep time has passed.
func (w Worker) purgeDeleted(ctx context.Context) error {
	day := int64(float64(24*60*60) / slmTimeScale())
	days, err := trashDays(ctx, w.Queue.DB)
	if err != nil {
		return err
	}
	var due []mirrored
	for policy, keep := range days {
		if keep == 0 {
			continue
		}
		rows, err := w.Queue.DB.Query(ctx, `SELECT DISTINCT c.id,c.generation_id,c.storage_id,c.object_key,p.id`+ownedCopies+`
 AND p.id=? AND c.deleted_at>0 AND c.deleted_at <= ?`, policy, time.Now().Unix()-int64(max(keep, 0))*day)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c mirrored
			if err := rows.Scan(&c.id, &c.generation, &c.dst, &c.key, &c.policy); err != nil {
				return err
			}
			due = append(due, c)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
	}
	var errs []error
	for _, c := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := w.enqueueTrashPurge(ctx, c); err != nil {
			errs = keepError(errs, fmt.Errorf("%s: %w", c.key, err))
		}
	}
	return errors.Join(errs...)
}

func (w Worker) purge(ctx context.Context, c mirrored) error {
	dst, err := w.Files.Backend(ctx, c.dst)
	if err != nil {
		return err
	}
	moveMu.Lock()
	defer moveMu.Unlock()
	// A follower may have restored the file since the list was read.
	var due int
	if err := w.Queue.DB.QueryRow(ctx, "SELECT COUNT(*) FROM slm_copies WHERE id=? AND object_key=? AND deleted_at>0", c.id, c.key).Scan(&due); err != nil || due == 0 {
		return err
	}
	if err := dst.Remove(ctx, c.key); err != nil {
		return err
	}
	slog.DebugContext(ctx, "mirror copy of deleted file purged", "destination_storage", c.dst, "object", c.key)
	return w.Queue.DB.InTx(ctx, func(tx *db.Tx) error { return forget(ctx, tx, c) })
}

// DeletedCopy is one mirror copy of a deleted file that is still kept.
type DeletedCopy struct {
	SourceSID, StorageID, Size, DeletedAt int64
	SourcePath, ObjectKey                 string
}

// ListDeleted returns a page of the mirror trash, newest first, with the number and size of all kept copies.
func ListDeleted(ctx context.Context, d *db.DB, limit, offset int) (rows []DeletedCopy, total int, size int64, err error) {
	const from = ` FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id WHERE c.deleted_at>0`
	if err := d.QueryRow(ctx, `SELECT COUNT(*), CAST(COALESCE(SUM(g.size),0) AS BIGINT)`+from).Scan(&total, &size); err != nil {
		return nil, 0, 0, err
	}
	res, err := d.Query(ctx, `SELECT COALESCE(g.source_storage_id,0), c.storage_id, g.size, c.deleted_at, g.source_path, c.object_key`+
		from+` ORDER BY c.deleted_at DESC, c.id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, 0, err
	}
	defer res.Close()
	for res.Next() {
		var c DeletedCopy
		if err := res.Scan(&c.SourceSID, &c.StorageID, &c.Size, &c.DeletedAt, &c.SourcePath, &c.ObjectKey); err != nil {
			return nil, 0, 0, err
		}
		rows = append(rows, c)
	}
	return rows, total, size, res.Err()
}
