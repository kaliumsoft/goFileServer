package vfs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kaliumstorage/internal/db"
	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
	"kaliumstorage/internal/users"
)

type fixture struct {
	t       *testing.T
	ctx     context.Context
	s       *Service
	d       *db.DB
	a, b, c *users.User
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	d := dbtest.Open(t)
	ctx := context.Background()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fs.Close)
	us := &users.Service{DB: d, Files: fs}
	mk := func(n string) *users.User {
		u, err := us.Create(ctx, n, "", "", "", false)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	return &fixture{t: t, ctx: ctx, s: New(fs, us), d: d, a: mk("alice"), b: mk("bob"), c: mk("carol")}
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// share inserts a share row for alice's folder "X" directly (the service API comes later).
func (f *fixture) share(kind string, recipUser, recipGroup any, perms int, expires int64) {
	f.t.Helper()
	x, err := f.s.Files.Get(f.ctx, f.a.HomeStorageID, "X")
	f.must(err)
	var token any
	if kind == "link" {
		token = "tok" + kind + time.Now().String()
	}
	_, err = f.d.Exec(f.ctx, `INSERT INTO shares (owner_id, file_id, type, recipient_user_id, recipient_group_id, token, permissions, expires_at, target_name)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'X')`, f.a.ID, x.ID, kind, recipUser, recipGroup, token, perms, expires)
	f.must(err)
}

func (f *fixture) setup() {
	_, err := f.s.Mkdir(f.ctx, f.a, "X")
	f.must(err)
	_, _, err = f.s.Put(f.ctx, f.a, "X/in.txt", strings.NewReader("hi"), 2, 0, "", Conditions{})
	f.must(err)
	_, _, err = f.s.Put(f.ctx, f.a, "secret.txt", strings.NewReader("no"), 2, 0, "", Conditions{})
	f.must(err)
}

func (f *fixture) visible(u *users.User, p string) bool {
	_, err := f.s.Stat(f.ctx, u, p)
	return err == nil
}

func TestUserShareIsScopedAndReadOnly(t *testing.T) {
	f := newFixture(t)
	f.setup()
	f.share("user", f.b.ID, nil, int(Read), 0)
	if !f.visible(f.b, "X/in.txt") {
		t.Fatal("recipient cannot see shared file")
	}
	if f.visible(f.b, "secret.txt") {
		t.Fatal("recipient reached an unshared file")
	}
	if f.visible(f.c, "X") {
		t.Fatal("non-recipient sees the share")
	}
	_, _, err := f.s.Put(f.ctx, f.b, "X/new.txt", strings.NewReader("x"), 1, 0, "", Conditions{})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("read-only share accepted a write: %v", err)
	}
}

func TestGroupShareReachesOnlyMembers(t *testing.T) {
	f := newFixture(t)
	f.setup()
	var gid int64
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO groups (name) VALUES ('team') RETURNING id`).Scan(&gid))
	_, err := f.d.Exec(f.ctx, `INSERT INTO group_members (group_id, user_id, source) VALUES (?, ?, 'local')`, gid, f.b.ID)
	f.must(err)
	f.share("group", nil, gid, int(Read), 0)
	if !f.visible(f.b, "X") || f.visible(f.c, "X") {
		t.Fatal("group share must reach the member and nobody else")
	}
}

func TestExpiredShareIsInvisible(t *testing.T) {
	f := newFixture(t)
	f.setup()
	f.share("user", f.b.ID, nil, int(Read), time.Now().Add(-time.Hour).Unix())
	if f.visible(f.b, "X") {
		t.Fatal("expired share is still mounted")
	}
}

func TestLinkShareIsNotInAnyTree(t *testing.T) {
	f := newFixture(t)
	f.setup()
	f.share("link", nil, nil, int(Read), 0)
	if f.visible(f.b, "X") || f.visible(f.c, "X") {
		t.Fatal("link share leaked into a user's tree")
	}
}

func TestMoveOntoAncestorKeepsSource(t *testing.T) {
	f := newFixture(t)
	_, err := f.s.Mkdir(f.ctx, f.a, "a")
	f.must(err)
	_, err = f.s.Mkdir(f.ctx, f.a, "a/b")
	f.must(err)
	if _, _, err = f.s.Move(f.ctx, f.a, "a/b", "a", true, Conditions{}); err == nil {
		t.Fatal("move onto an ancestor succeeded")
	}
	if !f.visible(f.a, "a/b") {
		t.Fatal("source was lost")
	}
}

// The web page deletes a folder with the ETag its listing gave.
func TestListedFolderETagAllowsDelete(t *testing.T) {
	f := newFixture(t)
	for _, p := range []string{"X", "X/Y"} {
		_, err := f.s.Mkdir(f.ctx, f.a, p)
		f.must(err)
	}
	_, list, err := f.s.Browse(f.ctx, f.a, "X")
	f.must(err)
	if len(list) != 1 {
		t.Fatalf("listed %d items, want 1", len(list))
	}
	stale := Conditions{IfMatch: `"stale"`}
	if err := f.s.Delete(f.ctx, f.a, "X/Y", stale); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("delete with a stale ETag: %v", err)
	}
	f.must(f.s.Delete(f.ctx, f.a, "X/Y", Conditions{IfMatch: `"` + list[0].Entry.ETag + `"`}))
}

func TestCreateShareRules(t *testing.T) {
	f := newFixture(t)
	f.setup()
	// bob gets read-only; he may not re-share (no SharePermission) nor grant more than he has.
	if _, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", Read, 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.CreateShare(f.ctx, f.b, "X", "user", "carol", Read, 0, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("recipient without share permission could re-share: %v", err)
	}
	if _, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "alice", Read, 0, ""); !errors.Is(err, ErrInvalidShare) {
		t.Fatal("sharing with yourself allowed")
	}
	if _, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "nobody", Read, 0, ""); !errors.Is(err, ErrInvalidShare) {
		t.Fatal("unknown recipient allowed")
	}
	if _, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "carol", Read, time.Now().Add(-time.Minute).Unix(), ""); !errors.Is(err, ErrInvalidShare) {
		t.Fatal("past expiry allowed")
	}
	if _, err := f.s.CreateShare(f.ctx, f.a, "", "link", "", Read, 0, ""); !errors.Is(err, ErrInvalidShare) {
		t.Fatal("root share allowed")
	}
	if !f.visible(f.b, "X/in.txt") {
		t.Fatal("created share not visible to recipient")
	}
}

func TestLinkShare(t *testing.T) {
	f := newFixture(t)
	f.setup()
	sh, err := f.s.CreateShare(f.ctx, f.a, "X", "link", "", All, 0, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if sh.Permissions != Read || sh.Token == "" || !sh.HasPassword {
		t.Fatalf("bad link share: %+v", sh)
	}
	if _, err := f.s.Link(f.ctx, sh.Token, ""); !errors.Is(err, ErrForbidden) {
		t.Fatal("link opened without password")
	}
	got, err := f.s.Link(f.ctx, sh.Token, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.LinkEntry(f.ctx, got, "in.txt"); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"../secret.txt", "..", "a/../../secret.txt"} {
		if _, err := f.s.LinkEntry(f.ctx, got, rel); err == nil {
			t.Fatalf("link escaped its root via %q", rel)
		}
	}
	f.must(f.s.UpdateShareExpiry(f.ctx, f.a, sh.ID, time.Now().Add(time.Hour).Unix()))
	if err := f.s.DeleteShare(f.ctx, f.b, sh.ID); !errors.Is(err, files.ErrNotExist) {
		t.Fatal("non-owner could delete a share")
	}
	f.must(f.s.DeleteShare(f.ctx, f.a, sh.ID))
	if _, err := f.s.Link(f.ctx, sh.Token, "pw"); !errors.Is(err, files.ErrNotExist) {
		t.Fatal("deleted link still resolves")
	}
}

func TestAdminMounts(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	f.must(os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hi"), 0o640))
	f.must(f.s.AddMount(f.ctx, "Team", dir, "user", "bob", true, false))
	if !f.visible(f.b, "Team/hello.txt") {
		t.Fatal("mounted file not visible to its user")
	}
	if f.visible(f.c, "Team") || f.visible(f.a, "Team") {
		t.Fatal("mount leaked to users outside its scope")
	}
	if _, _, err := f.s.Put(f.ctx, f.b, "Team/new.txt", strings.NewReader("x"), 1, 0, "", Conditions{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("read-only mount accepted a write: %v", err)
	}
	for _, bad := range []string{"", "..", ".ncc", "a/../b"} {
		if err := f.s.AddMount(f.ctx, bad, dir, "all", "", false, false); !errors.Is(err, ErrInvalidMount) {
			t.Fatalf("mount point %q accepted", bad)
		}
	}
	if err := f.s.AddMount(f.ctx, "Rel", "relative/dir", "all", "", false, false); !errors.Is(err, ErrInvalidMount) {
		t.Fatal("relative root accepted")
	}
	ms, err := f.s.Mounts(f.ctx)
	f.must(err)
	if len(ms) != 1 || ms[0].Scope != "user:bob" || !ms[0].ReadOnly {
		t.Fatalf("bad mount listing: %+v", ms)
	}
	f.must(f.s.DeleteMount(f.ctx, ms[0].ID))
	if f.visible(f.b, "Team") {
		t.Fatal("mount still visible after delete")
	}
}

func TestPerUserMount(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	f.must(f.s.AddMount(f.ctx, "Private", filepath.Join(dir, "{username}"), "all", "", false, false))
	if !f.visible(f.a, "Private") || !f.visible(f.b, "Private") {
		t.Fatal("per-user mount missing")
	}
	for _, u := range []*users.User{f.a, f.b} {
		_, _, err := f.s.Put(f.ctx, u, "Private/"+u.Username+".txt", strings.NewReader("x"), 1, 0, "", Conditions{})
		f.must(err)
	}
	if f.visible(f.b, "Private/alice.txt") {
		t.Fatal("bob sees alice's file")
	}
	ms, err := f.s.Mounts(f.ctx)
	f.must(err)
	if len(ms) != 1 || ms[0].Path != filepath.Join(dir, "{username}") {
		t.Fatalf("mount not shown as entered: %+v", ms)
	}
	// One storage at the base folder holds everyone's files.
	for _, p := range []string{"alice/alice.txt", "bob/bob.txt"} {
		if _, err := f.s.Files.Get(f.ctx, ms[0].StorageID, p); err != nil {
			t.Fatal(p, err)
		}
	}

	// The storage is shared, its trash is not.
	n, err := f.s.Stat(f.ctx, f.a, "Private/alice.txt")
	f.must(err)
	f.must(f.s.Delete(f.ctx, f.a, "Private/alice.txt", Conditions{}))
	bobs, err := f.s.TrashItems(f.ctx, f.b)
	f.must(err)
	mine, err := f.s.TrashItems(f.ctx, f.a)
	f.must(err)
	if len(bobs) != 0 || len(mine) != 1 {
		t.Fatalf("trash: bob sees %d, alice %d", len(bobs), len(mine))
	}
	if _, err := f.s.RestoreTrash(f.ctx, f.b, mine[0].ID); err == nil {
		t.Fatal("bob restored alice's file")
	}
	if err := f.s.PurgeTrash(f.ctx, f.b, mine[0].ID); err == nil {
		t.Fatal("bob purged alice's file")
	}
	if e, err := f.s.RestoreTrash(f.ctx, f.a, mine[0].ID); err != nil || e.ID != n.Entry.ID {
		t.Fatal(e, err)
	}

	// An edit applies at once and keeps the files.
	f.must(f.s.UpdateMount(f.ctx, ms[0].ID, "Mine", ms[0].Path, "user", "alice", true, false))
	if !f.visible(f.a, "Mine/alice.txt") || f.visible(f.a, "Private") || f.visible(f.b, "Mine") {
		t.Fatal("update not applied")
	}
	if after, _ := f.s.Mounts(f.ctx); after[0].StorageID != ms[0].StorageID {
		t.Fatal("edit replaced the storage")
	}
	if err := f.s.UpdateMount(f.ctx, ms[0].ID, "Mine", ms[0].Path, "all", "", false, true); !errors.Is(err, ErrInvalidMount) {
		t.Fatalf("SLM-only per-user mount accepted: %v", err)
	}
	if err := f.s.AddMount(f.ctx, "Disk", "/{username}", "all", "", false, false); !errors.Is(err, ErrInvalidMount) {
		t.Fatalf("whole disk as storage accepted: %v", err)
	}
}

func TestAddS3MountValidation(t *testing.T) {
	f := newFixture(t)
	for _, bad := range []S3Mount{{}, {Endpoint: "https://s3.example.com", Bucket: "b"}, {Endpoint: "s3.example.com"}, {Endpoint: "a b", Bucket: "b"}} {
		if err := f.s.AddS3Mount(f.ctx, "Cloud", bad, "all", "", false, false); !errors.Is(err, ErrInvalidMount) {
			t.Fatalf("accepted %+v", bad)
		}
	}
	f.must(f.s.AddS3Mount(f.ctx, "Cloud", S3Mount{Endpoint: "minio.lan:9000", Bucket: "b", Prefix: "x", SecretKey: "topsecret"}, "all", "", true, false))
	ms, err := f.s.Mounts(f.ctx)
	f.must(err)
	if len(ms) != 1 || ms[0].Kind != "s3" || strings.Contains(ms[0].Where, "topsecret") || !strings.Contains(ms[0].Where, "s3://b/x") {
		t.Fatalf("bad listing: %+v", ms)
	}
}

func TestShareCannotShadowOwnFolder(t *testing.T) {
	f := newFixture(t)
	f.setup()
	if _, err := f.s.Mkdir(f.ctx, f.b, "X"); err != nil { // bob already owns a folder named like alice's shared "X"
		t.Fatal(err)
	}
	if _, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", All, 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.Put(f.ctx, f.b, "X/mine.txt", strings.NewReader("m"), 1, 0, "", Conditions{}); err != nil {
		t.Fatal(err)
	}
	if f.visible(f.a, "X/mine.txt") {
		t.Fatal("bob's own write landed in alice's shared folder: share shadowed his folder")
	}
	if !f.visible(f.b, "X (2)/in.txt") {
		t.Fatal("share not mounted under a free name")
	}
}

func TestPutRefusedBeforeSpooling(t *testing.T) {
	f := newFixture(t)
	f.setup()
	if _, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", Read, 0, ""); err != nil {
		t.Fatal(err)
	}
	big := strings.NewReader(strings.Repeat("x", 1<<20))
	// bob has read-only access to X: the body must not even be consumed.
	if _, _, err := f.s.Put(f.ctx, f.b, "X/big.bin", big, -1, 0, "", Conditions{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("got %v", err)
	}
	if big.Len() != 1<<20 {
		t.Fatalf("body was read (%d bytes left) before the permission check", big.Len())
	}
}

func TestLinkStopsWhenOwnerDisabled(t *testing.T) {
	f := newFixture(t)
	f.setup()
	sh, err := f.s.CreateShare(f.ctx, f.a, "X", "link", "", Read, 0, "")
	f.must(err)
	if _, err := f.s.LinkPublic(f.ctx, sh.Token); err != nil {
		t.Fatal(err)
	}
	f.must(f.s.Users.Update(f.ctx, f.a.ID, "", "", false, true, -1))
	if _, err := f.s.LinkPublic(f.ctx, sh.Token); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("link of a disabled owner still served: %v", err)
	}
}

func TestUpdateMountPath(t *testing.T) {
	f := newFixture(t)
	oldDir, newDir := t.TempDir(), t.TempDir()
	f.must(os.WriteFile(filepath.Join(oldDir, "old.txt"), []byte("1"), 0o640))
	f.must(os.WriteFile(filepath.Join(newDir, "new.txt"), []byte("2"), 0o640))
	f.must(f.s.AddMount(f.ctx, "Team", oldDir, "all", "", false, false))
	if !f.visible(f.b, "Team/old.txt") { // warms the cached backend and filecache
		t.Fatal("old path not served")
	}
	ms, _ := f.s.Mounts(f.ctx)
	f.must(f.s.UpdateMount(f.ctx, ms[0].ID, "Team", newDir, "all", "", false, false))
	if !f.visible(f.b, "Team/new.txt") || f.visible(f.b, "Team/old.txt") {
		t.Fatal("mount still serves the old path")
	}
	if err := f.s.UpdateMount(f.ctx, ms[0].ID, "Team", "relative", "all", "", false, false); !errors.Is(err, ErrInvalidMount) {
		t.Fatalf("relative path: %v", err)
	}
	if err := f.s.UpdateMount(f.ctx, 9999, "X", newDir, "all", "", false, false); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("unknown mount: %v", err)
	}
	// S3: the prefix changes, the endpoint and keys stay.
	f.must(f.s.AddS3Mount(f.ctx, "Bucket", S3Mount{Endpoint: "minio.lan:9000", Bucket: "b", Prefix: "a", AccessKey: "ak", SecretKey: "sk"}, "all", "", false, false))
	ms, _ = f.s.Mounts(f.ctx)
	var s3 Mount
	for _, m := range ms {
		if m.Kind == "s3" {
			s3 = m
		}
	}
	f.must(f.s.UpdateMount(f.ctx, s3.ID, "Bucket", "/x/y/", "all", "", false, false))
	var raw string
	ms, _ = f.s.Mounts(f.ctx)
	for _, m := range ms {
		if m.Kind == "s3" {
			s3 = m // the edit gave the mount a new storage row
		}
	}
	f.must(f.d.QueryRow(f.ctx, `SELECT config FROM storages WHERE id = ?`, s3.StorageID).Scan(&raw))
	for _, want := range []string{`"Prefix":"x/y"`, `"SecretKey":"sk"`, `"Endpoint":"minio.lan:9000"`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("s3 config after edit lacks %s: %s", want, raw)
		}
	}
}

func TestRescanMount(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	f.must(os.MkdirAll(filepath.Join(dir, "a", "b"), 0o750))
	f.must(f.s.AddMount(f.ctx, "Team", dir, "all", "", false, false))
	if !f.visible(f.b, "Team/a/b") { // fills the cache
		t.Fatal("mount not served")
	}
	// Change the disk behind the cache, deep inside a folder nobody has opened since.
	f.must(os.WriteFile(filepath.Join(dir, "a", "b", "deep.txt"), []byte("x"), 0o640))
	ms, _ := f.s.Mounts(f.ctx)
	n, err := f.s.RescanMount(f.ctx, ms[0].ID)
	if err != nil || n != 3 { // root, a, b
		t.Fatalf("rescan: %d folders, %v", n, err)
	}
	var cached int
	f.must(f.d.QueryRow(f.ctx, `SELECT COUNT(*) FROM filecache WHERE storage_id = ? AND name = 'deep.txt'`, ms[0].StorageID).Scan(&cached))
	if cached != 1 {
		t.Fatal("rescan did not pick up the new file")
	}
	if _, err := f.s.RescanMount(f.ctx, 9999); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("unknown mount: %v", err)
	}
	if n, err := f.s.RescanAll(f.ctx); err != nil || n != 3 {
		t.Fatalf("rescan all: %d, %v", n, err)
	}
}

func TestGroupFolders(t *testing.T) {
	f := newFixture(t)
	g1, err := f.s.Users.CreateGroup(f.ctx, "writers")
	f.must(err)
	g2, err := f.s.Users.CreateGroup(f.ctx, "readers")
	f.must(err)
	f.must(f.s.Users.SetGroups(f.ctx, f.a.ID, []int64{g1.ID}))        // alice: writers
	f.must(f.s.Users.SetGroups(f.ctx, f.b.ID, []int64{g2.ID}))        // bob: readers
	f.must(f.s.Users.SetGroups(f.ctx, f.c.ID, []int64{g1.ID, g2.ID})) // carol: both
	for _, bad := range []string{"", "a/b", `a\b`, ".ncc", " x"} {
		if err := f.s.AddGroupFolder(f.ctx, bad, -1); !errors.Is(err, ErrInvalidFolder) {
			t.Fatalf("name %q accepted: %v", bad, err)
		}
	}
	f.must(f.s.AddGroupFolder(f.ctx, "Docs", 100)) // 100 bytes
	if err := f.s.AddGroupFolder(f.ctx, "Docs", -1); !errors.Is(err, ErrInvalidFolder) {
		t.Fatalf("duplicate name: %v", err)
	}
	fs, _ := f.s.GroupFolders(f.ctx)
	f.must(f.s.UpdateGroupFolder(f.ctx, fs[0].ID, "Docs", 100, []FolderGroup{{GroupID: g1.ID, Write: true}, {GroupID: g2.ID}}))

	if ms, _ := f.s.Mounts(f.ctx); len(ms) != 0 {
		t.Fatalf("group folder leaked into the mount list: %+v", ms)
	}
	for _, u := range []*users.User{f.a, f.b, f.c} {
		if !f.visible(u, "Docs") {
			t.Fatalf("%s cannot see the group folder", u.Username)
		}
	}
	if f.visible(f.c, "Docs (2)") {
		t.Fatal("a user in two groups sees the folder twice")
	}
	body := func(n int) *strings.Reader { return strings.NewReader(strings.Repeat("x", n)) }
	if _, _, err := f.s.Put(f.ctx, f.a, "Docs/a.txt", body(60), 60, 0, "", Conditions{}); err != nil {
		t.Fatalf("writer upload: %v", err)
	}
	if _, _, err := f.s.Put(f.ctx, f.b, "Docs/b.txt", body(1), 1, 0, "", Conditions{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("read-only group wrote: %v", err)
	}
	if _, _, err := f.s.Put(f.ctx, f.c, "Docs/c.txt", body(1), 1, 0, "", Conditions{}); err != nil {
		t.Fatalf("user in writers+readers must get write: %v", err)
	}
	if _, _, err := f.s.Put(f.ctx, f.a, "Docs/big.txt", body(60), 60, 0, "", Conditions{}); !errors.Is(err, ErrQuota) {
		t.Fatalf("quota not enforced: %v", err)
	}
	if !f.visible(f.b, "Docs/a.txt") {
		t.Fatal("reader cannot see the writer's file")
	}
	fs, _ = f.s.GroupFolders(f.ctx)
	if len(fs) != 1 || fs[0].Used != 61 || len(fs[0].Groups) != 2 {
		t.Fatalf("folder info: %+v", fs)
	}
	// Rename keeps the files; removing a group removes that group's access.
	f.must(f.s.UpdateGroupFolder(f.ctx, fs[0].ID, "Papers", -1, []FolderGroup{{GroupID: g1.ID, Write: true}}))
	if !f.visible(f.a, "Papers/a.txt") || f.visible(f.a, "Docs") || f.visible(f.b, "Papers") {
		t.Fatal("rename or group removal did not take effect")
	}
	f.must(f.s.DeleteGroupFolder(f.ctx, fs[0].ID))
	if f.visible(f.a, "Papers") {
		t.Fatal("deleted group folder still visible")
	}
	if err := f.s.DeleteGroupFolder(f.ctx, fs[0].ID); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("delete twice: %v", err)
	}
}

func TestMountTrashIsShared(t *testing.T) {
	f := newFixture(t)
	w, err := f.s.Users.CreateGroup(f.ctx, "writers")
	f.must(err)
	r, err := f.s.Users.CreateGroup(f.ctx, "readers")
	f.must(err)
	f.must(f.s.Users.SetGroups(f.ctx, f.a.ID, []int64{w.ID})) // alice, carol write; bob reads
	f.must(f.s.Users.SetGroups(f.ctx, f.c.ID, []int64{w.ID}))
	f.must(f.s.Users.SetGroups(f.ctx, f.b.ID, []int64{r.ID}))
	f.must(f.s.AddGroupFolder(f.ctx, "Docs", -1))
	fs, _ := f.s.GroupFolders(f.ctx)
	f.must(f.s.UpdateGroupFolder(f.ctx, fs[0].ID, "Docs", -1, []FolderGroup{{GroupID: w.ID, Write: true}, {GroupID: r.ID}}))
	put := func(u *users.User, p string) {
		_, _, err := f.s.Put(f.ctx, u, p, strings.NewReader("x"), 1, 0, "", Conditions{})
		f.must(err)
	}
	put(f.a, "Docs/shared.txt")
	put(f.a, "own.txt") // alice's home
	f.must(f.s.Delete(f.ctx, f.a, "Docs/shared.txt", Conditions{}))
	f.must(f.s.Delete(f.ctx, f.a, "own.txt", Conditions{}))

	names := func(u *users.User) []string {
		items, err := f.s.TrashItems(f.ctx, u)
		f.must(err)
		var out []string
		for _, i := range items {
			out = append(out, i.ViewPath)
		}
		return out
	}
	if got := names(f.c); len(got) != 1 || got[0] != "Docs/shared.txt" {
		t.Fatalf("another writer should see exactly the folder's deletion, not alice's home trash: %v", got)
	}
	if got := names(f.a); len(got) != 2 {
		t.Fatalf("deleter sees both: %v", got)
	}
	if got := names(f.b); len(got) != 0 {
		t.Fatalf("read-only member sees trash: %v", got)
	}
	items, _ := f.s.TrashItems(f.ctx, f.c)
	if _, err := f.s.RestoreTrash(f.ctx, f.b, items[0].ID); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("read-only member restored: %v", err)
	}
	// alice loses access: she can no longer put her own deletion back.
	f.must(f.s.Users.SetGroups(f.ctx, f.a.ID, nil))
	if _, err := f.s.RestoreTrash(f.ctx, f.a, items[0].ID); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("removed member restored into the folder: %v", err)
	}
	if _, err := f.s.RestoreTrash(f.ctx, f.c, items[0].ID); err != nil {
		t.Fatalf("another writer could not restore: %v", err)
	}
	if !f.visible(f.b, "Docs/shared.txt") {
		t.Fatal("restored file not back for the folder")
	}
	if got := names(f.c); len(got) != 0 {
		t.Fatalf("restored item still listed: %v", got)
	}
}

func TestReshareDiesWithParent(t *testing.T) {
	f := newFixture(t)
	f.setup()
	parent, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", All, 0, "")
	f.must(err)
	link, err := f.s.CreateShare(f.ctx, f.b, "X", "link", "", Read, 0, "")
	f.must(err)
	_, err = f.s.CreateShare(f.ctx, f.b, "X", "user", "carol", Read, 0, "")
	f.must(err)
	if _, err := f.s.LinkPublic(f.ctx, link.Token); err != nil {
		t.Fatal(err)
	}
	f.must(f.s.DeleteShare(f.ctx, f.a, parent.ID)) // alice revoking bob kills what he passed on
	if _, err := f.s.LinkPublic(f.ctx, link.Token); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("re-shared link survived revoke: %v", err)
	}
	if f.visible(f.c, "X/in.txt") {
		t.Fatal("re-share to carol survived revoke")
	}
}

func TestUpdateSharePermissions(t *testing.T) {
	f := newFixture(t)
	f.setup()
	sh, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", Read, 0, "")
	f.must(err)
	if err := f.s.UpdateSharePermissions(f.ctx, f.b, sh.ID, All); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("recipient edited the share: %v", err)
	}
	if err := f.s.UpdateSharePermissions(f.ctx, f.a, sh.ID, 0); !errors.Is(err, ErrInvalidShare) {
		t.Fatalf("share without read allowed: %v", err)
	}
	f.must(f.s.UpdateSharePermissions(f.ctx, f.a, sh.ID, Read|Update))
	if got, _ := f.s.MyShares(f.ctx, f.a); got[0].Permissions != Read|Update {
		t.Fatalf("permissions not stored: %d", got[0].Permissions)
	}
	link, err := f.s.CreateShare(f.ctx, f.a, "X", "link", "", Read, 0, "")
	f.must(err)
	if err := f.s.UpdateSharePermissions(f.ctx, f.a, link.ID, All); !errors.Is(err, ErrInvalidShare) {
		t.Fatalf("link made writable: %v", err)
	}
}

func TestActivityFeed(t *testing.T) {
	f := newFixture(t)
	f.setup()
	_, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", All, 0, "")
	f.must(err)
	_, _, err = f.s.Put(f.ctx, f.b, "X/new.txt", strings.NewReader("hi"), 2, 0, "", Conditions{})
	f.must(err)
	f.must(f.s.Delete(f.ctx, f.b, "X/new.txt", Conditions{}))
	alice, _, err := f.s.Activity(f.ctx, f.a, 10, 0, 0, "")
	f.must(err)
	// newest first: bob's delete, bob's create, then alice's own share (older fixture setup events follow)
	if len(alice) < 3 || alice[0].Kind != "deleted" || alice[0].Actor != "bob" || alice[1].Kind != "created" || alice[2].Kind != "shared" || alice[0].Path != "X/new.txt" {
		t.Fatalf("owner feed: %+v", alice)
	}
	bob, _, _ := f.s.Activity(f.ctx, f.b, 10, 0, 0, "")
	if len(bob) != 2 || bob[0].Path != "X/new.txt" {
		t.Fatalf("recipient feed should only hold his own actions: %+v", bob)
	}
	if carol, _, _ := f.s.Activity(f.ctx, f.c, 10, 0, 0, ""); len(carol) != 0 {
		t.Fatalf("stranger sees activity: %+v", carol)
	}
}

func TestReshareIsCappedByParent(t *testing.T) {
	f := newFixture(t)
	f.setup()
	soon := time.Now().Add(2 * time.Hour).Unix()
	parent, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", All, soon, "")
	f.must(err)
	child, err := f.s.CreateShare(f.ctx, f.b, "X", "user", "carol", All, 0, "")
	f.must(err)
	if child.ExpiresAt == 0 || child.ExpiresAt > soon {
		t.Fatalf("re-share outlives its parent: %d vs %d", child.ExpiresAt, soon)
	}
	// narrowing the parent narrows what bob passed on
	f.must(f.s.UpdateSharePermissions(f.ctx, f.a, parent.ID, Read))
	got, _ := f.s.MyShares(f.ctx, f.b)
	if got[0].Permissions != Read {
		t.Fatalf("re-share kept wider permissions: %d", got[0].Permissions)
	}
	// shortening the parent shortens the re-share, and a re-share cannot be extended past it
	shorter := time.Now().Add(time.Hour).Unix()
	f.must(f.s.UpdateShareExpiry(f.ctx, f.a, parent.ID, shorter))
	got, _ = f.s.MyShares(f.ctx, f.b)
	if got[0].ExpiresAt != shorter {
		t.Fatalf("re-share expiry not shortened: %d", got[0].ExpiresAt)
	}
	f.must(f.s.UpdateShareExpiry(f.ctx, f.b, got[0].ID, 0))
	if got, _ = f.s.MyShares(f.ctx, f.b); got[0].ExpiresAt != shorter {
		t.Fatalf("re-share extended past its parent: %d", got[0].ExpiresAt)
	}
}

func TestIncomingSharesHideDisabledOwner(t *testing.T) {
	f := newFixture(t)
	f.setup()
	_, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", Read, 0, "")
	f.must(err)
	in, err := f.s.IncomingShares(f.ctx, f.b)
	f.must(err)
	if len(in) != 1 || in[0].Owner != "alice" || in[0].Name != "X" {
		t.Fatalf("incoming: %+v", in)
	}
	if !f.visible(f.b, "X/in.txt") {
		t.Fatal("bob does not see the share")
	}
	f.must(f.s.Users.Update(f.ctx, f.a.ID, "", "", false, true, -1))
	if in, _ = f.s.IncomingShares(f.ctx, f.b); len(in) != 0 {
		t.Fatalf("disabled owner's share still listed: %+v", in)
	}
	if f.visible(f.b, "X/in.txt") {
		t.Fatal("disabled owner's share still reachable")
	}
}

func TestShareNotificationsAndExtraActivity(t *testing.T) {
	f := newFixture(t)
	f.setup()
	sh, err := f.s.CreateShare(f.ctx, f.a, "X", "user", "bob", Read, 0, "")
	f.must(err)
	n, err := f.s.Notifications(f.ctx, f.b, 10)
	f.must(err)
	if len(n) != 1 || !n[0].Unread || !strings.Contains(n[0].Message, "shared “X” with you") {
		t.Fatalf("bob's notifications: %+v", n)
	}
	if c, _ := f.s.UnreadNotifications(f.ctx, f.b); c != 1 {
		t.Fatalf("unread = %d", c)
	}
	if mine, _ := f.s.Notifications(f.ctx, f.a, 10); len(mine) != 0 {
		t.Fatalf("the sharer was notified: %+v", mine)
	}
	f.must(f.s.MarkNotificationsSeen(f.ctx, f.b))
	if c, _ := f.s.UnreadNotifications(f.ctx, f.b); c != 0 {
		t.Fatalf("still unread: %d", c)
	}
	f.must(f.s.DeleteShare(f.ctx, f.a, sh.ID))
	feed, _, _ := f.s.Activity(f.ctx, f.a, 1, 0, 0, "")
	if len(feed) != 1 || feed[0].Kind != "stopped sharing" {
		t.Fatalf("unshare not recorded: %+v", feed)
	}
	page1, _, _ := f.s.Activity(f.ctx, f.a, 2, 0, 0, "")
	page2, _, _ := f.s.Activity(f.ctx, f.a, 2, page1[1].ID, 0, "")
	if len(page2) == 0 || page2[0].ID >= page1[1].ID {
		t.Fatalf("pagination: %+v then %+v", page1, page2)
	}
}

func TestPutStopsAfterDeclaredSizePlusOne(t *testing.T) {
	f := newFixture(t)
	for _, quota := range []int64{-1, 100} {
		_, err := f.d.Exec(f.ctx, `UPDATE users SET quota = ? WHERE id = ?`, quota, f.a.ID)
		f.must(err)
		body := strings.NewReader("abcdef")
		_, _, err = f.s.Put(f.ctx, f.a, "file", body, 2, 0, "", Conditions{})
		if !errors.Is(err, io.ErrUnexpectedEOF) || body.Len() != 3 {
			t.Fatalf("quota %d: %v, unread bytes %d", quota, err, body.Len())
		}
	}
}

func TestPutCreatesMissingTempDir(t *testing.T) {
	f := newFixture(t)
	f.s.TempDir = filepath.Join(t.TempDir(), "not", "yet")
	body := io.MultiReader(strings.NewReader("data")) // cannot seek, like a request body, so it is spooled
	_, _, err := f.s.Put(f.ctx, f.a, "spooled.txt", body, 4, 0, "", Conditions{})
	f.must(err)
	if _, err := os.Stat(f.s.TempDir); err != nil {
		t.Fatalf("temp dir not created: %v", err)
	}
	if left, _ := os.ReadDir(f.s.TempDir); len(left) != 0 {
		t.Fatalf("spool file left behind: %v", left)
	}
}

func TestTrashedSharedFolderIsHiddenAndRestoredWithShare(t *testing.T) {
	f := newFixture(t)
	f.setup()
	f.share("user", f.b.ID, nil, int(Read), 0)
	f.must(f.s.Delete(f.ctx, f.a, "X", Conditions{}))
	if f.visible(f.b, "X/in.txt") || f.visible(f.b, "X") {
		t.Fatal("recipient still sees a trashed shared folder")
	}
	items, err := f.s.TrashItems(f.ctx, f.a)
	f.must(err)
	if len(items) != 1 {
		t.Fatalf("trash items = %d", len(items))
	}
	_, err = f.s.RestoreTrash(f.ctx, f.a, items[0].ID)
	f.must(err)
	if !f.visible(f.b, "X/in.txt") {
		t.Fatal("share lost after restore")
	}
}

func TestPutVerifiesChecksum(t *testing.T) {
	f := newFixture(t)
	put := func(sum string) error {
		_, _, err := f.s.Put(f.ctx, f.a, "c.txt", strings.NewReader("hello"), 5, 0, sum, Conditions{})
		return err
	}
	if err := put("SHA1:aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d"); err != nil {
		t.Fatalf("correct sha1 refused: %v", err)
	}
	if err := put("ADLER32:062c0215"); err != nil {
		t.Fatalf("correct adler32 refused: %v", err)
	}
	if err := put("SHA1:" + strings.Repeat("0", 40)); !errors.Is(err, ErrChecksum) {
		t.Fatalf("wrong sha1 accepted: %v", err)
	}
	if err := put("FOO:1"); err != nil {
		t.Fatalf("unknown algorithm refused: %v", err)
	}
}

func TestRefreshCoalescesQueuedPolls(t *testing.T) {
	f := newFixture(t)
	root, err := f.s.Stat(f.ctx, f.a, "")
	f.must(err)
	f.must(os.WriteFile(filepath.Join(f.s.Files.DataDir, "home", "alice", "outside.txt"), []byte("x"), 0o640))

	// A reconcile that began after this poll arrived covers it: the disk change stays unseen.
	f.s.refreshed = map[int64]time.Time{root.Entry.ID: time.Now().Add(time.Hour)}
	n, err := f.s.Refresh(f.ctx, f.a, "")
	f.must(err)
	if n.Entry.ETag != root.Entry.ETag {
		t.Fatal("poll reconciled although a newer reconcile covered it")
	}
	delete(f.s.refreshed, root.Entry.ID)
	n, err = f.s.Refresh(f.ctx, f.a, "")
	f.must(err)
	if n.Entry.ETag == root.Entry.ETag {
		t.Fatal("poll missed an on-disk change")
	}
}

// A storage that is stuck (its lock held, like a hung S3 call) delays only requests on that storage.
func TestStuckStorageDoesNotBlockOthers(t *testing.T) {
	f := newFixture(t)
	unlock, err := f.s.lock(f.ctx, f.a.HomeStorageID)
	f.must(err)
	defer unlock()

	_, _, err = f.s.Put(f.ctx, f.b, "b.txt", strings.NewReader("x"), 1, 0, "", Conditions{})
	f.must(err)
	_, _, err = f.s.Children(f.ctx, f.b, "")
	f.must(err)

	ctx, cancel := context.WithTimeout(f.ctx, 50*time.Millisecond)
	defer cancel()
	if _, _, err = f.s.Put(ctx, f.a, "a.txt", strings.NewReader("x"), 1, 0, "", Conditions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("put on the stuck storage = %v, want deadline exceeded", err)
	}
}

// Two moves in opposite directions between the same two storages must both finish (locks are taken in id order).
func TestOpposingCrossStorageMovesDoNotDeadlock(t *testing.T) {
	f := newFixture(t)
	for _, m := range []string{"m1", "m2"} {
		f.must(f.d.InTx(f.ctx, func(tx *db.Tx) error {
			sid, err := f.s.Files.CreateLocal(f.ctx, tx, "mounts/"+m)
			if err != nil {
				return err
			}
			_, err = tx.Exec(f.ctx, `INSERT INTO mounts (storage_id, mount_point) VALUES (?, ?)`, sid, m)
			return err
		}))
	}
	put := func(p string) {
		_, _, err := f.s.Put(f.ctx, f.a, p, strings.NewReader("x"), 1, 0, "", Conditions{})
		f.must(err)
	}
	put("m1/a.txt")
	put("m2/b.txt")
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	errs := make(chan error, 2)
	go func() { _, _, err := f.s.Move(ctx, f.a, "m1/a.txt", "m2/a2.txt", false, Conditions{}); errs <- err }()
	go func() { _, _, err := f.s.Move(ctx, f.a, "m2/b.txt", "m1/b2.txt", false, Conditions{}); errs <- err }()
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("move: %v", err)
		}
	}
}

// A re-share stands only on the access it came from: it dies when the re-sharer leaves the group, and when the
// file is moved out of the shared folder.
func TestReshareDiesWhenItsSourceAccessIsGone(t *testing.T) {
	f := newFixture(t)
	f.setup()
	var gid int64
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO groups (name) VALUES ('team') RETURNING id`).Scan(&gid))
	_, err := f.d.Exec(f.ctx, `INSERT INTO group_members (group_id, user_id, source) VALUES (?, ?, 'local')`, gid, f.b.ID)
	f.must(err)
	_, err = f.s.CreateShare(f.ctx, f.a, "X", "group", "team", All, 0, "")
	f.must(err)
	link, err := f.s.CreateShare(f.ctx, f.b, "X", "link", "", Read, 0, "")
	f.must(err)
	_, err = f.s.CreateShare(f.ctx, f.b, "X", "user", "carol", Read, 0, "")
	f.must(err)
	if _, err := f.s.LinkPublic(f.ctx, link.Token); err != nil || !f.visible(f.c, "X/in.txt") {
		t.Fatalf("re-share should work while bob is in the group: %v", err)
	}

	// Trigger 1: bob leaves the group.
	_, err = f.d.Exec(f.ctx, `DELETE FROM group_members WHERE group_id = ? AND user_id = ?`, gid, f.b.ID)
	f.must(err)
	if _, err := f.s.LinkPublic(f.ctx, link.Token); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("link survived the re-sharer leaving the group: %v", err)
	}
	if f.visible(f.c, "X/in.txt") {
		t.Fatal("share to carol survived the re-sharer leaving the group")
	}
	_, err = f.d.Exec(f.ctx, `INSERT INTO group_members (group_id, user_id, source) VALUES (?, ?, 'local')`, gid, f.b.ID)
	f.must(err)
	if _, err := f.s.LinkPublic(f.ctx, link.Token); err != nil {
		t.Fatalf("link did not come back with the membership: %v", err)
	}

	// Trigger 2: the shared file is moved out of the folder the re-share came from.
	f.must(func() error { _, err := f.s.Mkdir(f.ctx, f.a, "X/sub"); return err }())
	sub, err := f.s.CreateShare(f.ctx, f.b, "X/sub", "link", "", Read, 0, "")
	f.must(err)
	if _, err := f.s.LinkPublic(f.ctx, sub.Token); err != nil {
		t.Fatal(err)
	}
	_, _, err = f.s.Move(f.ctx, f.a, "X/sub", "private", false, Conditions{})
	f.must(err)
	if _, err := f.s.LinkPublic(f.ctx, sub.Token); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("link exposes a folder moved out of the share: %v", err)
	}
}

func TestBackgroundCopyDoesNotHoldTheStorageLock(t *testing.T) {
	f := newFixture(t)
	_, err := f.s.Mkdir(f.ctx, f.a, "big")
	f.must(err)
	_, _, err = f.s.Put(f.ctx, f.a, "big/a.txt", strings.NewReader("hello"), 5, 0, "", Conditions{})
	f.must(err)
	var other error
	ctx := files.WithTransferProgress(Background(f.ctx), func(n, b int64, total bool) {
		if !total { // a file was just copied: the lock must be free for someone else
			done := make(chan error, 1)
			go func() { _, err := f.s.Mkdir(f.ctx, f.a, "meanwhile"); done <- err }()
			select {
			case other = <-done:
			case <-time.After(5 * time.Second):
				other = errors.New("another request was blocked by the copy")
			}
		}
	})
	_, _, err = f.s.Copy(ctx, f.a, "big", "big2", false, Conditions{})
	f.must(err)
	f.must(other)
	if _, err := f.s.Stat(f.ctx, f.a, "big2/a.txt"); err != nil {
		t.Fatal(err)
	}
}

func TestPathLocksOnlyBlockRelatedFiles(t *testing.T) {
	f := newFixture(t)
	for _, d := range []string{"a", "b"} {
		_, err := f.s.Mkdir(f.ctx, f.a, d)
		f.must(err)
	}
	_, err := f.s.Mkdir(f.ctx, f.a, "a/x")
	f.must(err)
	unlock, err := f.s.lockPaths(f.ctx, f.a, "a/x")
	f.must(err)
	defer unlock()
	try := func(p string) error {
		ctx, cancel := context.WithTimeout(f.ctx, 200*time.Millisecond)
		defer cancel()
		_, err := f.s.Mkdir(ctx, f.a, p)
		return err
	}
	if err := try("b/y"); err != nil {
		t.Fatalf("unrelated folder blocked: %v", err)
	}
	if err := try("a/z"); err != nil {
		t.Fatalf("sibling blocked: %v", err)
	}
	if err := try("a/x/inside"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("child of the locked folder was not blocked: %v", err)
	}
}

func TestReservationHoldsQuotaForOtherWritersOnly(t *testing.T) {
	f := newFixture(t)
	if _, err := f.d.Exec(f.ctx, `UPDATE users SET quota = 130 WHERE id = ?`, f.a.ID); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"src", "dst"} {
		_, err := f.s.Mkdir(f.ctx, f.a, d)
		f.must(err)
	}
	_, _, err := f.s.Put(f.ctx, f.a, "src/big.bin", strings.NewReader(strings.Repeat("x", 60)), 60, 0, "", Conditions{})
	f.must(err)
	if _, err := f.s.Reserve(f.ctx, f.a, "dst", []string{"src/big.bin", "src"}, false, ""); !errors.Is(err, ErrQuota) {
		t.Fatalf("120 bytes into 40 free: %v", err) // the file and its folder both count: 60 + 60 > 70 free
	}
	res, err := f.s.Reserve(f.ctx, f.a, "dst", []string{"src/big.bin"}, false, "")
	f.must(err)
	if f.s.Held(f.a) != 60 {
		t.Fatalf("held %d", f.s.Held(f.a))
	}
	// 130 quota - 60 used - 60 held = 10 left: an upload of 11 bytes must be refused ...
	if _, _, err := f.s.Put(f.ctx, f.a, "dst/small", strings.NewReader("0123456789a"), 11, 0, "", Conditions{}); !errors.Is(err, ErrQuota) {
		t.Fatalf("upload ignored the reservation: %v", err)
	}
	// ... but the transfer that owns the reservation may use it
	if _, _, err := f.s.Copy(res.With(f.ctx), f.a, "src/big.bin", "dst/big.bin", false, Conditions{}); err != nil {
		t.Fatalf("the owner of the reservation was refused: %v", err)
	}
	res.Done()
	if f.s.Held(f.a) != 0 {
		t.Fatalf("held after done: %d", f.s.Held(f.a))
	}
	if _, _, err := f.s.Put(f.ctx, f.a, "dst/small", strings.NewReader("0123456789"), 10, 0, "", Conditions{}); err != nil {
		t.Fatalf("upload after release: %v", err)
	}
}

// Parallel uploads to different names must not both use the same free space (check and hold are one step).
func TestParallelUploadsCannotPassQuota(t *testing.T) {
	f := newFixture(t)
	if _, err := f.d.Exec(f.ctx, `UPDATE users SET quota = 100 WHERE id = ?`, f.a.ID); err != nil {
		t.Fatal(err)
	}
	const writers = 20
	var wg sync.WaitGroup
	var ok, refused atomic.Int32
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := "f" + strconv.Itoa(i) + ".bin"
			_, _, err := f.s.Put(f.ctx, f.a, name, strings.NewReader(strings.Repeat("x", 60)), 60, 0, "", Conditions{})
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrQuota):
				refused.Add(1)
			default:
				t.Errorf("put %s: %v", name, err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || refused.Load() != writers-1 {
		t.Fatalf("60-byte files into 100 quota: %d stored, %d refused; want 1 and %d", ok.Load(), refused.Load(), writers-1)
	}
}

func TestActivitySearchStopsAtItsWindow(t *testing.T) {
	f := newFixture(t)
	old := activitySearchWindow
	activitySearchWindow = 5
	t.Cleanup(func() { activitySearchWindow = old })
	for _, d := range []string{"needle", "a", "b", "c", "d", "e", "f", "g"} {
		_, err := f.s.Mkdir(f.ctx, f.a, d)
		f.must(err)
	}
	got, stop, err := f.s.Activity(f.ctx, f.a, 10, 0, 0, "needle")
	f.must(err)
	if len(got) != 0 || stop == 0 {
		t.Fatalf("first window: %d rows, stop %d", len(got), stop)
	}
	got, _, err = f.s.Activity(f.ctx, f.a, 10, stop, 0, "needle")
	f.must(err)
	if len(got) != 1 || got[0].Path != "needle" {
		t.Fatalf("continued search: %+v", got)
	}
}

func TestReserveCountsConflictPolicy(t *testing.T) {
	f := newFixture(t)
	if _, err := f.d.Exec(f.ctx, `UPDATE users SET quota = 100 WHERE id = ?`, f.a.ID); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.Mkdir(f.ctx, f.a, "dst")
	f.must(err)
	put := func(p string, n int) {
		_, _, err := f.s.Put(f.ctx, f.a, p, strings.NewReader(strings.Repeat("x", n)), int64(n), 0, "", Conditions{})
		f.must(err)
	}
	put("big.bin", 40)
	put("dst/big.bin", 30) // 70 used, 30 free
	for conflict, want := range map[string]int64{"replace": 10, "skip": 0, "rename": -1} {
		res, err := f.s.Reserve(f.ctx, f.a, "dst", []string{"big.bin"}, false, conflict)
		if want < 0 {
			if !errors.Is(err, ErrQuota) {
				t.Fatalf("rename needs 40 of 30 free: %v", err)
			}
			continue
		}
		f.must(err)
		if f.s.Held(f.a) != want {
			t.Fatalf("%s holds %d, want %d", conflict, f.s.Held(f.a), want)
		}
		res.Done()
	}
	// a folder replacing a file holds what it adds, not nothing: 40-byte folder over the 30-byte file = 10
	f.must(f.s.Delete(f.ctx, f.a, "big.bin", Conditions{}))
	_, err = f.s.Mkdir(f.ctx, f.a, "big.bin")
	f.must(err)
	put("big.bin/in", 40)
	res, err := f.s.Reserve(f.ctx, f.a, "dst", []string{"big.bin"}, false, "replace")
	f.must(err)
	if f.s.Held(f.a) != 10 {
		t.Fatalf("folder over file holds %d, want 10", f.s.Held(f.a))
	}
	res.Done()
}

func TestMain(m *testing.M) { dbtest.Main(m) }

func TestBrowseBusyFolder(t *testing.T) {
	f := newFixture(t)
	_, err := f.s.Mkdir(f.ctx, f.a, "Photography")
	f.must(err)
	_, err = f.s.Mkdir(f.ctx, f.a, "Photography/images")
	f.must(err)
	unlock, err := f.s.lockPaths(f.ctx, f.a, "Photography/images/upload")
	f.must(err)
	f.must(os.WriteFile(filepath.Join(f.s.Files.DataDir, "home", "alice", "Photography", "outside.txt"), []byte("x"), 0600))
	ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
	defer cancel()
	_, kids, err := f.s.Browse(ctx, f.a, "Photography")
	f.must(err)
	if len(kids) != 1 || kids[0].ViewPath != "Photography/images" {
		t.Fatal("expected only indexed children")
	}
	blocked, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if _, _, err := f.s.Children(blocked, f.a, "Photography"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("strict listing should wait for lock: %v", err)
	}
	unlock()
	_, kids, err = f.s.Browse(ctx, f.a, "Photography")
	f.must(err)
	if len(kids) != 2 {
		t.Fatal("expected reconciliation after unlock")
	}
}

func TestActivityOffRecordsNothing(t *testing.T) {
	f := newFixture(t)
	f.setup()
	f.s.NoActivity = true
	_, err := f.s.Mkdir(f.ctx, f.a, "quiet")
	f.must(err)
	got, _, err := f.s.Activity(f.ctx, f.a, 10, 0, 0, "")
	f.must(err)
	for _, e := range got {
		if e.Path == "quiet" {
			t.Fatalf("event recorded with activity off: %+v", e)
		}
	}
}

func TestUpdateMountSLMFlag(t *testing.T) {
	f := newFixture(t)
	oldDir, newDir := t.TempDir(), t.TempDir()
	f.must(f.s.AddMount(f.ctx, "Team", oldDir, "all", "", false, false))
	ms, _ := f.s.Mounts(f.ctx)
	id := ms[0].ID
	if ms[0].SLMOnly {
		t.Fatal("new mount is SLM-only")
	}
	f.must(f.s.UpdateMount(f.ctx, id, "Team", oldDir, "all", "", false, true))
	if ms, _ = f.s.Mounts(f.ctx); !ms[0].SLMOnly {
		t.Fatal("set flag not saved")
	}
	// A path change creates a new storage row; the flag must carry over.
	f.must(f.s.UpdateMount(f.ctx, id, "Team", newDir, "all", "", false, true))
	if ms, _ = f.s.Mounts(f.ctx); !ms[0].SLMOnly {
		t.Fatal("flag lost on path change")
	}
	f.must(f.s.UpdateMount(f.ctx, id, "Team", newDir, "all", "", false, false))
	if ms, _ = f.s.Mounts(f.ctx); ms[0].SLMOnly {
		t.Fatal("unset flag not saved")
	}
}

func TestHiddenMirrorGroup(t *testing.T) {
	f := newFixture(t)
	g, err := f.s.Users.CreateGroup(f.ctx, "debuggers")
	f.must(err)
	f.must(f.s.Users.SetGroups(f.ctx, f.b.ID, []int64{g.ID}))
	f.must(f.s.AddMount(f.ctx, "Mirror", t.TempDir(), "group", "debuggers", false, true))
	if f.visible(f.b, "Mirror") {
		t.Fatal("group bypassed SLM restriction")
	}
	_, err = f.d.Exec(f.ctx, `UPDATE users SET is_admin = TRUE WHERE id = ?`, f.b.ID)
	f.must(err)
	if f.visible(f.b, "Mirror") {
		t.Fatal("admin sees an SLM-only mount")
	}
}

func TestPerUserGroupMount(t *testing.T) {
	f := newFixture(t)
	var gid int64
	f.must(f.d.QueryRow(f.ctx, `INSERT INTO groups (name) VALUES ('staff') RETURNING id`).Scan(&gid))
	member := func(q string) {
		_, err := f.d.Exec(f.ctx, q, gid, f.a.ID)
		f.must(err)
	}
	member(`INSERT INTO group_members (group_id, user_id) VALUES (?, ?)`)
	f.must(f.s.AddMount(f.ctx, "Private", filepath.Join(t.TempDir(), "u-{username}", "files"), "group", "staff", false, false))
	_, _, err := f.s.Put(f.ctx, f.a, "Private/a.txt", strings.NewReader("x"), 1, 0, "", Conditions{})
	f.must(err)
	if f.visible(f.b, "Private") {
		t.Fatal("mount leaked outside its group")
	}
	member(`DELETE FROM group_members WHERE group_id = ? AND user_id = ?`)
	if f.visible(f.a, "Private") {
		t.Fatal("mount still visible after leaving the group")
	}
	member(`INSERT INTO group_members (group_id, user_id) VALUES (?, ?)`)
	if !f.visible(f.a, "Private/a.txt") {
		t.Fatal("files gone after rejoining the group")
	}
}

// A per-user folder that already has files is indexed without reading them, and its files stay visible.
func TestPerUserFolderExistingFiles(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	f.must(os.MkdirAll(filepath.Join(dir, "alice"), 0o755))
	f.must(os.WriteFile(filepath.Join(dir, "alice", "old.txt"), []byte("x"), 0o644))
	f.must(f.s.AddMount(f.ctx, "Private", filepath.Join(dir, "{username}"), "all", "", false, false))
	if !f.visible(f.a, "Private/old.txt") {
		t.Fatal("existing file of the user's folder not visible")
	}
	if f.visible(f.b, "Private/old.txt") {
		t.Fatal("bob sees alice's file")
	}
}

// Files already in a per-user folder are indexed in the background, without anyone opening the folder.
func TestPerUserFolderIndexedInBackground(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	f.must(os.MkdirAll(filepath.Join(dir, "alice"), 0o755))
	f.must(os.WriteFile(filepath.Join(dir, "alice", "old.txt"), []byte("12345"), 0o644))
	f.must(f.s.AddMount(f.ctx, "Private", filepath.Join(dir, "{username}"), "all", "", false, false))
	_, err := f.s.Stat(f.ctx, f.a, "")
	f.must(err)
	f.s.Files.RetrySkipped(f.ctx)
	var files, size, unread int
	f.must(f.s.Files.DB.QueryRow(f.ctx, `SELECT COUNT(*) FROM filecache WHERE path='alice/old.txt'`).Scan(&files))
	f.must(f.s.Files.DB.QueryRow(f.ctx, `SELECT size FROM filecache WHERE path='alice'`).Scan(&size))
	f.must(f.s.Files.DB.QueryRow(f.ctx, `SELECT COUNT(*) FROM filecache WHERE storage_mtime=-1`).Scan(&unread))
	if files != 1 || size != 5 || unread != 0 {
		t.Fatalf("indexed files %d, folder size %d, folders still unread %d", files, size, unread)
	}
}
