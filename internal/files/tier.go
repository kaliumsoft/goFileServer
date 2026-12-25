package files

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"ncclone/internal/db"
	"ncclone/internal/storage"
)

// tiered shows files whose bytes were moved to a tier storage (table slm_tiered) as if they were still in place.
// A file on disk wins over a row. Copies and versions of a moved file are more rows on the same object, so nothing
// here deletes a tier object: the SLM sweep does, once no row is left.
type tiered struct {
	storage.Backend
	s   *Service
	sid int64
}

// Raw returns the backend that holds the bytes, without the view of moved files.
func Raw(b storage.Backend) storage.Backend {
	if t, ok := b.(*tiered); ok {
		return t.Backend
	}
	return b
}

func isLocal(b storage.Backend) bool {
	_, ok := Raw(b).(*storage.Local)
	return ok
}

// tieredLock serializes changes to slm_tiered with the sweep of unused objects (PostgreSQL; SQLite has one writer).
const tieredLock = 0x74696572

// LockTiered takes that lock until tx ends.
func LockTiered(ctx context.Context, tx *db.Tx) error { return tx.Lock(ctx, tieredLock) }

const tieredUnder = ` storage_id = ? AND (path = ? OR (path >= ? AND path < ?))`

func (t *tiered) under(p string) []any {
	lo, hi := subtree(p)
	return []any{t.sid, p, lo, hi}
}

func (t *tiered) hasRows(ctx context.Context, p string) (bool, error) {
	var ok bool
	err := t.s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_tiered WHERE`+tieredUnder+`)`, t.under(p)...).Scan(&ok)
	return ok, err
}

func (t *tiered) Stat(ctx context.Context, p string) (storage.Info, error) {
	i, err := t.Backend.Stat(ctx, p)
	if p == "" || !errors.Is(err, fs.ErrNotExist) {
		return i, err
	}
	var size, mtime int64
	qerr := t.s.DB.QueryRow(ctx, `SELECT size, mtime FROM slm_tiered WHERE storage_id = ? AND path = ?`, t.sid, p).Scan(&size, &mtime)
	if qerr == nil {
		return storage.Info{Name: path.Base(p), Size: size, MTime: time.Unix(mtime, 0)}, nil
	}
	if !errors.Is(qerr, sql.ErrNoRows) {
		return storage.Info{}, qerr
	}
	// A folder can be left with moved files only: on S3 it then has no key of its own.
	dir, qerr := t.hasRows(ctx, p)
	if qerr != nil {
		return storage.Info{}, qerr
	}
	if dir {
		return storage.Info{Name: path.Base(p), IsDir: true, MTime: time.Unix(0, 0)}, nil
	}
	return i, err
}

func (t *tiered) List(ctx context.Context, dir string) ([]storage.Info, error) {
	out, err := t.Backend.List(ctx, dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	seen := map[string]bool{}
	if dir == "" {
		seen[storage.Internal] = true
	}
	for _, i := range out {
		seen[i.Name] = true
	}
	found := err == nil
	add := func(i storage.Info) {
		found = true
		if !seen[i.Name] {
			seen[i.Name] = true
			out = append(out, i)
		}
	}
	rows, qerr := t.s.DB.Query(ctx, `SELECT path, size, mtime FROM slm_tiered WHERE storage_id = ? AND dir = ?`, t.sid, dir)
	if qerr != nil {
		return nil, qerr
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		var size, mtime int64
		if err := rows.Scan(&p, &size, &mtime); err != nil {
			return nil, err
		}
		add(storage.Info{Name: path.Base(p), Size: size, MTime: time.Unix(mtime, 0)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	lo, hi := subtree(dir)
	dirs, qerr := t.s.DB.Query(ctx, `SELECT DISTINCT dir FROM slm_tiered WHERE storage_id = ? AND dir > ? AND dir < ?`, t.sid, lo, hi)
	if qerr != nil {
		return nil, qerr
	}
	defer dirs.Close()
	for dirs.Next() {
		var d string
		if err := dirs.Scan(&d); err != nil {
			return nil, err
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(d, lo), "/")
		add(storage.Info{Name: name, IsDir: true, MTime: time.Unix(0, 0)})
	}
	if err := dirs.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, err
	}
	return out, nil
}

// ErrTierUnavailable marks a moved file whose tier copy cannot be read now. A later recheck or a returning storage
// can clear it, so callers report it as temporary.
var ErrTierUnavailable = errors.New("tier copy unavailable")

// tierUnavailable matches ErrTierUnavailable without adding to the message.
type tierUnavailable struct{ error }

func (tierUnavailable) Is(target error) bool { return target == ErrTierUnavailable }

// Open reads a moved file from its tier storage. Its errors never match fs.ErrNotExist for a file that has a row:
// callers would read that as "the file was deleted".
func (t *tiered) Open(ctx context.Context, p string) (io.ReadSeekCloser, error) {
	f, err := t.Backend.Open(ctx, p)
	if !errors.Is(err, fs.ErrNotExist) {
		return f, err
	}
	var sid, size int64
	var key, state string
	qerr := t.s.DB.QueryRow(ctx, `SELECT c.storage_id, c.object_key, c.state, t.size FROM slm_tiered t JOIN slm_copies c ON c.id = t.copy_id
		WHERE t.storage_id = ? AND t.path = ?`, t.sid, p).Scan(&sid, &key, &state, &size)
	if errors.Is(qerr, sql.ErrNoRows) {
		return nil, err
	}
	if qerr != nil {
		return nil, qerr
	}
	if state != "verified" {
		return nil, tierUnavailable{fmt.Errorf("the tier copy of %q on storage %d is %s", p, sid, state)}
	}
	b, err := t.s.Backend(ctx, sid)
	if err == nil {
		f, err = b.Open(ctx, key)
	}
	if err != nil {
		return nil, tierUnavailable{fmt.Errorf("the tier copy of %q on storage %d is not available: %v", p, sid, err)}
	}
	n, err := f.Seek(0, io.SeekEnd)
	if err == nil && n != size {
		err = fmt.Errorf("size %d, want %d", n, size)
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, tierUnavailable{fmt.Errorf("the tier copy of %q on storage %d is not usable: %v", p, sid, err)}
	}
	return f, nil
}

// makeParent creates the folder of p on disk when it exists only through moved files.
func (t *tiered) makeParent(ctx context.Context, p string) error {
	dir := parentOf(p)
	if dir == "" || !isLocal(t) {
		return nil
	}
	if _, err := t.Backend.Stat(ctx, dir); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if ok, err := t.hasRows(ctx, dir); err != nil || !ok {
		return err
	}
	return ensureDir(ctx, t.Backend, dir)
}

func (t *tiered) Mkdir(ctx context.Context, p string) error {
	if err := t.makeParent(ctx, p); err != nil {
		return err
	}
	return t.Backend.Mkdir(ctx, p)
}

func (t *tiered) Write(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (storage.Info, error) {
	if err := t.makeParent(ctx, p); err != nil {
		return storage.Info{}, err
	}
	i, err := t.Backend.Write(ctx, p, r, size, mtime)
	if err != nil {
		return i, err
	}
	if err := t.drop(context.WithoutCancel(ctx), p); err != nil {
		// The new bytes are saved and win over the row.
		slog.WarnContext(ctx, "replaced file still has its tier entry", "storage", t.sid, "path", p, "err", err)
	}
	return i, nil
}

func (t *tiered) Remove(ctx context.Context, p string) error {
	if err := t.Backend.Remove(ctx, p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return t.drop(ctx, p)
}

// drop forgets the rows of p and everything below it. It looks first: most writes have none.
func (t *tiered) drop(ctx context.Context, p string) error {
	if ok, err := t.hasRows(ctx, p); err != nil || !ok {
		return err
	}
	return t.s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := LockTiered(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM slm_tiered WHERE`+tieredUnder, t.under(p)...)
		return err
	})
}

// missing reports whether p is absent on the backend itself.
func (t *tiered) missing(ctx context.Context, p string) (bool, error) {
	_, err := t.Backend.Stat(ctx, p)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	return false, err
}

// Rename moves the bytes, then the rows. When the rows cannot follow, the bytes go back. After a crash in between,
// settleTiered finishes the rows.
func (t *tiered) Rename(ctx context.Context, from, to string) error {
	rows, err := t.hasRows(ctx, from)
	if err != nil {
		return err
	}
	if err := t.makeParent(ctx, to); err != nil {
		return err
	}
	// With ErrSourceLeft the copy at `to` is complete: the rows follow it as after a success, even for a gone client.
	var left error
	if !rows {
		if left = t.Backend.Rename(ctx, from, to); left != nil {
			if !errors.Is(left, storage.ErrSourceLeft) {
				return left
			}
			ctx = context.WithoutCancel(ctx)
		}
		if err := t.drop(ctx, to); err != nil {
			return err
		}
		return left
	}
	virtual, err := t.missing(ctx, from)
	if err != nil {
		return err
	}
	if !virtual {
		stale, err := t.physicalUnreleased(ctx, from)
		if err != nil {
			return err
		}
		if left = t.Backend.Rename(ctx, from, to); left != nil {
			if !errors.Is(left, storage.ErrSourceLeft) {
				return left
			}
			ctx = context.WithoutCancel(ctx)
		}
		if err := t.dropRows(ctx, stale); err != nil {
			return err
		}
	}
	if err := t.moveRows(ctx, from, to); err != nil {
		if !virtual {
			if undo := t.Backend.Rename(context.WithoutCancel(ctx), to, from); undo != nil {
				// %v: an ErrSourceLeft of the undo would tell the caller that the copy at `to` is complete
				err = fmt.Errorf("%w; undo: %v", err, undo)
			}
		}
		return err
	}
	if virtual {
		return t.uncover(ctx, to)
	}
	return left
}

func (t *tiered) physicalUnreleased(ctx context.Context, p string) ([]string, error) {
	rows, err := t.s.DB.Query(ctx, `SELECT path FROM slm_tiered WHERE`+tieredUnder+` AND NOT released`, t.under(p)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var file string
		if err := rows.Scan(&file); err != nil {
			return nil, err
		}
		if gone, err := t.missing(ctx, file); err != nil {
			return nil, err
		} else if !gone {
			out = append(out, file)
		}
	}
	return out, rows.Err()
}

func (t *tiered) dropRows(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	return t.s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := LockTiered(ctx, tx); err != nil {
			return err
		}
		for _, p := range paths {
			if _, err := tx.Exec(ctx, `DELETE FROM slm_tiered WHERE storage_id = ? AND path = ? AND NOT released`, t.sid, p); err != nil {
				return err
			}
		}
		return nil
	})
}

// uncover removes a file on disk that would hide the moved file now at p.
func (t *tiered) uncover(ctx context.Context, p string) error {
	i, err := t.Backend.Stat(ctx, p)
	if errors.Is(err, fs.ErrNotExist) || err == nil && i.IsDir {
		return nil
	}
	if err != nil {
		return err
	}
	return t.Backend.Remove(ctx, p)
}

func (t *tiered) moveRows(ctx context.Context, from, to string) error {
	return t.s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := LockTiered(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM slm_tiered WHERE`+tieredUnder, t.under(to)...); err != nil {
			return err
		}
		cut := utf8.RuneCountInString(from) + 1
		lo, hi := subtree(from)
		if _, err := tx.Exec(ctx, `UPDATE slm_tiered SET path = CAST(? AS TEXT) || substr(path, CAST(? AS INTEGER)), dir = CAST(? AS TEXT) || substr(dir, CAST(? AS INTEGER))
			WHERE storage_id = ? AND path >= ? AND path < ?`, to, cut, to, cut, t.sid, lo, hi); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE slm_tiered SET path = ?, dir = ? WHERE storage_id = ? AND path = ?`, to, parentOf(to), t.sid, from)
		return err
	})
}

// Copy copies the bytes on disk and gives each moved file a second row on the same object.
func (t *tiered) Copy(ctx context.Context, from, to string) error {
	rows, err := t.hasRows(ctx, from)
	if err != nil {
		return err
	}
	if err := t.makeParent(ctx, to); err != nil {
		return err
	}
	if !rows {
		if err := t.Backend.Copy(ctx, from, to); err != nil {
			return err
		}
		return t.drop(ctx, to)
	}
	virtual, err := t.missing(ctx, from)
	if err != nil {
		return err
	}
	if !virtual {
		if err := t.Backend.Copy(ctx, from, to); err != nil {
			return err
		}
	}
	if err := t.copyRows(ctx, from, to); err != nil {
		return err
	}
	if virtual {
		return t.uncover(ctx, to)
	}
	return nil
}

func (t *tiered) copyRows(ctx context.Context, from, to string) error {
	list, err := t.s.DB.Query(ctx, `SELECT path, size, released FROM slm_tiered WHERE`+tieredUnder, t.under(from)...)
	if err != nil {
		return err
	}
	defer list.Close()
	type moved struct {
		path     string
		size     int64
		released bool
	}
	var all []moved
	for list.Next() {
		var m moved
		if err := list.Scan(&m.path, &m.size, &m.released); err != nil {
			return err
		}
		all = append(all, m)
	}
	if err := list.Err(); err != nil {
		return err
	}
	list.Close()
	keep := all[:0]
	for _, m := range all {
		if !m.released { // its bytes are normally still on disk and were copied from there
			gone, err := t.missing(ctx, m.path)
			if err != nil {
				return err
			}
			if !gone {
				continue
			}
		}
		keep = append(keep, m)
	}
	if err := t.s.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := LockTiered(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM slm_tiered WHERE`+tieredUnder, t.under(to)...); err != nil {
			return err
		}
		for _, m := range keep {
			dst := to + strings.TrimPrefix(m.path, from)
			// From the source row, not from the list above: a row that is still there keeps its object from the sweep.
			res, err := tx.Exec(ctx, `INSERT INTO slm_tiered (storage_id, path, dir, copy_id, size, mtime, released, entered_at)
				SELECT storage_id, CAST(? AS TEXT), CAST(? AS TEXT), copy_id, size, mtime, TRUE, entered_at FROM slm_tiered WHERE storage_id = ? AND path = ?`, dst, parentOf(dst), t.sid, m.path)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return errors.Join(err, fmt.Errorf("%q changed during the copy: %w", m.path, ErrInvalid))
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, m := range keep {
		storage.Report(ctx, m.size)
	}
	return nil
}

// settleTiered finishes a folder rename that a crash stopped between the bytes and the rows. A single file cannot be
// caught there: it has either bytes on disk or a row, and each moves in one step.
func (s *Service) settleTiered(ctx context.Context, o operation) error {
	if o.SrcSID != o.DstSID {
		return nil
	}
	be, err := s.Backend(ctx, o.SrcSID)
	if err != nil {
		return err
	}
	t, ok := be.(*tiered)
	if !ok {
		return nil
	}
	if o.Details.Old != nil && o.Details.BackupPath != "" {
		backup, err := t.hasRows(ctx, o.Details.BackupPath)
		if err != nil {
			return err
		}
		dst, err := t.hasRows(ctx, o.DstPath)
		if err != nil {
			return err
		}
		backupGone, err := t.missing(ctx, o.Details.BackupPath)
		if err != nil {
			return err
		}
		if !backupGone && dst && !backup {
			return t.moveRows(ctx, o.DstPath, o.Details.BackupPath)
		}
		if backupGone && backup {
			dstGone, err := t.missing(ctx, o.DstPath)
			if err != nil {
				return err
			}
			if !dstGone {
				return t.moveRows(ctx, o.Details.BackupPath, o.DstPath)
			}
		}
	}
	if o.Kind == "copy" || o.Details.Old != nil && o.Kind == "move" {
		return nil
	}
	srcGone, err := t.missing(ctx, o.SrcPath)
	if err != nil {
		return err
	}
	dstGone, err := t.missing(ctx, o.DstPath)
	if err != nil {
		return err
	}
	if !srcGone && dstGone {
		if rows, err := t.hasRows(ctx, o.DstPath); err != nil {
			return err
		} else if rows {
			return t.moveRows(ctx, o.DstPath, o.SrcPath)
		}
		return nil
	}
	if !srcGone {
		if isLocal(t) || o.Details.Fingerprint == "" { // a local rename cannot leave bytes at both paths
			return nil
		}
		return t.finishCopied(ctx, o)
	}
	i, err := t.Backend.Stat(ctx, o.DstPath)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !i.IsDir {
		return nil
	}
	if err != nil {
		return err
	}
	from, err := t.hasRows(ctx, o.SrcPath)
	if err != nil || !from {
		return err
	}
	if taken, err := t.hasRows(ctx, o.DstPath); err != nil || taken {
		return err
	}
	return t.moveRows(ctx, o.SrcPath, o.DstPath)
}

// finishCopied moves the rows when a rename copied everything and stopped while it deleted the source. A rename copies
// bytes only, so without the rows the destination looks incomplete, and recovery would treat the complete copy as partial.
func (t *tiered) finishCopied(ctx context.Context, o operation) error {
	if ok, err := t.hasRows(ctx, o.SrcPath); err != nil || !ok {
		return err
	}
	if ok, err := t.hasRows(ctx, o.DstPath); err != nil || ok {
		return err
	}
	src, err := backendTree(ctx, t, o.SrcPath)
	if err != nil || fingerprint(src) == o.Details.Fingerprint {
		return err
	}
	dst, err := backendTree(ctx, t.Backend, o.DstPath)
	if err != nil {
		return err
	}
	lo, hi := subtree(o.SrcPath)
	rows, err := t.s.DB.Query(ctx, `SELECT path, size FROM slm_tiered WHERE storage_id = ? AND path >= ? AND path < ?`, t.sid, lo, hi)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		var size int64
		if err := rows.Scan(&p, &size); err != nil {
			return err
		}
		dst.add(strings.Split(strings.TrimPrefix(p, lo), "/"), size)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if fingerprint(dst) != o.Details.Fingerprint {
		return nil
	}
	return t.moveRows(ctx, o.SrcPath, o.DstPath)
}

// add puts a moved file at names below n, as List shows it: what is on disk wins over a row.
func (n *tree) add(names []string, size int64) {
	i := slices.IndexFunc(n.kids, func(k tree) bool { return k.info.Name == names[0] })
	if i < 0 {
		i = len(n.kids)
		n.kids = append(n.kids, tree{info: storage.Info{Name: names[0], IsDir: len(names) > 1}})
		if len(names) == 1 {
			n.kids[i].size = size
			n.size += size
		}
	}
	if len(names) > 1 && n.kids[i].info.IsDir {
		before := n.kids[i].size
		n.kids[i].add(names[1:], size)
		n.size += n.kids[i].size - before
	}
}

// forgetTiered drops the row of a file that was replaced on disk by something other than this server.
func forgetTiered(ctx context.Context, tx *db.Tx, sid int64, p string) error {
	_, err := tx.Exec(ctx, `DELETE FROM slm_tiered WHERE storage_id = ? AND path = ?`, sid, p)
	return err
}

// RestoreTiered puts staged, a verified copy on the same storage, in the place of the moved file p. It holds the
// storage lock and reports whether the file has its bytes on disk now. It does nothing when p no longer refers to
// copyID: the user changed the file while it was copied.
func (s *Service) RestoreTiered(ctx context.Context, sid int64, p string, copyID int64, staged string) (done bool, err error) {
	err = s.underLock(ctx, sid, func() error {
		be, err := s.Backend(ctx, sid)
		if err != nil {
			return err
		}
		raw := Raw(be)
		var size, mtime int64
		err = s.DB.QueryRow(ctx, `SELECT size, mtime FROM slm_tiered WHERE storage_id = ? AND path = ? AND copy_id = ?`, sid, p, copyID).Scan(&size, &mtime)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		e, err := row(ctx, s.DB, sid, p)
		if err != nil && !errors.Is(err, ErrNotExist) { // versions are not in the index
			return err
		}
		i, err := raw.Stat(ctx, p)
		switch {
		case err == nil && i.IsDir:
			return fmt.Errorf("a folder has taken the place of %q: %w", p, ErrInvalid)
		case err == nil: // a file on disk wins over its row
			done, e = i.Size == size && i.MTime.Unix() == mtime, nil
		case !errors.Is(err, fs.ErrNotExist):
			return err
		default:
			if isLocal(raw) {
				if err := ensureDir(ctx, raw, parentOf(p)); err != nil {
					return err
				}
			}
			if err := raw.Rename(ctx, staged, p); err != nil {
				return err
			}
			ctx, done = context.WithoutCancel(ctx), true
			if i, err = raw.Stat(ctx, p); err != nil {
				return err
			}
		}
		return s.DB.InTx(ctx, func(tx *db.Tx) error {
			if err := tx.Lock(ctx, sid); err != nil {
				return err
			}
			if err := LockTiered(ctx, tx); err != nil {
				return err
			}
			if e != nil {
				// S3 gives the file a new time. A folder listed since the rename may already have taken that for a change.
				if _, err := tx.Exec(ctx, `UPDATE filecache SET mtime = ?, storage_mtime = ?, etag = ? WHERE id = ?`, e.MTime, i.MTime.Unix(), e.ETag, e.ID); err != nil {
					return err
				}
			}
			return forgetTiered(ctx, tx, sid, p)
		})
	})
	return done, err
}

// ReleaseTiered deletes the source bytes of a file whose tier copy is recorded. It holds the storage lock, and only
// a file on disk that still is the copied one goes. allowed decides, under the lock, whether the file may move now.
func (s *Service) ReleaseTiered(ctx context.Context, sid int64, p, etag string, allowed func() (bool, error)) error {
	return s.underLock(ctx, sid, func() error {
		be, err := s.Backend(ctx, sid)
		if err != nil {
			return err
		}
		raw := Raw(be)
		var size, mtime, dst int64
		var key string
		err = s.DB.QueryRow(ctx, `SELECT t.size, t.mtime, c.storage_id, c.object_key FROM slm_tiered t JOIN slm_copies c ON c.id = t.copy_id
			WHERE t.storage_id = ? AND t.path = ? AND NOT t.released AND c.state = 'verified'`, sid, p).Scan(&size, &mtime, &dst, &key)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		forget := func() error {
			return s.DB.InTx(ctx, func(tx *db.Tx) error {
				if err := LockTiered(ctx, tx); err != nil {
					return err
				}
				return forgetTiered(ctx, tx, sid, p)
			})
		}
		e, err := row(ctx, s.DB, sid, p)
		if err != nil && !errors.Is(err, ErrNotExist) {
			return err
		}
		i, serr := raw.Stat(ctx, p)
		switch {
		case errors.Is(serr, fs.ErrNotExist): // deleted before a crash could record it
		case serr != nil:
			return serr
		case e == nil || e.ETag != etag || i.IsDir || i.Size != size || i.MTime.Unix() != mtime:
			return forget()
		default:
			if ok, err := allowed(); err != nil || !ok {
				return err
			}
			// The source may be the last other copy: look at the object once more.
			db, err := s.Backend(ctx, dst)
			if err != nil {
				return err
			}
			if o, err := db.Stat(ctx, key); err != nil || o.Size != size {
				return fmt.Errorf("tier copy of %q is not in place (size %d, want %d): %w", p, o.Size, size, errors.Join(err, ErrInvalid))
			}
			current, err := raw.Stat(ctx, p)
			if errors.Is(err, fs.ErrNotExist) { // a concurrent delete is already safe
				break
			}
			if err != nil {
				return err
			}
			if current.IsDir || current.Size != size || current.MTime.Unix() != mtime {
				return forget()
			}
			if err := raw.Remove(ctx, p); err != nil {
				return err
			}
		}
		_, err = s.DB.Exec(context.WithoutCancel(ctx), `UPDATE slm_tiered SET released = TRUE WHERE storage_id = ? AND path = ?`, sid, p)
		return err
	})
}
