package slm

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/files"
)

// EnqueueApprovedPlan turns an approved mirror or tier plan into idempotent durable jobs.
// Every decision is checked before the first insert, so an owner conflict or a disabled policy queues nothing.
func EnqueueApprovedPlan(ctx context.Context, d *db.DB, planID int64) error {
	var policyID int64
	var revision int64
	var summary string
	if err := d.QueryRow(ctx, `SELECT policy_id, policy_revision, summary FROM slm_plans WHERE id = ? AND approved_at IS NOT NULL`, planID).Scan(&policyID, &revision, &summary); err != nil {
		return err
	}
	policy, err := LoadPolicy(ctx, d, policyID)
	if err != nil {
		return err
	}
	if policy.Action != "mirror" && policy.Action != "tier" {
		return nil
	}
	if policy.DestinationID == 0 {
		return fmt.Errorf("policy %d has no destination storage", policyID)
	}
	if policy.Action == "mirror" && !policy.Enabled {
		return fmt.Errorf("mirror policy %d is disabled", policyID)
	}
	if revision != policy.Revision {
		return fmt.Errorf("stale policy plan")
	}
	return d.InTx(ctx, func(tx *db.Tx) error {
		if err := lockTarget(ctx, tx, policy, false, false); err != nil {
			return err
		}
		for _, dst := range policy.targets() {
			policy.DestinationID, policy.DestinationPrefix = dst.StorageID, dst.Prefix
			// Decoded again for each destination: a large plan is never held as a whole.
			if err := eachBatch(summary, func(batch []Decision) error {
				return enqueueDecisions(ctx, tx, policy, planID, batch)
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// eachBatch decodes a plan summary and passes it on insertBatch decisions at a time. A damaged summary can fail
// after some batches, so the caller must undo them.
func eachBatch(summary string, fn func([]Decision) error) error {
	dec := json.NewDecoder(strings.NewReader(summary))
	open, err := dec.Token()
	if err != nil {
		return err
	}
	if open != nil { // "null" is an empty plan
		if open != json.Delim('[') {
			return errors.New("plan summary is not a list")
		}
		batch := make([]Decision, 0, insertBatch)
		for dec.More() {
			var one Decision
			if err := dec.Decode(&one); err != nil {
				return err
			}
			if batch = append(batch, one); len(batch) == insertBatch {
				if err := fn(batch); err != nil {
					return err
				}
				batch = batch[:0]
			}
		}
		if _, err := dec.Token(); err != nil { // the closing bracket
			return err
		}
		if len(batch) > 0 {
			if err := fn(batch); err != nil {
				return err
			}
		}
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("plan summary has data after the list")
	}
	return nil
}

// insertBatch bounds one multi-row statement, well under both drivers' parameter limits.
var insertBatch = 500

func chunks[T any](all []T) [][]T {
	var out [][]T
	for len(all) > insertBatch {
		out, all = append(out, all[:insertBatch]), all[insertBatch:]
	}
	if len(all) > 0 {
		out = append(out, all)
	}
	return out
}

// marks returns n copies of group as a comma separated list.
func marks(group string, n int) string { return strings.TrimSuffix(strings.Repeat(group+",", n), ",") }

func enqueueDecisions(ctx context.Context, tx *db.Tx, p Policy, planID int64, decisions []Decision) error {
	args := []any{p.DestinationID, p.DestinationPrefix, p.ID, p.ID, p.DestinationID, p.DestinationPrefix}
	for _, d := range decisions {
		args = append(args, d.EntryID)
	}
	rows, err := tx.Query(ctx, candidates+" AND f.id IN ("+marks("?", len(decisions))+")", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type candidate struct {
		e       files.Entry
		owner   int64
		covered bool
	}
	found := map[int64]candidate{}
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.e.ID, &c.e.StorageID, &c.e.Path, &c.e.Size, &c.e.MTime, &c.e.ETag, &c.owner, &c.covered); err != nil {
			return err
		}
		found[c.e.ID] = c
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var items []copyItem
	for _, d := range decisions {
		c, ok := found[d.EntryID]
		if !ok || c.e.StorageID != d.Storage || c.e.Path != d.Path {
			return sql.ErrNoRows // the file changed since the plan was built
		}
		if p.Action == "mirror" {
			if c.owner != 0 {
				return fmt.Errorf("%s already mirrored by policy %d", c.e.Path, c.owner)
			}
			if c.covered {
				continue
			}
		}
		items = append(items, copyItem{c.e, fmt.Sprintf("slm-plan-%d-%d", planID, c.e.ID)})
	}
	return insertCopies(ctx, tx, p, items)
}

// Serialize ownership decisions across policies sharing a destination.
func lockDestinations(ctx context.Context, tx *db.Tx, p Policy) error {
	ids := make([]int64, 0, len(p.Destinations))
	for _, t := range p.targets() {
		ids = append(ids, t.StorageID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		if err := tx.Lock(ctx, id); err != nil {
			return err
		}
		var eligible bool
		if err := tx.QueryRow(ctx, "SELECT slm_only AND kind<>'removed' FROM storages WHERE id=?", id).Scan(&eligible); err != nil {
			return err
		}
		if !eligible {
			return sql.ErrNoRows
		}
	}
	return nil
}

func lockTarget(ctx context.Context, tx *db.Tx, p Policy, automatic, checkCursor bool) error {
	if err := lockDestinations(ctx, tx, p); err != nil {
		return err
	}
	var id int64
	// A running job's mirror (automatic) is matched on the revision that was run, a new job on the current one.
	return tx.QueryRow(ctx, `UPDATE slm_policies SET enabled=enabled WHERE id=? AND enabled AND NOT deleting
 AND EXISTS(SELECT 1 FROM storages WHERE id=destination_storage_id AND slm_only AND kind<>'removed')
 AND (? AND revision=? OR ? AND approved_revision=? AND (? OR scan_cursor=?))
 RETURNING id`, p.ID, !automatic, p.Revision, automatic, p.Revision, !checkCursor, p.Cursor).Scan(&id)
}

const activeCopies = ` FROM slm_generations g JOIN slm_jobs j ON j.generation_id=g.id
 WHERE j.destination_id=? AND j.destination_prefix=? AND j.action='copy'
 AND j.policy_id IS NOT NULL AND (j.state IN ('pending','running') OR EXISTS(
 SELECT 1 FROM slm_copies c WHERE c.generation_id=j.generation_id AND c.storage_id=j.destination_id AND c.object_key=j.object_key AND c.state='verified'))`

// mirrorOwners lists the files another policy already mirrors to p's current destination, with that policy.
func mirrorOwners(ctx context.Context, d *db.DB, p Policy) (map[fileKey]int64, error) {
	rows, err := d.Query(ctx, "SELECT g.source_storage_id, g.source_path, MIN(j.policy_id)"+activeCopies+
		" AND j.policy_id<>? AND g.source_storage_id IS NOT NULL GROUP BY g.source_storage_id, g.source_path", p.DestinationID, p.DestinationPrefix, p.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owners := map[fileKey]int64{}
	for rows.Next() {
		var k fileKey
		var owner int64
		if err := rows.Scan(&k.storage, &k.path, &owner); err != nil {
			return nil, err
		}
		owners[k] = owner
	}
	return owners, rows.Err()
}

type fileKey struct {
	storage int64
	path    string
}

const candidates = `SELECT f.id,f.storage_id,f.path,f.size,f.mtime,f.etag,
 COALESCE((SELECT MIN(j.policy_id)` + activeCopies + ` AND j.policy_id<>? AND g.source_storage_id=f.storage_id AND g.source_path=f.path),0),
 EXISTS(SELECT 1 FROM slm_jobs j
 WHERE j.policy_id=? AND j.action='copy' AND j.destination_id=? AND j.destination_prefix=?
 AND j.generation_id IN (SELECT g.id FROM slm_generations g WHERE g.source_etag=f.etag AND (g.source_storage_id=f.storage_id AND g.source_path=f.path
 -- A renamed file whose copy has not followed yet is already mirrored.
 OR g.source_file_id=f.id AND EXISTS(SELECT 1 FROM slm_copies m WHERE m.generation_id=g.id AND m.state='verified')))
 AND ((j.state IN ('pending','running') AND j.policy_revision>=(SELECT COALESCE(approved_revision,revision) FROM slm_policies WHERE id=j.policy_id)) OR EXISTS(SELECT 1 FROM slm_copies c WHERE c.generation_id=j.generation_id AND c.storage_id=j.destination_id AND c.object_key=j.object_key AND c.state='verified')))
 FROM filecache f JOIN storages s ON s.id=f.storage_id WHERE NOT f.is_dir AND NOT s.slm_only AND s.kind<>'removed'`

// copyItem is one file to copy and the dedupe key of its job, before the destination suffix.
type copyItem struct {
	e   files.Entry
	key string
}

// insertCopies queues a copy job to p's current destination for every item. Items must be distinct files.
func insertCopies(ctx context.Context, tx *db.Tx, p Policy, items []copyItem) error {
	for _, chunk := range chunks(items) {
		if err := insertCopyChunk(ctx, tx, p, chunk); err != nil {
			return err
		}
	}
	return nil
}

func insertCopyChunk(ctx context.Context, tx *db.Tx, p Policy, items []copyItem) error {
	action, prefix := "copy", "slm-mirror"
	if p.Action == "tier" {
		action, prefix = "tier", "slm-tier"
	}
	tag := func(e files.Entry) string {
		if p.Action == "tier" {
			return ""
		}
		return e.ETag
	}
	keys := make([]string, len(items))
	generations := map[fileKey]int64{}
	// Backfill new targets from the same file version without creating a new generation.
	// The scalar subquery and COALESCE keep PostgreSQL on the generation_id index: statistics are stale inside a
	// large enqueue, and it otherwise walks every job of the policy for each chunk.
	if p.Action == "mirror" {
		args := []any{p.ID}
		byID := map[int64]files.Entry{}
		for i, it := range items {
			keys[i] = fmt.Sprintf("%s:%d", it.key, p.DestinationID)
			args = append(args, it.e.ID)
			byID[it.e.ID] = it.e
		}
		rows, err := tx.Query(ctx, `SELECT f.id, g.source_etag, g.size, g.id FROM filecache f
 JOIN slm_generations g ON g.source_storage_id=f.storage_id AND g.source_path=f.path
 WHERE (SELECT COUNT(*) FROM slm_jobs j WHERE j.generation_id=g.id AND COALESCE(j.policy_id,0)=? AND j.action='copy')>0
 AND f.id IN (`+marks("?", len(items))+`)`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var file, size, generation int64
			var etag string
			if err := rows.Scan(&file, &etag, &size, &generation); err != nil {
				return err
			}
			e := byID[file]
			k := fileKey{e.StorageID, e.Path}
			if etag == e.ETag && size == e.Size && generation > generations[k] {
				generations[k] = generation
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
	} else {
		for i, it := range items {
			keys[i] = it.key
		}
	}
	// A file without a generation gets one, unless its job is already queued.
	var missing []any
	for i, it := range items {
		if generations[fileKey{it.e.StorageID, it.e.Path}] == 0 {
			missing = append(missing, keys[i])
		}
	}
	queued := map[string]bool{}
	if len(missing) > 0 {
		rows, err := tx.Query(ctx, `SELECT dedupe_key FROM slm_jobs WHERE dedupe_key IN (`+marks("?", len(missing))+`)`, missing...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			queued[key] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	var args []any
	for i, it := range items {
		if generations[fileKey{it.e.StorageID, it.e.Path}] == 0 && !queued[keys[i]] {
			args = append(args, it.e.Size, it.e.MTime, it.e.StorageID, it.e.Path, tag(it.e), it.e.ID)
		}
	}
	if len(args) > 0 {
		rows, err := tx.Query(ctx, `INSERT INTO slm_generations(size,sha256,created_at,state,source_storage_id,source_path,source_etag,source_file_id)
 VALUES `+marks("(?,'',?,'ready',?,?,?,?)", len(args)/6)+` RETURNING id, source_storage_id, source_path`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var k fileKey
			if err := rows.Scan(&id, &k.storage, &k.path); err != nil {
				return err
			}
			generations[k] = id
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	args = nil
	var labels map[int64]string
	if p.Action == "mirror" {
		var sources []any
		for _, it := range items {
			sources = append(sources, it.e.StorageID)
		}
		var err error
		if labels, err = sourceLabels(ctx, tx, sources); err != nil {
			return err
		}
	}
	for i, it := range items {
		generation := generations[fileKey{it.e.StorageID, it.e.Path}]
		if generation == 0 {
			continue
		}
		object := path.Join(p.DestinationPrefix, fmt.Sprintf("%s-%d-%s", prefix, generation, path.Base(it.e.Path)))
		if p.Action == "mirror" {
			label := cmp.Or(labels[it.e.StorageID], fmt.Sprintf("storage-%d", it.e.StorageID))
			object = path.Join(p.DestinationPrefix, label, it.e.Path)
		}
		args = append(args, keys[i], generation, action, p.DestinationID, p.Revision, object, p.ID, p.DestinationPrefix)
	}
	if len(args) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO slm_jobs(dedupe_key,generation_id,action,destination_id,policy_revision,state,next_run,object_key,policy_id,destination_prefix)
 VALUES `+marks("(?,?,?,?,?,'pending',0,?,?,?)", len(args)/8)+` ON CONFLICT(dedupe_key) DO NOTHING`, args...)
	return err
}

// MirrorScheduler creates one durable copy job per configured destination after a successful primary write.
type MirrorScheduler struct {
	DB             *db.DB
	Destinations   []int64
	PolicyRevision int64
}

func (m MirrorScheduler) Schedule(ctx context.Context, e *files.Entry) error {
	return scheduleCopies(ctx, m.DB, e, m.Destinations, m.PolicyRevision, "copy", "slm-mirror")
}

// TierScheduler queues verified tier copies; source retirement remains a separate approved operation.
type TierScheduler struct {
	DB             *db.DB
	Destination    int64
	PolicyRevision int64
}

func (t TierScheduler) Schedule(ctx context.Context, e *files.Entry) error {
	return scheduleCopies(ctx, t.DB, e, []int64{t.Destination}, t.PolicyRevision, "tier", "slm-tier")
}

func scheduleCopies(ctx context.Context, d *db.DB, e *files.Entry, destinations []int64, revision int64, action, prefix string) error {
	if len(destinations) == 0 || e.IsDir {
		return nil
	}
	now := time.Now().Unix()
	return d.InTx(ctx, func(tx *db.Tx) error {
		var generation int64
		if err := tx.QueryRow(ctx, `INSERT INTO slm_generations
			(size, sha256, created_at, state, source_storage_id, source_path, source_file_id)
			VALUES (?, '', ?, 'ready', ?, ?, ?) RETURNING id`, e.Size, e.MTime, e.StorageID, e.Path, e.ID).Scan(&generation); err != nil {
			return err
		}
		for _, destination := range destinations {
			key := fmt.Sprintf("%d:%d:%s", generation, destination, e.Path)
			objectKey := fmt.Sprintf("%s-%d-%s", prefix, generation, path.Base(e.Path))
			if _, err := tx.Exec(ctx, `INSERT INTO slm_jobs
				(dedupe_key, generation_id, action, destination_id, policy_revision, state, next_run, object_key)
				VALUES (?, ?, ?, ?, ?, 'pending', ?, ?)
				ON CONFLICT (dedupe_key) DO NOTHING`, key, generation, action, destination, revision, now, objectKey); err != nil {
				return err
			}
		}
		return nil
	})
}
