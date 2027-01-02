package vfs

import (
	"context"
	"path"
	"sync"

	"kaliumstorage/internal/users"
)

// A Reservation holds quota for a background transfer from the moment it starts, so uploads and other
// transfers cannot use the space it is about to fill. remaining() subtracts the reservations of a storage;
// the transfer that owns one gets its own bytes added back, and gives them back as its items finish.
type Reservation struct {
	s     *Service
	sid   int64
	mu    sync.Mutex
	bytes int64
}

type reservations struct {
	mu    sync.Mutex
	bytes map[int64]int64 // storage id -> bytes held
}

type reservationKey struct{}

// quotaLock returns the lock for sid. Storages share 64 locks: a collision only makes two writes wait for each other.
func (s *Service) quotaLock(sid int64) *sync.Mutex {
	return &s.quotaLocks[uint64(sid)%uint64(len(s.quotaLocks))]
}

func (s *Service) held(sid int64) int64 {
	s.reserved.mu.Lock()
	defer s.reserved.mu.Unlock()
	return s.reserved.bytes[sid]
}

// Held is how many bytes in-flight transfers hold on a storage (shown next to the usage bar).
func (s *Service) Held(u *users.User) int64 { return s.held(u.HomeStorageID) }

func (s *Service) adjust(sid, delta int64) {
	s.reserved.mu.Lock()
	defer s.reserved.mu.Unlock()
	if s.reserved.bytes == nil {
		s.reserved.bytes = map[int64]int64{}
	}
	if s.reserved.bytes[sid] += delta; s.reserved.bytes[sid] <= 0 {
		delete(s.reserved.bytes, sid)
	}
}

// Reserve checks that the sources fit in the destination folder and holds that space. Moves inside one storage need
// none. conflict is the job's policy for names that already exist: "replace" credits the file it replaces, "skip"
// (or "") needs nothing for such an item, "rename" needs the full size. It returns ErrQuota when they do not fit.
// The caller must Done the reservation.
func (s *Service) Reserve(ctx context.Context, u *users.User, dstDir string, srcs []string, move bool, conflict string) (*Reservation, error) {
	par, err := s.Stat(ctx, u, dstDir)
	if err != nil {
		return nil, err
	}
	if par.Permissions&Create == 0 { // holding quota in a folder the caller cannot write would block its other members
		return nil, ErrForbidden
	}
	sid := par.Entry.StorageID
	var need int64
	for _, p := range srcs {
		n, err := s.Stat(ctx, u, p)
		if err != nil {
			continue // a vanished item fails on its own later
		}
		if move && n.Entry.StorageID == sid {
			continue
		}
		size := n.Entry.Size
		if old, err := s.Stat(ctx, u, path.Join(dstDir, path.Base(p))); err == nil {
			switch {
			case conflict == "replace" && !old.Entry.IsDir:
				size = max(0, size-old.Entry.Size) // the replaced file's bytes are freed (a folder replacing a file needs the rest)
			case conflict == "" || conflict == "skip", conflict == "replace": // skipped (a folder is never replaced)
				size = 0
			}
		}
		need += size
	}
	mu := s.quotaLock(sid)
	mu.Lock()
	avail, err := s.remaining(ctx, sid, 0)
	if err == nil && avail != -1 && need > avail {
		err = ErrQuota
	}
	if err == nil {
		s.adjust(sid, need)
	}
	mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &Reservation{s: s, sid: sid, bytes: need}, nil
}

// holdWrite checks that a write of size bytes fits in sid's free space and holds its growth until release runs.
// previous is the size of the file it replaces. Check and hold are one step under the storage's quota lock, so two
// writers cannot both spend the same space. remaining is -1 when the storage is unlimited.
func (s *Service) holdWrite(ctx context.Context, sid, previous, size int64) (remaining int64, release func(), err error) {
	mu := s.quotaLock(sid)
	mu.Lock()
	defer mu.Unlock()
	remaining, err = s.remaining(ctx, sid, previous)
	if err != nil {
		return 0, nil, err
	}
	if remaining == -1 {
		return -1, func() {}, nil
	}
	if size > remaining {
		return 0, nil, ErrQuota
	}
	grow := max(0, size-previous)
	s.adjust(sid, grow)
	return remaining, func() { s.adjust(sid, -grow) }, nil
}

// With makes transfers started with the returned context count this reservation as their own.
func (r *Reservation) With(ctx context.Context) context.Context {
	return context.WithValue(ctx, reservationKey{}, r)
}

// Release gives back up to n bytes (an item finished, so its bytes are now real usage).
func (r *Reservation) Release(n int64) {
	r.mu.Lock()
	n = min(n, r.bytes)
	r.bytes -= n
	r.mu.Unlock()
	r.s.adjust(r.sid, -n)
}

// Done gives back whatever is left.
func (r *Reservation) Done() {
	r.mu.Lock()
	n := r.bytes
	r.bytes = 0
	r.mu.Unlock()
	r.s.adjust(r.sid, -n)
}

// own is how many bytes of the reservation in ctx (if any) sit on sid.
func own(ctx context.Context, sid int64) int64 {
	r, _ := ctx.Value(reservationKey{}).(*Reservation)
	if r == nil || r.sid != sid {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bytes
}
