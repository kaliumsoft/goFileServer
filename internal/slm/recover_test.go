package slm

import (
	"io"
	"strings"
	"testing"
	"time"
)

// mirrorAndDropSource mirrors docs/a.txt with auto-recover on, then removes the source bytes outside ncclone.
func mirrorAndDropSource(t *testing.T) (mirrorFixture, Policy) {
	t.Helper()
	return dropMirroredSource(t, false)
}

func dropMirroredSource(t *testing.T, multi bool) (mirrorFixture, Policy) {
	t.Helper()
	f := newMirrorFixture(t)
	if _, err := f.fs.Mkdir(f.ctx, f.source, "docs"); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "hello", 10)
	policy := Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destA, PathPrefix: "docs", AutoRecover: true}
	if multi {
		policy.Destinations = []Destination{
			{StorageID: f.destA, Priority: 1, Role: "required"},
			{StorageID: f.destB, Priority: 2, Role: "secondary", Prefix: "backup"},
		}
	}
	p, err := SavePolicy(f.ctx, f.d, policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	src, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Remove(f.ctx, "docs/a.txt"); err != nil {
		t.Fatal(err)
	}
	return f, p
}

func TestAutoRecoverKeepsMissingFileVisible(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	dir, err := f.fs.Get(f.ctx, f.source, "docs")
	if err != nil {
		t.Fatal(err)
	}
	children, err := f.fs.Children(f.ctx, dir)
	if err != nil || len(children) != 1 || children[0].Path != "docs/a.txt" {
		t.Fatalf("missing mirrored file in listing: %+v, %v", children, err)
	}
	body, err := f.fs.Open(f.ctx, f.source, children[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if got, err := io.ReadAll(body); err != nil || string(got) != "hello" {
		t.Fatalf("read from mirror = %q, %v", got, err)
	}
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_policies SET enabled=FALSE WHERE id=?", p.ID); err != nil {
		t.Fatal(err)
	}
	requireMissingFromListing(t, f)
}

func TestAutoRecoverHidesUnprotectedFile(t *testing.T) {
	for name, query := range map[string]string{
		"disabled":    "UPDATE slm_policies SET auto_recover=FALSE",
		"never run":   "UPDATE slm_policies SET approved_revision=NULL",
		"quarantined": "UPDATE slm_copies SET state='quarantined'",
		"stale":       "UPDATE filecache SET etag='changed' WHERE path='docs/a.txt'",
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := mirrorAndDropSource(t)
			if _, err := f.d.Exec(f.ctx, query); err != nil {
				t.Fatal(err)
			}
			requireMissingFromListing(t, f)
		})
	}
}

func requireMissingFromListing(t *testing.T, f mirrorFixture) {
	t.Helper()
	dir, err := f.fs.Get(f.ctx, f.source, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if children, err := f.fs.Children(f.ctx, dir); err != nil || len(children) != 0 {
		t.Fatalf("source still listed after removal: %+v, %v", children, err)
	}
}

func (f mirrorFixture) readSource(t *testing.T, name string) (string, bool) {
	t.Helper()
	src, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := src.Open(f.ctx, name)
	if err != nil {
		return "", false
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

func TestAutoRecoverSkipsSupersededCopy(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	_, err := f.d.Exec(f.ctx, `INSERT INTO slm_generations(size,sha256,created_at,state,source_storage_id,source_path)
		SELECT size,'',created_at,state,source_storage_id,source_path FROM slm_generations WHERE source_path='docs/a.txt'`)
	if err != nil {
		t.Fatal(err)
	}
	if err := recoverMissing(f.ctx, Worker{Queue: Queue{DB: f.d}, Files: f.fs}, p); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.readSource(t, "docs/a.txt"); ok {
		t.Fatal("restored a superseded generation")
	}
}

func TestAutoRecoverRestoresMissingFile(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if err := recoverMissing(f.ctx, w, p); err != nil {
		t.Fatal(err)
	}
	if got, ok := f.readSource(t, "docs/a.txt"); !ok || got != "hello" {
		t.Fatalf("restored file = %q (exists %v), want \"hello\"", got, ok)
	}
	dir, err := f.fs.Get(f.ctx, f.source, "docs")
	if err != nil {
		t.Fatal(err)
	}
	children, err := f.fs.CachedChildren(f.ctx, dir)
	if err != nil || len(children) != 1 || children[0].Path != "docs/a.txt" {
		t.Fatalf("restored file missing from cached listing: %+v, %v", children, err)
	}
	var events int
	if err := f.d.QueryRow(f.ctx, `SELECT COUNT(*) FROM slm_recovery_events WHERE policy_id = ? AND path = ?`, p.ID, "docs/a.txt").Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("recovery events = %d, want 1", events)
	}
}

func TestAutoRecoverFallsBackToOlderVerifiedGeneration(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_policies SET enabled=FALSE WHERE id=?", p.ID); err != nil {
		t.Fatal(err)
	}
	requireMissingFromListing(t, f)
	if _, err := f.d.Exec(f.ctx, "UPDATE slm_policies SET enabled=TRUE WHERE id=?", p.ID); err != nil {
		t.Fatal(err)
	}
	f.put(t, "docs/a.txt", "newer", 20)
	if err := f.runMirror(t, p); err != nil {
		t.Fatal(err)
	}
	if got := f.verifiedCopies(t, f.destA); got != 2 {
		t.Fatalf("verified copies = %d, want 2", got)
	}
	src, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Remove(f.ctx, "docs/a.txt"); err != nil {
		t.Fatal(err)
	}
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT c.object_key FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id WHERE c.storage_id=? AND c.state='verified' AND g.source_path=? ORDER BY g.id DESC LIMIT 1`, f.destA, "docs/a.txt").Scan(&key); err != nil {
		t.Fatal(err)
	}
	replica, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replica.Write(f.ctx, key, strings.NewReader("corrupt"), 7, time.Time{}); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if err := recoverMissing(f.ctx, w, p); err != nil {
		t.Fatal(err)
	}
	if got, ok := f.readSource(t, "docs/a.txt"); !ok || got != "hello" {
		t.Fatalf("fallback restored = %q exists=%v, want older verified bytes", got, ok)
	}
}

func TestAutoRecoverRefusesReplicaWithWrongChecksum(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT object_key FROM slm_copies WHERE storage_id = ? AND state = 'verified'`, f.destA).Scan(&key); err != nil {
		t.Fatal(err)
	}
	replica, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replica.Write(f.ctx, key, strings.NewReader("evil!"), 5, time.Time{}); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if err := recoverMissing(f.ctx, w, p); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.readSource(t, "docs/a.txt"); ok {
		t.Fatal("file restored from a replica that fails its checksum")
	}
	var state string
	if err := f.d.QueryRow(f.ctx, `SELECT state FROM slm_copies WHERE object_key = ? AND storage_id = ?`, key, f.destA).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "quarantined" {
		t.Fatalf("copy state = %q, want quarantined", state)
	}
}

func TestAutoRecoverKeepsFileThatReappeared(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	// Recreate the file outside ncclone, as a user would.
	src, err := f.fs.Backend(f.ctx, f.source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Write(f.ctx, "docs/a.txt", strings.NewReader("new"), 3, time.Time{}); err != nil {
		t.Fatal(err)
	}
	w := Worker{Queue: Queue{DB: f.d}, Files: f.fs}
	if err := recoverMissing(f.ctx, w, p); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.readSource(t, "docs/a.txt"); got != "new" {
		t.Fatalf("file = %q, want the reappeared \"new\"", got)
	}
}

func TestAutoRecoverReapprovedPriorities(t *testing.T) {
	for _, mode := range []string{"read", "restore", "removed"} {
		t.Run(mode, func(t *testing.T) {
			f, p := dropMirroredSource(t, true)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.d.Exec(f.ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec("UPDATE slm_policy_destinations SET priority=3 WHERE priority=1")
			exec("UPDATE slm_policy_destinations SET priority=1 WHERE priority=2")
			exec("UPDATE slm_policy_destinations SET priority=2 WHERE priority=3")
			exec("UPDATE slm_policies SET revision=revision+1,approved_revision=revision+1,destination_storage_id=?,destination_prefix='backup'", f.destB)
			dir, err := f.fs.Get(f.ctx, f.source, "docs")
			if err != nil {
				t.Fatal(err)
			}
			if children, err := f.fs.Children(f.ctx, dir); err != nil || len(children) != 1 {
				t.Fatalf("reapproved listing = %v, %v", children, err)
			}
			if mode == "removed" {
				if _, err := f.d.Exec(f.ctx, "DELETE FROM slm_policy_destinations WHERE storage_id=?", f.destA); err != nil {
					t.Fatal(err)
				}
			}
			var key string
			if err := f.d.QueryRow(f.ctx, "SELECT object_key FROM slm_copies WHERE storage_id=?", f.destB).Scan(&key); err != nil {
				t.Fatal(err)
			}
			b, err := f.fs.Backend(f.ctx, f.destB)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.Write(f.ctx, key, strings.NewReader("evil!"), 5, time.Time{}); err != nil {
				t.Fatal(err)
			}
			if mode == "read" {
				body, err := f.fs.Open(f.ctx, f.source, "docs/a.txt")
				if err != nil {
					t.Fatal(err)
				}
				defer body.Close()
				if data, err := io.ReadAll(body); err != nil || string(data) != "hello" {
					t.Fatalf("read %q, %v", data, err)
				}
			} else {
				if err := recoverMissing(f.ctx, Worker{Queue: Queue{DB: f.d}, Files: f.fs}, p); err != nil {
					t.Fatal(err)
				}
				got, ok := f.readSource(t, "docs/a.txt")
				if mode == "removed" {
					if ok {
						t.Fatal("restored removed replica")
					}
					requireMissingFromListing(t, f)
				} else if got != "hello" {
					t.Fatalf("restored %q", got)
				}
			}
			if f.verifiedCopies(t, f.destB) != 0 {
				t.Fatal("preferred corrupt copy skipped")
			}
		})
	}
}

func TestAutoRecoverSkipsRemovedHome(t *testing.T) {
	f, p := mirrorAndDropSource(t)
	if _, err := f.d.Exec(f.ctx, `UPDATE storages SET kind='removed' WHERE id=?`, f.source); err != nil {
		t.Fatal(err)
	}
	if err := recoverMissing(f.ctx, Worker{Queue: Queue{DB: f.d}, Files: f.fs}, p); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.readSource(t, "docs/a.txt"); ok {
		t.Fatal("restored files of a removed home")
	}
}
