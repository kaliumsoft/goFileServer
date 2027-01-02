package files

import (
	"context"
	"io"
	"time"

	"kaliumstorage/internal/storage"
)

// A mirror copy too large for the read cache is read in full to check it. Where that is expensive (not a local
// disk, or a local one that read slowly) a passed check is trusted for a while, as long as size and date stay.
// Risk, accepted by the owner: damage within that time that leaves both unchanged is served.
const (
	replicaTrustFor = 10 * time.Minute // long enough for the range requests of one download or playback
	replicaSlowRead = 50e6             // bytes per second; a local disk in normal use reads faster
)

type replicaKey struct {
	copyID    int64
	objectKey string
}

type replicaTrust struct {
	size         int64
	mtime, until time.Time
}

// openTrusted opens a copy that was checked recently and still has the same size and date.
func (s *Service) openTrusted(ctx context.Context, b storage.Backend, key replicaKey) (io.ReadSeekCloser, bool) {
	s.trustMu.Lock()
	t, ok := s.trusted[key]
	s.trustMu.Unlock()
	if !ok {
		return nil, false
	}
	if s.clock().Before(t.until) {
		info, err := b.Stat(ctx, key.objectKey)
		if err == nil && info.Size == t.size && info.MTime.Equal(t.mtime) {
			if f, err := b.Open(ctx, key.objectKey); err == nil {
				return f, true
			}
		}
	}
	s.forgetReplica(key)
	return nil, false
}

// trustReplica records a passed check; info is the copy as it was before the check.
func (s *Service) trustReplica(key replicaKey, info storage.Info) {
	now := s.clock()
	s.trustMu.Lock()
	defer s.trustMu.Unlock()
	for k, t := range s.trusted {
		if !now.Before(t.until) {
			delete(s.trusted, k)
		}
	}
	s.trusted[key] = replicaTrust{info.Size, info.MTime, now.Add(replicaTrustFor)}
}

func (s *Service) forgetReplica(key replicaKey) {
	s.trustMu.Lock()
	defer s.trustMu.Unlock()
	delete(s.trusted, key)
}
