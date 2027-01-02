package vfs

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
)

// shortcut: one process owns the lock snapshot. Multiple servers would need a shared transaction.

// Lock is a WebDAV write lock. Key is LockKeyOf the storage path it covers, so a lock follows the file: it holds
// through every view of that file (a share, a mount, the owner's own tree) and not only through one name.
type Lock struct {
	Token, Key, Owner, User string
	Infinity                bool
	Expires                 time.Time
}

// LockTable holds the WebDAV locks of the service. Web-UI writes check it too, so a lock stops them as well.
type LockTable struct {
	mu   sync.Mutex
	m    map[string]Lock // by token
	file string
}

// Load restores the single server's locks before it starts accepting requests.
func (t *LockTable) Load(dataDir string) error {
	t.file = filepath.Join(dataDir, "dav-locks.json")
	b, err := os.ReadFile(t.file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var locks map[string]Lock
	if err := json.Unmarshal(b, &locks); err != nil {
		return err
	}
	if locks == nil {
		return errors.New("empty WebDAV lock snapshot")
	}
	now := time.Now()
	for tok, l := range locks {
		if tok == "" || tok != l.Token || l.Key == "" || l.Expires.IsZero() {
			return errors.New("invalid WebDAV lock snapshot")
		}
		if !now.Before(l.Expires) {
			delete(locks, tok)
		}
	}
	t.m = locks
	return nil
}

// saveLocked publishes the new table only after replacing the snapshot. Moves and deletes
// already changed the files, so their caller updates the live table even if the write fails.
func (t *LockTable) saveLocked(locks map[string]Lock) error {
	if t.file == "" {
		t.m = locks
		return nil
	}
	dir := filepath.Dir(t.file)
	f, err := os.CreateTemp(dir, ".dav-locks-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(locks); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), t.file); err != nil {
		return err
	}
	t.m = locks
	if runtime.GOOS == "windows" {
		return nil // Windows does not support syncing a directory handle.
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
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
			out = append(out, l)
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
	locks := maps.Clone(t.m)
	if locks == nil {
		locks = map[string]Lock{}
	}
	locks[l.Token] = *l
	return t.saveLocked(locks)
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
func (t *LockTable) Refresh(key string, held map[string]bool, expires time.Time) (*Lock, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for tok, l := range t.m {
		if held[tok] && l.Key == key && time.Now().Before(l.Expires) {
			l.Expires = expires
			locks := maps.Clone(t.m)
			locks[tok] = l
			return &l, t.saveLocked(locks)
		}
	}
	return nil, nil
}

// Remove deletes the lock with token at key (UNLOCK). It reports whether one was removed.
func (t *LockTable) Remove(key, token string) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if l, ok := t.m[token]; ok && l.Key == key {
		locks := maps.Clone(t.m)
		delete(locks, token)
		err := t.saveLocked(locks)
		return err == nil, err
	}
	return false, nil
}

// Drop removes the locks at key and below it (the file was deleted or overwritten).
func (t *LockTable) Drop(key string) error {
	return t.Move("", key)
}

// Move drops overwritten locks and re-keys the locks at oldKey and below it in one snapshot.
// An empty oldKey means only the destination was deleted.
func (t *LockTable) Move(oldKey, newKey string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := false
	for tok, l := range t.m {
		if l.Key == newKey || strings.HasPrefix(l.Key, newKey+"/") {
			delete(t.m, tok)
			changed = true
		} else if oldKey != "" && (l.Key == oldKey || strings.HasPrefix(l.Key, oldKey+"/")) {
			l.Key = newKey + l.Key[len(oldKey):]
			t.m[tok] = l
			changed = true
		}
	}
	if changed {
		return t.saveLocked(t.m)
	}
	return nil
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
