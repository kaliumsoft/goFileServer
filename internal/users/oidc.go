package users

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"

	"kaliumstorage/internal/db"
)

// oidcAdminTTL is how long an IdP admin grant lasts without a new OIDC login. A removed or disabled identity cannot
// log in again, so its admin rights lapse here instead of living as long as its sessions and app passwords.
const oidcAdminTTL = 24 * time.Hour

// adminUntil is the admin_until value for an identity whose latest login had admin = admin.
func adminUntil(admin bool) int64 {
	if !admin {
		return 0
	}
	return time.Now().Add(oidcAdminTTL).Unix()
}

type OIDCProfile struct {
	Username, DisplayName, Email string
}

// claimText makes an IdP claim safe to store: no control characters, at most max runes (the same limits as
// SetProfile). An email without an @ is dropped, as SetProfile refuses it.
func claimText(v string, max int) string {
	v = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(v))
	if rs := []rune(v); len(rs) > max {
		v = string(rs[:max])
	}
	return v
}

// LinkOIDC never provisions, reassigns or grants privileges. ProvisionOIDC syncs claims at the next login.
func (s *Service) LinkOIDC(ctx context.Context, uid int64, sessionHash, provider, subject string) error {
	if provider == "" || subject == "" || len(provider) > 128 || len(subject) > 512 {
		return ErrInvalid
	}
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, accountLock); err != nil {
			return err
		}
		var valid int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users u JOIN sessions s ON s.user_id = u.id
			WHERE u.id = ? AND s.token_hash = ? AND u.disabled = FALSE AND u.password_hash <> ''`, uid, sessionHash).Scan(&valid); err != nil {
			return err
		}
		if valid != 1 {
			return ErrInvalid
		}
		var taken int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM identities WHERE provider = ? AND (subject = ? OR user_id = ?)`, provider, subject, uid).Scan(&taken); err != nil {
			return err
		}
		if taken != 0 {
			return ErrExists
		}
		_, err := tx.Exec(ctx, `INSERT INTO identities (provider, subject, user_id) VALUES (?, ?, ?)`, provider, subject, uid)
		return err
	})
}

// UnlinkOIDC removes a login from an account that has a password; without one it would lock the user out.
func (s *Service) UnlinkOIDC(ctx context.Context, uid int64, provider string) error {
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, accountLock); err != nil {
			return err
		}
		r, err := tx.Exec(ctx, `DELETE FROM identities WHERE user_id = ? AND provider = ?
			AND EXISTS (SELECT 1 FROM users WHERE id = ? AND password_hash <> '')`, uid, provider, uid)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, ErrNotFound)
		}
		_, err = tx.Exec(ctx, `DELETE FROM group_members WHERE user_id = ? AND source = ?`, uid, "oidc:"+provider)
		return err
	})
}

// ProvisionOIDC binds only provider and subject; email and preferred username never link accounts.
func (s *Service) ProvisionOIDC(ctx context.Context, provider, subject string, profile OIDCProfile, groups []string, admin bool) (*User, error) {
	if provider == "" || subject == "" || len(provider) > 128 || len(subject) > 512 {
		return nil, ErrInvalid
	}
	profile.DisplayName = claimText(profile.DisplayName, 100)
	profile.Email = claimText(profile.Email, 254)
	if profile.Email != "" && !strings.Contains(profile.Email, "@") {
		profile.Email = ""
	}
	// Invalid names are skipped, never repaired: a trimmed name could grant access to another group.
	var valid, skipped []string
	for _, name := range groups {
		if validGroup(name) {
			valid = append(valid, name)
		} else {
			skipped = append(skipped, name)
		}
	}
	if len(skipped) > 0 {
		slog.WarnContext(ctx, "oidc group names skipped", "provider", provider, "count", len(skipped), "first", fmt.Sprintf("%.200q", skipped[0])) // clipped: the name comes from the sign-in service
	}
	var uid int64
	err := s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, accountLock); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT user_id FROM identities WHERE provider = ? AND subject = ?`, provider, subject).Scan(&uid)
		switch {
		case err == sql.ErrNoRows:
			username, err := oidcUsername(ctx, tx, provider, subject, profile.Username)
			if err != nil {
				return err
			}
			sid, err := s.Files.CreateHome(ctx, tx, username)
			if err != nil {
				return err
			}
			display := profile.DisplayName
			if display == "" {
				display = username
			}
			if err := tx.QueryRow(ctx, `INSERT INTO users (username, display_name, email, home_storage_id, created_at) VALUES (?, ?, ?, ?, ?) RETURNING id`, username, display, profile.Email, sid, time.Now().Unix()).Scan(&uid); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO identities (provider, subject, user_id, provider_admin, admin_until) VALUES (?, ?, ?, ?, ?)`, provider, subject, uid, admin, adminUntil(admin)); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if _, err := tx.Exec(ctx, `UPDATE identities SET provider_admin = ?, admin_until = ? WHERE provider = ? AND subject = ?`, admin, adminUntil(admin), provider, subject); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE users SET display_name = CASE WHEN ? = '' THEN username ELSE ? END, email = ? WHERE id = ? AND password_hash = ''`, profile.DisplayName, profile.DisplayName, profile.Email, uid); err != nil {
				return err
			}
		}
		source := "oidc:" + provider
		if _, err := tx.Exec(ctx, `DELETE FROM group_members WHERE user_id = ? AND source = ?`, uid, source); err != nil {
			return err
		}
		for _, name := range valid {
			if _, err := tx.Exec(ctx, `INSERT INTO groups (name) VALUES (?) ON CONFLICT (name) DO NOTHING`, name); err != nil {
				return err
			}
			var gid int64
			if err := tx.QueryRow(ctx, `SELECT id FROM groups WHERE name = ?`, name).Scan(&gid); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO group_members (group_id, user_id, source) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, gid, uid, source); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.ByID(ctx, uid)
}

func oidcUsername(ctx context.Context, tx *db.Tx, provider, subject, preferred string) (string, error) {
	var b strings.Builder
	for _, c := range preferred {
		if b.Len() >= 48 {
			break
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("._@-", c) {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
	}
	base := strings.TrimLeft(b.String(), ".")
	if base == "" {
		base = "oidc"
	}
	hash := sha256.Sum256([]byte(provider + "\x00" + subject))
	suffix := hex.EncodeToString(hash[:5])
	for n := 0; n < 100; n++ {
		name := base
		if n > 0 {
			name += "-" + suffix
			if n > 1 {
				name += fmt.Sprint(n)
			}
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE lower(username) = lower(?)`, name).Scan(&count); err != nil {
			return "", err
		}
		if count == 0 {
			return name, nil
		}
	}
	return "", ErrExists
}

// LinkedProviders lists login methods for one user, or all users for the admin page (userID zero).
func (s *Service) LinkedProviders(ctx context.Context, userID int64) (map[int64][]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT user_id, provider FROM identities WHERE (? = 0 OR user_id = ?) ORDER BY user_id, provider`, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64][]string)
	for rows.Next() {
		var uid int64
		var provider string
		if err := rows.Scan(&uid, &provider); err != nil {
			return nil, err
		}
		out[uid] = append(out[uid], provider)
	}
	return out, rows.Err()
}

var (
	ErrMergeConflict = errors.New("choose an active SSO-only duplicate and a different enabled local account without a login from that provider")
	ErrMergeQuota    = errors.New("the destination account does not have enough free quota")
)

// CheckMerge refuses a merge that cannot succeed, before any file is copied. MergeOIDC checks again when it commits.
func (s *Service) CheckMerge(ctx context.Context, src, dst *User, provider string) error {
	if src.ID == dst.ID || src.Disabled || dst.Disabled || src.LocalAdmin || src.passwordHash != "" || dst.passwordHash == "" || provider == "" {
		return ErrMergeConflict
	}
	linked, err := s.LinkedProviders(ctx, 0)
	if err != nil {
		return err
	}
	if len(linked[src.ID]) != 1 || linked[src.ID][0] != provider || slices.Contains(linked[dst.ID], provider) {
		return ErrMergeConflict
	}
	from, err := s.Files.Get(ctx, src.HomeStorageID, "")
	if err != nil {
		return err
	}
	to, err := s.Files.Get(ctx, dst.HomeStorageID, "")
	if err != nil {
		return err
	}
	if dst.Quota >= 0 && from.Size > dst.Quota-to.Size {
		return ErrMergeQuota
	}
	return nil
}

// MergeOIDC moves one duplicate's login to an existing local account. Retain the disabled
// home for recovery and to isolate old share IDs, versions, permissions and trash.
func (s *Service) MergeOIDC(ctx context.Context, src, dst *User, provider string) error {
	if err := s.CheckMerge(ctx, src, dst, provider); err != nil {
		return err
	}
	root, err := s.Files.Get(ctx, src.HomeStorageID, "")
	if err != nil {
		return err
	}
	folder := "Files from " + src.Username
	return s.Files.ImportHome(ctx, root, dst.HomeStorageID, folder, func(tx *db.Tx, size int64) error {
		if err := tx.Lock(ctx, accountLock); err != nil {
			return err
		}
		// Recheck both accounts after staging. A competing claim or a changed home cancels the import.
		var quota, used int64
		err := tx.QueryRow(ctx, `SELECT u.quota, f.size FROM users u JOIN filecache f ON f.storage_id=u.home_storage_id AND f.path=''
			WHERE u.id=? AND u.username=? AND u.home_storage_id=? AND u.disabled=FALSE AND u.password_hash<>''
			AND NOT EXISTS (SELECT 1 FROM identities WHERE user_id=u.id AND provider=?)`,
			dst.ID, dst.Username, dst.HomeStorageID, provider).Scan(&quota, &used)
		if err == sql.ErrNoRows {
			return ErrMergeConflict
		}
		if err != nil {
			return err
		}
		if quota >= 0 && size > quota-used {
			return ErrMergeQuota
		}
		result, err := tx.Exec(ctx, `UPDATE users SET disabled=TRUE WHERE id=? AND username=? AND home_storage_id=?
			AND disabled=FALSE AND is_admin=FALSE AND password_hash='' AND (SELECT COUNT(*) FROM identities WHERE user_id=?)=1
			AND EXISTS (SELECT 1 FROM filecache WHERE storage_id=? AND path='' AND etag=?)`, src.ID, src.Username, src.HomeStorageID, src.ID, src.HomeStorageID, root.ETag)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrMergeConflict
		}
		result, err = tx.Exec(ctx, `UPDATE identities SET user_id=?, provider_admin=FALSE, admin_until=0 WHERE user_id=? AND provider=?`, dst.ID, src.ID, provider)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrMergeConflict
		}
		if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id=?`, src.ID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM app_passwords WHERE user_id=?`, src.ID)
		return err
	})
}
