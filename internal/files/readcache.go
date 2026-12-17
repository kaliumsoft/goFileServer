package files

import (
	"container/list"
	"errors"
	"io"
	"sync"
)

var errInvalidSeek = errors.New("invalid seek")

type cacheKey struct {
	generation int64
	path       string
}

type cacheItem struct {
	key  cacheKey
	data []byte
}

type readCache struct {
	mu    sync.Mutex
	limit int64
	used  int64
	items map[cacheKey]*list.Element
	order *list.List
}

func newReadCache(limit int64) *readCache {
	return &readCache{limit: limit, items: make(map[cacheKey]*list.Element), order: list.New()}
}

func (c *readCache) get(key cacheKey) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(e)
	return append([]byte(nil), e.Value.(cacheItem).data...), true
}

func (c *readCache) put(key cacheKey, data []byte) {
	if c.limit <= 0 || int64(len(data)) > c.limit {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.items[key]; ok {
		c.used -= int64(len(old.Value.(cacheItem).data))
		c.order.Remove(old)
		delete(c.items, key)
	}
	for c.used+int64(len(data)) > c.limit {
		old := c.order.Back()
		if old == nil {
			break
		}
		item := old.Value.(cacheItem)
		c.used -= int64(len(item.data))
		delete(c.items, item.key)
		c.order.Remove(old)
	}
	data = append([]byte(nil), data...)
	c.items[key] = c.order.PushFront(cacheItem{key: key, data: data})
	c.used += int64(len(data))
}

// cappedBuffer keeps what is written up to limit bytes; past that it drops everything and sets over.
type cappedBuffer struct {
	limit int64
	data  []byte
	over  bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if !b.over && int64(len(b.data)+len(p)) <= b.limit {
		b.data = append(b.data, p...)
	} else {
		b.over, b.data = true, nil
	}
	return len(p), nil
}

type memoryFile struct {
	data []byte
	off  int64
}

func (f *memoryFile) Read(p []byte) (int, error) {
	if f.off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[f.off:])
	f.off += int64(n)
	return n, nil
}

func (f *memoryFile) Seek(offset int64, whence int) (int64, error) {
	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = f.off
	case io.SeekEnd:
		base = int64(len(f.data))
	default:
		return 0, errInvalidSeek
	}
	if base+offset < 0 {
		return 0, errInvalidSeek
	}
	f.off = base + offset
	return f.off, nil
}

func (f *memoryFile) Close() error { return nil }
