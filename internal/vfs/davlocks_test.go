package vfs

import (
	"fmt"
	"testing"
	"time"
)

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
