package slm

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/storage"
)

// TierLayoutItem is one legacy tier object and its replacement key.
type TierLayoutItem struct {
	GenerationID, DestinationID, SourceStorageID int64
	SourcePath, OldKey, NewKey, Prefix           string
	HasCopy                                      bool
}

// PlanTierLayout lists flat tier objects and queued jobs that need tree keys.
func PlanTierLayout(ctx context.Context, d *db.DB) ([]TierLayoutItem, error) {
	items := map[string]TierLayoutItem{}
	add := func(item TierLayoutItem) {
		key := fmt.Sprintf("%d:%d:%s", item.GenerationID, item.DestinationID, item.OldKey)
		items[key] = item
	}
	rows, err := d.Query(ctx, `SELECT DISTINCT c.generation_id,c.storage_id,c.object_key,g.source_storage_id,g.source_path,
		COALESCE((SELECT j.destination_prefix FROM slm_jobs j WHERE j.generation_id=c.generation_id AND j.destination_id=c.storage_id AND j.action='tier' AND j.object_key=c.object_key ORDER BY j.id DESC LIMIT 1), '')
		FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.role='tier' AND c.state IN ('verified','quarantined') AND c.object_key LIKE '%slm-tier-%' ORDER BY c.generation_id,c.storage_id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var item TierLayoutItem
		var prefix string
		if err := rows.Scan(&item.GenerationID, &item.DestinationID, &item.OldKey, &item.SourceStorageID, &item.SourcePath, &prefix); err != nil {
			rows.Close()
			return nil, err
		}
		item.HasCopy = true
		if item.SourceStorageID <= 0 || item.SourcePath == "" {
			rows.Close()
			return nil, fmt.Errorf("tier generation %d has no source path", item.GenerationID)
		}
		item.Prefix = prefix
		add(item)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	rows, err = d.Query(ctx, `SELECT DISTINCT j.generation_id,j.destination_id,j.object_key,g.source_storage_id,g.source_path,COALESCE(j.destination_prefix,'')
		FROM slm_jobs j JOIN slm_generations g ON g.id=j.generation_id
		WHERE j.action='tier' AND j.state<>'running' AND j.object_key LIKE '%slm-tier-%'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var item TierLayoutItem
		var prefix string
		if err := rows.Scan(&item.GenerationID, &item.DestinationID, &item.OldKey, &item.SourceStorageID, &item.SourcePath, &prefix); err != nil {
			rows.Close()
			return nil, err
		}
		if item.SourceStorageID <= 0 || item.SourcePath == "" {
			rows.Close()
			return nil, fmt.Errorf("tier generation %d has no source path", item.GenerationID)
		}
		item.Prefix = prefix
		key := fmt.Sprintf("%d:%d:%s", item.GenerationID, item.DestinationID, item.OldKey)
		if old, ok := items[key]; ok {
			item.HasCopy = old.HasCopy
		}
		add(item)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	ids := make([]any, 0, len(items))
	seen := map[int64]bool{}
	for _, item := range items {
		if !seen[item.SourceStorageID] {
			ids = append(ids, item.SourceStorageID)
			seen[item.SourceStorageID] = true
		}
	}
	labels := map[int64]string{}
	if len(ids) > 0 {
		if err := d.InTx(ctx, func(tx *db.Tx) error {
			var err error
			labels, err = sourceLabels(ctx, tx, ids)
			return err
		}); err != nil {
			return nil, err
		}
	}
	out := make([]TierLayoutItem, 0, len(items))
	for _, item := range items {
		label := labels[item.SourceStorageID]
		if label == "" {
			label = fmt.Sprintf("storage-%d", item.SourceStorageID)
		}
		if item.Prefix == "" {
			suffix := path.Join(label, item.SourcePath)
			if item.OldKey != suffix && strings.HasSuffix(item.OldKey, "/"+suffix) {
				item.Prefix = strings.TrimSuffix(item.OldKey, "/"+suffix)
			} else if item.OldKey != suffix && !strings.HasSuffix(item.OldKey, "/"+suffix) {
				item.Prefix = path.Dir(item.OldKey)
				if item.Prefix == "." {
					item.Prefix = ""
				}
			}
		}
		item.NewKey = path.Join(item.Prefix, label, item.SourcePath)
		if item.OldKey == item.NewKey || !flatKey(item.OldKey, item.Prefix, item.GenerationID) {
			continue
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DestinationID != out[j].DestinationID {
			return out[i].DestinationID < out[j].DestinationID
		}
		if out[i].NewKey != out[j].NewKey {
			return out[i].NewKey < out[j].NewKey
		}
		return out[i].GenerationID < out[j].GenerationID
	})
	return out, nil
}

// MigrateTierLayout moves legacy flat objects to source-relative paths. Set apply false to inspect the plan only.
func MigrateTierLayout(ctx context.Context, d *db.DB, svc *files.Service, apply bool) (int, error) {
	items, err := PlanTierLayout(ctx, d)
	if err != nil || !apply {
		return len(items), err
	}
	var running bool
	if err := d.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_jobs WHERE action='tier' AND state='running')`).Scan(&running); err != nil {
		return 0, err
	}
	if running {
		return 0, errors.New("tier layout migration requires no running tier jobs")
	}
	backends := map[int64]storage.Backend{}
	for _, item := range items {
		if !item.HasCopy {
			if _, err := d.Exec(ctx, `UPDATE slm_jobs SET object_key=? WHERE generation_id=? AND destination_id=? AND action='tier' AND object_key=?`, item.NewKey, item.GenerationID, item.DestinationID, item.OldKey); err != nil {
				return 0, err
			}
			continue
		}
		b := backends[item.DestinationID]
		if b == nil {
			b, err = svc.Backend(ctx, item.DestinationID)
			if err != nil {
				return 0, err
			}
			backends[item.DestinationID] = b
		}
		final := item.NewKey
		var otherGeneration int64
		var otherRole string
		ownerErr := d.QueryRow(ctx, `SELECT generation_id,role FROM slm_copies WHERE storage_id=? AND object_key=? AND state IN ('verified','quarantined') AND generation_id<>? ORDER BY generation_id DESC LIMIT 1`, item.DestinationID, item.NewKey, item.GenerationID).Scan(&otherGeneration, &otherRole)
		if ownerErr == nil {
			if otherRole != "tier" {
				return 0, fmt.Errorf("tier path %q is already used by a %s copy", item.NewKey, otherRole)
			}
			if otherGeneration > item.GenerationID {
				final = versionKey(item.Prefix, item.NewKey, item.GenerationID)
			} else {
				oldVersion := versionKey(item.Prefix, item.NewKey, otherGeneration)
				if err := migrateTierObject(ctx, d, b, item.DestinationID, otherGeneration, item.NewKey, oldVersion); err != nil {
					return 0, err
				}
			}
		} else if !errors.Is(ownerErr, sql.ErrNoRows) {
			return 0, ownerErr
		}
		if err := migrateTierObject(ctx, d, b, item.DestinationID, item.GenerationID, item.OldKey, final); err != nil {
			return 0, err
		}
	}
	return len(items), nil
}

func migrateTierObject(ctx context.Context, d *db.DB, b storage.Backend, destination, generation int64, from, to string) error {
	moveMu.Lock()
	defer moveMu.Unlock()
	fromExists, err := exists(ctx, b, from)
	if err != nil {
		return err
	}
	toExists, err := exists(ctx, b, to)
	if err != nil {
		return err
	}
	if fromExists && !toExists {
		if err := moveObject(ctx, d, b, from, to, func(tx *db.Tx) error {
			return recordTierLayoutMove(ctx, tx, destination, generation, from, to)
		}); err != nil {
			return err
		}
		return nil
	}
	if !toExists {
		return fmt.Errorf("tier generation %d has neither %q nor %q: %w", generation, from, to, fs.ErrNotExist)
	}
	var expected string
	if err := d.QueryRow(ctx, "SELECT sha256 FROM slm_generations WHERE id=?", generation).Scan(&expected); err != nil {
		return err
	}
	if expected == "" {
		return fmt.Errorf("tier generation %d has no verified hash", generation)
	}
	actual, err := tierObjectHash(ctx, b, to)
	if err != nil {
		return err
	}
	if hex.EncodeToString(actual) != expected {
		return fmt.Errorf("tier target %q does not match generation %d", to, generation)
	}
	if err := d.InTx(ctx, func(tx *db.Tx) error {
		return recordTierLayoutMove(ctx, tx, destination, generation, from, to)
	}); err != nil {
		return err
	}
	if fromExists {
		return b.Remove(ctx, from)
	}
	return nil
}

func recordTierLayoutMove(ctx context.Context, tx *db.Tx, destination, generation int64, from, to string) error {
	if err := repoint(ctx, tx, mirrored{generation: generation, dst: destination, key: from}, to); err != nil {
		return err
	}
	var copyID int64
	var state string
	if err := tx.QueryRow(ctx, `SELECT id,state FROM slm_copies WHERE generation_id=? AND storage_id=? AND object_key=? ORDER BY id LIMIT 1`, generation, destination, to).Scan(&copyID, &state); err != nil {
		return err
	}
	var revision int64
	if err := tx.QueryRow(ctx, `UPDATE slm_generations SET manifest_revision=manifest_revision+1 WHERE id=? RETURNING manifest_revision`, generation).Scan(&revision); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"copy_id": copyID, "generation_id": generation, "storage_id": destination, "object_key": to, "state": state})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO slm_manifest_events(generation_id,revision,payload,published_at) VALUES(?,?,?,?) ON CONFLICT(generation_id,revision) DO NOTHING`, generation, revision, string(payload), time.Now().Unix())
	return err
}

func tierObjectHash(ctx context.Context, b storage.Backend, key string) ([]byte, error) {
	r, err := b.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}
