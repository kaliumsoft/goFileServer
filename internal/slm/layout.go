package slm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/storage"
)

// A mirror copy keeps its source's folders and name: <prefix>/<source label>/<path>. A copy is written and checked
// under .staging and only then renamed into place; the version it replaces moves to .versions/<...>.<generation>.
const (
	stagingDir  = ".staging"
	versionsDir = ".versions"
)

// flatKey reports legacy one-folder object names under prefix.
func flatKey(key, prefix string, generation int64) bool {
	if prefix = path.Clean(prefix); prefix == "." {
		prefix = ""
	}
	if prefix == "" {
		if path.Dir(key) != "." {
			return false
		}
	} else {
		if !strings.HasPrefix(key, prefix+"/") {
			return false
		}
		key = strings.TrimPrefix(key, prefix+"/")
		if strings.Contains(key, "/") {
			return false
		}
	}
	base := path.Base(key)
	return strings.HasPrefix(base, fmt.Sprintf("slm-mirror-%d-", generation)) || strings.HasPrefix(base, fmt.Sprintf("slm-tier-%d-", generation))
}

func stagingKey(prefix string, job int64) string {
	return path.Join(prefix, stagingDir, fmt.Sprint(job))
}

func versionKey(prefix, key string, generation int64) string {
	if prefix = path.Join(prefix); prefix != "" {
		key = strings.TrimPrefix(key, prefix+"/")
	}
	return path.Join(prefix, versionsDir, fmt.Sprintf("%s.%d", key, generation))
}

// keepUnknown moves an object at final that no copy records into .versions, before a copy takes its place.
// Its name ends in no generation number, and nothing records it, so nothing ever deletes or overwrites it.
func keepUnknown(ctx context.Context, d *db.DB, dst storage.Backend, storageID int64, prefix, final, suffix string) error {
	// Raw: only what really lies at the name counts, not what the tier view shows there.
	dst = files.Raw(dst)
	info, err := dst.Stat(ctx, final)
	if errors.Is(err, fs.ErrNotExist) || err == nil && info.IsDir {
		return nil
	}
	if err != nil {
		return err
	}
	var recorded bool
	if err := d.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM slm_copies WHERE storage_id=? AND object_key=?)", storageID, final).Scan(&recorded); err != nil || recorded {
		return err
	}
	// An object store copies and removes everything below a name too, which may be recorded copies.
	if _, local := dst.(*storage.Local); !local {
		below, err := dst.List(ctx, final)
		if err != nil {
			return err
		}
		if len(below) > 0 {
			return fmt.Errorf("unknown object %q is not overwritten, and cannot be moved because other objects lie below its name", final)
		}
	}
	// final may itself be a name under .versions.
	prefix = path.Join(prefix)
	rel := final
	if prefix != "" {
		rel = strings.TrimPrefix(rel, prefix+"/")
	}
	base := path.Join(prefix, versionsDir, strings.TrimPrefix(rel, versionsDir+"/")+"."+suffix)
	to := base
	for n := 2; ; n++ {
		taken, err := exists(ctx, dst, to)
		if err != nil {
			return err
		}
		if !taken {
			break
		}
		to = fmt.Sprintf("%s-%d", base, n)
	}
	slog.InfoContext(ctx, "mirror keeps an unknown file", "destination_storage", storageID, "object", final, "kept_as", to)
	return moveObject(ctx, d, dst, final, to, func(*db.Tx) error { return nil })
}

// sourceLabels names the top folder of each source storage on a mirror: its mount, group folder or home user.
func sourceLabels(ctx context.Context, tx *db.Tx, ids []any) (map[int64]string, error) {
	labels := map[int64]string{}
	in := "(" + marks("?", len(ids)) + ")"
	for _, q := range []string{
		`SELECT storage_id, 'groups/' || name FROM group_folders WHERE storage_id IN ` + in,
		`SELECT home_storage_id, 'home/' || username FROM users WHERE home_storage_id IN ` + in,
		// Two mounts of one name (for different users) get the storage id appended.
		`SELECT m.storage_id, CASE WHEN EXISTS(SELECT 1 FROM mounts o WHERE o.mount_point=m.mount_point AND o.storage_id<>m.storage_id AND o.folder_id IS NULL)
			THEN m.mount_point || '-' || CAST(m.storage_id AS TEXT) ELSE m.mount_point END
			FROM mounts m WHERE m.folder_id IS NULL AND m.storage_id IN ` + in + ` ORDER BY m.id`,
	} {
		rows, err := tx.Query(ctx, q, ids...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var label string
			if err := rows.Scan(&id, &label); err != nil {
				return nil, err
			}
			if labels[id] == "" {
				labels[id] = label
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()
	}
	return labels, nil
}

// mkdirParents creates the folders above key; only local storage needs them.
func mkdirParents(ctx context.Context, b storage.Backend, key string) error {
	if _, local := files.Raw(b).(*storage.Local); !local || path.Dir(key) == "." {
		return nil
	}
	var dir string
	for _, part := range strings.Split(path.Dir(key), "/") {
		dir = path.Join(dir, part)
		if err := b.Mkdir(ctx, dir); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// exists reports whether something is stored at key.
func exists(ctx context.Context, b storage.Backend, key string) (bool, error) {
	_, err := b.Stat(ctx, key)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// moveMu is held exclusively to move or delete an existing mirror object. It is held shared only to put a copy where
// nothing is, or to record a file found there, together with a reservation of that name. Copying and deleting objects
// is slow, so it must not happen inside a transaction, which would block every other write on SQLite and uploads to
// the locked storage on PostgreSQL.
var moveMu sync.RWMutex

var publishing = struct {
	sync.Mutex
	names map[string]bool
}{names: map[string]bool{}}

// reserve claims an object name for one holder of the shared moveMu, until release. Names below one another conflict,
// because Remove is recursive.
func reserve(name string) (release func(), ok bool) {
	publishing.Lock()
	defer publishing.Unlock()
	// The destination is ignored on purpose: two storages may point at the same bucket and prefix.
	for other := range publishing.names {
		if other == name || strings.HasPrefix(other, name+"/") || strings.HasPrefix(name, other+"/") {
			return nil, false
		}
	}
	publishing.names[name] = true
	return func() {
		publishing.Lock()
		defer publishing.Unlock()
		delete(publishing.names, name)
	}, true
}

// moveObject moves an object and runs record in a short transaction; the caller holds moveMu (shared only for a copy
// put at a reserved name where nothing is). Except for a local
// rename, the old object goes last, so the database always names one that exists. copied checks the new object before
// that, where one was made by copying.
// shortcut: a crash before that delete leaves the old object on the mirror; sweep unrecorded objects if they add up.
func moveObject(ctx context.Context, d *db.DB, dst storage.Backend, from, to string, record func(*db.Tx) error, copied ...func() error) error {
	if err := mkdirParents(ctx, dst, to); err != nil {
		return err
	}
	_, local := files.Raw(dst).(*storage.Local)
	if local {
		if err := dst.Rename(ctx, from, to); err != nil {
			return err
		}
	} else {
		if strings.HasPrefix(to, from+"/") { // removing from would remove to with it
			return fmt.Errorf("cannot move %q into itself: %w", from, fs.ErrInvalid)
		}
		if err := dst.Copy(ctx, from, to); err != nil {
			return err
		}
		for _, check := range copied {
			if err := check(); err != nil {
				return err
			}
		}
	}
	if err := d.InTx(ctx, record); err != nil || local {
		return err
	}
	if err := dst.Remove(ctx, from); err != nil {
		slog.WarnContext(ctx, "mirror object left at its old name", "object", from, "moved_to", to, "err", err)
	}
	return nil
}

// publish moves the checked copy at written into its place. check validates the job in a transaction; record stores the
// copy under its key. checkFinal verifies what an object store made at the final name. Every step can be repeated, so a
// crash in between is finished by the retried job.
func publish(ctx context.Context, d *db.DB, job *Job, dst storage.Backend, written, prefix string, check func(tx *db.Tx, source bool) error, record func(*db.Tx, string) error, checkFinal func(string) error) error {
	// The source may have been renamed while this job copied it: take the key as it is now.
	var key string
	var older []int64
	var newer bool
	look := func() error {
		older, newer = nil, false
		return d.InTx(ctx, func(tx *db.Tx) error {
			if err := check(tx, true); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, "SELECT object_key FROM slm_jobs WHERE id=?", job.ID).Scan(&key); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT DISTINCT generation_id FROM slm_copies WHERE storage_id=? AND object_key=? AND generation_id<>?`, job.DestinationID, key, job.GenerationID)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var g int64
				if err := rows.Scan(&g); err != nil {
					return err
				}
				if g > job.GenerationID {
					newer = true
				} else {
					older = append(older, g)
				}
			}
			return rows.Err()
		})
	}
	// place moves the staged copy to final, records it, and takes it back if it is wrong or no longer wanted.
	place := func(final string) error {
		wrong := false
		err := moveObject(ctx, d, dst, written, final, func(tx *db.Tx) error {
			// The source may have changed during the move. The copy is still a true one of its version, so it is kept.
			if err := check(tx, false); err != nil {
				return err
			}
			if final != key {
				if err := repoint(ctx, tx, mirrored{generation: job.GenerationID, dst: job.DestinationID, key: key}, final); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, "UPDATE slm_jobs SET object_key=? WHERE id=?", final, job.ID); err != nil {
				return err
			}
			return record(tx, final)
		}, func() error {
			err := checkFinal(final)
			wrong = err != nil
			return err
		})
		if wrong {
			return errors.Join(err, dropWrongCopy(ctx, d, dst, job.DestinationID, final))
		}
		// The policy was paused or removed during the move: take back an object nothing names.
		if errors.Is(err, ErrStaleJob) || errors.Is(err, errTierStopped) {
			var used bool
			if qerr := d.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM slm_copies WHERE storage_id=? AND object_key=?)", job.DestinationID, final).Scan(&used); qerr != nil {
				return errors.Join(err, qerr)
			}
			if !used && !takenOver(ctx, d, job) {
				raw := files.Raw(dst) // the tier view would also drop the rows of moved files below the name
				remove := raw.Remove  // recursive, so only for local storage, where nothing can lie below a file
				if o, ok := raw.(storage.ObjectRemover); ok {
					remove = o.RemoveObject
				}
				err = errors.Join(err, remove(ctx, final))
			}
		}
		return err
	}
	// A copy to an object store where nothing is yet runs beside others of unrelated names. A local rename is fast and
	// would overwrite, so it stays exclusive.
	if _, local := files.Raw(dst).(*storage.Local); job.Action == "copy" && !local {
		done, err := func() (bool, error) {
			moveMu.RLock()
			defer moveMu.RUnlock()
			if err := look(); err != nil {
				return true, err
			}
			if newer || len(older) > 0 {
				return false, nil
			}
			release, ok := reserve(key)
			if !ok {
				return false, nil
			}
			defer release()
			// Raw, as keepUnknown looks: a moved file of the tier view is not an object at this name.
			switch info, err := files.Raw(dst).Stat(ctx, key); {
			case err == nil && !info.IsDir:
				return false, nil
			case err != nil && !errors.Is(err, fs.ErrNotExist):
				return true, err
			}
			return true, place(key)
		}()
		if done {
			return err
		}
	}
	moveMu.Lock()
	defer moveMu.Unlock()
	// Things may have changed since the look under the shared lock.
	if err := look(); err != nil {
		return err
	}
	final := key
	if newer { // a late copy of an old version never takes the place of a newer one
		final = versionKey(prefix, key, job.GenerationID)
	} else {
		for _, g := range older {
			to := versionKey(prefix, key, g)
			repointed := func(tx *db.Tx) error {
				return repoint(ctx, tx, mirrored{generation: g, dst: job.DestinationID, key: key}, to)
			}
			moved, err := exists(ctx, dst, to)
			if err != nil {
				return err
			}
			present, err := exists(ctx, dst, key)
			if err != nil {
				return err
			}
			if !moved && present {
				err = moveObject(ctx, d, dst, key, to, repointed)
			} else {
				err = d.InTx(ctx, repointed)
			}
			if err != nil {
				return err
			}
		}
	}
	if job.Action == "copy" { // tier copies publish here too
		if err := keepUnknown(ctx, d, dst, job.DestinationID, prefix, final, fmt.Sprintf("existing-%d", job.ID)); err != nil {
			return err
		}
	}
	return place(final)
}

// dropWrongCopy removes the object that failed its check at final, so that the retry does not keep it as an unknown
// file. A copy recorded there was overwritten by it: it is quarantined, and the object stays for the repair.
func dropWrongCopy(ctx context.Context, d *db.DB, dst storage.Backend, storageID int64, final string) error {
	if _, err := d.Exec(ctx, "UPDATE slm_copies SET state='quarantined', quarantine_reason='checksum mismatch', checked_at=? WHERE storage_id=? AND object_key=? AND state='verified'",
		time.Now().Unix(), storageID, final); err != nil {
		return err
	}
	var recorded bool
	if err := d.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM slm_copies WHERE storage_id=? AND object_key=?)", storageID, final).Scan(&recorded); err != nil || recorded {
		return err
	}
	dst = files.Raw(dst) // the tier view would count moved files below the name, and drop their rows on Remove
	// Remove is recursive, so it must not take objects below the name with it.
	below, err := dst.List(ctx, final)
	if err != nil || len(below) > 0 {
		return err
	}
	return dst.Remove(ctx, final)
}
