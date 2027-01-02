package users

import (
	"context"
	"database/sql"
	"strings"

	"kaliumstorage/internal/db"
)

// Account changes share a transaction lock so concurrent demotions cannot remove the last admin.
const accountLock int64 = -1

type Group struct {
	ID   int64
	Name string
}

func (s *Service) List(ctx context.Context) ([]*User, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+cols+` FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Service) Update(ctx context.Context, id int64, displayName, email string, admin, disabled bool, quota int64) error {
	if quota < -1 {
		return ErrInvalid
	}
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, accountLock); err != nil {
			return err
		}
		var name string
		var wasAdmin, wasDisabled bool
		err := tx.QueryRow(ctx, `SELECT username, is_admin, disabled FROM users WHERE id = ?`, id).Scan(&name, &wasAdmin, &wasDisabled)
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if wasAdmin && !wasDisabled && (!admin || disabled) {
			var remaining int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE is_admin = TRUE AND disabled = FALSE AND id <> ?`, id).Scan(&remaining); err != nil {
				return err
			}
			if remaining == 0 {
				return ErrLastAdmin
			}
		}
		if displayName == "" {
			displayName = name
		}
		_, err = tx.Exec(ctx, `UPDATE users SET display_name = ?, email = ?, is_admin = ?, disabled = ?, quota = ? WHERE id = ?`, displayName, email, admin, disabled, quota, id)
		return err
	})
}

func validGroup(name string) bool {
	return name != "" && name == strings.TrimSpace(name) && len(name) <= 128 && !strings.ContainsAny(name, "\x00\r\n")
}

func (s *Service) Groups(ctx context.Context) ([]Group, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, name FROM groups ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		var g Group
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Service) CreateGroup(ctx context.Context, name string) (*Group, error) {
	if !validGroup(name) {
		return nil, ErrInvalid
	}
	g := &Group{Name: name}
	err := s.DB.QueryRow(ctx, `INSERT INTO groups (name) VALUES (?) ON CONFLICT (name) DO NOTHING RETURNING id`, name).Scan(&g.ID)
	if err == sql.ErrNoRows {
		return nil, ErrExists
	}
	return g, err
}

func (s *Service) DeleteGroup(ctx context.Context, id int64) error {
	r, err := s.DB.Exec(ctx, `DELETE FROM groups WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// MembershipsByUser returns every user's group ids in one query, for pages that list all users. local holds those
// set here, which SetGroups replaces; all also holds those the sign-in service gives.
func (s *Service) MembershipsByUser(ctx context.Context) (local, all map[int64][]int64, err error) {
	rows, err := s.DB.Query(ctx, `SELECT user_id, group_id, source = 'local' FROM group_members`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	local, all = map[int64][]int64{}, map[int64][]int64{}
	for rows.Next() {
		var uid, gid int64
		var here bool
		if err := rows.Scan(&uid, &gid, &here); err != nil {
			return nil, nil, err
		}
		all[uid] = append(all[uid], gid)
		if here {
			local[uid] = append(local[uid], gid)
		}
	}
	return local, all, rows.Err()
}

func (s *Service) Memberships(ctx context.Context, userID int64) ([]Group, error) {
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT g.id, g.name FROM groups g JOIN group_members m ON m.group_id = g.id WHERE m.user_id = ? ORDER BY g.name`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		var g Group
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Service) SetGroups(ctx context.Context, userID int64, groupIDs []int64) error {
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, accountLock); err != nil {
			return err
		}
		var id int64
		if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE id = ?`, userID).Scan(&id); err != nil {
			if err == sql.ErrNoRows {
				return ErrNotFound
			}
			return err
		}
		for _, groupID := range groupIDs {
			if err := tx.QueryRow(ctx, `SELECT id FROM groups WHERE id = ?`, groupID).Scan(&id); err != nil {
				if err == sql.ErrNoRows {
					return ErrNotFound
				}
				return err
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM group_members WHERE user_id = ? AND source = 'local'`, userID); err != nil {
			return err
		}
		for _, groupID := range groupIDs {
			if _, err := tx.Exec(ctx, `INSERT INTO group_members (group_id, user_id, source) VALUES (?, ?, 'local') ON CONFLICT DO NOTHING`, groupID, userID); err != nil {
				return err
			}
		}
		return nil
	})
}

// Delete removes the account with its app passwords, memberships, identities, mounts and shares (FK cascade).
// shortcut: the home storage's files stay on disk/S3 (and the trash rows go), purge by hand, build a purge job when asked.
func (s *Service) Delete(ctx context.Context, id int64) error {
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, accountLock); err != nil {
			return err
		}
		var admin, disabled bool
		err := tx.QueryRow(ctx, `SELECT is_admin, disabled FROM users WHERE id = ?`, id).Scan(&admin, &disabled)
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if admin && !disabled {
			var remaining int
			if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE is_admin = TRUE AND disabled = FALSE AND id <> ?`, id).Scan(&remaining); err != nil {
				return err
			}
			if remaining == 0 {
				return ErrLastAdmin
			}
		}
		// What they deleted from another user's home (a shared folder) stays in that user's trash.
		if _, err := tx.Exec(ctx, `UPDATE trash SET owner_id = (SELECT MAX(u.id) FROM users u WHERE u.home_storage_id = trash.storage_id AND u.id <> ?)
			WHERE owner_id = ? AND storage_id IN (SELECT home_storage_id FROM users WHERE id <> ? AND home_storage_id IS NOT NULL)`, id, id, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM trash WHERE owner_id = ?`, id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM users WHERE id = ?`, id)
		return err
	})
}

type AppPassword struct {
	ID                  int64
	UserID              int64
	Name                string
	CreatedAt, LastUsed int64
}

// AppPasswords lists every user's app passwords (never the secrets: only hashes are stored).
func (s *Service) AppPasswords(ctx context.Context) ([]AppPassword, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, user_id, name, created_at, last_used FROM app_passwords ORDER BY user_id, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AppPassword
	for rows.Next() {
		var a AppPassword
		if err := rows.Scan(&a.ID, &a.UserID, &a.Name, &a.CreatedAt, &a.LastUsed); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Service) RevokeAppPassword(ctx context.Context, id int64) error {
	r, err := s.DB.Exec(ctx, `DELETE FROM app_passwords WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

func (s *Service) RenameGroup(ctx context.Context, id int64, name string) error {
	if !validGroup(name) {
		return ErrInvalid
	}
	r, err := s.DB.Exec(ctx, `UPDATE groups SET name = ? WHERE id = ? AND NOT EXISTS (SELECT 1 FROM groups WHERE name = ? AND id <> ?)`, name, id, name, id)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n > 0 {
		return err
	}
	var x int64
	if err := s.DB.QueryRow(ctx, `SELECT id FROM groups WHERE id = ?`, id).Scan(&x); err == sql.ErrNoRows {
		return ErrNotFound
	}
	return ErrExists
}
