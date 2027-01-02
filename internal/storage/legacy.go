package storage

// legacy name, removed in 1.1: this file, and every use of LegacyInternal.

import (
	"context"
	"strings"

	"github.com/minio/minio-go/v7"
)

// LegacyInternal is the name of the Internal folder before the rename. It stays reserved and hidden.
const LegacyInternal = ".ncc"

// Objects lists every object below the folder dir: its key without the storage prefix, and its size. Folder marker
// objects keep their trailing slash.
func (s *S3) Objects(ctx context.Context, dir string) (map[string]int64, error) {
	pre, err := s.dirPrefix(dir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := map[string]int64{}
	for o := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: pre, Recursive: true}) {
		if o.Err != nil {
			return nil, o.Err
		}
		out[strings.TrimPrefix(o.Key, s.prefix)] = o.Size
	}
	return out, ctx.Err() // a cancelled listing can end early without an error
}

// CopyObject copies one object, named as Objects returns it.
func (s *S3) CopyObject(ctx context.Context, from, to string, size int64) error {
	if strings.HasSuffix(from, "/") && size == 0 {
		_, err := s.c.PutObject(ctx, s.bucket, s.prefix+to, strings.NewReader(""), 0, minio.PutObjectOptions{})
		return err
	}
	return s.copyKey(ctx, s.prefix+from, s.prefix+to, size)
}

// DeleteObjects deletes exactly these objects, named as Objects returns them.
func (s *S3) DeleteObjects(ctx context.Context, names []string) error {
	objects := make([]minio.ObjectInfo, len(names))
	for i, n := range names {
		objects[i] = minio.ObjectInfo{Key: s.prefix + n}
	}
	return s.removeObjects(ctx, objects)
}
