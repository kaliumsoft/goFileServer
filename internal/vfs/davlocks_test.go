package vfs

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestLockSnapshot(t *testing.T) {
	dir := t.TempDir()
	load := func() *LockTable {
		t.Helper()
		var tab LockTable
		if err := tab.Load(dir); err != nil {
			t.Fatal(err)
		}
		return &tab
	}
	tab := load()
	now := time.Now()
	for _, l := range []Lock{
		{Token: "source", Key: "1:a/f", Expires: now.Add(time.Minute), Infinity: true},
		{Token: "dest", Key: "1:b", Expires: now.Add(time.Minute)},
		{Token: "expired", Key: "1:c", Expires: now.Add(-time.Minute)},
	} {
		if err := tab.Add(&l, nil); err != nil {
			t.Fatal(err)
		}
	}
	if fi, err := os.Stat(tab.file); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm()&0077 != 0 {
		t.Fatalf("snapshot permissions: %v, %v", fi, err)
	}
	tab = load()
	if len(tab.m) != 2 {
		t.Fatalf("restored %d locks", len(tab.m))
	}
	until := now.Add(time.Hour)
	if l, err := tab.Refresh("1:a/f", map[string]bool{"source": true}, until); err != nil || l == nil {
		t.Fatalf("refresh: %v, %v", l, err)
	}
	if err := tab.Move("1:a", "1:b"); err != nil {
		t.Fatal(err)
	}
	tab = load()
	if len(tab.m) != 1 || !tab.m["source"].Expires.Equal(until) || !tab.Blocked("1:b/f/child", nil) {
		t.Fatalf("locks after restart: %v", tab.m)
	}
	tab.file = filepath.Join(dir, "missing", "snapshot")
	if _, err := tab.Remove("1:b/f", "source"); err == nil || !tab.Blocked("1:b/f", nil) {
		t.Fatal("failed unlock lost the live lock")
	}
	if ok, err := load().Remove("1:b/f", "source"); err != nil || !ok || !load().Empty() {
		t.Fatalf("unlock: %v, %v", ok, err)
	}
}

func TestLockFollowsMoveAndDropsOnDelete(t *testing.T) {
	var tab LockTable
	if err := tab.Add(&Lock{Token: "t1", Key: "1:a", Expires: time.Now().Add(time.Hour)}, nil); err != nil {
		t.Fatal(err)
	}
	if tab.Add(&Lock{Token: "t2", Key: "1:a", Expires: time.Now().Add(time.Hour)}, nil) == nil {
		t.Fatal("second exclusive lock accepted")
	}
	tab.Move("1:a", "1:b")
	if tab.Blocked("1:a", nil) || !tab.Blocked("1:b", nil) {
		t.Fatalf("after move: %+v", tab.m)
	}
	if tab.Blocked("1:b", map[string]bool{"t1": true}) {
		t.Fatal("move broke the token")
	}
	tab.Drop("1:b")
	if len(tab.m) != 0 {
		t.Fatalf("drop left %d locks", len(tab.m))
	}
}

// A lock taken through one name holds for the file under any other name the storage gives it (the share case).
func TestLockCoversEveryViewOfTheFile(t *testing.T) {
	f := newFixture(t)
	f.setup()
	key, err := f.s.LockKey(f.ctx, f.a, "X/in.txt")
	f.must(err)
	f.must(f.s.DAVLocks.Add(&Lock{Token: "owner", Key: key, User: "alice", Expires: time.Now().Add(time.Hour)}, nil))
	f.share("user", f.b.ID, nil, All, 0) // bob sees alice's X under the same name
	if err := f.s.CheckWritable(f.ctx, f.b, "X/in.txt"); err != ErrLocked {
		t.Fatalf("lock not seen through another view: %v", err)
	}
	if err := f.s.CheckWritable(WithHeldLocks(f.ctx, map[string]bool{"owner": true}), f.a, "X/in.txt"); err != nil {
		t.Fatalf("holder blocked: %v", err)
	}
	// The web UI holds no tokens: its delete is refused, and the lock survives.
	if err := f.s.Delete(f.ctx, f.a, "X/in.txt", Conditions{}); err == nil {
		t.Fatal("web delete ignored the lock")
	}
}

func TestLockCapPerUser(t *testing.T) {
	var tab LockTable
	for i := 0; i < MaxLocksPerUser; i++ {
		if err := tab.Add(&Lock{Token: fmt.Sprint(i), Key: fmt.Sprintf("1:f%d", i), User: "alice", Expires: time.Now().Add(time.Hour)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := tab.Add(&Lock{Token: "over", Key: "1:over", User: "alice", Expires: time.Now().Add(time.Hour)}, nil); err != ErrTooManyLocks {
		t.Fatalf("lock over the cap: %v", err)
	}
	if err := tab.Add(&Lock{Token: "bob", Key: "1:bob", User: "bob", Expires: time.Now().Add(time.Hour)}, nil); err != nil {
		t.Fatalf("another user blocked by alice's cap: %v", err)
	}
}
