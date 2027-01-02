package vfs

import (
	"context"
	"errors"
	"io"
	"path"
	"slices"
	"strings"

	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
)

// mountTrashStorages returns the storages of the mounts u may delete in: their trash is shared by everyone with that right.
func (s *Service) mountTrashStorages(ctx context.Context, u *users.User) ([]int64, error) {
	roots, err := s.roots(ctx, u)
	if err != nil {
		return nil, err
	}
	var sids []int64
	for _, r := range roots {
		if strings.HasPrefix(r.key, "m") && r.permissions&Delete != 0 {
			sids = append(sids, r.sid)
		}
	}
	return sids, nil
}

// PurgeTrash permanently deletes one trash item of the user's own files or of a mount (see canPurge).
func (s *Service) PurgeTrash(ctx context.Context, u *users.User, trashID int64) error {
	t0, err := s.Files.TrashItem(ctx, trashID)
	if err != nil {
		return err
	}
	unlock, lerr := s.lock(ctx, t0.StorageID)
	if lerr != nil {
		return lerr
	}
	defer unlock()
	u, err = s.principal(ctx, u)
	if err != nil {
		return err
	}
	t, err := s.Files.TrashItem(ctx, trashID)
	if err != nil {
		return err
	}
	roots, err := s.roots(ctx, u)
	if err != nil {
		return err
	}
	if !canRestore(u, t, roots) {
		return files.ErrNotExist
	}
	if !canPurge(u, t, roots) {
		return forbid("only the owner of the shared folder can delete this permanently")
	}
	if err := s.Files.PurgeTrash(ctx, *t); err != nil {
		return err
	}
	s.note(ctx, u, "permanently deleted", trashPath(u, t), &Node{Entry: &files.Entry{IsDir: t.IsDir}})
	return nil
}

// EmptyTrash permanently deletes everything TrashItems lists for u, except what only another user may purge.
// An item that fails does not stop the rest, and neither does a client that goes away.
func (s *Service) EmptyTrash(ctx context.Context, u *users.User) error {
	ctx = context.WithoutCancel(ctx)
	items, err := s.TrashItems(ctx, u)
	if err != nil {
		return err
	}
	var errs []error
	for _, t := range items {
		if t.NoPurge {
			continue
		}
		if err := s.PurgeTrash(ctx, u, t.ID); err != nil && !errors.Is(err, files.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// canPurge: everything deleted from the user's own home is theirs, whoever deleted it; elsewhere the user needs delete
// rights on a mount over that storage. A share gives no such right: its recipient must not destroy the owner's files.
func canPurge(u *users.User, t *files.TrashEntry, roots []root) bool {
	if t.StorageID == u.HomeStorageID {
		return true
	}
	return slices.ContainsFunc(roots, func(r root) bool {
		// A per-user mount shares one storage, so only what was deleted from the user's own folder counts.
		return strings.HasPrefix(r.key, "m") && r.sid == t.StorageID && r.permissions&Delete != 0 && beneath(t.OriginalPath, r.physical)
	})
}

// canRestore: what the user may purge, and through a share root with delete rights (which covers only part of the
// sharer's storage) what they deleted themselves.
func canRestore(u *users.User, t *files.TrashEntry, roots []root) bool {
	return canPurge(u, t, roots) || t.OwnerID == u.ID && slices.ContainsFunc(roots, func(r root) bool {
		return strings.HasPrefix(r.key, "s") && r.sid == t.StorageID && r.permissions&Delete != 0 && beneath(t.OriginalPath, r.physical)
	})
}

// trashPath is where u knows the item from: in u's own home the stored path, not the path a recipient saw.
func trashPath(u *users.User, t *files.TrashEntry) string {
	if t.StorageID == u.HomeStorageID {
		return t.OriginalPath
	}
	return t.ViewPath
}

// TrashItems lists the user's own deleted items plus what anyone deleted in the user's home (share recipients) and in
// mounts (admin mounts and group folders) the user may delete in: a mount keeps one trash for all its writers, like
// Nextcloud's group folders.
func (s *Service) TrashItems(ctx context.Context, u *users.User) ([]files.TrashEntry, error) {
	sids, err := s.mountTrashStorages(ctx, u)
	if err != nil {
		return nil, err
	}
	items, err := s.Files.TrashItems(ctx, u.ID, append(sids, u.HomeStorageID)...)
	if err != nil {
		return nil, err
	}
	roots, err := s.roots(ctx, u)
	if err != nil {
		return nil, err
	}
	items = slices.DeleteFunc(items, func(t files.TrashEntry) bool { return t.OwnerID != u.ID && !canRestore(u, &t, roots) })
	for i := range items {
		items[i].ViewPath, items[i].NoPurge = trashPath(u, &items[i]), !canPurge(u, &items[i], roots)
	}
	return items, nil
}

// RestoreTrash puts a trash item back. Allowed for the user's own items, for any item deleted from the user's home, and
// for any item of a mount the user may delete in.
// Either way the user must still be allowed to delete where it goes back (not removed from the group since); otherwise it looks missing.
func (s *Service) RestoreTrash(ctx context.Context, u *users.User, trashID int64) (*files.Entry, error) {
	t0, err := s.Files.TrashItem(ctx, trashID)
	if err != nil {
		return nil, err
	}
	unlock, lerr := s.lock(ctx, t0.StorageID)
	if lerr != nil {
		return nil, lerr
	}
	defer unlock()
	u, err = s.principal(ctx, u)
	if err != nil {
		return nil, err
	}
	t, err := s.Files.TrashItem(ctx, trashID)
	if err != nil {
		return nil, err
	}
	roots, err := s.roots(ctx, u)
	if err != nil {
		return nil, err
	}
	if !canRestore(u, t, roots) {
		return nil, files.ErrNotExist
	}
	_, release, err := s.holdWrite(ctx, t.StorageID, 0, t.Size)
	if err != nil {
		return nil, err
	}
	defer release()
	e, err := s.Files.RestoreItem(ctx, u.ID, t)
	if err == nil {
		s.note(ctx, u, "restored", trashPath(u, t), &Node{Entry: e})
	}
	return e, err
}

// versionsOf lists the older versions of n. They can hold what its owner removed before sharing it, so they need Update,
// not only Read; users always have it on their own files.
func (s *Service) versionsOf(ctx context.Context, n *Node) ([]files.Version, error) {
	if n.Entry.IsDir {
		return nil, files.ErrIsDir
	}
	if n.Permissions&Update == 0 {
		return nil, forbid("older versions need edit rights on this file")
	}
	return s.Files.Versions(ctx, n.Entry.ID)
}

// Versions lists older versions of the file at view path p (needs Update).
func (s *Service) Versions(ctx context.Context, u *users.User, p string) (*Node, []files.Version, error) {
	n, err := s.Stat(ctx, u, p)
	if err != nil {
		return nil, nil, err
	}
	v, err := s.versionsOf(ctx, n)
	return n, v, err
}

// DeleteVersion needs Delete on the file, and not through a share: only the owner may erase what a recipient overwrote.
// The version must belong to that file.
func (s *Service) DeleteVersion(ctx context.Context, u *users.User, p string, versionID int64) error {
	unlock, lerr := s.lockPaths(ctx, u, p)
	if lerr != nil {
		return lerr
	}
	defer unlock()
	n, err := s.Stat(ctx, u, p)
	if err != nil {
		return err
	}
	if n.Entry.IsDir {
		return files.ErrIsDir
	}
	if n.Permissions&Delete == 0 {
		return ErrForbidden
	}
	if n.ShareID != 0 {
		return forbid("only the owner of the shared file can delete its older versions")
	}
	return s.Files.DeleteVersion(ctx, n.Entry.ID, versionID)
}

// RestoreVersion needs Update on the file; the version must belong to that file.
func (s *Service) RestoreVersion(ctx context.Context, u *users.User, p string, versionID int64) error {
	unlock, lerr := s.lockPaths(ctx, u, p)
	if lerr != nil {
		return lerr
	}
	defer unlock()
	u, err := s.principal(ctx, u)
	if err != nil {
		return err
	}
	n, err := s.stat(ctx, u, p)
	if err != nil {
		return err
	}
	if n.Entry.IsDir || n.Permissions&Update == 0 {
		return ErrForbidden
	}
	vs, err := s.Files.Versions(ctx, n.Entry.ID)
	if err != nil {
		return err
	}
	for _, v := range vs {
		if v.ID == versionID {
			_, release, err := s.holdWrite(ctx, n.Entry.StorageID, n.Entry.Size, v.Size)
			if err != nil {
				return err
			}
			defer release()
			if _, err = s.Files.RestoreVersion(ctx, n.Entry.ID, versionID); err == nil {
				s.note(ctx, u, "restored an older version of", p, n)
			}
			return err
		}
	}
	return files.ErrNotExist
}

// statByID finds the node u sees for a file ID. It tries each view path the file could have (home, mounts,
// incoming shares) and accepts one only if statWithRoots, which enforces Read, resolves back to the same ID.
func (s *Service) statByID(ctx context.Context, u *users.User, id int64) (*Node, error) {
	e, err := s.Files.ByID(ctx, id)
	if err != nil {
		return nil, err
	}
	roots, err := s.roots(ctx, u)
	if err != nil {
		return nil, err
	}
	var cands []string
	if e.StorageID == u.HomeStorageID {
		cands = append(cands, e.Path)
	}
	for _, r := range roots {
		if r.sid == e.StorageID && beneath(e.Path, r.physical) {
			cands = append(cands, path.Join(r.point, strings.TrimPrefix(strings.TrimPrefix(e.Path, r.physical), "/")))
		}
	}
	for _, p := range cands {
		if n, err := s.statWithRoots(ctx, u, p, roots); err == nil && n.Entry.ID == id {
			return n, nil
		}
	}
	return nil, files.ErrNotExist
}

// StatByID is the file with this ID as u sees it.
func (s *Service) StatByID(ctx context.Context, u *users.User, id int64) (*Node, error) {
	u, err := s.principal(ctx, u)
	if err != nil {
		return nil, err
	}
	return s.statByID(ctx, u, id)
}

// VersionsByID lists the older versions of the file with this ID (needs Update).
func (s *Service) VersionsByID(ctx context.Context, u *users.User, id int64) (*Node, []files.Version, error) {
	unlock, lerr := s.lockFile(ctx, id)
	if lerr != nil {
		return nil, nil, lerr
	}
	defer unlock()
	u, err := s.principal(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	n, err := s.statByID(ctx, u, id)
	if err != nil {
		return nil, nil, err
	}
	v, err := s.versionsOf(ctx, n)
	return n, v, err
}

// OpenVersion opens one stored version of the file with this ID (needs Update).
func (s *Service) OpenVersion(ctx context.Context, u *users.User, id, versionID int64) (io.ReadSeekCloser, *files.Version, error) {
	_, vs, err := s.VersionsByID(ctx, u, id)
	if err != nil {
		return nil, nil, err
	}
	for _, v := range vs {
		if v.ID == versionID {
			f, err := s.Files.Open(ctx, v.StorageID, v.BlobPath)
			return f, &v, err
		}
	}
	return nil, nil, files.ErrNotExist
}

// RestoreVersionByID restores a version of the file with this ID (needs Update).
func (s *Service) RestoreVersionByID(ctx context.Context, u *users.User, id, versionID int64) error {
	unlock, err := s.lockFile(ctx, id)
	if err != nil {
		return err
	}
	u, err = s.principal(ctx, u)
	if err != nil {
		unlock()
		return err
	}
	n, err := s.statByID(ctx, u, id)
	unlock()
	if err != nil {
		return err
	}
	return s.RestoreVersion(ctx, u, n.ViewPath, versionID)
}

// Usage returns the bytes stored in u's home and their quota (-1 = unlimited).
func (s *Service) Usage(ctx context.Context, u *users.User) (used, quota int64, err error) {
	root, err := s.Files.Get(ctx, u.HomeStorageID, "")
	if err != nil {
		return 0, 0, err
	}
	return root.Size, u.Quota, nil
}

// QuotaRoom returns how many more bytes u may store in their home (-1 = unlimited).
func (s *Service) QuotaRoom(ctx context.Context, u *users.User) (int64, error) {
	return s.remaining(ctx, u.HomeStorageID, 0)
}
