package files

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLeftoverHome(t *testing.T) {
	ctx := context.Background()
	s, sid, owner := lifecycleService(t)
	putText(t, s, sid, "a.txt", "old")
	putText(t, s, sid, "a.txt", "new") // leaves an older version
	e := putText(t, s, sid, "gone.txt", "gone")
	if _, err := s.Trash(ctx, e, owner, "gone.txt"); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(s.DataDir, "home/test")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	list := func() []LeftoverHome {
		t.Helper()
		l, err := s.LeftoverHomes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}

	exec(`UPDATE users SET home_storage_id = ? WHERE id = ?`, sid, owner)
	if l := list(); len(l) != 0 {
		t.Fatalf("home in use listed: %+v", l)
	}
	if err := s.RemoveLeftoverHome(ctx, sid); !errors.Is(err, ErrNotLeftover) {
		t.Fatalf("removed a home in use: %v", err)
	}
	exec(`UPDATE users SET home_storage_id = NULL`)
	if l := list(); len(l) != 1 || l[0].Root != "home/test" || l[0].Files < 2 || !l[0].OnDisk || l[0].Shared {
		t.Fatalf("leftover: %+v", l)
	}

	// A mount of the same folder, its parent or a folder inside it keeps the files.
	exec(`INSERT INTO storages (id, kind, config, slm_only) VALUES (900, 'local', '{}', TRUE)`)
	for _, used := range []string{root, s.DataDir, filepath.Join(root, "sub")} {
		exec(`UPDATE storages SET config = ? WHERE id = 900`, `{"Root":"`+used+`"}`)
		if l := list(); len(l) != 1 || !l[0].Shared {
			t.Fatalf("%s: %+v", used, l)
		}
	}
	exec(`UPDATE storages SET config = ? WHERE id = 900`, `{"Root":"`+root+`2"}`)
	if l := list(); l[0].Shared {
		t.Fatalf("a folder with the same prefix counts as shared: %+v", l)
	}

	exec(`INSERT INTO file_operations (id, kind, file_id, src_storage_id, src_path, dst_storage_id, dst_path, created_at) VALUES ('x', 'move', 1, ?, 'a', ?, 'b', 1)`, sid, sid)
	if err := s.RemoveLeftoverHome(ctx, sid); err == nil {
		t.Fatal("removed a home with an unfinished operation")
	}
	if _, err := os.Stat(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM file_operations`)

	if err := s.RemoveLeftoverHome(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("folder still there: %v", err)
	}
	for _, table := range []string{"filecache", "versions", "trash"} {
		var n int
		if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM `+table+` WHERE storage_id = ?`, sid).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s: %d rows left, %v", table, n, err)
		}
	}
	if l := list(); len(l) != 0 {
		t.Fatalf("still listed: %+v", l)
	}
	// Later sweeps must not create the folder again.
	if err := s.SweepStaging(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("folder came back: %v", err)
	}
}

// Two storages can name one folder. Removing the old one must keep the files of the account that uses it now.
func TestLeftoverHomeKeepsFolderInUse(t *testing.T) {
	ctx := context.Background()
	s, sid, owner := lifecycleService(t)
	putText(t, s, sid, "a.txt", "one")
	var other int64
	if err := s.DB.QueryRow(ctx, `INSERT INTO storages (kind, config) SELECT kind, config FROM storages WHERE id = ? RETURNING id`, sid).Scan(&other); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE users SET home_storage_id = ? WHERE id = ?`, other, owner); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveLeftoverHome(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(s.DataDir, "home/test/a.txt")); err != nil || string(b) != "one" {
		t.Fatalf("file of the active account: %q, %v", b, err)
	}
}
