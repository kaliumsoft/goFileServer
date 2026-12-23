package vfs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

var ErrInvalidMount = errors.New("invalid mount")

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
		return err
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
// the local folder, or the folder (prefix) inside an S3 bucket. Endpoint, bucket and keys stay: unmount and re-add to change them.
// Files only in the old path leave the tree (they stay where they were). Shares and trash entries of those files stop working.
// slmOnly hides the mount from users; it is stored on the storage row.
func (s *Service) UpdateMount(ctx context.Context, id int64, point, path, scopeKind, scopeName string, readOnly, slmOnly bool) error {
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
	return s.Files.DB.InTx(ctx, func(tx *db.Tx) error {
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
		var c struct{ Root, Endpoint, Bucket, Prefix string }
		json.Unmarshal([]byte(cfg), &c) // never read SecretKey into anything shown to the UI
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
			m.Where = "s3://" + c.Bucket + "/" + strings.Trim(c.Prefix, "/") + " @ " + c.Endpoint
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteMount unmounts; the files stay on disk and the storage row is kept so a re-mount keeps file ids.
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
	return nil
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
