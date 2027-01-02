package auth

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"kaliumstorage/internal/users"
)

// SessionInfo is one signed-in browser of a user.
type SessionInfo struct {
	ID        int64
	Created   int64
	IP, Agent string
	Current   bool
}

func (a *Auth) recordSession(r *http.Request, tok string, u *users.User) error {
	ua := r.UserAgent()
	if len(ua) > 200 {
		ua = ua[:200]
	}
	// The row is required: Authenticate accepts a session only while it exists, so deleting it signs the browser out.
	_, err := a.Users.DB.Exec(r.Context(), `INSERT INTO sessions (token_hash, user_id, created_at, ip, user_agent) VALUES (?, ?, ?, ?, ?)`,
		hash(tok), u.ID, time.Now().Unix(), a.ClientIP(r), ua)
	return err
}

// SessionHash binds a pending account link to the browser that verified its password.
func SessionHash(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	return hash(c.Value)
}

// SessionLive reports whether the browser in r still has a session row (a revoke deletes it).
func (a *Auth) SessionLive(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	var n int
	return a.Users.DB.QueryRow(r.Context(), `SELECT COUNT(*) FROM sessions WHERE token_hash = ?`, hash(c.Value)).Scan(&n) == nil && n == 1
}

// Sessions lists u's live browser sessions; rows whose kv entry has expired are dropped.
func (a *Auth) Sessions(r *http.Request, u *users.User) ([]SessionInfo, error) {
	cur := ""
	if c, err := r.Cookie(cookieName); err == nil {
		cur = hash(c.Value)
	}
	rows, err := a.Users.DB.Query(r.Context(), `SELECT id, token_hash, created_at, ip, user_agent FROM sessions WHERE user_id = ? ORDER BY id DESC`, u.ID)
	if err != nil {
		return nil, err
	}
	type row struct {
		SessionInfo
		hash string
	}
	var all []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.ID, &x.hash, &x.Created, &x.IP, &x.Agent); err != nil {
			rows.Close()
			return nil, err
		}
		x.Current = x.hash == cur
		all = append(all, x)
	}
	rows.Close()
	var out []SessionInfo
	for _, x := range all {
		if x.Created < time.Now().Add(-sessionTTL).Unix() {
			a.Users.DB.Exec(r.Context(), `DELETE FROM sessions WHERE id = ?`, x.ID)
			continue
		}
		out = append(out, x.SessionInfo)
	}
	return out, nil
}

// SweepSessions deletes session rows older than the session lifetime. Their kv entries have expired by then, so
// the rows would otherwise stay until their owner opens the account page.
func (a *Auth) SweepSessions(ctx context.Context) error {
	_, err := a.Users.DB.Exec(ctx, `DELETE FROM sessions WHERE created_at < ?`, time.Now().Add(-sessionTTL).Unix())
	return err
}

// RevokeSession signs one of u's browsers out. Other users' ids are treated as missing.
func (a *Auth) RevokeSession(ctx context.Context, u *users.User, id int64) error {
	var h string
	err := a.Users.DB.QueryRow(ctx, `SELECT token_hash FROM sessions WHERE id = ? AND user_id = ?`, id, u.ID).Scan(&h)
	if err != nil {
		return sql.ErrNoRows
	}
	_, err = a.Users.DB.Exec(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}

// RevokeOtherSessions signs u out everywhere except the browser making this request.
func (a *Auth) RevokeOtherSessions(r *http.Request, u *users.User) error {
	list, err := a.Sessions(r, u)
	if err != nil {
		return err
	}
	for _, s := range list {
		if !s.Current {
			if err := a.RevokeSession(r.Context(), u, s.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
