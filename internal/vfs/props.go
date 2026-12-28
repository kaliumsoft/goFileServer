package vfs

import (
	"context"
	"encoding/xml"
	"strings"
	"unicode/utf8"

	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/users"
)

// Limits on the properties clients store: they are listed with every file of a folder.
const (
	MaxProps     = 100
	MaxPropName  = 255
	MaxPropValue = 16 << 10
)

// Prop is one stored property. Value is well-formed, escaped XML content.
type Prop struct {
	Name  xml.Name
	Value string
}

// PropChange sets a property, or removes it.
type PropChange struct {
	Prop
	Remove bool
}

// SetProps applies changes in order, all or none, to the item at view path p. It needs the right to change the item.
func (s *Service) SetProps(ctx context.Context, u *users.User, p string, changes []PropChange) error {
	n, err := s.Stat(ctx, u, p)
	if err != nil {
		return err
	}
	if n.Permissions&Update == 0 {
		return forbid("this item is read-only for you")
	}
	id := n.Entry.ID
	return s.Files.DB.InTx(ctx, func(tx *db.Tx) error {
		for _, c := range changes {
			var err error
			if c.Remove {
				_, err = tx.Exec(ctx, `DELETE FROM dav_props WHERE file_id = ? AND ns = ? AND name = ?`, id, c.Name.Space, c.Name.Local)
			} else {
				_, err = tx.Exec(ctx, `INSERT INTO dav_props (file_id, ns, name, value) VALUES (?, ?, ?, ?)
					ON CONFLICT (file_id, ns, name) DO UPDATE SET value = excluded.value`, id, c.Name.Space, c.Name.Local, c.Value)
			}
			if err != nil {
				return err
			}
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM dav_props WHERE file_id = ?`, id).Scan(&count); err != nil {
			return err
		}
		if count > MaxProps {
			return ErrQuota
		}
		return nil
	})
}

// Props returns the stored properties of the files in ids.
func (s *Service) Props(ctx context.Context, ids []int64) (map[int64][]Prop, error) {
	out := map[int64][]Prop{}
	for len(ids) > 0 {
		batch := ids[:min(len(ids), 500)]
		ids = ids[len(batch):]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		rows, err := s.Files.DB.Query(ctx, `SELECT file_id, ns, name, value FROM dav_props WHERE file_id IN (?`+
			strings.Repeat(",?", len(args)-1)+`) ORDER BY ns, name`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var p Prop
			if err := rows.Scan(&id, &p.Name.Space, &p.Name.Local, &p.Value); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = append(out[id], p)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// copyProps gives a copy the properties of its source, folder members included, in place of what was there before.
func (s *Service) copyProps(ctx context.Context, src, dst *files.Entry) error {
	n := utf8.RuneCountInString(src.Path)
	return s.Files.DB.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM dav_props WHERE file_id IN (SELECT id FROM filecache WHERE storage_id = ?
			AND (path = ? OR substr(path, 1, ?) = ?))`, dst.StorageID, dst.Path, utf8.RuneCountInString(dst.Path)+1, dst.Path+"/"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO dav_props (file_id, ns, name, value)
			SELECT d.id, p.ns, p.name, p.value FROM dav_props p
			JOIN filecache s ON s.id = p.file_id
			JOIN filecache d ON d.storage_id = ? AND d.path = CAST(? AS TEXT) || substr(s.path, CAST(? AS INTEGER))
			WHERE s.storage_id = ? AND (s.path = ? OR substr(s.path, 1, ?) = ?)`,
			dst.StorageID, dst.Path, n+1, src.StorageID, src.Path, n+1, src.Path+"/")
		return err
	})
}

// SetFavorite stars or unstars the item at view path p for u (needs Read).
func (s *Service) SetFavorite(ctx context.Context, u *users.User, p string, on bool) error {
	n, err := s.Stat(ctx, u, p)
	if err != nil {
		return err
	}
	if n.Permissions&Read == 0 || p == "" {
		return forbid("you cannot mark this item")
	}
	if on {
		_, err = s.Files.DB.Exec(ctx, `INSERT INTO favorites (user_id, file_id) VALUES (?, ?) ON CONFLICT DO NOTHING`, u.ID, n.Entry.ID)
	} else {
		_, err = s.Files.DB.Exec(ctx, `DELETE FROM favorites WHERE user_id = ? AND file_id = ?`, u.ID, n.Entry.ID)
	}
	return err
}
