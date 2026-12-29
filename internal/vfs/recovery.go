package vfs

// Admin recovery and cleanup: the trash and older versions of every user and mount. Nothing here opens file contents.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"

	"github.com/google/uuid"

	"ncclone/internal/files"
	"ncclone/internal/storage"
	"ncclone/internal/users"
)

// Space is one storage that holds trash or versions: a user's home, a group folder or a mount.
type Space struct {
	ID   int64
	Name string
}

// RecoveryVersions sums the older versions of one file.
type RecoveryVersions struct {
	FileID, StorageID int64
	Path              string
	Versions          int
	Size              int64
}

// Selection names what an admin purge removes: everything in Space older than Before (unix seconds),
// or, with Before 0, the listed IDs (trash items, or files for versions) wherever they are.
type Selection struct {
	Space, Before int64
	IDs           []int64
}

const openStorages = ` NOT IN (SELECT id FROM storages WHERE kind = 'removed')`

func (s *Service) adminOnly(ctx context.Context, u *users.User) (*users.User, error) {
	u, err := s.principal(ctx, u)
	if err != nil {
		return nil, err
	}
	if !u.IsAdmin {
		return nil, ErrForbidden
	}
	return u, nil
}

// Spaces lists users first, then group folders, mounts and storages nothing names any more.
func (s *Service) Spaces(ctx context.Context, admin *users.User) ([]Space, error) {
	if _, err := s.adminOnly(ctx, admin); err != nil {
		return nil, err
	}
	rows, err := s.Files.DB.Query(ctx, `SELECT x.sid, x.name, x.ord FROM (
		SELECT home_storage_id AS sid, 'User: ' || username AS name, 1 AS ord FROM users WHERE home_storage_id IS NOT NULL
		UNION ALL SELECT storage_id, 'Group folder: ' || name, 2 FROM group_folders
		UNION ALL SELECT storage_id, 'Mount: ' || mount_point, 3 FROM mounts WHERE folder_id IS NULL
		UNION ALL SELECT storage_id, '', 4 FROM trash
		UNION ALL SELECT storage_id, '', 4 FROM versions) x
		WHERE x.sid`+openStorages+` GROUP BY x.sid, x.name, x.ord ORDER BY x.ord, x.name, x.sid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Space
	at := map[int64]int{}
	for rows.Next() {
		var sp Space
		var ord int
		if err := rows.Scan(&sp.ID, &sp.Name, &ord); err != nil {
			return nil, err
		}
		if i, ok := at[sp.ID]; ok {
			if sp.Name != "" {
				out[i].Name += ", " + sp.Name
			}
			continue
		}
		if sp.Name == "" {
			sp.Name = fmt.Sprintf("Storage #%d", sp.ID)
		}
		at[sp.ID] = len(out)
		out = append(out, sp)
	}
	return out, rows.Err()
}

func inIDs(column string, ids []int64, args []any) (string, []any) {
	for _, id := range ids {
		args = append(args, id)
	}
	return ` AND ` + column + ` IN (?` + strings.Repeat(`, ?`, len(ids)-1) + `)`, args
}

// trashWhere filters trash rows; space 0 is every space.
func trashWhere(space, before int64, ids []int64) (string, []any) {
	where, args := ` FROM trash WHERE storage_id`+openStorages, []any{}
	if space > 0 {
		where, args = where+` AND storage_id = ?`, append(args, space)
	}
	if before > 0 {
		where, args = where+` AND deleted_at < ?`, append(args, before)
	}
	if len(ids) > 0 {
		var in string
		in, args = inIDs("id", ids, args)
		where += in
	}
	return where, args
}

// valid refuses a purge by age without a space, and returns false when nothing was chosen.
func (sel *Selection) valid() (bool, error) {
	if sel.Before > 0 {
		if sel.Space <= 0 {
			return false, files.ErrInvalid
		}
		sel.IDs = nil
		return true, nil
	}
	sel.Space = 0
	return len(sel.IDs) > 0, nil
}

func (s *Service) trashRows(ctx context.Context, where string, args []any, tail string) ([]files.TrashEntry, error) {
	rows, err := s.Files.DB.Query(ctx, `SELECT id, storage_id, original_path, is_dir, size, deleted_at`+where+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []files.TrashEntry
	for rows.Next() {
		var t files.TrashEntry
		if err := rows.Scan(&t.ID, &t.StorageID, &t.OriginalPath, &t.IsDir, &t.Size, &t.DeletedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Service) totals(ctx context.Context, query string, args []any) (n int, size int64, err error) {
	err = s.Files.DB.QueryRow(ctx, query, args...).Scan(&n, &size)
	return
}

// AdminTrash lists a page of the trash of one space (0 = all), newest first, with the totals.
func (s *Service) AdminTrash(ctx context.Context, admin *users.User, space int64, limit, offset int) ([]files.TrashEntry, int, int64, error) {
	if _, err := s.adminOnly(ctx, admin); err != nil {
		return nil, 0, 0, err
	}
	where, args := trashWhere(space, 0, nil)
	n, size, err := s.totals(ctx, `SELECT COUNT(*), CAST(COALESCE(SUM(size), 0) AS BIGINT)`+where, args)
	if err != nil {
		return nil, 0, 0, err
	}
	rows, err := s.trashRows(ctx, where, append(args, limit, offset), ` ORDER BY deleted_at DESC, id DESC LIMIT ? OFFSET ?`)
	return rows, n, size, err
}

// AdminTrashMatch counts what AdminPurgeTrash would remove.
func (s *Service) AdminTrashMatch(ctx context.Context, admin *users.User, sel Selection) (int, int64, error) {
	if _, err := s.adminOnly(ctx, admin); err != nil {
		return 0, 0, err
	}
	if ok, err := sel.valid(); !ok {
		return 0, 0, err
	}
	where, args := trashWhere(sel.Space, sel.Before, sel.IDs)
	return s.totals(ctx, `SELECT COUNT(*), CAST(COALESCE(SUM(size), 0) AS BIGINT)`+where, args)
}

// recordAdmin writes the log line and the activity entry of one admin action; the owner of a home sees it too.
func (s *Service) recordAdmin(ctx context.Context, admin *users.User, kind, viewPath string, sid int64, p string, isDir bool) {
	slog.WarnContext(ctx, "admin "+kind, "storage", sid, "path", p, "user", admin.Username)
	owner, err := s.storageOwner(ctx, sid)
	if err != nil {
		slog.WarnContext(ctx, "activity owner unknown", "storage", sid, "err", err)
	}
	if owner == admin.ID || viewPath == "" {
		viewPath = p
	}
	s.note(ctx, admin, kind, viewPath, &Node{Entry: &files.Entry{Path: p, IsDir: isDir}, OwnerID: owner})
}

// AdminRestoreTrash puts anyone's trash item into a new admin_restored-<uuid> folder, under its original path, within
// the quota of that space. It never goes back to the original place, so a taken name or a missing parent cannot stop it.
// It returns the storage and the path as users of that space see it.
func (s *Service) AdminRestoreTrash(ctx context.Context, admin *users.User, trashID int64) (int64, string, error) {
	if _, err := s.adminOnly(ctx, admin); err != nil {
		return 0, "", err
	}
	t0, err := s.Files.TrashItem(ctx, trashID)
	if err != nil {
		return 0, "", err
	}
	unlock, err := s.lock(ctx, t0.StorageID)
	if err != nil {
		return 0, "", err
	}
	defer unlock()
	admin, err = s.adminOnly(ctx, admin)
	if err != nil {
		return 0, "", err
	}
	t, err := s.Files.TrashItem(ctx, trashID)
	if err != nil {
		return 0, "", err
	}
	_, release, err := s.holdWrite(ctx, t.StorageID, 0, t.Size)
	if err != nil {
		return 0, "", err
	}
	defer release()
	base, rest, err := s.userFolder(ctx, t.StorageID, t.OriginalPath)
	if err != nil {
		return 0, "", err
	}
	rest = path.Join("admin_restored-"+uuid.NewString(), rest)
	dest := path.Join(base, rest)
	dir := base
	for _, name := range strings.Split(path.Dir(rest), "/") {
		dir = path.Join(dir, name)
		// A failure leaves empty folders behind: removing them could remove what a half-done restore put there.
		if _, err := s.Files.Mkdir(ctx, t.StorageID, dir); err != nil {
			return 0, "", err
		}
	}
	moved := *t
	moved.OriginalPath = dest
	if _, err := s.Files.RestoreItem(ctx, admin.ID, &moved); err != nil {
		return 0, "", err
	}
	view := s.mountView(ctx, t.StorageID, rest)
	s.recordAdmin(ctx, admin, "restored", view, t.StorageID, dest, t.IsDir)
	return t.StorageID, view, nil
}

// userFolder splits p after the user's own folder of a per-user mount: that folder, not the storage root, is what
// the user sees as the mount's root. Elsewhere base is empty.
func (s *Service) userFolder(ctx context.Context, sid int64, p string) (base, rest string, err error) {
	rows, err := s.Files.DB.Query(ctx, `SELECT subpath FROM mounts WHERE storage_id = ? AND subpath <> ''`, sid)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	parts := strings.Split(p, "/")
next:
	for rows.Next() {
		var subpath string
		if err := rows.Scan(&subpath); err != nil {
			return "", "", err
		}
		want := strings.Split(subpath, "/")
		if len(parts) <= len(want) {
			continue
		}
		for i, w := range want {
			before, after, user := strings.Cut(w, userVar)
			if user && !(strings.HasPrefix(parts[i], before) && strings.HasSuffix(parts[i], after)) || !user && parts[i] != w {
				continue next
			}
		}
		return path.Join(parts[:len(want)]...), path.Join(parts[len(want):]...), nil
	}
	return "", p, rows.Err()
}

// mountView prefixes p with the mount point of a storage that is a mount.
func (s *Service) mountView(ctx context.Context, sid int64, p string) string {
	var point string
	if s.Files.DB.QueryRow(ctx, `SELECT mount_point FROM mounts WHERE storage_id = ? ORDER BY id LIMIT 1`, sid).Scan(&point) != nil {
		return p
	}
	return path.Join(strings.Trim(point, "/"), p)
}

// AdminPurgeTrash permanently deletes the selected trash items and returns how many went.
// An item that fails does not stop the rest, and neither does a client that goes away.
// shortcut: runs inside the request; make it a job if a purge outlasts proxy timeouts.
func (s *Service) AdminPurgeTrash(ctx context.Context, admin *users.User, sel Selection) (int, error) {
	admin, err := s.adminOnly(ctx, admin)
	if err != nil {
		return 0, err
	}
	if ok, err := sel.valid(); !ok {
		return 0, err
	}
	ctx = context.WithoutCancel(ctx)
	where, args := trashWhere(sel.Space, sel.Before, sel.IDs)
	items, err := s.trashRows(ctx, where, args, ` ORDER BY id`)
	if err != nil {
		return 0, err
	}
	n, errs := 0, []error{}
	for _, item := range items {
		err := func() error {
			unlock, err := s.lock(ctx, item.StorageID)
			if err != nil {
				return err
			}
			defer unlock()
			t, err := s.Files.TrashItem(ctx, item.ID)
			if err != nil {
				return err
			}
			if err := s.Files.PurgeTrash(ctx, *t); err != nil {
				return err
			}
			n++
			s.recordAdmin(ctx, admin, "permanently deleted", t.ViewPath, t.StorageID, t.OriginalPath, t.IsDir)
			return nil
		}()
		if err != nil && !errors.Is(err, files.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}

// versionGroups selects one row per file with older versions. Files in the trash are left out: their versions go with the item.
func versionGroups(space, before int64, ids []int64) (string, []any) {
	q, args := `SELECT f.id AS id, f.storage_id AS sid, f.path AS path, COUNT(*) AS n, CAST(SUM(v.size) AS BIGINT) AS size
		FROM versions v JOIN filecache f ON f.id = v.file_id
		WHERE v.storage_id`+openStorages+` AND f.path NOT LIKE '`+storage.Internal+`/%'`, []any{}
	if space > 0 {
		q, args = q+` AND f.storage_id = ?`, append(args, space)
	}
	if before > 0 {
		q, args = q+` AND v.created_at < ?`, append(args, before)
	}
	if len(ids) > 0 {
		var in string
		in, args = inIDs("f.id", ids, args)
		q += in
	}
	return q + ` GROUP BY f.id, f.storage_id, f.path`, args
}

func (s *Service) versionRows(ctx context.Context, query string, args []any) ([]RecoveryVersions, error) {
	rows, err := s.Files.DB.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecoveryVersions
	for rows.Next() {
		var v RecoveryVersions
		if err := rows.Scan(&v.FileID, &v.StorageID, &v.Path, &v.Versions, &v.Size); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AdminVersions lists a page of files with older versions (space 0 = all), largest first, with the number of files.
func (s *Service) AdminVersions(ctx context.Context, admin *users.User, space int64, limit, offset int) ([]RecoveryVersions, int, error) {
	if _, err := s.adminOnly(ctx, admin); err != nil {
		return nil, 0, err
	}
	q, args := versionGroups(space, 0, nil)
	var n int
	if err := s.Files.DB.QueryRow(ctx, `SELECT COUNT(*) FROM (`+q+`) g`, args...).Scan(&n); err != nil {
		return nil, 0, err
	}
	rows, err := s.versionRows(ctx, q+` ORDER BY size DESC, id LIMIT ? OFFSET ?`, append(args, limit, offset))
	return rows, n, err
}

// AdminVersionsMatch counts the versions AdminPurgeVersions would remove, and their size.
func (s *Service) AdminVersionsMatch(ctx context.Context, admin *users.User, sel Selection) (int, int64, error) {
	if _, err := s.adminOnly(ctx, admin); err != nil {
		return 0, 0, err
	}
	if ok, err := sel.valid(); !ok {
		return 0, 0, err
	}
	q, args := versionGroups(sel.Space, sel.Before, sel.IDs)
	return s.totals(ctx, `SELECT CAST(COALESCE(SUM(n), 0) AS BIGINT), CAST(COALESCE(SUM(size), 0) AS BIGINT) FROM (`+q+`) g`, args)
}

// AdminPurgeVersions permanently deletes older versions and returns how many went. Current files are not touched.
func (s *Service) AdminPurgeVersions(ctx context.Context, admin *users.User, sel Selection) (int, error) {
	admin, err := s.adminOnly(ctx, admin)
	if err != nil {
		return 0, err
	}
	if ok, err := sel.valid(); !ok {
		return 0, err
	}
	ctx = context.WithoutCancel(ctx)
	q, args := versionGroups(sel.Space, sel.Before, sel.IDs)
	groups, err := s.versionRows(ctx, q+` ORDER BY id`, args)
	if err != nil {
		return 0, err
	}
	n, errs := 0, []error{}
	for _, g := range groups {
		err := func() error {
			unlock, err := s.lock(ctx, g.StorageID)
			if err != nil {
				return err
			}
			defer unlock()
			// Read again under the lock: the file may have moved or gone to the trash.
			e, err := s.Files.ByID(ctx, g.FileID)
			if err != nil {
				return err
			}
			if e.StorageID != g.StorageID || beneath(e.Path, storage.Internal) {
				return nil
			}
			vs, err := s.Files.Versions(ctx, e.ID)
			if err != nil {
				return err
			}
			vs = slices.DeleteFunc(vs, func(v files.Version) bool { return sel.Before > 0 && v.CreatedAt >= sel.Before })
			removed := 0
			for _, v := range vs {
				if err = s.Files.DeleteVersion(ctx, e.ID, v.ID); err != nil {
					break
				}
				removed++
			}
			if removed > 0 {
				n += removed
				s.recordAdmin(ctx, admin, "deleted older versions of", s.mountView(ctx, e.StorageID, e.Path), e.StorageID, e.Path, false)
			}
			return err
		}()
		if err != nil && !errors.Is(err, files.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}
