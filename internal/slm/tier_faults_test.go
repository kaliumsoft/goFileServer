//go:build unix

package slm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"ncclone/internal/files"
)

// These tests break every kind of tier move. They check that the content stays readable, that no unverified bytes take
// the place of a file, and that the move finishes once the cause is gone.

// newTwoTiers has a.txt on the source, an approved whole-storage policy with two tiers, and a storage lock.
func newTwoTiers(t *testing.T) tierFixture {
	t.Helper()
	f := newTier(t, nil)
	var mu sync.Mutex
	f.fs.Lock = func(context.Context, int64) (func(), error) { mu.Lock(); return mu.Unlock, nil }
	f.approve(t, Destination{StorageID: f.destA, Priority: 1, IdleDays: 10}, Destination{StorageID: f.destB, Priority: 2, IdleDays: 30})
	return f
}

// newDrain is newTwoTiers with a.txt on the first tier.
func newDrain(t *testing.T) tierFixture {
	t.Helper()
	f := newTwoTiers(t)
	f.idle(t, 10)
	f.placed(t, "a.txt", f.destA)
	return f
}

// tierMove is one way to move a.txt between the source, the first tier (destA) and the second tier (destB).
type tierMove struct {
	setup func(*testing.T) tierFixture
	start func(*testing.T, tierFixture)
	ends  func(tierFixture) (from, to int64)
	run   func(tierFixture, context.Context) error // goes as far as it can
	end   func(*testing.T, tierFixture)            // finishes the move once nothing is broken any more
}

var tierMoves = map[string]tierMove{
	"source to first tier": {
		setup: newTwoTiers,
		start: func(t *testing.T, f tierFixture) { f.age(t, 10*day) },
		ends:  func(f tierFixture) (int64, int64) { return f.source, f.destA },
		run:   forward,
		end:   func(t *testing.T, f tierFixture) { f.finishForward(t); f.placed(t, "a.txt", f.destA) },
	},
	"first to second tier": {
		setup: newDrain,
		start: func(t *testing.T, f tierFixture) {
			f.age(t, 30*day)
			f.exec(t, `UPDATE slm_tiered SET entered_at = entered_at - ?`, 30*day)
		},
		ends: func(f tierFixture) (int64, int64) { return f.destA, f.destB },
		run:  forward,
		end:  func(t *testing.T, f tierFixture) { f.finishForward(t); f.placed(t, "a.txt", f.destB) },
	},
	"drain to the source": {
		setup: newDrain,
		start: func(t *testing.T, f tierFixture) { f.startDrain(t, 0) },
		ends:  func(f tierFixture) (int64, int64) { return f.destA, f.source },
		run:   passes,
		end:   func(t *testing.T, f tierFixture) { f.finishDrain(t); f.placed(t, "a.txt", f.source); f.emptied(t) },
	},
	"drain to the next tier": {
		setup: newDrain,
		start: func(t *testing.T, f tierFixture) { f.startDrain(t, f.destB) },
		ends:  func(f tierFixture) (int64, int64) { return f.destA, f.destB },
		run:   passes,
		end:   func(t *testing.T, f tierFixture) { f.finishDrain(t); f.placed(t, "a.txt", f.destB); f.emptied(t) },
	},
	"source migration": {
		setup: newDrain,
		start: func(t *testing.T, f tierFixture) { f.startMigration(t) },
		ends:  func(f tierFixture) (int64, int64) { return f.source, f.destA },
		run:   passes,
		end:   func(t *testing.T, f tierFixture) { f.finishMigration(t) },
	},
}

// forward runs one round of a move to the next tier: queue, copy, release.
func forward(f tierFixture, ctx context.Context) error {
	queued := f.w.tier(ctx)
	_, copied := f.w.RunOnce(ctx, "stopped")
	return errors.Join(queued, copied, f.w.tier(ctx))
}

func passes(f tierFixture, ctx context.Context) error {
	return errors.Join(f.w.tier(ctx), f.w.tier(ctx), f.w.tier(ctx))
}

// begin starts a move, next to a file that is too young to go to a tier. It returns what must not change.
func (m tierMove) begin(t *testing.T) (tierFixture, map[string]string, map[string]clientView) {
	t.Helper()
	f := m.setup(t)
	m.start(t, f)
	f.put(t, "kept.txt", "kept", 20)
	return f, map[string]string{"a.txt": "one", "kept.txt": "kept"},
		map[string]clientView{"a.txt": f.view(t, "a.txt"), "kept.txt": f.view(t, "kept.txt")}
}

func (f tierFixture) startDrain(t *testing.T, target int64) {
	t.Helper()
	if _, err := StartTierDrain(f.ctx, f.d, f.p.ID, f.destA, target); err != nil {
		t.Fatal(err)
	}
}

func (f tierFixture) startMigration(t *testing.T) {
	t.Helper()
	if _, err := StartTierSourceMigration(f.ctx, f.d, f.p.ID, f.p.Revision); err != nil {
		t.Fatal(err)
	}
}

// finishForward ends the lease of a stopped worker and the wait before a retry, then moves what is due.
func (f tierFixture) finishForward(t *testing.T) {
	t.Helper()
	f.exec(t, `UPDATE slm_jobs SET next_run=0, lease_until=0`)
	f.pass(t)
	f.pass(t)
}

func (f tierFixture) finishMigration(t *testing.T) {
	t.Helper()
	var m SourceMigration
	for range 10 {
		if err := f.w.tier(f.ctx); err != nil {
			t.Fatal(err)
		}
		all, err := ListTierSourceMigrations(f.ctx, f.d)
		if err != nil {
			t.Fatal(err)
		}
		if m = all[f.p.ID]; m.State == "done" {
			return
		}
	}
	t.Fatalf("migration did not finish: %+v", m)
}

// resume continues as after a restart: new services, and the retry an admin asks for when a move was blocked.
func (f *tierFixture) resume(t *testing.T) {
	t.Helper()
	lock := f.fs.Lock
	f.fs.Close()
	restarted, err := files.New(f.ctx, f.d, f.fs.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restarted.Close() })
	restarted.Lock = lock
	f.fs, f.w = restarted, Worker{Queue: Queue{DB: f.d}, Files: restarted}
	drains, err := ListTierDrains(f.ctx, f.d)
	if err != nil {
		t.Fatal(err)
	}
	if v := drains[f.p.ID]; v.State == "blocked" {
		if err := RetryTierDrain(f.ctx, f.d, v.ID); err != nil {
			t.Fatal(err)
		}
	}
	migrations, err := ListTierSourceMigrations(f.ctx, f.d)
	if err != nil {
		t.Fatal(err)
	}
	if v := migrations[f.p.ID]; v.State == "blocked" {
		if err := RetryTierSourceMigration(f.ctx, f.d, v.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func (f tierFixture) dir(sid int64) string {
	return filepath.Join(f.fs.DataDir, map[int64]string{f.source: "source", f.destA: "mirror-a", f.destB: "mirror-b"}[sid])
}

// object is the path on disk of the only tier copy on the first tier.
func (f tierFixture) object(t *testing.T) string {
	t.Helper()
	var key string
	if err := f.d.QueryRow(f.ctx, `SELECT object_key FROM slm_copies WHERE role='tier' AND storage_id=?`, f.destA).Scan(&key); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(f.dir(f.destA), filepath.FromSlash(key))
}

// noDamage fails when the source holds other bytes under a.txt than the user saved.
func (f tierFixture) noDamage(t *testing.T) {
	t.Helper()
	if b, err := os.ReadFile(filepath.Join(f.dir(f.source), "a.txt")); err == nil && string(b) != "one" {
		t.Fatalf("unverified bytes %q took the place of the file", b)
	}
}

// emptied fails when the first tier still holds an object or a record of one.
func (f tierFixture) emptied(t *testing.T) {
	t.Helper()
	if n := f.count(t, `SELECT COUNT(*) FROM slm_copies WHERE storage_id=? AND role='tier'`, f.destA); n != 0 {
		t.Errorf("%d tier copies are still recorded on the emptied tier", n)
	}
	if err := filepath.WalkDir(f.dir(f.destA), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && filepath.Base(p) != ".ncc" {
			t.Errorf("%s was left on the emptied tier", p)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// readOnly takes the write permission from every folder of storage sid until the returned function runs.
func (f tierFixture) readOnly(t *testing.T, sid int64) func() {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
	set := func(mode os.FileMode) {
		if err := filepath.WalkDir(f.dir(sid), func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return err
			}
			return os.Chmod(p, mode)
		}); err != nil {
			t.Error(err)
		}
	}
	set(0o500)
	t.Cleanup(func() { set(0o700) }) // so that the test folder can be removed after a failure
	return func() { set(0o700) }
}

// offline puts a file where the folder of storage sid was until the returned function runs.
func (f tierFixture) offline(t *testing.T, sid int64) func() {
	t.Helper()
	dir := f.dir(sid)
	check := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	check(f.fs.InvalidateBackend(sid))
	check(os.Rename(dir, dir+".off"))
	check(os.WriteFile(dir, nil, 0o600))
	return func() {
		check(os.Remove(dir))
		check(os.Rename(dir+".off", dir))
		check(f.fs.InvalidateBackend(sid))
	}
}

// full moves storage sid to the small disk NCCLONE_TEST_DISK_DIR and fills it until the returned function runs.
func (f tierFixture) full(t *testing.T, sid int64) func() {
	t.Helper()
	root := os.Getenv("NCCLONE_TEST_DISK_DIR")
	if root == "" {
		t.Skip("NCCLONE_TEST_DISK_DIR not set")
	}
	disk, err := os.MkdirTemp(root, "ncclone-tier-full-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(disk) })
	dir := f.dir(sid)
	if out, err := exec.Command("cp", "-a", dir+"/.", disk).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := errors.Join(f.fs.InvalidateBackend(sid), os.Rename(dir, dir+".off"), os.Symlink(disk, dir)); err != nil {
		t.Fatal(err)
	}
	return fillDisk(t, disk)
}

func TestTierMovesSurviveFaults(t *testing.T) {
	for name, move := range tierMoves {
		for fault, inject := range map[string]func(t *testing.T, f tierFixture, from, to int64) (repair func()){
			"target read-only": func(t *testing.T, f tierFixture, _, to int64) func() { return f.readOnly(t, to) },
			"target offline":   func(t *testing.T, f tierFixture, _, to int64) func() { return f.offline(t, to) },
			"target full":      func(t *testing.T, f tierFixture, _, to int64) func() { return f.full(t, to) },
			"origin read-only": func(t *testing.T, f tierFixture, from, _ int64) func() { return f.readOnly(t, from) },
			"origin offline":   func(t *testing.T, f tierFixture, from, _ int64) func() { return f.offline(t, from) },
		} {
			t.Run(name+"/"+fault, func(t *testing.T) {
				f, want, views := move.begin(t)
				from, to := move.ends(f)
				repair := inject(t, f, from, to)
				err := move.run(f, f.ctx)
				repair()
				onlyReads := name == "source migration" || name == "first to second tier" // the origin is deleted later, or never
				if err == nil && (fault != "origin read-only" || !onlyReads) {
					t.Error("the move reported no error")
				}
				f.noDamage(t)
				f.same(t, "after the fault", want, views)
				f.resume(t)
				move.end(t, f)
				f.same(t, "after the move", want, views)
			})
		}
	}
}

func TestTierMovesRejectDamagedObjects(t *testing.T) {
	for _, name := range []string{"first to second tier", "drain to the source", "drain to the next tier"} {
		for damage, body := range map[string]string{"truncated": "o", "changed": "bad"} {
			t.Run(name+"/"+damage, func(t *testing.T) {
				move := tierMoves[name]
				f, want, views := move.begin(t)
				object := f.object(t)
				if err := os.WriteFile(object, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := move.run(f, f.ctx); err == nil {
					t.Error("the move reported no error")
				}
				f.noDamage(t)
				if err := os.WriteFile(object, []byte("one"), 0o600); err != nil {
					t.Fatal(err)
				}
				f.same(t, "after the repair", want, views)
				f.resume(t)
				move.end(t, f)
				f.same(t, "after the move", want, views)
			})
		}
	}
}

// dying is a context that is cancelled at its n-th use, as when the server stops at that step.
type dying struct {
	context.Context
	cancel context.CancelFunc
	left   atomic.Int64
}

func newDying(n int64) *dying {
	ctx, cancel := context.WithCancel(context.Background())
	d := &dying{Context: ctx, cancel: cancel}
	d.left.Store(n)
	return d
}

func (d *dying) Done() <-chan struct{} {
	if d.left.Add(-1) == 0 {
		d.cancel()
	}
	return d.Context.Done()
}

// tierStops is how many steps of each move get a server stop, spread over the whole move. A move has hundreds of steps:
// raise it to stop at every one.
const tierStops = 40

func TestTierMovesSurviveStops(t *testing.T) {
	stops := int64(tierStops)
	if os.Getenv("NCCLONE_TEST_PG") != "" {
		stops = 8 // a new PostgreSQL schema per stop is slow
	}
	for name, move := range tierMoves {
		t.Run(name, func(t *testing.T) {
			f, _, _ := move.begin(t)
			ctx := newDying(math.MaxInt64)
			defer ctx.cancel()
			if err := move.run(f, ctx); err != nil {
				t.Fatal(err)
			}
			steps := math.MaxInt64 - ctx.left.Load()
			n := min(stops, steps)
			for i := range n {
				step := 1 + i*steps/n
				t.Run(fmt.Sprint(step), func(t *testing.T) {
					t.Parallel()
					f, want, views := move.begin(t)
					ctx := newDying(step)
					defer ctx.cancel()
					_ = move.run(f, ctx)
					f.noDamage(t)
					f.resume(t)
					f.same(t, "after the restart", want, views)
					move.end(t, f)
					f.same(t, "after the move", want, views)
				})
			}
		})
	}
}

// whileCopying runs one pass, and act in the middle of its copy of object: a pipe takes the place of the object and
// gives its bytes only after act. act holds the storage lock, as user actions do; if the pass holds that lock while it
// copies, act runs after it.
func (f tierFixture) whileCopying(t *testing.T, object string, act func()) error {
	t.Helper()
	body, err := os.ReadFile(object)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(object, object+".real"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(object, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.w.tier(f.ctx) }()
	var pipe *os.File
	for pipe == nil {
		if pipe, err = os.OpenFile(object, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			break
		}
		if !errors.Is(err, syscall.ENXIO) { // ENXIO: nobody reads yet
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("the pass ended without reading the object: %v", err)
		case <-time.After(time.Millisecond):
		}
	}
	// Everybody else reads the object itself; the pass keeps its pipe.
	if err := os.Rename(object+".real", object); err != nil {
		t.Fatal(err)
	}
	acted := make(chan struct{})
	go func() {
		defer close(acted)
		unlock, err := f.fs.Lock(f.ctx, f.source)
		if err != nil {
			t.Error(err)
			return
		}
		defer unlock()
		act()
	}()
	select {
	case <-acted:
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := pipe.Write(body); err != nil {
		t.Error(err)
	}
	pipe.Close()
	err = <-done
	<-acted
	if t.Failed() {
		t.FailNow()
	}
	return err
}

func TestTierDrainSurvivesFailedSwitch(t *testing.T) {
	for _, name := range []string{"drain to the source", "drain to the next tier"} {
		t.Run(name, func(t *testing.T) {
			f, want, views := tierMoves[name].begin(t)
			if err := f.whileCopying(t, f.object(t), func() { f.exec(t, `ALTER TABLE slm_tiered RENAME TO slm_tiered_off`) }); err == nil {
				t.Error("the drain reported no error")
			}
			f.exec(t, `ALTER TABLE slm_tiered_off RENAME TO slm_tiered`)
			f.noDamage(t)
			f.same(t, "after the failure", want, views)
			f.resume(t)
			tierMoves[name].end(t, f)
			f.same(t, "after the move", want, views)
		})
	}
}

type userAction struct{ do, check func(*testing.T, tierFixture) }

// userActions are what a user can do to a file while it is being moved, each with a check of the result.
func userActions(name, body string) map[string]userAction {
	const owner = 1
	want := func(t *testing.T, f tierFixture, name, body string) {
		t.Helper()
		f.openFolders(t)
		if got, ok := f.readSource(t, name); !ok || got != body {
			t.Fatalf("%s reads %q (readable: %v), want %q", name, got, ok, body)
		}
	}
	gone := func(t *testing.T, f tierFixture, name string) {
		t.Helper()
		f.openFolders(t)
		if _, err := f.fs.Get(f.ctx, f.source, name); !errors.Is(err, files.ErrNotExist) {
			t.Fatalf("%s is back: %v", name, err)
		}
	}
	return map[string]userAction{
		"read": {
			func(t *testing.T, f tierFixture) { f.readSource(t, name) },
			func(t *testing.T, f tierFixture) { want(t, f, name, body) },
		},
		"overwrite": {
			func(t *testing.T, f tierFixture) { f.put(t, name, "NEW", 99) },
			func(t *testing.T, f tierFixture) {
				want(t, f, name, "NEW")
				id := f.entry(t, name).ID
				versions, err := f.fs.Versions(f.ctx, id)
				if err != nil || len(versions) != 1 {
					t.Fatalf("versions %v, %v", versions, err)
				}
				if _, err := f.fs.RestoreVersion(f.ctx, id, versions[0].ID); err != nil {
					t.Fatal(err)
				}
				want(t, f, name, body)
			},
		},
		"rename": {
			func(t *testing.T, f tierFixture) {
				if _, _, err := f.fs.Move(f.ctx, f.entry(t, name), "new.txt", false); err != nil {
					t.Error(err)
				}
			},
			func(t *testing.T, f tierFixture) {
				want(t, f, "new.txt", body)
				gone(t, f, name)
			},
		},
		"delete": {
			func(t *testing.T, f tierFixture) {
				f.exec(t, `INSERT INTO users(id,username,display_name,password_hash,created_at) VALUES(?,'u','u','',0)`, owner)
				if _, err := f.fs.Trash(f.ctx, f.entry(t, name), owner, name); err != nil {
					t.Error(err)
				}
			},
			func(t *testing.T, f tierFixture) {
				gone(t, f, name)
				items, err := f.fs.TrashItems(f.ctx, owner)
				if err != nil || len(items) != 1 {
					t.Fatalf("trash %v, %v", items, err)
				}
				if _, err := f.fs.RestoreTrash(f.ctx, owner, items[0].ID); err != nil {
					t.Fatal(err)
				}
				want(t, f, name, body)
			},
		},
		"copy": {
			func(t *testing.T, f tierFixture) {
				if _, _, err := f.fs.CopyTo(f.ctx, f.entry(t, name), f.source, "new.txt", false); err != nil {
					t.Error(err)
				}
			},
			func(t *testing.T, f tierFixture) {
				want(t, f, name, body)
				want(t, f, "new.txt", body)
			},
		},
	}
}

func TestTierDrainDuringUserActions(t *testing.T) {
	for _, name := range []string{"drain to the source", "drain to the next tier"} {
		for what, action := range userActions("a.txt", "one") {
			t.Run(name+"/"+what, func(t *testing.T) {
				f, _, _ := tierMoves[name].begin(t)
				if err := f.whileCopying(t, f.object(t), func() { action.do(t, f) }); err != nil {
					t.Logf("the pass gave up: %v", err) // allowed, as long as the drain can finish later
				}
				f.resume(t)
				f.finishDrain(t)
				f.emptied(t)
				action.check(t, f)
			})
		}
	}
}

// A migration copies the source twice, and holds the storage lock only for the last copy.
func TestTierMigrationDuringUserActions(t *testing.T) {
	for what, action := range userActions("kept.txt", "kept") {
		t.Run(what, func(t *testing.T) {
			f, _, _ := tierMoves["source migration"].begin(t)
			if err := f.w.tier(f.ctx); err != nil {
				t.Fatal(err)
			}
			action.do(t, f)
			f.finishMigration(t)
			action.check(t, f)
		})
	}
}

// Between the two copies, a file can become a folder and a folder a file.
func TestTierMigrationFollowsReplacedNames(t *testing.T) {
	f, want, views := tierMoves["source migration"].begin(t)
	source := f.dir(f.source)
	write := func(name, body string) {
		p := filepath.Join(source, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o750), os.WriteFile(p, []byte(body), 0o640)); err != nil {
			t.Fatal(err)
		}
	}
	write("one", "file")
	write("two/deep/x.txt", "folder")
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Remove(filepath.Join(source, "one")), os.RemoveAll(filepath.Join(source, "two"))); err != nil {
		t.Fatal(err)
	}
	write("one/x.txt", "folder")
	write("two", "file")
	f.finishMigration(t)
	f.same(t, "after the move", want, views)
	for name, body := range map[string]string{"one/x.txt": "folder", "two": "file"} {
		if got := f.read(t, name); got != body {
			t.Errorf("%s reads %q, want %q", name, got, body)
		}
	}
}

func TestTierMigrationReplacesDamagedCopy(t *testing.T) {
	f, want, views := tierMoves["source migration"].begin(t)
	if err := f.w.tier(f.ctx); err != nil {
		t.Fatal(err)
	}
	copies, err := filepath.Glob(filepath.Join(f.dir(f.destA), ".ncc", "source-migrations", "*", "kept.txt"))
	if err != nil || len(copies) != 1 {
		t.Fatalf("copies %v, %v", copies, err)
	}
	if err := os.WriteFile(copies[0], []byte("bad!"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.finishMigration(t)
	f.same(t, "after the move", want, views)
}

// The admin must be able to go on after an edit of the policy, whether the edit is refused or stops the move.
func TestTierPolicyEditDuringMove(t *testing.T) {
	for name, again := range map[string]func(tierFixture) error{
		"drain to the source": func(f tierFixture) error {
			drains, err := ListTierDrains(f.ctx, f.d)
			if err != nil || drains[f.p.ID].State != "blocked" {
				return err
			}
			if err := RetryTierDrain(f.ctx, f.d, drains[f.p.ID].ID); err != nil {
				_, start := StartTierDrain(f.ctx, f.d, f.p.ID, f.destA, 0)
				if start != nil {
					return errors.Join(err, start)
				}
			}
			return nil
		},
		"source migration": func(f tierFixture) error {
			migrations, err := ListTierSourceMigrations(f.ctx, f.d)
			if err != nil || migrations[f.p.ID].State != "blocked" {
				return err
			}
			if err := RetryTierSourceMigration(f.ctx, f.d, migrations[f.p.ID].ID); err != nil {
				_, start := StartTierSourceMigration(f.ctx, f.d, f.p.ID, f.p.Revision)
				if start != nil {
					return errors.Join(err, start)
				}
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, want, views := tierMoves[name].begin(t)
			p := f.p
			p.TrashDays++
			if p, err := SavePolicy(f.ctx, f.d, p); err == nil {
				f.p = p
			}
			_ = f.w.tier(f.ctx) // notices the edit
			if err := again(f); err != nil {
				t.Fatalf("the move can neither go on nor start again: %v", err)
			}
			tierMoves[name].end(t, f)
			f.same(t, "after the move", want, views)
		})
	}
}

// After an edit of the route itself only a new start is accepted.
func TestTierRouteEditDuringMove(t *testing.T) {
	for name, m := range map[string]struct {
		retry, start func(tierFixture) error
		end          func(*testing.T, tierFixture)
	}{
		"drain to the source": {
			func(f tierFixture) error {
				drains, err := ListTierDrains(f.ctx, f.d)
				return errors.Join(err, RetryTierDrain(f.ctx, f.d, drains[f.p.ID].ID))
			},
			func(f tierFixture) error {
				_, err := StartTierDrain(f.ctx, f.d, f.p.ID, f.destA, f.destB)
				return err
			},
			func(t *testing.T, f tierFixture) { f.finishDrain(t); f.placed(t, "a.txt", f.destB); f.emptied(t) },
		},
		"source migration": {
			func(f tierFixture) error {
				migrations, err := ListTierSourceMigrations(f.ctx, f.d)
				if !migrations[f.p.ID].CanStart {
					return nil // the admin page offers no new start
				}
				return errors.Join(err, RetryTierSourceMigration(f.ctx, f.d, migrations[f.p.ID].ID))
			},
			func(f tierFixture) error {
				_, err := StartTierSourceMigration(f.ctx, f.d, f.p.ID, f.p.Revision)
				return err
			},
			func(t *testing.T, f tierFixture) { f.finishMigration(t) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, want, views := tierMoves[name].begin(t)
			f.p.Destinations = []Destination{{StorageID: f.destB, Priority: 1, IdleDays: 10}, {StorageID: f.destA, Priority: 2, IdleDays: 30}}
			var err error
			if f.p, err = SavePolicy(f.ctx, f.d, f.p); err != nil {
				t.Fatal(err)
			}
			_ = f.w.tier(f.ctx) // notices the edit
			if m.retry(f) == nil {
				t.Fatal("a retry was accepted for another route")
			}
			if err := m.start(f); err != nil {
				t.Fatal(err)
			}
			m.end(t, f)
			f.same(t, "after the move", want, views)
		})
	}
}

// A file that is deleted for good while a drain copies it keeps its object for the keep days, like any other.
func TestTierDrainKeepsObjectDeletedDuringCopy(t *testing.T) {
	f, _, _ := tierMoves["drain to the source"].begin(t)
	if err := f.whileCopying(t, f.object(t), func() {
		if err := f.fs.Delete(f.ctx, f.entry(t, "a.txt")); err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	f.finishDrain(t)
	f.emptied(t)
	f.openFolders(t)
	if _, err := f.fs.Get(f.ctx, f.source, "a.txt"); !errors.Is(err, files.ErrNotExist) {
		t.Fatalf("a.txt is back: %v", err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM slm_copies WHERE storage_id=? AND role='tier' AND state='verified'`, f.source); n != 1 {
		t.Fatalf("%d objects are kept, want 1", n)
	}
}

// A retry before the repair says again why the old object is still there.
func TestTierDrainReportsFailedDelete(t *testing.T) {
	f, want, views := tierMoves["drain to the source"].begin(t)
	repair := f.readOnly(t, f.destA)
	for range 2 {
		if err := passes(f, f.ctx); err == nil {
			t.Error("the drain reported no error")
		}
		drains, err := ListTierDrains(f.ctx, f.d)
		if err != nil {
			t.Fatal(err)
		}
		if v := drains[f.p.ID]; v.State != "blocked" || v.LastError == "" || v.MovedObjects != 1 {
			t.Fatalf("the drain is %+v, want one object moved and the reason why it is blocked", v)
		}
		f.resume(t)
	}
	repair()
	f.finishDrain(t)
	f.emptied(t)
	f.same(t, "after the move", want, views)
}

func TestTierDrainReportsQuarantinedObject(t *testing.T) {
	f, _, _ := tierMoves["drain to the next tier"].begin(t)
	f.exec(t, `UPDATE slm_copies SET state='quarantined' WHERE role='tier'`)
	var err error
	for range 3 {
		err = f.w.tier(f.ctx)
	}
	drains, lerr := ListTierDrains(f.ctx, f.d)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if v := drains[f.p.ID]; v.State != "blocked" || v.LastError == "" {
		t.Errorf("the drain is %q with error %q, want it blocked with the reason", v.State, v.LastError)
	}
	if err != nil {
		t.Errorf("every tier pass still fails: %v", err)
	}
}

func TestTierPolicyPurgeAfterDrain(t *testing.T) {
	f := newDrain(t)
	f.startMigration(t)
	f.finishMigration(t)
	f.startDrain(t, 0)
	plans, err := ListPlans(f.ctx, f.d)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plans {
		if err := DeletePlan(f.ctx, f.d, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := DeletePolicy(f.ctx, f.d, f.p.ID); err != nil {
		t.Fatal(err)
	}
	if err := PurgePolicy(f.ctx, f.d, f.p.ID); err == nil {
		t.Fatal("purged a policy with a running drain")
	}
	f.finishDrain(t)
	if err := PurgePolicy(f.ctx, f.d, f.p.ID); err != nil {
		t.Fatal(err)
	}
}

// Between the copy to a tier and its record, the lease can end or the user can save the file again.
func TestTierCopyOvertaken(t *testing.T) {
	for name, overtake := range map[string]func(*testing.T, tierFixture) (body string, home int64){
		"by another worker": func(t *testing.T, f tierFixture) (string, int64) {
			f.exec(t, `UPDATE slm_jobs SET lease_until=0 WHERE state='running'`)
			f.copy(t)
			return "one", f.destA
		},
		"by an upload": func(t *testing.T, f tierFixture) (string, int64) {
			f.put(t, "a.txt", "NEW", 99)
			return "NEW", f.source
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTwoTiers(t)
			f.age(t, 10*day)
			if err := f.w.tier(f.ctx); err != nil {
				t.Fatal(err)
			}
			batch := f.w.newCopyBatch(f.ctx)
			slow := f.w
			slow.claims = &claimCache{}
			h, err := slow.next(f.ctx, "slow", batch)
			if err != nil || h == nil {
				t.Fatalf("claim: %v, %v", h, err)
			}
			if err := slow.run(f.ctx, h, batch); err != nil {
				t.Fatal(err)
			}
			body, home := overtake(t, f)
			if err := f.w.commitBatch(f.ctx, batch); err != nil {
				t.Logf("late record refused: %v", err)
			}
			f.finishForward(t)
			f.openFolders(t)
			f.placed(t, "a.txt", home)
			if got := f.read(t, "a.txt"); got != body {
				t.Fatalf("a.txt reads %q, want %q", got, body)
			}
			if n := f.count(t, `SELECT COUNT(*) FROM slm_copies WHERE state='verified'`); home == f.destA && n != 1 {
				t.Fatalf("%d copies are recorded, want 1", n)
			}
		})
	}
}

func TestTierDrainFinishesBeforeNextReconciliation(t *testing.T) {
	f, want, views := tierMoves["drain to the source"].begin(t)
	ctx, cancel := context.WithTimeout(f.ctx, 20*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.w.runTierDrains(ctx, nil)
	}()
	defer func() {
		cancel()
		<-done
	}()
	for {
		drains, err := ListTierDrains(ctx, f.d)
		if err != nil {
			t.Fatal(err)
		}
		drain := drains[f.p.ID]
		if drain.State == "done" {
			f.emptied(t)
			f.same(t, "after the drain", want, views)
			return
		}
		if drain.State == "blocked" || ctx.Err() != nil {
			t.Fatalf("drain did not finish: %+v", drain)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
