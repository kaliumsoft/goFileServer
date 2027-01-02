package vfs

import (
	"context"
	"sort"

	"kaliumstorage/internal/users"
)

// ToggleFavorite stars or unstars the item at view path p for u (needs Read) and reports the new state.
func (s *Service) ToggleFavorite(ctx context.Context, u *users.User, p string) (bool, error) {
	u, err := s.principal(ctx, u)
	if err != nil {
		return false, err
	}
	n, err := s.stat(ctx, u, p) // before the lock: it may call a slow backend
	if err != nil {
		return false, err
	}
	unlock, lerr := s.lock(ctx, metaLock)
	if lerr != nil {
		return false, lerr
	}
	defer unlock()
	res, err := s.Files.DB.Exec(ctx, `DELETE FROM favorites WHERE user_id = ? AND file_id = ?`, u.ID, n.Entry.ID)
	if err != nil {
		return false, err
	}
	if c, _ := res.RowsAffected(); c > 0 {
		return false, nil
	}
	_, err = s.Files.DB.Exec(ctx, `INSERT INTO favorites (user_id, file_id) VALUES (?, ?)`, u.ID, n.Entry.ID)
	return true, err
}

// FavoriteIDs returns the file ids u has starred.
func (s *Service) FavoriteIDs(ctx context.Context, u *users.User) (map[int64]bool, error) {
	rows, err := s.Files.DB.Query(ctx, `SELECT file_id FROM favorites WHERE user_id = ?`, u.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// Favorites resolves the starred items to the paths u sees now; items u can no longer read are skipped.
func (s *Service) Favorites(ctx context.Context, u *users.User) ([]*Node, error) {
	ids, err := s.FavoriteIDs(ctx, u)
	if err != nil {
		return nil, err
	}
	u, err = s.principal(ctx, u)
	if err != nil {
		return nil, err
	}
	var out []*Node
	for id := range ids {
		if n, err := s.statByID(ctx, u, id); err == nil {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ViewPath < out[j].ViewPath })
	return out, nil
}
