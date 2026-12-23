package vfs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

var ErrInvalidFolder = errors.New("invalid group folder: use a name without slashes, and a name no other group folder has")

// FolderGroup is one group's access to a group folder.
type FolderGroup struct {
	GroupID int64
	Name    string
	Write   bool
}

// GroupFolder is a folder the app keeps in its own data dir and shows, under Name, to the members of its groups.
// Quota is in bytes, -1 = unlimited. Access is stored as group mounts with folder_id set, so permissions,
// change propagation, trash and versions work as for any mount.
type GroupFolder struct {
	ID, StorageID, Quota, Used int64
	Name                       string
	Groups                     []FolderGroup
	AllUsers                   bool
	AllUsersWrite              bool
}

func validFolderName(n string) bool {
	return n == strings.TrimSpace(n) && n != "" && !strings.ContainsAny(n, `/\`) && validPath(n) && !hidden(n)
}

func (s *Service) GroupFolders(ctx context.Context) ([]GroupFolder, error) {
	rows, err := s.Files.DB.Query(ctx, `SELECT id, name, storage_id, quota FROM group_folders ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []GroupFolder
	for rows.Next() {
		var f GroupFolder
		if err := rows.Scan(&f.ID, &f.Name, &f.StorageID, &f.Quota); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		f := &out[i]
		if root, err := s.Files.Get(ctx, f.StorageID, ""); err == nil {
			f.Used = root.Size
		}
		gr, err := s.Files.DB.Query(ctx, `SELECT g.id, g.name, NOT m.read_only FROM mounts m JOIN groups g ON g.id = m.group_id WHERE m.folder_id = ? ORDER BY g.name`, f.ID)
		if err != nil {
			return nil, err
		}
		for gr.Next() {
			var g FolderGroup
			if err := gr.Scan(&g.GroupID, &g.Name, &g.Write); err != nil {
				gr.Close()
				return nil, err
			}
			f.Groups = append(f.Groups, g)
		}
		gr.Close()
		if err := gr.Err(); err != nil {
			return nil, err
		}
		var readOnly bool
		if err := s.Files.DB.QueryRow(ctx, `SELECT read_only FROM mounts WHERE folder_id = ? AND user_id IS NULL AND group_id IS NULL`, f.ID).Scan(&readOnly); err == nil {
			f.AllUsers, f.AllUsersWrite = true, !readOnly
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	return out, nil
}

// AddGroupFolder creates the folder's storage (data dir, random directory name so renames never move files).
func (s *Service) AddGroupFolder(ctx context.Context, name string, quota int64) error {
	if !validFolderName(name) || quota < -1 {
		return ErrInvalidFolder
	}
	unlock, lerr := s.lock(ctx, metaLock)
	if lerr != nil {
		return lerr
	}
	defer unlock()
	var rnd [8]byte
	rand.Read(rnd[:])
	return s.Files.DB.InTx(ctx, func(tx *db.Tx) error {
		sid, err := s.Files.CreateLocal(ctx, tx, "groupfolders/"+hex.EncodeToString(rnd[:]))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO group_folders (name, storage_id, quota) VALUES (?, ?, ?)`, name, sid, quota); err != nil {
			return ErrInvalidFolder // the name is unique
		}
		return nil
	})
}

// UpdateGroupFolder renames the folder, sets its quota and replaces the list of groups that can see it.
func (s *Service) UpdateGroupFolder(ctx context.Context, id int64, name string, quota int64, groups []FolderGroup) error {
	if !validFolderName(name) || quota < -1 {
		return ErrInvalidFolder
	}
	unlock, lerr := s.lock(ctx, metaLock)
	if lerr != nil {
		return lerr
	}
	defer unlock()
	return s.Files.DB.InTx(ctx, func(tx *db.Tx) error {
		var sid int64
		if err := tx.QueryRow(ctx, `SELECT storage_id FROM group_folders WHERE id = ?`, id).Scan(&sid); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return files.ErrNotExist
			}
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE group_folders SET name = ?, quota = ? WHERE id = ?`, name, quota, id); err != nil {
			return ErrInvalidFolder
		}
		if _, err := tx.Exec(ctx, `DELETE FROM mounts WHERE folder_id = ?`, id); err != nil {
			return err
		}
		if len(groups) > 0 && groups[0].GroupID == 0 {
			_, err := tx.Exec(ctx, `INSERT INTO mounts (storage_id, mount_point, read_only, folder_id) VALUES (?, ?, ?, ?)`, sid, name, !groups[0].Write, id)
			return err
		}
		for _, g := range groups {
			if _, err := tx.Exec(ctx, `INSERT INTO mounts (storage_id, mount_point, group_id, read_only, folder_id) VALUES (?, ?, ?, ?, ?)`,
				sid, name, g.GroupID, !g.Write, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteGroupFolder removes the folder and its group access; the files stay in the data dir (purge by hand).
func (s *Service) DeleteGroupFolder(ctx context.Context, id int64) error {
	unlock, lerr := s.lock(ctx, metaLock)
	if lerr != nil {
		return lerr
	}
	defer unlock()
	return s.Files.DB.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM mounts WHERE folder_id = ?`, id); err != nil {
			return err
		}
		res, err := tx.Exec(ctx, `DELETE FROM group_folders WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return files.ErrNotExist
		}
		return nil
	})
}
