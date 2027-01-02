package users

import (
	"context"
	"encoding/json"

	"kaliumstorage/internal/config"
	"kaliumstorage/internal/db"
)

// OIDCProviders returns the providers an admin saved in the database (the config file ones are separate).
// shortcut: client secrets are stored as-is, like S3 mount keys; protect the database like the secret it holds.
func (s *Service) OIDCProviders(ctx context.Context) ([]config.OIDCProvider, error) {
	rows, err := s.DB.Query(ctx, `SELECT config FROM oidc_providers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []config.OIDCProvider
	for rows.Next() {
		var raw string
		var p config.OIDCProvider
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Service) SaveOIDCProvider(ctx context.Context, p config.OIDCProvider) error {
	if err := p.Validate(); err != nil {
		return err
	}
	b, _ := json.Marshal(p)
	_, err := s.DB.Exec(ctx, `INSERT INTO oidc_providers (id, config) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET config = excluded.config`, p.ID, string(b))
	return err
}

// DeleteOIDCProvider also unlinks the provider from accounts that have a password, so a later provider with the same
// ID cannot sign in to them. SSO-only accounts keep their link: it is the only way back to their files.
func (s *Service) DeleteOIDCProvider(ctx context.Context, id string) error {
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, accountLock); err != nil {
			return err
		}
		r, err := tx.Exec(ctx, `DELETE FROM oidc_providers WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err == nil && n == 0 {
			return ErrNotFound
		}
		const local = ` AND user_id IN (SELECT id FROM users WHERE password_hash <> '')`
		if _, err := tx.Exec(ctx, `DELETE FROM group_members WHERE source = ?`+local, "oidc:"+id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM identities WHERE provider = ?`+local, id)
		return err
	})
}
