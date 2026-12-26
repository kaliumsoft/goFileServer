package storage

import (
	"context"
	"os"
	"path"
	"sync"
	"sync/atomic"
)

// fsyncOn is the durability switch: when off, writes and batches skip fsync. Set once at startup from config.
var fsyncOn atomic.Bool

func init() { fsyncOn.Store(true) }

// SetFsync turns fsync of stored files on or off. Off trades durability for speed: a file acknowledged before a crash can be lost.
func SetFsync(on bool) { fsyncOn.Store(on) }

type progressKey struct{}

// WithProgress makes copying backends call fn with the size of every file they finish copying.
func WithProgress(ctx context.Context, fn func(bytes int64)) context.Context {
	return context.WithValue(ctx, progressKey{}, fn)
}

// Report tells the progress hook, if any, that one file of the given size was copied.
func Report(ctx context.Context, bytes int64) {
	if fn, ok := ctx.Value(progressKey{}).(func(int64)); ok {
		fn(bytes)
	}
}

type syncKey struct{}

const (
	SmallFile  = 1 << 20  // files up to this size are copied in parallel by directory copies
	BatchMax   = 50 << 20 // files up to this size skip their own fsync inside a batch
	batchFiles = 64       // a batch is flushed after this many files
)

type syncItem struct {
	l *Local
	p string
}

// SyncBatch lets a copy of many small files fsync them in groups instead of one by one. The files are renamed into
// place before they are synced, so the caller must Flush before it treats the copy as durable (the staged-copy commit).
type SyncBatch struct {
	mu    sync.Mutex // copies run in parallel
	items []syncItem
}

// WithSyncBatch returns a context whose Local backends defer the fsync of small files into the returned batch.
func WithSyncBatch(ctx context.Context) (context.Context, *SyncBatch) {
	b := &SyncBatch{}
	return context.WithValue(ctx, syncKey{}, b), b
}

// Flush fsyncs every file deferred so far.
func (b *SyncBatch) Flush() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.flush()
}

func (b *SyncBatch) flush() error {
	var first error
	if !fsyncOn.Load() {
		b.items = b.items[:0]
		return nil
	}
	for _, it := range b.items {
		f, err := it.l.root.OpenFile(it.p, os.O_WRONLY, 0) // Windows cannot fsync a read-only handle
		if err == nil {
			err = f.Sync()
			f.Close()
		}
		if err != nil && first == nil {
			first = err
		}
	}
	synced := map[syncItem]bool{} // each folder once, after its files
	for _, it := range b.items {
		dir := syncItem{it.l, path.Dir(it.p)}
		if synced[dir] {
			continue
		}
		synced[dir] = true
		if err := dir.l.syncDir(dir.p); err != nil && first == nil {
			first = err
		}
	}
	b.items = b.items[:0]
	return first
}

// batchFor is the batch Write may defer its fsync into, or nil for the normal per-file fsync.
func batchFor(ctx context.Context, size int64) *SyncBatch {
	b, _ := ctx.Value(syncKey{}).(*SyncBatch)
	if b == nil || size < 0 || size > BatchMax {
		return nil
	}
	return b
}

// add queues a file that is already in place, and flushes when the queue is full.
func (b *SyncBatch) add(l *Local, p string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.items = append(b.items, syncItem{l, p})
	if len(b.items) >= batchFiles {
		return b.flush()
	}
	return nil
}
