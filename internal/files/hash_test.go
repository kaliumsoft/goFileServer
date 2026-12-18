package files

import (
	"io"
	"strings"
	"testing"
)

func TestHashed(t *testing.T) {
	const want = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" // "hello"
	seeker := strings.NewReader("xxhello")
	seeker.Seek(2, io.SeekStart)
	for _, in := range []io.Reader{seeker, io.LimitReader(strings.NewReader("hello"), 5)} {
		r, sum, err := hashed(in)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r)
		if string(b) != "hello" || sum() != want {
			t.Fatalf("read %q sum %s", b, sum())
		}
	}
}
