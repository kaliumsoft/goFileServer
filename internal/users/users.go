// Package users manages accounts, account passwords and app passwords (the desktop client's credentials).
package users

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/files"
)

var (
	ErrNotFound     = errors.New("user not found")
	ErrBadUsername  = errors.New("username must be 1-64 chars of a-z A-Z 0-9 . _ @ - and not start with '.'")
	ErrExists       = errors.New("user or group already exists")
	ErrInvalid      = errors.New("invalid account or group settings")
	ErrLastAdmin    = errors.New("cannot disable or demote the last enabled local administrator")
	ErrWeakPassword = errors.New("password must contain 10-72 bytes")
)

type User struct {
	ID            int64
	Username      string
	DisplayName   string
	Email         string
	IsAdmin       bool
	LocalAdmin    bool
	Disabled      bool
	HomeStorageID int64
	Quota         int64
	passwordHash  string
}

// HasPassword indicates whether a local password can confirm a new login method.
func (u *User) HasPassword() bool { return u.passwordHash != "" }

type Service struct {
	DB    *db.DB
	Files *files.Service
	pw    pwCache
}

// Usernames end up in URLs and in the home folder path, so keep them to a safe charset.
var validName = regexp.MustCompile(`^[a-zA-Z0-9_@-][a-zA-Z0-9._@-]{0,63}$`)

// cols ends with the latest admin_until granted by OIDC (0 when none). scan turns it into IsAdmin, so an IdP admin
// grant lapses when the identity has not logged in again within oidcAdminTTL.
const cols = `id, username, display_name, email, is_admin, disabled, home_storage_id, password_hash, quota,
	(SELECT COALESCE(MAX(admin_until), 0) FROM identities WHERE identities.user_id = users.id AND provider_admin = TRUE)`

func scan(r interface{ Scan(...any) error }) (*User, error) {
	u := &User{}
	var adminUntil int64
	err := r.Scan(&u.ID, &u.Username, &u.DisplayName, &u.Email, &u.LocalAdmin, &u.Disabled, &u.HomeStorageID, &u.passwordHash, &u.Quota, &adminUntil)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	u.IsAdmin = u.LocalAdmin || adminUntil > time.Now().Unix()
	return u, err
}

func (s *Service) ByName(ctx context.Context, username string) (*User, error) {
	return scan(s.DB.QueryRow(ctx, `SELECT `+cols+` FROM users WHERE lower(username) = lower(?)`, username))
}

func (s *Service) ByID(ctx context.Context, id int64) (*User, error) {
	return scan(s.DB.QueryRow(ctx, `SELECT `+cols+` FROM users WHERE id = ?`, id))
}

func (s *Service) Count(ctx context.Context) (n int, err error) {
	err = s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return
}

// Create adds a user and their home storage. password may be empty (SSO-only users).
func (s *Service) Create(ctx context.Context, username, displayName, email, password string, admin bool) (*User, error) {
	if !validName.MatchString(username) {
		return nil, ErrBadUsername
	}
	hash := ""
	if password != "" {
		h, err := hashPassword(password)
		if err != nil {
			return nil, err
		}
		hash = h
	}
	if displayName == "" {
		displayName = username
	}
	var id int64
	err := s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, accountLock); err != nil {
			return err
		}
		var exists int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE lower(username) = lower(?)`, username).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			return ErrExists
		}
		sid, err := s.Files.CreateHome(ctx, tx, username)
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO users (username, display_name, email, password_hash, is_admin, home_storage_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING id`, username, displayName, email, hash, admin, sid, time.Now().Unix()).Scan(&id)
	})
	if err != nil {
		return nil, err
	}
	return s.ByID(ctx, id)
}

// CheckNewPassword lets a caller refuse a password before it writes anything else.
func CheckNewPassword(password string) error {
	if len(password) < 10 || len(password) > 72 {
		return ErrWeakPassword
	}
	return nil
}

func hashPassword(password string) (string, error) {
	if err := CheckNewPassword(password); err != nil {
		return "", err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(h), err
}

func (s *Service) SetPassword(ctx context.Context, id int64, password string) error {
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	r, err := s.DB.Exec(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, hash, id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// ChangePassword is the self-service change. It also deletes the account's app passwords in the same transaction:
// a password that leaked before the change must not keep working through a desktop client's app password.
func (s *Service) ChangePassword(ctx context.Context, id int64, password string) error {
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		r, err := tx.Exec(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, hash, id)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err == nil && n == 0 {
			return ErrNotFound
		}
		_, err = tx.Exec(ctx, `DELETE FROM app_passwords WHERE user_id = ?`, id)
		return err
	})
}

// SetProfile lets a user change their own display name and email.
func (s *Service) SetProfile(ctx context.Context, id int64, displayName, email string) error {
	displayName, email = strings.TrimSpace(displayName), strings.TrimSpace(email)
	if len(displayName) > 100 || len(email) > 254 || strings.ContainsAny(displayName+email, "\r\n\x00") || (email != "" && !strings.Contains(email, "@")) {
		return ErrInvalid
	}
	_, err := s.DB.Exec(ctx, `UPDATE users SET display_name = ?, email = ? WHERE id = ?`, displayName, email, id)
	return err
}

// CredentialsEqual reports whether o still has the password and state u was checked with.
func (u *User) CredentialsEqual(o *User) bool {
	return o != nil && u.passwordHash == o.passwordHash && u.Disabled == o.Disabled
}

// ResetPassword sets a new password and signs the account out everywhere (sessions and app passwords) in one
// transaction, so no login can finish between the two writes.
func (s *Service) ResetPassword(ctx context.Context, id int64, password string) error {
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		r, err := tx.Exec(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, hash, id)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err == nil && n == 0 {
			return ErrNotFound
		}
		if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM app_passwords WHERE user_id = ?`, id)
		return err
	})
}

// dummyHash keeps timing similar whether or not the user exists.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("x"), bcrypt.DefaultCost)

// pwCacheTTL is how long a successful account-password check is remembered. Desktop clients send the password
// with every request; without this each one costs a name lookup and a bcrypt run.
const pwCacheTTL = time.Minute

// pwCache maps HMAC(username, password) to the user and the stored hash that matched. A hit is only used after
// the user is read again by id: a deleted or disabled account, or a changed password (new stored hash), misses.
// shortcut: the cache has no lock across nodes and is cleared at 10000 entries; move to kv if several nodes share the DB.
type pwCache struct {
	mu sync.Mutex
	m  map[string]pwEntry
}

type pwEntry struct {
	uid     int64
	hash    string
	expires time.Time
}

// pwKey keys the cache with a per-process secret, so the map holds no plain passwords.
var pwKey = func() []byte {
	b := make([]byte, 32)
	rand.Read(b)
	return b
}()

func pwCacheKey(username, password string) string {
	m := hmac.New(sha256.New, pwKey)
	m.Write([]byte(strings.ToLower(username) + "\x00" + password))
	return string(m.Sum(nil))
}

func (s *Service) cachedPassword(ctx context.Context, key string) (*User, bool) {
	s.pw.mu.Lock()
	e, ok := s.pw.m[key]
	s.pw.mu.Unlock()
	if !ok || time.Now().After(e.expires) {
		return nil, false
	}
	u, err := s.ByID(ctx, e.uid)
	if err != nil || u.Disabled || u.passwordHash != e.hash {
		return nil, false
	}
	return u, true
}

func (s *Service) rememberPassword(key string, u *User) {
	s.pw.mu.Lock()
	defer s.pw.mu.Unlock()
	if s.pw.m == nil || len(s.pw.m) >= 10000 {
		s.pw.m = map[string]pwEntry{}
	}
	s.pw.m[key] = pwEntry{uid: u.ID, hash: u.passwordHash, expires: time.Now().Add(pwCacheTTL)}
}

// CheckPassword verifies an account password. Disabled and password-less users never match.
// The error is set only when the check could not be made: it says nothing about the password.
func (s *Service) CheckPassword(ctx context.Context, username, password string) (*User, bool, error) {
	key := pwCacheKey(username, password)
	if u, ok := s.cachedPassword(ctx, key); ok {
		return u, true, nil
	}
	u, err := s.ByName(ctx, username)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	if err != nil || u.passwordHash == "" {
		bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return nil, false, nil
	}
	if bcrypt.CompareHashAndPassword([]byte(u.passwordHash), []byte(password)) != nil || u.Disabled {
		return nil, false, nil
	}
	s.rememberPassword(key, u)
	return u, true, nil
}

// HashToken is the SHA-256 of a token, hex. Used for session and app-password lookups.
func HashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// NewAppPassword creates a random app password; the plain value is only returned here.
// App passwords are 72 random characters, so a fast hash (not bcrypt) is enough.
func (s *Service) NewAppPassword(ctx context.Context, userID int64, name string) (string, error) {
	b := make([]byte, 36)
	rand.Read(b)
	tok := hex.EncodeToString(b)
	_, err := s.DB.Exec(ctx, `INSERT INTO app_passwords (user_id, name, token_hash, created_at) VALUES (?, ?, ?, ?)`,
		userID, name, HashToken(tok), time.Now().Unix())
	return tok, err
}

// CheckAppPassword returns the user owning token if the login name matches (case-insensitive like Nextcloud).
// The error is set only when the check could not be made: it says nothing about the token.
func (s *Service) CheckAppPassword(ctx context.Context, username, token string) (*User, bool, error) {
	var uid, apID, lastUsed int64
	err := s.DB.QueryRow(ctx, `SELECT user_id, id, last_used FROM app_passwords WHERE token_hash = ?`, HashToken(token)).Scan(&uid, &apID, &lastUsed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	u, err := s.ByID(ctx, uid)
	if errors.Is(err, ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if u.Disabled || !strings.EqualFold(u.Username, username) {
		return nil, false, nil
	}
	// Every client request lands here; writing each time would queue them all behind SQLite's single writer.
	if now := time.Now().Unix(); now-lastUsed >= 3600 {
		s.DB.Exec(ctx, `UPDATE app_passwords SET last_used = ? WHERE id = ?`, now, apID)
	}
	return u, true, nil
}

// RevokeAccess signs u out everywhere: every browser session and every app password. Used when an admin sets a new
// password, which usually means the account was taken over.
func (s *Service) RevokeAccess(ctx context.Context, id int64) error {
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM app_passwords WHERE user_id = ?`, id)
		return err
	})
}

func (s *Service) DeleteAppPassword(ctx context.Context, token string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM app_passwords WHERE token_hash = ?`, HashToken(token))
	return err
}
