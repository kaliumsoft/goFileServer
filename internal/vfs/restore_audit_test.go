package vfs

import (
	"errors"
	"strings"
	"testing"

	"kaliumstorage/internal/files"
)

func TestRestoreNeedsShareAtOriginalPath(t *testing.T) {
	f := newFixture(t)
	f.setup()
	sh, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", Read|Delete, 0, "")
	f.must(err)
	_, err = f.s.Mkdir(f.ctx, f.a, "Y")
	f.must(err)
	_, err = f.s.CreateShare(f.ctx, f.a, "Y", "user", "bob", Read|Delete, 0, "")
	f.must(err)
	f.must(f.s.Delete(f.ctx, f.b, "X/in.txt", Conditions{}))
	items, err := f.s.TrashItems(f.ctx, f.b)
	f.must(err)
	if len(items) != 1 {
		t.Fatal(items)
	}
	f.must(f.s.DeleteShare(f.ctx, f.a, sh.ID))
	if _, err = f.s.RestoreTrash(f.ctx, f.b, items[0].ID); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("restore through unrelated share: %v", err)
	}
	if f.visible(f.a, "X/in.txt") {
		t.Fatal("unauthorized restore changed the owner's folder")
	}
	_, err = f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", Read|Delete, 0, "")
	f.must(err)
	_, err = f.s.RestoreTrash(f.ctx, f.b, items[0].ID)
	f.must(err)
}

func TestRestoresRespectQuota(t *testing.T) {
	for _, kind := range []string{"trash", "folder", "version"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			put := func(p, body string) {
				t.Helper()
				_, _, err := f.s.Put(f.ctx, f.a, p, strings.NewReader(body), int64(len(body)), 0, "", Conditions{})
				f.must(err)
			}
			old := "old"
			if kind == "folder" {
				_, err := f.s.Mkdir(f.ctx, f.a, old)
				f.must(err)
				old += "/file"
			}
			put(old, "0123456789")
			var restore func() error
			if kind == "version" {
				put(old, "x")
				_, vs, err := f.s.Versions(f.ctx, f.a, old)
				f.must(err)
				restore = func() error { return f.s.RestoreVersion(f.ctx, f.a, old, vs[0].ID) }
			} else {
				f.must(f.s.Delete(f.ctx, f.a, "old", Conditions{}))
				items, err := f.s.TrashItems(f.ctx, f.a)
				f.must(err)
				restore = func() error { _, err := f.s.RestoreTrash(f.ctx, f.a, items[0].ID); return err }
			}
			put("new", "123456789")
			quota := func(n int64) {
				_, err := f.d.Exec(f.ctx, "UPDATE users SET quota=? WHERE id=?", n, f.a.ID)
				f.must(err)
			}
			quota(10)
			if err := restore(); !errors.Is(err, ErrQuota) {
				t.Fatalf("over-quota restore: %v", err)
			}
			if kind == "version" {
				n, err := f.s.Stat(f.ctx, f.a, old)
				f.must(err)
				if n.Entry.Size != 1 {
					t.Fatal("refused restore replaced the current file")
				}
			} else if f.visible(f.a, "old") {
				t.Fatal("refused restore moved the trash")
			}
			if f.s.Held(f.a) != 0 {
				t.Fatal("refused restore leaked a reservation")
			}
			quota(19)
			// Space promised to another transfer is unavailable even though the restored bytes alone fit.
			f.s.adjust(f.a.HomeStorageID, 1)
			err := restore()
			f.s.adjust(f.a.HomeStorageID, -1)
			if !errors.Is(err, ErrQuota) {
				t.Fatalf("restore used reserved quota: %v", err)
			}
			f.must(restore())
			root, err := f.s.Files.Get(f.ctx, f.a.HomeStorageID, "")
			f.must(err)
			if root.Size != 19 || f.s.Held(f.a) != 0 {
				t.Fatalf("usage=%d held=%d", root.Size, f.s.Held(f.a))
			}
		})
	}
}
