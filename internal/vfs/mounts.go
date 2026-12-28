package vfs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"path/filepath"
	"strings"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/storage"
)

var ErrInvalidMount = errors.New("invalid mount")

// errReadOnlySLM refuses a mount that is both read-only and a mirror or tier destination.
var errReadOnlySLM = &files.Reason{Err: ErrInvalidMount, Text: "storage for mirror and tier jobs is always written to, so it cannot be read-only. Turn off one of the two"}

type Mount struct {
	ID        int64
	Point     string
	Kind      string // storage kind, e.g. local
	Where     string // local root path (never shown to non-admins)
	Path      string // editable part of Where: the local root, or the S3 prefix
	Scope     string // everyone | user:<name> | group:<name>
	ReadOnly  bool
	StorageID int64
	SLMOnly   bool
	AccessKey string // S3 only, masked
	SecretKey string // S3 only, masked
}

// maskKey hides a key except its last 4 characters. Of a short key nothing is shown.
func maskKey(k string) string {
	if len(k) < 12 {
		if k == "" {
			return ""
		}
		return "******"
	}
	return "******" + k[len(k)-4:]
}

// AddMount creates an admin-defined mount of a local directory at view path point.
// scopeKind is "all", "user" or "group"; scopeName names the user or group.
// shortcut: local directories only; S3 mounts arrive with the S3 backend (same table, kind s3).
func (s *Service) AddMount(ctx context.Context, point, root, scopeKind, scopeName string, readOnly, slmOnly bool) error {
	if !filepath.IsAbs(root) {
		return ErrInvalidMount
	}
	base, sub := splitUserPath(filepath.ToSlash(filepath.Clean(root)))
	if sub != "" && (base == "" || strings.HasSuffix(base, ":")) {
		return ErrInvalidMount // {username} directly under the filesystem root would make the whole disk the storage
	}
	return s.addMount(ctx, point, "local", map[string]string{"Root": filepath.FromSlash(base)}, sub, scopeKind, scopeName, readOnly, slmOnly)
}

// S3Mount holds an S3-compatible bucket (AWS, MinIO, Ceph...). SecretKey is stored in the DB as-is
// (shortcut: no encryption at rest; protect the database file/role like the secret it holds).
type S3Mount struct {
	Endpoint, Bucket, Prefix, AccessKey, SecretKey, Region string
	UseSSL, PathStyle                                      bool
}

func (s *Service) AddS3Mount(ctx context.Context, point string, m S3Mount, scopeKind, scopeName string, readOnly, slmOnly bool) error {
	if strings.TrimSpace(m.Endpoint) == "" || strings.TrimSpace(m.Bucket) == "" || strings.ContainsAny(m.Endpoint, "/ ") {
		return ErrInvalidMount // endpoint is host[:port], no scheme or path
	}
	var sub string
	m.Prefix, sub = splitUserPath(strings.Trim(m.Prefix, "/"))
	return s.addMount(ctx, point, "s3", m, sub, scopeKind, scopeName, readOnly, slmOnly)
}

func (s *Service) addMount(ctx context.Context, point, kind string, config any, subpath, scopeKind, scopeName string, readOnly, slmOnly bool) error {
	if readOnly && slmOnly {
		return errReadOnlySLM
	}
	unlock, lerr := s.lock(ctx, metaLock)
	if lerr != nil {
		return lerr
	}
	defer unlock()
	point = strings.Trim(strings.ReplaceAll(point, "\\", "/"), "/")
	if point == "" || !validPath(point) || hidden(point) || !validSubpath(subpath, slmOnly) {
		return ErrInvalidMount
	}
	uid, gid, err := s.scope(ctx, scopeKind, scopeName)
	if err != nil {
		return err
	}
	cfg, _ := json.Marshal(config)
	return s.Files.DB.InTx(ctx, func(tx *db.Tx) error {
		var sid int64
		if err := tx.QueryRow(ctx, `INSERT INTO storages (kind, config, slm_only) VALUES (?, ?, ?) RETURNING id`, kind, string(cfg), slmOnly).Scan(&sid); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO mounts (storage_id, mount_point, user_id, group_id, read_only, subpath) VALUES (?, ?, ?, ?, ?, ?)`, sid, point, uid, gid, readOnly, subpath)
		if err != nil {
			return err
		}
		return s.Files.CreateRoot(ctx, tx, sid)
	})
}

// scope resolves "all", "user" or "group" plus a name to the mounts.user_id / group_id pair.
func (s *Service) scope(ctx context.Context, scopeKind, scopeName string) (uid, gid any, err error) {
	switch scopeKind {
	case "all":
	case "user":
		u, err := s.Users.ByName(ctx, scopeName)
		if err != nil || u == nil {
			return nil, nil, ErrInvalidMount
		}
		uid = u.ID
	case "group":
		var id int64
		if err := s.Files.DB.QueryRow(ctx, `SELECT id FROM groups WHERE name = ?`, scopeName).Scan(&id); err != nil {
			return nil, nil, ErrInvalidMount
		}
		gid = id
	default:
		return nil, nil, ErrInvalidMount
	}
	return uid, gid, nil
}

// UpdateMount changes where a mount appears, who sees it, whether it is read-only and its path:
// the local folder, or the folder (prefix) inside an S3 bucket. Endpoint and bucket stay: unmount and re-add to change them.
// UpdateS3Keys changes the keys.
// Files only in the old path leave the tree (they stay where they were). Shares and trash entries of those files stop working.
// slmOnly hides the mount from users; it is stored on the storage row.
func (s *Service) UpdateMount(ctx context.Context, id int64, point, path, scopeKind, scopeName string, readOnly, slmOnly bool) error {
	if readOnly && slmOnly {
		return errReadOnlySLM
	}
	unlock, lerr := s.lock(ctx, metaLock)
	if lerr != nil {
		return lerr
	}
	defer unlock()
	point = strings.Trim(strings.ReplaceAll(point, "\\", "/"), "/")
	if point == "" || !validPath(point) || hidden(point) {
		return ErrInvalidMount
	}
	uid, gid, err := s.scope(ctx, scopeKind, scopeName)
	if err != nil {
		return err
	}
	replaced := false
	err = s.Files.DB.InTx(ctx, func(tx *db.Tx) error {
		var sid int64
		var kind, raw string
		if err := tx.QueryRow(ctx, `SELECT st.id, st.kind, st.config FROM mounts m JOIN storages st ON st.id = m.storage_id WHERE m.id = ?`, id).Scan(&sid, &kind, &raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return files.ErrNotExist
			}
			return err
		}
		cfg := map[string]any{}
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return err
		}
		key, path := "Root", strings.TrimSpace(path)
		if kind == "s3" {
			key, path = "Prefix", strings.Trim(path, "/")
		} else if !filepath.IsAbs(path) {
			return ErrInvalidMount
		} else {
			path = filepath.Clean(path)
		}
		var subpath string
		if kind == "s3" {
			path, subpath = splitUserPath(path)
		} else {
			var base string
			base, subpath = splitUserPath(filepath.ToSlash(path))
			if subpath != "" && (base == "" || strings.HasSuffix(base, ":")) {
				return ErrInvalidMount
			}
			path = filepath.FromSlash(base)
		}
		if !validSubpath(subpath, slmOnly) {
			return ErrInvalidMount
		}
		var marked, moved, mirrored bool
		if err := tx.QueryRow(ctx, `SELECT slm_only, EXISTS(SELECT 1 FROM slm_tiered WHERE storage_id = ?)
			OR EXISTS(SELECT 1 FROM slm_copies WHERE storage_id = ? AND role = 'tier'),
			EXISTS(SELECT 1 FROM slm_copies WHERE storage_id = ? AND role = 'replica') FROM storages WHERE id = ?`, sid, sid, sid, sid).Scan(&marked, &moved, &mirrored); err != nil {
			return err
		}
		if moved && marked != slmOnly {
			return &files.Reason{Err: ErrInvalidMount, Text: "tiered files depend on this storage, so its use for mirror and tier jobs cannot change"}
		}
		if mirrored && marked && !slmOnly { // the copies are laid out as folders, so everyone in the mount's scope could read them
			return &files.Reason{Err: ErrInvalidMount, Text: "this storage holds mirror copies of users' files, so it must stay hidden from users. Use \"Break and keep mirrored files\" on the mirror policy first"}
		}
		if old, _ := cfg[key].(string); old != path {
			// A new path is a new storage: the old one's cached file rows would otherwise keep showing files that are no longer there.
			// The old storage row stays, like after DeleteMount.
			replaced = true
			cfg[key] = path
			b, _ := json.Marshal(cfg)
			if err := tx.QueryRow(ctx, `INSERT INTO storages (kind, config, slm_only) VALUES (?, ?, ?) RETURNING id`, kind, string(b), slmOnly).Scan(&sid); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `UPDATE storages SET slm_only = ? WHERE id = ?`, slmOnly, sid); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE mounts SET storage_id = ?, mount_point = ?, user_id = ?, group_id = ?, read_only = ?, subpath = ? WHERE id = ?`, sid, point, uid, gid, readOnly, subpath, id)
		return err
	})
	if err == nil && replaced {
		s.forgetKeysAfterChange(ctx)
	}
	return err
}

// UpdateS3Keys replaces the credentials of an S3 mount; an empty key keeps the stored one. They are tried on the bucket
// first, so a typo does not cut the mount off: reading and listing, and writing and deleting a small object unless the
// mount is read-only. A mirror or tier destination is always written to, also one that an older version let be marked read-only.
func (s *Service) UpdateS3Keys(ctx context.Context, id int64, access, secret string) error {
	access, secret = strings.TrimSpace(access), strings.TrimSpace(secret)
	if access == "" && secret == "" {
		return &files.Reason{Err: ErrInvalidMount, Text: "enter a new access key, a new secret key or both"}
	}
	var sid int64
	var kind, raw string
	var readOnly, slmOnly bool
	if err := s.Files.DB.QueryRow(ctx, `SELECT st.id, st.kind, st.config, m.read_only, st.slm_only FROM mounts m JOIN storages st ON st.id = m.storage_id WHERE m.id = ?`, id).Scan(&sid, &kind, &raw, &readOnly, &slmOnly); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return files.ErrNotExist
		}
		return err
	}
	if kind != "s3" {
		return ErrInvalidMount
	}
	cfg := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return err
	}
	if access != "" {
		cfg["AccessKey"] = access
	}
	if secret != "" {
		cfg["SecretKey"] = secret
	}
	b, _ := json.Marshal(cfg)
	be, err := storage.OpenS3(string(b))
	if err != nil {
		return err
	}
	defer be.Close()
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	refused := func(what string, err error) error {
		return &files.Reason{Err: ErrInvalidMount, Text: what + ", so the keys were not changed: " + err.Error()}
	}
	if _, err := be.Stat(check, storage.Internal); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return refused("the bucket cannot be read with these keys", err)
	}
	if !readOnly || slmOnly {
		p := storage.Internal + "/key-check-" + rand.Text()
		if _, err := be.Write(check, p, strings.NewReader("ok"), 2, time.Time{}); err != nil {
			return refused("the bucket cannot be written with these keys", err)
		}
		if err := be.Remove(check, p); err != nil {
			return refused("these keys cannot delete from the bucket (the test object "+p+" is still there)", err)
		}
	}
	unlock, err := s.lock(ctx, metaLock)
	if err != nil {
		return err
	}
	defer unlock()
	err = s.Files.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := migrationKeys(ctx, tx, sid, raw, string(b), cfg); err != nil {
			return err
		}
		res, err := tx.Exec(ctx, `UPDATE storages SET config = ? WHERE id = ? AND config = ? AND id = (SELECT storage_id FROM mounts WHERE id = ?)`, string(b), sid, raw, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return &files.Reason{Err: ErrInvalidMount, Text: "the mount changed meanwhile, try again"}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.Files.InvalidateBackend(sid)
}

// migrationKeys brings new keys into the settings a blocked source migration of storage sid keeps, so that a retry uses
// them and does not put the old keys back. A running migration has them open, so the change is refused.
func migrationKeys(ctx context.Context, tx *db.Tx, sid int64, old, config string, cfg map[string]any) error {
	rows, err := tx.Query(ctx, `SELECT id, state, target_storage_id, replacement_config FROM slm_source_migrations
		WHERE state <> 'done' AND (source_storage_id = ? OR target_storage_id = ?)`, sid, sid)
	if err != nil {
		return err
	}
	defer rows.Close()
	targets := map[int64]string{}
	for rows.Next() {
		var id, target int64
		var state, replacement string
		if err := rows.Scan(&id, &state, &target, &replacement); err != nil {
			return err
		}
		if state != "blocked" {
			return &files.Reason{Err: ErrInvalidMount, Text: "a source migration of this storage is running: change the keys when it is finished or blocked"}
		}
		if target == sid {
			targets[id] = replacement
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for id, raw := range targets {
		c := map[string]any{}
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return err
		}
		c["AccessKey"], c["SecretKey"] = cfg["AccessKey"], cfg["SecretKey"]
		b, _ := json.Marshal(c)
		if _, err := tx.Exec(ctx, `UPDATE slm_source_migrations SET replacement_config = ? WHERE id = ?`, string(b), id); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE slm_source_migrations SET source_config = ? WHERE source_storage_id = ? AND source_config = ? AND state = 'blocked'`, config, sid, old)
	return err
}

func (m Mount) ScopeKind() string {
	k, _, ok := strings.Cut(m.Scope, ":")
	if !ok {
		return "all"
	}
	return k
}

func (m Mount) ScopeName() string { _, n, _ := strings.Cut(m.Scope, ":"); return n }

func (s *Service) Mounts(ctx context.Context) ([]Mount, error) {
	rows, err := s.Files.DB.Query(ctx, `SELECT m.id, m.mount_point, st.kind, st.config, COALESCE('user:' || u.username, 'group:' || g.name, 'everyone'), m.read_only, m.storage_id, st.slm_only, m.subpath
		FROM mounts m JOIN storages st ON st.id = m.storage_id
		LEFT JOIN users u ON u.id = m.user_id LEFT JOIN groups g ON g.id = m.group_id WHERE m.folder_id IS NULL ORDER BY m.mount_point`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Mount
	for rows.Next() {
		var m Mount
		var cfg, subpath string
		if err := rows.Scan(&m.ID, &m.Point, &m.Kind, &cfg, &m.Scope, &m.ReadOnly, &m.StorageID, &m.SLMOnly, &subpath); err != nil {
			return nil, err
		}
		var c struct{ Root, Endpoint, Bucket, Prefix, AccessKey, SecretKey string }
		json.Unmarshal([]byte(cfg), &c) // the keys leave this function only masked
		// Show a per-user mount as it was entered: the storage's folder plus the subpath.
		if subpath != "" {
			c.Prefix = path.Join(c.Prefix, subpath)
			if m.Kind == "local" {
				c.Root = filepath.Join(c.Root, filepath.FromSlash(subpath))
			}
		}
		m.Where, m.Path = c.Root, c.Root
		if m.Kind == "s3" {
			m.Path = strings.Trim(c.Prefix, "/")
			m.AccessKey, m.SecretKey = maskKey(c.AccessKey), maskKey(c.SecretKey)
			m.Where = "s3://" + c.Bucket + "/" + strings.Trim(c.Prefix, "/") + " @ " + c.Endpoint
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteMount unmounts; the files stay on disk and the storage row stays, without its S3 keys once nothing needs them.
func (s *Service) DeleteMount(ctx context.Context, id int64) error {
	unlock, lerr := s.lock(ctx, metaLock)
	if lerr != nil {
		return lerr
	}
	defer unlock()
	res, err := s.Files.DB.Exec(ctx, `DELETE FROM mounts WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return files.ErrNotExist
	}
	s.forgetKeysAfterChange(ctx)
	return nil
}

// forgetKeysAfterChange only logs a failure: the mount change is already saved, and the hourly prune tries again.
func (s *Service) forgetKeysAfterChange(ctx context.Context) {
	if err := s.forgetKeys(ctx); err != nil {
		slog.Warn("forget S3 keys", "err", err)
	}
}

// unneededS3 matches the S3 storages whose keys nothing uses any more. Mirror copies and tiered files must stay
// reachable, and so must a version whose file is on another storage. An open multipart upload is aborted with the keys.
const unneededS3 = `kind = 's3'
	AND NOT EXISTS (SELECT 1 FROM mounts WHERE storage_id = storages.id)
	AND NOT EXISTS (SELECT 1 FROM users WHERE home_storage_id = storages.id)
	AND NOT EXISTS (SELECT 1 FROM group_folders WHERE storage_id = storages.id)
	AND NOT EXISTS (SELECT 1 FROM slm_policies WHERE storage_id = storages.id OR destination_storage_id = storages.id)
	AND NOT EXISTS (SELECT 1 FROM slm_policy_destinations WHERE storage_id = storages.id)
	AND NOT EXISTS (SELECT 1 FROM slm_copies WHERE storage_id = storages.id)
	AND NOT EXISTS (SELECT 1 FROM slm_jobs WHERE destination_id = storages.id AND state IN ('pending', 'running'))
	AND NOT EXISTS (SELECT 1 FROM slm_job_uploads u JOIN slm_jobs j ON j.id = u.job_id WHERE j.destination_id = storages.id)
	AND NOT EXISTS (SELECT 1 FROM slm_tiered WHERE storage_id = storages.id)
	AND NOT EXISTS (SELECT 1 FROM slm_tier_drains WHERE state <> 'done' AND (source_storage_id = storages.id OR target_storage_id = storages.id))
	AND NOT EXISTS (SELECT 1 FROM slm_source_migrations WHERE state <> 'done' AND (source_storage_id = storages.id OR target_storage_id = storages.id))
	AND NOT EXISTS (SELECT 1 FROM file_operations WHERE src_storage_id = storages.id OR dst_storage_id = storages.id)
	AND NOT EXISTS (SELECT 1 FROM versions v JOIN filecache f ON f.id = v.file_id WHERE v.storage_id = storages.id AND f.storage_id <> storages.id)`

// maskConfigKeys replaces the S3 credentials in a storage configuration with their masked form and says whether
// anything changed. A value that is masked already stays: maskKey would shorten it further.
func maskConfigKeys(raw string) (string, bool, error) {
	cfg := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return "", false, err
	}
	changed := false
	for _, name := range []string{"AccessKey", "SecretKey"} {
		k, _ := cfg[name].(string)
		if strings.HasPrefix(k, "******") && len(k) <= len("******1234") {
			continue
		}
		if m := maskKey(k); m != k {
			cfg[name], changed = m, true
		}
	}
	if !changed {
		return raw, false, nil
	}
	b, err := json.Marshal(cfg)
	return string(b), true, err
}

// maskMigrationKeys masks the copies of keys that finished source migrations hold: nothing reads them again.
// An unfinished one needs them whole, to open the replacement and to write it into storages.
func (s *Service) maskMigrationKeys(ctx context.Context) error {
	rows, err := s.Files.DB.Query(ctx, `SELECT id, source_config, replacement_config FROM slm_source_migrations
		WHERE state = 'done' AND (source_config LIKE '%Key":%' OR replacement_config LIKE '%Key":%')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	old := map[int64][2]string{}
	for rows.Next() {
		var id int64
		var c [2]string
		if err := rows.Scan(&id, &c[0], &c[1]); err != nil {
			return err
		}
		old[id] = c
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for id, c := range old {
		source, a, err := maskConfigKeys(c[0])
		if err != nil {
			return fmt.Errorf("source migration %d: %w", id, err)
		}
		replacement, b, err := maskConfigKeys(c[1])
		if err != nil {
			return fmt.Errorf("source migration %d: %w", id, err)
		}
		if !a && !b {
			continue
		}
		if _, err := s.Files.DB.Exec(ctx, `UPDATE slm_source_migrations SET source_config = ?, replacement_config = ? WHERE id = ? AND state = 'done'`, source, replacement, id); err != nil {
			return err
		}
	}
	return nil
}

// withoutKeys returns a storage configuration without its S3 credentials.
func withoutKeys(raw string) (string, error) {
	cfg := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return "", err
	}
	delete(cfg, "AccessKey")
	delete(cfg, "SecretKey")
	b, err := json.Marshal(cfg)
	return string(b), err
}

// forgetKeys deletes the keys of unneeded S3 storages and marks them removed. The row stays: history refers to it.
// The caller holds metaLock.
func (s *Service) forgetKeys(ctx context.Context) error {
	if err := s.maskMigrationKeys(ctx); err != nil {
		return err
	}
	rows, err := s.Files.DB.Query(ctx, `SELECT id, config FROM storages WHERE `+unneededS3)
	if err != nil {
		return err
	}
	defer rows.Close()
	old := map[int64]string{}
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		old[id] = raw
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if len(old) == 0 {
		return nil
	}
	if err := s.Files.DB.InTx(ctx, func(tx *db.Tx) error {
		for id, raw := range old {
			b, err := withoutKeys(raw)
			if err != nil {
				return fmt.Errorf("storage %d: %w", id, err)
			}
			if _, err := tx.Exec(ctx, `UPDATE storages SET kind = 'removed', config = ? WHERE id = ? AND config = ? AND `+unneededS3, b, id, raw); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	var errs []error
	for id := range old {
		errs = append(errs, s.Files.InvalidateBackend(id)) // a backend that stayed needed just reopens
	}
	return errors.Join(errs...)
}

// RescanMount re-reads a mount's whole tree from its storage and returns the folders read.
func (s *Service) RescanMount(ctx context.Context, id int64, progress ...func(dir string, files int)) (int, error) {
	var sid int64
	if err := s.Files.DB.QueryRow(ctx, `SELECT storage_id FROM mounts WHERE id = ?`, id).Scan(&sid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, files.ErrNotExist
		}
		return 0, err
	}
	return s.Files.Rescan(ctx, sid, progress...)
}

// RescanProgress is where RescanAll is: Mount of Mounts, the folder just read and the totals so far.
type RescanProgress struct {
	Point, Dir     string
	Mount, Mounts  int
	Folders, Files int
}

// RescanAll rescans every mount, calling progress after every folder. It stops at the first failure and says
// which mount failed.
func (s *Service) RescanAll(ctx context.Context, progress ...func(RescanProgress)) (folders int, err error) {
	ms, err := s.Mounts(ctx)
	if err != nil {
		return 0, err
	}
	at := RescanProgress{Mounts: len(ms)}
	for i, m := range ms {
		at.Point, at.Mount = m.Point, i+1
		n, err := s.RescanMount(ctx, m.ID, func(dir string, files int) {
			at.Dir, at.Folders, at.Files = dir, at.Folders+1, at.Files+files
			for _, p := range progress {
				p(at)
			}
		})
		folders += n
		if err != nil {
			return folders, fmt.Errorf("mount %s: %w", m.Point, err)
		}
	}
	return folders, nil
}
