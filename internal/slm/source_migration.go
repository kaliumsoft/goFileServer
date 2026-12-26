package slm

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/storage"
)

type SourceMigration struct {
	ID, PolicyID, SourceStorageID, TargetStorageID int64
	PolicyRevision                                 int64
	State, LastError                               string
	CopiedObjects, CopiedBytes                     int64
	CanStart                                       bool // a new migration may take the place of this one
}

// startableMigration matches a migration that is over, or that an edit of its policy stopped.
// shortcut: what a stopped one copied stays on its target; delete that when a new one starts, if it adds up.
const startableMigration = `(state='done' OR state='blocked' AND policy_revision<>(SELECT revision FROM slm_policies WHERE id=policy_id))`

func StartTierSourceMigration(ctx context.Context, d *db.DB, policyID, revision int64) (SourceMigration, error) {
	p, err := LoadPolicy(ctx, d, policyID)
	if err != nil {
		return SourceMigration{}, err
	}
	if p.Action != "tier" || p.SourceScope != "storage" || p.StorageID <= 0 || p.Glob != "" || p.PathPrefix != "" || len(p.Destinations) == 0 {
		return SourceMigration{}, errors.New("source migration requires an unfiltered whole-storage tier policy with a next tier")
	}
	if revision == 0 || revision != p.Revision {
		return SourceMigration{}, errors.New("policy changed before source migration started")
	}
	var sourceKind, sourceConfig, targetKind, targetConfig string
	if err := d.QueryRow(ctx, `SELECT kind,config FROM storages WHERE id=?`, p.StorageID).Scan(&sourceKind, &sourceConfig); err != nil {
		return SourceMigration{}, err
	}
	targetID := p.Destinations[0].StorageID
	if targetID == p.StorageID {
		return SourceMigration{}, errors.New("source and next tier must use different storages")
	}
	if err := d.QueryRow(ctx, `SELECT kind,config FROM storages WHERE id=? AND slm_only AND kind<>'removed'`, targetID).Scan(&targetKind, &targetConfig); err != nil {
		return SourceMigration{}, err
	}
	if sourceKind != "local" && sourceKind != "s3" || targetKind != "local" && targetKind != "s3" {
		return SourceMigration{}, errors.New("source migration supports local and S3 storage")
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return SourceMigration{}, err
	}
	prefix := path.Join(p.Destinations[0].Prefix, storage.Internal, "source-migrations", fmt.Sprintf("%d-%s", p.StorageID, hex.EncodeToString(nonce[:])))
	replacement, err := storageConfigUnder(targetKind, targetConfig, prefix)
	if err != nil {
		return SourceMigration{}, err
	}
	var migration SourceMigration
	err = d.InTx(ctx, func(tx *db.Tx) error {
		var current int64
		if err := tx.QueryRow(ctx, `SELECT revision FROM slm_policies WHERE id=?`, p.ID).Scan(&current); err != nil {
			return err
		}
		if current != revision {
			return errors.New("policy changed before source migration started")
		}
		if _, err := tx.Exec(ctx, `UPDATE slm_source_migrations SET state='done' WHERE source_storage_id=? AND `+startableMigration, p.StorageID); err != nil {
			return err
		}
		var active int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM slm_source_migrations WHERE source_storage_id=? AND state<>'done'`, p.StorageID).Scan(&active); err != nil {
			return err
		}
		if active != 0 {
			return errors.New("source migration is already active")
		}
		now := time.Now().Unix()
		return tx.QueryRow(ctx, `INSERT INTO slm_source_migrations(policy_id,source_storage_id,target_storage_id,policy_revision,source_kind,source_config,replacement_kind,replacement_config,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?) RETURNING id,state,copied_objects,copied_bytes,last_error`, p.ID, p.StorageID, targetID, revision, sourceKind, sourceConfig, targetKind, replacement, now, now).
			Scan(&migration.ID, &migration.State, &migration.CopiedObjects, &migration.CopiedBytes, &migration.LastError)
	})
	if err != nil {
		return SourceMigration{}, err
	}
	migration.PolicyID, migration.SourceStorageID, migration.TargetStorageID, migration.PolicyRevision = p.ID, p.StorageID, targetID, revision
	return migration, nil
}

func storageConfigUnder(kind, raw, prefix string) (string, error) {
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return "", err
	}
	field := "Root"
	if kind == "s3" {
		field = "Prefix"
	}
	var key string
	for k := range cfg {
		if strings.EqualFold(k, field) {
			key = k
			break
		}
	}
	if key == "" {
		key = field
	}
	var base string
	if raw := cfg[key]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &base); err != nil {
			return "", err
		}
	}
	if kind == "local" {
		base = filepath.Join(base, filepath.FromSlash(prefix))
	} else {
		base = path.Join(base, prefix)
	}
	cfg[key], _ = json.Marshal(base)
	b, err := json.Marshal(cfg)
	return string(b), err
}

func RetryTierSourceMigration(ctx context.Context, d *db.DB, id int64) error {
	var m SourceMigration
	if err := d.QueryRow(ctx, `SELECT policy_id,source_storage_id,target_storage_id FROM slm_source_migrations WHERE id=? AND state='blocked'`, id).Scan(&m.PolicyID, &m.SourceStorageID, &m.TargetStorageID); err != nil {
		return err
	}
	p, err := LoadPolicy(ctx, d, m.PolicyID)
	if err != nil {
		return err
	}
	// Other edits of the policy do not matter to a migration.
	if p.Action != "tier" || p.SourceScope != "storage" || p.StorageID != m.SourceStorageID || p.Glob != "" || p.PathPrefix != "" || len(p.Destinations) == 0 || p.Destinations[0].StorageID != m.TargetStorageID {
		return errors.New("policy changed during source migration; review the policy and start again")
	}
	_, err = d.Exec(ctx, `UPDATE slm_source_migrations SET state='running',policy_revision=?,last_error='',updated_at=? WHERE id=? AND state='blocked'`, p.Revision, time.Now().Unix(), id)
	return err
}

func ListTierSourceMigrations(ctx context.Context, d *db.DB) (map[int64]SourceMigration, error) {
	rows, err := d.Query(ctx, `SELECT id,policy_id,source_storage_id,target_storage_id,policy_revision,state,copied_objects,copied_bytes,last_error,`+startableMigration+`
		FROM slm_source_migrations WHERE id IN (SELECT MAX(id) FROM slm_source_migrations GROUP BY policy_id)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]SourceMigration)
	for rows.Next() {
		var m SourceMigration
		if err := rows.Scan(&m.ID, &m.PolicyID, &m.SourceStorageID, &m.TargetStorageID, &m.PolicyRevision, &m.State, &m.CopiedObjects, &m.CopiedBytes, &m.LastError, &m.CanStart); err != nil {
			return nil, err
		}
		out[m.PolicyID] = m
	}
	return out, rows.Err()
}

func (w Worker) progressTierSourceMigration(ctx context.Context) error {
	d := w.Queue.DB
	var m SourceMigration
	var sourceKind, sourceConfig, replacementKind, replacementConfig string
	err := d.QueryRow(ctx, `SELECT id,policy_id,source_storage_id,target_storage_id,policy_revision,source_kind,source_config,replacement_kind,replacement_config,state
		FROM slm_source_migrations WHERE state IN ('running','ready') ORDER BY id LIMIT 1`).
		Scan(&m.ID, &m.PolicyID, &m.SourceStorageID, &m.TargetStorageID, &m.PolicyRevision, &sourceKind, &sourceConfig, &replacementKind, &replacementConfig, &m.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	p, err := LoadPolicy(ctx, d, m.PolicyID)
	if err != nil {
		return err
	}
	if p.Revision != m.PolicyRevision {
		return w.blockTierSourceMigration(ctx, m.ID, errors.New("tier policy changed during source migration"))
	}
	source, err := w.Files.Backend(ctx, m.SourceStorageID)
	if err != nil {
		return w.blockTierSourceMigration(ctx, m.ID, err)
	}
	dst, err := storage.Open(replacementKind, replacementConfig, w.Files.DataDir)
	if err != nil {
		return w.blockTierSourceMigration(ctx, m.ID, err)
	}
	defer dst.Close()
	progress := func(objects, bytes int64) error {
		_, err := d.Exec(ctx, `UPDATE slm_source_migrations SET copied_objects=?,copied_bytes=?,updated_at=? WHERE id=? AND state IN ('running','ready')`, objects, bytes, time.Now().Unix(), m.ID)
		return err
	}
	var objects, bytes int64
	if m.State == "running" {
		objects, bytes, _, err = migrateStorageTree(ctx, files.Raw(source), dst, progress, nil, nil, false)
		if err != nil {
			return w.blockTierSourceMigration(ctx, m.ID, err)
		}
		if _, err := d.Exec(ctx, `UPDATE slm_source_migrations SET state='ready',copied_objects=?,copied_bytes=?,updated_at=? WHERE id=? AND state='running'`, objects, bytes, time.Now().Unix(), m.ID); err != nil {
			return err
		}
		return nil
	}
	if w.Files.Lock == nil {
		return w.blockTierSourceMigration(ctx, m.ID, errors.New("source migration requires the shared VFS storage lock"))
	}
	// Read and verify everything while sync still works, so the locked pass only copies what changed since.
	// The ETags are read first: a save during the pass then shows as a changed ETag.
	etags, err := fileETags(ctx, d, m.SourceStorageID)
	if err != nil {
		return err
	}
	seen := map[string]verifiedCopy{}
	if _, _, _, err := migrateStorageTree(ctx, files.Raw(source), dst, progress, etags, seen, true); err != nil {
		return w.blockTierSourceMigration(ctx, m.ID, err)
	}
	unlock, err := w.Files.Lock(ctx, m.SourceStorageID)
	if err != nil {
		return err
	}
	defer unlock()
	// Bring the copy up to date while the whole storage is locked. The source remains authoritative until this pass verifies.
	if etags, err = fileETags(ctx, d, m.SourceStorageID); err != nil {
		return err
	}
	objects, bytes, times, err := migrateStorageTree(ctx, files.Raw(source), dst, progress, etags, seen, false)
	if err != nil {
		return w.blockTierSourceMigration(ctx, m.ID, err)
	}
	err = d.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, m.SourceStorageID); err != nil {
			return err
		}
		for _, t := range times {
			if _, err := tx.Exec(ctx, `UPDATE filecache SET storage_mtime=? WHERE storage_id=? AND path=? AND storage_mtime=?`, t.now, m.SourceStorageID, t.path, t.was); err != nil {
				return err
			}
		}
		res, err := tx.Exec(ctx, `UPDATE storages SET kind=?,config=? WHERE id=? AND kind=? AND config=?`, replacementKind, replacementConfig, m.SourceStorageID, sourceKind, sourceConfig)
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		if err != nil || changed != 1 {
			return errors.Join(err, errors.New("source storage changed during migration"))
		}
		_, err = tx.Exec(ctx, `UPDATE slm_source_migrations SET state='done',copied_objects=?,copied_bytes=?,last_error='',updated_at=? WHERE id=? AND state='ready'`, objects, bytes, time.Now().Unix(), m.ID)
		return err
	})
	if err != nil {
		return w.blockTierSourceMigration(ctx, m.ID, err)
	}
	return w.Files.InvalidateBackend(m.SourceStorageID)
}

func (w Worker) blockTierSourceMigration(ctx context.Context, id int64, cause error) error {
	_, err := w.Queue.DB.Exec(ctx, `UPDATE slm_source_migrations SET state='blocked',last_error=?,updated_at=? WHERE id=? AND state IN ('running','ready')`, cause.Error(), time.Now().Unix(), id)
	return errors.Join(cause, err)
}

// retimed is a file that got another time on its new storage: S3 does not keep the time it is given.
type retimed struct {
	path     string
	was, now int64
}

// verifiedCopy is a file that the pass before the lock copied and verified.
type verifiedCopy struct {
	size          int64
	mtime, copied time.Time // on the source and on the destination
	etag          string    // of the file cache before that pass; "" for files without a row, such as versions
}

// fileETags maps the paths of a storage to their ETags. Every save through the server gives a new one.
func fileETags(ctx context.Context, d *db.DB, sid int64) (map[string]string, error) {
	rows, err := d.Query(ctx, `SELECT path,etag FROM filecache WHERE storage_id=?`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	etags := map[string]string{}
	for rows.Next() {
		var p, etag string
		if err := rows.Scan(&p, &etag); err != nil {
			return nil, err
		}
		etags[p] = etag
	}
	return etags, rows.Err()
}

// migrateStorageTree makes dst equal to src. dst holds nothing but what an earlier pass wrote.
// With record it is the pass before the lock: it notes each verified file in seen, and a file that fails to copy
// (deleted or changed meanwhile) is left out for the locked pass. Without record, a file in seen whose size, source
// time and ETag are unchanged and whose copy still has its size is not read again. seen and etags may be nil.
func migrateStorageTree(ctx context.Context, src, dst storage.Backend, progress func(int64, int64) error, etags map[string]string, seen map[string]verifiedCopy, record bool) (objects, bytes int64, times []retimed, err error) {
	staging := path.Join(storage.Internal, "tmp")
	var sinceUpdate int
	var walk func(string) error
	walk = func(dir string) error {
		entries, err := src.List(ctx, dir)
		if err != nil && (dir != storage.Internal || !errors.Is(err, fs.ErrNotExist)) { // S3 may have no internal files
			return err
		}
		if dir == "" { // List hides it
			entries = append(entries, storage.Info{Name: storage.Internal, IsDir: true})
		}
		isDir := map[string]bool{}
		for _, e := range entries {
			isDir[e.Name] = e.IsDir
		}
		copied, err := dst.List(ctx, dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// Sizes of the files already copied, from the listing to save a request per file.
		sizes := map[string]int64{}
		for _, c := range copied { // deleted, renamed or replaced on the source since the last pass
			name := path.Join(dir, c.Name)
			if was, ok := isDir[c.Name]; name != staging && (!ok || was != c.IsDir) {
				if err := dst.Remove(ctx, name); err != nil {
					return fmt.Errorf("remove %s: %w", name, err)
				}
			} else if ok && !c.IsDir {
				sizes[c.Name] = c.Size
			}
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
		for _, e := range entries {
			name := path.Join(dir, e.Name)
			if name == staging {
				continue
			}
			if e.IsDir {
				if ok, err := exists(ctx, dst, name); err != nil {
					return err
				} else if !ok {
					if err := mkdirParents(ctx, dst, path.Join(name, "x")); err != nil {
						return err
					}
					if _, local := files.Raw(dst).(*storage.Local); !local {
						if err := dst.Mkdir(ctx, name); err != nil {
							return err
						}
					} else if ok, err := exists(ctx, dst, name); err != nil || !ok {
						return errors.Join(err, errors.New("could not create destination folder"))
					}
				}
				if err := walk(name); err != nil {
					return err
				}
				continue
			}
			var i storage.Info
			v, known := seen[name]
			size, there := sizes[e.Name]
			if !record && known && v.size == e.Size && v.mtime.Equal(e.MTime) && v.etag == etags[name] && there && size == e.Size {
				i.MTime = v.copied
			} else if i, err = copyReplacingVerified(ctx, src, name, dst, e.Size, e.MTime); err != nil {
				if record && ctx.Err() == nil {
					continue
				}
				return fmt.Errorf("copy %s: %w", name, err)
			} else if record {
				seen[name] = verifiedCopy{e.Size, e.MTime, i.MTime, etags[name]}
			}
			if i.MTime.Unix() != e.MTime.Unix() {
				times = append(times, retimed{name, e.MTime.Unix(), i.MTime.Unix()})
			}
			objects++
			bytes += e.Size
			sinceUpdate++
			if sinceUpdate == 128 {
				if err := progress(objects, bytes); err != nil {
					return err
				}
				sinceUpdate = 0
			}
		}
		return nil
	}
	if err = walk(""); err == nil && sinceUpdate != 0 {
		err = progress(objects, bytes)
	}
	return objects, bytes, times, err
}

func copyReplacingVerified(ctx context.Context, src storage.Backend, name string, dst storage.Backend, size int64, mtime time.Time) (storage.Info, error) {
	r, err := src.Open(ctx, name)
	if err != nil {
		return storage.Info{}, err
	}
	h := sha256.New()
	_, err = io.Copy(h, r)
	if err := errors.Join(err, r.Close()); err != nil {
		return storage.Info{}, err
	}
	return copyVerified(ctx, src, name, dst, name, size, hex.EncodeToString(h.Sum(nil)), mtime)
}
