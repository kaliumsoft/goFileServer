package legacy

// legacy name, removed in 1.1

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/storage"
	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

type fixture struct {
	t    *testing.T
	ctx  context.Context
	d    *db.DB
	dir  string
	uid  int64
	sids []int64 // the home, then the S3 mounts if a test server is configured
	log  []string
}

func (f *fixture) logf(format string, args ...any) {
	f.log = append(f.log, fmt.Sprintf(format, args...))
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	_, err := f.d.Exec(f.ctx, q, args...)
	f.must(err)
}

func (f *fixture) service() *files.Service {
	f.t.Helper()
	s, err := files.New(f.ctx, f.d, f.dir)
	f.must(err)
	f.t.Cleanup(s.Close)
	return s
}

func (f *fixture) config(sid int64) (kind, config string) {
	f.t.Helper()
	f.must(f.d.QueryRow(f.ctx, `SELECT kind, config FROM storages WHERE id = ?`, sid).Scan(&kind, &config))
	return kind, config
}

func (f *fixture) root(sid int64) string {
	_, config := f.config(sid)
	var c struct{ Root string }
	f.must(json.Unmarshal([]byte(config), &c))
	return storage.LocalRoot(c.Root, f.dir)
}

func (f *fixture) s3(sid int64) *storage.S3 {
	_, config := f.config(sid)
	be, err := storage.OpenS3(config)
	f.must(err)
	return be.(*storage.S3)
}

func put(f *fixture, s *files.Service, sid int64, p, content string) *files.Entry {
	f.t.Helper()
	e, _, err := s.Put(f.ctx, sid, p, strings.NewReader(content), int64(len(content)), 0, "")
	f.must(err)
	return e
}

// newOldInstall makes a version and two trash items on every storage with the current code, then turns the install
// back into one from before the rename.
func newOldInstall(t *testing.T) *fixture {
	f := &fixture{t: t, ctx: context.Background(), d: dbtest.Open(t), dir: t.TempDir()}
	f.must(f.d.Migrate(f.ctx))
	s := f.service()
	us := &users.Service{DB: f.d, Files: s}
	u, err := us.Create(f.ctx, "admin", "", "", "correct-horse-battery", true)
	f.must(err)
	f.uid, f.sids = u.ID, []int64{u.HomeStorageID}
	if raw := os.Getenv("KALIUMSTORAGE_TEST_S3"); raw != "" {
		var m vfs.S3Mount
		f.must(json.Unmarshal([]byte(raw), &m))
		m.Prefix = strings.Trim(m.Prefix+"/legacy-"+rand.Text(), "/")
		v := vfs.New(s, us)
		f.must(v.AddS3Mount(f.ctx, "s3", m, "all", "", false, false))
		f.must(v.AddS3Mount(f.ctx, "same-bucket-again", m, "all", "", false, false))
		rows, err := f.d.Query(f.ctx, `SELECT id FROM storages WHERE kind = 's3' ORDER BY id`)
		f.must(err)
		for rows.Next() {
			var id int64
			f.must(rows.Scan(&id))
			f.sids = append(f.sids, id)
		}
		f.must(rows.Err())
		be := f.s3(f.sids[1])
		t.Cleanup(func() {
			all, _ := be.Objects(context.Background(), "")
			var names []string
			for n := range all {
				names = append(names, n)
			}
			be.DeleteObjects(context.Background(), names)
		})
	}
	for i, sid := range f.sids {
		if i == 2 {
			continue // the second mount of the bucket shows the same files
		}
		put(f, s, sid, "a.txt", "one")
		put(f, s, sid, "a.txt", "second")
		e := put(f, s, sid, "b.txt", "bee")
		_, err := s.Trash(f.ctx, e, f.uid, "b.txt")
		f.must(err)
		_, err = s.Mkdir(f.ctx, sid, "folder")
		f.must(err)
		put(f, s, sid, "folder/c.txt", "sea")
		dir, err := s.Get(f.ctx, sid, "folder")
		f.must(err)
		_, err = s.Trash(f.ctx, dir, f.uid, "folder")
		f.must(err)
	}
	// A journalled operation names internal paths in its columns and in its details.
	f.exec(`INSERT INTO file_operations (id, kind, file_id, src_storage_id, src_path, dst_storage_id, dst_path, created_at, details)
		VALUES ('op', 'copy', 1, ?, '.ncc/trash/x', ?, '.ncc/tmp/op/new', 1, ?)`, f.sids[0], f.sids[0],
		`{"phase":"","backup_path":".ncc/versions/op-replaced","old":{"ID":9007199254740993,"StorageID":`+fmt.Sprint(f.sids[0])+`,"Path":".ncc/trash/y","Name":"y"}}`)
	s.Close()
	f.downgrade()
	return f
}

func (f *fixture) downgrade() {
	f.t.Helper()
	f.must(os.Rename(filepath.Join(f.root(f.sids[0]), newName), filepath.Join(f.root(f.sids[0]), oldName)))
	if len(f.sids) > 1 {
		be := f.s3(f.sids[1])
		objects, err := be.Objects(f.ctx, newName)
		f.must(err)
		var names []string
		for name, size := range objects {
			f.must(be.CopyObject(f.ctx, name, oldName+strings.TrimPrefix(name, newName), size))
			names = append(names, name)
		}
		f.must(be.DeleteObjects(f.ctx, names))
	}
	for _, c := range columns {
		f.exec(fmt.Sprintf(`UPDATE %s SET %s = '%s' || substr(%s, %d) WHERE %s`, c.table, c.path, oldName, c.path, len(newName)+1, under(c.path, newName)))
	}
	f.exec(`DELETE FROM meta WHERE k = ?`, metaKey)
}

// dump is every path the database holds and every file below the storages.
func (f *fixture) dump() string {
	f.t.Helper()
	var out []string
	queries := []string{`SELECT k || '=' || v FROM meta WHERE k = 'internal_folder'`, `SELECT details FROM file_operations`, `SELECT name FROM filecache`}
	for _, c := range columns {
		queries = append(queries, `SELECT '`+c.table+` ' || `+c.path+` FROM `+c.table)
	}
	for _, q := range queries {
		rows, err := f.d.Query(f.ctx, q)
		f.must(err)
		for rows.Next() {
			var s string
			f.must(rows.Scan(&s))
			out = append(out, s)
		}
		f.must(rows.Err())
	}
	f.must(filepath.WalkDir(f.dir, func(p string, e fs.DirEntry, err error) error {
		if err == nil {
			out = append(out, p)
		}
		return err
	}))
	if len(f.sids) > 1 {
		objects, err := f.s3(f.sids[1]).Objects(f.ctx, "")
		f.must(err)
		for name, size := range objects {
			out = append(out, fmt.Sprintf("s3 %s %d", name, size))
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// restores checks that nothing names the old folder any more, and that every version and trash item still restores.
func (f *fixture) restores() {
	f.t.Helper()
	if got := f.dump(); strings.Contains(got, ".ncc") {
		f.t.Fatalf("the old name is left:\n%s", got)
	} else if !strings.Contains(got, "9007199254740993") {
		f.t.Fatalf("a large number in details changed:\n%s", got)
	}
	f.exec(`DELETE FROM file_operations`)
	s := f.service()
	read := func(sid int64, p string) string {
		r, err := s.Open(f.ctx, sid, p)
		f.must(err)
		defer r.Close()
		b, err := io.ReadAll(r)
		f.must(err)
		return string(b)
	}
	items, err := s.TrashItems(f.ctx, f.uid)
	f.must(err)
	if want := 2 * min(len(f.sids), 2); len(items) != want {
		f.t.Fatalf("%d trash items, want %d", len(items), want)
	}
	for _, it := range items {
		_, err := s.RestoreTrash(f.ctx, f.uid, it.ID)
		f.must(err)
	}
	for i, sid := range f.sids {
		if i == 2 {
			continue
		}
		if got := read(sid, "b.txt") + read(sid, "folder/c.txt"); got != "beesea" {
			f.t.Fatalf("storage %d: restored %q", sid, got)
		}
		e, err := s.Get(f.ctx, sid, "a.txt")
		f.must(err)
		vs, err := s.Versions(f.ctx, e.ID)
		f.must(err)
		if len(vs) != 1 {
			f.t.Fatalf("storage %d: %d versions", sid, len(vs))
		}
		_, err = s.RestoreVersion(f.ctx, e.ID, vs[0].ID)
		f.must(err)
		if got := read(sid, "a.txt"); got != "one" {
			f.t.Fatalf("storage %d: version restored %q", sid, got)
		}
	}
}

func TestMigrate(t *testing.T) {
	f := newOldInstall(t)
	before := f.dump()
	f.must(DryRun(f.ctx, f.d, f.dir, f.logf))
	if after := f.dump(); after != before {
		t.Fatalf("dry run wrote:\n%s\n---\n%s", before, after)
	}
	report := strings.Join(f.log, "\n")
	for _, want := range []string{"rename ", "table versions.blob_path", "table trash.blob_path", "table filecache.path", "table file_operations.details: 1 rows"} {
		if !strings.Contains(report, want) {
			t.Errorf("dry run does not say %q:\n%s", want, report)
		}
	}
	if len(f.sids) > 1 && !strings.Contains(report, "copy, then delete") {
		t.Error("dry run does not report the bucket:", report)
	}
	f.must(Migrate(f.ctx, f.d, f.dir, f.logf))
	if v, err := state(f.ctx, f.d); err != nil || v != stateDone {
		t.Fatal(v, err)
	}
	after := f.dump()
	f.must(Migrate(f.ctx, f.d, f.dir, f.logf))
	if f.dump() != after {
		t.Fatal("a second run changed something")
	}
	f.restores()
}

func TestInterruptedMigrationResumes(t *testing.T) {
	defer func() { step = func(string) error { return nil } }()
	stop := errors.New("interrupted")
	for _, at := range []string{"copied", "renamed", "before commit", "committed", "deleted"} {
		t.Run(at, func(t *testing.T) {
			if os.Getenv("KALIUMSTORAGE_TEST_S3") == "" && (at == "copied" || at == "deleted") {
				t.Skip("KALIUMSTORAGE_TEST_S3 not set")
			}
			f := newOldInstall(t)
			fired := false
			step = func(name string) error {
				if name == at && !fired {
					fired = true
					return stop
				}
				return nil
			}
			if err := Migrate(f.ctx, f.d, f.dir, f.logf); !errors.Is(err, stop) {
				t.Fatal(err)
			}
			want := ""
			if at == "committed" || at == "deleted" {
				want = stateCleanup
			}
			if v, err := state(f.ctx, f.d); err != nil || v != want {
				t.Fatalf("state %q, want %q: %v", v, want, err)
			}
			if pending, err := Pending(f.ctx, f.d); err != nil || !pending {
				t.Fatal("not pending:", err)
			}
			f.must(Migrate(f.ctx, f.d, f.dir, f.logf))
			f.restores()
		})
	}
}

// refused checks that Migrate fails with want and changes neither the database nor any storage.
func (f *fixture) refused(want string) {
	f.t.Helper()
	before := f.dump()
	err := Migrate(f.ctx, f.d, f.dir, f.logf)
	if err == nil || !strings.Contains(err.Error(), want) {
		f.t.Fatalf("want %q, got %v", want, err)
	}
	if f.dump() != before {
		f.t.Fatal("a refused migration changed something")
	}
}

func TestRefusals(t *testing.T) {
	t.Run("missing folder", func(t *testing.T) {
		f := newOldInstall(t)
		root := f.root(f.sids[0])
		away := filepath.Join(t.TempDir(), "away")
		f.must(os.Rename(root, away))
		f.refused("does not exist")
		f.must(os.Rename(away, root))
		f.must(Migrate(f.ctx, f.d, f.dir, f.logf))
		f.restores()
	})
	t.Run("bare mount point", func(t *testing.T) {
		f := newOldInstall(t)
		root := f.root(f.sids[0])
		f.must(os.Rename(root, filepath.Join(t.TempDir(), "away")))
		f.must(os.MkdirAll(filepath.Join(root, oldName, "tmp"), 0o750))
		f.refused("none of the versions and trash files")
		f.must(os.MkdirAll(filepath.Join(root, newName), 0o750))
		f.must(os.WriteFile(filepath.Join(root, newName, acceptEmpty), nil, 0o600))
		f.must(Migrate(f.ctx, f.d, f.dir, f.logf))
	})
	t.Run("unreachable bucket", func(t *testing.T) {
		f := newOldInstall(t)
		var sid int64
		f.must(f.d.QueryRow(f.ctx, `INSERT INTO storages (kind, config) VALUES ('s3', ?) RETURNING id`,
			`{"Endpoint":"127.0.0.1:1","Bucket":"b","AccessKey":"a","SecretKey":"s"}`).Scan(&sid))
		f.exec(`INSERT INTO versions (file_id, storage_id, blob_path, size, mtime, created_at)
			SELECT MIN(id), ?, '.ncc/versions/gone', 1, 1, 1 FROM filecache`, sid)
		f.refused("cannot reach the bucket")
	})
	t.Run("both folders hold files", func(t *testing.T) {
		f := newOldInstall(t)
		dir := filepath.Join(f.root(f.sids[0]), newName)
		f.must(os.MkdirAll(dir, 0o750))
		f.must(os.WriteFile(filepath.Join(dir, "mine"), []byte("x"), 0o600))
		f.refused("both .ncc and .kaliumstorage hold files")
	})
	t.Run("new folder with empty folders only", func(t *testing.T) {
		f := newOldInstall(t)
		f.must(os.MkdirAll(filepath.Join(f.root(f.sids[0]), newName, "tmp"), 0o750))
		f.must(Migrate(f.ctx, f.d, f.dir, f.logf))
		f.restores()
	})
	t.Run("a user folder with the new name", func(t *testing.T) {
		f := newOldInstall(t)
		f.exec(`INSERT INTO filecache (storage_id, path, name, is_dir, size, mtime, storage_mtime, etag)
			VALUES (?, '.kaliumstorage', '.kaliumstorage', TRUE, 0, 1, 1, 'e')`, f.sids[0])
		f.refused("now reserved")
	})
	t.Run("different objects in both", func(t *testing.T) {
		if os.Getenv("KALIUMSTORAGE_TEST_S3") == "" {
			t.Skip("KALIUMSTORAGE_TEST_S3 not set")
		}
		f := newOldInstall(t)
		_, err := f.s3(f.sids[1]).Write(f.ctx, newName+"/other", strings.NewReader("x"), 1, time.Time{})
		f.must(err)
		f.refused("they differ")
	})
}

// More objects than one listing returns, so that the listing and the deletion have to page.
func TestManyObjects(t *testing.T) {
	if os.Getenv("KALIUMSTORAGE_TEST_S3") == "" {
		t.Skip("KALIUMSTORAGE_TEST_S3 not set")
	}
	f := newOldInstall(t)
	be := f.s3(f.sids[1])
	for i := range 1100 {
		_, err := be.Write(f.ctx, fmt.Sprintf("%s/tmp/many/%04d", oldName, i), strings.NewReader("x"), 1, time.Time{})
		f.must(err)
	}
	f.must(be.Mkdir(f.ctx, oldName+"/tmp/marker"))
	f.must(Migrate(f.ctx, f.d, f.dir, f.logf))
	old, err := be.Objects(f.ctx, oldName)
	f.must(err)
	moved, err := be.Objects(f.ctx, newName)
	f.must(err)
	if _, marker := moved[newName+"/tmp/marker/"]; len(old) != 0 || len(moved) < 1101 || !marker {
		t.Fatal(len(old), len(moved), marker)
	}
	f.restores()
}
