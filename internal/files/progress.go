package files

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"kaliumstorage/internal/storage"
)

// copyWorkers is how many small files a copy handles at once (shortcut: fixed, make it a setting if disks differ a lot).
const copyWorkers = 4

type transferKey struct{}

// WithTransferProgress makes MoveTo and CopyTo call fn(files, bytes, total): total=true announces the size of
// the tree about to be copied, total=false reports files copied so far (one call per file).
func WithTransferProgress(ctx context.Context, fn func(files, bytes int64, total bool)) context.Context {
	return context.WithValue(ctx, transferKey{}, fn)
}

// totals counts the files (not folders) in the tree and their bytes.
func (t tree) totals() (n, size int64) {
	if !t.info.IsDir {
		return 1, t.size
	}
	for _, k := range t.kids {
		a, b := k.totals()
		n, size = n+a, size+b
	}
	return n, size
}

// trackTransfer announces t's totals and returns a ctx whose backends report each copied file.
func trackTransfer(ctx context.Context, t tree) context.Context {
	n, size := t.totals()
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int64("files", n), attribute.Int64("bytes", size))
	fn, ok := ctx.Value(transferKey{}).(func(int64, int64, bool))
	if !ok {
		return ctx
	}
	fn(n, size, true)
	var mu sync.Mutex // files are copied in parallel; the callback expects one call at a time
	return storage.WithProgress(ctx, func(b int64) { mu.Lock(); defer mu.Unlock(); fn(1, b, false) })
}

type gateKey struct{}

// Gate lets the caller drop its lock while the bytes are copied and take it back before the result is
// swapped in. Release must be safe to call when the lock is not held.
type Gate struct {
	Release func()
	Acquire func(context.Context) error
}

func WithGate(ctx context.Context, g Gate) context.Context {
	return context.WithValue(ctx, gateKey{}, g)
}
