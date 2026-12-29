package vfs

import (
	"context"
	"errors"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"ncclone/internal/files"
	"ncclone/internal/users"
)

// shortcut: WebDAV locks live in memory (exclusive write locks only), so a restart drops them and they are not shared
// between processes; fine for the single-node design, move to a DB table if that ever changes.

// Lock is a WebDAV write lock. Key is LockKeyOf the storage path it covers, so a lock follows the file: it holds
// through every view of that file (a share, a mount, the owner's own tree) and not only through one name.
type Lock struct {
	Token, Key, Owner, User string
	Infinity                bool
	Expires                 time.Time
}

// LockTable holds the WebDAV locks of the service. Web-UI writes check it too, so a lock stops them as well.
type LockTable struct {
	mu sync.Mutex
	m  map[string]*Lock // by token
}

// MaxLocksPerUser caps the active locks one user may hold. Each LOCK may also create an empty file.
const MaxLocksPerUser = 100

var (
	ErrLocked       = errors.New("locked")
	ErrTooManyLocks = errors.New("too many locks")
)

type heldKey struct{}

// WithHeldLocks gives the lock tokens a request presents (its If header). Writes in ctx pass the locks those hold.
func WithHeldLocks(ctx context.Context, held map[string]bool) context.Context {
	return context.WithValue(ctx, heldKey{}, held)
}

func heldLocks(ctx context.Context) map[string]bool {
	held, _ := ctx.Value(heldKey{}).(map[string]bool)
	return held
}

// LockKeyOf is the lock key of a path in a storage.
func LockKeyOf(sid int64, physical string) string {
	return strconv.FormatInt(sid, 10) + ":" + physical
}

// Blocked reports whether a lock on key (or above it with depth infinity, or below it) is not covered by held.
func (t *LockTable) Blocked(key string, held map[string]bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.blockedLocked(key, held)
}

// On returns the live locks that cover key: on it, or above it with depth infinity.
func (t *LockTable) On(key string) []Lock {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []Lock
	for _, l := range t.m {
		if time.Now().Before(l.Expires) && (l.Key == key || l.Infinity && strings.HasPrefix(key, l.Key+"/")) {
			out = append(out, *l)
		}
	}
	return out
}

// Add inserts l unless a lock blocks it or the owner is at MaxLocksPerUser. Check and insert are one step.
func (t *LockTable) Add(l *Lock, held map[string]bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.blockedLocked(l.Key, held) {
		return ErrLocked
	}
	if t.countLocked(l.User) >= MaxLocksPerUser {
		return ErrTooManyLocks
	}
	if t.m == nil {
		t.m = map[string]*Lock{}
	}
	t.m[l.Token] = l
	return nil
}

// Empty reports whether no lock is held (expired ones included until they are swept).
func (t *LockTable) Empty() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.m) == 0
}

// Count is how many active locks user holds.
func (t *LockTable) Count(user string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.countLocked(user)
}

// Refresh extends the lock at key that held presents, and returns it (nil when there is none).
func (t *LockTable) Refresh(key string, held map[string]bool, expires time.Time) *Lock {
	t.mu.Lock()
	defer t.mu.Unlock()
	for tok, l := range t.m {
		if held[tok] && l.Key == key && time.Now().Before(l.Expires) {
			l.Expires = expires
			return l
		}
	}
	return nil
}

// Remove deletes the lock with token at key (UNLOCK). It reports whether one was removed.
func (t *LockTable) Remove(key, token string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if l, ok := t.m[token]; ok && l.Key == key {
		delete(t.m, token)
		return true
	}
	return false
}

// Drop removes the locks at key and below it (the file was deleted or overwritten).
func (t *LockTable) Drop(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for tok, l := range t.m {
		if l.Key == key || strings.HasPrefix(l.Key, key+"/") {
			delete(t.m, tok)
		}
	}
}

// Move re-keys the locks at oldKey and below it to newKey, so their tokens keep working at the new name.
func (t *LockTable) Move(oldKey, newKey string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.m {
		if l.Key == oldKey || strings.HasPrefix(l.Key, oldKey+"/") {
			l.Key = newKey + l.Key[len(oldKey):]
		}
	}
}

// blockedLocked sweeps expired locks as it scans. Keys are "<sid>:<path>", so "/" separates the path levels.
func (t *LockTable) blockedLocked(key string, held map[string]bool) bool {
	now := time.Now()
	for tok, l := range t.m {
		if now.After(l.Expires) {
			delete(t.m, tok)
			continue
		}
		hit := l.Key == key || strings.HasPrefix(l.Key, key+"/") || (l.Infinity && strings.HasPrefix(key, l.Key+"/"))
		if hit && !held[tok] {
			return true
		}
	}
	return false
}

func (t *LockTable) countLocked(user string) int {
	now := time.Now()
	n := 0
	for tok, l := range t.m {
		if now.After(l.Expires) {
			delete(t.m, tok)
			continue
		}
		if l.User == user {
			n++
		}
	}
	return n
}

// LockKey is the lock key of view path p for u: the storage path it resolves to. A path that does not exist yet
// gets the key its name will have under its parent. "" means no lock can apply (the parent does not exist).
func (s *Service) LockKey(ctx context.Context, u *users.User, p string) (string, error) {
	n, err := s.stat(ctx, u, p)
	if err == nil {
		return LockKeyOf(n.Entry.StorageID, n.Entry.Path), nil
	}
	if !errors.Is(err, files.ErrNotExist) || p == "" {
		return "", err
	}
	par, err := s.stat(ctx, u, parent(p))
	if errors.Is(err, files.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return LockKeyOf(par.Entry.StorageID, path.Join(par.Entry.Path, path.Base(p))), nil
}

// keyIfLocked is LockKey, or "" when no WebDAV lock exists at all, so ordinary writes skip the path lookup.
// A lock taken during the write is not dropped with its file; it expires on its own.
func (s *Service) keyIfLocked(ctx context.Context, u *users.User, p string) (string, error) {
	if s.DAVLocks.Empty() {
		return "", nil
	}
	return s.LockKey(ctx, u, p)
}

// CheckWritable returns ErrLocked when a path in paths is locked by a lock the request does not hold.
func (s *Service) CheckWritable(ctx context.Context, u *users.User, paths ...string) error {
	if s.DAVLocks.Empty() {
		return nil
	}
	held := heldLocks(ctx)
	for _, p := range paths {
		if p == "" {
			continue
		}
		key, err := s.LockKey(ctx, u, p)
		if err != nil {
			return err
		}
		if key != "" && s.DAVLocks.Blocked(key, held) {
			return ErrLocked
		}
	}
	return nil
}
