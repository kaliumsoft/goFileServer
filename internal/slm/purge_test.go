package slm

import (
	"fmt"
	"testing"
	"time"
)

// A purge job that waited must not delete the copy of a file restored meanwhile, and a later delete must purge.
func TestPurgeJobKeepsRestoredFile(t *testing.T) {
	for _, days := range []int{30, -1} {
		t.Run(fmt.Sprint("days=", days), func(t *testing.T) {
			f := newMirrorFixture(t)
			f.put(t, "keep", "keep", 10)
			f.put(t, "a.txt", "data", 10)
			p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destA, TrashDays: days})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.runMirror(t, p); err != nil {
				t.Fatal(err)
			}
			w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
			b, err := f.fs.Backend(f.ctx, f.destA)
			if err != nil {
				t.Fatal(err)
			}
			key := fmt.Sprintf("storage-%d/a.txt", f.source)
			var owner int64
			if err := f.d.QueryRow(f.ctx, "INSERT INTO users(username,display_name,password_hash,created_at) VALUES ('u','u','',0) RETURNING id").Scan(&owner); err != nil {
				t.Fatal(err)
			}
			follow := func() {
				if err := w.followSources(f.ctx); err != nil {
					t.Fatal(err)
				}
			}
			// queue deletes a.txt and leaves its purge job waiting.
			queue := func() func() {
				e, err := f.fs.Get(f.ctx, f.source, "a.txt")
				if err != nil {
					t.Fatal(err)
				}
				item, err := f.fs.Trash(f.ctx, e, owner, "a.txt")
				if err != nil {
					t.Fatal(err)
				}
				follow()
				if days > 0 {
					drainJobs(t, f.ctx, w) // the move to .trash/
					if _, err := f.d.Exec(f.ctx, "UPDATE slm_copies SET deleted_at=? WHERE deleted_at>0", time.Now().Unix()-40*86400); err != nil {
						t.Fatal(err)
					}
					if err := w.purgeDeleted(f.ctx); err != nil {
						t.Fatal(err)
					}
				}
				return func() {
					if _, err := f.fs.RestoreItem(f.ctx, owner, item); err != nil {
						t.Fatal(err)
					}
				}
			}
			copies := func() (n int) {
				if err := f.d.QueryRow(f.ctx, "SELECT COUNT(*) FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id WHERE g.source_path='a.txt'").Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}

			restore := queue()
			restore()
			drainJobs(t, f.ctx, w) // before the follower has seen the restore
			if copies() != 1 {
				t.Fatal("purged a restored file")
			}
			follow()
			drainJobs(t, f.ctx, w)
			if ok, err := exists(f.ctx, b, key); err != nil || !ok {
				t.Fatal("copy is not back:", err)
			}

			queue() // the finished purge job is queued again
			drainJobs(t, f.ctx, w)
			if n := copies(); n != 0 {
				t.Fatalf("copies after the second delete: %d", n)
			}
		})
	}
}

func TestDrainKeepsClaimCache(t *testing.T) {
	f := newMirrorFixture(t)
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs, claims: &claimCache{}}
	w.drain(f.ctx, "test")
	first := w.claims.expired
	time.Sleep(time.Millisecond)
	w.drain(f.ctx, "test")
	if first.IsZero() || !w.claims.expired.Equal(first) {
		t.Fatal("expire ran again within a minute")
	}
}
