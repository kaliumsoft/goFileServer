package storage

import (
	"context"
	"errors"
	"io/fs"
	"testing"
)

// The S3 guards run before any call to the client, so a zero S3 is enough to test them.
func TestS3RefusesRootDeleteAndSelfRename(t *testing.T) {
	var s S3
	ctx := context.Background()
	if err := s.Remove(ctx, ""); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("remove of the storage root: %v", err)
	}
	for _, c := range [][2]string{{"docs", "docs"}, {"docs", "docs/sub"}, {"", "x"}} {
		if err := s.Rename(ctx, c[0], c[1]); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("rename %q to %q: %v", c[0], c[1], err)
		}
	}
}
