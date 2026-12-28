package slm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"ncclone/internal/files"
	"ncclone/internal/storage"
)

// uploads counts what the slowStores of one test do.
type uploads struct {
	mu           sync.Mutex
	active, peak int
	writes       map[string]int // by content
}

func (u *uploads) running() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.active
}

func (u *uploads) total() (n int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, c := range u.writes {
		n += c
	}
	return n
}

// slowStore makes a local folder look like an object store whose uploads take time. It is safe for concurrent use.
type slowStore struct {
	storage.Backend
	u             *uploads
	delay         time.Duration
	before, after func(ctx context.Context, key string) error // around the storing of an upload
	copying       func(from, to string)                       // before a server-side copy
	copied        func(to string)                             // after a server-side copy
	removing      func(key string)
	opening       func(key string)
	statting      func(key string)
}

func (s *slowStore) Stat(ctx context.Context, p string) (storage.Info, error) {
	if s.statting != nil {
		s.statting(p)
	}
	return s.Backend.Stat(ctx, p)
}

// List answers for a file as an object store does.
func (s *slowStore) List(ctx context.Context, p string) ([]storage.Info, error) {
	return remote{Backend: s.Backend}.List(ctx, p)
}

func (s *slowStore) Write(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (storage.Info, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return storage.Info{}, err
	}
	s.u.mu.Lock()
	s.u.active++
	s.u.peak = max(s.u.peak, s.u.active)
	s.u.writes[string(data)]++
	s.u.mu.Unlock()
	defer func() {
		s.u.mu.Lock()
		s.u.active--
		s.u.mu.Unlock()
	}()
	if s.before != nil {
		if err := s.before(ctx, p); err != nil {
			return storage.Info{}, err
		}
	}
	select {
	case <-ctx.Done():
		return storage.Info{}, ctx.Err()
	case <-time.After(s.delay):
	}
	if err := mkdirParents(ctx, s.Backend, p); err != nil {
		return storage.Info{}, err
	}
	info, err := s.Backend.Write(ctx, p, bytes.NewReader(data), size, mtime)
	if err == nil && s.after != nil {
		err = s.after(ctx, p)
	}
	return info, err
}

func (s *slowStore) Copy(ctx context.Context, from, to string) error {
	if err := mkdirParents(ctx, s.Backend, to); err != nil {
		return err
	}
	if s.copying != nil {
		s.copying(from, to)
	}
	err := s.Backend.Copy(ctx, from, to)
	if err == nil && s.copied != nil {
		s.copied(to)
	}
	return err
}

func (s *slowStore) Open(ctx context.Context, p string) (io.ReadSeekCloser, error) {
	if s.opening != nil {
		s.opening(p)
	}
	return s.Backend.Open(ctx, p)
}

func (s *slowStore) Remove(ctx context.Context, p string) error {
	if s.removing != nil {
		s.removing(p)
	}
	return s.Backend.Remove(ctx, p)
}

// wrapBackend replaces a storage's backend, below the view of moved files that files.Service wraps around it.
func wrapBackend(t *testing.T, f mirrorFixture, id int64, wrap func(storage.Backend) storage.Backend) {
	t.Helper()
	b, err := f.fs.Backend(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// The view cannot be given another backend from here, and only a test needs that.
	v := reflect.ValueOf(b).Elem().FieldByName("Backend")
	reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem().Set(reflect.ValueOf(wrap(files.Raw(b))))
}

func useSlow(t *testing.T, f reuseFixture, id int64, u *uploads, delay time.Duration) *slowStore {
	t.Helper()
	s := &slowStore{u: u, delay: delay}
	wrapBackend(t, f.mirrorFixture, id, func(b storage.Backend) storage.Backend { s.Backend = b; return s })
	return s
}

// slowSource runs hook whenever a source file is opened; unlike a destination wrapper it keeps the mirror local.
type slowSource struct {
	storage.Backend
	hook func()
}

func (s slowSource) Open(ctx context.Context, p string) (io.ReadSeekCloser, error) {
	s.hook()
	return s.Backend.Open(ctx, p)
}

// queued returns a fixture with n files waiting for destA, and for destB too when both.
func queued(t *testing.T, n int, both bool) (reuseFixture, Worker, *uploads) {
	t.Helper()
	f := newReuseFixture(t)
	for i := range n {
		f.put(t, fmt.Sprintf("%02d.txt", i), fmt.Sprintf("body %02d", i), 10)
	}
	w := f.enqueue(t)
	if both {
		g := f
		p, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", DestinationID: f.destB})
		if err != nil {
			t.Fatal(err)
		}
		g.p = p
		g.enqueue(t)
	}
	return f, w, &uploads{writes: map[string]int{}}
}

func (f reuseFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.d.Exec(f.ctx, query, args...); err != nil {
		t.Error(err)
	}
}

func (f reuseFixture) count(t *testing.T, query string, args ...any) (n int) {
	t.Helper()
	if err := f.d.QueryRow(f.ctx, query, args...).Scan(&n); err != nil {
		t.Error(err)
	}
	return n
}

// wantAllOnce checks that n files were each uploaded once, claimed once and recorded, and that nothing is left staged.
func wantAllOnce(t *testing.T, f reuseFixture, u *uploads, n int) {
	t.Helper()
	if len(u.writes) != n || u.total() != n {
		t.Fatalf("uploads %v, want %d files once", u.writes, n)
	}
	done := f.count(t, "SELECT COUNT(*) FROM slm_jobs WHERE state='done' AND attempts=1")
	if copies := f.verifiedCopies(t, f.destA); done != n || copies != n {
		t.Fatalf("%d jobs done at the first attempt, %d copies, want %d", done, copies, n)
	}
	wantNoStaging(t, f)
}

func wantNoStaging(t *testing.T, f reuseFixture) {
	t.Helper()
	left, err := os.ReadDir(filepath.Join(f.dir, stagingDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) || len(left) != 0 {
		t.Fatal("staged objects left", left, err)
	}
}

// competitor tries to claim as another process would, and fails the test if it gets a job.
func competitor(t *testing.T, f reuseFixture) {
	job, err := (Queue{DB: f.d}).Claim(f.ctx, "other", time.Minute)
	if err != nil || job != nil {
		t.Error("a claimed job could be claimed again", job, err)
	}
}

// Many copies together take much longer than the lease, and each is recorded before the next is uploaded.
func TestParallelCopiesOutlastLease(t *testing.T) {
	for _, n := range []int{1, 3} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f, w, u := queued(t, 9, false)
			s := useSlow(t, f, f.destA, u, 400*time.Millisecond)
			if n == 1 {
				s.before = func(context.Context, string) error {
					if have, want := f.verifiedCopies(t, f.destA), u.total()-1; have != want {
						t.Errorf("%d copies recorded when upload %d started", have, want+1)
					}
					return nil
				}
			}
			w.Lease, w.Parallel = time.Second, n
			w.drain(f.ctx, "test")
			wantAllOnce(t, f, u, 9)
		})
	}
}

func TestParallelRenewsLeaseDuringUpload(t *testing.T) {
	f, w, u := queued(t, 1, false)
	useSlow(t, f, f.destA, u, 0).before = func(context.Context, string) error {
		time.Sleep(2500 * time.Millisecond)
		competitor(t, f)
		return nil
	}
	w.Lease = time.Second
	w.drain(f.ctx, "test")
	wantAllOnce(t, f, u, 1)
}

func TestParallelRenewsLeaseInLocalBatch(t *testing.T) {
	f, w, _ := queued(t, 4, false)
	opened := 0
	wrapBackend(t, f.mirrorFixture, f.source, func(b storage.Backend) storage.Backend {
		return slowSource{b, func() {
			opened++
			time.Sleep(800 * time.Millisecond)
			if opened == 4 {
				competitor(t, f)
				if n := f.verifiedCopies(t, f.destA); n != 0 {
					t.Error("local copies were not batched:", n, "recorded")
				}
			}
		}}
	})
	w.Lease, w.Parallel = time.Second, 3
	w.drain(f.ctx, "test")
	done := f.count(t, "SELECT COUNT(*) FROM slm_jobs WHERE state='done' AND attempts=1")
	if opened != 4 || done != 4 || f.verifiedCopies(t, f.destA) != 4 {
		t.Fatalf("%d copies written, %d done at the first attempt, want 4", opened, done)
	}
}

// Another owner takes the job while it is copied, at different points. Nothing may be recorded and the other owner's
// object, here under the same name, must stay.
func TestParallelLostLease(t *testing.T) {
	steal := func(t *testing.T, f reuseFixture) {
		f.exec(t, "UPDATE slm_jobs SET lease_owner='other', fence=fence+1, lease_until=?", time.Now().Add(time.Hour).Unix())
	}
	for name, c := range map[string]struct {
		lease time.Duration
		setup func(t *testing.T, f reuseFixture, s *slowStore, object *string)
	}{
		"during the upload": {time.Second, func(t *testing.T, f reuseFixture, s *slowStore, object *string) {
			s.before = func(ctx context.Context, key string) error {
				*object = key
				f.place(t, key, "theirs")
				steal(t, f)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(5 * time.Second):
					t.Error("work was not cancelled")
					return errors.New("not cancelled")
				}
			}
		}},
		"before the commit": {0, func(t *testing.T, f reuseFixture, s *slowStore, object *string) {
			s.after = func(_ context.Context, key string) error {
				*object = key
				steal(t, f)
				return nil
			}
		}},
		"during the server-side copy": {0, func(t *testing.T, f reuseFixture, s *slowStore, object *string) {
			s.copied = func(to string) {
				*object = to
				steal(t, f)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f, w, u := queued(t, 1, false)
			s := useSlow(t, f, f.destA, u, 0)
			var object string
			c.setup(t, f, s, &object)
			w.Lease = c.lease
			w.drain(f.ctx, "test")
			if n := f.verifiedCopies(t, f.destA); n != 0 {
				t.Fatalf("%d copies recorded", n)
			}
			if n := f.count(t, "SELECT COUNT(*) FROM slm_jobs WHERE state='running' AND lease_owner='other' AND last_error=''"); n != 1 {
				t.Fatal("the other owner's job was changed")
			}
			if _, err := os.Stat(filepath.Join(f.dir, object)); err != nil || object == "" {
				t.Fatal("the other owner's object is gone", object, err)
			}
		})
	}
}

// A job of a dead process becomes claimable after its lease, and renewal cannot revive a finished one.
func TestParallelLeaseExpiresWithoutRenewal(t *testing.T) {
	f, w, _ := queued(t, 1, false)
	q := w.Queue
	dead, err := q.Claim(f.ctx, "dead", time.Second)
	if err != nil || dead == nil {
		t.Fatal(dead, err)
	}
	competitor(t, f)
	time.Sleep(2100 * time.Millisecond)
	again, err := q.Claim(f.ctx, "next", time.Minute)
	if err != nil || again == nil || again.ID != dead.ID {
		t.Fatal(again, err)
	}
	if ours, err := q.renew(f.ctx, dead, time.Minute); err != nil || ours {
		t.Fatal("the dead claim was renewed", ours, err)
	}
	if err := q.Complete(f.ctx, again); err != nil {
		t.Fatal(err)
	}
	if ours, err := q.renew(f.ctx, again, time.Minute); err != nil || ours {
		t.Fatal("a finished job was renewed", ours, err)
	}
}

func TestParallelLimit(t *testing.T) {
	for _, n := range []int{0, 1, 3} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f, w, u := queued(t, 9, false)
			useSlow(t, f, f.destA, u, 200*time.Millisecond)
			w.Parallel = n
			w.drain(f.ctx, "test")
			if u.peak != max(n, 1) {
				t.Fatalf("%d uploads at once, want %d", u.peak, max(n, 1))
			}
			wantAllOnce(t, f, u, 9)
		})
	}
}

func TestParallelNeverOverlaps(t *testing.T) {
	for name, c := range map[string]struct {
		files  int
		both   bool
		change string
	}{
		"same source":     {1, true, ""},
		"same object key": {2, false, "UPDATE slm_jobs SET object_key='one/name'"},
	} {
		t.Run(name, func(t *testing.T) {
			f, w, u := queued(t, c.files, c.both)
			useSlow(t, f, f.destA, u, 300*time.Millisecond)
			useSlow(t, f, f.destB, u, 300*time.Millisecond)
			if c.change != "" {
				f.exec(t, c.change)
			}
			w.Parallel = 3
			w.drain(f.ctx, "test")
			if u.peak != 1 || u.total() != 2 || f.count(t, "SELECT COUNT(*) FROM slm_jobs WHERE state='done'") != 2 {
				t.Fatalf("%d uploads at once, %d in all", u.peak, u.total())
			}
		})
	}
}

func TestParallelDeleteRunsAlone(t *testing.T) {
	for _, action := range []string{"delete", "break"} {
		t.Run(action, func(t *testing.T) {
			f, w, u := queued(t, 6, false)
			s := useSlow(t, f, f.destA, u, 0)
			// Uploads of different lengths: others are still running when a slot comes free for the delete.
			s.before = func(context.Context, string) error {
				time.Sleep(time.Duration(u.total()) * 150 * time.Millisecond)
				return nil
			}
			removed := false
			s.removing = func(key string) {
				if key != "victim" {
					return
				}
				removed = true
				if n := u.running(); n != 0 {
					t.Errorf("%s ran beside %d uploads", action, n)
				}
			}
			var generation int64
			if err := f.d.QueryRow(f.ctx, "SELECT MIN(generation_id) FROM slm_jobs").Scan(&generation); err != nil {
				t.Fatal(err)
			}
			// Of the same policy, so that it is claimed after the copies, by its higher id.
			if _, err := w.Queue.EnqueueForPolicy(f.ctx, generation, f.destA, 1, f.p.ID, action, "victim", "victim"); err != nil {
				t.Fatal(err)
			}
			w.Parallel = 3
			w.drain(f.ctx, "test")
			if !removed || f.verifiedCopies(t, f.destA) != 6 {
				t.Fatal("removed", removed, f.verifiedCopies(t, f.destA))
			}
		})
	}
}

func TestParallelFailingDestination(t *testing.T) {
	f, w, u := queued(t, 8, true)
	var attempts atomic.Int32
	useSlow(t, f, f.destA, u, 50*time.Millisecond).before = func(context.Context, string) error {
		attempts.Add(1)
		return errors.New("store is down")
	}
	useSlow(t, f, f.destB, u, 50*time.Millisecond)
	w.Parallel = 3
	w.drain(f.ctx, "test")
	if a, b := f.verifiedCopies(t, f.destA), f.verifiedCopies(t, f.destB); a != 0 || b != 8 {
		t.Fatalf("%d and %d copies, want 0 and 8", a, b)
	}
	// The cached ids of the failed destination are dropped: only the uploads already under way are attempts on it.
	if n := attempts.Load(); n > 3 {
		t.Fatalf("%d attempts on a failed destination, want at most 3", n)
	}
}

func TestParallelCancel(t *testing.T) {
	f, w, u := queued(t, 6, false)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	useSlow(t, f, f.destA, u, time.Minute).before = func(context.Context, string) error {
		if u.running() == 3 {
			cancel()
		}
		return nil
	}
	w.Parallel, w.Lease = 3, time.Second
	before := runtime.NumGoroutine()
	start := time.Now()
	w.drain(ctx, "test")
	if d := time.Since(start); d > 5*time.Second || u.total() != 3 {
		t.Fatal("drain took", d, "uploads", u.total())
	}
	for i := 0; runtime.NumGoroutine() > before && i < 100; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutines %d, before %d", after, before)
	}
	time.Sleep(2100 * time.Millisecond) // the leases are no longer renewed
	if job, err := w.Queue.Claim(f.ctx, "next", time.Minute); err != nil || job == nil || job.Attempts != 2 {
		t.Fatal(job, err)
	}
}

// exactStore can also remove one object without those below its name, as S3 can.
type exactStore struct{ *slowStore }

func (s exactStore) RemoveObject(ctx context.Context, p string) error {
	return s.slowStore.Backend.Remove(ctx, p)
}

// Remove is recursive: taking back a copy with it would delete unrelated objects below the name.
func TestPauseDuringPublishRemovesOnlyItsObject(t *testing.T) {
	f, w, u := queued(t, 1, false)
	var key string
	if err := f.d.QueryRow(f.ctx, "SELECT object_key FROM slm_jobs").Scan(&key); err != nil {
		t.Fatal(err)
	}
	s := useSlow(t, f, f.destA, u, 0)
	paused := false
	s.copied = func(string) {
		paused = true
		if err := SetPolicyEnabled(f.ctx, f.d, int64(f.count(t, "SELECT id FROM slm_policies")), false); err != nil {
			t.Error(err)
		}
	}
	s.removing = func(p string) {
		if p == key {
			t.Errorf("recursive removal of %s", p)
		}
	}
	wrapBackend(t, f.mirrorFixture, f.destA, func(storage.Backend) storage.Backend { return exactStore{s} })
	w.drain(f.ctx, "test")
	if !paused {
		t.Fatal("nothing was published")
	}
	if _, err := s.Backend.Stat(f.ctx, key); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("the unrecorded object stayed", err)
	}
}

func TestParallelPause(t *testing.T) {
	pause := func(t *testing.T, f reuseFixture) {
		rows, err := f.d.Query(f.ctx, "SELECT id FROM slm_policies")
		if err != nil {
			t.Error(err)
			return
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Error(err)
			}
			ids = append(ids, id)
		}
		rows.Close()
		for _, id := range ids {
			if err := SetPolicyEnabled(f.ctx, f.d, id, false); err != nil {
				t.Error(err)
			}
		}
	}
	t.Run("while the slots are full", func(t *testing.T) {
		f, w, u := queued(t, 6, false)
		var once sync.Once
		paused := make(chan struct{})
		useSlow(t, f, f.destA, u, 100*time.Millisecond).before = func(context.Context, string) error {
			if u.running() == 2 {
				once.Do(func() { pause(t, f); close(paused) })
			}
			<-paused
			return nil
		}
		w.Parallel = 2
		w.drain(f.ctx, "test")
		if u.total() != 2 {
			t.Fatal("uploads started", u.total())
		}
	})
	t.Run("while a claimed job waits", func(t *testing.T) {
		f, w, u := queued(t, 1, true)
		before := func(context.Context, string) error {
			// The copy to the other destination is claimed and waits for this one of the same source.
			for i := 0; f.count(t, "SELECT COUNT(*) FROM slm_jobs WHERE state='running'") != 2 && i < 500; i++ {
				time.Sleep(10 * time.Millisecond)
			}
			pause(t, f)
			return nil
		}
		useSlow(t, f, f.destA, u, 0).before = before
		useSlow(t, f, f.destB, u, 0).before = before
		w.Parallel = 2
		w.drain(f.ctx, "test")
		if u.total() != 1 {
			t.Fatal("uploads started", u.total())
		}
		if n := f.count(t, "SELECT COUNT(*) FROM slm_jobs WHERE state='running'"); n != 0 {
			t.Fatal(n, "jobs left running")
		}
	})
}

// A tier job releases the original afterwards, so it is never one of several running uploads.
func TestParallelTierRunsAlone(t *testing.T) {
	f := newTier(t, nil)
	for i := range 5 {
		f.put(t, fmt.Sprintf("%02d.txt", i), fmt.Sprintf("body %02d", i), 10)
	}
	f.pass(t)
	f.age(t, tenDays)
	// The mirror has files of its own, too new for the tier: jobs of one source file never run together anyway.
	if _, err := f.fs.Mkdir(f.ctx, f.source, "m"); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		f.put(t, fmt.Sprintf("m/%02d.txt", i), fmt.Sprintf("mirrored %02d", i), 10)
	}
	mirror, err := SavePolicy(f.ctx, f.d, Policy{Action: "mirror", SourceScope: "any", DestinationID: f.destB, PathPrefix: "m"})
	if err != nil {
		t.Fatal(err)
	}
	w := reuseFixture{mirrorFixture: f.mirrorFixture, p: mirror}.enqueue(t)
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	// The tier jobs become ready only after the first claims, so they are claimed while copies are still uploading.
	f.exec(t, "UPDATE slm_jobs SET next_run=? WHERE action='tier' AND state='pending'", time.Now().Add(time.Hour).Unix())
	var ready sync.Once
	copies, tiers := &uploads{writes: map[string]int{}}, &uploads{writes: map[string]int{}}
	// Uploads of different lengths: others are still running when a slot comes free for a tier job.
	useSlow(t, reuseFixture{mirrorFixture: f.mirrorFixture}, f.destB, copies, 0).before = func(context.Context, string) error {
		if n := tiers.running(); n != 0 {
			t.Error("a copy ran beside a tier job")
		}
		ready.Do(func() { f.exec(t, "UPDATE slm_jobs SET next_run=0 WHERE action='tier' AND state='pending'") })
		time.Sleep(time.Duration(copies.total()) * 150 * time.Millisecond)
		return nil
	}
	useSlow(t, reuseFixture{mirrorFixture: f.mirrorFixture}, f.destA, tiers, 50*time.Millisecond).before = func(context.Context, string) error {
		if n := copies.running(); n != 0 {
			t.Errorf("a tier job ran beside %d copies", n)
		}
		return nil
	}
	w.Parallel = 3
	w.drain(f.ctx, "test")
	if copies.total() != 6 || tiers.total() != 6 || copies.peak != 3 || f.count(t, "SELECT COUNT(*) FROM slm_copies WHERE role='tier' AND state='verified'") != 6 {
		t.Fatal("copies", copies.total(), copies.peak, "tier", tiers.total())
	}
}

// Upload and read-back of a tier job each take longer than the lease. The job runs once, and the original stays until
// the copy is recorded.
func TestParallelTierOutlastsLease(t *testing.T) {
	f := newTier(t, nil)
	f.pass(t)
	f.age(t, tenDays)
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	r := reuseFixture{mirrorFixture: f.mirrorFixture}
	u := &uploads{writes: map[string]int{}}
	s := useSlow(t, r, f.destA, u, 0)
	s.before = func(context.Context, string) error {
		time.Sleep(2500 * time.Millisecond)
		competitor(t, r)
		return nil
	}
	readBack := 0
	s.opening = func(key string) {
		if !strings.Contains(key, stagingDir) || readBack > 0 {
			return
		}
		readBack++
		time.Sleep(2500 * time.Millisecond)
		competitor(t, r)
		if err := f.w.tier(f.ctx); err != nil {
			t.Error(err)
		}
		if !f.onSource("a.txt") {
			t.Error("the original was released before the copy was recorded")
		}
	}
	w := f.w
	w.Lease = time.Second
	w.drain(f.ctx, "test")
	if readBack != 1 || u.total() != 1 || f.count(t, "SELECT COUNT(*) FROM slm_jobs WHERE action='tier' AND state='done' AND attempts=1") != 1 ||
		f.count(t, "SELECT COUNT(*) FROM slm_copies WHERE role='tier' AND state='verified'") != 1 || !f.onSource("a.txt") {
		t.Fatal("read-backs", readBack, "uploads", u.total())
	}
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	if f.onSource("a.txt") || f.read(t, "a.txt") != "one" {
		t.Fatal("not moved")
	}
}

// meet returns a func that holds each caller until n of them wait at once, or gives up after a while. met reports
// whether that happened.
func meet(n int, wait time.Duration) (arrive func(), met func() bool) {
	var mu sync.Mutex
	waiting, done := 0, false
	all := make(chan struct{})
	return func() {
			mu.Lock()
			if waiting++; waiting == n && !done {
				done = true
				close(all)
			}
			mu.Unlock()
			select {
			case <-all:
			case <-time.After(wait):
				mu.Lock()
				waiting--
				mu.Unlock()
			}
		}, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return done
		}
}

func label(f reuseFixture, name string) string {
	return fmt.Sprintf("storage-%d/%s", f.source, name)
}

// wantRows checks that n copies are recorded and that the object of each holds the content of its version.
func wantRows(t *testing.T, f reuseFixture, n int) {
	t.Helper()
	rows, err := f.d.Query(f.ctx, "SELECT c.object_key, g.sha256 FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id WHERE c.state='verified'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var key, want string
		if err := rows.Scan(&key, &want); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(f.dir, key))
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != want {
			t.Errorf("%s holds %q, %v: not the content of its row", key, data, err)
		}
		seen++
	}
	if err := rows.Err(); err != nil || seen != n {
		t.Fatalf("%d copies recorded, want %d: %v", seen, n, err)
	}
}

func TestParallelPublishesTogether(t *testing.T) {
	f, w, u := queued(t, 6, false)
	arrive, met := meet(3, 5*time.Second)
	useSlow(t, f, f.destA, u, 0).copying = func(string, string) { arrive() }
	w.Parallel = 3
	w.drain(f.ctx, "test")
	if !met() {
		t.Error("server-side copies did not overlap")
	}
	wantAllOnce(t, f, u, 6)
	wantRows(t, f, 6)
}

func TestParallelAdoptsTogether(t *testing.T) {
	f, w, u := queued(t, 3, false)
	for i := range 3 {
		f.place(t, label(f, fmt.Sprintf("%02d.txt", i)), fmt.Sprintf("body %02d", i))
	}
	arrive, met := meet(3, 5*time.Second)
	var mu sync.Mutex
	stats := map[string]int{}
	useSlow(t, f, f.destA, u, 0).statting = func(key string) {
		mu.Lock()
		stats[key]++
		adopting := stats[key] == 2 // the first compares the file, without a lock
		mu.Unlock()
		if adopting {
			arrive()
		}
	}
	w.Parallel = 3
	w.drain(f.ctx, "test")
	if !met() {
		t.Error("files were not adopted at the same time")
	}
	if u.total() != 0 {
		t.Error("uploads", u.writes)
	}
	wantRows(t, f, 3)
}

func TestParallelReserve(t *testing.T) {
	release, ok := reserve("a/b")
	if !ok {
		t.Fatal("free name refused")
	}
	for _, name := range []string{"a/b", "a/b/c", "a"} {
		if other, ok := reserve(name); ok {
			other()
			t.Error("reserved beside a/b:", name)
		}
	}
	for _, name := range []string{"a/bc", "a/c", "b"} {
		other, ok := reserve(name)
		if !ok {
			t.Error("refused beside a/b:", name)
			continue
		}
		other()
	}
	release()
	again, ok := reserve("a/b/c")
	if !ok {
		t.Fatal("released name refused")
	}
	again()
}

// Two publishes of one name, which the worker never starts itself.
func TestParallelPublishOneName(t *testing.T) {
	f, w, u := queued(t, 2, false)
	s := useSlow(t, f, f.destA, u, 0)
	f.exec(t, "UPDATE slm_jobs SET object_key='one/name'")
	// Both arrive only if two copies to the name are in flight at once.
	arrive, met := meet(2, time.Second)
	s.copying = func(_, to string) {
		if to == "one/name" {
			arrive()
		}
	}
	var jobs []*Job
	var states []copyState
	for range 2 {
		job, err := w.Queue.Claim(f.ctx, "test", time.Minute)
		if err != nil || job == nil {
			t.Fatal(job, err)
		}
		st, err := w.copyStage(f.ctx, job)
		if err != nil {
			t.Fatal(err)
		}
		jobs, states = append(jobs, job), append(states, st)
	}
	var wg sync.WaitGroup
	for i := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := w.commit(f.ctx, jobs[i], states[i]); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if met() {
		t.Error("two copies to one name were in flight")
	}
	wantRows(t, f, 2)
}

// An older version or an unknown file at the target is moved away while no other copy is in flight.
func TestParallelReplacesAlone(t *testing.T) {
	for name, older := range map[string]bool{"older version": true, "unknown file": false} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			u := &uploads{writes: map[string]int{}}
			if older {
				f.put(t, "00.txt", "old", 10)
				if err := f.runMirror(t, f.p); err != nil {
					t.Fatal(err)
				}
			} else {
				f.place(t, label(f, "00.txt"), "theirs")
			}
			f.put(t, "00.txt", "new body", 11)
			for i := 1; i < 6; i++ {
				f.put(t, fmt.Sprintf("%02d.txt", i), fmt.Sprintf("body %02d", i), 10)
			}
			w := f.enqueue(t)
			s := useSlow(t, f, f.destA, u, 0)
			var mu sync.Mutex
			flying, moving, moves := 0, false, 0
			s.copying = func(_, to string) {
				move := strings.HasPrefix(to, versionsDir+"/")
				mu.Lock()
				if moving || move && flying != 0 {
					t.Error("a copy ran beside the move of an existing object")
				}
				flying++
				if move {
					moving = true
					moves++
				}
				mu.Unlock()
				if move {
					time.Sleep(500 * time.Millisecond)
				} else {
					time.Sleep(100 * time.Millisecond)
				}
			}
			s.copied = func(to string) {
				mu.Lock()
				defer mu.Unlock()
				flying--
				if strings.HasPrefix(to, versionsDir+"/") {
					moving = false
				}
			}
			w.Parallel = 3
			w.drain(f.ctx, "test")
			if moves != 1 {
				t.Fatal("moves to .versions", moves)
			}
			f.wantFile(t, label(f, "00.txt"), "new body")
			kept, err := filepath.Glob(filepath.Join(f.dir, versionsDir, label(f, "00.txt")) + ".*")
			if err != nil || len(kept) != 1 {
				t.Fatal("kept", kept, err)
			}
			want := "theirs"
			if older {
				want = "old"
			}
			if data, err := os.ReadFile(kept[0]); err != nil || string(data) != want {
				t.Fatalf("kept %q, %v", data, err)
			}
			wantNoStaging(t, f)
		})
	}
}

func TestParallelFollowAndPurgeWaitForPublish(t *testing.T) {
	f := newReuseFixture(t)
	f.put(t, "a.txt", "renamed", 10)
	f.put(t, "c.txt", "purged", 10)
	if err := f.runMirror(t, f.p); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "UPDATE slm_copies SET deleted_at=1 WHERE object_key=?", label(f, "c.txt"))
	gone := mirrored{dst: f.destA, key: label(f, "c.txt")}
	if err := f.d.QueryRow(f.ctx, "SELECT id,generation_id FROM slm_copies WHERE object_key=?", gone.key).Scan(&gone.id, &gone.generation); err != nil {
		t.Fatal(err)
	}
	f.put(t, "b.txt", "published", 11)
	w := f.enqueue(t)
	// After the plan, so that only b.txt has a job to run.
	e, err := f.fs.Get(f.ctx, f.source, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.fs.MoveTo(f.ctx, e, f.source, "d.txt", false); err != nil {
		t.Fatal(err)
	}
	s := useSlow(t, f, f.destA, &uploads{writes: map[string]int{}}, 0)
	var publishing atomic.Bool
	var wg sync.WaitGroup
	s.copying = func(_, to string) {
		if to != label(f, "b.txt") {
			if publishing.Load() {
				t.Error("moved beside a publish")
			}
			return
		}
		publishing.Store(true)
		for name, run := range map[string]func() error{
			"follow": func() error { return w.followSources(f.ctx) },
			"purge":  func() error { return w.purge(f.ctx, gone) },
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := run(); err != nil {
					t.Error(name, err)
				}
			}()
		}
		time.Sleep(500 * time.Millisecond)
	}
	s.copied = func(to string) {
		if to == label(f, "b.txt") {
			publishing.Store(false)
		}
	}
	s.removing = func(key string) {
		if (key == gone.key || key == label(f, "a.txt")) && f.count(t, "SELECT COUNT(*) FROM slm_copies WHERE object_key=?", label(f, "b.txt")) != 1 {
			t.Error("removed before the publish was recorded:", key)
		}
	}
	w.Parallel = 3
	w.drain(f.ctx, "test")
	wg.Wait()
	f.wantFile(t, label(f, "d.txt"), "renamed")
	f.wantFile(t, label(f, "b.txt"), "published")
	if _, err := os.Stat(filepath.Join(f.dir, gone.key)); !errors.Is(err, os.ErrNotExist) {
		t.Error("not purged", err)
	}
	wantRows(t, f, 2)
}

// A copy that is wrong or no longer wanted is taken back while its name is still held.
func TestParallelTakesBackSharedCopy(t *testing.T) {
	for name, spoil := range map[string]bool{"wrong copy": true, "stale job": false} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t)
			f.put(t, "a.txt", "other", 10)
			if err := f.runMirror(t, f.p); err != nil {
				t.Fatal(err)
			}
			f.put(t, "b.txt", "hello", 10)
			w := f.enqueue(t)
			s := useSlow(t, f, f.destA, &uploads{writes: map[string]int{}}, 0)
			final, removed := label(f, "b.txt"), false
			s.copied = func(to string) {
				if spoil {
					f.place(t, to, "spoiled!")
				} else {
					f.exec(t, "UPDATE slm_policies SET enabled=FALSE")
				}
			}
			s.removing = func(key string) {
				if key != final {
					return
				}
				removed = true
				if release, ok := reserve(key); ok {
					release()
					t.Error("removed after the name was released")
				}
				if moveMu.TryLock() {
					moveMu.Unlock()
					t.Error("removed after moveMu was released")
				}
			}
			w.Parallel = 3
			w.drain(f.ctx, "test")
			if _, err := os.Stat(filepath.Join(f.dir, final)); !removed || !errors.Is(err, os.ErrNotExist) {
				t.Fatal("left at the final name", removed, err)
			}
			wantRows(t, f, 1)
		})
	}
}

// Only a mirror copy to an object store shares moveMu. A tier copy, whose original is released afterwards, and a copy
// to a local folder, which a rename would overwrite, are published alone.
func TestParallelPublishesAlone(t *testing.T) {
	for _, name := range []string{"tier", "local mirror"} {
		t.Run(name, func(t *testing.T) {
			var f reuseFixture
			var w Worker
			if name == "tier" {
				tiered := newTier(t, nil)
				tiered.pass(t)
				tiered.age(t, tenDays)
				if err := tiered.w.tier(tiered.ctx); err != nil {
					t.Fatal(err)
				}
				f, w = reuseFixture{mirrorFixture: tiered.mirrorFixture}, tiered.w
				useSlow(t, f, f.destA, &uploads{writes: map[string]int{}}, 0)
			} else {
				f, w, _ = queued(t, 1, false)
			}
			moveMu.RLock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				w.drain(f.ctx, "test")
			}()
			select {
			case <-done:
				t.Error("published beside a holder of the shared lock")
			case <-time.After(3 * time.Second):
			}
			moveMu.RUnlock()
			<-done
			if n := f.verifiedCopies(t, f.destA); n != 1 {
				t.Fatal("copies", n)
			}
		})
	}
}
