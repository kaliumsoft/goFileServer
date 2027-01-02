package vfs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"path"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
)

var ErrInvalidShare = errors.New("invalid share")

type Share struct {
	ID          int64
	Path        string // the owner's view path at creation time is not stored; this is the target (mount) name
	Name        string
	Type        string // user | group | link
	Recipient   string // user or group name; empty for links
	Token       string
	Permissions int
	HasPassword bool
	ExpiresAt   int64
	IsDir       bool
	FileID      int64
	StorageID   int64
	PhysPath    string
	OwnerID     int64
}

// shareCols leaves Token empty: the database keeps only a hash of a link token, so the clear token is known only
// in the reply to CreateShare.
const shareCols = `sh.id, sh.target_name, sh.type, COALESCE(u.username, g.name, ''), '', sh.permissions,
	sh.password_hash <> '', sh.expires_at, f.is_dir, f.id, f.storage_id, f.path, sh.owner_id`
const shareFrom = ` FROM shares sh JOIN filecache f ON f.id = sh.file_id
	LEFT JOIN users u ON u.id = sh.recipient_user_id LEFT JOIN groups g ON g.id = sh.recipient_group_id`

func scanShare(r interface{ Scan(...any) error }) (*Share, error) {
	sh := &Share{}
	err := r.Scan(&sh.ID, &sh.Name, &sh.Type, &sh.Recipient, &sh.Token, &sh.Permissions, &sh.HasPassword, &sh.ExpiresAt, &sh.IsDir, &sh.FileID, &sh.StorageID, &sh.PhysPath, &sh.OwnerID)
	if err == sql.ErrNoRows {
		return nil, files.ErrNotExist
	}
	return sh, err
}

// maxShares caps how many shares to users and groups one user can have: every request of a recipient resolves all shares
// they received, and they cannot refuse one. Links cost nobody anything and do not count.
const maxShares = 500

// CreateShare shares the item at view path p. The actor must hold SharePermission on it and can never grant more than they have.
// recipient is a username (type user), a group name (group), or ignored (link). Links are read-only.
func (s *Service) CreateShare(ctx context.Context, actor *users.User, p, kind, recipient string, perms int, expires int64, password string) (*Share, error) {
	actor, err := s.principal(ctx, actor)
	if err != nil {
		return nil, err
	}
	n, err := s.stat(ctx, actor, p) // before the lock: it may call a slow backend
	if err != nil {
		return nil, err
	}
	unlock, lerr := s.lock(ctx, metaLock)
	if lerr != nil {
		return nil, lerr
	}
	defer unlock()
	// Read the parent's permissions again under the lock: an owner's cut that ran after the first stat must apply.
	if n, err = s.stat(ctx, actor, p); err != nil {
		return nil, err
	}
	if p == "" || hidden(p) || n.MountRoot && n.OwnerID == 0 {
		return nil, ErrInvalidShare
	}
	if n.Permissions&SharePermission == 0 {
		return nil, ErrForbidden
	}
	if kind == "link" {
		perms = Read
	} else {
		var count int
		if err := s.Files.DB.QueryRow(ctx, `SELECT COUNT(*) FROM shares WHERE owner_id = ? AND type <> 'link'`, actor.ID).Scan(&count); err != nil {
			return nil, err
		}
		if count >= maxShares {
			return nil, forbid("you already have 500 shares with users and groups; stop sharing something first")
		}
	}
	perms &= All
	if perms&Read == 0 || perms&^n.Permissions != 0 || expires < 0 || (expires != 0 && expires <= time.Now().Unix()) {
		return nil, ErrInvalidShare
	}
	var ruser, rgroup, token, parent any
	var clearToken string // link tokens: returned once, stored only as a hash
	if n.ShareID != 0 {
		parent = n.ShareID // a re-share dies with the share that gave the actor access
		var pe int64
		if err := s.Files.DB.QueryRow(ctx, `SELECT expires_at FROM shares WHERE id = ?`, n.ShareID).Scan(&pe); err != nil {
			return nil, err
		}
		if pe != 0 && (expires == 0 || expires > pe) {
			expires = pe // and never outlives it
		}
	}
	switch kind {
	case "user":
		u, err := s.Users.ByName(ctx, recipient)
		if err != nil || u == nil || u.Disabled || u.ID == actor.ID {
			return nil, ErrInvalidShare
		}
		ruser = u.ID
	case "group":
		var gid int64
		if err := s.Files.DB.QueryRow(ctx, `SELECT id FROM groups WHERE name = ?`, recipient).Scan(&gid); err != nil {
			return nil, ErrInvalidShare
		}
		rgroup = gid
	case "link":
		b := make([]byte, 24)
		rand.Read(b)
		clearToken = hex.EncodeToString(b)
		token = HashToken(clearToken)
	default:
		return nil, ErrInvalidShare
	}
	hash := ""
	if password != "" {
		if kind != "link" {
			return nil, ErrInvalidShare
		}
		h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return nil, err
		}
		hash = string(h)
	}
	var id int64
	err = s.Files.DB.QueryRow(ctx, `INSERT INTO shares (owner_id, file_id, type, recipient_user_id, recipient_group_id, token, permissions, password_hash, expires_at, target_name, parent_share_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		actor.ID, n.Entry.ID, kind, ruser, rgroup, token, perms, hash, expires, path.Base(p), parent).Scan(&id)
	if err != nil {
		return nil, err
	}
	s.note(ctx, actor, "shared", p, n)
	s.notifyRecipients(ctx, actor, kind, ruser, rgroup, path.Base(p))
	sh, err := s.share(ctx, `sh.id = ?`, id)
	if err != nil {
		return nil, err
	}
	sh.Token = clearToken
	return sh, nil
}

// HashToken is how link tokens are stored: a database reader must not get working links.
func HashToken(token string) string { return users.HashToken(token) }

// UpdateSharePermissions changes the permissions of a user or group share the actor owns. Links stay read-only,
// and the actor can never grant more than they hold on the item. Others get ErrNotExist so ids can't be probed.
func (s *Service) UpdateSharePermissions(ctx context.Context, actor *users.User, id int64, perms int) error {
	actor, err := s.principal(ctx, actor)
	if err != nil {
		return err
	}
	sh, err := s.share(ctx, `sh.id = ? AND sh.owner_id = ?`, id, actor.ID)
	if err != nil {
		return files.ErrNotExist
	}
	n, err := s.statByID(ctx, actor, sh.FileID) // before the lock: it may call a slow backend
	if err != nil {
		return err
	}
	unlock, lerr := s.lock(ctx, metaLock)
	if lerr != nil {
		return lerr
	}
	defer unlock()
	// Read again under the lock, as in CreateShare: an owner's cut that ran after the first read must apply.
	if n, err = s.statByID(ctx, actor, sh.FileID); err != nil {
		return err
	}
	perms &= All
	if sh.Type == "link" || perms&Read == 0 || perms&^n.Permissions != 0 {
		return ErrInvalidShare
	}
	if _, err = s.Files.DB.Exec(ctx, `UPDATE shares SET permissions = ? WHERE id = ?`, perms, id); err != nil {
		return err
	}
	// what was re-shared from this share can never exceed it
	if _, err = s.Files.DB.Exec(ctx, `UPDATE shares SET permissions = permissions & ? WHERE id IN (`+descendants+`)`, perms, id); err != nil {
		return err
	}
	s.note(ctx, actor, "changed the permissions of", n.ViewPath, n)
	return nil
}

// validSharesCTE (one ? = now) lists the ids of shares that still stand on the access they were made from: a share
// with no parent does while the item is in the sharer's own home (moved into a group folder or another user's home, it
// is not theirs to share any more); a re-share does while its parent share is itself valid, not expired, its owner is
// not disabled, it still reaches the re-sharer (they may have left the group), and the re-shared file is still
// inside the parent's file (it may have been moved out). Without this, a re-share keeps working after the access
// it came from is gone.
const validSharesCTE = `WITH RECURSIVE valid(id) AS (
	SELECT sh.id FROM shares sh JOIN filecache f ON f.id = sh.file_id JOIN users o ON o.id = sh.owner_id
	 WHERE sh.parent_share_id IS NULL AND f.storage_id = o.home_storage_id
	UNION ALL
	SELECT c.id FROM shares c
	  JOIN valid v ON c.parent_share_id = v.id
	  JOIN shares p ON p.id = v.id
	  JOIN filecache pf ON pf.id = p.file_id
	  JOIN filecache cf ON cf.id = c.file_id
	 WHERE (p.expires_at = 0 OR p.expires_at > ?)
	   AND EXISTS (SELECT 1 FROM users o WHERE o.id = p.owner_id AND NOT o.disabled)
	   AND (p.recipient_user_id = c.owner_id
	    OR p.recipient_group_id IN (SELECT group_id FROM group_members WHERE user_id = c.owner_id))
	   AND pf.storage_id = cf.storage_id
	   AND (cf.path = pf.path OR substr(cf.path, 1, length(pf.path) + 1) = pf.path || '/')
)`

// shareStands reports whether the share still stands on the access it was made from (see validSharesCTE).
func (s *Service) shareStands(ctx context.Context, id int64) bool {
	var one int
	return s.Files.DB.QueryRow(ctx, validSharesCTE+` SELECT 1 FROM valid WHERE id = ?`, time.Now().Unix(), id).Scan(&one) == nil
}

func (s *Service) share(ctx context.Context, where string, args ...any) (*Share, error) {
	return scanShare(s.Files.DB.QueryRow(ctx, `SELECT `+shareCols+shareFrom+` WHERE `+where, args...))
}

// MyShares lists what u has shared out.
func (s *Service) MyShares(ctx context.Context, u *users.User) ([]*Share, error) {
	rows, err := s.Files.DB.Query(ctx, `SELECT `+shareCols+shareFrom+` WHERE sh.owner_id = ? ORDER BY sh.id`, u.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Share
	for rows.Next() {
		sh, err := scanShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

// DeleteShare removes a share the actor owns. Anyone else gets ErrNotExist, not ErrForbidden, so ids can't be probed.
func (s *Service) DeleteShare(ctx context.Context, actor *users.User, id int64) error {
	var name string
	_ = s.Files.DB.QueryRow(ctx, `SELECT target_name FROM shares WHERE id = ? AND owner_id = ?`, id, actor.ID).Scan(&name)
	res, err := s.Files.DB.Exec(ctx, `DELETE FROM shares WHERE id = ? AND owner_id = ?`, id, actor.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return files.ErrNotExist
	}
	s.note(ctx, actor, "stopped sharing", name, nil)
	return nil
}

// notifyRecipients tells the people a new user or group share is for (never the actor). Links have no recipient.
func (s *Service) notifyRecipients(ctx context.Context, actor *users.User, kind string, ruser, rgroup any, name string) {
	who := actor.DisplayName
	if who == "" {
		who = actor.Username
	}
	msg := who + " shared “" + name + "” with you"
	switch kind {
	case "user":
		if id, ok := ruser.(int64); ok {
			s.notify(ctx, id, msg, "/shares")
		}
	case "group":
		rows, err := s.Files.DB.Query(ctx, `SELECT user_id FROM group_members WHERE group_id = ? AND user_id <> ?`, rgroup, actor.ID)
		if err != nil {
			return
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		for _, id := range ids {
			s.notify(ctx, id, msg, "/shares")
		}
	}
}

// UpdateShare changes expiry (0 = never) of a share the actor owns.
func (s *Service) UpdateShareExpiry(ctx context.Context, actor *users.User, id, expires int64) error {
	if expires < 0 || (expires != 0 && expires <= time.Now().Unix()) {
		return ErrInvalidShare
	}
	var pe int64
	if err := s.Files.DB.QueryRow(ctx, `SELECT COALESCE(p.expires_at, 0) FROM shares sh LEFT JOIN shares p ON p.id = sh.parent_share_id WHERE sh.id = ? AND sh.owner_id = ?`, id, actor.ID).Scan(&pe); err != nil {
		return files.ErrNotExist
	}
	if pe != 0 && (expires == 0 || expires > pe) {
		expires = pe // a re-share never outlives the share it came from
	}
	if _, err := s.Files.DB.Exec(ctx, `UPDATE shares SET expires_at = ? WHERE id = ?`, expires, id); err != nil {
		return err
	}
	if expires != 0 { // shorten what was re-shared from this share
		_, err := s.Files.DB.Exec(ctx, `UPDATE shares SET expires_at = ? WHERE (expires_at = 0 OR expires_at > ?) AND id IN (`+descendants+`)`, expires, expires, id)
		return err
	}
	return nil
}

// descendants selects the ids of every re-share below a share (argument: the share id).
const descendants = `WITH RECURSIVE d(id) AS (SELECT id FROM shares WHERE parent_share_id = ? UNION ALL SELECT s.id FROM shares s JOIN d ON s.parent_share_id = d.id) SELECT id FROM d`

// IncomingShare is something another user or a group shared with u.
type IncomingShare struct {
	ID          int64
	Name, Owner string
	Permissions int
	Expires     int64
}

// IncomingShares lists the active shares u has received (not from disabled owners, not expired).
func (s *Service) IncomingShares(ctx context.Context, u *users.User) ([]IncomingShare, error) {
	// Only shares that still stand on their access are listed (same test as roots): a re-share whose source is gone
	// must not show its target name and owner.
	rows, err := s.Files.DB.Query(ctx, validSharesCTE+` SELECT sh.id, sh.target_name, o.username, sh.permissions, sh.expires_at
		  FROM shares sh JOIN users o ON o.id = sh.owner_id
		 WHERE sh.owner_id <> ? AND NOT o.disabled AND (sh.expires_at = 0 OR sh.expires_at > ?)
		   AND (sh.recipient_user_id = ? OR sh.recipient_group_id IN (SELECT group_id FROM group_members WHERE user_id = ?))
		   AND sh.id IN (SELECT id FROM valid)
		 ORDER BY sh.id`, time.Now().Unix(), u.ID, time.Now().Unix(), u.ID, u.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IncomingShare
	for rows.Next() {
		var i IncomingShare
		if err := rows.Scan(&i.ID, &i.Name, &i.Owner, &i.Permissions, &i.Expires); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// LinkPublic resolves a public link token. Unknown and expired both give ErrNotExist.
// The caller must still check the password when sh.HasPassword (CheckLinkPassword), or hold proof it was checked.
func (s *Service) LinkPublic(ctx context.Context, token string) (*Share, error) {
	if token == "" || len(token) > 128 {
		return nil, files.ErrNotExist
	}
	// A disabled owner's links stop working immediately.
	sh, err := s.share(ctx, `sh.type = 'link' AND sh.token = ? AND EXISTS (SELECT 1 FROM users o WHERE o.id = sh.owner_id AND NOT o.disabled)`, HashToken(token))
	if err != nil {
		return nil, err
	}
	if sh.ExpiresAt != 0 && sh.ExpiresAt <= time.Now().Unix() || !s.shareStands(ctx, sh.ID) || !s.ownerReaches(ctx, sh) {
		return nil, files.ErrNotExist
	}
	return sh, nil
}

// ownerReaches reports whether the link's owner can still read the shared item. A direct link does not depend on
// the group or mount the owner got it through, so it must be re-checked on every use.
func (s *Service) ownerReaches(ctx context.Context, sh *Share) bool {
	owner, err := s.Users.ByID(ctx, sh.OwnerID)
	if err != nil || owner.Disabled {
		return false
	}
	if sh.StorageID == owner.HomeStorageID {
		return true
	}
	roots, err := s.roots(ctx, owner)
	if err != nil {
		return false
	}
	for _, r := range roots {
		if r.sid == sh.StorageID && r.permissions&Read != 0 && beneath(sh.PhysPath, r.physical) {
			return true
		}
	}
	return false
}

// HashLegacyLinkTokens hashes link tokens stored in clear before tokens were hashed. A clear token is 48 hex
// characters and a hash is 64, so only the old rows match. Their URLs keep working; the owner cannot list them again.
func (s *Service) HashLegacyLinkTokens(ctx context.Context) error {
	rows, err := s.Files.DB.Query(ctx, `SELECT id, token FROM shares WHERE type = 'link' AND length(token) = 48`)
	if err != nil {
		return err
	}
	type legacy struct {
		id    int64
		token string
	}
	var list []legacy
	for rows.Next() {
		var l legacy
		if err := rows.Scan(&l.id, &l.token); err != nil {
			rows.Close()
			return err
		}
		list = append(list, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range list {
		if _, err := s.Files.DB.Exec(ctx, `UPDATE shares SET token = ? WHERE id = ?`, HashToken(l.token), l.id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) CheckLinkPassword(ctx context.Context, sh *Share, password string) bool {
	var hash string
	if err := s.Files.DB.QueryRow(ctx, `SELECT password_hash FROM shares WHERE id = ?`, sh.ID).Scan(&hash); err != nil {
		return false
	}
	return hash == "" || bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// Link = LinkPublic + password check; ErrForbidden when the password is missing or wrong.
func (s *Service) Link(ctx context.Context, token, password string) (*Share, error) {
	sh, err := s.LinkPublic(ctx, token)
	if err != nil {
		return nil, err
	}
	if sh.HasPassword && !s.CheckLinkPassword(ctx, sh, password) {
		return nil, ErrForbidden
	}
	return sh, nil
}

// LinkEntry returns the item inside a link share at relative path rel (must stay beneath the shared root).
func (s *Service) LinkEntry(ctx context.Context, sh *Share, rel string) (*files.Entry, error) {
	rel = strings.Trim(rel, "/")
	if rel != "" && (!sh.IsDir || !validPath(rel)) {
		return nil, files.ErrNotExist
	}
	return s.Files.Get(ctx, sh.StorageID, path.Join(sh.PhysPath, rel))
}

// LinkChildren lists a shared folder (or a subfolder of it).
func (s *Service) LinkChildren(ctx context.Context, dir *files.Entry) ([]*files.Entry, error) {
	return s.Files.Children(ctx, dir)
}
