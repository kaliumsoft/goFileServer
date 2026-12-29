// Package files owns file identity: the filecache table (file IDs, ETags, recursive sizes)
// kept in sync with the storage backends that hold the bytes.
package files

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"ncclone/internal/db"
	"ncclone/internal/storage"

	"go.opentelemetry.io/otel"
)

var (
	ErrNotExist = fs.ErrNotExist
	ErrExist    = fs.ErrExist
	ErrNotDir   = errors.New("not a directory")
	ErrIsDir    = errors.New("is a directory")
	ErrInvalid  = errors.New("invalid operation") // e.g. move into own subtree, delete root
)

// Reason is an error with a fixed explanation that is safe to show users (no paths, no system errors).
// Only the text of a Reason reaches a client; anything joined to it (a failed rollback, say) stays in the log.
type Reason struct {
	Err  error // the sentinel it explains, e.g. ErrInvalid or vfs.ErrForbidden
	Text string
}

func (r *Reason) Error() string { return r.Err.Error() + ": " + r.Text }
func (r *Reason) Unwrap() error { return r.Err }

// UserMessage returns the user-safe message of err ("permission denied: ..."), or "" when it carries no Reason.
func UserMessage(err error) string {
	var r *Reason
	if errors.As(err, &r) {
		return r.Error()
	}
	return ""
}

type Entry struct {
	ID, StorageID, ParentID int64 // ParentID 0 for the storage root
	Path, Name              string
	IsDir                   bool
	Size, MTime             int64 // Size is recursive for folders
	StorageMTime            int64 // backend mtime last seen, for external change detection
	ETag, Checksum          string
	SHA256                  string // hex, of the content; "" when not computed
}

type Service struct {
	DB         *db.DB
	DataDir    string
	InstanceID string
	Observe    bool // Record successful current-file reads for SLM observation.
	Mirror     func(context.Context, *Entry) error
	Changes    chan Change
	readCache  *readCache
	tiering    atomic.Bool      // see SetTiering
	clock      func() time.Time // times the check of a mirror copy and the trust in it

	trustMu sync.Mutex
	trusted map[replicaKey]replicaTrust // mirror copies served without a new check, see replicatrust.go

	// Lock, when set, holds one storage's lock; Prune calls it around each removal. Set by vfs.New.
	Lock func(ctx context.Context, sid int64) (unlock func(), err error)

	mu       sync.Mutex
	backends map[int64]storage.Backend

	skipMu  sync.Mutex
	skipped map[skipRef]bool // folders cached empty until RetrySkipped reads them

	mirrorMu sync.Mutex
	// shortcut: a restart loses this list, the log names the files; store it in the database if that matters
	unmirrored map[int64]bool // file IDs of saved uploads whose mirror copy could not be queued

	busyMu sync.Mutex
	busy   map[string]operation // running here only, like the path locks: a command line rescan does not see them
}

type skipRef struct {
	sid  int64
	path string
}

func New(ctx context.Context, d *db.DB, dataDir string) (*Service, error) {
	id, err := d.Meta(ctx, "instance_id", func() string { return "oc" + randHex(5) })
	if err != nil {
		return nil, err
	}
	return &Service{DB: d, DataDir: dataDir, InstanceID: id, backends: map[int64]storage.Backend{}, readCache: newReadCache(64 << 20),
		clock: time.Now, trusted: map[replicaKey]replicaTrust{}}, nil
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func newETag() string { return randHex(8) }

// Close releases all open backends.
func (s *Service) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, b := range s.backends {
		b.Close()
		delete(s.backends, id)
	}
}

// InvalidateBackend releases a storage after its configuration changes.
func (s *Service) InvalidateBackend(sid int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.backends[sid]; ok {
		delete(s.backends, sid)
		return b.Close()
	}
	return nil
}

// OCID is the oc:id / OC-FileId form: zero-padded file id + instance id.
func (s *Service) OCID(id int64) string { return fmt.Sprintf("%08d%s", id, s.InstanceID) }

func (s *Service) Backend(ctx context.Context, sid int64) (storage.Backend, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.backends[sid]; ok {
		return b, nil
	}
	var kind, cfg string
	if err := s.DB.QueryRow(ctx, `SELECT kind, config FROM storages WHERE id = ?`, sid).Scan(&kind, &cfg); err != nil {
		return nil, fmt.Errorf("storage %d: %w", sid, err)
	}
	var marker string
	if kind == "local" {
		var err error
		if marker, err = s.checkDisk(ctx, sid, cfg); err != nil {
			return nil, fmt.Errorf("storage %d: %w", sid, err)
		}
	}
	b, err := storage.Open(kind, cfg, s.DataDir)
	if err != nil {
		return nil, fmt.Errorf("storage %d: %w", sid, err)
	}
	if marker != "" {
		if err := os.Remove(marker); err != nil {
			b.Close()
			return nil, fmt.Errorf("storage %d: %w", sid, err)
		}
	}
	b = &tiered{Backend: b, s: s, sid: sid}
	s.backends[sid] = b
	return b, nil
}

// Open opens content through the file service, keeping placement resolution in one seam.
func (s *Service) Open(ctx context.Context, sid int64, p string) (io.ReadSeekCloser, error) {
	var f io.ReadSeekCloser
	b, err := s.Backend(ctx, sid)
	if err == nil {
		f, err = b.Open(ctx, p)
	}
	if err != nil {
		fallback, fallbackErr := s.openVerifiedReplica(ctx, sid, p)
		if fallbackErr == nil {
			f = fallback
			err = nil
		} else {
			return nil, err
		}
	}
	if err == nil && !internal(p) {
		if err := s.recordAccess(ctx, sid, p, 1); err != nil {
			slog.WarnContext(ctx, "record SLM access", "storage", sid, "path", p, "err", err)
		}
	}
	return f, err
}

// Keep a missing file visible only while an approved mirror holds this exact version.
func (s *Service) recoveryGeneration(ctx context.Context, e *Entry) (int64, error) {
	var id int64
	err := s.DB.QueryRow(ctx, `SELECT g.id
		FROM slm_generations g JOIN slm_copies b ON b.generation_id=g.id
		JOIN slm_jobs j ON j.generation_id=g.id AND j.object_key=b.object_key AND j.destination_id=b.storage_id
		JOIN slm_policies p ON p.id=j.policy_id
		JOIN slm_policy_destinations d ON d.policy_id=p.id AND d.storage_id=b.storage_id AND d.prefix=j.destination_prefix
		WHERE g.source_storage_id=? AND g.source_path=? AND g.source_etag=? AND g.size=? AND g.sha256<>''
		AND b.state='verified' AND j.action='copy' AND p.enabled AND p.auto_recover AND p.action='mirror'
		AND p.approved_revision IS NOT NULL ORDER BY g.id DESC LIMIT 1`, e.StorageID, e.Path, e.ETag, e.Size).Scan(&id)
	return id, err
}

func (s *Service) openVerifiedReplica(ctx context.Context, sid int64, p string) (io.ReadSeekCloser, error) {
	var generation, expectedSize int64
	var expectedHash string
	e, err := row(ctx, s.DB, sid, p)
	if errors.Is(err, ErrNotExist) {
		e = nil
	} else if err != nil {
		return nil, err
	}
	if e != nil {
		generation, err = s.recoveryGeneration(ctx, e)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if generation == 0 {
		var tag string
		var size, mtime int64
		if err := s.DB.QueryRow(ctx, `SELECT id, source_etag, size, created_at FROM slm_generations
		WHERE source_storage_id = ? AND source_path = ? ORDER BY id DESC LIMIT 1`, sid, p).Scan(&generation, &tag, &size, &mtime); err != nil {
			return nil, err
		}
		// The newest saved version must be the indexed one: an older one must never be served as current.
		// Generations without an ETag are matched on size and modification time (stored as created_at).
		if e != nil && tag != e.ETag && (tag != "" || size != e.Size || mtime != e.MTime) {
			return nil, fs.ErrNotExist
		}
	}
	if err := s.DB.QueryRow(ctx, `SELECT size, sha256 FROM slm_generations WHERE id = ?`, generation).Scan(&expectedSize, &expectedHash); err != nil {
		return nil, err
	}
	copies, err := s.replicaCopies(ctx, generation)
	if err != nil {
		return nil, err
	}
	for _, c := range copies {
		copyID, replicaStorage, objectKey := c.id, c.storage, c.objectKey
		if data, ok := s.readCache.get(cacheKey{generation: generation, path: p}); ok {
			slog.DebugContext(ctx, "served from mirror replica", "source_storage", sid, "path", p, "replica_storage", replicaStorage, "generation", generation, "cache", true)
			return &memoryFile{data: data}, nil
		}
		b, err := s.Backend(ctx, replicaStorage)
		if err != nil {
			continue
		}
		key := replicaKey{copyID, objectKey}
		if f, ok := s.openTrusted(ctx, b, key); ok {
			slog.DebugContext(ctx, "served from mirror replica", "source_storage", sid, "path", p, "replica_storage", replicaStorage, "generation", generation, "cache", false, "rechecked", false)
			return f, nil
		}
		// Taken before the check, so a change during it is noticed. A copy that fits the cache needs none.
		var before storage.Info
		statErr := errors.ErrUnsupported
		if expectedSize == 0 || expectedSize > s.readCache.limit {
			before, statErr = b.Stat(ctx, objectKey)
		}
		f, err := b.Open(ctx, objectKey)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			// Verify by streaming: only a replica small enough for the cache is held in memory.
			hash, head := sha256.New(), &cappedBuffer{limit: s.readCache.limit}
			start := s.clock()
			n, readErr := io.Copy(io.MultiWriter(hash, head), f)
			took := s.clock().Sub(start)
			if readErr != nil {
				f.Close()
				continue
			}
			if (expectedSize == 0 && expectedHash == "" || n == expectedSize) && (expectedHash == "" || hex.EncodeToString(hash.Sum(nil)) == expectedHash) {
				slog.DebugContext(ctx, "served from mirror replica", "source_storage", sid, "path", p, "replica_storage", replicaStorage, "generation", generation, "cache", false)
				if !head.over {
					f.Close()
					s.readCache.put(cacheKey{generation: generation, path: p}, head.data)
					return &memoryFile{data: head.data}, nil
				}
				if _, err := f.Seek(0, io.SeekStart); err != nil {
					f.Close()
					return nil, err
				}
				// A local disk that read slowly is probably a network mount or a slow USB disk.
				if statErr == nil && (!isLocal(b) || float64(n) < took.Seconds()*replicaSlowRead) {
					s.trustReplica(key, before)
				}
				return f, nil
			}
			f.Close()
		}
		slog.WarnContext(ctx, "mirror replica failed verification, quarantined", "source_storage", sid, "path", p, "replica_storage", replicaStorage, "generation", generation, "copy", copyID)
		s.forgetReplica(replicaKey{copyID, objectKey})
		_, _ = s.DB.Exec(ctx, `UPDATE slm_copies SET state='quarantined' WHERE id=? AND object_key=? AND state='verified'`, copyID, objectKey)
	}
	return nil, fs.ErrNotExist
}

type replicaCopy struct {
	id, storage int64
	objectKey   string
}

// replicaCopies lists the copies that may serve generation, best first. It reads them all before returning,
// so no database connection is held while a copy is checked.
func (s *Service) replicaCopies(ctx context.Context, generation int64) ([]replicaCopy, error) {
	rows, err := s.DB.Query(ctx, `SELECT c.id, c.storage_id, c.object_key FROM slm_copies c
		JOIN slm_generations g ON g.id=c.generation_id JOIN slm_generations latest ON latest.id=?
		LEFT JOIN slm_jobs j ON j.generation_id=g.id AND j.destination_id=c.storage_id
			AND j.object_key=c.object_key AND j.action='copy' AND j.policy_id IS NOT NULL
		LEFT JOIN slm_policies p ON p.id=j.policy_id AND p.enabled AND p.approved_revision IS NOT NULL
		LEFT JOIN slm_policy_destinations d ON d.policy_id=p.id AND d.storage_id=c.storage_id AND d.prefix=j.destination_prefix
		WHERE c.state='verified' AND c.deleted_at=0 AND (j.policy_id IS NULL OR d.policy_id IS NOT NULL) AND (g.id=latest.id OR
			(latest.source_etag<>'' AND g.source_etag=latest.source_etag AND g.source_storage_id=latest.source_storage_id
			AND g.source_path=latest.source_path AND g.sha256=latest.sha256 AND g.size=latest.size))
		GROUP BY g.id,c.id,c.storage_id,c.object_key ORDER BY g.id DESC,MIN(d.priority) NULLS LAST,c.id`, generation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var copies []replicaCopy
	for rows.Next() {
		var c replicaCopy
		if err := rows.Scan(&c.id, &c.storage, &c.objectKey); err != nil {
			return nil, err
		}
		copies = append(copies, c)
	}
	return copies, rows.Err()
}

// SetTiering turns access recording on for tier policies, whatever Observe says.
func (s *Service) SetTiering(on bool) { s.tiering.Store(on) }

// recordAccess notes a read (reads 1) or a write (reads 0) of a file, when access is recorded at all.
func (s *Service) recordAccess(ctx context.Context, sid int64, p string, reads int) error {
	if !s.Observe && !s.tiering.Load() {
		return nil
	}
	var id int64
	if err := s.DB.QueryRow(ctx, `SELECT id FROM filecache WHERE storage_id = ? AND path = ? AND is_dir = FALSE`, sid, p).Scan(&id); err != nil {
		return err
	}
	_, err := s.DB.Exec(ctx, `INSERT INTO slm_access_buckets (file_id, day, reads, last_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (file_id, day) DO UPDATE SET reads = slm_access_buckets.reads + excluded.reads, last_at = excluded.last_at`,
		id, time.Now().UTC().Format("2006-01-02"), reads, time.Now().Unix())
	return err
}

// CreateHome creates a local home storage for a new user, inside the caller's transaction.
// A deleted user's folder stays on disk, so a new account with the same name gets a suffixed folder instead of inheriting
// the old files.
func (s *Service) CreateHome(ctx context.Context, tx *db.Tx, username string) (int64, error) {
	root := "home/" + username
	cfg, _ := json.Marshal(map[string]string{"root": root})
	var used int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM storages WHERE kind = 'local' AND config = ?`, string(cfg)).Scan(&used); err != nil {
		return 0, err
	}
	if _, err := os.Stat(path.Join(s.DataDir, root)); used > 0 || err == nil {
		root = fmt.Sprintf("home/%s-%s", username, randHex(4))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	return s.CreateLocal(ctx, tx, root)
}

// CreateLocal creates a local storage in the data dir (root is relative to it), inside the caller's transaction.
func (s *Service) CreateLocal(ctx context.Context, tx *db.Tx, root string) (int64, error) {
	cfg, _ := json.Marshal(map[string]string{"root": root})
	var sid int64
	if err := tx.QueryRow(ctx, `INSERT INTO storages (kind, config) VALUES ('local', ?) RETURNING id`, string(cfg)).Scan(&sid); err != nil {
		return 0, err
	}
	b, err := storage.Open("local", string(cfg), s.DataDir) // creates the directory
	if err != nil {
		return 0, err
	}
	b.Close()
	now := time.Now().Unix()
	_, err = tx.Exec(ctx, `INSERT INTO filecache (storage_id, path, parent_id, name, is_dir, size, mtime, storage_mtime, etag)
		VALUES (?, '', NULL, '', TRUE, 0, ?, 0, ?)`, sid, now, newETag())
	return sid, err
}

const cols = `id, storage_id, COALESCE(parent_id, 0), path, name, is_dir, size, mtime, storage_mtime, etag, checksum, sha256`

type scanner interface{ Scan(...any) error }

func scanEntry(r scanner) (*Entry, error) {
	e := &Entry{}
	err := r.Scan(&e.ID, &e.StorageID, &e.ParentID, &e.Path, &e.Name, &e.IsDir, &e.Size, &e.MTime, &e.StorageMTime, &e.ETag, &e.Checksum, &e.SHA256)
	if err == sql.ErrNoRows {
		return nil, ErrNotExist
	}
	return e, err
}

type querier interface {
	QueryRow(ctx context.Context, q string, args ...any) *sql.Row
}

func row(ctx context.Context, q querier, sid int64, p string) (*Entry, error) {
	return scanEntry(q.QueryRow(ctx, `SELECT `+cols+` FROM filecache WHERE storage_id = ? AND path = ?`, sid, p))
}

func (s *Service) ByID(ctx context.Context, id int64) (*Entry, error) {
	return scanEntry(s.DB.QueryRow(ctx, `SELECT `+cols+` FROM filecache WHERE id = ?`, id))
}

// ByIDs is ByID for many files in one query; an ID without a row is left out of the map.
func (s *Service) ByIDs(ctx context.Context, ids []int64) (map[int64]*Entry, error) {
	out := make(map[int64]*Entry, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.DB.Query(ctx, `SELECT `+cols+` FROM filecache WHERE id IN (?`+strings.Repeat(", ?", len(ids)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out[e.ID] = e
	}
	return out, rows.Err()
}

// internal reports whether p is inside the storage's reserved folder.
func internal(p string) bool {
	return p == storage.Internal || strings.HasPrefix(p, storage.Internal+"/")
}

func parentOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

// subtree returns the [lo, hi) range of descendant paths of p ('0' is the byte after '/').
func subtree(p string) (string, string) {
	if p == "" {
		return "", "\U0010FFFF"
	}
	return p + "/", p + "0"
}

// Find calls fn for everything below dir whose path contains term (lower case), newest first, until fn returns false.
// It is a rough filter: the databases ignore the case of ASCII letters only, so any other character matches everything,
// as do the wildcards % and _. fn must check the name.
// shortcut: reads every path below dir, 60 ms for 100,000 files on SQLite; add a trigram index when that gets too slow.
func (s *Service) Find(ctx context.Context, sid int64, dir, term string, fn func(p string, mtime int64, isDir bool) bool) error {
	like := strings.Map(func(r rune) rune {
		if r == 0 || r == '\\' || r > unicode.MaxASCII {
			return '%'
		}
		return r
	}, term)
	lo, hi := subtree(dir)
	rows, err := s.DB.Query(ctx, `SELECT path, mtime, is_dir FROM filecache WHERE storage_id = ? AND path > ? AND path < ?
		AND lower(path) LIKE ? ORDER BY mtime DESC, path`, sid, lo, hi, "%"+like+"%")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		var mtime int64
		var isDir bool
		if err := rows.Scan(&p, &mtime, &isDir); err != nil {
			return err
		}
		if !fn(p, mtime, isDir) {
			return nil
		}
	}
	return rows.Err()
}

// bump gives dir and all its ancestors a new ETag and adds delta to their sizes.
func bump(ctx context.Context, tx *db.Tx, sid int64, dir string, delta int64) error {
	paths := []any{dir}
	for p := dir; p != ""; {
		p = parentOf(p)
		paths = append(paths, p)
	}
	args := append([]any{newETag(), delta, sid}, paths...)
	_, err := tx.Exec(ctx, `UPDATE filecache SET etag = ?, size = size + ? WHERE storage_id = ? AND path IN (?`+
		strings.Repeat(", ?", len(paths)-1)+`)`, args...)
	return err
}

func deleteTree(ctx context.Context, tx *db.Tx, sid int64, p string) error {
	lo, hi := subtree(p)
	// The versions rows cascade away with the files: without a record their blobs would stay on disk for good.
	if _, err := tx.Exec(ctx, `INSERT INTO dropped_versions (storage_id, blob_path, path, dropped_at)
		SELECT v.storage_id, v.blob_path, f.path, CAST(? AS BIGINT) FROM versions v JOIN filecache f ON f.id = v.file_id
		WHERE f.storage_id = ? AND (f.path = ? OR (f.path >= ? AND f.path < ?))`, time.Now().Unix(), sid, p, lo, hi); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM filecache WHERE storage_id = ? AND (path = ? OR (path >= ? AND path < ?))`, sid, p, lo, hi)
	return err
}

// tree is a backend subtree read ahead of a transaction, so no I/O happens while holding the lock.
type tree struct {
	info storage.Info
	kids []tree
	size int64
}

// walkChild is walk for an entry found in a listing: with skipped set, an unreadable folder is not an error.
func walkChild(ctx context.Context, be storage.Backend, cp string, i storage.Info, skipped *[]string) (tree, error) {
	k, err := walk(ctx, be, cp, i, skipped)
	if err == nil || skipped == nil || ctx.Err() != nil {
		return k, err
	}
	slog.WarnContext(ctx, "skipping unreadable folder, retrying later", "path", cp, "err", err)
	*skipped = append(*skipped, cp)
	return tree{info: i}, nil
}

// walk reads a subtree. With skipped set, a subfolder that cannot be listed (permission denied, say) is cached
// empty and its path appended to *skipped, so one unreadable folder does not fail the whole read; RetrySkipped
// reads it again later. With skipped nil, any error fails the walk.
func walk(ctx context.Context, be storage.Backend, p string, info storage.Info, skipped *[]string) (tree, error) {
	t := tree{info: info, size: info.Size}
	if !info.IsDir {
		return t, nil
	}
	t.size = 0
	list, err := be.List(ctx, p)
	if err != nil {
		return t, err
	}
	for _, i := range list {
		k, err := walkChild(ctx, be, path.Join(p, i.Name), i, skipped)
		if err != nil {
			return t, err
		}
		t.kids = append(t.kids, k)
		t.size += k.size
	}
	return t, nil
}

func insertTree(ctx context.Context, tx *db.Tx, sid, parentID int64, p string, t tree) error {
	mt := t.info.MTime.Unix()
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO filecache (storage_id, path, parent_id, name, is_dir, size, mtime, storage_mtime, etag)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		sid, p, parentID, path.Base(p), t.info.IsDir, t.size, mt, mt, newETag()).Scan(&id)
	if err != nil {
		return err
	}
	for _, k := range t.kids {
		if err := insertTree(ctx, tx, sid, id, path.Join(p, k.info.Name), k); err != nil {
			return err
		}
	}
	return nil
}

// Get returns the entry at p, discovering it from the backend if the cache doesn't know it yet.
func (s *Service) Get(ctx context.Context, sid int64, p string) (*Entry, error) {
	if internal(p) {
		return nil, ErrNotExist
	}
	e, err := row(ctx, s.DB, sid, p)
	if err != ErrNotExist {
		return e, err
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		return nil, err
	}
	info, err := be.Stat(ctx, p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	if p == "" { // root of a storage never seen before
		err = s.DB.InTx(ctx, func(tx *db.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO filecache (storage_id, path, parent_id, name, is_dir, size, mtime, storage_mtime, etag)
				VALUES (?, '', NULL, '', TRUE, 0, ?, 0, ?) ON CONFLICT DO NOTHING`, sid, info.MTime.Unix(), newETag())
			return err
		})
		if err != nil {
			return nil, err
		}
		if info.MTime.Unix() <= 0 {
			if err := s.dateFolders(ctx, sid); err != nil {
				return nil, err
			}
		}
		return row(ctx, s.DB, sid, p)
	}
	parent, err := s.Get(ctx, sid, parentOf(p))
	if err != nil {
		return nil, err
	}
	var skipped []string
	t, err := walk(ctx, be, p, info, &skipped)
	if err != nil {
		return nil, err
	}
	err = s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, sid); err != nil {
			return err
		}
		if _, err := row(ctx, tx, sid, p); err == nil {
			return nil // someone else inserted it meanwhile
		}
		if err := insertTree(ctx, tx, sid, parent.ID, p, t); err != nil {
			return err
		}
		return bump(ctx, tx, sid, parent.Path, t.size)
	})
	if err != nil {
		return nil, err
	}
	s.noteSkipped(sid, skipped)
	return row(ctx, s.DB, sid, p)
}

// unreadFolder is the storage_mtime of a folder indexed without its contents; RetrySkipped reads them and clears it.
const unreadFolder = -1

// EnsureFolder indexes one folder, and its parents, without reading what is inside: its contents are read when it is
// listed, or by RetrySkipped in the background.
func (s *Service) EnsureFolder(ctx context.Context, sid int64, p string) (*Entry, error) {
	if e, err := row(ctx, s.DB, sid, p); err == nil {
		return e, nil
	} else if p == "" {
		return s.Get(ctx, sid, "")
	}
	parent, err := s.EnsureFolder(ctx, sid, parentOf(p))
	if err != nil {
		return nil, err
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		return nil, err
	}
	info, err := be.Stat(ctx, p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir {
		return nil, ErrNotDir
	}
	err = s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, sid); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO filecache (storage_id, path, parent_id, name, is_dir, size, mtime, storage_mtime, etag)
			VALUES (?, ?, ?, ?, TRUE, 0, ?, ?, ?) ON CONFLICT DO NOTHING`, sid, p, parent.ID, path.Base(p), info.MTime.Unix(), unreadFolder, newETag())
		return err
	})
	if err != nil {
		return nil, err
	}
	return row(ctx, s.DB, sid, p)
}

func (s *Service) noteSkipped(sid int64, paths []string) {
	if len(paths) == 0 {
		return
	}
	s.skipMu.Lock()
	defer s.skipMu.Unlock()
	if s.skipped == nil {
		s.skipped = map[skipRef]bool{}
	}
	for _, p := range paths {
		s.skipped[skipRef{sid, p}] = true
	}
}

// RetrySkipped reads again the folders that were skipped as unreadable. A folder that reads now is reconciled
// (its children are indexed); one still unreadable stays queued. It also reads the folders EnsureFolder indexed
// without their contents, which the mirror and folder sizes would miss otherwise, and queues the mirror copies that
// Put could not. Called from the background janitor.
func (s *Service) RetrySkipped(ctx context.Context) {
	s.retryMirror(ctx)
	if err := s.queueUnread(ctx); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "list folders not read yet", "err", err)
	}
	s.skipMu.Lock()
	todo := make([]skipRef, 0, len(s.skipped))
	for r := range s.skipped {
		todo = append(todo, r)
	}
	s.skipMu.Unlock()
	for _, r := range todo {
		if ctx.Err() != nil {
			return
		}
		e, err := row(ctx, s.DB, r.sid, r.path)
		if errors.Is(err, ErrNotExist) { // removed meanwhile
			s.forgetSkip(r)
			continue
		}
		if err != nil {
			slog.WarnContext(ctx, "retry unreadable folder", "path", r.path, "err", err)
			continue
		}
		if err := s.reconcile(ctx, e, false); err != nil {
			continue // still unreadable
		}
		if e.StorageMTime == unreadFolder {
			if _, err := s.DB.Exec(ctx, `UPDATE filecache SET storage_mtime = mtime WHERE id = ?`, e.ID); err != nil {
				slog.WarnContext(ctx, "mark folder as read", "path", r.path, "err", err)
				continue
			}
		}
		s.forgetSkip(r)
		slog.InfoContext(ctx, "skipped folder indexed", "path", r.path)
	}
}

// queueUnread queues the folders indexed without their contents. The mark is in the database, so a restart keeps it.
func (s *Service) queueUnread(ctx context.Context) error {
	rows, err := s.DB.Query(ctx, `SELECT storage_id, path FROM filecache WHERE is_dir AND storage_mtime = ? AND `+onOpenStorage, unreadFolder)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r skipRef
		if err := rows.Scan(&r.sid, &r.path); err != nil {
			return err
		}
		s.noteSkipped(r.sid, []string{r.path})
	}
	return rows.Err()
}

func (s *Service) forgetSkip(r skipRef) {
	s.skipMu.Lock()
	defer s.skipMu.Unlock()
	delete(s.skipped, r)
}

func (s *Service) rememberMirror(id int64) {
	s.mirrorMu.Lock()
	defer s.mirrorMu.Unlock()
	if s.unmirrored == nil {
		s.unmirrored = map[int64]bool{}
	}
	s.unmirrored[id] = true
}

func (s *Service) forgetMirror(id int64) {
	s.mirrorMu.Lock()
	defer s.mirrorMu.Unlock()
	delete(s.unmirrored, id)
}

// retryMirror queues again the mirror copies that Put could not queue. The row is read by ID, so a renamed file is
// mirrored under its current path.
func (s *Service) retryMirror(ctx context.Context) {
	s.mirrorMu.Lock()
	todo := make([]int64, 0, len(s.unmirrored))
	for id := range s.unmirrored {
		todo = append(todo, id)
	}
	s.mirrorMu.Unlock()
	for _, id := range todo {
		if ctx.Err() != nil {
			return
		}
		// Taken out first: a Put that fails meanwhile adds the file again, and a success here cannot drop that.
		s.forgetMirror(id)
		e, err := s.ByID(ctx, id)
		if errors.Is(err, ErrNotExist) { // deleted for good
			continue
		}
		if err != nil {
			s.rememberMirror(id)
			slog.WarnContext(ctx, "retry mirror copy", "file_id", id, "err", err)
			continue
		}
		if internal(e.Path) { // in the trash, from where it can be restored
			s.rememberMirror(id)
			continue
		}
		if s.Mirror == nil {
			continue
		}
		if err := s.Mirror(ctx, e); err != nil {
			s.rememberMirror(id)
			slog.WarnContext(ctx, "retry mirror copy", "storage", e.StorageID, "path", e.Path, "err", err)
			continue
		}
		slog.InfoContext(ctx, "mirror copy queued", "storage", e.StorageID, "path", e.Path)
	}
}

// Children lists a folder after reconciling the cache with the backend.
func (s *Service) Children(ctx context.Context, dir *Entry) ([]*Entry, error) {
	if err := s.reconcile(ctx, dir, false); err != nil {
		return nil, err
	}
	return s.CachedChildren(ctx, dir)
}

// CachedChildren reads the last indexed listing without reconciling storage.
func (s *Service) CachedChildren(ctx context.Context, dir *Entry) ([]*Entry, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+cols+` FROM filecache WHERE parent_id = ? ORDER BY name`, dir.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Entry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Rescan reconciles every folder of a storage with its backend, so files added, changed or removed
// behind our back show up everywhere now instead of when each folder is next opened. It returns the folders read.
func (s *Service) Rescan(ctx context.Context, sid int64, progress ...func(dir string, files int)) (int, error) {
	ctx = context.WithValue(ctx, hashChangesKey{}, true) // the startup scan hashes every file whose size or mtime moved
	root, err := s.Get(ctx, sid, "")
	if err != nil {
		return 0, err
	}
	n, queue := 0, []*Entry{root}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		dir := queue[0]
		queue = queue[1:]
		kids, err := s.Children(ctx, dir)
		if err != nil {
			return n, err
		}
		n++
		found := 0
		for _, k := range kids {
			if k.IsDir {
				queue = append(queue, k)
			} else {
				found++
			}
		}
		for _, p := range progress {
			p(dir.Path, found)
		}
	}
	return n, nil
}

// CreateRoot records a new storage's root, inside the caller's transaction. Its date is when the storage was added.
func (s *Service) CreateRoot(ctx context.Context, tx *db.Tx, sid int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO filecache (storage_id, path, parent_id, name, is_dir, size, mtime, storage_mtime, etag)
		VALUES (?, '', NULL, '', TRUE, 0, ?, 0, ?)`, sid, time.Now().Unix(), newETag())
	return err
}

// dateFolders replaces missing folder dates, which object stores do not have, with the date of the storage's root:
// when the mount was added, or for an older mount when it was first read after this existed.
func (s *Service) dateFolders(ctx context.Context, sid int64) error {
	if _, err := s.DB.Exec(ctx, `UPDATE filecache SET mtime = ? WHERE storage_id = ? AND path = '' AND mtime <= 0`, time.Now().Unix(), sid); err != nil {
		return err
	}
	_, err := s.DB.Exec(ctx, `UPDATE filecache SET mtime = (SELECT r.mtime FROM filecache r WHERE r.storage_id = ? AND r.path = '')
		WHERE storage_id = ? AND is_dir AND mtime <= 0`, sid, sid)
	return err
}

// Reconcile syncs one folder's cache with its backend without listing the children back.
func (s *Service) Reconcile(ctx context.Context, dir *Entry) error {
	return s.reconcile(ctx, dir, false)
}

// reconcile applies changes made to the backend behind our back (files dropped in, edited or removed).
func (s *Service) reconcile(ctx context.Context, dir *Entry, preserveHash bool) (err error) {
	be, err := s.Backend(ctx, dir.StorageID)
	if err != nil {
		return err
	}
	list, err := be.List(ctx, dir.Path)
	if errors.Is(err, fs.ErrNotExist) {
		list = nil // folder vanished: every child is gone; the folder itself is fixed by its parent's listing
	} else if err != nil {
		return err
	}
	cached := map[string]*Entry{}
	rows, err := s.DB.Query(ctx, `SELECT `+cols+` FROM filecache WHERE parent_id = ?`, dir.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			rows.Close()
			return err
		}
		cached[e.Name] = e
	}
	rows.Close()

	var added []tree
	var changed []storage.Info
	var changedFiles []changedFile
	var skipped []string
	seen := map[string]bool{}
	undated := dir.MTime <= 0
	defer func() {
		if err == nil && undated {
			err = s.dateFolders(ctx, dir.StorageID)
		}
	}()
	isDir := map[string]bool{} // one pass over the listing, not a scan per cached child
	for _, i := range list {
		seen[i.Name] = true
		isDir[i.Name] = i.IsDir
		c := cached[i.Name]
		undated = undated || i.IsDir && i.MTime.Unix() <= 0 && (c == nil || c.MTime <= 0)
		switch {
		case c == nil || c.IsDir != i.IsDir:
			t, err := walkChild(ctx, be, path.Join(dir.Path, i.Name), i, &skipped)
			if err != nil {
				return err
			}
			added = append(added, t)
		case !i.IsDir && (c.Size != i.Size || c.StorageMTime != i.MTime.Unix()):
			changed = append(changed, i)
		}
	}
	var gone []string
	for name, c := range cached {
		if !seen[name] && !c.IsDir {
			_, err := s.recoveryGeneration(ctx, c)
			if err == nil {
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if !seen[name] || (c.IsDir != isDir[name]) {
			gone = append(gone, name)
		}
	}
	if len(added) == 0 && len(changed) == 0 && len(gone) == 0 {
		return nil
	}
	s.noteSkipped(dir.StorageID, skipped) // a failed commit leaves a stale entry, which RetrySkipped drops
	err = s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, dir.StorageID); err != nil {
			return err
		}
		var delta int64
		wrote := false
		// The listing ran before the lock: a file saved since is on disk now, and its row must stay.
		infos, missing := make([]storage.Info, len(gone)), make([]bool, len(gone))
		// Read before and after the Stats, for an operation undone while they run and for one that begins then.
		busy := s.busyPaths(dir.StorageID)
		for n, name := range gone {
			info, statErr := be.Stat(ctx, path.Join(dir.Path, name))
			if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
				return statErr
			}
			infos[n], missing[n] = info, statErr != nil
		}
		busy = append(busy, s.busyPaths(dir.StorageID)...)
		for n, name := range gone {
			p := path.Join(dir.Path, name)
			if covered(p, busy) {
				continue
			}
			// A file that became a folder, or the reverse, is a new item: its old row goes.
			if c, err := row(ctx, tx, dir.StorageID, p); err == nil && (missing[n] || c.IsDir != infos[n].IsDir) {
				delta -= c.Size
				wrote = true
				if err := deleteTree(ctx, tx, dir.StorageID, p); err != nil {
					return err
				}
			}
		}
		for _, i := range changed {
			p := path.Join(dir.Path, i.Name)
			c, err := row(ctx, tx, dir.StorageID, p)
			if err != nil || covered(p, busy) {
				continue
			}
			mt := i.MTime.Unix()
			if c.Size == i.Size && c.StorageMTime == mt { // recorded since the listing
				continue
			}
			var prev string
			if err := tx.QueryRow(ctx, `SELECT sha256 FROM filecache WHERE id = ?`, c.ID).Scan(&prev); err != nil {
				return err
			}
			sum := ""
			if preserveHash { // Integrity scans must compare against the hash from before the disk changed.
				sum = prev
			}
			etag := newETag()
			if _, err := tx.Exec(ctx, `UPDATE filecache SET size = ?, mtime = ?, storage_mtime = ?, etag = ?, checksum = '', sha256 = ? WHERE id = ?`,
				i.Size, mt, mt, etag, sum, c.ID); err != nil {
				return err
			}
			if err := forgetTiered(ctx, tx, dir.StorageID, p); err != nil {
				return err
			}
			changedFiles = append(changedFiles, changedFile{path: p, id: c.ID, etag: etag, oldSize: c.Size, oldMTime: c.StorageMTime, size: i.Size, mtime: mt, prev: prev})
			delta += i.Size - c.Size
			wrote = true
		}
		for _, t := range added {
			p := path.Join(dir.Path, t.info.Name)
			if _, err := row(ctx, tx, dir.StorageID, p); err == nil || covered(p, busy) {
				continue
			}
			if err := insertTree(ctx, tx, dir.StorageID, dir.ID, p, t); err != nil {
				return err
			}
			delta += t.size
			wrote = true
		}
		if !wrote { // a new ETag would make every client sync the folder and its parents again
			return nil
		}
		return bump(ctx, tx, dir.StorageID, dir.Path, delta)
	})
	if err != nil || len(changedFiles) == 0 || preserveHash || !hashChanges(ctx) {
		return err
	}
	s.hashChanged(ctx, be, dir.StorageID, changedFiles)
	return nil
}

// changedFile is a file whose size or mtime moved on disk during a scan.
type changedFile struct {
	path            string
	id              int64
	etag            string
	oldSize, size   int64
	oldMTime, mtime int64
	prev            string // sha256 recorded before the change, "" if none
}

type hashChangesKey struct{}

func hashChanges(ctx context.Context) bool {
	on, _ := ctx.Value(hashChangesKey{}).(bool)
	return on
}

// hashChanged records the SHA-256 of each changed file (after the transaction, so reads do not hold it) and logs it.
func (s *Service) hashChanged(ctx context.Context, be storage.Backend, sid int64, files []changedFile) {
	for _, f := range files {
		sum, err := sha256File(ctx, be, f.path)
		if err != nil {
			slog.WarnContext(ctx, "scan: hash of changed file failed", "storage", sid, "path", f.path, "err", err)
			continue
		}
		res, err := s.DB.Exec(ctx, `UPDATE filecache SET sha256 = ? WHERE id = ? AND etag = ?`, sum, f.id, f.etag)
		if err != nil {
			slog.WarnContext(ctx, "scan: store hash of changed file failed", "storage", sid, "path", f.path, "err", err)
			continue
		}
		// A save since the listing changed the ETag: these bytes are no longer the file's.
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			continue
		}
		slog.DebugContext(ctx, "scan: file changed on disk", "storage", sid, "path", f.path,
			"old_size", f.oldSize, "new_size", f.size, "old_mtime", f.oldMTime, "new_mtime", f.mtime,
			"sha256", sum, "content_same", f.prev != "" && f.prev == sum)
	}
}

func sha256File(ctx context.Context, be storage.Backend, p string) (string, error) {
	f, err := be.Open(ctx, p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx, f}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ctxReader stops a long read on cancel: a local file does not watch the context.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func (s *Service) parentDir(ctx context.Context, sid int64, p string) (*Entry, error) {
	if p == "" || internal(p) {
		return nil, ErrInvalid
	}
	parent, err := s.Get(ctx, sid, parentOf(p))
	if err != nil {
		return nil, err
	}
	if !parent.IsDir {
		return nil, ErrNotDir
	}
	return parent, nil
}

// Put writes a file. mtime 0 means now. Returns the entry and whether it was newly created. The caller must serialize
// writes to one path, as vfs does: the bytes and the index row are written in two steps.
var filesTracer = otel.Tracer("ncclone/files")

func (s *Service) Put(ctx context.Context, sid int64, p string, r io.Reader, size, mtime int64, checksum string) (*Entry, bool, error) {
	parent, err := s.parentDir(ctx, sid, p)
	if err != nil {
		return nil, false, err
	}
	old, err := s.Get(ctx, sid, p)
	if err != nil && !errors.Is(err, ErrNotExist) {
		return nil, false, err
	}
	if err == nil && old.IsDir {
		return nil, false, ErrIsDir
	}
	if mtime == 0 {
		mtime = time.Now().Unix()
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		return nil, false, err
	}
	var version *Version
	if old != nil {
		version, err = s.saveVersion(ctx, old)
		if err != nil {
			return nil, false, err
		}
	}
	var info storage.Info
	r, digest, err := hashed(r)
	if err == nil {
		info, err = be.Write(ctx, p, r, size, time.Unix(mtime, 0))
	}
	if err != nil {
		if version != nil {
			s.removeVersion(context.WithoutCancel(ctx), *version)
		}
		return nil, false, err
	}
	created := false
	_, txSpan := filesTracer.Start(ctx, "files.put.tx")
	err = s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, sid); err != nil {
			return err
		}
		old, err := row(ctx, tx, sid, p)
		var delta int64
		switch {
		case err == ErrNotExist:
			created = true
			delta = info.Size
			_, err = tx.Exec(ctx, `INSERT INTO filecache (storage_id, path, parent_id, name, is_dir, size, mtime, storage_mtime, etag, checksum, sha256)
				VALUES (?, ?, ?, ?, FALSE, ?, ?, ?, ?, ?, ?)`,
				sid, p, parent.ID, path.Base(p), info.Size, mtime, info.MTime.Unix(), newETag(), checksum, digest())
		case err == nil:
			delta = info.Size - old.Size
			_, err = tx.Exec(ctx, `UPDATE filecache SET size = ?, mtime = ?, storage_mtime = ?, etag = ?, checksum = ?, sha256 = ? WHERE id = ?`,
				info.Size, mtime, info.MTime.Unix(), newETag(), checksum, digest(), old.ID)
		}
		if err != nil {
			return err
		}
		return bump(ctx, tx, sid, parent.Path, delta)
	})
	txSpan.End()
	if err != nil {
		if version != nil {
			// The previous bytes remain recoverable even if restoring them also fails.
			if rollbackErr := be.Copy(context.WithoutCancel(ctx), version.BlobPath, p); rollbackErr != nil {
				return nil, false, errors.Join(err, fmt.Errorf("restore previous file: %w", rollbackErr))
			}
			// The old bytes are back at the path, so the version this attempt made would list a copy of the current file.
			s.removeVersion(context.WithoutCancel(ctx), *version)
		}
		return nil, false, err
	}
	e, err := row(ctx, s.DB, sid, p)
	if err == nil {
		s.changed(sid, p, false)
		if err := s.recordAccess(context.WithoutCancel(ctx), sid, p, 0); err != nil {
			slog.WarnContext(ctx, "record SLM access", "storage", sid, "path", p, "err", err)
		}
	}
	if err == nil && s.Mirror != nil {
		if mirrorErr := s.Mirror(context.WithoutCancel(ctx), e); mirrorErr != nil {
			// The upload is saved: an error would make the client send it again and add a version.
			s.rememberMirror(e.ID)
			slog.ErrorContext(ctx, "upload saved, but its mirror copy is not queued and will be retried", "storage", sid, "path", p, "err", mirrorErr)
		} else {
			s.forgetMirror(e.ID)
		}
	}
	return e, created, err
}

func (s *Service) Mkdir(ctx context.Context, sid int64, p string) (*Entry, error) {
	parent, err := s.parentDir(ctx, sid, p)
	if err != nil {
		return nil, err
	}
	if _, err := s.Get(ctx, sid, p); err == nil {
		return nil, ErrExist
	}
	be, err := s.Backend(ctx, sid)
	if err != nil {
		return nil, err
	}
	if err := be.Mkdir(ctx, p); err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	err = s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, sid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO filecache (storage_id, path, parent_id, name, is_dir, size, mtime, storage_mtime, etag)
			VALUES (?, ?, ?, ?, TRUE, 0, ?, ?, ?) ON CONFLICT DO NOTHING`, sid, p, parent.ID, path.Base(p), now, now, newETag()); err != nil {
			return err
		}
		return bump(ctx, tx, sid, parent.Path, 0)
	})
	if err != nil {
		return nil, err
	}
	return row(ctx, s.DB, sid, p)
}

func (s *Service) Delete(ctx context.Context, e *Entry) error {
	if e.Path == "" {
		return ErrInvalid
	}
	be, err := s.Backend(ctx, e.StorageID)
	if err != nil {
		return err
	}
	if err := be.Remove(ctx, e.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := tx.Lock(ctx, e.StorageID); err != nil {
			return err
		}
		cur, err := row(ctx, tx, e.StorageID, e.Path)
		if err == ErrNotExist {
			return nil
		}
		if err != nil {
			return err
		}
		if err := deleteTree(ctx, tx, e.StorageID, e.Path); err != nil {
			return err
		}
		return bump(ctx, tx, e.StorageID, parentOf(e.Path), -cur.Size)
	})
}

// Move renames within one storage, keeping file IDs (the client detects moves by file ID).
func (s *Service) Move(ctx context.Context, src *Entry, dst string, overwrite bool) (*Entry, bool, error) {
	return s.MoveTo(ctx, src, src.StorageID, dst, overwrite)
}

// Copy duplicates within one storage; the copy gets new file IDs.
func (s *Service) Copy(ctx context.Context, src *Entry, dst string, overwrite bool) (*Entry, bool, error) {
	return s.CopyTo(ctx, src, src.StorageID, dst, overwrite)
}
