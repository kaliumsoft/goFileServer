package slm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// etagTier has one tier job of a.txt with body ready to run, on a destination that returns ETags.
func etagTier(t *testing.T, mode, body string) (tierFixture, *etagStore) {
	t.Helper()
	f := newTier(t, nil)
	f.put(t, "a.txt", body, 11)
	s := f.useStore(t, mode)
	f.pass(t)
	f.age(t, tenDays)
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	return f, s
}

// The original is released after a tier copy, so that copy is read whatever its ETag says.
func TestETagTierCopyIsReadBack(t *testing.T) {
	for name, c := range map[string]struct {
		mode, body string
		opens      int
	}{
		"good":          {"", "one", 1},
		"multipart":     {"cubbit", large, 1},
		"misleading":    {"misleading", "one", 1},
		"copy reparted": {"reparted", "one", 2}, // the final ETag no longer proves it, so the final object is read too
	} {
		t.Run(name, func(t *testing.T) {
			f, s := etagTier(t, c.mode, c.body)
			f.copy(t)
			var method string
			if err := f.d.QueryRow(f.ctx, "SELECT method FROM slm_copies WHERE role='tier' AND state='verified'").Scan(&method); err != nil {
				t.Fatal(err)
			}
			if method != "sha256-readback" || s.opens != c.opens {
				t.Fatalf("method %s, %d downloads, want %d", method, s.opens, c.opens)
			}
			if err := f.w.tier(f.ctx); err != nil {
				t.Fatal(err)
			}
			if f.onSource("a.txt") || f.read(t, "a.txt") != c.body {
				t.Fatal("not moved")
			}
		})
	}
}

func TestETagTierKeepsOriginalOnBadCopy(t *testing.T) {
	for name, spoil := range map[string]func(*etagStore){
		"upload":           func(s *etagStore) { s.spoilWrite = true },
		"server-side copy": func(s *etagStore) { s.spoilCopy = true },
	} {
		t.Run(name, func(t *testing.T) {
			f, s := etagTier(t, "", "one")
			spoil(s)
			if ok, err := f.w.RunOnce(f.ctx, "test"); !ok || err == nil || !strings.Contains(err.Error(), "verification failed") {
				t.Fatal(ok, err)
			}
			if n := f.count(t, "SELECT COUNT(*) FROM slm_copies"); n != 0 {
				t.Fatalf("%d copies recorded", n)
			}
			if err := f.w.tier(f.ctx); err != nil {
				t.Fatal(err)
			}
			if !f.onSource("a.txt") || f.read(t, "a.txt") != "one" {
				t.Fatal("original gone")
			}
			if left, err := filepath.Glob(filepath.Join(f.fs.DataDir, "mirror-a", "*", "a.txt")); err != nil || len(left) != 0 {
				t.Fatal("bad object at the final name", left, err)
			}
		})
	}
}

// recheck_after and its defaults apply to tier copies too. A quarantined one is also read after a day at the latest.
func TestRecheckCoversTierCopies(t *testing.T) {
	f := newTier(t, nil)
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	id, _ := f.tierObject(t, "a.txt")
	age := func(d time.Duration) {
		t.Helper()
		f.exec(t, "UPDATE slm_copies SET checked_at=?", time.Now().Add(-d).Unix())
	}
	due := func(recheck map[string]time.Duration, old time.Duration, want bool) {
		t.Helper()
		age(old)
		w := f.w
		w.RecheckAfter = recheck
		ids, err := w.dueReplicas(f.ctx)
		if err != nil || (len(ids) == 1) != want {
			t.Fatalf("%s, recheck %v after %v: due %v, %v; want %v", f.state(t, id), recheck, old, ids, err, want)
		}
	}
	const day = 24 * time.Hour
	never := map[string]time.Duration{"": -1}
	for _, state := range []string{"verified", "quarantined"} {
		bad := state == "quarantined"
		f.exec(t, "UPDATE slm_copies SET state=?", state)
		f.exec(t, "UPDATE storages SET kind='local' WHERE id=?", f.destA)
		due(nil, 2*day, true)
		due(never, 2*day, bad)
		f.exec(t, "UPDATE storages SET kind='s3' WHERE id=?", f.destA)
		due(nil, 2*day, bad)
		due(nil, 366*day, true)
		due(nil, time.Hour, false)
		due(map[string]time.Duration{"s3": 30 * day}, 2*day, bad)
		due(map[string]time.Duration{"s3": day}, 2*day, true)
		due(map[string]time.Duration{"s3": time.Hour}, 2*time.Hour, true)
		due(never, 2*day, bad)
		due(never, time.Hour, false)
	}
	// The query for one copy decides the same way: the good object puts it back in use.
	f.exec(t, "UPDATE storages SET kind='local' WHERE id=?", f.destA)
	age(2 * day)
	w := f.w
	w.RecheckAfter = never
	if err := w.sampleReplica(f.ctx, id); err != nil || f.state(t, id) != "verified" {
		t.Fatal(f.state(t, id), err)
	}
	if _, err := os.Lstat(filepath.Join(f.fs.DataDir, "source", "a.txt")); err == nil {
		t.Fatal("the file was not moved, so no tier copy was checked")
	}
}

// A level of a tier can also hold moved files. Taking back a bad object must leave their records alone.
func TestETagDropWrongCopyKeepsMovedFiles(t *testing.T) {
	f := newTier(t, nil)
	f.pass(t)
	f.age(t, tenDays)
	f.pass(t)
	id, _ := f.tierObject(t, "a.txt")
	s := f.useStore(t, "")
	if err := s.put(f.ctx, "k", []byte("bad")); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO slm_tiered (storage_id,path,dir,copy_id,size,mtime,released,entered_at) VALUES (?,'k','',?,3,0,TRUE,0)`, f.destA, id)
	dst, err := f.fs.Backend(f.ctx, f.destA)
	if err != nil {
		t.Fatal(err)
	}
	if err := dropWrongCopy(f.ctx, f.d, dst, f.destA, "k"); err != nil {
		t.Fatal(err)
	}
	if found, err := exists(f.ctx, s, "k"); err != nil || found {
		t.Fatal("object left", err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM slm_tiered WHERE storage_id=?`, f.destA); n != 1 {
		t.Fatalf("%d rows of moved files, want 1", n)
	}
}
