package vfs

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"kaliumstorage/internal/users"
)

// metaLock serializes changes to shares, favorites, mounts and group folders. Storage ids start at 1.
const metaLock int64 = 0

var errLockBusy = errors.New("path lock busy")
var errBusy = errors.New("the folder keeps changing; try again")

// A pathLock covers a path in one storage and everything below it. Two locks conflict when they are on the same
// storage and one path equals, contains or lies inside the other, so only operations on related files wait for each other.
type pathLock struct {
	sid int64
	p   string // storage-relative, "" = the whole storage
}

func (a pathLock) conflicts(b pathLock) bool {
	return a.sid == b.sid && (a.p == "" || b.p == "" || a.p == b.p ||
		strings.HasPrefix(a.p, b.p+"/") || strings.HasPrefix(b.p, a.p+"/"))
}

// lockTable holds the path locks in force. A request takes all its locks at once or waits (so two requests can
// never wait on each other), and gives up when its context is cancelled.
// shortcut: per node, and a waiter on a wide lock can starve behind a stream of small ones; distributed servers need a shared lock.
type lockTable struct {
	mu   sync.Mutex
	held map[int][]pathLock
	next int
	wake chan struct{} // closed on every release
}

var lockWait, _ = otel.Meter("kaliumstorage/vfs").Float64Histogram("kaliumstorage.lock.wait", metric.WithUnit("s"),
	metric.WithDescription("time a request waited for the path locks it needs"),
	metric.WithExplicitBucketBoundaries(0.0001, 0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5, 10, 30))

func (t *lockTable) acquire(ctx context.Context, ls []pathLock, wait bool) (func(), error) {
	start := time.Now()
	defer func() { lockWait.Record(ctx, time.Since(start).Seconds()) }()
	waited := false
	for {
		t.mu.Lock()
		if !t.conflict(ls) {
			if t.held == nil {
				t.held = map[int][]pathLock{}
			}
			t.next++
			id := t.next
			t.held[id] = ls
			t.mu.Unlock()
			return func() {
				t.mu.Lock()
				delete(t.held, id)
				if t.wake != nil {
					close(t.wake)
					t.wake = nil
				}
				t.mu.Unlock()
			}, nil
		}
		if !wait {
			t.mu.Unlock()
			return nil, errLockBusy
		}
		if !waited { // span only requests that queue, so the trace shows where the wait is
			waited = true
			var span trace.Span
			ctx, span = tracer.Start(ctx, "vfs.lock.wait", trace.WithAttributes(attribute.Int("paths", len(ls))))
			defer span.End()
		}
		if t.wake == nil {
			t.wake = make(chan struct{})
		}
		w := t.wake
		t.mu.Unlock()
		select {
		case <-w:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (t *lockTable) conflict(ls []pathLock) bool {
	for _, h := range t.held {
		for _, a := range h {
			for _, b := range ls {
				if a.conflicts(b) {
					return true
				}
			}
		}
	}
	return false
}

// lock takes whole storages (a metaLock id is a pseudo storage).
func (s *Service) lock(ctx context.Context, ids ...int64) (func(), error) {
	ls := make([]pathLock, len(ids))
	for i, id := range ids {
		ls[i] = pathLock{sid: id}
	}
	return s.locks.acquire(ctx, ls, true)
}

// lockStorage is the hook the files layer uses to hold one storage while it removes old trash and versions.
func (s *Service) lockStorage(ctx context.Context, sid int64) (func(), error) {
	return s.lock(ctx, sid)
}

// lockKeys returns the storage path each view path stands for. A path that does not exist yet counts as its
// nearest existing folder plus the missing names. It also returns the roots it read.
func (s *Service) lockKeys(ctx context.Context, u *users.User, paths ...string) ([]pathLock, []root, error) {
	roots, err := s.roots(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	var out []pathLock
	for _, p := range paths {
		q := p
		for {
			n, err := s.statWithRoots(ctx, u, q, roots)
			if err == nil {
				rest := strings.Trim(strings.TrimPrefix(p, q), "/")
				out = append(out, pathLock{n.Entry.StorageID, path.Join(n.Entry.Path, rest)})
				break
			}
			if q == "" {
				return nil, nil, err
			}
			q = parent(q)
		}
	}
	return out, roots, nil
}

// lockedRoots are the roots read while the path locks were held, and the user they were read for.
type lockedRoots struct {
	user  *users.User
	roots []root
}

// lockPaths locks the files behind the view paths (and everything below them). The keys are found first without a
// lock, then locked, then found again: if a move or mount change shifted them in between, it starts over.
func (s *Service) lockPaths(ctx context.Context, u *users.User, paths ...string) (func(), error) {
	unlock, _, err := s.acquirePaths(ctx, u, true, paths...)
	return unlock, err
}

func (s *Service) acquirePaths(ctx context.Context, u *users.User, wait bool, paths ...string) (func(), *lockedRoots, error) {
	u, err := s.principal(ctx, u)
	if err != nil {
		return nil, nil, err
	}
	for try := 0; try < 4; try++ {
		ls, _, err := s.lockKeys(ctx, u, paths...)
		if err != nil {
			return nil, nil, err
		}
		unlock, err := s.locks.acquire(ctx, ls, wait)
		if err != nil {
			return nil, nil, err
		}
		again, roots, err := s.lockKeys(ctx, u, paths...)
		if err == nil && slices.Equal(ls, again) {
			return unlock, &lockedRoots{u, roots}, nil
		}
		unlock()
		if err != nil {
			return nil, nil, err
		}
	}
	return nil, nil, errBusy
}

// lockFile locks the storage of the file with this ID.
func (s *Service) lockFile(ctx context.Context, id int64) (func(), error) {
	e, err := s.Files.ByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.lock(ctx, e.StorageID)
}
