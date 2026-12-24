// Package vfs owns the user-visible filesystem and authorization shared by every transport.
package vfs

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"ncclone/internal/files"
	"ncclone/internal/storage"
	"ncclone/internal/users"
)

var tracer = otel.Tracer("ncclone/vfs")

const (
	Read = 1 << iota
	Update
	Create
	Delete
	SharePermission
	All = Read | Update | Create | Delete | SharePermission
)

var (
	ErrForbidden    = errors.New("permission denied")
	ErrQuota        = errors.New("quota exceeded")
	ErrConflict     = errors.New("filesystem namespace conflict")
	ErrPrecondition = errors.New("precondition failed")
)

type Conditions struct{ IfMatch, IfNoneMatch string }

type Node struct {
	Entry       *files.Entry
	ViewPath    string
	Permissions int
	OwnerID     int64
	MountRoot   bool
	ShareID     int64 // the incoming share this node is reached through (0 = home or mount)
}

type Service struct {
	Files *files.Service
	Users *users.Service
	// NoActivity stops recording Activity events (config activity: false).
	NoActivity bool
	// TempDir holds the temporary copy of a request body while it is checked; empty = the files data dir.
	TempDir string
	locks   lockTable // path locks of running operations (locks.go)
	// DAVLocks are the WebDAV write locks; every write through the service checks them (davlocks.go).
	DAVLocks LockTable
	// reserved is quota held by running transfers (reserve.go).
	reserved reservations
	// quotaLocks make each quota check and its hold one step, one lock per storage group (reserve.go).
	quotaLocks [64]sync.Mutex
	// refreshed: when the last Refresh reconcile of a folder began; guarded by refreshMu.
	refreshMu sync.Mutex
	refreshed map[int64]time.Time
}

func New(f *files.Service, u *users.Service) *Service {
	s := &Service{Files: f, Users: u}
	f.Lock = s.lockStorage
	return s
}

func validPath(p string) bool {
	if p == "" {
		return true
	}
	if !fs.ValidPath(p) || strings.ContainsAny(p, "\\\x00") {
		return false
	}
	for _, segment := range strings.Split(p, "/") {
		if reserved(segment) || len(segment) > 255 {
			return false
		}
	}
	return true
}

// reserved reports whether a path segment names the internal .ncc directory. Case-insensitive file systems and
// Windows map ".NCC", ".ncc." and ".ncc " to the same directory, so compare the way they do.
func reserved(segment string) bool {
	return strings.EqualFold(strings.TrimRight(segment, ". "), ".ncc")
}

// hidden reports whether a storage-relative path lies inside the internal .ncc directory of its storage.
func hidden(p string) bool {
	first, _, _ := strings.Cut(p, "/")
	return reserved(first)
}
func beneath(p, root string) bool { return root == "" || p == root || strings.HasPrefix(p, root+"/") }
func parent(p string) string {
	if p == "" {
		return ""
	}
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

func authenticated(u *users.User) bool { return u != nil && u.ID > 0 && !u.Disabled }

func (s *Service) principal(ctx context.Context, u *users.User) (*users.User, error) {
	if !authenticated(u) {
		return nil, ErrForbidden
	}
	u, err := s.Users.ByID(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	if !authenticated(u) {
		return nil, ErrForbidden
	}
	return u, nil
}

type root struct {
	point, physical string
	sid, owner      int64
	permissions     int
	entry           *files.Entry
	key             string
	fileID          int64 // the shared file (0 = mount)
}

type mountWarningKey struct{}

// MountWarning identifies an unavailable folder in a partial browser listing.
type MountWarning struct {
	Point     string
	StorageID int64
	Err       error
}

// WithMountWarnings lets the browser show healthy roots when a disk is missing.
// Other operations still fail on an incomplete view.
func WithMountWarnings(ctx context.Context, add func(MountWarning)) context.Context {
	return context.WithValue(ctx, mountWarningKey{}, add)
}

// roots lists the mounts and incoming user/group shares grafted into u's tree, deepest first
// so the most specific root wins in statWithRoots. Duplicate mount points keep the first row.
func (s *Service) roots(ctx context.Context, u *users.User) ([]root, error) {
	rows, err := s.Files.DB.Query(ctx, validSharesCTE+`
		SELECT 'm' || MIN(m.id), m.mount_point, m.storage_id, m.subpath, 0, MAX(CASE WHEN m.read_only THEN 1 ELSE 15 END), 0
		  FROM mounts m JOIN storages st ON st.id = m.storage_id
		 WHERE (NOT st.slm_only OR EXISTS (SELECT 1 FROM users debug_admin WHERE debug_admin.id = ? AND debug_admin.is_admin))
		   AND ((m.user_id IS NULL AND m.group_id IS NULL) OR m.user_id = ?
		    OR m.group_id IN (SELECT group_id FROM group_members WHERE user_id = ?))
		 GROUP BY m.mount_point, m.storage_id, m.subpath
		UNION ALL
		SELECT 's' || sh.id, sh.target_name, f.storage_id, f.path, sh.owner_id, sh.permissions, f.id
		  FROM shares sh JOIN filecache f ON f.id = sh.file_id
		 WHERE sh.owner_id <> ? AND (sh.expires_at = 0 OR sh.expires_at > ?)
		   AND EXISTS (SELECT 1 FROM users o WHERE o.id = sh.owner_id AND NOT o.disabled)
		   AND sh.id IN (SELECT id FROM valid)
		   AND (sh.recipient_user_id = ?
		    OR sh.recipient_group_id IN (SELECT group_id FROM group_members WHERE user_id = ?))
		 ORDER BY 1`, time.Now().Unix(), u.ID, u.ID, u.ID, u.ID, time.Now().Unix(), u.ID, u.ID)
	if err != nil {
		return nil, err
	}
	// All rows are read before the next query, so no second connection is needed while these are open.
	var out []root
	var names []string
	var shareFiles []int64
	for rows.Next() {
		var r root
		if err := rows.Scan(&r.key, &r.point, &r.sid, &r.physical, &r.owner, &r.permissions, &r.fileID); err != nil {
			rows.Close()
			return nil, err
		}
		r.point = strings.Trim(r.point, "/")
		if r.point == "" || !validPath(r.point) || hidden(r.point) {
			continue
		}
		names = append(names, r.point)
		if r.fileID != 0 {
			shareFiles = append(shareFiles, r.fileID)
		}
		out = append(out, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	own, err := s.ownEntries(ctx, u, names)
	if err != nil {
		return nil, err
	}
	// An incoming share must never hide the recipient's own file or another root: rename it "name (2)", "name (3)"...
	seen := map[string]bool{}
	for i := range out {
		r := &out[i]
		base := r.point
		for n := 2; seen[r.point] || own[r.point] || (r.point != base && s.ownEntryExists(ctx, u, r.point)); n++ {
			r.point = base + " (" + strconv.Itoa(n) + ")"
		}
		seen[r.point] = true
	}
	shared, err := s.Files.ByIDs(ctx, shareFiles)
	if err != nil {
		return nil, err
	}
	kept := out[:0]
	for _, r := range out {
		if strings.HasPrefix(r.key, "m") && r.physical != "" {
			// Usernames are a safe charset that cannot start with '.', so this stays inside the storage.
			r.physical = strings.ReplaceAll(r.physical, userVar, u.Username)
			if err := s.makeUserFolder(ctx, r.sid, r.physical); err != nil {
				slog.WarnContext(ctx, "per-user mount skipped", "mount", r.point, "user", u.Username, "err", err)
				if add, ok := ctx.Value(mountWarningKey{}).(func(MountWarning)); ok {
					add(MountWarning{Point: r.point, StorageID: r.sid, Err: err})
				}
				continue
			}
		}
		var e *files.Entry
		var err error
		if r.fileID != 0 {
			// A shared file in the trash keeps its row, under the hidden folder.
			if e = shared[r.fileID]; e == nil || hidden(e.Path) {
				continue // the share stays until its owner removes it
			}
		} else if e, err = s.Files.Get(ctx, r.sid, r.physical); errors.Is(err, files.ErrNotExist) {
			continue
		}
		if err != nil {
			if add, ok := ctx.Value(mountWarningKey{}).(func(MountWarning)); ok && strings.HasPrefix(r.key, "m") {
				add(MountWarning{Point: r.point, StorageID: r.sid, Err: err})
				continue
			}
			return nil, err
		}
		r.entry = e
		kept = append(kept, r)
	}
	sort.SliceStable(kept, func(i, j int) bool { return strings.Count(kept[i].point, "/") > strings.Count(kept[j].point, "/") })
	return kept, nil
}

// ownEntries tells which of names the user's home already has at its top level, with one query for all of them.
func (s *Service) ownEntries(ctx context.Context, u *users.User, names []string) (map[string]bool, error) {
	own := map[string]bool{}
	if len(names) == 0 {
		return own, nil
	}
	args := []any{u.HomeStorageID}
	for _, name := range names {
		args = append(args, name)
	}
	rows, err := s.Files.DB.Query(ctx, `SELECT path FROM filecache WHERE storage_id = ? AND path IN (?`+strings.Repeat(", ?", len(names)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		own[p] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	be, err := s.Files.Backend(ctx, u.HomeStorageID)
	if err != nil {
		return own, nil // a home that cannot be opened has no entries beyond the indexed ones
	}
	// A file dropped in from outside has no row. Raw, because files moved to a tier always have one and its view costs queries.
	raw := files.Raw(be)
	for _, name := range names {
		if !own[name] {
			_, err := raw.Stat(ctx, name)
			own[name] = err == nil
		}
	}
	return own, nil
}

// ownEntryExists reports whether the user's home already has an entry at top-level name.
func (s *Service) ownEntryExists(ctx context.Context, u *users.User, name string) bool {
	_, err := s.Files.Get(ctx, u.HomeStorageID, name)
	return err == nil
}

func (s *Service) storageOwner(ctx context.Context, sid int64) (int64, error) {
	var id int64
	err := s.Files.DB.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) FROM users WHERE home_storage_id = ?`, sid).Scan(&id)
	return id, err
}

func (s *Service) statWithRoots(ctx context.Context, u *users.User, p string, roots []root) (*Node, error) {
	if !validPath(p) {
		return nil, files.ErrInvalid
	}
	sid, physical, owner, permissions := u.HomeStorageID, p, u.ID, All
	mountRoot, shareID := false, int64(0)
	var e *files.Entry
	for _, r := range roots {
		if beneath(p, r.point) {
			sid, owner, permissions = r.sid, r.owner, r.permissions
			rel := strings.TrimPrefix(strings.TrimPrefix(p, r.point), "/")
			physical = r.physical
			if rel != "" {
				physical = path.Join(physical, rel)
			}
			mountRoot = p == r.point
			if mountRoot && r.fileID != 0 {
				e = r.entry // roots just read it; reading it again would cost a listing one query per share
			}
			if id, ok := strings.CutPrefix(r.key, "s"); ok {
				shareID, _ = strconv.ParseInt(id, 10, 64)
			}
			break
		}
	}
	if hidden(physical) || permissions&Read == 0 {
		return nil, files.ErrNotExist
	}
	if e == nil {
		var err error
		if e, err = s.Files.Get(ctx, sid, physical); err != nil {
			return nil, err
		}
	}
	copy := *e
	if p != "" {
		copy.Name = path.Base(p)
	}
	if copy.IsDir {
		h := sha256.New()
		io.WriteString(h, copy.ETag)
		for _, r := range roots {
			if r.point != p && beneath(r.point, p) {
				io.WriteString(h, "\x00"+r.point+"\x00"+r.key+"\x00"+r.entry.ETag+"\x00"+strconv.Itoa(r.permissions))
			}
		}
		copy.ETag = hex.EncodeToString(h.Sum(nil))[:32]
	}
	return &Node{Entry: &copy, ViewPath: p, Permissions: permissions, OwnerID: owner, MountRoot: mountRoot, ShareID: shareID}, nil
}

func (s *Service) stat(ctx context.Context, u *users.User, p string) (*Node, error) {
	roots, err := s.roots(ctx, u)
	if err != nil {
		return nil, err
	}
	return s.statWithRoots(ctx, u, p, roots)
}

func (s *Service) Stat(ctx context.Context, u *users.User, p string) (*Node, error) {
	u, err := s.principal(ctx, u)
	if err != nil {
		return nil, err
	}
	return s.stat(ctx, u, p)
}

func (s *Service) children(ctx context.Context, u *users.User, p string, cached bool) (*Node, []*Node, error) {
	roots, err := s.roots(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	n, err := s.statWithRoots(ctx, u, p, roots)
	if err != nil {
		return nil, nil, err
	}
	if !n.Entry.IsDir {
		return nil, nil, files.ErrNotDir
	}
	list := s.Files.Children
	if cached {
		list = s.Files.CachedChildren
	}
	entries, err := list(ctx, n.Entry)
	if err != nil {
		if p != "" {
			return nil, nil, err
		}
		add, ok := ctx.Value(mountWarningKey{}).(func(MountWarning))
		if !ok {
			return nil, nil, err
		}
		add(MountWarning{Point: "Home", StorageID: n.Entry.StorageID, Err: err})
		entries = nil
	}
	out := make([]*Node, 0, len(entries))
	seen := map[string]bool{}
	for _, entry := range entries {
		vp := path.Join(p, entry.Name)
		needsResolve := hidden(entry.Path)
		for _, r := range roots {
			if r.point == vp || beneath(r.point, vp) {
				needsResolve = true
				break
			}
		}
		var child *Node
		if needsResolve {
			child, err = s.statWithRoots(ctx, u, vp, roots)
			if err != nil {
				return nil, nil, err
			}
		} else {
			copy := *entry
			copy.Name = path.Base(vp)
			child = &Node{Entry: &copy, ViewPath: vp, Permissions: n.Permissions, OwnerID: n.OwnerID, ShareID: n.ShareID}
		}
		seen[vp] = true
		out = append(out, child)
	}
	addedRoot := false
	for _, r := range roots {
		if parent(r.point) == p && !seen[r.point] {
			// Get can return a cached root even when the disk check would refuse it.
			if add, ok := ctx.Value(mountWarningKey{}).(func(MountWarning)); ok && strings.HasPrefix(r.key, "m") {
				if _, err := s.Files.Backend(ctx, r.sid); err != nil {
					add(MountWarning{Point: r.point, StorageID: r.sid, Err: err})
					continue
				}
			}
			child, err := s.statWithRoots(ctx, u, r.point, roots)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, child)
			seen[r.point] = true
			addedRoot = true
		}
	}
	if addedRoot {
		sort.Slice(out, func(i, j int) bool { return out[i].Entry.Name < out[j].Entry.Name })
	}
	// Reconciliation changed metadata; return the refreshed parent and root ETags.
	fresh, err := s.stat(ctx, u, p)
	if cached && err == nil && fresh.Entry.ID != n.Entry.ID {
		return nil, nil, errBusy
	}
	return fresh, out, err
}

func (s *Service) Children(ctx context.Context, u *users.User, p string) (*Node, []*Node, error) {
	return s.listChildren(ctx, u, p, true)
}

// Browse uses indexed metadata when a concurrent transfer holds a conflicting lock.
func (s *Service) Browse(ctx context.Context, u *users.User, p string) (*Node, []*Node, error) {
	return s.listChildren(ctx, u, p, false)
}

func (s *Service) listChildren(ctx context.Context, u *users.User, p string, wait bool) (*Node, []*Node, error) {
	unlock, err := s.acquirePaths(ctx, u, wait, p)
	cached := err == errLockBusy
	if !cached {
		if err != nil {
			return nil, nil, err
		}
		defer unlock()
	}
	u, err = s.principal(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	return s.children(ctx, u, p, cached)
}

// Refresh reconciles one folder with its backend (not its children's view state) and returns it with fresh ETags.
// It is the cheap path for a Depth-0 PROPFIND on the root, which clients poll.
func (s *Service) Refresh(ctx context.Context, u *users.User, p string) (*Node, error) {
	arrived := time.Now()
	unlock, lerr := s.lockPaths(ctx, u, p)
	if lerr != nil {
		return nil, lerr
	}
	defer unlock()
	u, err := s.principal(ctx, u)
	if err != nil {
		return nil, err
	}
	n, err := s.stat(ctx, u, p)
	if err != nil || !n.Entry.IsDir {
		return n, err
	}
	// A poll that queued behind another one on this folder reuses its reconcile: that one began after this call arrived.
	s.refreshMu.Lock()
	done := s.refreshed[n.Entry.ID]
	s.refreshMu.Unlock()
	if done.Before(arrived) {
		began := time.Now()
		if err := s.Files.Reconcile(ctx, n.Entry); err != nil {
			return nil, err
		}
		s.refreshMu.Lock()
		if s.refreshed == nil {
			s.refreshed = map[int64]time.Time{}
		}
		s.refreshed[n.Entry.ID] = began
		s.refreshMu.Unlock()
	}
	return s.stat(ctx, u, p)
}

func matches(header, etag string, exists bool) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "*" {
			return exists
		}
		if exists && part == `"`+etag+`"` {
			return true
		}
	}
	return false
}

func checkConditions(c Conditions, n *Node) error {
	etag := ""
	if n != nil {
		etag = n.Entry.ETag
	}
	if c.IfMatch != "" && !matches(c.IfMatch, etag, n != nil) {
		return ErrPrecondition
	}
	if c.IfNoneMatch != "" && matches(c.IfNoneMatch, etag, n != nil) {
		return ErrPrecondition
	}
	return nil
}

func (s *Service) destination(ctx context.Context, u *users.User, p string) (*Node, *Node, error) {
	if p == "" || !validPath(p) {
		return nil, nil, files.ErrInvalid
	}
	par, err := s.stat(ctx, u, parent(p))
	if err != nil {
		return nil, nil, err
	}
	if !par.Entry.IsDir {
		return nil, nil, files.ErrNotDir
	}
	old, err := s.stat(ctx, u, p)
	if err != nil && !errors.Is(err, files.ErrNotExist) {
		return nil, nil, err
	}
	if old != nil && old.MountRoot {
		return nil, nil, ErrForbidden
	}
	return par, old, nil
}

func physicalChild(par *Node, p string) string { return path.Join(par.Entry.Path, path.Base(p)) }

func (s *Service) remaining(ctx context.Context, sid, previous int64) (int64, error) {
	r, err := s.rawRemaining(ctx, sid, previous)
	if err != nil || r == -1 {
		return r, err
	}
	// space held by other transfers is not available; a transfer's own hold is. Over quota is 0, never -1: -1 means unlimited.
	return max(0, r-s.held(sid)+own(ctx, sid)), nil
}

func (s *Service) rawRemaining(ctx context.Context, sid, previous int64) (int64, error) {
	owner, err := s.storageOwner(ctx, sid)
	if err != nil {
		return -1, err
	}
	if owner == 0 { // not a home: external mounts have no quota, a group folder has its own
		var q int64
		err := s.Files.DB.QueryRow(ctx, `SELECT quota FROM group_folders WHERE storage_id = ?`, sid).Scan(&q)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && q < 0) {
			return -1, nil // no group quota
		}
		if err != nil {
			return -1, err // unknown quota: refuse rather than write unlimited
		}
		root, err := s.Files.Get(ctx, sid, "")
		if err != nil {
			return 0, err
		}
		return max(0, q-root.Size+previous), nil
	}
	u, err := s.Users.ByID(ctx, owner)
	if err != nil || u.Quota < 0 {
		return -1, err
	}
	root, err := s.Files.Get(ctx, sid, "")
	if err != nil {
		return 0, err
	}
	return max(0, u.Quota-root.Size+previous), nil
}

type quotaReader struct {
	reader    io.Reader
	remaining int64
}

func (r *quotaReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		var b [1]byte
		n, err := r.reader.Read(b[:])
		if n != 0 {
			return 0, ErrQuota
		}
		return 0, err
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.reader.Read(p)
	r.remaining -= int64(n)
	return n, err
}

func (s *Service) put(ctx context.Context, u *users.User, p string, body io.Reader, size, mtime int64, checksum string, cond Conditions) (*Node, bool, error) {
	par, old, err := s.destination(ctx, u, p)
	if err != nil {
		return nil, false, err
	}
	if err := checkConditions(cond, old); err != nil {
		return nil, false, err
	}
	previous := int64(0)
	permission := Create
	if old != nil {
		if old.Entry.IsDir {
			return nil, false, files.ErrIsDir
		}
		permission = Update
		previous = old.Entry.Size
	}
	if par.Permissions&permission == 0 || (old != nil && old.Permissions&Update == 0) {
		return nil, false, ErrForbidden
	}
	remaining, release, err := s.holdWrite(ctx, par.Entry.StorageID, previous, size)
	if err != nil {
		return nil, false, err
	}
	defer release()
	if remaining >= 0 {
		body = &quotaReader{reader: body, remaining: remaining}
	}
	_, created, err := s.Files.Put(ctx, par.Entry.StorageID, physicalChild(par, p), body, size, mtime, checksum)
	if err != nil {
		return nil, false, err
	}
	n, err := s.stat(ctx, u, p)
	return n, created, err
}

// spoolLimit returns how many bytes the caller may write to p (-1 = unlimited) and the storage they go to, or why the
// write is refused.
func (s *Service) spoolLimit(ctx context.Context, u *users.User, p string, size int64) (int64, int64, error) {
	u, err := s.principal(ctx, u)
	if err != nil {
		return 0, 0, err
	}
	par, old, err := s.destination(ctx, u, p)
	if err != nil {
		return 0, 0, err
	}
	previous, permission := int64(0), Create
	if old != nil {
		if old.Entry.IsDir {
			return 0, 0, files.ErrIsDir
		}
		permission, previous = Update, old.Entry.Size
	}
	if par.Permissions&permission == 0 || (old != nil && old.Permissions&Update == 0) {
		return 0, 0, ErrForbidden
	}
	remaining, err := s.remaining(ctx, par.Entry.StorageID, previous)
	if err != nil {
		return 0, 0, err
	}
	if remaining >= 0 && size > remaining {
		return 0, 0, ErrQuota
	}
	if remaining < -1 {
		return 0, 0, ErrQuota
	}
	return remaining, par.Entry.StorageID, nil
}

// Put checks the whole body BEFORE taking the service lock: a slow client must not block every other write.
// It spools the body to a temp file for that. A body that can seek, bound for a local disk, is read twice from its
// start instead, so it must not change between the two reads.
// Other storages get the temp file: S3 uploads the parts of an *os.File in parallel, those of a plain reader one by one.
func (s *Service) Put(ctx context.Context, u *users.User, p string, r io.Reader, size, mtime int64, checksum string, cond Conditions) (*Node, bool, error) {
	if err := s.CheckWritable(ctx, u, p); err != nil {
		return nil, false, err
	}
	// Permission and quota are checked BEFORE spooling so a forbidden or over-quota client cannot fill the disk.
	limit, sid, err := s.spoolLimit(ctx, u, p, size)
	if err != nil {
		return nil, false, err
	}
	again, local := r.(io.ReadSeeker)
	if local {
		be, _ := s.Files.Backend(ctx, sid) // nil on error, so spooled: the store reports why it cannot be opened
		_, local = files.Raw(be).(*storage.Local)
	}
	var dst io.Writer = io.Discard
	if !local {
		tmpDir := cmp.Or(s.TempDir, s.Files.DataDir)
		if err := os.MkdirAll(tmpDir, 0o750); err != nil {
			return nil, false, err
		}
		tmp, err := os.CreateTemp(tmpDir, "put-*")
		if err != nil {
			return nil, false, err
		}
		defer func() { tmp.Close(); os.Remove(tmp.Name()) }()
		again, dst = tmp, tmp
	}
	src := r
	if limit >= 0 {
		src = io.LimitReader(r, limit+1) // one byte over the limit proves the client exceeds it
	}
	sum, want := newChecksum(checksum)
	if sum != nil {
		dst = io.MultiWriter(dst, sum)
	}
	_, bodySpan := tracer.Start(ctx, "vfs.put.body") // client upload time: the read waits on the client
	n, err := io.Copy(dst, src)
	bodySpan.SetAttributes(attribute.Int64("bytes", n))
	bodySpan.End()
	if err != nil {
		return nil, false, err
	}
	if limit >= 0 && n > limit {
		return nil, false, ErrQuota
	}
	if size >= 0 && n != size {
		return nil, false, io.ErrUnexpectedEOF
	}
	if err := checkSum(sum, want); err != nil {
		return nil, false, err
	}
	if _, err = again.Seek(0, io.SeekStart); err != nil {
		return nil, false, err
	}
	r, size = again, n
	if local {
		// Hide Seek: files.Put would otherwise read the body once more to hash it before storing it.
		r = struct{ io.Reader }{again}
	}
	unlock, lerr := s.lockPaths(ctx, u, p)
	if lerr != nil {
		return nil, false, lerr
	}
	defer unlock()
	u, err = s.principal(ctx, u)
	if err != nil {
		return nil, false, err
	}
	_, storeSpan := tracer.Start(ctx, "vfs.put.store")
	node, created, err := s.put(ctx, u, p, r, size, mtime, checksum, cond)
	storeSpan.End()
	if err == nil {
		kind := "changed"
		if created {
			kind = "created"
		}
		s.note(ctx, u, kind, p, node)
	}
	return node, created, err
}

func (s *Service) Mkdir(ctx context.Context, u *users.User, p string) (*Node, error) {
	if err := s.CheckWritable(ctx, u, p); err != nil {
		return nil, err
	}
	unlock, lerr := s.lockPaths(ctx, u, p)
	if lerr != nil {
		return nil, lerr
	}
	defer unlock()
	u, err := s.principal(ctx, u)
	if err != nil {
		return nil, err
	}
	par, old, err := s.destination(ctx, u, p)
	if err != nil {
		return nil, err
	}
	if old != nil {
		return nil, files.ErrExist
	}
	if par.Permissions&Create == 0 {
		return nil, ErrForbidden
	}
	_, mkSpan := tracer.Start(ctx, "vfs.mkdir.store")
	_, err = s.Files.Mkdir(ctx, par.Entry.StorageID, physicalChild(par, p))
	mkSpan.End()
	if err != nil {
		return nil, err
	}
	n, err := s.stat(ctx, u, p)
	if err == nil {
		s.note(ctx, u, "created", p, n)
	}
	return n, err
}

func (s *Service) hasRoots(ctx context.Context, u *users.User, p string) (bool, error) {
	roots, err := s.roots(ctx, u)
	if err != nil {
		return false, err
	}
	for _, r := range roots {
		if beneath(r.point, p) {
			return true, nil
		}
	}
	return false, nil
}

// Delete removes p and the WebDAV locks on it.
func (s *Service) Delete(ctx context.Context, u *users.User, p string, cond Conditions) error {
	if err := s.CheckWritable(ctx, u, p); err != nil {
		return err
	}
	key, err := s.keyIfLocked(ctx, u, p)
	if err != nil {
		return err
	}
	if err := s.delete(ctx, u, p, cond); err != nil {
		return err
	}
	if key != "" {
		s.DAVLocks.Drop(key)
	}
	return nil
}

func (s *Service) delete(ctx context.Context, u *users.User, p string, cond Conditions) error {
	unlock, lerr := s.lockPaths(ctx, u, p)
	if lerr != nil {
		return lerr
	}
	defer unlock()
	u, err := s.principal(ctx, u)
	if err != nil {
		return err
	}
	n, err := s.stat(ctx, u, p)
	if err != nil {
		return err
	}
	if err = checkConditions(cond, n); err != nil {
		return err
	}
	contains, err := s.hasRoots(ctx, u, p)
	if err != nil {
		return err
	}
	if p == "" || contains || n.MountRoot || n.Permissions&Delete == 0 {
		return ErrForbidden
	}
	if _, err = s.Files.Trash(ctx, n.Entry, u.ID, p); err == nil {
		s.note(ctx, u, "deleted", p, n)
	}
	return err
}

// forbid is ErrForbidden with the reason, so WebDAV and the web UI can tell the user why.
func forbid(reason string) error { return &files.Reason{Err: ErrForbidden, Text: reason} }

func (s *Service) transfer(ctx context.Context, u *users.User, src, dst string, overwrite, move bool, cond Conditions) (*Node, bool, error) {
	n, err := s.stat(ctx, u, src)
	if err != nil {
		return nil, false, err
	}
	if err = checkConditions(cond, n); err != nil {
		return nil, false, err
	}
	contains, err := s.hasRoots(ctx, u, src)
	if err != nil {
		return nil, false, err
	}
	// A mount root can be copied (its content lands in the destination), but not moved; a folder holding mounts can do neither.
	if src == "" || (contains && !n.MountRoot) || (move && n.MountRoot) {
		if move {
			return nil, false, forbid("this item is, or contains, a mount, group folder or share root, which cannot be moved (copy it instead)")
		}
		return nil, false, forbid("this folder contains a mount, group folder or share root, which cannot be copied with it")
	}
	if n.Permissions&Read == 0 {
		return nil, false, forbid("you cannot read this item")
	}
	if move && n.Permissions&Delete == 0 {
		return nil, false, forbid("you cannot remove this item from its folder (it is read-only for you); copy it instead")
	}
	par, old, err := s.destination(ctx, u, dst)
	if err != nil {
		return nil, false, err
	}
	if par.Permissions&Create == 0 {
		return nil, false, forbid("the destination folder is read-only for you")
	}
	previous := int64(0)
	if old != nil {
		if !overwrite {
			return nil, false, ErrPrecondition
		}
		if old.Permissions&Delete == 0 {
			return nil, false, forbid("an item with this name already exists at the destination and you cannot replace it")
		}
		if old.ShareID != 0 && (old.Entry.IsDir || n.Entry.IsDir) {
			return nil, false, forbid("replacing a folder, or a file with a folder, would erase the owner's item for good; delete it first, then its owner can still restore it")
		}
		previous = old.Entry.Size
	}
	if !(move && n.Entry.StorageID == par.Entry.StorageID) {
		available, err := s.remaining(ctx, par.Entry.StorageID, previous)
		if err != nil {
			return nil, false, err
		}
		if available != -1 && n.Entry.Size > available {
			return nil, false, ErrQuota
		}
	}
	// What a recipient takes out of a share stays in the owner's trash, with its older versions, as when they delete it.
	takeOut := move && n.ShareID != 0 && n.Entry.StorageID != par.Entry.StorageID
	target := physicalChild(par, dst)
	// The files layer erases a replaced folder, or a file that a folder replaces, so it goes to the trash first.
	var replaced *files.TrashEntry
	if old != nil && (old.Entry.IsDir || n.Entry.IsDir) {
		// files.transfer refuses this too, but only after the trash would have taken the source along.
		from := n.Entry.Path
		if n.Entry.StorageID == par.Entry.StorageID && (from == "" || target == from || strings.HasPrefix(target, from+"/") || strings.HasPrefix(from, target+"/")) {
			return nil, false, &files.Reason{Err: files.ErrInvalid, Text: "an item cannot be moved or copied onto itself or into its own subfolder"}
		}
		contains, err := s.hasRoots(ctx, u, dst)
		if err != nil {
			return nil, false, err
		}
		if contains {
			return nil, false, forbid("the folder at the destination contains a mount, group folder or share root, which cannot be replaced")
		}
		if replaced, err = s.Files.Trash(ctx, old.Entry, u.ID, dst); err != nil {
			return nil, false, err
		}
		overwrite = false
	}
	var created bool
	if move && !takeOut {
		_, created, err = s.Files.MoveTo(ctx, n.Entry, par.Entry.StorageID, target, overwrite)
	} else {
		_, created, err = s.Files.CopyTo(ctx, n.Entry, par.Entry.StorageID, target, overwrite)
	}
	if err != nil && replaced != nil {
		// If the path is taken again meanwhile, the item stays in the trash.
		_, restoreErr := s.Files.RestoreItem(context.WithoutCancel(ctx), u.ID, replaced)
		err = errors.Join(err, restoreErr)
	}
	if err == nil && takeOut {
		_, err = s.Files.Trash(ctx, n.Entry, u.ID, src)
	}
	if err != nil {
		return nil, false, err
	}
	got, err := s.stat(ctx, u, dst)
	return got, created && replaced == nil, err
}

type backgroundKey struct{}

// Background marks a transfer as one that may release the storage lock while its bytes are copied, so a
// large copy does not freeze every other request on that storage. Use it for jobs, not for DAV requests.
func Background(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundKey{}, true)
}

// unlockedCopy returns ctx (with a files.Gate when Background was set) and an idempotent release for the lock.
func (s *Service) unlockedCopy(ctx context.Context, u *users.User, unlock func(), src, dst string) (context.Context, func()) {
	held := true
	release := func() {
		if held {
			held = false
			unlock()
		}
	}
	if ctx.Value(backgroundKey{}) == nil {
		return ctx, release
	}
	return files.WithGate(ctx, files.Gate{Release: release, Acquire: func(c context.Context) error {
		again, err := s.lockPaths(c, u, src, dst)
		if err != nil {
			return err
		}
		unlock, held = again, true
		return nil
	}}), release
}

// Move renames src to dst. Locks follow the file; the overwritten file's locks are dropped.
func (s *Service) Move(ctx context.Context, u *users.User, src, dst string, overwrite bool, cond Conditions) (*Node, bool, error) {
	if err := s.CheckWritable(ctx, u, src, dst); err != nil {
		return nil, false, err
	}
	srcKey, err := s.keyIfLocked(ctx, u, src)
	if err != nil {
		return nil, false, err
	}
	dstKey, err := s.keyIfLocked(ctx, u, dst)
	if err != nil {
		return nil, false, err
	}
	n, created, err := s.move(ctx, u, src, dst, overwrite, cond)
	if err == nil && srcKey != "" && dstKey != "" && srcKey != dstKey {
		s.DAVLocks.Drop(dstKey)
		s.DAVLocks.Move(srcKey, dstKey)
	}
	return n, created, err
}

func (s *Service) move(ctx context.Context, u *users.User, src, dst string, overwrite bool, cond Conditions) (*Node, bool, error) {
	unlock, lerr := s.lockPaths(ctx, u, src, dst)
	if lerr != nil {
		return nil, false, lerr
	}
	ctx, release := s.unlockedCopy(ctx, u, unlock, src, dst)
	defer release()
	u, err := s.principal(ctx, u)
	if err != nil {
		return nil, false, err
	}
	n, created, err := s.transfer(ctx, u, src, dst, overwrite, true, cond)
	if err == nil {
		s.note(ctx, u, "moved", dst, n)
	}
	return n, created, err
}
func (s *Service) Copy(ctx context.Context, u *users.User, src, dst string, overwrite bool, cond Conditions) (*Node, bool, error) {
	if err := s.CheckWritable(ctx, u, dst); err != nil {
		return nil, false, err
	}
	unlock, lerr := s.lockPaths(ctx, u, src, dst)
	if lerr != nil {
		return nil, false, lerr
	}
	ctx, release := s.unlockedCopy(ctx, u, unlock, src, dst)
	defer release()
	u, err := s.principal(ctx, u)
	if err != nil {
		return nil, false, err
	}
	n, created, err := s.transfer(ctx, u, src, dst, overwrite, false, cond)
	if err == nil {
		s.note(ctx, u, "copied", dst, n)
	}
	return n, created, err
}

func (s *Service) Scan(ctx context.Context) error {
	rows, err := s.Files.DB.Query(ctx, `SELECT id FROM storages WHERE kind <> 'removed' ORDER BY id`)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var scan func(*files.Entry) error
	scan = func(e *files.Entry) error {
		if !e.IsDir {
			return nil
		}
		kids, err := s.Files.Children(ctx, e)
		if err != nil {
			return err
		}
		for _, k := range kids {
			if err = scan(k); err != nil {
				return err
			}
		}
		return nil
	}
	for _, sid := range ids {
		if err := func() error {
			unlock, err := s.lock(ctx, sid) // one storage at a time: a hung one must not hold the others
			if err != nil {
				return err
			}
			defer unlock()
			e, err := s.Files.Get(ctx, sid, "")
			if err != nil {
				return err
			}
			return scan(e)
		}(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) Prune(ctx context.Context, versionAge, trashAge time.Duration) error {
	// The files prune goes first and the activity cleanup can't block it; both errors are reported.
	err := s.Files.Prune(ctx, versionAge, trashAge)
	_, aerr := s.Files.DB.Exec(ctx, `DELETE FROM activity WHERE created_at < ?`, time.Now().Add(-activityKeepDays*24*time.Hour).Unix())
	return errors.Join(err, aerr)
}
