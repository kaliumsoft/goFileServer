package files

import (
	"io"
	"testing"
)

func TestReadCacheIsBoundedAndGenerationScoped(t *testing.T) {
	c := newReadCache(5)
	c.put(cacheKey{generation: 1, path: "a"}, []byte("1234"))
	c.put(cacheKey{generation: 2, path: "a"}, []byte("5678"))
	if _, ok := c.get(cacheKey{generation: 1, path: "a"}); ok {
		t.Fatal("old generation survived bounded eviction")
	}
	if got, ok := c.get(cacheKey{generation: 2, path: "a"}); !ok || string(got) != "5678" {
		t.Fatalf("cached generation = %q, %v", got, ok)
	}
}

func TestMemoryFileSupportsPartialReads(t *testing.T) {
	f := &memoryFile{data: []byte("abcdef")}
	if _, err := f.Seek(2, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 2)
	if _, err := io.ReadFull(f, b); err != nil || string(b) != "cd" {
		t.Fatalf("partial read = %q, %v", b, err)
	}
}
