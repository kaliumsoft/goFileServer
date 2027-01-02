package vfs

import (
	"errors"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
)

func TestReservedNameMatchesCaseInsensitiveFileSystems(t *testing.T) {
	for _, p := range []string{".ncc", ".NCC", ".Ncc.", ".ncc ", "x/.NCC", ".ncc/tmp", "x/.ncc./y", ".kaliumstorage", ".KaliumStorage ", "x/.kaliumstorage/y"} {
		if validPath(p) {
			t.Errorf("validPath(%q) = true, want false", p)
		}
	}
	for _, p := range []string{".NCC/a", ".ncc.", ".ncc/x"} {
		if !hidden(p) {
			t.Errorf("hidden(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"ncc", ".nccx", "a/.ncc", ".ncc2", ".kaliumstorage2", "a/.kaliumstorage"} {
		if hidden(p) {
			t.Errorf("hidden(%q) = true, want false", p)
		}
	}
	if !validPath("ncc/.nccx") {
		t.Error("ordinary names rejected")
	}
}

// Link tokens are stored as hashes, the clear token is returned once, and old clear tokens are converted.
func TestLinkTokenStoredAsHash(t *testing.T) {
	f := newFixture(t)
	f.setup()
	sh, err := f.s.CreateShare(f.ctx, f.a, "X", "link", "", Read, 0, "")
	f.must(err)
	var stored string
	f.must(f.d.QueryRow(f.ctx, `SELECT token FROM shares WHERE id = ?`, sh.ID).Scan(&stored))
	if stored == sh.Token || stored != HashToken(sh.Token) {
		t.Fatalf("token stored in clear: %q", stored)
	}
	if got, err := f.s.LinkPublic(f.ctx, sh.Token); err != nil || got.ID != sh.ID {
		t.Fatalf("clear token no longer resolves: %v", err)
	}
	if listed, _ := f.s.MyShares(f.ctx, f.a); len(listed) != 1 || listed[0].Token != "" {
		t.Fatalf("share list exposes a token: %+v", listed)
	}
	legacy := strings.Repeat("ab", 24) // 48 hex characters: a token stored before hashing
	_, err = f.d.Exec(f.ctx, `UPDATE shares SET token = ? WHERE id = ?`, legacy, sh.ID)
	f.must(err)
	f.must(f.s.HashLegacyLinkTokens(f.ctx))
	if _, err := f.s.LinkPublic(f.ctx, legacy); err != nil {
		t.Fatalf("legacy link stopped working after conversion: %v", err)
	}
}

// A link is served only while its owner can still read the item.
func TestOwnerReachesOnlyItsOwnStorageOrGrantedRoots(t *testing.T) {
	f := newFixture(t)
	f.setup()
	sh, err := f.s.CreateShare(f.ctx, f.a, "X", "link", "", Read, 0, "")
	f.must(err)
	if !f.s.ownerReaches(f.ctx, sh) {
		t.Fatal("owner cannot reach its own file")
	}
	other := *sh
	other.StorageID = f.b.HomeStorageID
	if f.s.ownerReaches(f.ctx, &other) {
		t.Fatal("owner reaches a storage it has no grant on")
	}
}

// A share of a home folder ends when the folder moves to a place that is not the sharer's, and stands again when it is
// back. Otherwise anyone could open a group folder, where sharing is refused, to people outside the group.
func TestShareEndsWhenTheItemLeavesTheSharersHome(t *testing.T) {
	f := newFixture(t)
	g, err := f.s.Users.CreateGroup(f.ctx, "hr")
	f.must(err)
	f.must(f.s.Users.SetGroups(f.ctx, f.a.ID, []int64{g.ID})) // alice and carol; bob is outside
	f.must(f.s.Users.SetGroups(f.ctx, f.c.ID, []int64{g.ID}))
	f.must(f.s.AddGroupFolder(f.ctx, "HR", -1))
	fs, err := f.s.GroupFolders(f.ctx)
	f.must(err)
	f.must(f.s.UpdateGroupFolder(f.ctx, fs[0].ID, "HR", -1, []FolderGroup{{GroupID: g.ID, Write: true}}))
	move := func(u *users.User, from, to string) {
		t.Helper()
		_, _, err := f.s.Move(f.ctx, u, from, to, false, Conditions{})
		f.must(err)
	}

	_, err = f.s.Mkdir(f.ctx, f.a, "Contracts")
	f.must(err)
	_, err = f.s.CreateShare(f.ctx, f.a, "Contracts", "user", "bob", All, 0, "")
	f.must(err)
	link, err := f.s.CreateShare(f.ctx, f.a, "Contracts", "link", "", Read, 0, "")
	f.must(err)
	move(f.a, "Contracts", "HR/Contracts")
	_, _, err = f.s.Put(f.ctx, f.c, "HR/Contracts/salaries.txt", strings.NewReader("x"), 1, 0, "", Conditions{})
	f.must(err)
	incoming, err := f.s.IncomingShares(f.ctx, f.b)
	f.must(err)
	if f.visible(f.b, "Contracts") || f.visible(f.b, "Contracts/salaries.txt") || len(incoming) != 0 {
		t.Fatalf("bob still reaches the group folder: %+v", incoming)
	}
	if _, err := f.s.LinkPublic(f.ctx, link.Token); err == nil {
		t.Fatal("the public link still opens the group folder")
	}
	move(f.a, "HR/Contracts", "Contracts")
	if _, err := f.s.LinkPublic(f.ctx, link.Token); err != nil || !f.visible(f.b, "Contracts/salaries.txt") {
		t.Fatalf("the shares did not come back with the folder: %v", err)
	}

	// A subfolder that a recipient takes into their own home is no longer the old owner's to share.
	_, err = f.s.Mkdir(f.ctx, f.a, "Contracts/Trip")
	f.must(err)
	_, err = f.s.CreateShare(f.ctx, f.a, "Contracts/Trip", "user", "carol", Read, 0, "")
	f.must(err)
	if !f.visible(f.c, "Trip") {
		t.Fatal("carol does not see her share")
	}
	move(f.b, "Contracts/Trip", "Trip")
	if f.visible(f.c, "Trip") {
		t.Fatal("carol reads a folder in bob's home that bob never shared")
	}
}

// A re-sharer's update that waited for the lock while the owner cut their rights must not bring the old rights back.
func TestOwnersCutWinsOverAWaitingUpdate(t *testing.T) {
	f := newFixture(t)
	f.setup()
	top, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", All, 0, "")
	f.must(err)
	re, err := f.s.CreateShare(f.ctx, f.b, "X", "user", "carol", Read, 0, "")
	f.must(err)
	unlock, err := f.s.lock(f.ctx, metaLock)
	f.must(err)
	done := make(chan error, 1)
	go func() { done <- f.s.UpdateSharePermissions(f.ctx, f.b, re.ID, Read|Update) }()
	time.Sleep(200 * time.Millisecond) // bob's call has read his rights and waits
	_, err = f.d.Exec(f.ctx, `UPDATE shares SET permissions = ? WHERE id IN (?, ?)`, Read, top.ID, re.ID)
	unlock()
	f.must(err)
	if err := <-done; !errors.Is(err, ErrInvalidShare) {
		t.Fatalf("bob's update after the cut: %v", err)
	}
	if n, err := f.s.Stat(f.ctx, f.c, "X"); err != nil || n.Permissions != Read {
		t.Fatalf("carol after the cut: %+v, %v", n, err)
	}
}

// What a share recipient deletes stays with the owner: they see it, restore it, and only they delete it for good.
func TestRecipientsDeletionsStayWithTheOwner(t *testing.T) {
	f := newFixture(t)
	for _, p := range []string{"Work", "Work/Reports"} {
		_, err := f.s.Mkdir(f.ctx, f.a, p)
		f.must(err)
	}
	sh, err := f.s.CreateShare(f.ctx, f.a, "Work/Reports", "user", "bob", Read|Delete, 0, "")
	f.must(err)
	ids := map[string]int64{}
	for _, n := range []string{"a", "b", "c", "d"} {
		_, _, err := f.s.Put(f.ctx, f.a, "Work/Reports/"+n, strings.NewReader(n), 1, 0, "", Conditions{})
		f.must(err)
		f.must(f.s.Delete(f.ctx, f.b, "Reports/"+n, Conditions{}))
	}
	list := func(u *users.User, dir string, noPurge bool, want int) {
		t.Helper()
		items, err := f.s.TrashItems(f.ctx, u)
		f.must(err)
		if len(items) != want {
			t.Fatalf("%s sees %d items, want %d", u.Username, len(items), want)
		}
		for _, i := range items {
			name := i.ViewPath[len(i.ViewPath)-1:]
			if i.ViewPath != dir+name || i.NoPurge != noPurge {
				t.Fatalf("%s sees %+v", u.Username, i)
			}
			ids[name] = i.ID
		}
	}
	list(f.a, "Work/Reports/", false, 4) // each by their own path
	list(f.b, "Reports/", true, 4)

	if err := f.s.PurgeTrash(f.ctx, f.b, ids["a"]); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bob purged alice's file: %v", err)
	}
	f.must(f.s.EmptyTrash(f.ctx, f.b))
	list(f.a, "Work/Reports/", false, 4)
	if _, err := f.s.RestoreTrash(f.ctx, f.c, ids["a"]); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("a stranger restored it: %v", err)
	}
	_, err = f.s.RestoreTrash(f.ctx, f.b, ids["a"]) // bob undoes his own mistake
	f.must(err)

	f.must(f.s.DeleteShare(f.ctx, f.a, sh.ID))
	if _, err := f.s.RestoreTrash(f.ctx, f.b, ids["b"]); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("bob restored after the share ended: %v", err)
	}
	_, err = f.s.RestoreTrash(f.ctx, f.a, ids["b"])
	f.must(err)

	f.must(f.s.Users.Delete(f.ctx, f.b.ID)) // bob's account goes, alice's files do not
	list(f.a, "Work/Reports/", false, 2)
	_, err = f.s.RestoreTrash(f.ctx, f.a, ids["c"])
	f.must(err)
	f.must(f.s.EmptyTrash(f.ctx, f.a))
	list(f.a, "", false, 0)
	for n, want := range map[string]bool{"a": true, "b": true, "c": true, "d": false} {
		if f.visible(f.a, "Work/Reports/"+n) != want {
			t.Errorf("Work/Reports/%s: visible = %v", n, !want)
		}
	}
}

// An older version can hold what the owner removed before sharing the file, so opening one needs edit rights.
func TestOlderVersionsNeedEditRights(t *testing.T) {
	f := newFixture(t)
	f.setup()
	_, _, err := f.s.Put(f.ctx, f.a, "X/in.txt", strings.NewReader("clean"), 5, 0, "", Conditions{})
	f.must(err)
	n, vs, err := f.s.Versions(f.ctx, f.a, "X/in.txt")
	f.must(err)
	if len(vs) != 1 {
		t.Fatalf("alice sees %d versions of her file", len(vs))
	}
	sh, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", Read, 0, "")
	f.must(err)
	if !f.visible(f.b, "X/in.txt") {
		t.Fatal("bob cannot read the file")
	}
	open := func() error {
		r, _, err := f.s.OpenVersion(f.ctx, f.b, n.Entry.ID, vs[0].ID)
		if err == nil {
			r.Close()
		}
		return err
	}
	_, _, byPath := f.s.Versions(f.ctx, f.b, "X/in.txt")
	_, _, byID := f.s.VersionsByID(f.ctx, f.b, n.Entry.ID)
	for name, err := range map[string]error{"list by path": byPath, "list by ID": byID, "open": open()} {
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("read-only %s: %v", name, err)
		}
	}
	f.must(f.s.UpdateSharePermissions(f.ctx, f.a, sh.ID, Read|Update))
	f.must(open())
}

// A recipient with every right can take items out of a share, replace files and delete them, but the owner can get each
// of them back.
func TestRecipientsCannotEraseTheOwnersFiles(t *testing.T) {
	f := newFixture(t)
	put := func(u *users.User, p, body string) {
		t.Helper()
		_, _, err := f.s.Put(f.ctx, u, p, strings.NewReader(body), int64(len(body)), 0, "", Conditions{})
		f.must(err)
	}
	mkdir := func(u *users.User, p string) {
		t.Helper()
		_, err := f.s.Mkdir(f.ctx, u, p)
		f.must(err)
	}
	move := func(src, dst string, overwrite bool) error {
		_, _, err := f.s.Move(f.ctx, f.b, src, dst, overwrite, Conditions{})
		return err
	}
	versions := func(p string) []files.Version {
		t.Helper()
		_, vs, err := f.s.Versions(f.ctx, f.a, p)
		f.must(err)
		return vs
	}
	mkdir(f.a, "Work")
	mkdir(f.a, "Work/dir")
	put(f.a, "Work/dir/in", "in")
	put(f.a, "Work/a", "one")
	put(f.a, "Work/a", "two")
	put(f.a, "Work/b", "keep")
	_, err := f.s.CreateShare(f.ctx, f.a, "Work", "user", "bob", Read|Update|Create|Delete, 0, "")
	f.must(err)

	// Older versions.
	put(f.b, "Work/b", "")
	vs := versions("Work/b")
	if len(vs) != 1 {
		t.Fatalf("%d versions after bob's overwrite", len(vs))
	}
	if err := f.s.DeleteVersion(f.ctx, f.b, "Work/b", vs[0].ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("bob deleted a version: %v", err)
	}
	f.must(f.s.DeleteVersion(f.ctx, f.a, "Work/b", vs[0].ID))

	// Replacing a folder, or a file with a folder.
	mkdir(f.b, "empty")
	put(f.b, "file", "x")
	for _, c := range [][2]string{{"empty", "Work/dir"}, {"empty", "Work/a"}, {"file", "Work/dir"}, {"Work/a", "Work/dir"}} {
		if err := move(c[0], c[1], true); !errors.Is(err, ErrForbidden) {
			t.Fatalf("move %s onto %s: %v", c[0], c[1], err)
		}
		if _, _, err := f.s.Copy(f.ctx, f.b, c[0], c[1], true, Conditions{}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("copy %s onto %s: %v", c[0], c[1], err)
		}
	}
	f.must(move("file", "Work/b", true)) // a file over a file keeps a version
	if len(versions("Work/b")) != 1 {
		t.Fatal("replacing a file kept no version")
	}

	// Moving inside the share keeps the item, moving out leaves it in alice's trash, versions included.
	f.must(move("Work/a", "Work/a2", false))
	if items, err := f.s.TrashItems(f.ctx, f.a); err != nil || len(items) != 0 {
		t.Fatalf("a move inside the share reached the trash: %v %v", items, err)
	}
	f.must(move("Work/a2", "mine", false))
	f.must(move("Work/dir", "mydir", false))
	for _, p := range []string{"mine", "mydir"} {
		f.must(f.s.Delete(f.ctx, f.b, p, Conditions{}))
	}
	f.must(f.s.EmptyTrash(f.ctx, f.b))
	if f.visible(f.a, "Work/a2") || f.visible(f.a, "Work/dir") {
		t.Fatal("the moved items are still in the share")
	}
	items, err := f.s.TrashItems(f.ctx, f.a)
	f.must(err)
	if len(items) != 2 {
		t.Fatalf("alice's trash: %+v", items)
	}
	for _, i := range items {
		_, err := f.s.RestoreTrash(f.ctx, f.a, i.ID)
		f.must(err)
	}
	if !f.visible(f.a, "Work/dir/in") || len(versions("Work/a2")) != 1 {
		t.Fatal("alice did not get everything back")
	}
}
