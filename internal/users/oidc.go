package users

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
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
			if _, err := tx.Exec(ctx, `UPDATE users SET display_name = CASE WHEN ? = '' THEN username ELSE ? END, email = ? WHERE id = ?`, profile.DisplayName, profile.DisplayName, profile.Email, uid); err != nil {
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
