// Package legacy moves an install from before the rename to the current names. legacy name, removed in 1.1
//
// The internal folder of every storage is renamed from .ncc to .kaliumstorage, and every database row that names a
// path in it is rewritten. The order is: check every storage; copy the S3 objects (the old ones stay); rename the
// local folders; rewrite the rows in one transaction; delete the old S3 objects. Each step can be repeated, so an
// interrupted run is finished by the next one. meta.internal_folder records how far it got: absent (not committed),
// "cleanup" (rows rewritten, old S3 objects remain) and "done".
package legacy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/storage"
)

const (
	oldName = storage.LegacyInternal
	newName = storage.Internal

	metaKey      = "internal_folder"
	stateCleanup = "cleanup"
	stateDone    = "done"
	migrateLock  = 0x6b616c6975

	acceptEmpty = "accept-empty" // as in package files
)

// columns lists every database column that holds a storage path, with the column naming its storage.
var columns = []struct{ table, storage, path string }{
	{"filecache", "storage_id", "path"},
	{"versions", "storage_id", "blob_path"},
	{"trash", "storage_id", "blob_path"},
	{"file_operations", "src_storage_id", "src_path"},
	{"file_operations", "dst_storage_id", "dst_path"},
	{"slm_generations", "source_storage_id", "source_path"},
	{"slm_copies", "storage_id", "object_key"},
	{"slm_jobs", "destination_id", "object_key"},
	{"slm_recovery_events", "storage_id", "path"},
}

// step is where the tests interrupt a migration.
var step = func(string) error { return nil }

// Logf receives the report, one line per call.
type Logf func(format string, args ...any)

func state(ctx context.Context, d *db.DB) (string, error) {
	var v string
	err := d.QueryRow(ctx, `SELECT v FROM meta WHERE k = ?`, metaKey).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

type execer interface {
	Exec(ctx context.Context, q string, args ...any) (sql.Result, error)
}

func setState(ctx context.Context, x execer, v string) error {
	_, err := x.Exec(ctx, `INSERT INTO meta (k, v) VALUES (?, ?) ON CONFLICT (k) DO UPDATE SET v = excluded.v`, metaKey, v)
	return err
}

// Pending reports whether d, whose schema is current, still has to be migrated. A database without storages has
// nothing to move and is marked done.
func Pending(ctx context.Context, d *db.DB) (bool, error) {
	v, err := state(ctx, d)
	if err != nil || v == stateDone {
		return false, err
	}
	if v == "" {
		var any bool
		if err := d.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM storages)`).Scan(&any); err != nil {
			return false, err
		}
		if !any {
			return false, setState(ctx, d, stateDone)
		}
	}
	return true, nil
}

// Migrate does the migration if it is still pending. The caller must hold the data folder exclusively.
func Migrate(ctx context.Context, d *db.DB, dataDir string, logf Logf) error {
	run := func() error {
		if pending, err := Pending(ctx, d); err != nil || !pending {
			return err
		}
		return migrate(ctx, d, dataDir, logf)
	}
	var err error
	if d.PG { // servers on several hosts can share the database
		err = d.InTx(ctx, func(tx *db.Tx) error {
			if err := tx.Lock(ctx, migrateLock); err != nil {
				return err
			}
			return run()
		})
	} else {
		err = run()
	}
	if err != nil {
		return fmt.Errorf("rename the storage folders from %s to %s: %w", oldName, newName, err)
	}
	return nil
}

// DryRun reports what Migrate would do. It writes nothing.
func DryRun(ctx context.Context, d *db.DB, dataDir string, logf Logf) error {
	v, err := state(ctx, d)
	if err != nil {
		return err
	}
	if v == stateDone {
		logf("already migrated, nothing to do")
		return nil
	}
	p, err := makePlan(ctx, d, dataDir, v)
	if err != nil {
		return err
	}
	for _, l := range p.locations {
		logf("%s", l)
	}
	if v == "" {
		for _, c := range columns {
			counts, err := countRows(ctx, d, c.table, c.storage, c.path, oldName)
			if err != nil {
				return err
			}
			for _, id := range p.sorted(counts) {
				note := ""
				if p.excluded[id] {
					note = " (stays: the storage cannot be opened)"
				}
				logf("table %s.%s: storage %d: %d rows%s", c.table, c.path, id, counts[id], note)
			}
		}
		ops, err := detailRows(ctx, d, p.excluded)
		if err != nil {
			return err
		}
		logf("table file_operations.details: %d rows", len(ops))
	} else {
		logf("the database is already rewritten; only old S3 objects are left to delete")
	}
	return p.err()
}

type storageRow struct {
	id           int64
	kind, config string
	inUse        bool
}

// location is one folder on disk or one bucket prefix. Several storage rows can name the same one.
type location struct {
	name  string
	root  string // local folder; "" for S3
	rows  []storageRow
	inUse bool
	// What the database has there.
	blobs []string // versions and trash, without the leading internal folder
	known bool     // files outside the internal folder, or mirror copies
	refs  bool     // any row naming a path in the internal folder
	// What the storage has.
	s3       *storage.S3
	old, new tree
	// Outcome.
	problem, skip string
	missing       int // blobs that are in neither folder
}

// tree is the content of an internal folder: sizes by name relative to it, and whether it exists at all.
type tree struct {
	exists bool
	files  map[string]int64
}

func (l *location) String() string {
	var ids []string
	for _, r := range l.rows {
		ids = append(ids, strconv.FormatInt(r.id, 10))
	}
	s := fmt.Sprintf("storage %s (%s): ", strings.Join(ids, ", "), l.name)
	switch {
	case l.problem != "":
		return s + "PROBLEM: " + l.problem
	case l.skip != "":
		return s + "skipped: " + l.skip
	case !l.old.exists:
		s += "nothing to move"
	default:
		var bytes int64
		for _, n := range l.old.files {
			bytes += n
		}
		verb := "rename"
		if l.s3 != nil {
			verb = "copy, then delete"
		}
		s += fmt.Sprintf("%s %d files, %d bytes", verb, len(l.old.files), bytes)
	}
	if l.missing > 0 {
		s += fmt.Sprintf("; %d versions or trash files were already missing before", l.missing)
	}
	return s
}

type plan struct {
	locations []*location
	excluded  map[int64]bool // storages that cannot be opened; their rows stay as they are
}

func (p *plan) sorted(m map[int64]int64) []int64 {
	ids := make([]int64, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (p *plan) err() error {
	var bad []string
	for _, l := range p.locations {
		if l.problem != "" {
			bad = append(bad, l.String())
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("nothing was changed in the database; fix this and start again:\n%s", strings.Join(bad, "\n"))
}

// under is the SQL condition for a column naming dir or something in it. dir is one of the two constant names.
func under(column, dir string) string {
	return fmt.Sprintf("(%s = '%s' OR substr(%s, 1, %d) = '%s/')", column, dir, column, len(dir)+1, dir)
}

func countRows(ctx context.Context, d *db.DB, table, idColumn, path, dir string) (map[int64]int64, error) {
	rows, err := d.Query(ctx, `SELECT COALESCE(`+idColumn+`, 0), COUNT(*) FROM `+table+` WHERE `+under(path, dir)+` GROUP BY 1`)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", table, err)
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func storageRows(ctx context.Context, d *db.DB) ([]storageRow, error) {
	rows, err := d.Query(ctx, `SELECT id, kind, config,
		EXISTS(SELECT 1 FROM mounts WHERE storage_id = storages.id)
		OR EXISTS(SELECT 1 FROM users WHERE home_storage_id = storages.id)
		OR EXISTS(SELECT 1 FROM group_folders WHERE storage_id = storages.id)
		OR EXISTS(SELECT 1 FROM slm_policies WHERE storage_id = storages.id OR destination_storage_id = storages.id)
		OR EXISTS(SELECT 1 FROM slm_policy_destinations WHERE storage_id = storages.id)
		FROM storages ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storageRow
	for rows.Next() {
		var r storageRow
		if err := rows.Scan(&r.id, &r.kind, &r.config, &r.inUse); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// makePlan reads the database and every storage. It writes nothing.
func makePlan(ctx context.Context, d *db.DB, dataDir, committed string) (*plan, error) {
	srs, err := storageRows(ctx, d)
	if err != nil {
		return nil, err
	}
	p := &plan{excluded: map[int64]bool{}}
	byKey := map[string]*location{}
	byID := map[int64]*location{}
	for _, r := range srs {
		var c struct{ Root, Endpoint, Bucket, Prefix string }
		if err := json.Unmarshal([]byte(r.config), &c); err != nil {
			p.locations = append(p.locations, &location{name: r.kind, rows: []storageRow{r}, problem: "its configuration is not valid JSON"})
			continue
		}
		var key, root string
		switch {
		case r.kind == "local":
			root = filepath.Clean(storage.LocalRoot(c.Root, dataDir))
			key = root
		case c.Endpoint != "": // s3, or removed: an S3 storage whose keys were deleted
			key = "s3://" + c.Bucket + "/" + strings.Trim(c.Prefix, "/") + " @ " + c.Endpoint
		case r.kind == "removed" || r.kind == "recovered":
			p.excluded[r.id] = true
			continue
		default:
			p.locations = append(p.locations, &location{name: r.kind, rows: []storageRow{r}, problem: "unknown storage kind"})
			continue
		}
		l := byKey[key]
		if l == nil {
			l = &location{name: key, root: root}
			byKey[key] = l
			p.locations = append(p.locations, l)
		}
		l.rows = append(l.rows, r)
		l.inUse = l.inUse || r.inUse
		byID[r.id] = l
	}
	if err := p.databaseContent(ctx, d, byID); err != nil {
		return nil, err
	}
	for _, l := range byKey {
		if l.root == "" {
			l.checkS3(ctx, committed)
		} else if committed == "" {
			l.checkLocal()
		} else {
			l.skip = "local folders are already renamed"
		}
		if l.skip != "" { // not moved, so its rows keep naming the old folder
			for _, r := range l.rows {
				p.excluded[r.id] = true
			}
		}
	}
	if committed == "" {
		// Before the rename .kaliumstorage was an ordinary folder name: a user may have one.
		counts, err := countRows(ctx, d, "filecache", "storage_id", "path", newName)
		if err != nil {
			return nil, err
		}
		for _, id := range p.sorted(counts) {
			if l := byID[id]; l != nil {
				l.problem = fmt.Sprintf("the database lists files of yours in a folder named %s, which is now reserved: rename that folder with the old version first", newName)
			}
		}
	}
	return p, nil
}

func (p *plan) databaseContent(ctx context.Context, d *db.DB, byID map[int64]*location) error {
	each := func(q string, fn func(*location, string)) error {
		rows, err := d.Query(ctx, q)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var s string
			if err := rows.Scan(&id, &s); err != nil {
				return err
			}
			if l := byID[id]; l != nil {
				fn(l, s)
			}
		}
		return rows.Err()
	}
	for _, c := range columns {
		if err := each(`SELECT DISTINCT COALESCE(`+c.storage+`, 0), '' FROM `+c.table+` WHERE `+under(c.path, oldName),
			func(l *location, _ string) { l.refs = true }); err != nil {
			return err
		}
	}
	for _, table := range []string{"versions", "trash"} {
		if err := each(`SELECT storage_id, blob_path FROM `+table+` WHERE `+under("blob_path", oldName),
			func(l *location, s string) { l.blobs = append(l.blobs, strings.TrimPrefix(s, oldName+"/")) }); err != nil {
			return err
		}
	}
	return each(`SELECT DISTINCT storage_id, '' FROM filecache WHERE path <> '' AND NOT `+under("path", oldName)+`
		UNION SELECT DISTINCT storage_id, '' FROM slm_copies WHERE state = 'verified'`,
		func(l *location, _ string) { l.known = true })
}

const removedOnly = "removed S3 storage without keys"

// compareBlobs counts the versions and trash files found in neither folder, and reports whether all of them are.
func (l *location) compareBlobs() (noneThere bool) {
	there := map[string]bool{} // every file, and every folder above one: a trashed folder is a blob too
	for _, files := range []map[string]int64{l.old.files, l.new.files} {
		for name := range files {
			there[name] = true
			for i := range len(name) {
				if name[i] == '/' {
					there[name[:i]] = true
				}
			}
		}
	}
	found := 0
	for _, b := range l.blobs {
		if there[b] {
			found++
		}
	}
	l.missing = len(l.blobs) - found
	return len(l.blobs) > 0 && found == 0
}

func (l *location) accepted() bool {
	_, o := l.old.files[acceptEmpty]
	_, n := l.new.files[acceptEmpty]
	return o || n
}

// markerDir is where an admin creates accept-empty: in the old folder while there is one, as a new folder next to it
// must hold no files.
func (l *location) markerDir() string {
	if l.old.exists {
		return oldName
	}
	return newName
}

// localTree reads an internal folder on disk. Folders count only as far as they hold files, except that an empty
// trashed folder is listed too, as "name/" with size 0, so that it is not taken for a missing one.
func localTree(dir string) (tree, error) {
	t := tree{files: map[string]int64{}}
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return t, err
	}
	if !fi.IsDir() {
		return t, fmt.Errorf("%s is not a folder", dir)
	}
	t.exists = true
	err = filepath.WalkDir(dir, func(name string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if e.IsDir() {
			if strings.HasPrefix(rel, "trash/") {
				if ents, err := os.ReadDir(name); err != nil {
					return err
				} else if len(ents) == 0 {
					t.files[rel+"/"] = 0
				}
			}
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		t.files[rel] = info.Size()
		return nil
	})
	return t, err
}

func (l *location) checkLocal() {
	matters := l.refs || l.inUse && l.known
	fail := func(problem string) {
		if matters {
			l.problem = problem
		} else {
			l.skip = problem
		}
	}
	marker := filepath.Join(l.root, newName, acceptEmpty)
	entries, err := os.ReadDir(l.root)
	if errors.Is(err, fs.ErrNotExist) {
		fail("the folder does not exist. Mount its disk, or create " + marker + " to accept it as it is")
		return
	}
	if err != nil {
		matters = matters || l.inUse
		fail("cannot read the folder (is its disk mounted?): " + err.Error())
		return
	}
	if l.old, err = localTree(filepath.Join(l.root, oldName)); err == nil {
		l.new, err = localTree(filepath.Join(l.root, newName))
	}
	if err != nil {
		fail(err.Error())
		return
	}
	if len(l.old.files) > 0 && len(l.new.files) > 0 {
		fail(fmt.Sprintf("both %s and %s hold files; merge them by hand", oldName, newName))
		return
	}
	none := l.compareBlobs()
	if l.accepted() {
		return
	}
	// A bare mount point can hold the folders of an earlier start, but no files.
	empty := len(l.old.files)+len(l.new.files) == 0 && !slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		return e.Name() != oldName && e.Name() != newName
	})
	switch {
	case none:
		fail("none of the versions and trash files that the database lists is there")
	case empty && l.inUse && l.known:
		fail("it is empty, but the database lists files on it")
	case !l.old.exists && !l.new.exists && matters:
		fail(fmt.Sprintf("it has no %s folder, but the database lists files on it", oldName))
	default:
		return
	}
	if l.problem != "" {
		l.problem += ". Mount its disk, or create " + filepath.Join(l.root, l.markerDir(), acceptEmpty) + " to accept it as it is"
	}
}

func s3Tree(ctx context.Context, be *storage.S3, dir string) (tree, error) {
	objects, err := be.Objects(ctx, dir)
	if err != nil {
		return tree{}, err
	}
	t := tree{exists: len(objects) > 0, files: map[string]int64{}}
	for name, size := range objects {
		t.files[strings.TrimPrefix(name, dir+"/")] = size
	}
	return t, nil
}

func (l *location) checkS3(ctx context.Context, committed string) {
	// The keys of a storage in use are the likeliest to work.
	rows := slices.Clone(l.rows)
	slices.SortStableFunc(rows, func(a, b storageRow) int {
		switch {
		case a.inUse == b.inUse:
			return 0
		case a.inUse:
			return -1
		}
		return 1
	})
	var errs []error
	for _, r := range rows {
		if r.kind != "s3" {
			continue
		}
		be, err := storage.OpenS3(r.config)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		s3 := be.(*storage.S3)
		old, err := s3Tree(ctx, s3, oldName)
		var moved tree
		if err == nil {
			moved, err = s3Tree(ctx, s3, newName)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("storage %d: %w", r.id, err))
			continue
		}
		l.s3, l.old, l.new = s3, old, moved
		break
	}
	if l.s3 == nil {
		if len(errs) == 0 {
			l.skip = removedOnly
		} else if msg := "cannot reach the bucket: " + errors.Join(errs...).Error(); l.inUse || l.refs {
			l.problem = msg
		} else {
			l.skip = msg
		}
		return
	}
	// Before the commit nothing has used the new name, so a new folder can only be a copy that was interrupted:
	// everything in it is also in the old one, with the same size. After the commit the old objects are being deleted.
	for name, size := range l.new.files {
		want, ok := l.old.files[name]
		if ok && want == size || !l.old.exists || !ok && committed != "" {
			continue
		}
		l.problem = fmt.Sprintf("both %s and %s hold files and they differ (%s); merge them by hand", oldName, newName, name)
		return
	}
	if l.compareBlobs() && !l.accepted() {
		l.problem = fmt.Sprintf("none of the versions and trash files that the database lists is in the bucket. Check its configuration, or create the object %s/%s to accept it as it is", l.markerDir(), acceptEmpty)
	}
}

// copyS3 copies what the new folder lacks and checks that it then has every old object at its size.
func (l *location) copyS3(ctx context.Context, logf Logf) error {
	done := 0
	for name, size := range l.old.files {
		if got, ok := l.new.files[name]; ok && got == size {
			continue
		}
		if err := l.s3.CopyObject(ctx, oldName+"/"+name, newName+"/"+name, size); err != nil {
			return fmt.Errorf("%s: copy %s: %w", l.name, name, err)
		}
		if done++; done%1000 == 0 {
			logf("%s: %d of %d objects copied", l.name, done, len(l.old.files))
		}
		if err := step("copied"); err != nil {
			return err
		}
	}
	_, err := l.verifyS3(ctx)
	return err
}

// verifyS3 returns the old objects, after checking that each one is in the new folder.
func (l *location) verifyS3(ctx context.Context) ([]string, error) {
	old, err := s3Tree(ctx, l.s3, oldName)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", l.name, err)
	}
	moved, err := s3Tree(ctx, l.s3, newName)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", l.name, err)
	}
	var names []string
	for name, size := range old.files {
		if got, ok := moved.files[name]; !ok || got != size {
			return nil, fmt.Errorf("%s: %s is not copied completely", l.name, name)
		}
		names = append(names, oldName+"/"+name)
	}
	return names, nil
}

func (l *location) renameLocal() error {
	if !l.old.exists {
		return nil
	}
	from, to := filepath.Join(l.root, oldName), filepath.Join(l.root, newName)
	if l.new.exists {
		// One of the two holds no files (checked). Only empty folders are removed.
		drop := to
		if len(l.old.files) == 0 && len(l.new.files) > 0 {
			drop = from
		}
		if err := removeEmpty(drop); err != nil {
			return err
		}
		if drop == from {
			return syncDir(l.root)
		}
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	// Before the database says so: the rename must survive a power cut.
	if err := syncDir(l.root); err != nil {
		return err
	}
	got, err := localTree(to)
	if err != nil {
		return err
	}
	for name, size := range l.old.files {
		if n, ok := got.files[name]; !ok || n != size {
			return fmt.Errorf("%s: %s is missing or has another size after the rename", l.name, name)
		}
	}
	return nil
}

// removeEmpty removes a tree of folders. It fails on the first file, which it leaves alone.
func removeEmpty(dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if !e.IsDir() {
			return fmt.Errorf("%s is not empty", dir)
		}
		if err := removeEmpty(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return os.Remove(dir)
}

func syncDir(dir string) error {
	if runtime.GOOS == "windows" { // cannot fsync a folder
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func migrate(ctx context.Context, d *db.DB, dataDir string, logf Logf) error {
	committed, err := state(ctx, d)
	if err != nil {
		return err
	}
	p, err := makePlan(ctx, d, dataDir, committed)
	if err != nil {
		return err
	}
	for _, l := range p.locations {
		logf("%s", l)
	}
	if err := p.err(); err != nil {
		return err
	}
	// S3 first: copying leaves the old objects, so a failure here has changed nothing that the old version needs.
	for _, l := range p.locations {
		if l.s3 != nil {
			if err := l.copyS3(ctx, logf); err != nil {
				return err
			}
		}
	}
	if committed == "" {
		for _, l := range p.locations {
			if l.root != "" && l.skip == "" {
				if err := l.renameLocal(); err != nil {
					return err
				}
				if err := step("renamed"); err != nil {
					return err
				}
			}
		}
		if err := rewrite(ctx, d, p.excluded, logf); err != nil {
			return err
		}
		if err := step("committed"); err != nil {
			return err
		}
	}
	for _, l := range p.locations {
		if l.s3 == nil {
			continue
		}
		names, err := l.verifyS3(ctx) // listed again: two configurations can name the same bucket
		if err != nil {
			return err
		}
		if err := l.s3.DeleteObjects(ctx, names); err != nil {
			return fmt.Errorf("%s: delete the old %s objects (they are all copied): %w", l.name, oldName, err)
		}
		if err := step("deleted"); err != nil {
			return err
		}
	}
	if err := setState(ctx, d, stateDone); err != nil {
		return err
	}
	logf("storage folders renamed from %s to %s", oldName, newName)
	return nil
}

func exclude(column string, excluded map[int64]bool) string {
	if len(excluded) == 0 {
		return ""
	}
	var ids []string
	for id := range excluded {
		ids = append(ids, strconv.FormatInt(id, 10))
	}
	return fmt.Sprintf(" AND COALESCE(%s, 0) NOT IN (%s)", column, strings.Join(ids, ", "))
}

// detailRows returns the file_operations.details that change, by operation ID.
func detailRows(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (*sql.Rows, error)
}, excluded map[int64]bool) (map[string]string, error) {
	rows, err := q.Query(ctx, `SELECT id, src_storage_id, dst_storage_id, details FROM file_operations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, raw string
		var src, dst int64
		if err := rows.Scan(&id, &src, &dst, &raw); err != nil {
			return nil, err
		}
		var details map[string]any
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&details); err != nil {
			return nil, fmt.Errorf("file_operations %s: %w", id, err)
		}
		changed := false
		replace := func(m map[string]any, key string) {
			if s, ok := m[key].(string); ok && (s == oldName || strings.HasPrefix(s, oldName+"/")) {
				m[key], changed = newName+s[len(oldName):], true
			}
		}
		if !excluded[dst] {
			replace(details, "backup_path")
		}
		if old, ok := details["old"].(map[string]any); ok {
			sid := dst
			if n, ok := old["StorageID"].(json.Number); ok {
				sid, _ = n.Int64()
			}
			if !excluded[sid] {
				replace(old, "Path")
				if old["Name"] == oldName {
					old["Name"] = newName
				}
			}
		}
		if changed {
			b, err := json.Marshal(details)
			if err != nil {
				return nil, err
			}
			out[id] = string(b)
		}
	}
	return out, rows.Err()
}

// rewrite changes every row in one transaction and checks the row counts of each table.
func rewrite(ctx context.Context, d *db.DB, excluded map[int64]bool, logf Logf) error {
	return d.InTx(ctx, func(tx *db.Tx) error {
		count := func(table, where string) (n int64, err error) {
			err = tx.QueryRow(ctx, `SELECT COUNT(*) FROM `+table+` WHERE `+where).Scan(&n)
			return n, err
		}
		if _, err := tx.Exec(ctx, `UPDATE filecache SET name = '`+newName+`' WHERE path = '`+oldName+`' AND name = '`+oldName+`'`+exclude("storage_id", excluded)); err != nil {
			return err
		}
		for _, c := range columns {
			old := under(c.path, oldName) + exclude(c.storage, excluded)
			moved := under(c.path, newName) + exclude(c.storage, excluded)
			want, err := count(c.table, old)
			if err != nil {
				return err
			}
			before, err := count(c.table, moved)
			if err != nil {
				return err
			}
			res, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET %s = '%s' || substr(%s, %d) WHERE %s`, c.table, c.path, newName, c.path, len(oldName)+1, old))
			if err != nil {
				return fmt.Errorf("%s: %w", c.table, err)
			}
			changed, err := res.RowsAffected()
			if err != nil {
				return err
			}
			left, err := count(c.table, old)
			if err != nil {
				return err
			}
			after, err := count(c.table, moved)
			if err != nil {
				return err
			}
			if changed != want || left != 0 || after != before+want {
				return fmt.Errorf("%s.%s: %d rows to rewrite, %d changed, %d left", c.table, c.path, want, changed, left)
			}
			if want > 0 {
				logf("table %s.%s: %d rows", c.table, c.path, want)
			}
		}
		details, err := detailRows(ctx, tx, excluded)
		if err != nil {
			return err
		}
		for id, v := range details {
			res, err := tx.Exec(ctx, `UPDATE file_operations SET details = ? WHERE id = ?`, v, id)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return fmt.Errorf("file_operations %s: %d rows changed: %v", id, n, err)
			}
		}
		if len(details) > 0 {
			logf("table file_operations.details: %d rows", len(details))
		}
		if err := step("before commit"); err != nil {
			return err
		}
		return setState(ctx, tx, stateCleanup)
	})
}
