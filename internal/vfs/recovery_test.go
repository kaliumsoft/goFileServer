package vfs

import (
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ncclone/internal/files"
	"ncclone/internal/users"
)

func TestAdminRecovery(t *testing.T) {
	f := newFixture(t)
	admin, err := f.s.Users.Create(f.ctx, "root", "", "", "", true)
	f.must(err)
	put := func(u *users.User, p, data string) {
		_, _, err := f.s.Put(f.ctx, u, p, strings.NewReader(data), int64(len(data)), 0, "", Conditions{})
		f.must(err)
	}
	del := func(u *users.User, p string) { f.must(f.s.Delete(f.ctx, u, p, Conditions{})) }
	trash := func(space int64) []files.TrashEntry {
		items, _, _, err := f.s.AdminTrash(f.ctx, admin, space, 100, 0)
		f.must(err)
		return items
	}
	a, b := f.a.HomeStorageID, f.b.HomeStorageID

	// Refused for everyone but an admin.
	put(f.a, "one.txt", "1")
	del(f.a, "one.txt")
	id := trash(a)[0].ID
	sel := Selection{IDs: []int64{id}}
	_, _, _, e1 := f.s.AdminTrash(f.ctx, f.a, 0, 10, 0)
	_, _, e2 := f.s.AdminVersions(f.ctx, f.a, 0, 10, 0)
	_, e3 := f.s.AdminPurgeTrash(f.ctx, f.a, sel)
	_, e4 := f.s.AdminPurgeVersions(f.ctx, f.a, sel)
	_, e5 := f.s.Spaces(f.ctx, f.a)
	_, _, e6 := f.s.AdminRestoreTrash(f.ctx, f.a, id)
	for i, err := range []error{e1, e2, e3, e4, e5, e6} {
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("call %d by a non-admin: %v", i, err)
		}
	}

	// The original name is taken: the item lands beside it; admin and owner both see who did it and where.
	put(f.a, "one.txt", "new")
	sid, at, err := f.s.AdminRestoreTrash(f.ctx, admin, id)
	f.must(err)
	if sid != a || !strings.HasPrefix(at, "admin_restored-") || !strings.HasSuffix(at, "/one.txt") || !f.visible(f.a, at) || !f.visible(f.a, "one.txt") || len(trash(a)) != 0 {
		t.Fatalf("restored to %q", at)
	}
	for _, u := range []*users.User{admin, f.a} {
		feed, _, err := f.s.Activity(f.ctx, u, 1, 0, 0, "")
		f.must(err)
		if len(feed) != 1 || feed[0].Actor != "root" || feed[0].Kind != "restored" || feed[0].Path != at {
			t.Fatalf("%s: activity %+v", u.Username, feed)
		}
	}

	// Purge selected, then by age, leave other rows and spaces alone.
	for _, p := range []string{"old.txt", "new.txt", "pick.txt"} {
		put(f.a, p, "x")
		del(f.a, p)
	}
	put(f.b, "bob.txt", "x")
	del(f.b, "bob.txt")
	_, err = f.d.Exec(f.ctx, `UPDATE trash SET deleted_at = 1000 WHERE original_path IN ('old.txt', 'bob.txt')`)
	f.must(err)
	var pick int64
	for _, it := range trash(a) {
		if it.OriginalPath == "pick.txt" {
			pick = it.ID
		}
	}
	if n, err := f.s.AdminPurgeTrash(f.ctx, admin, Selection{IDs: []int64{pick}}); n != 1 || err != nil {
		t.Fatal("selected", n, err)
	}
	cutoff := time.Now().Unix() - 3600
	if _, err := f.s.AdminPurgeTrash(f.ctx, admin, Selection{Before: cutoff}); err == nil {
		t.Fatal("purge by age without a space accepted")
	}
	byAge := Selection{Space: a, Before: cutoff}
	if n, size, err := f.s.AdminTrashMatch(f.ctx, admin, byAge); n != 1 || size != 1 || err != nil {
		t.Fatal("match", n, size, err)
	}
	if n, err := f.s.AdminPurgeTrash(f.ctx, admin, byAge); n != 1 || err != nil {
		t.Fatal("older", n, err)
	}
	if got := trash(a); len(got) != 1 || got[0].OriginalPath != "new.txt" {
		t.Fatalf("alice: %+v", got)
	}
	if got := trash(b); len(got) != 1 {
		t.Fatalf("bob: %+v", got)
	}

	// Versions go, current files stay.
	for _, u := range []*users.User{f.a, f.b} {
		for _, data := range []string{"v1", "v2", "v3"} {
			put(u, "doc.txt", data)
		}
	}
	versions := func(space int64) []RecoveryVersions {
		vs, _, err := f.s.AdminVersions(f.ctx, admin, space, 10, 0)
		f.must(err)
		return vs
	}
	if vs := versions(a); len(vs) != 1 || vs[0].Versions != 2 || vs[0].Size != 4 {
		t.Fatalf("list: %+v", vs)
	}
	_, err = f.d.Exec(f.ctx, `UPDATE versions SET created_at = 1000 WHERE id IN (SELECT MIN(id) FROM versions GROUP BY file_id)`)
	f.must(err)
	if n, size, err := f.s.AdminVersionsMatch(f.ctx, admin, byAge); n != 1 || size != 2 || err != nil {
		t.Fatal("match", n, size, err)
	}
	if n, err := f.s.AdminPurgeVersions(f.ctx, admin, byAge); n != 1 || err != nil {
		t.Fatal("older", n, err)
	}
	if va, vb := versions(a), versions(b); va[0].Versions != 1 || vb[0].Versions != 2 {
		t.Fatalf("after age: %+v %+v", va, vb)
	}
	if n, err := f.s.AdminPurgeVersions(f.ctx, admin, Selection{IDs: []int64{versions(a)[0].FileID}}); n != 1 || err != nil {
		t.Fatal("selected", n, err)
	}
	if len(versions(a)) != 0 || len(versions(b)) != 1 {
		t.Fatal("wrong versions purged")
	}
	e, err := f.s.Files.Get(f.ctx, a, "doc.txt")
	f.must(err)
	r, err := f.s.Files.Open(f.ctx, a, e.Path)
	f.must(err)
	defer r.Close()
	if data, err := io.ReadAll(r); err != nil || string(data) != "v3" {
		t.Fatalf("current file: %q %v", data, err)
	}
}

// A folder whose parent is gone comes back whole, with the older versions of its files.
func TestAdminRestoreFolder(t *testing.T) {
	f := newFixture(t)
	admin, err := f.s.Users.Create(f.ctx, "root", "", "", "", true)
	f.must(err)
	f.must(f.s.AddMount(f.ctx, "Private", filepath.Join(t.TempDir(), "{username}"), "all", "", false, false))
	for _, base := range []string{"", "Private/"} {
		_, err = f.s.Mkdir(f.ctx, f.a, base+"parent")
		f.must(err)
		_, err = f.s.Mkdir(f.ctx, f.a, base+"parent/dir")
		f.must(err)
		for _, data := range []string{"v1", "v2"} {
			_, _, err = f.s.Put(f.ctx, f.a, base+"parent/dir/doc.txt", strings.NewReader(data), 2, 0, "", Conditions{})
			f.must(err)
		}
		f.must(f.s.Delete(f.ctx, f.a, base+"parent/dir", Conditions{}))
		f.must(f.s.Delete(f.ctx, f.a, base+"parent", Conditions{}))
		items, _, _, err := f.s.AdminTrash(f.ctx, admin, 0, 1, 0)
		f.must(err)
		all, err := f.s.TrashItems(f.ctx, f.a)
		f.must(err)
		var id int64
		for _, it := range all {
			if strings.HasSuffix(it.OriginalPath, "parent/dir") {
				id = it.ID
			}
		}
		if id == 0 {
			t.Fatalf("no folder in the trash: %+v %+v", items, all)
		}
		_, at, err := f.s.AdminRestoreTrash(f.ctx, admin, id)
		f.must(err)
		// In a per-user mount it lands in the user's own folder, where they can see it.
		if !strings.HasPrefix(at, base+"admin_restored-") || !strings.HasSuffix(at, "/parent/dir") {
			t.Fatalf("restored to %q", at)
		}
		n, vs, err := f.s.Versions(f.ctx, f.a, at+"/doc.txt")
		f.must(err)
		if len(vs) != 1 || n.Entry.Size != 2 {
			t.Fatalf("versions: %+v", vs)
		}
		for _, it := range all {
			if it.ID != id {
				f.must(f.s.PurgeTrash(f.ctx, f.a, it.ID))
			}
		}
	}
}
